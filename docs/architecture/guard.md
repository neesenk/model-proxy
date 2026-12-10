# 出站安全扫描与审计（guard）

## 适用范围

修改 `internal/guard`（规则表、扫描器、路径分类、`Locate`）、`internal/guard/session`
（分片检测的会话窗口）、`internal/adjudicate`（AI 二次判定）、`internal/observe/seclog`
（安全审计日志），或 `internal/app` 的 guard 接线（`guard_wiring.go`、
`guard_adjudication.go`、`security_explain.go`、`observe_adapters.go` 的 `reconcileSecLog`）
与 `internal/forward/forward.go` 的 `runOutboundGuard` 时必读。

配置键、规则维护与用法见 README「出站安全扫描与审计（guard）」和 `config.yaml`；端点契约见
`docs/web-api.md`，命令见 `CLI.md` §19–§20；各包的边界与依赖方向见
`docs/architecture/overview.md`「请求执行链」。本文是 guard 规则与取舍的权威定义。

## 威胁模型与检测通道

针对提示注入偷凭据：恶意内容诱使 agent 读取 `~/.ssh/id_rsa`、`.env`、API key 后，最常见的
漏出通道是把秘密塞进发给 LLM 的请求——这道流量必经 model-proxy，因此代理在**转发前对请求
body 做一次出站扫描**（只扫请求，不扫响应）。agent 被诱导直接 curl/DNS 出网偷数据不经过
本代理，那是客户端沙箱的职责；guard 管的是「秘密混在发给 LLM 的请求里」这条通道。

guard 默认开启，而威胁模型内的恶意 agent 正是本地请求方——扫描本身对对抗性 body 必须有界
（「按次预算」），scanner 构建失败也不许拖垮启动（「构建与换代」）。

`internal/guard` 拥有嵌入式规则表 `rules.json`（53 条高置信秘密模式，46 条精选自 gitleaks
v8.28.0 并保留溯源与熵阈值，7 条本仓自有；上游带熵阈值的规则保留 Shannon 熵后置过滤压
误报）。检测通道：

- **规则表与自定义**（`guard.extra_patterns`）：高置信秘密模式；自定义规则只匹配明文，
  不参与编码通道。
- **known-secret 精确值变体集**：代理自身管理的凭据（池 key、OAuth token）的原文与
  base64/hex/url 编码形态，报 `known_secret`/`known_secret_encoded`——零误报构造。
- **编码逃逸**（`guard.decode`）：规则前缀的 base64 三对齐/hex 变体命中后，解码外围 token
  再过原规则（含熵过滤）；不解码任意 span，不碰 base64 图片等正常负载。
- **敏感路径信号**（`guard.paths`）：路径本身即高置信凭据位置的类别表（「路径类别表」）。
- **分片泄露检测**（`guard.session_scan`）：跨请求拼装 known-secret（「分片检测」）。

pattern 命中与 strong 路径命中在 `guard.adjudicate` 开启后可再经 AI 二次判定。

## 扫描器（`internal/guard`）

扫描器按生成期构建且不可变，随 `RuntimeSnapshot.Guard` 原子交换：Aho-Corasick 字面量预过滤 +
命中才精读的两阶段管线，known-secret 精确值变体集，规则前缀的 base64/hex 编码通道，敏感
路径类别表（路径字面量同为自动机 needle），对外是 span 去重的 `Scan`/`ScanPaths`/`Redact`
与双通道同体的 `ScanSecretsAndPaths`——live 请求路径用它让路径 gate 判定搭 secrets 扫描的
同一趟自动机 pass；standalone 的 `ScanPaths`/`ScanPathsContext` 保留 per-literal memchr gate
（单独立趟时 memchr 每字节便宜约 25 倍、字面量只有约 10 个，专用自动机 pass 反而更慢）。
known-secret 短于 12 字节不进扫描集（太容易与普通文本相撞）。

### 构建与换代

`buildGuardScanner`（`internal/app/guard_wiring.go`）在 `p.mu` 外编译（正则编译与变体
预计算不便宜），启动/reload 再在锁内换入不可变指针。它的错误只可能来自手工构造的未验证
`Config`（`validate` 在加载时已拒绝非法 `guard.extra_patterns`），三类入口对同一错误取两种
语义（决策 28，有意不对称）：

- **启动降级**（`NewProxyWithStatePath`）：先回退内置规则表 + known secrets（warn 一行），
  再失败则 `guardScanner = nil` 完全关闭出站 guard——这一行用 error 级记录
  （`logx.Errorf`）：安全控制关闭必须在 `log_level: error` 下也可见，是级别过滤的有意例外。
  理由：一个拒绝启动的代理比少了 guard 的代理更糟，且该错误在正常加载路径不可达。
- **换入侧一律 fail-closed 拒绝新代**：所有「已有可用 scanner 兜底」的入口——reload
  （`Proxy.Reload`）整次拒绝、保留旧 generation；OAuth 凭据重同步节拍保留旧 scanner 等下一拍。
  即：无服务可用时宁降级也要启动，有旧代/旧 scanner 兜底时绝不允许降级换入。

### known-secret 凭据值只进内存

代理自身管理的凭据以内存值形式进入 `guard.Scanner` 做出站精确匹配，不违反「凭据不进
config/代码/日志/测试输出」红线：匹配集永不落盘、不序列化、不进事件/DTO（命中只报
`known_secret` 类型名）（决策 15）。`known_secrets: false` 时扫描器不携带任何凭据值。

OAuth token 在 serve 期间进程内轮转（codex/aqp 原地刷新写回 auth 文件），因此 Proxy 另有
一个 lifecycle 循环（`guardSecretRefreshLoop`）按 `scheduling.quota_poll_interval` 节拍
（默认 5m，与 quota tracker 轮询同一节奏，不另起一套后台节拍；每拍重读，reload 改周期
无需重启）重收 OAuth auth 文件，最迟一个周期生效；轮转的间隙里旧值仍被扫描（无害，旧值已
失效）。重建只用当前代的池秘密基（reload-owned），I/O 期间发生的 reload 由代检查判废，
绝不跨代混用；文件 I/O 与构建在锁外，写锁内只换指针。

同一节拍还收集 provider 经 `provider.SecretReporter` 上报的**只存在于内存**的凭据：aqp 的
managed API key 是运行时经 SSO cookie mint 的，任何文件都不存；codex 的内存 access_token
也可能比文件新。这是 provider 凭据值的首次接口级暴露——例外成立的条件与扫描集相同：只读
内存、只为出站扫描、永不序列化/日志/落盘（未 mint/未缓存时上报空集）。

### 按次预算

对抗性 body 有界降级为漏报，不再无界耗时或内存（决策 26）。单次扫描的编码通道解码上限
256 次（`maxDecodesPerScan`）、命中声明上限 262144（`maxMatchesPerScan`）；Aho-Corasick
phase-1 在 append occurrence offset 时也立即限额，raw known、encoded known、probe 三层各自
最多 262144，低优先级 probe 不能挤占 known-secret；只需回答「是否命中」的 `ScanKnown`
不保存 offset，只留 raw/encoded 两个存在位。

对抗性构造（长 token run 内以字节间隔重复探针变体 → 滑动 span 每命中一次 8KiB 解码；重复
廉价 probe/秘密形状百万次 → phase-1 position 无界堆积或命中声明两两重叠检查）此前可把单
请求推到 100GB 级解码量、O(n²) 比较或与 body 命中数同比的额外内存。预算耗尽后对应通道
停止收集，方向是**有界漏报**（宁漏勿滥，与 redact 侧的宁滥勿缺相反）；`claimSet` 有序
不交区间集 + 流式正则迭代保证正常负载路径线性。锁定测试
`internal/guard/scanner_budget_test.go`。

## 动作评估（`internal/forward`）

`runOutboundGuard` 在请求体完整读取后、请求画像计算与所有 forward 分支之前对共享 body
扫描一次；纯决策 `EvaluateRequestGuard` 由 live 路径与 `/debug/route` 预览共用。

执行顺序：

1. **拉黑会话检查先于任何扫描**——被拉黑的会话不付扫描成本；拉黑表条目存活于产生它的
   配置之外（block 比 config 长寿，直到显式解除）。查表只认受信会话头（「会话身份」）。
2. **secrets 与 paths 两类扫描都完成后才统一评估响应动作**——同一请求同时命中两类时两类
   都计数/发事件/落审计（`secrets=block` 不短路 paths），响应动作 secrets 优先、`paths=block`
   只阻断 strong 命中。优先级：精确匹配拦截 > repeat 拦截 > `secrets=block`（仅当 pattern
   命中没有被延后给判定通道）> 分片补齐 > `paths=block`。
3. `guard.secrets`（log/redact/block/off）作用于 pattern 命中，`guard.paths`（log/block/off）
   作用于 strong 路径命中；redact 把命中替换为 `[REDACTED]` 后转发，block 以 400 拒绝；
   `secrets=off` 完全关停 secret 通道（含精确拦截与分片检测），`paths=off` 关停路径通道。

**拦截请求落 request log**：被 400 拒绝的 guard 终态经 `guardTerminal` 落一条 request-log
记录（状态 400 + 原始请求体 + 拒绝消息）——否则审计行的 request_id 指向空，Security 页
「查看原始请求」下钻没有证据（决策 37）。

### 命中永不含匹配内容

live event、`("guard", <名>)` 计数器、安全审计日志（seclog）只携带模式类型名/路径类别名，
匹配到的秘密字节只允许出现在 redact 后的转发 body 里（被替换为 `[REDACTED]`）。审计日志
因此可以安全长期保留（决策 17）。两处定向放宽：`/api/security/explain`（「explain 端点」）
与拦截记录的溯源显示（「精确匹配拦截」）；seclog 的 `Record` 契约同样禁止把命中内容夹带进
Reason/Evidence/Detail。

### 敏感路径：strong 与 weak

敏感路径命中按结构位置分 strong/weak（`guard.ScanPathsContext`，决策 23）：

- **strong**（只算工具调用侧）：路径出现在工具**调用侧**（anthropic `tool_use.input`、
  openai `tool_calls[].function.arguments`、responses `function_call.arguments`），即「agent
  发起读敏感文件动作」的 MCP Tool Poisoning 特征。按 `guard.paths` 处理。
- **weak**（正文/工具结果侧提及）**完全忽略**：工具**结果侧**（`tool_result.content`、
  `role:"tool"` content、`function_call_output.output`）与普通正文/user 消息里的路径只是
  文档/源码/报错里的「地址提及」，不是访问动作——结果里的真实秘密内容仍由 secret 通道
  精确匹配兜底。普通正文/user 消息提及同样是 weak——只是「发出去一个地址」，本身不是安全
  问题。

weak 完全忽略指不计数（`("guard", <类别>_text)` 计数器已随决策 23 移除：良性提及的计数
同样是噪音）、不发 live event、不 block、不落 seclog 审计记录，观测面只对 strong 生效。
用户语义：命令行/工具调用引用了这些路径上的文件，才可能是安全问题。weak 若发 live
event 会刷屏监控、若 block 会误伤正常负载、若落审计会让 Security 页被良性「地址提及」
淹没——用户实测 95%+ 记录是这类误报（主要误报源：agent 读代理自身 README/源码触发全
类别 strong 刷屏），训练操作者忽略审计页。

body 非合法 JSON 或结构识别失败时一律降级 weak（宁低勿高），绝不因识别失败升级为 strong。
历史日志中的 action=`log-weak` 与结果侧 strong 记录是本决策调整前写入的。锁定测试
`internal/guard/pathctx_test.go`、`internal/app/guard_runtime_integration_test.go`
（`TestGuardPaths_WeakTextNeverBlocks`、`TestGuardAudit_PersistsSecretAndPathRecords`）。

### 路径不支持 redact

`guard.paths` 只有 log/block/off——redact 会改写 `.env`、`~/.ssh` 等路径文本，破坏正常
编码负载（读 .env 是 agent 的合法工作）；要阻断用 block，默认 log 只要可见性（决策 16）。
`paths: redact` 在 config validate 即报错。

### 路径类别表

敏感路径表只保留「路径本身即高置信凭据位置、且内容不在已知凭据扫描集里」的类别
（`~/.ssh`、`~/.aws/credentials`、`~/.gnupg`、`~/.kube/config`、`~/.docker/config.json`、
`~/.config/gcloud`、`.env`，以及 ssh 类别下的裸密钥文件名 `id_rsa`、`id_ed25519`）（决策 35）。`~/.model-proxy` 曾作为 `proxy_creds` 类别在表内，
但它持有的正是代理自身管理的凭据（池 key、OAuth token）——这些值由 known-secret 通道按
**原文 + base64/hex/url 编码形态精确匹配**（功能定位本来就是「拿我们管理的密钥/token 的
内容去精确匹配」），path 字面量只会在良性引用（开发/配置代理时 config、日志、文档天天出现
`~/.model-proxy`）上额外报警，是精确通道之上的纯启发式噪音。退役后该目录的真实凭据泄露仍
由 known-secret 兜底；admin_token 等不在扫描集的文件失去路径信号，是有意接受的取舍。历史
审计日志中的 `proxy_creds` 记录由 explain 的静态说明表继续解释。锁定测试
`internal/guard/paths_test.go`（类别表即测试夹具）。

### 精确匹配拦截

`known_secret`/`known_secret_encoded`（代理自有凭据的原文/编码形态精确匹配，零误报构造）
与 `known_secret_fragmented`（跨请求拼装完成）不再按 `guard.secrets` 配置走 log/redact，
一律：审计记录（`action=block`，无 verdict——经典记录）+ 400 终态拒绝 + 会话入拉黑表（与
high verdict 共表，仅显式解除；**无头不拉黑**：无 `x-claude-code-session-id` 的请求只拦截不
拉黑）。执行无条件——不经 LLM 二次意见、没有配置动作能软化它（决策 37；分片补齐同族，
见「分片检测」）。

拦截决定放在双扫描（secret+path）之后：同一请求的 strong path 命中仍拿到自己的计数/事件/
审计记录，只有响应动作由拦截优先。`secrets=off` 仍完全关停 secret 通道（含精确拦截）。

**溯源显示（operator 要求）**：拦截记录与拉黑 Reason 携带命中凭据的来源标签
（`pool:<名>#<账号>/<字段>` / `oauth:<名>`（无池的裸名实例；池化为 `oauth:<名>#<账号>`）/ `memory:<名>`——身份字符串，由 providerbuild
采集、`guard.KnownIdentity` 在拦截时定位）与**掩码后的 key 片段**（头4…尾2，<8 字节全掩，
`maskSecretBytes` 同款）——这是决策 17 红线的定向放宽：掩码片段不可还原凭据，且完整请求
体本就在 admin-only 的 request log 里。

锁定测试 `internal/forward/forward_test.go`（`TestServeGuardExactMatchIntercepts`——含溯源
Detail 断言与 request-log 断言、`TestServeGuardFragmentedSecretBlock`）、
`internal/guard/scanner_test.go`（`TestKnownIdentity`）、
`internal/app/guard_runtime_integration_test.go`。

### 分片检测

单请求扫描挡不住把秘密拆成多段、每次请求带一段的偷法。`guard.session_scan` 开启、当前代
扫描器带 known secret、且请求声明会话时，forward 在该会话的有界状态上跑两条通道
（`internal/forward/forward.go` 同处运行，两条通道以本节定义为唯一权威；决策 21）：

- **① 相邻窗口精确拼接**：只在「拼接体命中而尾窗单独不命中、当前 body 单独不命中」时计
  fragmented。一个只存在于拼接体的命中必然跨越接缝，而 known-secret needle 最长为
  `Scanner.MaxKnownNeedleLen`，因此实现只扫描接缝区（尾窗末尾 + 当前 body 开头各
  MaxKnownNeedleLen-1 字节），判定与整段拼接扫描完全等价，但省掉每请求至多 64MiB+32KiB 的
  拼接拷贝；尾窗单独命中判定来自会话条目里 Add 时增量维护的缓存（截断或换代失效时回退
  重扫），不再每请求重扫尾窗。真实流量上本通道接近零命中（能转发的 body 都以 `{` 开头，
  ExtractModel 要求，两条 JSON 请求的分段在拼接处永远不可能字节相邻），但作为 fail-closed
  兜底保留。
- **② 按序最长前缀进度**（`ScanKnownFragment`，每段 ≥8 字节、只覆盖 known-secret 原文）
  ——覆盖分段各自落在单条请求 JSON 内部的真实拆分，是实际起作用的通道。某秘密跨请求补齐
  （或单请求出现完整值）时扫描器将其进度**刻意归零**并经 `reset` 返回值声明，存储层合并
  进度时对恰好这些下标取 0 而非元素级 max——否则陈旧进度会让后续 suffix 分段把同一秘密
  重复报成 fragmented（回归测试 `TestSessionScan_NoRefireAfterCompletion`）。

分片泄露的秘密横跨多条请求，没有任何单个 body 可以被改写——拼装完成
（`known_secret_fragmented`）一律记录 + 拦截补齐请求 + 拉黑会话，与所有精确匹配同族，
不再按 `guard.secrets` 档位区分（决策 21，决策 37 语义；历史上曾按 action 降级：旧版
redact 曾降级为 log、block 只拦补齐段）。此前的分段已放行，因为它们各自是不含完整秘密的
干净请求，单请求扫描无从拦截。锁定测试 `internal/forward/forward_test.go`
（`TestServeGuardFragmentedSecretBlock`）、`internal/app/guard_test.go`
（`TestSessionScan_RedactCompletionStillIntercepts`——redact 档同样 400 + 拉黑）。

**会话窗口存 redact 前原文**（决策 20）：窗口（store 由 `internal/guard/session` 拥有；
按 `x-claude-code-session-id`，每会话 32KiB 尾窗、LRU 256、≤8MiB）保存的是 redact 之前的
请求 body——存 redact 后形态会让后续分片检测失效（被抹掉的分段永远拼不回来）。这是内存
敏感性的有意取舍：窗口可能含凭据，因此只活在进程内存里（自带小锁，锁内不做 I/O，自动机
扫描在锁外），永不落盘/日志/序列化/API；有界性（截断即重置分片进度、LRU 整体淘汰）是它
的暴露上限。它不进 RuntimeSnapshot（跨代运行时观察态，参照 `MetricsStore`），reload 不
清空，避免 reload 抹掉在途会话的分片上下文。会话键是**客户端可控**的
`x-claude-code-session-id` 头：省略或轮转该头的 agent 永远不会进入本通道，256 个不同 id
即可挤空整个 LRU——它是对配合客户端的有界启发式，不是对有意规避者的检测保证——有界漏检，与扫描器的各资源上限同向；是有界内存的固有取舍，不是可修的缺陷。

### 会话身份

guard 域的安全决策——拉黑表查表/入表、repeat 拦截、分片检测、route_policy 的 latch——只
使用受信请求头 `x-claude-code-session-id`（`internal/forward/forward.go` 的
`trustedSessionHeader`，经 `protocol.HeaderSessionID` 做 opaque-token 卫生：空白、超长或含
控制字符/非 ASCII 的值视为无会话，坏身份不得静默归到错误的分组）（决策 20、36）。body
携带的会话身份（`protocol.SessionIDFromBody`：Codex `client_metadata.session_id`、OpenAI
`prompt_cache_key`、Anthropic `metadata.user_id`——Kimi Code 等严格按 OpenAI/Anthropic spec
实现的 agent 把会话 id 放在这些字段）是请求可写的，不进入安全决策：否则客户端能把一个
拉黑关联到别的会话。它只用于观测、判定 job 的 session 维度与调度粘滞的会话键
（取法见 `docs/architecture/routing-and-failure.md`「会话键的取法」）。观测面的会话 id
另有一套取法，两套维度对不上时的排查入口见 `docs/engineering/pitfalls.md` 条目 32。

## AI 二次判定（`internal/adjudicate`）

`internal/adjudicate` 负责 AI 二次判定（`guard.adjudicate`），包内保持纯粹：模型调用经
`Caller` 端口、观测副作用经 `Sink` 端口，由 `internal/app` 注入
（`internal/app/guard_adjudication.go`）。匹配内容（`Job.Hit`）只在内存中流转，永不
持久化/序列化/进 DTO。

判定对象是 pattern 命中（规则表/自定义/编码通道，非 known-secret 精确通道）与 strong 路径
命中（`paths=log` 档）：命中片段（±`context_bytes` 上下文，窗口内**其它** secret 命中先按
explain 同款掩码）异步发给 `guard.adjudicate.model` 指定的模型。known-secret 精确通道与
`secrets/paths=block` 的同步拦截不参与判定；`secrets=block` 在通道开启时对 pattern 命中
同样延后（由 LLM verdict 决定拦截，配置不再同步 400），通道关闭时保留同步拦截。

### 例外成立的条件

判定通道是「凭据不出机器」红线的显式 opt-in 例外（决策 36）：

1. 默认 off，模型由用户显式指定（开启即表示接受把命中片段发给指定模型，可用本地模型）。
2. 判定调用经**共享调度 seam**（`internal/app/model_call.go` 的 `modelExchange`）：
   与 forward 同一条 `Manager.DecideOrder` 排序 + 冷却/熔断/模型锁目标跳过 + pin 生效，
   判定用独立 sticky 槽 `guard-adjudicate:<model>`；每次 attempt 独立切预算——首 attempt
   拿剩余大头（慢而健康的判定模型能完成判定），后续 attempt 各保留 min(4s, 均分值) 份额，
   单个挂起/劣化目标吃不光整个预算；判定请求显式 `thinking disabled`——回复是短 JSON，
   扩展思考纯属延迟（实测 flash 档 15s → 2s）；成败/限频回写共享健康状态（429 与被翻译成限频的
   非 429 应答经同一分类入口 `targetexec.ClassifyFailure` + `DecideRateLimit`，条件与执行器相同；
   外层预算耗尽等价 client-cancel 不计数）。
   传输仍是 probe.Do 配方、**不进 forward transport 层**（自我递归触发 guard / 污染 request
   log/cache/stats/forward 统计）；全部目标冷却中 → 快速失败走 fail-open。
3. 发送的是最小片段而非整个 body。
4. 模型回复的 reason（判定逻辑 ≤200 字符）与 evidence（事实依据 ≤300 字符）都经 scrub
   （控制字符过滤 + 命中片段回显替换为 `[MASKED]`；scrub 为线性 8 字节窗口扫描，覆盖面以
   原始文本为准——原文中落在任一 ≥8 字节 hit 子串出现处的字节全部被掩，scrub 产出的掩码
   字面量不回读为文本）后才进审计/ring。`Caller` 的错误同样不得携带命中字节或请求内容
   片段。

### 三级判定与 fail-open

- **high**＝真实可用凭据外传/工具调用真实读取凭据文件 → 经典审计记录（`verdict=high`）+
  live event + `block_session` 时拉黑会话。
- **medium**＝形似风险但窗口内无法确证（触碰凭据路径的工具调用、歧义操作语境）→ 只落
  `verdict=medium` 审计记录，不拉黑、不发 live event。
- **low**＝占位符/夹具/文档示例/良性引用 → 忽略档：仅写全量 JSONL 留痕（每唯一内容一条）与
  `adjudicated_low` 计数器 + ring 可见，**不进 SQLite 查询库、不进 KPI 审计面**（重启后 UI
  里的 low 仅剩 ring 存活期）。
- **error/skipped**（调用失败/超时/队列满/单请求上限 4 个 job 之外的溢出/跨规则同内容去重
  吞掉的名字）→ **fail-open** 回经典立即记录（进 SQLite），绝不因判定器不可用而静音
  guard。

唯一的例外是关停：`Service.Close` 的宽限期届满后仍未派发的 job 被确定性跳过、不留任何
记录（在途调用被取消后按 error 落一条 fail-open 记录）。关闭时先停止接单并排空队列；
宽限期届满后取消在途模型调用、丢弃待派发任务。`Service.Close` 等待 worker 与缓存重放的
落盘和审计回调全部结束，之后 app 才排空审计日志（判定服务先 drain，verdict 侧的审计记录
不会 enqueue 进已 drain 的 logger）。

锁定测试 `internal/adjudicate/adjudicate_test.go`（high/medium/low/error、缓存、inflight、
队列满、scrub、持久化）、`internal/forward/guard_adjudication_test.go`、
`internal/app/guard_adjudication_integration_test.go`、`internal/cli/guard/guard_cli_test.go`、
`internal/web/handlers_read_test.go`；scrub 的覆盖面与线性实现另由
`internal/adjudicate/r6_scrub_test.go` 钉住。

### 入队与去重

服务拥有有界任务队列 + worker + 在途去重。入队时登记的去重键随任务入队，worker 在所有
退出路径释放该键。`Enqueue` 在检查关闭状态、选择去重键和发送任务的同一临界区内读取裁决
配置（决策 41）；worker 执行时按当时的启用状态、模型及拦截策略工作，以便排队期间的停用
或模型修改生效（reload 中途关掉通道时在途 job 被静默丢弃），verdict 缓存键使用实际执行的
模型。锁边：`adjudicate.Service.mu` 内可取 `Proxy.mu.RLock`（配置回调只读内存），Proxy 持锁
期间禁止进入裁决队列——约束见[运行态锁顺序](runtime-state.md#锁顺序)。

### verdict 缓存与用量

verdict 按 sha256(kind+rule+model+hit) LRU 缓存并持久化（`guard_verdicts.json`，只存
hash→verdict，无凭据内容）——历史回显只计费一次；error 不缓存；缓存重放不再触发 sink（每
唯一内容一条记录），high 例外：每次出现都刷新拦截表。

判定用量（calls/in/out tokens）与累计 low 计数持久化在 `guard_stats.json`（重启累计不清
零；low 计数覆盖缓存回放，行仍 ring-only）；KPI verdict 计数由服务端对 SQLite 聚合
（`/api/security` 的 `counts` 字段，窗口跟随查询），不再客户端数合并流——合并流含 ring
缓存重放、重启即漂移。

### 重复拦截

secret 类命中一旦被判定 high（fresh 或缓存重放），其命中字节的 sha256 进入持久化索引
`guard_blocked.json`（**只存 hash 与判定归属，绝不存命中字节**）。此后任何请求再携带相同
字节：同步拦截——400 终态（request log 留痕）+ 审计记录（action=block、verdict=high、携带
原判定的 reason/evidence/model）+ 会话入拉黑表（与精确匹配/高分判定共表，显式解除），
**不再发起第二次判定调用**——机制对齐 known-secret 精确匹配通道（内容级、零误报前提是
原判定本身）（决策 39）。path 类命中**不进**索引：短路径字面量跨上下文合法复现，路径判定
保持逐次。

repeat 拦截索引存活于产生它的配置之外：即使判定通道被关掉（例如为了停掉 LLM 开销），
已判定 high 的内容仍被拦截。锁定测试 `internal/adjudicate/adjudicate_test.go`（索引语义/
drain 合并）、`internal/app/guard_adjudication_integration_test.go`
（`TestGuardAdjudication_RepeatHighContentIntercepted`）、
`internal/forward/guard_adjudication_test.go`（`TestServeGuardRepeatBlockedWithChannelOff`）、
`internal/admin/read_test.go`（counts 聚合）。

### 拉黑表、解除与豁免

会话拉黑表持久化在 `guard_blocks.json`，high verdict 与精确匹配拦截共用，跨重启保留，
直至显式解除（`DELETE /api/security/blocks/<id>` / `guard unblock` / WebUI）。

**拉黑表的持久化修复 restart drain 竞态**：SIGINT 进程先关 listener 后 drain，晚写的高分
block 会被已启动的新进程下次写覆盖——blockStore 现按「上次已知盘面」合并收养晚写条目，
自身 Unblock 的移除不被复活（决策 39）。

**unblock 留痕**（决策 40 ①）：解除不再是无痕动作——拉黑的产生已在 verdict/精确匹配时刻
记录，没有解除记录，线索链会静默丢掉「谁重新放行了会话」。成功解除时 app 层写一条
`kind=unblock` 审计记录（Names=原 rule、RequestID=原触发请求、Detail 携带原拉黑的
kind/request/model 归属）+ 一条 guard live event；记录落当前代 seclog（audit 关闭时
JSONL/store 都没有，fail-soft：解除本身绝不因它失败）。unblock **不 join 请求行标注**——
它是会话级操作，不描述所指向的请求（挂在 200 请求上读作「该请求被解除」是歧义）；其可见
面是 Security feed（kind 徽章 ok 色，不进 Rule hits 计数）与拉黑卡。

**unblock 即终审**：拉黑条目记录判定背后的内容哈希与 verdict 缓存键，unblock 级联把
repeat 索引条目移入操作员豁免表 `guard_allowed.json`（同样字节不再拦截、不再送判，判定
模型永不翻案）并删除对应缓存键；豁免可审计可撤销（`guard allowed`/`guard disallow`、
`GET/DELETE /api/security/allowed`），撤销后内容回归逐次新判。拉黑表条目本身保持**删除
语义**——它是「当前拦谁」的执法状态表，不是历史表（历史由审计记录承载），且
restart-drain 收养围栏依赖「缺席=主动解除」的集合差。

## 安全审计日志（seclog）

`internal/observe/seclog` 是审计日志的叶子包：通过 modernc 纯 Go 驱动写 SQLite（与 stats
store 和 requestlog 索引采用相同的 WAL、busy_timeout 和单连接策略：WAL +
busy_timeout(250ms) + synchronous(NORMAL)，每个 handle 单连接），拥有审计事件 Record
schema（kind: secret/path/drift/unblock）。它只依赖 `logx` 与 `observe/logfile`。应用层只
注入纯值（命中名、动作、路由元数据），扫描、阈值与派发决策不进本包；drift 记录的
detail 只含客户端名与指针 host。

### 双层存储

`guard.audit` 的持久化分两层（决策 38）：

- **SQLite 可查询库** `security.db`（与 JSONL 同目录）是**唯一查询面**（`/api/security`、
  CLI audit、explain 的判定回读都查它），收录精确匹配、drift、medium/high、error/skipped。
- **全量 JSONL 留痕**（security-*.log，非阻塞队列、按大小+按天轮转、retention sweep、
  owner-only 权限与单 writer 由共享 `observe/logfile` sink 拥有）逐条收录**一切**记录
  （含 low）但不再被任何查询面读取，仅供 tail。

「忽略」意味着无查询面，不是无痕迹：低风险（low）判定因此「重启即无查询痕迹」——UI 的
low tile 计数来自内存 ring；这是忽略档的直接后果，用户已确认。

两层共享同一 retention 窗口（`Retention`/`DefaultRetention` 30 天，0＝两层都永久保留）：
JSONL 按轮转文件 mtime sweep，SQLite 按行 `ts` 删除（同一 sweep 节奏：启动、写入路径上
每小时、Shutdown drain 后各一次），两层同步过期。写入路径在 logfile 的 writer goroutine 内
双写（队列满统一丢弃计数；store 打不开降级为 JSONL-only 并告警——guard 与原始留痕不能
因为可查询半边不可用而停下）；查询是纯 SQL（newest-first、kind/from/to/limit/request_id，
Truncated 由同谓词 COUNT 精确判定）；`AppendSync` 供 CLI 绕开 daemon 同步双写（doctor
drift 去重依赖库里的行）。daemon 与 CLI 都是写者，争用写锁时 store 对 SQLite 的 BUSY 错误
做有限次退避重试；重试用尽后保留错误，JSONL 每条只追加一次。旧 JSONL 历史不导入新库
（文件原地保留）。

锁定测试 `internal/observe/seclog/seclog_test.go`（双写、low 排除、newest-first/limit/
Truncated、离线共存、权限）。

### reload 换代

`guard.audit` 开关与 `audit_path` 变更在 reload 时立即生效（off→on 当场开始写、on→off
当场停写、路径变更换新文件）。Logger 是 reload-owned：`internal/app/observe_adapters.go`
的 `reconcileSecLog` 在启动与每次 reload 按当前代调和（构建与 goroutine admission 在
`p.mu` 外），换代时旧 logger 先 drain 再关停，forward 只写请求自己快照
（`RuntimeSnapshot.SecLog`）里的 logger。

换代瞬间允许丢尾记录：在途请求若仍持旧快照 enqueue，旧 logger 已 drain 完，这几条尾记录
被静默丢弃（Enqueue 是非阻塞 offer，无人再消费）。审计日志是 best-effort 可见性通道，
绝不为持久化阻塞或失败请求路径（决策 19）。

### 判定记录取当前代

`adjudicationSink.emit`/`Medium`/`Low` 在 sink 回调里 `SnapshotRuntime()` 取**当前代**
`SecLog` 写审计记录，与红线 1「每个请求只捕获一次 `RuntimeSnapshot`、异步分支只用该
快照」的字面不同，有意为之（决策 42）：判定是请求外的异步通道，verdict 产生时原请求
可能已结束、其快照所属代可能已退役——写当前代保证记录落在活着的查询面上；若改持命中代
快照，迟到 verdict 会写进已 drain 的旧 logger 而被静默丢弃（「reload 换代」同款换代
窗口）。代价：reload 换代后到达的 verdict 记录落在新一代的审计目录/文件，归属代与命中代
可能不同——可观察语义不变（同一查询面），仅为落盘位置。

## explain 端点

`/api/security/explain` 是「命中永不含匹配内容」的显式例外边界，seclog 红线本身不变：
安全审计记录仍然永不携带命中内容（决策 34）。explain 端点（UI Security 页行内 analyze）
按需从 request_log 拉取该请求的 body、用当前代 guard scanner 重扫定位命中（字节 span +
路径 strong/weak + 规则 regex/source；`guard.Scanner.Locate` + `admin.Ports.LocateGuardHits`
端口，admin 不 import guard；实现 `internal/app/security_explain.go`）。例外成立的条件：

1. 不落盘、不进审计日志，只活在本次响应里。
2. 走与 `/api/requests/<id>` 相同的 admin 鉴权，派生自 admin 本就可完整读取的数据，不
   产生第二份持久副本。scanner 为 nil 时 fail-closed（没有分析，而不是空分析）。
3. secret 命中段在上下文中掩码为头4+…+尾2（<8 字节全掩），且上下文窗口内任何其它
   secret 命中同样掩码（path 命中的上下文可能夹带无关密钥）；path 字面量原文展示（路径
   非凭据，且「哪个文件」是 path 命中的核心信息）；上下文按 pre/hit/post 预切分返回，不
   暴露字节偏移（前端按 UTF-16 切片，偏移跨编码不可靠）。
4. 当前代 scanner 重扫不到的历史 name 标注 `located:false` 并附解释，不静默为空。
5. `known_secret_fragmented` 是跨请求检测，单条 body 不可重定位，返回 `cross_request` 状态
   而非伪造定位。

锁定测试 `internal/app/security_explain_test.go`、`internal/admin/read_test.go`
（`TestSecurityExplain*`）、`internal/web/handlers_read_test.go`
（`TestReadSecurityExplain`）。

## 请求行的 guard 关联

「unblock 留痕」与「请求行 guard 关联」是两个 operator 可观测性契约（决策 40）；
前者见「拉黑表、解除与豁免」。请求记录与判定/拦截记录的关联是**查询时 join**而非落盘
字段（决策 40 ②）：seclog 记录本就带 request_id（SQLite 有 `idx_audit_request`），admin 的
装饰查询端口（`guardJoinQueries`）
在 `/api/requests` summary 与 `/api/requests/<id>` 的 `guard` 字段按 request_id 批量 join
同步拦截（exact/fragmented/classic block、repeat）、异步判定 verdict（内存 ring 为 fresh
源含 low/cached，SQLite 库为持久源；重复条目合并为 ring 条目）与 unblock 留痕；request
log 的 JSONL/索引**零改动**（guard 状态不进请求日志格式），无审计源时 fail-soft 缺省。

同一请求命中多条规则的归并发生在**展示层**（审计库仍逐规则留痕——explain 按 name 定位、
repeat 拦截按内容索引、KPI 按判定计数都依赖逐条记录）：归并单位是**请求 × channel
（kind）**——Security feed 一行（`mergeSecurityFeed`：worst verdict 头条，per-rule
verdict/理由为行内 segments）、详情 guard 组一行（`guardMarksDetailHTML` 同语义：同
verdict+理由共享一行理由，异构逐段）；请求行徽标按 verdict 计数合并
（`judge·medium ×2`）。渲染细节见 `docs/frontend.md`。

锁定测试 `internal/admin/read_test.go`（`TestRequestLogQueriesGuardJoin`、
`TestRequestLogQueriesWithoutGuardSources`）、`internal/observe/seclog/store_test.go`
（`TestStoreQueryByRequestIDs`）、`internal/app/guard_adjudication_integration_test.go`
（`TestGuardAdjudication_HighVerdictBlocksAndUnblocks`——unblock 审计+事件）、
`internal/web/handlers_read_test.go`（kind=unblock/detail guard）、
`internal/web/jstests/pure.test.mjs`（徽标/详情/leaderboard 排除/feed 透传）。
