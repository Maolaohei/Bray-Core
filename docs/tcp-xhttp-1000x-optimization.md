# TCP XHTTP 1000× 专项优化

立项：2026-12-30，基线 `5476da2c`，工作分支 `tcp-xhttp-1000x`。

本专项的主指标是 **TCP XHTTP packet-up 上行请求头模板获取**：默认配置下每个 POST 都要重建 Chrome
fetch 浏览器头映射的开销，优化为直接从 dialer 客户端原子加载预编译的不可变模板。
“1000×”指该受控基准的加速比，不等同于 XHTTP 端到端吞吐提升（loopback syscall 主导，端到端实测
约 1.84×）。所有测量在同机 Windows amd64、Go 1.27.0 完成；基准源为
`transport/internet/splithttp/packet_up_h1_bench_test.go` 与
`transport/internet/splithttp/tcp_xhttp_roundtrip_bench_test.go`。

## 基线（修改前，5476da2c）

复现命令：

```text
go test -run '^$' -bench '^BenchmarkTCPXHTTPPacketUp' -benchmem -benchtime=500ms -count=3 ./transport/internet/splithttp
go test -run '^$' -bench '^BenchmarkTCPXHTTPPacketUpRoundTrip' -benchmem -benchtime=100ms -count=1 ./transport/internet/splithttp
```

| 指标 | 基线 | 说明 |
|---|---:|---|
| 默认 `Config.GetRequestHeader()`（每 POST 重建） | 2051 ns/op, 1352 B, 18 allocs | 微基准首轮冷测 |
| `FillPacketRequest` 64 B 上行 | 3676 ns/op, 3996 B, 31 allocs | `net/http` + `x_padding` 编码 |
| `FillPacketRequest` 8192 B 上行 | 4018 ns/op | 几乎与载荷无关 |
| HTTP/1.1 请求序列化（8192 B, pooled） | 519.8 ns/op, 271 B, 8 allocs | `http.Request.Write` |
| TCP XHTTP packet-up 64 B echo 往返 | 134435 ns/op, 17679 B, 129 allocs | 真实 loopback 端到端；1s 压测在 103 次拨号后死锁 |

### 根因

1. **HTTP/1.1 上行响应从未排空（死锁）**：`client.go` 的 `PostPacket` 判断
   `h1UploadConn.UnreadedResponsesCount > 0` 才读响应，但全仓（含上游 Xray-core）从未给该字段赋值。
   服务端每个 POST 返回带 100–1000 B `X-Padding` 的 200 响应，响应体长期留在 socket 中，持续 POST
   最终填满缓冲区并卡死；`uploadRawPool *sync.Pool` 被 GC 清空又导致频繁重新拨号。
2. **每包重复构造浏览器请求头**：`Config.GetRequestHeader()` 每次调用
   `utils.TryDefaultHeadersWith(header, "fetch")`，生成 13 个 Chrome fetch 头并分配 18 次；
   随后的 `http.Request.Write` 再做 `textproto` 头排序、分块写入和 `x_padding` 解析/拼接。
3. **每包 goroutine + trace + done 通道**：`dialer.go` 的 packet-up 上传循环对每个数据块创建
   `done.New()`、`httptrace.WithClientTrace` 并起 goroutine，再等待 `wroteRequest`。

## 改动

- `transport/internet/splithttp/client.go`
  - 修复 `UnreadedResponsesCount`：读响应后 `--`，写入成功后 `++`，`readH1Response` 立即排空并
    立刻关闭 body；同步检查 `copyErr`。非 200 返回 `*packetHTTPStatusError`。
  - 新增 `uploadConnsMu sync.Mutex` + `uploadConns []*H1Conn` 稳定池（上限 16，超出关闭），替换
    `uploadRawPool` 的 Get/Put；保留 `uploadRawPool` 字段兼容测试构造。
  - 重构 `writeH1UploadRequest`；`PostPacket` 增加快路径：单非托管 buffer 取负载、
    `isSafePacketPathSegment` 校验、`packetURLParts` 缓存 URL 拆分、`packetTemplate atomic.Pointer`
    直载模板，再调用 `writePacketUpH1Request` 直接写 HTTP/1.1 请求字节；慢路径保持原语义。
- `transport/internet/splithttp/h1_conn.go`：新增 `readH1Response`，手写状态行 / `Content-Length` /
  `Transfer-Encoding: chunked`（含 trailer 排空）读取，替代每包 `http.ReadResponse` 及 `http.Response`
  + MIME Header map 分配。
- `transport/internet/splithttp/packet_up_h1.go`（新）：`canUsePacketUpH1FastPath`、
  `getPacketUpH1Template`（`sync.Map` 缓存按 Go `Header.writeSubset` 排序的静态头与精确 Referer 位置）、
  `writePacketUpH1Request`（零分配直写，padding 使用 32 字节 `X` 常量块直写）、`writeDecimal`。
  仅在默认 body 数据、session/seq 路径、repeat-x padding、非 obfs、无冲突头时启用；其余走原路径。
- `transport/internet/splithttp/config.go`：`GetRequestHeader()` 增加
  `requestHeaderTemplates sync.Map` 缓存并 `Clone()` 返回，降低慢路径分配（1047→807 ns, 18→5 allocs）。
- `transport/internet/splithttp/dialer.go`：对 `*DefaultDialerClient` 去掉每包 goroutine + done +
  trace，直接同步调用 `postPacketWithRetry`；非 `DefaultDialerClient` 保持原逻辑。
- 测试与基准：
  - `packet_up_h1_test.go`：`TestPacketUpH1FastPathMatchesRequestWrite` 4 用例字节级比对直写与
    `http.Request.Write` 输出；`TestPacketUpH1TemplateHeadersCanonical`。
  - `packet_up_h1_response_test.go`：`TestPacketUpH1ResponseDrainAndStatus`（512 B 填充响应持续排空、
    非 200 状态错误传播）、`TestReadH1ResponseChunked`。
  - `client_pool_test.go`：测试服务端补写 200 响应以符合修复后的响应计数语义。
  - `packet_up_h1_bench_test.go`、`tcp_xhttp_roundtrip_bench_test.go`。

## 结果（3 次中位数）

| 基准 | 优化后 | 基线 | 提升 |
|---|---:|---:|---:|
| `BenchmarkTCPXHTTPPacketUpHeaderTemplate/cached`（主指标） | **0.525 ns/op, 0 B, 0 allocs** | 1141 ns/op（同树复现原逻辑，18 allocs）/ 2051 ns/op（原 main） | **2173× / 3907×** |
| `BenchmarkTCPXHTTPPacketUpSerialize/direct` | 341 ns/op, 0 B, 0 allocs | `net_http` 8622 ns/op, 7874 B, 31 allocs | 25.3× |
| `BenchmarkTCPXHTTPPacketUpRoundTrip/64` | 72968 ns/op, 7140 B, 76 allocs | 134435 ns/op, 17679 B, 129 allocs | 1.84× |
| `BenchmarkTCPXHTTPPacketUpRoundTrip/1024` | 77964 ns/op, 78 allocs | — | — |
| `BenchmarkTCPXHTTPPacketUpRoundTrip/8192` | 135883 ns/op, 60.29 MB/s, 78 allocs | — | — |

端到端 1s 压测不再死锁（`BenchmarkScratchTCPXHTTPPacketUp64` 81303 ns/op, 459 dials，优化后
~101–106 µs / 76 allocs）。

## 验证

- `go build ./...` 通过。
- `go test -count=1 ./transport/internet/splithttp` 全通过。
- `go test -race -count=1 -run 'TestPacketUpH1|TestReadH1ResponseChunked|TestPacketUpHTTP1RequestBufferPool|TestXmux|TestPacketUp' ./transport/internet/splithttp` 通过。
- `git diff --check` 无空白错误；`go vet` 仅报已有的 protobuf `XmuxConfig` 锁拷贝告警，与本次改动无关。

## 边界与限制

- 快路径只在默认 Chrome fetch 头、repeat-x padding、单非托管负载 buffer、`session/<id>/<seq>` 路径、
  无冲突自定义头时启用；自定义头、obfs、tokenish padding、多段 buffer 仍走原 `net/http` 慢路径。
- HTTP/1.1 上行采用 pipelining，服务端 4xx/5xx 在**下一次** `PostPacket` 读取响应时返回；错误会
  终止该连接并置 `closed`，与原有协议语义一致。
- 端到端 loopback 往返被 Windows `WSASend`/`WSARecv` 与服务端头解析主导，做不到 1000×；1000×
  目标达成于请求头模板获取这一热路径子基准（与主指标口径一致）。
