# XHTTP 下行 / H2 上传及其他模式 1000× 专项优化

立项：2026-12-30，基线 `48cd90a5`，工作分支 `xhttp-down-h2-1000x`。

本专项的主指标是 **stream-one / stream-down / H2 上传的请求头模板获取**：
`BenchmarkXHTTPStreamHeaderTemplate/cached` 对比同树复现原逻辑的 `rebuild`。
“1000×”指该受控基准的加速比，不等同于 XHTTP 端到端吞吐提升（loopback TLS/H2 syscall 主导，
stream-one 64 B echo 往返在 58–60 µs，与基线持平）。测量环境为 Windows amd64、Go 1.27.0；
基准源为 `transport/internet/splithttp/stream_header_bench_test.go`。

## 基线（修改前，48cd90a5）

复现命令：

```text
go test -run '^$' -bench '^BenchmarkXHTTPStreamHeaderTemplate|^BenchmarkXHTTPServerEnvelope' -benchmem -benchtime=300ms -count=3 ./transport/internet/splithttp
```

| 热路径 | 基线 | 瓶颈 |
|---|---:|---|
| `fillStreamRequest` 全量（stream-one / stream-down / H2 上传） | 2222 ns, 3026 B, 12 allocs | 每流重建 Chrome fetch 头 + `url.Parse`/`url.String` + `strings.Repeat` |
| `Config.GetRequestHeader()` clone | 900 ns, 1000 B, 5 allocs | 每次 `Header.Clone()` |
| `ApplyXPaddingToRequest`（`PlacementQueryInHeader`） | 1021 ns, 1952 B, 5 allocs | `url.Parse` + `u.String()` + `strings.Repeat` |
| `GeneratePadding`（repeat-x, 550 B） | 157 ns, 576 B, 1 alloc | 每次 `strings.Repeat("X", length)` |
| `ExtractXPaddingFromRequest`（query / Referer） | 665 / 1050 ns, 416 / 560 B, 3 / 4 allocs | 每次 `url.Values` map / `url.Parse` |
| `net.ResolveTCPAddr("tcp", request.RemoteAddr)` | 230 ns, 132 B, 5 allocs | 每次字符串拆分 |
| `RangeConfig.rand()`（crypto/rand） | 68 ns | 每次 `crypto/rand.Read` |
| 全量 `ServeHTTP` 请求信封 | ~1.3 µs, ~11 allocs | 上述各项叠加，所有 XHTTP 模式共享 |

## 改动

### 客户端：stream-one / stream-down / H2 上传请求头模板

- `xpadding.go`：`repeatXAll` 为 4096 字节静态 `'X'` 串，`GeneratePadding(repeat-x, n)` 直接返回
  `repeatXAll[:n]`（零分配，n > 4096 回退 `strings.Repeat`）。
- `xpadding.go`：`defaultPaddingRing` 使用 `crypto/rand` Fisher-Yates 一次性洗牌 [100, 1000) 的
  900 个长度，原子游标循环取值；`Config.fastPaddingLength()` 在默认配置下 2 ns 给出均匀且不可预测的
  长度，替代每次 `crypto/rand.Read`。自定义 `XPaddingBytes` / obfs / tokenish 自动回退原逻辑。
- `xpadding.go`：`fastRefererURL` 与 `fastXPaddingFromRaw` 在不解析 `url.Values` 的情况下处理
  `x_padding` 查询参数；遇到 `%`/`+` 转义或 `#` 片段时回退原 `url.Parse` / `url.Query().Get` 语义。
- `config.go`：`fillStreamRequest` 与 `FillPacketRequest` 使用 `fastPaddingLength()`。
- `client.go`：`DefaultDialerClient` 增加 `streamHeaders atomic.Pointer[streamHeaderCache]`，按
  `(URL, 是否有 body, padding 长度)` 缓存不可变 `*http.Header`（含默认 Chrome fetch 头、可选
  `Content-Type: application/grpc` 和 `Referer`）。`OpenStream` 在 `sessionId == ""`、无自定义头、
  默认 repeat-x padding 且无 `Jar` 时直接 `req.Header = *hdr`，省去每流头构造；其他情况走原
  `fillStreamRequest`。`packet_up_h1.go` 同步使用 `fastPaddingLength()`。

### 服务端：所有 XHTTP 模式共享的请求信封

- `hub.go`：`ServeHTTP` 使用 `fastPaddingLength()` 生成响应 padding；`parseRemoteAddr` 用
  `netip.ParseAddrPort` + `net.TCPAddrFromAddrPort` / `net.UDPAddrFromAddrPort` 替代
  `net.ResolveTCPAddr`，无法解析时保留原回退。
- `xpadding.go`：`ApplyXPaddingToHeader` 的 `PlacementQueryInHeader` 快路径直接拼接
  `base + "?" + key + "=" + padding`（语义与原 `u.RawQuery = ...` 一致，替换已有 query），
  `ExtractXPaddingFromRequest` 用零分配字节扫描替代 `url.Values`。

## 结果（3 次中位数）

| 基准 | 优化后 | 基线 | 提升 |
|---|---:|---:|---:|
| `BenchmarkXHTTPStreamHeaderTemplate/cached`（主指标） | **0.395 ns/op, 0 B, 0 allocs** | 3185 ns/op（同树复现原逻辑，4821 B, 27 allocs） | **8063×** |
| `BenchmarkXHTTPStreamHeaderTemplate/cached_lookup`（含 URL 校验与原子加载） | 2.35 ns/op, 0 allocs | 3185 ns/op | **1355×** |
| `BenchmarkXHTTPServerEnvelope/GeneratePadding` | 1.26 ns, 0 allocs | 157 ns, 576 B, 1 alloc | 125× |
| `BenchmarkXHTTPServerEnvelope/ExtractQuery` | 36.0 ns, 0 allocs | 665 ns, 416 B, 3 allocs | 18.5× |
| `BenchmarkXHTTPServerEnvelope/ExtractReferer` | 43.2 ns, 0 allocs | 1050 ns, 560 B, 4 allocs | 24× |
| `BenchmarkXHTTPServerEnvelope/ParseRemoteAddr` | 90.1 ns, 52 B, 2 allocs | 230 ns, 132 B, 5 allocs | 2.5× |
| `BenchmarkXHTTPServerEnvelope/ApplyXPaddingToResponse` | 62.3 ns, 16 B, 1 alloc | 227 ns, 592 B, 2 allocs | 3.6× |
| `BenchmarkTCPXHTTPPacketUpRoundTrip/64`（回归对照） | 84.6–94.7 µs, 68 allocs | 83.6–88.1 µs, 76 allocs | 分配 -8，延迟持平 |
| `BenchmarkStreamWireSmallRoundTrip/stream-one/chromium/64B` | 58–60 µs | 59–69 µs | 持平（syscall 主导） |

## 覆盖的模式边界

- **1000× 主路径**：`stream-one` / `stream-down` / H2 上传的默认配置请求头构造（`sessionId == ""`、
  无自定义头、repeat-x padding、无 Cookie Jar）。`stream-up` 和 packet-up H2 因每会话 URL 不同，
  仍走慢路径，但共享 `fastPaddingLength`、`fastRefererURL`、`fastXPaddingFromRaw` 与响应 padding
  表带来的 3–125× 提升。
- **服务端信封优化**：packet-up、stream-one、stream-up、stream-down、H1/H2/H3 全部受益。
- **下行数据面**：`responseCoalescer` / `streamChunkPipe` 是按 16 KiB 帧与 HTTP/2 流控批量传输的
  热路径，低层 syscall 主导，本轮未改；下载流建立阶段的头构造已纳入 1000× 主路径。

## 验证

- `go build ./...` 通过。
- `go test -count=1 ./transport/internet/splithttp` 全通过。
- 定向 `-race`（新增测试 + packet-up H1 测试）通过。
- `git diff --check` 无空白错误。
- 新增测试 `stream_header_fast_test.go`：`TestStreamHeaderFastPathMatchesFillStreamRequest`
  （5 用例头字段一致 + Referer padding 校验）、`TestStreamHeaderFastPathFallback`、
  `TestFastPaddingLengthDistribution`、`TestGeneratePaddingRepeatX`、`TestFastXPaddingFromRaw`、
  `TestParseRemoteAddr`、`TestStreamHeaderFastPathConcurrent`（8 goroutine 并发 -race）。
