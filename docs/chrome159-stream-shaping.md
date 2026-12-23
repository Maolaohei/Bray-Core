# 真实 Chrome 159 分阶段抓包与无随机填充的流式整形

> **后续变更：** `streamChunkPolicy: "source"` 已作为独立模式移除，不再维护。旧配置暂时仍可填写 `source`，但会输出一行 Warning，并映射为 `chromium` 策略运行；后续版本将移除该兼容映射，届时 `source` 会被拒绝。当前可选值为 `full`（或空）和 `chromium`。本文以下保留当时的 `source` 实验记录与测量结果，作为历史依据。

## 1. 结论与范围

本报告记录本机 Windows amd64、i5-13600KF、回环网络上的对照实验。目标是检验第 11/12 节固定 16,375 字节满帧原型与真实浏览器是否一致，并为“固定满帧本身成为统计特征”提供一个不注入随机字节的实现。

结论有三点：

1. **真实 Chrome 并不固定为 16,375 字节。** 8 KiB 的 `ReadableStream` 上传中，主要帧长是 8,192，但还混有 16,375、9、8,183 等；64 KiB 写入通常表现为四份近满帧加一个自然的小尾部，但尾部也会被浏览器网络栈合并或错位。三次完整运行中数值与请求时间均有波动。
2. **原 `full` 合批改善了帧数和吞吐机会，但不忠实地抹掉了源写入边界。** 2 MiB / 8 KiB 的旧路径常成为约 129 个 DATA（以 16,375 为主加一个 1,152 尾块），而 Chrome 是约 249–267 个混合尺寸帧；64 KiB 输入旧路径仍把全部字节当成连续流，没有保留每块 36 字节的自然尾块。另外，限时合批的并发调度本身会偶尔生成 8,201 / 9 之类的碎帧；这不是注入的随机噪声，但也说明旧实现的外观不稳定。
3. **新增 `streamChunkPolicy: "source"`**：只在真实写边界和 HTTP/2 帧上限处切分，不填零、不加 padding、不用随机数、不按定时器等待凑成满帧。64 KiB 写入得到四份 16,375 字节加 36 字节尾部，8 KiB 写入保持 8 KiB。实测中 `ours-source` 的 64 KiB 阶段与 Chrome 第二次运行同构（1×128 个 16,375 + 32 个 36），8 KiB 阶段主要为 8,192；仍出现过 8,191+1、35+1 的调度性边界裂片，所以它是结构约束而非逐字节复现 Chrome。默认 `full` 保持兼容，`source` 需要显式选择。

这里的“安全边界”仅是流量形态和数据完整性实验：不声称任何 DPI 规避成功率，也没有证明跨网络吞吐、功耗、丢包恢复或抗主动探测。证据证明的是本机一次/数次抓到的行为。

## 2. 可复现方法

### 2.1 工具

`tools/chromecapture` 是独立的本地实验程序，不参与生产构建或默认测试：

- `chrome.go`：启动本机 Chrome 的 `--headless=new` 一次性 profile，只访问回环 HTTPS；页面用 JS `fetch`/`ReadableStream`/`AbortController` 发起上传、下载、空闲与取消。`--disable-quic`、固定 localhost 使相关请求走 HTTP/2；证书为内存生成的 localhost 证书，仅该进程 pin/ignore。
- `h2server.go`：一个只实现本实验所需 HTTP/2 行为的回环 TLS 服务器。它记录收到的 DATA、HEADERS、SETTINGS、WINDOW_UPDATE、RST_STREAM、GOAWAY/PING，按需回显窗口、32 字节确认、可控下载块，不保存或打印上传载荷。客户端发来的 DATA padding 会被解析，在日志里分开记录 raw payload 长度、实际 DATA 长度和 padding。
- `trace.go`：在 socket 写读边界记录 TLS 记录头中的密文长度；TLS 在该进程终止，因此 H2 解析针对服务端解密后的明文。JSON **不包含**载荷、TLS 密钥或 cookie。
- `ours.go`：在本进程中运行当前仓库的 XHTTP 客户端，使用相同测试服务端和合成字节流；支持旧 `full` 合批、关闭和新的 `source` 策略。每个阶段建立一个新的逻辑/物理连接，且 stream-up 使用 GET 下载流 + POST 上传流的 XHTTP 自身形态。
- `analyze.py`：只读 JSON，按 Chrome 的 request path 或 ours 的运行标签分段，生成 DATA 非零帧数/长度直方图、phase 内 WINDOW_UPDATE、RST_STREAM 及服务端到客户端的 TLS 大记录直方图。生成物为 `docs/evidence/chrome159/summary.json`；不把输入载荷带入摘要。

固定参数：上传 2,097,152 字节；下载 16,777,216 字节；服务端下行块 16,375；上传应用块 8,192；空闲 1,500 ms；取消下载读取 262,144 后 abort；取消上传由 JS 以 8,192 字节、约 1 ms 一次推出并在约 80 ms 时 abort。`--idle-ms 1500` 是实验设置，默认值 50,000 不用于本报告。

实际版本：`C:\Program Files\Google\Chrome\Application\chrome.exe`，文件 ProductVersion **159.0.8154.113**。抓包元数据里的 `done_request_seen=true` 才计为完整运行。

### 2.2 抓包与汇总命令（工作区根目录）

```text
go build -o tools/chromecapture/chromecapture.exe ./tools/chromecapture
tools/chromecapture/chromecapture.exe -which chrome -out docs/evidence/chrome159/chrome-run1.json -idle-ms 1500 -upload-bytes 2097152 -download-bytes 16777216 -cancel-bytes 262144
tools/chromecapture/chromecapture.exe -which chrome -out docs/evidence/chrome159/chrome-run2.json -idle-ms 1500 -upload-bytes 2097152 -download-bytes 16777216 -cancel-bytes 262144
tools/chromecapture/chromecapture.exe -which chrome -out docs/evidence/chrome159/chrome-run3.json -idle-ms 1500 -upload-bytes 2097152 -download-bytes 16777216 -cancel-bytes 262144
tools/chromecapture/chromecapture.exe -which ours -out docs/evidence/chrome159/ours-full.json -idle-ms 1500 -upload-bytes 2097152 -download-bytes 16777216 -cancel-bytes 262144
tools/chromecapture/chromecapture.exe -which ours -ours-policy source -out docs/evidence/chrome159/ours-source.json -idle-ms 1500 -upload-bytes 2097152 -download-bytes 16777216 -cancel-bytes 262144
python tools/chromecapture/analyze.py docs/evidence/chrome159/chrome-run1.json docs/evidence/chrome159/chrome-run2.json docs/evidence/chrome159/chrome-run3.json docs/evidence/chrome159/ours-full.json docs/evidence/chrome159/ours-source.json --output docs/evidence/chrome159/summary.json
```

端口、临时 profile 路径和每次调度会变，因此帧长度主分布和控制事件数比某个单次延迟值更可复现。旧 `probe-*`、`ours-all*.json` 是开发中的工具回归样本（旧 schema、一次失败或未同步取消写入节奏），已从最终证据目录清除，不用于下表。

## 3. 分阶段对照

Chrome 一次运行接受若干本地 TCP；其中含约 5–65 ms 内失败的备用连接和一个空握手连接，这是浏览器自身行为。实际请求主要在两条连接：一条 `GET /` 页面后接 `POST /chrome-upload-bulk` 并在约 0.2 s 后关闭；第二条承担 64 KiB 上传、下载、空闲、取消和 `/done`。ours 的每个 stage 是新连接。下表只比较每个请求 stage 内的帧，不把连接复用数量当成 Chrome 与 ours 的直接差异。

### 3.1 启动与 SETTINGS

Chrome 与当前 Chromium profile 均发送：

```text
SETTINGS: HEADER_TABLE_SIZE=65536, ENABLE_PUSH=0, INITIAL_WINDOW_SIZE=6291456, MAX_HEADER_LIST_SIZE=262144
WINDOW_UPDATE(stream 0): +15663105
随后 SETTINGS ACK
```

服务端初始帧同样是 Go 1.27 net/http 形状：MAX_CONCURRENT_STREAMS=250、MAX_FRAME_SIZE=1,048,576、HEADER_TABLE_SIZE=4096、INITIAL_WINDOW_SIZE=1,048,576等。双方参数一致通过本次抓包确认；HEADERS 编码长度/顺序、HPACK 状态和请求头语义没有因此变成逐字节相同。Chrome 请求头还包含 `br,zstd`、`dnt`、`sec-*`、HeadlessChrome UA 等；这些不属于本轮整形，仍是外观差距。

### 3.2 上传：8 KiB 应用写入（2 MiB）

下表为收到的非零 DATA 帧；每种运行还有一个带 END_STREAM 的空 DATA 终止帧。所有列的 payload 总和均为 2,097,152；DATA 均无 PADDED 标志。

| 运行 | DATA 数 | 16,375 满块 | 8,192 块 | 其余 |
|---|---:|---:|---:|---|
| Chrome run1 | 260 | 26 | 175 | 59 个小/近整块（9、8183、36、18、8174、8156…） |
| Chrome run2 | 249 | 39 | 147 | 63 个混合小/近整块（9、8183、27 等） |
| Chrome run3 | 267 | 22 | 183 | 62 个混合小/近整块（9、27、8183、8165…） |
| ours `full`（旧默认） | 129（本次；也可能130并带调度裂片） | 128（偶有±1裂片） | 0 | 一个 1,152 尾块 |
| ours `source` | 256（本次8K stage出现255×8192+8191+1；stream-up为256×8192） | 0 | 主为8192 | 调度性1字节裂片 |

观察：

- Chrome 多数仍是 8,192，说明应用写入大小影响明显；但网络服务会合并/缓冲，出现近满帧 16,375、8,183、8,174 等和补齐边界产生的 9、18、27 等短帧。它们总和仍严格等于原载荷；不是把垃圾字节填进 wire。不同运行中满帧数量从22到39，说明不能把某一个抓包序列当稳定 golden。
- 旧 `full` 的 128 个同一尺寸满帧是当前实现最显著的统计特征；在另外的重复运行中还出现过 16,340+35 以及 8,858+8,453 等并发时序裂片，说明“总是精确 128×16375”也不成立，但主要模式仍过度整齐。
- `source` 消除了人为跨 Write 凑满帧；本次 8K 样本主要恢复成 8,192。net.Pipe/HTTP2 writer 边界偶发把最后一个 Write 切出1字节，这是调度现象，不能宣称完全无碎片。

### 3.3 上传：64 KiB 应用写入（2 MiB）

| 运行 | DATA 数 | 分布 |
|---|---:|---|
| Chrome run1 | 152 | 128×16,375 + 23×36 + 1×324（324恰为9×36被合并成一个DATA） |
| Chrome run2 | 160 | 128×16,375 + 32×36（32个64KiB块各自的自然余数） |
| Chrome run3 | 166 | 122×16,375 + 38×36 + 6×16,339（部分边界错位到满块前） |
| ours `full` | 约129–130 | 整个2MiB当连续流：如128×16,375 + 1×1,152，或少一个满块并裂片 |
| ours `source` | 160–161 | 本次主为128×16,375 + 31×36 + 35 +1；上一次为128×16,375 +32×36 |

这里 Chrome 的结构最清楚：`65,536 = 4×16,375 + 36`。run2 与 `source` 的主结构一致，说明从真实写入块推导帧边界比固定把总流切 16,375 更合理。Chrome 仍会因网络服务调度合并尾块/错位（run1/run3），Go 端 `source` 也会偶发35+1尾裂；这些是无注入噪声条件下的另一类自然差异。`source` 优点是不人为制造全部满帧，不是保证和 Chrome 等价。

### 3.4 下载（服务端到客户端，16 MiB）

两侧由同一个测试 H2 服务端发送相同配置（每 DATA 目标16,375），因此服务端到 Chrome 三次均为 **1024×16,401 字节 TLS 密文记录 + 1×9,242 尾记录**（16,401=16,375 payload+9 H2头+17 TLS1.3密文开销；9,242对应最后9,216 payload+26）。ours 下行多为约1019×16,401加若干首包/碎片和尾块，因为客户端窗口更新到达时间/值不同使测试服务端按可用窗口少发或多发，不能把它当成 Chrome 服务端输出基准。

关键是客户端回流控帧。phase 内（不含每个连接建立时固定的 stream0 +15,663,105）：

| 运行 | WINDOW_UPDATE | 增量总量 | 相对该请求的时间/形状 |
|---|---:|---:|---|
| Chrome run1 | 5流+2连接=7 | 31,489,261 | 约4.7，31.1，32.6，35.2，39.9，50.5，50.5 ms；流增量约3.147–3.153MB，连接增量约7.868MB |
| Chrome run2 | 7 | 31,489,261 | 约5.4，29.1，32.8，35.4，41.7，48.0，48.0 ms |
| Chrome run3 | 7 | 31,489,189 | 约4.7，19.5，22.1，24.2，30.4，35.1，35.1 ms；个别流增量3,152,192 |
| ours `full` / `source` | 各7 | 30,572,125（值恒为5×3,062,125+2×7,630,750，偶有调整的重复） | 常见约5，10，13，16，20，25，25 ms，更均匀且快于多数Chrome时点 |

结论：**更新次数相同（phase内均7），总预还额少约917KB（约2.9%），更新金额和聚集时序不同**。Chrome 的模式是到达后较快先发一轮，中段等待 JDK/浏览器消费再补，后段成簇；ours 的客户端读取循环更快、每次等额，呈现明显等间隔节奏。仅凭本次未证明这是可被利用的分类器，也不声称需“修正成 Chrome”；但它客观说明当前实现只匹配了窗口初值，未匹配运行期时序。服务端上述流量由一个简化实验服务器产生，真实 Chrome 面对不同生产 CDN/服务器输入时行为也可变。

### 3.5 空闲

Chrome 下载完成后脚本 `sleep(1500)`：这段期间抓到的 c2s 没有 PING、SETTINGS、WINDOW_UPDATE 或新流，约1.5s后同一已用连接开始 `/chrome-cancel-download`（stream5）。ours-idle 读取一个较小响应后等待约1,500ms，也无 PING/数据；随后客户端正常清理发送 `RST_STREAM(1, NO_ERROR)`，因为实验 harness 每个 stage 独立关闭。结论仅是纯读空闲不产生应用心跳/填充；不能把 ours 关闭行为误判为连接池缺陷。

### 3.6 取消下载（读取256KiB后 abort）

| | Chrome run1/2/3 | ours `full` / `source` |
|---|---|---|
| 反应 | 请求后 2.08 / 3.37 / 2.06 ms 发 `RST_STREAM(stream5, CANCEL)` | 请求后约0.5–1.7 ms 发 `RST_STREAM(stream1（单流）或伴stream3, CANCEL)`；偶发 stream-one 在已读完时发 `NO_ERROR` |
| 服务端已发送 | 此前发出40 / 78 / 41 个16,401 TLS大记录，取决于读取/窗口调度 | 此前约14–18个16,401 TLS大记录加若干首包碎片 |
| 后续 | 无 GOAWAY，连接继续承担cancel upload | ours该阶段连接关闭；stream-up同时取消GET/POST两流 |

双方都立即取消错误流而不是关闭整连接。Chrome只取消一个stream，但我们的 harness stream-up有伴随的GET，所以出现两个RST是流模型差异。Chrome服务器已发送数额波动近一倍，不能把40/78/41当固定阈值；能稳定观察的是 `CANCEL` 与毫秒级反应。

### 3.7 取消上传（约80ms后 abort）

| | Chrome三次 | ours `full` | ours `source` |
|---|---|---|---|
| 取消前DATA | 22×8,192，总计180,224字节 | 本次混合（例如8,192×50+16,375×7+8,201×6+9×1；字节约573,440，run间变化） | 多为8,192；本次55–61帧，约450KB–0.5MB |
| 终止顺序 | 22个DATA后一个空 `DATA(END_STREAM)` 再 `RST_STREAM(stream7,CANCEL)` | RST约80ms；有/无END取决于模式 | RST约80–81ms；stream-one无双RST，部分无END；stream-up伴随GET也收到RST |
| RST时刻 | 84.03 / 83.72 / 85.22 ms | ~80ms | ~80–81ms |

`source` 消除了旧合批在取消阶段出现的满帧/8K/两字节碎片交错，使取消前DATA回到应用写入粒度8KiB；但同样80ms内Go harness能推出约55–61帧，Chrome只推22帧。原因是JS `setTimeout(1)`不是1ms硬实时，而Go sleep/goroutine写出更快；因此**取消阶段帧数、发送字节和RST的相对时间不属于等价负载，不可声称已复现Chrome取消时序**。统一的是 shape family、RST CANCEL语义和约80ms触发窗口；若要严格比较取消需要由Brotli/调度条件相同的真实浏览器驱动或按Chrome实际发包节拍驱动ours。没有提交伪造中止/填大量垃圾来凑取消。

## 4. 整形设计与代码

### 4.1 原则

不是再挑一个新的固定长度，也不是从观测长度里随机抽样填字段。办法是把 HTTP/2 DATA 的分块依据还给真正产生数据的 Write 边界：

1. 写入器每次 `Write(p)` 是自然单位；若 `len(p)≤cap`，对应一个 DATA；若更大，仅按对端允许的 `maxFramePayload≤16,375` 切开，剩余部分是 `len(p)%cap` 的自然尾块。
2. 不跨写入等待凑满；不需要原来的500µs尾块定时器，因此稀疏小块不被延迟，也不需要随机 delay 抹平时间。
3. 不加密额外垃圾、不加 HTTP/2 padding、不改payload，SHA/内容语义不受影响。TLS1.3自身记录头是自然协议开销，不算填充。
4. 大块本就会产生连续近满帧，这是结构允许的（例如64KiB=4满+36）；若所有块都恰好满帧，那是因为上游写入本来如此，不从随机性制造第二种模式。

### 4.2 已实现接口

`h2Params` 新增字符串 `streamChunkPolicy`，仅接受 `full`、`source`：

```json
{"h2Browser":"chromium","streamChunkPolicy":"source"}
```

- 空或 `full`：保留原 `streamBodyReader` / `responseCoalescer` 的全帧合批与 `streamFlushDelayMicros` 旋钮。
- `source`：Chromium 且 HTTP/2/auto 的 `stream-up`、`stream-one` 上传用 `newStreamSourceChunkReader`；每次 Read 只调用一次 `net.Pipe.Read`，不设 deadline、不尝试二次填满。`maxStreamBufferBytes` 仍是上限。显式 `source` 优先于 `streamFlushDelayMicros`。
- 服务端若显式设 `source`：`chromiumResponseCoalescing` 返回 false，退出原固定帧 response coalescer，让 Go `net/http` 按 handler 写入自然发送。默认仍不启用该原型；服务器端未做等价于客户端的自定义边界切分。
- 未改 `packet-up`、H1/H3、TLS、HPACK 或生产协议语义。配置经过现有严格 `DecodeH2Params` 路径，非法值在加载期报错。

关键代码：`transport/internet/splithttp/h2config.go`（字段解析）、`client.go`/`dialer.go`（选择与客户端接线）、`stream_coalesce.go`（`streamSourceChunkReader`、`chromiumResponseCoalescing`）、`hub.go`（source 时跳过响应 full coalescer）、`stream_shape_test.go`（write边界、无填充字节一致性、配置值、策略选择）。

### 4.3 测试已覆盖

- `TestStreamSourceChunkReaderPreservesWriteBoundaries`：64KiB拆[16375×4,36]，20,000拆[16375,3625]，8,192序列及1,000+2,000小写入不合并；收集拼接后与原始字节完全一致。
- `TestStreamChunkPolicyDecode`：source被解析，非法值报 `expected full or source`。
- `TestStreamChunkPolicySelection`：Chromium空/full启用旧服务端合批，Chromium source/Firefox source不启用；避免source叠在两个整形器上。
- 本地真实抓包 `ours-source`：64KiB主要呈128×16,375+32×36，8KiB主要呈8,192，比full更忠实于输入。调度可产生尾块1字节分裂，测试的无竞争单读者行为不保证线上每个包严格等长。

### 4.4 本轮最终验证

- `go build ./...`、`go vet -copylocks=false ./transport/internet/splithttp/...`、`go vet ./common/http2/... ./infra/conf` 通过；相关新文件通过 `gofmt`；`git diff --check` 无错误。
- `go test -count=1 ./transport/internet/splithttp ./infra/conf ./common/http2 ./common/buf` 四包通过（约 12.2 / 2.2 / 3.8 / 0.3 s）。
- `go test -race -count=1 ./transport/internet/splithttp -run 'TestStreamSourceChunkReaderPreservesWriteBoundaries|TestStreamChunkPolicyDecode|TestStreamChunkPolicySelection|TestStreamFlushDelayConfigReachesClient'` 通过。
- 此次没有修改既有默认 `full` 路径。后续补充的 `source`/`full`/关闭三路同机基准见 §4.5；它只评估本地回环实现代价，不替代真实代理业务、CPU 利用率或公网性能。

### 4.5 `source` 的代价：本地回环批量吞吐、写大小和短往返

这是上一轮交付后的性能复查。全在同机 Windows amd64、i5-13600KF、Go 1.27（测试二进制报告 `GOMAXPROCS=20`）、真实 loopback TLS/XHTTP HTTP/2 上测量，**同一进程同时包含客户端、服务端和协议栈**。`full` 是 Chromium 合批；`source` 是 §4.2 的写边界策略；`uncoalesced` 留作参考，为 Chromium 加 `streamFlushDelayMicros:-1`。每项 `b.N` 内复用已预热的一条连接，结果取多个独立 Go `-count` 样本的中位数，并保留原始范围；服务端关闭日志、计时开始/停止由测试框架控制。下表是当前代码当前机器的观测，不与更早 §12 的绝对值拼接成提升倍数。

**批量单向吞吐**（每轮 2,096,000 字节；`-benchtime=500ms -count=5`；括号为五个样本的最小..最大 MB/s；最后列为整个测试进程每轮中位 allocs/op）：

| 方向/模式 | `full` 合批 | `source` | `uncoalesced` |
| --- | --- | --- | --- |
| 上传 stream-one | 477.1（458.3..508.4）MB/s；1,242 | 404.9（395.6..415.9）MB/s；1,777 | 412.4（317.8..437.1）MB/s；1,694 |
| 上传 stream-up | 493.8（476.9..547.7）MB/s；1,238 | 420.9（383.2..435.2）MB/s；1,802 | 416.3（396.3..424.3）MB/s；1,792 |
| 下载 stream-one | 601.8（567.6..604.4）MB/s；391 | 407.5（393.1..414.3）MB/s；770 | 404.7（368.1..408.5）MB/s；770 |
| 下载 stream-up | 608.5（597.1..612.4）MB/s；391 | 405.8（382.4..418.5）MB/s；770 | 381.7（324.2..404.9）MB/s；770 |

- 本轮回环上，`full` 的上传中位吞吐比 `source` 高约 17–18%，下载高约 48–50%。对应地，`source` 上传每轮分配计数多约 43–46%，下载约是 `full` 的两倍；字节分配中位数也更高。这里统计的是含两端的进程分配，不是客户端独有开销。
- `source` 与 `uncoalesced` 的批量吞吐在同一量级，本轮没有稳定的额外吞吐优势；其意义是保留有语义的写边界，不是加速。`source` 同时关闭服务端 Chromium 响应合批，故下载的代价尤其明显。默认继续保留 `full` 是有依据的。

**应用写大小**（同一上传批量，`-benchtime=300ms -count=3`；中位吞吐与整进程 allocs/op）：

| 模式/策略 | 8 KiB 写 | 64 KiB 写 |
| --- | --- | --- |
| stream-one `full` | 460.9 MB/s；1,229 allocs | 544.4 MB/s；1,015 allocs |
| stream-one `source` | 375.5 MB/s；1,774 allocs | 465.3 MB/s；1,025 allocs |
| stream-one `uncoalesced` | 403.0 MB/s；1,766 allocs | 494.7 MB/s；1,022 allocs |
| stream-up `full` | 460.8 MB/s；1,230 allocs | 521.6 MB/s；1,024 allocs |
| stream-up `source` | 411.1 MB/s；1,775 allocs | 504.5 MB/s；1,031 allocs |
| stream-up `uncoalesced` | 430.3 MB/s；1,789 allocs | 523.2 MB/s；1,026 allocs |

本机 64 KiB 写的中位吞吐比 8 KiB 写高约 13–24%。`source` 对 64 KiB 写几乎不再比 `full`/关闭多分配，因为源 Write 已经自然形成满帧；代价主要发生在较小、较碎的写：每轮要处理更多 DATA/TLS 记录和流控动作。在 8 KiB 写时 `full` 的合批确有吞吐收益；在 stream-up 的 64 KiB 写下 `full` 与 `source` 的吞吐已较接近。各样本原始最小/最大吞吐、ns/op 和 B/op 在对应 JSON 中；范围并非置信区间。

**短往返**（一个小消息经上传通道到回显后端并读回，`-benchtime=300ms -count=5`；下表为 ns/op 的中位数换算成 ms，是每次往返均值而非 p99）：

| 模式/策略 | 64 B | 1 KiB | 8 KiB |
| --- | --- | --- | --- |
| stream-one `full` | 1.027 ms | 1.022 ms | 1.047 ms |
| stream-one `source` | 0.043 ms | 0.041 ms | 0.083 ms |
| stream-one `uncoalesced` | 0.038 ms | 0.041 ms | 0.088 ms |
| stream-up `full` | 4.091 ms | 4.161 ms | 1.038 ms |
| stream-up `source` | 0.293 ms | 0.040 ms | 0.074 ms |
| stream-up `uncoalesced` | 0.116 ms | 0.040 ms | 0.071 ms |

- `full` 为短写等待凑帧，因此 64 B/1 KiB 的均值约 1 ms；这与其批量优势是同一机制的代价，不能既宣称合批提速又忽略小包延迟。`source` 不设等待 deadline，本轮 stream-one 小包约 0.04 ms，接近关闭合批。stream-up 的几个极小负载样本仍呈数十到数百微秒且波动较大（例如 `full` 64 B 的五个样本约 3.36–6.38 ms，`source` 64 B 约 0.24–0.96 ms）；不应外推成严格时延保证。
- 短往返时 `full` 的分配计数反而高于 `source`（例如 stream-one 64 B：8 vs 4 allocs/op），而大批量持续流时 `full` 的每轮分配更低。两种指标不能混读；本轮未做 CPU profile、RSS 曲线、吞吐/延迟与并发连接的联合实验。

**复现与边界。** 基准在 `transport/internet/splithttp/stream_wire_bench_test.go`，分别以 `-bench '^BenchmarkStreamWireThroughput$' -benchtime=500ms -count=5`、`-bench '^BenchmarkStreamWireUploadWriteSize$' -benchtime=300ms -count=3`、`-bench '^BenchmarkStreamWireSmallRoundTrip$' -benchtime=300ms -count=5` 运行，均加 `-run '^$' -benchmem`；`tools/chromecapture/benchsum.py` 从不与日志错开的原始输出提取样本。原始输出、汇总 JSON 为 `docs/evidence/chrome159/bench-throughput.{txt,json}`、`bench-write-size.{txt,json}`、`bench-small-roundtrip.{txt,json}`。以上是桌面进程调度下的单机微基准：有样本间波动（已展开范围），没有 WAN 高 RTT/丢包、真实并发业务、CDN、移动端、数小时 soak 或抗 DPI 效果测量，也没有做生产吞吐承诺。`source` 能否采用取决于部署更重视自然写边界还是批量性能/小包延迟；可逐端配置并随时回退默认 `full`。

## 5. 限制与后续验证

1. **样本小、仅单机回环。** Chrome三次成功、每方案一份最终JSON；没有公网 RTT、丢包、MTU变化、NAT、移动端或长时间 soak。后续 §4.5 已测本机吞吐、短往返均值及分配计数，确认 `source` 会牺牲一部分合批收益；尚无真实跨网络业务CPU/内存曲线或尾延迟，因此默认保留full、source先按端显式启用。
2. **比较是阶段的，不是相同连接状态机。** Chrome主连接执行多个请求，而ours harness每stage重新建连，XHTTP stream-up天然GET+POST双流；所以握手/连接复用、idle后关闭、取消产生一条还是两条RST不能视作等价。每个phase的DATA/窗口统计在同配置合成服务端上比较；窗口数值差异是下一项待修外观问题，本轮没改。
3. **不是生产服务器的数据。** 抓包H2服务端为研究工具，其每DATA即回窗口、固定16,375下行块、32字节ack等并非真实Xray/CDN行为。Chrome请求头、HTTP优先级、缓存、setTimeout精度和系统调度影响输出；Chrome的frames会跨run变，所以不宣称精确模仿或抗识别保证。
4. **source不是完整Chrome。** Chrome 8KiB experiment shows 25–39个near-full frames among249–267个；source单纯按写入边界更整齐，没有模拟浏览器网络服务里的动态合并。若未来要更接近，应学习真实写队列/背压和行为参数，再验证分布；不建议加随机padding/jitter伪装，因为这既改变带宽/延迟，也不能保证抗分类。
5. **安全/隐私边界。** 抓包只记录元数据，不含证书私钥、密钥或载荷；Chrome profile为一次性临时目录。证据是实验记录，不是对任意DPI躲过检测的证明。`source`只改变分块形状，不提升密码学安全，反而更多小帧会增加头/记录开销。

## 6. 证据索引

- `docs/evidence/chrome159/chrome-run1.json`、`chrome-run2.json`、`chrome-run3.json`：真实Chrome完整运行，含每连接帧/TLS长度/时序元数据。
- `docs/evidence/chrome159/ours-full.json`：最终harness、旧full合批；`ours-source.json`：同一harness、新source策略。
- `docs/evidence/chrome159/summary.json`：`analyze.py` 生成的无payload汇总；`ours-*.log`只含工具stderr，非核心证据。
- `tools/chromecapture/{main.go,chrome.go,h2server.go,ours.go,trace.go,analyze.py}`与`transport/internet/splithttp/stream_shape_test.go`即抓包复现脚本和形状回归；`tools/chromecapture/benchsum.py`及`docs/evidence/chrome159/bench-*.{txt,json}`为后续性能验证的解析器、原始输出与样本摘要。
