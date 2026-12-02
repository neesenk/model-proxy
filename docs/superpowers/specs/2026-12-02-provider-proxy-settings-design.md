# provider 代理设置入口 + 代理不可达的友好展示 — 设计

> 2026-12-02。起因：codex 的 `proxy_url` 指向 `127.0.0.1:7897`，该代理停掉后配额同步连续
> 失败 40 小时（12-01 一天 583 行 `[quota] codex#… sync failed (… proxyconnect tcp: dial tcp
> 127.0.0.1:7897: connect: connection refused)`），界面上只看得到笼统的「Sync error」；而要
> 去掉这个代理只能手改 `~/.model-proxy/provider.json`。

## 目标与范围

1. provider 的 `proxy_url` 有正规的配置与清除入口（CLI + Web）。
2. 代理不可达这类网络错误，在 **Web 与 CLI 的展示面**给出说明：哪个代理、什么原因、是不是
   这个 provider 自己配的、怎么改；原始错误串保留为证据。

不在范围（用户裁定）：serve.log 的行文案与节奏不变；凭据横幅与 Schedule 的 `credential`
徽标不接代理类错误（它本来就不是凭据问题，现有逻辑已不标）。

## 语义：provider 代理的三态（既有配置语义，不变）

`providers.<name>.proxy_url`：

| 值 | 含义 |
|---|---|
| 未设置 | 继承全局链：顶层 `proxy` → `HTTPS_PROXY`/`HTTP_PROXY` → 系统代理 → 直连 |
| `off`（别名 `direct`） | 显式直连 |
| `http(s)://` / `socks5://` URL | 经该代理（userinfo 允许） |

入口层只多一个界面关键字 **`inherit`**（CLI flag 值 / Web 单选项）= 清除该键、回到「未设置」。
它不是配置值，不写进 provider.json。

## CLI

- `model-proxy provider set <name> --proxy-url <URL|off|inherit>`
  - `URL`：校验（`upstreamproxy.ValidateSetting`）后写入；
  - `off`：写入 `off`；
  - `inherit`：清除（`provider set` 本来就能改任意已存在的 provider，含 aqp/codex 这类厂商
    provider）。
  - 落盘走既有路径（`providerstore.Mutate`：锁内 RMW + 整体 effective 校验 fail-closed）→
    `MaybeReloadDaemon` 热重载。输出说明结果：
    `✓ codex: proxy_url = http://127.0.0.1:7897` / `✓ codex: proxy_url = off (direct)` /
    `✓ codex: proxy_url cleared — follows the global proxy setting`。URL 含 userinfo 时输出脱敏。
- `model-proxy provider add <name> … [--proxy-url <URL|off>]`：新增时可直接指定。
- 不另起 `model-proxy proxy …` 子命令（要同步注册表/帮助/Usage/CLI.md 四处，且与
  `provider set` 重叠）。

## Web（Accounts 页）

- **入口**：左侧 provider 列表每行末尾（账号数徽标旁）一个齿轮按钮，点哪行改哪个。行由
  单个 `<button class="acct-nav-item">` 变为 `.acct-nav-row` 包住「选择按钮 + 齿轮按钮」
  （按钮不能嵌套按钮）；选择行为、hash、active 态不变。
- **浮层**：`<dialog>`（与 provider models 编辑、Add Provider 同一族），标题
  `Provider settings — <name>`，字段：
  - Outbound proxy：单选 `Inherit the global proxy setting`（默认）/ `Connect directly (off)` /
    `Use proxy` + URL 输入；
  - Priority（整数，越小越先试）、Billing（`plan` / `pay-as-you-go`）；
  - `openai_base_url` / `anthropic_base_url` / `usage_url`（预填当前值，留空保存即清除）。
  - **只提交改过的字段**；文本框清空 = 该键提交 `null`（= 删除键，沿用
    `/api/config/edit` 既有约定）。保存 = `POST /api/config/edit {kind:'provider', name, data}`
    → daemon 热重载 → 刷新 Accounts 与 Status。后端 message 原样显示（校验失败时 store
    不变、reload 回滚），浮层保留供修正。
- **后端**（两处小改，均为既有接口）：
  - `POST /api/config/edit kind=provider` 的标量白名单加 `proxy_url` 与 `priority`（此前两者被
    **静默忽略**）；`proxy_url: null` → 清除。校验仍由保存时的 `ValidateProviders`
    fail-closed 完成（`provider %q: proxy_url: …`）。
  - `GET /api/config` 的 `provider_meta[name]` 增加 `proxy_url`（**去掉 userinfo**，代理 URL 里
    的账号密码不进界面）、`openai_base_url`、`anthropic_base_url`、`usage_url`、`billing`
    （`priority`/`alias` 已有）。
- Add Provider 表单不加代理字段（加完后用齿轮设置即可）。

## 代理不可达的识别（一处规则，Go + JS 孪生）

Go 侧 `internal/upstreamproxy`：

- `Unreachable{Proxy, Cause}`：`Proxy` 是代理的 host:port（不含 userinfo），`Cause` 是底层
  原因（`connection refused`、`i/o timeout`、`no such host`…）。
- `AsUnreachable(err)`：有 error 对象时按类型识别——错误链里的 `*net.OpError` 且
  `Op == "proxyconnect"`（HTTP/HTTPS 代理）或 `"socks connect"`（socks5 代理）。
- `ParseUnreachable(text)`：只有文本时按字符串识别（`proxyconnect tcp: dial tcp <addr>: <cause>`
  / `socks connect tcp <addr>-><dst>: <cause>`）。配额快照的 `Err`/`SyncErr`、请求日志腿行
  在展示层都只剩文本。
- `Redact(setting)`：导出既有的 userinfo 脱敏。

JS 侧 `pure.js`：`proxyUnreachable(text)` 是 `ParseUnreachable` 的孪生（与
`quotaErrKind` ↔ `runtime.CredentialErrClass` 同一种关系），供只有字符串的 Web 展示面使用。

归属判定（展示层，用已有配置）：失败的地址等于该 provider `proxy_url` 的 host:port →
「由该 provider 的 proxy_url 指定」；否则 →「不是该 provider 自己设的（继承自全局 proxy /
环境变量 / 系统代理）」。

## 展示面

- **Web Accounts / Status**：`quotaErrKind` 新增类别 `proxy` → 药丸文案 **`Proxy unreachable`**
  （此前是笼统的 `Sync error`）；Usage 区的失败横幅给出提示行，例如
  `Proxy 127.0.0.1:7897 refused the connection — set by this provider's proxy_url. Start the proxy, or change it: Accounts → <provider> → ⚙ Proxy.`
  原始错误串在 tooltip。
- **Web Requests 详情**：腿证据识别到代理不可达时，摘要行先给
  `Proxy unreachable (127.0.0.1:7897: connection refused)`，不再让 160 字符截断切掉末尾的
  地址与原因；全文仍在 raw response body 面板。
- **CLI**：`model-proxy status` 的 `no data (…)`、`model-proxy usage` 的 `(unavailable: …)`
  同样给说明 + 修法（`model-proxy provider set <name> --proxy-url <URL|off|inherit>`），原始
  错误串保留在后面。顺带补上 CLI status 解码 `/api/status` 时缺的 `SyncErr`：留有旧快照的
  同步失败此前在 CLI 面板上完全不可见。

## 错误处理

- 非法 `--proxy-url`（协议不对/不是 URL）→ CLI 立即 `✗ --proxy-url …`，不落盘。
- Web 保存被后端拒绝（如清除 vendor provider 的 base URL 导致校验失败）→ 浮层内显示后端
  message，store 不变。
- 识别不到的错误形态一律保持现有文案（不猜）。

## 测试

- Go：`upstreamproxy`（类型识别 ×http/socks、文本识别、脱敏）；`cli/provider`（三态、非法值、
  输出文案、热重载调用）；`admin`（白名单接受 `proxy_url`/`priority`，`null` 清除，userinfo 不进
  `/api/config`）；`app` 的 `/api/config` 字段契约测试；`cli/status` 与 `provider` usage 的
  代理不可达文案（原始串保留）。
- JS：`pure.test.mjs`（`quotaErrKind` 的 proxy 类、文案、提示行、`legFailureSummary` 前置）；
  `contract.test.mjs`（`provider_meta` 新字段）；`registry.test.mjs`（新 class）；
  `uie2e.test.mjs`（齿轮 → 浮层 → 设置代理 → 热重载后按钮/状态变化 → 清除）。
- 门禁：仓库基线命令 + `MP_UI_E2E=1` 的 uie2e/uivisual。

## 文档同步

`CLI.md` §22、`docs/web-api.md`（`/api/config` 的 `provider_meta` 字段、`/api/config/edit`
的 provider 键）、`docs/frontend.md`（Accounts 齿轮与设置浮层、代理不可达文案）、
`internal/web/assets/AGENTS.md` 注册表（模态行 / Accounts 行）、
`docs/architecture/runtime-state.md`（同步失败在 Web/CLI 的展示类别）、
`docs/decisions/intentional-behaviors.md`（新增条目）。

## 判断项（用户未作答，按最佳判断执行，易改）

- 齿轮放在**每个 provider 行**（而非标题旁一个作用于选中项的按钮）。
- 浮层是**通用 provider 设置表单**（代理 + 优先级 + 计费 + 三个 base URL），而非只有代理。

## 取舍记录

- 不新增 `PATCH /api/providers/<name>`：`/api/config/edit kind=provider` 已是 provider 的编辑
  入口，补白名单即可；再加一条会形成第二份实现。
- 代理不可达的说明只在展示层生成，不在错误产生处改写错误串：serve.log、请求日志腿行、
  `SyncErr` 存储的仍是原始证据（「失败文本即证据」），展示层负责解释。
- 归属判定只比较地址、不解析生效链：展示层没有解析器（它在 daemon 的出站路径上），而
  「是不是该 provider 自己配的」用 `proxy_url` 的 host:port 对一下就够准。
