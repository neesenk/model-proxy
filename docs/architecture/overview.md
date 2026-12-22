# 架构总览

## 定位

model-proxy 是单进程模块化单体。Provider、调度、协议转换、运行态、观测和
Web/API 保持同一部署单元，但通过显式数据结构和窄端口隔离；当前复杂度不需要
拆成微服务。

`Proxy` 与其组合根已迁入 `internal/app`：根 `package main` 只剩薄进程入口。
`internal/cli.Application` 一次性绑定具体 CLI 命令；`internal/app.Runtime` 装配并
持有一次 serve 进程使用的 `Proxy`、HTTP 与 Web 组件；`Proxy` 是应用运行时聚合对象，
不是允许任意模块访问的共享状态袋。新增行为应进入下述模块边界，不能继续给长参数链
或 Web handler 增加内部字段访问。

```text
main (OS args/streams/exit)
  → internal/cli.Application (process composition, command table)
    → cli_serve.go serveAssembly (serve/daemon process lifecycle)
      → internal/app.Runtime (Proxy construction, runtime services, mux/Web,
                              reload projection, transport tasks, Close)
        → internal/app.Proxy (application runtime aggregate and domain lifecycle)
```

根 `package main` 只保留进程边界文件：`main.go`（OS args/streams/exit）、
`app_assembly.go`（把 serve 驱动注入 `internal/cli.Application`）、`cli_serve.go`
（serve/daemon 角色分发、signal/listener/drain 编排）与 `version.go`
（构建注入的版本号）。CLI 命令实现、参数解析与调度循环归 `internal/cli*`；
组合根、Proxy 与 Web/API 适配归 `internal/app`；请求转发管线（schedule/
failover 编排与 target plan/executor 装配）归 `internal/forward`。

`internal/app` 的物理布局按职责收敛：`internal/app/proxy.go` 只保留应用运行时聚合对象
（`Proxy` 字段分组成内嵌的 `generationState`——reload swap unit——与
`processServices`——跨 reload 的进程级服务）；
`internal/forward/forward.go` 集中主请求的 forward/serve 调度、failover 与 commit 编排，
`internal/app/proxy_forward.go` 只是薄 shim：每请求一次 `SnapshotRuntime` 捕获、一次
`forward.Services` 装配、一次 `forward.Serve` 调用（管线永远看不到 Proxy、不碰 p.mu）；
`internal/providerbuild` 以一次账号 snapshot 同时构建 provider、pool identity 和
route derivation 输入（见 request-routing 文档），不持有 Proxy/runtime 状态；
`internal/app/proxy.go` 负责 Proxy 内部组件装配、状态恢复、Close 委派和 stats reset；
`internal/app/proxy_lifecycle.go` 承载 `StartRuntimeServices`/`closeRuntimeServices` 的进程级后台服务
启停编排（`Close` 经 `closeOnce` 委派至此）；
`internal/app/config_alias.go` 已拆除：package app 直接引用 `configdomain` 类型，
ownership 契约钉死该 facade 不得重建（根 `package main` 同样不得重建）；
`internal/app/proxy_snapshot.go` 集中 config/provider/catalog/pricing 读取与 generation 一致的
持久化快照；
`internal/app/proxy_reload.go` 编译 explicit/derived route 与 pool fan-out，并执行
generation 原子交换及交换后的持久化/刷新编排；
`internal/app/proxy_http.go` 只承载主代理 HTTP 路由、models 响应和早期终态事件；
`internal/app/proxy_schedule.go` 把 config route/pin 输入映射到 runtime Manager，并从单个
detached dashboard snapshot 投影调度状态；
`internal/app/proxy_read_endpoints.go` 只把应用层 health/cooldown/param/rate-limit 输入映射到
runtime Manager，并保留 429 后 quota refresh 编排；
`internal/web` 承载 Web transport（`Server`）与 admin 应用服务（`AdminService`，把组合根经 `internal/app/web_adapter.go`
注入的窄端口 copy-by-value、自带锁纪律，投影为 `ReadAPI` / `CommandAPI`，包括 JSON-safe DTO 和全部凭据/配置 mutation）；
`internal/app/web_adapter.go` 只装配 `internal/web.Server` 并挂载到主 mux；
`internal/app/target_pipeline.go` 只把 captured generation/scheduling 与应用 observability
映射到 `forward.State/Effects`（`proxyState` 与 `targetExecutionEffects`，经
`forward.Services` 的 `NewState`/`NewEffects` 端口注入管线）；一次 runtime snapshot 的
config、parent identity、route keys 与 generation 到 `internal/routing.Planner` scheduler
端口的绑定、以及 SSE/HTTP 流识别、复制、ResponseWriter 与 BodyCaptureReader
primitive 均归 `internal/forward`；
`internal/app/runtime.go`（`Runtime`）只在配置及进程日志准备好后构造 Proxy、启动运行时服务、
注册根 handler/Web、保存 reload 投影和 transport tasks，并以 `Close` 委派给 Proxy。

## 请求执行链

```text
HTTP handler
  → RuntimeSnapshot
  → serveRequest
  → schedule / internal/routing.Planner / failover
  → internal/forward.Plan
  → internal/forward.Attempt
  → internal/forward.Executor
  → provider.Provider
```

- `RuntimeSnapshot`（canonical 类型 `internal/forward.Snapshot`，app 侧保留别名）：一次请求只捕获一个 reload generation 的 config、
  provider implementations、pool identity、expanded routes 和 catalog；锁纪律（单次捕获）留在 `Proxy.SnapshotRuntime`。
- `serveRequest`：一次 schedule/failover pass 的稳定输入。
- `internal/forward.Plan`：`internal/forward/plan.go` 的 `PlanTarget` 只解析同一 `Snapshot` 中的
  provider implementation、backend protocol、wire verdict 与视觉能力；不可变
  的 model/body/base URL/path wire preparation 和 target/provider facts 由该
  Plan 拥有。
- `internal/forward.Attempt`：一个已解析上游目标的完整执行契约，只由
  `runtime + plan + exchange + scope + policy` 五组强类型字段组成；
  `newTargetAttempt → NewAttempt` 是唯一构造入口。Runtime 只投影 captured scheduling 与 generation，不允许用 `any` 或完整 `RuntimeSnapshot` 绕过边界。
- `internal/forward.Executor`：拥有完整单目标 HTTP/retry/response pipeline，
  只通过 generation-frozen `forward.State` 修改健康、并发限流和 wire state；
  metrics、tokens、request log、Responses state、events 只经 typed
  `forward.Effects/Responses` 注入。`internal/forward/plan.go` 只组装这些端口（app 侧
  `proxyState`/`targetExecutionEffects` 经 Services 端口注入），
  不执行 I/O、转换或 failover。commit 只返回布尔终态与未提交腿证据，
  不持有生命周期或异步编排能力。

`RuntimeSnapshot` 与 `internal/forward.Plan` 是执行器内
reload-owned/config/provider/protocol 事实的唯一来源；`internal/forward` 只把 snapshot
投影为 typed `forward.Runtime`。exchange 只承载 HTTP request/writer/body，
scope 只承载本次请求身份（直接持 `requestlog.LogCtx`）与 Responses 上下文，policy 只承载
force/last-target/context-retry。
`newTargetAttempt` 不负责 model rewrite、Responses history expansion 或协议转换，
这些准备语义仍由管线编排后再进入执行器。

同协议保持字节透传。`internal/protocol` 统一拥有协议
identity（经叶子包 `internal/protocol/wire` 与 config 校验共享）、六组 pairwise codec、
request/response/SSE registry、SSE↔JSON 模式
桥接、跨协议图片约束，以及 Responses `previous_response_id` 的有界状态。
每个 client→backend pair 必须同时提供 request、反向 response、反向 SSE codec；
专用 pair codec 保留 hosted tools、reasoning 方言和 namespace 等协议特有语义。
Provider 方言和目标视觉能力由 `internal/forward/plan.go` 的 `PlanTarget` 解析后作为纯值注入
`internal/forward.Plan` 的窄 request options；
具体 `http.ResponseWriter` 错误 envelope 仍由 transport 层负责。

`internal/config` 统一拥有配置类型、YAML 加载、默认值、校验和生效值
accessor，负责组合价格、协议标识与 models.dev 端点及缓存位置的配置策略（`MP_MODELSDEV_URL` 环境解释与
`~/.model-proxy/models_cache.json` 位置由 `internal/config/modelscatalog.go`
拥有，镜像 `MP_PRICING_URL` 的 config 域行为）。根包的类型别名与兼容 wrapper 已删除，
composition root 与现有
调用方不得在根包重新建立第二套配置事实或恢复 `config.go` / `config_compat.go`。

`internal/catalog` 拥有 models.dev 元数据的 slim
projection、canonical-owner 去重、HTTP/ETag/TTL 刷新和原子磁盘缓存。
`internal/config/modelscatalog.go` 只把
HOME、`MP_MODELSDEV_URL` 适配成 catalog 输入；`internal/routing/model_metadata.go`
拥有 Config 的 provider/route 名单遍历与 fallback/source 策略（`HydrateModels`、
`DefaultModelMetadata`）；
请求感知路由继续消费一次性捕获在 `RuntimeSnapshot` 中的不可变 catalog 指针。

`internal/routing` 使用配置、模型元数据与协议值执行无状态路由策略，拥有请求画像、能力/context 判断、跨 route pool、context overflow
replacement 和跨 pass cooldown 终局决策，以及 config→route table 推导
（implicit routes 聚合、target priority 回填、pool fan-out 前的 expanded routes）
和 config-time route warnings（reasoning-replay marker 等启动期 hazard），以及 models.dev
元数据 hydration（`HydrateModels`：config provider/route 名单遍历 + catalog 查找 +
fallback/source 策略）。`routing.Planner` 只能由
`requestRoutingPlanner` 通过 constructor 装配；`internal/forward/plan.go` 捕获 generation 并
调用注入的 schedule 端口（app: `Proxy.schedule`），策略包不得 import Proxy、runtime Manager、target executor
或任何 I/O owner。

`internal/accounts` 拥有全部账号存储与 OS keychain 后端封装（API-key 与 OAuth 池统一落 `~/.model-proxy/<name>_apikeys.json`）。它负责 credential
tuple、稳定账号 ID、原子保存和跨进程锁。存储后端由
config `credentials:` 唯一选择：`file`（默认，秘密值内联在 0600 池 JSON）或
`keychain`（api_key/access_key/secret_key/oauth blob 进 OS keychain，池文件只留
id/label/added_at 元数据；明文池首读懒迁移，keychain 不可达时
fail-closed 报错而非回落明文）。config 加载点统一调 `accounts.SetProcessCredentialsMode` 设置进程级后端。keychain→file 切回有反向回迁：file 模式
读到纯元数据池时按条目从 keychain 读回秘密并原子重写明文池，缺条目的账号保留
元数据并经 `Snapshot.ReloginNeeded` 报出需重新 login（部分回迁不整体失败），
仅在全量恢复且 identity 与原 keychain namespace 一致时写明文；写前落一个无秘密、
0600 的 `.keychain-origin` marker。读取回迁保留 keychain 副本，显式
`Store.RemoveAccount` / `Store.RemoveAllAccounts` 才按 marker 清理，失败保留
pool/marker 供重试；纯 file 历史无 marker 时不访问 keychain。metadata-only 普通
Save 必须覆盖并 canonical 地恢复全部原 ID，未处理账号只能通过显式删除移除。
登录、Web 与 Provider 构建的调用方直接使用 `accounts.NewStore(accounts.HomeDir())`；
`providerbuild.BuildProviders` 以一次 `LoadSnapshot` 同时取得 pool 与来源，并在
同一 build result 中派生 providers、pool identity 和 route-derivation 输入，
避免二次文件探测改变同一 runtime generation 的 authority 决策。网络验证、
交互、reload、运行时虚拟化和健康选择不进入存储包。

`internal/login` 是传输中立的登录/账号核心：拥有 codex OAuth device flow
（usercode → 轮询 → 换 token）、AQP（公司 Google SSO）网关客户端
（`AqpClient` 的 cookie jar、bootstrap、session 轮询、API key 申领）以及
apikey/volcengine 池的校验→去重→写入/删除（`AddApikeyAccount` /
`AddVolcengineAccount` / `RemoveApikeyAccount` / `ValidateKeyBearerGET` /
`validateKeyByRealProbe` / `FetchVisibleModels` / `LatestAPIKey` / `PoolPath`）。核心只返回值与 error，
不读 stdin、不打印；Web 层（`internal/app`）直接驱动它。`internal/login` 不得 import `cli/**`。`internal/cli` 的 `login.go`/`import.go` 是交互 shell：拥有 `login` 命令编排、flag 解析、stdin 提示、终端输出、loopback 回调页与 serve daemon 热重载 nudge，并把核心返回值适配为终端 UX。

`internal/observe/counters` 拥有实时事件的事件 DTO、最近
200 条的有界 ring、非阻塞 fan-out、订阅快照和终态查询，以及内存计数与指标快照。`/api/events` SSE 与
keepalive 由应用层 `internal/app/proxy_http.go` 与 `internal/web/server.go` 服务；业务发布点
显式依赖 `counters.Hub`，不得重新访问 ring、subscriber map 或互斥锁。纯 ring/
订阅测试归内部包，HTTP、forward 事件契约的集成测试在
`internal/app`。

`internal/observe/alert` 拥有后台运行态告警的 `notification-service` HTTP 客户端（JWT 缓存/提前刷新/401 重试）与异步去重/冷却/恢复派发器（`Manager`）：全部告警配置（凭据、目标与规则）独立存 `~/.model-proxy/alert.json`（`0600`，由 `internal/config` 读写，与 `provider.json` 同结构），热路径只做非阻塞入队/零锁快路径判断，worker goroutine 归 `internal/runtime.Lifecycle` 拥有并在关停时立即取消在途请求；应用层 `internal/app/alerts.go` 将账号凭据、熔断/WAF/代理不可达/路由全灭、配额耗尽、Key 换新与磁盘护栏信号适配到 `alert.Manager`（契约见 `docs/architecture/observe.md` Alerts 节）。

`internal/observe/requestlog` 统一拥有请求访问日志的 JSONL Record schema、body/header
截断与白名单、非阻塞队列与单 writer（按天+大小不改名轮转 `<prefix>YYYYMMDD-NNNN.log`、
retention 过期清理、`disk_guard` 磁盘护栏、zstd 冷层归档、CLI `Prunable`/`Prune`）以及直写
SQLite 索引（`index.go` 的 `Index`：`<dir>/index.db` 派生视图、`PRAGMA user_version` 自动重建、
`(file, offset, length)` seek 及统一查询/聚合；`request_log.mcp_split` 开启时为 `mcp_dir`
建立独立 `mcp-` 流与独立直写索引——非默认 `FilePrefix` 如 `mcp-` 使用
`<filePrefix>index.db` 即 `mcp-index.db`，即使 `mcp_dir == dir` 也不与主索引冲突；详见 `docs/architecture/observe.md` Request log 节）。
应用层 `internal/app/observe_adapters.go` 只把 `RequestLogConfig` 生效值适配为 `OpenIndex` +
`requestlog.New`；`requestlog.LogCtx`/HTTP/`RouteTarget` 到 Record 的映射归
`internal/observe/requestlog.BuildInput`；capture 在转换器外层的位置、
`internal/runtime.Lifecycle` 的有限日志任务 drain 顺序、Web 参数与 CLI replay policy
继续由应用层编排。列表必须调用强制丢弃 body/header 的 metadata API，
detail/replay 才能查询完整 Record。

`internal/forward` 是请求转发管线与单目标执行包：从「snapshot + HTTP 请求」到「响应 commit 或终态错误」
的全部编排与执行归它——body 读取与上限、route 解析、pin/force-provider 硬选择、
schedule → request-aware routing → per-target failover（`serveOnce`）、
cooldown wait-retry 与终局分类、target `Plan`/`Attempt`/`Executor`（HTTP 发送、重试、流传输与
通用响应流捕获 `BodyCaptureReader`），以及 `routing.Planner` 装配。进程级依赖只经
`forward.Services`（client/metrics/tokens/agents/events/responsesState/reqLog +
`NewState`/`NewEffects`/`Schedule` 端口）注入；pin/cooldown 查询只经 consumer-owned
`forward.RouteState`。管线不得 import `internal/app`、不得持有 Proxy 或触碰 `p.mu`——单次快照红线由调用方（app 的
`Proxy.forward` shim）拥有，异步分支只见到同一个 `forward.Snapshot`。上游错误公共分类（`ClassifyFailure` /
`DecideRateLimit` 及公共词表）归 `internal/provider`，供 `internal/forward` 与 `internal/probe` 共用。

`internal/mcp` 拥有 MCP 网关的 wire 语义，包括有界 JSON-RPC
帧解析（method/id/响应配对）、SSE data 帧提取、有界会话表（512 会话 × 30 分钟空闲
TTL 的 LRU，本地 session id →（server、账号、上游 session id）；**惰性回收**——无后台
goroutine，进程级跨代状态，永不序列化/落盘；回收经
锁外 `OnEvict` 回调联动子进程 kill；路由会话态（子会话/工具粘滞/聚合缓存）只经
`RouteXxx` 锁内拷贝方法访问）、header 转发白名单、路由纯逻辑（规范名聚合、
tools/call 名字改写、合成响应、`FailoverStatus`）、legacy SSE `EndpointRewriter`
（endpoint 事件 URL 逐行改写）、`StdioConn`（stdio 子进程唯一 owner：换行 JSON-RPC、
id 解复用、Close 杀进程回收），以及 `Probe`（initialize + tools/list 握手）。
HTTP 发送、凭据注入、request log、生命周期全部留在调用方：
`internal/app/proxy_mcp*.go`（`/mcp/` handler、路由编排、legacy SSE 通道、stdio 注册表、
live 事件、Web 探测）与 `internal/cli`（`mcp.go`）。实现契约见 `docs/architecture/mcp.md`。

`internal/probe` 拥有全仓所有探测执行：唯一的请求构造+发送配方 `probe.Do`
（URL join → `RewriteRequest` → headers（`/v1/messages` 预置 `anthropic-version`）→
`AuthHeaders` → `prov.Headers` → `ExtraHeaders`）、模型可调性探测
`Callable`/`Exchange`（CLI `test`、`models refresh` 与 Web 账号测活端口共用）、
三协议矩阵探测 `ProbeModelProtocols`（daemon 启动/reload 能力探测与
`models refresh` 共用）和 max_tokens→max_completion_tokens 改名重试。
daemon 的 wirecap/modelcaps 探测 pass 也经 `probe.Do` 发送。该包执行
交换并报告原始结果；上游错误的厂商/公共语义经 `provider.ClassifyFailure`
共享分类，模型协议 verdict、原因与重试策略归 `internal/runtime/wirecap`，provider
构建与凭据绑定留在应用层。

`internal/runtime/wirecap` 是端点协议能力包，拥有三态 verdict、两级并发 verdict
Store（provider 级 `Store` 与模型级 `ModelStore`，均 parent provider keyed、
leaf lock、持锁不回调应用代码）、协议选择纯策略（`ClassifyStatus`/
`ClassifyModelStatus`/`Resolve`/`ResolveModel`）、quota_state.json 顶层
`wire_caps` 的 JSON 表示，以及独立文件 `model_caps.json` 的格式与原子读写
（`ModelCapsPath`/`LoadModelCapsFile`/`SaveModelCapsFile`），以及一个模型的探测腿到协议
矩阵与 models refresh 保留判定的折叠（`ModelLegFold`——web 的 daemon 孪生、`internal/cli`
与启动/reload 探测 pass 共用的唯一实现；丢弃理由的渲染归 `internal/probe.LegsSummary`）。
`internal/app/wirecap.go` 与 `internal/app/modelcaps.go` 只保留 Proxy 侧的探测
编排和异步持久化。`proxyHealthGate.NoteWireResponsesMiss` 将运行时 404 归属到请求捕获的端点与能力层级。

`internal/runtime.Manager` 是 config generation 内可变路由状态的唯一 owner，
以单 mutex 统一 health、sticky、pin、model lock、paramBlock、spread、quota、
凭据拒绝 denials、账号并发账本（在途计数与学到的上限）、schedule 决策以及 persistence/Web detached snapshot。组合根负责连接 HTTP、持久化与 Web DTO。`QuotaTracker` 只执行轮询、refresh 去重和文件写入，不再拥有第二份
quota 状态。

Manager 的物理文件按职责拆分，但不形成多 owner：`internal/runtime/manager.go` 只定义 owner、
单锁与 generation；`internal/runtime/manager_types.go` 放边界 DTO；`internal/runtime/manager_persist.go`、
`internal/runtime/manager_quota.go`、`internal/runtime/manager_routing_state.go`、`internal/runtime/manager_health.go`、
`internal/runtime/manager_schedule.go` 分别承载持久化投影、配额、路由选择状态、健康状态和调度；
`internal/runtime/manager_concurrency.go` 承载账号并发账本（在途占位与释放、上限学习、等空位广播）；
`internal/runtime/manager_credentials.go` 与 `internal/runtime/manager_disabled.go` 分别承载转发路径凭据拒绝记录与 operator 禁用模型覆盖。
新增可变 map 或锁必须仍回到 `Manager`，不得因文件拆分建立子状态仓库。

## 编排与异步分支

- Request log 与 usage scanner 位于响应转换外层，只观察客户端协议字节。
- Analytics 的价格目录、条件抓取、原子缓存、override 解析与成本公式由
  `internal/catalog` 这一叶子包拥有；价格端点优先级由
  `internal/config` 解析，应用层 `internal/app/proxy_snapshot.go` 只适配应用 HOME 路径，
  `Proxy.pricingSnapshot` 保留配置快照和并发刷新锁。
- 统计热路径仍由 `internal/app.Proxy` 的 `MetricsStore`、`TokenCounter`、`AgentCounter` 各自拥有（三者在 `internal/observe/counters` 定义）；
  `internal/observe/stats.Flusher` 只做 cumulative snapshot → minute delta 的应用投影，
  SQLite schema、迁移、upsert、聚合查询、retention 与 legacy token import
  统一归 `internal/observe/stats`。

## 状态与锁

- `Proxy.mu`：只保护 reload-owned 对象交换（内嵌 `generationState` 整体）；请求流式期间不持有。
- `internal/runtime.Manager`：以单锁保护 generation、health、sticky、pin、
  model lock、paramBlock、spread、quota、凭据拒绝 denials、账号并发账本和 schedule。所有返回给 persistence
  或 Web 的复合结果必须在该锁内原子复制并与 generation 一起返回。
  请求排序在同一次临界区内完成 quota projection 与 health/pin/sticky/spread
  选择；Web/调试调度从同一个 detached DashboardSnapshot 做只读 preview，
  禁止为 order 二次读取 Manager。
- `internal/runtime/wirecap.ModelStore`、metrics/tokens/agents、stats flusher、
  catalog 缓存与刷新各有独立 owner/leaf lock；SQLite Store 与 wire-capability
  Store 均不拥有或回调应用运行时。
- 装配层、后台裁决与状态存储的嵌套锁边见[运行态锁顺序](runtime-state.md#锁顺序)。

HTTP/UI transport 与 admin 应用服务同归 `internal/web`：`Server` 只消费包内
consumer-owned `ReadAPI` / `CommandAPI`（JSON-safe DTO、不含凭据），不 import 或持有 `*Proxy`；
`AdminService` 是这两个端口的唯一应用适配：它把组合根经 `internal/app/web_adapter.go` 注入的
detached snapshot、mutation 与 active probe 能力投影到两个端口（端口闭包在 app 内捕获
*Proxy 并持有锁纪律，`AdminService` 自身不触碰锁或 reload-owned 状态，也不依赖 HTTP transport）；models refresh 的
upstream diff 由 `AdminService` 同步准备，协议探测/重试由 `internal/web` task owner 执行，
进度保存在 `Ports` 内的 per-AdminService 注册表并经 `/api/models` 投影；
`internal/app/web_adapter.go` 只负责 composition 与
mux 挂载。账号测活只捕获一次 runtime 快照（ProbeRuntime 端口），因此配置、路由与 provider
implementation 始终来自同一 reload generation；网络 I/O 在快照完成、锁已释放后
执行。嵌入式 UI 资源归 `internal/web/assets`，由 `internal/web/assets.go` 提供给
transport，不由根包承载。

## 生命周期

`internal/runtime.Lifecycle` 是 Proxy 级后台任务的唯一 owner：

- serve 进程只能通过 `applicationRuntime` 调用 `StartRuntimeServices` 与
  `Proxy.Close`；`serveAssembly` 在 process lifecycle 中创建它，并把其 transport
  task 和 Close callback 交给 HTTP server；
- catalog 刷新——启动时缓存过期（`startCatalog` 缓存先行）、reload、以及循环 `catalogRefreshLoop`（每分钟看一次：目录缺失或过期即刷新，上一次失败的等退避）发起的——同一时刻只有一次，必须通过 lifecycle gate 接纳，拉取在进程开始停止时中止；循环本身也是 lifecycle 任务（启动即一轮、之后每分钟一轮，没有要 flush 的状态，契约见 `docs/architecture/request-routing.md`「模块边界」）；
- provider key 换新（`providerKeyRefreshLoop`，aqp 签发的 key 到期后换新）——启动即一轮、之后每分钟一轮，每轮读当前一代的 provider 快照、锁外换新；进程开始停止时在途的换新随上下文取消，没有要 flush 的状态（契约见 `docs/backend-contracts.md`「compass 网关契约（实测）」）；
- Close 拒绝新任务，依次 drain 安全审计日志与 request log，随后等待
  loop/refresh，最后完成 stats、Responses state 和 quota final flush；stats 在
  final flush 后关闭 SQLite Store。这样 Close 返回后不会有任务向已关闭
  logger 补写，也不会遗留数据库连接。

quota tracker 的 poll/refresh task 与 persist 编排、Responses state store 的
debounce/worker 都由 `Proxy.Close` 按统一顺序停止。

Web 生命周期归 `internal/web` 的 task owner 与 session store，不混入
`internal/runtime.Lifecycle`：login-session GC 与 AQP/Codex 异步登录轮询都必须经同一
admission gate 启动。transport 关闭时先拒绝新 Web task、取消轮询并等待已接纳
任务；若任务已进入凭据落盘 commit，则允许 save + reload 完成后再关闭 Proxy。
session store 只保存 detached、transport-visible login 更新；GC 只删除超过 TTL 的
done/error 会话，不能删除仍 pending 的会话。

## CLI 与进程入口

根 `main` 函数只绑定 OS 进程边界：构造 `application`，把参数与标准输入输出错误流
交给 `application.Run`，再使用其 exit code 结束进程。`application` 拥有命令表，
`Run` 是唯一 CLI 分发入口（可测试的顶层入口），直接处理无参数、help、未知命令及其
exit code。现阶段已知命令
仍由兼容 adapter 调用既有 handler，保留其进程 I/O 与 `log.Fatal` / `os.Exit`
语义；命令级注入式 I/O 和返回式退出尚未完成。`serveAssembly` 拥有 `serve` 命令、
前台/worker signal 与 HTTP
transport 生命周期；它创建 `applicationRuntime`，后者构造 Proxy、启动运行时服务、
装配 mux/Web、执行 reload projection、持有 transport task，并以 `Close` 结束 Proxy。
`internal/cli/shutdown.go` 保留可独立测试的 HTTP drain primitive；`internal/cli/supervisor.go` 拥有
daemon/supervisor 的 signal 与 pid/probe 编排。child process detach 属性的平台差异归
`internal/cli/detach_unix.go` / `internal/cli/detach_windows.go`。

这是根 package main 内的真实进程装配收敛，不改变任何用户可见 CLI 或 serve 行为。

`internal/cli` 统一拥有 CLI 命令分发、帮助文本、参数解析、格式化、daemon 访问与全部子命令实现（serve/takeover/restore/login/add/presets/provider/logout/usage/models/config/routes/schedule/pin/unpin/unfreeze/freeze/stats/doctor/prune/test/mcp/mcp-server/replay）。
`internal/cli/clitest` 是纯测试支撑包：拥有子进程 harness（TestHelperProcess 分发）与共享 fixture，只被测试 import。

## 依赖规则

允许：

```text
transport → orchestration → target plan → target executor → provider
internal/app/web_adapter.go → internal/web（Server + AdminService）；Proxy 触达点经 web.Ports 注入
lifecycle → background components
conversion entrypoints → conversion registry → pair codecs
analytics adapter → internal/catalog
config (models.dev endpoint/cache policy) / routing → internal/catalog
request routing adapter → internal/routing → internal/catalog / internal/config / internal/protocol / internal/provider
accounts adapter / login / provider builder → internal/accounts
daemon boot / mutation flows / CLI 读路径 → internal/config（provider.json 存储 + 预设目录）
live-event publishers / SSE adapter → internal/observe/counters
target executor / Web / CLI → internal/observe/requestlog（轮转 JSONL、归档、磁盘护栏与直写 SQLite 索引）
stats flusher / admin read ports → internal/observe/stats
应用 / CLI / observe 等组件的日志调用点 → internal/observe/logx（级别过滤叶子包，serve 启动时 SetLevel 一次）
target executor 内联响应流捕获 BodyCaptureReader（internal/forward/bodycapture.go）
config / app / provider / providerbuild / login / catalog / CLI 出站调用 → internal/upstreamproxy（上游代理策略叶子包）
probe 执行（daemon 探测 pass / CLI / Web 测活）→ internal/probe → config / provider
wire verdict / target plan → internal/runtime/wirecap（无仓库内依赖叶子包）
schedule / health / resolver / quota adapter → internal/runtime
target plan / target executor → internal/protocol
composition root → internal/config → internal/catalog / internal/upstreamproxy
composition root → internal/forward → internal/protocol / internal/provider
application → serveAssembly → applicationRuntime → Proxy
```

以下闭合 allowlist 是文档中直接仓库依赖的完整清单。上图说明调用方向，标准库与外部 module 另行检查。
该清单与 `internal/archtest/architecture_dependency_dag_contract_test.go` 的
`internalRepositoryImportPolicy` 互为镜像——两处必须同步修改：

- 叶子包（不得依赖其他 `model-proxy/*` 包）：`accounts`、`archtest`（纯测试包）、
  `display`、`mcp`、`testsyn`、
  `observe/counters`、`observe/logx`、`runtime/wirecap`、
  `upstreamproxy`、`webauth`；
- `app → accounts, catalog,
  config, display, forward, login, mcp,
  observe/alert, observe/counters, observe/logx, observe/requestlog, observe/stats,
  probe, protocol, provider, providerbuild, routing, runtime, runtime/wirecap,
  upstreamproxy, web, webauth`；
- `cli → accounts, catalog, config, display, login, mcp,
  observe/logx, observe/requestlog, observe/stats,
  probe, protocol, provider, providerbuild, routing, runtime/wirecap, takeover,
  upstreamproxy, webauth`（CLI 命令注册表、全部子命令实现、serve 守护进程控制与 HTTP 客户端）；
- `catalog → upstreamproxy`（models.dev 模型元数据 + OpenRouter 价格目录）；
- `cli/clitest → accounts, config`（纯测试支撑：子进程 harness 与共享 fixture，生产代码不得依赖）；
- `login → accounts, config, display, probe, provider, observe/logx, upstreamproxy`（probe/provider：无 usage_url 且 /models 免鉴权的 provider 登录时以最小真实请求探测 key 有效性）；
- `config → catalog, upstreamproxy`（含 provider.json 存储与内置 preset 目录）；
- `forward → catalog, config, observe/counters,
  observe/logx, observe/requestlog, protocol, provider, routing,
  runtime/wirecap, webauth`（请求转发管线与单目标执行：schedule/failover 编排、target
  plan/attempt/executor、流传输与 `BodyCaptureReader`；wirecap 提供冻结的协议能力视图与纯选择策略，webauth 是请求上下文里的 forward-key id；不得回依赖 app/web/cli）；
- `observe/alert → config, observe/logx, upstreamproxy`（后台运行态告警客户端与异步去重派发器：接入 notification-service，配置独立存 `~/.model-proxy/alert.json`）；
- `observe/requestlog → config, observe/logx, webauth`（config 是生效值 accessor 所需的值类型；webauth 是 BuildInput 从请求上下文取 forward-key id）；
- `observe/stats → observe/counters, observe/logx`；
- `probe → config, provider`（`provider.ClassifyFailure` 是上游错误语义的共享入口；wirecap 仍拥有模型协议 verdict 与重试策略）；
- `protocol → observe/logx`；
- `provider → display, upstreamproxy, protocol`（display 是终端着色/文本格式化叶子工具包；protocol 仅消费无状态的 body 会话 id 提取 `SessionIDFromBody`，供 session 亲和 header 镜像；含上游错误公共分类 `ClassifyFailure`/`DecideRateLimit`）；
- `providerbuild → accounts, config, display, provider, observe/logx, upstreamproxy`；
- `routing → catalog, config, protocol, provider`（均为值类型消费）；
- `runtime → config, runtime/wirecap, provider, observe/logx`；
- `takeover → catalog, config, routing, observe/logx, providerbuild, runtime/wirecap, webauth`；
- `web → accounts, catalog, config, login,
  observe/counters, observe/logx, observe/requestlog, observe/stats, probe,
  provider, routing, runtime, runtime/wirecap, takeover, upstreamproxy, webauth`（Web HTTP/UI transport 与 admin 应用服务；不得回依赖 app/cli；upstreamproxy 用于 `Redact` 与探测 `ProviderTransport`）。

`internal/display` 拥有终端 stdout/stderr 着色状态与文本格式化工具（`C`/`Green` 等
颜色 helper、`ProgressBar`、`Money`、`Format*`、`Pad`、`Or`、`Truncate`、
`StatusColor`）。命令和展示层通过依赖清单中许可的边使用这些能力，`internal/provider` 专注于后端实现。

`internal/takeover` 拥有 5 个内置客户端（`claude`/`codex`/`kimi`/`opencode`/`pi`）配置的备份、纯 Go 渲染改写与恢复（契约见 `docs/client-takeover.md`）：支持 `Scope`（`""`/`"all"`/`"model"`/`"mcp"`）与可选 `Models`/`MCP` 子集；独立 MCP 文件在接管前不存在时记录 `-mcp.created` 标记并在 `restore` 时删除新建文件（`codex` 一并删除 `model-proxy-models.json`）；协议选择除 config 声明外还以只读方式消费 daemon 的逐模型协议探测缓存（`internal/takeover/probecaps.go` 读 `model_caps.json`，经指纹校验防陈旧）；其他输入只有 config DTO、catalog 元数据与
`routing.DefaultModelMetadata` 保守回落；
route derivation、catalog 加载（`internal/config`）与 source 标记
（`internal/routing.HydrateModels`）由本包的 `ModelFactsFor` 计算并注入
`RunTakeoverReportOpts`（调用方传入 HOME seam 以定位 catalog 缓存），包内不读取
应用运行时。

`internal/upstreamproxy` 拥有全部出站调用的上游代理策略：解析链
`providers.<name>.proxy_url → 顶层 proxy → HTTPS_PROXY/HTTP_PROXY(+NO_PROXY) 环境变量
→ OS 系统代理 → 直连`，`off`/`direct` 在该级强制直连并终止回落；支持
http/https/socks5 URL；自动来源（env NO_PROXY / 系统代理）对 loopback 恒绕过，显式配置的
代理 URL 对 loopback 同样生效；PAC/WPAD 不解析。系统代理
每进程探测一次（`Resolver` 内 sync.Once，改动需重启）；macOS 读 `scutil --proxy`、
Windows 读注册表 Internet Settings、Linux best-effort 读 gsettings。转发流量由 app 的 `Proxy.clientFor` 按请求快照解析、按生效代理身份池化
transport（`internal/app/proxy_transport.go`）；usage/quota/mint/models fetch 等按 provider 发起的
账号维护调用走 `ProviderTransport(proxy_url)`（非空 `proxy_url` 与转发路径的 per-provider override
同解析，为空落到自动链；离线 CLI 的 `test`/`models refresh` 经 `internal/cli` `ProviderClient`、
`mcp test` 经 `internal/cli` `ProxyClient`（多一层 `mcp.<name>.proxy_url` 覆盖）
按同一顺序解析，daemon 侧按 provider 发起的探测——启动/reload 的 wire-capability 探测与 models refresh 的探测腿——经同一 `transportFor`），login、catalog（pricing / models.dev）等不带 provider override 的调用走 `AutoTransport()`
（config 全局值经 `SetDefaultProxy` 由组合根在启动/reload 发布）。

`internal/archtest` 是架构契约测试的 owner：纯测试包、仓内零依赖，经 `repoRoot`
（`runtime.Caller` 定位模块根）以模块根相对路径扫描全仓生产文件。其中的
`internal/archtest/architecture_dependency_dag_contract_test.go` 是这份 allowlist 的可执行镜像：它必须发现并
分类全部生产 `internal` package、拒绝未声明边、拒绝环；新增 package 不能靠遗漏目录
绕过检查；仓库内 import 不得使用 dot/blank alias 绕过 owner matcher。扩大依赖前必须
先证明 owner 边界仍成立并更新本节，不能只放宽测试。

模块构造入口是闭合的：`internal/app/runtime.go` 独占 serve process 的
`NewProxy` / `StartRuntimeServices` / `NewWebServer` 装配；`internal/forward/plan.go` 构造
`forward.Plan`、绑定 `forward.Executor` 并构造 request `routing.Planner`；
`internal/forward/attempt.go` 构造 `forward.Attempt`；`internal/app/web_adapter.go` 构造 `internal/web.Server`。其他 `internal/app`/`internal/forward`
文件只能消费这些 seam，
不得建立第二套 owner。owner 符号只能通过已审查的直接形态引用（`pkg.F(...)` /
`pkg.T{...}` / `receiver.Method(...)` / 裸标识符调用）；function value、method value、
type alias 和 method expression 都会被守卫计为新的引用点并判定违规。

禁止：

- `internal/web.Server` 持有 `*Proxy`，或 handler 绕过 `AdminService` / `Ports`
  直接访问应用运行态；
- `internal/web` 用裸 `go` 启动绕过其 task owner 的后台任务；
- `internal/app/web_adapter.go` 恢复应用逻辑；
- request、response、SSE 各自维护协议方向 switch；
- `forward.Executor` import/持有 `Proxy`、application composition owner 或其他
  runtime aggregate；
- `internal/forward` 回依赖 `internal/app`/Proxy/`p.mu`；
- 普通 route 绕过 `newTargetAttempt` 直接拼装执行器输入；
- `cli_serve.go` / `internal/cli` / reload 绕过 `internal/runtime.Lifecycle` 启动 Proxy 级
  goroutine；
- `main` 函数恢复命令解析、serve/daemon 编排，或根包恢复第二个顶层命令
  分发器；
- 将根 `package main` 的 application/serve runtime 伪装成可 import 的
  callback bag；真实边界是薄 main + `internal/cli` / `internal/app`；
- 根包重新定义配置类型别名、加载 wrapper 或配置实现，或让 catalog 承担应用配置、转发与管理职责；
- 应用层复制 routing 的 request profile、capability/context、cross-route 或 cooldown terminal 策略；
- 账号存储操作绕过注入的根目录，或承担网络验证、Provider 构建、reload 与路由选择；
- 应用层 SSE adapter 重新声明事件类型或持有 ring、fan-out 状态；
- 应用层重新实现 request log 的 Record、writer 或查询；
- 让 bodycapture 承担日志、协议或运行态决策；
- 应用层重新声明 wirecap 的 verdict、能力表、锁或文件格式，或复制 Manager 的 health、sticky、pin、model lock 与 spread 状态；
- catalog 读取应用 YAML 或 Web 状态，协议转换读取应用运行态；
- 将 config generation 内的 map 原地修改。

## 专题文档

- 路由与失败：`routing-and-failure.md`
- 运行态与生命周期：`runtime-state.md`
- Provider pools：`provider-pools.md`
- 请求感知路由：`request-routing.md`
- 协议转换：`protocol-conversion.md`
- Request log 与实时观测：`observe.md`
- MCP 网关：`mcp.md`
- Web/API：`../web-api.md`

`internal/archtest` 用 5 条宏观架构守卫保护包依赖 DAG、外部依赖准入、测试时序纪律、公共错误词表与钥匙串边界（详见[测试契约](../engineering/testing.md)）。
合并 package 内全部生产 Go 声明，不绑定单一物理文件；adapter/facade 的精确形状
约束仍保持 file-scoped。行为与并发验证仍按
`docs/engineering/testing.md` 执行。
