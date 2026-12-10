# 后端契约参考（逆向实测）

> 从 AGENTS.md 拆出。**改对应 provider 前必读**；新增 provider 契约追加于此。文件命名/凭据规则也在此。

## Token 文件命名

| provider_id | suffix | 文件名 |
|---|---|---|
| aqp / codex | apikeys（OAuth 池）/ oauth_auth（legacy 单账号） | 池 `~/.model-proxy/<name>_apikeys.json`（每账号一个 OAuth blob，见 provider-pools.md「OAuth 账号池」）；legacy 单账号文件仅在无池时生效 |
| static | apikey | `~/.model-proxy/<name>_apikeys.json`（账号池）；无 legacy singular fallback |
| zhipu / deepseek / kimi-code / qwen-plan / step-plan / mimo / openrouter / opencode-go / typesafe | apikey | `~/.model-proxy/<name>_apikeys.json`（账号池）；旧单数 `_apikey.json` 仅只读 fallback |
| volcengine | apikey | `~/.model-proxy/<name>_apikeys.json` — 每账号 `{api_key, access_key, secret_key}`；旧单数仅 fallback |

路径从 provider name（config 一级 key）派生，支持多实例（如 `zhipu-personal` / `codex-work`）。多账号见 `docs/architecture/provider-pools.md`。所有路径（CLI `login`、`BuildOne`、web 异步登录、`logout`）一律用 config name，**包括 aqp/codex**（`RunLogin`/`runCodexLoginFlow` 接收 `provName` → login 内部 `oauthAuthFilePath(HomeDir(), provName)`，与 `internal/accounts` 的 `AuthFilePath(provName, "oauth_auth")` 同一路径）；曾有的「CLI login 硬编码 provider_id → 非同名实例读写错位」bug 已修，`TestAqpCodexLogin_PoolsUnderConfigName` 守护（OAuth 登录落池按 config name）。OAuth 凭据不得由 Web/CLI 直接 `os.WriteFile`/`os.Remove`：**池化路径**统一经 `login.AddOAuthAccount`（upsert）与 `accounts.Store`（删除/改名），provider 实例经 `provider.OAuthBlobStore` 缝读写自己账号的池槽（codex 的 refresh 写回在池锁内）；**legacy 单文件路径**的写入/清除经 `provider.WriteCodexAuthFile` / `provider.ClearCodexAccount`（aqp 侧的 legacy 读取/清除是 `provider.LoadAqpAccount` / `provider.ClearAqpAccount`；aqp 的落盘只有上面的池化路径，没有单文件写入口），最终由 `credstore.Ref` 执行 file/keychain 选择、原子权限、来源标记与跨模式删除。

## 可取消模型列表读取

daemon 模型刷新通过 `provider.FetchModelsContext` 调用各 HTTP provider 的
`FetchModelsContext(context.Context)` 能力；Bearer `/models`（含 mimo /
opencode-go / openrouter / step-plan —— 曾只有不可取消的旧版 `FetchModels`，
导致 Web `models refresh` 拿不到在线列表、只能回退重验路由模型，与 CLI 行为
不等价）、Codex 定制列表和 Volcengine V4 callback 均把 context 传到 HTTP 请求。
原有 CLI `FetchModels()` 仍复用同一读取逻辑。缺少可取消能力的实现（static：无
`/models` 端点）返回 unsupported，不能启动脱离生命周期的后台 fetch；
`TestFetchModelsContext_ProviderCoverage` 钉住「有 `/models` 端点的 provider 必须
实现可取消变体」的 CLI/Web 等价契约。
刷新事务与取消后的副作用契约见 [Web/API](web-api.md#模型刷新提交边界)。

## compass 网关契约（实测）

> model-proxy 内部称 `aqp`（config `provider_id`、`aqp_oauth_auth.json`、`aqp_mint_url`）；上游是 `compass.llm.shopee.io`，故保留 compass/CQP 称谓。

| 端点 | 方法 | 鉴权 | 路径 |
|---|---|---|---|
| CQP key 签发 | POST | SSO cookie | `/api/v1/cqp/ccswitch/api_key/get_or_generate` body `{}` |
| 模型列表 | GET | CQP Bearer | `/compass-api/v1/models` |
| 消息（anthropic） | POST | CQP Bearer | `/compass-api/v1/messages` |
| 响应（openai） | POST | CQP Bearer | `/compass-api/v1/responses` |
| 月度用量 | POST | SSO cookie | `/api/v1/cqp/ccswitch/monthly_usage` body `{"project_id":"..."}` |
| 客户端版本检查 | POST | SSO cookie | `/api/v1/cqp/ccswitch/client-version/check` body `{"client_version":"x.y.z","platform":"macos|windows|linux"}`（AIS Switch 0.2.1 新增） |

CQP key 长效，签发响应不带过期字段（缓存与换新见下段）。SSO cookie 值已含 `SSO_C=` 前缀，直接作 Cookie 头值。`/v1/messages` 走 cqp 时需 `?beta=true`、`anthropic-version: 2023-06-01`、`x-compass-request-id`(UUID)。转发头用白名单（不透传客户端 Cookie/Authorization）。

**CQP key 的缓存与换新**（决策 79）：key 只存在于进程内存（不落盘；经 `provider.SecretReporter` 进 guard known-secret 扫描器，见 `docs/architecture/guard.md`「known-secret 凭据值只进内存」）。池账号各有一份（每个 virtual 自己的 `AqpKeyProvider`）。

- **手里有 key 就直接用，不论多旧**——请求路径从不换新，也从不等换新。
- **用满 `providers.<name>.aqp_key_ttl` 后由后台换新**（默认 6h；时长字符串，最短 1m——后台每分钟才看一次，更短的值不可能生效；`provider.json` 同名键一样生效）。循环 `Proxy.providerKeyRefreshLoop` 由 Proxy 生命周期接纳（`internal/app/provider_key_refresh.go`）：启动即跑一轮，之后每分钟一轮，每轮对当前一代里实现了 `provider.KeyRefresher` 的 provider 调 `RefreshKeyIfDue`，锁外逐个换新。换新成功才替换；失败则旧 key 继续服务，请求毫无感知。
- **只有手里完全没有 key 时请求才同步换一次**：进程启动后/reload 换代后还没人换过、或上游 401 判 key 失效后的 `Refresh`。同一账号并发的请求共用这一次换新（single flight），各最多等 5 秒；超时该跳失败并 failover。换新失败负缓存 15 秒（`refreshFailureTTL`），期间请求直接拿到同一个错误。
- **上游 401 → `Refresh` 丢弃 key → 换新 → 重试一次**，这条恢复路径不变：TTL 设长不会把一个已被上游作废的 key 用到底。

取舍：默认 6h 是试运行值（原先是写死的 50 分钟常量；上游没有文档化的有效期，响应也不带过期字段），`aqp_key_ttl` 就是留给你调的旋钮。曾否决：到期后仍由请求路径换新——换新端点卡住时（TLS 握手超时 10s、客户端超时 30s）同账号的请求都排在 provider 锁后面陪它等完再失败（2026-12-07 19:03、12-08 19:07、12-09 19:08 三个晚上：12-09 有 48 笔请求的 106 个 aqp 跳因换新失败而失败，其中 35 跳等了 5–10 秒；12-08 有 32 跳失败，其中 15 跳等了 15–30 秒）；同步换新不设上界——等的时间就没有尽头，进程关停也要陪等换新超时。

serve.log（`log_level: info`）：换新成功落 `[provider=<name>] key refreshed in <耗时> (TTL <生效的 ttl>)`；失败落 `[provider=<name>] key refresh failed: <错误>`，同一段连续失败只落第一行（错误文本变了才再落一行）；恢复时落 `key refreshed in`（本循环换的）或 `[provider=<name>] key refresh recovered`（请求路径先换好了）。

启动时的 wire 探测（`docs/architecture/routing-and-failure.md`）同样经 `AuthHeaders` 取 key，与本循环共用同一次换新、受同一个 5 秒上界约束。

锁定测试：`internal/provider/aqp_key_refresh_test.go`（请求不等换新、后台换新、失败保留旧 key、single flight 与上界、stop 取消）、`internal/app/provider_key_refresh_test.go`（启动即换新、按 TTL 再换、关停取消在途换新、跟随 reload、日志）、`internal/config/aqp_key_ttl_test.go`（默认值、校验）、`internal/providerbuild` 的 `TestBuildProvidersPassesTheAqpKeyTTLToTheProvider`（接线与两处默认值相等）。

**预算耗尽**（2026-12-01 00:03:05 线上实测一例）：`/compass-api/v1/chat/completions` 答 **402** `{"retcode":40200,"message":"Project: <project_id>, no available budget"}`（无 reset hint、无 Retry-After；同账号下一笔即 200——瞬时与持续耗尽同一形态）。`provider.AqpErrorTranslator`（错误翻译协议，见 `docs/architecture/routing-and-failure.md`）把这一形态翻成限频（quota），公共层据此按配额耗尽分类（默认 `quota_cooldown`）+ failover，腿带观测到的 402 与上游错误体；规则见 `docs/architecture/routing-and-failure.md` 的限频冷却清单，取舍见同文「基本路由语义」（决策 66）。

**转发面的其余两种方言**（`provider.AqpErrorTranslator`，语义见 `docs/architecture/routing-and-failure.md`「错误翻译协议」）：

- 端点不服务某模型时答 400 `{"retcode":40403,"message":"Model not supported by this endpoint"}` → 模型拒绝（215bc282，shopee 账号实测）；套餐层的 "not supported" 说的是套餐不是模型，不在此列。
- 模型要求 adaptive thinking 拼写时，对 budget-based thinking 答 400 `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive"` → 学习课程 `thinking_adaptive`（3588991b）。

三种形态都只按状态码 + 信封 message 判定，不读 `retcode`（同义的 message 换一个状态码到达，仍保持那个状态码自己的含义）。


**0.2.1 实测增补**（2026-07-28，对照 AIS Switch 0.2.1 二进制 + 线上探测；均为增量、向后兼容，model-proxy 无需改动）：

- `get_or_generate` 的 `data` 扩为 9 字段：`api_key`、`generated`、`quota_type`（如 `"CQP"`）、`employee_email`、`employee_user_id`、`employee_role`、`team_name`、`project_id`、`business_name`、`project_name`。代理只读 `api_key`/`project_id`/`employee_email`，不受影响。
- `client-version/check`：`client_version`/`platform` 均必填（缺→422），platform 大小写/别名归一（`darwin`/`mac`→`macos`）。无 cookie→401 `Session expired`。`data` = `{force_update, latest_version, force_below_version, download_url(S3 签名), team_id, reason, message, release_notes{zh,zh-TW,en,ja,...}, platform, updater_endpoint}`；`client_version < force_below_version` 时 `force_update=true`（reason 如 `cqp_ccswitch_global_whitelist`）。
- 客户端新增自标识头 `x-ccswitch-client`（模型拉取与转发都带），**值是 app 裸版本号**（如 `0.2.1`，无 `ais-switch/` 前缀——app 日志的 `client_version=0.2.1` 字段 + 二进制 rodata 共置 + 无任何前缀格式串三重佐证）。网关**不校验**：不带/任意值均 200，行为无差异。代理经通用 provider 级 `headers:` 发送（config.yaml aqp 节配 `x-ccswitch-client: "0.2.7"`，与 AIS Switch 版本对齐、随其升级同步改）——转发/探测/decisions 各路径在 `ExtraHeaders` 前统一应用 `prov.Headers`，无需 aqp 专属代码。
- `monthly_usage` 契约不变（7 个 snake_case 字段）；二进制里的 camelCase（`projectId` 等）是 app 内 serde 命名，不是 wire 格式。代理侧的抓取经共享 quota 管线（`provider.usageSend`：共享 client、per-provider 代理链）；codex/deepseek/aqp 配额与用量解析失败的错误串都带 120 字节单行 body 证据，口径见 `docs/architecture/runtime-state.md`「失败文本即证据」。
- `auth/info` 的 `data.user` 新增 `teams`/`hris_status`/`updated_time`/`usertype`，顶层新增 `roles`/`permissions` 数组；成功信封消息键是 `errmessage`（非 `message`）。代理只读 `user.{userid,email,is_active}`，不受影响。
- `/v1/messages` 响应 usage 扩展：`cost`、`price_cost_usd`、`cost_details{upstream_inference_cost,...}`、`is_byok`、`speed`、`inference_geo`、`output_tokens_details{thinking_tokens}`；顶层有 `container`/`stop_details`。字节透传与转换层均忽略未知字段。
- `/compass-api/v1/models`：**2026-07-31 实测契约已变**——对有效 CQP key 不再返回空，而是返回**全量通用 MaaS 目录**（232 个 id：Chirp/Qwen 全系列/DeepSeek-R1/fal 视频模型等 + 全套 coding 模型 kimi-k3/glm-5.2/gpt-5.4/deepseek-v4-*/claude-opus-4-8/claude-sonnet-5）。每条 `{id, object:"model", owned_by, created:0, all_providers:[{<后端>:[<子provider>...]}], context_window?}`：`owned_by` 是属主（anthropic/openai/openrouter/google/qwen/fal），`all_providers` 是可服务后端，`context_window` **可选**（部分模型有才返回，如 kimi-k3=1048576、gpt-5.4=1050000、claude-opus-4-8 无）。**不含** inputTypes/推理 variants/smartRanking/output 上限——那些是 AIS Switch 客户端内置 catalog 富化的，非网关下发。`?app_type=` 被忽略（返回同样通用列表）。⚠️ 对 `models refresh` 的影响：该端点从「返回空→走 config 兜底」变成「返回 232 个通用模型」，若直接消费会把大量非 coding 的通用 MaaS 模型灌进 models:，需按 curated coding 集合过滤或继续以 config models: 为准。（2026-07-28 时该端点对有效 CQP key 返回空 `data:[]`、cookie 鉴权→401 `API key not found`。）
- **gpt-5.x 系列（gpt-5.4/5.5/5.6-*）拒绝 `max_tokens`**：网关把 anthropic `/v1/messages` 的 `max_tokens` 透传给 OpenAI 后端，后端 400 返回 `Unsupported parameter: 'max_tokens' ... Use 'max_completion_tokens' instead.`（外层包一层 `{"message":"<内层 JSON 字符串>"}`）。这不是模型不可调用——`internal/probe.Callable` 识别该错误后把 probe body 的 `max_tokens` 改名为 `max_completion_tokens` 重试一次再判定（2026-09 实测：重试后这些模型 2xx 可保留）。
- **模型级拒绝与瞬态故障（2026-12-08 只读探测实测）**：403 `AccessDenied` + `model <id> does not have access to responses api`、403 `You are not allowed to sample from this model` 是模型/协议 entitlement 拒绝；502 `502003` + `no available service`（`message_zh: 没有找到匹配的后端服务`）是 compass 没有该模型后端的专属形态。三者只经 `provider.ModelProbeClassifier` 给模型探测判 `model-denied`，**不改通用 5xx 分类，也不改变转发失败策略**；static provider 仅当 `openai_base_url` 的 hostname 是 `compass.llm.shopee.io` 才启用这套方言。相反，503 `No available capacity was found for the model`、429 `RPM ... is exceeded. Please try again later`、普通 500/502 都是 transient unknown，进入有界重试，不判模型下架。

## codex 后端契约（实测）

| 端点 | 方法 | 鉴权 | 备注 |
|---|---|---|---|
| responses | POST | OAuth Bearer | `/backend-api/codex/responses`，需 `store:false` + `stream:true`，不接受 `max_tokens`；body 用 `input`（**必须是 list**，字符串→`Input must be a list`；不能用 `messages`→`Unsupported parameter: messages`） |
| usage | GET | OAuth Bearer | `/backend-api/wham/usage`（**不在 `/codex/` 子路径下**） |
| models | GET | OAuth Bearer | `/backend-api/codex/models?client_version=<ver>`，`{"models":[{slug,visibility,...}]}`，仅取 `visibility=="list"`；`client_version` 决定可见模型 |
| headers | — | — | `originator: codex_cli_rs` 必须（否则 403）；`ChatGPT-Account-Id` 从 id_token JWT 解析 |

**协议归属**：codex 是 `responses` 协议（`/v1/responses`，`input` list）。`ProtocolHint("codex") = "responses"`——转发路径经 `forward.PlanTarget` 自动回退到该 hint(forward/decisions 共用),所以 anthropic/chat 客户端打 codex 路由**自动转换**(无需显式 `protocol: responses`)。anthropic/chat 客户端经 `internal/protocol/convert_responses.go` 的 Responses 转换器可达 codex（请求 anthropic/chat→responses，响应/流式 responses→anthropic/chat），转换路径会预剥离 `max_output_tokens`/`temperature`/`top_p`；原生 responses 客户端（codex CLI / opencode Responses 模式）走字节级透传，不预剥离——codex 的 unsupported parameter 400 由 paramBlock 学习后预防性剥离自愈（`docs/architecture/routing-and-failure.md`）。codex 不再带 `WireProtocolNote`（已可转换）。

OAuth device flow（从 codex-rs 源码确认）：issuer `https://auth.openai.com`，client_id `app_EMoamEEZ73f0CkXaXp7hrann`。`POST /api/accounts/deviceauth/usercode` → `{device_auth_id, user_code, interval}` → 用户访问 `https://auth.openai.com/codex/device` → 轮询 `POST /api/accounts/deviceauth/token`（错误码 `deviceauth_authorization_pending`/`deviceauth_slow_down`）→ `{authorization_code,...}` → `POST /oauth/token` grant_type=authorization_code → tokens。刷新：`POST /oauth/token` grant_type=refresh_token。**代理用独立 OAuth**（不读 codex CLI `~/.codex/auth.json`），避免 refresh_token 轮换竞争。

## Zhipu BigModel 契约

- OpenAI base `https://open.bigmodel.cn/api/paas/v4`（`/chat/completions`、`/models`）；Anthropic base `https://open.bigmodel.cn/api/anthropic`（**不带 /v1**，代理保留客户端 `/v1/messages`；见 `internal/config` 校验），Bearer。代理按协议转发。
- 鉴权 `Authorization: Bearer <api_key>`（OpenAI 与 Anthropic 端点都用 Bearer，不像 DeepSeek 需 x-api-key）。
- `/models` 只列 8 个文本对话模型；多模态（glm-4v-plus/cogview-4-plus）需手动加 config。
- 配额 `GET .../api/monitor/usage/quota/limit`（Bearer）→ `{success, data:{limits:[{type,unit,number,percentage,nextResetTime,usage,currentValue,remaining,usageDetails}], level}}`；`type`=TOKENS_LIMIT|TIME_LIMIT，`unit` 3=5h/6=weekly/5=monthly。**`currentValue`=已用、`remaining`=剩余、`usage`=总额**（勿把 `usage` 当已用）。`/users/balance`、`/users/usage` 均 404。
- `usageDetails`：`TIME_LIMIT`（月度）按 **MCP 工具**拆（search-prime/web-reader/zread，工具调用消耗非模型 token），`TOKENS_LIMIT` 按**模型**拆。
- 转发面错误方言（`ZhipuErrorTranslator`）：429 `{"code":"1113","message":"余额不足或无可用资源包"}` → 配额耗尽（线录夹具 `testdata/wire/chat_zhipu.err`）；400 `{"code":"1214","message":"角色信息不正确"}` 是 chat 方言不认 OpenAI developer role → 学习课程 `developer_role`（3588991b）。

## DeepSeek 契约（双协议，一个 key）

- OpenAI base `https://api.deepseek.com`（`/chat/completions`、`/responses`、`/models`、`/user/balance`，Bearer）；Anthropic base `https://api.deepseek.com/anthropic`（**不带 /v1**，代理保留客户端 `/v1/messages`；`x-api-key`，`anthropic-version`/`anthropic-beta` 被忽略）。
- Anthropic SDK 打 `/anthropic/v1/messages`（base `/anthropic` + `/v1/messages`）。代理保留客户端的 `/v1/messages`（不剥），故 `anthropic_base_url` **不带 /v1**（`internal/config` 校验拒绝尾部 `/v1`）。`RewriteRequest` no-op，URL 选择在 `proxy.forward` 按 protocol 完成。
- 鉴权双写：每请求同时设 `Authorization: Bearer` + `x-api-key`，一个 config 服务两协议。
- 服务端模型自动映射（Anthropic）：`claude-opus*`→`deepseek-v4-pro`；`claude-sonnet*`/`claude-haiku*`→`deepseek-v4-flash`。
- 额度耗尽：402 `{"error":{"message":"Insufficient Balance","type":"insufficient_balance",…}}`（`internal/cli/mcpserver` 的 402 夹具）与决策 66 记的瞬时 402 `余额不足`——`DeepSeekErrorTranslator`（`deepseek_errors.go`）翻成限频（quota），公共层按配额耗尽冷却 + failover。
- `/user/balance` → `{is_available, balance_infos:[{currency, total_balance, granted_balance, topped_up_balance}]}`（注意 `balance_infos` 非 `wallets`）。`/models` → OpenAI 风格；当前 `deepseek-v4-pro`/`deepseek-v4-flash`，旧名 `deepseek-chat`/`reasoner` 2026-07-24 弃用。
- 转发面错误方言（`DeepSeekErrorTranslator`）：402 `Insufficient Balance` 与瞬时的 402 `余额不足` → 配额耗尽（后者只记了措辞和状态码，决策 66）；chat body 带 developer role 被 serde 拒绝 `messages[0].role: unknown variant `developer`, expected one of …`（400，部分面 422）→ 学习课程 `developer_role`（3588991b、d71830f3）。

## 千问 Token Plan 个人版契约（实测 + 探测）

- OpenAI base `https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1`（`/chat/completions`、`/responses`、`/models`，Bearer）；Anthropic base `https://token-plan.cn-beijing.maas.aliyuncs.com/apps/anthropic`（**不带 /v1**，代理保留客户端 `/v1/messages`，同 DeepSeek/zhipu）。代理按协议字节级透传，`RewriteRequest` no-op，URL 选择在 `proxy.forward` 按 protocol 完成。
- 鉴权双写：每请求同时设 `Authorization: Bearer <sk-sp-key>` + `x-api-key: <key>`（同 DeepSeek，覆盖 Anthropic 网关偏好；OpenAI 端忽略 x-api-key）。key 为 `sk-sp-` 前缀的**套餐专属 key**，与通用 `sk-` key / `dashscope.aliyuncs.com` 域名**不可混用**（混用报鉴权错误）。
- `/models` 为真实路由端点（无鉴权返回结构化 `{"code":"InvalidApiKey","message":"No API-key provided."}` 401，非 404）；但套餐可能不开放列表（Coding Plan FAQ 称「模型列表不支持通过接口查询」），故 `FetchModels` 失败时回退 config `models:`。个人版模型：`qwen3.8-max-preview`/`qwen3.7-max`/`qwen3.7-plus`/`qwen3.6-flash`/`glm-5.2`/`deepseek-v4-pro`（另有 `wan2.7-image`/`happyhorse-*` 走独立生成接口，不进 chat `models:`）。
- **无公开用量/Credits 接口**：个人版 5h/7d Credits 用量仅在控制台「用量分析」页（文档「以控制台订阅页用量明细为准」）。`Quota()` 返回 `BillingUnknown` + `Notes`（含控制台 URL `https://platform.qianwenai.com/home/billing/subscription/token-plan-individual`），CLI `usage` 与 Web UI（`/api/status.quota` → app.js 渲染 `snap.Notes`）均展示该 URL。**有意不轮询/不抓控制台**：平台条款「严禁 API 调用」明确禁止自动化/批量调用（仅允许 Claude Code/Cursor 等交互式工具）——model-proxy 作为交互式开发工具的转发代理，转发本身合规，但不实现控制台 cookie 抓取或后台配额轮询；窗口耗尽由 429 反应式触发冷却与 failover，无需新增轮询。
- 配额窗口：5h = 700/3000/12000 Credits，7d = 2500/10000/40000 Credits（Lite/Standard/Pro）；每次消耗同时计入两层，任一层触顶暂停。429 `Allocated quota exceeded`（窗口耗尽）→ `QwenPlanErrorTranslator`（`qwen_plan_errors.go`）翻成限频（quota），公共层经 `targetexec.ClassifyFailure` / `DecideRateLimit` 按 `quota` 分类（默认 1h 冷却或 body reset hint，上限 7d）→ 调度跳过并 failover；429 `Requests rate limit exceeded`（并发限频）→ `transient`（60s）；2026-11-26 起，这条 429 若在派发时账号上另有在途请求、且 body 无重置提示、响应无 `Retry-After`，则归 `concurrency` 类——不冷却，按在途数推断上限（规则见 `docs/architecture/routing-and-failure.md`「并发上限（在途门禁）」）。
- `login qwen-plan` 无 `usage_url`，走 `apiKeyValidationURL` 兜底：用 `openai_base_url/models`（Bearer GET，401/403 拒）验 key。`Logout` = `DeleteKey`。`ProbeRequest` 覆盖为 anthropic `/v1/messages` + `anthropicProbeBody`、`ExtraHeaders` 注入 `anthropic-version: 2023-06-01`（`probe.Callable` 在 `anthropic_base_url` 存在时走 anthropic base，故 probe 路径必须 anthropic；OpenAI 的 `/chat/completions` 套在 anthropic base 上会 404）；`FilterModelIDs` 用 baseProbe 默认透传。无 `ProtocolHint`/`WireProtocolNote`（双协议直通）。

## StepFun Step Plan 契约（官方文档，2026-09；用量端点 2026-12）

- 订阅制 Coding Plan（Credit 月池：1M Credit = ¥1，月内灵活消耗、月末清零，可加购 30 天加油包），与 pay-as-you-go 开放平台通道（`api.stepfun.com/v1`、`/v1/accounts` 余额）**相互独立**——普通通道调用不消耗 Step Plan Credit。
- OpenAI base `https://api.stepfun.com/step_plan/v1`（`/chat/completions`、`/models`，Bearer）；Anthropic base `https://api.stepfun.com/step_plan`（**不带 /v1**，代理保留客户端 `/v1/messages`，同 DeepSeek/qwen-plan；Claude Code 官方接入即此路径，`ANTHROPIC_AUTH_TOKEN`→Bearer）。双协议字节级透传，`RewriteRequest` no-op。
- 鉴权双写：`Authorization: Bearer <key>` + `x-api-key: <key>`（同 DeepSeek/qwen-plan，覆盖 Anthropic 网关的两种凭据偏好；OpenAI 端忽略 x-api-key）。
- 模型：`step-5-preview`（1M ctx）、`step-3.7-flash`、`step-3.5-flash`、`step-3.5-flash-2603`、`step-router-v1`（自动路由 deepseek-v4-pro/step-3.7-flash）；`stepaudio-2.5-*` 语音模型走独立音频端点，不进 chat `models:`。`/models` 不可用时回退 config `models:`。
- 推理强度：chat 协议 `reasoning_effort`、Messages 协议 `output_config.effort`，枚举均 `low|medium|high`（Messages 侧 xhigh/max 服务端映射 high，官方确认；**chat 侧服务端不做映射**——枚举外的值被静默忽略，2026-11-29 受控探测：`none`/`minimal`/`xhigh` 的 prompt_tokens 与不带字段完全相同，只有 `low`/`medium` 多 10 个 token 的模式指令）。因此 chat 方向的映射全在代理：`ChatEffortProfile("step-plan")` 枚举层把 minimal/none→low、xhigh/max→high，r→chat 转换与 **chat→chat 同协议透传**（`EffortProfile.Passthrough` → `protocol.MapChatReasoningEffort`，只改顶层成员的值字节）两条路径用同一张表（透传半边的规则与取舍见 `docs/architecture/protocol-conversion.md`「请求映射（Responses 方向）」，决策 62）。
- **用量与调用资格**（官方文档《查询套餐用量》，2026-12-09 接入）：`GET https://api.stepfun.com/step_plan/v1/usage`，`Authorization: Bearer <Step Plan API Key>`（与推理同一把 key；池化虚拟账号各用自己的绑定 key，出站走该 provider 的 `proxy_url` 链与共享 quota client）。响应是 schema 1 的一次测量：`schema_version`、`observed_at_ms`（epoch 毫秒）、`account.id`、`plan.{state,name,subscription.expires_at_ms}`、`quota.{state,allowed,reason,windows,credit_buckets[]}`。`ParseStepPlanQuota`（`step_plan_quota.go`，纯函数、注入本地时钟）的契约：
  - **只有 `quota.state == "known"` 才是测量**：其他值是没有可用读数，返回同步错误——绝不把 Go 零值/缺省的 `allowed=false` 读成明确拒绝；`allowed` 必须存在（缺失或 `null` 同为格式错误）。映射：上游 `true`/`false` → `QuotaSnapshot.Allowed` 指向 `true`/`false` 的 `BillingPlan` 快照（真实 Credit 数字原样保留）；`Allowed=nil`（未报告）只属于其它 provider 与该字段出现前写入的旧持久化状态。`allowed=false` 是**成功的业务测量**：不带 `Err`、不是同步错误、不把余量伪写成 0。
  - **Credit 是字符串整数**：`credit_buckets[].{type,total,remaining,used_percent,resets_at_ms,expires_at_ms}`；`total`/`remaining` 按十进制整数任意精度解析（`total>0`、`0≤remaining≤total`），非整数、越界、聚合比率无法有限表示为 float64（含正余量下溢为 0）一律判格式错误。**全部桶聚合为一个 ultimate "money" 窗口**（`total=Σtotal`、`used=Σtotal−Σremaining`，比率取自这两个和）：订阅桶见底而加油包仍有 Credit 不算耗尽，只有聚合余量=0 才是。`used_percent` 文档未给计算公式，不读。空桶数组合法：`allowed=false` 仍明确排除，`allowed=true` 得 `RemainingPct=-1`、无 ultimate 窗口（可调用但总预算未测量）。
  - **reset 与 expiry 分义**：只有 `resets_at_ms` 能成为窗口 `ResetsAt`（多桶须全部相同且非空，否则保持零值，恢复只受快照失鲜边界约束）；`expires_at_ms` 只进 Notes 展示到期，绝不伪造重置。仅「单个 `type=subscription` 桶且带可靠 reset」按月池契约给 30 天 nominal `Duration` 参与 Surplus pace，其余 `Duration=0`；不按套餐名或订阅到期日猜周期。
  - **未公开形状不猜**：`quota.windows` 没有文档化的元素结构，不解析成 `QuotaWindow`——当前能否调用由全局 `quota.allowed` 表达，Credit 预算只来自 `credit_buckets`。
  - **Notes**（单行有界，CLI 与 `/api/status` 共用）：`Call eligibility: <quota.reason>`（被拒且无 reason 时写 `upstream reports calls are not allowed`）、`Credit bucket <type>: <remaining> / <total> remaining[; expires at …]`（至多 8 条，其余合并为 `N additional Credit buckets omitted`）、`Subscription expires at …`、`Plan state: …`（非 known 时）、`Usage & subscription: <控制台 URL>`——控制台 `platform.stepfun.com/account-overview` 保留为补充入口，不再是唯一的数字来源。
  - **失败即同步错误**（`BillingUnknown + Err`，永不返回非 nil error；存量快照由 Manager 的 last-known-good 保留）：非 200 → `HTTP <N>`（401/403 → `HTTP <N> — check API key`；无效 key 的官方 401 信封是错误码 `invalid_api_key`，同 `/models`——代理只按状态码判定，不解析该信封）；解码失败/未知 schema/非 known state/缺 `allowed`/非法时间/非法 Credit → `not step-plan usage format: <原因>` 并带 120 字节单行 body 证据（口径见 `docs/architecture/runtime-state.md`「失败文本即证据」）；`openai_base_url` 与 `usage_url` 都为空 → `openai_base_url not set`，不发请求。
- **端点派生与 login 校验是两件事**：`Quota()` 的 URL = 非空 `usage_url`（显式的测试/镜像覆盖）否则 `<openai_base_url>/usage`，默认配置即上面的官方地址，**无需配 `usage_url`**；`login step-plan` 有意保持默认的 `/models` key 校验（见下文 login 条）。CLI `usage step-plan` 是一次 live `Quota()`（输出契约见 `CLI.md` §6）。
- **时间戳与新鲜度**：解析器把 `observed_at_ms` 写进 `QuotaSnapshot.AsOf`；但 runtime 的新鲜度是**距上次成功同步的时间**，不是上游观测的年龄——quota tracker 的 `FetchQuota` 把每个快照的 `AsOf` 规范化为该次本地 poll 时刻，可用性/档位的 aging 都读这个本地时间（较旧但刚成功取得的观测不会仅因 `observed_at_ms` 陈旧而 fail-open）。CLI `usage` 在计算耗尽 ETA 前同样把 `AsOf` 换成本地查询时间，与 daemon 落盘的基线（本地 poll 时间戳）同一时钟。
- **官方 Credit/allowed 快照参与统一可用性**（决策 77）。调度契约：

  ```text
  2026-12-09 起，Quota() 查询官方 GET /step_plan/v1/usage；新鲜 quota.state=known 快照的 allowed=false 与聚合 Credit 余量=0 都经统一 quota availability 规则排除普通调度/failover，allowed=false 不篡改真实余量、不记同步错误；stale/error 快照继续 fail-open 到反应式 402/429 冷却。
  ```

  解析器侧的取舍：否决「把 `allowed=false` 伪写成 ultimate 余量 0」——改动虽小，却破坏真实展示，并把「没有余额」和「上游不允许调用」混为一谈；也否决「`quota.state` 非 known 时按缺省 `false` 排除」——没有测量就不是拒绝，只能 fail-open。调度侧的规则与取舍（不设 Step Plan 专用门禁）归 `docs/architecture/runtime-state.md`「Sticky」。锁定测试 `internal/provider` 的 `TestParseStepPlanQuota*`、`TestStepPlan_Quota_*`、`TestStepPlanUsage_*`。
- **额度耗尽有两种形态**：**402 `quota_exceeded`**（message "Step Plan credit exhausted…"），以及 2026-12-07 起实测的 **402 `type: insufficient_credit`**（message `you have no left credit for step plan`）。配额轮询现在能提前测到聚合 Credit 余量=0 并把账号移出调度，这两种 402 是「消耗跑在轮询之前」的反应式兜底，分类不变。两者都由 `provider.StepPlanErrorTranslator`（错误翻译协议，见 `docs/architecture/routing-and-failure.md`）翻成限频（quota）→ 公共层 quota 冷却（默认 1h，无 reset hint）+ failover，末候选回代理自己的 429；无 quota 佐证的 402 仍按普通 4xx 提交，不臆断为额度耗尽。`insufficient_credit` 形态此前不在任何词表里：04:12:38–07:38:40 被原样提交 1,487 笔（决策 74）。**订阅失效**（账号当前没有有效的 Step Plan 订阅）报 **400 `request_params_invalid`**，body `{"error":{"message":"you have no active step plan subscription","type":"request_params_invalid"}}`（`content-type: text/plain; charset=utf-8`，97 字节；鉴权未拒——无效 key 是 401 `invalid_api_key`；2026-11-25 实测，与请求形态无关、同池其它账号不受影响）→ 账号归因：认证失败记账 + failover、末候选 502（规则权威在 `docs/architecture/routing-and-failure.md` 的「订阅失效归因」）。
- **并发上限**：账号同时 in-flight 的请求数超限时报 **429**，body 明说上限——`concurrency reached, current: 11, limit: 10`（2026-11-22 起的请求日志实测）→ `StepPlanErrorTranslator` 读出 `ConcurrencyLimit`，targetexec 归 `concurrency` 类：上限取文案里的数字（权威），不记时间冷却，账号在途占满后不再被派发（规则见 `docs/architecture/routing-and-failure.md`「并发上限（在途门禁）」）。
- **历史探测（2026-10 实测，已被上文 2026-12 的官方 Bearer `/usage` 端点取代——仅作时间背景保留，不是现状）**：当时寻找 API-key 可用的用量端点，均无果：`step_plan/v1/{usage,quota,credits,account,subscription,balance}` 全 404；`api.stepfun.com/v1/accounts`（Bearer，200）返回的是 **pay-as-you-go 余额**（`balance`/`total_voucher_balance`），与计划月池无关——这一点至今不变，`/v1/accounts` 仍是独立的按量余额接口，不是 Step Plan 用量。控制台（Next.js）走 connect-RPC：`POST https://platform.stepfun.com/api/step.openapi.devcenter.Dashboard/<Method>`（JSON），计划用量方法是 **`QueryStepPlanRateLimit`**（响应含 `five_hour_usage_left_rate`/`five_hour_usage_reset_time`、`weekly_usage_left_rate`/`weekly_usage_reset_time`、`subscription_credit_left_rate`/`subscription_credit_reset_time`、`topup_credit_left_rate`、`credit_buckets`、`plan_family`）与 `QueryStepPlanUsages`（按模型/时间的历史消耗：`credit_consumed`、`in/out/cache_amount`）；服务端按方法做 ACL，API key 调这些一律 **403 `permission_denied: api key not permitted for this method`**（仅 `ListStepPlans` 等产品目录方法放行 API key）——当时的结论「用量数据仅 cookie（passport 会话）可达、不存在 OpenCode Go 那样的 Bearer JSON 用量接口」自 2026-12-09 起不再成立；代理仍不抓控制台 cookie/connect-RPC，Step Plan 用量只走官方 Bearer 端点。
- `login step-plan` 无 `usage_url`，走 `apiKeyValidationURL` 兜底：`openai_base_url/models`（Bearer GET，401/403 拒——官方 401 错误码 `invalid_api_key`）。默认 login 有意保持这条 `/models` 校验，而 `Quota()` 从 `openai_base_url` 派生 `/usage`，两者互不依赖、无需为此配 `usage_url`（配了 `usage_url` 则同时成为 login 的校验端点与 `Quota()` 的显式覆盖）。`Logout` = `DeleteKey`。`ProbeRequest` 覆盖为 anthropic `/v1/messages` + `anthropicProbeBody`、`ExtraHeaders` 注入 `anthropic-version: 2023-06-01`（同 qwen-plan/volcengine）。无 `ProtocolHint`/`WireProtocolNote`（双协议直通）。
- **StepSearch MCP**（config `mcp.stepfun-search`，provider 型）：`https://api.stepfun.com/step_plan/v1/mcp/web_search/mcp`，默认 Authorization Bearer（凭据从 step-plan 池注入），streamable HTTP，stateless（上游不回 `Mcp-Session-Id`，不铸造本地会话）。工具 `web_search`（¥0.04/次，计 Step Plan Credit；参数含 `category` programming|research|gov|business、`n` 1-20）与 `web_fetch`（不计费）。实测 2026-09（tools/list 268ms）。

## Xiaomi MiMo 契约（官方文档 + 社区实测；按量计费）

- OpenAI base `https://api.xiaomimimo.com/v1`（`/chat/completions`、`/responses`、`/models`）；Anthropic base `https://api.xiaomimimo.com/anthropic`（**不带 /v1**，代理保留客户端 `/v1/messages`，同 DeepSeek/qwen-plan）。双协议字节级透传，`RewriteRequest` no-op，URL 选择在 `proxy.forward` 按 protocol 完成。
- 鉴权**三写**：每请求同时设 `Authorization: Bearer <key>` + `x-api-key: <key>` + `api-key: <key>`。官方文档两种认证方式（`api-key: $MIMO_API_KEY` 与 Bearer）在 OpenAI 与 Anthropic 两个兼容页都成立；`api-key` 是厂商自有拼写（Anthropic SDK 惯例是 `x-api-key`），三写覆盖全部形状，未被读取的被忽略（DeepSeek 双写模式 + 厂商 api-key 拼写）。
- **计费：仅按量付费，且无 API key 可用的余额接口**（2026-09-24 实测）：社区流传的 `GET /api/v1/balance` + `Authorization: Bearer <key>` **不成立**——`platform.xiaomimimo.com/api/v1/balance`（正确 host）对每种鉴权头拼写（Bearer/api-key/X-API-Key/token）都回 `{"code":401,"loginUrl":"https://account.xiaomi.com/pass/serviceLogin…"}`，即该端点挂浏览器 SSO cookie（`serviceToken`）；同路径在推理 host `api.xiaomimimo.com` 上则 404（openresty）。cc-switch issue #2488 同结论（“小米没给用 token 查余额的 api”），其可用方案是从控制台页面复制 cookie。**因此不配 `usage_url`**：`login mimo` 回退 `openai_base_url/models`（Bearer GET，401/403 拒——实测该端点认 key）验 key；`Quota()` 返回 `BillingUnknown` + `RemainingPct=-1` + 控制台 URL Notes（qwen-plan 模式，surplus 调度按 priority 中性排序）。`billing: pay-as-you-go` 照常设置——它是**付费方式元数据，不门禁任何东西**：配额轮询看 provider 实现（配了 `usage_url` 就查，否则用实现自己的 console-only snapshot），展示看 snapshot 的 Notes，调度只看实测 snapshot 的 BillingClass。三者都不读 config 的 `billing:` 标签（曾错误地门禁轮询/覆盖实测 tier，2026-09-24 修正，历史与现行规则见 `docs/architecture/runtime-state.md`「调度分」的 tier 档位段）。
- **有意不抓控制台 cookie**：与 qwen-plan 同决定（见上文千问节）——尊重平台条款，也不把浏览器会话搬进代理。余额请到控制台 `https://platform.xiaomimimo.com/#/console/balance` 看（CLI `usage mimo` 与 Web UI Notes 均给该链接）。
- **Token Plan 有意不支持**：套餐用量端点（`platform.xiaomimimo.com/api/v1/tokenPlan/usage`，响应形状据 cc-switch 自定义数据源为 `{data:{usage:{items:[{name:"plan_total_token",used,limit}],percent}}}`）同样 cookie 鉴权；订阅账号在本代理下按按量呈现，耗尽 reactive failover（见下）。
- 模型：`mimo-v2.6-flash`、`mimo-v2.6-pro`、`mimo-v2.6-pro-ultraspeed`、`mimo-v2.5-pro`、`mimo-v2.5`（官方 chat/completions 文档的 model 枚举）；`mimo-v2.5*` max_completion_tokens 默认 32768、v2.6 系 131072。`/models` 不可用时回退 config `models:`。
- 推理强度：chat 协议 `thinking:{type:"enabled"|"disabled"}` 开关，**无 effort 档**（`ChatReasoningMode("mimo")="thinking"`，不注册 `ChatEffortProfile`）；多轮工具调用需回传 `reasoning_content`（thinking 方言的占位回传规则见 `docs/architecture/protocol-conversion.md`）。
- `login mimo` 无 `usage_url`，走 `apiKeyValidationURL` 兜底 `openai_base_url/models`；`Logout` = `DeleteKey`。`ProbeRequest`/`FilterModelIDs` 用 baseProbe 默认（探测框架在配了 `anthropic_base_url` 时强制 anthropic 路径）；`ExtraHeaders` 注入 `anthropic-version: 2023-06-01`——转发路径的客户端→上游头白名单**不含** anthropic-version（客户端自带的会被剥），strict Anthropic 兼容网关会因此 400（kimi-code/step-plan 同款；DeepSeek 是例外，其端点忽略该头）。无 `ProtocolHint`/`WireProtocolNote`（双协议直通）。
- **额度耗尽**：官方 Error Codes 为 **402 Insufficient Balance**（`Insufficient account balance`）；`MiMoErrorTranslator`（`mimo_errors.go`）认错误信封 message 里的 `insufficient balance`/`account balance`，翻成限频（quota）后按配额耗尽分类（默认 1h 冷却，无 reset hint）+ failover——这也是无余额接口下的主要耗尽信号。

## OpenRouter 契约（官方文档 + 2026-09 线上探测）

- 聚合网关（数百个厂商模型，预充值 Credit 按量计费）。OpenAI base `https://openrouter.ai/api/v1`（`/chat/completions`、`/responses`、`/models`）；Anthropic base `https://openrouter.ai/api`（**不带 /v1**，代理保留客户端 `/v1/messages`——OpenRouter 的 Anthropic Messages 端点是 `/api/v1/messages`，即 "Anthropic Skin"，支持 text/image/PDF/tools/extended thinking）。双协议字节级透传，`RewriteRequest` no-op。
- 鉴权仪 `Authorization: Bearer`（api reference "Authentication"；Claude Code 接入即 `ANTHROPIC_AUTH_TOKEN`→Bearer 路径）。实测 `/v1/messages` 也读 `x-api-key`，但 Bearer 是文档形态——保持 ApiKeyBase 默认（Bearer，剥 x-api-key）。可选归因头 `HTTP-Referer`/`X-OpenRouter-Title`（排行榜用，未配）。
- **模型 id 带厂商前缀**（`anthropic/claude-opus-5.5`、`openai/gpt-6-luna`、`z-ai/glm-5.3`、`moonshotai/kimi-k3`…，共 ~460 个；另有 `:free`/`:batch` 变体与 `~openai/gpt-latest` 滚动别名、`openrouter/auto` 路由器）。request-routing 的 `provider/model` 前缀收窄只在前缀是已配置 provider 名时生效，否则整串按模型名处理—— slashed id 原样透传。**models.dev 元数据按裸名索引，slashed id 不命中**（metadata 回落 default；需要请求感知路由时用 provider config `capabilities:` 声明）。价格目录恰好就是本仓 pricing 的默认源（`openrouter.ai/api/v1/models`），slashed id 天然命中定价。
- 配额 `GET /api/v1/key`（Bearer，401 `User not found.`）→ `{data:{label, limit, limit_reset, limit_remaining, usage, usage_daily, usage_weekly, usage_monthly, is_free_tier, free_model_daily_requests:{used,limit,remaining}}}`（api reference "Limits"）。`ParseOpenRouterKeyQuota` 投影：BillingPayG、RemainingPct=-1（无窗口化总预算）；可选 per-key credit cap 窗口（limit/limit_remaining，真剩余百分比）；三个 spend 计数器（今日/本周/本月，重置点 = UTC 边界：午夜/周一午夜/月初，由 `nextUTCPeriodBoundaries` 确定）；free-model 每日请求数窗口（Kind="requests"）。`limit_reset` 是重置**类型**字符串（如 "daily"）非时间戳。Account = key label。
- 耗尽：402 + `error.metadata.limit_source`（`openrouter_credits`/`openrouter_key_limit`/`openrouter_in_flight_budget`）或 "Not enough credits" 文案 → `provider.OpenRouterErrorTranslator`（错误翻译协议，见 `docs/architecture/routing-and-failure.md`）翻成限频（quota）→ 公共层 quota 冷却 + failover。`/models` 公开且忽略鉴权（invalid Bearer 也 200），login 校验走 usage_url `/key`（真 401），且无鉴权的 `/models` **不作为** login 的 usage-拒绝回退（`provider.ModelsAuthless`，opencode-go 同列）——否则任意坏 key 都会被回退放行进池。
- 推理强度：chat 原生 `reasoning:{effort}` 对象（`ChatReasoningMode("openrouter")="openrouter"`，即本仓以此命名的方言；不注册 ChatEffortProfile——原生透传，同 aqp）。`ExtraHeaders` 注入 `anthropic-version: 2023-06-01`（anthropic 腿需要；openai 腿忽略）；`ProbeRequest`/`FilterModelIDs` baseProbe 默认。无 `ProtocolHint`/`WireProtocolNote`（双协议直通）。

## OpenCode Go 套餐契约（官方文档 + 2026-09/10 线上实测）

- **Go ≠ Zen**：Go 是 OpenCode 团队的 **$10/月订阅**（精选开源 coding 模型，专为国际用户稳定接入；与 /zen 按量付费网关是两个产品——独立 base、独立目录、订阅限额而非预充值 Credit）。API key 从控制台（opencode.ai/auth → 订阅 Go → 复制 key）。
- OpenAI base `https://opencode.ai/zen/go/v1`（`/chat/completions`、`/responses`、`/models`）；Anthropic base `https://opencode.ai/zen/go`（**不带 /v1**，代理保留客户端 `/v1/messages`；官方端点表按模型分腿：Grok/GPT/Muse 走 responses，GLM/Kimi/DeepSeek/MiMo/LongCat 走 chat/completions，MiniMax/Qwen 走 messages）。双协议字节级透传，`RewriteRequest` no-op。
- **按模型分腿硬性强制**（2026-09 实测，晚于官方端点表）：打错腿返回 400 `{type:"error",error:{type:"ModelProtocolUnsupported"}}`。实测矩阵：glm/hy/mimo/longcat/kimi/deepseek 只收 chat；grok/gpt-luna/muse 只收 responses；minimax/qwen/space-bunny 同时收 chat+messages（比官方表宽）。`/models` 无协议元数据（只有 id/owned_by），分腿关系只能探测或实测。`probe.Callable`（`test`/TestRoute 单腿探测）对此做跨腿回退：主腿（anthropic 优先，镜像 forward 选库）命中 400+ModelProtocolUnsupported 时依次试其余腿，任一 2xx 即 callable；其他错误（401/429/其他 400）保持单腿语义不回退。`models refresh` 的三协议矩阵本就任一腿 yes 即保留；`wirecap.ClassifyModelStatus/ClassifyProviderStatus` 已把该 400 归类为 No（`modelRejectionPhrases` 含 `modelprotocolunsupported`/`does not support this protocol`），矩阵与 ResolveModel 由此拿到分腿真值：anthropic 客户端打 chat-only 模型（glm）自动转 chat，chat 客户端打 responses-only 模型（grok）自动转 responses，无需手动 routes `protocol:` 钉腿。
- 鉴权**双写**（deepseek 模式，两腿头不同——实测）：chat/responses/models 腿只读 `Authorization: Bearer`（Bearer-only 401 "Invalid API key."）；`/v1/messages` 腿**只读 `x-api-key`**（Bearer-only 401 "Missing API key."）。错误信封 anthropic 形状 `{type:"error",error:{type:"AuthError",…}}`。
- **用量限额（订阅制）**：按模型月度美元限额（$15/$30/$60 档），每档拆三层窗口：5h = 20%、周 = 50%、月 = 100%（如 $60 模型 = 5h $12 / 周 $30 / 月 $60）。**用量经 `GET <openai_base_url>/usage` 轮询**（`Authorization: Bearer` 同一 chat key，无 cookie/workspace；2026-10 实测 200；官方文档未收录——端点发现自 farion1231/cc-switch#6433）：`{"usage":{"rolling":{"status":"ok","percent":1,"resetsAt":"…"},"weekly":{…},"monthly":{…}}}`。**`percent` 是已用百分比**（实测请求后 0→1），`ParseOpenCodeGoUsage` 投影为抽象 0-100 标度窗口（Total=100、Used=percent、RemainingPct=(100−percent)/100，`EstimateExhaustionEta` 可直接用；**percent>100（超额）→ RemainingPct 钳制为 0**——耗尽，不得为负（负值会被读作"未测量"哨兵），同 volcengine parser）：rolling=5h rate-cap（Short）、weekly=周（UTC 周一 00:00 重置，Short）、monthly=订阅周期（Duration = resetsAt − 1 个月，Ultimate 调度基准）；窗口 `status != "ok"` 记 Note；**`percent` 缺失或非数值（引号非数字串、null、对象、超浮点范围）→ 整个窗口跳过**（不可解析数值字段按缺失处理，绝不读成"0% 已用"，同 kimi-code parser 约定）；monthly 缺失或不可解析（无 Ultimate）降级 `BillingUnknown`。`usage_url` **故意不配**（保持 login 的三态真探 key 校验，见下条）。窗口耗尽仍反应式暴露（402/429 → targetexec 既有分类 → 冷却 + failover）；控制台可选 "Use balance"（超额回落到独立的 Zen 预充值余额而非阻断）。
- **会话亲和**：官方要求客户端每会话发稳定 `x-opencode-session`（优化路由与 prompt cache；官方认可 Claude Code/Codex/ZCode/Pi 的原生会话头）。`ExtraHeaders` 把白名单已转发的客户端原生会话头（`x-claude-code-session-id`/`x-session-id`/`user_id`）镜像到 `x-opencode-session`——不发明值，客户端自己的 opaque 会话 id 原样传递；无头时从请求体 spec 字段取稳定 id 镜像（`protocol.SessionIDFromBody`：`client_metadata.session_id`（Codex Responses）、`prompt_cache_key`（OpenAI Chat/Responses——Kimi Code 的会话 id；MoonshotAI/kimi-code#3506 开发者确认 OpenCode Go 侧应从这些 body 字段读稳定 id）、`metadata.user_id`（Anthropic Messages）），同一会话保持同一路由/prompt-cache 泳道，而不是每请求新 id 打碎上游缓存。**缺失兑底**：上游已对无会话头的请求硬拒 400 `MissingSessionID`（2026-09 实测 space-bunny-free，见官方 "Where can I use it"），头与 body 都无会话身份时（代理自身的 probe/test 流量等）兑底合成每请求随机 `mp-<uuid>`（crypto/rand）——只满足路由硬要求，不伪造会话语义。优先级：显式 `x-opencode-session` > 原生会话头 > forward 从**原始请求**解析的会话 id（经 `ExtraHeaders` 的 `sessionID` 缝透传：跨协议腿转换后的 body 可能已丢掉原字段、或被注入派生身份——a→r 会注入哈希 `prompt_cache_key`，重读最终 body 会把同一对话打进另一泳道，故它优先于对最终 body 的重读）> 最终 body 的 spec 字段 > 合成值。
- `/models` **公开且忽略鉴权**（invalid Bearer 也 200，42 个裸 id、`owned_by:"opencode"`）；无 usage_url ⇒ `login opencode-go` 的 key 校验**不走** `/models`（打了也拒不掉坏 key），改为用候选 key 发一次最小真实请求（provider 的 `ProbeRequest`：POST `openai_base_url/chat/completions`、第一个 config 模型）：401/403（或信封鉴权失败、网络错误）= 拒；**429/5xx = 无法判定**（`ErrKeyUnverifiable`：同样不写池、登录中止，但操作员口径是「稍后重试」而非「坏 key」）；其余状态（200/400/402 等）= 放行（`internal/login` `validateKeyByRealProbe` 三态判定，驱动条件是 `ModelsAuthless && 无 usage_url`，非 opencode-go 特判）。**取舍**（决策 44）：真实探测已经消耗了一次真实计费请求；429/5xx 既不能证明 key 无效、也绝不放行入池（`ErrKeyUnverifiable`，登录中止，与「key 无效」文案可区分）；其余状态是「未拒绝即接受」——登录校验只能声称「key 未被拒绝」，402（额度耗尽）恰恰证明 key 本身可用。锁定测试 `internal/login/accounts_apikey_probe_test.go`（`TestValidateKeyByRealProbe_VerdictMatrix`）。
- 推理强度：无已验证的厂商专属形状 ⇒ 默认 `reasoning_effort` 方言、不注册 ChatEffortProfile。`ExtraHeaders` 另注入 `anthropic-version: 2023-06-01`；`ProbeRequest`/`FilterModelIDs` baseProbe 默认；无 `ProtocolHint`/`WireProtocolNote`（双协议直通）。

## Volcengine Ark 契约（双协议，含 Agent Plan，一个 key）

- OpenAI base `https://ark.cn-beijing.volces.com/api/plan/v3`（Agent Plan；标准 Ark 是 `/api/v3`）；Anthropic base `.../api/plan`（标准 Ark 是 `/api/compatible`）。代理保留客户端的 `/v1/messages` 路径（base + `/v1/messages`），故 `anthropic_base_url` **不带** `/v1`（同 DeepSeek/qwen-plan）。鉴权双写（同 DeepSeek，`internal/provider/volcengine.go`）。`ProbeRequest` 覆盖为 anthropic `/v1/messages` + `anthropicProbeBody`、`ExtraHeaders` 注入 `anthropic-version: 2023-06-01`——`probe.Callable` 在 `anthropic_base_url` 存在时走 anthropic base，probe 路径必须 anthropic；OpenAI 的 `/chat/completions` 套在 anthropic base 上（`.../api/plan/chat/completions`）会 404（曾导致 `models refresh volcengine` 全模型探测失败）。
- Agent Plan 的 5h/每日/周/月额度在 **GetAFPUsage**（火山引擎签名 OpenAPI：`Action=GetAFPUsage&Version=2024-01-01&serviceCode=ark`，管控面，HMAC-SHA256/V4，需 AccessKey/SecretKey）—— Ark API Key（Bearer）调不了 GetAFPUsage，但能调 `/models`（`login` 用作 key 校验）。`internal/provider/volcengine_sign.go` 做 V4 签名（CredentialScope `{date}/cn-beijing/ark/request`，signing key 链 SK→kDate→kRegion→kService→kSigning，**末项 `"request"` 非 `"volcengine_request"`**；签名头仅 `host;x-date`，**不含 `x-content-sha256`**）。`login volcengine` 收 Ark API Key（必填）+ AK/SK（可选，仅 chat 可缺省）；`login` 用 `usage_url`（Bearer GET `/api/plan/v3/models`）验 Ark Key，可选 AK/SK 经 GetAFPUsage 验证（401/403 拒，其余放行）。`usage volcengine` 解析 `Result.{AFPFiveHour,AFPDaily,AFPWeekly,AFPMonthly}`（各 `Quota/Used/ResetTime`）。`models refresh` 调 **ListArkAgentPlanModel**（同理 V4 签名）解析 `Result.Datas[].ModelID`，经正则过滤 + endpoint 探测后写。未配 AK/SK 退化列 config 模型。
- 模型 ID 是模型名（如 `doubao-seed-1-8-251228`），非推理接入点 endpoint id。
- 转发面错误方言（`VolcengineErrorTranslator`）：chat body 带 OpenAI developer role 答 400 ``The parameter `messages.role` specified in the request are not valid: invalid value: `developer`, supported values are [...]`` → 学习课程 `developer_role`（3588991b）。

## TypeSafe System One 契约（官方文档）

- decisions base `https://api.typesafe.ai/v1`（`decisions_base_url` 配置；OpenRouter 兼容同一 shape，用 `openai_base_url: https://openrouter.ai/api/v1` 走回落即可）。端点 `POST /systemone`，`Authorization: Bearer <key>`；请求 `{model, state, questions}`（questions 三种题型：`choice` criteria 为 map[string]string ≤255 项、`score` criteria 为 []string 2–10 级、`noul` 无 criteria），响应 `{model, answers, usage:{input_tokens, output_tokens}}`（OpenRouter 附加 `id`/`provider`/`usage.cost`，解析容忍）。答案 typed：choice 返回 `choice`+逐项 `probabilities`+`confidence`，score 返回可落在级别之间的分值，noul 返回 0..1 概率（无 confidence）。无流式、无 tools、纯文本（不看图）。
- 模型 id：`jev-latest`（滚动别名，会漂移）/`jev-1.13.0`（精确版本，pin 用）；调过阈值的部署应 pin。定价输入 $0.042/M token、输出免费；官方延迟 70–500ms。**实测怪癖（2026-09）**：`GET /v1/models` 只返回短家族 id（如 `jev-1.13`），而 `/systemone` 拒绝它（`api_usage_error: Unknown model`——`TypeSafeErrorTranslator` 翻成模型拒绝：锁 (provider, model) + failover）——可调用的版本 id 要补 `.0`（`jev-1.13.0`）；`FilterModelIDs` 把短 id 改写成可调用形（别名 `jev-latest` 不在 /v1/models 里，preset 手工带）。
- `GET /v1/models` 存在（`login typesafe` 的 key 校验与 `FetchModels` 均走它，Bearer）——返回 shape 以实测为准，解析失败时在 provider 内收敛，不扩散。
- **无公开 billing/quota 接口**：`Quota()` 返回 `BillingUnknown` + 控制台 Notes（`https://console.typesafe.ai`），CLI `usage typesafe` 打印计费说明 + config 模型列表。
- `ProbeRequest` 覆盖为 `POST /systemone` + 最小 noul 题（probe 框架在仅 decisions_base_url 时用其作 base，不重写 path/body）；`AuthHeaders` 用 ApiKeyBase 默认 Bearer（剥离 x-api-key）；`RewriteRequest` no-op；`FilterModelIDs` baseProbe 默认透传；`ProtocolHint("typesafe") = "decisions"`（隐式路由自动声明，chat 客户端打到 target 由 fail-closed stub 拒绝）。

## Kimi Code 套餐契约（仅错误方言）

- 转发面错误方言（`KimiCodeErrorTranslator`）：五小时 coding-plan 窗口耗尽答 403 `"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."` → 限频（quota）（b609dbfc）；chat body 带 OpenAI developer role 答 400 `"role 'developer' is not a valid role"` → 学习课程 `developer_role`（3588991b）。套餐与模型列表的其余契约未在本文档记录。

## models.dev 元数据契约（`internal/catalog`，实测）

- 数据源 `GET https://models.dev/api.json`（raw 3.05 MB）。gzip 后 ~286 KB（Go Transport 自动 gzip——**勿手动设 Accept-Encoding**，否则关掉自动解压）；`If-None-Match`→304 返回 0 字节。磁盘缓存只存去重 slim 投影（`by_name` 244 项，~150 KB），**绝不存 3 MB blob**。
- 缓存 `~/.model-proxy/models_cache.json`，TTL 24h；写入使用目标目录中的唯一临时文件再 atomic rename，多个进程不会争用固定 `.tmp`。`catalog.EnsureFresh`：fresh→用；stale/force→conditional GET；304→刷新并持久化 `fetched_at`/ETag；合法 200→重建并持久化。fetch 错误、非 2xx 或 malformed 200 有旧 cache 时告警并回落旧值，无旧 cache 时返回空 catalog + error，绝不以坏响应覆盖旧数据。`MP_MODELSDEV_URL` 由 `internal/config/modelscatalog.go` 覆盖端点。
- 匹配：`Catalog.Lookup()` 纯全局精确名查找，未命中→default（无 endpoint/后缀匹配逻辑）。借名模型（aqp 借的 `glm-*`/`deepseek-*`）靠 parse 期 `by_name` 去重时 canonical owner 胜出解析。
- **`models:` 只配名字；元数据全来自 models.dev**（context/output/modalities/`tool_call` 运行时由 `hydrateModels` 补，失败→default；slim 投影含 `tool_call` 供能力路由）。effective = config 名字 ∪ routes 引用模型。
- **`models refresh <provider>` 写 provider store**（`~/.model-proxy/provider.json`，`WriteProviderModels` → `providerstore.Mutate`；写回契约见 `CLI.md`「`models refresh <provider>`」）：拉 upstream 列表先与 `model_caps.json` 的 upstream 台账 diff（新增/下架立即报告）→ 与现有 `models:` 合并去重 → 默认跳过已确定性淘汰的模型与未配置且仅有 quota/auth unknown 的模型（`--force` 全量）→ 逐候选经 `probe.ProbeModelProtocols` 跑三协议矩阵探测（chat/responses 打 openai base，anthropic 仅在配置 `anthropic_base_url` 时探；复刻 forward 的 base/path/auth；上游以 `max_completion_tokens` 为由拒绝 `max_tokens` 时按腿自动改名重试一次，见 compass 契约节），每腿经 `wirecap.ModelLegFold.Add`（带翻译证据）归类 → **已配置模型任一腿 Yes 即保留；无被探测腿结论 No（全部被探测腿 Unknown——瞬态 429/5xx/auth）同样保留**（无否定信息不得当成删除写回——allProbeFailed 兜底只保护已配置模型；未配置 base 的腿是定义上 No，不算否定证据），**新模型至少一腿 Yes 才写入 config**，全 unknown 的新候选进入 pending，其余确定性 No 才 drop（原因 = 逐腿摘要 `chat HTTP 404 / anthropic not probed (no base) / responses HTTP 400: invalid model`，CLI 渲染为 `not callable on any protocol - <legs>`）→ **覆盖写**回 `models:`（非 append-only）。探测成功后把该 provider 保留模型的新鲜矩阵写入 `~/.model-proxy/model_caps.json`（被探测淘汰的 model 不写入，避免在 `/api/models` 滞留未配置行；fingerprint = `providerbuild.ProtocolConfigFingerprint`，best-effort，失败仅 stderr 告警；同 fingerprint 下未知腿合并回已存结论——`wirecap.MergeOnUnknown`，瞬态 429/超时风暴不再把已结论腿降级为 `? unknown`；候选集外的 model 仍被剔除；整文件读-改-写带 mtime 冲突守卫，写前发现并发写者（daemon async persist）改动时重新 Load 合并再写），provider 条目同时写 `upstream` 台账（`first_seen`/`last_seen`/`present`/`callable`/`dropped`/`pending`，fingerprint 变化失效），供下次 diff、默认跳过与失败后重试使用；矩阵写入与台账写入都保留另一方并复用同一 mtime 冲突守卫。供 daemon 的模型级协议选择与 `models` 列表 PROTOCOLS 列复用。`FilterModelIDs` 做静态策略过滤。**operator disabled 的 model 不探测**（disabled_models.json 投影）：不发包、无条件留在 `models:`（disable 是轮换选择不是能力事实），其已存 verdict 由 persist 原样保留；探全失败的 safety net 只按被探测子集判定。探测 infra 不可用→写未校验合并集（不写 model_caps.json）；**全部失败→保留 config 不清空+告警**。写入在 config 锁内做整体 effective 校验（fail-closed），同一 mutation 吸收并剥离 config.yaml 残留的 `providers:` 段。**模型集有变化或 verdict 已成功落盘时 SIGHUP 运行中的 daemon**（daemon 的 reload 从磁盘重读 model_caps.json；只恢复内存快照的话 CLI 写入对运行中 daemon 不可见——daemon 侧 async persist 的 mtime 守卫命中时不覆盖外部写入、改为重读采纳并 re-baseline，reload 重读仍是主采纳路径；落盘失败仅 stderr 告警且不通知——通知只会让 daemon 重读旧文件）。**`models` 子命令里只有 `models refresh` 写 provider store；`models`/`takeover` 显示永不写**。daemon 内有同一流程的孪生：`POST /api/models/refresh`（`internal/admin.RefreshModels`，UI Status→Models 每 provider Refresh 按钮）复用运行中的 provider impl 做 fetch（同步返回 upstream diff）+ 后台协议探测（web task owner，进度与终态经 `/api/models` 的 `refreshes` 投影），写 store 后**进程内热 reload**（不经 SIGHUP），并用新鲜矩阵经 `ModelStore.ReplaceProviderModels` 整体替换内存 model_caps 缓存（fingerprint 取自当前 generation；与 CLI 的差异：只有探测健康——至少一个**被探测** model 保留——才替换；全候选 disabled（什么都没探）或 impl 缺失时**不**替换缓存，fail-closed，否则只含 disabled rider 存量 verdict 的矩阵会抹掉候选集外 model 的 verdict；替换时同样按 MergeOnUnknown 合并瞬态 unknown 腿，disabled model 的已存 verdict 经 `ModelRefreshRuntime.StoredModelCaps` 原样带入）。
- 覆盖盲区：models.dev **没有** aqp/compass、codex/ChatGPT、volcengine；未命中→default（能力路由的逃生口：provider config `capabilities:`，见 `docs/architecture/request-routing.md`）。
- 作用域：`models`/`takeover` CLI 经 `internal/config/modelscatalog.go` 调 `catalog.EnsureFresh` +
  `internal/routing.HydrateModels`（只改内存 cfg，不进 `LoadConfig`）；daemon 启动经 `startCatalog` 缓存先行加载（磁盘缓存先顶上，超过 TTL 后台刷新，无缓存才同步加载，决策 78）、reload 经
  `refreshCatalogAsync` 刷新，供请求感知路由用（失败→nil 或保留原值，路由功能 no-op）。`models`
  显示 `SRC` 列（`models.dev`/`default`）。
