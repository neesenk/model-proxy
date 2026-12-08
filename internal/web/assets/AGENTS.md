# AGENTS.md - Web UI 规则

修改本目录前读取 `../../../docs/web-api.md`。API shape、状态字段和 mutation 语义以该文档为准；页面/组件实现细节（tick 盘点、请求表、Security 数据面、explain、会话视图与时间线、chat 详情、URL hash、窄屏断点）以 `docs/frontend.md` 为权威定义，本文件不复制。

## 设计系统（v2）

当前 UI 是 v2 设计系统（历史上曾与 v1 在 `/v2/` 并行共存，现已原位替换，v1 与 `/v2/` 路由一并删除，仅保留 `/ui/`）。`styles.css` 文件头注释是设计契约：rem 字阶（根字号是唯一字号旋钮）、圆角分级、海拔分层、选中态统一为指示条/凸起滑块（实心琥珀只留给 `.btn.primary`）、状态一律 badge、颜色只编码语义。

- 纯函数单一事实源在 `pure.js`（含 v2 展示辅助：iconPin/iconRefresh/iconChevron/statusBadge*/kpiDeltaClass/logLineHTML），全部归 `jstests/pure.test.mjs` 行为覆盖；新增纯逻辑先进 pure.js 并补用例。
- `node --check` 语法门禁与 `jstests/contract.test.mjs`（对 `docs/web-api.md` 的字段契约）覆盖 `app.js`/`pure.js`；样式漂移由 `jstests/registry.test.mjs` 门禁保护（见「模式注册表」）。

## 后台 UI 契约总则

优先级固定：信息密度、可读性、操作效率（v2 设计系统服务于此——rem 字阶、密集表格
几何、badge 状态、单实现目录；装饰让位密度与扫读）。新增或重构页面必须逐条满足：

1. **复用组件、布局与设计 Token**：先走「模式注册表」的决策路由消费唯一实现；设计
   Token 即 `styles.css` `:root` 变量组（语义色、`--r-*` 圆角分级、海拔分层、rem 字阶），
   写死色值/字号即违规（「样式约定」）。
2. **页面骨架统一**：列表=数据表一族（`.table` 几何契约），筛选区=工具行控件
   （`.req-input` + 时间维度选择器 + `.clearable`），详情=行内展开/弹层
   （`detailRecordsHTML` 族），编辑表单=`.field`/`.route-target-row`，图表=注册表
   「图表」行（uPlot 唯一实现）；同类页面不得另起骨架。
3. **每页四态**（复用既有机制，不得另造）：加载=首次骨架、再次进入
   stale-while-revalidate（「自动刷新与用户交互门」）；空数据=`No data` 类空态文案
   （pure.js 惯例），不得渲染成空白或伪报错；错误=刷新失败保旧数据 +
   `setRefreshError` 横幅、首次无数据才允许整页错误卡、mutation 错误显后端 message
   （「边界」）；无权限=boot 401 弹 `admin-auth-modal`、会话内单 API 401 沿各部分
   错误态显示，不得白屏/静默。
4. **视图状态可恢复**：筛选、排序、分页状态在刷新/Back 后必须可恢复——主数据面
   （Requests/Security/Live/MCP 子标签/Status section）走 URL hash
   （`requestsFilterQuery`/`requestsFilterFromQuery` + `navHash`/`mirrorHash`，deep
   link 可分享，契约细节见 `docs/frontend.md`「URL hash 视图状态」）；分析仪表盘的
   持久偏好走 localStorage（`an-sort`、`mcpa-*`）。当前无分页控件（请求表虚拟滚动、
   其余全量渲染）；未来引入分页时状态必须进 hash，不得只存内存。
5. **指标标注**：指标必须注明单位（ms/s/%/$·per 1M/requests）、统计口径与时间范围
   （窗口/粒度由时间维度选择器显式呈现，派生 KPI 的口径进 tooltip 或副标题）、数据
   新鲜度（conn 指示 + 自动刷新 + stale 横幅承载）；不得只给裸数字。
6. **完成门禁**：完成后跑「验证」全量——常规 `node --check` + `node --test` jstests +
   `go test ./internal/web`（本项目前端为无构建 vanilla JS，无 TS/ESLint，静态等价物
   是 `node --check` + registry/contract jstests 门禁）；UI 行为/布局改动必须追加浏览器
   门禁 `MP_UI_E2E=1` 的 uie2e（关键交互行为流）+ uivisual（逐 tab 截图供人工复核），
   即「用浏览器检查截图与关键交互」的项目内等价物。

## 模式注册表（单一实现目录）

相似 UI 功能不得出现第二份实现。新 UI 元素的决策路由：① 翻 `styles.css` 的
`/* ---------- 区段 ---------- */` 注释找相近模式 → ② 查下表归类、消费其唯一实现 →
③ 查 `pure.js` 导出；仍找不到才允许新建。新建必须同 commit 完成：实现进唯一事实源
（纯逻辑 pure.js / DOM 装配 app.js / 样式 styles.css 对应区段）、登记下表、
`jstests/registry.test.mjs` 的门禁按需加条目。发现第二份实现时合并回唯一实现，不并存。

| 模式 | 唯一实现 | 已有用例 |
|---|---|---|
| 卡片面板 | `.card`/`.card-head`/`.card-body`，app.js `buildCard` | 所有 tab 的卡 |
| 状态徽章 | `.badge` + pure.js `statusBadge` | 请求 status / guard verdict / pills |
| KPI 瓦片 | `.kpi-grid`/`.kpi` | Dashboard / Analytics / Security |
| 图表 | uPlot（vendor 唯一图表库）：pure.js `analyticsChartSeries`/`mcpAnalyticsChartSeries`（series→数组、零值/gap 语义）、指标表 `ANALYTICS_METRICS`/`MCP_ANALYTICS_METRICS` 的 `stack` 旗标（加性指标〔tokens/requests/failovers/429s/errors 计数/cost〕堆叠柱——每序列是当桶总量的一个累计段；比率/均值不堆、重叠柱）与 `analyticsTipOrder`（浮层行序镜像图表：堆叠类按柱块自上而下=序列倒序、比率类按当桶值降序 null 靠后），app.js `analyticsBarPaths(stacked)`（堆叠段柱底=下方可见序列之和，legend toggle 重排）、`analyticsYRange(stacked)`（堆叠总量封顶）、tooltip Total 行（`stackTotalRow`）与色点（uPlot 会把 series.stroke 归一成函数——求值取色，直接 typeof 'string' 恒 false、色点永无色）、`uplotAxisStyle` 主题轴样式、`dashRenderChart`/`destroyDashChart` 与 `destroyAnalyticsCharts` 实例生命周期 | jstests/pure.test.mjs（chart series 秒制/零值/gap 语义、stack 旗标恰为加性集、TipOrder 行序） |
| 数据表 | `.table`（sticky th 用 `--sticky-top`） | 全部列表 |
| 请求表（三表一份） | pure.js `requestTableHeadHTML`+`requestRowHTML` | Requests / Live 环 / Live 会话 |
| Keys 页（转发 key 分配/label/用量） | pure.js `keysTableHTML`/`keyUsageTableHTML`/`keyCreatedBannerHTML`/`keyRelTime`（列表只出 sha256 id + 前缀；创建横幅是完整 token 的**唯一**显示面，含 Copy；用量表按 model×provider 聚合并对 failures>0 出 badge）+ app.js `renderKeysTab`/`refreshKeysList`/`createAPIKey`/`relabelKey`/`revokeAPIKey`/`toggleKeyUsage`（共享 fetch helpers，usage 窗口 1/7/30d；创建空 label 不铸——`keys-new-err` 提示输入；label 行内编辑复用 Accounts 的 `.acct-rename` 条——空提交=清除回 `<unlabeled>`，端点 POST /api/keys/<id>/label；`createAPIKey` 在途防重——`keysCreating` 忽略重入 + New key 按钮 disabled（在途期间切 tab 重渲染挂出的新按钮同样置灰），成功/失败后恢复、失败保留 label 可重试），样式 `.key-token-row` | jstests/pure.test.mjs（行/前缀不漏全量/相对时间桶/一次性 token 横幅转义/空态/失败徽章/relabel 按钮携带现值）、uie2e.test.mjs（创建带 label → 行内改 → 清空 mutation 族）、r6_loaderguard.test.mjs（双击/连按 Enter 只铸一把、在途 disabled、失败后恢复） |
| 表格溢出 tooltip | app.js `reqTableCellTip`（仅真实截断时动态 `title`，`data-tip-dyn` 标记区分渲染器 title；三表单行省略样式在 styles.css 请求表区段，status 单元除外——badge 芯片不省略） | jstests/uie2e.test.mjs（长 agent 悬停出全文，renderer title 不被覆盖，status 芯片无 “200…” 假截断） |
| 请求详情 | app.js `detailRecordsHTML`（`requestMetaHTML`/`guardMarksDetailHTML`/`chatViewHTML`）+ pure.js `legFailureSummary`（failover 腿 RESULT 区失败证据首行，≤160 字符折叠，全文在 raw response body 面板） | 行内展开 / Live 弹层 |
| guard 徽标 | pure.js `guardMarksHTML` | 请求表 model 单元 |
| 会话视图 | app.js `sessionViewHTML`+`wireSessionTimeline`，pure.js `sessionHealthSummary`（failover 判定的唯一实现是 pure.js `rowFailoverAttempt`，`sessionHealthSummary`/`sessionBarSummary`/`sessionTimeline` 都走它——已提交行的 attempt 是提交前失败跳数，全链失败终态行〔哨兵 `FAILOVER_PROVIDER`〕的是跳数，不得各处直接读 attempt） | Live 会话 / Requests 汇总 |
| 时间线 tooltip | app.js `showTlTip`/`hideTlTip`，pure.js `sessionBarSummary` | 会话时间线 |
| 大 body | app.js `chunkedBodyHTML` | raw body / 大 SSE |
| 弹层 | `data-popup`+`hidden`；body 级走 app.js `comboInstances` | 日历 / combobox / 下拉 / models refresh diff/后台进度/结果浮层（`.models-refresh-pop`，app.js `modelsRefreshResults` 回填存活，运行中以 `/api/models` 的 `refreshes` 为唯一事实源） |
| 时间维度选择器 | pure.js `tokenRangePickerHTML`（`TOKEN_RANGES` 预设 + 双月日历；tr-* 样式）+ 各 tab wiring（Status tokens 区 / Analytics 工具栏 / Accounts Token usage 区块 / MCP Analytics 子标签）；Quota Window 预设跨 provider 语境复用 `quotaWindowFromSec`，provider 语境（Analytics）用 `quotaWindowForProvider` | jstests/pure.test.mjs（tokenRangePickerHTML 开/合两态 + quotaWindowFromSec/quotaWindowForProvider） |
| 分钟级时间筛选（Requests log 页） | pure.js `requestTimePickerHTML`（同族 tr-* 单月日历 + Hour/Minute 级联下拉；`parseRequestTimeValue`/`requestTimeValue`/`requestTimeBounds` 编解码与 from/to 换算）+ app.js `renderRequestTimePicker`/`requestTimePickerClose`（级联单点语义、hash `time` 键；契约见 `docs/frontend.md` Requests 页段落）；新增性状类 `.tr-time-col`/`.tr-time-field`/`.tr-time-select` + `.req-controls` 下 popover 纵向布局覆盖（触发钮在工具行中部，横向双栏会顶出视口右缘） | jstests/pure.test.mjs（parse/value/bounds/label 级联语义 + codec time 键 + picker 开合/禁用态） |
| 面板内子标签导航 | Status 同款左侧边栏 `.status-layout`/`.status-nav`/`.status-nav-item`（`data-mcp-tab` 驱动） | MCP tab 的 Servers/Routes/Analytics 子标签切换 |
| MCP server/route 详情（行内展开） | app.js `mcpServerDetailHTML`+`mcpRouteDetailHTML`+`mcpToggleDetail`+`mcpRunProbe`（Servers 与 Routes 行点击原地插删详情行，双击守卫；probe 结果与 tools 表住在详情里），pure.js `mcpToolsTableHTML`，样式 `.mcp-row`/`.mcp-open`/`.mcp-detail-row` | jstests/pure.test.mjs（mcpToolsTableHTML 转义/空描述/空列表/markdown 描述）、uie2e.test.mjs（详情族：展开 + 自动 probe + tools 表） |
| Markdown 子集渲染 | pure.js `miniMarkdownHTML`（工具描述等第三方 markdown：标题/段落/列表〔含嵌套〕/代码块/引用/粗斜体/行内码/链接；先转义再只输出自产标签，链接仅 http(s)，单换行 `<br>`），样式 `.md-p`/`.md-h`/`.md-ul`/`.md-ol`/`.md-li`/`.md-code`/`.md-pre`/`.md-quote`/`.md-hr`/`.md-a` | jstests/pure.test.mjs（转义/注入/列表嵌套/代码块/链接协议/换行） |
| 筛选输入清除 | `.clearable`/`.clear-x`，app.js `attachClearable`（契约见 `docs/frontend.md`） | combobox / datalist 筛选输入、带 All 默认项的筛选 select |
| 目录匹配列表 | `details.cat-match` + pure.js `catalogMatchHTML`/`catalogMatchEditorHTML` + app.js `saveCatalogMatch`（契约见 `docs/frontend.md`） | Status Model Catalog 卡 |
| 模态 | `<dialog>`（`.live-detail-pop`） | Live 详情 / confirm / Add provider / provider models 编辑（`provider-models-wide`）/ provider 设置（`provider-settings-wide`：Outbound proxy 三选一〔继承全局 / 直连 off / URL〕+ Priority + Billing + 三个 base URL；pure.js `providerSettingsEditorHTML`/`providerSettingsDiff`〔只提交改过的键，清空 = `null`〕+ app.js `openProviderSettings`/`saveProviderSettings`；入口是 Accounts 侧栏每行末尾的 ⚙〔`data-edit-provider`，行包成 `.acct-nav-row`——按钮不能嵌套按钮〕；预填自 `/api/config provider_meta`，`proxy_url` 已去 userinfo） |
| 表单控件 | `.field`/`.req-input`/`.route-target-row` | 全部表单与工具行；`.alias-row`（Status→Models provider 编辑器的 上游模型→暴露名 行，pure.js `aliasRowHTML`/`providerModelsEditorHTML` + app.js `openProviderModelsEditor`/`saveProviderModels`） |
| 按钮 | `.btn`（`.small`/`.primary`/`.danger`） | 全部动作 |
| 状态开关 | `.switch`（原生 checkbox 语义 + appearance:none 轨道/滑块；macOS 风格：蓝=on 中性灰=off；styles.css switch 区段） | Status→Models 模型行；交互链（cancel 回退 / 500 持久化失败告警不回退）钉在 jstests/uie2e.test.mjs switch 族 |
| 日志行 | `.log-line` + app.js `bindLogSelection` | Logs 卡 |
| JSON 高亮 | `.code` 容器 + `.j-key`/`.j-str`/`.j-num`/`.j-lit`/`.j-com` token；pure.js `highlightJSON`（json）/`highlightYAML`/`highlightTOML`/`highlightEnv`（`highlightConfig` 分发） | body/JSON 视图、takeover 模板/渲染预览 |
| 刷新门 | app.js `deferAutoRefresh`+`cancelAutoRefreshHold` | 全部 tick/SSE 渲染 |
| tab 保留 | app.js `retainTab` | 全部 tab |
| stale 横幅 | app.js `setRefreshError` + pure.js `staleDataText` | 刷新失败路径 |
| 全局凭据横幅 | index.html `cred-banner` 容器 + pure.js `credentialBannerHTML`（/api/status `credential_alerts` → 文案；池键经 `providerDisplayName` 折叠、label 未落地回退 8 字符 id；session-expired 给 re-login 命令、auth 提示换 key、plan-inactive 提示续费或移除账号、account-disabled 提示更换或移除账号——后两类与控制台型 provider 的 auth 只来自转发路径证实的凭据拒绝〔`quota[name].denial`，其配额轮询永远成功〕；原始错误进 title）+ app.js `renderCredBanner`（搭 conn tick 与 Status tab 两个既有 /api/status 轮询，chrome 级豁免交互门；Accounts 页 `loadAccountsData` 也在 `accountsReqSeq` 守卫后同步喂它，删账号/删 provider 立清横幅），样式 `.cred-banner`/`.cred-banner-line`（topbar 区段，非 sticky——不与 `--sticky-top` 表头几何耦合）；常驻至凭据恢复或账号移除（轮询记录同步成功/reload 剪枝自清、拒绝记录在该账号下一次 2xx/reload 剪枝自清）、不可关闭；同一套类别词表供 Accounts 页 Usage 提示消费（pure.js `accountDenialLabel` 决定正文拒绝行何时打印、`accountRemainingLabel`/`accountUsageState` 决定摘要与展开）；`quotaErrKind` 另有 `proxy` 类——出站代理拨号失败（pure.js `proxyUnreachable`，Go 孪生 `upstreamproxy.ParseUnreachable`）**先于**网关拒绝与 auth 关键词判定：错误串里的 auth 主机名不得把它归成凭据问题（Go 侧 `runtime.CredentialErrClass` 同序），`syncErrLabel` → `Proxy unreachable`，Accounts Usage 横幅附 `proxyFailureHint` 说明行（哪个代理、原因、是否该 provider 自己的 `proxy_url`〔`/api/accounts` 的 `proxy_url`〕、在 ⚙ 里改），原始错误进 title | jstests/pure.test.mjs（文案映射/label 折叠/空态/转义/拒绝类别与优先级；proxy 类与说明行、`legFailureSummary` 对代理拨号失败的腿以 “Proxy unreachable (<addr>: <cause>)” 开头）、autorefresh.test.mjs（chrome 豁免钉）、uie2e（出现/消失路径；订阅失效的横幅文案与 Accounts Usage 提示；⚙ provider 设置浮层 mutation 族） |
| 视图状态 | pure.js `requestsFilterQuery`/`requestsFilterFromQuery`/`mcpSubTabFromHash`/`mcpHash`，app.js `statusHash` | URL hash |
| 并发上限呈现（忙不是坏） | pure.js `providerBusy`/`concurrencyUsage`/`concurrencyNote`/`providerRowActions`/`routeDownState` + app.js `healthPill`/`renderProvidersCard`（Unfreeze 仅冻结行；健康带上限行出 Freeze + Clear cap）/`clearCapProvider`/`routeDownNodeHTML`，样式 `.route-node.busy`（不划删除线；契约见 `docs/frontend.md`「并发饱和读作 busy」） | jstests/pure.test.mjs（饱和判定、in flight/cap、来源 note、按钮分工、skipped 原因分类）、uie2e.test.mjs（并发门禁族：busy 节点不划线、Freeze + Clear cap、Unfreeze 仅真冻结、Clear cap 发 reset） |
| loader 并发守卫 | pure.js `seqGuard`（每个可重入 loader 一个实例：`next()` 取本次请求的递增序号、`isLatest(token)` 判定仍是最新一次请求；每个 await 之后、任何状态写入之前比对——被 supersede 的 load 不写数据/错误横幅/配额快照/首屏 error、不重武装 timer，最新 load 拥有渲染；序号只在发它的实例内可比）+ app.js 的全部 latest-wins 请求守卫 `reqLoadSeq`/`securityReqSeq`/`securityRulesSeq`/`mcpAnalyticsReqSeq`/`takeoverReqSeq`/`accountsReqSeq`/`analyticsReqSeq`/`keysUsageReqSeq`（Requests、Security 审计与 Rule hits、MCP Analytics、Takeover、Accounts、Analytics、Keys 用量卡）与 `yamlLintSeq`/`previewSeq`（非 loader 的两处请求守卫：YAML 编辑器的防抖 lint、Takeover 确认弹窗预览——previewSeq 是闭包内实例，每次开弹窗一份）；这是 app.js 里唯一的 latest-wins 守卫写法，新增代码不得手写计数器；seq 检查排在 background commit 门之前——被取代的后台 load 直接丢弃、不 park；仍手写的只有 Takeover 模板编辑器预览的 `tkPreviewSeq`（守卫实例随 modal 生命周期存在 dataset，迁移需先决定实例归属）、时间线 tooltip 的 epoch 计数器与各 id 生成器，均在 r6_loaderguard.test.mjs 的 HANDROLLED_EXEMPT 里逐条带理由豁免 | jstests/r6_seqguard.test.mjs（乱序落地丢弃、顺序落地全应用、多 loader 序号互不干扰）、jstests/r6_loaderguard.test.mjs（执行真实 loader：迟到响应/迟到失败不落地、交互门语义不变；接线契约按形状禁止任何手写 latest-wins 计数器——不依赖 Seq 后缀——并要求每个 seqGuard 实例都被本文件的用例实际驱动） |

样式漂移门禁（`jstests/registry.test.mjs`，随 `node --test` 与 `go test ./internal/web` 跑）：

- **class 白名单**：app.js/pure.js/index.html 输出的每个静态 class 必须在
  styles.css 有定义，或登记进测试的 `CLASS_EXEMPT`（每条带一句理由）。
  新 class 二选一：按既有模式补样式，或进 EXEMPT 说明为何不需要样式；
  不再输出的 EXEMPT 条目会被测试清退（防死豁免）。
- **色值区**：styles.css 的硬编码颜色只允许出现在 `:root` 块（亮/暗两处）、
  CodeMirror 区段、以及字面白名单（`.btn` 实心档的 `#fff`/`#000`/`#1c1200`
  与两处 scrim 阴影）；新颜色必须进 `:root` 变量（设计契约见文件头）。
- **ID 锚点**：styles.css 的 `#id` 选择器只允许既有的页面宿主/结构锚点
  （表格几何、sticky 宿主、单页覆盖），组件样式一律 class——`#id` 规则无法
  复用，正是一次性实现滋生的位置。
- **文档同步**：上表反引号符号由测试核对确实存在于资产中——实现改名时
  注册表必须跟着改，否则测试红。

## 边界

- UI 展示后端返回的状态，不在前端重新推导熔断、quota 或 schedule 结论。
- 所有 mutation 成功后刷新对应视图；错误必须显示后端 message，不能静默吞掉。
- SSE 订阅断开后清理 listener/timer，重连不得重复绑定。
- 日志、Raw YAML 和大 JSON 保持页面可滚动，不能通过压缩容器隐藏内容。
- 敏感 request/response body 只在 detail 视图按需加载，列表只使用 metadata。

## 自动刷新与用户交互门（框架特性）

- 任何 timer/SSE 驱动的局部重渲染必须经过 `deferAutoRefresh`（入口/commit 两处都要）：
  面板内有弹层（`[data-popup]` 且非 `hidden`）、焦点在可编辑控件（input/select/textarea/
  contenteditable/combobox —— 原生 `<select>` 或 datalist 弹层打开时控件持焦点，同一机制覆盖）、
  或存在文本选区时，刷新延后，交互结束约 400ms 后由 hold watcher 补一次新刷新。
- 新增弹层（popover/日历/下拉菜单）一律加 `data-popup` 属性 + 关闭时用 `hidden` 属性；
  挂在 `document.body` 的浮层走 `comboInstances` 注册（见 combobox）。唯一进度豁免是
  models refresh 的忙碌浮层：它另带 `data-refresh-progress`，因无任何交互控件而不持门，
  让 5s Status tick 能持续更新服务端进度；完成态移除该标记、恢复普通弹层持门。
- 不得在 `document.activeElement === select` 时重建该 `<select>` 的 `<option>`（会关掉
  OS 绘制的下拉框）；延后并在 blur 时重试。
- 重渲染会折叠用户展开的 `<details>` 时必须先快照后恢复（见 renderLogsInto 的
  `logsOpenDetails`）。
- 用户主动触发的渲染（筛选点击、mutation、切 section）绕过门：它们自己会先关闭弹层。
- 新增 timer/SSE tick 必须复用 `deferAutoRefresh` 双门 + `cancelAutoRefreshHold` 停止钩子（仅写 topbar chrome 文本的 tick 才允许豁免），并在 `jstests/autorefresh.test.mjs` 加钉；现有 tick 盘点见 `docs/frontend.md`。顶栏心跳本身只写 chrome。另一个同豁免的 tick 是**重启恢复探测**（`startRestartProbe`，仅在 daemon 宣布重启后的几秒内存在：`setInterval` 1s → 首个应答 `stopRestartProbe`；只写 `setConn` 与凭据横幅，不碰面板 DOM）——钉在 `jstests/liveevents.test.mjs`，行为在 `jstests/uishutdown.test.mjs`。
- **可点击表格行的双击守卫**：rule 行、blocked 行与 Activity feed 行（点击 toggle analyze 展开）的 `onclick` 必须 `if (e.detail > 1) return`——双击的第二击是文字选择手势的一半，再跑一次动作（toggle/下钻）既破坏选择又白付一次全表重渲染；feed 行的 detail 列带可复制的 LLM verdict 原文，该守卫是复制体验的一部分。rule 过滤点击路径（`setSecurityRule`）**不得重建 leaderboard 表**（只 `syncRuleSel` 原地翻 class）：两击之间替换行节点会打断浏览器的双击计数，文字永远选不中；leaderboard 的数据重建只在 loader（loadSecurity/loadSecurityAdjudications/loadSecurityRules，数据真变了）里做，`renderSecurityFeed` 尾部只做 sel 同步。
- **Security loader 的渲染 commit 必须过交互门的 commit-time 检查点**（框架双门的第二门，见 deferAutoRefresh 注释；Status 页的同款）：四个 loader（loadSecurity/loadSecurityAdjudications/loadSecurityBlocks/loadSecurityRules）fetch 落地后**不得直接重建面板**——切回 Security 必然触发这些 fetch，用户双击落在飞行窗口内时无条件 commit 会吃掉选区并卡顿（"切回来一双击就卡"的确定路径）。统一走 `commitSecurityRender()`：无交互立即 `securityRenderAll()`（KPI+feed+leaderboard+blocks 从已存数据整面重绘——parked fire 会被后落的 loader 替换，任何半边的提交都不得丢失，所以 commit 必须是全量单函数）；有选区/焦点时 park 到 hold watcher，手势结束约 400ms 后落地。同步用户动作（过滤点击、verdict select、hash 恢复）仍直接调 renderer——用户发起的渲染按契约绕过门。
- **feed 表数据未变时必须跳过重建**（`securityFeedFingerprint`，同 Logs 卡 logsPrevKey 惯用法）：commit 门只能看到"已存在"的选区，fetch 落在双击两下之间时门看不到、却照样整表 innerHTML 换血。因此 `renderSecurityFeed` 对"决定 markup 的一切输入"（过滤后的 rows、hints、limit/show-more 可见性）做指纹，指纹未变且表已在屏上就完全不写 DOM——增量状态（analyze 展开、用户选区）随原 DOM 存活；渲染非表格态（audit off、无匹配）时指纹清零。任何新增影响 feed markup 的输入（新列、新徽章、新 hint 源）都必须进指纹，否则会出现"数据变了表不刷"。
- **切 tab 不得闪骨架屏**：每个 tab 的骨架/loading 只在首次激活构建；再次进入保留已渲染 DOM，原地刷新数据（stale-while-revalidate，与 Status cache 同策略）。重入守卫用共享的 `retainTab(panel, marker, refresh)`，行内 session 链接点击拦截用 `sessionLinkClick`（app.js）。表格类刷新（loadRequests/loadSecurity）fetch 期间保留旧表，仅空表才显示 loading 提示。
- **切 tab 的几何稳定**：文档滚动跨 tab 共享（面板用 display 切换），所以每 tab 记住自己的 scrollY（`tabScrollMemory`，存/取都在 `showTabPanel`），不让浏览器把 scrollY 钳到新面板高度；Live 环**跨重挂载保留已完成行**（in-flight 行丢弃——断连期间错过 end 事件，那些行会永远挂着进行中态），保留环在挂载同一 task 内同步回放，session 选择重入时恢复，空环由 CSS min-height 兜底——切进 Status/Live 不许出现「旧表 → connecting 短桩 → 逐行长回」的三段跳。入场淡入只允许纯 opacity 动画（不动 layout，避开 sticky 陷阱），`prefers-reduced-motion` 下关闭。钉在 `assets_test.go` 的 `TestWebAssetsTabSwitchStabilityContract`。
- **后台刷新失败不得覆盖旧数据**：每个部分独立 settle，失败部分保留上次成功值
  （绝不写成空数组/空骨架），通过 `setRefreshError`（`.refresh-err` 横幅，文案用
  pure.js `staleDataText`）提示，下一次成功清除横幅；只有首次加载（无任何数据）才
  允许整页错误卡片。失败路径必须重新武装自动刷新 timer。
- 各页面/组件的实现级行为契约（请求表三合一与虚拟滚动、Security 数据面合并、行内 analyze、会话视图与时间线、chat 详情视图、URL hash、窄屏断点、tick 盘点）见 `docs/frontend.md`；新增页面级行为归该文件。

## 契约变更

新增或修改 `/api/*` 字段时先更新 `docs/web-api.md`，再更新前端。前端不得依赖未文档化字段。

## 样式约定

- 文案大小写规范：**控件标签、列头、卡标题、KPI 键一律 Title Case**（Auto/Minute/By Model/Cost Share/Test All/All Agents…）；豁免：数据式 chip/tooltip 行（`243 requests`、`p50 4.2s`）、单位（`ms`）、镜像 YAML 键的表单/摘要标识（`openai_base_url`、`listen`）、句子型提示（首字母大写即可）。API 值（granularity id、by 值、过滤器值）不受展示层影响，仍为小写。
- 颜色一律引用 `:root` 的 CSS 变量（`--surface-2`、`--border`、`--text`、`--muted`、`--accent` 等），禁止写死色值——dark 主题靠 `prefers-color-scheme` 重定义同一组变量成立，写死色值会在深色下破损。
- 字号一律 rem（根字号 `html { font-size }` 是全局缩放旋钮）；间距/固定 chrome 高度用 px。
- 表单控件必须套用既有的控件样式组之一：整宽表单用 `.field`（input/textarea/select），工具行内联控件用 `.req-input`，路由编辑行用 `.route-target-row`。**裸 `<input>`/`<select>` 会渲染成浏览器原生样式，与主题不符**——新增控件时先归组，不要写一次性 ID 样式。
- 控件视觉语言统一为：`var(--surface-2)` 底 + `1px solid var(--border)` + `var(--r-control)` 圆角，focus 态 `outline: 2px solid color-mix(in srgb, var(--accent) 45%, transparent)`；新控件样式沿用这组值。
- 原生控件优先保留语义：能用 `accent-color`（checkbox/radio）就不用 `appearance: none` 全自定义；确需自定义时必须补全勾选标记、focus 环、disabled 态。

## 验证

```bash
node --check internal/web/assets/app.js internal/web/assets/pure.js
node --test internal/web/jstests/*.test.mjs
go test ./internal/web -count=1
```

jstests glob 包含浏览器 e2e（`uie2e.test.mjs` 行为流 + `uivisual.test.mjs` 视觉检查），
但它们是**按需门禁**：默认快速 Skip，不进每次修改的全量；UI 改动提交前用
`MP_UI_E2E=1 node --test --test-concurrency=1 internal/web/jstests/uie2e.test.mjs internal/web/jstests/uivisual.test.mjs`
运行（无浏览器 Skip，加 `MP_REQUIRE_UI_E2E=1` 升级为 FAIL；契约与实现陷阱见
`docs/engineering/testing.md`「UI 浏览器 e2e」）。

结构自查（新增 UI 元素时）：模式注册表是否已归类？相似功能（表格/徽章/弹层/tick）是否复用唯一实现？新 class 是否有样式定义或 `CLASS_EXEMPT` 理由？

`pure.js` 只收零 DOM 依赖的纯函数（esc、格式化、YAML 高度计算等；框架级守卫工厂 `seqGuard` 是唯一例外——计数器活在 app.js loader 持有的实例里，模块顶层无状态），
`app.js` 从 `./pure.js` import；新增纯逻辑先进 pure.js 并在
`jstests/pure.test.mjs` 加行为用例，locale/时区相关的渲染留在 app.js。

布局改动还需检查窄窗口、短窗口、长日志、长 YAML 和 hover/selection 状态。
