# 移动端网络切换 / 抖动稳定性优化

目标：移动网络切换（Wi-Fi ↔ 5G）、信号抖动时，不再复用旧网络上的死连接，并且失败能快速收敛。

## 改动

### 1. 网络变化通知入口

- 新增 `common/netmon`：轻量 `Subscribe` / `Notify` / `Epoch` 通知总线。
- 新增公开 API `core.NotifyNetworkChanged()`：清 `common/net` 的本地 IP 缓存并通知全部订阅者。
- 移动端嵌入时，在 Android `ConnectivityManager.NetworkCallback`（或 iOS `NWPathMonitor`）回调中调用：

  ```kotlin
  core.NotifyNetworkChanged()
  ```

### 2. 全量失效

- `transport/internet/splithttp`：每个 `dialer` 在 `NewDialer` 时订阅通知；收到通知立即 `resetXmux()`：
  清空 `d.xmux` 中全部 `XmuxManager`，`detachClients()` 后 `closeXmuxClients()` 关闭旧连接并标记 `NotUsed`。
  下一次 `Dial` 会重建全新的 `XmuxManager`。`Close` 时退订，避免泄漏。
- `app/dns/cache_controller.go`：`CacheController.Purge()` 清空 `ips` / `dirtyips` / watermark，并用 `generation`
  阻止旧的后台 migration 把旧结果 flush 回新缓存。创建时订阅 netmon，`Close` 时退订。
- `proxy/vless/multiplex`：`Client.Reset()` -> `Pool.Reset()`，关闭并丢弃全部 worker，下次逻辑流重新建物理连接。
- `common/net.ClearLocalIPCache()`：清 `net.InterfaceAddrs` 的 1 分钟本地 IP 缓存。

### 3. 快速失败

下面的收紧只在 `core.NotifyNetworkChanged()` 被调用过（`netmon.Epoch() > 0`）后生效，是移动端嵌入的 opt-in；
未调用时完全保持原默认，不给桌面/服务器带来全局劣化。

| 位置 | 原默认（未 opt-in） | 移动模式（Notify 后） |
|---|---:|---:|
| XHTTP `OpenStream` 等 `gotConn.Wait()` | 无超时 | 8s (`openStreamConnectionTimeout`)，超时取消请求并 `closed.Store(true)` |
| XHTTP H2 `ReadIdleTimeout` 默认 | 45s (`net.ChromeH2KeepAlivePeriod`) | 10s (`defaultH2ReadIdleTimeout`) |
| HTTP/1.1 Transport ResponseHeaderTimeout | 未设置 | 10s |
| TCP KeepAliveConfig 默认 | Idle 45s / Interval 45s / Count -1 | Idle 15s / Interval 5s / Count 3 |
| Linux `TCP_USER_TIMEOUT` 默认 | 0（内核默认，可能数分钟） | 15000ms |

HappyEyeballs `tryDelayMs` 的全局默认已回退为 0（关闭），不做隐式修改；需要时仍可在 `sockopt` 中显式设置。

### 4. packet-up 重试 + 服务端去重

- 客户端 `postPacketWithRetry`：同一 `seq` 最多尝试 3 次，退避 200ms、400ms；只重试临时网络错误（net.Error / EOF / HTTP 408、425、429、5xx），
  4xx 等永久错误立即返回；等待用 timer + `ctx.Done()` select，取消即停；用 `buf.FromBytes` 零拷贝视图，不再每 attempt 多复制一次。
- 服务端 `uploadQueue.reserveSeq`：`seen` 集合 + `nextSeq` 去重。重复的 POST 返回成功（HTTP 200），不会重复入队；
  已被消费或已入队的 `seq` 不会再次读给上层，数据不会重放。
- 这样一次丢包/丢响应不会像以前一样直接 `uploadPipeReader.Interrupt()` 打断整个 stream。

### 5. 推荐的移动端 XHTTP 配置（不改全局默认）

```json
{
  "xhttpSettings": {
    "mode": "packet-up",
    "xmux": {
      "maxConnections": 2,
      "hMaxRequestTimes": "100-300",
      "hMaxReusableSecs": "60-120",
      "hKeepAlivePeriod": 15
    }
  },
  "sockopt": {
    "tcpKeepAliveIdle": 15,
    "tcpKeepAliveInterval": 5,
    "tcpUserTimeout": 15000,
    "tcpMptcp": true
  }
}
```

## 验证

- `go build ./...` 通过。
- 新增单元测试：`common/netmon` 订阅/退订、`CacheController.Purge`、XHTTP `resetXmux` 网络变化、`OpenStream` 8s 超时、`postPacketWithRetry` 3 次、`uploadQueue` 重复/乱序去重。
- 定向 `infra/conf`、`proxy/vless/multiplex`、`transport/internet`、`transport/internet/splithttp` 单测通过；`-race` 通过。
- 已知基线：完整的 `go test ./transport/internet/splithttp` 仍会触发 `Test_ListenXHAndDial_H2C`（404→502）和 `Test_ListenXHAndDial_QUIC`（timeout / closed pipe）失败，与本轮改动无关。
