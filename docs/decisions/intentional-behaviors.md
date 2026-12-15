# 有意的失败与路由行为（决策索引）

这些行为容易在评审中被误认为 bug。**规则与取舍的权威定义在各条指向的模块专题里**（实现契约进 `docs/architecture/` 的对应专题，跨模块陷阱进 `docs/engineering/pitfalls.md`）；本文件只保留索引：每条一行，写明这条决策去了哪里。编号永不改变、不复用，历史「决策 N」引用照此解析；条目全文在 git 历史里。

共同原则：客户端通常是无人值守 agent，明确失败并允许重试优于静默返回不可用结果。

## 新增决策

1. 把规则、取舍与锁定测试写进所属模块的专题（跨模块的决策归主要 owner 的专题，其他专题一句话指过去），段首标 `（决策 N）`。
2. 在下表追加一行：`N. **一句话标题**（日期）—— \`专题路径\`「标签」`；标题写给想知道「这条在管什么」的读者，细节不进索引。
3. 改变既有决策时同步专题、实现注释与回归测试，并改索引行的标题；不删行、不改编号。

## 决策

1. **空 200 视为模型失败**—— `docs/architecture/routing-and-failure.md`「模型级失败」
2. **404 failover 并锁模型**—— `docs/architecture/routing-and-failure.md`「模型级失败」
3. **400/403 拒绝按证据归因**—— `docs/architecture/routing-and-failure.md`「错误翻译协议」「内容性拒绝不熔断」「模型级失败」
4. **Unsupported parameter 自动剥离一次**（已退役）—— 编号保留只为历史引用可解析；当前只保留 `developer_role`/`thinking_adaptive` 两条无状态一次性方言改写重试，见 `docs/architecture/routing-and-failure.md`「方言改写重试」
5. **daily/quota 429 使用长冷却**—— `docs/architecture/routing-and-failure.md`「429 分类」、`docs/architecture/runtime-state.md`「Freeze」「Unfreeze」
6. **冻结态恢复需要 config fingerprint**—— `docs/architecture/runtime-state.md`「Freeze」
7. **最后一个 target commit 上游错误**—— `docs/architecture/routing-and-failure.md`「模型级失败」
8. **Pin 是硬禁 failover**—— `docs/architecture/runtime-state.md`「Pin」
9. **请求感知二次 schedule 为空时回落原目标**—— `docs/architecture/request-routing.md`「改道」
10. **普通显式历史中的孤儿 tool 对原样透传；仅 previous_response_id miss 修复**—— `docs/architecture/protocol-conversion.md`「边界」
11. **wire verdict unknown 时维持透传**—— `docs/architecture/routing-and-failure.md`「基本路由语义」
12. **provider 级 wire 探测只把 404 与「模型/工具拒绝」400 判 no，其余 4xx 视为端点存在**—— `docs/architecture/routing-and-failure.md`「基本路由语义」
13. **Responses 跨协议 body 解析失败落 502 而非 400**—— `docs/architecture/protocol-conversion.md`「边界」
14. **唯一可转换 target 冷却中时立即 400 而非等待恢复**—— `docs/architecture/protocol-conversion.md`「边界」
15. **guard known-secret 凭据值进内存扫描器**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
16. **guard.paths 不支持 redact**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
17. **guard 命中永不含匹配内容**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
18. **cache key 基于 redact 后的 body**（已退役，2026-11-26 随 `4528bb39` 移除响应缓存）—— 编号保留只为历史引用可解析
19. **seclog 审计日志 reload 换代、换代瞬间允许丢尾记录**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
20. **guard 分片检测的会话窗口存 redact 前原文**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
21. **guard 分片命中＝精确匹配拦截**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
22. **apikey 池 keychain 模式不可用时 fail-closed，不回落明文**—— `docs/architecture/provider-pools.md`「凭据文件」
23. **guard.paths strong 只算工具调用侧；weak 完全忽略**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
24. **凭据存储单一开关：`credentials:` 驱动池与 OAuth 两侧，env 只覆盖 OAuth**—— `docs/architecture/provider-pools.md`「凭据文件」
25. **keychain→file 部分回迁：缺条目或身份不一致时保留元数据；显式 logout 跨模式清理**—— `docs/architecture/provider-pools.md`「凭据文件」「OAuth 账号池（aqp/codex）」
26. **guard 扫描按次预算**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
27. **keychain 条目超限（ErrEntryTooLarge）时懒迁移保留明文服务，不锁死账号**—— `docs/architecture/provider-pools.md`「OAuth 账号池（aqp/codex）」
28. **guard scanner 构建失败不对称策略**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
29. **模型级探测的分类口径与 provider 级刻意不同**—— `docs/architecture/routing-and-failure.md`「基本路由语义」
30. **anthropic 支持由 config 声明，不在 openai base 上探测或透传**—— `docs/architecture/routing-and-failure.md`「基本路由语义」
31. **无 probed-yes 替代腿时的有意透传**—— `docs/architecture/routing-and-failure.md`「基本路由语义」
32. **学习-重试家族的 fusion 覆盖范围**（已退役，2026-11-26 随 `4528bb39` 移除 fusion）—— 本条不再是现行契约，编号保留只为历史引用可解析；学习课程 `developer_role`/`thinking_adaptive` 现由各 provider 的 `ErrorTranslator` 认领、只在普通执行器路径生效，见 `docs/architecture/routing-and-failure.md`「错误翻译协议」

33. **响应 model 归一化以 calledModel 为唯一客户端可见名（含 `provider/model` 前缀形态）**—— `docs/architecture/protocol-conversion.md`「接线要求」
34. **`/api/security/explain` 例外边界**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
35. **path 检测类别表与 `proxy_creds` 退役**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
36. **guard AI 二次判定（`guard.adjudicate`）**（已退役）—— 编号保留只为历史引用可解析
37. **精确匹配拦截（known-secret 家族）**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
38. **安全审计双层存储**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
39. **high 判定内容拦截缓存（repeat interception）**（已退役）—— 编号保留只为历史引用可解析
40. **请求行 guard 关联**（已退役，随 Guard 子系统移除）—— 编号保留只为历史引用可解析
41. **裁决入队在准入临界区读取配置**（已退役）—— 编号保留只为历史引用可解析
42. **adjudicationSink 在 verdict 时刻取当前代 seclog**（已退役）—— 编号保留只为历史引用可解析
43. **同协议透传流截断时合成协议原生错误终态（不伪造成功终态）**—— `docs/architecture/protocol-conversion.md`「同协议透传同样 fail-closed」「提交后流中止的归因日志」
44. **login 真实探测的三态判定**—— `docs/backend-contracts.md`「OpenCode Go 套餐契约」、`CLI.md` §4
45. **eval.sample_rate 0 或缺省 = 默认 0.05**（已退役，2026-11-26 随 `4528bb39` 移除评估功能）—— 本条不再是现行契约，编号保留只为历史引用可解析

46. **models refresh 的 keep 规则按「确定性否定」收敛**—— `docs/architecture/routing-and-failure.md`「基本路由语义」
47. **规划级失败不计 escalation 坏运行；selector 决策按实际服务如实归因**（已退役，随智能请求路由移除）—— 编号保留只为历史引用可解析
48. **重复顶层键的 first/last-wins 分歧（流式快路径 vs 全量解析）**—— `docs/architecture/protocol-conversion.md`「边界」
49. **对外网络的连接噪音容忍：快失败重派 + 熔断 streak 持续门槛**—— `docs/architecture/routing-and-failure.md`「基本路由语义」
50. **全链失败终态落 request-log 行（`provider="(failover)"`），failover 链每一跳都落腿**—— `docs/architecture/routing-and-failure.md`「粘滞×可用性×配额 交互矩阵」
51. **凭据告警的第二个数据源＝转发路径证实的账号归因；首击即记录、跨 reload 保留、不持久化**—— `docs/architecture/routing-and-failure.md`「基本路由语义」「订阅失效归因」，字段契约见 `docs/web-api.md`
52. **MCP 网关自有应答的失败三面同源留证；子进程 stderr 只以脱敏形式进运维面、永不进 HTTP 应答**（2026-11-26）—— `docs/architecture/mcp.md`「网关自有应答的失败留证」、同文「stdio 后端」
53. **并发上限按"可用性 + 在途账本"处理，不按时间冷却；明说的上限是事实，推断的只降不升并持续上探；全饱和等空位，等空位按时间预算（`2 × retry_wait`）、抢输不耗轮次**（2026-11-26；预算改按时间计 2026-12-10，12-09 日检）—— `docs/architecture/routing-and-failure.md`「并发上限（在途门禁）」与 `docs/architecture/runtime-state.md`「账号并发账本」
54. **legacy SSE 上游 `endpoint` 事件声明的 POST 目标不做同源复验**—— `docs/architecture/mcp.md`「legacy `sse` transport（pinned 专用）」
55. **停止读取的对端：客户端写入受本请求 `upstream_timeout` 截止时刻加尾宽限约束，跨过即放弃该流**（2026-11-27）—— `docs/architecture/routing-and-failure.md`「客户端写入上限（停止读取的对端）」与 `docs/architecture/protocol-conversion.md`「提交后流中止的归因日志」⑤
56. **网关拒绝不是凭据问题，但要有熔断**（2026-11-27，用户裁定）—— `docs/architecture/routing-and-failure.md`「普通转发的 403 归因」
57. **定价目录的刷新不在请求路径上等网络**（2026-11-27）—— `docs/web-api.md`「Analytics 等价成本」
58. **daemon 关停向 Web 端宣布重启，页面把它当状态而不是错误**（2026-11-27，用户裁定）—— `docs/frontend.md`「自动刷新 tick 盘点」与 `docs/web-api.md` 的 `/api/events` 行
59. **调度质量分的 TTFT 只取流式到达的应答**（已退役，随 Quality 评分移除；看板 LAT/TTFT 统计仍遵守决策 61）—— 编号保留只为历史引用可解析
60. **MCP 2026-07-28 版客户端的 `server/discover` 探测得到「无会话 400」，不实现该方法**（2026-11-28，11-27 日检）—— `docs/architecture/mcp.md`「聚合路由」
61. **LAT 与 TTFT 只对流式应答采样：均值 = 和 ÷ 样本数（`first_byte_count`），不是请求数**（2026-11-29，用户裁定「可以排除」+「LAT 同样只统计流式」）—— `docs/web-api.md`「延迟与失败口径」
62. **同协议透传也按供应商枚举归一 `reasoning_effort`，仅限声明了「透传形受限枚举」的 provider**（2026-11-29，11-28 日检）—— `docs/architecture/protocol-conversion.md`「请求映射（Responses 方向）」
63. **服务端自己强关的连接按 context cause 归因为 `server closed`，不写成 `client disconnected`**（2026-11-30，11-29 日检）—— `docs/architecture/protocol-conversion.md`「提交后流中止的归因日志」
64. **被调用方 ctx 终止的 failover 链落一行收口，首个 hop 失败前离开的调用方仍静默**（2026-12-01，11-30 日检）—— `docs/architecture/protocol-conversion.md`「提交后流中止的归因日志」
65. **MCP 交换被调用方终止不是网关失败：不答、不落行、不计错误，live 事件 499 + 一行归因**（2026-12-02，12-01 日检）—— `docs/architecture/mcp.md`「调用方终止的交换」
66. **上游用非 429 状态 + 配额措辞拒绝的请求按配额冷却 + failover 处理，腿带观测状态码与证据体**（2026-12-02，12-01 日检；沿用既有 body-proven quota 规则）—— `docs/architecture/routing-and-failure.md`「基本路由语义」「错误翻译协议」
67. **provider 的出站代理有正规的配置与清除入口；代理不可达只在展示层解释，错误串与 serve.log 原样保留**（2026-12-02）—— `CLI.md` §22、`docs/web-api.md` 的 `/api/config/edit` 行、`docs/frontend.md`「Provider settings」、`docs/architecture/runtime-state.md`「失败可见性」
68. **调度粘滞的会话键接受请求体的 spec 会话字段；可信头优先，粗粒度标签靠后**（2026-12-03）—— `docs/architecture/routing-and-failure.md`「粘滞×可用性×配额 交互矩阵」
69. **粘滞 dwell 计空闲时间（自上一个响应结束起算）；load_balance 用独立的更长 dwell**（2026-12-03）—— `docs/architecture/routing-and-failure.md`「基本路由语义」、`docs/architecture/runtime-state.md`「Sticky」
70. **stdio 子进程的回收有界：包装进程的孙进程握着管道时，宽限一到就关本端管道返回，孙进程不杀**（2026-12-04，架构巡检）—— `docs/architecture/mcp.md`「回收有界」
71. **已提交的一跳按整跳墙钟计时：同目标 in-place retry 的等待不丢**（2026-12-04，12-03 日检）—— `docs/architecture/routing-and-failure.md`「跳的计时起点是首次派发」
72. **零字节的 2xx 流在调用方仍连着时同样合成协议原生错误终帧**（2026-12-04，12-03 日检，用户裁定「按 A 先做」）—— `docs/architecture/protocol-conversion.md`「同协议透传同样 fail-closed」与「提交后流中止的归因日志」
73. **anthropic 流的其余帧不是 usage 帧：逐 delta 重复的占位 usage 两侧账本都不计，终帧前中止的流不取 interim 读数**（2026-12-06，12-05 日检）—— `docs/architecture/protocol-conversion.md`「Usage」
74. **上游错误措辞各归其主：公共层只留共同语义，厂商方言由该厂商的翻译器翻成公共语义**（2026-12-07，12-06 日检；用户裁定「针对 provider 的特定的错误处理不应该放到公共的部分去做，而是由这个 provider 的实现来」「在公共层，只保留共同的语义和抽象」）—— `docs/architecture/routing-and-failure.md`「错误翻译协议」
75. **饱和的兄弟目标就是等空位的理由，不要求全链都不可用；等待层看得见调度在排链时丢掉的兄弟；醒来后的那一轮只去拿空位，不回头重试刚失败的目标**（2026-12-08，12-07 日检；后半句 2026-12-10 修订，12-09 日检）—— `docs/architecture/routing-and-failure.md`「并发上限（在途门禁）」「等待层目标来源」，锁定测试见 `docs/engineering/testing.md`
76. **全链失败在 serve.log 落一行收口：跳数与 pass 数都是整条请求的累计，状态就是客户端拿到的**（2026-12-08，12-07 日检）—— `docs/architecture/routing-and-failure.md`「跳过可观测」
77. **Step Plan 官方 Credit/allowed 快照参与统一可用性，显式拒绝不伪造零余额**（2026-12-09）—— `docs/backend-contracts.md`「StepFun Step Plan 契约」、`docs/architecture/runtime-state.md`「配额归一化」「Sticky」
78. **daemon 启动先用磁盘上的 models.dev 缓存（不论新旧），超过 TTL 才后台刷新，没有缓存才在监听前同步加载**（2026-12-10，12-09 日检）—— `docs/architecture/request-routing.md`「模块边界」
79. **aqp（compass）CQP key：手里有 key 就直接用，到期由后台换新；只有没有 key 时请求才同步换一次（共用、最多等 5 秒）；TTL 是配置项 `aqp_key_ttl`，默认 6h**（2026-12-10，12-09 日检）—— `docs/backend-contracts.md`「compass 网关契约（实测）」
80. **models.dev 目录由后台循环保持新鲜：缺失或过期就刷新，失败按 1 分钟退避重试；守护进程后台拉取的上限是 1 分钟，失败带各阶段耗时**（2026-12-10，12-09 日检）—— `docs/architecture/request-routing.md`「模块边界」
81. **models refresh：重复台账已记录的淘汰即终局——不进重试轮、不标 pending；首次淘汰仍走重试链并由下一次默认刷新复查一次**（2026-12-14，用户报告 shopee 刷新对 12 个恒定失败的模型反复重试）—— `docs/architecture/routing-and-failure.md`「基本路由语义」
82. **models refresh：默认刷新复用已配置且有完整可用缓存的模型，只探新模型、缺缓存、有瞬态未结论腿或本次从 `/models` 新下架的模型（`--force` / Shift+点击才全量重探）**（2026-12-14，用户指出上一次探测过的模型结果应缓存而非重复探测）—— `docs/architecture/routing-and-failure.md`「基本路由语义」
83. **落在已声明上限之下的并发拒绝是容量不是失败：账号按递增间隔短暂停派，请求不计重试轮次、只受等空位时间预算约束**（2026-12-15，12-14 日检）—— `docs/architecture/routing-and-failure.md`「并发上限（在途门禁）」
84. **reload 沿用 aqp 已 mint 的 key：同名账号、同一 mint 端点就把旧实例手里的 key 交给重建的实例（保留原 mint 时刻），不再在请求路径同步换新或提前重新换新**（2026-12-15，12-14 日检）—— `docs/backend-contracts.md`「compass 网关契约（实测）」
85. **上游转发连接只用 HTTP/1.1：每条在途流独占一条连接，HTTP/2 连接被重置不再连带掐断同连接上的其它流；空闲 30 秒回收、TLS 握手上限 20 秒**（2026-12-16，12-15 日检）—— `docs/architecture/routing-and-failure.md`「连接类快失败先重派再计数」

## 专题段落

曾是本文件的独立小节，内容已归位：

- **qwen-plan：用量仅控制台、不轮询**—— `docs/backend-contracts.md`「千问 Token Plan 个人版契约」
- **step-plan：Credit/调用资格经官方 `/usage` 测量并参与统一可用性（决策 77）、402 反应式冷却、订阅失效走账号归因**—— `docs/backend-contracts.md`「StepFun Step Plan 契约」、`docs/architecture/routing-and-failure.md`「订阅失效归因」
- **config `billing:` 是付费方式元数据，不门禁轮询/展示/调度**—— `docs/architecture/runtime-state.md`「调度分」（tier 档位）与「配额归一化」（轮询范围）
- **pin 命中被禁目标回落调度**—— `docs/architecture/runtime-state.md`「Pin」「Disabled models」
- **测试与观测行为**（生产包测试文件不受 DAG 检查、登录明文回显、live event 恰好投递一次、半开单飞不等待）—— `docs/engineering/testing.md`「架构 DAG 与交互合同」、`CLI.md` §4、`docs/architecture/observe.md`「Live events」、`docs/architecture/routing-and-failure.md`「基本路由语义」
- **Web 会话行为**（admin 会话 cookie 承载 token）—— `docs/web-api.md` 的 `/api/auth/session` 行

## 修改要求

- 改变任一决策必须同步更新所属专题、本文件的索引行、实现注释和回归测试。
- 扩大错误字符串匹配范围时必须增加至少一个正例和一个相邻语义负例。
- 新的自动请求改写必须说明作用域、次数上限、never-mutate 字段和可见日志。
