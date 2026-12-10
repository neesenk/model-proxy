# Web 前端页面与组件实现契约

目录级硬规则（设计系统、模式注册表、交互门框架、边界、样式约定、验证）见
`internal/web/assets/AGENTS.md`；API shape、状态字段与 mutation 语义归
`docs/web-api.md`。本文件承载各页面/组件的实现级行为契约——修改对应页面前
阅读相关小节；新增页面级行为归入本文件，不要回灌目录级 AGENTS.md。

## 自动刷新 tick 盘点

Status 5s（整页重渲染，双门）、Analytics 30s（仅 live 窗口——1h/today 预设与可解析的 Quota Window，后者的 to 随时钟走、窗口随重置滚动）、MCP Analytics 子标签 30s（仅 live 窗口——1h/today 预设；切出子标签停止、进入重武装）、Security 30s（loader 只重绘数据宿主、不重建工具栏）、Accounts 30s（后台失败走 stale 横幅；**操作中守卫**——pane 内有 disabled 按钮时跳过，避免打断 Test/测活/Test All 的进行态）、顶栏 header 5s（`maybeConnRefresh`：仅 dot+meta 文本经 `setConn` 单点写入、外加全局凭据横幅 `renderCredBanner`（topbar 下的 chrome 条，不重建面板 DOM）→ **门豁免**（钉在 jstests/autorefresh.test.mjs）；Status tab 激活时跳过避免重复 /api/status，横幅改由 Status 自己的 /api/status tick 喂）。**daemon 重启是宣布出来的，不是页面猜出来的**：页面唯一的长连接是 Live 页的 `/api/events` 订阅——11-26 四次重启里三次 drain 等满 8s，其中两次在途恰好只有这 1 个 handler。daemon 关停（进程服务器的 transport stop）时给每条事件流推最后一帧——`retry: 1000` + 具名 `shutdown` 事件（`event: shutdown`，data `{"type":"shutdown"}`）——然后结束该流（`observeevents.Hub.Shutdown` / `ServeEvents`；关停后才连上的订阅立即收到同一帧、不重放）；Web 页收到后进入**服务重启中**状态：`noteServerRestarting`（幂等）→ 顶栏 `warn` +「服务重启中…（自动重连）」、Live 空表提示「服务重启中，自动重连…」。重连由浏览器 EventSource 按帧里的 `retry` 自己做（每秒一次直到 daemon 回来，重连后照常重放事件环）——页面不写重连循环；流的 `onopen` 与任何一次成功的 API 响应都经 `noteServerBack` 结束重启中状态。状态期间 `setConn('err', …)` 统一降级为重启中、`setRefreshError` 不出「刷新失败」横幅（保留旧数据，清除不受影响）——各 loader 不需要知道重启这回事。落在 drain 中进程门禁上的请求得到类型化 503（`{"error":"server is shutting down","code":"shutting_down"}` + `Retry-After: 1`），`apiParse` 标成 `err.shuttingDown`，同样进入重启中状态；没被宣布的掉线仍按 `connection lost` 报。**取舍**（决策 58，用户裁定）：重连节奏由服务端一帧定死（1000ms），页面不提供手动重连——只有 daemon 自己能宣布重启。用户否决了两个替代方案：只让页面靠心跳失败后放开流（daemon 仍要等到下一次心跳，后台节流的页签会等满 deadline），以及关停期间对所有客户端保持监听统一回 503（改动面到 LLM 客户端，本次只做 Web 流程）。**恢复探测**（`startRestartProbe`）：重启中状态期间每秒 `/api/status`，首个应答即停并写回顶栏（HTTP 错误也算 daemon 回来了，只有连不上才继续探）——与顶栏心跳同为 chrome-only tick，沿用其交互门豁免。行为钉在 `jstests/uishutdown.test.mjs`（真实浏览器 + 沙箱 serve 的 stop → start），接线钉在 `jstests/liveevents.test.mjs`、探测 tick 钉在同文件。新增 tick 的强制规则（双门 + 停止钩子 + autorefresh.test.mjs 加钉）见 `internal/web/assets/AGENTS.md` 交互门一节。

## Loader 并发守卫（latest-wins）

可重入的 loader 一律带请求序号守卫：请求发起时取号，响应落地时比对，被更新请求 supersede 的响应不得写入任何状态。公共实现是 pure.js `seqGuard`（每个 loader 一个实例：`next()` 取本次请求的序号、`isLatest(token)` 判定仍是最新一次请求）。比对点在每个 `await` 之后、任何状态写入之前——数据、错误横幅、配额快照、timer 重武装都算写入；最新一次 load 拥有渲染、横幅与 timer；序号检查排在 background commit 门之前，被取代的后台 load 直接丢弃、不 park（交互门的入口门与 commit 门语义不变）。app.js 里所有 loader 守卫都经 `seqGuard`，这是唯一的写法，新增 loader 不得手写计数器（`jstests/r6_loaderguard.test.mjs` 的接线契约按形状拦截）：Requests `loadRequests`（列表响应、错误、会话池回调各一道）、Security `loadSecurity` / `loadSecurityRules`（各两道）、Takeover `loadTakeover`（两道）、MCP Analytics `loadMCPAnalytics`（落地一道；finally 里只有最新 load 清在途标志）、Keys 用量卡 `renderKeyUsage`（两道）、Analytics `renderAnalyticsTab`（`/api/status` 预取之后与 `/api/analytics` 响应之后各一道）、Accounts `loadAccountsData`（`/api/status` 之后、`/api/accounts`+`/api/tokens` 之后、catch 入口各一道）。非 loader 的两处请求守卫同样经 `seqGuard`：YAML 编辑器的防抖 lint `runYamlLint`（取号在"编辑器未挂载"的早退之后，成功与失败各一道）与 Takeover 确认弹窗预览的 `loadPreviewNow`（闭包内实例、每次开弹窗一份；取号在"未选任何东西"的早退之前，所以清空选择会作废在途预览；成功与失败各一道）。仍手写的只有 Takeover 模板编辑器预览的守卫 `tkPreviewSeq`（守卫实例随 modal 生命周期存在其 dataset 上，迁移需先决定实例归属）与时间线 tooltip 的 epoch 计数器，二者连同各 id 生成器在接线契约的豁免表里逐条带理由登记。

## 全局凭据横幅

`#cred-banner`（topbar 正下方、非 sticky——sticky 表头几何挂在 `--sticky-top` 上，第二块 sticky 条会破坏它；健康态整条 `hidden` 不占布局）。数据源是 `/api/status` 的 `credential_alerts`（后端已过滤为横幅级类别，见 `docs/web-api.md`：轮询侧的 session-expired/auth，以及转发路径为账号证实的 auth/account-disabled/plan-inactive），两个既有轮询喂它：非 Status tab 的顶栏 5s tick（`refreshConnIndicator`）与 Status tab 自己的 dashboard tick（Status 激活时 header tick 跳过），Accounts 页的 `loadAccountsData` 也会在 `accountsReqSeq` 守卫后把其 `/api/status` 响应同步喂给它（删账号/删 provider 后立清横幅，不必等下一个 5s tick）——任何 tab 上横幅在一个 tick 内出现/消失。文案与池键折叠唯一源是 pure.js `credentialBannerHTML`（session-expired 给 `model-proxy login <parent>` 命令、auth 提示换 key、plan-inactive 提示续费或移除账号、account-disabled 提示更换或移除账号——后两类的账号级事实只有转发路径看得到，其配额轮询永远成功；上游证据一律进 title；账号 label 未落地时回退 8 字符 id，首个 tick 触发 `ensureAccountLabels` 预取后自动升级）。**常驻至凭据恢复或账号移除**（轮询记录在后端同步成功或 reload 剪枝时自清、转发路径的拒绝记录在该账号下一次 2xx 或 reload 剪枝时自清 → `credential_alerts` 空 → 横幅移除），不可手动关闭——可行动告警不允许误关后遗忘；fetch 失败保留上次内容（stale-while-revalidate）。

## 请求表（三合一渲染、列几何、虚拟滚动）

**表内 tokens 单元的数字用 `fmtCompactNum` 压缩（<1K 原样、<10K 一位小数 K、<1M 整数 K、≥1M 一位小数 M；精确值进单元 title tooltip），cache read 带命中占比（两位小数、去尾零；≥80% `.tok-cache.hot` ok 色）；详情结构是三区分层：labeled meta strip（pure.js `requestMetaHTML`：when/call/result/route/size 五组小写标签 + mono 值，status 用彩色 badge，相对时间 T+/Δ 由 `requestRelTimeOpts` 从已加载列表按时间序推导、弹层无邻居时只显绝对时间）→ guard 轨迹（`guardMarksDetailHTML`，仅在有标注时渲染，挂在首条记录 meta 之后：与 meta strip 同一扁平语法——单个 `⚑ guard` 标签组，每条一行 verdict 徽章引导 + rule code + 归属〔judge/cached/action/kind〕+ 右缘时间，reason 单行省略号、全文〔reason+evidence+detail〕进 title tooltip；不嵌套卡片）→ 对话/原始 body（`chatViewHTML` + 折叠 raw bodies）；model 单元的 guard 徽标（`guardMarksHTML`，≤3 个 + 溢出计数：`⚑ block`/`judge·verdict`/`unblocked`，title 载 scrub 后 reason/溯源）；**failover 腿折叠**：`/api/requests` 列表把已配对的 attempt_only 腿（每个未 commit 的跳，最后一跳也在内）折入其已提交行或全链失败终态行（`provider="(failover)"`，status 502/429）——`persistedSummaryRow` 投影 `failed_hops` → `failedHops`，status 单元在状态徽标后追加 `⟲N` muted 徽章（`hopChainTitle` 悬停逐跳 provider/status/延迟，仅元数据——错误文本不进列表，证据在详情里）；列表里 `attemptOnly` 行只剩**未应答请求**（终态写出前客户端断开等无应答场景），整行 `subdue` 弱化 + `failover leg` muted 徽章（与 provider 单元的 shadow 徽章同族）；详情按 attempt 升序渲染（`orderDetailRecords`：先失败跳证据、后客户端实际收到的已提交应答），meta strip 的 `result` 组对腿记录保留同款徽章并追加 `leg` 组——说明空 request body 是存储契约而非数据丢失（response body 是失败证据，同 request_id 的 committed 行才有完整请求体）；腿记录的失败证据**首行**（`legFailureSummary`：首个非空行、空白折叠、160 字符截断）直接以 warn 色 `.leg-evidence` 呈现在 `result` 组内——auth 层失败（如 aqp mint 401 Session expired）不再以裸 502/空 body 面目出现（2026-11-11 盲区），全文仍在 raw response body 折叠面板；取「客户端应答」单条记录一律经 `committedRecordOf`（时间线摘录、replay body/model），不假设 `records[0]`。三张请求表是单一份实现**（pure.js `requestTableHeadHTML` + `requestRowHTML`）：Requests 标签页、Live 全量环、Live 会话视图共用同一列集（time · agent · session · status · model · provider · ms · tokens in/out + cache read），Live 只是数据源换成实时行；Requests 记录经 `persistedSummaryRow` 投影成合并行形态后进同一渲染器（`guard` 标注随行——服务端在 `/api/requests` summary 与 `/api/requests/<id>` 的 `guard` 键按 request_id join 安全审计轨迹，**前端不做第二次推导**；详情卡经 `detailRecordsHTML` 的 `opts.guard` 注入，弹层/live 详情不传时只渲染 meta strip）；改列/徽章/单元格语义只改这一处，三表同步生效。**列几何同样固定在这一处**：`requestTableHeadHTML` 输出 colgroup（八列百分比、合计 100%），styles.css 对三张请求表开 `table-layout: fixed`（窄屏 ≤720px 给 720px min-width，靠 `.card-body` 横向滚动而不是挤压列）——Requests 按窗口挂载行、Live 按 SSE 事件重渲染，auto layout 会按在场行重算列宽，滚动时列宽肉眼抖动；改列宽只改 colgroup。**摘要行单行省略 + 截断悬停全文**：三宿主（`#req-table`/`#live-table`/`#live-session-panel`）的直系 summary 行每列 nowrap+ellipsis（styles.css 直系子代选择器，status 单元 `.st` 除外——badge 芯片完整可见，既不折行也不省略，杜绝 `200…` 假截断，tooltip 同样跳过；详情行 `req-detail-row` 及其嵌套内容保持换行，spacer 行无内容不受影响）——放不下的列内容以省略号截断，app.js `reqTableCellTip`（document 级委托 mouseover）在**真实截断时**（`scrollWidth > clientWidth`）把单元全文动态补进 `title` tooltip，`data-tip-dyn` 标记区分动态与渲染器 title（session 链接/model/server/tool/token 明细的自带 title 永不被覆盖），每次悬停重估（resize 后不再截断即自动撤）；截断是布局结果，行 HTML 构建时不可知（虚拟滚动行进出 DOM、Live 逐 SSE 重渲染、列宽随窗口动），所以 title 只能在悬停时设置。bytes 列已移除（token 单元是有效信号）。**Requests 页是四个独立页面 + 共享引擎的架构**（`.req-layout` 网格 210px+1fr 侧边栏与两页宿主 `#req-log-view`/`#req-live-view`；≤720px 侧栏折为换行 chip 行）。四个页面——`model_all` / `model_live` / `mcp_all` / `mcp_live`——各是一个 page 配置对象（`REQUESTS_PAGES`：查询 kind、会话池来源〔`sessions` 聚合 vs `kind=mcp` 记录推导〕、环过滤谓词 `ringIn`、表头/会话视图 opts、详情 kind 提示、replay 开关、placeholder 措辞）+ **每页独立状态**（`logPageState`：过滤器/facets/记录/drill pin；`livePageState`：会话选择/记录/聚合/池/optionsKey/bootPin——跨页永不拷贝，各页恢复自己的现场）。**没有任何代码读流标志分支**：域决策全部在 page 配置槽里，引擎（log 表+虚拟滚动、SSE 环、详情视图）经 `activeRequestsPage()` 消费当前页配置。**路由器 `navigateRequestsPage` 是「当前挂载哪页」的唯一写入者**（`activeRequestsPageKey`）：侧栏点击、hashchange、boot、tab 重进全部经它——mount/unmount/sync 只有一套顺序（历史上按路径各写一份的顺序漂移正是 flip/重渲染/池污染一类 bug 的温床）。**宿主独占**：切页时出让侧宿主 `innerHTML=''`（真 unmount，页状态留在切片里）——隐藏但存活的旧挂载会留下一套可交互的陈旧控件（隐形表格里吃点击）。侧栏导航按流分组（`Model`/`MCP` 组，各 `Log`/`Live` 两项），点击即 `navigateRequestsPage(key, {push:true})`；高亮与组标 `data-on` 由 `syncReqNav` 按页 key 推导。**MCP 会话查找是原生功能**（不是 Model 机制的搬运）：MCP 流的 session 选项来自已加载的 MCP 记录自身（`/api/sessions` 聚合是 LLM-only，MCP 不读它）——**两页共用同一池源**（page 配置 `pool` 槽，log 与 live 页同值）：MCP 流的持久化池 = 独立 `kind=mcp&limit=500` 无过滤查询（`mcpPoolFromRecords` 去重出 `{session_id, last_ts}`）。mcp_all 的 Session combobox 读页切片 `sessionPool`（`loadRequests` 与表格查询**并行**拉池、PAGE-GUARDED 回写并重写选项；已加载记录仅作池在途时的 fallback——浏览窗口小、过滤器收窄、滚动分页迟到，从记录推导会少列会话）；mcp_live combobox = 环内当前流的行 + 同一池（`loadLiveSessionPool`）。**池响应带跨页守卫**——在途的 `/api/sessions`（Model）或 `kind=mcp` 池查询在落地时若页已切换必须丢弃，否则迟到的 Model 会话会灌进 MCP combobox〔下拉选项可来自 liveRows，「选项已出现」不代表池响应已落地〕，`onLiveSessionChange` 的池半边同样守卫；会话视图的持久化拉取带 `kind=`（MCP 会话只显 MCP 交换）；**会话视图（`sessionViewHTML`/`sessionSummaryHTML`，Live 会话面板与 Log 会话摘要共用）与 Live 会话面板表头都随流切域**——MCP 流传 `mcp` opt：表头用 8 列 Server/Tool/Account 几何（`requestTableHeadHTML({mcp})`，漏传会把 8 列 Model 表头盖在 MCP 行上、列错位且读作 Model 视图）、chips 无 token/成本（MCP 交换无用量）、身份行 server/account 而非 provider/model。流切换清会话选择（两侧会话 id 语义不同、不互通）。shadow 过滤器已从工具行移除（控制项与查询参数都不再发送，legacy hash 值解析后惰性）。**分钟级时间筛选**（两个 log 页工具行的 `#req-time-wrap`；live 页无此控件——流式尾巴没有历史窗口语义）：markup 唯一源 pure.js `requestTimePickerHTML`（`.tr-*` 同族：单月日历 + Hour/Minute 级联下拉 + Clear，`data-popup` 契约挂齐），语义是**级联单点选择而非范围**——选到哪级生效到哪级：日=整天 00:00:00–23:59:59、日+时=整小时、日+时+分=该分钟（闭区间，pure.js `requestTimeBounds` 按粒度 +86399/+3599/+59 换算 /api/requests 的 from/to unix 秒，本地时区起算）。可查窗口＝热窗（`request_log.hot_retention`，见 `docs/web-api.md` 的 `/api/requests` 行）：选到热窗之前的日期结果为空，滚出热窗的记录下钻 404、analyze 落 `not_found`。生效值是状态自有键 `filters.time`（编码 `YYYY-MM-DD[THH[:MM]]`，hash `time` 键携带、派生 from/to 不进 hash；Hour 清空连带清 Minute——级联不可跳级）：每次选择（日点选/时/分/Clear）改值后走 refresh 即时生效，popover **跨选择保持打开**（day→hour→minute 一次完成），Esc/外点只关闭不改过滤（同 Status tokens 选择器契约，文档级 keydown/capture-click 监听器开时挂、关时卸）；值非自由输入控件——`syncRequestsFreeControls` 以重绘 `#req-time-wrap` 完成同步（hash 步进后触发钮标签跟随）。翻页不变式：已载记录全在窗口内，`reqLoadOlder` 的键集游标 `to`（已载最旧秒）恒 ≤ 窗口 to——覆盖只会收紧，窗口 from 经 `reqFilterParams` 随行、短页自然终止翻页。流即 `/api/requests` 的 `kind=` 参数——同一张表、同一套过滤器服务 LLM 转发日志与 MCP 网关日志（`request_log.mcp_split` 开启时 kind=mcp 读拆分流）。model 输入 placeholder 换 "All Servers"（MCP 记录的 exposed 是服务器名）；agent 过滤器照常工作（MCP 记录的 agent 来自 clientInfo/UA 归属）。流选择随 URL hash 保持（视图身份骑在 hash SEGMENT 上：`#requests/model_all` | `model_live` | `mcp_all` | `mcp_live`，app.js `requestsViewKey/FromKey`/`normalizeRequestsHash`；query 只带过滤器键，`stream` 不再是查询参数——旧形态〔裸 `#requests`、`#requests/live`、`?stream=mcp`、`#status/live`〕在 boot/hashchange 原地重写为 canonical segment）。hashchange 路径统一经路由器：跨页跳转 `navigateRequestsPage`，**同页 Back/Forward 强制重挂载该页**（历史驱动的精化不再原地 apply——见下）。**session 下钻是导航**：combobox 选择/行 session 链接点击用 `updateRequestsHash(true)` push 新历史条目（log 页），`onLiveSessionChange` 同样 push（live 页）——否则 replaceState 会改写 tab 的唯一历史条目，Back 直接跳出 Requests tab。**Chrome 同文档历史的表单恢复**会在 Back 后异步把 select 恢复成 push 时刻的快照（无 JS 事件、无 DOM mutation），`scheduleFormRestoreGuard` 在每次 log 挂载后 4s 内每 100ms 重申页状态的控件值（**持焦点的控件跳过**——Chrome 的异步恢复从不持焦点，持焦点即用户在守卫窗口内键入，回写会擦掉未提交文本）；同页历史精化也因此改为**清宿主重挂载**（新控件脱离恢复名单，且裸 segment 用 `clearLogFilters` 归零过滤切片再挂载）。MCP 流的表头与行单元格换 MCP 域语义（同一渲染器、**MCP 专属 8 列几何**，`requestTableHeadHTML({mcp})`/`requestRowHTML` 的 `mcp` opt）：Model→**Server**（exposed=服务器名）、Server 右侧新增 **Tool** 列（tools/call 的客户端视角工具名，route 行为 canonical 名；数据源是 summary/live end 事件的 `tool` 字段——`persistedSummaryRow`/`applyLiveEvent`/`mergeLiveAndPersistedRow` 投影，live 行在 start 阶段悬 `…`、end 落地后填充；协议流量〔initialize/tools/list/ping〕与老记录显示 `—`；单元格用 `.cell-model` 的 nowrap+ellipsis，全名进 title）、Provider→**Account**（池虚拟账号 id）、**无 token 列**（MCP 交换无用量，会话查找才是分析轴）——LLM 术语不出现在 MCP 表里。详情下钻带 `kind=mcp` 路由提示（`requestDetailURL`，全部调用点统一经它——log 行展开、drill、时间线 tooltip 与 **live 行详情弹层 `fetchLiveDetail`**）：MCP id 不在 requests 索引里，无提示时会先付 requests 流的尾部扫描兜底再走拆分流 fallthrough，提示后直读拆分流（毫秒级）。**client-gone 499 的 live 行照常取详情**（`applyLiveEvent` 的 end 分支不对任何终态预置 not-logged；`pure.js CLIENT_GONE_STATUS`/`notLoggedHint`）：终局 499 = 管线只发终局事件、不写终态行——断开前已有失败跳时该 id 留有 `attempt_only` 腿行，`/api/requests/<id>` 命中即由弹层展示；一行都没有时 404 经 `detailFetchState` 回落为 not-logged，提示仍是 “client cancelled before commit — no request-log record”。与其他未落盘终局（unrouted-model 502/400）走同一条 fetch→404 中性提示路径；差别只在显式重开：取过且 404 的 499 保留 not-logged 标记、不再发请求（确实无记录），其余状态（含取详情出错的 499）照旧清掉重试（`detailReopenState`）。导航项命名 `All Requests` / `Live Requests`，Live 卡无标题栏（侧边栏已命名视图，标题只会重复）。MCP 记录的详情展开复用同一 `detailRecordsHTML`——JSON-RPC body 不解析为对话（`chatViewHTML` 返回空），自动回落 raw body 折叠视图，meta strip 的 call 组显示 JSON-RPC method + `/mcp/<name>` path（tools/call 记录另在 method 后并列 `tool` 名）。

**Requests 表是虚拟滚动的**（app.js `reqVirt` 一套：`reqReconcile`/`reqFrame`/`reqLoadOlder`）：列表折叠后 request_id 在行集内恒唯一（配对腿折入已提交行、未应答腿每 id 恰一行），`v.byId`/行池/`mergeRecordsPages` 的按 id 键控因此无碰撞。浏览默认只拉 50 条（session 下钻首拉 500），滚动近底用相同过滤参数 + `to=<已加载最旧秒>` 键集分页拉更旧一页（边界秒重拉、`mergeRecordsPages` 按 id 去重，pure.js；累计 1000 封顶），DOM 只保留视口窗口内的行（spacer 行 `.req-spacer` 撑住滚动几何，测量高度进 offsets、未测行用滑动均值估计）；行节点按 id 池化复用（`reqRowNode`），**展开详情的行钉住不卸载**（详情的分块 body 状态活在 DOM 节点上），时间线跳转经 `reqRowForId` 先挂载（reveal pin 防被窗口移动卸载），再在详情填充后按行实时 rect 瞬时跳转（`behavior:auto`——平滑滚动会被窗口 reconcile 的 replaceChildren 中途取消，rAF 等待在后台标签页挂死，offsets 定位受未测行估算误差累积偏移）；只在展开且行在视口外时滚动，收起或行已可见不动页面（否则会拽动 sticky Trace 卡下的光标位置）；表格重建时 `reqTearDown` 沿池清理 chunk/raw-body 注册表（池化节点可能已脱离容器，不能只扫容器）。滚动监听是 document 级 capture + rAF 合帧（scroll 不冒泡，同 `wireBodyChunks` 惯例）；加载失败保留旧行、hint 行报错并 2.5s 退避重试；整页记录全部落在边界秒（同秒记录数 > pageSize）导致 `mergeRecordsPages` 零新增时同样走该退避，不会无退避热循环重拉同一页。

## Security 页数据面

**Security 页的数据面是两个异构源的合并**：审计半边（/api/security，30d 持久）携带服务端过滤 kind/from/limit（kind/range/limit 由控件驱动，"show more" 逐级加深到 1000 上限，换窗口重置），AI 半边（/api/security/adjudications，内存 ring 256、重启清零）只做客户端过滤。合并唯一发生在 pure.js `mergeSecurityFeed`：fresh（未命中缓存）verdict 同时落审计记录与 ring，按 request_id+kind+verdict+rule 折叠进审计行（judge model/cached/sessionId 随行）；ring-only 行（缓存命中、重启残留）保留 ai· 行；**同请求同 channel（kind）的行再归并为一行**——worst verdict 头条徽章、names 连接、per-rule verdict/理由为行内 segments（`securitySegmentsHTML` 渲染，单段行不渲染 segments）（审计库仍逐规则留痕，explain/repeat 不受影响）。请求行徽标按 (kind, verdict) 计数合并（`groupGuardMarks`，`judge·error ×2`，各规则理由并入 title tooltip）；详情 guard 组同 channel 一行、异构 verdict/理由逐段（`guardMarksDetailHTML`）。KPI verdict 计数**必须**来自 `/api/security` 的服务端 `counts` 字段（SQL 聚合 + 判定服务累计 low 计数）——不得退回客户端数合并流（合并流含 ring 缓存重放行，重启即漂移；pure.js `securityKpisHTML(blocks, counts, stats, on, countsError)` 的第二参就是 counts 对象）；聚合查询失败时响应缺省 `counts` 并带 `counts_error` 固定标记，verdict 三瓦片渲染「—」（描述行载该标记）而非误导性全零，blocked/llm 瓦片不受影响；KPI 渲染走公共瓦片组件（`.kpi-grid`/`.kpi`，Dashboard/Analytics/Security 三页同一设计系统样式，新增 KPI 位不得造私有样式）；**feed 永不渲染 low 行**（`renderSecurityFeed` 在过滤链首位硬过滤 `verdict !== 'low'`：判定已忽略的命中进列表就是噪音；low 只存在于 Rule hits 计数与 JSONL 留痕，**KPI strip 也不渲染 low**——suppressed 噪音不进摘要位），verdict 过滤器枚举因此是 high/medium/error/skipped（无 low 选项；`securityFilterFromQuery` 把 `verdict=low` 当非法值降级为不过滤，stale 书签不产生空列表）。llm 用量 stat 只在判定通道开启或有历史用量时渲染，否则显示单个 off stat。三个 loader（audit/adjudications/blocks）刷新失败保留旧数据并经 `securityRefreshOk/Fail` 聚合进 `setRefreshError` 横幅，仅首次加载（无任何数据）允许内联错误；第四个 loader `loadSecurityRules` 用**固定参数**（无 kind、无 from、limit=1000）拉自己的审计切片喂 Rule hits 排行榜——Activity 的 kind/range 是 feed 查询的服务端过滤，复用该响应会让 feed 过滤器悄悄改掉排行榜计数（收窄 feed 到 path 就从运维视图里抹掉全部 secret 规则），排行榜与 feed 过滤器唯一允许的耦合方向是行点击下钻。**Rule hits 是 Activity 卡内的折叠区**（`#sec-rules` details + `#sec-rules-body` 宿主，位于 legend 与 feed 表之间、其过滤对象正下方）：`renderRuleLeaderboard` 只重写 body div，`<details>` 的开合状态归用户所有、数据刷新不得重置；排行榜为空时整个 section `hidden`。响应级 hint（skipped 行数、guard.audit 关闭说明）存模块状态由 `renderSecurityFeed` 统一渲染，不得 insertAdjacentHTML 直插（会被下一次 innerHTML 重建抹掉）。verdict 枚举是 high/medium/low/error/skipped（medium 徽章 warn 色，explain 判定块带 reason+evidence 两段；low 徽章只出现在 explain 的判定块里——同请求的 ring low 判定仍会在展开视图中显示，feed 列表本身无 low 行）；feed 行 detail 列直显 LLM 的 reason/evidence 原文与精确匹配溯源（detail），不做程序侧转述。带 request_id 的 secret/path 行有 req 下钻链接（`#requests/model_all?request=<id>&kind=&name=`）：Requests 页顶部渲染 pinned 卡（`applyRequestDrill`）——explain 高亮定位 + 完整请求详情（复用 `detailRecordsHTML`），独立于列表过滤器；被拦截的 400 请求也落 request log，下钻同样可达。feed 表带 session 列（合并行 `sessionId`，缩写 `shortSessionId`、title 全量）：session 单元是 session-link，经 `#requests/model_all?session=…` hash 下钻跳转（与 Blocked 卡同款）。Rule hits 行可点击下钻（设 rule 过滤 + 可移除 chip）；Blocked sessions 行的 session 单元是 session-link，经 `#requests/model_all?session=…` hash 下钻跳转（同 Analytics 表格的 data-drill 惯例）。audit kind 枚举含 `unblock`（会话解除留痕行：kind 徽章 ok 色、无 verdict、不可 analyze、不进 Rule hits 计数——`ruleHitsLeaderboard` 硬排除，操作历史不是规则命中率）。

## 行内 analyze（explain）

**行内 analyze（explain）是双半边统一的按需展开，触发是整行点击（无按钮列）**：审计行与 ai·（缓存 verdict）行只要带 request_id 且 kind ∈ {secret,path} 都可 analyze（ai· 行的"为什么"正是 explain 的判定块 + 定位命中），可分析行挂 `.sec-row`（cursor:pointer）。行 `onclick` 的路由顺序：`e.detail > 1`（双击选字）直接 return → session-link 命中走 `#requests/model_all?session=…` 下钻 → `e.target.closest('a, button')` 命中（req 下钻链接等）放行导航 → 其余才 toggle analyze；既无 session 也无可分析命中的行（如无头 drift）保持惰性。展开状态存 `securityExpanded`（pure.js `explainCacheKey`：request_id+kind+names，名字序归一；key 绝不进 HTML 属性——分隔符 \u0000 过不了属性解析，会变 U+FFFD 导致恢复失配；行↔数据用 HTML 安全的整数 `data-sec-i` 关联，key 只活在 JS 闭包与 DOM property）。`renderSecurityFeed` 重建表后 `restoreSecurityDetails` 按快照恢复展开；结果与在途 promise 缓存在有界 `securityExplainCache`（32 条，跳过仍展开的 key 驱逐），恢复零 refetch，同 key 并发去重，settle 后统一 `paintSecurityDetail`（fetch 起飞后行被重渲染替换也能落笔）。explain 渲染（pure.js `securityExplainHTML`）：LLM 判定块在前（verdict/rule/cached/model/reason 一行一条），命中按规则名分组——规则身份（名/强度/解释/regex/source）每卡一次，多个 occurrence 编号 #n，片段 `pre-wrap`+`break-all` 折行（宽表格单元不得逼出横向滚动）。

## 会话视图（单一实现）

**会话视图是单一份实现**（`sessionViewHTML` + `wireSessionTimeline`：汇总 chips + Trace 时间线）：Live 会话面板与 Requests 会话汇总共用，改动一处两页同时生效；两页只各自拥有表格本体与详情打开方式（Live 弹层 / Requests 行内展开 + `scrollIntoView` 定位闪烁），新会话级展示一律进共享视图而不是某页私有。健康度 chips（第二行）全在 pure.js `sessionHealthSummary` 一处计算（跨度/活跃——空闲 >2min 不计、p50/p95、ttft p50、failovers、缓存命中率、tok/s、模型分布、shadow；tok/s = output ÷ 生成时长，逐行 `latencyMs − ttftMs`，镜像服务端 `internal/observe/stats/generation.go` 的 legacy 规则——ttft 缺失/≥调用、或窗口隐含速率 >2000 tok/s（传输尾巴）时算整通），输入是折叠后的请求行；failover 的判定与标注统一走 pure.js `rowFailoverAttempt`（哨兵常量 `FAILOVER_PROVIDER`），会话 chips 的 failovers 计数、时间线 tooltip 的 `attempt N (failover)` 行与 SVG retry 标记三处同源、不直接读 `attempt`——两类行的 `attempt` 语义不同：已提交行的 `attempt` 是**提交前的失败跳数**（与 `failed_hops` 计数同源），`>0` 即该请求发生过 failover，标注 `attempt <attempt+1> (failover)`；全链失败终态行〔`provider="(failover)"`〕的 `attempt` 是**跳数**（单目标路由全失败时也为 1），仅跳数 ≥2 才算一次 failover、标注用真实跳数 `attempt <跳数> (failover)`，跳数 = 1（单目标全失败、并未 failover）不计不标；未应答腿按 `status≥400` 计入 errors，其 `attempt` 是该腿的 0 基序号、走已提交行规则（断开前已 failover 过才计）。Live 会话面板把 live 行叠在持久化行上时终态哨兵必须保留（`mergeLiveAndPersistedRow`：全链失败的 live end 事件不带 provider，live 行的 `—` 不得抹掉它，否则合并行退化成已提交行语义）；providers/models 合并单行 hint；TTFT 源自记录的 `ttft_ms`（代理首读已提交响应体），live 事件不带该字段、由持久化行回填。

## Trace 时间线几何与 sticky

**时间线的几何全在 pure.js `sessionTimeline`**（app.js 只做 DOM 装配）：时间轴优先按**对话轮次**分段——每条请求携带服务端计算的 `turn_key`（携带真实文本的 user 消息数 + 最后一条真实 user 文本的指纹；tool_result 块与 agent 注入的 `<system-reminder>`/`<git-context>` 信封不算，agentic 轮次内消息增长时指纹恒定）；相邻请求 `turn_key` 不同**且该 key 在窗口内首次出现**才断轴——编码 agent 会在同一 session id 上交错多个并发 sub-agent 会话，相邻 key 来回跳时逐变更断轴会退化成每请求一段；已见过的 key 复现视为分支恢复而非新轮次。`turn_key` 缺失的旧记录或无法提取 user 文本的请求回退到原空闲间隙判定（默认 2 分钟无请求即断轴，`gapMs` 可覆盖）。分段宽度 ∝ √时长并保底 24px（保底封顶 plotW/段数、总宽再按比例收进 plotW）——否则长会话里的短突发会被压成 2% 宽的栅栏；段间压缩断口条带随段数增多自动变窄（段数 × 全宽断口会顶出 viewBox 右缘、静默裁掉尾部请求条），保证所有段落始终落在 viewBox 内；泳道数 >14 时压缩行高（20→12px）防止卡片高过表格。拖拽缩放：分段映射（时间↔viewBox px）以 `data-segs` JSON 挂在 SVG 上由 app.js 反演，zoom 状态存模块级 `sessionZoomState`（按 session id 键控，跨 Live SSE 重渲染存活；窗口扑空时回落全量视图，绝不渲染空卡丢掉 reset 入口）。Trace 标题的 "N requests · M lanes" 用 `sessionTimeline` 返回的 `shown`/`lanes`——两者都只统计当前绘制（zoom 窗口内）的行，缩放后标题必须跟着选择的时间段收缩，不能拿整会话行数充当窗口内计数；`shown` 不含 ts 不可解析的行（计 `skipped`），窗口扑空回落后恢复全量计数。会话视图容器是 `.sess-sticky`（topbar 下悬浮固定，z-index 6 盖过 sticky 表头），≤720px 必须关闭（topbar 换行变高 + `.card-body` overflow-x 祖先都会破坏 sticky）。**sticky 的最大杀手是 overflow 祖先**：`.card` 自带 `overflow: hidden`（圆角裁切），会让永不滚动的卡片成为 sticky 的滚动容器、悬浮完全失效——宿主卡（Requests / Live）必须挂 `card-open`（`.card.card-open { overflow: visible }`）豁免，且只有无 flush 贴边内容的卡才能豁免；sticky 元素**必须负 margin 铺满卡片宽度并与顶栏/彼此 flush**（`.sess-sticky` 的 `margin: 0 -16px`、`top: var(--topbar-h)`、`--sess-h` 无缝隙补偿）——任何透明缝隙都会让滚过的行透出来。**表头跟随悬浮视图**：sticky 偏移看不到兄弟高度，`syncSessThOffset` 在每次会话视图渲染/隐藏和 window resize 后实测面板高度、以 `--sess-h` 注入宿主卡，表头 `top: calc(var(--sticky-top) + var(--sess-h, 0px))` 钉在悬浮视图之下；新增改面板高度的逻辑后必须重跑该测量。**条形悬停摘要在共享 tooltip**（app.js `showTlTip`/`hideTlTip`，两页共用）：元数据行来自 pure.js `sessionBarSummary`，内容摘录**两段、无文字标签**——这轮用户输入来自 `requestExcerpt`（请求体最后一条带文本的 user 消息，tool_result-only 消息跳过、向前回溯，agent 注入的 `<system-reminder>`/`<git-context>` 信封剥离后为空也跳过），模型返回来自 `responseExcerpt`（anthropic/openai/responses + SSE 拼接、跳过 thinking 文本；无文本时回退标记——纯工具调用轮 `[tool_use: 名字…]`、纯思考轮 `[thinking]`、错误 JSON 直接显示 error.message）；两段均 `/api/requests/<id>` 懒拉、bounded 缓存、与详情行共享 `cacheRequestDetail`，样式用 muted vs 正常文本区分（`.tl-tip-in`/`.tl-tip-out`）；它**有意不带 `data-popup`**——auto-refresh 门会因此推迟重渲染，而悬停提示绝不能拖住 Live SSE 重渲染（重渲染方自己调 `hideTlTip` 收拾它），且必须 `pointer-events: none` 防止吞掉指针。bar 的 `<title>` 已移除（避免与 tooltip 双弹），无障碍语义走 `aria-label`。

## 请求详情对话视图

**请求详情默认是人读对话视图**（pure.js `chatViewHTML`，经 `detailRecordsHTML` 同时服务 Requests 行内展开与 Live 弹层）：消息块解析覆盖 anthropic/openai/responses 与 SSE 流折叠（按 index 重组 text/thinking/tool_use 增量、usage 并入）；system、thinking、tool_result、超长参数一律 `<details>` 折叠，请求侧只展开最近 4 轮（`CHAT_RECENT`）其余收进 "N earlier turns" 且**懒加载**——折叠态只是占位符（初始 DOM 与轮数无关）；展开时 `parseChatRequest` **只解析一次**（messages 缓存在 registry entry 上），完整历史平铺渲染进 `.cv-hist-scroll` 滚动容器、复用 `bodyChunkRegistry` 每 25 轮一块滚动追加（追加经 rAF 合帧，不在 scroll 事件里同步插 DOM；`.cv-hist-scroll .cv-msg` 挂 `content-visibility: auto` 原生虚拟化，滚动成本与已加载深度无关）——不要退回"逐轮折叠/逐轮点击"的形态（用户明确要求平铺直读），也不要在展开路径重复解析大 body；工具参数与 JSON 工具结果经 `readableValue` 渲染为 `key: value` 可读文本（嵌套缩进、小标量数组逗号连接），不用 JSON 语法；**原始 body 永远保留在下方折叠 `<details>` 且懒渲染**——body 文本挂 `rawBodyRegistry`（绝不进 data 属性），document 级 capture `toggle` 监听首次展开时才调 `capturedBodyView`，程序化恢复 open 同样触发；teardown 与 `[data-chunk]` 同站清理（`dropRawBodies`，选择器是 `[data-raw]`，聊天历史折叠与 raw body 共用同一注册表）；超限 raw body 与大 SSE（`bodyLinesHTML` 行数或总量超限）一律走 `chunkedBodyHTML` 64KB 滚动分块，绝不整段塞单个 `<pre>`；单块文本 4k/参数 2k 截断、>1.5MB 不解析直接回落 raw-only；`fillLiveDetailPop` 不再默认展开任何 details。新增协议形态先扩 `contentToBlocks`/`foldSSEBlocks` 并配 jstest。响应 body 的解析形态由 pure.js `responseContentType(record)` 决定（allowlist 的 `response_headers` content-type）；`response_aggregated` 记录（`request_log.aggregate_streams` 把已完成的流按聚合 JSON 落盘，header 仍是 `text/event-stream`）一律按 `application/json` 解析，raw body 标签显示 "aggregated from SSE"（`response_size` 仍是线上字节数）。

**请求详情 replay 条**（Requests 页行内展开底部，`replayStripHTML`/`wireReplayStrip`/
`replayRun`）：`replay <id> --to <provider>` 的行内版——provider 是**常规 select 下拉**
（无输入）：选项按**该请求的模型过滤**（pure.js `linkedProviders` 反查 provider→models，
模型取记录的 exposed（客户端请求名），上游/精确名兜底），数据源优先 `/api/config` 目录
`provider_models`（权威、覆盖未在日志出现过的 provider，首次使用后台拉取并回填所有已挂
载条），目录未热时用 Requests facet 的 provider→models 过渡，完全无匹配（别名/路由改名）
时回落全量 providerOptions 而不是空挂控件；shadow 记录与 MCP 流不提供该条（后端同样
拒绝 shadow；replay 是 LLM 转发管线，MCP 无 provider 轴）。结果就地渲染成**与请求详情
相同的可读格式**：status 徽章 + 延迟 + `chatViewHTML` 对话视图（原始请求体取自展开详情
的缓存，冷路径回源 `/api/requests/<id>` 预热），raw 响应体在与请求/响应 body 同一套
`rawBodyRegistry` 懒渲染折叠 details 里垫底（4 MiB 截断标记随行）；非 chat body（MCP、
错误页）chat 视图为空、raw details 独立承载。结果注入后必须调 `reqDetailChanged()` 让
虚拟滚动重测行高。Live 弹层与 pinned drill 卡不挂 replay 条（仅 Requests 表行内展开）。

**Schedule 卡 per-route Test**（`testRouteTargets`，`test <model>` 的行内版）：route-head
的 Test 按钮对 `POST /api/routes/test`，结果逐 target 一行（✓/✗ 徽章 + provider(model) +
HTTP 状态 + reason + 延迟）渲染在该 route 块内 `.route-test-result`；**原地更新不重建
Schedule 卡**（整卡重渲染会打断其他 route 进行中的测试态）。

**并发饱和读作 busy**（Status→Providers 卡与 Schedule 卡）：上游按同时 in-flight 请求数限量
（step-plan `concurrency reached … limit: 10`），账号学到上限后"带上限"是它的常态而非故障，
UI 一律按容量呈现、不按故障呈现（此前饱和节点与熔断/冻结同款删除线、带上限的行常驻红色
Unfreeze，操作者读到的是"账号冻结了"）。判定全在 pure.js：`providerBusy`
（`inflight >= concurrency_cap > 0`）、`concurrencyUsage`（`8/8`）、`concurrencyNote`
（tooltip：上限值、来源 `stated by upstream` / `inferred from 429s`、在途数）、
`providerRowActions`（行的操作按钮分工）、`routeDownState`（skipped/blocked 原因分类）。
① **Providers 卡**：带上限且饱和 → `pill ok` 的 `Busy 8/8`（title 为 cap note 加
`busy, not broken; frees as requests complete`），未饱和 → `Available`（title 为 cap note）；
无上限的行两者都不变。按钮：冻结/熔断/冷却的行只出 Unfreeze（它连上限一起清，不叠第二个
按钮）；健康行出普通 Freeze，带学到的上限时另出中性小按钮 **Clear cap**（`clearCapProvider`，
`POST /api/health/reset`，确认框如实说明账号在下一个并发 429 时重新学上限）——红色实心
Unfreeze 不再出现在只是忙的行上。② **Schedule 卡**：`skipped` / `blocked` 里
`reason === 'concurrency-saturated'` 的目标是 `route-node busy`（虚线、正常字色、**不划
删除线**，文案 `busy 8/8`，没有 `until` 就不编造恢复时间，title 说明忙不是坏）；其余原因
（frozen / rate-limited / quota-exhausted / circuit / model-locked）保持 `route-node
unavailable` 删除线。`routeDownNodeHTML` 带 health map 才取得到在途数，缺条目时退化为不带
数字的 `busy`。锁定：`jstests/pure.test.mjs`（五个纯函数）、`uie2e.test.mjs`「并发门禁族」
（busy 节点 `text-decoration: none`、按钮分工、Clear cap 发出 `{provider}` 的 reset）。

**Models 区 Model Catalog 卡**（`refreshModelsCatalog`，`models pull` 的 Web 版）：
`POST /api/models/catalog/refresh` 强刷 models.dev 缓存，结果（数量/etag）行内展示，
提示下一次 reload/takeover 才消费；失败保留旧缓存并显示后端 message。成功后立即重取
`/api/models` 重渲染本区——缓存文件已落盘，catalog 状态与 Model Matching 清单
（匹配判定 + 编辑器的 catalog_ids 候选）必须立刻反映新缓存。

**Models 区每 provider 卡的 Refresh 浮层**（`refreshProviderModels`，`models refresh
<provider>` 的 Web 版）：点击卡头 Refresh 后同步 POST 只等待 upstream 列表与 diff，
浮层立即显示 `upstream added` / `upstream delisted` 和后台探测进度；协议探测不阻塞 POST。
`probing:true` 时按钮保持 disabled，pure.js `modelsRefreshResultHTML` 显示
`completed/total`（`running` 轮文案 `probing N/M`，`retrying` 轮文案 `retrying N/M`——服务端按轮计数，
重试轮的 M 只是本轮重试的模型数）；随后 5s Status tick 从 GET `/api/models` 的 `refreshes[provider]`
读取服务端状态并更新浮层，完成后显示 kept + added/removed/dropped/pending/warning，
失败显示后端 message，不再用 alert。忙碌浮层同时带 `data-refresh-progress`，
作为**无交互控件的进度面**豁免自动刷新交互门（其他弹层与完成态仍持门）；
否则它会把驱动自身进度的 5s tick 永久挡住。Shift+点击带 `force:true`，全量重检已知 dropped 模型。
进行中浮层不可关闭，结果浮层点击外部、Esc 或 20s 自动关闭；长结果在浮层内有界滚动。

浮层本地状态存模块级 `modelsRefreshResults` map（provider → {html, busy, timer}），
但**运行中以服务端 `refreshes` 为唯一事实源**：每次 `renderModelsCard` 都用它重建进度；
只有本地 busy 的浮层遇到 done/error 时才落地最终结果并启动 20s dismiss timer。
因此 `renderStatusTab()` 重建本区或浏览器整页刷新都不会丢在途任务；没有本地浮层时，
已完成的旧状态不会自动弹出。浮层打开时 provider 卡允许溢出并提升层级，避免被卡片边界裁切。

**Models 区每 provider 卡的模型行状态开关**（`toggleModel`）：每行末列是一个
`input[type=checkbox].switch` 状态开关（macOS 风格：勾选 = 蓝色轨道+白色滑块靠右，
未勾选 = 中性灰轨道+滑块靠左）——勾选 = 路由且暴露于 `/v1/models`，
未勾选 = 禁用（整行变暗 `tr.model-off`），不再单独渲染 disabled 徽章。
调 `POST /api/models/disable {provider, model, disabled}`；开关在 change 事件时已
被浏览器视觉翻转，取消确认/请求失败路径必须把 `checked` 回退（服务器状态是真相——
`disable` 实参恰等于翻转前的 checked，回退即 `checked = disable`）；
Disable 方向过
`confirmDialog`（立即停路由，影响在途会话）；Enable 直接执行。成功后
`renderStatusTab()` 重取 `/api/models` 重渲染（状态渲染服务器返回值，不做本地回声）；
失败恢复开关并 alert 后端 message。**例外**：500 + 稳定前缀
`toggle applied in memory but persisting it failed: `（内存开关已生效、只有落盘失败，
见 `docs/web-api.md`）**不回退**开关（回退会谎称模型仍在路由），只以
`toggle warning: ` 前缀告警后端 message 原文。开关 title 说明当前态与生命周期：**持久化**
（`disabled_models.json`）——reload 保留、重启与 `models refresh` 后仍生效
（与 pin 的 memory-only 契约不同）；持久化失败时后端报错（内存开关已生效）。纯函数
`modelCapMatrix(providers, disabled, unprobed)` 同时接收响应顶层
`disabled` 与 `unprobed` map，行视图带 `disabled` 布尔与 `unprobed` 布尔。
协议列的药丸由 pure.js `verdictBadge(v, cause)` 按 verdict + cause 渲染：`yes`（ok ✓）、`no`（err ✗）、
`no` + `model-denied`（err ✗ “model denied”，已结论的否定）、`unknown` + `transient`（muted ?
“transient”，后台重试）、`quota` / `auth`（muted ?，不重试）、无 cause 的 `unknown`（muted ?，
按 transient 重探）。

**Models 卡未探测行**（`unprobed` map）：配置里存在但探测 store 无记录的模型
（禁用模型从不探测，故「先禁用、从未探测过」的模型只出现在这里）并入同一张表，
按 id 与有 verdict 的行混排，三个协议列合并为一格 subdue 的 “not probed”——与探测
自己的未结论标记（“? transient”后台重试，“? quota”/“? auth”不重试，无 cause 的 “? unknown”
按 transient 重探）严格区分；带同样的禁用开关。只有 unprobed
条目、整 provider 从未被探测的，也照常出卡（fp/probed 显示 “—”）。这让 Show All
= 全量配置集合（provider.json），默认视图仍是可服务集合（启用行，含未探测但启用的）。

**Models 卡禁用行默认隐藏**（`visibleModelRows` + `modelsShowDisabled`）：禁用模型行
默认从表里隐藏（默认视图列的就是 `/v1/models` 实际服务的集合——与 takeover 的
operator 禁用面同源同语义）；有禁用行的 provider 卡头（Refresh 左侧）多一个
`Show All` 按钮，点击翻转为全部显示（禁用行仍 `model-off` 变暗 + 开关可重启用），
按钮变 `Hide Disabled` 可再收回。全部模型都被禁用的 provider 默认渲染一行 subdue
空态（“N disabled models hidden — Show All to list”）而不是空白表。开关状态是
模块级全局（`modelsShowDisabled`，与 `catMatchOpen` 同契约）：一次 Show All 对全部
provider 卡生效，5s Status tick 从该标志重渲染、不把行重新藏回去；点击是用户发起
的渲染（直接从 `modelsCache` 重渲染本区，不发请求），按契约绕过刷新门。

**Models 区每 provider 卡的 models + alias 编辑器**（卡头 `Edit` 按钮，
`openProviderModelsEditor`）：`<dialog id="provider-models-modal">` 弹窗内编辑该
provider 的完整 models 列表（textarea 每行一个，`parseModelLines` 解析）与 alias
改名行（`.alias-row`：上游模型 datalist 输入 → 暴露名输入 + ✕ 删除 + “+ alias”
追加，markup 由 pure.js `providerModelsEditorHTML`/`aliasRowHTML` 生成）。预填来自
`GET /api/config`（`provider_models` + `provider_meta.alias`——配置真相而非探测
矩阵，禁用/未探测模型同样可编辑）。Save 把 `{models, alias}` **整体替换** POST 到
`/api/config/edit`（kind=provider；空 alias map 清键），daemon 热 reload 后
`renderStatusTab()` 重取 `/api/models`——新增模型先以 “not probed” 行出现，探测
pass 补上 verdict。后端 fail-closed 校验（alias key 必须在 models、同 provider 一个
暴露名一个上游模型）失败时 message verbatim 显示在弹窗 `#pmm-msg` 且弹窗不关、
store 不动；保存期间按钮禁用 + “saving…”。

**Model Matching 折叠列表**（同一卡内，`details.cat-match`，默认折叠）：展示
`/api/models` 的 `match` 清单——每个已配置模型的目录匹配状态（matched 用 `.badge ok`、
unmatched 用 `.badge warn`，`catalog_id` 是生效查找 id，alias 命中带 aliased 标注）。
unmatched 行的 Match 按钮在行内展开编辑器：`catalog_ids` datalist 输入（按契约挂
`attachClearable` 的 ✕）+ Save/Cancel；alias 行另有 Clear 解除映射。Save/Clear 都整体回写
该 provider 的 `catalog_alias` map 到 `POST /api/config/edit`（kind=provider），成功后
`renderStatusTab()` 重取 `/api/models` 重渲染。details 的展开态存模块级
`catMatchOpen`（toggle 事件维护、渲染时恢复），5s tick 不会把它折回去；编辑器输入
持焦时自动刷新门天然延迟 tick。缓存为空（count 0）时不渲染表格，只提示先 Refresh。

## URL hash 视图状态

**hash 写入是 UI 框架级契约**（`navHash`/`mirrorHash`，落在 `setHash` 之上；散落的裸 `setHash` 调用已被消灭）：**用户动作导致的 URL 变化必须 `navHash`（push）**——tab 进入（含 Accounts）、MCP 子标签、Status section、Accounts provider 选择、Security 过滤器选择、Requests 页切换/session 下钻/Live 会话选择，Back 在应用内逐级回退而不是提前退出 tab；**程序性镜像必须 `mirrorHash`（replace）**——legacy hash 规范化重写、hashchange/boot 回显、挂载后同步、首挂程序默认选择（如 Accounts 的默认 provider——用户没见过的中间态不进历史）、Refresh 按钮的控件读回。判断口径：**点击导致的 URL 变化走 navHash，应用自己追赶状态走 mirrorHash**。Chrome 同文档历史的表单恢复会在 Back 后异步回滚交互过的 select（无 JS 事件），`scheduleFormRestoreGuard` 在挂载/hashchange 应用后 4s 内重申页状态值（Requests 三控件 + Security 三控件）。同页历史步进的接收侧：Requests 走强制重挂载（见 Requests 页段落），Security 由 hashchange 重置过滤器（裸 `#security` 归零 kind/verdict/rule）后 sync 控件并重载，MCP 子标签/Accounts provider 由各自的 silent 变体应用。

**视图状态进 URL hash**（tab / Accounts provider / Status section / Requests 过滤器与子视图 / Security 过滤器 / Live 会话选择 / **MCP 子标签**，见 app.js 顶部路由注释）：requests 过滤器只携带非默认值（pure.js `requestsFilterQuery/FromQuery`），变更走 `replaceState` 不刷历史；hashchange 还原时**先种过滤器再激活 tab**，且自由输入控件（session/provider/model/errors/shadow）必须跟随 `syncRequestsFreeControls`，否则下次 Refresh 会把旧值读回过滤器；时间筛选（`time` 键，级联编码值）是状态自有键，同一函数以重绘触发钮完成同步（垃圾 `time` 值在 `requestsFilterFromQuery` 整键丢弃——只带坏 `time` 的 query 视为无过滤键）。**Live 监视已从 Status 移到 Requests 页**（侧边栏 `Live` 组导航，hash `#requests/<stream>_live`；旧 `#status/live` 链接在 hashchange/boot 原地重写为 canonical segment，session query 保留——Status 的 section 列表不再含 live）。Live 与 Log 共享 `requestsFilter.stream`（侧边栏 `Live` 组的 Model / MCP 项即流选择；在 Live 切流后回 Log，隐藏控件/placeholder/导航高亮一致），live 环按行携带的 `proto` 过滤（`liveRowInStream`：mcp 流只显 protocol="mcp" 交换，Model 流显其余 + 独立事件行）；MCP live 同样显示 session combobox（选项来自环内 MCP 行 + 同一会话池，不读 /api/sessions——LLM-only 聚合不覆盖 MCP 交换）。Live 会话选择 rides `#requests/<stream>_live?session=…`（`requestsHash()` 的 live 分支；视图身份骑 hash SEGMENT，见 Requests 页段落）：**写 hash 必须在渲染之后**（挂载 Live 卡会重置选择，hash 要反映渲染后真值）；hashchange/boot 还原要在子视图挂载之后 apply——boot 特别不能直接 apply（requests tab 异步渲染，直接 apply 会与 Live 卡挂载竞态、挂载重置把选择冲掉），必须存 `bootPin` pending、由 `renderLiveCard` 挂载后消费；combobox 选项构建要保底保留当前选中 id（hash 还原的会话可能暂不在 live 行/聚合里）。SSE 生命周期归 Requests tab：离开 tab（或切回 Log 子视图）关闭连接（`activateTab` 的 prevTab 检查 / `reenterRequestsPage`），重进由 `reenterRequestsPage` 清空宿主后重挂（保留已完成行，`dedupeRetainedLiveRows` 同时丢弃 in-flight 行与同 request id 重复行）。**SSE 每次连接都先重放 hub 的 recent ring**（`GET /api/events` 先 burst 后 stream，见 `observe.md`），与行保留叠加时重放事件必须折叠进已有状态：`applyLiveEvent` 对已知 request id 的 start 只补齐后到的 session/agent 归属、不二次 unshift；同 (ts,type,detail) 的 guard hit 与同 (ts,detail) 的独立事件行不重复入列；`applyLiveEventDOM` 对已在 tbody 的行原位更新而非再 prepend。违反该折叠曾使子视图往返一次每个保留行翻倍（2 条→4 条），行为契约由 uie2e 的「Live 子视图往返不因 SSE replay 产生重复行」回归钉住。重放 burst 可达环容量（2000 事件秒级到达），逐事件做 O(rows) 工作会把主线程锁死（批量流量下实测整页卡死）：事件路径上的会话下拉重建经 `scheduleLiveSessionOptions` 合并（200ms trailing，每窗口至多一次），`applyLiveEventDOM` 不得直接调 `refreshLiveSessionOptions`；blur/挂载/fetch 落地等用户或加载驱动的路径保持同步直调（jstests `liveevents.test.mjs` 钉住该接线）。

## 窄屏断点

**窄屏是系统断点而非逐案修补**：≤720px（topbar 两行 + tabs 横向滚动、status/accounts 单列、表头停 sticky、`.card-body` 横向滚动、Dashboard KPI 6→2 列）与 ≤560px（`.row-actions` 换行、更紧的页面 gutter）两层，见 styles.css 的 responsive 段；新增布局必须说明这两个断点下的行为（表格靠 `.card-body` 横向滚动，不隐藏列）。uPlot 图表随窗口 resize 由防抖钩子重设宽度（app.js `chartResizeTimer`）。

## 筛选输入的清除按钮（✕）

**每个带建议下拉的文本筛选输入和带「All …」默认项的筛选 `<select>` 共用唯一的清除实现**（app.js `attachClearable`，样式 `.clearable`/`.clear-x`，注册表见 `internal/web/assets/AGENTS.md`）：combobox（`attachCombo`：Requests provider/model/**session**、Live 视图的 `#live-session`）、datalist 输入（Analytics 的 provider/model/agent、Config 表单的 route-name）、以及筛选 select（Requests Log 的 agent）一致覆盖。**combobox 带 WAI-ARIA 语义**（input `role=combobox` + `aria-controls` 指向 body 级 listbox，选项 `role=option` + 稳定 id + `aria-selected`，键盘高亮同步 `aria-activedescendant`；孤儿实例——宿主 innerHTML 重建后 input 已断连的 body 级菜单——在每次 attach 与 tab 切换时清扫）。**combobox 的会话筛选是可搜索的**：session 选项是全量 id（log 页经 `renderRequestSelectors` 原地重写 `combos.sessionOptions`——按 agent 收窄、MCP 页读会话池；live 页经 `refreshLiveSessionOptions`；blur 时它无条件把输入框重设回已提交的 `S.session`——未提交键入（不 Enter 不点选）不得残留，optionsKey 短路只跳过选项簿记、不得跳过这次重绘），输入子串过滤的是**选项列表**、Enter/点选提交（log 页 `onSessionSelect` push hash、live 页 `onLiveSessionChange`；**提交后的后端 session 过滤是精确匹配**——打 id 前缀回车得到空表而非前缀搜索，控件 title 已注明）、✕ 清空；请求表行内 session 单元格点击下钻同样镜像回控件（log 页行点击 handler 直接写 filter + pushState，不触发 hashchange → `applyLogQuery` 不跑，必须自行镜像；live 页 `enterLiveSession`→`onLiveSessionChange` 已镜像）；输入值是自由控件（`syncRequestsFreeControls` 随 hash 同步），不因选项重建被改写（只有 agent 改选会清掉已失效的 session 挑选）。行为契约：控件有值时宿主带 `.has-text`、右缘显示 ✕（combobox 宿主上 ✕ 让位替换 ::after 下拉箭头；原生 select 上 ✕ 位于 OS 箭头左侧，tooltip 为 Reset to All）；点击 ✕ 清空/复位并保持焦点在控件上（mousedown preventDefault，不抢焦点、不触发 blur 关弹层），✕ 键盘可达（原生 `<button>`：Enter/Space 走同一 click 路径；控件为空时 ✕ 是 display:none，不占 tab 序），随后走该控件的**正常提交路径**——派发冒泡的 input+change 事件（datalist 预填/select onchange 监听器自然响应）+ combobox 的 onSelect 回调（等价于清空后回车），不是旁路写状态。程序性改值（`attachCombo` 点选/Enter 选中激活项、log 页行点击 session 下钻、`onAgentSelect`/`onProviderSelect` 联动清空失效挑选、`renderRequestSelectors` 重建选项、`syncRequestsFreeControls` 随 hash 重设、`scheduleFormRestoreGuard` 表单复位、`onLiveSessionChange` 镜像下拉选择、`refreshLiveSessionOptions` 重设值）不触发事件，由调用方补一次 `syncClearable` 同步（否则 ✕ 状态滞后到下一次重新挂载才补上）。新增加入筛选语义的下拉/输入控件必须调 `attachClearable`，不得另写清除按钮。非 combobox 挂点（含原生 select）会被 `attachClearable` 包进一层 `.clearable` span，父容器的 flex/grid 尺寸假设随之转移到包裹层——新增这类挂点必须同时说明两个系统断点下父容器的布局行为（既有补偿模式见 styles.css 的 `.field .clearable`/`.an-toolbar .clearable`）。**combobox 菜单的滚动契约**（`wireComboGlobals` + styles.css `.combo-menu`）：菜单是 body 级 `position:fixed`、自身可滚（`.combo-menu` overflow:auto + **`overscroll-behavior: contain`**）；**菜单内部的滚动不关闭该菜单**（用户在浏览选项列表；全局 capture-phase scroll-关闭按菜单逐个判断——滚动目标落在哪个打开菜单内就只保留哪个，其余打开菜单照常关闭），且 contain 阻断列表滚到边界后的**滚动链动**——滚到底继续滚轮不得带动页面（页面一滚，fixed 菜单会因锚点移动被关闭，即“滚到底菜单消失”缺陷）；页面/面板自身滚动则关闭（锚点已滚走，与原生 select 弹层同款）。uie2e 用真实 CDP 滚轮钉住两半：菜单内滚到底页面 scrollY 不动、菜单保持打开。

## 时间维度选择器与 Quota Window 预设

**时间维度选择器是四处同款的单一实现**（markup 唯一源 pure.js `tokenRangePickerHTML`；交互/降级语义见 `docs/web-api.md` GET `/api/tokens` 行）：Status 页 tokens 区（驱动 Token usage + Agents 卡，默认 today）、Analytics 工具栏（localStorage 持久化，默认 1h）、Accounts 页各账号卡 Token usage 区块（默认 Quota Window，见「Accounts 页」节）、MCP 页 Analytics 子标签（默认 1h，无 Quota Window 预设）。**Quota Window 预设**复用于全部三处：窗口 = 当前计费周期 [`quota[key].UsageFrom`, now]，窗口起点的推导归 provider 层（`QuotaSnapshot.UsageWindow`，见 `docs/architecture/runtime-state.md`），前端只解析投影值。Status tokens 卡没有所选 provider 语境——pure.js `quotaWindowFromSec` 取 quota map 中**首个（key 排序）可解析 plan provider** 的窗口，触发器标签 `Quota (<provider>)` 归属驱动 provider（多 plan provider 周期不同（7d↔30d）时聚合视图是近似，归属可见），直接用 5s status 快照里的 quota map（至多落后一个 tick）；不可解析（无 plan provider、轮询全败）时预设行不渲染、已存 'quota' 选择降级为 All Time。**Analytics 的 Quota Window 按 provider 过滤器解析**（pure.js `quotaWindowForProvider`：先查 provider 自身 key，再查 `name#<accountId>` 池账号虚拟键，首个可解析者驱动窗口，与 Accounts 页同 plan 同周期假设）：provider 未选择（或所选 provider 无 plan 窗口）时预设行渲染但禁用（灰态），已存 'quota' 选择降级为 All Time（勾选/标签/查询三处一致）；选择/切换 provider 后窗口按该 provider 的 UsageFrom 动态重算，触发器标签 `Quota (<provider>)` 归属所选 provider。Analytics 的 loader 为此在每次整面渲染时附带 best-effort /api/status（失败保留上次值），可解析的 quota 窗口计入 30s live 刷新集合。

## Accounts 页

**账号身份显示与改名**：账号卡的显示名是用户提供的 label（`a.label`，登录/添加账号时给定，缺省回退 id）；内部 id（凭据哈希）只做关联——卡片 `id:` 副行展示完整 id 供删除/排查对号，其余视图一律不外显完整虚拟键。**行内改名**（全部池化账号，含 aqp/codex 的 OAuth 池；仍用 legacy 单账号文件的 OAuth provider 无 Rename 按钮）：卡片 head 的 Rename 把 label 行替换为内联编辑条（`.req-input` + Rename/Cancel + 行内后端错误），Enter 提交 / Esc 取消；改名是纯显示元数据（账号 id、虚拟运行时键与用量历史归属不变），成功后先移除编辑条（释放焦点）再前台重拉账号视图，失败保留编辑条显示后端 message。**运行时键显示折叠**：池化 provider 的 quota/usage 键是虚拟 `name#<accountID>`；pure.js `accountProviderKey`（`/api/accounts` 的 `pooled` 标志驱动）推导每账号键，`providerDisplayName` 把虚拟键折叠为 `name · <label>`（无 label 时 8 位 id 前缀，完整键进 title tooltip）；OAuth 池账号的 label 缺省为上游 email（卡片副行显示 email，`a.email`）。label 索引由 Status/Accounts 两 tab 的 `/api/accounts` 拉取与共享的一次性 `ensureAccountLabels` 预取（boot 触发、Analytics 渲染随行等待、失败可重试）共同填充——刷新直落任意 tab 首次渲染即正确折叠，不依赖先访问过 Status/Accounts。**Re-login 按账号定向**：会话过期/未登录横幅与卡片按钮经 `/api/login/<name>/start?account=<id>` 只重新授权该账号（授权到别的账号会报错）。折叠的消费面（展示层全量，2026-10-15 排查收口）：三张请求表（`requestRowHTML` 的 `providerLabel` opt）、请求详情 meta strip 的 route 组（`requestMetaHTML` 第三参 `providerLabel`，原始键进 title）、Status Schedule 卡（链节点/pin 菜单文本〔`data-pin-provider` 恒原始键——mutation 打运行时身份〕/pinned/effective/sticky 注记〔`scheduleRouteStickyMeta` 第二参〕/blocked 节点）、会话视图身份行 provider/account（`sessionSummaryHTML`）、Live 详情弹层 meta（`fillLiveDetailPop`）、会话时间线 tooltip（`sessionBarSummary` 第三参）、route test 结果行、Accounts 页每账号 Token usage 的 per-model 行、Status Providers/Token usage 卡、Analytics 表/图（`analyticsTableRows`/`analyticsChartSeries` 的显示参数；行点击下钻仍用原始键）与 Keys 用量表统一消费；请求页 provider facet 与 Analytics provider 过滤按**父名**（后端父段/子串匹配，选父名即命中全部账号行）。**不在折叠范围**（关联面保持原始键，有意取舍）：Accounts 卡的 `id:` 副行（删除/排查对号）、各处 title tooltip 里的原始键、guard/安全审计溯源（`pool:<名>#<账号>`——审计要精确身份）、CLI 输出与 daemon 日志（运维跨日志/CLI grep 对账）。

**账号凭据失效提示**：账号卡 Usage 区块的摘要提示（`.acct-hint`）与 Status 页每账号药丸由 pure.js `accountRemainingLabel` 决定，区块默认展开与否由 `accountUsageState` 决定——两者读同一组信号：快照自带的 `Err`、tracker 侧的 `SyncErr`，转发路径证实的凭据拒绝 `quota[key].denial`（订阅失效 / key 被吊销 / 账号被上游停用），以及上游调用资格判词 `quota[key].Allowed`（见下段；字段语义见 `docs/web-api.md`）。有拒绝时摘要说 "No active plan" / "Auth error" / "Account disabled" 并默认展开——控制台型 provider 的快照否则会读作 "Unmeasured" 或一串健康的旧数字；凭据类的同步错误（轮询记录）文案优先，非凭据类的 "Sync error" 让位给拒绝。Usage 正文首行的拒绝条（`.acct-empty.acct-err`，上游证据进 title）只在它比同步失败横幅多说出东西时才打印（pure.js `accountDenialLabel`）。**出站代理不可达**是单独一类：`quotaErrKind` 的文本孪生 pure.js `proxyUnreachable`（Go 侧 `upstreamproxy.ParseUnreachable`）识别 net/http 的 `proxyconnect tcp: dial tcp <addr>: <cause>`，**先于**网关拒绝与 auth 关键词判定——错误串里的 auth 主机名（codex 的 token 端点）不得把它归成凭据问题、弹重登横幅（Go 侧 `runtime.CredentialErrClass` 同序）；药丸与 Usage 横幅文案 `Proxy unreachable`，横幅附 pure.js `proxyFailureHint` 说明行（哪个代理、原因、是否该 provider 自己的 `proxy_url`〔读 `/api/accounts` 的 `proxy_url`〕、「Start the proxy, or change it here: Accounts → ⚙ → Outbound proxy」），原始错误进 title。请求详情的腿摘要（pure.js `legFailureSummary`）遇到这种腿直接以 `Proxy unreachable (<addr>: <cause>)` 开头——原始串把地址与原因放在末尾，160 字符截断恰好切掉它们。

**调用资格被拒提示**：上游 `/usage` 明确报告「现在不允许调用」（`quota[key].Allowed === false`，字段语义见 `docs/web-api.md`）时，额度药丸与 Usage 摘要显示 `Calls denied`（err 色）并默认展开——判词优先于任何余量数字：窗口里的百分比是真实值，但调度在判词新鲜期间跳过该账号，照常显示「61.4% left」会读作在轮转中。Usage 正文首行（`.acct-empty.acct-err`）说明「skipped by scheduling while this verdict is fresh」并带判词时间（`AsOf`——调度只在判词新鲜期间采纳它；UI 不重算新鲜度，只把时间摆出来），窗口与 Notes（`Call eligibility: <原因>`）照常显示。优先级与凭据拒绝同规则（pure.js `callsDeniedLabel`）：转发路径的凭据拒绝更具体、在前，凭据类的同步错误保留自己的文案，非凭据类的让位给判词。它不是凭据拒绝——不进 `credential_alerts`、不点亮凭据横幅。

**Accounts 页的 Token usage 是可窗口化的，默认跟随额度窗口**：每个账号卡的 Token usage 区块（`details.acct-section` 展开态）顶部挂同款时间维度选择器（宿主 `.acc-range-host` 每卡一个，markup 来自 pure.js `tokenRangePickerHTML` 的单一源，与 Status tokens 区/Analytics 工具栏同 `.tr-*` 样式与交互；`acc` data-ns），把 `/api/tokens` 的 from/to 窗口应用到该 provider 全部账号卡的 Token usage 表——quota 快照（Usage 区）的窗口归上游所有，不随其变。**默认预设是 `quota`（Quota Window）**：取 `/api/status` 投影的 `quota[key].UsageFrom`（provider 层 `QuotaSnapshot.UsageWindow` 的权威推导——ultimate 窗口 `ResetsAt − Duration`，7d/30d 由 provider 解析器区分，与调度 Surplus/fLeft 同源；前端 pure.js `quotaUsageFromSec` 只解析不重推导）到 now；`loadAccountsData` **先拉 /api/status 再拉 /api/tokens**，首次拉取即带窗口（不闪全量再重拉），status 失败保留上次 quota（per-part settle）。不可解析（非 plan、无周期）时**降级为 all**（有效范围 `accountsEffectiveRange` 驱动勾选/标签/查询三处一致）；随重置滚动（每次 fetch 重算 from）。用户显式选任何预设/自定义区间后 `accountsRangeTouched=true`（选择固化，不再随 provider 切换重解析）；切 provider 或 quota 重置导致派生查询变化时由 `accountsMaybeRefetchRange`（比对 `accountsTokensQueryLast`）恰好补拉一次。窗口状态 provider 级共享：`accountsRange`（模块级 `{preset, customStart, customEnd}`）+ `accountsRangePicker`（popover UI 态）+ `accountsRangePickerHost`（data-acct 键，标记 popover 当前打开的卡）——popover 只在所点开的卡渲染，其余卡显示同步的闭合触发器；点另一卡触发器 = 把 popover **移到**该卡。应用（预设或完整自定义区间）即前台重拉 `loadAccountsData`（用户主动渲染绕过交互门，先关弹层；这次重拉会 supersede 在途的 30s tick——loader 带 latest-wins 序号守卫，见「Loader 并发守卫」，旧窗口的响应后落地不得把旧口径的行写回新标签之下）；popover 内部更新（开合/翻月/选段）只重绘各选择器宿主，不重拉。popover 的 open/pick 态与 Status/Analytics 同样跨整面重建存活；30s 后台 tick 经 `deferAutoRefresh` 双门，popover（`[data-popup]`）打开时延迟。折叠态 hint 尾随窗口标签（非 all 时），空表文案区分口径——窗口内无数据显示 "No token usage in the selected range (…)"，累计口径保持 "No token usage observed"。账号卡挂 `card-open` 豁免 `.card` 的 overflow 裁剪（popover 会超出卡界；无 flush 贴边内容，同 Requests/Live 先例）；popover 从区块左缘向右开，与 Status 选择器同几何。

**Delete Provider（删除空 provider）**：provider 详情工具栏仅在该 provider **账号数为 0** 时渲染 `Delete Provider`（`.btn.small.danger`，`data-delete-provider`），空态文案同源指路；点击 `window.confirm`（文案预告显式路由会被剪掉其 target、剪空的路由被删除）确认后调 `DELETE /api/providers/<name>`，成功即前台 `loadAccountsData()` 重拉（侧栏移除该项，选择回落到首个剩余 provider 并 mirrorHash），成功消息由 pure.js `providerDeleteSummary` 生成（列出 `routes_updated`/`routes_removed`），Status 页在其下一次 /api/status 拉取后同样不再出现；后端拒绝（409 仍有账号 / route_policy·mcp 仍引用 / 最后一个 provider / 500 账号存储不可读——此时 `/api/accounts` 给出 `accounts:null`，UI 读作零账号、按钮照常渲染）在 `#acc-msg` 显示后端 message 并恢复按钮，`warning`（applied-with-warning reload）以 warn 消息展示。

**Add Provider（新增 provider，modal 族）**：侧栏标题行常驻 `+ Add` 按钮（空态文案同源指路）打开 `#provider-add-modal`（`.provider-add-wide` 宽弹窗 + 原生 `<dialog>` + `.field`/`.btn` 表单族）。**preset 下拉框是第一个字段**（选项只显示名字，不带模型数；默认项 `custom — fill in below`）：选中一个 preset 即把模板的可编辑字段全部预填进表单（openai_base_url/anthropic_base_url/usage_url/billing/priority/models——全部仍可改，改值在提交时覆盖模板）；切回 custom 则保持当前值手填。**provider_id 不是表单字段**（实现细节不进配置界面）：custom 缺省 static（通用 OpenAI 兼容端点），preset 的协议随模板走——要"某厂商协议 + 自定义 URL"就选该 preset 再改 URL。**name 永不自动填充**（打开时不预填、选 preset 也不回填）——它是用户起的 config key。token 是 write-only（type=password，提交成功即清空 DOM，落 `~/.model-proxy` 账号池，绝不进 provider.json）；**所选 preset 为 OAuth 类（aqp/codex）时隐藏 token 字段与 live model list 区**（判定来自 preset 目录的 provider_id），代之以"先添加再登录"提示。**models 区**：live model list 字段（Fetch 按钮 + hint 左对齐 `.row-actions.preset-row`）触发 `POST /api/providers/models-preview`（当前表单字段 + token 实时拉 `/models`，只读不落盘），渲染 `.pa-model-list` 勾选列表（`.pa-model-item` 复选行、默认全勾、有界滚动）；下方 `models — one per line` textarea 手动逐行；最终模型 = 勾选 ∪ 手动行（pure.js `mergeFetchedModels`/`parseModelLines`，勾选项保持拉取顺序）；Fetch 失败 hint 降级为手动添加。提交 `POST /api/providers` → 成功关 modal + `renderAccountsTab()` 前台重拉（侧栏出现新 provider，token 建号时 badge=1）；响应的 `warnings`（隐式路由歧义模型名）/`reload_warning`/`account_warning` 以 warn 消息逐条展示并延迟关闭；失败显示后端 message 且 modal 保持。

**Provider settings（provider 设置，modal 族）**：侧栏每个 provider 行末尾的 ⚙（`.acct-nav-edit`，`data-edit-provider`；行因此包成 `.acct-nav-row`——按钮不能嵌套按钮，选择按钮 `.acct-nav-item` 的行为、hash 与 active 态不变）打开 `#provider-settings-modal`（`.provider-settings-wide`，原生 `<dialog>` + `.field`/`.req-input` 表单族），对任意已存在的 provider 生效（含 aqp/codex 等厂商 provider）。字段：**Outbound proxy** 三选一——`Inherit the global proxy setting`（默认；清除该 provider 的 `proxy_url`，回到全局链）/ `Connect directly (off)` / `Use proxy` + URL（http/https/socks5；选另外两项时 URL 框 disabled）；**Priority**、**Billing**（plan / pay-as-you-go / 默认）；`openai_base_url` / `anthropic_base_url` / `usage_url`（预填当前值，留空保存即清除）。预填自 `/api/config` 的 `provider_meta`（`proxy_url` 已去 userinfo——存储里带账号密码的代理地址在浮层里只显示主机，不改它就不会被提交回去）。pure.js `providerSettingsDiff` **只提交改过的键**（清空的文本 = `null`，即删除该键；inherit = `proxy_url: null`），空 diff 直接关闭；app.js `saveProviderSettings` 发 `POST /api/config/edit {kind:'provider'}`（与 Status→Models 的 provider 编辑同一 mutation：整体校验 → 落盘 → 热重载，reload 失败回滚），成功关 modal + 前台重拉 Accounts 与 Status，后端拒绝在 modal 的 msg 框显示 message 且不落盘；空的自定义 URL 与负数优先级在前端即拒。CLI 对应 `model-proxy provider set <name> --proxy-url <URL|off|inherit>`（`CLI.md` §22）。**取舍**（决策 67）：归属判定（`pure.js` 的 `proxySettingHost`，只有 Web 提示行 `proxyFailureHint` 的「是否该 provider 自己的 `proxy_url`」半句用）只比较地址——失败的 host:port 对该 provider `proxy_url` 的 host:port，不在展示层解析生效链（解析器在 daemon 的出站路径上，「是不是这个 provider 自己设的」对一下地址就够准）；对不上时如实说「不是该 provider 自己设的（继承自全局/环境/系统代理）」而不猜是哪一层。归属判定只有 pure.js 这一份实现（Go 侧曾为这半句备好的 `Unreachable.Owner`/`SetBy` 没有调用方，经用户裁定删除）。浮层做成通用的 provider 设置表单（代理 + 优先级 + 计费 + base URL）而不是只有代理、每行一个 ⚙——这两处是用户未作答时按最佳判断定的，易改。

**变更后的 reload 警告按语义分述**：账号增删、Delete Provider 与登录 done 这些会触发 reload 的变更，响应的 `warning` 经 pure.js `mutationWarningMessage(done, warning)` 渲染成一条 warn 消息（`done` 是已落盘的动作，如 `Saved` / `Removed from disk`），按后端前缀分两形态（字段语义见 `docs/web-api.md`「reload 失败不是静默成功」）：`reload applied with warning: …`——改动**已生效**、只是运行态落盘降级——文案为 `<done>, and already live — but runtime state could not be persisted: <原因> A restart may lose the cleared runtime state. See logs.`；其余（reload 失败、runtime 仍是旧集）文案为 `<done>, but not live yet: <错误原文> — fix config.yaml and reload. See logs.`。对已生效的落盘降级不得说「not live yet」（那是反话）。

## Keys 页

Keys tab（`#keys`）是转发 key 的管理面（`/api/keys` 族，语义归 docs/web-api.md）。用量卡（`toggleKeyUsage`/`renderKeyUsage`）每次 (key, days) 变化重新请求，带 latest-wins 序号守卫（见「Loader 并发守卫」）——快速先后点两个 key 的 Usage 或连切 1d/7d/30d 时，迟到的旧响应不得填进新卡。创建（`createAPIKey`）由 New key 按钮与 label 输入框 Enter 两个入口触发同一个 POST：在途期间按钮 disabled 且忽略重入（双击、按住 Enter 的自动重复只铸一把 key；切 tab 重渲染后挂出的新按钮同样 disabled，否则会出现一个点下去没有反应的可用按钮），成功或失败后恢复；失败保留 label 与后端 message，可直接重试。

## Takeover 页

Takeover tab（`#takeover`，无子段/hash 参数）是 `takeover`/`restore` CLI 的 Web 面
（`/api/takeover` 一族端点，语义归 docs/web-api.md 与 docs/client-takeover.md）：单卡
「Client Takeover」，表格**每客户端一行**（一个模板文档 = 一个客户端），四列（Client /
Config File / Status / Actions）。族行（`.tk-family`）：族名 + hint（配置格式 json/toml/env，与其他客户端一致）+
族配置文件 +
聚合状态徽章 `takeoverFamilyBadge`（changed externally（drift，带解释 tooltip）> taken over
（title 列变体）> not installed（title 说明磁盘上无配置文件）/
not taken over，在 STATUS 列）+ 族级 Takeover（`.btn.primary`，琥珀实心；**已接管族显示为 Re-takeover**——
takeover 幂等且保留**原始**备份，同步新增模型/MCP 无需先 Restore 再 Takeover，与 CLI
重复执行 `takeover <client>` 等价）+ Restore（`.btn.ok`，绿色描边）按钮
（与 CLI `takeover <client>` 同一操作单位）+ Edit（默认描边，打开**整个合并文
档**——多协议变体声明在模板的 variants: 块
里，变体选择发生在 Takeover 确认对话框的单选中）。头部动作行：New Template /
Refresh；表尾 `.tk-dirs` 行展示 templates/backup 目录。

Takeover 走**预览确认对话框**（`#tk-run-modal`，CLI 交互提示的 Web 对应物），执行点
选择一切（行标签 Title Case：Include / Models / MCP / Protocol）：①**范围复选**
Models/MCP（模板带 MCP 面才显示 MCP 复选；全取消禁用确认）；
②**子集选择**（`.tk-subset` 折叠列表：暴露模型/网关 MCP 条目默认全选，取消任一即按
子集请求）；③多变体族的**变体单选**（默认 auto_selected，选其他变体 = 精确 pin 模板
名，与 CLI 指名变体等价；chip 带解释 tooltip，chip/summary/运行结果/Restore 清单一律
显示友好标签 Auto (…)/All Anthropic/All Chat Completion/All Responses/Split by Protocol
或 `family (协议)`，模板 id 如 `opencode-openai` 不上界面）+ split 选项（每协议一条、
全直通，模型分区与子集相交）。summary 条（`.tk-summary`）实时镜像选择：族名 · 变体标签
· 计数（`18/18 models · 14/14 MCP`）。
对话框经
`POST /api/takeover/preview`（`managed_only: true`）dry-run 展示**本次接管会增加/
替换的条目**（`.tk-write` 块：路径 + updates-existing-file/creates-new-file 徽章（前者
title 注明只动 model-proxy 管理的条目）+ 参与变体（渲染为
协议标签 Anthropic/Chat Completion/Responses，原始模板 id 只留 title tooltip）+ 变体选择
说明 `.tk-note` 信息条（accent 淡底，`white-space: pre-line`）+ `.code`
高亮渲染——不含客户端自有内容，聚焦本次变更），确认按钮才执行 `POST /api/takeover`。
已接管族打开时对话框标题与确认按钮同为 Re-takeover（同一端点；预览的
updates-existing-file 徽章已表明只动托管条目）。
Restore 走 confirmDialog（`htmlMessage` 选项渲染备份清单）。执行结果渲染进卡内 `.msg` 区，mutation 后整表重拉；
`loadTakeover` 带请求序号守卫（迟到的旧响应不得覆盖新 surface）。

模板编辑器是 `#tk-modal` `<dialog>`（与 `#tk-run-modal` 同用 `dialog.tk-wide` 加宽
变体；标题 `<name> (built-in|custom)` 标明来源）：**所有模板打开即可编辑**——内置 preset 亦然（hint 注明保存即存用户副本并优先于 preset，
Save As Override），保存走 PUT 先校验后落盘（后端 400 消息内联显示），user 模板另可
删除（confirmDialog）；
编辑器下方 **Rendered Config** 区经 preview 端点（client=模板名、mode unified、
`managed_only: true`）展示**该模板自身写入的条目**（空文件起点渲染——编辑器回答
"这个模板贡献什么"，执行确认对话框回答"我的文件最终长什么样"）。New Template：Template Name + **Format
选择器**（json/toml/env，切换换入对应入门骨架 `TAKEOVER_TEMPLATE_EXAMPLES`，已编辑
内容经 confirm 保护）+ 占位符速查表（`TAKEOVER_PLACEHOLDERS`，引擎占位符集的文档
投影）；保存前无渲染预览。**全部渲染为用户触发**（tab 激活经 `retainTab` 重入守卫、
Refresh/按钮点击），无自动刷新 tick，不适用 deferAutoRefresh 双门；失败保留旧 DOM
走 `setRefreshError`。结构标记 `.tk-host`（无视觉样式，registry CLASS_EXEMPT）；
表格/徽章/按钮/模态/表单/代码块复用既有 `.table`/`.badge`/`.btn`/`.field`/`.msg`/
`.code` 模式；新增样式 `.tk-dirs`/`.tk-family`/`.tk-fam-name`/`.tk-variant`/
`.tk-write`/`.tk-write-head`/`.tk-writes`/`.tk-note`。

## MCP 页

MCP tab 展示网关面（`/api/mcp`），内部拆成三个子标签：**Servers**、**Routes**、
**Analytics**。子标签选择 persists 在 `localStorage['mcp-tab']`，默认 Servers；同时
**URL hash 子段保留当前子标签**，形式为 `#mcp/servers`、`#mcp/routes`、
`#mcp/analytics`。刷新页面或从链接打开时按 hash 子段定位；子标签切换更新地址栏
（`replaceState`）和 `localStorage`；浏览器前进/后退通过 `hashchange` 切换子标签。
空或非法子段回退到 `localStorage` 或默认 Servers。子标签切换不触发骨架屏或重复拉取；
tab 重入经 `retainTab` 守卫。

**子标签导航复用 Status 页左侧边栏模式**：`.status-layout` 网格（`210px + 1fr`）+
`.status-nav` + `.status-nav-item` + `.status-main`，与 Status 页 `STATUS_SECTIONS`
侧栏同一份 markup/class/ARIA；持久化仍走 `localStorage['mcp-tab']`。

- **Servers** 子标签：servers 表（Name/On/Transport/Auth/Endpoint/Sessions/Errors/MS
  + 末列行内 Test 按钮）+ Refresh 按钮。全部内容单元格在列内折行
  （`overflow-wrap:anywhere`），常规窗口下无横向滚动。**行点击展开详情**
  （`mcpToggleDetail`，双击守卫 `e.detail > 1`，行内按钮不触发 toggle）：
  展开态行带选中浅底（与请求表 `req-open` 同一视觉语言），详情行
  （`mcpServerDetailHTML`）在行正下方原地插入/移除，不重渲染面板；内容分两段——
  面上数据的配置/流量 meta 条（transport/auth/accounts/endpoint/sessions/calls/errors/
  avg latency，复用 `req-meta` 组）与 probe 段（ok/fail badge + serverInfo/协议/延迟 +
  Re-test/Retry）。**tools 列表只在活上游上存在**：首次展开且无缓存 probe 时自动触发
  一次 `POST /api/mcp/test`（握手探测 initialize + tools/list），结果落地后重渲染时
  展开态保留（`mcpDetailOpen` 集合）；工具表（pure.js `mcpToolsTableHTML`）按
  name + description 两列渲染（描述缺失显 `—`，空列表显 not-exposed 提示）。
  **描述是 markdown**（MCP server 就这样发布），经 pure.js `miniMarkdownHTML`
  子集渲染——标题/段落/列表（含嵌套）/代码块/引用/粗斜体/行内码/链接；文本先转义
  再只输出自产标签（第三方描述无法注入标记），链接仅 http(s)；**单换行渲染为
  `<br>`**（工具描述一行一点，折叠换行正是「长文本堆成一坨」的来源）。Test 按钮
  点击会自动展开对应详情行（结果就住在详情里）。嵌套 tools 表不继承主表 min-width
  （styles.css 用直接子选择器钉在主表上）。
- **Routes** 子标签：routes 表（Name/On/Targets 链/Sessions/Errors/MS）。**与 Servers
  同一行点击展开机制**（`mcpToggleDetail(name, 'route')`，同一 `mcpDetailOpen` 集合；
  route 与 server 共享 `/mcp/<name>` 命名空间、不会重名）：详情行（`mcpRouteDetailHTML`）
  给出流量 meta（enabled/sessions/calls/errors/avg latency）+ **failover 链**（每个
  target 一组 `target N`：成员 server + 工具数，按 target 顺序）+ probe 段。
  **路由 probe 是后端聚合**：`POST /api/mcp/test` 接受路由名，后端逐个探测 enabled
  成员（成员失败则跳过，与活网关的降级一致）并经网关自己的 `MergeCanonicalTools`
  合并出规范工具面（首 target 胜出、后端缺失的工具丢弃），因此详情里的工具表就是
  客户端看到的 canonical 名称 + 描述；probe 行显示 `route · N/M targets` 而非 serverInfo。
  probe 按钮同样住详情里（`mcpRunProbe` 为 Servers/Routes 共用）。
- **Analytics** 子标签：消费 `GET /api/mcp/analytics`（server 级 `series` + tool 维度
  `tool_series`），UI 契约与 **Analytics 页同款**——同一 `tokenRangePickerHTML` 时间选择器
  （无 Quota Window 预设）、同一 auto 粒度分段钮（`analyticsGranOptions` 跨度 gating、
  切范围重置 auto、all-time 锚定重发）、同一 X 轴标签密度降级（`analyticsXAxisValues`）、
  柱形图 + 拖选缩放（Reset Zoom）+ tooltip + 可点击 legend chip；柱形渲染同款堆叠语义
  （加性指标 Calls/Errors 每序列堆为当桶总量的一个累计段、tooltip 带 Total 行；
  Avg ms 均值不堆、保持重叠柱——见 `internal/web/assets/AGENTS.md` 图表行）。默认窗口 Last 1h；
  **Last 1h/Today 为 live 窗口，30s 自动刷新**（tick 走 `deferAutoRefresh` 入口/提交
  双门；切子标签停止、进入重新武装，`mcpShowSubTab` 负责）。
  并发守卫：响应落地用 seq 比对防旧数据覆盖新筛选；在途 loading 标志同样只有
  **最新一次 load 可清除**（finally 里的 seq 检查）——被 supersede 的旧 load 提前
  退出不得清标志，否则窗口期内子标签重入的初始加载守卫
  （`!mcpAnalyticsData && !mcpAnalyticsLoading`）会放行重复并发 load。
  工具栏的筛选是**两个 datalist 输入**（与 Analytics 的 provider/model/agent 同款
  commit-on-change + `attachClearable` 交互）：**Server**（server 与 route 共享命名空间、
  混排不区分 kind，建议项跨渲染累加）和 **Tool**（未选 Server 时 disabled；建议项来自
  该 server 的 `tool_series`；换 Server 即清空已选 Tool）。
  **图表 drill-down**：未选 Server → 每 server 一条 series；选中 Server → 该 server
  每 tool 一条（窗口早于 tool 维度采集时回退为该 server 自身 series）；两者都选 →
  单 tool series。指标切换器 Calls/Errors/Avg ms。
  下方 **Summary 表**采用 Status→Token usage→Agents 卡的父子行形式（唯一实现
  `.agent-summary`/`.agent-model`）：父行为 server 总指标，其下子行为各 tool 指标；
  列 Server / Tool、Calls、Errors、Avg ms、Last Call。纯 helper
  （`mcpAnalyticsSummaryGroups`/`mcpAnalyticsSummaryTableHTML`/`mcpAnalyticsChartSeries`
  等）进 `pure.js`。视图状态 persists 在 `mcpa-range`（默认 `1h`）、`mcpa-gran`
  （默认 `auto`）、`mcpa-metric`、`mcpa-server`、`mcpa-tool`。

Servers/Routes 渲染为用户触发（tab 激活/Refresh/子标签切换/Test），Analytics 子标签
另有上述 30s live tick；后台刷新失败保留旧 DOM 走 `setRefreshError`。结构标记
`.mcp-host`（无视觉样式，已登记 registry 的 CLASS_EXEMPT）。**三表列几何固定**：
colgroup 用 `table-layout: fixed`（与请求表同一契约），但不再按百分比均分——短
badge/数字/按钮列给固定小宽度（px），Name/Endpoint/Targets 占剩余弹性空间。
长 endpoint URL 在弹性列内 ellipsis 裁剪并附 `title` tooltip；Targets 链与长 Transport
值在 `.mcp-wrap` 列内 `overflow-wrap: anywhere` 折行；Name/Auth 用 `.mcp-clip` 单行省略。
Servers/Routes/Analytics 各自拥有 realistic `min-width`（760/700/600px）；当侧栏挤占使
卡片内容区小于该宽度时，`.card-body` 横向滚动，避免列被压成不可读的碎片。三表单元格水平
padding 收紧为 10px（默认 14px），为密集列几何腾出约 80px。徽章/按钮复用
既有 `.badge`/`.btn` 模式。
