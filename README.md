# Bray-Core

[![Build and Release](https://github.com/Maolaohei/Bray-Core/actions/workflows/release.yml/badge.svg)](https://github.com/Maolaohei/Bray-Core/actions/workflows/release.yml)

Bray-Core 是面向 **VLESS + XHTTP** 场景精简和优化的 [Xray-core](https://github.com/XTLS/Xray-core) 分支。保留常用传输层、TLS/REALITY、XUDP/mux、DNS 与路由分流，同时移除不使用的协议和外围模块，降低体积与维护面。

## 特性

- **协议精简**：只保留 VLESS、socks、mixed、http、dokodemo-door 入站，以及 freedom、blackhole、loopback、dns、vless 等常用出站。
- **传输保留**：RAW/TCP、XHTTP（含 packet-up、stream-up、stream-one 与 XMUX）、WebSocket、gRPC。
- **安全层完整**：TLS、REALITY、VLESS Encryption、`xtls-rprx-vision`。
- **基础能力**：XUDP、mux、DNS、路由分流、TLS 工具命令。
- **TUN 入站**：`proxy/tun` 支持 Linux、macOS、Windows、FreeBSD 与 Android（`xray.tun.fd`），覆盖 TCP、UDP 与本地 ICMP Echo。
- **性能优化**：覆盖 XHTTP、VLESS 编解码、数据面复制与 DNS 排序热路径。
- **内核防护（Linux，可选）**：eBPF/XDP 在网卡收包路径丢弃扫描包、非法 TCP flags 与异常 UDP，并支持每源 SYN 令牌桶限速；默认关闭，不影响非 Linux 构建。
- **兼容 Xray 配置**：继续使用 Xray JSON 配置格式，VLESS 出站使用扁平 `settings` 字段（旧版嵌套 `vnext` 已移除）。

## 保留与移除范围

| 类别 | 保留 |
| --- | --- |
| 入站 | `vless`、`socks`、`mixed`、`http`、`dokodemo-door`、`tun` |
| 出站 | `vless`、`freedom`、`blackhole`、`loopback`、`dns`、`socks`、`http` |
| 传输 | `raw`/`tcp`、`xhttp`、`websocket`、`grpc` |
| 安全 | `tls`、`reality`、VLESS Encryption、Vision |
| 功能 | XUDP/mux、DNS、router/routing、TLS 工具 |

已移除：vmess、trojan、shadowsocks、shadowsocks-2022、hysteria、masque、wireguard，以及 KCP、HTTPUpgrade、XHTTP finalmask、`xray api`、`xray wg`、Prometheus metrics 等。

详细裁剪记录见 [docs/go-trim-result.md](docs/go-trim-result.md)。
2026-12-21 恢复了 TUN 入站并优化其热路径，见 [docs/xray-tun-restore-optimization.md](docs/xray-tun-restore-optimization.md)。

## 性能优化

优化遵循保持协议兼容、线协议不变、失败路径行为不变的原则，未引入新的外部依赖。

| 场景 | 优化前 | 优化后 | 提升 |
| --- | ---: | ---: | ---: |
| CopyOption 处理（64 chunk） | 867 ns / 9 allocs | 439 ns / 3 allocs | 约 1.97× |
| `RandBetween` | 96.6 ns / 3 allocs | 64.6 ns / 0 allocs | 约 1.50× |
| DNS 默认客户端排序 | 125.3 ns / 5 allocs | 4.21 ns / 0 allocs | 约 29.7× |
| Vision addons 编码 | 60.3 ns / 1 alloc | 3.38 ns / 0 allocs | 约 17.8× |
| Vision addons 解码 | 89.0 ns / 2 allocs | 31.3 ns / 1 alloc | 约 2.84× |
| MultiLengthPacketWriter | 9289.8 MB/s | 9771.9 MB/s | 约 +5.2% |
| XHTTP 默认值读取（5 项） | 68.1 ns / 5 allocs | 2.22 ns / 0 allocs | 约 30.7× |
| XHTTP 顺序上传队列（32 包） | 5841 ns / 65 allocs | 2828 ns / 0 allocs | 约 2.07× |

主要改动：

- `common/buf`：复制热路径用直接字段替代逐 chunk 闭包调用。
- `common/crypto`：`RandBetween` 改为安全拒绝采样，消除 `big.Int` 分配。
- `app/dns`：无 `domainMatcher` 时缓存默认客户端顺序，日志关闭时跳过参数构造。
- `proxy/vless/encoding`：Vision addons 增加固定字节快速路径，UDP 多长度帧避免整包复制。
- `transport/internet/splithttp`：默认参数改为包级只读值，顺序上传队列增加 fast path，减少格式化与随机数开销。

完整基准、复现命令和稳定性说明见 [docs/performance-optimization-result.md](docs/performance-optimization-result.md)。

## 移动端网络切换稳定性

- 新增 `core.NotifyNetworkChanged()` 入口，供 Android `ConnectivityManager.NetworkCallback` / iOS `NWPathMonitor` 调用；收到通知后清空 XHTTP XMUX、DNS 缓存和 VLESS mux 连接池。
- 移动模式启用快速失败超时（XHTTP `OpenStream` 8s、H2 `ReadIdleTimeout` 10s、HTTP/1.1 `ResponseHeaderTimeout` 10s、TCP KeepAlive 15s/5s/3）。
- XHTTP `packet-up` 支持同 seq 最多 3 次重试及服务端 `uploadQueue` 去重。
- 只有调用 `core.NotifyNetworkChanged()` 后才切换到移动模式；未调用时保持原默认，不影响桌面与服务端。接入方式与推荐配置见 [docs/mobile-stability-optimization.md](docs/mobile-stability-optimization.md)。

## eBPF/XDP 内核防探测（Linux，可选）

在配置顶层加 `xdp` 块即可启用。程序编译为 BPF ELF 并嵌入二进制，用纯 Go 的 `cilium/ebpf` 加载；不依赖用户态代理进程，不写 `xdp.enabled` 时完全不走这条路径。

```json
{
  "inbounds": [{ "protocol": "vless", "port": 443, "settings": {} }],
  "xdp": {
    "enabled": true,
    "interfaces": ["eth0"],
    "udpPorts": [8443],
    "synRateLimit": { "perSecond": 20, "burst": 200 },
    "dropInvalidTCPFlags": true,
    "udpFilter": true,
    "exemptCIDRs": ["10.0.0.0/8"],
    "statsInterval": 30,
    "strict": false
  }
}
```

- `allowedPorts` 留空时自动从 `inbounds[].port` 收集（支持端口范围）；显式写 `allowedPorts` 则覆盖。
- `synRateLimit` 仅对纯 SYN 生效，按源 IP（IPv4/IPv6 分开）使用令牌桶；`udpPorts` 可单独列出 UDP 端口，或为 `allowedPorts` 中的端口追加 UDP 白名单。
- 仅保护命中端口集合的流量，其余全部 `XDP_PASS`；非 Linux 返回不支持，默认 fail-open，`strict: true` 才中止启动。
- 需要 root 或 `CAP_BPF` + `CAP_NET_ADMIN`；先尝试 native XDP，驱动不支持自动回退 generic 模式。
- 只做 L3/L4 ingress 过滤，不解密 TLS，也拦不住已占满带宽的流量；L7 探测仍由 REALITY/XHTTP 负责。
- 已在 Debian 13 / Linux 6.12 / `virtio_net` 的真实 VPS 上验证 native driver mode 挂载、生产流量放行、非法报文丢弃与每源 SYN 限速。上线前请确认受保护端口在主机防火墙中同样放行，并为共享出口 NAT、反向代理或健康检查配置合适的限速与 `exemptCIDRs`。

完整字段、BPF maps、构建命令与 Linux 实机验证结果见 [docs/xdp-kernel-defense.md](docs/xdp-kernel-defense.md)。

## 构建

需要 Go 1.27 或更高版本（以 `go.mod` 为准）。

```powershell
git clone https://github.com/Maolaohei/Bray-Core.git
cd Bray-Core
go build -o xray.exe -trimpath -buildvcs=false -ldflags="-s -w -buildid=" ./main
```

Linux / macOS：

```bash
go build -o xray -trimpath -buildvcs=false -ldflags="-s -w -buildid=" ./main
```

Windows amd64 精简构建约 26 MB，比裁剪前的同参数构建减少约 20%。

## 快速开始

下面是最小化配置：本地 socks 入站（`127.0.0.1:10808`），通过 VLESS + XHTTP + TLS 出站，直连出站用于分流。把 `YOUR_SERVER`、`YOUR_UUID`、`example.com` 和证书校验参数替换成自己的值。

```json
{
  "log": { "loglevel": "warning" },
  "inbounds": [
    {
      "tag": "socks-in",
      "protocol": "socks",
      "listen": "127.0.0.1",
      "port": 10808,
      "settings": { "udp": true }
    }
  ],
  "outbounds": [
    {
      "tag": "proxy",
      "protocol": "vless",
      "settings": {
        "address": "YOUR_SERVER",
        "port": 443,
        "id": "YOUR_UUID",
        "encryption": "none"
      },
      "streamSettings": {
        "network": "xhttp",
        "security": "tls",
        "tlsSettings": { "serverName": "example.com" },
        "xhttpSettings": { "path": "/x", "mode": "auto" }
      }
    },
    { "tag": "direct", "protocol": "freedom" }
  ]
}
```

保存为 `config.json` 后检查配置：

```powershell
.\xray.exe run -test -c .\config.json
```

启动：

```powershell
.\xray.exe run -c .\config.json
```

说明：

- 访问公网目标时，VLESS 出站需要配置 TLS、REALITY 或 VLESS Encryption。
- 使用 `geoip:` / `geosite:` 路由规则时，需要将 `geoip.dat`、`geosite.dat` 放在可执行文件目录或资源目录。
- `xtls-rprx-vision` 通过 VLESS 出站 `settings.flow` 配置；使用前请确认服务端支持对应 flow。

## 发版

推送代码不会自动发布 GitHub Release。在 GitHub 创建并发布 Release 后，仓库的 `Build and Release` GitHub Actions 工作流会自动构建并上传各平台压缩包及校验文件（Windows、Linux、macOS、FreeBSD、OpenBSD、Android 等）。

## 目录

```text
main/                         程序入口与命令
core/                         核心注册与运行
proxy/vless/                  VLESS 入站、出站与编解码
transport/internet/splithttp/ XHTTP 传输
transport/internet/           其他传输与 TLS/REALITY
app/dns/                      DNS 服务
app/router/                   路由分流
app/xdp/                      eBPF/XDP 内核防探测与限速
proxy/tun/                    TUN 入站与用户态 TCP/IP 栈
infra/conf/                   JSON 配置解析
docs/                         裁剪记录与性能报告
```

## 测试

```powershell
go test -count=1 ./common/buf ./common/crypto ./proxy/vless/encoding
go test -count=1 ./app/xdp ./infra/conf ./main
go test -count=1 ./testing/scenarios -run '^TestVless$'
```

DNS 与 XHTTP 的完整测试中有一部分用例依赖外网或本地端口时序，在不同环境下可能出现基线已有的波动。

## 许可证与致谢

本项目基于 [XTLS/Xray-core](https://github.com/XTLS/Xray-core)，遵循 [Mozilla Public License 2.0](LICENSE)。感谢 Xray-core 及其依赖项目作者。
