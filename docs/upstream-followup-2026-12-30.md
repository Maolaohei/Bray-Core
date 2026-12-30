# 上游跟进候选评估（2026-12-30）

> 状态：已按 P0/P1/P2 完成本轮跟进，结果见第 5 节。上次评估见 [upstream-followup-2026-12-28.md](upstream-followup-2026-12-28.md)。

## 1. 基线

- 本地：`main@dd31d673`（tag `2026.12.28`），工作区干净。
- 上次上游目标：`XTLS/Xray-core@c2a7926c`（2026-12-27）。
- 本次上游：`XTLS/Xray-core@d58322b5`（2026-12-30 14:28:47 +0800，`main`）。`c2a7926c..d58322b5` 共 12 个提交，期间没有新 tag。
- 方法：逐提交看 stat/正文，按本地树检查文件是否存在，并在临时 worktree（`main@dd31d673`）做 `git apply --check`/`--3way`、`go build ./...` 与相关包测试。临时 worktree 已移除。

## 2. 值得跟进（按优先级）

### P0 — #7821 `bc7ab831`：common/http2 卡死的请求与不关闭的连接

3 文件 `+75/-1`；对本地 `main` `git apply --check` 干净。三处改动：

- `awaitOpenSlotForStreamLocked` 改用 `len(cc.streams)+cc.pendingResets < maxConcurrentStreams` 判空位，不再把排在本请求后面的 `streamsReserved` 也算作已占用的并发槽，多个请求不会再互相卡死。
- `closeIdleConnections()` 给池中每个连接补 `setDoNotReuse()`：在用的连接在最后一个流结束后关闭。
- `cleanupWriteRequest` 在 `cs.ID == 0` 且 `closeOnIdle` 时补 `cc.closeIfIdle()`；还没来得及建流的请求也会把该关的连接关掉。

这两处是 `golang/go@6530bdfc` 的对应修复，新增 `TestMoreRequestsThanStreams`、`TestCloseIdleConnectionsInUse`（本地应用后均通过）。这是本轮最值得先跟的一项：common/http2 是本地自己改过的核心包，补丁仍能干净套上。

### P0 — #7824 `632c549b`：gRPC transport 改用 common/http2（客户端）+ net/http（服务端）

19 文件 `+428/-1156`；删掉 gRPC-Go 的生成代码（`transport/internet/grpc/encoding/*`、`transport/internet/tls/grpc.go`），gRPC 客户端换 `common/http2.Transport`（Browser 跟 TLS/REALITY 指纹走）、服务端换 `net/http` 的 h2，`MultiMode`/TLS/REALITY 与 v26.12.22 双向兼容。同时带 3 个 common/http2 修复：10s 无 SETTINGS 就关连接、上传阻塞时也能取消请求、超时拨号不再被排队请求逐个重拨。

- 依赖 #7821（PR 的 first two commits）：在本地先 `bc7ab831` 再 `632c549b`，`go build ./...` 通过；`go test -count=1 ./transport/internet/grpc ./transport/internet/splithttp` 通过；`common/http2` 除 12-28 已记录的 `TestFirefoxDataSize` 回环环境失败外通过。
- 要权衡：上游 PR 说服务端回环吞吐 426 MiB/s 下行 / 385 up，旧 gRPC-Go 702/732（客户端约持平）；`permit_without_stream` 现在只开 PING，间隔也不再因老服务端抱怨而翻倍。
- 本地 `transport/internet/grpc` 是保留模块，值得按上方顺序整套跟。

### P1 — #7818 `06479763` 中可摘的 common/http2 通用修复

整 PR 主体是 MASQUE client（本地已删，11 文件中 8 个不存在），不适合整拿；但 `common/http2` 有几个通用修复值得单独摘：

- `isConnect` 为真且 2xx 时删除响应 `Content-Length`（CONNECT 的 `Content-Length: 0` 会截断隧道，**HTTP outbound 也受影响**）。
- `closeErr` 保存首个连接错误并经 `errClientConnNotEstablished` 包出来（错误能说清原因，`errors.Is` 可用）。
- `MaxWindowUpdate` 字段及 `hold()` 限幅（主要是给 MASQUE 的；与本地无关，可不要）。

与本地有 3 处小冲突：`common/http2/transport.go` 两处（本地 `releaseConnectionBudgetLocked()` 与上游 `cc.closeErr = err` 要并存）、`transport_common.go` 一处（本地 `MaxBufferedBytes` 系列字段旁加 `MaxWindowUpdate`）。手工合并后 `go build ./...` 与新增的 `TestConnectIgnoresContentLength`、`TestErrorSaysWhyConnectionFailed` 通过。

### P1 — #7787 `efb2a9d7`：common/buf 的 TimeoutWrapperReader 透传 Interrupt/Close

2 文件 `+20`，对本地干净。`TimeoutWrapperReader` 与 `EndpointOverrideReader` 补 `Interrupt()`/`Close()`（`common.Interrupt(r.Reader)`/`common.Close(r.Reader)`）。修 #7784：超时包装层收不到取消，`proxy.DropUDP` 泄漏 goroutine（报告 1013 个阻塞）。本地有 `proxy.DropUDP`，跟。

### P1 — #7783 `9ee9ed6e`：OriginalDestination() 与本地地址相同时视为未重定向

2 文件 `+11/-4`，对本地干净。`transport/internet/sockopt.go` 的 `OriginalDestination` 在 `GetOriginalDestination` 返回的 dest 等于 `net.DestinationFromAddr(conn.LocalAddr())` 时返回空；`proxy/dokodemo/dokodemo.go` 的 SNI 覆盖只在 `!destinationOverridden` 时执行。修 #7781：26.12.22 起 raw socket 上 SO_ORIGINAL_DST 对普通回环连接也会成功并返回监听地址，dokodemo 因此跳过 SNI 覆盖（Android 复现）。跟。

### P1 — #7830 `dac0d69e`：common/session 单 Outbound 化并删掉 CanSpliceCopy

40 文件 `+279/-250`。修 #7825（Linux 上 socks/http outbound 的 `sockopt.dialerProxy` 指向 freedom 时下载损坏：freedom 把 TCP 直接 splice 进 inbound，应用拿到的是代理握手/TLS/WS/XHTTP 原始字节）。做法是把 `ContextWithOutbounds(ctx, []*Outbound)` / `OutboundsFromContext` 改成 `ContextWithOutbound` / `OutboundFromContext`（单一 `*Outbound`），并删除 `CanSpliceCopy` 及相关拼接接口；#7826 的窄修已被关闭，上游合的是这版大改。

- 本地有该问题的代码路径（`proxy/socks/client.go`、`proxy/http/client.go` 仍设 `CanSpliceCopy = 2/1`）。
- 成本高：本地 40 文件中只有 31 个存在（9 个已删模块的），`app/router/*_test.go`、`proxy/dokodemo/dokodemo.go`、`proxy/tun/tun_system_dns.go` 等有空冲突，需专项裁剪适配后跟。

### P2 — #7790 `567dbc26`：Routing 新增 `userLevel`（附带接口清理）

27 文件 `+542/-633`。新增 `userLevel`（uint16，像 `port`/`vlessRoute`）路由匹配、上下文与 routing command API；并删 `app/router/session`、`app/routing` 等旧接口，`Condition.Apply` 改 `*Context`。属功能新增+大重构，非缺陷修复；本地已删 `app/router/command`（5 文件冲突），21/27 文件存在。想要 `userLevel` 时再跟，别整 PR 硬 cherry-pick。

## 3. 明确不用跟（本轮 12 个中的其余）

- `e57ca61c` #7797 Hysteria server 清 QUIC 资源 —— `proxy/hysteria/server.go`、`transport/internet/hysteria/hub.go` 本地已删（0/2）。
- `cfae0322` #7768 XDRIVE S3 空目录清理 —— xdrive 已删（0/1）。
- `c4e825e8` #7827 TestIdleRelease/TestVMessGCMMux 去 flake —— 文件是 VMess/finalmask 的测试，本地已删（0/2），无源码改动。
- `fcb1f685` #7531 Finalmask 的 tsudoku 替换 sudoku —— finalmask 已删（0/26）。
- `d58322b5` #7823 WireGuard、MASQUE outbound UDP 源地址 —— 两模块已删（0/2）。
- `06479763` #7818 的 MASQUE 主体 —— 已删；只有上面的 common/http2 部分可摘。

## 4. 建议顺序

1. 先落 `#7821`（干净、独立、收益直接）；
2. 再评估并整套落 `#7824`（依赖 #7821；本地做过 build/test，注意服务端吞吐代价）；
3. 摘 `#7818` 的 common/http2 四文件（3 处冲突手工合）；
4. 顺手带 `#7787`、`#7783`（都是小且干净的修复）；
5. `#7830` 另立专项（修 #7825，冲突较多）；`#7790` 有需求再说。

## 5. 本轮跟进结果

已建同步分支 `upstream-sync/2026-12-30`（worktree `D:\UGit\Bray-Core-upstream-sync-2026-12-30`，基于 `main@dd31d673`），共 8 个提交（7 个跟进提交 + 1 个文档提交），未改 `main`、未 push：

| 顺序 | 分支提交 | 上游提交 | 改动 | 状态 |
|---|---|---|---|---|
| 1 | `d72b7138` | `bc7ab831` #7821 | 3 files, +75/-1 | 干净 cherry-pick |
| 2 | `43342e4b` | `632c549b` #7824 | 19 files, +428/-1156 | 干净 cherry-pick（依赖 #7821） |
| 3 | `2ebb2d42` | `06479763` #7818 摘取 | 4 files, +85/-5 | 只摘 common/http2，3 处冲突手工合 |
| 4 | `d7678fd9` | `efb2a9d7` #7787 | 2 files, +20 | 干净 cherry-pick |
| 5 | `ea4c0713` | `9ee9ed6e` #7783 | 2 files, +11/-4 | 干净 cherry-pick |
| 6 | `c561cc08` | `567dbc26` #7790 | 22 files, +462/-550 | 放弃本地已删的 `app/router/command/*` 5 文件 |
| 7 | `0bf7626c` | `dac0d69e` #7830 | 33 files, +242/-222 | 见 5.2 |

### 5.1 各 P1 适配

- #7818：只取 `common/http2/chromium.go`、`connect_test.go`、`transport.go`、`transport_common.go`；MASQUE 侧随本地删除状态不加。`transport.go` 两处（本地 `releaseConnectionBudgetLocked()` 与 `cc.closeErr` 并存）与 `transport_common.go` 一处（`MaxWindowUpdate` 与本地 `MaxBufferedBytes` 系列字段并存）冲突已手工合并，新增 `TestConnectIgnoresContentLength`、`TestErrorSaysWhyConnectionFailed` 通过。
- #7790：与本地删除的 `app/router/command/*` 有 5 个 modify/delete 冲突，全部 `git rm` 掉；其余自动合并。它新增 `userLevel`（`app/router/context.go`、`condition.go`、`config.proto`、`infra/conf/router.go`），并删掉旧的 `app/router/session`、`app/router/dns_context.go`、`app/routing`。落完后 `#7830` 才能少 4 个 router 文件冲突（否则 `app/router/context.go` 等也是 modify/delete 冲突）。

### 5.2 合并 dac0d69e 的影响

原提交 40 文件 +279/-250。本地只能落 33 文件 +242/-222（去掉 8 个本地已删模块文件：`proxy/hysteria/client.go`、`proxy/masque/client.go`、`proxy/shadowsocks/client.go`、`proxy/shadowsocks_2022/outbound.go`、`proxy/trojan/client.go`、`proxy/vmess/outbound/outbound.go`、`proxy/wireguard/client.go`、`transport/internet/finalmask_udp_test.go`，这 8 个是 modify/delete 冲突，按本地已删状态丢弃）。另需手工适配 2 个本地测试：`proxy/freedom/retry_test.go` 从 `ContextWithOutbounds(... []*session.Outbound)` 改成 `ContextWithOutbound(..., &session.Outbound{...})`；`proxy/vision_test.go` 两处 `NewVisionWriter(..., raw, nil, nil)` 改成 `(..., raw, nil)`（#7830 改了签名），否则 `go test` 编译失败。

- **核心 API 断代，调用面很大**：删 `session.ContextWithOutbounds(ctx, []*Outbound)` 与 `OutboundsFromContext`；改为 `session.ContextWithOutbound(ctx, *Outbound)` 与 `OutboundFromContext(ctx) *Outbound`。原本一个 context 里可挂一串 Outbound（最后一个是当前），现在只有一个 `*Outbound` 指针并就地改字段。`common/session` 是公开包，外部的第三方调用和插件需要跟着改；树内 33 个文件已全改。
- **proxy.Outbound 接口新增 `Name() string`**，所有实现/测试 mock 必须补齐（树内已补，`testing/mocks/proxy.go` +30/-16）。
- **删除 `session.Outbound.CanSpliceCopy` 与整套按 outbound 的 splice 开关**（`proxy/proxy.go` 的 CopyRawConnIfExist 从 6 参改为 4 参并重新实现）：现在 splice 只看 `Inbound.CanSpliceCopy==1`，还加了 `readerConn` 必须是 `*net.TCPConn`/`*net.UnixConn`、`inbound.Conn` 解包后是 `*net.TCPConn` 的类型闸门，writer 从 `inbound.Conn` 取、timer 用 `inbound.Timer`。原来的 `CanSpliceCopy=2→1` 动态放行链路（socks/http/vless 客户端在握手后改 ob.CanSpliceCopy）整套消失。这修 #7825（socks/http 出站的 `sockopt.dialerProxy` 指向 freedom 时，freedom 曾把 TCP 直接 splice 进 inbound，把代理握手/TLS/WS/XHTTP 原始字节喂给应用）；新增 `TestDialerProxySession` 覆盖 dialer proxy 不覆盖父 session。
- **Vision 构造器换签名**：`NewVisionReader` 少 `ob *session.Outbound` 参数（8→7），`NewVisionWriter` 同样（7→6）；`proxy/vless/encoding/addons.go` 等调用方已改，本地测试漏改的两处已补。
- **新增 `Handler.NewDialContext(ctx, p, target)`** 用于代理自己发起的连接（reverse 等在 proxy 构造期间就能发起）新建独立 Outbound 会话，不再覆盖父 session；`proxy/vless/outbound/outbound.go` 两处已改用。
- **合并代价**：跨面广泛的破坏性 API 重构，不是只修一个小 bug：33 文件几乎覆盖 dispatcher / routing / proxyman / 所有存活 outbound（http、socks、vless、freedom、dns、loopback、dokodemo、tun）；无配置语法或 wire format 变化。树内 `go build ./...`、测试编译、新测试均过，但升级后需重跑全量回归和外部插件兼容性检查。

### 5.3 验证

- `go build ./...`：通过。
- 新增/目标测试全过（`TestMoreRequestsThanStreams`、`TestCloseIdleConnectionsInUse`、`TestServerWithoutSettings`、`TestTimedOutDialIsNotRepeated`、`TestCancelWithBlockedUpload`、`TestConnectIgnoresContentLength`、`TestErrorSaysWhyConnectionFailed`、`TestMessages`、`TestDialerProxySession`、`TestUserLevelMatcherRejectsOverflow`、`TestRouterConfigUserLevel`），`-race` 的 common/http2 目标测试也通过。
- `go test -count=1 ./transport/internet/grpc ./transport/internet/splithttp ./common/buf ./transport/internet ./proxy/freedom ./app/proxyman/outbound ./infra/conf ./proxy/http ./proxy/socks ./proxy/vless/...`：通过。
- `go test -count=1 ./...` 的失败包只有 6 个，且逐个在未改 `main` 上复现：`app/dns`（缺 geoip.dat 的 TestDNSScriptGeoIPFallback + TestDOHNameServer）、`app/router`（TestChinaSites，缺 geosite.dat）、`common/geodata`（以上缺失资源类）、`common/http2`（TestFirefoxDataSize，12-28 已记录的环回环境失败）、`testing/scenarios`（TestHttpError，本机 HTTP 被 AdGuard 拦截）、`transport/internet/headers/http`（TestConnection/TestConnectionInvPath，被 AdGuard 阻断）。均为既有环境失败，非本轮引入。
