# 精简版 Rust 内核范围（第二版）：还缺什么

已定方向：不再全量重写，拿现成 Rust 实现当底子，只做
**XHTTP / VLESS / TCP / UDP / gRPC / WebSocket / DNS / 分流**。

## 1. 你列的 8 项先拆清概念

| 项 | 对应 Xray 的哪层 | 备注 |
|---|---|---|
| XHTTP | `transport/internet/splithttp` | mode：`auto` / `packet-up` / `stream-up` / `stream-one`；还有 `xmux`、`xPaddingBytes`、`scMaxEachPostBytes` 等一整套参数（见 `splithttp/config.proto`） |
| VLESS | `proxy/vless/{inbound,outbound,encoding}` | 请求头、Addons、UUID 校验；`flow` 见下 |
| TCP | 就是 `transport/internet/raw`（`network: "tcp"` 会归一到 `raw`，见 `infra/conf/transport_internet.go:20-21`） | Xray 没有单独叫 tcp 的 transport 包 |
| WebSocket | `transport/internet/websocket` | `network: "ws"`；HTTP/1.1 Upgrade + early data（`?ed=`）支持；仓库对它有 deprecated 提示（`infra/conf/transport_internet.go:29-31`），但兼容旧配置要留 |
| UDP | **不是 transport**：Xray 的 transport 表（`core/transports.go:18-28`）没有 UDP 项 | 指 VLESS 的 `CommandUDP` + `common/xudp` + `proxy/vless/multiplex`（XUDP/mux），再加 `freedom` 的 UDP 出站；TUN 是另一回事（`proxy/tun`） |
| gRPC | `transport/internet/grpc` | 现仓库标了 deprecated 提示，建议先 XHTTP；要兼容旧配置就保留 |
| DNS 处理 | `app/dns`（+ `app/dns/localdns`） | 还有 hosts、缓存、DNS over UDP/TCP/DoH/DoQ、queryStrategy 等 |
| 分流处理 | `app/router` + `app/routing`（+ `app/router/session`） | 规则匹配、domainStrategy、balancer |

## 2. 必补（你还没列、缺了就接不起来的）

1. **安全层 TLS / REALITY**：`streamSettings.security` 是 XHTTP、gRPC 线上的必经层。
   - `transport/internet/tls`：TLS + ALPN（h2 给 XHTTP/gRPC，h3 给 XHTTP H3）+ `fingerprint`（uTLS）配置。
   - `transport/internet/reality`：代码限制只允许 `raw` / `xhttp` / `grpc`（`infra/conf/transport_internet.go:117-120`），正好对应你列的三种。用 `security: "reality"` 就必须做。
2. **VLESS 的 `flow: xtls-rprx-vision`**：属于 `proxy/vless/encoding`，走 TCP + TLS/REALITY 的常见组合，你没写；要么明确不做，要么排进 M4。
3. **本地入口 + 出口基础件**：`socks`（或 `mixed`）、`http`、`dokodemo-door` 这些 inbound，`freedom`（直连）、`blackhole`、`loopback` 这些 outbound。现有客户端（v2rayN 等）给内核算的配置就是 `socks`/`mixed` inbound。
4. **运行骨架**：`app/dispatcher`、`app/proxyman`（inbound/outbound manager）、`app/policy`、`app/stats`（可无）、`core/runtime`、`core/xray.go` 的 `New()`。没有 dispatcher，inbound 和 outbound 连不起来。
5. **UDP 的配套**：`common/xudp`、`proxy/vless/multiplex`（mux 的 XUDP 模式）、`freedom` 的 UDP 出站、`dokodemo-door` 的 UDP 监听。配置里的 `settings.multiplex` 要解析。
6. **DNS 周边**：`app/dispatcher` 的 sniffer（`sniffing.enabled`，从 TLS ClientHello/HTTP 提取域名）、`app/dns/fakedns`（用了 FakeDNS 就得）、`common/geodata` 的 matcher。DNS `queryStrategy` / `domainStrategy` 要和 router 对齐。
7. **分流周边**：`app/geodata` 读 `geoip.dat` / `geosite.dat`（路由规则里 `geoip:` / `geosite:` 用）、`common/geodata/strmatcher` 的域名/IP 匹配、规则加载（`infra/conf/router.go`）。多出口 balancer 才需要 `app/observatory`。
8. **配置/CLI 兼容**：`main` 的 `xray run -c config.json`、`xray run -test -c`、`-dump`，`xray version`；JSON loader 在 `infra/conf/xray.go:28-60`。这一层是「现有程序」接入你的最前门。
9. **日志/错误最小面**：`app/log` 的 `loglevel` 字段和 stderr 输出（不要求逐字一致，至少能报错）。

## 3. 明确先不做（避免把范围又撑大）

`httpupgrade`、`kcp`、`hysteria`、`masque`、`xdrive`、`wireguard`、`tun`、
`finalmask`、`shadowsocks`/`shadowsocks_2022`、`vmess`、`trojan`、`socks` outbound 的
其他协议、`app/commander`、`app/metrics`、`app/observatory`（只留 balancer 需要时）。

## 4. 首版范围建议（一条竖切）

`mixed` inbound → `vless` outbound → `raw`(TCP) / `xhttp` / `websocket` → `tls` → `reality` → `xtls-rprx-vision` → `xudp`/mux → `app/dns` → `app/router`。
gRPC 放到 XHTTP 之后（它被标 deprecated，优先级低）；XHTTP 至少先做 `stream-one` + `packet-up`，
`stream-up` 和 `xmux` 第二期。

## 5. 排期顺序（补完清单后）

1. 配置层 + `xray run -test`：先把 `infra/conf/xray.go` 的 JSON 结构吃下。
2. 本地闭环：`socks` inbound → `freedom` outbound → direct。
3. VLESS over raw TCP（无 TLS）。
4. TLS → REALITY。
5. XHTTP（`stream-one` → `packet-up` → `stream-up`）→ XMUX → WebSocket。
6. XUDP/mux（UDP 流量）→ gRPC。
7. `app/dns` → sniffer → `app/router` 分流 + geodata。
8. 最后补 `xtls-rprx-vision` 若你的配置里有 `flow`。

验收仍是：和原版 Xray 做四向矩阵对拍（Rust client ↔ Go server 双向）、golden vector、
1MB/100MB、半关闭、错 UUID 负例。

## 6. Rust 侧难点（按风险从高到低）

1. **uTLS 指纹 / REALITY ClientHello（最高）**：`tlsSettings.fingerprint` 走 Go 的
   `refraction-networking/utls`，要求逐字节模仿各浏览器版本的 ClientHello（扩展顺序、GREASE、
   ECH、ALPS、X25519MLKEM768…）。rustls 的 ClientHello 是固定的，得 fork rustls 在
   ClientHello 编码处开 hook（或自己写 ClientHello writer）。REALITY 还在 SessionID 里做
   HMAC 认证、假证书校验和 target 回退，服务端/客户端都要。先做这个 spike。
2. **xtls-rprx-vision**：要识别内层 TLS 流量状态机、重排首包 padding、统计流量；Linux 上
   原版走 `splice` 零拷贝，tokio 没这个接口，要用 `rustix`/`nix` 手动 pipe。配置没 flow
   就先不做。
3. **XHTTP 兼容细节**：不只是发 HTTP 请求——三种 mode、session/seq 放 path/query/header/cookie、
   uplink data 的 base64 header 分块、`xPaddingBytes`、`scMaxEachPostBytes`、`xmux` 连接池；
   要 HTTP/2（hyper/h2）和 HTTP/3（quinn）两套栈，流控、长连接、半双工都要对。版本间差异大。
4. **gRPC transport**：Xray 的 gRPC 不是普通 gRPC 服务——`transport/internet/grpc/encoding`
   的 `HunkConn`/`MultiHunkConn` 自定义分帧 + HTTP/2 trailers，`serviceName`、`multiMode` 等；
   用 tonic 要自定义 codec 或裸 h2。且仓库已标 deprecated，排后。
5. **UDP / XUDP / mux**：`common/xudp` 有自定义的 packet 头（GlobalID、session 等）、
   `proxy/vless/multiplex` 的 Frame 格式（2 字节长度 + 2 字节 session id + status/option/network/addr），
   还要并发 UDP socket、NAT、`maxConcurrency`/`maxReuseTimes` 语义。照 Go 源码逐字节抄。
6. **异步取消语义**：Xray 新 ctx 链（#7582）逐层 derive/mount、done→close；Rust 没有 GC 兜底，
   `tokio::select!` 的 cancel-safety、半关闭、超时、shutdown race 要自己保证，泄漏即 fd 泄漏。
7. **DNS / 分流语义**：`domainStrategy`、sniff 先于路由、FakeDNS、TTL/缓存、geosite 的
   protobuf 格式（`app/geodata` + `common/geodata/strmatcher`）；hickory-dns 与 Go resolv 的细节差异。
8. **配置兼容**：Xray JSON 的别名/默认值（`tcp`→`raw`、`splithttp`→`xhttp`）、
   `infra/conf` 的字段结构很多，serde 要做很多 untagged enum；照 `infra/conf/xray.go` 抄。

相对好做的：VLESS 的固定请求头编码（有 `proxy/vless/encoding/encoding_test.go` 的 golden vector 可抄）、
裸 raw TCP、未开 fingerprint 的 TLS、基本 DNS/路由匹配。性能上注意字节缓冲复用：Go 用
`common/bytespool`/`buf.MultiBuffer`，Rust 用 `bytes::BytesMut` 零拷贝，别到处 clone。
