# MCP 网关

## 适用范围

修改 config `mcp:` / `mcp_routes:` 节、`internal/mcp`、`internal/app/proxy_mcp*.go`、
`internal/cli/mcp`、`internal/cli/mcpserver`（内置 stdio 子服务器）、request log 的
`kind` 字段、`/mcp/` 端点行为、takeover 的 mcp
模板块或 Web MCP 面时必读。设计背景与实测结论见
`docs/research/design-mcp-gateway.md`；Web 字段契约见 `docs/web-api.md`。

## 功能

daemon 把 config `mcp:` 声明的远程 MCP（Model Context Protocol）服务暴露为本地
`/mcp/<name>` 端点（streamable HTTP），客户端（Claude Code `.mcp.json`、opencode、
Codex 等）指向代理而不是直接持有服务商凭据。两类后端：

- **provider 型**（`provider: <name>`）：复用该 provider 的账号池凭据，请求时从当次
  RuntimeSnapshot 的 providers 选择账号注入；多账号池展开为虚拟 provider 参与选择。
  选号遵循与 LLM 调度相同的可用性规则（`freeze`/限速窗/熔断的账号不接新流量，
  `Manager.AccountHealthy`）；operator freeze 额外打断既有绑定（见「会话与账号」）。
- **匿类型**（`auth: none`，或无 provider 的默认）：不注入任何凭据，面向公共端点。

凭据只存在于内存注入路径：不进 config、不进日志、不进事件。自定义鉴权头
（`auth_header`，如火山的 `X-Agent-Plan-Key`）经 `provider.KeyReporter` 窄缝取原始
key（apikey provider 限定；aqp/codex 在 config 校验期即拒绝，`auth: none` 配
`auth_header` 同为校验错误）。`Authorization`（默认）走 `AuthHeaders` 的 Bearer 注入。

## 端点与请求流

`/mcp/` 分支挂在 `Proxy.Handler` 的 `protocol.ForPath` 502 兜底之前，属 forward 面：
走与 LLM 端点相同的 api-keys 门禁（非 admin endpoint），body 上限复用
`max_request_body_bytes`。未知名称、disabled 服务器、嵌套路径答 **404**（不是 LLM 的
502）；非 POST/GET/DELETE 答 405——同一道方法白名单先于 pinned/路由分派，三面一致
（GET 的 405 文案各面自有），不落请求日志行。

- `POST /mcp/<name>`：JSON-RPC 透传。请求 body 全量读入（上限见上）；响应无论
  `application/json` 还是 `text/event-stream` 都**边收边 flush**，不缓冲到 EOF。POST
  交换受 `timeout:`（默认 300s）约束，计时器随响应 body Close 释放。
- `GET /mcp/<name>`：上游 SSE server-stream 透传（上游 405 则 405），不设超时。
- `DELETE /mcp/<name>`：会话终止透传 + 清本地会话条目。

每请求**一次** `RuntimeSnapshot` 捕获：mcp 配置、provider 实现、池身份与上游 client
（`mcpClientFor`：`mcp.<name>.proxy_url` → 所属 provider 的 `proxy_url` → 全局链）全部
取自同一代。header 过界由 `internal/mcp` 的双向窄白名单控制（客户端侧
Accept/Content-Type/MCP-Protocol-Version；响应侧 Content-Type/Cache-Control/
MCP-Protocol-Version + 改写后的 Mcp-Session-Id），凭据与 hop-by-hop 永不过界。
上游客户端（`mcpClientFor` 与 probe 共用策略 `mcp.CheckNoCrossOriginRedirect`）拒绝
**跨域重定向**：凭据头在首次发送前注入，跟随 3xx 到外域会泄 key；同源重定向正常跟随。

## 会话与账号

- 会话表归 `internal/mcp.SessionTable`：进程级跨代 LRU（512 会话、30 分钟空闲 TTL、
  **惰性回收**——无后台 goroutine，不进 lifecycle；先例 `internal/guard/session`）。
  本地 session id 由 proxy 铸造（crypto/rand 128-bit hex），永不序列化/落盘。
- 上游 `initialize` 响应带回 `Mcp-Session-Id` 时建立绑定
  `local → (server, account, upstream id)` 并改写响应头；后续请求按本地 id 粘到
  **同一账号**并还原上游 id。stateless 上游（实测 Firecrawl 无 session id）不铸造会话。
  已建会话上 re-initialize 且上游**轮换**了自己的 id 时，绑定刷新到新 id
  （`SessionTable.RefreshUpstream`），否则后续请求拿陈旧 id 必 404。
- 会话绑定 server：拿着 A server 的会话访问 B server 按未知会话 404（pinned HTTP、stdio、聚合路由三面
  同一归属规则，路由面的 `DELETE` 也校验——见「聚合路由」的 `DELETE` 条）。
- 无会话请求：**可调度账号**（freeze/限速/熔断排除后）内 round-robin（进程级计数器）；
  **401 时一次**账号轮换重试（镜像 `BufferedLeg` 的一次 401 语义，轮换候选同样只取
  可调度账号），不写健康状态、不引入完整 failover。带会话的 401 不轮换（换账号上游
  会话必失效），原样回客户端。池非空但无可调度账号 → 503，报文点名 frozen/cooldown
  （区别于「未登录账号」的 503）。
- reload 换代：条目存 account id；换代后账号仍在池内则继续，已移除则清会话并答
  **410 Gone**（fail-closed，客户端重新 initialize），绝不漂移到其他凭据。会话绑定的
  账号被 operator `freeze` 后同样清会话答 **410 Gone**（凭据必须完全停用；stdio 子
  进程随会话回收一起 kill；瞬态限速/熔断**不**打断绑定）。检查在请求访问到该会话时
  执行（惰性，无后台任务）：被冻结或已被 reload 移除的会话，其下一次非 initialize 请求
  得到 410，stdio 子进程随之回收；stdio pinned 路径与 HTTP pinned 路径同此。

## 观测

request log `Record.Kind`（`json:"kind,omitempty"`）：空 = LLM 流量（历史数据兼容），
`"mcp"` = 网关交换。MCP 记录的投影：`Protocol="mcp"`、`Method`=JSON-RPC method
（GET/DELETE 用 HTTP 动词，批量标注 `(batch)`）、`Path=/mcp/<name>`、`Tool`=tools/call
的客户端视角工具名（`json:"tool,omitempty"`，与 stats 的 tool 维度同一 `ParseToolCallName`
解析；非 call 方法与老记录为空/省略，summary 与尾随索引列同带）、`Exposed`=服务器
名、`Provider`=账号虚拟 id（匿型为空）、status/latency/收发 size 与 body 截断策略与
LLM 记录一致。MCP 交换进入 live events（`protocol="mcp"`，end 事件携带同源 `tool`
——start 发出时 body 尚未解析，见下文「统计、Live 事件与配额冷却」）。

**拆分流（`request_log.mcp_split`，默认关）**：开启时 `kind="mcp"` 记录改写入独立
的 `mcp-YYYYMMDD.log` 流（`mcp_dir`，默认 `~/.model-proxy/log/mcp`，策略值与
request_log 块共享；写入侧 `mcpLogTarget` 选流，截断 cap 取所选流的
`MaxBodyBytes`）。requests- 流与尾随索引回到 LLM-only，`/api/requests?kind=mcp`
经 admin 适配层改读拆分流（目录扫描，无索引），`Detail` 双流 fallthrough——语义
细节见 `docs/architecture/observe.md` 的 Request log 节。客户端每
thread 全量重握手（Codex 每 `thread/start` 对全部服务器 initialize +
notifications/initialized + tools/list）是常态，拆分流让这类探测噪音不再混入
LLM 请求日志与 Requests 页。

**来源标识（agent/session_id 投影）**：每条 MCP 记录携带客户端归属——`agent`
优先取 MCP 原生身份：initialize 帧的 `params.clientInfo.name`（`mcp.ParseClientInfo`
提取，会话铸造/重初始化时经 `SessionTable.SetClient` 绑定到本地会话，后续只带
会话 id 的请求也能归属），归一化到 `counters.AgentFromMCPClient` 的封闭标签集
（`codex-mcp-client`→`codex`，与 UA 面同集）；UA（`counters.DetectAgent`）仅作
兜底（GET 探测、无会话的预初始化交换；传输层 UA 如 `go-http-client` 会被
clientInfo 覆盖）。`session_id` 优先取 `request_log.session_headers` 允许列表里
客户端自带的会话头，否则用本地 `Mcp-Session-Id`（同一客户端 MCP 会话的交换
按会话分组）。路由会话同样绑定（proxy 自答 initialize 后 `SetClient`）。

## CLI

`model-proxy mcp list`（配置服务器表 + 路由表）与 `model-proxy mcp test <name>`（握手测活：
initialize + tools/list，经 `internal/mcp.Probe`）为离线诊断。`mcp test` 的出站 client 与转发的
`mcpClientFor` 同一解析顺序（server 自己的 `proxy_url` → 所属 provider 的 `proxy_url` → 全局链，经
`cli/framework.ProxyClient`；回归 `TestMCPTestHonorsProxyURL`）——MCP server 挂在 provider 下，
单独配了代理就得和 daemon 走同一条路径，否则测的不是 daemon 服务的那条链。
`mcp test` 不接受路由名（路由是虚拟聚合面，
错误信息引导改测成员 server 或经 daemon 探测路由）；Web 的 `/api/mcp/test` 额外接受
路由名，按同样规则逐个探测 enabled 成员并经 `MergeCanonicalTools` 合并出规范工具面
（Routes 详情视图用），探测选号同样排除冻结/冷却账号——池全冻结时探测直接报
frozen/cooldown；离线 CLI `mcp test` 不经 daemon，看不到运行时 freeze 状态。
契约见 `CLI.md` §13b。

## 聚合路由（`mcp_routes:`）

路由与 server 共享 `/mcp/<name>` 命名空间（重名是 config 校验错误）。`serveMCP`
在 pinned 查找未命中后落入 `serveMCPRoute`（`internal/app/proxy_mcp_route.go`）。
与 pinned 透传不同，**proxy 拥有客户端会话**：

- `initialize` 由 proxy 自己应答（protocolVersion 回显客户端请求值，serverInfo 为
  `model-proxy route <name>`），铸造路由会话（`SessionTable.PutRoute`）。其余方法必须
  带路由会话：无会话 400、未知/过期/pinned 会话 404；GET 一律 405（聚合面无单一上游可流）。
- **2026-07-28 版协议客户端的 `server/discover` 探测拿到的就是上面的「无会话 400」**：
  网关实现的是 2025-11-25 及更早的会话式协议；Claude Code 2.1.332（线上 11-26/11-27 实测版本）
  每次连接先发一个无会话的 `server/discover`（`_meta` 里声明
  `io.modelcontextprotocol/protocolVersion: 2026-07-28`），路由面回 `-32600 session required — POST initialize first`，stdio 面
  同理——这恰是规范给双时代客户端定义的 legacy 服务器识别信号：Streamable HTTP 上「4xx 且
  应答体不是现代 JSON-RPC 错误（`UnsupportedProtocolVersionError` /
  `MissingRequiredClientCapabilityError` / `HeaderMismatch`）」、stdio 上「任何非现代
  错误」→ 回退 `initialize`，兼容矩阵里这一格是 Works。不要改成 200 或现代错误码：那等于
  宣告自己是 modern 服务器，客户端会跳过 `initialize`——而网关并不提供无会话的每请求元数据协议。pinned 透传面把探测当普通无会话
  请求转给上游，由上游应答。代价是每次握手多一个往返，MCP 面板的 errors（status ≥ 400）
  多计一条——日检看到 `/mcp/<route>` 上方法为 `server/discover` 的 400 时按此定性，不要当
  故障排查。原生实现 `server/discover`（dual-era 服务器）是另一项功能，需要单独设计。锁定
  测试 `internal/app/proxy_mcp_route_test.go` 的 `TestMCPRoute_DiscoverProbeSignalsLegacyEra`
  （决策 60）。
- **子会话懒建**（`mcpRouteEnsureSub`）：首个需要某后端的调用才对其 initialize +
  notifications/initialized，各自独立选账号（池内 RR）、记录上游 session id 与**该后端
  协商的协议版本**（后续子会话请求以 `protoOverride` 覆盖 `MCP-Protocol-Version`，
  例如智谱实测协商到 2024-11-05）。并发同（session, server）可能重复 initialize，
  最后一次 `RouteSubPut` 生效——HTTP 后端无害（两个上游会话都有效）；stdio spawn 按
  registry key 单飞（`lockSpawn` + 锁内复查，败者不 fork），registry put 覆盖时 Close
  旧 conn 是兜底（锁外 Close，不串行化 registry）。
- `tools/list`：按 target 顺序聚合各后端工具，对外只暴露**规范名**（第一 target 的
  schema 胜出；获取失败的后端跳过，聚合面降级不整体失败），按路由会话缓存
  （`SessionTable.RouteToolsLoad`）：**完整**聚合缓存整个会话生命周期（后续调用零后端
  I/O）；**降级**聚合只缓存 **1 分钟**（刷新窗口 `routeToolsRefresh`，`internal/mcp/session.go`），
  之后的下一次访问同步重新聚合（会话内单飞，无后台任务）；发现陈旧绑定或调用方已离开的
  那次聚合不缓存；工具等价是 config 声明的人工事实，v1 不做 schema/参数推导。
- `tools/call`：规范名 → 候选 target 集（声明该工具且 enabled，按声明顺序）→
  会话粘滞置顶（`RouteStickyGet/Put`，上一成功后端优先）→ `RewriteToolCallName`
  改写 params.name 后透传参数。**failover 只发生在传输/鉴权/会话/限流/服务端故障**
  （`mcp.FailoverStatus`：网络错误、401、404、429、5xx；401/404 同时 drop 子会话强制
  重建）；HTTP <300 的 JSON-RPC **业务错误原样返回、绝不 failover**。全部失败 502。
  候选集为空时区分两种语义：无人声明该工具 → -32602 unknown tool；声明者全部因
  配额窗耗尽被预降权跳过 → -32000 quota-exhausted（而非误报 unknown tool）；声明者
  全部因账号不可调度（freeze/限速/熔断）被预跳过 → -32000 frozen/cooldown 文案。
  子会话建立同样只在可调度账号内选号；已绑定账号被 freeze 后子会话丢弃并在健康
  同胞上重建（瞬态冷却不打断）；freeze 分支丢弃子会话时当场回收其 stdio 子进程，
  `tools/call` 候选预检发现账号全部不可调度时同样回收。已绑定账号被 reload 移除后不再使用：发现它的那次
  交换（`tools/call` 或 `tools/list`）清掉该子会话（stdio 子进程一并回收）并答
  **410 Gone**（与 pinned 会话同文案、经 `mcpLog` 记录），不做 failover；下一次交换在
  仍存在的账号上重建子会话。notifications 广播跳过并清掉账号已不可用（被移除或被
  冻结）的子会话，客户端仍得 202。
- `DELETE`：向所有已初始化子会话转发 DELETE 后清本地会话——**只认本路由铸造的会话**：别的 server
  或别的路由的会话 id 答 404，不转发、不清条目、不碰它的 stdio 子进程（此前拿到什么 id 就删什么，
  带着别的 server 的会话 id 删路由会连带杀掉那个 server 的子进程；锁定测试
  `TestMCPRoute_DeleteRejectsForeignSession`），未知/过期 id 仍是幂等 200；notifications 向已初始化
  子会话广播（fire-and-forget，客户端恒 202）；`ping` 本地应答；其他方法 -32601。
  这些代理自答的终态都经 `mcpLog` 记录。
- 会话表路由态（子会话/粘滞/工具缓存）只能经 `SessionTable.RouteXxx` 方法访问
  （锁内拷贝语义），`Get` 永不暴露 `Route` 指针。

## P2 扩展

### legacy `sse` transport（pinned 专用）

`transport: sse` 的服务走 2024-11-05 的 HTTP+SSE 双通道：`GET /mcp/<name>` 打开上游事件
流，`internal/mcp.EndpointRewriter` 把首个 `endpoint` 事件的 POST URL 改写回
`/mcp/<name>?mps=<本地会话>`（逐行流式，绝不填满缓冲——SSE 流可在事件间空挂数分钟）；
会话表项的 UpstreamID 存**完整上游 POST URL**，POST 按 `?mps=` 还原并粘到 GET 时的账号
（上游 `endpoint` 事件声明的目标按声明使用、不做同源复验——决策 54：`mcp.ResolveEndpointURL` 只按 SSE 流自身的 URL 解析该事件里的引用（相对或绝对），不比对 scheme/host，此后每笔 POST 携带该上游的凭据头发往声明目标。与「跟随 3xx 到外域即拒绝」（`CheckNoCrossOriginRedirect`）是两条不同的信任判定：重定向把**已注入的**凭据带向第三方，任何一跳外域都是泄露；endpoint 事件来自刚完成握手、本就持有同一凭据的上游，被指向的第三方收到的只会是本该发给该上游的帧，边际泄露≈0。强制同源会让「消息通道在独立域名」的合规 SSE 上游（GET 与 POST 拆在负载均衡/区域网关两侧）整体不可用，故有意信任；若上游生态出现借 endpoint 事件外泄流量的实例，再改为同源校验并登记兼容性影响）。
GET 流结束即删会话（相关性随流消亡）。路由 target 引用 sse 后端在 config 校验期拒绝。

### stdio 后端（`transport: stdio`）

本地子进程后端（智谱 vision、火山豆包搜索形态）：`command` + `env`（值为
`${account.api_key}` 模板、`env:VAR` 进程环境引用，或良性键的字面量——模式开关类
配置直接写 config；凭据形键名（KEY/TOKEN/SECRET/PASSWORD/AUTH/CREDENTIAL 分段匹配）
的字面量在加载期拒绝，红线 3；基础环境最小化 PATH/HOME/TMPDIR/LANG，凭据注入走
`config.ResolveMCPStdioEnv`，daemon 与 CLI 共用）。`internal/mcp.StdioConn` 拥有子进程：
换行分隔 JSON-RPC、按 id 解复用、Close 杀进程并回收（回收有界，见下文「回收有界」）。进程模型是**每客户端会话一进程**
（MCP stdio 语义单客户端），pinned 挂本地会话 id、路由挂 (route session, server) 键；
`mcpStdioRegistry`（processServices，每 server 8 个上限）是 owner：会话表 `OnEvict`
（TTL/LRU/DELETE，锁外触发）联动 kill，`Proxy.Close` 开头 killAll（子进程不写日志；串行，
排在它后面的全部 final flush 以此为上界）。
stdio 会话无上游 session id 概念；子进程死亡 → 502 + 丢会话让客户端重连。子进程死亡时
`StdioConn.Call` 返回 `*mcp.ExitError`：`Error()` 是裸失败加退出状态（`stdio: child
exited (exit status 127)`；被信号杀死时是 `signal: <name>`），随客户端文案进 HTTP 应答；stderr
**永不进 HTTP 应答**（不可信、
可能带凭据，`TestStdioConn_CallErrorOmitsStderr` 是既有契约），只以脱敏诊断
（`mcp.ExitDiag`：退出状态 + 末 512 字节压成单行的 stderr 尾巴〔为空时只有退出状态〕；子进程拿到的
环境变量里，除 PATH/HOME/TMPDIR/LANG 等继承名之外长度 ≥8 字节的值——即凭据注入通道——替换为
`<redacted:NAME>`）追加在 serve.log 的失败行与 `mcp test` 的 stderr 上（`CLI.md` §13b）。
stdio 交换同样受 `timeout:` 约束：`StdioConn.Call(ctx, ...)` 监听 ctx，挂起的子进程
不再永久阻塞调用方（pinned 转发/握手、路由子会话、probe、CLI 全接线）。**写 stdin 同样有界**：
子进程活着但不再读输入时（事件循环卡在同步工具调用里），一帧大过管道缓冲的写会停在
`Write` 里——ctx 只约束等回包的那一段，管不到阻塞的写。`Call` 把本笔调用的 deadline 设成
stdin 管道的写 deadline，到期按调用超时返回 `context.DeadlineExceeded`，调用方照服务端
`timeout:` 到期的既有路径回收子进程、丢会话、回 502。写帧由独立的 `writeMu` 串行化，不持有
pending 表的锁：读循环交付回包只需要后者，一笔停住的写挡不住子进程已经给出的应答。deadline
只属于带来它的那笔调用，写完即清除；ctx 没有 deadline 的写不受约束（生产调用方一律带
`timeout:`）。回归 `internal/mcp` 的 `TestStdioConn_StalledStdinWriteEndsAtTheCallDeadline`、
`TestStdioConn_StalledStdinWriteDoesNotParkOtherCallers`、
`TestStdioConn_StdinWriteDeadlineBelongsToItsCall`。

**回收有界**：`Close` 与读循环的退出路径都要等 `cmd.Wait`，而它要到子进程管道的全部
持有者关闭才返回（`WaitDelay` 为零时 `os/exec` 读管道到 EOF）。包装命令（`npx -y
<server>`，本仓示例 `vision` 即是）的真实 server 是继承 stdio 的孙进程：子进程被 Kill 后
它照样握着三个管道——忙于一次调用时要到调用结束才退，留着定时器或未完成 I/O 的则可能一直不退。`StdioConn` 以
`WaitDelay`（`stdioReapGrace`，2s）封顶：宽限一到就关闭本进程端的管道并返回，孙进程不杀
（它不是本进程的子进程，也没有进程组：`Setpgid` 不跨平台，且 daemon 化的后端会换组），靠
Close 先行送出的 stdin EOF 自行退出——宽限只是不再等它。会话驱逐、
调用失败后的拆会话、握手失败与 `Proxy.Close` 的 `killAll` 因此都不会无限期阻塞——`killAll`
排在 request log drain、stats final flush、quota final persist 之前，supervisor 等 10 秒即
SIGKILL，无界等待等于跳过全部 final flush（红线 2）。**取舍**（决策 70）：宽限 2s 是「规范的
孙进程自行退出所需时间」与「关停延迟」之间的折中，只在孙进程确实滞留时才付这段等待；
`killAll` 保持串行，每个滞留的孙进程至多占一个宽限——同一 server 8 个子进程全部滞留是最坏
情形 16s，不为它并发化（那需要每个会话都在调用中途关停）。已知限制：直接子进程自己退出而孙进程
仍握着 stdout 时读循环看不到 EOF，该 conn 上的调用要等各自的 `timeout:` 才触发（现在有界的）
回收；要修它得让 `Wait` 脱离读循环独立运行并自管 stdout 管道，等真出现再动。回归
`internal/mcp` 的
`TestStdioConn_CloseIsBoundedWhenAGrandchildHoldsThePipes`、
`TestStdioConn_DeadChildIsReportedWhileAGrandchildHoldsStderr`。
**帧上界**：`internal/mcp.MaxFrameBytes`（16MiB）是父侧读循环的帧上界，可接受的最长帧为
`MaxFrameBytes-1` 字节 JSON 加换行。超限行不会被截断：读循环以 `ErrTooLong` 失败、杀掉
子进程，该 conn 上所有挂起与后续调用失败。stdio 子进程写出的每一行必须严格低于它；
内置子服务器在写出收敛点截断（文本块保留可行前缀并追加
`[truncated: N bytes omitted — the result exceeded the stdio frame limit]` 标记，无法切割时
答 -32000），其行上界由该常量派生；第三方 stdio 子进程需自行遵守。
http 专属旋钮（url/headers/auth_header/proxy_url）对 stdio 一律校验拒绝；反之
`command`/`env` 只对 stdio 有效，出现在 streamable/sse 服务器上时校验失败。

**内置子服务器（`internal/cli/mcpserver`）**：二进制自带 `mcp-server <name>`
子命令，按同一 stdio 契约在 stdin/stdout 上服务 MCP——config 用
`command: [<已部署 model-proxy 路径>, mcp-server, <name>]` 引用**同一份二进制**，
不引入 npx/node 外部运行时，普通重建即随车更新。它是唯一合法的流式直绑 CLI 命令
（不经 `ProcessCommand` 适配器，直接持有注入流；交互契约测试持白名单）。现有：
`deepseek-search`（DeepSeek `/v1/tools/search` + `/v1/tools/fetch` → `web_search`
/`url_fetch` 工具；`DEEPSEEK_API_KEY` 必需、缺失时调用 fail-closed，
`DEEPSEEK_BASE_URL` 默认 `https://api.deepseek.com`；按成功调用计费、账号级各
5 QPS）。语义要点：参数契约违规在任何出站前答 -32602（不计费）；上游失败答
`isError:true` 的正常 tools/call 结果，路由 failover（只认传输层故障）不会重试
已到达 DeepSeek 的计费调用。契约细节见 `CLI.md` §13c。

### 出站扫描与静态头

- `guard.mcp_secrets`（log|redact|block|off，**默认 off**，与 LLM 面 secrets=log 不同）：
  pinned/route/stdio 的 POST body 在转发前过当代 Scanner 的秘密规则一次；审计只记模式名
  （kind=secret, protocol=mcp），命中内容永不入记录。
- `mcp.<name>.headers`：静态头只允许 `env:VAR` 间接引用（发送时解析，未设置即 fail-closed
  报错），字面量在校验期拒绝——第三方 keyed 服务（Tavily 等）的凭据永远不进 config。

### 统计、Live 事件与配额冷却

- 统计：进入 MCP 协议层的每个终态交换（pinned/route/stdio 全覆盖）经 `mcpLog` 记录到
  MCP 网关自己的进程级计数器 `observe/counters.MCPStats`（按 name 计
  calls/errors/avg_latency_ms；errors = status ≥ 400）——status 取实际发给客户端的 HTTP
  状态（代理合成的 JSON-RPC 错误随 200 发出记 200），DELETE 记 HTTP 动词；会话类 410
  （账号不在当代 / 被 operator 冻结）与「会话 id 属于别的 server」的 404 属于协议层终态，
  记录；网关自有应答的 5xx 失败（含 stdio 每 server 子进程数达上限 503）经 `mcpFail`
  三面留证并记录。**不记录** HTTP 层预检拒绝：未知名称 404、方法不支持 405、body 超限 413、
  出站 guard 拦截 400，以及进入协议层之前的账号准入失败 503（无可调度账号）。
  可见影响：MCP 面板的 errors 从此包含 session-required 400、unknown-session 404、410
  这类会话终态（此前在 Requests 页与统计里不可见）。计数再经分钟 flusher 持久化到 `stats.db` 的 `mcp_buckets`
  表（`name, kind, minute, calls, errors, latency_ms_sum, last_call_at`）。
  `tools/call` 交换另记 **tool 维度**：`mcpLog` 对原始客户端 body 跑
  `mcp.ParseToolCallName`（同一次解析同时供给 stats、request log 记录的 `Tool`
  字段与 live end 事件的 `tool`），非空 tool 名时 `RecordTool(name, tool, …)`（route 的
  account 双计规则同 server 级），flusher 经 `DiffMCPTools` 持久化到
  `mcp_tool_buckets`（`name, tool, kind, minute, …`，PK `(name, tool, minute)`）。
  tool 名为**客户端视角**——route 交换记 canonical 名（记录用的是改写前 body），
  不是后端改写名。tool 行只覆盖 `tools/call`：非 call 方法（initialize/tools/list 等）
  没有 tool 名，只能经 server 级 `series` 观测。
  计数归属规则：
  - pinned/直连 server 的交换记该 server 名；`auth: provider` 时所选账号键（池虚拟 id，
    无池时为 provider 名）同样会 `Record`/`RecordTool` 一次——该键只存在于内存计数
    map，消费面（`/api/mcp` 只投影配置名）不展示它，flusher 的 kind 解析也跳过它
    （不持久化）；
  - 路由的 `initialize`/`tools/list` 只记路由名；
  - 路由的 `tools/call` 在 `account`（实际后端 server 名）非空且与暴露的 `name`
    不同时，会同时记**路由名**和**后端 server 名**各一次——因此两个命名空间的
    调用数之和会大于实际请求数；
  - 路由全部后端失败（502）只记路由名，不记后端。
  flusher 通过 `WithMCPStats` 选项接入，每分钟对 `MCPStats.RawSnapshot()`/
  `RawToolSnapshot()` 做 diff（`DiffMCP`/`DiffMCPTools`），由 `initStats()` 里的
  config-backed kind 解析器把名字归类为 `server` 或 `route`；解析失败的名字被跳过。
  diff 也处理计数器 reset（`current < previous` 时以 current 为 delta）。持久化遵循与
  LLM stats 相同的 retention/prune 配置（`stats.retention`，prune/reset 同步覆盖两张
  MCP 表）。`POST /api/tokens/reset` 会同时清空 `mcpStats` 及其 flusher 基线。
  - `/api/mcp`（Servers/Routes 标签）仍然只展示**进程生命周期**的内存计数——进程
    重启归零；
  - `/api/mcp/analytics`（Analytics 子标签）读取 `mcp_buckets`/`mcp_tool_buckets`
    持久化聚合，跨重启保留。tool 维度从该能力加入起才开始累积，更早的历史没有
    tool 行（UI 在窗口无 tool 行时回退到 server 级 series）。
  MCP 统计与 LLM `MetricsStore`/token 计数/agent 计数是**完全独立的管线**：不进入
  Status/Analytics 的 provider/model 维度，不参与等价成本计算，也不混入
  `minute_buckets`/`agent_buckets`。记录不依赖 `request_log` 开关。
- MCP 交换（pinned/route/stdio 全覆盖）发布 live start/end（protocol="mcp"）：start 在
  server/route 命中后发出（agent 取 UA 标签），end 由 defer 恰好一次发出，status/provider 经
  `mcpLiveWriter` 捕获（WriteHeader 截获 status、各 commit 点 `mcpSetLiveProvider`；
  Flush 透传不破坏流式）；end 另携带 `mcpLog` 解析回写的 agent（clientInfo/会话绑定
  标签）与 session_id（`mcpIdentity` 指针线程化，defer 在 handler 返回后发布、读到
  回写值）。与 LLM 面同一契约：start/end 必带稳定 request_id 配对。
- 路由 tools/call 候选构建时跳过**共享 MCP 工具时间窗耗尽**的 provider（智谱
  TIME_LIMIT 窗 `Kind=time + DetailLabel="By MCP tool" + RemainingPct==0`，经
  `Manager.Quota` 克隆读取；未轮询到则 fail-open）。这是预降权，call 时 429 failover
  仍是权威兜底；pinned 无候选可换，不做预拦截。

### 网关自有应答的失败留证

MCP 交换不逐条写 serve.log（与 LLM 面每请求一行不同）；**网关自己应答的上游类失败**——下列
几类——经 `mcpFail` 三面同源留证：pinned/SSE 的上游传输错误、stdio 的启动/握手/调用失败与每
server 子进程上限、握手期会话过期、路由全部后端失败。被**调用方**终止的交换不是失败，不在此列
（见下文「调用方终止的交换」）。

- 客户端：`http.Error` 的文案形态不变（`mcp "<name>": …`；例外是子进程死亡形态新增的退出状态）；
- request log：该交换的 `kind="mcp"` 行以**客户端实际收到的字节**作 `response_body`
  （含 `http.Error` 追加的换行）。此前这些行落的是空体，读出来是「502, 0 bytes」；
- serve.log：一行 Warn `[mcp <name>] <method> failed (status <code>): <客户端文案>`，
  `<method>` 是 JSON-RPC 方法，帧不带方法时取 HTTP 动词（批量为 `<HTTP 方法> (batch)`，所以
  SSE 的 GET 失败行是 `GET failed (status 502)`），多行文案压成单行；子进程
  死亡时在行尾追加 ` — <脱敏诊断>`。

不在此列的网关自答不产生 serve.log 行；是否落请求日志行以记录契约为准（三面同一契约，见
「统计、Live 事件与配额冷却」与 `serveMCP` 的注释）：

- **进入协议层之后的终态落请求日志行并计入统计**（HTTP 状态取客户端实际收到的）：stdio/route 面
  的无会话 400、未知/过期会话 404，「会话 id 属于别的 /mcp/ 名」的 404（pinned HTTP 面、stdio 面与路由面的
  DELETE；pinned 面不认识的 id 按无会话
  透传上游），三面的会话账号已消失或被冻结的 410（410 与串 server 的 404 应答体为空），以及 stdio
  与 route 面 tools/call 等的 JSON-RPC 错误应答（随 HTTP 200 发出、带应答体，按 200 记录；无会话 400 与
  未知/过期会话 404 见上）和 route 面自答的 initialize/ping/notifications。
- **HTTP 层预检拒绝与进入协议层之前的准入失败不落**：405（方法不支持）、413（请求体过大或不可读）、
  outbound guard 400、未知 server 名称的 404、无可用账号或无可派发账号的准入 503——原因只在
  HTTP 应答里。

**调用方终止的交换**（2026-12-02，12-01 日检；决策 65）：后端尚未应答时调用方的请求 ctx 被取消
——对端断开，或服务端 drain 强关（决策 63 的 cause 约定：drain 的 handler 计数要能对回逐请求行）——四个面（pinned HTTP、聚合路由、stdio、
legacy SSE 的 GET 建流）一律经 `mcpCallerGone` 归因，而不是 `mcpFail`：不向客户端应答、不落请求日志
行、不计 MCP stats（没有状态到达客户端）；live 事件对以 499 收尾（与 LLM 面同义，前端
`CLIENT_GONE_STATUS`）。serve.log：对端离开是一行 Info `[mcp <name>] <method> abandoned — the
client disconnected before <the upstream|the stdio child> answered; not an upstream fault`（`log_level:
warn` 下不出现），服务端强关是一行 Warn `[mcp <name>] <method> abandoned without a verdict — server
closed the client connection before <…> answered (<cause>)`。后端与会话不受影响：stdio 的
`StdioConn.Call` 自己丢弃 pending 项（迟到的应答被读循环丢弃），子进程与它的会话/路由子会话原样保留；
路由的 failover 循环就地终止，不再带着已死的 ctx 把剩余后端各烧一遍再报 `all N backend(s) failed`；
握手期尚未归属的子进程照旧回收。判据是「后端调用的错误本身是 ctx 取消，且请求 ctx 已结束」——
服务端 `timeout` 到期（`context deadline exceeded`）与子进程死亡仍是失败，走 `mcpFail`。已知例外：stdio 的 stdin 写停在管道写 deadline 上时
（子进程活着却不读输入），写不监听 ctx 取消——调用方在 `timeout` 到点前离开也要等到 deadline，
届时按超时失败走 `mcpFail`。此前的形态
是把调用方离开记成 502：Warn 行 `… failed (status 502): … context canceled`、502 请求日志行、stats
记一次错误——2026-12-01 22:35 pi 并发初始化四个 MCP 端点后同秒拆除，`/mcp/vision` 的 stdio 握手被
取消即如此留证，而那个 502 没有任何客户端收到过；`tools/call` 被取消时还会把活着的子进程当成死掉
的 child 杀掉并删会话，客户端同一会话的下一次调用变成 404「re-initialize」。**取舍**：(a) 不写
request-log 行——与 LLM 面「未提交的 client-gone 不落终态行」一致，MCP 的记录契约本来就是
「客户端得到的状态」，这里没有；(b) 不计入 MCP stats 的 calls/errors——没有应答的交换不是一次
调用，此前它让 MCP 面板把客户端取消读成该 server 的错误率；(c) 判据取「错误是 ctx 取消」而
不是「请求 ctx 已结束」——同一瞬间子进程真的死了（ExitError）仍按失败处理并拆会话，不会被
调用方的离开掩盖；(d) 服务端 `timeout` 到期（DeadlineExceeded）不是调用方终止，仍是 502 +
回收子进程；(e) 只在后端调用出错时判定，不为「取消恰好落在两个后端之间」另加循环顶部守卫
——下一步后端调用带着已死的 ctx 立刻出错，在同一出口被接住。锁定测试：
`internal/app/proxy_mcp_cancel_test.go`（四个面 × 对端离开 / 服务端强关 / 超时边界）。

2026-11-25 的三笔 `/mcp/vision` initialize 502 是反面案例：原因（`npx` 不在守护进程的
PATH）只出现在发给客户端的 HTTP 应答里，serve.log 零行、请求日志行是空体，事后只能靠
Homebrew 符号链接的 mtime 反推。成功交换与上游**已提交**的非 2xx（如上游 401/429 的
JSON-RPC 应答，响应体原样落 request log）仍不写 serve.log。**取舍**（决策 52）：不逐交换写
serve.log 是因为 MCP 握手噪音大（客户端每 thread 对全部 server 重握手）；request log 行只记
客户端实际字节，脱敏 stderr 不塞进 `response_body`，Detail 里不会出现客户端没收到的文本；
脱敏范围只覆盖子进程拿到的非继承环境变量值——≥8 字符，短于它是开关量，掩掉会把普通词也
抹掉——子进程自行翻找出来的凭据不在掩码范围内，接受：持有用户权限的子进程另有无数外泄
途径，写进本机 serve.log 不是升格；曾否决加载期对 stdio `command` 做 `LookPath` 校验：一个
可选 server 缺可执行文件不该让整份 config 的 reload 失败。锁定测试：
`internal/app` 的 `TestMCPGateway_FailureLeavesEvidence`、`internal/mcp` 的
`TestStdioConn_ExitErrorCarriesStatusAndRedactedStderr`、`internal/cli/mcp` 的
`TestMCPTestStdioChildDiesReportsRedactedStderr`。

### Web 与 takeover

- `GET /api/mcp`（servers+routes+活会话 gauge）与 `POST /api/mcp/test`（握手探测，daemon
  版 `mcp test`）经 `ReadAPI.MCPSurface` / `CommandAPI.ProbeMCP`；admin 不 import
  internal/mcp，探测由组合根全权实现。Web MCP tab 复用 card/table/badge 既有模式：
  Servers/Routes 卡片与 Test 按钮为用户触发；Analytics 子标签对 live 窗口（1h/today 预设）
  有 30s 自动刷新 tick（切出子标签停止，tick 盘点见 `docs/frontend.md`）。
- takeover `mcp:` 模板块（`json_path`+`json_entry` / `toml_section`+`toml_body`）把网关面
  写成客户端 MCP 配置：**默认面 = 全部 route + 未被聚合的 server**（被聚合成员不重复
  投影，`include_routed_members: true` 恢复全量；禁用面不投影）；合并语义——指向本代理
  `/mcp/` 的陈旧条目先清（JSON 按 url 前缀、TOML 按段名前缀+URL 内容），用户自有条目
  保留；网关面无条目时不动客户端配置。预设：
  `claude`（~/.claude.json mcpServers，独立备份单元 `claude-mcp`）、opencode 三变体（`mcp` 节）、codex
  （`[mcp_servers."<name>"]` 段）。
