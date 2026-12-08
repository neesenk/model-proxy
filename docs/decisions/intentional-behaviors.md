# 有意的失败与路由行为

这些行为容易在评审中被误认为 bug。修改前必须同时检查 `docs/architecture/routing-and-failure.md`、各条目指向的规则权威专题与锁定测试。

共同原则：客户端通常是无人值守 agent，明确失败并允许重试优于静默返回不可用结果。

## 决策

1. **空 200 视为模型失败**：LLM 端点没有合法的空成功响应，部分逆向网关会在过载时返回空 200。
2. **404 failover 并锁模型**：proxy 只转发已知 LLM 路径，404 表示模型或上游路径不可用。
3. **400/403 拒绝按证据归因**：模型权限只影响当前模型；普通转发的配额、账号停用、套餐订阅失效、网关挑战与未归因 403 的处理见 `docs/architecture/routing-and-failure.md`。
4. **Unsupported parameter 自动剥离一次**：只处理顶层字段，受 never-strip 白名单保护，并按 `(provider, model)` 学习。
5. **daily/quota 429 使用长冷却**：body reset hint 始终优先；没有 hint 时 daily 到午夜、quota 默认 1h；`unfreeze` 是人工逃生口（no-arg = 全部），`freeze` 是反向人工开关（显式冻结 provider 至 unfreeze，成功/失败记录不解冻；**刻意只接受显式 provider、无 freeze-all**——全冻结=自我断供，批量形式只留在逃生口一侧）。
6. **冻结态恢复需要 config fingerprint**：防止不同配置或测试二进制把同名 provider 的旧状态恢复到当前实例。
7. **最后一个 target commit 上游错误**：保留真实 404/400 状态与错误信息，而不是统一改写成 502；跨协议时只把错误 envelope 翻译为客户端协议，学习到的模型锁仍保留。
8. **Pin 是硬禁 failover**：即使 pinned provider 已熔断，仍返回失败，不自动逃到其他 provider。
9. **请求感知二次 schedule 为空时回落原目标**：宁可尝试可能不匹配的目标，也不允许零尝试 502。
10. **普通显式历史中的孤儿 tool 对原样透传；仅 previous_response_id miss 修复**：完整 `input/messages` 转换不擅自删改不配对工具项（锁定测试 `TestConvertFault_OrphanToolPairs`）。只有 Responses 跨协议请求声明 `previous_response_id` 且本地状态未命中时，才把 orphan output 降级成 user 文本、删除 dangling call/reasoning，避免无服务端状态后端直接 400。
11. **wire verdict unknown 时维持透传**：探测未完成或结论为 unknown（超时/5xx）时，协议选择回落到客户端协议透传，与探测功能引入前的行为一致——探测只能"改善"默认行为，不能在 boot 窗口期改变它。模型级矩阵无条目或相关腿未结论时同样不回退客户端协议，而是**回落 provider 级矩阵**再按本条处理（`runtimewire.ResolveModel` → `Resolve`）。锁定测试：`TestResolve`、`TestResolveModel`（`internal/runtime/wirecap/store_test.go`，决策矩阵覆盖 unknown/超时等价路径）。
12. **provider 级 wire 探测只把 404 与「模型/工具拒绝」400 判 no，其余 4xx 视为端点存在**：provider 级分类（`runtimewire.ClassifyProviderStatus`）里 404→no；400 携带模型/工具拒绝措辞（与模型级共用 `modelRejectionPhrases`，如「Function tools … are not supported for &lt;model&gt; in &lt;path&gt;」）→no——工具注入后该措辞证明此腿对 agentic 流量不可用，yes 会重演裸 ping 假阳性；provider 级 no 有 24h negativeTTL 自愈；其余 2xx–4xx（含 3xx 与 400/401/403/429）→yes，401/403/429 是端点存在的直接证据。运行时 404 纠正只认 404，provider 级 wrong-yes 仍靠显式 `protocol:` 兜底（见 `routing-and-failure.md`）。模型级分类的口径刻意不同，见条目 29。
13. **Responses 跨协议 body 解析失败落 502 而非 400**：responses 客户端走跨协议 target 时 body 先经 `responsesState.expand` 做本地历史展开（`internal/forward` 的 serveOnce）；body 本身是非法 JSON 时展开报错、当前 target 被跳过，所有 target 都失败后走统一的 all-targets-failed 路径返回 502，而不是 400。转发主路径不整体解析客户端 body（同协议字节透传），调度层无法区分「客户端 body 坏」和「单 target 处理失败」，保持 fail-closed 跳过语义。
14. **唯一可转换 target 冷却中时立即 400 而非等待恢复**：本 pass 记录了 `conversionErr` 且 `tried` 为空时（请求转换被 capability scanner 拒绝的 target 不计入 tried；唯一能安全转换的 target 在冷却、未进本轮调度），直接返回 400 `unsupported_protocol_conversion`，跳过 cooldown wait-retry——不等待冷却恢复。重试中的 agent 下一轮自然会再命中已恢复的 target。
15. **guard known-secret 凭据值进内存扫描器**—— `docs/architecture/guard.md`「known-secret 凭据值只进内存」
16. **guard.paths 不支持 redact**—— `docs/architecture/guard.md`「路径不支持 redact」
17. **guard 命中永不含匹配内容**—— `docs/architecture/guard.md`「命中永不含匹配内容」
18. **（已退役，2026-11-26 随 `4528bb39` 移除响应缓存）cache key 基于 redact 后的 body**：原契约是 guard.secrets=redact 先把秘密替换为 `[REDACTED]`、响应缓存再对改写后的 body 取 key。缓存不存在后本条不再是现行契约，编号保留只为历史引用可解析。仍然成立的部分：redact 在转发前改写请求体，上游收到的是改写后的 body。
19. **seclog 审计日志 reload 换代、换代瞬间允许丢尾记录**—— `docs/architecture/guard.md`「reload 换代」
20. **guard 分片检测的会话窗口存 redact 前原文**—— `docs/architecture/guard.md`「分片检测」「会话身份」
21. **guard 分片命中＝精确匹配拦截（决策 37 语义；历史上曾按 action 降级）**—— `docs/architecture/guard.md`「分片检测」
22. **apikey 池 keychain 模式不可用时 fail-closed，不回落明文** —— `docs/architecture/provider-pools.md`「凭据文件」
23. **guard.paths strong 只算工具调用侧；weak（正文/工具结果侧提及）完全忽略（不计数、不 block、不发 live event、不落审计记录）**—— `docs/architecture/guard.md`「敏感路径：strong 与 weak」
24. **凭据存储单一开关：`credentials:` 驱动池与 OAuth 两侧，env 只覆盖 OAuth** —— `docs/architecture/provider-pools.md`「凭据文件」
25. **keychain→file 部分回迁：缺条目或身份不一致时保留元数据；显式 logout 跨模式清理** —— `docs/architecture/provider-pools.md`「凭据文件」「OAuth 账号池（aqp/codex）」
26. **guard 扫描按次预算：对抗性 body 有界降级为漏报，不再无界耗时或内存**—— `docs/architecture/guard.md`「按次预算」
27. **keychain 条目超限（ErrEntryTooLarge）时懒迁移保留明文服务，不锁死账号** —— `docs/architecture/provider-pools.md`「OAuth 账号池（aqp/codex）」
28. **guard scanner 构建失败：启动降级、换入侧一律拒绝（有意不对称）**—— `docs/architecture/guard.md`「构建与换代」
29. **模型级探测的分类口径与 provider 级刻意不同**：模型级分类（`runtimewire.ClassifyModelStatus`）里 401/403 判 **unknown**，429 一般也判 **unknown**（auth/quota 回答证明路由存在，但说明不了该模型是否被服务——与 provider 级判 yes 相反），**例外**：429 携带套餐权限类专属措辞（`planPermissionPhrases`，如 BigModel `[1311][当前订阅套餐暂未开放<model>权限]`）→ **no**——否则永久 `? unknown` 无限重探；429 分支只扫该专属列表，不复用 400 的通用拒绝措辞表（网关/CDN 429 错误页样板可能含 "does not exist" 类字样，而模型级 no 是 fingerprint 门控的无 TTL 永久结论）。unknown 腿下一轮探测 pass 重探；400 携带模型拒绝措辞（"model not found"/"does not exist"/"unsupported model"/"invalid model"/"model is not supported"/"model not supported"/"unknown model"/"no such model"/"not supported with this model"/"not supported by this endpoint"（shopee retcode 40403），大小写不敏感，另加正则 "not supported for <model> in <path>" 对齐 aqp 网关措辞）判 **no**；裸的 "not supported for" 子串 **不**判 no——套餐层拒绝（"Streaming is not supported for this plan"）会误伤，而模型级 no 无 TTL、误伤即锁腿，其余 400 仍判 **yes**（形状争议反证该路由服务此模型——与 provider 级同样的刻意粗粒度，由运行时模型粒度 404 纠正兜底：翻转模型级 responses verdict、不锁模型）。裸的 "model" 词不足以判 no——形状争议也会提到模型（"... with this model"）。锁定测试：`TestClassifyModelStatus`（`internal/runtime/wirecap/store_test.go`）。
30. **anthropic 支持由 config 声明，不在 openai base 上探测或透传**：provider 配置 `anthropic_base_url` 即支持 anthropic（声明 = 事实），未配置即定义上不支持——provider 级探测只有 openai base 的 chat/responses 两条腿，绝不在 openai base 上伪造 anthropic 请求体。旧的「对无 anthropic_base_url 的 provider 在 openai base 上探 `/v1/messages`、网关接受 anthropic 则字节透传」分支已删除：anthropic 客户端打无专用 base 的 provider 现在一律按 verdict **转换**（responses 优先，其次 chat），不再把一个未验证的 anthropic body 字节透传给 openai base。`wire record` 的 anthropic 端点在缺省 `anthropic_base_url` 时仍回落 openai base——那是录制工具的显式探测请求，不是转发决策。

30b. **跨协议错误体降级不 fail-closed**：`convertErrorResponse` 对无法识别/无法解析的上游错误体（FastAPI `{"detail":...}`、HTML 错误页、空 body）**不**返回错误把 4xx 升级成 "response conversion failed" 502，而是合成携带截断原文（≤500 字节）的目标协议 envelope——客户端必须能看到上游的诊断原文。同协议（如 responses→responses）仍字节透传。锁定测试：`TestConvertErrorResponseDegradesUnrecognizedBodies`。

31. **无 probed-yes 替代腿时的有意透传**：chat/responses 客户端遇模型级当前腿 no 时优先转 probed-yes 替代腿，其次 **unknown** 替代腿（unknown ≠ dead）；三条腿全 no 时**有意维持原协议透传/等效选择**，让上游错误经错误体降级干净浮现，而不是 proxy 侧凭空合成失败。锁定测试：`TestResolveModel` 的 all-no 用例。


33. **响应 model 归一化以 calledModel 为唯一客户端可见名（含 `provider/model` 前缀形态）**：只要 target 真实模型与请求里的 calledModel 不同，响应字节的 model 一律改写回 calledModel——客户端（尤其把响应 model 记入 session、resume 时按它寻路的 agent）只能看到自己调用过的名字，上游名永不泄漏。这也覆盖 `provider/model` 前缀调用（响应 echo 完整前缀形态）和显式 claude-* 别名路由。历史 Shadow 记录只进 request log 不回客户端，不参与该归一化。契约与路径清单见 `docs/architecture/protocol-conversion.md` 接线要求。锁定测试：`TestForward_AliasResponseModelNormalizationE2E`（`internal/app`）、`TestExecutorNormalizes*`（`internal/targetexec`）。

34. **`/api/security/explain` 是决策 17 的显式例外边界，seclog 红线本身不变**—— `docs/architecture/guard.md`「explain 端点」

35. **path 检测只做精确内容匹配能兜住的类别；`proxy_creds` 类别退役**—— `docs/architecture/guard.md`「路径类别表」

36. **guard AI 二次判定（`guard.adjudicate`）：内容外发的显式 opt-in 例外 + 三级判定 + 全链 fail-open + 持久化拦截**—— `docs/architecture/guard.md`「AI 二次判定（`internal/adjudicate`）」

37. **精确匹配拦截（known-secret 家族）＝记录 + 拦截请求 + 拉黑会话，无条件执行；携带凭据溯源**—— `docs/architecture/guard.md`「精确匹配拦截」

38. **审计双层存储：SQLite 可查询库 + JSONL 全量留痕**—— `docs/architecture/guard.md`「双层存储」

## qwen-plan：用量仅控制台、不轮询（有意为之）

千问 Token Plan 个人版的 Credits 用量（5h/7d 窗口）**没有公开 API**（文档「以控制台订阅页用量明细为准」），且平台条款「严禁 API 调用」明确禁止自动化/批量调用（仅允许 Claude Code/Cursor 等交互式工具）。model-proxy 作为交互式开发工具的转发代理，转发本身合规；但**有意不实现**控制台 cookie 抓取或后台配额轮询——`Quota()` 返回 `BillingUnknown`，仅把控制台订阅页 URL（`https://platform.qianwenai.com/home/billing/subscription/token-plan-individual`）附在 CLI `usage` 与 Web UI（`/api/status.quota` → app.js 渲染 `snap.Notes`）里供人工查看。窗口耗尽由 429 `Allocated quota exceeded` 经 `internal/targetexec.ParseRateLimit` 分类为 `quota` 后反应式触发冷却与 failover，无需新增轮询。

## step-plan：Credit 月池仅控制台、402 反应式冷却（有意为之）

阶跃星辰 Step Plan 的 Credit 月池用量同样**没有公开 API**：`GET /v1/accounts` 读的是独立的 pay-as-you-go 余额，不是套餐 Credit。与 qwen-plan 同模式：`Quota()` 返回 `BillingUnknown` + 控制台订阅页 URL（`https://platform.stepfun.com/account-overview`），不轮询不抓控制台。额度耗尽上游报 **402 `quota_exceeded`**（非 429）：targetexec 的 body-proven quota-denied 判定因此覆盖 402/403 两档（kimi-code 的 403 模式扩展），命中 `quota_exceeded` 等 marker 后走 quota 冷却（默认 1h，无 reset hint）+ failover；无 quota 佐证的 402 仍按普通 4xx 提交，不臆断为额度耗尽。

**订阅本身失效走账号归因而不是配额冷却**（2026-11-25）：账号没有有效订阅时上游答 **400 `request_params_invalid`**、message `you have no active step plan subscription`——无 quota marker、无 `error.code`，两条既有判据都接不住，此前按普通 4xx 原样提交，客户端把账号的失效当成自己的终态 400（当天 11 笔，同池另两个账号同时正常）。现按账号停用同一路径处理：认证失败记账 + failover、末候选回 502（判据边界与锁定测试见 `docs/architecture/routing-and-failure.md` 的「订阅失效归因」）。**不套 `quota_cooldown` 是有意的**：订阅失效没有可预期的恢复时刻，1h 冷却只是凭空造一个 horizon；熔断 + 半开探针让账号在订阅恢复后至多一个 `circuit_cooldown` 自动回归，代价是开路前先有 `circuit_threshold` 笔（且跨 `circuit_persist`）请求各多一跳 failover（请求本身成功）。判据只认 envelope 自身的 message 且只收实测到的这一句——其它 provider 的「无有效订阅」措辞待实测后再按证据扩展。

## config `billing:` 是付费方式元数据，不门禁轮询/展示/调度（有意为之）

`providers.<name>.billing`（`plan` | `pay-as-you-go`）只描述**上游怎么收费**。它曾以三种方式越界成"能否查询/展示配额"的开关，2026-09-24 全部移除：

1. **quota tracker 跳过门**（`isPayAsYouGoQuota`：「pay-as-you-go 且无 usage_url」不轮询）→ 连带把 console-only provider 的控制台链接从 Web UI Accounts 页藏掉（`renderAccountUsage` 只在有 snapshot 时渲染 `snap.Notes`）。mimo 因此踩过：设了 `billing: pay-as-you-go` 后链接不显示。
2. **live scheduler 的 `BillingOverride`**：config 标签覆盖实测 snapshot 的 BillingClass，把实测 plan 的 provider 贬为严格末位。
3. **Web UI 的 Refresh-usage 按钮隐藏条件**（`billing === 'pay-as-you-go' && !usage_endpoint`；`usage_endpoint` 字段与隐藏逻辑均已删除，按钮现恒显示）。

现行规则（替代上述三者）：

- **轮询**：每个 provider 每 `quota_poll_interval` 都调 `Quota()`；由实现决定查什么——配了 `usage_url` 就查（deepseek/kimi-code），没配就返回实现自己的 console-only snapshot（mimo/qwen-plan/step-plan，零 HTTP）或空 snapshot（static，带说明 Note）。config 不参与该决定。
- **展示**：CLI `usage` 与 Web UI 只渲染 snapshot 的内容（Windows + Notes）。查询/控制台 URL 由 provider 实现写进 Notes——这是"实现即权威"，config 无需知道。
- **调度**：tier 只来自实测 snapshot（plan < unknown < pay-as-you-go）。`billing:` 标签不进 `Target`、不进 `DryRunOrder`；`doctor` 离线 dry-run 因此只按 priority 排序（无实测即无 tier），并在标题里说明真实 tier 需 `doctor --live`。`routes`/`doctor` 里的 billing 列改为 `billing=` 元数据展示，不再冒充 tier。

`static` provider 的 `Quota()` 带一条自描述 Note（"no usage/quota surface"），所以空 snapshot 不会渲染成空白段落——同样是"实现说自己知道什么"，而不是让 config 标签代言。

## pin 命中被禁目标回落调度（有意为之）

`pin` 是硬选择：pinned provider 熔断或失败也不得 failover（红线 4）。**唯一例外**是
operator 模型禁用：`decideOrder` 的禁用剔除先于 pin 收窄，pin 命中被禁目标时按无匹配
处理、**回落正常调度**（其余目标照常服务），而 `x-mp-force-provider` 指向被禁目标则
400 硬失败并明确报 "is disabled"。理由：禁用是比 pin 更强的 operator 意图（刚在 UI 上
亲手关掉的东西，pin 不应绕过 resurrect）；对比之下熔断/失败是上游状态而非 operator
意图，pin 排障时就是要穿透它。实现与权威描述见
`docs/architecture/runtime-state.md` 的 Pin 与 Disabled models 节。

## 有意的测试与观测行为

- 生产包的 `_test.go` 不受 DAG import policy 检查（仅无生产文件的目录例外）：
  测试依赖历来比生产宽（fixture 需要跨包构造），"依赖图闭合"只在生产维度成立。
  若要收紧，先改 `architecture_dependency_dag_contract_test.go` 的分类逻辑并同步
  本文件。
- 登录交互式输入 API key 时终端明文回显：stdin 同时服务管道/脚本输入
  （`echo key | model-proxy login ...`），`term.ReadPassword` 会破坏非终端输入。
  凭据不会进入日志，回显只存在于用户自己的终端缓冲。
- `observe/events` 每条事件对每个订阅者**恰好投递一次**：订阅注册、recent
  快照复制与 publish 的订阅者快照加载全部串行化在同一把锁内——一条事件要么
  出现在订阅者的 recent 快照里，要么出现在订阅流里，不会两者都出现（COW 化
  时曾在 Unlock 后才加载快照，重新打开过双投递窗口）。锁定测试：
  `TestHubPublishSubscribeExactlyOnce`。
- 半开单飞（`halfOpenInFlight`）期间，并发请求把该 provider 视为不可用，若其余
  target 也全灭则立即终局 502，不享有 retry_wait 等待——这是单飞探针语义的固有
  代价（让一个请求独占探测权），与"短冷却等待优于立即报错"的整体取向的偏差是
  已知且接受的。

## 有意的 Web 与 guard 行为

- `AddPreset` 落盘后 reload 失败**不回滚**（保留合并块、返回 `reload_warning`）：
  preset wizard 流程要继续走 login，而 `saveAndReload` 路径 reload 失败会从备份恢复
  原文件。同一 config.yaml 上两条 mutation 路径失败语义相反是有意的——wizard 的
  合并块不含凭据、可幂等重试，回滚反而会丢掉用户刚确认的 provider 配置。
- 分片外传检测（`known_secret_fragmented`）的会话键来自客户端可控的
  `x-claude-code-session-id`：任一客户端可用随机 id 挤出 256 条 LRU 里的其他会话
  窗口，使检测**有界漏检**（与 guard 扫描器各资源上限同向）。这是有界内存的
  固有取舍，不是可修的缺陷。
- admin 会话 cookie 直接承载 admin token 本身（base64，非一次性 session id）：
  cookie 泄露等价于 token 泄露且无法单独吊销。已由 HttpOnly + SameSite=Strict +
  强制 `Authorization: Bearer` 铸造（防 `x-api-key` 意外铸造）+ validate 层非回环
  监听强制鉴权缓解；引入独立 session 存储前该取舍保持不变。

## 修改要求

- 改变任一决策必须同步更新本文件、实现注释和回归测试。
- 扩大错误字符串匹配范围时必须增加至少一个正例和一个相邻语义负例。
- 新的自动请求改写必须说明作用域、次数上限、never-mutate 字段和可见日志。
39. **high 判定内容拦截缓存（repeat interception）**—— `docs/architecture/guard.md`「重复拦截」
40. **unblock 留痕 + 请求行 guard 关联（查询时 join）**—— `docs/architecture/guard.md`「拉黑表、解除与豁免」「请求行的 guard 关联」

41. **裁决入队在准入临界区读取配置**—— `docs/architecture/guard.md`「入队与去重」
42. **adjudicationSink 在 verdict 时刻取当前代 seclog，而非命中时刻快照**—— `docs/architecture/guard.md`「判定记录取当前代」

43. **同协议透传流截断时合成协议原生错误终态（不伪造成功终态）**：跨协议转换路径早已对"上游无终止信号 EOF"fail-closed；同协议 passthrough 此前是裸字节转发，上游中途弃流（实测 zhipu anthropic 端点在 thinking 阶段断连）时客户端只看到裸 EOF——严格客户端（Anthropic SDK/pi）硬错 `stream ended before message_stop`，宽容客户端（多数 OpenAI SDK）静默收下半截输出当完整答案。现状：`internal/protocol/stream_terminal_watch.go` 的 `TerminalWatcher` 原样转发字节、影子扫描终止信号，流已开始却在终止信号前结束（EOF 或读错）时向客户端追加协议原生错误终态（anthropic `event: error` / chat error chunk 不带 `[DONE]` / responses `response.failed`）。**有意不做的**：绝不合成 `message_stop`/`finish_reason:"stop"`/`[DONE]`/`response.completed` 这类成功终态——对 agent 客户端那是静默数据丢失（半截回复被当正常完成，不触发重试）；合成错误文案命中 agent 客户端（pi）的可重试错误文案正则（`stream ended before message_stop`、`ended without`、`stream ended before a terminal response event`），改文案必须保这三类子串。例外同样有意：上游自带错误终态不重复合成；anthropic 裸 `message_stop`（kimi 方言，无 stop_reason）对客户端可接受、不合成（响应缓存移除后没有任何消费方再区分「完整成功序列」与裸 `message_stop`）；空 body 此前同样不合成、只保留零字节 200 失败锁定路径——2026-12-04 起调用方仍连着时也合成（决策 72），模型锁不变。watcher 在 effects 链之下，合成字节进入 request log。**对端先于上游终态消失时同样有意不合成**（11-22 审计定案）：watcher 只上报它观察到的上游结束（EOF/读错）；client 断开或进程关闭强关使拷贝循环因写失败先行退出时，`Synthesized()` 为 false，request log 落一条没有终态的原始 SSE（合成路径则带错误终帧），executor 只补一条 Info 归因行（`client disconnected mid-stream before its terminal — nothing synthesized`）——此时上游并未结束，补合成要在循环退出后再排空录制链，收益仅是给一条无人接收的流补终帧。上游自带错误终态结束的流同样只有归因行（Warn + 单行摘录），request log 仍记 status 200。锁定测试：`internal/protocol/stream_terminal_watch_test.go`、`internal/app/stream_terminal_test.go`（复刻 zhipu 事故形态）、`internal/targetexec/executor_stream_abort_test.go`、`internal/protocol/stream_terminal_watch_evidence_test.go`。**合成终态必须自成一行、一事件**（2026-11-29，11-28 日检）：上游停在行中间时——当日 aqp 的一笔流以网关裸写进流体、末尾无换行的 relay 错误行 `{"retcode":50000,…}` 收尾——此前的终态被直接接在残行后面粘成一行，SSE 解析器看不到 `data:` 事件，客户端等价于裸 EOF，归因行却写着 `(delivered)`。现状：合成前只补上游缺的分隔符（残行的换行、开着的帧的空行），上游字节不动，规则见 `docs/architecture/protocol-conversion.md`「同协议透传同样 fail-closed」；锁定测试补 `TestTerminalWatcher_SynthesizedTerminalStartsOnItsOwnLine` 与 `TestForward_ChatPassthroughTruncationAfterUnterminatedLineKeepsErrorChunkFramed`。
44. **login 真实探测的三态判定**：API key 登录的真实探测（已消耗一次真实计费请求）——401/403/业务信封鉴权失败 = key 无效（拒绝入池）；429/5xx = **无法验证**（`ErrKeyUnverifiable`，登录中止，与「key 无效」文案可区分）：限流/上游故障既不能证明 key 无效、也绝不放行入池；其余状态（200/402/404 等）= 未拒绝即接受——登录校验只能声称「key 未被拒绝」，402（额度耗尽）恰恰证明 key 本身可用。锁定测试：`internal/login/accounts_apikey_probe_test.go`（TestValidateKeyByRealProbe_VerdictMatrix）。
46. **models refresh 的 keep 规则按「确定性否定」收敛**：任一被探测腿 Yes ⇒ keep；无被探测腿结论 No（全部被探测腿 Unknown——瞬态 429/5xx/auth）⇒ 也 keep，不写回 config 删除；只有出现被探测的确定性否定（404/模型拒绝措辞）才 drop。「failed for ALL」告警只在每个被探测模型都吃到确定性 No 时触发。verdict 侧的 MergeOnUnknown 与 config 侧的 unknown-keep 是同一原则的两条腿：瞬态故障永远不改 operator 的模型清单。规则的单一实现是 `wirecap.ModelLegFold`（腿 → 协议矩阵与保留判定；daemon 的 `probeRefreshModels`、CLI 的 `CheckProviderModels` 与启动/ reload 探测 pass 共用，丢弃理由统一经 `probe.LegsSummary`——2026-11-27 之前 daemon 与 CLI 各有一份，前一日的「只把保留模型写进 model_caps」修复就不得不改两处）。锁定测试：`internal/cli/models/models_check_test.go`（TestCheckProviderModels_RateLimitedModelNotDropped）、`internal/admin/models_refresh_test.go`（TestRefreshModels_InconclusiveModelNotDropped）、`internal/runtime/wirecap/model_legs_test.go`（TestModelLegFold：规则全部分支）、`internal/probe/protocols_test.go`（TestLegsSummary）。
47. **规划级失败不计 escalation 坏运行；selector 决策按实际服务如实归因**：① PlanTarget 失败 / 缺 runtime provider impl / Responses state 展开失败，在整轮零上游尝试时不计 latch `upstream_error` 坏运行（与客户端形状转换失败同口径——配置级缺口不该惩罚上游健康度）。② route/grade selector 重试轮 preferred（或 enforce 档位）在重排集合中缺席时，routing decision 降级 `Source: fallback`、不标 enforced——selector choice 照记录，但主响应不归因到未服务的目标（后续配对分析的 primaryGrade 因此始终诚实）。锁定测试：`internal/forward/latch_test.go`、`internal/forward/route_selector_test.go`。
48. **重复顶层键的 first/last-wins 分歧（流式快路径 vs 全量解析）**：请求体顶层 JSON 对象出现重复键时，路由判定的流式快路径（`ExtractModel`/`RequestWantsStream` 的 sonic 流式扫描，命中首个键即返回）取**第一个**，而转换器的 `encoding/json` 全量解析取**最后一个**——敌意/畸形重复键 body 下「路由所见的 model / stream 意图」与「转发体实际的字段」可分叉。接受理由：重复键本身即畸形输入，两侧行为各自符合其解析器标准语义；为统一而改写任一侧都要引入额外解析 pass，热路径代价不成比例。differential fuzz 对含重复键的 body 显式豁免（豁免条件 `hasDuplicateTopLevelKey` 本身有测试锚定），不做任意一侧的胜者钉死。锁定测试：`internal/protocol/model_body_fuzz_test.go`（豁免实现与两个 differential target）。
49. **对外网络的连接噪音容忍：快失败重派 + 熔断 streak 持续门槛**：IDC 语义的"N 连败即熔断"隐含两个对外网络不成立的假设——①连接失败≈独立观察（代理链回收、LB 滚动一次杀 N 条在途连接是常态噪音）；②一次失败=一次事件（同毫秒的 N 个 EOF 会被读成 N 个独立死亡证据；实测 compass.llm.shopee.io 经 mihomo 代理两波 unexpected EOF 各杀 9/11 条在途连接，3 连败秒开熔断，级联把 22 分钟流量打到付费兜底）。两层修复均**不改**单请求 failover 语义：① executor 对连接类错误（`IsFastFailConnError`：unexpected EOF/EOF/ECONNRESET/EPIPE/ECONNREFUSED/EADDRNOTAVAIL〔本端接口/地址变化杀死已建立连接，同属"新连接能通"的路径抖动；12-04 日检补入〕；判据只看错误种类、不看耗时——12-03 日检核实等首字节数十秒后的 EOF/reset 同样重派，那段等待计入本跳时延，见决策 71；本端 h2 传输强制关闭连接〔同连接另一流的写失败令 net/http 关掉整条 ClientConn，其余在途流在响应头之前以 `http2: client connection force closed via ClientConn.Close` 失败，是同一条死连接的连带；12-07 日检补入〕；服务端 GOAWAY 同此）同 target 重派一次（decisions selector 调用经 `targetexec.BufferedLeg` 同此，`OnRedispatch` 通知调用方记与执行器同文案的日志），成功记 success、首跳不记失败——重派不占 401 refresh slot，超时（时间预算已烧掉）与客户端断开不重派；② 熔断开启除 `circuit_threshold` 外还需 streak 跨至少 `circuit_persist`（默认 6s，"0" 关闭回纯计数），persist 只延迟新请求不再考虑该 provider 的时刻。成功重置 streak。锁定测试：`internal/targetexec/executor_test.go`（TestExecutorRedispatchesFastFailConnThen200 等 4 条、TestExecutorRedispatchesHTTP2ForceCloseThen200）、`internal/targetexec/r6_buffered_leg_fastfail_test.go`（BufferedLeg 的重派边界与 hook）、`internal/forward/r6_decisions_leg_test.go`、`internal/runtime/manager_health_test.go`（TestRecordFailurePersistGate*，fake clock）。
50. **全链失败终态落 request-log 行（`provider="(failover)"`），failover 链每一跳都落腿**：此前全链失败（代理回 502/429）不落任何非腿行，且腿只在「其后还有下一跳」时才写——已被应答的请求在列表里以一条孤立的 `failover leg` 行出现，像是客户端断开；最后一跳（终态失败的直接原因）的上游证据不落盘；Keys 用量、会话聚合、replay 这些排除 `attempt_only` 的面对它不可见。现状：终态应答另落一行普通行，`provider` 标 `(failover)` 表明它由代理产生、不对应任何上游，status/body/headers 是客户端实际收到的字节，请求体照常落盘使失败的请求仍可 replay；腿对每一跳都写并折入终态行。**有意承认的连带**：这些请求从此计入 Keys 用量与会话聚合的失败数（token 为 0），usage ledger 重建多出 `(failover)` 的零 token 桶。client 断开（499）与「无目标可试的转换错误 400」仍不落行。规则权威在 `docs/architecture/routing-and-failure.md` 的 attempt 行语义。锁定测试：`internal/forward/terminal_row_test.go`、`internal/app` 的 `TestForward_AllTargetsFailedFoldsLegsIntoTerminalRow`。

51. **凭据告警的第二个数据源＝转发路径证实的账号归因；首击即记录、跨 reload 保留、不持久化**：全局凭据横幅、Accounts 标记与 Schedule 徽标此前只读配额轮询的失败记录（`QuotaSyncErrs`），而控制台型 provider（step-plan / qwen-plan / mimo / static）的 `Quota()` 零 HTTP、永远成功——2026-11-25 step-plan 一个账号订阅失效，转发路径每笔都拿到证据并 failover，页面上却什么都没有。现状：executor 的三处账号归因（刷新后仍 401、账号停用码、订阅失效 message）各上报一条凭据拒绝（`runtime.Manager` 的 denials），admin 投影把它并入 `credential_alerts`、`quota[name].denial` 与 Schedule `credential` 徽标。几处有意的取舍：① **首次命中即记录**，不等熔断开路——与轮询路径「首次失败即记录」同口径，账号归因的证据（停用码、订阅 message、刷新后仍 401）本身是确定性的；② **该账号下一次 2xx 才清除**，reload 只按存活账号剪枝、unfreeze 不清——凭据不会因为别的东西 reload 了或操作员点了重试而恢复（health 是 config 耦合的调度态所以整表清空，这条是凭据的观测事实，刻意不同）；③ **不持久化**（同 syncErrs）：重启后由下一次命中或半开探针重新点亮；④ 同一账号两个来源都有时**轮询记录优先**（它带 provider 自己的错误文本），非凭据类的同步失败不遮蔽拒绝；⑤ **不记的**：`not-logged-in`（沿用横幅的既有裁定）、Auth 层失败（aqp mint 等，由轮询报告）、模型拒绝 / 配额冷却 / 网关拒绝 / 5xx；decisions selector 腿与 guard 判定 seam 不接入。曾否决的做法：把拒绝伪装成一次配额同步失败——step-plan 的轮询每 5 分钟成功一次，会把记录清掉，横幅最多亮 5 分钟并在熔断后闪烁。锁定测试：`internal/runtime` 的 `TestRecordCredentialDenial*`、`internal/targetexec` 的 `TestExecutorRecordsCredentialDenialOnlyForAccountAttributions`、`internal/admin` 的 `TestDashboardForwardCredentialDenials`、`internal/app` 的 `TestForward_CredentialDenialSurfacesInStatusE2E`、`internal/web/jstests`（pure 文案与优先级、uie2e 横幅族）。规则权威在 `docs/architecture/routing-and-failure.md` 的「凭据拒绝记录」、`docs/architecture/runtime-state.md` 与 `docs/web-api.md`。

52. **MCP 网关自有应答的失败三面同源留证；子进程 stderr 只以脱敏形式进运维面、永不进 HTTP 应答**（2026-11-26）—— `docs/architecture/mcp.md`「网关自有应答的失败留证」、同文「stdio 后端」

53. **并发上限按"可用性 + 在途账本"处理，不按时间冷却；明说的上限是事实，推断的只降不升并持续上探；全饱和等空位**（2026-11-26）—— `docs/architecture/routing-and-failure.md`「并发上限（在途门禁）」与 `docs/architecture/runtime-state.md`「账号并发账本」

54. **legacy SSE 上游 `endpoint` 事件声明的 POST 目标不做同源复验**：`mcp.ResolveEndpointURL` 只按 SSE 流自身的 URL 解析该事件里的引用（相对或绝对），不比对 scheme/host；此后每笔 POST 携带该上游的凭据头发往声明目标。与「跟随 3xx 到外域即拒绝」（`CheckNoCrossOriginRedirect`，规则见 `docs/architecture/mcp.md`）是两条不同的信任判定：重定向把**已注入的**凭据带向第三方，任何一跳外域都是泄露；而 endpoint 事件来自刚完成握手、本就持有同一凭据的上游，被指向的第三方收到的只会是本该发给该上游的帧，边际泄露≈0。强制同源会让「消息通道在独立域名」的合规 SSE 上游（GET 与 POST 拆在负载均衡/区域网关两侧的常见形态）整体不可用，故有意信任。若上游生态出现借 endpoint 事件外泄流量的实例，再改为同源校验并登记兼容性影响。

55. **停止读取的对端：客户端写入受本请求 `upstream_timeout` 截止时刻加尾宽限约束，跨过即放弃该流**（2026-11-27）—— `docs/architecture/routing-and-failure.md`「客户端写入上限（停止读取的对端）」与 `docs/architecture/protocol-conversion.md`「提交后流中止的归因日志」⑤
56. **网关拒绝不是凭据问题，但要有熔断**（2026-11-27，用户裁定）—— `docs/architecture/routing-and-failure.md`「普通转发的 403 归因」
57. **定价目录的刷新不在请求路径上等网络**（2026-11-27）：`/api/analytics` 与 `/api/sessions` 只读内存快照（上次刷新结果 → 启动时读入的磁盘缓存 → 空目录）；快照缺失或超过 TTL 时发起一次后台刷新（单飞、`p.lifecycle` 接纳、关停可中止），失败或刷新后仍陈旧则 1 分钟内不再重试，reload 换源即作废旧退避。**取舍**：刷新落地前的最初几个请求可能用陈旧价格（或尚未定价）计算成本，换取请求路径永不等待——此前 `pricingSnapshot` 在 `pricingMu` 下同步 `EnsureFresh`，缓存陈旧且源不可达时每个这样的请求都等完 fetch 超时（沙箱实测 5s/请求、上限 10s），UI 浏览器 e2e 的六个用例因此全红。与 models.dev 目录的 `initCatalog` / `refreshCatalogAsync` 是同一形状。锁定测试与规则权威见 `docs/web-api.md`「价格」一节。
58. **daemon 关停向 Web 端宣布重启，页面把它当状态而不是错误**（2026-11-27，用户裁定）—— `docs/frontend.md`「自动刷新 tick 盘点」与 `docs/web-api.md` 的 `/api/events` 行
59. **调度质量分的 TTFT 只取流式到达的应答，缓冲到达的应答不采样**（2026-11-28，11-27 日检）—— `docs/architecture/runtime-state.md`「Quality 打分」
60. **MCP 2026-07-28 版客户端的 `server/discover` 探测得到「无会话 400」，不实现该方法**（2026-11-28，11-27 日检）—— `docs/architecture/mcp.md`「聚合路由」
61. **LAT 与 TTFT 只对流式应答采样：均值 = 和 ÷ 样本数（`first_byte_count`），不是请求数**（2026-11-29，用户裁定「可以排除」+「LAT 同样只统计流式」）—— `docs/web-api.md`「延迟与失败口径」
62. **同协议透传也按供应商枚举归一 `reasoning_effort`，仅限声明了「透传形受限枚举」的 provider**（2026-11-29，11-28 日检）：`Plan.ConvertBody` 的契约是「同协议字节原样透传」，唯一例外是 chat→chat 请求的顶层 `reasoning_effort` 命中 `EffortProfile.Passthrough`（目前只有 step-plan：字段是透传形，但端点只认 low|medium|high，枚举外的值被静默忽略——2026-11-29 受控探测 `none`/`minimal`/`xhigh` 与不带字段同形）。此前枚举层只在 r→chat 转换里生效：2026-11-28 的 54 笔 `reasoning_effort:"none"` 原样到达 step-plan，客户端要「不推理」却拿到默认档推理（平均 ~6.8K 推理 token，同参数在 aqp/shopee 为 0；7 笔烧满 max_tokens，2 笔推理 1 万+ token 后被上游掐断）。现状：值字节按同一张表改写（none/minimal→low、xhigh/max→high），只动首个顶层同名成员的值，其余字节不变；枚举外/恒等映射/非字符串值/成员之前畸形 → 原样透传（返回原切片）。**刻意不做**：不扩到其他带枚举的 provider（它们的枚举是 r→chat 转换叠在 thinking switch 上的档位，chat 原生客户端直连厂商时发什么不是代理的事，也没有实测证据）；不产出转换诊断（与 r→chat 的枚举映射同口径，且 `strict_lossy` 把任何诊断码都当作拒绝理由，透传路径不该因此被跳过）；Messages 协议（anthropic→anthropic 透传的 `output_config.effort`）不动——服务端自己把 xhigh/max 映射为 high。
63. **服务端自己强关的连接按 context cause 归因为 `server closed`，不写成 `client disconnected`**（2026-11-30，11-29 日检）：net/http 对「对端离开」与「服务端自己关闭连接」都只用裸 `context.Canceled` 取消请求 ctx，executor 默认分不出——11-22 21:14 重启强关 37 条流、11-29 02:50 强关 2 条（各已生成 31–34 秒），归因行一律是 `client disconnected mid-stream`，与真正的客户端批量取消无法区分，日检只能拿 `[shutdown] HTTP drain exceeded … (in-flight handlers: N)` 的计数去对照反推。现状：transport gate 给每个已接纳请求派生 `context.WithCancelCause` 子 ctx，强关前先 `CancelInFlight` 以显式 cause 取消在途请求 ctx（drain 超时与 Serve 失败后的 teardown 两条路径），`context.Cause` 沿派生链传到 executor；显式 cause 在①③④的同一位置改打 Warn `server closed the client connection mid-stream … (<cause>)`，上游尚未应答就被强关的请求另打一行（此前完全无痕：无归因行、无 request log 行）。**取舍**：(a) 用「非 stdlib 默认 cause」的约定而不是共享 sentinel——`cli/serve` 的直接依赖被 archtest 闭合契约钉在 `config`/`logx`，生产方与消费方无法共享符号；前提（对端断连经 gate 仍是裸 `context.Canceled`）由真实连接的测试钉住，Go 升级若改了 net/http 的 cause 会先在测试里红。(b) 措辞是 `server closed the client connection (<cause>)` 而不是写死 `shutdown`——「为什么关闭」由 gate 的 cause 文案拥有，将来别的服务端关闭方不会被误标成关停。(c) 请求 ctx 上的 deadline（`context.DeadlineExceeded`）不算服务端关闭：它是超时不是断连，保持调用方 deadline 的旧归因。(d) 编排结果不变（`OutcomeClientGone`、不 failover、不计熔断），只改归因——强关的在途流本来就救不回来。
64. **被调用方 ctx 终止的 failover 链落一行收口，首个 hop 失败前离开的调用方仍静默**（2026-12-01，11-30 日检）：腿失败会打 `target N (…) failed (status <code>); trying next` 并写 attempt 行，之后调用方离开（对端断开或服务端强关）时链以 `OutcomeClientGone` 终止——无终态行、最后一腿留作未应答请求的独立行、live 事件 499，但 serve.log 里这条链的最后一句是 `trying next`，后面既没有 commit 行也没有失败行。11-30 三例（18:53:45 ×2、21:14:46）：compass 路径停顿，旧连接被 `PROTOCOL_ERROR` 打死后重派等新连接，客户端在等待中取消——日检只能靠索引里「有腿无已提交行」反推。现状：`forward.noteAbandonedChain` 在本 pass 已写过腿时落一行 `failover abandoned after N failed hop(s)`，归因沿用决策 63 的 cause 约定（对端离开 Info、没有 executor 行的站点上的服务端关闭 Warn；hop 已执行的服务端关闭已有 executor 自己的行，不重复）。**取舍**：(a) 没有任何 hop 失败就离开的调用方照旧不打行——没有打开的叙事需要收口，扇出型客户端的日常取消量级是每天数百条；(b) 终止点共四处：serveOnce 的两个出口（循环顶部守卫、executor 结果）与 forward 的两处等待中止（冷却等待、并发等位等待，腿数经 `serveResult.legs` 跨 pass 累加）；serveOnce 的两个出口统一成「置位 → 收口 → break」同一形状，由 archtest `TestServeOnceClosesEveryAbandonedChain` 钉住——循环顶部那个窗口只有微秒宽，行为测试驱动不到；(c) 不写 request-log 行：未应答请求「保留最新一腿独立成行」的查询契约不变，变的只有运行日志。
65. **MCP 交换被调用方终止不是网关失败：不答、不落行、不计错误，live 事件 499 + 一行归因**（2026-12-02，12-01 日检）—— `docs/architecture/mcp.md`「调用方终止的交换」
66. **上游用非 429 状态 + 配额措辞拒绝的请求按配额冷却 + failover 处理，腿带观测状态码与证据体**（2026-12-02，12-01 日检；沿用既有 body-proven quota 规则）：2026-12-01 00:03:05 aqp（compass）答 402 `{"retcode":40200,"message":"Project: <id>, no available budget"}`，路由原样提交给批处理客户端——同一账号下一笔（1 秒后）即 200，同路由其余五个账号（shopee×3、step-plan×2）照常。该 body 没有任何既有配额 marker，走不进 `ParseQuotaDenied`；补 `no available budget`（`quotaExhaustedMarkers`），命中即按配额耗尽分类（默认 `quota_cooldown`，无 reset hint）+ failover，末候选回代理自己的 429 限频终局而不透传 402——与 kimi-code 403、step-plan / OpenRouter / deepseek 402 同一路径。顺带补上该路径的腿证据：此前分支返回 `Result{Outcome: OutcomeRateLimited}` 不带状态码与体，forward 打 `failed (status 0)`、attempt 行读作「502, 0 bytes」（11-11 的腿证据修复只覆盖了 429/401/5xx/≥400 四条路径），现在与 429 分支同形带 `AttemptStatus`/`AttemptBody`。**取舍**：一例瞬时 402 也会让该账号冷却一个 `quota_cooldown`——这是该规则对所有 provider 既有的取舍（deepseek「余额不足」的瞬时 402 同此），换来的是预算真耗尽时不再有约 1/4 请求直透终态 402；冷却到期后第一个请求重新探它。契约见 `docs/backend-contracts.md` compass 节，锁定测试 `internal/targetexec` 的 `TestExecutor402AqpBudgetBodyRateLimits`、`TestClassify429` 与 `internal/app` 的 `TestForward_BodyProvenQuotaFailsOverE2E`。
67. **provider 的出站代理有正规的配置与清除入口；代理不可达只在展示层解释，错误串与 serve.log 原样保留**（2026-12-02）：起因是 codex 的 `proxy_url` 指向一个停掉的本机代理——配额同步连续失败 40 小时，界面上只见笼统的「Sync error」（实为被误标成 `Auth error`，见下），而要去掉这个代理只能手改 `~/.model-proxy/provider.json`。**三态入口**：`providers.<name>.proxy_url` 的语义不变（未设置=继承全局链、`off`=直连、URL=经该代理），入口层只多一个界面关键字 `inherit`（CLI `provider set <name> --proxy-url <URL|off|inherit>`；Web Accounts 页 provider 行的 ⚙ 设置浮层三选一）= 清除该键、回到继承，它不写进 store；两条入口都走既有的 store mutation（CLI `providerstore.Mutate`、Web `POST /api/config/edit kind=provider`——其标量白名单补上 `proxy_url` 与 `priority`，`null` 清除该键），不新增命令或端点。**展示层**：`upstreamproxy` 识别「代理拨号失败」（有 error 对象按类型 `net.OpError{Op:"proxyconnect"}`，只有文本按字符串），Web（`pure.js` 孪生）与 CLI 给出说明，原始错误串保留在后面：Web 的提示行四个要素齐全——哪个代理、原因、是不是该 provider 自己配的、怎么改；CLI（`serve status` 配额段、`usage`）只给哪个代理、原因与修法，归属半句不在 CLI 面（`CLI.md` 为准。2026-12-04 架构巡检：Go 侧为这半句备好的 `Unreachable.Owner`/`SetBy` 从未有调用方——只有 Web 孪生实现了它——经用户裁定删除，归属判定自此只有 `pure.js` 一份实现）；serve.log 的行文案与节奏不变（用户裁定）。**取舍**：(a) 代理不可达必须在凭据关键词**之前**判定——错误串带着目标 URL，codex 的 token 端点在 auth 主机上，按子串匹配会把它归成 `auth` 并对完好的凭据弹重登横幅（与决策 56「网关拒绝不是凭据问题」同类）；凭据横幅与 Schedule 的 credential 徽标不接这一类。(b) 归属判定（只有上面的 Web 提示行做，`pure.js proxySettingHost`）只比较地址（失败的 host:port 对该 provider `proxy_url` 的 host:port），不在展示层解析生效链——解析器在 daemon 的出站路径上，而「是不是这个 provider 自己设的」对一下地址就够准；对不上时如实说「不是该 provider 自己设的（继承自全局/环境/系统代理）」而不猜是哪一层。(c) 带 userinfo 的代理 URL 在一切展示面去掉 userinfo（`upstreamproxy.Redact`：`/api/config` 的 `provider_meta`、`/api/accounts`、CLI 回显、浮层预填）；浮层只提交改过的键，所以存储里的账号密码不会被一个「看起来没变」的保存覆盖掉。(d) 设置浮层是通用的 provider 设置表单（代理 + 优先级 + 计费 + 三个 base URL）而不是只有代理——这两处（每行一个 ⚙、通用表单）是用户未作答时按最佳判断定的，易改。(e) 顺带修掉两处既有缺口：provider 编辑接口把 `null` 标量写成字符串 `<nil>`（现在按文档约定清除该键）；CLI `serve status` 不解码 `SyncErr`，留有旧快照的失败同步被当成新鲜数字（现在标 `stale — latest sync failed`）。规则权威：`CLI.md` §22、`docs/web-api.md`（`/api/config` 的 `provider_meta`、`/api/config/edit` 的 provider 键、`/api/accounts` 的 `proxy_url`）、`docs/frontend.md`「Provider settings」「账号凭据失效提示」、`docs/architecture/runtime-state.md`「失败可见性」。

68. **调度粘滞的会话键接受请求体的 spec 会话字段；可信头优先，粗粒度标签靠后**（2026-12-03）：此前路由粘滞只认 `x-claude-code-session-id`（`cd2f3a6f` 划的边界：「仅观测与镜像，不进路由粘性」）。后果在 `load_balance` 下最重：OpenAI SDK 客户端不带自定义会话头，会话在 body 的 `prompt_cache_key` 里，对调度器而言就是「无会话」= 逐请求轮转——线上 `deepseek-v4.1-flash` 近 24h 56,518 笔全部 `schedule.source=load_balance`、零 `sticky`，会话内相邻请求 92.3% 换账号（6 个账号槽位、2 个模型）。**取法**（`forward.AffinityKey`，权威定义在 `docs/architecture/routing-and-failure.md`「会话键的取法」）：可信头 → `client_metadata.session_id` → `prompt_cache_key` → 允许列表里的其他会话头 → `metadata.user_id`，每个候选过 opaque-token 卫生，无效值跳过。**为什么不直接复用观测面的顺序**（允许列表头 → body 回落）：该客户端的会话头等于它每笔请求都相同的 `user` 字段——索引里最大的一个 session_id 一天 47,308 笔、占该路由 83.6% 的流量——头优先会把整批任务当成一个会话压到单个账号上；真正细的键是 `prompt_cache_key`（抽样 3,660 笔里 1,624 个不同值，单键最多 189 笔）。`metadata.user_id`（spec：「end user **或** session 的稳定标识」）同理排在最后。**边界**：该键只供调度粘滞——guard 的安全决策（拉黑表、repeat 拦截、会话分片检测）与 route_policy 的 latch / repeat_turn 仍只认可信头（`serveRequest.sessionKey`）。亲和是客户端给自己的请求指路，不是对它做的判决，所以「客户端可控」在这里可以接受。**取舍**：粗粒度键（按用户固定的 `metadata.user_id`、整批共用的会话头）会把该客户端的全部请求停到一个槽位，与 quota 下路由键把全部匿名流量停在同一个 provider 同形；quota 路由下无会话客户端也因此从「共享路由键」变成「各会话各粘各的」。锁定测试：`internal/forward/affinity_key_test.go`（优先级表、跨路由 pool 同键、latch 不受影响）、`internal/protocol/session_body_test.go`（`TestBodySessionIdentity`）、`internal/app/affinity_key_test.go`（`TestLoadBalanceStickyKeyFromBodySession`、`/debug/route` 预览同键）。

69. **粘滞 dwell 计空闲时间（自上一个响应结束起算）；load_balance 用独立的更长 dwell**（2026-12-03）：此前绑定时间戳只在调度时写入（唯一写入点 `Proxy.schedule`），dwell 实际是从上一个请求的**开始**算——响应本身超过 1 分钟，下一轮必然掉粘滞（该路由近 24h 有 12.2% 的响应超过 60 秒；会话内相邻请求 5.6% 的间隔超 60 秒，其中 35% 纯粹是上一个响应太长）。**改法**：`Schedule` 端口的第三个返回值报告调度器写了哪个绑定，forward 在每轮 serveOnce 返回后调 `Manager.RefreshSticky` 重新盖章——中途被清扫掉的条目写回（会话从未空闲）、同会话更晚的重新绑定不动、按 generation 门控；跨路由 pool（`#req` / `#ctx`）的绑定同样处理；`x-mp-sticky: off` 与 force-provider 不写也就不刷新。**为什么是两个 dwell**：同一个到期在两种策略下含义不同——quota 到期只是重新评估（差距不够不换），load_balance 到期直接换到下一槽位。`sticky_dwell` 调到 1m 是为了 quota 下空闲会话尽快回到首选 provider，对 load_balance 却意味着每次停顿都换槽位。新增 `scheduling.load_balance_dwell`（默认 30m；校验同 `sticky_dwell`，必须为正；Config 表单、`/api/config/edit kind=scheduling`、doctor 同步），`config.Scheduling.DwellFor` 是两者唯一的解析点，空闲清扫按每条绑定自己的路由策略取 dwell（`ScheduleInput.DwellForRoute`；nil = 全部沿用 `Dwell`）。锁定测试：`internal/runtime/manager_refresh_sticky_test.go`（刷新三态 + generation 门控）、`TestDecideOrderSweepsEachBindingByItsRouteDwell`、`internal/forward/affinity_key_test.go`（`TestServeRefreshesReportedBindingAtResponseEnd`）、`internal/app/affinity_key_test.go`（`TestStickyDwellStartsAtResponseEnd`；`TestStickyDwellRouteKeyedBindingStampedAtResponseEnd`——无会话键的路由键绑定同样在响应末盖一次章，之后保持粘滞的请求不刷新）、`internal/app/load_balance_dwell_test.go`。
70. **stdio 子进程的回收有界：包装进程的孙进程握着管道时，宽限一到就关本端管道返回，孙进程不杀**（2026-12-04，架构巡检）—— `docs/architecture/mcp.md`「回收有界」
71. **已提交的一跳按整跳墙钟计时：同目标 in-place retry 的等待不丢**（2026-12-04，12-03 日检）—— `docs/architecture/routing-and-failure.md`「跳的计时起点是首次派发」
72. **零字节的 2xx 流在调用方仍连着时同样合成协议原生错误终帧**（2026-12-04，12-03 日检，用户裁定「按 A 先做」）—— `docs/architecture/protocol-conversion.md`「同协议透传同样 fail-closed」与「提交后流中止的归因日志」
73. **anthropic 流的其余帧不是 usage 帧：逐 delta 重复的占位 usage 两侧账本都不计，终帧前中止的流不取 interim 读数**（2026-12-06，12-05 日检）—— `docs/architecture/protocol-conversion.md`「Usage」
74. **上游错误措辞各归其主：公共层只留共同语义，厂商方言由该厂商的翻译器翻成公共语义**（2026-12-07，12-06 日检；用户裁定「针对 provider 的特定的错误处理不应该放到公共的部分去做，而是由这个 provider 的实现来」「在公共层，只保留共同的语义和抽象」）—— `docs/architecture/routing-and-failure.md`「错误翻译协议」

75. **饱和的兄弟目标就是等空位的理由，不要求全链都不可用；等待层看得见调度在排链时丢掉的兄弟**（2026-12-08，12-07 日检）—— `docs/architecture/routing-and-failure.md`「并发上限（在途门禁）」「等待层目标来源」，锁定测试见 `docs/engineering/testing.md`
76. **全链失败在 serve.log 落一行收口：跳数与 pass 数都是整条请求的累计，状态就是客户端拿到的**（2026-12-08，12-07 日检）—— `docs/architecture/routing-and-failure.md`「跳过可观测」
