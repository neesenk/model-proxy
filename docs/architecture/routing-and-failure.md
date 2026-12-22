# 路由、失败分类与恢复

## 适用范围

修改 `internal/forward/forward.go`、`internal/forward/plan.go`、
`internal/forward/executor.go`、`internal/forward/classify.go`、
`internal/forward/rate_limit.go`、`internal/forward/failure.go`、
`internal/provider/error_translator.go` 与各厂商的 `*_errors.go`、
`internal/routing/retry.go`、`internal/app/proxy_read_endpoints.go`、
`internal/app/target_pipeline.go`、`internal/app/wirecap.go`、
`internal/app/modelcaps.go`、`internal/probe/`、`internal/app/health_test.go`、
`internal/app/model_lock_test.go` 或 cooldown/retry 行为时必读。

## 实现入口

- `Proxy.forward`（app 薄 shim）→ `internal/forward.Serve` / `serveOnce` / `forward.Executor.Execute`
- `internal/app/proxy_read_endpoints.go`：应用执行层到 runtime health/cooldown/param/rate-limit
  状态端口的适配
- `internal/forward/snapshot.go` / `internal/app/dispatch_context.go`：`Snapshot`
  （app 别名 `RuntimeSnapshot`，单次捕获红线在 `Proxy.SnapshotRuntime`）；
  `internal/forward/forward.go` 的 `serveRequest` 与 `internal/forward/attempt.go` 的
  `forward.Attempt` 唯一 assembly adapter
- `internal/forward.Plan`：已解析目标的不可变 model/body/base URL/path wire
  preparation；`internal/forward/plan.go` 的 `PlanTarget` 只做 snapshot-owned facts 的投影
- `internal/forward/executor.go`：完整单目标 I/O、401/参数/图片 retry、
  failure classification、response conversion/capture/cache pipeline
- `internal/app/target_pipeline.go`：captured generation/scheduling 的 `forward.State`
  与 metrics/tokens/request-log/events 的 `forward.Effects` 应用适配
- `internal/routing.DecideFailure`：跨 pass 失败类别、短 cooldown wait、
  recovered-untried 与 429/502 终局的纯策略
- `internal/runtime.Manager`：health、model lock、paramBlock、sticky、pin、
  spread、quota 与 schedule
- `provider.ClassifyFailure` / `provider.DecideRateLimit`（上游失败应答的唯一分类入口与限频
  策略，见「错误翻译协议」）、`provider.IsModelDenied`、`provider.IsContentRefusal`
- `cooldownState`、`hasRecoveredUntried`

## 基本路由语义

一次客户端请求在 `forward` 开始时只捕获一次 `RuntimeSnapshot`。该快照包含
同一 config generation 的 config、provider implementations、pool identity、
expanded routes 与 models.dev catalog；reload 只交换新对象，
不得原地修改快照持有的 map。`serveRequest` 是一次完整 schedule/failover pass
的输入，`internal/forward.Attempt` 是单次 resolved target 的强类型执行契约。
普通 route 通过该契约进入 `forward.Executor.Execute`，
新增横切能力不得继续扩张 positional 参数列表或以 `any` 夹带 root owner。

`forward.Attempt` 固定为五组：`forward.Runtime`
（captured scheduling/generation/cache）、`forward.Plan`、
`forward.Exchange`（request/writer/body）、`forward.Scope`（调用模型、
agent、log/Responses 上下文）和 `forward.Policy`（force、last
target、context retry）。调用链只能经
`newTargetAttempt → forward.NewAttempt` 构造；factory 仅投影/装配，不做
model rewrite、state expansion 或协议转换。不得复制
endpoint、model rewrite 或 conversion-option 逻辑。执行器必须从 typed
Runtime 与 Plan 读取事实，禁止在 scope/log 中复制第二份 generation、嵌入完整
`RuntimeSnapshot`、使用 `any` 或重新查 Proxy。

`forward.Executor` 只允许依赖 generation-frozen `forward.State` 暴露的
健康、参数学习和 wire 能力，以及 typed `Effects/Responses` 端口；不得 import
或持有完整 `*Proxy`，也不得访问调度、reload、Web 或 lifecycle。
`internal/app/target_pipeline.go` 从 `Attempt.Runtime()` 绑定 generation/scheduling，再把
根 metrics/token/request-log/events 映射为语义 effect，不得包含 `client.Do`、
转换、retry 或 failover pipeline；`internal/forward/plan.go` 只组装这些端口。
`internal/forward/forward.go` 只负责编排和调用。
executor commit 后只返回含实际上游请求体的最小 `forward.Commit`；
dispatch 由 `serveOnce` 在 executor 外完成。

默认“客户端协议 = 上游协议”，同协议请求和响应字节级透传。目标声明 `protocol:` 时才进行协议转换。

后端协议解析优先级（`forward.PlanTarget`）：显式 `protocol:` > `ProtocolHint`（codex→responses）> **模型级协议矩阵**（`runtimewire.ResolveModel`）> 客户端协议透传。旧的 provider 级 wire 探测 verdict（`runtimewire.Resolve`、`wire_caps`）已随 96d705c1 删除；空 `target.Model`（透传 target）与矩阵无条目/未结论的模型直接落到 `ResolveModel` 的兜底规则。

`Proxy.SnapshotRuntime` 随配置捕获模型级只读能力视图。请求的转发、重试和路由选择器调用共用这份视图。探测、404 纠正或 reload 更新后的结论从下一次捕获起可见；回写校验请求配置的 fingerprint。

**anthropic 支持是 config 声明、永不探测**：provider 配置 `anthropic_base_url` 即支持（声明 = 事实），未配置即定义上不支持——探测绝不在 openai base 上伪造 anthropic 请求体。**取舍**（决策 11、12、30）：矩阵无条目或相关腿未结论时，其余客户端协议维持透传（探测只能"改善"默认行为，boot 窗口期不改变它）；但 anthropic 客户端打**无 anthropic_base_url** 的 provider 时一律**转 chat**——透传会把未验证的 anthropic body POST 到 `{openai_base}/v1/messages`，404 后经执行器的 404 分支把该（provider, model）锁上 `model_lockout`（provider 级 verdict 删除后的 2026-12 回归，锁定测试 `internal/runtime/wirecap/store_test.go` `TestResolveModel` 的 "miss without anthropic base converts to chat"）。

**模型级协议矩阵**：boot/reload 的探测 pass（`(*Proxy).probeAllModelCaps`，`internal/app/modelcaps.go`，与 `probeAllWireCaps` 同由 `startWireCapProbe` 派发，并发上限 4）对每个 provider 的 model 集合（config models ∪ 显式 route target ∪ derived target）经 `probe.ProbeModelProtocols` 并发探三条腿：chat → POST {openai_base}/chat/completions，responses → POST {openai_base}/responses，anthropic → POST {anthropic_base}/v1/messages；腿的 base 未配置则不探（`LegResult.Probed=false`）。**每条腿的 body 都注入一个最小 function tool 声明（`attachProbeTool`，按腿成形：chat 的 `{type:function,function:{...}}` / anthropic 的 `input_schema` / responses 的扁平 `{type:function,...}`），verdict 因此是"agent 级可用性"而非裸 ping**——真实案例：aqp 的 gpt-5.6 系列裸 ping 三协议皆通，但带工具时 chat/anthropic 被上游拒绝（"Function tools ... are not supported for gpt-5.6-luna in /v1/chat/completions"），只有 responses 可用。impl 的 `ProbeRequest` 路径与腿的 canonical 路径一致时（如 codex 的 /responses 方言），impl 的 body 优先于通用最小 body（工具声明仍会并入）；max_tokens→max_completion_tokens 改名重试按腿适用。ProtocolHint 覆盖的 provider（codex、typesafe）不探，直接按 hint 合成（codex → `{responses:yes, chat:no, anthropic:no}`；typesafe（decisions，无对应探测腿）→ 三腿全 no，decisions 解析永远先走 hint）。分类（`runtimewire.ModelLegFold.Add`，依次：① 429 带套餐权限措辞 → no——任何 429 都带着通用的限频证据，不得越过这条例外；② 读探测腿经 `provider.ClassifyFailure` 得到的翻译证据——模型拒绝 → `no/model-denied`，限频/账号拒绝 → 带 cause 的 unknown；③ `ClassifyModelStatus` 的状态规则）与 provider 级不同：未探腿→no（定义上不支持）；2xx→yes；404→no；400 带模型拒绝措辞（"model not found"/"does not exist"/"unsupported model"/"invalid model"/"model is not supported"/"model not supported"/"not supported by this endpoint"（shopee 40403 形态）/"unknown model"/"no such model"/"not supported with this model"/正则 `not supported for <model> in <path>`（某特性对该模型在该路径不支持，如上面的 gpt-5.6 工具拒绝；v4 起不再匹配裸 "not supported for" 子串——它会误伤套餐层措辞），大小写不敏感）→no，其余 400→yes（形状争议反证该路由服务此模型，刻意粗粒度）；401/403 默认 → `unknown/auth`（鉴权/网关拒绝，不自动重试），429 默认 → `unknown/transient`（有界重试），配额证据（经 `provider.ClassifyFailure` 的公共/厂商翻译）→ `unknown/quota`（不自动重试）；400/401/403 的明确模型或协议拒绝 → `no/model-denied`。普通 5xx/超时 → `unknown/transient`，不得仅凭状态码判模型不可调用；provider 可用 `ModelProbeClassifier` 提供**仅探测侧**的额外事实（不改变转发失败策略），如 compass 的 502003。429 的**例外**：429 携带**套餐权限类专属措辞**（`planPermissionPhrases`，如 BigModel 的 `[1311][当前订阅套餐暂未开放<model>权限]` 套餐权限拒录）→ no——否则永久 `? unknown` 无限重探。429 分支只扫这个专属列表，不复用 400 的通用拒绝措辞表：网关/CDN 的 429 错误页样板可能含 "does not exist" 类字样，而模型级 no 是 fingerprint 门控（无 TTL）的永久结论，一次误判即锁死该腿）；普通 5xx/3xx/网络 → `unknown/transient`（与 provider 级 3xx→yes 不同）。transient unknown 由后台重试链按 15s/30s/60s 有界重探（boot/reload pass 与异步 models refresh 共用该语义），quota/auth unknown 不自动重试，异步 models refresh 的重试链还排除「重复台账已记录淘汰」的模型（决策 81，见下）；**新矩阵的 unknown 腿不覆盖同 fingerprint 下已存储的结论**（`MergeOnUnknown`，daemon `Put`/refresh `ReplaceProviderModels`/CLI `persistModelCaps` 三处同一规则）——瞬态 429/超时是「无信息」，不得把已结论的 yes 降级成 `? unknown`；已结论的 model 在 fingerprint 匹配时也不再作为同伴 unknown 腿的殉葬品重探（避免整 provider 重爆触发限流）。pass 是 single-flight（`wireProbeMu` + 至多一个合并后续 pass，`wireProbePending`），跑在 stop-aware 且带 4s wall-clock 预算的 context 上（取消/超预算的腿不落 verdict、下轮重探），单腿超时 30s；`models refresh` 的 CLI 与 daemon 探测客户端取 `min(upstream_timeout,30s)`，避免管理操作被流式上游预算挂住。外层 transient 重试链与单 pass 一样 single-flight，reload 风暴不会叠出多条退避 goroutine。**operator disabled 的 model 不探测**（Manager 的 override 投影）：不发包、不参与 eligibility（全 disabled 的 provider 整体跳过）、已存 verdict 冻结不删（disable 是轮换选择不是能力事实；重新启用后按既定规则复用/重探）；`models refresh`（CLI 与 daemon 孪生）同样不探测 disabled model，且它们无条件留在 kept（探全失败的 safety net 只按被探测子集判定，disabled rider 不得掩盖探测中断）。**按需探测同样不探禁用目标**（2026-12-14，用户指出「disable 的模型不应该做任何探测」）：账号测试 `POST /api/accounts/<provider>/<id>/test` 只用未被禁用的模型发请求（此前取排序后的第一个模型，线上 5 个 provider 的第一个模型正是禁用的）；路由测试 `POST /api/routes/test` 与 CLI `test <model>` 把禁用 target 标为 skipped、不发请求——两处的禁用判定都与调度 `TargetDisabled` 同一对键（provider 键，或池化虚拟键的父名；账号测试另算本账号的虚拟键）。锁定测试 `internal/web/models_refresh_test.go`（`TestModelsRefreshDisabledModelIsNeverProbed`，刷新与强制刷新都不探）、`internal/web/account_probe_disabled_test.go`、`internal/web/route_test_disabled_test.go`、`internal/cli/route_test_disabled_test.go`。**保留判定按「确定性否定」收敛**（决策 46）：已配置模型任一被探测腿 Yes ⇒ keep；无被探测腿结论 No（全部被探测腿 Unknown——瞬态 429/5xx/auth）⇒ 也 keep，不写回 config 删除；只有出现被探测的确定性否定（404/模型拒绝措辞）才 drop。**重复台账已记录的淘汰即终局**（决策 81，2026-12-14）：daemon 孪生（`POST /api/models/refresh`）开始时，upstream 台账里已是 `dropped` 的模型本轮又被确定性否定淘汰 ⇒ 这次淘汰到此为止：它剩下的瞬态腿不再进重试链，台账写 `pending=false`，之后的默认刷新不再探它（`force` 才重检）。**首次淘汰不适用**——首次被淘汰还不能判定是确定性失败（「唯一可用腿上的一次抖动」此刻看起来一模一样），照旧走重试链并记 `pending=true`，由下一次默认刷新复查一次，复查再淘汰才落定；本轮没有 Yes 也没有确定性否定（全是瞬态回答）的模型不算重复淘汰，照旧 pending。**取舍**：被抖动误淘汰的可用模型仍能自动恢复（重试链 + 一次复查），恒定失败的模型至多拖慢两次刷新后不再出现。修复前，「已 drop 但还剩一条瞬态腿」的模型一律记成 `dropped+pending`，而默认刷新的选探规则先命中 `pending`——compass 对不存在的模型在 anthropic 腿回 500、对图像/音频模型回 429 或超时，于是这类模型每次刷新都被重探并重试 3 轮，答案永远不变（2026-12-14 实测：shopee 的 12 个模型自 12-08 起每次刷新都重走「探一轮 + 3 轮重试」）。CLI `models refresh` 是单趟、没有重试链，淘汰一律立即落定（`pending=false`）。锁定测试 `internal/web/models_refresh_test.go`（`TestModelsRefreshRepeatedDropIsFinal`、`TestModelsRefreshFirstDropKeepsRetryChainAndOneRecheck`、`TestModelsRefreshRecordedDropThatRecoversIsKept`、`TestModelsRefreshRecordedDropWithoutNegativeStaysPending`）。**默认刷新复用已结论的可用缓存**（决策 82，2026-12-14）：CLI `models refresh` 与 daemon 孪生 `POST /api/models/refresh` 在默认（非 `--force` / 非 Shift+点击）刷新时，不再重探已配置且在当前 provider 协议指纹（`ProtocolConfigFingerprint`）下已有**完整可用缓存**的模型——判定单一归属 `wirecap.ModelProtocols.CachedCallable`：① 不存在待重试的瞬态未知腿（`!mp.ProbePending()`）；② 三协议矩阵 provider 至少一腿已结论 `yes`（`mp.ProvenCallable()`，所以被运行时 404 翻转成全 `no` 的模型会重探），矩阵外协议（如 `typesafe` 的 decisions）以同指纹 upstream 台账里的 `callable && !dropped && !pending` 为证；③ 本次 `/models` 列表刚下架的已配置模型（`DiffUpstreamModels` 计入 `delisted`：此前在列或无台账基线、本次不在列表）不复用缓存、探测一次以确认它是否已 404 应从配置移除；若探测仍可用（台账记 `present=false, callable=true`），后续默认刷新不再重复探测。复用缓存的模型直接留在 `kept`、沿用存量矩阵并记为台账 `callable=true`，且算作健康证据（新上线的不可用模型被淘汰时不再误触发「failed for ALL」告警，也不再跳过矩阵替换）；当没有剩余候选需要探测时，daemon 孪生同步结束（`probing:false`、`total:0`），零上游探测请求。`--force` / Shift+点击继续全量重探所有非禁用候选；provider 协议配置变化（指纹失效）自动作废缓存（`ModelStore.ProviderState` 在 `ModelRefreshRuntime` 捕获时按指纹校验并做分离快照）。锁定测试 `internal/runtime/wirecap/modelstore_test.go`（`TestModelProtocolsProvenCallableAndCachedCallable`、`TestModelStoreProviderStateFingerprint`）、`internal/app/proxy_read_view_test.go`（`TestAdminModelRefreshStoredModelCapsFingerprint`）、`internal/web/models_refresh_test.go`（`TestModelsRefreshReusesCachedCallableVerdicts`、`TestModelsRefreshAllCachedSkipsProbeJob`、`TestModelsRefreshDecisionsProviderCacheReuse`）、`internal/cli/models_refresh_test.go`（`TestSplitCachedCallableIDs`、`TestProbeAndWriteModelsWithUpstream_ReusesCachedCallableVerdicts`）。**新模型只有至少一腿 Yes 才进入 config**，全 unknown 的新候选进入 pending，不由 unknown-keep 或 allProbeFailed 兜底写入；已探到 Yes 但配置提交失败的候选下一轮仍重验。「failed for ALL」告警只在每个被探测模型都吃到确定性 No 时触发。verdict 侧的 MergeOnUnknown 与 config 侧的 unknown-keep 是同一原则的两条腿：瞬态故障永远不改 operator 的模型清单。规则的单一实现是 `wirecap.ModelLegFold`（腿 → 协议矩阵与保留判定；daemon 刷新的 `foldRefreshModel`、CLI 的 `CheckProviderModels` 与启动/reload 探测 pass 共用，丢弃理由统一经 `probe.LegsSummary`）。锁定测试 `internal/cli/models_check_test.go`（`TestCheckProviderModels_RateLimitedModelNotDropped`）、`internal/web/models_refresh_test.go`（`TestRefreshModels_InconclusiveModelNotDropped`）、`internal/runtime/wirecap/model_legs_test.go`（`TestModelLegFold`：规则全部分支）、`internal/probe/protocols_test.go`（`TestLegsSummary`）。模型级矩阵的生效规则（`runtimewire.ResolveModel`）：

| 客户端协议 | 条件 | 后端协议 |
|---|---|---|
| anthropic | 有 anthropic_base_url 且 model.anthropic == yes | 透传 |
| anthropic | model.responses == yes | 转 responses（含「有 anthropic base 但该模型不在其上」） |
| anthropic | model.anthropic == no | 转 chat（responses == yes 已由上一行先命中） |
| anthropic | 矩阵全部已结论且 responses ≠ yes | 转 chat |
| responses | model.responses == yes | 透传 |
| responses | model.responses == no | 转首个 probed-yes 替代腿（chat，再 anthropic）；替代腿未结论（unknown）优先于已知死腿（unknown ≠ dead）；全 no 维持 chat，让上游错误干净浮现 |
| openai(chat) | model.chat == no | 转首个 probed-yes 替代腿（responses，再 anthropic），其次 unknown 替代腿；全 no 维持透传，让上游错误干净浮现 |
| openai(chat) | 其他 | 透传 |
| anthropic | 无 anthropic_base_url，且以上都未命中（模型无条目、空 model 透传 target、腿未结论） | 转 chat |
| 任意 | 模型无条目，或相关腿未结论 | 透传 |

**取舍**（决策 29、31）：三条腿全 no 时**有意维持原协议透传/等效选择**，让上游错误经错误体
降级干净浮现，而不是 proxy 侧凭空合成失败。分类口径与 provider 级刻意不同
（401/403/429→unknown）：auth/quota 回答证明路由存在，但说明不了该模型是否被服务。400
措辞嗅探刻意保守：裸的 "not supported for" 子串与裸的 "model" 词都不足以判 no——套餐层
拒绝（"Streaming is not supported for this plan"）与形状争议（"… with this model"）会误伤，
而模型级 no 无 TTL、误伤即锁腿；其余 400 判 yes 的粗粒度由运行时模型粒度的 404 纠正兜底
（翻转模型级 responses verdict、不锁模型）。

**运行时 404 纠正（模型粒度）**：因 verdict 转到 `/responses` 的请求若上游 404，说明 verdict 有误而非模型缺失——`proxyHealthGate.NoteWireResponsesMiss` 经 `forward` State/HealthGate 传导：请求快照中该 model 在模型级矩阵有条目时翻转模型级 responses verdict 并持久化 model_caps.json（provider 级 verdict 已删除，无模型条目时不翻转任何结论）。都**跳过 recordModelFailure**（这是我们的协议选择失误，不是模型的失败），按正常失败走 failover；后续请求自动转 chat。非 verdict 驱动的 404 行为不变（模型锁）。

模型级矩阵**无 TTL**：失效只由 config fingerprint（`providerbuild.ProtocolConfigFingerprint`）触发，fingerprint 匹配即复用结论（持久化格式与恢复门控见 `runtime-state.md`）。fingerprint 不覆盖 models 列表，因此每次探测 pass 还会把当前 config（models: ∪ 路由 target）不再服务的 model 条目从 store 剔除（`ModelStore.PruneModels`）——从 config 删掉的 model 不会留在矩阵和 /api/models 里。

**判定的兜底**：运行时纠正只认 404。对 `/responses` 需要不同鉴权、或对未实现路径返 405 的网关产生的 wrong-yes 不会被自动翻转——此时只能显式声明 `protocol:` 兜底，绕过 verdict。模型级的 400 措辞嗅探与 401/403/429→unknown 是有意的口径（取舍见上文，决策 29）。锁定测试 `internal/runtime/wirecap/store_test.go`（`TestResolveModel` 的决策矩阵含 unknown/超时等价路径、all-no 与无 anthropic base 的兜底用例，`TestClassifyModelStatus`）。

运行态健康、模型锁和调度状态统一位于 `internal/runtime.Manager`。Manager 以
单锁和 generation gate 保证健康 mutation、availability 过滤、schedule、
cooldown 与 detached dashboard/persistence snapshot 看到一致状态；reload 只按
`Proxy.mu → runtime.Manager` 进入它：

- `schedule` 跳过熔断、限频和模型锁定目标。
- **调度策略（per-route `strategy:`，默认 `quota`）**：`quota` 按现有排序（tier →
  priority → surplus，含会话 sticky 与质量罚分）；同一池、同 tier/priority 内，只有与
  最佳 `score` 相差小于 `quota_switch_margin` 的账号参与新会话轮转，差额达到 margin
  时只派最佳账号。`load_balance` 在同一可用
  性门控之后改为轮转分配——**会话粒度**：新会话（按下面的「会话键」识别）
  从 per-route round-robin 计数器取下一槽位并粘住（保 prompt cache；空闲超过
  `load_balance_dwell`〔默认 30m〕逐出后重轮转，槽位不可用时重分配），
  无会话键的请求逐请求轮转且不写 sticky；不排序、不追逐 surplus，
  但会话粘滞优先于一切排序信号。**两种策略的 dwell 含义不同**：quota 到期只是
  重新评估（差距不够不换），load_balance 到期直接换到下一槽位——所以
  load_balance 用独立的 `load_balance_dwell`，`sticky_dwell` 只管 quota
  （`config.Scheduling.DwellFor` 是两者唯一的解析点）。两个 dwell 都计**空闲时间**
  （自会话上一个响应结束起算；口径与刷新机制的权威定义在 `runtime-state.md`
  「Sticky」）。动机与取舍（决策 69）：此前绑定时间戳只在调度时写入，dwell 实际从上一个请求的**开始**算——响应本身超过 dwell 时下一轮必然掉粘滞。`sticky_dwell` 调到 1m 是为了 quota 下空闲会话尽快回到首选 provider，对 load_balance 却意味着每次停顿都换槽位，所以 load_balance 用独立的更长 dwell；`load_balance_dwell` 的校验同 `sticky_dwell`（必须为正），Config 表单、`/api/config/edit kind=scheduling` 与 `/api/status` 的 schedule 投影同步。锁定测试 `internal/runtime/manager_refresh_sticky_test.go`（刷新三态 + generation 门控）、`TestDecideOrderSweepsEachBindingByItsRouteDwell`、`internal/forward/affinity_key_test.go`（`TestServeRefreshesReportedBindingAtResponseEnd`）、`internal/app/affinity_key_test.go`（`TestStickyDwellStartsAtResponseEnd`、`TestStickyDwellRouteKeyedBindingStampedAtResponseEnd`——无会话键的路由键绑定同样在响应末盖一次章，之后保持粘滞的请求不刷新）、`internal/app/load_balance_dwell_test.go`。计数器仅 committed assignment 递增，reload 重置；preview 不消耗。
  disabled 过滤、pin 收窄、可用性门控、配额耗尽跳过对两种策略同等生效；
  词汇表与 YAML 形式由 `internal/config`（`RouteStrategy*` 常量 +
  `RouteStrategyFor`，含 `#req`/`#ctx` 跨路由 pool 键的后缀剥离）拥有，
  `internal/runtime.decideOrder` 是唯一排序分叉点。
- timeout、连接错误、5xx、refresh 后仍失败的 401、`error.code` 证明账号停用的 403 与
  message 证明套餐订阅失效的 4xx（见下文「普通转发的 403 归因」）和 2xx HTML 伪成功（见下文）计入 provider 熔断。
- **网关拒绝走自己的连续计数**（`runtime.RecordGatewayRefusal`，规则见下文「普通转发的 403 归因」）：
  边缘/WAF 的 403（nginx 系标准页、Cloudflare 挑战）说的是「网关在拒绝这条网络路径」，不是账号
  失败、更不是凭据问题——不记 failure metric、不进错误率、不锁模型、不记凭据拒绝。每次拒绝给账号
  的**网关拒绝连续计数**加一：连续 `GatewayRefusalThreshold`（6，代码常量——比 failure 门槛高，
  一条 WAF 规则可以只拒单个请求）次**且跨至少 persist 窗口**后开路，之后与硬失败共用同一套
  `circuit_cooldown` 与半开探针；一次成功清掉两条计数。两条计数互不叠加：5 次拒绝不会让 1 次
  失败变成「差一点开路」。
- **连接类快失败先重派再计数**（`provider.IsFastFailConnError`，决策 49）：`unexpected EOF`/`EOF`/`ECONNRESET`/`EPIPE`/`ECONNREFUSED`/`EADDRNOTAVAIL` 这类错误先在同一 target 上重派一次（新连接）；判据只看错误种类、不看耗时——等首字节数十秒后连接才被对端关闭同样重派（12-03 全日 169 次，重派前的等待样本 6–65s），那段等待留在本跳的计时里（见「跳的计时起点是首次派发」）。`EADDRNOTAVAIL` 是**本端**杀死已建立连接的形态：macOS 在连接的本地地址离开接口时（默认网卡切换、DHCP 换址、TUN 适配器重建）让它的 read 返回 `can't assign requested address`——12-04 18:08–18:22 的本机网络链事故里 92 条腿属此类，其中 18:18:43/18:20:04 两波落在网络恢复之后、新连接立即可用；它与对端 RST/EOF 同属"外部路径抖动杀死旧连接、新连接能通"，不该按上游硬失败计熔断。重派成功记 success、首跳**不**记失败。对外网络（代理链回收、LB 滚动）一次事件杀 N 条在途连接是常态噪音，重派把它从熔断视野里滤掉；超时不重派（时间预算已烧掉，重试等于翻倍等待），客户端断开照旧 `OutcomeClientGone`。重派不占 401 refresh 的 retry slot。**服务端主动 GOAWAY 同属快失败**：HTTP/2 网关按 stream 预算优雅回收连接（实测 compass 周期性 `LastStreamID≈2000, ErrCode=NO_ERROR`），`http.Client.Do` 层面浮出的 GOAWAY 意味着本 stream id 已过 LastStreamID——服务端从未处理该请求，同 target 重派不是重复请求（net/http 的 goAwayError 未导出，按稳定错误文案识别）。**本端传输强制关闭 HTTP/2 连接同属快失败**：同一连接上另一个流的请求体写失败（死连接上的 `broken pipe`）会让 net/http 关掉整条 ClientConn，其余在途流在收到响应头之前以 `http2: client connection force closed via ClientConn.Close` 失败——它们是同一条死连接的连带，不是各自独立的 provider 失败（12-07 12:35:09：一条 broken pipe 旁的 7 条腿曾被各记一次熔断并各付一跳 failover）；错误值同样未导出，按稳定文案识别。已 commit 的响应 body 中途断流不在此列（commit 后无法重派）。
- **上游转发连接只用 HTTP/1.1**（`internal/app` 的 `newUpstreamTransport`，决策 85，2026-12-15 日检）：转发管线
  每个上游 `http.Client` 的 Transport 都由这一个构造器产出（按生效代理身份池化）——`http.Protocols` 只开
  HTTP/1、`TLSClientConfig` 置空重建、`ForceAttemptHTTP2` 关、`TLSNextProto` 清空，所以 ClientHello 不提供
  `h2`，每条在途流独占一条 TCP+TLS 连接；连接池每主机 100 条空闲（全局 256）、`IdleConnTimeout` 30 秒、
  `TLSHandshakeTimeout` 20 秒。动机：HTTP/2 连接被重置时，复用在同一条连接上的流一起死——12-15 aqp 有
  117 条已提交的流以 `stream error … PROTOCOL_ERROR; received from peer` 被掐断（31 条在首个 data 行
  之前；另有 1 跳在提交前被重置、照常 failover），最大一秒 13 条（04:43:45、18:19:43），EOF 形态的整批
  清场同一秒最多 22 条（05:28:49），每条都是一笔客户端可见的失败或半截应答。换成 HTTP/1.1 后
  （12-16 00:50–07:00 的窗口）PROTOCOL_ERROR 归零、同一秒的断流至多 1 条。取舍：并发
  流不再复用单条连接，突发开始时多付握手——每主机 100 条的暖连接池接住稳态；30 秒空闲回收低于常见的
  上游 LB keepalive，避免复用半关闭的连接吃到 `unexpected EOF` 快失败；握手超时放宽到 20 秒以容忍
  TUN/VPN 抖动（12-15 02:55 有一条 10 秒整的 TLS handshake timeout 腿）。上文 GOAWAY / `ClientConn.Close`
  两支快失败判据保留不动（判据在 executor，不依赖转发 Transport 的协议）；非转发的出站调用（配额、
  登录、定价，`internal/upstreamproxy`）照常协商 HTTP/2。在 `http.DefaultTransport` 的克隆上用空
  `TLSNextProto` 禁用 HTTP/2 是假禁用（`docs/engineering/pitfalls.md` 条目 54）。锁定测试
  `internal/app/proxy_transport_test.go`（`TestNewUpstreamTransportNegotiatesHTTP1AgainstHTTP2Server`：
  以 DefaultTransport 已带 h2 ALPN 为前提，对支持 HTTP/2 的 TLS 服务端协商出 HTTP/1.1）。
- **跳的计时起点是首次派发**（`forward.AttemptDTO.Started`，2026-12-04）：同一 target 内的 in-place retry——连接快失败重派、401 刷新、剥参/缩图/developer-role 改写/thinking 自适应——不另起一跳，调用方等过了每一次尝试。已提交行的 `latency_ms`/`ttft_ms`、serve.log 请求行的耗时与 stats 的 LAT（上游响应头到达）/TTFT/duration 样本都从本跳**首次**派发起算，与失败腿「该跳的墙钟耗时」同一口径（此前 `Started` 在 executor 每次循环重置：12-03 一笔首跳停顿 60s 后 `unexpected EOF`、重派成功的 aqp 请求落档 51s / TTFT 30s，首跳停顿不进任何时延样本；全日 169 次重派）。唯一按**最后**一次派发计的是客户端写入的尾宽限预算（`clientWriteDeadline`：配置的超时减去重试已花的时间）。**取舍**（决策 71）：TTFT 延迟样本看到的是调用方真实等到的首 token 时间，而快失败本身仍不记失败、不进熔断（决策 49 不变）；LAT（上游响应头到达）与 TTFT 同源起算，两条均值在重试请求上仍可比；不回填历史——旧行的 `latency_ms`/`ttft_ms` 与旧桶保持原样。此前失败腿早已按整跳墙钟落档（forward 在 Execute 之前记 `hopStarted`），成功的一跳却不是，同一事件两处口径不同。锁定测试：`internal/forward/executor_hop_clock_test.go`、`internal/app/forward_first_byte_test.go`。
- **熔断需要 streak 持续**（`circuit_persist`，默认 6s，`"0"` 关闭）：连续失败除了达到 `circuit_threshold`，还必须**跨至少 persist 窗口**才开熔断——"N 连败"从"N 次尝试碰噪音"升级为"N 次新鲜连接确认不可达持续了一段时间"。persist 只延迟**新请求**不再考虑该 provider 的时刻；单个请求的 failover 照旧立即发生，重派后的失败也照常计数。成功重置 streak 起点与计数。动机（决策 49）：IDC 语义的「N 连败即熔断」隐含两个对外网络不成立的假设——连接失败≈独立观察（代理链回收、LB 滚动一次杀 N 条在途连接是常态噪音），一次失败=一次事件（同毫秒的 N 个 EOF 会被读成 N 个独立死亡证据，几连败就秒开熔断、级联把流量打到别的目标）。重派与persist 门槛两层都**不改**单请求 failover 语义。锁定测试 `internal/forward/executor_test.go`（`TestExecutorRedispatchesFastFailConnThen200`：EOF、`EADDRNOTAVAIL`、GOAWAY、HTTP/2 强制关闭四种错误形态）、`internal/runtime/manager_health_test.go`（`TestRecordFailurePersistGate*`，fake clock）。
- **客户端取消不计熔断**：调用方断开（`exchange.Request.Context()` 取消，
  含调用方自身 deadline）不是上游判决——不记 `RecordFailure`、不计
  `evFailures`，executor 返回 `OutcomeClientGone`，`serveOnce` 立即终止
  failover 链（不再把剩余 target 在死掉的 ctx 上各烧一次）并以 499 结束
  live 事件。执行器自身 upstream timeout 触发的
  `DeadlineExceeded`（父 ctx 仍存活）照常计入熔断。链的收口行
  （`forward.noteAbandonedChain`）：已写过腿的链被调用方 ctx 终止时
  落一行 `[proto=… model=…] failover abandoned after N failed hop(s): …`（N 是该请求
  跨 pass 写下的腿数，`serveState.legs`）——
  serveOnce 的两个出口（循环顶部守卫、executor 返回 client-gone）与 forward 的
  两处等待中止（冷却等待、并发等位等待）同一处理，否则 serve.log 里这条链停在
  `trying next`、读起来像丢了（2026-11-30 三例：
  compass 路径停顿，旧连接被 PROTOCOL_ERROR 打死、重派等新连接时客户端离开；
  2026-12-09 07:28:00 的 65 例是腿写在早先 pass、调用方在后续 pass 离开）。
  归因沿用决策 63 的 cause 约定（`forward.ServerCloseCause`）：对端离开是
  Info `… the client disconnected before the next attempt answered — the last leg
  stays as an unanswered request's row`；没有 executor 行的站点（循环顶部守卫、
  冷却等待与并发等位等待的两种中止）
  拦下的服务端关闭是 Warn
  `… server closed the client connection before the next attempt answered (<cause>)`
  ——hop 已在 executor 里跑过的服务端关闭已有 executor 自己的
  `server closed the client connection before the upstream answered` 行，forward
  不重复；没有任何 hop 失败就离开的调用方照旧静默。
- exhausted 401 的观测只记 failover，不记 `evFailures`；账号停用 403 与订阅失效同此（仅普通执行器）。
- **凭据拒绝记录**：上述三处账号归因（刷新后仍 401、账号停用 403、订阅失效）在记账之外各留一条
  凭据拒绝（`provider.CredentialDenialKind`：`auth` / `account-disabled` / `plan-inactive`，
  经 `State.RecordCredentialDenied` 上报）——这是凭据横幅、Accounts 标记与 Schedule 徽标在
  配额轮询之外的**独立**数据源：控制台型 provider（qwen-plan / static）的
  `Quota()` 永远成功，轮询看不到它们的订阅失效或 key 被吊销；实测型 provider（step-plan
  查官方 `/usage`，2026-12-09 起）的同步成败同样不记录凭据拒绝——用量端点答了测量
  （包括如实报告 `allowed=false`）不等于凭据在推理端点可用。首次命中即记录，该账号下一次
  2xx 清除，reload 按存活账号剪枝；状态归 `internal/runtime`（`runtime-state.md`），字段契约见
  `docs/web-api.md`。其它失败类别不记：模型拒绝、配额冷却、网关拒绝、5xx、派发前跳过，以及
  Auth 层失败（如 aqp mint 失败——由轮询路径报告）。取舍（决策 51）：① 首次命中即记录、不等熔断开路——与轮询路径「首次失败即记录」同口径，账号归因的证据本身是确定性的；② 该账号下一次 2xx 才清除，reload 只按存活账号剪枝、unfreeze 不清——凭据不会因为 reload 了或操作员点了重试而恢复（health 是 config 耦合的调度态所以整表清空，这条是凭据的观测事实，刻意不同）；③ 不持久化（同 syncErrs）：重启后由下一次命中或半开探针重新点亮；④ 同一账号两个来源都有时轮询记录优先（它带 provider 自己的错误文本），非凭据类的同步失败不遮蔽拒绝；⑤ `not-logged-in` 不记（沿用横幅的既有裁定）。曾否决的做法：把拒绝伪装成一次配额同步失败——轮询每次成功都会把记录清掉，横幅只能亮到下一次轮询并在熔断后闪烁。锁定测试 `internal/runtime` 的 `TestRecordCredentialDenial*`、`internal/forward` 的 `TestExecutorRecordsCredentialDenialOnlyForAccountAttributions`、`internal/web` 的 `TestDashboardForwardCredentialDenials`、`internal/app` 的 `TestForward_CredentialDenialSurfacesInStatusE2E`、`internal/web/jstests`（pure 文案与优先级、uie2e 横幅族）。
- 429 进入 provider 限频冷却，不计熔断；**非 429 的状态被翻译成限频**也同路：厂商翻译器认领的（step-plan 的 402 `insufficient_credit` / `quota_exceeded`）或不点名厂商的 body-proven 规则（402/403 且 body 命中公共词表 `quotaExhaustedMarkers`，各上游形态见 `docs/backend-contracts.md`）——记限频冷却 + failover，终局按限频类分类；腿带观测到的状态码与上游错误体（与 429 同形——该分支此前不带证据，腿行读作「502, 0 bytes」）；非 429 的那一支另打一行 Info `[proto=<proto> provider=<provider>] <status> body proves <kind> exhaustion - skipped until <RFC3339>`；末候选回代理自己的 429 限频终局而不透传上游的 402。**取舍**（决策 66）：一例瞬时 402 也会让该账号冷却一个 `quota_cooldown`——这是该规则对所有 provider 既有的取舍（deepseek「余额不足」的瞬时 402 同此），换来的是预算真耗尽时不再有请求直透终态 402；冷却到期后第一个请求重新探它。契约见 `docs/backend-contracts.md` compass 节；锁定测试 `internal/forward` 的 `TestExecutor402AqpBudgetBodyRateLimits`、`TestClassify429`、`internal/app` 的 `TestForward_BodyProvenQuotaFailsOverE2E`。
- 404、model-denied、空 200 只锁 `(provider, model)`。
- 半开状态使用 `halfOpenInFlight` 单飞：单飞期间并发请求把该 provider 视为不可用，若其余 target 也全灭
  则立即终局 502，不享有 retry_wait 等待——这是单飞探针语义的固有代价（让一个请求独占探测权），与
  「短冷却等待优于立即报错」的整体取向的偏差是已知且接受的。
- 普通 4xx commit 必须释放半开槽，但不得清除失败历史。
- runtime provider implementation 缺失时必须 fail-closed，禁止发送无认证请求。

## 粘滞×可用性×配额 交互矩阵

**绑定键 = `StickyKey(sessionKey, exposed)`**：会话粘滞以「(会话, 路由)」为粒度——同一会话在不同路由上的粘滞互相独立（会话粘滞键含路由名；同一会话访问不同模型各粘各的）。

**会话键的取法**（`forward.AffinityKey`，forward 路径与 `/debug/route` 预览共用一个定义）——按序取第一个非空：

1. `x-claude-code-session-id`（可信头）；
2. 请求体的会话级 spec 字段：`client_metadata.session_id`（Codex Responses）→ `prompt_cache_key`（OpenAI Chat/Responses）。OpenAI SDK 客户端不带自定义会话头，会话就在这里；
3. `request_log.session_headers` 允许列表里的其他会话头（`x-session-affinity`、`x-session-id`、`x-opencode-session`）；
4. 请求体的 `metadata.user_id`（Anthropic Messages）。

每个候选都过 `protocol.HeaderSessionID` / `bodySessionToken` 的 opaque-token 卫生（trim、≤256、可打印 ASCII），无效值跳过而不是截断；全部落空 = 无会话键（quota 落到路由键，等价于匿名请求的路由粘滞；load_balance 逐请求轮转）。会话级 body 字段排在原生会话头之前、`metadata.user_id` 排在最后：后两者可能是**整个客户端共用的标签**（有客户端的会话头等于它每笔请求都相同的 `user` 字段），按它粘滞会把整批流量压到单个槽位。**边界**：该键只供调度粘滞使用，亲和是客户端给自己的请求指路，不影响安全策略或其它路由状态。粗粒度键的取舍：一个按用户固定的 `metadata.user_id` 同样会把该用户的全部请求当成一个会话停在一个槽位——接受客户端可控键的固有代价，与 quota 下路由键把全部匿名流量停在同一个 provider 同形（决策 68）；quota 路由下，无会话客户端也因此从「共享路由键」变成「各会话各粘各的」。锁定测试 `internal/forward/affinity_key_test.go`（优先级表、跨路由 pool 同键、latch 不受影响）、`internal/protocol/session_body_test.go`（`TestBodySessionIdentity`）、`internal/app/affinity_key_test.go`（`TestLoadBalanceStickyKeyFromBodySession`、`/debug/route` 预览同键）。

**同 provider 内 retry 不换账号**：executor 的参数级重试（剥参/缩图/role 改写/thinking 自适应、连接快失败重派等 in-place retry）留在原 provider；粘滞在 dwell 内保持指向该 provider。跨 provider 的移动只发生在 fallback（沿 ordered 链）与 wait-retry 重排（整轮重调度）。

以下交互语义是路由正确性契约（回归锚点：`internal/runtime` 的
`TestDecideOrderStickyHealthExclusionAndRecoverReturn`、
`TestDecideOrderSkipsQuotaExhaustedStickyAccount`、
`TestExplicitQuotaDenialSkipsStickyAndPreview`、`TestOperatorPinOutranksExplicitDenial`、
`TestLoadBalanceDropsExplicitlyDeniedStickyAccount`（显式拒绝走同一过滤，决策 77）、
`TestDecideOrderStickyPerRouteBinding`、`TestDecideOrderIgnoreSticky`、
`TestDecideOrderSources`、load_balance 对应用例，以及
`internal/app` 的 `TestScheduleStatus_SkippedReasonsOnPartialChain`、
`TestScheduleSourceLogged`、`TestStickyOffOverrideComposition`、
`TestInvalidSessionHeaderFallsBackToRouteKey`）：

| 粘滞目标的当前状态 | 进 ordered 链 | sticky 是否生效 | 恢复后（dwell 内） |
|---|---|---|---|
| 熔断（circuit open） | 否 | 否，按排序取次优 | 是，会话回归（recover-and-return） |
| 限频冷却（429/quota/daily） | 否 | 否，同上 | 是，同上 |
| 模型锁（仅该 (provider, model)） | 该 target 否 | 否，同上 | 锁过期后回归 |
| 配额已知不可用（新鲜 plan 快照 ultimate 窗口=0 **或** 显式 `Allowed=false`） | 否（operator pin 例外：照常派发、不 failover） | 否，同上 | 快照转好/失鲜后回归（拒绝不需要 ultimate 窗口，失鲜即回归） |
| 并发占满（已学到上限且在途已满） | 否（operator pin 例外：照常派发并占位） | 否，同上 | 空位腾出后回归 |
| operator disabled | 否（candidate 集整体剔除，先于 pin） | 否 | 重新启用后回归 |
| operator frozen | 否 | 否 | unfreeze 后回归 |
| 健康但 dwell 已过期且次优优势 < margin | 是 | 是（sub-margin 不切换） | — |

- **失败绑定不复活**：availability 过滤（熔断/限频/模型锁/配额已知不可用——ultimate=0 或
  显式拒绝/并发占满）先于
  sticky 判定执行，`keepSticky` 只在粘滞目标仍处 available 集时成立——down 信号
  存续期间，任何排序/粘滞逻辑都不得把该目标放回链中。
- **recover-and-return 是有意语义**：sticky 条目在目标失败时**不删除**（仅由
  committed 调用的 dwell 空闲清扫驱逐），目标在 dwell 内恢复则会话回到原账号——
  保上游 prompt cache。这与 Bifrost 的「失败绑定即丢弃」是有意差异：他们的多 key
  轮询场景里绑定即失败源，我们的账号池场景里熔断是瞬态信号。**适用范围**：
  停用期间没有该会话的请求被调度。一旦停用期间有请求到达，粘滞目标不在
  available 集，`schedule()` 把会话重新绑定到当时的槽位（两种策略相同），之后
  不再回到原账号；`RefreshSticky` 的「更晚的重新绑定不动」保护的正是这一次
  重绑。
- **failover 复核配额**：ordered 链整体（而非仅首选）过同一 availability 过滤，
  配额已知不可用的账号不会出现在链的任何位置——「不可用」= ultimate 窗口余量=0，
  **或**新鲜 plan 快照被上游显式拒绝（`Allowed=false`，决策 77）。拒绝走的是同一条过滤，
  但不合成零余量：账号的真实 Credit 数字、`Allowed` 判词与 `quota.reason`（落 Notes）
  原样保留，供 `/api/status`、CLI 与恢复判定读取；它不需要 ultimate 窗口，余量仍大于 0
  也照常排除，失鲜后 fail-open 回到反应式 429 冷却。failover 不可能把请求打进已知
  不可用的账号（LiteLLM「budgets re-checked on fallback targets」的等价语义在此
  是结构性成立，不是事后补丁）。
- **路由时刻解析**：routes 每个 config generation 从 config 重新展开，健康/粘滞/
  模型锁按 generation 门控——reload/重启后不存在「引用已新增 provider 的失效
  fallback 链」这一失效类别（Bifrost 曾修此 bug）；route 目标引用不存在的
  provider 在展开/doctor 静态检查处暴露，不进入调度。
- **跳过可观测**：空链由 `/api/status.schedule` 的 `blocked` 逐目标解释；部分链
  被排除的目标由 `skipped` 透出（同形状同分类，字段契约见 `docs/web-api.md`）——
  被静默跳过的 fallback 必须可与配置错误区分。请求级 failover 链由 request log
  的同 id 多 attempt 行承载（attempt 行语义见下一段）。request-aware 路由
  （planner.ApplyWithProfile 的能力/上下文裁剪与跨路由兜底）**必须留痕**：
  目标集被裁剪或整链被跨路由替换时，请求日志该请求的 `schedule.note`
  （已提交行与全链失败终态行都带）记录每个被裁目标的 fit 判词与替换头（如 `request-aware: dropped
  zhipu/glm-5.3: model metadata lacks image modality → cross-route
  step-plan/step-5-preview`），响应头带同值的 `x-mp-reroute`（写于首个 body 字节
  之前，流式也可见；响应头与 `schedule.note` 描述**最近一轮** pass 的改道——wait-retry
  后续轮未改道时清除）；未变化时不产生任何开销（`DescribeFitReroute` 先做
  集合比对）。跨路由托底池的选择按**阶梯**：先取**本路由 provider** 内
  合适的目标（路由已信任的 provider 上的兄弟模型，无视 tier 领先），组内
  及其余池再按调度序（tier plan→pay → priority → 余量）——`preferRouteProviders`
  对调度结果做稳定分区实现，`#req`（能力/上下文兜底）与 `#ctx`（溢出重试）
  两条路径共用。token 用量聚合（observe/counters 的 UsageScanner）的形态内
  合并规则与请求日志索引侧（`extractSSEUsage`）逐条同构（权威定义见
  `docs/architecture/protocol-conversion.md`）：chat 方言帧的 input/cache 拆分整体
  取自 `prompt_tokens` 最大的一帧、output 取最大值（存在逐 chunk 重复累计值的网关，
  曾把单请求膨胀成上亿 token；也曾把份额帧间增长误读成增量而把 input 重复计一次），
  anthropic 帧按终帧读取（流的其余帧不是 usage 帧，逐 delta 重复的占位值不计），responses 快照逐字段取 MAX；跨形态（anthropic 帧与 openai
  chunk / responses 快照）仍求和——索引侧取最大，这是两侧唯一有意的跨形态差异。
  四桶账本归一化为 anthropic 口径（input 不含 cache）：inclusive 计数器
  （openai `prompt_tokens`、responses `input_tokens` 自带 cached 份额）
  入桶前先扣减该份额（钳零）并记入 cache_read——否则同一份额同时落 input
  与 cache_read，曾把 analytics 命中率压到真实值的一半并双重计费
  （与 requestlog.ExtractUsage 同一账本）。
  同 id 多 attempt 行语义：每个未 commit 的跳（429/5xx/认证/传输错误、模型拒绝、403/订阅失效
  归因、派发前门禁跳过——最后一跳也在内；client 断开的跳不落）各落一行 `attempt_only`
  请求日志——同 request id、各自递增的 attempt 序号、带该跳的观测状态与证据体（上游错误体
  peek／传输错误文本／403 归因与门禁跳过的固定原因），api_key 照记。腿行描述它自己那一跳：
  `latency_ms` 是该跳的墙钟耗时（派发到得出结果——死账号重读 key 后再打一次的两个 401 往返
  是真实耗时，派发前门禁跳过没有网络接触、读数为亚毫秒级），`upstream_model` 是该目标被
  请求的上游模型；请求体不重复落盘（`request_size` 为 0，请求体在同 request id 的已提交行
  或终态行上）。2026-11-26 之前两者恒为 0 与空，`failed_hops[].latency_ms` 这个对外字段
  分不出「真实往返」与「本地跳过」。`attempt_only` 行被
  KeyUsage 与 session 聚合排除（路由遥测，不是客户端流量）。**全链失败终态行**：forward
  以代理自己的应答收尾（纯限频 429 + `Retry-After`，否则 502）时，该应答另落一行普通行
  （`attempt_only` 不置位）：`provider` 为哨兵 `(failover)`——代理自己产生的行，不对应任何
  上游；`upstream_model` 为空；status、response body 与
  response headers 是客户端实际收到的字节（限频时含 `retry-after`）；request body 照常
  落盘（全链失败的请求仍可 replay）；attempt 序号排在最后一跳之后；
  `latency_ms` 自首轮派发起算（跨全部 pass 与冷却等待）；不携带 usage。该请求的
  所有腿折入这一行，所以 `attempt_only` 独立成行的只剩未应答请求（终态写出前 client 断开，
  live 事件 499）；client 断开与「无目标可试的转换错误 400」不落终态行。动机与取舍（决策 50）：此前全链失败不落任何非腿行、腿只在「其后还有下一跳」时才写——已被应答的请求在列表里像是客户端断开，最后一跳的上游证据不落盘，Keys 用量、会话聚合、replay 这些排除 `attempt_only` 的面对它不可见；腿改为每一跳都写并折入终态行。**有意承认的连带**：这些请求从此计入 Keys 用量与会话聚合的失败数（token 为 0），usage ledger 重建多出 `(failover)` 的零 token 桶。锁定测试 `internal/forward/terminal_row_test.go`、`internal/app` 的 `TestForward_AllTargetsFailedFoldsLegsIntoTerminalRow`。运行日志侧，forward 的 failover 警告行同源携带该跳状态：`[proto=… model=…] target N (<provider>/<model>) failed (status <code>); trying next`——传输层错误带 502 且其专属的 `upstream error:` 行就在上方，零字节 2xx、模型拒答与 403/订阅失效归因腿带观测到的真实状态；**派发前门禁拒绝**（model lock / 熔断开路 / 并发饱和）打 `skipped (<reason>); trying next`（`OutcomeSkipped`：无网络接触、无熔断计数，attempt 行以 502 + 原因文本落档），链因调用方 ctx 结束而终止时另有 `failover abandoned after N failed hop(s)` 收口行（措辞与归因见「客户端取消不计熔断」）；链以全链失败收尾时同样落一行收口（Warn，
  `forward.writeAllTargetsFailed`）：`[proto=… model=…] all targets failed — <hops> hop(s) tried across
  <passes> pass(es); answering <status> to the client`——跳数是这条链打开的 hop 行数（即终态行的
  attempt 序号，跨全部 pass 累计），pass 数是 `serveOnce` 的轮数（一跳未派的那几轮也算：调度器
  丢掉全部饱和候选的请求读作 `0 hop(s) tried across 3 pass(es)`），状态即客户端拿到的 502/429；
  不依赖 request log 是否开启（12-07：按状态扫 serve.log 读到 0×502，而当天 277 笔 `all targets
  failed` 只留在 `(failover)` 行与 stats 计数里）。（决策 76）**取舍**：跳数取 `serveState.attempt`（终态请求行的 attempt 序号）——每个到达执行器的 hop 恰好让它 +1、又恰好打开一行，派发前被闸门跳过的 hop 同样计入，所以收口行的跳数恒等于它上方的 hop 行数；级别取 Warn，与它收口的 hop 行同级，按 warn 过滤的日志扫描看得到链的结局；不挂在 request log 上，request log 关闭时这行照落；客户端可见面零变化（应答体、状态、终态请求行、live 事件都照旧）。非代理作答的两个终局不落这行：调用方中途离开是决策 64 的 `failover abandoned`，无目标可试的转换错误 400 在到达终局之前就返回。锁定测试 `internal/forward/failover_closing_line_test.go`（owner 行为：单轮即终局 / 冷却等待后跨轮累计 / 每跳被闸门跳过）与 `internal/app/forward_concurrency_test.go`（真实调度器：饱和候选被丢 → 0 跳 3 轮）。
  serve.log 单文件即可回答"这一跳为何失败/为何没派发/这条链为何没有下文"，无需 join 索引。存储语义之外的**查询折叠**：`/api/requests` 列表把已配对腿折入其已提交行的 `failed_hops`（未应答请求的最新一腿独立成行），status/errors 过滤看存活行终态、facets 排除腿——索引与扫描两路逐字段一致（见 `docs/web-api.md`）。
- **绑定粒度 (会话, 路由)**：sticky 键是 `runtime.StickyKey(sessionKey, exposed)`
  ——一个会话在每个路由上持有**独立绑定**（同会话换模型 = 新绑定，不把旧路由选中的
  账号拖带到新路由，与 latchKey/repeat_turn 同粒度；Bifrost「绑定按请求的 model
  分记」同义）。各自独立 dwell（按路由策略取 `sticky_dwell` 或
  `load_balance_dwell`）、独立 recover-and-return。会话键的每个候选都经
  opaque-token 卫生（trim、≤256、可打印 ASCII；取法见上文「会话键的取法」）：
  无效/超长/含控制字节的候选被跳过，全部落空才视为**无会话**（sticky 落到裸
  路由键）——宁可不粘也不粘错。出口侧同规则：`copyHeaderWhitelist` 跳过含控制字节的值，一个畸变 header
  不得毒化整个上游请求（net/http 会拒绝发送它）。
- **retry 与账号移动**：同一 target 的 in-request retry（401 refresh、413 图片
  缩压、400 剥参、developer-role 改写、thinking 自适应、连接快失败重派）在
  executor 内**原账号**重试，不重排、不换账号（锚点 `TestExecutorRetries401Then200`、
  `TestExecutorRedispatchesFastFailConnThen200`）；账号移动只发生在沿 ordered 链的
  failover（下一 target = 下一账号），wait-retry 是 round 级整轮重排。绑定不因
  retry/failover 删除（recover-and-return）。
- **每请求覆盖 `x-mp-sticky: off`**：本请求退出会话亲和——读绑定时视为无绑定
  （引擎按序新选），不写、不刷新绑定（旧条目留给 dwell 清扫）；同请求的跨路由
  改道（context overflow / capability reroute）同规则。pin/force 与可用性门控
  不受影响；未知取值忽略（打错字不得改变路由）。该 header 不在出站白名单内，
  永不上行。
- **force-provider 不参与亲和**：`x-mp-force-provider` 收窄后的目标集仍经调度器
  排序，但该请求**不读、不写任何 sticky 槽**（与 `x-mp-sticky: off` 同一抑制路径，
  由 forward 层在调度前合成：`forward.ScheduleStickyOff`，`/debug/route` 预览共用同一定义）。force 是"这一笔"的一次性意图，不是引擎决策：若
  写入 sticky，被 force 的提供方会占用共享槽（会话键或无 session 客户端共用的裸
  路由键）整整一个 dwell，把全部匿名流量拖到被 force 的提供方上（实测：force 探测
  落到按量付费官方 API，把整个分析风暴拖离 plan 池）。锚点
  `TestForceProviderDoesNotWriteSticky`；预览同规则由
  `TestDebugRoutePreviewMatchesForceProviderRules` 钉住。
- **调度决策出处 `schedule.source`**：每条 attempt 的 request log 携带
  `schedule.source` 词表：`quota`（tier→priority→surplus 新选/切换）、`sticky`
  （(会话, 路由) 绑定保持）、`pin`（操作员 pin 收窄）、`load_balance`（轮转分
  配）、`force`（force-provider 收窄——由 forward 层盖章（`forward.ScheduleSourceOf`），
  调度器只看到收窄后的目标集）。优先级 force > pin > sticky > 引擎。与 `routing` 字段（route_policy
  层的 band/latch/selector/fallback）**正交**：`schedule` 记录调度器给出的基础
  顺序，`routing` 记录策略层在其上的重排。`/debug/route` 预览同源带出
  `schedule_source`。词表常量权威在 `internal/runtime`（`ScheduleSource*`），
  forward 层的 force 常量与 runtime 的等值由
  `TestScheduleSourceForceVocabulary` 钉住。

### server-side 会话状态（目标契约）

Claude Code server-side thread、Responses 加密 reasoning 项（`rs_*`）这类状态
绑定产生它的上游账号。当前行为：session sticky 把会话粘在同一账号（正常路径
连续性已保证）；粘滞目标中途熔断/限频时照常 failover，跨账号的加密 reasoning 项
在新账号上无法解密，由上游错误（通常 400）浮现并进入正常失败分类。目标契约
（随 prompt-cache 亲和落地）：

1. 请求携带 `rs_*` 项时，把产生它的账号记为该会话的粘滞目标并强制粘回——
   跨账号解密失败是确定性失败，不应消耗 failover 链；
2. 无法粘回（目标熔断）时返回可识别错误让客户端整轮重发（Bifrost
   `thread_unsupported_request` 语义），不得静默失败；
3. 不得为兼容而静默丢弃/改写加密 reasoning 项。

## 错误翻译协议

（决策 3）上游失败应答的**含义**只在一处判定，**措辞**各归其主（2026-12-07 用户裁定：provider 特定的错误
处理不进公共层，公共层只留共同语义和抽象；决策 74）。
例：429 的冷却与放开是公共逻辑；step-plan 用 402 `insufficient_credit` 表达同一件事，由 step-plan
的翻译器把它翻成限频，公共层照常冷却、failover、放开。

- **公共语义**（`internal/provider/error_translator.go`）：`provider.Fault` 说上游应答「是什么」——
  `rate_limited`、`account_denied`、`model_denied`、`context_overflow`、`unsupported_param`、
  `developer_role`、`thinking_adaptive`、`content_refusal`、`gateway_refused`；`provider.Translation`
  带它的限定：`Limit`（`transient`/`quota`/`daily`/`concurrency`）、`ConcurrencyLimit`、`ResetAt`、
  `Param`、`Denial`（`auth`/`account-disabled`/`plan-inactive`）。每个语义的策略只写一遍（下文
  各节）：冷却、failover、熔断、模型锁、学习重试都是公共层的事。
- **厂商翻译器**（可选接口 `provider.ErrorTranslator`）：
  `TranslateError(provider.UpstreamReply) (Translation, bool)` 把**本厂商**的错误方言翻成公共语义，
  `ok=false` 即「不是我的证据」。它是零大小的可嵌入 struct（`provider.StepPlanErrorTranslator`），
  由该厂商的 provider 嵌入——与 `anthropicMessagesProbe` 同一手法；措辞的出处、边界与优先级由该
  厂商自己的测试钉住（`internal/provider/AGENTS.md`）。
- **唯一入口** `provider.ClassifyFailure(impl, reply)`：先问厂商翻译器，不被认领的应答再交给
  不点名任何厂商的公共规则 `commonFailure`（状态语义 + 公共词表）。转发执行器（`internal/forward`）
  与模型协议探测（`internal/probe/leg_semantics.go`）都只经此入口分类。限频的 horizon 由
  `provider.DecideRateLimit` 按 translation 计算（见「429 分类」）。
- **先读完错误体再判定**：执行器对每个 ≥400 的应答都有界地读错误体（429/5xx 8 KiB，其余 64 KiB）
  后才分类——一句话的含义不取决于它搭的是哪个状态码；原样提交的状态体经回放保持完整。
- **一个应答一个语义**：翻译器先于公共规则；公共规则内部多条命中时依次取先（限频 → 上下文
  溢出 → 模型拒绝 → 账号停用 → 网关拒绝 → 请求形状课程 → 5xx 内容拒绝）。
- **收窄是有意的**：一句厂商措辞只在它的厂商身上生效；同一份字节出现在不翻译的 provider 上就是
  一个普通应答（step-plan 的 402 `insufficient_credit` 在别的 provider 上原样 402 提交）。往公共
  层加厂商措辞前先问——已有先例不等于方向认可（`docs/engineering/pitfalls.md` 条目 50）。
- **已有特例逐个迁移**：step-plan 先行，其余按出处逐厂商一个提交。

### 公共词表

公共规则读措辞的地方只有规则文件里的表和正则：`internal/provider` 的 `rate_limit.go`、`failure.go`
与网关拒绝文件 `internal/provider/gateway_refusal.go`。它们是**白名单**：一条措辞只有在仓内没有厂商
对它有记录在案的出处时才留在公共层；出处查到即迁走。**白名单只能减少，不能增加**（2026-12-07
复核时定）：新的上游措辞写进该厂商的翻译器，不写进公共层。守卫
（`internal/archtest/architecture_error_vocabulary_contract_test.go`）：

- `TestCommonVocabularyIsAFrozenAllowlist`：逐条冻结下面的表——规则文件里每张表、每个正则与守卫里的
  清单逐条相等；新增条目、改写条目、新增一张表均红。删条目必须同一次改动里同步删守卫的清单。
- `TestCommonFailureVocabularyNamesNoVendor`：规则文件（`classify.go`、`rate_limit.go`、
  `failure.go`、协议文件 `error_translator.go`、网关拒绝 `gateway_refusal.go`，注释在内）不出现
  任何厂商名。
- `TestVendorErrorTranslatorsAreWired`：`TranslateError` 只在 `internal/provider` 声明，每个
  `<Vendor>ErrorTranslator` 恰好被一个 provider 嵌入，文件名 `<vendor>_errors.go` 的厂商名在守卫
  的厂商清单里。

守卫的边界：它管的是规则文件里的表和正则。把措辞直接写进别的
文件的函数体（例如 `executor.go` 里一句 `bytes.Contains(body, …)`）不在守卫范围内，靠评审和
`docs/engineering/pitfalls.md` 条目 50。

分类口径：「标准」= HTTP 状态语义、`Retry-After`、OpenAI/Anthropic 文档化的错误码；「协议族约定」=
OpenAI/Anthropic 兼容方言的通用句式（reset hint、unsupported parameter、JSON-path 等）；「厂商」=
为该厂商引入或记录在案的方言；「来源未明」= 仓内无厂商证据，或多厂商共用的白话——查到出处再迁。

#### 厂商方言（已迁回各自的翻译器）

| 措辞 | 厂商（出处） | 翻译结果 |
|---|---|---|
| 402 `type: insufficient_credit` / message `no left credit` | step-plan（2026-12-07 事故形态，`docs/backend-contracts.md` StepFun） | `StepPlanErrorTranslator` → 限频（quota） |
| 402 `type` / `code` = `quota_exceeded` | step-plan（`docs/backend-contracts.md` StepFun 的 402 形态） | `StepPlanErrorTranslator` → 限频（quota）；方言内配额佐证优先于下面的订阅陈述 |
| 400 message `no active step plan subscription` | step-plan（40f923e4） | `StepPlanErrorTranslator` → 账号拒绝（plan-inactive） |
| 429 `concurrency reached, current: N, limit: M` | step-plan（eda1a836） | `StepPlanErrorTranslator` → 限频（并发，上限 M） |
| 451 `type: censorship_blocked` / `content you provided or machine outputted is blocked` | step-plan（2026-12-14/15 线上实测，`docs/backend-contracts.md` StepFun） | `StepPlanErrorTranslator` → 内容拒绝（`content_refusal`）；有下一候选时无责 failover，末候选原样 451 |
| budget 状态（429/402/403）+ message `no available budget`（线录形态：402 `retcode 40200`） | aqp（compass 网关，ddbcd7d9） | `AqpErrorTranslator` → 限频（quota） |
| 429 + message 含 `429005` / `reduce the request frequency` | aqp（2026-12-15 线上实测，`docs/backend-contracts.md` compass） | `AqpErrorTranslator` → 显式瞬时限频（`transient`）；跳过在途并发推断，直接按 `rate_limit_backoff` 冷却 |
| 400/403 + message `Model not supported by this endpoint`（线录形态带 `retcode 40403`，翻译器不读 retcode） | aqp（215bc282，shopee 账号实测） | `AqpErrorTranslator` → 模型拒绝 |
| 400 `thinking.type.enabled` … `Use thinking.type.adaptive` | aqp（3588991b，shopee 账号的 claude 网关） | `AqpErrorTranslator` → 学习课程 `thinking_adaptive` |
| 402 `error.metadata.limit_source`、`Not enough credits` | openrouter（7669291f） | `OpenRouterErrorTranslator` → 限频（quota） |
| 403 message `5-hour usage limit` | kimi-code（b609dbfc） | `KimiCodeErrorTranslator` → 限频（quota） |
| 400/422 `role 'developer' is not a valid role` | kimi-code（3588991b） | `KimiCodeErrorTranslator` → 学习课程 `developer_role` |
| 400/422 `invalid value: \`developer\`` | volcengine（3588991b；该 body 同时符合公共 JSON-path 语法） | `VolcengineErrorTranslator` → 学习课程 `developer_role` |
| 400/422 `unknown variant \`developer\`` | deepseek（3588991b、d71830f3） | `DeepSeekErrorTranslator` → 学习课程 `developer_role` |
| 402 message `Insufficient Balance`、402 `余额不足` | deepseek（`internal/cli` 的 402 夹具；决策 66 记的瞬时 402，只记了措辞和状态码） | `DeepSeekErrorTranslator` → 限频（quota） |
| 400 `角色信息不正确` | zhipu（3588991b） | `ZhipuErrorTranslator` → 学习课程 `developer_role` |
| 429 code 1113 `余额不足或无可用资源包` | zhipu（线录夹具 `testdata/wire/chat_zhipu.err`） | `ZhipuErrorTranslator` → 限频（quota） |
| 429 message `Allocated quota exceeded` | qwen-plan（`docs/backend-contracts.md` 千问） | `QwenPlanErrorTranslator` → 限频（quota） |
| 400/403 `api_usage_error: Unknown model` | typesafe（`docs/backend-contracts.md` TypeSafe；状态码未记录，按模型拒绝的 400/403 认） | `TypeSafeErrorTranslator` → 模型拒绝 |

各家翻译器各认各的，不因此回到公共层。走 `budgetWording` 的三家（deepseek / zhipu / qwen-plan）只读错误信封自己的 message
（budget 状态 429/402/403 上的 `error.message` / 顶层 `message`），嵌套字段、别的字段名、非 JSON 的
body 都不算证据；专属字段的方言以各家翻译器为准（step-plan 的 `type`/`code`、openrouter 的
`error.metadata.limit_source`、typesafe 的松散文本）。

收窄的代价对所有行一致：没有翻译器的 provider 回出表里的某句话时，公共层不再认它——429 仍是瞬时
限频（60s，无配额冷却），402/403 与 400 原样提交。需要时给那一家写翻译器，证据用该厂商自己的线录。

#### 留在公共层的词表（冻结）

| 表 / 正则 | 条目 | 分类 | 备注 |
|---|---|---|---|
| `dailyQuotaMarkers` | today's quota、todays quota、daily quota、daily limit、per-day、per day quota、每日限额、每日额度、日配额、今日额度 | 来源未明 | 05be7372 三分类时整批引入，无任何厂商夹具 |
| `quotaExhaustedMarkers` | `insufficient_quota`、`exceeded your current quota` | 标准（OpenAI） | |
| | `insufficient quota`、`quota exhausted`、`quota_exhausted`、`credit balance`、`balance not enough` | 来源未明 | 初始批次即有的白话配额措辞，仓内没有厂商夹具 |
| | `额度不足`、`配额不足`、`套餐额度`、`配额已用完`、`额度已用完` | 来源未明 | 同上（中文白话配额措辞） |
| `retryAfterRe`、`resetInRe`、`resetInWordsRe`、`rfc3339KeyedRe` | `retry after N unit`、`reset in …`、reset/retry 关键词邻近的 RFC3339 | 协议族约定（reset hint 语法） | 05be7372 |
| `cnResetHintRe` | 中文 `N 秒/分钟/小时/天 后重试` | 协议族约定 | cb0e2fef，GLM/Qwen/Kimi 的实测形态 |
| `contextOverflowMarkers` | `context_length_exceeded`、`prompt is too long` | 标准（OpenAI / Anthropic 文档化） | |
| | `maximum context length`、`context length`、`reduce the length` | 协议族约定 | OpenAI 方言句式，deepseek/zhipu 沿用 |
| | `context window`、`too many tokens` | 来源未明 | |
| `modelDeniedMarkers`、`missingModel` | model not found、model_not_found、model does not exist、no such model、model is not available、model unavailable、do not have access to model、not have access to the model、no access to model、not entitled to access model、invalid model、模型不存在、模型已下线、模型不可用、无权限访问模型、没有该模型的访问权限；`model 'x' does not exist` | 来源未明 | 05be7372 整批 |
| unsupported-parameter 家族（五个正则） | `Unsupported/Unknown/Unrecognized parameter`、`X is not supported`、`"param":"x"` | 协议族约定（请求形状语法） | 05be7372；codex（`{"detail":"Unsupported parameter: …"}`）与 compass 文档在案 |
| `unsupportedWords` | `unsupported` | 协议族约定 | `ParseUnsupportedParam` 宽松形状的门控（body 含该词且带 `"param"`）；原是函数体里的内联字面量，守卫看不到，2026-12-07 改成表 |
| `developerRolePathRe` | `messages.role … developer` | 协议族约定（JSON-path 语法） | 3588991b |
| `accountDisabledCodes` | `error.code` = account_disabled / account_deactivated / account_suspended | 来源未明 | 215bc282，无厂商夹具；原写在 `switch` 分支里，守卫看不到，2026-12-07 改成表 |
| `contentRefusalMarkers` | content policy、content_policy、content filter、content_filter、content filtering、content moderation、safety system、output blocked、blocked by content、response protection、flagged as sensitive、内容安全、内容审核、敏感内容、安全策略、不符合相关法律法规 | 来源未明 | f78f2f4c；safety system、response protection 是 OpenAI 产品用语（经任意 OpenAI 方言腿到达，仓内无 provider 实测记录，故留在公共表）；中文五条分组归 GLM/Qwen/Kimi、逐条未明 |
| `htmlPrefixes`、`htmlTitleRE` | HTML 文档前缀与 `<title>` | 协议族约定 | 2xx-HTML 伪成功判定，与厂商无关 |
| `nginxForbidden`、`gatewayBanner`、`gatewayRefusalMarkers` | nginx/openresty/tengine 系 403 页面、`<title>403 Forbidden</title>`、`http 403` | 协议族约定（边缘网关页，与厂商无关） | `provider.GatewayRefused` / `GatewayRefusalText`；Cloudflare 挑战按 `Cf-Mitigated` 头判定，头名与值列在守卫的协议记号清单里 |

2026-12-07 复核：上表每一行都追过首引入提交（`git log -S`，含打平前的路径）。能确定出处的六组已迁到
上上表（`insufficient balance`、`account balance`、`余额不足`、`quota exceeded`、`quota_exceeded`、
`unknown model`）。其余条目的首引入提交都是不带厂商归属的通用批次（05be7372、86d45ee4、ec421ef4、
f78f2f4c、215bc282、3588991b），仓内没有哪一家 provider 的线录或文档单独认领——`safety system` 与
`response protection` 是 OpenAI 产品用语，中文内容拒绝五条只到 GLM/Qwen/Kimi 分组。

相邻但不在本协议范围的一处同类表：`internal/runtime/wirecap/policy.go` 的能力探测词表
（`modelRejectionPhrases` 等，含 aqp 网关、OpenCode Go、zhipu 套餐权限的措辞）——语义是「这条腿是否
服务该模型」而非失败分类，是否同样接到翻译器上待裁决。

## 429 分类

429 分为（决策 5：daily/quota 用长冷却，body reset hint 始终优先；`freeze`/`unfreeze` 的人工开关见 `runtime-state.md`「Freeze」「Unfreeze」）：

| kind | 含义 | 无明确 reset 时的默认值 |
|---|---|---|
| `transient` | 请求速率或短期 token rate | `rate_limit_backoff`，默认 60s |
| `quota` | 账号余额、套餐或总配额耗尽 | `quota_cooldown`，默认 1h |
| `daily` | 当日配额耗尽 | 本地时间下一日 00:00 |
| `concurrency` | 账号的同时在途请求上限已满（step-plan `concurrency reached, current: 11, limit: 10`；另一形态是厂商翻译器给出并发语义但未带数字，或派发时账号上另有在途请求——上限按在途数推断） | 不冷却——空位在一个请求完成时释放，没有时间 horizon；例外：落在已声明上限之下的并发拒绝短暂停派（决策 83，见「并发上限（在途门禁）」） |

冷却时间采用顺序：

1. body reset hint；
2. `Retry-After`；
3. 分类默认值。

没有配额/日限证据的 429 再按并发证据细分，优先级从高到低：

1. 上游明说并发上限（厂商翻译器读出 `ConcurrencyLimit`——step-plan 的 `concurrency reached, current: 11, limit: 10`）→ `concurrency`，上限取 N；
2. body 带重置提示，或响应带可用的 `Retry-After` → 该 horizon 照旧：给自己标注了日期的限制是
   时间窗，与当时还有多少在途无关；
3. 派发时该账号另有在途请求 → `concurrency`，按在途数推断上限；
4. 账号上只有它自己 → `transient`：没有同伴的 429 是限速、套餐窗口或别的消费者，不是并发。

body hint 支持 `retry after N s/m/h/d`、`reset after 2h5m`、`Resets in 164h`（`days?|d|hours?|minutes?|seconds?` 等单位）、reset/retry 关键词邻近的 RFC3339，以及中文
`N 秒/分钟/小时/天 后重试/重置/再试`（`cnResetHintRe`，`个` 可选插入、动词词族收尾——GLM/Qwen/Kimi
的 429/配额 body 实测形态；无数字的「请稍后重试」仍非 hint）。上限 7 天；duration 在乘法前必须 clamp，防止溢出。

限频的判定分两半，都在 `internal/provider`：

- `ClassifyFailure`（唯一分类入口，「错误翻译协议」）：厂商翻译器先把应答翻成公共语义；不被认领的
  429 由公共词表读出 kind（daily → quota → transient 默认）。
- `DecideRateLimit(translation, reply, now, quotaCooldown, rateBackoff, inflight)`：kind 取自 translation，未带时才读
  body；horizon 依次取 translation 声明的 `ResetAt`、body reset hint、`Retry-After`、kind 的调度默认值。
  仅当限频类型未由厂商翻译器显式标为 `LimitTransient` 且响应无时间提示、派发时账号另有在途请求（`inflight >= 1`）时，才归为推断型 `concurrency`；厂商翻译器已明确归类为频率限速（`LimitTransient`，如 aqp `429005`）的 429 保持时间冷却，不被降成并发上限。

被翻译成 `rate_limited` 的非 429 应答（厂商翻译器，或 402/403 + 公共词表佐证）走同一策略并记
`RecordRateLimit` + failover——否则路由继续把流量派进已耗尽的账号，把拒绝原样提交给客户端
（kimi-code 的 403 五小时套餐窗口、aqp 的 402、step-plan 的 402 都曾如此）。

`forward.Executor` 恰好分类一次并把自己的在途数交给决策（模型协议探测也经同一入口分类，但不做限频记账）：丢掉在途视角就丢掉了推断未明说上限的唯一证据。预计算的 `RateLimitDecision` 交给 runtime adapter
（并发型交给 `RecordConcurrencyLimit`，其余交给 `RecordRateLimit`）；组合根不得有 `classify429`、
`parseResetHint`、`hintDuration`、`hasTimeHint`、`parseTimedRateLimit`、`commonFailure`、
`ClassifyFailure` 或 `DecideRateLimit` 的副本；`TranslateError` 只在入口内被问到。旧的状态键入口
（`ParseRateLimit`、`ParseRateLimitFor`、`ParseQuotaDenied`）已退役。

同一 provider 收到多个 429 时，只采用更晚的 horizon；`rateLimitKind` 必须跟随胜出的 horizon，短冷却不能覆盖既有长冷却的 kind。

### 冷却被配额测量推翻

429 冷却是预算恢复时间的**预测**（reset hint / Retry-After / 分类默认），周期配额 poll 是**测量**；测量与预测矛盾时预测必须让位。`Manager.QuotaRecoveredClearCooldown`（由周期 `PollAll` 与手动 `PollOne`（Web UI 的 Refresh usage）提交快照后调用）：快照满足正面预算证据（`Err` 为空、`BillingPlan`、在新鲜度窗口内（距上次成功同步，见 `runtime-state.md`）、**每个**窗口 `RemainingPct > 0`、且上游没有显式拒绝——`Allowed` 不是 `false`，决策 77）时，清除该 provider 的 `rateLimitedUntil`（任意 kind——zhipu 的 429 文案「并发限制/余额不足」无法可靠分类，实际配额耗尽也会归为 transient（有同伴在途时会被当成并发证据，见「并发上限（在途门禁）」）；transient 默认 backoff 很短，真 RPS 限速被清后代价只是一次重新学习的 429）。不碰 `frozen`（operator 冻结）与 `circuitOpenUntil`（失败计数熔断）——它们是与预算无关的独立信号。缺失证明不是恢复证明：stale/errored/非 plan 快照一律不清；上游显式 `Allowed=false` 更是**反面**的恢复证据——窗口仍显示有余量也一样，上游实测的是「现在不允许调用」，429 预测必须保留（`Allowed=true` 仍须每个窗口有余量，true 从不覆盖耗尽的窗口；`Allowed=nil` 保持只看窗口的原规则。被拒的快照是一次成功同步——提交、落盘、不记 syncErr——只是清不动冷却：`TestQuotaRecoveryRequiresExplicitAllowedWhenReported`、`TestAllowedVerdictDoesNotProveRecoveryWithExhaustedWindow`、`TestQuotaTrackerPollAllKeepsCooldownForExplicitlyDeniedAccount`）。429 触发的 `RefreshOne` **不**参与清除，避免 RPS 限速与配额刷新互搏。

## 并发上限（在途门禁）

账号的同时在途请求数由 `runtime.Manager` 记账（`manager_concurrency.go`）：执行器在派发前
`TakeInflightSlot` 占位，`Execute` 返回时由 defer `ReleaseInflightSlot` 释放——流结束、失败、
客户端离开，panic 也算。一次 `Execute` 算一个在途，其内部的 401 刷新、参数改写重试不重复占位。占位不按 generation 门控：在途是进程事实，不管请求捕获的是哪一代。

**饱和 = 上限已知且在途数已达上限**，按可用性状态处理：

- 调度器（`DecideOrder` 的 `targetAvailable`、`TargetHealthy`、`HasRecoveredUntried`）把饱和账号
  当作不可用——与限频、熔断走同一处过滤，请求不耗一次上游往返；
- 执行器在半开探针门禁之前原子占位，占不到即 `OutcomeSkipped`
  （`skipped (concurrency saturated); trying next`，attempt 行以合成 502 + 原因落档）——
  这是调度与派发之间被别的请求占满的兜底；被拒绝的占位照样释放，但释放时报告「无判词」
  （它没有接触上游，见下文「上限怎么来」）；
- pin（代码里的 `force` 标志）是硬选择：派发不受门禁拦截——账号饱和也照常派发、不改道，
  但仍占位（调度器里 pin 本来就绕过可用性过滤）。「不等待」只说的是派发之前：被 pin 的
  那一跳失败后，请求与其余请求走同一条等待重试（冷却等待 ≤2 轮；等空位按时间预算，见下文），
  醒来后仍派给被 pin 的账号——pin 的排他性管「去哪里」，不管「是否重试」；
  `x-mp-force-provider`（replay）与它「不绕过熔断」一致，不绕过本门禁，并且不参与等待重试；
- MCP 网关选账号（`AccountHealthy`）不看并发饱和：工具调用是另一份上游预算。

**上限怎么来**（`NoteConcurrencyLimit`；任何并发型 429 都清零上调 streak）：

| 证据 | 效果 |
|---|---|
| 上游明说 `limit: N` | 上限 = N 且 `stated`：这是事实，只被另一句不同的明说更正，推断既不下调也不上调 |
| 未明说，派发时该账号另有 K（≥1）个在途 | 推断上限降到 K（只降不升） |
| 未明说，派发时没有其他在途 | 不是并发证据，沿用 transient 冷却 |

推断出的上限会被持续**往上探**：连续 20 次「满载成功」（该请求占位时账号已有 ≥ 上限−1 个在途）
后上限 +1；低占用时的成功既不计入也不打断；上限封顶 64。取 20 是因为探测要在上限处足够稀疏——429 率 10% 时八次探测只有一次能连过 20——又能在一两分钟满载内爬回。
**只有上游判词才动 streak**。释放占位时带一个结局（`runtime.InflightOutcome`）：
派发后未获 2xx（任何非 2xx 应答、传输错误）与并发型 429 清零；**没有判词的占位**——派发前
被门禁拒绝（并发门禁或半开探针门禁，含发送前的本地构造/鉴权失败）与调用方取消（客户端
断开、判定预算到期）——既不计入也不清零。理由：每次空位释放都会唤醒该账号上所有排队的
请求一起抢，调度器不预留，落选者必被派发前门禁拒绝一次；把拒绝当失败，排队深度 ≥2 时
streak 每次释放都清零，「持续上探」恰好只在账号过载、最需要它的时候失效
（`internal/forward` 的 `TestServeLostSlotRaceReleasesNoVerdict` 用闸门屏障把这一形态固定成确定性用例）。
并发型 429 **不**记时间冷却（账号已有的更长冷却保持不变）。依据是 11-22 起的请求日志：
step-plan 两个账号的 429 率在在途数达到文案上限时从 0–2% 跳到 40–44%；zcode（1302，无数字）
的 429 率随在途数平滑上升（4→3%、5→10%、6→20%、9→45%），推断上限会稳定在 5–6。

**曾否决**（决策 53）：执行器内原地排队——有空闲兄弟账号时也要先等，等待与换目标的语义缠绕；只把并发型 429 改成短冷却——饱和时探针变多，且不解决派发侧的浪费；并发型 429 同时记时间冷却——与「只采用更晚的 horizon」互相遮蔽，且无必要。

**落在已声明上限之下的并发拒绝**（决策 83，2026-12-15，12-14 日检）：门禁放行的请求（占位时在途数
低于上限）仍被上游以并发为由拒绝，而 `NoteConcurrencyLimit` 报告上限没变——说明上游数着的请求比
账本多：账本已经释放的一条请求在上游还在跑（客户端断开、部署强关）。12-14 17:49:50 的形态：aqp
整批断流后约 30 笔 failover 到两个满载的 step-plan 账号并停驻等空位，客户端随后逐个断开，每次断开
腾出的空位都让下一个等位者吃到 `concurrency reached, current: 13, limit: 12`。此时：

- 账号**停派**一段有界时间（`NoteConcurrencyRefusal`）：落在账号普通的限频冷却上，所以调度器把它
  剔出候选、等待层读到的是一个可等的 horizon。时长是 `retry_wait/40`，同一账号连续被拒逐次翻倍，
  封顶 `retry_wait/5`（默认 10s → 250ms、500ms、1s、2s、2s…）；上游放行一次（结局
  `InflightSucceeded`）或上限被更正就清零重计。不停派：占位时已到达上限（pin 的越界派发，意料
  之中）、上限是推断的（那次拒绝按上表把上限降下来）、`retry_wait: "0"`、过期 generation。与决策
  53 不冲突——53 否决的是「饱和时靠冷却挡探针」，而这里门禁本来就没挡住：不停派的话每个幻影空位
  都要再耗一次上游往返（12-14 那 600ms 里 14 次，间隔约 70ms）。
- 这一轮**不计重试轮次**：并发拒绝是容量，不是账号失败，与门禁的 `skipped (concurrency saturated)`
  同类。腿行与 `failed (status 429); trying next` 照写（证据不能少），但一个「只遇到并发拒绝、没有
  真实失败」的 pass 把轮次还回去；pin 保留原来的两轮预算。约束它的是等空位的时间预算
  （`2 × retry_wait`，自并发拒绝打开的第一次等待起算，之后的等待按剩余预算截断），预算用尽才
  终局，状态按跨轮失败类别（只遇过并发拒绝 → 429 + `Retry-After`）。

回归：`internal/app` 的 `TestForward_ConcurrencyRefusalUnderLearnedCapWaitsForTheUpstream`（客户端
断开后账本放槽、上游仍计数：请求等到真有空位才被放行）与
`TestForward_CapacityRefusalsKeepWaitingUntilTheSlotBudget`（幻影不消散：按递增间隔探测，预算用尽
才 429）；`internal/forward` 的 `TestServeConcurrencyRefusalsSpendNoRetryRound`、
`TestServeCapacityRefusalsAreBoundedByTheSlotBudget`；`internal/runtime` 的
`TestNoteConcurrencyRefusalHoldsDispatchUnderStatedCap`。

**全部候选饱和**（决策 53；预算改按时间计是 2026-12-10 的修订，12-09 日检）：`SlotWaitTargets`
报告出「仅因并发占满而不可用」的目标时，`routing.DecideFailure` 返回带 `WaitForSlot` 的
`FailureWait`——forward 等空位（`WaitInflightSlot`：任一目标有请求完成即唤醒，其它账号的
完成只会让等待者复核后继续等；单次停驻上限 `retry_wait`），期间客户端断开按 499 收尾。
**等空位按时间预算**：一个请求的等空位停驻加起来最多 `2 × retry_wait`，自它第一次停驻起算
（`Services.Now` 是这段预算的时钟）。此前数的是轮次——被唤醒后没抢到空位也算一轮，抢输两次
就终局；现在没抢到空位的那一轮不算轮次、不写请求日志行也不打 serve.log 行，醒来后真正派发
并失败的那一轮才照旧计入 ≤2 轮（与冷却等待共用同一个计数；派发后被上游以并发为由拒绝的那一轮
也不计，决策 83）。预算用尽仍无位则 429 +
`Retry-After: 1`（不是 `rate_limit_backoff`：空位在一个请求的生命周期内就会腾出）。
`retry_wait: "0"` 同样关闭该等待。等待仍是有界的「静默重试」而不是队列：唤醒是广播，
抢到空位的只有一个请求，其余停驻到预算用尽——并发排队的请求多于空位时，多出来的会在
`2 × retry_wait` 内收到 429，由客户端按 `Retry-After` 重试。

**链首已试失败、其余候选饱和**（2026-12-07，决策 75）：等空位不要求全链都不可用。链首
（凡仍健康的目标）本 pass 已试且失败、熔断未开，按健康读它「可用」，于是 `AllDown` 为假，
全down 规则不触发——但此刻没有任何「可用且未试」的目标（那属于零等待重排的 TOCTOU
情形），一个仅因并发占满而不可用的兄弟就是请求剩下的入口：同样等空位（同一 `retry_wait`
与上面的时间预算），醒来后的那一轮只去拿在等的空位（见取舍）。等待只停在 `SlotWaitTargets`
报出的那些目标上：已失败的那个有空位，留在等待集合里会让 `WaitInflightSlot` 立刻返回、把时间
预算空转掉；全down 时
每个目标都被阻塞，仍按整个候选集合等待（冷却到期的恢复也能在唤醒时被复核）。预算用尽
仍无位：出现过硬失败回 502，否则同上 429。**带回的边界**：只限本请求本来可用的目标——pin 之外的不算（pin 的收窄不是可用性）、须通过与 `ApplyWithProfile` 同一个适配谓词（`routing.Planner.FittingTargets`）、带 grades 的 route_policy 不带回、context overflow 替换链后清空；被 request-aware 过滤的目标照旧不参与。兄弟不可用是排链那一刻的状态：一个跑了 100–180 秒的 pass 不能停在链对兄弟的旧视图上，兄弟中途腾出空位即零等待重排。
**取舍（2026-12-10 改，12-09 日检）**：醒来后的那一轮不回头重试停驻之前刚失败的目标——它们对等待层仍算「已试」（否则按「恢复的未试目标」零等待重排，整轮原样再来）。此前是醒来后按调度顺序重排、链首再被试一次；12-09 19:08 换 key 卡住时这把 13 笔请求送进终态 502：每笔 3 个 pass，链首 aqp 重试 3 次、兄弟两次被门禁拒绝，链首失败后 1–2 秒就抢输完两轮。代价：等空位期间（最多 `2 × retry_wait`）链首即使恢复也不在本请求内再被试，请求靠空位和期间新变得可调度的目标；预算用尽回 502，由客户端重试，新请求照常从链首开始。全down 的等待不受影响——它停在整组候选上，链首也在其中。

**生命周期**：在途计数跨 reload 保留；`ReplaceGeneration` 按存活账号剪枝（存活账号保留上限与
在途请求，被移除账号的在途请求释放时落到空处）；`unfreeze` / `POST /api/health/reset` 清除学到的
上限（明说与推断都清）但不动在途计数；清除上限与 reload 移除账号都会唤醒正在等空位的请求；
不持久化，重启后由第一个并发型 429 重新学。

运行日志（转发执行器路径）：学上限只在值变化时打一行——`429 states a concurrency limit of N — dispatch capped`
或 `429 with K other request(s) in flight — concurrency cap lowered to K`——上调一行
`concurrency cap raised to N — full-occupancy successes probe upward`；并发拒绝落在已声明的
上限之下时一行 `429 refused a request under the stated concurrency limit N (K other request(s) in
flight) — the upstream still counts a request the ledger released; dispatch held <时长>`（每次停派
一行）；等待一行
`every target is at its concurrency limit — waiting up to <等待上限> for a slot`
（全down），或一行 `the tried target(s) failed and every remaining target is at its
concurrency limit — waiting up to <等待上限> for a slot`（链首已试失败、其余候选饱和）——等待上限
是 `min(retry_wait, 剩余时间预算)`；没抢到空位后的再次停驻只打 Debug
`still no slot for the request — waiting up to <等待上限> more`，抢输的那一轮没有别的行。
每个账号的在途数与上限经 `/api/status` 的 health 条目暴露（`inflight`、`concurrency_cap`、
`concurrency_cap_stated`，见 `docs/web-api.md`）。

## 模型级失败

（决策 3）`modelLocks` 的 key 是 `(provider, model)`，避免一个模型的问题污染同账号的其他模型。

会记录模型锁的情况：

- 任意 404——proxy 只转发已知 LLM 路径，404 表示模型或上游路径不可用（决策 2）；
- 400/403 且 `provider.IsModelDenied` 保守命中（措辞表 `modelDeniedMarkers` 与
  `missingModel`：`does not exist` 只在 `model <名字> does not exist` 形态下算，其余同名措辞是普通 4xx），
  或厂商翻译器译出的 `FaultModelDenied`（如 aqp 的 `Model not supported by this endpoint`，
  见「错误翻译协议」）；
- `Content-Length: 0` 的成功响应——空成功按模型失败处理：LLM 端点没有合法的空成功响应，部分逆向网关会在过载时返回空 200（决策 1）；
- 流式成功响应在 clean EOF、上游零字节（首个 `data:` 行前就结束）且客户端仍连接时；零字节按上游字节计，客户端此时收到的代理合成错误终帧不算应答内容（`docs/architecture/protocol-conversion.md`「同协议透传同样 fail-closed」，决策 72）。

客户端断开、写错误、上游 read error 都不得学习为空响应。最后一个 target 的 404、模型拒绝的 400/403 仍原样 commit 给客户端，但模型锁继续记录，供后续请求跳过——保留真实的 404/400 状态与错误信息，而不是统一改写成 502；跨协议时只把错误 envelope 翻译为客户端协议，学到的模型锁照旧（决策 7）。

## 上游伪成功（2xx HTML）

中转网关在凭据过期或被 WAF 拦截时答「200 + HTML 登录页/挑战页」——把它当成功流出，
客户端拿到的是一段 markup 而不是 JSON/SSE。`provider.IsFakeAPIReply` 判定后按 502 语义
处理：走 failover、计入 provider 级熔断（`RecordFailure` + failure metric），永不 commit、
永不下沉到模型锁。两条判定臂都不得破坏 pre-commit 语义，并且都在返回前关闭上游 body
（这个 return 跳过了 commit 路径上唯一的关闭点，不关即钉住连接与读循环）：

- **Content-Type `text/html`**：仅凭响应头判定，对流式调用方完全不读 body（慢 TTFT 流的
  SSE keepalive 契约不受影响）；非流式调用方额外 peek 2KiB，只为提取 `<title>` 进诊断；
- **文档前缀 peek**（`<!doctype`/`<html`/`<head`/`<body`/`<title`/`<script>`，大小写不敏感）：
  单次有界读 ≤64B 并原样回放（`peekHead`），**只对非流式调用方**执行——流式调用方在首字节
  前的任何阻塞读都会吃掉心跳窗口（keepalive 用例钉住）。声明 JSON 却以 HTML 开头的 body 也
  被此臂捕获。

attempt 腿的诊断只带状态与页面标题（`upstream answered <status> with an HTML page: <title>`），
不落页面原文；流式调用方不读 body、没有标题，降级为 `html document`。

**普通转发的 403 归因**：先沿用配额耗尽和模型拒绝的分类。结构化错误的
`error.code` 为 `account_disabled`、`account_deactivated` 或 `account_suspended` 时，按当前
解析到的账号记录一次认证失败并 failover，熔断门槛同 401、同样不记 failure metric；**末候选
也不例外**——不透传账号错误，按全链失败回 502（单目标路由与 pin/force-provider 同此）。
**网关拒绝**——标准 nginx 系（nginx / openresty / tengine，整页文档结构精确匹配）403 文档或带
`Cf-Mitigated: challenge` 的拒绝响应（证据词表唯一权威 `provider.GatewayRefused`）——是网关/边缘的
安全策略在拒绝这条网络路径（2026-11-26：切换网络后 compass/aqp 被拦四小时），与凭据无关、与
账号故障无关：**不记凭据拒绝、不记 failure metric、不锁模型**。有下一候选就释放半开槽并换目标，
腿记录 403 和固定原因；最后一个候选保留原始 403。每次拒绝（末候选那次也算）给该账号的网关拒绝
连续计数加一（`runtime.RecordGatewayRefusal`，门槛 6，见上文熔断清单）：开路后请求在调度层就
不再考虑该账号，不再为它付一次失败腿——那四小时里 188 个请求共付了 479 条失败腿，因为此前
拒绝零记账、熔断永不开路。**取舍**（决策 56，用户裁定的两条约束：**不判成 token 的问题**、**要熔断**——否则路由到这些账号的请求每个都先付几条失败腿）：门槛取 6 而不是 failure 的 3，因为一条 WAF 规则可以只拒单个请求；恢复节奏取标准熔断的 10 分钟半开，而非 60 秒短冷却。这改写了 11-22 评审的「单次网关拒绝不累计账号或模型失败」：单次仍然什么都不计，持续拒绝则开路。**Auth 层的同一种拒绝**（aqp mint 的 403，错误文本带着同一张页面
的截断摘录——`provider.GatewayRefusalText`）同此：日志行是 `gateway refused at the auth layer`，
计拒绝、不计凭据；其它 auth 层失败保持原义（会话过期是操作者的事，由轮询路径报告）。**配额轮询
侧**（`runtime.CredentialErrClass` / 前端 `quotaErrKind`）读同一词表：带这张页面的同步错误不属于任何
凭据类——不出 Accounts 徽标、不出全局横幅、不提示重登（此前它因 `http 403` 被归为 `auth`）。
只有 HTML 类型、标题或笼统权限提示时沿用普通 4xx 语义。锁定测试：
`TestForward_Upstream403AttributionE2E`、`TestForward_GatewayRefusalStormOpensCircuit`
（`internal/app`）、`TestExecutor403FailureScope`、
`TestExecutorAuthLayerFailureKeepsObservedStatus`（`internal/forward`）、
`TestGatewayRefusedNginxFamilyDenialPage`、`TestGatewayRefusalText`（`internal/provider`）、
`TestRecordGatewayRefusal*`、`TestGatewayRefusalStreakIsItsOwnCounter`、
`TestCredentialAlertClassIgnoresGatewayRefusal`（`internal/runtime`）。

**订阅失效归因**（账号归因的文本形态，同样只接在普通执行器上）：错误 envelope 的
`error.message` 明说账号没有有效套餐订阅时（step-plan 的 `you have no active step plan
subscription`，实测形态是 HTTP 400、`type: request_params_invalid`、`content-type:
text/plain`——通用类型、无 `error.code`，配额冷却与账号停用两条判据都接不住），与账号停用
同一路径：记一次认证失败并 failover、不记 failure metric、**末候选也不例外**（502 终态，
单目标路由与 pin/force-provider 同此），腿带观测到的状态码与上游错误体原文。这句话是 step-plan
的方言：由 `provider.StepPlanErrorTranslator` 翻成 `account_denied`（`plan-inactive`），判据边界在
翻译器一侧（`TestStepPlanTranslateError`）：

- **只认 envelope 自身的 message**：同一句话出现在 body 的其它位置（如回显的请求内容）不算
  ——那是对请求的陈述，不是对账号的；
- **账号事实先于模型锁**：翻译器先于公共规则，判定排在 404/模型拒绝之前，不落 `(provider, model)`
  锁；同一体内带配额佐证（`quota_exceeded` / `insufficient_credit`）时翻译器给出的是限频，配额
  冷却仍然优先；
- **只看措辞不看状态码**：执行器对每个 ≥400 的应答都先（有界）读完错误体再判定，所以 4xx 上的
  这句话都归因（含此前不 peek 的 405 等）；401 恒记凭据拒绝、429 先进限频、5xx 先进熔断，这三类状态上
  不归因；
- 相邻语义不归因：套餐档位不含某个模型（`your active step plan subscription does not include
  model …`）是对模型的陈述，按普通 4xx 提交；
- **只在 step-plan 上生效**：同一份字节出现在别的 provider 上就是普通 4xx——收窄是协议的本意
  （见「错误翻译协议」）。

订阅失效没有可预期的恢复时刻，`quota_cooldown` 只是凭空造一个 horizon，所以走熔断 + 半开探针（订阅恢复后至多一个 `circuit_cooldown` 自动回归）而不是 `quota_cooldown`。代价是开路前先有 `circuit_threshold` 笔（且跨 `circuit_persist`）请求各多一跳 failover（请求本身成功）。其它 provider 的「无有效订阅」措辞待实测后再按证据扩展。触发时另打一行 Info（`body proves the account has no
active plan subscription — failing over (auth circuit)`），serve.log 单文件可答。锁定测试：
`TestExecutorLapsedPlanSubscriptionFailsOver`、`TestExecutorQuotaProofOutranksSubscriptionAttribution`、
`TestClassifyFailureVendorWordingIsTheVendorsOwn`（`internal/provider`）、
`TestStepPlanTranslateError`（`internal/provider`）与 `TestForward_LapsedPlanSubscriptionFailsOverE2E`
（`internal/app`）。

## 内容性拒绝不熔断

（决策 3）5xx body 证明是**内容性拒绝**（厂商安全过滤器/response protection/内容审核措辞，
`provider.IsContentRefusal`，保守多词匹配，中英双语）时，失败归属于**请求内容**而非
provider：照常 failover（换一家策略不同的 provider 可能可服务同一请求），但**不计熔断、
不计失败指标**、不触发任何冷却——账号本身是健康的。反面教训：把「unapproved channel」
误判为账号故障曾让 magpie 静默封禁全部账号 5 天。普通 500 错误页绝不许误分类（裸通用词
不进 marker 表）。marker 表另一面的取舍同样有意：个别中文 marker（「安全策略」）不带
上下文限定，网关/WAF 的 5xx 拦截页命中时也按内容拒绝处理——放弃的是该场景的熔断开路
保护（每次请求付全链 failover 延迟），换取的是绝不因请求级拒绝 bench 掉健康账号。
4xx 一般不在此例：内容无关的普通 4xx 走原样 commit 路径（无冷却无
failover），带证据的 403/400 另按配额、模型拒绝或账号归因（见上文各节）。例外是厂商翻译器明确翻成
`content_refusal` 的 4xx（如 step-plan 的 451 `censorship_blocked`）：同样归属于请求内容而非账号——
有下一候选时无责 failover（不记熔断、不记失败指标、不触发冷却），末候选原样 commit 上游 451 给客户端
（12-15 的 04:33:06、17:06:25、19:52:04 三笔都停在抽到它的首选候选上）。锁定测试 `internal/forward` 的
`TestExecutor451ContentRefusalFailsOverAndLastCommits`、`internal/provider` 的 `TestStepPlanTranslateError`，
`internal/app` 的 `TestForward_ContentRefusal451FailsOverE2E`（真实链路 + 请求日志腿；换掉厂商翻译器后
同一字节是普通 4xx）。

## 方言改写重试

两条无状态一次性方言改写重试（改写在 `internal/provider/failure.go`，措辞由各厂商的翻译器认领；只在本上游真的拒绝后才改写一次，不记忆/不持久化）：

- `developer_role`：chat 方言拒绝 OpenAI `developer` role——厂商措辞由各厂商的翻译器认领（volcengine `invalid value: \`developer\``、deepseek `unknown variant`——**400 与 422 两种拼写**、kimi-code `role 'developer' is not a valid role`、zhipu `角色信息不正确`），JSON-path 语法（`messages.role … developer`）留在公共规则 → 把 `messages[].role` 的 `developer` 改写为 `system` 后重试一次。
- `thinking_adaptive`：anthropic 方言拒绝 budget 式 thinking（aqp 的翻译器认领 compass 网关的 400 `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive"`）→ 把 `thinking` 改写为 `{"type":"adaptive"}` 后重试一次。

改写重试不占用 401 refresh 的 retry slot。匹配规则必须保守，不能根据裸的通用错误词锁模型或删除语义字段。

## 全冷却等待

`retry_wait` 默认 10s，`"0"` 关闭。`forward` 通过可重入的 `serveOnce` 执行完整调度和 failover：

- 仅当全部实际候选目标都处于冷却且最早恢复时间不超过预算时等待；全部候选都在并发上限上
  时等的是空位而非 horizon（事件驱动，见「并发上限（在途门禁）」）；链首已试失败、其余
  候选仅因并发占满而不可用时同样等空位，不要求全链都不可用；
- 最多整体重试两次；等空位不按这次数，按时间预算（`2 × retry_wait`，见「并发上限（在途门禁）」）；
  上游的并发拒绝同样不按这次数——账号按递增间隔短暂停派，请求只受同一时间预算约束（决策 83）；
- 重试轮共享首轮的 per-request 缓存：请求画像（rawProfile）按「每请求至多计算一次」缓存在 `serveState`；
- 已恢复但本轮未尝试的目标应零等待重新调度（配额已知不可用——ultimate=0 或显式拒绝——与被 skip 的目标**不算**已恢复）；
- `x-mp-force-provider` 和已断开的客户端不等待；
- 终局分类应基于跨轮实际失败类别：纯限频返回 429 和 `Retry-After`，出现硬失败返回 502。配额已知不可用（新鲜 plan 快照 ultimate 窗口余量==0 **或** 显式 `Allowed=false`，决策 77）按限频类参与分类——全不可用 route 终局 429，`Retry-After` 取窗口 reset 与快照失鲜边界的较早者（没有 ultimate 窗口的拒绝只等失鲜边界；零 ultimate 窗口与拒绝并存时仍由**第一个**零窗口的 reset 界定；详见 `runtime-state.md` 的 Sticky/availability 一节）。

### 等待层目标来源

等待层基于 `serveResult.effectiveTargets` —— `serveOnce` 实际考虑的目标集合（schedule 过滤冷却目标、request-aware 改道、context overflow 替换之后），而非原始 route targets。`forward` 用它计算 cooldown / Retry-After / TOCTOU；effective 为空（例如 schedule 因全部冷却而返回空）时回退到原始 targets。这避免「健康但被过滤的兄弟目标」让 `cooldownState` 误判仍有可用目标而跳过等待。

调度在排链时因不可用（健康、饱和、模型锁、配额耗尽）留下的兄弟目标由
`serveResult.schedulerDropped` 带回等待层（决策 75），cooldown / TOCTOU / 等空位共用这份集合：
它们不可用正是「排链那一刻」的状态，而等待层读到的是「失败那一刻」的状态——一个跑了数分钟的
pass 不能停在链对兄弟的旧视图上（12-07：兄弟早已腾出空位，仍被读成「无目标可试」）。带回的
只限本请求本来可用的目标：pin 之外的不算（pin 的收窄不是可用性）；须像链上目标一样通过请求
适配（`routing.Planner.FittingTargets`，与 `ApplyWithProfile` 是同一个谓词）；context overflow 替换链后清空。被
request-aware 过滤的目标照旧不参与——它们在排链结果里，不在 `schedulerDropped` 里。
operator 冻结（frozen）的兄弟也在这份集合里，但它**没有恢复时刻**：`EvaluateWaitState` 让它清掉
`AllRateLimited`（冻结不是限频），却不参与 `Earliest` 的取小——否则它把最早恢复拉到「现在」，
活目标一个 5 秒的 Retry-After 冷却就会被判成立即终态 429、Retry-After 退到完整 backoff，
而不是等 5 秒重试（2026-12 回归，锁定测试 `TestEvaluateWaitStateFrozenSiblingDoesNotMaskDatedHorizon`）；
全部可用目标都冻结时 `Earliest` 取「现在」（无可等的时刻）。

`hasRecoveredUntried` 只依赖「是否存在 available 但本 pass 未尝试的目标」：冷却中途恢复（TOCTOU）或全部目标同时恢复时给予零等待重排，由 forward 的 round budget（≤2）防止无限循环。不再要求「至少仍有一个目标在冷却」。

## 流式保活（SSE keepalive）

`stream_keepalive` 默认 15s，`"0"` 关闭。客户端面向的 SSE 流（`clientStream` 且 status < 300）在上游静默超过该间隔时，`forward` 经 `flushCopyHeartbeat` 向客户端写一帧 SSE 注释心跳（`: ping\n\n`，协议级 no-op）。契约边界：

- **只在 commit（上游响应头已收到、`WriteHeader` 已发）之后才开始**——header 之前的连接失败仍完整保留透明 failover；代价是 header 之后上游在 prefill 中途断流无法再 failover，客户端看到断流（有意取舍，慢 TTFT 收益大于该窗口风险）。
- 心跳写在响应链的**客户端写出侧**，不经过 body 读取侧的 CaptureResponse/CaptureUsage——request log 与 usage 永远见不到心跳帧。
- 心跳经 `timingResponseWriter.WriteHeartbeat` 旁路首字节标记——TTFT 只测量上游真实首字节，不被代理 padding 污染。
- 非流式（JSON）响应绝不写注释帧（会损坏 body）；数据流动时每写一帧重置计时器，只在静默期发心跳。

## 客户端写入上限（停止读取的对端）

`scheduling.upstream_timeout` 的 ctx 约束的是上游 Read。对端保持连接却不再读取（卡死的 worker、被遗弃未关闭的流式应答）时，内核缓冲填满后拷贝循环停在面向客户端的 `Write`/`Flush` 上，该 ctx 到期对它无效——2026-11-26 两个 handler 因此各被占住 8 小时以上，直到重启强关；期间的 goroutine、已捕获的应答体和账号的在途并发位一直被占着。现状（决策 55）：

- `commit` 把本请求的截止时刻加尾宽限（`forward.clientWriteDeadline`：`min(5s, 预算)`）作为本应答**全部**客户端写的连接写 deadline——数据写、其后的 flush、keepalive 心跳，流式与非流式应答同此。deadline 经 `http.ResponseController` 抵达连接，前提是 `forward.timingResponseWriter` 实现 `Unwrap` 与 `FlushError`（`http.Flusher.Flush` 报不出的小写入的失败其实发生在 flush 上）；wrapper 丢掉 `Unwrap`，上限就静默失效，单元测试看不到——由 `internal/app` 的 `TestForward_ClientStopsReadingIsBoundedByUpstreamTimeout` 钉住。
- 跨过该时刻的写以 deadline 错误失败（`errors.Is(err, os.ErrDeadlineExceeded)`），拷贝循环以 `streamWriteStalled` 返回：handler 退栈、在途并发位释放、上游 body 关闭，不计熔断，账号保持可调度；serve.log 落 Warn `client stopped reading — a client write blocked past the upstream timeout; stream abandoned; not an upstream fault`（归因契约见 `protocol-conversion.md`「提交后流中止的归因日志」⑤）。连接由 net/http 在请求结束时关闭，不做 keep-alive 复用。
- **尾宽限**：调度超时后上游在途的最后一块与 watcher 合成的错误终态要交付给**正常读取**的客户端，严格的同一截止会把这段尾巴连同错误终态一起切掉；对端确实停止读取时，宽限耗尽即放弃。短 `upstream_timeout` 下宽限不超过预算本身，上限等比例收紧。
- **为什么不做成独立的失速检测**：对端是否「读得慢」代理无从判断（内核缓冲、自动调优、零窗口探测退避都是平台状态），而「请求不得超出自己的时间预算」是 `upstream_timeout` 已有的语义——这里补的只是它在客户端写一侧的执行缺口，不是新策略。
- 已提交的 200 头无法收回：被放弃的应答在 request log 里是普通 status 200（与 client 断开同形），上述 Warn 行是唯一的失败证据。

## 回归测试

- half-open 的成功、5xx、429、普通 4xx 生命周期。
- 并发上限（在途门禁）：账本、门禁与两个 seam 见 `docs/engineering/testing.md` 的对应行；锁定测试
  `internal/runtime` 的 `TestTakeInflightSlotGatesOnLearnedCap`、`TestConcurrencyCapProbesUpAfterFullOccupancySuccesses`、
  `TestReleaseInflightSlotNoVerdictLeavesProbeStreak`、`TestWaitInflightSlotWakesWhenASlotFrees`、
  `TestInflightOutcomeMapsOntoTheLedger`，`internal/forward` 的 `TestExecutorSkipsSaturatedAccountBeforeDispatch`、
  `TestExecutorConcurrency429TeachesLimitInsteadOfCooldown`、`TestExecutorAqpFrequencyLimitWithCompanyStaysATimeCooldown`
  （派发时有同伴、但厂商翻译器明证是频率限频的 429 保持时间冷却、不推断上限），`internal/routing` 的 `TestDecideFailureSaturation`，
  `internal/forward` 的 `TestServeAllSaturatedWaitsForASlotThenCommits`，`internal/app` 的
  `TestForward_SaturatedAccountIsSkippedWithoutUpstreamCall`、`TestForward_AllTargetsSaturatedWaitsForASlot`、
  `TestForward_PinDispatchesIntoASaturatedAccount`、`TestForward_PinnedHopFailureWaitsForASlotLikeAnyOtherRequest`（决策 53）；等空位的时间预算——
  抢输不耗轮次、不留行，预算用尽即原终局，醒来后的那一轮不回头重试刚失败的目标（`internal/forward` 的
  `forward_slot_budget_test.go`：`TestServeLostSlotRacesKeepTheRequestWaiting`、`TestServeSlotWaitBudgetEndsLikeTheRounds`、
  `TestServeAllSaturatedSlotBudgetEndsIn429`、`TestServeFailedSlotRoundStillSpendsARetryRound`、
  `TestServeSlotRetryTakesATargetThatBecameAvailable`、`TestServeSlotWaitNonSaturatedSkipSpendsARetryRound`，决策 53/75 的 2026-12-10 修订）；链首已试失败、兄弟饱和时等空位，以及
  调度留下的兄弟进入等待层（`internal/forward` 的 `forward_wait_targets_test.go`、
  `internal/app` 的 `forward_concurrency_test.go`，决策 75）；全链失败的收口行（`internal/forward` 的
  `failover_closing_line_test.go`、`internal/app` 的 `forward_concurrency_test.go`，决策 76）：一行即终局，
  跳数 = 该链的 hop 行数 = 终态行 attempt 序号、pass 数跨轮累计、状态 = 客户端拿到的 502/429，
  request log 关闭时照落、warn 级过滤下仍可见。
- 2xx-HTML 伪成功：两臂判定、502 语义 failover+熔断、标题进诊断、真实 JSON 提交不受
  peek 影响、流式请求不做 body peek（keepalive 契约）。
- 内容性拒绝 5xx：failover 但零冷却记账（熔断/失败指标/releases 各就各位）、普通 5xx 仍记账。
- transient/quota/daily 及 body/header reset 优先级。
- 429（含被翻译成限频的非 429 应答）kind/horizon、冷却 metric、quota refresh 与 `noteRateLimit`（`StatusCode == 429 || decision.Kind == RateLimitConcurrency`）一致。
- 同 provider 不同 model 的锁和 paramBlock 隔离。
- empty stream 的 EOF、client cancel、upstream read error。
- 上游 403 归因（`internal/app/forward_error_attribution_test.go`、`internal/forward`
  的 `TestExecutor403FailureScope`）：账号停用码换候选并记熔断、末候选终态 502；网关拒绝
  换候选、末候选保留原始 403，两种都计一次网关拒绝、零 failure 记账、零凭据记录；通用
  HTML 403 原样 commit。Auth 层失败（`internal/forward` 的
  `TestExecutorAuthLayerFailureKeepsObservedStatus`）：立即 failover、腿带观测到的 403 与错误
  文本、不派发上游请求、不计 failure——带网关页面的 403 另计一次网关拒绝并按网关拒绝记日志。
- 网关拒绝熔断（`internal/runtime` 的 `TestRecordGatewayRefusalOpensCircuitAtSix`、
  `TestGatewayRefusalStreakIsItsOwnCounter`、`TestRecordGatewayRefusalPersistGateAndGeneration`、
  `TestRestoreHealthGatewayRefusedCircuitReopensOnNextRefusal`；`internal/app` 的
  `TestForward_GatewayRefusalStormOpensCircuit`；`internal/web` 的 `TestDashboardCredentialAlerts`）：
  第 5 次不开、第 6 次开、cooldown 后单探针、被拒的探针重新开路、成功清计数；拒绝与硬失败
  两条计数互不叠加、拒绝不进 failure 计数；窗口内的突发不算、陈旧 generation 不教；恢复的
  熔断在下一次被拒的探针上重新开路；端到端开路后请求不再触达被拒账号；带网关页面的同步
  错误不进凭据横幅。
- 订阅失效归因（`internal/forward` 的 `TestExecutorLapsedPlanSubscriptionFailsOver` 与
  `TestExecutorQuotaProofOutranksSubscriptionAttribution`、`internal/app` 的
  `TestForward_LapsedPlanSubscriptionFailsOverE2E`；措辞边界在 `internal/provider` 的
  `TestStepPlanTranslateError`）：message 证明无有效订阅 → 认证失败记账 + failover、末候选终态
  502、腿带上游错误体；轮转池里无请求吸收该 400；套餐档位不含该模型、请求内容回显措辞、普通
  400 均不归因；配额佐证优先于订阅失效；同一份字节在不翻译的 provider 上按普通 4xx 提交。
- 错误翻译协议（`internal/forward` 的 `TestExecutorPolicyIsKeyedByTheTranslatedFault`、`internal/provider` 的 `TestClassifyFailureVendorWordingIsTheVendorsOwn`，
  `internal/app` 的 `TestForward_BodyProvenQuotaFailsOverE2E`）：策略只按翻译出的公共语义选；
  厂商措辞只在带该厂商翻译器的 provider 上生效。
- 公共词表白名单（`internal/archtest/architecture_error_vocabulary_contract_test.go`）：
  `TestCommonVocabularyIsAFrozenAllowlist` 逐条冻结公共词表（增条目、改条目、新增表均红），
  `TestCommonFailureVocabularyNamesNoVendor` 公共规则文件（注释在内）不出现厂商名，
  `TestVendorErrorTranslatorsAreWired` 每个翻译器恰好被一个 provider 嵌入。
- 凭据拒绝记录（`internal/forward` 的 `TestExecutorRecordsCredentialDenialOnlyForAccountAttributions`、
  `internal/web` 的 `TestDashboardForwardCredentialDenials`、`internal/app` 的
  `TestForward_CredentialDenialSurfacesInStatusE2E`）：三处账号归因各上报恰好一条、其它失败
  类别静默；三类经真实 web 端口出现在 `credential_alerts` / `quota[name].denial` / Schedule
  徽标并在账号恢复后一起消失；轮询的横幅级记录优先、非凭据类同步失败不遮蔽拒绝。
- 全链失败终态行与每跳落腿（`internal/forward/terminal_row_test.go`、`internal/app` 的
  `TestForward_AllTargetsFailedFoldsLegsIntoTerminalRow`）：终态行字段逐一断言（哨兵
  provider、客户端实际字节、请求体、attempt 序号、429 的 `Retry-After`）、最后一跳落腿、
  client 断开不落行、列表折叠为一行终态且不贡献 token。腿行带该跳的墙钟延迟与上游模型
  （`TestServeLegCarriesHopLatencyAndUpstreamModel`：上游跳的延迟 ≥ 夹具保证的下限、门禁
  跳过的低于它；`failed_hops[].latency_ms` 的端到端断言在折叠用例里）。
- 提交后流中止归因（`internal/forward/executor_stream_abort_test.go`）：对端写失败先于上游终态在普通与 keepalive 两条拷贝路径都打 client 断开行、不得误判上游截断；上游自带错误终态打 Warn 带摘录；上游已送达终态后的写失败与完整流不打行（契约在 `docs/architecture/protocol-conversion.md`「提交后流中止的归因日志」）。
- SSE keepalive：静默期心跳帧、ttft 不被心跳标记、录制链/缓存无心跳、client gone 后 reader goroutine 释放。
- 客户端写入上限（`internal/forward/executor_client_stall_test.go`、
  `internal/app/forward_first_byte_test.go`）：不读取的对端下 handler 在预算 + 尾宽限处返回（下界断言证明
  不是被别的出口提前放掉的）、在途位释放、上游关闭、零熔断记账、恰好一条 `client stopped reading` 行；
  六种阻塞位置各一例（普通/keepalive 拷贝的连接写、二者的小写入 flush、非流式体的 flush、上游静默期的心跳
  flush）——flush 各例里上游在 flush 阻塞期间到点结束，超时必须从 flush 本身读出，否则流被归到
  `scheduling timeout`；真实 TCP keep-alive 连接上的健康对照（deadline 已过后的下一请求照常复用连接）；
  `timingResponseWriter` 的 `Unwrap`/`FlushError` 让 ResponseController 抵达真实连接。
- cooldown 全部恢复、部分恢复、跨轮纯 429、混合硬失败。
- request-aware/context retry 后的实际目标冷却判定。
- usage 账本归一化：inclusive wire（openai `prompt_tokens` / responses
  `input_tokens`）cached 份额扣减入桶、真实录制 wire 形态（含 aqp/kimi-k3
  事故形态）与逐 chunk 重复累计值的合并。
- 交互矩阵：quota 模式 sticky×熔断/限频/模型锁的排除、失败不复活、dwell 内
  recover-and-return、dwell 过期后按 margin 切换；部分链 `skipped` 与空链
  `blocked` 的原因分类（负载均衡策略的同类语义在 load_balance 用例覆盖）。
