# Bray-Core 精简结果（Go 版 Xray-core）

## 保留范围

- 协议：VLESS、socks、http、dokodemo-door、freedom、blackhole、loopback、dns outbound。
- 传输：raw(TCP)、XHTTP、WebSocket、gRPC。
- 安全层：TLS、REALITY、VLESS Encryption。
- 功能：XUDP、mux、DNS、router/routing、TLS 工具命令。

## 已移除

- 协议：vmess、trojan、shadowsocks、shadowsocks_2022、hysteria、masque、tun、wireguard。
- 传输：kcp、httpupgrade、hysteria、masque、xdrive、finalmask。
- 命令：`xray api`、`xray wg`。
- 应用/接口：`app/commander`（gRPC API）、`app/metrics`（Prometheus）、`app/version` 及其配置加载器；`log/observatory/proxyman/router/stats` 的 command 子包。
- 相关测试与配置加载器、`core/creators.go` 注册表、`core/transports.go` 注册表已同步清理。

## 构建

```powershell
go build -o xray.exe -trimpath -buildvcs=false -ldflags="-s -w -buildid=" ./main
```

## 验证

- `go build ./...` 通过。
- `go test -run '^$' ./infra/conf ./core ./testing/scenarios` 通过。
- `go test ./infra/conf` 通过。
- `xray run -test -c <config>` 输出 `Configuration OK.`。
- 本地 socks5 → VLESS(raw) → freedom → HTTP 实测返回 `HTTP/1.0 200 OK`。

## 体积

- 裁剪前：32,503,296 字节。
- 裁剪后：25,986,560 字节（约 -20%）。
- `go list -deps ./main`：627 → 534。
