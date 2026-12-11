# 调度与运行态持久化

## 适用范围

修改 `manager_quota.go`、调度排序、sticky、pin、health persistence、reload 或运行态锁时必读。

## 配额归一化

`Provider.Quota()` 返回 `provider.QuotaSnapshot{Billing, RemainingPct, Allowed, Windows, ...}`。

| provider | 来源 | Billing |
|---|---|---|
| zhipu | `quota/limit` | plan |
| codex | `wham/usage` | plan |
| volcengine | `GetAFPUsage`，需要 AK/SK | plan |
| aqp | `monthly_usage` | plan |
| kimi-code | `/usages` | plan |
| step-plan | `GET <openai_base_url>/usage`（官方 `/step_plan/v1/usage`，Bearer；2026-12-09 起） | plan |
| deepseek | `/user/balance` | pay-as-you-go |
| mimo | 无（控制台 cookie 鉴权，非 API key） | pay-as-you-go（BillingUnknown）|
| openrouter | `api/v1/key`（花费窗口 + 可选 per-key cap） | pay-as-you-go |
| opencode-go | `GET <openai_base_url>/usage`（rolling/weekly/monthly，percent=已用，端点未公开） | plan |

最长周期窗口标记为 `Ultimate`，作为调度总预算和节奏基准；更短窗口标记为 `Short`，表示短期 rate-cap。短窗口不直接参与最终 `RemainingPct` 的 min。

kimi-code 根据 Duration 自动选择最长窗口；zhipu 通过 unit 映射 5h/weekly。`TIME_LIMIT` 和 booster wallet 只展示，不参与调度。step-plan 把响应里的**全部 Credit 桶聚合成一个 ultimate "money" 窗口**（总量/余量取各桶之和）——订阅桶见底而加油包仍有余量不构成耗尽，只有聚合余量为 0 才是；`quota.windows` 无文档化的元素形状，不解析（契约见 `docs/backend-contracts.md`「StepFun Step Plan 契约」）。

**调用资格 `QuotaSnapshot.Allowed`（`*bool`）是上游对「现在是否允许调用」的显式判词，独立于窗口余量**（决策 77）：

- `nil` = 未报告。其它 provider 与该字段出现前写入的旧状态文件都是这一档，既有行为逐字不变。
- `false` = 实测拒绝。窗口与 Credit 数字照常保留（拒绝不伪写成零余量），新鲜快照据此把账号移出调度（规则见下文「Sticky」）。
- `true` = 实测允许。它**不覆盖**任何窗口自身的余量：ultimate=0 仍算耗尽，恢复证明仍要求每个窗口有余量。

`Allowed` 是观测事实，不是 operator freeze、凭据拒绝或熔断状态，也不替代这些独立信号（一个 `allowed=false` 的账号不会因此得到凭据横幅——那是转发路径证实的拒绝，见下文）。当前只有 step-plan 报告它。所有权与拷贝：内存权威值属于 Manager，`cloneQuota` 对指针做深拷贝，Dashboard/预览/持久化快照因此保持 detached；落盘键为 `allowed,omitempty`（未报告时不写键，旧文件读回 `nil`）；组合根的全量持久化快照（`internal/app` 的 `snapshotPersistedState`）与 tracker 的 `Persist`/`Load` 三处映射同步带它。

## runtime Manager 与 QuotaTracker

`internal/runtime.Manager` 是 config generation 内可变路由状态的唯一 owner。
它以一把 mutex 统一持有 generation、provider health、route/session sticky、
operator pin、model lock、model-scoped paramBlock、pool spread counter、quota
snapshot、转发路径的凭据拒绝记录（denials，见下文）和账号并发账本（在途计数与学到的上限，
见下文「账号并发账本」），并在同一临界区内完成 schedule、cooldown、resolver health gate、
persistence snapshot 与 Web dashboard snapshot；quality 子状态（EWMA errRate/TTFT）
经 `atomic.Pointer` copy-on-write 发布，写入持锁、读取免锁（见下文「Quality 打分」）。
所有复合 snapshot 都是 detached
copy；调用方不得保留或修改 Manager 内部 map/slice。

Manager 只依赖 `provider` 的 quota 值类型。Config 适配、HTTP、状态文件编码、
Web DTO 映射和 lifecycle 都留在应用层（`internal/app`）；Manager 持锁时不得回调这些外部职责。

`QuotaTracker` 默认每 5 分钟并行轮询，负责 provider `Quota()` 调用、manual/429
refresh 去重、poll/refresh lifecycle 和 `~/.model-proxy/quota_state.json` 的文件
编排。quota snapshot 的内存权威值属于 Manager，tracker 不持有第二份 quota map。

**同步语义（last-known-good）**：quota snapshot 是后端同步观测，不是 config 派生态——
使用上一次的 cache，同步成功才切换，同步失败不改变任何数据：

- 提交侧（`Manager.MergeQuotas`/`SetQuota` 的 `quotaSyncFailedKeepsExisting` 守卫）：
  `Err != ""` 的快照永不覆盖已存在的条目（调度继续吃上一个 tier/surplus），“无信息”
  不是降级理由；首次观测（尚无条目）仍会写入，供操作员看到 unknown 档的原因。
  持续失败的诚实退化路径是 staleness aging（3× poll interval 后投影为 unknown），
  不是硬重置。失败在 tracker 侧打一条 `[quota] <name> sync failed ...; keeping
  last snapshot` warn——否则快照为何老化对操作员不可见。
  **提交信号是三态的**：`Manager.CommitQuota` 返回 `QuotaCommitResult`
  （`QuotaCommitApplied` 已提交 / `QuotaCommitKept` 失败保留=无操作 /
  `QuotaCommitRejected` generation 拒绝）；`SetQuota` 的 bool 只表示
  “被接受”（kept 也算接受），需要区分“真的提交了”的调用方必须用 CommitQuota。
  tracker 侧 `commitSnapshot` 透传该三态：`PollOne` 对 kept 返回 false
  （不 Persist、不清 cooldown、不向 Web/admin 报“已刷新”）；`RefreshOne`
  对 kept 不 Persist 也不写 `RefreshGuard.last`——无变化的同步不得用 debounce
  吞掉下一次可能学到东西的 refresh。
- 副作用侧：失败的同步不参与 `QuotaRecoveredClearCooldown`（pollAll 的 `polled`
  集与 PollOne 的判定都以 `Err == ""` 为前提）——no-op 同步不得用陈旧观测推翻
  新鲜的 429 预测。正面预算证据（`quotaProvesBudgetAvailable`）另有一项必要条件
  （决策 77）：上游显式 `Allowed=false` 的快照**不是**恢复证明——窗口仍显示有余量
  也一样，429 预测必须保留；`Allowed=true` 仍须每个窗口有余量（不覆盖零窗口），
  `Allowed=nil` 保持只看窗口的原规则。被拒的快照是一次成功同步（提交、落盘、不记
  syncErr），只是清不动冷却。完整说明见 `docs/architecture/routing-and-failure.md`
  「冷却被配额测量推翻」。
- **失败可见性（tracker 侧 syncErrs）**：kept-last-known-good 会把失败从数据面
  完全抹掉（存量快照无 Err，Accounts 药丸继续显示老数字），因此 tracker 在
  `recordSyncOutcome`（pollAll/PollOne/RefreshOne 的共同咽喉，兼打上文的 warn 日志）
  里记录每 key 最近一次失败同步 `{Err, At}`（`SyncErrors()` 脱离式副本，nil-tracker
  安全），成功即清除；`recordSyncOutcome` 在 `t.mu` 内按 generation 门控（防止旧代在途
  轮询在 reload 剪枝后把已移除账号重新写回），`PruneSyncErrors(generation, liveKeys)`
  在 reload 释放 `p.mu` 后按新 provider 集剪枝（不清空保留的 quota 快照；`ClearForGeneration`
  用于启动 fingerprint 不匹配，同样经它剪枝）。内存态、
  不持久化（观测元数据，重启后首轮 poll 重建）。消费面：admin Dashboard 把它附到
  `/api/status` 的 `quota[name].SyncErr/SyncErrAt`（Accounts 药丸/Usage 横幅 + SSO
  Re-login 按钮）；组合根把它经 `runtime.CredentialErrClass` 分类
  （session-expired / not-logged-in / auth；网络/5xx 不是凭据问题，不徽标；带网关拒绝页面的
  403 同步错误也不是——那是网关安全策略在拒绝网络路径，`provider.GatewayRefusalText` 先于状态码
  关键词判定，不归任何凭据类）后作为
  Schedule 链节点的 `credential` 徽标——**只解释不重排**，排名仍按 last-known-good。
  **出站代理拨号失败**（文本形态 `proxyconnect tcp: dial tcp <addr>: <cause>`；
  `provider.ProxyUnreachableText`，解析在 `upstreamproxy.ParseUnreachable`）同样不归凭据类，
  且**先于** `auth` 关键词判定：错误串带着它想访问的 URL，codex 的 token 端点在 auth 主机上，
  2026-12-01 停掉的本机代理因此被标成 `auth`、弹了 40 小时重登横幅。Web/CLI 展示层把它单独
  归为 `proxy` 类——Web 药丸 `Proxy unreachable` + `proxyFailureHint` 说明行（哪个代理、原因、
  是否该 provider 自己的 `proxy_url`、去 ⚙ 里改），CLI `serve status`/`usage` 给说明与
  `provider set <name> --proxy-url <URL|off|inherit>` 修法；原始错误串一律保留为证据，
  serve.log 的行与节奏不变（用户裁定）。动机与取舍（决策 67）：起因是 codex 的 `proxy_url` 指向一个
  停掉的本机代理——配额同步连续失败，界面上只见笼统的「Sync error」（实为被误标成 `auth`），而要
  去掉这个代理只能手改 `~/.model-proxy/provider.json`。现在 provider 的出站代理有正规的配置与清除
  入口（`provider set <name> --proxy-url <URL|off|inherit>` 与 Accounts 页 ⚙ 设置浮层，都走既有的
  store mutation，不新增命令或端点）；凭据横幅与 Schedule 的 `credential` 徽标不接代理不可达这一类。
  带 userinfo 的代理 URL 在一切展示面去掉 userinfo（`upstreamproxy.Redact`：`/api/config` 的
  `provider_meta`、`/api/accounts`、CLI 回显、浮层预填）；浮层只提交改过的键，所以存储里的账号密码
  不会被一个「看起来没变」的保存覆盖掉。归属判定与表单形态的取舍见 `docs/frontend.md`「Provider settings」。
- **转发路径的凭据拒绝（Manager 侧 denials）**：轮询只记录 `Quota()` 同步的成败，
  从不记录凭据拒绝——两者是独立信号。控制台型实现（qwen-plan / mimo / static）零 HTTP、
  永远成功，订阅失效或 key 被吊销不会留下 syncErrs；实测型实现（step-plan 自 2026-12-09
  起查官方 `/usage`）的一次成功同步只说明用量端点答了测量（被拒的 `allowed=false` 也是
  不带 `Err` 的成功测量），并不证明凭据在推理端点可用。所以 executor 在账号归因处（刷新后仍 401、账号停用
  码、订阅失效 message，见 `docs/architecture/routing-and-failure.md`）经
  `State.RecordCredentialDenied` 上报，Manager 以 `RecordCredentialDenial(name, class,
  err, generation)` 记入 `denials`（每账号一条 `{Class, Err, Since}`；class 即
  凭据词表 auth / account-disabled / plan-inactive，Err 取上游证据首行、至多 200
  字符，Since 是本轮失效的首次观测——重复上报刷新类别与证据但不移动 Since）。生命周期
  与 health 刻意不同：**该账号下一次 `RecordSuccess` 才清除**；`ReplaceGeneration`
  只按 live key 集剪枝（账号仍配置则跨 reload 保留——凭据不会因为别的东西 reload 了
  而恢复）；unfreeze（`ResetHealth`）不清（它是"现在重试"，不是恢复）；内存态、
  不持久化。`Dashboard` 以 `CredentialDenials` 脱离式副本带出，admin 投影合并进
  `/api/status` 的 `credential_alerts` 与 `quota[name].denial`，schedule 节点徽标同源
  （轮询的凭据类记录优先，字段契约见 `docs/web-api.md`）。
- **账号并发账本（Manager 侧 concurrency，`manager_concurrency.go`）**：每个运行态 provider
  键一条 `{inflight, cap, stated, 上调 streak}`。占位（`TakeInflightSlot`，带占位时的在途数
  作为该请求的视角）与释放（`ReleaseInflightSlot`，带结局 `InflightOutcome`：上游 2xx / 派发后
  未获 2xx / 无判词）成对；只有前两种结局动 streak。在途计数是**进程事实**，
  与 generation 无关：占位/释放不按 generation 门控，`ReplaceGeneration` 只把整张表剪枝到
  live key 集（存活账号保留上限与在途请求；被移除账号的在途请求释放时落到空处），`persist()`
  不捕获它。上限是关于上游的观测：`unfreeze`（`ResetHealth`）清除上限（明说与推断都清、
  streak 清零）但**不动在途计数**——解冻不能让在跑的请求消失；内存态、不持久化。`available()`
  不含饱和：健康与「忙」是两个事实，MCP 网关选账号只看前者。规则本身（上限怎么学、门禁在哪、
  全饱和怎么等）在 `docs/architecture/routing-and-failure.md`「并发上限（在途门禁）」。
  `Dashboard` 把在途数与上限放进各账号的 `ProviderStatus` 行（只有并发状态的账号也有
  closed/available 行），经 `/api/status` 的 health 条目暴露。
- **失败文本即证据**：用量端点答 200 但 body 不是该 provider 的格式时（kimi-code
  `/usages`、opencode-go `/usage`、zhipu 配额、step-plan `/usage`），错误串为
  `not <provider> <endpoint> format: <片段>`——`provider.quotaFormatSnapshot` 取响应 body
  的前 120 字节并折成单行，空 body 写 `empty body`。该串进 `[quota] … sync failed`
  日志、`/api/status` 的 `SyncErr` 与 `usage` 输出；此前没有存量快照时它就是该账号的
  `Err`（`/api/status` 的 `quota[name].Err`、`serve status` 的 `no data (<ERR>)`），并随快照
  落 `quota_state.json`；复发时据此区分网关 HTML、错误信封与
  空 body。分类器（`IsTransientQuotaErr` / `CredentialErrClass`）对整串做子串匹配，片段
   里的词同样参与分类。解析失败类同样带证据（同一 120 字节、折单行口径；证据本体是
   `provider.quotaBodyEvidence`，`quotaFormatSnapshot` 在其上构造快照）：codex
   `parse wham/usage: <json 错误>: <片段>`、deepseek `parse user/balance: <json 错误>: <片段>`、
   step-plan `not step-plan usage format: <原因>: <片段>`（schema/`quota.state`/时间/Credit 校验失败同一前缀）、
   aqp `monthly usage response parse failed` / `monthly usage data parse failed: <json 错误>: <片段>`。
   aqp 非 200 的证据为信封 `message`（否则 body）；其 `session` 探测只读展示出来的证据
   （证据里看不到该词就不会判会话过期），`retcode≠0` 的 `message` 同样折单行、120 字节上限。
   aqp 的 `monthly_usage` 抓取与其余计费端点走同一共享管线（`usageSend`：共享 client、
   per-provider 代理链）。
- reload 侧（`ReplaceGeneration`）：quota cache 跨 generation 存活，只在同一临界区
  内对 live key 集合（config 名 + 池化虚拟 `name#<accountID>`）剪枝——被移除的
  provider/登出的账号原子丢弃，存活者继续用 cache 直到 reload 后的 `PollAsync`
  成功切换。旧实现整表清空曾把未声明 `billing:` 的实测 plan provider 在轮询窗口内
  降为 unknown 档，让声明 plan 的 provider 越过更高优先级的目标（opencode-go
  档位翻转事故）。boot 路径不变：磁盘恢复仍受 config fingerprint 门控；键迁移
  （provider-pools.md）在 tracker Load 之前把 quota_state.json 的裸父名条目改键到
  虚拟键，reload 时则由 `Manager.RenameQuotaKeys` 在 generation 交换前完成同一
   搬运——两种路径下历史 last-known-good 快照都不被 live-key 过滤丢弃。reload 侧的搬运
   在最后一个可失败的锁外步骤（guard scanner 构建）之后、紧邻 generation 交换的写锁之前
   执行，reload 中止时不会留下半迁移的 quota cache。

轮询范围 = **全部已构建 provider**（含池化虚拟账号 `name#<accountID>`）。`Quota()`
能服务什么由 provider 实现决定：配了 `usage_url` 的做 HTTP 查询（deepseek 的
`/user/balance` 余额即其 quota 窗口）；step-plan 不配 `usage_url` 也做 HTTP 查询——端点由
`openai_base_url` 派生（`usage_url` 非空时是显式覆盖）；console-only 实现（qwen-plan / mimo /
static）零 HTTP、返回本地 Notes snapshot。config 的 `billing:` 标签**不**门禁轮询/展示/调度（2026-09-24
移除，历史见下文「tier 档位」段），它只作为无实测快照时的显式声明档位回退。

状态文件包含：

- provider quota snapshot；
- route-keyed sticky；
- provider health cooldown；
- model locks；
- model-scoped paramBlock；
- config fingerprint；
- 顶层 `wire_caps`：provider 级 wire 探测 verdict（`{base_url, chat, responses, probed_at, probe_version}`，三态以 `"yes"/"no"/"unknown"` 字符串落盘；旧版 `anthropic` 字段已随「anthropic 支持改由 config `anthropic_base_url` 声明」移除，旧文件里的该字段读取时忽略），按 parent provider 名 keyed。能力按端点归属。reload 保留同 parent、同 OpenAI base URL 的结论，更换或移除端点会丢弃旧结论并拒绝迟到的探测和 404 回写。恢复时同时要求 parent 仍存在、记录的 `base_url` 与当前 config 一致**且 `probe_version` 为当前探测语义版本**（`runtimewire.ProbeVersion`，当前 2 = 工具注入的 agent 级探测；v1 裸 ping 条目按不匹配处理、全量重探），不匹配即作废重探。探测完成与 404 纠正时经 async persist 写盘（请求路径不得同步 persist——forward 不持 `p.mu` 转发，但 persist 经 fullSnapshot 取 `p.mu.RLock`，同步调用会排在 pending reload writer 之后阻塞请求路径，故一律异步）。verdict、选择策略与并发 map 统一归 `internal/runtime/wirecap.Store`。
- 独立文件 `model_caps.json`（quota_state.json 的 sibling，路径经 `runtimewire.ModelCapsPath(qpath)` 派生）：模型级三协议矩阵（`{version:4, providers:{<name>:{fingerprint, probed_at, models:{<id>:{chat, anthropic, responses, chat_cause?, anthropic_cause?, responses_cause?}}, upstream?:{<id>:{first_seen,last_seen,present,callable?,dropped?,pending?}}}}`，三态同 `wire_caps` 字符串）。与 `wire_caps` 同文件共存不同，模型级能力有自己的文件生命周期；原子写沿用 quota 模式（同目录唯一临时文件 + fsync + rename + best-effort 父目录 fsync，目录 0700、文件 0644）。**失效按 fingerprint（无 TTL）与文件 version**。fingerprint = `providerbuild.ProtocolConfigFingerprint`（provider_id|openai_base_url|anthropic_base_url|sorted(headers) 的 sha256 前 16 hex），boot 只恢复 fingerprint 仍匹配当前 config 的条目，provider 从 config 删除即丢；fingerprint 不覆盖 models 列表，故每个探测 pass 另行把当前 config（models: ∪ 显式/派生路由 target）不再服务的 model 条目从 store 剔除（`ModelStore.PruneModels`，prune 触发 async persist）——从 config 删掉的 model 不会滞留在矩阵和 /api/models 投影里；version 不匹配（探测语义变更，如 v2 起探测腿注入 function tool 声明、v3 起计入腿级拒绝措辞("model not supported"/"not supported by this endpoint"),v4 起裸 "not supported for" 收窄为 "not supported for <model> in <path>" 正则(排除套餐层措辞误伤)）整份文件按缺失处理、全量重探；operator disabled 的（provider, model）对（`disabled_models.json`，Manager 内存态的同一投影；过滤键集与 `TargetDisabled` 对齐——config 父名键 ∪ 池化虚拟账号键 `name#<accountID>`，虚拟键 disable 的 model 同样不探，因为 verdict 按 parent 共享）**不探测**：不发包、不占 eligibility，已存 verdict 冻结保留（`PruneModels` 的 keep 集仍含它们）；CLI/daemon `models refresh` 同样跳过探测并把 disabled 条目的已存 verdict 原样带进替换矩阵（not probed ≠ dropped）。每腿可另存 `transient`/`quota`/`auth`/`model-denied` 原因（`<leg>_cause`，可选字段，version 不变）：`ModelProtocols.ProbePending` 只让 legacy 无原因 unknown 与 `transient` unknown 进入后续探测，`quota`（账号配额耗尽）与 `auth`（鉴权/网关拒绝）不在每轮 pass 重探，`model-denied` 是确定性 No。已结论或已归因 quota/auth 的 model 不再作为同伴 transient 腿的殉葬品重探（stale fingerprint 条目仍整体重探）；探测 pass 对 inconclusive 腿打一条 warn（`[modelcaps] <p>/<m> leg <leg> inconclusive: status=N err=...`，只含 status/err 不含 body）。**unknown 合并规则（anti-flap）**：新探测矩阵里的 unknown 腿是「无信息」而非否定——`ModelStore.Put`/`ReplaceProviderModels`/CLI `persistModelCaps` 在 fingerprint 一致时把 unknown 腿合并回旧结论（`MergeOnUnknown`：新结论覆盖旧值；新 unknown 在旧腿已结论时保留旧 verdict/原因，旧腿也未结论则采用新原因），一次性 429/超时风暴不再把已结论的 yes 降级成 `? unknown`（zhipu 实测：429 腿累计近 2000 次）；已结论的修正（yes→no）不受合并阻塔，运行时 404 纠正路径不变。探测 pass 是 single-flight：`wireProbeMu`（TryLock）保证不重叠，运行中再到的触发最多合并出**一个**后续 pass（`wireProbePending`，后续 pass 起跑时读当前 generation，合并不会探旧配置），已有后续排队时其余触发直接返回——SIGHUP 风暴不再把每信号一整轮 pass 堆进 quota poller WaitGroup（会拖住 shutdown）。外层 `runWireProbeRetryChain`（`wireProbeRetryMu`/`wireProbeRetryPending`，同样 single-flight + 至多一个合并后续）在 transient unknown 仍存在时按 15s/30s/60s 追加有界重试，quota/auth 不进入重试链，shutdown 取消退避等待；单次 pass 跑在 stop-aware 且带 wall-clock 预算的 context 上（`wireProbePassContext`：quota tracker stop 即取消，预算 `wireProbePassBudget` 4s 远小于 8s 优雅退出窗口）：探测 http 请求绑定该 ctx，慢上游不会挡住 `quota.Stop()` 的 Wait 与其后的 final persist（此前 30s 单腿超时 × `context.Background()` 派发曾让 Wait 越过 supervisor hard-kill 窗口、final persist 永不执行）；被取消/超预算的腿不落任何 verdict，下轮 pass 重探。单腿超时 30s（BigModel 思考模型冷启动 TTFB 可超 10s）。探测完成与模型级 404 纠正时 async persist（quota-tracked goroutine，死锁理由同上；**写盘前 stat 目标文件 mtime，比 boot restore/每次 reload 重读时记录的基准新——即 CLI `models refresh` 等外部写者在其后写过——则不写盘，改为重读文件 + `Restore` 采纳外部状态并 re-baseline（与 reload 重读同一动作；只跳过不采纳会在无 reload 跟进时让守卫永久 latch、daemon 自身写盘被无限抑制），文件不可读才维持 defer；基准在每次读盘与自身每次成功写盘后更新**：否则 CLI 写文件 → SIGHUP 的窗口内，一个早先触发的 async persist 抢在 reload 重读前执行，会用 daemon 较旧的内存快照覆盖 CLI 刚写入的结论，split-brain 从 persist 侧复活）；`POST /api/models/refresh`（`models refresh` CLI 的 daemon 孪生）探测健康（至少一个**被探测** model 保留）时经 `ModelStore.ReplaceProviderModels` 整体替换该 provider 的条目并 async persist（全候选 disabled——什么都没探——或 impl 缺失时不替换，fail-closed，否则只含 disabled rider 存量 verdict 的矩阵会抹掉候选集外 model 的 verdict）。`upstream` 是该 provider 的上游列表台账：`first_seen`/`last_seen` 记录首次/最近仍在列表的时间，`present=false` 表示本次下架，`callable` 记录至少一腿 Yes（配置写入失败后下轮继续候选），`dropped` 记录确定性淘汰（默认刷新跳过，`--force`/Shift+点击重检），`pending` 记录 transient 待重试；未配置且末次探测只有 quota/auth unknown 的模型 `pending=false`，默认刷新同样不再探它（需 `--force`/Shift+点击）。台账随矩阵同 fingerprint 失效，CLI 与 daemon 共用同一文件和 mtime 冲突守卫；`ReplaceUpstream` 只替换台账并保留矩阵，`ReplaceProviderModels` 保留同 fingerprint 的台账。异步刷新的 `running/retrying/done/error` 进度只在 admin ports 内的 per-Service 注册表（web task owner 管理任务生命周期），不落盘。并发 map 归 `internal/runtime/wirecap.ModelStore`（跨 reload 存活）。启动时恢复已有的模型文件，每次 reload 都执行 `Restore`（reload 先**从磁盘重读** `model_caps.json`——CLI `models refresh` 直接写这个文件，reload 只恢复内存快照会让运行中的 daemon 直到重启都看不到 CLI 的 verdict；async persist 的 mtime 守卫命中时也会重读采纳（见上），reload 重读仍是主采纳路径；文件缺失/不可读时回退内存快照），在 `p.mu` 写锁内对重读结果自校验（fingerprint 变化的条目立即丢弃），并把 fingerprint map 安装为 store 的 expected fingerprints：`Put` 携带与 expected 不一致的 fingerprint（reload 前捕获 cfg 的旧探测 pass 在 swap 后才写回）会被静默丢弃，stale verdict 不能覆盖新 generation 的状态。CLI `models` 列表/refresh 表对它做**只读**投影（fingerprint 必须匹配当前 config；文件缺失/畸形静默降级为无数据，PROTOCOLS 列显示 `-`）。takeover 的协议变体选择同样**只读**消费它（`internal/takeover/probecaps.go`，同一 fingerprint 校验；探测 no 会推翻端点声明、yes 可补出静态判定拿不到的 responses 腿，缺失/陈旧一律回退静态声明）。

模型刷新端口的单次快照、旧 fingerprint 拒绝、取消与 config 提交边界见
[`Web/API — 模型刷新提交边界`](../web-api.md#模型刷新提交边界)。

陈旧超过 `3 × quota_poll_interval` 或带错误的 quota snapshot 视为 `BillingUnknown`，不得误当 pay-as-you-go。这里的 maxAge 唯一来源是 `QuotaTracker.FreshnessMaxAge`（在 tracker `Start()` 时与轮询 cadence 一起冻结）；真实调度、`/debug/schedule`、`/debug/route`、失败分类以及 `blocked`/`skipped` 归因都必须消费同一值，不得用热改后的配置重算。

**新鲜度 = 距上次成功同步的时间**，不是上游观测本身的年龄：tracker 的 `FetchQuota`（`PollAll`/`PollOne`/`RefreshOne` 的共同取数口）把每个返回快照的 `AsOf` 规范化为该次**本地 poll 时刻**，provider 解析器写进 `AsOf` 的上游观测时间（如 step-plan 的 `observed_at_ms`）到不了 runtime 的 aging 判定。因此下文所有 `AsOf+maxAge` 边界（tier 档位、配额耗尽跳过与恢复上界、冷却恢复证明）量的都是「这份测量是多久前成功同步来的」——一份较旧但刚成功取得的观测不会仅因上游时间戳陈旧而 fail-open；反过来，同步持续失败时存量快照按本地时间自然失鲜。上游时间戳只在校验层起作用（step-plan：必须为正、且不得比本地时钟晚超过 1 分钟）。

tracker 在每次 commit 新快照（pollAll/pollOne/429 refresh）时，以**上一次已 commit 快照**为基线计算 ultimate 窗口的耗尽预测：`rate = Δused/Δt`，`ExhaustionEta = as_of + remaining/rate`，挂到 `QuotaSnapshot.ExhaustionEta` 后进 Manager。以下情况不预测（零值）：首个快照无基线、任一侧带错误、速率 ≤0（空闲或窗口已 reset）、`Δt > 3 × quota_poll_interval`（轮询断档，基线陈旧）、窗口已耗尽或未测量。预测**仅展示用**（`usage` CLI 窗口行尾、Web Status 配额卡），调度不读，不落盘；重启后首轮 poll 可用从 quota_state.json 恢复的上一快照作基线（断档超界则不预测）。`usage` CLI 是独立进程、单次 live fetch，其基线是经 `provider.DecorateExhaustionEta` 读取的持久化快照（按普通 provider 名 keyed；池化虚拟账号 key 无 CLI 预测）。provider 若把上游观测时间写进 `AsOf`（step-plan 的 `observed_at_ms`），`Usage()` 先把它换成本地查询时间再算 ETA：落盘基线盖的是本地 poll 时间戳，两侧必须同一时钟，否则一次落后于上次 poll 的观测会缩小甚至抹掉预测。

当前实现使用 tracker 实例内的 `persistMu` 串行化 snapshot → **唯一同目录临时文件** → rename（每次写一个唯一 `.tmp`，多个 tracker/process 或 tracker 与同步调用者不再争用同名，rename 不会再 ENOENT），rename 后再 best-effort fsync 父目录（否则 crash+reboot 可能丢掉目录项本身；部分平台/文件系统不支持目录 fsync，仅记 debug），启动期 quota_state.json 键迁移（`renameQuotaStateProviderKeys`）同样在 rename 后经 `wirecap.SyncParentDir` 做 best-effort 父目录 fsync，并在 quota poll、manual refresh、部分 429 refresh 和 unfreeze/freeze 时写盘。`Proxy.Close` 先通过 lifecycle gate 停止接收新任务，再等待 poller goroutine（含 reload 的 `pollAsync` 与 429 的 `refreshAsync`）后做 final flush；dispatch 的 accepting 检查与 `WaitGroup.Add` 在同一把锁内，不得与 shutdown 的 `Wait` 竞争。

### config generation 一致性

Proxy 为每次成功 reload 分配单调递增的 config generation。forward、decisions selector、
resolver spread、quota poll 和 guard 判定调用（`internal/app/model_call.go` 的
调度 seam：读 Manager.DecideOrder 排序与冷却可用性、用独立 sticky 槽
`guard-adjudicate:<model>`，把判定腿的成败/429 回写 health——与 forward 共享
同一健康视图）都携带开始时的 generation；health、sticky、
modelLock、paramBlock、spread、quota 和 quality（错误率与 TTFT 样本同 gate）
mutation 由 Manager 在同一锁内校验
generation，旧请求和慢 poll 的结果直接丢弃。**例外：quota 是后端同步观测，
cache 跨 reload 存活（见 quotaTracker 节的同步语义），只随 generation swap
原子剪枝到 live key 集合，不受 generation 丢弃规则约束。在途占位与释放
（`TakeInflightSlot`/`ReleaseInflightSlot`）同样不按 generation 门控——运行中的请求是进程事实，
无论它捕获的是哪一代；并发上限的学习（`NoteConcurrencyLimit`）照旧受 generation 约束。**

reload 按 `Proxy.mu → runtime.Manager` 一次性切换 cfg/providers/routes generation；
`Proxy` 的字段按所有权分组成两个内嵌结构：`generationState` 是这次交换的完整
reload swap unit（本段列出的全部字段），`processServices` 是跨 reload 存活的进程级
服务；archtest 钉死两个分组的精确成员，新字段不得直接落在 `Proxy` 顶层。
`Manager.ReplaceGeneration` 原子清空旧 health、sticky、model lock、paramBlock、
spread 和 quality（发布空 quality map），operator pin 有意跨 reload 保留；quota
cache 有意跨 reload 存活并剪枝到 live key 集（同步语义见 quotaTracker 节）；并发账本
同样只剪枝——在途计数是进程事实，上限是关于存活账号的观测。`persist()` 按同一锁顺序捕获
config fingerprint 和 Manager 的 `generation + quota + health + route-keyed
sticky` 原子 snapshot，不允许分别读取后拼装。reload 交换完成后同步写入「新
fingerprint + 已清空的 health/sticky + 剪枝后的 quota cache」——紧随其后的 crash
在重启后继续吃到实测档位；写盘失败以“配置已生效但 durability
降级”的 warning 返回，调用方不得回滚已经与 runtime 分叉的 config 文件。

### 已知缺口与目标契约

- health/model lock/paramBlock mutation 应进入 debounce 单写者，而不是只依赖下次 quota poll。

恢复只采纳未过期条目，且 config fingerprint 必须匹配。恢复的 circuit failure count 置为 threshold，使下一次失败立即重新开路；网关拒绝计数同样置为 `GatewayRefusalThreshold`，下一次被网关拒绝的探针重新开路。

旧版无 fingerprint 文件仅保留兼容读取，不应扩展新的无指纹状态。

## Responses 对话状态

`responsesStateStore` 只服务于 Responses 客户端跨协议访问无 `previous_response_id` 能力的 chat/anthropic 后端。状态与 quota tracker 分离，写入同目录 `responses_state.json`：

- key 为 session + response id；缺 session 时仅接受唯一 response id；
- TTL 30 分钟、最多 512 条、单条 2 MiB、总量 32 MiB；
- 250ms debounce 异步落盘，目录 0700、文件 0600；每次使用同目录唯一临时文件、fsync 后原子 rename；
- `Proxy.Close` 停写、等待 owner 并 final flush；
- 命中后展开完整 input/output 历史；miss 只对本次 orphan/dangling item 做保守修复。
- 只记录 completed 和因 `max_output_tokens`/token length 截断的 incomplete；content_filter、其他中止或带 error 的响应不进入 replay state。

## Proxy 生命周期

`internal/runtime.Lifecycle` 是 Proxy 级后台任务的唯一 owner。daemon 只调用
`StartRuntimeServices` 和 `Proxy.Close`，不得自行启动或关闭 stats flusher、
request logger、catalog refresh。生命周期 gate 在同一 mutex 内完成
accepting 检查与 `WaitGroup.Add`；shutdown 顺序为：

1. 拒绝新任务并关闭 stop channel；
2. 停止 stats 周期循环、drain request logger；
3. 等待已接纳的任务：catalog refresh（启动、reload 或 `catalogRefreshLoop` 发起，拉取在进程开始停止时中止）与 `catalogRefreshLoop`、`providerKeyRefreshLoop` 两个常驻循环；
4. final stats flush；
5. 关闭并 final flush Responses state；
6. 停止 quota tracker 并持久化 quota/health/wire state。

`Proxy.Close` 幂等。测试直接构造 Proxy 时仍必须注册 cleanup；只有通过
`StartRuntimeServices` 启动的 request logger 才由 lifecycle 关闭，测试手工注入
但未启动的 logger 不得在 Close 中等待一个不存在的 loop。

### HTTP transport 关闭

HTTP listener、在途 handler、SIGHUP reload loop，以及 `internal/web` task owner
管理的 login-session GC/AQP/Codex 异步登录属于 daemon transport 生命周期，
不属于 `internal/runtime.Lifecycle`。SIGINT/SIGTERM 的关闭顺序是：

1. transport gate 拒绝新的 handler/reload；Web owner 拒绝新任务并取消轮询；
2. 显式 `http.Server.Shutdown` 停止接入并等待在途 handler，deadline 为 8 秒；
3. deadline 超时时先由 gate 以显式 cause 取消所有已接纳 handler 的 request
   context（`TransportHandlerGate.CancelInFlight`），再调用 `http.Server.Close` 强制
   断开连接，并继续等待所有已接纳 handler 完成退栈；
4. 等待 SIGHUP 和 Web owner 返回；已进入凭据写入 commit 的登录任务必须完成
   save + reload，未进入 commit 的网络请求/轮询等待由 context 取消；
5. 最后调用 `Proxy.Close`，执行 request logger、Responses state、stats 和 quota
   的 drain/final flush。

第 3 步不能在 `Server.Close` 返回后立即关闭 Proxy：Go HTTP server 不保证此时
所有 handler 已经返回，必须以独立 admission gate/WaitGroup 证明 handler drain
完成。8 秒 deadline 小于 supervisor 的 10 秒 worker hard-kill 窗口，为最终持久化
留出时间。信号 goroutine 只发起 shutdown；不得在其中直接 `os.Exit` 绕过上述顺序。
deadline 超时的 Warn 带上 gate 的在途 handler 计数（`forcing active connections
closed (in-flight handlers: N)`）：N 是 deadline 时刻仍未返回的已接纳 handler 数——
以已提交的流式应答为主，非流式在途请求与 `/api/events` 订阅同样计入，所以它是重启
影响面的上界，不等于被截断的流数。被截断的流各自落归因行，且必须指认服务端：gate 给
每个已接纳请求派生 `context.WithCancelCause` 子 ctx，强关前先 `CancelInFlight` 以显式
cause（`shutdown: HTTP drain deadline exceeded, connection force-closed`）取消在途
request context——net/http 对「对端离开」和「服务端自己关闭连接」都只用裸
`context.Canceled`，不先报名的话 executor 只能把被截断的流写成 client 断开（11-22 21:14
重启强关 37 条流、11-29 02:50 强关 2 条，当时都只能靠这行 Warn 的计数对照归因行反推）。
Serve 自身失败后的 teardown `Server.Close` 同样先以 `shutdown: server closed, connection
force-closed` 报名。归因行的形态与判据见 `protocol-conversion.md`「提交后流中止的归因
日志」。长生成的 drain 存活率取决于 8 秒预算，批任务在跑时重启必然截断在途流。
锁定测试 `internal/cli/serve/shutdown_inflight_test.go`、
`internal/targetexec/executor_server_close_test.go`。

## 锁顺序

请求、reload 与后台任务共享以下取锁方向。每行表示实际嵌套的锁，Manager 与两个 wirecap 存储分别访问。

| 外层 | 可获取的内层锁 | 使用场景 |
|---|---|---|
| `adjudicate.Service.mu` | `Proxy.mu.RLock` | `Enqueue` 通过 `AdjudicationConfig` 读取当前配置。这个回调只读内存，Proxy 持锁期间禁止进入裁决队列。 |
| `QuotaTracker.persistMu` | `Proxy.mu.RLock`（通过 `FullSnapshot`） | 串行化 quota 文件的快照与写盘。reload 释放 Proxy 状态锁后才调用 `Persist`。 |
| `Proxy.modelCapsPersistMu` | `Proxy.mu.RLock`、wirecap 模型存储锁 | daemon 的模型文件读写串行化。采纳外部刷新时在同一配置读锁内验证 fingerprint 并恢复条目。 |
| `Proxy.mu` | `runtime.Manager` 或 `wirecap.Store`、`wirecap.ModelStore` 的状态锁 | 在一个配置代内获取请求视图、捕获持久化快照或发布 reload 状态。 |

并发空位广播（`WaitInflightSlot` / `ReleaseInflightSlot`）遵守同一方向：释放出空位的 release、unfreeze 清除上限、reload 剪枝掉账号，都在 `m.mu` 内关闭并退役广播 channel，这只是内存操作；被唤醒的等待者只是重新去拿 `m.mu` 复核自己的目标——有空位才返回，否则重新停驻——持锁期间不回调任何人。

Manager 与 wirecap 持锁时禁止反向调用 Proxy、裁决服务或 quota tracker。文件读取、写入与 HTTP 编码均在释放配置和状态锁后执行；文件串行化锁可以覆盖相应文件操作。后台 probe 的 `wireProbeMu` 只串行化扫描，持有状态锁的路径不得等待它。

## 调度分

`QuotaSnapshot.Surplus(now, peakMult)`：

```text
surplus =
  ultimate.remaining
  - short.remaining × short.total/ultimate.total × (peakMult-1)
  - clamp((ultimate.reset-now)/ultimate.duration, 0, 1)
```

正数表示使用进度落后，优先消耗；负数表示超前，应回避。

`QuotaSnapshot.UsageWindow(now)` 是**当前计费周期起点的唯一权威定义**：ultimate 窗口的
`ResetsAt − Duration`（7d/30d 周期由 provider 解析器写入的 `Duration` 区分，与
Surplus/fLeft 读同一 ultimate 窗口）。不可解析（非 plan、带错误、无可用 reset/周期或起点
不在过去）返回零值。admin Dashboard 投影时把它写到脱离式副本的 `UsageFrom` 字段
（运行态快照不携带、调度与持久化不读），Web Accounts 页 Token usage 的默认窗口消费它；
不得在别处（前端/CLI）重推导周期语义。

排序顺序：

```text
tierRank → priority asc → score desc（score = surplus − qualityPenalty）
```

- tier 顺序是 `plan < unknown < payg`，不可直接使用 `BillingClass` iota。
  tier 档位判定：**实测优先，显式声明补位，都不行才 unknown**——新鲜实测
  快照的 BillingClass 即档位；未实测（无快照/出错/过期）时回退到 config
  **显式**声明的 `billing:`（`Target.Billing`，经 `effectiveBilling`），未声明
  才落 unknown 中间档。声明永不覆盖实测（旧的 `BillingOverride` 错在覆盖，
  不在参与）。展示层保持实测诚实：`Facts.Billing`/schedule 的 `tier` 仍实测
  only，未实测靠 `billing_declared` + `(unmeasured)` 限定词标注。
- priority 高于 surplus。
- 相同 priority 允许多个目标组成 surplus 竞争池。
- peak multiplier 只作用于 Short 窗口折算。
- pool spread 只在排序第一名本身属于池时启用，且轮询范围仅限同一 parent、
  同一 tier、同一 priority 的 winning rank；路由中较后的池不得越过更优的非池
  候选，池内较低 tier/priority 的账号也不得被轮询到 winning rank 前。quota 策略下，
  winning rank 只保留与最佳 `score` 相差小于 `quota_switch_margin` 的账号；差额达到
  margin 时只派最佳账号，不再 round-robin。`load_balance` 不受此限制。

`Manager.DecideOrder` 在同一锁内从权威 quota snapshot 投影 billing/surplus，
并读取 pin、health、model lock、sticky 和 spread；根包只传 provider/model/
parent、priority、peak multiplier 等 config-derived 输入，不得先读 quota 再调用
Manager 排序。这样一次请求决策不会在 quota projection 与 availability/sticky
选择之间跨过 reload 或并发 mutation。

**tier 档位 = 实测 ?? 显式声明 ?? unknown**（plan < unknown < pay-as-you-go）。
class（plan/payg）决定档位，可测量性只决定“知不知道余量”，不再制造档位边界
 ——同为 plan 的两个 provider（一个实测、一个 console-only 但声明了 plan）在
同档内按 priority/surplus 竞争，而不是必须先把实测的那个耗尽。reload 不再制造
“未实测窗口”：quota cache 跨 generation 存活（同步语义见 quotaTracker 节），
实测档位在 reload 后立即生效，直到下一次同步成功切换。历史：config 的
`billing:` 曾以 `BillingOverride` 形式**覆盖**实测 tier（把实测 plan 的 provider
贬为严格末位），并让 quota tracker 跳过「pay-as-you-go 且无 usage_url」的
provider（连带把 console-only snapshot 从 Web UI 藏掉），2026-09-24 移除；
后来补上「声明仅补位、永不覆盖」的回退语义（`Target.Billing` +
`effectiveBilling`）。轮询/展示规则：配了 `usage_url`、或实现自行派生端点（step-plan 由
`openai_base_url` 派生 `/usage`）→ 查询；零 HTTP 的实现 → 由 `Quota()` 的 Notes 呈现（CLI `usage` 与 Web UI
都渲染）。展示层只渲染 snapshot 的内容（窗口 + Notes），查询/控制台 URL 由 provider 实现写进 Notes——「实现即权威」，config 无需知道；`static` provider 的 `Quota()` 带一条自描述 Note（"no usage/quota surface"），所以空 snapshot 不会渲染成空白段落。`doctor` 离线 dry-run 没有测量，路由行不带 tier 列（config `billing` 标签不得冒充测量，真实 tier 看 `doctor --live`），`routes`/`doctor` 里的 billing 列是 `billing=` 元数据展示；Web UI 因此恒显示 Refresh usage 按钮（`docs/web-api.md`）。

只有 `Commit=true` 且 generation 匹配时，才允许清理陈旧 sticky 或推进 pool
spread。请求路径不深拷贝 quota 的 Notes/Windows/Details，也不为 projection
分配中间 map。

`DashboardSnapshot.PreviewOrder` 复用与 `Manager.DecideOrder` 相同的排序 core，
但只读取 snapshot 内已经脱离的 quota/health/model-lock/pin/sticky/spread，
且强制 `Commit=false`。`/debug/schedule` 与 `/api/status.schedule` 必须用捕获
config generation 时取得的这一个 DashboardSnapshot 计算，不得再次进入 Manager；
因此同一响应中的 health/quota/pin/sticky/order 属于同一时刻、同一 generation。
`ScheduleInput.IgnorePins`（仅预览路径使用）跳过 pin 收窄：route 有生效 pin 时，
`schedule.models[route].ordered` 展示**未 pin 的默认调度链**（unpin 后恢复的
顺序），`first` 仍是 pin 生效时的实际首选，`pin`/`pin_expires` 标注覆盖关系——
操作员能同时看到 pin 的覆盖效果与被覆盖的默认链。

`POST /debug/route`（`internal/app/proxy_read_endpoints.go`，body = 客户端原样请求体，
`?proto=` 覆盖协议，默认 anthropic）是**单请求版**的决策预览：复刻 forward 的早期
步骤（model 提取、route 查找、pin/force 收窄、同一纯 guard 判定），粘滞键与真实请求同一个
`forward.AffinityKey`（按收到的原始 body 派生，`session_key` 字段回显），
排序同样走 `PreviewOrder`（`Commit=false`，不推进 spread、不落 sticky）；force 收窄与
真实请求同规则（`forward.ScheduleStickyOff` / `forward.ScheduleSourceOf`：不读会话绑定，
`schedule_source` 为 `force`），并输出
per-target 的 request-fit 判定（`routing.FitVerdict`，与 `Planner.Apply` 同语义，
带 reason：能力缺失或 `estimated/context` 比例）。guard 判定的结果进 `guard` 对象
（`secrets_action`、`paths_action`、`blocked`、命中的 `secrets`/`strong_paths`/`weak_paths`、
`body_redacted`）；`guard.secrets=redact` 时以重写后的 body 查 key，secret 或强路径
命中 block 时在排序前返回空 `ordered` 与 `error: guard would block <kind>: <names>`。
预览不发起上游调用，也不写 guard counter/event/audit/session fragment 状态。

## Quality 打分（error rate + TTFT）

quality 状态是 **copy-on-write**：record 路径（持 `m.mu`）发布新的不可变
`map[string]providerQuality`（值类型），读侧（`DecideOrder`）先不持锁加载指针并把
衰减投影（map 分配 + 每 provider 的 EWMA 计算）移出调度临界区；取得 `m.mu` 后必须
复核该指针仍是当前值。常见路径锁内不做 quality 分配；若 record 或
`ReplaceGeneration` 恰好在预投影与加锁之间发布了新指针，则在锁内从新指针重做一次
投影，禁止把旧 generation 的 quality 与新的 quota/health/sticky 等状态拼接。
Dashboard 复用同一预投影与指针复核流程。

排序键实际是 `score = surplus − qualityPenalty`：

- 每个 provider 维护两个 EWMA（半衰期 2m，代码常量）：错误率（RecordFailure=1 /
  RecordSuccess=0）与归一化 TTFT（Committed 成功 2xx **且应答流式到达**时采样，10s
  参考值封顶）。TTFT 只在首 token 可观测时有意义：缓冲到达的应答——非流式上游的完整
  JSON、JSON 展开成 SSE 给流式调用方、流折叠成 JSON 给非流式调用方——首字节即整答，
  TTFT 等于生成时长而不是「多快开始应答」，不采样、不推进锚点（执行器按 `upstreamStream
  && clientStream` 判定，经 `targetexec.AttemptDTO.Streamed` 交给 Committed；决策 59）。**取舍**：TTFT 不可观测时按「无证据」处理，
  而不是按上游响应头时间或整通时长估算——只发非流式调用的账号因此没有 TTFT 罚分，
  这与从未被采样过的账号一致；上游把 SSE 整体缓冲到结束才吐（调用方确实到最后一刻
  才收到首字节）仍算流式到达、照常采样。看板的 LAT/TTFT 均值同一口径，见 `docs/web-api.md`
  「延迟与失败口径」。锁定测试 `internal/targetexec/executor_test.go` 的
  `TestExecutorCommittedStreamedFlag`（五种到达形态的真值表）、`internal/app/target_test.go`
  的 `TestCommittedBufferedTTFTIsNotQualityEvidence`、`internal/app/forward_quality_ttft_test.go`
  的 `TestForward_QualityTTFTOnlyFromStreamedAnswers`（转发管线端到端）。
  两个信号各自持有独立的采样锚点时间——错误样本只推进错误率锚点，TTFT 样本只推进
  TTFT 锚点：共享锚点会让持续失败期把旧 TTFT 罚分"保鲜"，且恢复后的首个 TTFT 样本
  以 dt≈0 混入而几乎不动陈旧罚分。模型级失败（RecordModelFailure）、429 冷却与网关拒绝
  （RecordGatewayRefusal——边缘/WAF 403，只走自己的连续计数，见 `routing-and-failure.md`
  「普通转发的 403 归因」）不进错误率——它们各有独立机制，重复计入会双重惩罚。
- 决策时信号先各自衰减到 `now` 再计罚分：停止失败一段时间的 provider 不会背陈旧
  罚分；罚分 <1e-6 吸附为 0，渐近衰减的残余不得翻转原本精确打平的顺序。
- 权重来自 `scheduling.quality_error_weight`（默认 100=1.0）/
  `quality_ttft_weight`（默认 20=0.2），指针语义：显式 0 关闭该信号，未设置用
  默认。两个权重都为 0 时排序与引入质量打分前逐字节一致。
- 罚分同时进入 sticky 切换的 margin 比较——粘性账号质量恶化经同一个
  `quota_switch_margin` 闸门逃逸，无独立逃逸路径。
- quality 状态不持久化（重启后快速重建）；`unfreeze`/ResetHealth 一并清除——
  操作员说"立即重试"时不得残留降权。Dashboard 携带 Quality，PreviewOrder parity
  覆盖。

## Sticky

route sticky 记录 current provider 和 since。在 `sticky_dwell` 内优先当前 provider；驻留期结束后，只有 tier、priority 或 surplus margin 足够更优才切换。

availability 过滤（发生在 sticky 判定之前）除了熔断/限频/模型锁，还排除**配额已知不可用**的 plan target 和**并发占满**（已学到上限且在途已满）的账号。判定只有一处：`runtime.QuotaExhaustedUntil`（`quotaExhausted` 是它的非零判定），新鲜（距上次成功同步不超过 maxAge = `3 × quota_poll_interval`）、无错误的 plan 快照满足以下**任一**即排除（决策 77）：

- **ultimate 窗口余量 = 0**——读 ultimate **窗口**，不读快照顶层 `RemainingPct`；没有零 ultimate 窗口时，预算这一半不证明任何事。
- **上游显式拒绝 `Allowed=false`**——不需要存在 ultimate 窗口，Credit 余量仍大于 0 也照常排除；判词原样保留（`Allowed`、窗口数字与 Notes 的原因），不合成一个零余量。显式 `Allowed=true` 不覆盖已耗尽的窗口；`Allowed=nil` 保持只看窗口的原规则。

粘住已知不可用的账号只会白挨一轮确定性 429。快照过期或出错时 fail-open（携带拒绝的快照失鲜后同样 fail-open），退回反应式 429 冷却兜底；PayG/unknown 无窗口可耗尽、也没有判词可循，永不被此规则排除。PreviewOrder 走同一判定（含并发饱和），Web 预览与真实调度一致；`/api/status.schedule` 的 `blocked`/`skipped` 归因里两种原因同为 `quota-exhausted`，`until` 即下一段的恢复上界。pin/force-provider 的硬选择语义不变：pin 收窄先于 availability 过滤，被 pin 的账号即使显式被拒也照旧留在链上、不 failover，与被 pin 的已知耗尽账号同一处理。

**取舍**（决策 77）：拒绝不伪写成 ultimate 余量 0——那会破坏真实展示，并把「没有余额」和「上游不允许调用」混为一谈；也不设 Step Plan 专用调度门禁——那会复制 availability、cooldown、PreviewOrder 与持久化逻辑，违反单一 owner。普通调度、failover、sticky 前过滤、load_balance、Dashboard PreviewOrder、`CooldownState` 与 `HasRecoveredUntried` 都继续消费上述同一处定义，没有任何 provider 分支。provider 侧的契约（端点、解析、`allowed` 三态映射）归 `docs/backend-contracts.md`「StepFun Step Plan 契约」。

**耗尽信号必须传导到失败分类**（`Manager.CooldownState`/`HasRecoveredUntried` 消费同一 `QuotaExhaustedUntil` 判定）：skip 意味着不可用的 target 永远收不到那记教会 health 的上游 429，若分类只看 health，全不可用的 route 会读成"全部可用"→ 终局 502 无 `Retry-After`，且 `hasRecoveredUntried` 空转重排。正确语义：配额不可用在分类中是 **rate-limit 类 down 原因**，恢复时间取 reset 与快照失鲜边界（`AsOf+maxAge`）的**较早者**（失鲜后 fail-open 回落反应式 429 冷却，客户端按短周期回来重探而不是对着陈旧数据等一个可能很远的 reset）；与 health 限频/熔断并存时取较晚者（两因皆清才可用）。全不可用 route 因此终局 **429 + `Retry-After`**，与 skip 之前客户端拿到的退避信号一致。两条路径的 reset 来源：

- **预算 = 0**（原规则，判词不参与）：**第一个**余量精确为 0 的 ultimate 窗口就是耗尽，只有它的 `ResetsAt` 界定恢复——兄弟 ultimate 窗口更早的 reset、或排在后面的零窗口都不缩短这个上界。
- **显式拒绝**（仅当没有任何 ultimate 窗口为 0 时才问判词）：拒绝不归属某个窗口，任何**未来且在失鲜边界之内**的 ultimate `ResetsAt` 都可以结束它（短窗口的 reset 不算）；没有 ultimate 窗口或没有有效 reset 时只等失鲜边界 `AsOf+maxAge`。
- **零 ultimate 与拒绝并存**：走上面的 first-zero 旧边界——`Allowed=false` 不改写它。
- 失鲜边界按「距上次成功同步」计（见上文 quotaTracker 节），恢复上界永不在过去。

session sticky 的会话键按 `forward.AffinityKey` 取（`x-claude-code-session-id` → body 的 `client_metadata.session_id` / `prompt_cache_key` → 其他允许列表会话头 → `metadata.user_id`；取法与边界的权威定义在 `routing-and-failure.md`「会话键的取法」）；没有会话键才退回 route key。session-keyed sticky 不落盘，route-keyed sticky 可落盘。session sticky 的 dwell 计的是**空闲时间**：绑定在 `schedule()` 提交引擎决策时写入、在该请求的响应结束时由 `Manager.RefreshSticky` 重新盖章（`Schedule` 端口的第三个返回值报告调度器写了哪个绑定，forward 在每轮 serveOnce 返回后逐个刷新；中途被清扫掉的条目写回，同会话更晚的重新绑定不动，按 generation 门控），因此连续活跃的会话会一直停留在当前 provider，直到闲置超过 dwell（quota 路由 `sticky_dwell`、load_balance 路由 `load_balance_dwell`，由 `ScheduleInput.DwellForRoute` 按每条绑定自己的路由解析）或其失败熔断——"会话中不得仅因 quota surplus 边际变化迁移账号"（见 provider-pools.md）。route-keyed sticky 只在（重新）选中它的那一笔上写入：`schedule()` 落槽、同一笔的响应结束时盖一次章，之后保持粘滞的请求既不写也不刷新——连续流量下 dwell 到期照常重估。`x-mp-sticky: off` 与 forward 层的 force-provider 收窄（一次性意图，非引擎决策）都不写槽也不刷新——后者若写入会把被 force 的提供方钉进共享槽，拖累全部共用该槽的客户端。sticky 与熔断/限频/模型锁/配额不可用（ultimate=0 或显式拒绝）/并发饱和/operator 开关的完整交互矩阵（失败绑定不复活、recover-and-return、failover 复核配额）是路由正确性契约，权威定义在 `docs/architecture/routing-and-failure.md` 的「粘滞×可用性×配额 交互矩阵」一节。

## Pin

`pin <route> <provider> [--ttl]` 是排障用硬约束：

- 在 availability 过滤之前收窄目标；
- pinned provider 熔断或失败也不得 failover——即使 pinned provider 已熔断仍按失败返回，不自动逃到其他 provider（决策 8）；
- **唯一例外**：pin 命中被 operator 禁用的目标时按无匹配处理、回落正常调度
  （禁用是更强的 operator 意图——刚在 UI 上亲手关掉的东西，pin 不应绕过 resurrect；相比之下熔断/失败是
  上游状态而非 operator 意图，pin 排障时就是要穿透它。`x-mp-force-provider` 指向被禁目标则 400 硬失败并
  明确报 `is disabled`，不回落；见下文 Disabled models 节）；
- pin 池化父名等于 pin 全部虚拟账号；
- `x-mp-force-provider` 是单请求覆盖；
- pin 仅在内存中，reload 不清，重启清除。

## Latch（route_policy escalation 的会话级状态）

`route_policy.<route>.escalation` 的会话状态由 `internal/runtime.Manager` 以 `latch map[latchKey]Latch`
持有，键为 `(x-claude-code-session-id, route)`（`latchKey{SessionKey, Route}`，与 `repeat_turn`
滑窗的 `repeatTurnKey` 同粒度）：route A 的坏运行累计不会被 route B 的好运行重置，route A
升级的 latch target 也不会前置 route B 的请求：

- 值类型 `Latch{Target string, Since time.Time, BadRuns int}`：`Target` 是 `provider/model` 字符串；
  `Since` 是最近一次升级/刷新时间；`BadRuns` 是连续坏运行计数。
- **内存 only、不持久化**；`ReplaceGeneration` 随其他 generation-scoped 状态一并清空。
- 写入路径是 `Manager.RecordLatchOutcome(LatchOutcome, generation)`：过期判定、BadRuns
  增减与升级在**单次 `Manager.mu` 临界区**内完成（无回调、无 I/O），同 (session, route)
  并发请求的 outcome 不会互相覆盖（旧的 `LatchValue`→`SetLatch` 两段式读-改-写存在丢失更新
  窗口）。forward 只传信号（坏信号数/好运行标记 + dwell/consecutive/target 语义参数）。
  **`RecordLatchOutcome` 是唯一写路径**；无生产调用者的 `SetLatch`/`ClearLatch` 已删除。
- `LatchValue` 是读取侧（forward 判策略用），不需要 generation 参数：跨代陈旧读在结构上
  不可能——`ReplaceGeneration` 在同一 `m.mu` 临界区内整表重建 latch map，持锁读者永远
  看不到上一代写入的值。
- 过期（`now - Since > dwell`）的 latch 在读取侧不生效；`RecordLatchOutcome` 会把过期
  latch **从 map 删除**（不只是按不存在处理），并顺带清扫**同 route** 其他 session 的
  过期键——route 的 dwell 来自 config、同一 generation 内固定，所以 outcome 携带的 Dwell
  正是这些键本来会被判定的窗口（不同 route 可能 dwell 不同，故不跨 route 清扫）。map
  规模由此界于「一个 dwell 窗口内活跃的 session × route」，不再在 generation 内单调涨到
  下次 reload。latch 目标被能力过滤/operator disable 剔除出
  当前 ordered 集时读取侧同样不生效（照常走 bands/selector），路由侧契约见
  `docs/architecture/request-routing.md`。
- 客户端侧转换失败 400（请求对全部候选均不可转换、上游从未被联系）**不进入** outcome 记录——
  与 guard 拦截同口径（客户端请求形状问题，不是 upstream 坏运行）。
- `repeat_turn` 信号使用同一份 generation-scoped、内存-only 的滑窗状态：
  `Manager.CheckRepeatTurn(sessionKey, route, turnKey, now, window, generation)` 按
  `(sessionKey, route)` 索引，窗口时长复用 `escalation.dwell`，上限
  `maxRepeatTurnWindowEntries` 条/窗口，过期条目在查询时驱逐；条目全部过期的**同 route**
  窗口整键删除（窗口同为 config 派生、generation 内固定，空窗不可能再产生 duplicate
  判定），理由与 latch 清扫相同。

## Disabled models（operator 模型禁用）

`POST /api/models/disable {provider, model, disabled}`（UI Status→Models 每行
Disable/Enable）是 (provider, model) 粒度的 operator 覆盖，状态归
`runtime.Manager` 的 `disabledModels`（`ModelKey` 键）：

- **调度剔除先于 pin 收窄**：`decideOrder` 把被禁目标从 candidate 集整体
  剔除（不是 availability 过滤——被禁目标即使 pinned 也不回退执行；pin
  命中被禁目标时按无匹配处理，回落正常调度——禁用是更强的 operator 意图）；
- `PreviewOrder` 走同一剔除（Dashboard 快照携带脱离式副本），
  `/debug/schedule`、`/api/status.schedule` 与真实调度一致；
- decisions 腿的 identity 选择在 `routing.Resolver.Pick` 入口拒答
  （config 级 (provider, model) 精确键，池化父名天然覆盖全部虚拟账号，
  无需枚举）；guard 判定腿经共享 `p.schedule`→`DecideOrder`，同样被剔除；
- **对外隐藏**：`GET /v1/models` 跳过全部目标被禁用的暴露名（部分禁用的
  多 provider 模型照常列出并 failover）；forward 路由查找在 pin 之前
  同样过滤，全禁用模型终局 404 `model … is disabled`（与未知模型的 502
  not-found 分开）；`/debug/route` 预览同步反映；`/api/status.schedule` 与
  `/debug/schedule` 的 route 列表**整条跳过全禁用 route**（空链块不输出），
  部分禁用 route 的 `blocked`/`skipped` 归因也**不列被禁 target**
  （`blockedReasons` 头部剔除——禁用是显式可逆的 operator 状态，
  Status→Models 已可见并可切回，调度面不划线复述；非全禁 route 至少保有一个
  未禁 target，Blocked 不会被剔空）；
  takeover 同一剔除（`takeover.PruneDisabledRoutes`）：模型列表/Web 对话框 chip/
  写入客户端配置的模型面跳过全禁用暴露名（WebUI 读 daemon 内存实时集合，
  CLI 读持久化文件——见 `docs/client-takeover.md`「operator 禁用面」）；
- 池化 provider 禁用父名 = 全部虚拟账号（Target.Parent 匹配）；
- **生命周期（与 pin 的 memory-only 契约不同：持久化）**：reload 不清
  （`ReplaceGeneration` 保留内存集合），重启/`models refresh` 后由
  `~/.model-proxy/disabled_models.json` 回种（文件格式与原子写在
  `internal/runtime/wirecap/disabled_file.go`——与 model_caps.json 同目录层级，
  供 takeover 等离线消费者读取；组合根在构造时
  `RestoreDisabledModels`，每次开关后原子重写文件——见
  `internal/app/model_disable_store.go`）；条目是自验证的
  (provider, model) 对，当前 config 不存在时在盘上蛰伏、pair 回归
  （refresh 重新加回）即重新生效，**不做** sticky/health 那种 config
  fingerprint 门控（整仓指纹会在任何 provider 编辑时清空 operator 的
  禁用集）。不进 quota_state.json，也不计入
  CooldownState/HasRecoveredUntried 的 down
  分类（forward 的 effective targets 在路由查找处已过滤，被禁目标
  不进入冷却判定）；持久化失败时内存开关照常生效、错误上报给 UI
  （重启会丢这一次）；
- 校验 fail-closed：provider 必须在当前 config、model 必须属该 provider
  的服务集（models: ∪ 路由 target），否则 400（`internal/admin`
  `SetModelDisabled`）；已从 config 移除的残留键不会匹配任何目标，无害。

## Freeze

`freeze <provider>` / `POST /api/health/freeze` 是 unfreeze 的反向人工开关：在 `providerHealth` 上设置显式 `frozen` 标志，`available()` 恒 false——调度（`decideOrder` 的 availability 过滤）、`TargetHealthy`、`CooldownState`/`HasRecoveredUntried` 全部把它当 down，直到 unfreeze。

- 匹配语义与 unfreeze 同形（池化父名=全部虚拟账号）但**必须显式指定 provider：空名不匹配任何目标（无 freeze-all）**——与 unfreeze 的 no-arg = all 刻意不对称（全冻结=自我断供，只有逃生口保留批量形式——决策 5）；API 空/缺 `provider` 返回 400 `provider is required`，CLI 不带参数是 usage 错误。匹配在**已知 provider key 全集**（组合根在 `p.mu` 下同锁读出的 `p.providers`：config 名 + 池化虚拟 `name#id`）上迭代并惰性建 health 条目，因此从未失败过的 provider 也能冻结；unknown 名匹配为空。
- 无到期时间；`RecordSuccess`/`RecordFailure`/`RecordRateLimit` 均不清除——只有 ResetHealth（unfreeze，删整条 health 条目）能解冻。
- 不动 quality EWMA、模型锁、quota、sticky、pin、paramBlock、并发上限与在途计数（对比：unfreeze 会清 quality EWMA 与并发上限）。
- 持久化：`PersistedHealth.frozen`（omitempty）随 `quota_state.json` health 段落盘，**frozen-only 条目**（无未来冷却、无模型态）不触发零时间丢弃规则；RestoreHealth 在无未来冷却时也恢复 frozen 条目。同一 config 指纹门控，指纹不匹配不恢复——防止不同配置或测试二进制把同名 provider 的旧状态恢复到当前实例（决策 6）。
- `CooldownState` 分类：frozen 是 down 但**不是 rate-limit 类**——走 `default` 分支，`allRateLimited=false`、`until=now`，全冻结路由终局 502（不进入 wait-retry：`DecideFailure` 只在 earliest 严格未来时等待，`now` 不产生等待也不空转——唯一例外是全部候选仅因并发占满而不可用，此时等的是空位而不是时间点，见 `docs/architecture/routing-and-failure.md`「全部候选饱和」）。

## Unfreeze

`unfreeze [provider]` / `POST /api/health/reset` 是人工逃生口（no-arg = 全部，决策 5）：清除熔断、限频和模型锁（含 operator 手动冻结标志——删条目即解冻），以及该账号学到的并发上限（明说与推断都清——上限学错时的逃生口；在途计数不动，在跑的请求仍占位直到结束），不清 sticky、pin、paramBlock，也不清转发路径的凭据拒绝记录（unfreeze 是"现在重试"，凭据并没有恢复——只有该账号的下一次成功能清除它）。

空 body 清全部；池化父名清所有虚拟账号。畸形 JSON 必须返回 400，持久化成功后才能返回 200。

## 回归测试

- tier/priority/surplus 排序、pool spread 不跨 winning rank 且遵守 quota switch margin，以及 sticky margin。
- Manager 的 generation 替换、stale mutation 丢弃、quota 深拷贝、schedule
  commit gate、单锁 quota+health+pin+sticky+spread 决策、PreviewOrder parity、
  atomic persist/dashboard snapshot 与 detached map/slice。
- stale/error quota 的 unknown 降级。
- 调用资格判词（决策 77）：显式拒绝在 sticky 之前与 PreviewOrder 里被排除、无 ultimate
  窗口的拒绝驱动限频类冷却状态、`Allowed=true` 不覆盖零 ultimate 窗口、冷却恢复证明
  要求未被拒、`QuotaExhaustedUntil` 真值表（`nil` 只看窗口、拒绝的恢复上界取 reset 与
  失鲜边界的较早者、失鲜/出错/非 plan 快照携带的拒绝 fail-open）、first-zero 边界不被
  判词改写、pin 压过显式拒绝、load_balance 把停在被拒账号上的会话重绑、被拒快照是
  成功同步但清不动 429 冷却、`allowed` 的持久化 round-trip 与旧文件缺键读回 `nil`
  （`TestExplicitQuotaDenialSkipsStickyAndPreview`、
  `TestExplicitQuotaDenialWithoutWindowDrivesRateLimitState`、
  `TestAllowedTrueDoesNotOverrideZeroUltimate`、
  `TestQuotaRecoveryRequiresExplicitAllowedWhenReported`、
  `TestQuotaExhaustedUntilExplicitVerdictMatrix`、
  `TestQuotaExhaustedUntilFirstZeroUltimateBoundsRecovery`、
  `TestOperatorPinOutranksExplicitDenial`、
  `TestLoadBalanceDropsExplicitlyDeniedStickyAccount`、
  `TestAllowedVerdictDoesNotProveRecoveryWithExhaustedWindow`、
  `TestQuotaTrackerPollAllKeepsCooldownForExplicitlyDeniedAccount`、
  `TestPersistLoadRoundTripsAllowedAndLegacyNil`、
  `TestPollPersistLoadAllowedOnDiskShape`）。
- quota 提交三态信号：CommitQuota 的 applied/kept/rejected；失败同步不 Persist、
  PollOne 报 false、RefreshOne 不记 debounce。
- latch/repeat-turn 的同 route 过期清扫（map 界于 dwell 窗口内活跃 session）、
  过期 latch 删除后读取/升级语义不变。
- quotaTracker 的并发 poll/manual refresh/429 refresh 去重、停止接纳和文件单写
  正确性；不得通过 tracker 内部 quota map 断言。
- 失败同步可见性：syncErrs 记录/成功清除/reload `PruneSyncErrors` 与
  `ClearForGeneration` 剪枝/旧代在途轮询不回填/nil-tracker 安全
  （`TestSyncErrorsRecordedClearedPruned`、`TestPruneSyncErrors`、
  `TestSyncErrorsStaleGenerationPollDoesNotRepopulate`、
  `TestRemoveAccountClearsCredentialAlertBanner`）、`CredentialErrClass` 分类
  （`TestCredentialErrClass`）、Schedule `credential` 徽标只解释不重排
  （`TestScheduleStatus_CredentialBadge`）。
- 转发路径的凭据拒绝：记录与首观测时间、证据有界、重复上报不移动 Since、成功清除、
  reload 按存活键剪枝、unfreeze 不清、stale generation 与空类别拒绝
  （`TestRecordCredentialDenial*`、`TestRecordSuccessClearsOnlyItsOwnCredentialDenial`、
  `TestReplaceGenerationPrunesCredentialDenialsToLiveKeys`、
  `TestResetHealthKeepsCredentialDenial`）。
- 账号并发账本（`TestTakeInflightSlotGatesOnLearnedCap`、
  `TestNoteConcurrencyLimitStatedLimitIsAuthoritative`、
  `TestConcurrencyCapProbesUpAfterFullOccupancySuccesses`、
  `TestSaturatedAccountLeavesSchedulingButStaysUsableByMCP`、
  `TestCooldownStateTreatsSaturationAsRateLimitClass`、`TestCooldownStateIgnoresModelLocks`、
  `TestResetHealthClearsLearnedConcurrencyCapKeepsInflight`、
  `TestReplaceGenerationPrunesConcurrencyStateToLiveKeys`、
  `TestDashboardProjectsConcurrency`、`TestWaitInflightSlotWakesWhenASlotFrees`、
  `TestWaitInflightSlotIgnoresUnrelatedRelease`、`TestWaitInflightSlotWakesWhenUnfreezeClearsTheCap`、
  `TestWaitInflightSlotEndsWhenReloadDropsTheAccount`）：占位与
  释放配对、明说上限权威、推断只降不升与满载上调、饱和离开调度但 MCP 不受影响、冷却判定按
  限频类且无 horizon（模型锁照旧不参与判定）、unfreeze 清上限留在途、reload 剪枝、投影、释放出空位即唤醒——
  无关账号的释放只让等待者复核后继续等（停驻不中断，也不计一轮），清除上限与 reload 移除账号同样唤醒。
- 多 tracker 同 path、进程退出、测试 TempDir cleanup。
- lifecycle 关闭时拒绝新任务、等待已接纳任务、drain request logger，重复 Close
  不阻塞。
- transport shutdown 先停止 listener/reload/Web owner，取消并等待异步登录与 GC，
  正常等待在途 handler；超时强制取消连接后仍等待 handler 退栈，再关闭并 final
  flush logger/Responses state。
- fingerprint mismatch、旧请求/慢 quota poll/resolver spread 跨 generation、
  reload clear、pin 跨 reload 保留、mutation 后立即重启。
- pin、force、unfreeze/freeze 与 failover 的交互。
- disabled models：decideOrder/PreviewOrder 剔除（含父名键与 pin 回落）、Resolver.Pick 拒答、
  /v1/models 隐藏与 forward 404、部分禁用 failover、ReplaceGeneration 保留、fail-closed 校验、
  schedule 投影 blocked/skipped 不列被禁 target（`TestScheduleStatus_BlockedReasonsDisabledVsDown`、
  `TestScheduleStatus_SkippedReasonsOnPartialChain`、
  `TestModelDisable_ScheduleStatusOmitsFullyDisabledRoutes`）。
