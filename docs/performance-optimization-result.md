# Bray-Core XHTTP / VLESS / TCP / DNS 性能优化结果

基线：`5f25e001`（独立 worktree）
环境：Windows amd64，Go 1.27.0，i5-13600KF

## 改动摘要

### 公共传输（TCP / VLESS 数据面）

- `common/buf/copy.go`：`CopyOption` 从每个选项生成闭包、每个 chunk 遍历 `[]dataHandler`，改为
  `copyHandler` 直接保存 timer / SizeCounter / stats.Counter，在 `onData` 中一次计算长度。
- `common/crypto/crypto.go`：`RandBetween` 去掉 `big.Int` 和 `crypto/rand.Int`，改为 8 字节拒绝采样，
  保持 `[from, to)` 均匀分布，无堆分配。
- `proxy/vless/encoding/addons.go`：
  - Vision Flow 的 addons 编解码增加精确字节 fast path，其余输入仍走 protobuf。
  - `MultiLengthPacketWriter` 不再把每个 UDP 包复制进新的 16KB buffer，而是把 2 字节长度前缀
    与原 payload buffer 按序交给下游 writer。

### DNS

- `app/dns/dns.go`：无 domainMatcher 时用 `sync.Once` 缓存默认 client 顺序，避免每次查询分配
  4 个 slice 并排序。
- `logDecision` 增加日志级别前置判断，debug 关闭时不再构造 variadic log 参数。

### XHTTP

- `transport/internet/splithttp/config.go`、`xpadding.go`：所有默认 `RangeConfig` 改为包级只读值，
  避免热路径反复分配。
- `config.go`、`hub.go`：header/cookie chunk 名构造改用 `strconv.Itoa`，替换 `fmt.Sprintf`。
- `mux.go`：XMUX client 选择的非密码学负载均衡随机数改用 `math/rand/v2`。
- `upload_queue.go`：顺序到达的 packet-up 数据直接复制返回，避免 heap push/pop；
  乱序/分片路径保持原逻辑。

## 基准对比

命令（两个 worktree 分别执行）：

```bash
go test -run '^$' -bench 'Benchmark...' -benchmem -count=1 -p 1 \
  ./common/buf ./common/crypto ./app/dns ./proxy/vless/encoding ./transport/internet/splithttp
```

| 基准 | 优化前 | 优化后 | 变化 |
|---|---:|---:|---:|
| `CopyWithOptionsOverhead`（64 chunk，3 个 CopyOption） | 867.0 ns，192 B，9 allocs | 439.2 ns，96 B，3 allocs | 约 1.97× 更快，allocs -67% |
| `RandBetween` | 96.58 ns，48 B，3 allocs | 64.57 ns，0 B，0 allocs | 约 1.50× 更快 |
| `SortClientsDefaultOrder` | 125.3 ns，296 B，5 allocs | 4.21 ns，0 B，0 allocs | 约 29.7× 更快 |
| `EncodeHeaderAddonsVision` | 60.27 ns，24 B，1 alloc | 3.38 ns，0 B，0 allocs | 约 17.8× 更快 |
| `DecodeHeaderAddonsVision` | 89.01 ns，96 B，2 allocs | 31.31 ns，80 B，1 alloc | 约 2.84× 更快 |
| `MultiLengthPacketWriter`（1200 B） | 129.2 ns，9289.8 MB/s | 122.8 ns，9771.9 MB/s | 吞吐约 +5.2%（同一 alloc 数） |
| `ConfigDefaults`（5 个默认 getter） | 68.11 ns，240 B，5 allocs | 2.22 ns，0 B，0 allocs | 约 30.7× 更快 |
| `UploadQueueSequential`（32 包） | 5841 ns，3120 B，65 allocs | 2828 ns，0 B，0 allocs | 约 2.07× 更快 |

`CopyWithOptions`（完整复制 1 MiB，含 bytes.Reader 与 buffer 池分配）的绝对耗时受 GC/机器波动较大，
优化后稳定减少 6 allocs / 约 97 B；核心选项处理开销以上表中的 `CopyWithOptionsOverhead` 为准。

曾尝试缓存 `GetRequestHeader` 的 base header，但基准未带来收益且全局 `sync.Map` 会长期持有
Config 指针，已放弃该改动，保留每次请求独立 header 的行为。

## 验证

- `go build ./...` 通过；`xray-opt.exe run -test -c ...` 输出 `Configuration OK.`
- `go test -count=1 ./common/buf ./common/crypto ./proxy/vless/encoding` 通过
- `go test -count=1 ./infra/conf` 通过
- `go test -count=1 ./testing/scenarios -run '^TestVless$'` 通过
- `go test -race`：DNS `sortClients` 新增用例、XHTTP 配置/队列/默认值用例通过
- 目标单元测试覆盖：CopyOption 计数、RandBetween 边界、Vision addons wire 兼容、
  MultiLengthPacketWriter 字节序列、sortClients 顺序/回退、XHTTP 默认值隔离

说明：完整 `app/dns` 测试包含外网 DOH 与本地 UDP 定时用例，基线同样会因网络/时序失败；
XHTTP 集成测试在 Windows 基线上也存在已知偶发失败，未将这些预存问题归因于本次改动。
