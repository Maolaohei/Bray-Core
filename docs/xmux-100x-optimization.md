# XMUX 100× 专项优化

立项：2026-12-30，基线 `912385fb`，工作分支 `xmux-100x`。

本专项的主指标是 **XMUX 客户端调度热路径**：`XmuxManager.GetXmuxClient` 的单次获取成本。
“100×”指该受控基准的吞吐提升，不等同于 XHTTP 端到端吞吐提升。所有测量在同机 Windows amd64、
Go 1.27.0 上完成，两组基准用同一份 `transport/internet/splithttp/xmux_bench_test.go`。

## 基线（修改前）

复现命令：

```text
go test -run '^$' -bench '^BenchmarkXmuxGetClient' -benchmem -count=3 -benchtime=500ms -p 1 ./transport/internet/splithttp
```

| 基准 | 中位 ns/op | 分配 |
|---|---:|---:|
| `BenchmarkXmuxGetClientDefault`（默认 1 连接） | 8.22 | 0 B, 0 allocs |
| `BenchmarkXmuxGetClientPool1024`（1024 连接池，无并发上限） | 2158 | 0 B, 0 allocs |
| `BenchmarkXmuxGetClientPool1024Concurrency1` | 8067 | 29760 B, 9 allocs |
| `BenchmarkXmuxGetClientPool1024Lifecycle` | 8300 | 29760 B, 9 allocs |

`BenchmarkXmuxGetClientPoolSize` 的基线呈线性：16→37.8、64→140.8、256→542.5、1024→2158 ns/op。
根因是每次 `getXmuxClient` 都遍历整个池：逐客户端做接口 `IsClosed()`、原子 `LeftRequests.Load()`、
`Running.Load()` 和 `time.Now()` 判定；`maxConcurrency > 0` 时还每次都 `make` 候选切片并填满
（1024 池 29,760 B / 9 allocs）。`getHTTPClient` 的 `d.mu` 把这条 O(N) 路径串行化，池越大越慢。

## 第一阶段改动（已完成）

`transport/internet/splithttp/mux.go`：

- `XmuxManager` 增加 `next` 游标。健康池从游标处取第一个可用候选就返回，常见路径 O(1)；移除全局
  `math/rand/v2` 选择。
- 新增 `isXmuxClientUsable`：先做最廉价字段判断，仅在 `UnreusableAt` 非零时调用 `time.Now()`，
  最后才调用 `XmuxConn.IsClosed()`，避免旧实现每个候选都做接口调用和原子读。
- 新增 `removeXmuxClient`：按单个候选惰性淘汰并原地压缩切片（尾指针置 nil，无新分配），随后从
  新切片继续探测；不再每轮构造候选 slice。
- 语义保持：`maxConnections` 未满仍立即新建；`maxConcurrency` 满时仍新建（或无 create 时返回 nil）；
  `leftUsage`/`LeftRequests`/`UnreusableAt`/`NotUsed`/`maybeClose` 的计数与关闭行为不变；轮询选择
  替代随机选择，只影响调度均匀性，不影响协议或配置。

## 第一阶段结果（修改后）

| 基准 | 中位 ns/op | 提升 |
|---|---:|---:|
| `BenchmarkXmuxGetClientDefault` | 4.80 | 1.71× |
| `BenchmarkXmuxGetClientPool1024` | 4.64 | 465× |
| `BenchmarkXmuxGetClientPool1024Concurrency1` | 4.60 | 1752× |
| `BenchmarkXmuxGetClientPool1024Lifecycle` | 10.55 | 787× |

修改后 `BenchmarkXmuxGetClientPoolSize` 与池大小无关（16/64/256/1024 都约 4.63~4.69 ns/op，
0 allocs），消除了原来的 O(N) 扫描和候选切片分配。**主基准 `Pool1024Concurrency1` 已超过
100×，1024 池两个常用场景也超过 100×；默认单连接无退化。**

## 验证

```text
go build ./...
go test -count=1 -run 'Test(Xmux|MaxConnections|CMaxReuseTimes|MaxConcurrency|Default|GetExistingXmuxClient)' ./transport/internet/splithttp
go test -race -count=1 -run 'Test(Xmux|MaxConnections|CMaxReuseTimes|MaxConcurrency|Default|GetExistingXmuxClient)' ./transport/internet/splithttp
go test -count=1 ./transport/internet/splithttp
```

以上均通过（新增 `TestXmuxLazyEviction`、`TestXmuxRoundRobinDoesNotStarveLargePool`）。
完整 `go test -race ./transport/internet/splithttp` 仍触发基线上同样存在的两个外部测试数据竞争
（`Test_ListenXHAndDial_TLS` 的 tls config.go:256 与 `Test_ListenXHAndDial_QUIC` 的
splithttp_test.go:311），未涉及 mux.go，且用同一命令在 912385fb 基线复现。下一步：`d.mu`
并发获取和 XHTTP 端到端基准（端到端数字不能从本表外推）。
