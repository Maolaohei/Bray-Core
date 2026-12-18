# 精简版 Rust 内核实施路线（Bray-Core / Xray-core）

> 第二版范围已收敛为 XHTTP / VLESS / TCP / UDP / gRPC / DNS / 分流，见 `docs/rust-core-scope-v2.md`。

仓库基线：`D:\UGit\Bray-Core`，Xray-core 的 Go 分支（module `github.com/xtls/xray-core`，go 1.27，约 1031 个 .go 文件 / 非测试 48.5k 行）。

结论：不要把 Xray-core 整个翻译成 Rust。先钉死「兼容契约」（CLI + JSON 配置 + 线协议），
再用仓库现成的注册表算出最小协议闭包，按竖切顺序逐层用 Go 原版做字节级对拍。

## 1. 兼容契约（先写死，验收以此为准）

| 层 | 契约 | 仓库依据 |
|---|---|---|
| CLI | `xray run -c config.json`；无参数等价 `run`；`xray run -test -c config.json` 只验配置；`xray version` / `-version` | `main/main.go:20-50`（getArgsV4Compatible）、`main/run.go:58`（-test） |
| 配置 | 直接吃原版 Xray 的 JSON：`inbounds` / `outbounds` / `routing` / `dns` / `log`，字段名不改 | `infra/conf/xray.go:28-60`（protocol 白名单）、`infra/conf/transport_internet.go:20-48`（network）、`:94-135`（security） |
| 线协议 | 字节级一致：UUID 校验、请求头、Addons、流控、TLS/REALITY 握手 | `proxy/vless/encoding/encoding.go`、`transport/internet/reality/` |
| 不承诺 | `xray api` gRPC、stats、metrics、geodata 下载、日志逐字格式 | 先不做，别为它们拖住主线 |

## 2. 先把现有配置变成协议清单

用 `tools/protocol_scan.py config.json` 扫 `inbounds[]` / `outbounds[]` 的
`protocol`、`streamSettings.network`、`streamSettings.security`、`flow`。
不能只看 `protocol`：这些字段也要计入依赖闭包——

- `streamSettings.network=raw|xhttp|ws|httpupgrade` → `transport/internet/{raw,splithttp,websocket,httpupgrade}`
- `streamSettings.security=tls` → `transport/internet/tls`；`reality` → `transport/internet/reality`
- `vless.flow=xtls-rprx-vision` → `proxy/vless/encoding` 的 Vision
- `routing.rules` → `app/router`；`dns` → `app/dns`；`sniffing.enabled` → `app/dispatcher` 的 sniffer
- `mux.enabled` → `proxy/vless/multiplex`；`sockopt` → `transport/internet/sockopt*.go`

一个能用的最小客户端集合通常是：
`socks` inbound → `vless` outbound → `raw`/`xhttp` → `tls`/`reality`（可选 `xtls-rprx-vision`），
再加 `freedom` 直连 outbound 和最小 router。其余全部不要。

## 3. 在 Go 参照源码里找裁剪点

两张表就是全部白名单，删 map 条目 + 删对应 import 即可断掉编译引用：

- `core/creators.go:48-68` `ProxyInbounds`、`:71-90` `ProxyOutbounds`
- `core/transports.go:18-28` `Transports`
- `core/creators.go:93-100` `CommandServices`（可全删）

先用 `go list -deps ./main | sort` 存基线，裁剪后再比。裁剪完编译：

```
CGO_ENABLED=0 go build -o xray.exe -trimpath -buildvcs=false -ldflags="-s -w -buildid=" -v ./main
```

大块优先砍：`transport/internet/finalmask` 632KB、`proxy/tun` 432.6KB、`transport/internet/masque` 249.8KB、
`transport/internet/xdrive` 187.9KB、`transport/internet/hysteria` 143.3KB、`proxy/shadowsocks_2022` 129.1KB、
`transport/internet/splithttp` 122.2KB、`proxy/vmess` 88.7KB、`proxy/wireguard` 77.8KB。
`proxy/vless`（190.2KB）、`transport/internet/tls`（74.3KB）、`transport/internet/reality`（25.9KB）、
`transport/internet/websocket`（27.7KB）这种主线别急着动。

## 4. Rust 工程骨架（建议 workspace）

```
rust-core/
  crates/
    core/        # Instance 生命周期，对应 core/xray.go:144 New()
    config/      # serde 结构：与 Xray JSON 字段名 1:1
    proxy/       # socks5、vless（encoding/addons/vision）
    transport/   # raw、tls、reality、websocket、httpupgrade、xhttp
    router/ dns/
  tests/interop/ # 与 Go xray 的双向对拍
```

依赖：tokio、bytes、serde/serde_json、thiserror、rustls/tokio-rustls、x25519-dalek、sha2、hmac、
uuid、blake3、rand。trait 大致：`Inbound::accept`、`Outbound::dial`、`Transport::dial/listen`、
`Security::wrap`；用静态 registry 复刻 core 的 creator map。

## 5. 竖切实施顺序（每步都可验收）

1. M0 配置层：读 JSON、`xray run -test -c` 的退出码一致、`xray version` 文本格式一致。
2. M1 本地闭环：`socks` inbound → `freedom` outbound（direct），curl 走本地 SOCKS 成功。
3. M2 最小协议：`vless` outbound → `raw` TCP（无 TLS），对 Go xray 服务端跑通。
4. M3 安全层：`tls` → `reality`（最大坑，见下）。
5. M4 流/传输：`xtls-rprx-vision` → `xhttp` → `websocket` → `httpupgrade`。
6. M5 周边：router、dns、sniffing、mux/xudp。其余协议永不加入。

验收每一步都跑四向矩阵：Rust client ↔ Go server、Go client ↔ Rust server（TCP；必要时 UDP），
随机 payload、1MB/100MB、半关闭、错 UUID 负例；golden vector 从 `proxy/vless/encoding/encoding_test.go`
拷（请求头编码可逐字节比）。

## 6. 优先级最高的坑

1. REALITY 的 ClientHello（uTLS 指纹）：标准 rustls ClientHello 会被指纹，需 patch/自绘 ClientHello；
   这是 Rust 侧最贵的一块，先做技术验证再排期。
2. `xtls-rprx-vision`：Linux splice 零拷贝，按平台分实现，先做纯 read/write 版。
3. VLESS 新加密（`proxy/vless/encryption`，X25519）最后做，配置里没有就不做。
4. 配置里的 `flow` / `network` / `security` 是隐式依赖，漏一个就连不上。
5. 现成 Rust 参考：xray-rs（1:1 Xray-core 重写）、xray-lite（VLESS+REALITY+XHTTP）、tachyon-core（纯 Rust）。
   先看它们的协议实现和基准，别闭门造车。
