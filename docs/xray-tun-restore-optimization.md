# Xray-core TUN 恢复与热路径优化

日期：2026-12-21
环境：Windows amd64，Go 1.27.0，Intel Core i5-13600KF

## 恢复范围

- 从 `5f25e001^` 恢复 `proxy/tun/` 全部文件，以及 `infra/conf/tun.go`、`infra/conf/tun_test.go`。
- `core/creators.go`：注册 `tun.Config` 的 inbound creator。
- `infra/conf/xray.go`：注册 `tun` 配置 loader。

## 优化内容

### TCP 发送路径（`proxy/tun/tcp_lightweight.go`）

- `tcpConn` 增加 `tx` / `control` 两块头部 scratch：`WriteMultiBuffer` 的数据段和
  `send` / `sendAck` 等的控制段不再把局部 header 数组传给 `Tun.WritePacket` 后逃逸到堆。
- `tcpConn.parts` 复用 `[tcpParts][]byte` scatter list，去掉每次写入时 `room`
  栈数组逃逸的分配。
- `tcpConn.sndQueueBuf [4]*buf.Buffer` 为短写队列提供内联容量，并在队列排空后恢复。

### UDP 路径（`proxy/tun/stack.go`、`proxy/tun/udp_fullcone.go`）

- `sendUDP` 的 IPv4/IPv6 + UDP header scratch 改用 `sync.Pool`；复用前显式清零
  UDP checksum 字段（原先依赖零值数组，复用后会算错 checksum）。
- `packetQueue` 增加单元素 `head` 快路，队列只有一个包时不再为 `items` 分配 slice；
  排空后 `items` 仍为 nil，不保留流量后的存储。
- `udpConnectionHandler.udpConns` 的 key 改为 `netip.AddrPort`；`stack.handleUDP`
  走 `handlePacket` 的 netip 快路，不再为每个包构造 source `net.Destination`。
  `data.UDP` 仍按包分配独立 `*net.Destination`（调用方可能修改其 Address）。
- `writeUDP` / `udpDestination` 使用新增的 `common/net` 无分配转换 helper：
  `IPAddressFromAddr(netip.Addr)`、`AddrFromAddress(Address)`。

### 基准（`proxy/tun/bench_test.go`）

- 新增 `BenchmarkTCPWrite`、`BenchmarkTCPRead`、`BenchmarkUDPWrite`、`BenchmarkUDPRead`。

## 基准对比

同一台机器、同一份 `bench_test.go`；基线 worktree 为 `5f25e001^`，命令：

```bash
go test -run '^$' -bench 'Benchmark(TCP|UDP)' -benchmem -benchtime=1s -count=3 ./proxy/tun
```

下表为 3–5 次运行的中位数（全包数字包含基准自身每轮 `buf.FromBytes` 的 48 B / 1 alloc 输入）：

| 基准 | 优化前 | 优化后 | 变化 |
|---|---:|---:|---:|
| `BenchmarkTCPWrite`（32 KiB） | 3433 ns/op，9545 MB/s，2152 B，27 allocs | 2896 ns/op，11314 MB/s，48 B，1 alloc | ns −15.6%，吞吐 +18.5%，allocs −96.3% |
| `BenchmarkTCPRead`（1400 B） | 243 ns/op，5766 MB/s，168 B，3 allocs | 178 ns/op，7901 MB/s，56 B，2 allocs | ns −26.7%，吞吐 +37.0%，allocs −33.3% |
| `BenchmarkUDPWrite`（1200 B，writeUDP） | 135 ns/op，8879 MB/s，56 B，3 allocs | 97 ns/op，12352 MB/s，0 B，0 allocs | ns −28.2%，吞吐 +39.1%，allocs −100% |
| `BenchmarkUDPRead`（1200 B） | 255 ns/op，4710 MB/s，120 B，8 allocs | 121.5 ns/op，9874 MB/s，76 B，3 allocs | ns −52.3%，吞吐 +109.7%，allocs −62.5% |

这些是本地热循环微基准，不代表真机端到端吞吐；真机效果未测。

## 验证

- `go build ./...` 通过
- `go test ./common/net ./proxy/tun` 通过（含全部原有 `proxy/tun` 测试）
- `go test -race ./common/net ./proxy/tun -run 'TestIPAddressFromAddr|TestAddrFromAddress|TestPacketQueue|TestUDP|TestTCP'` 通过
- `go vet ./common/net ./proxy/tun` 通过
- 新增 `common/net/address_netip_test.go` 覆盖两个新 helper 的 IPv4、IPv6、IPv4-mapped IPv6 和 domain 输入

## Android 构建

- 临时把 `AndroidLibXrayLite-Bray-Core-/go.mod` 的 `github.com/xtls/xray-core` replace 指向本地
  `../Bray-Core`，按 README 的 gomobile 命令重编 `libv2ray.aar`（51,494,537 B，
  SHA-256 `DB91793BD803C33FB3568451AEC5F52C2B28635D9AAC3A1743BA864E8AB05C8C`），
  已同步到 `v2rayNG/V2rayNG/app/libs/libv2ray.aar`；旧包备份为
  `release-backup-2026-12-21/libv2ray-before-tun.aar`。重编后 go.mod 已还原。
- 重编的 `libgojni.so` 中已确认包含 `xray.tun.fd` / `proxy/tun` / `infra/conf/tun` 字符串。
- `gradle :app:assembleFdroidDebug` 成功；通用调试 APK：
  `v2rayNG/V2rayNG/app/build/outputs/apk/fdroid/debug/v2rayNG_2.4.7-fdroid_universal.apk`
  （100,186,014 B，SHA-256 `D45868E4BCD6AC2B2BC92D5E99FCCBB6CB5BCBB5EE2C4C44052B1CAD586711B7`）。
