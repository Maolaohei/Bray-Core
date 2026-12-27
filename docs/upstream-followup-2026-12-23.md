# 上游跟进评估（2026-12-23）

> 状态：本文记录 2026-12-23 的评估基线。2026-12-28 的同步结果见 [upstream-followup-2026-12-28.md](upstream-followup-2026-12-28.md)。

## 1. 基线与结论

- 本地：`main@ed1d37bf`（tag `2026.12.22`），未提交改动。
- 上游：`XTLS/Xray-core@cb0b20ee`（`v26.12.22`）；共同基点为 `88227214`。
- 已移植到本地工作区并暂存（未 commit）：`#7661`、`#7618`、`#7528`、`#7692`、`#7721`、`#7725`，16 个文件，`+208/-90`。
- `#7613`、`#7674` 已在隔离 worktree 中与上述六项一起做过编译和测试原型；**未写入本地 `main` 工作区**。
- 建议采用顺序：先收 `#7613` 的 h2 客户端与 `h2Params`/ALPN 能力；`#7674` 的 Chromium 指纹默认值应可配置并按 TLS 指纹选择，而不是对所有 XHTTP 连接无条件启用。

## 2. 六项已移植改动

| PR | 上游提交 | 内容 | 对 Bray-Core 的影响 |
|---|---|---|---|
| #7661 | `881d5abd` | 新增 `tls.ChromeClient`，去掉 `UConn.SuppressCloseNotify`/`GeneraticUClient`，DoH、geodata、gRPC、TLS ping、ECH 统一走该入口；`UConn.Close` 直接关闭底层连接，握手受 30s 超时约束；uTLS 配置关闭动态记录分片 | 影响所有使用 uTLS 的客户端路径；普通 `tls.Client` 与 REALITY 旧 UConn 路径保留原行为 |
| #7618 | `0a6b25fb` | TUN 直接丢弃目的为组播和 `255.255.255.255` 的流 | 避免为不可路由广播建立连接与会话 |
| #7528 | `0176bef6` | TUN `Handler` 新增 `FlowAdmission` 回调，在建立连接前拒绝 | Bray-Core 可通过回调做移动端并发/电量/流量准入 |
| #7692 | `d19d06ff` | VLESS Encryption 0-RTT 过期时间使用 `time.Now().Round(0)` 的墙钟 | 修正单调时钟参与过期计算的问题，三处 |
| #7721 | `a9f182b3` | Windows UDP listener 对 `WSAEMSGSIZE (10040)` 循环重试，不再直接报错 | 大包截断时读循环可继续，Windows 客户端受益 |
| #7725 | `d92b9efd` | Chrome/Firefox 版本号改为按两周发布推算；更新 Edge UA 中的 `Edg/` 标记 | 指纹版本跟随 2026 年发布节奏，不再写死旧版本 |

### 验证

- `go build ./...` 通过；`go vet` 相关包通过；`git diff --cached --check` 通过。
- 通过：`proxy/tun`（含新增准入、组播/广播用例）、`proxy`、`transport/internet`、`transport/internet/grpc`、`app/geodata`、`app/dns/fakedns`、`app/dns` 中本地用例、`transport/internet/tls -skip TestECH`。
- 环境相关失败，均非本次改动引入：
  - `transport/internet/tls TestECH`：访问 `https://cloudflare.com/cdn-cgi/trace` 被中止。
  - `app/dns TestDOHNameServer`：访问 `1.1.1.1` 超时。
  - `app/dns TestDNSScriptGeoIPFallback`：工作区缺少 `resources/geoip.dat`。

## 3. #7613 深入：独立 HTTP/2 客户端

上游提交 `58d5fcd6`，27 个文件，`+8992/-80`。

### 做了什么

1. 从 `golang.org/x/net v0.63.0` 抽出独立客户端到 `common/http2`，不再依赖 `x/net/http2.Transport` 的发送端实现；`go.mod` 中的 `x/net v0.65.0` 仍用于其他用途。
2. XHTTP 客户端按 `auto`/`2` 选择自研 HTTP/2 或原来的 HTTP/3；TLS 情况由首个连接的 ALPN 结果决定 h2 还是 h1，`OnProtocolChange` 通知上层切换。`reality` 仍固定走 h2，显式无 TLS 走 h1。
3. 修复 uTLS 显式 `NextProtocol=["http/1.1"]` 时仍可能实际协商出 h2、与旧的固定 h2 客户端不匹配的问题。其他 TLS 配置返回 `auto`，在服务端仅支持 h1 时可自动回退。
4. **客户端首次真正支持 `h2Params`**。此前只有服务端把 `H2Params` 解成 `http.HTTP2Config` 用于 `http.Server`；客户端完全忽略它。现在 `parseH2Params` 同时用于客户端构造，`h2Params` 的窗口、帧大小、头表设置可影响下载方向接收行为；服务端配置则继续影响上传方向接收行为。
5. 请求体 scratch buffer 上限从 `min(peerMaxFrame, ContentLength+1, 512KiB)` 收紧为：
   - 未知长度（`ContentLength == -1`）：`min(peerMaxFrame, 8KiB)`；
   - 已知长度：`min(peerMaxFrame, 128KiB) - 9`，若声明长度更小则为 `ContentLength+1`。
6. 新增 `ClientConfig`、`ALPNTransport`、HTTP/1.1 transport 工厂；`DefaultDialerClient` 去掉静态 `httpVersion` 字段，h1 原始连接池与 h2 共用 ALPN 决策。

### 内存效果（仅请求体 scratch，不含 TLS/帧缓冲）

设服务端通告的 `SETTINGS_MAX_FRAME_SIZE >= 512KiB`（Go 服务端默认上限为 1MiB），客户端同时有 32 个活跃的未知长度上传流：

| 实现 | 单流 scratch 上限 | 32 流合计 | 相对当前 |
|---|---:|---:|---:|
| 当前 `x/net v0.65.0` | 512 KiB | 16 MiB | 1× |
| #7613 | 8 KiB | 256 KiB | 降低 64× |
| #7613 + #7674 | 16,375 B（16 KiB − 9） | 524,000 B（约 512 KiB） | 降低约 32× |

补充：

- XHTTP `stream-up`/`stream-one` 使用 `io.Pipe`，请求体长度未知，正好命中上表。
- `packet-up` 放在 body 时由 `FillPacketRequest` 设置 `ContentLength`；小包通常只有 `ContentLength+1`，不会吃到 128KiB 上限。大块已知长度 body 的上限从 512KiB 降到约 128KiB（约 4×）。
- #7674 把未知长度上限从 8KiB 提到约 16KiB，是为了一次 DATA 加帧头正好填满一个 16KiB TLS record；比 #7613 多一倍，但相对当前仍是数量级收益。

## 4. #7674 深入：Chromium HTTP/2 行为

上游提交 `0d9a2f51`，23 个文件（含测试），`+1112/-66`。

### 做了什么

- 在 `common/http2` 增加 `Browser=Chromium` 模式：SETTINGS 顺序与取值、初始流窗口、连接窗口、`WINDOW_UPDATE` 节奏、priority、伪头/普通头顺序、`content-length`/`accept-encoding` 合并等向 Chromium 159 对齐。
- 默认值：头表 64KiB、流接收窗口 6MiB、连接接收窗口 15MiB、最大接收帧 16KiB、连接级 max header list 256KiB；连接窗口在数据到达时即归还（`refundOnArrival`），流窗口仍在应用读取数据时归还。
- 数据帧读取 scratch 从 #7613 的 8KiB 调整为 16,375B，并把缓冲池设为 `maxStreamBuffer` 的 1/2/4/8/16 倍区间。
- 默认客户端 `Browser` 仍为 Go；XHTTP 在 `transport/internet/splithttp/dialer.go` 直接填入 `Browser: http2.Chromium`。`h2Params` 显式设置的字段优先于 Chromium 默认值。
- 同批改动还接入 DoH、geodata 下载、HTTP 出站 h2、REALITY spider、ECH DoH 等；本分支不存在的 `xdns`、`xdrive` 部分可跳过。
- 降低了 WINDOW_UPDATE 帧数量：上游 PR 给出下载 30MB 时客户端发 27 次窗口更新，对比此前 3775 次、Chrome 为 20 次。

### 吞吐与 BDP 权衡

上游 PR 给出的实测（1Gbit/s、RTT 150ms）：

| 场景 | Go 默认 | Chromium 默认 |
|---|---:|---:|
| 单流下载 | 214 Mbit/s | 277 Mbit/s |
| 单连接 8 流合计 | 950 Mbit/s | 577 Mbit/s |

原因是流窗口 4→6MiB 提高单流上限，但连接窗口从 1GiB 降到 15MiB，8 流共享 15MiB 反而限制总吞吐。按 1Gbit/s × 150ms 计算 BDP 约 17.9MiB，15MiB 连接窗口低于该值。上游表示 `h2Params` 可覆盖这些窗口。本地未做真实公网吞吐复现，以上数字来自上游 PR 描述。

注意方向：客户端自己的窗口决定**下载**；服务端自己的 `h2Params` 决定**上传**。要同时优化上行和下行，两端都需要按各自角色配置，不能只改客户端。

### 内存与指纹风险

1. **慢读者内存上界变差**：Chromium 连接窗口 15MiB 若按读取归还，少量无人读取的流会占满连接窗口，阻塞其他流，因此上游在数据到达时立即归还连接窗口，只靠每流 6MiB 窗口限流。Go HTTP/2 服务端默认允许 250 个并发流，最坏可缓存 250×6MiB=1.5GiB；当前 Go 客户端的 1GiB 连接窗口反而是更硬的连接级上限。上游 PR 也明确提到该数值。
2. **显式连接窗口会关闭 `refundOnArrival`**：`setChromiumDefaults` 仅在未设置连接窗口时启用 Chromium 的 15MiB + 到达即归还；在 `h2Params` 中显式设置 `maxReceiveBufferPerConnection`（≥65535）后，它就是硬上限，不会被提前归还绕过。这是低内存场景最便宜的止血手段，但窗口值不再与 Chromium 完全一致。
3. **指纹只覆盖单一浏览器**：`dialer.go` 对所有 XHTTP h2 写死 `Browser: http2.Chromium`，即使 TLS 指纹是 Firefox、Safari 或其他 uTLS 配置。当前 `httpcommon.Browser` 实际只实现了 Go 和 Chromium 两种，Firefox 尚未实现；这会造成“TLS 是 Firefox、h2 像 Chrome”的新的不一致。
4. **仍非完整 Chrome**：`accept-encoding` 仍只有 gzip，Chrome 还带 br/zstd；Chromium 行为按 159 固化，后续版本变化需维护。由于 XHTTP 返回的是隧道字节流，直接加 br/zstd 可能影响解压语义，不能只改头字符串。
5. **测试覆盖偏窄**：`common/http2` 只有 `chromium_test.go` 12 个测试，覆盖 SETTINGS/priority/accept-encoding/窗口/缓冲，但没有原 `x/net/http2` 的完整客户端回归集（GOAWAY、RST、trailers、1xx、并发故障等）。

## 5. 隔离原型结果

在临时 worktree `D:/UGit/Bray-Core-eval`（detached `ed1d37bf`）上：

1. 先应用六项已移植补丁，再应用 `58d5fcd6`（#7613），解决 `splithttp/{config.go,dialer.go,hub.go}` 三处冲突：保留本地 `netmon`/HTTP1 超时/重试分支，丢弃仅上游使用的 `fmt` import，保留 `parseH2Params` 所需的 `encoding/json`。
2. 再应用 `0d9a2f51`（#7674），跳过本分支不存在的 `finalmask/xdns`、`xdrive`。仅两处冲突：
   - `common/http2/alpn.go`：`ClientConfig` 同时保留本地 `HTTP1ResponseHeaderTimeout` 与上游 `Browser` 字段。
   - `splithttp/dialer.go`：同一结构体字面量同时保留本地按 `netmon.Epoch()` 决定的响应头超时、`keepAlivePeriod` 逻辑与 `Browser: http2.Chromium`。
3. 首次跑包测试发现本地 `transport/internet/splithttp/mobile_internal_test.go:63` 仍给已删除的 `DefaultDialerClient.httpVersion` 赋值，测试编译失败。移除该字段赋值后：
   - `go build ./...` 通过；
   - `go test -count=1 ./common/http2/...` 通过（12 测试）；
   - `go test -count=1 ./transport/internet/splithttp -timeout 120s` 整套通过（8.5s），包括原有移动端稳定性/上传队列/配置默认值测试；
   - 五种集成模式 `Test_ListenXHAndDial`、`_TLS`、`_H2C`、`_Unix`、`_QUIC` 全通过；
   - `go test -run '^$'` 对 `app/dns`、`app/geodata`、`proxy/http`、`reality`、`tls`、`splithttp`、`common/http2` 的目标编译通过。
4. 本地 XHTTP 三个微基准的分配次数与之前一致：`GetRequestHeader` 416B/3 allocs，`ConfigDefaults` 与 `UploadQueueSequential` 0 alloc；新库主要收益在请求体缓冲与 H2 行为，不在这些 CPU 微基准。
5. 该 worktree 是临时原型，验收后移除；本地 `main` 从未被写入 #7613/#7674 的任何改动。

## 6. 进一步优化建议

按收益/风险排序。

### P0：先合 #7613 核心，而不是整套 #7674 默认值

- 获得 32 流 16MiB→256KiB 的 scratch 降幅、客户端 `h2Params` 生效、ALPN 正确回退、多流/移动端稳定性；不改变默认指纹取向。
- 保留本地 `netmon` 自适应空闲超时、HTTP/1 快速失败、packet-up 重试与上传队列优化；适配 `mobile_internal_test.go` 的 `httpVersion` 字段。
- 将 `h2Params` 校验提前到配置加载：当前只在拨号构造客户端时 `json.Unmarshal`，未知字段被静默忽略，写错键名到连接建立时才暴露。可在 `infra/conf/transport_method.go` 构造 XHTTP 配置处校验字段名与范围，并在日志中提示生效值。

### P0：`Browser` 改为自动跟随 TLS 指纹，并提供显式开关

- 新增本地策略（例如 XHTTP 配置 `h2Browser: "auto" | "chromium" | "golang"`）：
  - Chrome/Edge 系 uTLS 指纹、REALITY 默认（若采用 Chrome）→ `chromium`；
  - Firefox/Safari/非 Chrome 指纹或 `golang` 指纹 → `golang`（至少不再主动伪装成 Chromium）；
  - 后续为 Firefox 实现独立 SETTINGS/窗口/头顺序 profile 后再细分。
- 改动点在原型 `splithttp/dialer.go` 的 `Browser: http2.Chromium` 赋值，以及 `common/http2/httpcommon` 的 Browser 枚举/实现；默认值建议 `auto`，避免所有用户被一并改变。
- 这会直接消除“TLS Firefox + h2 Chromium”的错配，并保留未来扩展其他浏览器 h2 的接口。

### P1：用 `h2Params` 做两套官方预设；客户端/服务端各自配置

Chromium 默认适合“看起来像 Chrome”的单流/低并发桌面场景；高 BDP 多流和移动端省内存应允许预设覆盖。示意值（JSON 字段名大小写不敏感，按本仓库 `fillNetHTTPConfig`/`setChromiumDefaults` 实际范围校验；具体值需结合设备内存与链路实测）：

- 高 BDP / 多流优先：

```json
"h2Params": {
  "maxReceiveBufferPerConnection": 33554432,
  "maxReceiveBufferPerStream": 33554432,
  "maxReadFrameSize": 16384
}
```

  32MiB 连接/流窗口给 1Gbit/s×150ms 的 17.9MiB BDP 留出余量；由于显式连接窗口，按原型代码 `refundOnArrival` 为 false，接收缓存有硬上限 32MiB/连接。会改变 Chromium 默认窗口指纹，适合明确重视吞吐的自建场景。

- 移动端/省内存优先：

```json
"h2Params": {
  "maxReceiveBufferPerConnection": 8388608,
  "maxReceiveBufferPerStream": 2097152,
  "maxReadFrameSize": 16384
}
```

  连接级硬上限 8MiB、单流 2MiB，避免默认 Chromium 在慢读者下最坏 1.5GiB 的上界；150ms RTT 下单流理论上限约 112Mbit/s，移动端足够，同时显著降低内存和流量突发。可再按实测在 8–16MiB/2–4MiB 间调整。

- 若需要同时调整上传，服务端配置也要设置对应 `h2Params`；仅设置客户端只改善下载接收方向。
- 建议在本地配置文档明确：任何非 Chromium 数值都会改变 SETTINGS/WINDOW_UPDATE 指纹；要反指纹就不要混用这些预设。

### P1：为 Chromium 模式加“慢读者内存预算”，保留窗口指纹

比直接覆盖窗口更彻底的代码级优化：

- 在 `common/http2/transport.go` 的连接对象上累计未读数据字节（`processData` 收到数据时增加，`transportResponseBody.Read/Close` 消费或丢弃时减少）。
- 平时仍按 Chromium 的到达即归还节奏发送连接 WINDOW_UPDATE；当未读总量超过预算（例如移动端 16–32MiB、桌面 64MiB）时，暂缓归还连接额度，待应用读取或流关闭后补发。这样既避免“少量不读的流卡死其他流”，又给总缓存加上真正的连接级上界，同时正常路径的帧序列仍与 Chromium 一致。
- 需为额度暂缓/恢复补单测与慢读者 soak；这是上游也可受益的通用改进。

### P2：低内存模式下把 scratch 与指纹解耦

- #7674 的 16,375B 是为填满 TLS record；极端内存设备可提供内部选项 `maxStreamBuffer=8KiB`（即 #7613 原值），32 流再省 256KiB。代价是每个 DATA 只有约 8KiB，流量形状与 Chromium 有细微区别，默认保持 16KiB。

### P2：维护与验证债

- `common/http2` 固定在 `x/net v0.63.0` 快照，而仓库其他部分使用 `v0.65.0`；建议记录来源版本与本地补丁清单，定期对照 `x/net/http2` 的修复同步，避免两套实现长期漂移。
- 移植/补充 `x/net/http2` 通用客户端测试（GOAWAY、RST、trailers、1xx、连接池竞态、慢读流），并增加本地组合测试：uTLS Chrome + 仅 h1 服务端回退、`h2Params` 实际 SETTINGS 生效、32 流并发上传内存、慢读者带宽/内存。
- 若要采用 #7674 的完整价值，后续再补 Firefox h2 profile 与 Chrome 版本跟踪；不要把 Chromium 159 常量当作永久值。

### P2：数据面进一步微优化候选（先 profile 再决定）

- `packet-up` body 目前由 `FillPacketRequest` 复制进 `[]byte` 再包 `bytes.Reader`，自研 http2 又读入 scratch 再写帧；可在自研客户端为“已知长度、内存型 Reader”增加直写路径，省一次 payload 拷贝。收益取决于包大小和设备，需单独基准验证。

## 7. 推荐落地顺序

1. 评审并保留当前六项暂存改动；
2. 以临时原型为参考，单独移植 #7613 并对齐本地测试（保持 `h3` 分支和移动端优化）；
3. 加 `h2Browser:auto`、`h2Params` 早期校验与两套预设文档；
4. 将 #7674 作为可选 `chromium` profile 引入，先做 32 流/慢读者/高 RTT 实测，再决定是否切换默认；
5. 根据实测决定是否实现慢读者内存预算、scratch 可调及 packet-up 直写。

## 8. 本轮落地记录（批准后实施）

以上第 6/7 节保留为评估与建议原文；实际落地状态如下。

- **已移植**：先应用上游 `58d5fcd6`（#7613）和 `0d9a2f51`（#7674，排除 `finalmask/`、`xdrive/` 两个无关目录）。保留本地 H3 分支、Chrome 保活/非活跃超时、H1 响应头超时和移动端修复。
- **已实现配置层**：`h2Browser` 顶层字段及 `h2Params` 内的 `h2Browser`、`maxBufferedBytes` 扩展。`auto`（默认）根据 REALITY/优先的 TLS 指纹选择；Chrome、Edge、360、QQ 走 Chromium profile，Safari 等保持 Go profile；Firefox 后续已拆为独立 profile（第 10 节）。显式 `chromium`/`golang` 可覆盖。`h2Params` 在配置期校验标准字段类型/范围，拒绝未知或仅大小写重复的键；旧的仅含标准字段的 `h2Params` 原样保留。扩展键随原 `h2Params` 字节字段传输，不修改 protobuf schema；服务端标准 JSON 解码会忽略这些未知键。
- **已实现慢读者预算（P1）**：仅用于 `MaxBufferedBytes > 0` 且 Chromium 仍处于到达即归还（`refundOnArrival`）模式。预算含义是**每个连接的未读响应数据上界，包含对端初始连接窗口**；默认 `32 MiB`，`0` 取默认，`-1` 关闭。低于 Chromium 初始连接窗口 `15 MiB` 的取值无法缩小对端已获授的初始窗口，因此实际下界是 `max(15 MiB, 配置值)`。未读数据将触及预算时，停止提前归还连接额度；应用 `Read` 或 `Close` 释放缓冲后才补发。额度宽裕时仍按 Chromium 的到达即归还节奏和 hold 阈值运行。若显式设置 `MaxReceiveBufferPerConnection`，Chromium 使用用户硬连接窗口（不再到达即归还），此时由该硬上限负责，预算不再叠加。第 10 节进一步把预算压力下的小额更新合并，并增加可选的跨连接预退额度上限。
- **第 8 节实施时尚未做（后续已补齐，见第 9 节）**：独立来源/补丁记录、可调上传 scratch、packet-up 直写。默认全局 `h2Params` 窗口数值仍未修改，以免改变指纹。
- **验证**：`go build ./...` 通过；`go test -count=1 ./common/http2 ./infra/conf ./transport/internet/splithttp` 全套通过；预算测试覆盖 `1 MiB`（低于初始窗口）与 `24 MiB`（高于初始窗口、低于 32 MiB 总响应）两种背压、恢复；`go test -race` 跑预算测试通过。新增配置解析/归一化/指纹选择测试。未执行真实跨地域高 RTT 或长期内存 soak，不把合成测试当作线上收益结论。

## 9. 批准后的未做事项补齐

- **来源与本地补丁清单**：新增 [`common/http2/UPSTREAM.md`](../common/http2/UPSTREAM.md)，记录上游 #7613 `58d5fcd6`、#7674 `0d9a2f51` 的导入范围、刻意排除的目录、本地扩展与更新检查项；不引入独立 `go.mod`，根模块继续使用 `golang.org/x/net v0.65.0`。
- **可调上传 scratch**：`h2Params` 新增扩展键 `maxStreamBufferBytes`，选项为 `0`（保持 profile 默认）或 `1024..131072` 字节；默认不改变 Chromium 的未知长度 `16,375 B` 和已知长度最高 `128 KiB` 行为。显式正整数同时限制已知长度和未知长度请求体的读取 scratch。它只影响本地分配与上传 DATA 分片大小，不修改服务端通告或流控窗口。缓冲池改为按 2 的幂分级，避免配置为 `8 KiB` 时从默认 `16 KiB` 类别复用较大缓冲。XHTTP 配置示例：

```json
"h2Params": {
  "h2Browser": "chromium",
  "maxStreamBufferBytes": 8192
}
```

- **packet-up HTTP/2 直写**：新增只读内存请求体 `http2.NewMemoryBody`。XHTTP `FillPacketRequest` 仍将 `buf.MultiBuffer` 合并进一个自有 `[]byte`（保留 `GetBody` 重试语义），但 body 不再包非直写 `bytes.Reader`；自研 HTTP/2 客户端识别该 body 后，在流控额度允许的范围内直接把底层 `[]byte` 切片写入 DATA 帧并更新 END_STREAM/trailers，不再复制到 scratch。其他 Reader、HTTP/1、HTTP/3、browser dialer 仍可通过普通 `Read` 使用该 body；超长 body 报原有 `errReqBodyTooLong`。
- **直写测试**：覆盖 `0`、`1`、`100`、`16375`、`131063`、约 `1 MiB`、约 `8 MiB` 的上传（大包跨过 Chromium 单流窗口，验证流控续传）、trailer、超长拒绝和 `memoryBody` 的读取/推进。
- **本机微基准**：Windows、当前机器、回环 TLS HTTP/2、同一连接复用；`-benchtime=300ms -count=3`，包含整个客户端 RoundTrip 分配，不是纯拷贝基准，也不是公网吞吐预测。

| Body 大小 | 路径 | 耗时范围 | 基准 B/op、allocs/op（含同进程回环服务端） | 说明 |
| --- | --- | --- | --- | --- |
| 8 KiB | direct / scratch | 约 0.456–0.468 / 0.442–0.451 ms | 5.58–5.65 / 5.66–5.76 KB，70 / 73 allocs | 差异小，吞吐基本持平 |
| 64 KiB | direct / scratch | 约 1.001–1.052 / 1.047–1.070 ms | 5.74–6.11 / 6.38–7.10 KB，86 / 89 allocs | direct 减少少量分配，吞吐接近 |
| 1 MiB | direct / scratch | 约 10.1–10.3 / 14.4–17.0 ms | 19.8–22.9 / 30.4–45.2 KB，约 341 / 611 allocs | 本机大包收益最明显，仍属回环微基准 |

- **验证边界**：直写省除的是 `[]byte` 到 scratch 的拷贝；`FillPacketRequest` 首次将 `MultiBuffer` 聚合成连续 `[]byte` 的拷贝仍保留。未做真实网络 32 流并发、移动端或长期 soak，`packet-up` 在真实高 RTT/有损链路上的收益仍需目标设备基准和线上灰度确认。

## 10. 1–6 项推进结果（最终状态）

本节覆盖第 8/9 节中尚未完成的条目。工作区仍在 `main`，没有创建 commit。

### 10.1 packet-up：省去 MultiBuffer 聚合复制

- `common/buf/buffer.go` 增加只读的 `Buffer.IsUnmanaged()`；`FillPacketRequest` 在 `MultiBuffer` 仅含一个 unmanaged buffer 时直接使用其 `[]byte`，不调用 `make`/`Copy`，也不释放调用者内存。已拥有内存和需要合并的输入保持原路径。
- `GetBody` 仍基于同一段只读字节创建可重放的 `NewMemoryBody`；测试修改底层字节验证零拷贝可见性，并验证 `GetBody` 重放和 `ContentLength`。
- 边界：这一项去掉了 `FillPacketRequest` 的聚合复制；自研 HTTP/2 `Framer.WriteDataPadded` 仍把 DATA 片段 `append` 到帧写缓冲，所以不是端到端零拷贝。无 managed 输入额外收益的定量承诺。

### 10.2 预算压力下的 WINDOW_UPDATE 合并

- `releaseBufferedLocked(n, force)` 在预算压力下把可归还连接额度攒到 `bufferedWindowUpdateBatch = 64 KiB` 再发；流缓冲已读空、Read 返回错误、流 Close 时强制 flush，避免等不到阈值而停顿。正常预算宽松的 Chromium 路径仍按原 hold 阈值运行。
- `TestBufferedWindowUpdateBatching` 覆盖 8 KiB 连续 Read：前 7 次不产生连接更新，第 8 次合并发送 64 KiB，强制 flush 会把之后不足阈值的一次也立即归还。
- 未做 DATA 帧批量合写：会改变 DATA/TLS 记录节奏和浏览器流量形状；本机 1 MiB 上传 pprof 主要落在 `cgocall`/`WSASend`、`memmove`，没有证据支持以牺牲指纹形状换合帧。这里优化的是预算压力路径的控制帧与小块 TLS 写次数，尚无真实网络上的更新次数或时延统计。

### 10.3 Transport 级预退额度

- 新增 `Transport.MaxTotalPrepaidBytes`、`ClientConfig.MaxTotalPrepaidBytes` 及 `h2Params.maxTotalPrepaidBytes`（`0` 关闭总限额，正数生效，负数/非整数配置期拒绝）。它限制同一 Transport 所有连接合计“对端已收到但应用尚未读走”的预退响应字节额度；`MaxBufferedBytes` 仍是每连接未读上界。
- 各连接的初始连接窗口是协议已授予的底额，不记入这个总限额。因此准确上界是“各连接初始窗口 + 有限的预退额度（再加在途帧）”，不是整个进程 RSS 的硬上限；它也不会限制已经读取后再次到达的新数据。零值关闭是为避免升级后意外限速，要节省总失控内存需显式配置。
- 每连接新增 `maxPrepaidBytes/prepaidOutstanding`，Transport 用原子 CAS 预留额度；Read/Close 调用 `releasePrepaidLocked` 回收，连接出错或 readLoop 结束调用 `releaseConnectionBudgetLocked` 一次性归还余下额度，迟到的 body Close 不重复扣还。预算压力下仍通过 10.2 的批量窗口更新恢复。
- `TestTransportPrepaidBudgetAcrossConnections` 验证三连接的共享额度、其他连接读取后释放再分配、关闭连接归还余量及关闭后迟到释放不双扣。`TestChromiumConcurrentStreamsBudgetSoak` 在真实回环 TLS 连接上用 24 MiB 每连接预算、4 MiB 总预退额度、32 个各 1 MiB 的并发响应跑两轮，验证流控恢复和 `totalPrepaid` 最终回落为 0。

### 10.4 HTTP/1 packet-up 请求序列化缓冲池

- `DefaultDialerClient.uploadBufPool` 复用 `bytes.Buffer`；`PostPacket` 在真实 H1 上传路径取用、重置并序列化请求。辅助函数 `acquireUploadRequestBuffer`/`releaseUploadRequestBuffer` 只保留容量不超过 `128 KiB` 的缓冲，超大包序列化缓冲不长期驻留。
- `TestPacketUpHTTP1RequestBufferPool` 经真实 `PostPacket` 与 `net.Pipe` 连续发送两个小包和一个 200 KiB 大包，核对收到的字节完全一致；不依赖 `sync.Pool` 必定命中，因为运行时允许随时丢弃池项。
- 本机微基准仅测 `req.Write` 到内存缓冲的路径，不是整条 XHTTP 网络吞吐；一次 `-benchtime=1s -benchmem` 样例（`new` 为每次新建缓冲，`pooled` 为复用辅助函数）：

| 请求体 | new | pooled | 备注 |
| --- | --- | --- | --- |
| 8 KiB | 3,495 ns/op，10,089 B/op，10 allocs | 939 ns/op，270 B/op，8 allocs | 缓冲复用减少一次按请求分配与清零 |
| 64 KiB | 17,496 ns/op，76,240 B/op，10 allocs | 2,040 ns/op，270 B/op，8 allocs | 收益随需分配的请求体增大 |
| 1 MiB | 220,371 ns/op，1,069,168 B/op，13 allocs | 231,363 ns/op，1,069,939 B/op，14 allocs | 超过 128 KiB 不保留，pooled 列不再有复用收益 |

  这是单机单次数据，不应外推为端到端倍率；生产中 net/http 请求对象等仍会分配。

### 10.5 Firefox HTTP/2 profile

- `Browser` 增 `Firefox`；`h2Browser` 支持 `firefox`，`auto` 把 TLS/REALITY 的 Firefox 指纹映射到该 profile，Safari 等未知家族仍保留 Go 行为。显式值优先于自动选择。
- `common/http2/firefox.go`：初始 SETTINGS 及顺序为 HEADER_TABLE_SIZE=65536、ENABLE_PUSH=0、INITIAL_WINDOW_SIZE=131072、MAX_FRAME_SIZE=16384；连接级 WINDOW_UPDATE 增量 12,517,377 把连接窗口升至 12 MiB；每个新流在 HEADERS 后发增量 12,451,840 的流 WINDOW_UPDATE，使有效流窗口为 12 MiB。连接默认 12 MiB，显式较小窗口保留；显式较大流窗口仍先通告 128 KiB 再立即扩展到有效值。
- HEADERS 使用 Firefox 普通请求的 priority 字段（依赖流 0、权重 21，由 Gecko `SetPriority(PRIORITY_NORMAL)` 推导）；普通请求尝试采用 Firefox 风格伪头/常见头顺序，缺少显式 `te` 时补 `te: trailers`，并按可用 gzip 逻辑合并 Accept-Encoding。`firefox_test.go` 用明文帧检查 SETTINGS、两处窗口更新、HEADERS 优先级、命名顺序和 Accept-Encoding，另测默认/显式 TE，并覆盖窗口覆盖与往返；H2C DoH 选择测试也通过。
- 参考: `mozilla-firefox/firefox` commit `a7e2219c438f305ad65f3a031d2b8b63f5e55a9c` 的 `Http2Session.cpp`、`Http2Session.h`、`Http2StreamBase.cpp/.h`、`Http2Compression.cpp`、`StaticPrefList.yaml`、`xpcom/threads/nsISupportsPriority.idl`。
- **边界（不宣称完整浏览器指纹）**：仍使用 Go 的 HPACK 编码器和 `http.Header` 映射；无法恢复 Gecko 按页面/事务记录的原始普通头插入顺序，所以头顺序是确定性近似（导航、表单、图片等 Gecko 本来也有不同模板）。没有 Firefox 的 TLS ClientHello 样式、HTTP/3、优先级更新帧、推送/并发策略完整复刻，也不表示与线上某个 Firefox 版本的网络报文逐字节相同。它是防止 Firefox TLS 与 Chromium H2 明显错配的可选 profile。

### 10.6 并发 soak 与本机 profile 基准

- 新增 `common/http2/concurrency_test.go`：`TestChromiumConcurrentStreamsBudgetSoak` 用真实回环 TLS/HTTP2 服务端，32 流并发、两轮、每响应 1 MiB，校验每个流的字节、关闭与总预退归零；普通与 `-race` 均通过。这是短时并发回归，不替代长时间线上 soak。
- `BenchmarkHTTP2DownloadStreams`：Windows amd64、i5-13600KF、回环 TLS、同一连接复用、每响应 256 KiB，包含同进程服务端和每流 goroutine 成本；`-benchtime=500ms -count=1` 的样例：

| Profile | 1 流 | 8 流 | 32 流 |
| --- | --- | --- | --- |
| Go | 65.57 MB/s | 78.40 MB/s | 84.65 MB/s |
| Chromium | 209.25 MB/s | 269.63 MB/s | 321.03 MB/s |
| Firefox | 64.62 MB/s | 73.60 MB/s | 65.91 MB/s |

  这些是单次回环样例而非统计显著的跨网络对比。Chromium 的到达即退款与批量更新改善本机高并发吞吐；Firefox 近似仍采用 Go 的流控补充节奏，不能把本表解读为 Firefox 真机或远程网络性能。**尚未做真实跨地域/高 RTT/有损链路、移动端内存曲线或多小时 soak**；这些是上线灰度前的保留验证项，不能用回环数字代替。

### 10.7 最终校验

- `go build ./...` 通过。最终重跑 `go test -count=1 ./common/http2 ./infra/conf ./common/buf` 通过（分别约 4.1s / 0.1s / 0.4s）；随后单独运行 `go test -count=1 ./transport/internet/splithttp -timeout 120s` 整套通过（8.793s），覆盖本次新增的 H1 缓冲池、`h2Params` 解析和传输测试。
- **测试稳定性备注**：开发过程中多次重跑时，既有 `Test_UplinkHTTPMethodOptions` 的个别 TLS 子测试曾间歇失败（`tls: first record does not look like a TLS handshake`，随后上层报 `io: read/write on closed pipe`，定位到 `splithttp_test.go:576`）。单独运行 `tls/stream-one` 10 次、`tls` 父测试 2 次、整个父测试 3 次及最终整套均通过；本轮没有改动这个测试或证明其偶发时序根因，不把一次通过当作该 flake 已消除。它不计入本轮新增功能验证的通过率。
- `go test -race -count=1 ./common/http2 -run 'TestChromiumConcurrentStreamsBudgetSoak|TestChromiumBufferedBytesBudgetBoundsAndResumes|TestTransportPrepaidBudgetAcrossConnections|TestBufferedWindowUpdateBatching|TestFirefoxRoundTrip'` 通过；`go test -race -count=1 ./transport/internet/splithttp -run 'TestPacketUpHTTP1RequestBufferPool|TestDecodeH2Params|TestNormalizeH2Params|Test_FillPacketRequest|Test_ListenXHAndDial_H2C'` 通过。
- `go vet ./common/http2/... ./infra/conf` 通过；`go vet -copylocks=false ./transport/internet/splithttp/...` 通过。默认 vet 对 `splithttp` 报现有 `XmuxConfig` 按值复制 protobuf 内嵌锁的 `copylocks` 告警（`dialer.go:138/152`、`mux.go:51/53`、`mux_test.go`），不属于本轮新增选项代码，未借机改动旧 mux API。
- 相关包回归：`app/geodata`、`proxy/http`、`proxy/tun`、`transport/internet/grpc`、`transport/internet` 通过；新增回环测试 `TestDOHNameServerChromium`、`TestECHDNSQueryChromium` 通过。较宽 `app/dns`/`transport/internet/tls` 全套中旧测试 `TestDNSScriptGeoIPFallback` 缺 `resources/geoip.dat`、`TestDOHNameServer` 访问外网 DNS 超时、`TestECHDial` 访问 cloudflare 被本机网络拒绝，因此不能报“所有仓库外部网络测试全过”。这些失败与本次测试过滤出的本地行为验证分开记录。

## 11. stream-up / stream-one / 服务端下行：Chromium 尺寸帧原型

这是本地工作区原型，不是上游已实现的功能，也未创建 commit 或提交 PR。它把流式 XHTTP 的小块写入合并成接近 Chromium HTTP/2 上传/下行的大块，目标是补齐帧/TLS 记录尺寸这一项最显眼的差异；“全 Chrome 外观”仍是目标，不能把本节实测等同于完整浏览器指纹通过。

### 11.1 改了什么

- 新增 `transport/internet/splithttp/stream_coalesce.go`。出站 `streamBodyReader` 只包装客户端供 `net/http` 读取的流 body：从内存 pipe 收齐最多 16,375 字节再交给 HTTP/2 writer；已经收齐的字节不修改、没有填充垃圾数据。peer flow control / scratch 限额小于此值时仍遵循较小的可读长度；短于满块时最多等待 `500µs` 的静默窗口然后发送已有字节。它给标准库 writer 的仍是普通 `io.Reader`，没有伪造 Content-Length、TE、trailers 或响应状态。
- `dialer.go` / `client.go` 仅在解析后的 profile 为 `chromium`，且出站为 H2/auto 的 `stream-up` / `stream-one` 时启用，使用 `net.Pipe` 承载原有的双向连接语义；`maxStreamBufferBytes` 可为上传提供更小的 chunk 上限。未启用时保留原 `io.Pipe`。`packet-up` 的直写路径未改，H1/H3 不走这个合批器。
- `hub.go` 增加服务端显式 opt-in：只有监听配置解析为 `h2Browser: "chromium"` 的 TCP/HTTP2 XHTTP 路径才给 `httpServerConn` 挂 `responseCoalescer`，只作用于流式响应。小写入先合到 16,375 字节，满块立即同步写并 Flush；尾部最多保留 500µs 或到 `Close` 时刷出，写错会保存并返回，后续写入不继续伪装成功。普通默认 Go 服务端不自动启用，H3 不在本原型覆盖范围。
- 这两个 500µs 是工程上的尾块松弛上界参数，不是从 Chrome 导出的常量；连续大流可以立即填满，小包交互可能增加至多约该量级的等待（实际还受调度影响）。它服务于批量帧形状，尚未做公网延迟/吞吐调优。

### 11.2 过程内比较（不是公网吞吐表）

- `stream_coalesce_test.go` 覆盖源端 8,192 字节小写合为 16,375+尾块、静默 partial flush、deadline 重置、服务端满块立即刷/Close 刷尾、定时刷尾、ticker 重装、writer 错误透传、禁用时原路径不变；普通测试通过，选定 `-race` 通过。
- `TestChromiumStreamWirePrototype` 使用真实 TLS + `net/http` HTTP/2，经本地 TCP 代理读取实际 TLS record 外层长度（不是只看自研 Framer 的输入）。同一个 2 MiB 流式载荷分别测试 upload/download、stream-one/stream-up 和服务端选项开/关，对内容做 SHA-256/完整字节比对。
- 代表性一次采样：上传四种组合共记录到的满载数据记录均为 16,401 字节（明文 HTTP/2 DATA 总长 16,384 = 9 字节帧头 + 16,375 数据；最外层另加 TLS record 头 5 字节，wire 为 16,406）。服务端 opt-in 的两种流式下行也发送满载 16,401 字节记录（各 124 条满载，另有 TLS 启动/控制等较小记录）；对照的普通服务端下行是 254 条 8,218 字节满载记录。这里的 8,218 是 TLS 记录长度字段里的密文长度，不能与包含 TLS 头的 16,406 混为同一口径。
- 结论仅限尺寸/内容/流控回归：原型把流式热载荷从“每次约 8 KiB 一个 DATA/TLS 记录”推进到与现有 packet-up 相近的满记录边界，服务端流式下行同样覆盖。没有声明相对上游的真实网络百分比加速；TLS 握手、发送时刻和首尾小记录仍可被观察。尚未拿真实 Chrome、上游 xray 二进制或跨机器抓包做逐字节 golden 对照；上游 #7674 的公网记录是方向依据，不把它当成本地实现的验证结果。

### 11.3 启用示例与生效边界

客户端 XHTTP 设置解析后的 `h2Params` 中可显式写 `"h2Browser": "chromium"`（TLS 出站通常由 H2 选项触发 Chromium 对齐；为验证数据形状，最好固定 HTTP/2，避免协商成 H1/H3）。服务端同样在该入站 XHTTP 的 `h2Params` 显式指定 `"h2Browser": "chromium"` 才会批处理下行。现有 H2 选项解析仍是唯一的配置来源。

本原型覆盖 HTTP/2 stream body 的写缓冲与响应 Flush 节奏；不改变 uTLS ClientHello 的复用/协商选择、Go HTTP/2 的 SETTINGS/HPACK 编码细节、TLS 加密与 record padding、TCP pacing、代理前置握手或 H3。若使用外置 TLS/browser dialer，是否经过本机 H2 流 writer、实际 ALPN 与下层 TLS 的归属需要单独核对，不能只凭一个配置字段断言所有路径都呈 Chrome 外观。要称“完整 Chrome 外观”，还需真实参考抓包、TLS/H2 指纹回归和公网 RTT/丢包/移动端/长流验证。

### 11.4 本轮验证与已知限制

- 新单测普通/选定 race 通过。真实回环 wire 测试覆盖 8 个子测试，满载记录数量/内容校验通过；开发过程中复用既有 ALPN/TLS 回环测试脚手架时多次看到 `tls: first record does not look like a TLS handshake` / `io: read/write on closed pipe` 的间歇性传输失败，与旧 `Test_UplinkHTTPMethodOptions` flake 同类，固定 IPv4 目标、及时关闭 dialer/listener 后仍可重现。将测试证书配置 `OneTimeLoading` 可避开另一个已观察到的 OCSP 后台重载数据竞争。为不把与本原型无关的连接建立抖动计为帧断言失败，wire 测试仅在整次尝试遇到上述两种错误之一时重建全新连接重试，最多三次并明确记录重试日志；摘要、字节、记录数量、超时和流控错误均不重试。它是测试脚手架的受控重跑，不是对这些底层传输错误的修复或根因定论；普通分项压力运行仍可能观察到重试日志，不能宣称上游或全套 TLS 测试已无 flake。
- 原型最终校验：`go build ./...`、目标包 `go vet`（XHTTP 沿用旧 protobuf 复制告警的 `-copylocks=false` 口径）和暂存/未暂存 `git diff --check` 通过；`go test -count=1 ./common/http2 ./infra/conf ./common/buf ./transport/internet/splithttp -timeout 180s` 四个包通过（XHTTP 约 12.3 秒）；`go test -race -count=1 ./transport/internet/splithttp -run '^(TestStreamBodyReader|TestResponseCoalescer|TestPacketUpHTTP1RequestBufferPool|TestDecodeH2Params|TestNormalizeH2Params|Test_FillPacketRequest|Test_ListenXHAndDial_H2C)'` 通过。新增 wire 回归的普通分项重复 5 次退出成功；未对仓库全部平台/网络环境作稳定性保证。
- 本节是本地回环 TLS 原型与确定性记录尺寸回归，不是真实网络 soak、不是完整浏览器仿真，也没有以概率论“与 Chrome 无法区分”的统计结论。后续可再把延迟/吞吐、更多流并发、真实对照记录与上游接口对齐纳入验证。

## 12. 统一配置、最低成本外观补强、合批性能与稳定性

本节承接第 11 节，仍是当前工作区的本地改动，未创建 commit 或 PR。

### 12.1 TLS ClientHello 与 HTTP/2 profile 统一

- `ResolveH2Browser` 现在返回 `(http2.Browser, error)`。出站 `getHTTPClient` 在创建 XMUX、发起任何网络连接之前完成校验，失败返回 `inconsistent XHTTP TLS/HTTP2 profile`。`auto` 继续跟随实际生效的 ClientHello 家族；显式选择则必须与 TLS 家族一致，不再让显式字段悄悄覆盖 TLS。
- 具体规则：Chrome/Edge/360/QQ 系列和空指纹（dialer 的 uTLS 默认 Chrome）只接受 `auto` 或 `chromium`；Firefox 只接受 `auto` 或 `firefox`；显式 Go 指纹只接受 `auto` 或 `golang`。REALITY 存在时以 `realityConfig.Fingerprint` 为实际 ClientHello，未使用的 TLS 字段不参与。无法识别的 uTLS 名称与无 uTLS 映射的路径按实际使用的 crypto/tls 处理；没有 TLS 层的明文配置没有可冲突的 ClientHello，允许显式 H2 profile。
- Safari、iOS 等尚无匹配 H2 profile 的 uTLS 家族仍保留 `auto` 下的旧 Go H2 回退，但任何显式 `chromium`/`firefox`/`golang` 都在拨号前被拒绝。这解决“显式配置制造错配”，不把 Safari TLS + Go H2 宣称为真实 Safari 指纹。
- 配置示例：`securitySettings.fingerprint: "chrome"` 与 `h2Params.h2Browser: "chromium"`（或省略/`auto`）通过；改成 `"firefox"` 会立即失败并提示应选 `"chromium"` 或 `"auto"`。REALITY 以实际采用的 reality fingerprint 为准。显式 `h2Browser` 不再具有跨 TLS 家族强制覆盖的语义。

### 12.2 最低成本的外观补强：去掉合成的 gRPC 类型

- `DefaultDialerClient` 记录已经统一的浏览器 profile；`FillStreamRequest` 内部按 profile 填充请求。Chromium/Firefox 的 `stream-up`/`stream-one` 原始 fetch 流不再仅因有 body 就声明 `Content-Type: application/grpc`；它既没有真实 gRPC framing，也没有对应 TE/trailers，这个默认头是低成本可去掉的语义矛盾。
- 用户显式配置的 `Content-Type` 对所有 profile 都保留；此前会被强制覆盖成 `application/grpc`。Go profile 与导出的旧 `FillStreamRequest` 保留 gRPC 默认值，`noGRPCHeader` 保持原语义，browser dialer 旧入口不改。该改动不影响响应体、真实 gRPC 传输或服务器解析。
- 仍未模拟真实 Chrome 的全部 header 模板、HPACK 插入顺序、br/zstd 解码、流控控制帧节奏、PING/RST/GOAWAY、空闲关闭、TLS record padding 或 TCP pacing。此处只拿掉证据最明确、改动面最小的一项假 gRPC 外观；没有为“更多头”引入依赖或不兼容的压缩协商。

### 12.3 合批实现优化与可调回滚

- 新增 `h2Params.streamFlushDelayMicros`：`-1` 关闭合批（保留 Chromium H2 的其余 profile 行为），`0`/省略使用默认 `500µs`，`1..1000000` 指定微秒。客户端控制上传静默尾块；显式 Chromium 服务端控制流式响应尾块。该值不是 Chrome 常量，是面向延迟/吞吐的本地旋钮。
- 服务端 `responseCoalescer` 改为在首个 partial 到来时懒启动一个短生命周期 worker，由它独占可复用的 `time.Timer`；generation 令牌让满块 Flush、Close 或新 burst 后的旧超时失效。一次静默超时刷出后 worker 自己退出，下一段稀疏流量再按需启动；Close 关闭停止通道。持续小写入由同一个 worker 反复重置计时，不再每对 8 KiB 写入分配一次 `AfterFunc`。
- 无待写前缀时，输入本身已含完整 16,375 字节块则直接交给 `ResponseWriter.Write` + Flush，省掉先复制进 `pending` 再写出；有待写前缀才懒分配一个约 16 KiB 缓冲区并把块拼起来。定时刷写错误会保存，后续 Write/Close 返回同一错误；Close 重复调用安全，Done/closed 后不写尾块。正常满块与 Close 的字节顺序保持不变。
- 新增 `stream_coalesce_test.go` 串行小写 64 次不提前被 timer 截断、定时错误传播、`-1` 关闭与自定义值解析；`chrome_appearance_test.go` 验证出站配置接线和 Server/Client 请求头语义。上传 `streamBodyReader` 的 16,375 字节边界与超时刷尾算法未改，只接入可调延迟。

#### 微基准：固定假 sink 的纯合批开销

Windows amd64、i5-13600KF，`go test -bench '^BenchmarkStream(ResponseCoalescing|BodyReaderCoalescing)$' -benchmem -benchtime=300ms -count=3`。sink 只累计长度/次数、不模拟 TLS/系统调用，因此用于看分配与记账，不当作网络性能：

| 场景 | 改前 | 改后 | 解释 |
| --- | --- | --- | --- |
| 服务端 8 KiB 写入、每轮 2 MiB、合批开 | 36.9–37.8 µs/op，44,456 B/op，265 allocs/op | 45.3–52.8 µs/op，约 17.2 KiB/op，12 allocs/op | 分配次数约降 95%，但假 sink 太便宜，worker 唤醒/重置相对成本使纯 CPU 样例变慢；它不代表下面的真实 TLS 结果 |
| 服务端直接写满 16,375 字节、每轮 4 MiB | 20.9–21.5 µs/op，16,672 B/op，6 allocs/op | 4.5–5.1 µs/op，320 B/op，5 allocs/op | 满块零拷贝快路径去掉暂存分配与复制 |
| 上传内存 pipe，8 KiB 写、每轮 1 MiB，直读对照 | 0.150–0.196 ms/op | 合批路径 0.365–0.367 ms/op（改前一次约 0.275 ms） | deadline 定时器/额外收集成本在这一无 TLS 微基准可见；端到端收益必须把减少的记录/TLS 工作量算进去 |

#### 真实回环 TLS 对照：默认合批开 vs `streamFlushDelayMicros: -1`

`BenchmarkStreamWireThroughput` 使用本地真实加密 TLS/XHTTP HTTP/2，连接只建一次，同进程包含客户端和服务端；每轮 2,096,000 字节（16,375 的 128 倍，避免 Bulk 轮末落入静默等待），应用按 8 KiB 写。`-benchtime=500ms -count=3` 的三个样本如下，数值单位是 Go benchmark 的 MB/s：

| 方向 / 模式 | 默认合批：中位数（范围） | 显式关闭：中位数（范围） | 中位数吞吐变化 |
| --- | --- | --- | --- |
| 上传 stream-one | 88.47（84.72–89.23） | 53.86（49.38–55.18） | 约 +64% |
| 上传 stream-up | 93.22（90.21–94.02） | 55.90（53.00–57.56） | 约 +67% |
| 下行 stream-one | 281.74（261.29–302.10） | 207.62（181.87–220.17） | 约 +36% |
| 下行 stream-up | 270.79（266.53–324.08） | 232.95（227.41–234.86） | 约 +16% |

- 这是同一 Windows 主机、客户端/服务端同进程、单连接、单流、固定大载荷的短回环基准；每次运行有频率/调度噪声（另一个 300ms 单次样例中 stream-one 下行只略快，说明不能保证每个场景都达中位数倍率）。它支持“默认合批的整条 TLS 热路径更快”，不外推到公网 RTT/丢包、多租户并发、移动端电量或所有消息大小。
- 同次运行 `-benchmem`：合批下行约 409–417 allocs/op，关闭约 773–778；上传合批约 1,320–1,349，关闭约 1,917–1,946。计数含整个进程两端，非客户端单独 CPU profile，但方向与减少 DATA/TLS 记录次数一致。
- **延迟代价仍在**：以上固定大载荷在每个静默窗口内正好填满末块，基本没有 500µs 附加等待。稀疏小写、短响应尾部或达到尾块边界前的首字节仍会增加至多约配置的等待加调度；此轮没有测出可靠的 p99。延迟敏感场景可设较小正整数；需要原来的逐次 Flush 行为时设 `-1` 回滚，并保留 FFI/上游默认不启用服务端整形的边界。

### 12.4 最终回归

- `go build ./...`、`go vet ./common/http2/... ./infra/conf`、`go vet -copylocks=false ./transport/internet/splithttp/...`、暂存/未暂存 `git diff --check` 均通过；新增及修改的 Go 文件经 `gofmt -l` 检查无输出。XHTTP 的 `-copylocks=false` 仍只沿用旧 protobuf 值复制告警口径。
- `go test -count=1 ./common/http2 ./infra/conf ./common/buf ./transport/internet/splithttp -timeout 180s` 通过，最终耗时约 3.8s / 2.0s / 0.3s / 12.0s；其中 XHTTP 整包包含新统一规则、外观 header 单测、合批边界/定时器/错误测试与真实 TLS record 回归。
- 选定合批、timer 重装、错误传播、延迟配置、header 和 profile 解析测试在 `-race -count=10` 下通过（约 5.4s）。这比上一轮单次 race 增加了重复压力，仍不替代长时间生产 soak。
- 基准可用 `go test ./transport/internet/splithttp -run '^$' -bench '^BenchmarkStream(ResponseCoalescing|BodyReaderCoalescing)$' -benchmem` 与 `... -run '^$' -bench '^BenchmarkStreamWireThroughput$' -benchmem -benchtime=500ms -count=3` 重跑。回环 e2e 基准带同进程 HTTP 日志，解析结果时看每个 benchmark 名后的 ns/op 行；没有把日志噪声或单次最优值写成保证。
- 已知的旧 TLS/ALPN 环回抖动仍是测试脚手架限制；新 `BenchmarkStreamWireThroughput` 只对建连阶段观察到的一类错误重试，业务循环里的写读/超时错误直接失败。没有用基准结果替代生产网络验证，也没有引入任何生产“自动重试以掩盖错误”的改动。

## 13. 真实 Chrome 159 分阶段对照与 source 边界整形

详见独立报告 [Chrome 159 流式抓包与无随机填充整形](chrome159-stream-shaping.md)：对真实 Chrome 159.0.8154.113 做三次本地 TLS/H2 分阶段抓包，量化上传帧长、窗口更新、空闲、下载/上传取消差异；新增可回退的 `streamChunkPolicy: "source"`，按应用 Write 边界和帧上限分块，不注入随机/padding 字节。默认 `full` 保持不变。

后续同机 loopback 基准（报告 §4.5，五/三/五个样本取中位并展开范围）表明取舍明确：每轮 2,096,000 字节时 `full` 的上传吞吐比 `source` 高约 17–18%，下行高约 48–50%；`source` 的分配计数也更高。但小消息回显时 `full` 为凑帧约需 1ms（stream-up 的 64B/1KiB 样本更高），`source` 在 stream-one 约 0.04ms。64KiB 应用写自然形成满帧后，`source` 的额外分配接近消失，吞吐与 `full`/关闭的差距缩小。因此继续将 `full` 保留作默认，`source` 只是外观/延迟取舍项，不是无损性能优化；证据与复现元数据在 `docs/evidence/chrome159/bench-*.{txt,json}`。
