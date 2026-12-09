# Step Plan 额度查询与调度接入设计

日期：2026-12-09
状态：已获设计及书面规格确认（2026-12-09）
性质：设计档案；实施后的权威契约归 `docs/backend-contracts.md`、`docs/architecture/` 与 `docs/web-api.md`

## 1. 目标与依据

按照 StepFun 官方文档《查询套餐用量》实现：

```text
GET https://api.stepfun.com/step_plan/v1/usage
Authorization: Bearer <当前 Step Plan 账号的 API Key>
```

使用响应中的 `quota.allowed`、`quota.reason`、`quota.credit_buckets`、`observed_at_ms`、套餐与订阅信息，让现有配额轮询、CLI/Web 展示和调度获得真实状态。

官方响应示例的关键形状：

```json
{
  "schema_version": 1,
  "observed_at_ms": 1767196800000,
  "account": {"id": "123456789012345678"},
  "plan": {
    "state": "known",
    "name": "Token-Plus-月付-官方原价",
    "subscription": {"expires_at_ms": 1769875200000}
  },
  "quota": {
    "state": "known",
    "allowed": true,
    "reason": null,
    "windows": [],
    "credit_buckets": [{
      "type": "subscription",
      "total": "1600000000",
      "remaining": "983000000",
      "used_percent": 38.5625,
      "resets_at_ms": null,
      "expires_at_ms": 1769875200000
    }]
  }
}
```

官方文档没有定义 `quota.windows` 的元素结构，也没有枚举 `plan.state`/`quota.state` 的全部值。实现不得根据示例猜测未公开形状。

## 2. 现状与选择

Step Plan 当前 `Quota()` 不发 HTTP，固定返回 `BillingUnknown` 和控制台 Notes。统一 `quotaTracker` 已具备：

- 默认 5 分钟轮询、Web 手动 Refresh、429 后刷新与 single-flight；
- 每虚拟账号独立调用、失败保留 last-known-good、陈旧快照降级；
- 快照持久化、耗尽预测、成功恢复后清除限频冷却；
- 新鲜 plan 快照 ultimate 余量为 0 时的调度排除、PreviewOrder parity 和终局 429 分类。

采用已确认的**方案 1：统一配额快照 + 独立 `Allowed` 三态字段**。

未采用的方案：

1. 把 `allowed=false` 伪写成 ultimate 余量 0：改动虽少，但破坏真实展示，并混淆“无余额”和“套餐/窗口不允许调用”。
2. Step Plan 专用调度门禁：会复制 availability、cooldown、PreviewOrder 与持久化逻辑，违反单一 owner。

## 3. 统一快照契约

`provider.QuotaSnapshot` 新增：

```go
// Allowed is the upstream's explicit call-eligibility verdict.
// nil = not reported; false = explicitly denied; true = explicitly allowed.
Allowed *bool
```

三态语义：

- `nil`：其他 provider 和旧持久化数据未报告该能力，现有行为逐字保持不变。
- `false`：新鲜、无错误的 plan 快照明确证明当前不可调用，即使 Credit 数字仍大于 0 也排除。
- `true`：上游明确允许调用，但不覆盖各窗口自身的余量；ultimate 为 0 时仍视为耗尽。

`Allowed` 是观测事实，不是 operator freeze、凭据拒绝或熔断状态，不替代这些独立信号。

## 4. Step Plan 查询与解析

### 4.1 查询

Step Plan provider 新增 `usageURL()`：

1. 非空 `cfg.UsageURL` 为显式覆盖，供测试或兼容镜像使用；
2. 否则使用 `strings.TrimRight(cfg.OpenAIBaseURL, "/") + "/usage"`；
3. 两者都为空时返回 `BillingUnknown` 错误快照，不发请求。

默认配置因此得到官方地址 `https://api.stepfun.com/step_plan/v1/usage`。复用 `usageGet`、`quotaHTTPClient`、`upstreamproxy.ProviderTransport` 和 `AuthHeaders`，确保：

- 池化虚拟账号只使用自己的 `BoundAPIKey`；
- per-provider 代理与转发路径一致；
- 401/403 返回“检查 API key”的同步错误；
- 不新增配置字段、凭据、端点或后台任务。

### 4.2 响应有效性与时间

新增纯解析函数 `ParseStepPlanQuota(body []byte, now time.Time)`，便于确定性测试。

- 仅接受 `schema_version == 1`。
- `quota.state` 必须为文档示例定义的 `"known"`；其他值是没有可用测量，返回同步错误，不把缺省 `allowed=false` 当成明确拒绝。
- `plan.state` 只作为套餐元数据，不作为拒绝快照的门禁：无有效订阅时仍应让 `quota.state=known + allowed=false` 成功提交并参与调度。
- `allowed` 必须存在；缺失视为格式错误。
- `observed_at_ms` 必须为正且不得比本地 `now` 晚超过 1 分钟时钟容差；解析器将其转换为 `QuotaSnapshot.AsOf`，供直接 CLI 查询与提交前快照使用。
- 既有 `quotaTracker.FetchQuota` 会在成功轮询后把 `AsOf` 统一改写为该次本地轮询时间，本任务不改变这套跨 provider 契约。因此 runtime 的“新鲜度”表示距上次成功同步的时间，而不是上游观测本身的年龄；较旧但刚成功取得的观测不会仅因 `observed_at_ms` 陈旧而 fail-open。
- 成功解析时 `Billing=BillingPlan`，保留 `account.id`、`plan.name` 和套餐/订阅到期信息。

HTTP 错误、JSON 错误、未知 schema/state、非法时间和非法 Credit 数字都产生 `BillingUnknown + Err`。已有快照由 Manager 保留；首次失败只形成 unknown 快照。解析失败沿用有界、单行的 `quotaFormatSnapshot` 证据，不输出完整响应或凭据。

### 4.3 Credit 聚合

所有 `credit_buckets` 聚合成一个 ultimate 预算窗口：

```text
total     = Σ bucket.total
remaining = Σ bucket.remaining
used      = total - remaining
```

这样“订阅桶为 0、其他有效 Credit 桶仍有余额”不会被误判为不可用。

- `total`/`remaining` 按十进制整数任意精度解析和累加；总量必须大于 0，余量必须在 `[0, total]` 内。
- 聚合后的比率及展示数值必须能有限地转换为 `float64`（允许该类型的通常舍入）；非法、溢出或正余量比率下溢为 0 的输入按格式错误处理。
- 使用总量与余量推导已用量和 `RemainingPct`，不依赖文档未给计算公式的 `used_percent`。
- 桶类型、各桶余量和到期时间以有界 Notes/Details 展示；不另行把每个桶标成独立调度窗口，避免单个空桶错误阻止其他桶的恢复证明。
- 空桶数组是合法业务状态：`allowed=false` 仍可明确排除；`allowed=true` 返回 `RemainingPct=-1`、无 ultimate 窗口，表示可调用但总预算未测量。

### 4.4 重置、到期与 pace

`resets_at_ms` 和 `expires_at_ms` 严格分义：

- 只有非空 `resets_at_ms` 才能作为窗口 `ResetsAt`；`expires_at_ms` 只展示为到期时间，绝不伪造重置。
- 单桶且带有效 `resets_at_ms` 时，可以把该时间用于 ultimate 的恢复边界。
- 多桶只有在所有桶具有相同、非空重置时间时才给聚合窗口设置 `ResetsAt`；否则保持零值，恢复只受快照失鲜边界约束。
- 仅当聚合窗口来自单个 `type=subscription` 桶且存在可靠 `ResetsAt` 时，按仓库既有 Step Plan 月池契约使用 30 天 nominal `Duration` 参与 Surplus pace；多桶及其他情况 `Duration=0`，Surplus 保持中性。
- 不用月付名称、订阅到期日或加油包到期日猜重置周期。

### 4.5 未公开窗口与原因

`quota.windows` 不解析成猜测的 `QuotaWindow`。其当前是否允许调用由全局 `quota.allowed` 表达；Credit pace 与硬预算只来自 `credit_buckets`。

`allowed=false` 是成功的业务测量，不设置 `Err`。非空 `quota.reason` 经单行、长度有界处理后进入 Notes，供 `/api/status` 和 CLI 展示。

## 5. 调度、恢复与持久化

### 5.1 可用性

统一 `QuotaExhaustedUntil`/`quotaExhausted` 扩展为：

1. 快照必须是 plan、无错误且新鲜，否则没有主动排除；
2. `Allowed=false`，或 ultimate 窗口 `RemainingPct==0`，即视为预算/资格不可用；
3. 恢复边界仍取有效 ultimate `ResetsAt` 与 `AsOf+maxAge` 的较早者；`Allowed=false` 且无 ultimate 时只使用失鲜边界；
4. 陈旧或失败快照继续 fail-open，由反应式 402/429 冷却接管。

普通调度、failover、sticky 前过滤、load_balance、Dashboard PreviewOrder、CooldownState 和 HasRecoveredUntried 都继续消费这一处定义，不新增 Step Plan 分支。pin/force-provider 的既有硬选择语义不变。

### 5.2 恢复

`quotaProvesBudgetAvailable` 增加一项必要条件：`Allowed=false` 永远不能证明恢复；`Allowed=true` 仍须满足现有“每个窗口均有余量”的条件。`Allowed=nil` 保持现有行为。

周期 PollAll 与手动 PollOne 在明确 `Allowed=true` 且预算恢复时可清除 rate-limit cooldown；不碰 frozen 和 circuit。429 触发的 RefreshOne 仍不参与清冷却。

### 5.3 持久化与展示

- `runtime.PersistedQuotaSnapshot` 增加 `allowed,omitempty`，生产 FullSnapshot、tracker fallback 和 Load 恢复三处同步映射；`cloneQuota` 对 `Allowed` 指针做深拷贝，维持 detached snapshot 契约。
- `/api/status.quota` 通过现有 `QuotaSnapshot` 投影携带可空 `Allowed`，Notes 携带 reason/到期信息；无需新 Web endpoint 或专用前端组件。
- CLI `usage step-plan` 改为实时 `Quota()` + 统一 quota 展示；失败时保留控制台 URL 和 config models fallback。
- 保留控制台链接作为补充入口，不再声称“无公开 Credit API”。

## 6. 测试策略

先写行为回归测试，再实现；不得删除旧断言来变绿，原 console-only 测试应改写为新公开行为。

### Provider

- 官方示例：URL、Bearer 认证、schema、账号/套餐、AsOf、聚合窗口和 Notes。
- 多 Credit 桶：一个桶为空但总量仍为正；全部桶为空才 ultimate=0。
- `allowed=false` 且余量为正：快照成功、`Allowed=false`、真实余量不篡改、reason 可见。
- 空桶 true/false、重置与到期分义、单桶/多桶 reset 规则、pace 有无。
- 401/403、其他非 200、网络错误、空 body、非 JSON、未知 schema/quota state、缺失 allowed、非法/未来 observed time。
- Credit 非整数、负数、余量大于总量、巨数、累加溢出与比率下溢均失败且不影响 last-known-good。
- 两个虚拟账号各自使用绑定 key 和配置，无真实 HOME、凭据或上游访问。

### Runtime / App

- 新鲜 `Allowed=false` 在余量非零时仍从真实调度和 PreviewOrder 排除，sticky 不复活，failover 不回收该账号。
- 无 ultimate 的 `Allowed=false` 使用失鲜边界；快照过期后 fail-open。
- `Allowed=true` 不覆盖 ultimate=0；明确恢复可清 rate-limit cooldown，但不碰 frozen/circuit。
- `Allowed=nil` 的既有 provider 测试全部保持原语义。
- `allowed` 持久化 round-trip、旧文件缺字段恢复为 nil、reload/restart 不丢明确拒绝状态。
- 全候选不可用时仍按现有限频终局与 Retry-After 规则收口。

### 展示与文档

- CLI 成功/失败两条输出路径；`/api/status` 新字段与既有 Notes 投影。
- 更新 `docs/backend-contracts.md` 的 StepFun 官方端点契约并保留历史 404 探测的时间背景。
- 更新 `docs/architecture/runtime-state.md`、`docs/architecture/routing-and-failure.md` 的三态与调度矩阵、`docs/web-api.md` 字段形状。
- 同步 README、CLI 文档和默认配置模板中过时的 console-only 描述；当前 `config.yaml` 没有该类注释，不修改它，并保留其中已有的用户改动。

## 7. 验证范围

开发中只跑相关 provider/runtime/app 测试。交付前按改动范围运行相关包 race、架构守卫、Web/API contract（若涉及）、静态检查与跨平台构建；不得为验证访问真实 Step Plan 账号或输出真实响应/凭据。

本任务不实现控制台 cookie/connect-RPC 抓取，不新增 Step Plan 专用后台任务，不改变 pin/force-provider、熔断、冻结、并发上限或其他 provider 的调度语义。
