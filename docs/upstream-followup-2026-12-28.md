# 上游跟进评估与同步结论（2026-12-28）

## 1. 基线

- 本地基线：`main@f3d18cd3`（`test: stabilize Chromium stream CI checks`），工作区干净，未改 `main`。
- 上游目标：`XTLS/Xray-core@c2a7926c`（2026-12-27），共同基点为 fork 点 `70350dc2`；中间发布点为 `cb0b20ee`（`v26.12.22`）。
- 同步分支：`upstream-sync/2026-12-27`（worktree `D:\UGit\Bray-Core-upstream-sync`）。
- 上一轮评估见 [upstream-followup-2026-12-23.md](upstream-followup-2026-12-23.md)。12-23 之后本地 `e73e363f` 等提交已将 `#7661`、`#7618`、`#7528`、`#7692`、`#7721`、`#7725`、`#7613`、`#7674` 以及自研 `common/http2` / XHTTP 流整形并入 `main`，所以 `v26.12.22` 之后的 23 个上游提交里真正需要新增合入的只有 5 个 PR/修复，其中 3 个是实质改动。

## 2. 已 cherry-pick 到同步分支

| 顺序 | 上游提交 | 内容 | 状态 |
|---|---|---|---|
| 1 | `709b1239` (#7752) | DNS: Fix default local dns init | 干净合入；`app/dns/dns.go`、`nameserver_local.go` |
| 2 | `36aec95e` (#7788) | HTTP inbound: 仅有可见 URL scheme 时允许 `http://`，否则 501 | 干净合入；`proxy/http/server.go` |
| 3 | `d642a021` (#7775) | Socks inbound: `settings.ip` 为空时 UDP ASSOCIATE 不再 panic | 干净合入；`infra/conf/socks.go` |
| 4 | `4d4fb211` (#7761) | Commands: Fix some cli issues | 干净合入；`core/config.go`、`go.mod`、`infra/conf/serial/loader.go`、`main/commands/*`、`main/run.go`、`main/version.go` |
| 5 | `ac047268` ← `9ace5d9c` (#7733) | common/http2: Add Firefox and Safari imitation | 手工解决冲突后提交；替换本地 Firefox 近似实现，新增 Safari 模拟并把 HTTP/2 profile 与 TLS/REALITY 指纹、User-Agent 成对绑定 |

分支上另有两项非上游同步提交：`bbd31d03` 更新 [common/http2/UPSTREAM.md](../common/http2/UPSTREAM.md) 记录本次导入与保留的本地补丁；`7a52eafc` 是本地 XDP SYN 限速按端口分桶与桶补充修复，与上游同步无关。

## 3. 不再跟进的上游提交

`v26.12.22..c2a7926c` 中其余提交分三类：

- **模块已移除**：`d936ae39` TURN finalmask（含 `pion/turn` 依赖）、`0e7cdd03` header-custom finalmask、`f964526e`/`51b8d5f2` XDNS finalmask、`765ab5aa` MASQUE outbound、`900fb489` Shadowsocks、`9729c7bb` mKCP。本地已删除这些模块，合入只会带回不需要的依赖和代码。
- **本地已移植并增强**：`3f47266d` XTLS Vision 记录边界、`7f6bd901` UDP 会话缓冲 64 KiB、`d92b9efd` 浏览器版本两周发布节奏、`a9f182b3` Windows UDP 大包重试、`0176bef6` TUN FlowAdmission、`0a6b25fb` TUN 组播/广播丢弃、`d19d06ff` VLESS Encryption 0-RTT 墙钟、`58d5fcd6` 自研 HTTP/2 客户端、`0d9a2f51` Chromium 指纹、`881d5abd` uTLS/REALITY 30s 握手与 DynamicRecordSizing。均以本地提交形式存在于 `main`。
- **版本发布点**：`cb0b20ee` `v26.12.22` 与 `main/version.go` 的本地版本线独立，不合入。

## 4. #7733 冲突解决与本地保留点

1. **Firefox 实现替换**：本地 `e73e363f` 已有基于 Gecko commit `a7e2219c` 的 Firefox 近似实现（`common/http2/firefox.go`、`firefox_test.go`）。上游 #7733 基于 Firefox 162 实测重写了这两份文件，并新增 `safari.go`、`safari_test.go`。采用上游实现，使 Firefox/Safari 的 SETTINGS、窗口回收、HEADERS 优先级、DATA 分片和 HPACK 顺序成套一致。
2. **`common/http2` 本地扩展保留**：`chromium.go` 仅补回本地 `Golang = httpcommon.Golang` 别名；`transport.go` 以 #7733 为底，保留本地 `MaxBufferedBytes` / `MaxTotalPrepaidBytes` 缓冲预算、`MaxStreamBufferBytes` 显式 scratch 上限（对已知/未知长度上传均生效）、`DefaultMaxStreamBufferBytes` 等常量、`bufPools[18]` 幂次池、`DirectFrameReader` / `directRequestBody` 直写路径、`awaitFlowControlBatch`、`WriteDataBuffer`。`common/net/net.go` 保留本地 `ClearLocalIPCache()`。
3. **XHTTP 拨号路径**：`transport/internet/splithttp/h2config.go` 增加 `H2BrowserSafari`，`fingerprintH2Browser` 把 Safari 家族映射到 `http2.Safari`、Edge/360/QQ 映射到 `http2.Chromium`；`dialer.go` 直接使用 `ResolveH2Browser` 的结果，仅在 Firefox/Safari 且非 h3 时注入对应 `User-Agent`，Go/Chromium 路径保持原样。`browser_test.go` 改为经 `ResolveH2Browser` 取得 profile，使 `TestBrowserOfFingerprint` 覆盖 Chrome/Firefox/Safari。
4. **上游残留清理**：#7733  touching 的 `transport/internet/finalmask/xdns/*` 与 `transport/internet/xdrive/*` 在本地已不存在，cherry-pick 冲突时按本地删除状态移除。

## 5. 验证

在 `D:\UGit\Bray-Core-upstream-sync` 上执行（Go `windows/amd64`）：

- `go build ./...`：通过。
- `go test -count=1 ./transport/internet/splithttp/...`：通过（含 `TestBrowserOfFingerprint`、`TestResolveH2BrowserUnifiedTLSFamily`、`TestChromiumStreamPolicyWire`、`stream_wire`、`stream_trace_holdout`、`Test_UplinkHTTPMethodOptions`）。
- `go test -count=1 ./proxy/http ./proxy/socks ./core ./infra/conf/... ./transport/internet/tls -skip TestECH`：通过。
- `go test -race -count=1 ./common/http2 -run 'TestChromiumConcurrentStreamsBudgetSoak|TestChromiumBufferedBytesBudget|TestTransportPrepaidBudgetAcrossConnections|TestFirefoxRoundTrip'`：通过。
- `go test -count=1 ./common/http2 -run '^TestFrameScratchBufferLen$|^TestFirefoxFirstFrames$|^TestSafari'`：通过。
- `go test -count=1 ./app/dns/...`：`fakedns`、`localdns` 通过；`TestDNSScriptGeoIPFallback`（缺 `resources/geoip.dat`）与 `TestDOHNameServer`（访问 `1.1.1.1` 超时）为 12-23 文档已记录的既有环境失败。
- `TestFirefoxDataSize`：本机 `127.0.0.0/8` 与 `::1` 回环下，client 发出的 Firefox SETTINGS/HEADERS/DATA 帧被中间层改写（例如 `INITIAL_WINDOW_SIZE` 由 `0x00020000` 变为 `0x00600000`，首 DATA 8183 而非 16000），`127.0.0.1`、`127.0.0.2`、`::1` 均复现，纯 Go/Python/.NET 回环对照可复现，与代码无关；将测试的 `firefoxAgainst` 监听地址临时改到本机 LAN 地址 `172.21.224.1` 后 `-count=2`、`-count=3`（另测 `192.168.18.101`）全部稳定通过，测试文件已还原。本机同时运行着 `xray.exe` / `v2rayN.exe`，怀疑与本地回环代理/分流有关。

## 6. 后续建议

- `upstream-sync/2026-12-27` 已包含 5 项上游同步提交、`bbd31d03`（HTTP/2 来源文档）与 `7a52eafc`（本地 XDP SYN 限速修复），共领先 `main` 7 个提交；`main` 未被触动，也未 push。本评估的两份文档留在工作区，待审阅后决定是否提交。
- 若需在本机复现 `TestFirefoxDataSize` 的稳定通过，可先暂停本地回环代理类进程，或按第 5 节临时改用非回环监听地址。
- `common/http2/UPSTREAM.md` 已记录 `9ace5d9c` 与本地补丁清单，后续同步以该文件为核对基准。
