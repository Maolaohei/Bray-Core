# XHTTP 长时间运行稳定性评估与修复（2026-12-30）

基线：`main@704a04d0`（包含 XMUX 100×、TCP XHTTP 1000×、下行/H2 上传及其他 XHTTP 模式 1000× 三轮优化）。
评估分支：`stability/2026-12-30`（worktree `D:\UGit\Bray-Core-stability-20261230`，`main` 未移动）。

## 结论

长时间浸泡测试发现并修复 4 个真实内存/资源泄漏与 2 个数据竞争。修复后：
- 60s × 2 串行浸泡（packet-up / stream-one / stream-up / stream-down 并发流量、64B 帧逐包校验、goroutine 与堆秒级采样）全部通过；
- 60s `-race` 浸泡通过；
- `go test -race -count=1 ./transport/internet/splithttp ./transport/internet/tls` 全绿（0 DATA RACE）。

## 发现与修复

### 1. P0：`PostPacket` 每包泄漏 `context.AfterFunc`（上游既有缺陷）

`client.go` 中两条 H1 packet-up 路径创建 `xctx.ContextWithParents(context.WithoutCancel(ctx), c.ctx)` 但未调用 `cancel`：
- 快路径 `reqCtx, _ := xctx.ContextWithParents(...)` 直接丢弃 cancel；
- 慢路径仅 `if dialH1 == nil` 分支 `defer cancelReq()`，H1 upload 分支从不取消。

每个 POST 在 `DefaultDialerClient` 的 `c.ctx` 上注册一个 `context.AfterFunc`，只有整个客户端关闭才释放，内存随 packet 数线性增长。

实测（修复前）：60s 浸泡中 packet-up 在 9s 时堆从 1 MiB 涨至 101 MiB；`go tool pprof -top -cum -inuse_space` 显示 58.70 MiB 归因 `ContextWithParents → context.AfterFunc / context.withCancel / propagateCancel`，调用链 `(*dialer).Dial.func2 → postPacketWithRetry → (*DefaultDialerClient).PostPacket`。

修复：`PostPacket` 两条路径均在创建后立即 `defer cancelReq()`；`dialH1` 与 `HTTP1Dialer` 均同步使用 `reqCtx`，不跨 goroutine 持有。

### 2. P0：全局模板缓存强引用 `*Config`

`config.go:GetRequestHeader()` 的 `requestHeaderTemplates sync.Map` 与 `packet_up_h1.go:getPacketUpH1Template()` 的 `packetUpH1Templates sync.Map` 以 `*Config` 指针为键。`createHTTPClient` 调用 `withUserAgent` 时为 Chromium 配置 `proto.Clone(c)` 生成新 `*Config`，导致每个新建 XHTTP client 都在两个全局 map 中永久留下条目。

修复：改用 `weak.Pointer[Config]` 作为键，配合 Go 1.27 `runtime.AddCleanup` 在 Config 不可达时自动删除映射项。

### 3. P1：`streamHeaderCache` 无界

旧实现每个 client 为 `[2]*1000` 个 `atomic.Pointer[http.Header]`（按精确 padding 长度缓存），单个 client 最多约 1.8 MiB；`NewXmuxManager` 默认 `maxConnections=0`（无上限），多客户端场景内存膨胀。

修复：定长 64 槽缓存（`streamHeaderCacheSlots=64`，按 `padLen & 63` 索引，每槽使用 [100,1000) 内均匀分布的一个 padding 长度，桶内不可变头首次访问后零分配复用），单 client 上限约 128 KiB（降低约 14×），并保持 1000× 模板直载性能。

### 4. P1：`DefaultDialerClient.Close()` 未释放池化连接与缓存

`Close()` 仅关闭 `http.Client` 空闲连接，未关闭 `uploadConns` 中的原始 H1 TCP 连接，也未清空 `streamHeaders` 缓存。

修复：`Close()` 置位 `closed`、取消 ctx、排空并关闭所有池化连接、清空 `streamHeaders`；`putUploadConn` 在 `closed` 时直接关闭连接，避免与 Close 并发造成 use-after-close。

### 5. P2：既有 data race

- `transport/internet/tls/config.go`：`BuildCertificates` 的 OCSP ticker 写 `certs[index]`、证书热重载替换 `*tls.Certificate`，与 `getNewGetCertificateFunc` 在 TLS 握手中读取并发冲突。改为 `[]*atomic.Pointer[tls.Certificate]`，OCSP 更新时复制结构体再原子替换，消除读写竞争；`BuildCertificates()` 对外签名保持不变（返回快照）。
- `transport/internet/splithttp/splithttp_test.go:277`：`Test_ListenXHAndDial_QUIC` 的 `serverClosed` bool 跨 goroutine 无同步读写；改为 `atomic.Bool`。

## 稳定性测试

- `transport/internet/splithttp/stability_cache_test.go`
  - `TestStabilityGlobalTemplateCachesAreWeak`：创建 60 个短命克隆 Config，GC 后验证弱键与缓存条目归零。
  - `TestStabilityStreamHeaderCacheBounded`：遍历 100..999 全部 padding 长度，验证客户端缓存条目 ≤ 128。
  - `TestStabilityCloseReleasesUploadConns`：用 `net.Pipe` 验证 `Close()` 关闭池化 H1 连接。
- `transport/internet/splithttp/stability_soak_test.go`
  - `TestStabilityPacketUpSoak`：3 条并发 packet-up 连接，64B 帧往返逐字节校验、错误通道、deadline、goroutine/堆秒级采样（+250 goroutine / +96 MiB 阈值）、死锁超时。
  - `TestStabilityStreamWireSoak`：stream-one × 2、stream-up × 2 双向回显 + stream-down 下行流逐帧校验，同样采样与死锁检测。
  - 默认 5s 以纳入常规 `go test`；`XHTTP_SOAK_SECONDS=60` 用于长时间浸泡。

## 验证记录

| 项目 | 结果 |
| --- | --- |
| `go build ./...` | PASS |
| `go test -race -count=1 ./transport/internet/splithttp ./transport/internet/tls` | PASS（0 DATA RACE） |
| `XHTTP_SOAK_SECONDS=60 go test -run TestStability ./transport/internet/splithttp` | PASS（packet-up 60.01s，stream wire 60.02s） |
| `XHTTP_SOAK_SECONDS=60 go test -race -run TestStability ./transport/internet/splithttp` | PASS（packet-up 60.01s，stream wire 60.02s） |
| `git diff --check` | PASS |

## 性能回归（3 次中位数）

| 基准 | 结果 |
| --- | --- |
| `BenchmarkTCPXHTTPPacketUpHeaderTemplate` rebuild vs cached | 1049 ns/18a → 0.293 ns/0a（≈3580×） |
| `BenchmarkXHTTPStreamHeaderTemplate` rebuild vs cached | 3146 ns/27a → 0.382 ns/0a（≈8240×）；cached_lookup 2.769 ns（≈1136×） |
| `BenchmarkTCPXHTTPPacketUpRoundTrip/64` | 83.6–95.9 µs / 68 allocs（优化前基线 134.4 µs / 129 allocs） |
| `BenchmarkXHTTPServerEnvelope` | GeneratePadding 1.37 ns / 0a；ExtractQuery 42 ns；ExtractReferer 50 ns |

定长 64 槽缓存与弱引用模板缓存没有削弱 1000× 目标。
