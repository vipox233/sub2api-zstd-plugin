# OAuth HTTP 出站传输

本文对应 1.7.0 候选。核对基线为插件 `0681d2b`、SDK `d84fcd4`、Sub2API 0.2.27（`4f41f253`）及 Go 1.27.3。

## 一次请求的生命周期

| 环节 | 实现与职责 |
| --- | --- |
| 宿主选路 | Sub2API 按 OAuth 账号与灰度选择插件。经宿主处理后的方法、URL、请求头及账号代理写入 v1 gRPC 首帧，请求体以 32 KiB 分帧。宿主关闭请求时取消流。直达 Codex Images 及转换为 Responses 的独立图片请求都可能进入插件。协议未传入客户端原始路由。 |
| 准备 | 插件仅对匹配的 Codex Responses JSON 换图和压缩。准备阶段共享并发名额，已知小请求可直接准备。图片按内容及配置命中 LRU，同图编码共享工作。未开启换图时可边读取原文边压缩。原文和编码结果各自超过 8 MiB 使用匿名文件；完成准备后立即归还名额。 |
| 连接 | SDK 按完整账号代理 URL 隔离 Transport。直连和不同代理独立复用连接。Go 负责 DNS、TCP、CONNECT/SOCKS、TLS、ALPN、HTTP/1.1 Keep-Alive 与 HTTP/2 多路复用。一个池最多保留 16 个 Transport，每主机最多 8 个空闲连接。Resin 在代理后选择跳板及出口，HTTP trace 只观察插件这端。 |
| 发送与恢复 | 为准备完成的每种表示建立独立游标。Go 可从头读取相同字节恢复失效连接。每笔逻辑请求最多主动重试一次网络故障，压缩与明文表示共享这一次机会。HTTP 415 可另外触发一次明文协商。透传的单遍输入在第一次读取前也能重试，超限输入可继续流式转发。 |
| 响应与释放 | 向上游请求 identity，必要时在插件增量解码。收到最终响应头后转交 SDK 流式发送；宿主负责 SSE、计费与客户端输出。最后一个请求体游标与发送调用都结束后归还缓冲；响应完成或关闭后归还连接池使用权，进程累计统计和最近记录在两端结束后结算。 |

原生宿主可按账号与代理隔离连接，并有独立的 HTTP/2 协议回退、临停账号及故障转移策略。插件在独立进程运行。原生客户端使用 10 秒拨号，OpenAI 响应头等待使用单独设置；SDK 插件从 v1 获得请求和账号代理，自行管理连接。v1 没有把已准备的请求体交回原生客户端的入口。独立图片路由若需原生直发，可在宿主的两个图片转发入口引入可选路由策略。

Resin 1.4.1 在 HTTP CONNECT 或 SOCKS5 建立时选路并拨号，随后在同一会话双向转发字节。复用隧道会沿用已建立的链路。新隧道通常沿用出口绑定的跳板，跳板熔断后可重新选择。插件记录代理握手耗时，跳板及出口以 Resin 转发记录为准。[HTTP CONNECT](https://github.com/resinat/resin/blob/ab99aa935f810dd223f1f4a8821f97d749560531/internal/proxy/forward.go)、[SOCKS5](https://github.com/resinat/resin/blob/ab99aa935f810dd223f1f4a8821f97d749560531/internal/proxy/socks5.go)、[1.4.1 跳板策略](https://github.com/resinat/resin/blob/ab99aa935f810dd223f1f4a8821f97d749560531/doc/release-notes/v1.4.1.md)

## 哪些请求会重试

| 观察到的证据 | 动作 |
| --- | --- |
| 正在获取连接，全程未交付任何业务连接、未写头、未读上传体。短暂拨号拒绝、超时、断连，或 CONNECT 408/502/503/504 | 等待 100–200 ms 随机退避，同账号、同代理重试一次。等待接受上下文取消。 |
| SOCKS5 代理拒绝建隧道 | 代理明确回复临时网络失败、目的主机不可达、拒绝连接或 TTL 过期，且业务请求尚未发送时，使用相同的一次重试预算。代理规则拒绝、鉴权错误或地址类型不支持时直接报告具体原因。 |
| 复用 HTTP/1.1 连接首写零字节；HTTP/2 收到 REFUSED_STREAM 或适用的 GOAWAY | 交由 Go 的协议实现。标准库有底层写入计数、流编号及服务端拒收语义。每次重开重新计量本地读体。带客户端幂等键的非幂等方法保留业务头，对带正文的这类 POST 关闭 Go 的通用幂等重放。 |
| DNS 域名不存在、无效代理、CONNECT 407、证书校验失败 | 立即给出分类及脱敏原因。 |
| 已取得连接，上传中断或本地已写完而响应丢失 | 插件停止主动重发。即使代理只返回 EOF，上游也可能已经开始推理。 |
| Zstd 请求收到 415 | 允许回退时使用同一份换图后 JSON、独立游标发送一次明文。明文收到 2xx 后，仅该账号及代理组合暂停 Zstd 两分钟。 |
| 响应体读取失败或宿主取消 | 记录中断阶段与已读响应字节，终止当前流。普通 HTTP 4xx/5xx 原样交给宿主。 |

主动拨号上限 10 秒，TLS 握手上限 15 秒，空闲连接最多保留 180 秒。每个 Transport 独立保存最多 16 条 TLS 会话记录。新连接的 `tls_resumed` 表示 TLS 会话恢复，已有连接复用单独统计。HTTP/2 在连续 15 秒没有入站帧时发 PING，15 秒无应答时关闭该连接。上传期间每两分钟检查本地读体进度，连续一个采样区间无进度会取消请求。HTTP/2 底层待写数据另有两分钟写入停滞保护。持续推进的慢上传没有总时长限制。现有响应头超时设置（默认 600 秒）在写完请求后生效。正常响应流可持续运行，由宿主控制 SSE 空闲策略和客户端取消。

SOCKS5 使用 Go 的 x/net 拨号器，由代理解析目的域名。物理拨号及 SOCKS5 握手合计最多一分钟，建成隧道后即解除该时限。HTTP/1.1 对端提前返回响应头时，上传停滞检测继续运行，直到请求写入结束或响应关闭。Go 根据协议证据执行的内部恢复独立于插件的一次主动重试预算。

调整 JPEG、Zstd、准备并发及代理模式保留现有网络池，代理 URL 继续隔离。修改响应头超时才创建新池，旧池在最后一条在途响应结束后关闭。

## 面板口径

- 完整 2xx 表示 SDK 读到 EOF 且最终状态为 2xx。HTTP 非 2xx、明确取消、提前关闭和传输失败分别计数。SSE 业务事件及计费由宿主判定。
- 网络恢复计数仅纳入发生连接重试并且完整读完 2xx 的请求。单独的 415 协商列在回退计数。
- 净节省使用同一批已完整取用最终请求体且已收到响应头的样本，按字节加权，计算 `1 − 所有尝试的本地读体字节 / 同批原始字节`。失败的半包不会产生虚高节省。Zstd 明细以换图后 JSON 为分母，图片明细以已替换的图片文件字节为分母。
- 单笔显示原始和换图后 JSON、最终表示的计划长度、每次尝试的本地读取量及累计量。`socket_write_bytes` 是整个进程向下一跳套接字成功写入的字节，包含 CONNECT、TLS 与 HTTP 帧。HTTP/2 会跨请求共享这些字节。物理网卡的重传与上游最终收件量需要其他观测点。
- DNS、TCP、TLS 及获取连接可相互包含；复用连接时没有新握手。上传从取得连接计至本地写完，等首字节从本地写完计时。一次 stdlib 内部重试可能多次取得连接。从请求起点到 SDK 首次读到非空响应体另记为 first_body_ms，SSE 心跳也会计入。响应流耗时含 SDK 消费及背压。首个模型 token 由宿主统计。
- `first_text_ms` 从进入插件到 SDK 读取首个完整的非空 `response.output_text.delta` 事件。只观察目标请求的 2xx SSE 流，按事件名或 JSON 类型识别。超过 64 KiB 缓冲上限的事件跳过，继续识别后续事件。仅有推理、工具调用或心跳的记录显示空值。客户端到宿主及下行呈现另需时间。
- 「响应速度」使用最近 30 笔已结束记录。正文中位数和 1 秒内笔数取有正文的 2xx 样本。阶段中位数取一次尝试、一次取连接、完整写出且有响应头的 2xx 样本。大包速率按其中至少 64 KiB 请求的读体总位数除以上传总秒数估算。套接字缓冲可能使本地速率高于公网带宽。
- `history_replaced` 记录用历史档实际替换的图片张数，`history_saved_bytes` 为其替换前后数据 URL 长度差，计量点在 Zstd 之前。
- 最近列表最多 30 笔。原因取自固定错误类别、系统错误码及协议状态。状态中不保存业务头、URL、账号、代理凭据、请求正文或响应内容。

## SDK 交接与后续机会

固定版本的 SDK 在构造 `request_sent` 时先检查宿主输入流是否已读。仅在本地准备过正文，随后 TCP 建连失败，也会得到 `request_sent=true`。因此本版在插件内完成有证据的连接恢复。保守的 SDK 位仍会影响重试用尽之后宿主换号。

[SDK 独立补丁](upstream/sdk-confirmed-not-sent.patch) 可在 `feeeei/sub2api-plugin-framework@d84fcd4` 上用 `git apply` 应用。它增加显式的 `ConfirmedNotSent` 构造函数，保留旧错误类型的优先级，并带有真实 gRPC error 帧回归。若上游采用，插件可只在所有尝试均证明业务请求未发出时使用该构造函数。当前构建仍使用原 SDK。

进一步降低首 token 延迟需要生产端按大小、图片数量和账号分组对比。请求体跨轮增量传输、WebSocket 或上游存储前缀涉及宿主会话状态与上游接口。向现有 HTTP JSON 引入自定义差分、改用未经协商的压缩字典或重写历史上下文会改变协议或推理输入。当前版本沿用可独立还原的请求体。

## 源码依据

- [宿主选路](https://github.com/Wei-Shaw/sub2api/blob/4f41f253f4422753ce7ba16f7ad7ab5d0bdf05e5/backend/internal/service/openai_plugin_transport.go)、[宿主传输](https://github.com/Wei-Shaw/sub2api/blob/4f41f253f4422753ce7ba16f7ad7ab5d0bdf05e5/backend/internal/repository/http_upstream.go)、[宿主 RPC 及流转发](https://github.com/Wei-Shaw/sub2api/blob/4f41f253f4422753ce7ba16f7ad7ab5d0bdf05e5/backend/internal/service/plugin_runtime.go)。
- [SDK 连接池](https://github.com/feeeei/sub2api-plugin-framework/blob/d84fcd4/sdk/transport/pool.go)、[SDK 请求发送判定](https://github.com/feeeei/sub2api-plugin-framework/blob/d84fcd4/sdk/transport/error.go)、[SDK Forward](https://github.com/feeeei/sub2api-plugin-framework/blob/d84fcd4/sdk/forward.go)。
- [Go HTTP/1 传输](https://github.com/golang/go/blob/go1.27.3/src/net/http/transport.go)、[Go HTTP/2 传输](https://github.com/golang/go/blob/go1.27.3/src/net/http/internal/http2/transport.go)、[httptrace](https://pkg.go.dev/net/http/httptrace)。
