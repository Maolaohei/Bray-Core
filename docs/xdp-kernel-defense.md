# Bray-Core eBPF/XDP 内核防探测（已实现）

状态：2026-12-20 已落地并在 Linux 7.3.9 内核（QEMU virt，x86_64）实机验证通过。
范围：Linux-only 可选子系统，默认关闭；Go 数据面保持 Xray-core 原生实现不变。

## 1. 它做什么

一个 `xdp_filter` 程序通过 `github.com/cilium/ebpf` 加载并挂到指定网卡的 ingress XDP hook。只有目的端口命中受保护端口集合的 TCP/UDP 包才进入规则判断，其余一律 `XDP_PASS`：

1. 以太网 / 最多两层 802.1Q、802.1ad VLAN 解析；数据不够或解析失败 → PASS（fail-open）。
2. 只处理 IPv4（校验 version、IHL 20–60）与 IPv6（仅固定头，扩展头 → PASS）；IPv4 分片 → PASS。
3. 源地址命中 `exemptCIDRs` 或默认回环豁免（`127.0.0.0/8`、`::1/128`）→ PASS。
4. 目的端口不在 `xdp_ports` → PASS。SSH、DNS、出站 QUIC 等无关流量不碰。
5. TCP 受保护端口：
   - `dropInvalidTCPFlags` 开启时，丢弃 NULL（`0x00`）、Xmas（`0x29`）、SYN+FIN（`0x03`）、SYN+RST（`0x06`）、FIN+RST（`0x05`）。正常的 SYN、SYN+ACK、ACK、PSH+ACK 不误伤。
   - 纯 SYN（`SYN && !ACK`）且配置了 `synRateLimit` 时，过每源 IP 的 token bucket，超出则 DROP。
6. UDP 受保护端口：`udpFilter` 开启且该端口没有标记为 UDP 端口（`udpPorts`）→ DROP；否则 PASS。

DROP 在 XDP 点完成：native 模式下包在驱动收包路径被丢弃，不分配 `sk_buff`，不进内核协议栈，也不会到达 Xray inbound。驱动不支持 native 时自动回退 generic/SKB 模式（仍可过滤，但包已经分配过 `sk_buff`，收益小于 native）。

边界：XDP 只按 L3/L4 包头判断，不解密 TLS/REALITY、看不到 HTTP 语义，也不拦已经占满网卡链路的纯带宽流量。L7 主动探测仍由 REALITY/XHTTP 等协议层负责。

## 2. 配置

顶层新增可选 `xdp` 字段；不写时完全不启用。旧版 Xray 忽略未知顶层字段。

```json
{
  "inbounds": [
    { "protocol": "vless", "port": "443,10000-10010", "settings": { } }
  ],
  "xdp": {
    "enabled": true,
    "interfaces": ["eth0"],
    "udpPorts": [8443],
    "synRateLimit": { "perSecond": 200, "burst": 400 },
    "dropInvalidTCPFlags": true,
    "udpFilter": true,
    "exemptCIDRs": ["10.0.0.0/8"],
    "statsInterval": 10,
    "strict": false
  }
}
```

| 字段 | 说明 |
|---|---|
| `enabled` | 默认 false。true 才会加载并挂载。 |
| `interfaces` | 必填，网卡名列表；多网卡都写。不猜默认路由。 |
| `allowedPorts` | 受保护的目的端口数组。**省略时**由 `main` 从合并配置的 `inbounds[].port` 自动展开（支持 `"10000-10010"` 范围）；显式给出则覆盖，不自动合并。 |
| `udpPorts` | 允许到达的受保护 UDP 端口（如 QUIC/HTTP3 的 8443）。不在其中的受保护端口在 `udpFilter=true` 时 UDP 被丢弃。 |
| `synRateLimit` | `{perSecond, burst}`，每源 IP 独立 token bucket；省略或 `perSecond=0` 关闭。`burst` 为 0 时默认等于 `perSecond`；`burst` 可小于 `perSecond`，表示允许更小的瞬时突发但持续补充速率仍为 `perSecond`。IPv4 与 IPv6 分开计数。 |
| `dropInvalidTCPFlags` | 默认 true；显式 `false` 关闭非法 flag 丢弃。 |
| `udpFilter` | 默认 true；显式 `false` 时受保护端口上的 UDP 也全部放行。 |
| `exemptCIDRs` | 源地址 CIDR 白名单（IPv4/IPv6，LPM trie）。默认始终额外豁免 `127.0.0.0/8` 与 `::1/128`。 |
| `statsInterval` | 统计日志间隔（秒），默认 10。 |
| `strict` | false（默认）时加载/挂载失败只打 warning 并继续运行（fail-open）；true 时失败会中止启动。 |

注意：
- 用 iptables/nftables DNAT 转端口时，XDP 看到的是 DNAT 之前的 dport；`allowedPorts` 要写外网口实际命中的端口。
- 使用 `stdin:` 喂配置时不会二次读取 XDP 配置块（`startXray` 已消费 stdin），请用文件或 `-confdir` 启用 XDP。
- 非 Linux 平台 `xdp.Attach` 返回 `ErrUnsupported`，默认 fail-open（`strict:true` 则启动失败）。

## 3. 代码结构

```text
app/xdp/config.go              Config/SynRateLimit/StatsSnapshot/Handle，Validate、Normalized、默认值
app/xdp/loader_linux.go        go:embed ELF；cilium/ebpf 加载、native→generic 回退、填 map、Stats、周期日志、Close 解挂
app/xdp/loader_other.go        !linux stub，返回 ErrUnsupported
app/xdp/bpf/xdp_fw.bpf.c       XDP 程序源码（C，独立结构体，不依赖 vmlinux.h）
app/xdp/bpf/bpf_helpers.h      最小 BPF helper / map 定义
app/xdp/bpf/xdp_fw.bpf.o       已编译并入库的 BPF ELF（Linux 构建不需要 clang）
app/xdp/bpf_object_test.go     解析 ELF：program 类型、map 类型/大小校验
app/xdp/config_test.go         Validate / Normalized / 默认值测试
app/xdp/integration_linux_test.go  //go:build linux && xdp_integration：veth 真实挂载 + 原始帧注入
infra/conf/xray.go             Config 新增 XDP *xdp.Config `json:"xdp"`，Override 同步覆盖
infra/conf/xdp.go              XDPConfig 别名、(*Config).InboundPorts() 展开 inbounds[].port
infra/conf/xdp_test.go         JSON 解码、Override、InboundPorts、合并配置往返测试
main/xdp.go                    startXDP()：读合并配置的 xdp 块，自动填 allowedPorts，attach/严格/降级处理
main/run.go                    executeRun(): server.Start() 之前调用 startXDP()，成功则 defer Close()
```

`main` 的启动顺序：`startXray()` 创建 core server → `startXDP()` 在监听端口打开前把 XDP 挂上 → `server.Start()`。启动失败时 `xdpHandle` 随进程退出由内核自动解挂；正常退出走 `defer xdpHandle.Close()`（先 close XDP link 和 collection，再 `server.Close()`）。

### 3.1 BPF maps

| map | 类型 | key → value | max_entries | 说明 |
|---|---|---|---:|---|
| `xdp_ports` | HASH | `u16 dport`（host order）→ `u8 mask`（bit0 TCP，bit1 UDP） | 1024 | 受保护端口与协议掩码 |
| `xdp_syn` | LRU_HASH | `flow_key{__u32 addr[4]; __u32 family; __u16 dport; __u16 pad}`（24B）→ `{u64 last_ns; u32 tokens; u32 pad}`（16B） | 65536 | 每源 IP、每目的端口 SYN token bucket；LRU 自动淘汰 |
| `xdp_syn_limit` | HASH | `u16 dport` → `{u32 rate; u32 burst}`（8B） | 1024 | 每目的端口的 SYN 桶阈值；无条目或 rate=0 表示该端口不限速 |
| `xdp_stats` | PERCPU_ARRAY | `u32 index` → `u64` | 8 | 0 总包、1 非法 flag 丢弃、2 SYN 限速丢弃、3 UDP 丢弃、4 命中受保护端口；用户态对所有 CPU 求和 |
| `xdp_cfg` | ARRAY | `u32 0` → `{u32 syn_rate; u32 syn_burst; u32 tcp_flag_filter; u32 udp_filter}` | 1 | 内核程序运行时配置 |
| `xdp_exempt_v4` | LPM_TRIE（NO_PREALLOC） | `{u32 prefixlen; u32 addr}` → `u8` | 1024 | IPv4 源豁免 |
| `xdp_exempt_v6` | LPM_TRIE（NO_PREALLOC） | `{u32 prefixlen; u8 addr[16]}` → `u8` | 1024 | IPv6 源豁免 |

token bucket 用 `bpf_ktime_get_ns()` 单调时钟：`elapsed = now - last; tokens = min(burst, tokens + elapsed*rate/1e9)`；`elapsed >= 1s` 直接回满 `burst`；`tokens==0` 丢弃并计数，否则 `tokens--` 放行。同一源 IP 在多个 CPU 上并发命中时计数是近似值（非 spin-lock 原子桶），对 SYN flood 限速足够，不承诺精确整流。

`Stats()` 返回 `StatsSnapshot{Total, ProtectedHits, DropInvalidFlags, DropSYNRate, DropUDP}`。日志示例：

```text
xdp: attached to eth0 (driver mode)
xdp: filter active on [eth0=driver]
xdp: stats total=12345 protected=2345 drop_invalid_flags=17 drop_syn_rate=800 drop_udp=5
```

## 4. 构建

仓库已包含 `app/xdp/bpf/xdp_fw.bpf.o`，普通构建不需要 clang：

```bash
go build ./...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./main
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./...
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build ./...
```

只有修改 BPF C 源码后才重编对象（本次用 clang 23.1.7，Windows 主机同样可交叉编译 BPF ELF）：

```bash
clang -target bpfel -O2 -g -Wall -Werror \
  -I app/xdp/bpf -c app/xdp/bpf/xdp_fw.bpf.c -o app/xdp/bpf/xdp_fw.bpf.o
go test ./app/xdp   # 重新校验 ELF 与 Go 侧期望的 map 大小/类型
```

`cilium/ebpf v0.22.0` 是直接依赖，纯 Go，不引入 cgo；Linux 上通过 `//go:embed bpf/xdp_fw.bpf.o` 打进二进制。

## 5. 运行与验证

要求 Linux（推荐 5.15+，实测 7.3.9 virt）、root 或 `CAP_BPF` + `CAP_NET_ADMIN`。启动后加载器先尝试 `XDPDriverMode`（native），驱动不支持时回退 `XDPGenericMode`，日志写明实际模式。挂载不 pin，进程退出自动解挂；每次启动使用独立的新 map（不跨重启保留 SYN 桶）。

本次已执行并全部通过：

- Windows 本机：`go test ./app/xdp ./infra/conf`（配置校验、JSON/Override、merged-config 往返、ELF 解析）。
- 交叉构建：`go build ./...`（Windows amd64）、`GOOS=linux` amd64 与 arm64、`GOOS=darwin GOARCH=arm64`，均成功。
- Linux 7.3.9-0-virt（QEMU TCG，x86_64）内运行 `xdp_integration.test`（`-tags=xdp_integration`，静态交叉编译后送入 VM）：内核 verifier 接受程序；veth 上 native/driver 模式挂载成功，dummy 网卡上 native 失败后 generic 回退成功。原始以太网帧注入的实测计数：
  - 5 个非法 TCP flags（NULL/Xmas/SYN+FIN/SYN+RST/FIN+RST）到 443：`DropInvalidFlags=5, ProtectedHits=5`。
  - 正常 SYN/SYN+ACK/ACK/PSH+ACK 到 443：4 个全部放行，无丢弃。
  - IPv6 Xmas、802.1Q 封装的 IPv4 NULL：各 +1 flag drop。
  - 同样的非法 flags 到未保护端口 22：5 个全部放行，`ProtectedHits=0`。
  - UDP 到受保护且非 UDP 白名单的 443：3 个全丢；到 `udpPorts` 的 8443：2 个全放；到无关端口 53：3 个全放；`udpFilter=false` 时 UDP/443 放行。
  - 豁免 CIDR：IPv4 `/24` 与 IPv6 `/120` 命中源放行（非法 flags 与 UDP 均不丢）；同批次非豁免源照常丢弃（flags=2、udp=1、protected=3）。
  - SYN 限速 `perSecond=1, burst=4`：源 A 连发 8 SYN → 放 4 丢 4；源 B 连发 6 → 独立放 4 丢 2；IPv6 源连发 6 → 独立放 4 丢 2；源 A 的 10 个 SYN+ACK 全部放行；等待 1.1s 后源 A 再发 1 SYN 放行（桶回满）。
- 完整 `xray run`（Linux amd64 二进制，配置 `xdp.enabled=true`、`interfaces:["lo"]`、`allowedPorts` 留空自动从入站 10080 收集）：日志显示 `attached to lo (generic mode)`、`kernel defense attached on [lo]`，服务成功监听并每秒输出 XDP 计数，Ctrl-C 正常退出。

### 真实 VPS 实测（2026-12-20）

测试机：Debian 13 (trixie)，内核 `6.12.113+deb13-cloud-amd64` x86_64，1 vCPU / 967 MiB，网卡 `eth0` 为 `virtio_net`。测试二进制和临时配置只放在独立临时目录，没有改动生产 Web 服务、生产 Xray 和 SSH。

- **隔离功能套件**：在测试 VPS 上直接运行 Linux 集成测试二进制，全部通过（1.80s）：`bxdp0` veth 以 **driver mode** 挂载；`bxdum0` dummy 回退 **generic mode**；非法 flags/UDP/豁免 CIDR/每源 SYN 令牌桶及 Close 的计数与预期完全一致，退出后临时接口自动消失。
- **真实 `eth0` native 挂载**：用新构建的完整 `xray-xdp` 二进制，临时配置 `interfaces:["eth0"]`、`strict:true`、`synRateLimit:{perSecond:1,burst:1}`，监听一个空闲且 iptables 已放行的测试端口。日志显示 `attached to eth0 (driver mode)`，`ip link show eth0` 可见 `xdp` 和 `prog/xdp ... name xdp_filter ... jited`。
- **放行与端到端**：由另一台 Linux 主机向公网 `eth0` 发起真实 HTTP 请求（临时 Xray 的 dokodemo-door 转发到本机 Python HTTP 服务），返回 `HTTP 200` 和正确内容；Xray 访问日志记录到外部客户端地址，XDP `ProtectedHits` 同步增加，`DropSYNRate=0`。生产 SSH/Caddy/Xray 全程保持监听。
- **真实网卡限速**：令牌桶已满时从外部主机并发发起 8 个短超时 TCP 连接，结果恰好 1 个成功读取 HTTP 200、7 个超时；XDP 计数恰好 `drop_syn_rate=7`，Xray 只接受 1 条新连接。等待 >1s 桶回满后再发单个请求恢复 `HTTP 200`，`drop_syn_rate` 保持 7。
- **真实网卡原始包丢弃**：从外部主机发送 5 个非法 TCP flags 报文（NULL、Xmas、SYN+FIN、SYN+RST、FIN+RST）和 3 个 UDP 报文到同一受保护端口；XDP 计数从 `drop_invalid_flags=0, drop_udp=0` 精确变为 `5` 和 `3`，且没有产生新的 Xray 接受日志。期间 `ProtectedHits` 也按命中包数增加，说明这些包确实到达了 `eth0` 的 XDP ingress 钩子。
- **清理**：停止临时 Xray 后 `eth0` 的 XDP 已自动解挂；临时 HTTP 服务停止，测试端口全部关闭，临时目录删除。复查 Caddy、生产 Xray 进程与监听端口正常。测试期间未修改 iptables，未把测试配置写入生产配置目录。

注意：该 VPS 的 iptables `INPUT` 默认策略为 `DROP`，因此测试端口必须已在 iptables 放行，才能完成 XDP 之后的 TCP 握手；这正好也验证了 XDP `PASS` 后数据包继续进入内核防火墙。此轮未测生产端口的真实代理协议握手，也未做吞吐/CPU 基准；不要在生产 1 vCPU VPS 上直接做压测。

未在本次验证范围：物理网卡线速性能/吞吐对比（需要专用硬件与 pktgen/xdp-bench）、generic 之外的硬件 offload、大规模并发下的 token bucket 精确性、长期稳定性。仓库不附带自动启动的集成测试；真机复跑方式：

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -tags=xdp_integration -o /tmp/xdp_integration.test ./app/xdp
# 把二进制放进有 root 的 Linux VM/主机后：
/tmp/xdp_integration.test -test.v -test.run TestXDPIntegration
```

### 生产环境启用参考（2026-12-20）

- **切换方式**：保留原 Xray 二进制不动，新二进制独立安装（SHA-256 `fe51ad840ce18ccc49bc2af4b830b35efd3bc83a0bce0ac41f21b4f1518af895`，`1d51a97-dirty`），通过 systemd drop-in 覆盖 `ExecStart`；新增独立的 XDP 配置文件，不修改原配置文件。
- **生产策略**：`interfaces:["eth0"]`；保护实际对外提供 HTTPS 与代理服务的入站 TCP 端口；`udpPorts` 保留 Web 服务的 HTTP/3 端口；`synRateLimit:{perSecond:20,burst:200}`（按源 IP，纯 SYN）；非法 TCP flags 与受保护端口的非白名单 UDP 过滤开启；每 30 秒输出一次统计；`strict:false` 保持 fail-open，XDP 挂载失败时不影响代理服务启动。SSH、HTTP 及回环入站不在 XDP 限速集合内。
- **切换验证**：`systemctl restart xray` 后新服务为 active/running、`NRestarts=0`；日志显示 `xdp: attached to eth0 (driver mode)`，`ip link` 可见 `prog/xdp ... name xdp_filter ... jited`。Web 服务与 Xray 的全部监听端口正常，切换后 Xray 日志持续记录到成功代理请求，外部主机对受保护 TCP 端口的建连均成功。连续多个统计周期内 `total` 与 `protected` 持续增长，`drop_invalid_flags/drop_syn_rate/drop_udp` 均为 0，未出现启动或统计错误。
- **备份与回滚**：切换前完整备份原二进制、原配置目录、原 unit、iptables 快照和切换前状态，并提供可执行的 `rollback.sh`；回滚会移除 drop-in 与 XDP 配置、daemon-reload 并重启回原 Xray。部署未修改 iptables 与任何原有配置文件。
