# 协议转换契约

## 适用范围

修改 `internal/protocol/*`、`internal/provider/protocol_hint.go`、跨协议
route、流式转换或工具调用映射时必读。

## 边界

目标未声明 `protocol:` 时，上游协议按 `forward.PlanTarget` 解析：显式 `protocol:` > `ProtocolHint`（codex→responses）> 模型级协议矩阵 > provider 级 wire 探测 verdict（`internal/app/wirecap.go`，boot/reload 时在 openai base 上探测 `/chat/completions` 与 `/responses`；anthropic 支持由 `anthropic_base_url` 声明，不探测）> 客户端协议透传。完整两级决策矩阵与探测分类见 `routing-and-failure.md`。只有解析出的后端协议与客户端不同，才启用转换；verdict unknown 时维持透传（boot 窗口期行为不变），verdict 说 `/responses` 不存在时 anthropic/responses 客户端自动转 chat。

四个协议值：

- `anthropic` = Anthropic Messages（`/v1/messages`，`messages` + content blocks）
- `openai` = OpenAI Chat Completions（`/v1/chat/completions`，`messages` + `tool_calls`）。**不再**表示 Responses API。
- `responses` = OpenAI Responses API（`/v1/responses`，`input` list + `output` items + `response.*` 流式事件）。`/v1/responses` 路径由 `protocol.ForPath` 独立判为 `responses`，不再并入 `openai`。
- `decisions` = System One 决策 API（客户端 `/v1/decisions` → 上游 `/systemone`，`{model, state, questions}` → typed `answers`）。无流式、无 tools、无文本生成，与 chat 协议族无任何转换关系（见下文 decisions 节）。

转换器为直连 pairwise codec，并统一注册在
`internal/protocol/conversion_registry.go`：
一个 client→backend pair 必须同时声明 request、反向 response 和反向 SSE
三个入口。注册表覆盖 4×3 共 12 组方向，并由结构测试保证完整；`convertRequestFor`、
`convertResponseNS` 和 `convertSSEReaderNS` 不得各自维护方向 switch。
pair-specific codec 保留协议特有语义，不引入最低公分母 IR：hosted tools、
reasoning 方言、namespace restore 等信息无法通过统一 message IR 无损表达。
含 decisions 的 6 组 pair 注册为 **fail-closed stub**：request/response 返回
`unsupportedConversionError`（chat 客户端误打 decisions target 时按 capability
scanner 语义跳过该 target），stream 不可达仅占位。
`needsConversion` 对任意两个不同的已知协议返回 true；未知协议值 fail-safe 不转换。

`internal/protocol` 拥有协议解析、转换 registry、请求/响应/SSE
codec、SSE↔JSON 模式桥接、图片缩减和 Responses `previous_response_id` 状态；
仓内只依赖协议 identity 叶子 `internal/protocol/wire` 与日志叶子
`internal/observe/logx`（见 `overview.md` 依赖表），不回依赖 Config、Provider、
Proxy、Web/CLI。应用层 `internal/app` 只通过导出 facade 接线：
`RequestOptions` 接收 `targetexec.Plan` 已解析的 reasoning 方言、Codex shaping
和视觉能力，`ResponseContext` 对 namespace/custom restore 状态保持 opaque。
Provider 映射仍由 `internal/provider.ChatReasoningMode` 定义，具体 HTTP 400 envelope
仍由 transport 层写入，二者都不反向进入协议包。

Codex 后端只接受 Responses API，因此 `ProtocolHint("codex") = "responses"`。转发路径在目标未声明 `protocol:` 时经 `forward.PlanTarget` 自动回退到 `ProtocolHint`（forward/decisions 共用），所以 anthropic/chat 客户端打 codex 路由会**自动转换**,无需用户写 `protocol: responses`(显式声明仍可,且优先级最高)。Responses 客户端跨协议访问 chat/anthropic 后端时，proxy 为 `previous_response_id` 维护短期本地历史：按 session + response id 索引、TTL 30 分钟、最多 512 条、单条 2 MiB、总量 32 MiB，异步以 0600 写入 quota state 同目录的 `responses_state.json`。命中时展开完整 input/output 历史；未命中时只修复本次缺失历史导致的孤立 output/dangling call，普通显式全历史请求不做全局配对改写——完整 `input/messages` 的转换不擅自删改不配对的工具项，只有 `previous_response_id` 未命中才修复，避免无服务端状态的后端直接 400（决策 10；锁定测试 `TestConvertFault_OrphanToolPairs`）。body 本身不是合法 JSON 时展开报错、当前 target 被跳过，所有 target 都失败后走统一的 all-targets-failed 路径返回 502 而不是 400：转发主路径不整体解析客户端 body（同协议字节透传），调度层无法区分「客户端 body 坏」和「单 target 处理失败」，保持 fail-closed 跳过语义（决策 13）。只有 completed 和因 token 上限产生的 incomplete 响应进入 replay state，content_filter/其他中止不缓存。无稳定 session 时仅允许 response id 唯一命中，避免跨会话串线。此外 `protocol.ConvertRequestWithOptions` 在 target plan 注入 `CodexShaping` 且目标协议为 responses 时剥离 `max_output_tokens`/`temperature`/`top_p`——该预剥离只作用于转换路径；客户端本来就讲 responses 的同协议 codex 流量保持字节级透传（`targetexec.Plan.ConvertBody` 短路），其 unsupported parameter 400 靠 paramBlock 学习后预防性剥离自愈（`routing-and-failure.md`）。

跨协议转换前先运行 capability scanner。已知无法无损表达的请求（例如 Chat `n>1`/logprobs/audio、未知 hosted tool、Anthropic MCP server、Responses 非空 cache retention → Anthropic、Responses custom/freeform tool → Anthropic）不会进入上游：当前 target 被跳过并继续 failover；若没有兼容 target，按客户端协议返回 HTTP 400、code=`unsupported_protocol_conversion`。本 pass 记录了 `conversionErr` 且没有任何 target 被试过时（被 capability scanner 拒绝的 target 不计入 tried；唯一能安全转换的 target 在冷却、未进本轮调度），forward 直接返回这个 400，跳过 cooldown wait-retry——不等待冷却恢复，重试中的 agent 下一轮自然会再命中已恢复的 target（决策 14）。同协议透传不受扫描器影响。

**重复顶层键的 first/last-wins 分歧**（决策 48）：请求体顶层 JSON 对象出现重复键时，路由判定的流式快路径（`ExtractModel`/`requestWantsStream` 的 sonic 流式扫描，命中首个键即返回）取**第一个**，而转换器的 `encoding/json` 全量解析取**最后一个**——敌意/畸形重复键 body 下「路由所见的 model / stream 意图」与「转发体实际的字段」可分叉。接受理由：重复键本身即畸形输入，两侧行为各自符合其解析器标准语义；为统一而改写任一侧都要引入额外解析 pass，热路径代价不成比例。differential fuzz 对含重复键的 body 显式豁免（豁免条件 `hasDuplicateTopLevelKey` 本身有测试锚定），不钉死任意一侧的胜者。锁定测试 `internal/protocol/model_body_fuzz_test.go`（豁免实现与两个 differential target）。

## decisions 协议（System One，不可互转）

decisions 是第 4 个协议，与 chat 协议族刻意解耦：请求是 `{model, state, questions}`（state + 一组 typed 问题：choice/score/noul），响应是 typed `answers` + `usage`，无流式、无 tools、无文本生成。wire shape 由 `internal/protocol/decisions.go` 拥有（`BuildSystemOneBody` / `ParseSystemOneResponse`）。

- **客户端路径 = `/v1/decisions`**（`protocol.ForPath`）；**上游路径 = `/systemone`**（`BackendPath("decisions")`，拼在带版本段的 base 上，如 TypeSafe `https://api.typesafe.ai/v1`）。它是唯一客户端路径 ≠ 上游路径的协议：`targetexec.NewPlan` 对 decisions 后端**无条件**使用 `BackendPath`，同协议透传也不沿用客户端路径。
- **base URL 选择**：`decisions_base_url` 优先，未设回落 `openai_base_url`（OpenRouter 在同一 base 上同时服务 `/chat/completions` 与 `/systemone`）。`checkTargetProtocol` 对 `protocol: decisions` 要求二者至少其一。
- **同协议透传**：decisions 客户端 → decisions 后端字节级透传（`Plan.ConvertBody` 短路）；model 改写、凭据、proxy_url、熔断、usage 记账、request log 与普通 route 一致。
- **跨协议 fail-closed**：chat/anthropic/responses 客户端打到 decisions target（或反向）时，注册的 stub 让 request 转换返回 `unsupportedConversionError`，target 被跳过，无兼容 target 时按客户端协议返回 400——chat body 永远不会被 POST 到 `/systemone`。
- **typesafe provider**（`provider_id: typesafe`）经 `ProtocolHint = "decisions"` 让隐式路由 target 自动声明 `protocol: decisions`；hint-covered provider 跳过 wire 探测（`probeAllWireCaps`），modelcaps 合成三腿全 No（decisions 无 probe 腿，解析永远先走 hint）。`ProtocolHint` 此处不违反「只有真实转换器存在才给 hint」规则：hint 产生的是**诚实的 fail-closed 错误**（chat 客户端）与正确透传（decisions 客户端），不是错误转换。
- 判定用量：`usage.input_tokens`/`output_tokens` 拼写与 anthropic 相同，现有 usage 解析路径直接可读。

## 请求映射（Responses 方向）

- anthropic `system` ↔ responses `instructions`；chat 的**全部** system/developer message 按原顺序合并为 `instructions`（忽略空文本，以 `\n\n` 连接）。**messages 内的 system/developer role 不允许进 Responses input**（codex 400 "System messages are not allowed"）：a→r 把它们折叠进 `instructions`（接在顶层 system 后，`\n\n` 连接，与 chat→r 一致）；r→a 反向把 input 里的 system/developer message item 折叠进 anthropic 顶层 `system`（同样接在 instructions 后，`\n\n` 连接——anthropic messages 只接受 user/assistant，原样发 role:"system" 必 400，降级为 user 会改变指令优先级，cc-switch transform_codex_anthropic 同款）。
- **孤立 reasoning item 丢弃（a→r，cc-switch transform_responses.rs）**：仅含 thinking/redacted_thinking 块的 assistant 消息（incomplete turn 历史常见）转换后没有任何 message/function_call 后继，codex 400 "reasoning item without its required following item"——这类 reasoning item 直接丢弃 + `convertWarn`；同代内有 function_call/文本后继时保留。
- `messages` ↔ `input` items：text block ↔ `{type:message, content:[{input_text|output_text}]}`；image ↔ `{input_image, image_url}`（base64 转 data URL，url-source 原样保留；chat→r 保留 `image_url.detail`）；Anthropic `document` ↔ Responses `input_file`（base64 data URL/http(s) URL/filename），Chat 使用 `file` part，URL-only Chat 降级为带文件名的文本链接。**file_id 不跨协议透传**：file_id 是 provider 域作用域的引用，跨协议（几乎必然跨 provider）的目标不认识它——六个方向统一处理：仅 file_id 时整个附件降级为可观测的文本注记 + `convertWarn`（`file_id_degraded` 诊断）；与 file_url/file_data 同时出现时保留可传输的 inline base64/URL 源、仅丢弃 file_id 并发同一诊断（r→chat/r→a 同样偏好 URL 源；Switchyard 同款语义）。**无 type 的 message 简写项**：Responses API 允许 input 里的 message 省略 `type`（`{role, content}` 简写，pi-ai/openai-responses 即此形态）——`responsesInputItems` 统一归一化为 `type:"message"`（有 `role` 且无 `type` 时补键），否则 r→chat/r→a 会把它当未知 item 丢弃、上游收到空消息列表（zhipu 400 "输入不能为空" 1214）；message content 的字符串简写同样合法，r→chat 经 `chatContentText`、r→a 在 `responsesContentToAnthropicBlocks` 塌缩为单个 text 块。
- anthropic `tool_use` / chat `tool_calls` → responses `{type:function_call, name, arguments, call_id}`；tool `id` ↔ `call_id`（`function_call_output` 的 `call_id` 必须回填）。arguments 缺省补 `"{}"`；chat→r 对只带 id 不带 name 的 tool_call（replace-style 客户端重发）按 call_id 从同请求前面的 function_call 回填 name，仍缺则 convertWarn。**legacy chat 形态**：chat→r 把 name+content 齐备的 `role:"function"` 消息映射为 function_call_output，call_id 按 name 从较前 function_call 回填（`pairLegacyFunctionOutputs`），无法配对丢弃 + convertWarn；assistant legacy `function_call`（无 tool_calls 数组时）映射为 function_call item（合成 call_id `legacy_fc_<name>`）；请求级 `functions`/`function_call` 在 chat→a 与 chat→r 均丢弃 + convertWarn——legacy `role:"function"` 不泄漏进 Responses input。
- anthropic `tool_result` / chat `role:tool` → responses `{type:function_call_output, call_id, output}`。`is_error:true` 使用 cc-switch 兼容的 `[cc-switch:tool-result-error]` marker 可逆编码，反向恢复 `is_error`。**碰撞后果**：工具输出文本本身恰等于该 marker、或以 marker + `\n` 开头时（`internal/protocol/convert.go` 的 `splitToolResultError`），反向转换会误判 `is_error:true` 并剥掉 marker 前缀——内联编码无法与真实输出区分，属已知取舍。
- **tool_result 媒体改投（cc-switch 剥离-改投，按目标模型视觉能力门控）**：tool_result/function_call_output 里的 image 块不再丢弃——tool/function_call_output 消息只带文本，图片紧随一条合成 user 消息改投：a→chat 为 `{"role":"user","content":[{"type":"text","text":"[image returned by tool]"},{"type":"image_url",...}]}`（base64 转 data URL、url source 保留）；a→r 为 `{type:message, role:user, content:[input_text + input_image]}`；r→chat 的 output parts 数组同样拆 text/image 改投；**r→a 的 function_call_output parts 数组拆成 anthropic 原生块**（text part → tool_result 文本块，image part → image 块，base64/url source 均支持；r→a 侧无视觉门控——anthropic 目标恒接受 image 块）。连续多条带图 tool_result 各自的合成消息跟在各自 tool 消息后；无图时行为不变。**视觉门控**（`ImageOKForTarget`，config `capabilities:` > models.dev catalog > 缺省 true）：目标模型无视觉能力时不发合成 user 消息，占位文本 `[image omitted: target model has no vision capability]` 并进 tool 消息文本（文本为空即全部 content）——无视觉上游（如 deepseek）会对 image_url part 400。
- **占位 reasoning_content（thinking 方言限定）**：r→chat 在消息列表构建完成后，对 `ChatReasoningMode == "thinking"` 的 provider，给每条带非空 tool_calls 且 `reasoning_content` 为空/缺失的 assistant 消息注入 `"reasoning_content": "tool call"`（deepseek 400 "reasoning_content must be passed back"，kimi/Moonshot 同样拒绝；codex 的 reasoning item 为空 summary + encrypted_content，附挂后恰为空，由此兜住 codex→deepseek）。其他方言不注入。
- **MCP namespace 与 hosted tools**：namespace function 经 Chat 或 Anthropic target 均按 `namespace__name` 压平（截断到 ≤64 字节时回退到 rune 边界，不产出非法 UTF-8），并在非流式/SSE 响应中按原请求 context 还原，撞名 fail-closed；namespace 容器先展开。Responses `web_search` 在 Anthropic 侧映射为 `web_search_20250305`（反向 a→r：anthropic `allowed_domains` → Responses `filters.allowed_domains`；`max_uses`/`blocked_domains` 无 Responses 等价字段，丢弃 + convertWarn），在 Chat 侧降级为同名 function；`tool_search` 在两侧降级为带 `{query,limit}` schema 的客户端工具；两个方向的 hosted fallback 名都与用户工具共用撞名检查，冲突 fail-closed。`web_search_call` 非流式与 r→{a,chat} 流式均保留（Anthropic 为 `server_tool_use + web_search_tool_result` pair，Chat 为 function tool call）。`tool_search_output.tools` 是下一轮已加载的真实工具声明：与顶层/additional_tools 合并，namespace 同样展开压平；结果消息列出准确 wire name，failed status 恢复为 Anthropic `is_error` 或 Chat 可逆错误 marker。
- **custom/freeform 工具（cc-switch transform_codex_chat）**：Codex CLI 主力工具（shell/apply_patch）是 `{type:"custom", name}`，call 携带**原始字符串** input 而非 JSON arguments。r→chat：custom 工具包装为单参数 function（`parameters={"input": string}`，required+additionalProperties:false），`custom_tool_call` 历史编码为 `arguments={"input": <raw>}`，`custom_tool_call_output` 同 function_call_output（含媒体改投）。chat→r：响应转换凭从原始请求体重建的 custom 集合（`r2cCtx.custom`，与 ns restore map 同通道 `r2cCtxFor` 传递）把命中名字的 tool_call 还原为 `{type:"custom_tool_call", input}`（arguments JSON 解出 `input`，解析失败原样兜底）；流式合成 `response.custom_tool_call_input.{delta,done}`（item id `ctc_item_<idx>`），arguments 的部分 JSON 做**渐进解包**（吃 `{"input": "` 前缀、反转义内容、尾部不完整转义留存下一 chunk、结尾 `"}` 吃掉）。Anthropic 没有等价的 raw-input tool contract，因此 Responses custom/freeform → Anthropic 由 capability scanner 明确拒绝并尝试下一 target，而不是错误地伪装为 JSON-schema tool。
- **reasoning effort 方言（`internal/provider.ChatReasoningMode` → `protocol.RequestOptions.ReasoningDialect`，cc-switch mapReasoningEffort）**：r→chat 的 `reasoning.effort` 按 provider 渲染——zhipu/volcengine/kimi-code/deepseek/mimo → `thinking:{type:"enabled"|"disabled"}`；qwen-plan → `enable_thinking: bool`（仅 none 为 false）；aqp、shopee、openrouter → 原生 `reasoning:{effort}` 对象；其他 → `reasoning_effort` 原样。无 reasoning 字段时任何模式都不发声。**effort 枚举层（`internal/provider.ChatEffortProfile` → `RequestOptions.ReasoningEffortEnum`/`ReasoningEffortOnly`）**：chat 端点接受非透传 effort 枚举的 provider 在 switch 之上追加映射后的 `reasoning_effort`（deepseek low|high|max；zhipu glm-5.3 none→low/仅 low|high|max、glm-5.2 全枚举；qwen-plan qwen3.8 xhigh|medium|low）；`EnumOnly`（kimi-k3，thinking+reasoning_effort 同发会被拒）时枚举**替代** thinking switch；step-plan 的 `reasoning_effort` 字段本身是透传形但厂商枚举受限（low|medium|high），default 方言下注册的枚举同样生效（minimal/none→low、xhigh/max→high，无枚举时保持纯透传）。**同一枚举也约束 chat 原生客户端的同协议透传**（`EffortProfile.Passthrough` → `targetexec.Plan.ConvertBody` 的同协议分支 → `protocol.MapChatReasoningEffort`）：该端点对枚举外的值静默忽略而非映射（受控探测见 `docs/backend-contracts.md` Step Plan 节），所以顶层 `reasoning_effort` 的值字节经同一张表改写——复用响应 model 归一化的 `locateTopLevelStringValue`/splice 走查：首个同名成员，键序、数字拼写、转义、空白及其余字节原样保留；枚举外或恒等映射、非字符串值、成员之前畸形时返回原切片。其他 provider 的枚举是 r→chat 转换叠在 thinking switch 上的档位，不带 `Passthrough`，透传不改写。**取舍**（决策 62）：`Plan.ConvertBody` 的同协议契约是字节原样透传，这是唯一例外——枚举外的值原样到达时会被该端点静默忽略，客户端要「不推理」却拿到默认档推理。**刻意不做**：不扩到其他带枚举的 provider（chat 原生客户端直连厂商时发什么不是代理的事，也没有实测证据）；不产出转换诊断（与 r→chat 的枚举映射同口径，且 `strict_lossy` 把任何诊断码都当作拒绝理由，透传路径不该因此被跳过）；Messages 协议（anthropic→anthropic 透传的 `output_config.effort`）不动——服务端自己把 xhigh/max 映射为 high。有枚举时 minimal 映射到真实 low 档、switch 保持 enabled（legacy 的 none/minimal→disabled 只在无枚举时保留）。**未知非空 effort（如 codex "persistent"）先归一化为 high** + `unknown_effort` 诊断（业界 clamp-down 约定），r→chat/r→a/chat→a 三处调用点统一归一。
- anthropic `thinking` ↔ responses `{type:reasoning, summary, encrypted_content}`；`thinking`↔`summary.text`，`signature`↔`encrypted_content`。`redacted_thinking` ↔ `summary` 为空数组但**键必须存在**且仅含 `encrypted_content` 的 reasoning item。Anthropic↔Chat 使用 replay envelope：可见文本走 `reasoning_content`，签名 thinking/redacted block 原样放在 `reasoning_details` 扩展；Chat 客户端回放该扩展时恢复原块并保证位于 tool_use 前（thinking 文本为空的项不回放——空 thinking 块可能被 Anthropic 拒收），unsigned reasoning 不伪造成 Anthropic thinking。**a→r 的 `reasoning` 请求对象恒带 `summary:"auto"`**。**adaptive thinking** 的 effort 取自顶层 `output_config.effort`（`ultra` 映射为 Responses `reasoning.effort:"max"`——官方枚举无 ultra，取最高档）。codex provider 合并 `include:["reasoning.encrypted_content"]`。**a→r 注入 `prompt_cache_key`**：优先 `metadata.user_id` 的 sha256；否则用 model+instructions+工具的确定性指纹。Anthropic 显式 cache breakpoint 转 Chat 时同样生成稳定 cache key；Chat↔Responses 透传 `prompt_cache_key`/`prompt_cache_retention`，任意非空 retention 到 Anthropic 因无法等价表达而 fail-closed。
- **引用**：Anthropic URL citation → Responses `output_text.annotations[].url_citation` / Chat `message.annotations[].url_citation`，按 Unicode 字符计算输出 offset；Chat↔Responses 可逆，非流式与 SSE 均覆盖。Responses → Anthropic 缺少 Anthropic web citation 必需的 `encrypted_index`，因此不伪造结构化 citation，而在同一文本块追加去重 Markdown 来源链接（流式按 block 去重：同一 URL 的多个 annotation 事件只追加一次；chat→a 的 parts 数组 content 同样把 message 级 annotations 追加进文本块）。file citation 仅在存在 `file_id` 且目标为 Responses 时结构化保留。
- tools：`{type:function, name, parameters}` ↔ anthropic `input_schema` / chat `function.parameters`（`strict` 在 responses↔chat 两侧透传）。进入 Anthropic 的 schema 会去除 transport `encrypted` marker、保证根 `type:object` + `properties`，并展平根 oneOf/anyOf/allOf；字面名为 `encrypted` 的 property 保留。`web_search_*` 按 hosted tool 映射；Anthropic 普通 function tool 的显式默认 type `custom`（及缺省 type）按 name/input_schema 常规映射，不当 hosted tool 拒绝；仍不支持的 `computer_*` 等丢弃 + `convertWarn`。**工具声明合并（codex 0.145 实测）**：codex 把工具放在 input 的 `{type:"additional_tools", role:"developer", tools:[…]}` item 里（顶层可无 `tools`）——r→chat/r→a 统一经 `responsesRequestTools` 合并（顶层在前，additional_tools 按序追加），additional_tools item 是工具声明不是消息，不进消息流、不按 developer 消息折叠；ns restore map 与 custom 工具集合同样从合并后的声明重建。
- `max_tokens` ↔ `max_output_tokens`；chat `max_completion_tokens` 与 `max_tokens` 并存时取前者（chat→a、chat→r 均同）。`thinking.budget_tokens` ↔ `reasoning.effort`（best-effort 近似）。effort→budget 阶梯覆盖全枚举并对齐真实客户端 budget 聚类（pi 1024/2048/8192/16384、opencode 16000、kimi 32000）：minimal=1024、low=2048、medium=8192、high=16384、xhigh=32000、max=顶格 max_tokens−1，none 不发声、未知非空值 clamp 到 high（16384）；随后钳制为 min（阶梯值, max_tokens−1)——Anthropic 要求 1024 ≤ budget_tokens < max_tokens，有效 max_tokens ≤ 1024 时 thinking 无法合法表达、不发声；r→a 与 chat→a 两个调用点均传入注入默认 4096 后的有效 max_tokens，chat→a 显式 `"max_completion_tokens":null`/`"max_tokens":null` 视为缺失。反向 budget→effort 阈值取阶梯值（≥32000 xhigh、≥16384 high、≥8192 medium、≥2048 low、>0 minimal，enabled 无 budget 归 medium），阶梯各档正反向互逆（未钳制时）。chat `reasoning_effort` ↔ responses `reasoning.effort`（chat→a 也映射到 `thinking`；**chat→r 同 a→r 一样恒带 `summary:"auto"`**，否则 codex 不回 reasoning summary）。r→chat 输出侧只写 `max_tokens`（兼容性最好）。**r→a 缺失 `max_output_tokens`（或为显式 null，codex 客户端常态）时注入与 chat→a 相同的默认值 4096**——anthropic 对缺 max_tokens 必 400。
- chat `response_format` ↔ responses `text.format`（`json_object` 直通；`json_schema` 拆装一层 `json_schema` 包装；**空包装（无 schema）丢弃 + convertWarn**——裸 `{"type":"json_schema"}` 上游必 400；嵌套 `type` 不覆盖判别式）；anthropic 无对应，r→a 与 chat→a 均丢弃 + `response_format_dropped` 诊断。
- `parallel_tool_calls` ↔ anthropic `disable_parallel_tool_use`（responses 四方向均映射；r→a 在 tool_choice 缺省时合成 `{type:auto}`，无 tools 或 `none` 时不合成）。
- r→a 与 chat→a 一样保证首消息为 user（input 以 function_call 开头时插入占位 user）。**空块守卫**：r→a 与 chat→a 跳过空 text part（Anthropic text block minLength 1），不产生空 blocks 数组/`content:null` 消息（len(blocks)>0 守卫）；r→a 的 function_call_output parts 数组在文本为空时不再产出前导空 text 块；summary 为空且无 encrypted_content 的 reasoning item 丢弃 + 告警（`reasoning_dropped`），不再合成空 thinking 块。
- r→chat 特有：连续 function_call 合并进**一条** assistant 消息（多 tool_calls）；**穿插在 function_call 与其 output 之间的 assistant 消息并入该 assistant tool-call 消息的 `content`（"\n\n" 连接）**，保证 tool_calls→tool 相邻性（严格上游拒绝不相邻的 tool 消息，Switchyard deferred-message 同款目标）；reasoning item 的文本附挂到**相邻 assistant 消息**的 `reasoning_content`（前向附到后续 assistant，尾部回溯附到前一条；DeepSeek 类上游要求带 tool_calls 的 assistant 消息必带 reasoning_content；无 assistant 时退化为独立消息）。**user/system 回合边界处 pending reasoning 立即回溯附挂到上一条 assistant（已有内容时 `\n\n` 追加），禁止跨 user 回合泄漏到下一轮 assistant；无可附挂的 assistant 时丢弃 + convertWarn**（cc-switch transform_codex_chat.rs:1012-1045）；system/developer 消息全部提到头部（保序，MiniMax 类上游拒绝 mid-thread system）；tools 为空（或全部被过滤）时丢弃 `tool_choice` 和 `parallel_tool_calls`（上游会拒绝引用不存在工具的参数，cc-switch #3557）。
- `stop`/`stop_sequences` 无 Responses 对应字段：→r 方向丢弃 + `convertWarn`。

## 流式映射（Responses 方向）

客户端 `stream` 是跨协议输出契约：成功响应若上游模式相反，proxy 在 commit 前把 SSE 聚合成目标协议 JSON，或把目标协议 JSON 合成为合法 SSE；转换/聚合失败返回 502。JSON 合成 chat SSE 时每个 chunk 必带 `created`（缺失回退合成时刻），usage 走独立空 `choices` chunk + `[DONE]` 前置——与流式转换器同形（`stream_mode.go` 的 chatJSONToSSE）。聚合（`aggregateResponsesSSE`）在终止 `response.completed`/`response.incomplete` 携带 status `failed`/`cancelled` 或非空 error 对象时 fail-closed（与流式转换器及非流式失败规则一致），不聚合出干净响应。相同协议透传不做模式改写，保持既有字节和首包行为。

Responses → {anthropic, chat}（`responsesSSETo*`，读 `response.*` 事件）：

- `response.created` → anthropic `message_start` / chat 首 chunk（`role:assistant`）。r→chat 的每个 chunk 必带 `created`（response.created/completed 的 `created_at` 优先，否则取流开始时刻，整条流恒定）与 `model`；非流式 chat.completion 同样把 `created_at` 映射为 `created`。
- `output_text.delta` → `text_delta` / `delta.content`。
- `function_call_arguments.delta` → anthropic `input_json_delta` / chat `delta.tool_calls[].function.arguments`（`output_item.added` 时发出 tool_use/tool_calls 块头）。无 delta、仅 done 帧带完整 arguments 时回退补发（done-only fallback）；同一 item 的重复 `output_item.added` 忽略不重置块。**done-only tool call 补建**：网关连 `output_item.added` 都省掉、只发 `output_item.done` 时，用 done 帧里的完整 item（name/call_id/arguments）补建整个 tool_use/tool_calls 块，不再整个丢弃（opencodex chat/outbound.ts 同款）。**delta 先于 added 到达**时按 `item_id`（缺省 `output_index`）缓冲，added/done 到达时回放，避免首段参数丢失、arguments JSON 损坏。`response.completed` 事件携带 `status:"failed"` 时按错误处理，不产出干净终态。
- `reasoning_summary_text.delta` → `thinking_delta` / `delta.reasoning_content`；reasoning item 的 `encrypted_content`（done 帧）→ `signature_delta`（无 summary 时整块 → `redacted_thinking`）。
- `response.completed` → `message_delta`(usage) + `message_stop` / chat finish chunk（只带 finish_reason）+ 独立空 `choices:[]` usage chunk + `[DONE]`（官方 include_usage 契约，a→chat 同形、无条件下发）；usage 取自 `response.usage`（含 cache/reasoning details，见 Usage 节）。completed 事件携带 `status:"failed"`/`"cancelled"` 或 error 非空时按错误处理，不产出干净终态（与非流式 fail-closed 对齐）。
- `response.incomplete` 读 `incomplete_details.reason`：`content_filter`→`refusal`/`content_filter`，其余→`max_tokens`/`length`；**usage 同样读取**（cc-switch completed/incomplete 统一取 usage——max_tokens 截断恰好最需要计费）。
- `response.refusal.delta` → `text_delta` / `delta.content`（refusal 正文是真实内容；stop 语义由 finish/stop_reason 携带，与 `internal/protocol/convert.go` 方向 refusal→text 对齐）；非流式 `{type:"refusal"}` content part 同样转 text。**chat→r 反向保留 refusal**：非流式空 content + 非空 `refusal` 的 message 产出带 `{type:"refusal", refusal}` part 的 output message item；流式 `delta.refusal` 打开 refusal content part，流式发出 `response.refusal.delta`/`.done` 与 part 键 content_part 帧，不塌缩为正文 text。
- 上游 SSE 必须出现协议终止信号：Responses 为 `response.completed`/`response.incomplete`/`response.failed`，Anthropic 为 `message_stop`（仅带 stop_reason 的 `message_delta` 在 EOF 时**不**兜底——终态判定严格 fail-closed；方言 `data: [DONE]` 同为显式终止符——干净终态、合成 finish（若 `message_delta` 未发），其后帧不再扫描处理），Chat 为 `[DONE]` 或非空 `finish_reason`。无终止信号 EOF、scanner 错误或未闭合的 function arguments 一律 fail-closed：Anthropic 客户端收到 `error`，Chat 客户端收到 error chunk，Responses 客户端收到 `response.failed`；不得合成 `message_stop`/`[DONE]`/`response.completed`。a→chat 方向同此：scanner 错误/EOF 前终止/上游 error event 只产出 error chunk，不再补发 usage chunk 与 `data: [DONE]`；finish chunk 之后的 content/tool 帧被 post-terminal guard 抑制（与其他方向一致）。
- **同协议透传同样 fail-closed**（`internal/protocol/stream_terminal_watch.go`，executor 在 passthrough 流式路径包裹 `TerminalWatcher`）：上游字节原样转发，影子扫描帧边界追踪同一组终止信号——判定先看 payload 自带 `type`，缺失时回退到帧的 `event:` 行（OpenRouter 系 chat 方言 `event: error` + `{message}` 载荷、仅命名在 event 行上的 message_stop/response.failed 都算终态，与转换器的 dispatch 回退一致）；流已开始（至少一个 `data:` 行）却在终止信号前 EOF/读错时，向客户端追加协议原生错误终态——Anthropic `event: error`（`upstream stream ended before message_stop`）、Chat error chunk（`upstream stream ended without a terminal finish_reason`，不带 `[DONE]`）、Responses `response.failed`（`upstream stream ended before a terminal response event`）。追加的终态必须从自己的行、自己的事件开始（`TerminalWatcher.synthSeparator`）：上游可能停在任意字节——最后一行没有换行，或帧已开却没有空行收尾——合成前先补上恰好这么多的分隔符：残行一个 `\n`；该残行是 `data:`/`event:` 行、或帧仍开着，再一个 `\n`。上游字节本身不动，干净帧边界上不补任何字节（没有这两类分隔符时，终态会粘在残行后面成同一行，SSE 解析器看不到 `data:` 事件，客户端等价于裸 EOF）。文案是客户端契约：agent 客户端（pi）按错误文案正则判定可重试，这些措辞命中其模式表。**有意不做**（决策 43）：同协议透传此前是裸字节转发，上游中途弃流时客户端只看到裸 EOF（严格客户端硬错、宽容客户端把半截输出当完整答案），所以同协议同样 fail-closed；但绝不合成 `message_stop`/`finish_reason:"stop"`/`[DONE]`/`response.completed` 这类成功终态——对 agent 客户端那是静默数据丢失（半截回复被当正常完成，不触发重试）；改合成文案必须保住上述三类子串。两个例外：上游自带错误终态（error event / error chunk / `response.failed`）不重复合成；Anthropic 裸 `message_stop`（kimi 方言，无 stop_reason）对客户端可接受、不合成——响应缓存移除后没有任何消费方再区分「完整成功序列」与裸 `message_stop`。**空 body 同样合成**（2026-12-04，12-03 日检，决策 72）：此前刻意不合成、只保留 executor 的零字节 200 失败路径，客户端拿到的是「200 + 空 body」——响应头已提交、无法 failover（failover 只在拿到响应头之前），对宽容的客户端等于一次没有任何 chunk 的成功应答。现状：上游回了 200 流式响应头却在首个 `data:` 行前结束（干净 EOF、读错、只有注释行、首个 data 行只到一半）时，只要调用方还连着（`WatchStreamTerminal` 的 `deliverable` 谓词＝请求 ctx 未结束）就追加同一协议原生错误终态；调用方已离开（取消、断连、服务端强关）的流不合成、字节保持为空——终帧无人可交付，交换保持客户端看到的样子。已开始的流不看谓词、照旧合成。**取舍**：未开始的流三种成因（干净 EOF、读错、调度超时）一并补——「都补还是只补读错」未获答复，按推荐项取了前者，想收窄只需在 `deliverable` 之外再加成因条件。**不在本条内**（用户 2026-12-08 裁定当前不处理）：提交后 failover——首个 data 行到达前先缓冲、不立即提交响应头就能换目标重试，代价是每个流式请求的首字节都晚到；跨协议转换流的同类零字节应答见下文「提交后流中止的归因日志」。锁定测试 `internal/protocol/stream_terminal_watch_test.go`（`TestTerminalWatcher_EmptyStreamSynthesizesTerminal` 三协议 × 四形态、`TestTerminalWatcher_NeverStartedTerminalIsDeliverableGated`）。watcher 另暴露 `SawData()` 与 `UpstreamBytes()`：归因行据前者写「先于首个 data 行」，executor 与 effects 链据后者把代理终帧与上游首 token 分开——模型锁照记（零字节按上游字节计）、TTFT 不采样（见下条）、route_policy 的 `empty_ok` 坏运行照记（`targetexec.Result.EmptyUpstreamBody`，见 `request-routing.md`「会话内升级」）。**凡按「客户端字节」判断应答内容的谓词，都要把代理合成字节排除在外**：终帧经 effects 链写向客户端，这种应答的客户端字节数不再是 0。扫描器执行与转换器相同的 8 MiB 单行上限：超限行禁用本流的终态判定（字节照转、不再合成——无法证明终态缺失）。watcher 位于 effects 链之下：request log / usage 看到含合成终态的完整客户端字节。合成载荷用 struct 序列化（sonic 不排序 map key，字节必须稳定）。**成本形态**（watcher 影子扫描每条同协议流的每个 chunk）：行以 pend 子切片分类、立刻拷进复用的 payload/event 缓冲，pend 每次扫描后把残行搬回底层数组开头复用——无逐行/逐帧分配；只有可能改变判定的帧才解码：openai 帧需含（ASCII 大小写不敏感的）`error` 键，或值不为 `null` 字面量的 `finish_reason` 键（delta chunk 一律是 `"finish_reason":null`），anthropic 帧需在值里出现 `message_stop`/`error` 或 event 行就是二者之一，任何含 `\u` 转义的帧都照常解码——帧解码（sonic）按 ASCII 大小写不敏感匹配键并解码转义，预筛只跳过在该匹配规则下不可能改变判定的帧，判定与逐帧解码逐值一致；responses 分支要从首个快照记住 response.id，仍逐帧解码。
- **提交后流中止的归因日志**：流式应答收尾时恰好落一类行，serve.log 不得对流中止静默；逐类的行文、判据、进程关闭强关的报名与锁定测试见下文[「提交后流中止的归因日志」](#提交后流中止的归因日志)。
方言兼容（真实流量录制发现）：

- r→{a,chat} 的 SSE reader 在无 `event:` 行时回退用 payload 的 `type` 分派（OpenRouter 系网关如 aqp 的 `/responses` 完全不发 event 行；缺失时整流内容会被静默丢弃）。
- `response.reasoning_text.delta`（OpenRouter 方言，reasoning 走 content part 而非 summary）与 `reasoning_summary_text.delta` 同等处理。
- chat 源的 reasoning 方言按 cc-switch codex_chat_common 的穷举顺序提取（非流式 message 与流式 delta 同一 `chatReasoningText`）：`reasoning_content` > `reasoning`（字符串，或 `{content,text,summary}` 对象）> `reasoning_details`（OpenRouter 系数组/对象，取各项 text/content/summary，`\n\n` 连接；encrypted 项自然跳过）。
- **内联 `<think>…</think>` 拆分（chat→r，MiniMax 类上游把 thinking 内联在 content）**：只拆**前导**块（前导空白容忍）——非流式拆成 reasoning item + 去掉 think 块的正文；流式用 detecting/reasoning/text 三态缓冲逐 chunk 判定（标签可跨 chunk），未闭合的前导块整段按 reasoning 收尾；正文中间的 `<think>` 永远原样保留（cc-switch split_leading_think_block / streaming 同款）。
- r→chat 请求侧 `reasoning.context`（codex 发 `"all_turns"`）无 chat 对应：丢弃 + convertWarn。

{anthropic, chat} → Responses（`*ToResponsesSSE`，合成 `response.*`）：

- `message_start`/首 chunk → `response.created`；content 块增量组装回 `output_item.added` + 对应 `*.delta` + `output_item.done`（added/done 按 item id + type 严格配对；从未发过 added 的空 text/thinking 块不发任何 done 帧）。**`output_item.done` 帧与 `response.completed.output` 携带完整 item**（message 带 content、function_call 带 name/call_id/arguments、reasoning 带 summary/encrypted_content、custom_tool_call 带 input，对齐真实上游 framing，cc-switch streaming_codex_chat 同款）。**content_part.added/done、output_text.delta/done、reasoning_summary_text.delta/done 帧均带 `item_id`**；reasoning_summary_part.added/done 携带 `part:{type:"summary_text",text}` + `summary_index`（规范形态，不再塞整个 item）；`reasoning_summary_text.done` 带完整累计文本，r→{a,chat} 消费者识别 `response.reasoning_summary_text.done`。
- 合成 item id：`msg_item_<idx>` / `fc_item_<idx>` / `rs_item_<idx>`。chat 侧 tool_call 的 `output_item.added` 延迟到 name 已知才发（空 name 是协议违规），且按连续 output_index 释放（前面的匿名 call 不跳过）；id/name 后到的碎片不覆盖已有 identity。
- `message_stop`/finish → `response.completed`（带 usage）；status 为 `incomplete` 时事件名为 `response.incomplete` 并带 `incomplete_details.reason`（`max_tokens`/`length`/`model_context_window_exceeded`→`max_output_tokens`，`refusal`/`content_filter`→`content_filter`）。**每个合成帧带递增 `sequence_number`（从 0 开始每帧 +1，对齐真实上游 framing；JSON→SSE 桥 `responsesJSONToSSE` 同样逐帧打号）。** **合成的 completed/incomplete 快照带 `created_at`（Unix 秒整数，Responses 线上契约；JSON→SSE 桥在构建 `response.created` 前回填，created 与 completed 快照同值）**——严格 SDK 解析必填。**非流式合成 Responses 对象同等级补齐规范必填键**（`responsesRequiredKeys`：`created_at`、`"error":null`、`"incomplete_details":null`（无 reason 时）、`"tools":[]`、`"tool_choice":"auto"`、`"parallel_tool_calls":false`、`"metadata":{}`），合成 output item 带流式同款 `msg_item_<n>`/`rs_item_<n>`/`fc_item_<n>` id，output_text part 恒带 `"annotations"`（无引用时为空数组）。JSON→SSE 桥的 content_part/output_text 帧带 `item_id`，reasoning summary 帧用规范形态（summary_part.added/done 带 `part` + `item_id` + `summary_index`，summary_text.delta 配对带全文的 .done）；anthropic JSON→SSE 桥在源 JSON 无 usage 时省略 message_delta 的 usage 键（不发 `"usage":null`）。
- anthropic `redacted_thinking` 块 → 仅含 `encrypted_content` 的 reasoning item。
- 上游 error event / chat error chunk → `response.failed`，绝不合成干净的 `response.completed`；chat 源流显式 `event: error` 行同样判错（payload 无 error 键时从 message/detail 提取，cc-switch extract_chat_sse_error）。

### 提交后流中止的归因日志

`internal/targetexec/executor.go`，只读 watcher 的 `Synthesized()` / `UpstreamErrorTerminal()` / `TerminalSeen()` / `UpstreamErrorEvidence()`：流式应答收尾时恰好落一类行（同协议透传与跨协议转换流同），serve.log 不得对流中止静默。下表是全部行的速查，行文只在这里定义一次；`<cause>`、`<摘录>`、`<读错误>`、`<backend>→<client>` 是占位，**未开始的流**（首个 SSE data 行到达前就结束）把行文里的 `terminal sequence` 换成 `first data line`。判据、时序与例外见其后各条。

| 类 | 情形 | 级别 | serve.log 行 |
|---|---|---|---|
| ⑤ | 对端停止读取（连接未断、不再消费应答；拷贝以 `streamWriteStalled` 结束） | Warn | `client stopped reading — a client write blocked past the upstream timeout; stream abandoned; not an upstream fault` |
| ① | 合成了终态但未送达：服务端自己关闭了连接 | Warn | `server closed the client connection mid-stream — synthesized terminal not delivered; not an upstream fault (<cause>)` |
| ① | 合成了终态但未送达：对端已消失 | Info | `client disconnected mid-stream — synthesized terminal not delivered; not an upstream fault` |
| ① | 合成了终态并送达：调度超时 | Warn | `scheduling timeout ended the stream before its terminal sequence — synthesized terminal delivered` |
| ① | 合成了终态并送达：其余成因（上游先于终止信号结束） | Warn | `upstream stream ended before its terminal sequence — synthesized a protocol-native error terminal for the client (delivered) (<读错误>)`——干净 EOF 时没有 `(<读错误>)` 子句 |
| ② | 上游自带错误终态，经透传原样转发 | Warn | `upstream error terminal ended the stream — forwarded to the client as-is, nothing synthesized: <摘录>` |
| ③ | 对端先于上游终态消失，什么都没合成：服务端自己关闭了连接 | Warn | `server closed the client connection mid-stream before its terminal — nothing synthesized; not an upstream fault (<cause>)` |
| ③ | 对端先于上游终态消失，什么都没合成：对端断连 | Info | `client disconnected mid-stream before its terminal — nothing synthesized; not an upstream fault` |
| 末分支 | watcher 因超 8 MiB 单行放弃判定（`gaveUp`）：调度超时 | Warn | `scheduling timeout ended the stream before its terminal — nothing synthesized` |
| 末分支 | watcher 因超 8 MiB 单行放弃判定（`gaveUp`）：上游读失败 | Warn | `upstream stream read failed before its terminal — nothing synthesized (<读错误>)` |
| ④ | 转换流的错误终态未送达：服务端自己关闭了连接 | Warn | `server closed the client connection mid-stream — converted error terminal not delivered; not an upstream fault (<cause>)` |
| ④ | 转换流的错误终态未送达：对端已消失 | Info | `client disconnected mid-stream — converted error terminal not delivered; not an upstream fault` |
| ④ | 转换流的错误终态已送达：调度超时 | Warn | `scheduling timeout ended the converted stream — error terminal delivered` |
| ④ | 转换流的错误终态已送达：其余成因 | Warn | `converted stream (<backend>→<client>) ended with an error terminal — delivered to the client: <摘录> (<读错误>)`——干净 EOF 或上游自带错误事件时没有 `(<读错误>)` 子句 |

**判定顺序**：⑤先于①–④——循环被卡在写里时 reader goroutine 是空闲的，watcher 没观察到任何上游结束，①–④ 都不适用。非流式应答没有 watcher，同样落⑤的行。

- **① watcher 合成了终态**（上游先于终止信号结束）：按成因四选一——服务端自己关闭了连接（请求 ctx 以显式 cause 结束，判据见下文「进程关闭强关自己报名」）落 Warn 行；对端已消失（拷贝以 `streamClientGone` 结束或请求 ctx 以裸 `context.Canceled` 取消）落 Info 行；调度超时打 Warn（终态已送达）；否则落「其余成因」的 Warn 行。
  - **`<读错误>`**（2026-12-10，12-09 日检）是结束拷贝的上游 body 读错误，写成 `upstream read error: …`：连接被断是 `unexpected EOF`，HTTP/2 流被重置是 `stream error …`，上游只是把 body 收尾了则是干净的 EOF——这时**没有**这个子句，行文与此前逐字相同。转换流会先由 converter 合成错误终态、再返回干净 EOF，因此 `sseConverterCore` 在 `scanError` 保存底层 scanner error，经 `convertedStreamBody.ReadError` 交给 executor；per-request 归因行与透传流一样携带它。单行有界（≤200 字节、切点回退到 rune 边界、控制字符折为空格/删除，同 `<摘录>`）。调度超时的那行不带它（成因已写在行首）。此前拷贝循环（`flushCopy` / `flushCopyHeartbeat`）把读错误归类成 `streamUpstreamErr` 后就丢弃：12-09 有 274 条已提交的 aqp 流被上游在终态前掐断（大多同一刻成批），serve.log 只有「ended before its terminal sequence」，分不清是连接被断、流被重置还是上游自己收尾。
- **② 上游自带错误终态**（error event / error chunk / response.failed，经透传原样转发）：`<摘录>` 是该错误帧 data 载荷的单行有界片段（≤200 字节、切点回退到 rune 边界、控制字符折为空格/删除）；request log 把这条应答落成普通 status 200（usage 帧未到时 token 记 0），此行是 serve.log 里唯一的失败证据。
- **③ 对端先于上游终态消失**：watcher 只上报它**观察到**的上游结束（EOF/读错），拷贝循环因写失败先行退出时 `Synthesized()` 为 false、①不会触发；请求 ctx 以显式 cause 结束时同一位置落「服务端自己关闭了连接」的 Warn 行，否则落 Info 行。有意不合成（决策 43）：此时上游并未结束，补合成要在拷贝循环退出后再排空录制链，收益仅是给一条无人接收的流补终帧。
  - 写失败的时序：连接对端消失后首个小写入仍落进响应 bufio 并成功返回、`Flush` 静默失败、下一次写入才返回粘滞错误——上游缓冲数据先于 ctx 取消抵达 Read 即走此路径（批量断连与 drain deadline 强关的常态）。
  - 上游**已送达**终态（`TerminalSeen()`：可接受终态或上游错误终态）之后的写失败只丢尾部字节，不算中途终止、不打行。
  - **首字节前中止**（2026-12-03）：上游已回 200 `text/event-stream` 响应头、却在首个 SSE data 行到达前结束——客户端超时/断开、服务端 drain 强关、调度超时，或上游读错。此时 `sawData` 为 false，取消的 Read 返回 `streamUpstreamErr`；③的判据是「拷贝以 `streamClientGone` 结束**或**请求 ctx 已结束」且未见终态；`dto.Streamed` 要求本应答至少向客户端写出过一个字节（`timedWriter.hasFirstByte`）——没有首字节的应答 `TTFTMilliseconds = 0`、不进 `first_byte_count`、不进调度质量分；请求与时长照常计入。
  - **调用方仍连着的空 200 也 fail-closed**（2026-12-04，决策 72）：请求 ctx 未结束时未开始的流同样合成（规则见「同协议透传同样 fail-closed」），①的归因行把这种流**点名**——即表注的 `first data line` 变体（已开始的流仍是 `… before its terminal sequence …`）；调用方已离开的未开始流不合成，照旧走③的 Info 行。
  - 「末分支」的两行 `… — nothing synthesized` 只在 watcher 因超 8 MiB 单行放弃判定（`gaveUp`）时才会出现。
  - 干净 EOF 的空 200 照旧另打模型锁行 `200 with zero-byte body — model locked post-commit; next request fails over`——零字节按上游字节计（watcher 的 `UpstreamBytes`），代理合成的终帧不算应答内容。
  - **TTFT 的首字节是上游字节**：合成终帧是代理写的，`AttemptDTO.UpstreamBodyStarted`（watcher 的 `UpstreamBytes() > 0`）为 false 时 executor 不取 TTFT、`Streamed` 为 false，`CaptureResponse` 的请求日志 `ttft_ms` 同门——否则交付出去的终帧自己成了一个几毫秒的假首 token。
  - 跨协议转换流不在此列：转换器自己补终帧，`UpstreamBodyStarted` 只在透传路径设置，同类零字节应答在那条路径上仍按转换器终帧记 TTFT、干净空 200 也不锁模型（12-03 日检探针核实；当日无实例，待裁决）。
- **④ 跨协议转换流**（例如 openai 客户端读 anthropic 上游）：转换器自行 fail-closed 追加客户端协议的错误终态，executor 在转换器之上再包一层**只观察**的 watcher（`protocol.ObserveStreamTerminal`——同一影子扫描器，`observe` 模式下 `finish` 永不合成、字节零改动），按同一组访问器归类，成因与①同样四选一（服务端自己关闭了连接、对端已消失、调度超时、其余成因）；`<摘录>` 是转换器错误终态的 data 载荷，同一 200 字节有界规则。
  - 上游读失败（`unexpected EOF`/读超时）与上游自带 error 事件都被转换器折成同一类错误终态，本行只归到「错误终态」这一类；二者的区别在行内摘录——上游读失败是转换器的固定文案（`upstream stream terminated unexpectedly`），上游自带 error 事件带上游原文——底层 scanner 错误类别另由转换器 `convertWarn` 按进程去重记录（每种消息每进程一行），逐事件归因以本行（④）为准。
  - ③对转换流同样适用（keepalive 心跳写失败时 `source.Close()` 解停驻留的 Read，转换器的错误终态留在其缓冲里、未经过 watcher）。
- **⑤ 对端停止读取**（连接未断、不再消费应答；拷贝以 `streamWriteStalled` 结束）：客户端写受本请求 `upstream_timeout` 截止时刻加尾宽限约束（规则见 `routing-and-failure.md`「客户端写入上限」），阻塞跨过该时刻的写以 deadline 错误失败，落⑤的 Warn 行。

**进程关闭强关自己报名**（2026-11-30，11-29 日检，决策 63）：net/http 对「对端离开」与「服务端自己关闭连接」都只用裸 `context.Canceled` 取消请求 ctx，executor 默认分不出——此前重启强关的在途流一律被写成 `client disconnected mid-stream`，与真正的客户端批量取消无法区分。

- `internal/cli/serve` 的 transport gate（`TransportHandlerGate`）给每个已接纳请求派生 `context.WithCancelCause` 子 ctx，drain deadline 超时强关（`CancelInFlight(errShutdownDrainForcedClose)`，先于 `Server.Close`）与 Serve 自身失败后的 teardown 关闭两条路径都先以显式 cause 取消在途请求 ctx，`context.Cause` 沿派生链传到 executor（`targetexec.ServerCloseCause`：ctx 已结束，且 cause 既不是 `context.Canceled` 也不是 `context.DeadlineExceeded`）。
- 显式 cause ⇒ ①③④ 的同一位置改打 Warn `server closed the client connection mid-stream … (<cause>)`，cause 文案由 gate 拥有、均以 `shutdown:` 开头（`shutdown: HTTP drain deadline exceeded, connection force-closed` / `shutdown: server closed, connection force-closed`）。措辞是 `server closed the client connection (<cause>)` 而不是写死 `shutdown`：「为什么关闭」由 gate 的 cause 文案拥有，将来别的服务端关闭方不会被误标成关停；裸 cause（对端断连）照旧打 Info `client disconnected …`；请求 ctx 上的 deadline 是超时不是断连，保持调用方 deadline 的旧归因（仍是 `client disconnected`）。
- 编排结果不变：连接无论由谁关闭都是 `OutcomeClientGone`、不 failover、不计熔断，只有归因措辞不同——强关的在途流本来就救不回来。
- **提交前**（上游尚未应答）被服务端强关的请求打 Warn `server closed the client connection before the upstream answered — attempt abandoned without a verdict (<cause>)`（此前完全无痕：无归因行、无 request log 行），对端离开照旧不打行。
- **约定而非共享符号**：`cli/serve` 的直接依赖被 archtest 闭合契约钉在 `config`/`logx`，生产方与消费方无法共享 sentinel，契约是「非 stdlib 默认 cause ⇒ 服务端关闭」；`internal/cli/serve/shutdown_inflight_test.go` 用真实连接钉住前提（对端断连经 gate 仍是裸 `context.Canceled`）——Go 升级若改了 net/http 的 cause 会先在测试里红。
- 门禁行 `[shutdown] HTTP drain exceeded … (in-flight handlers: N)` 保留：N 是 deadline 时刻的在途 handler 数（含非流式在途请求与 `/api/events` 订阅），仍是重启影响面的上界，不等于被截断的流数；关停顺序见 `runtime-state.md`「HTTP transport 关闭」。

**被调用方 ctx 终止的 failover 链落一行收口**（2026-12-01，11-30 日检，决策 64）：腿失败会打 `target N (…) failed (status <code>); trying next` 并写 attempt 行，之后调用方离开（对端断开或服务端强关）时链以 `OutcomeClientGone` 终止——无终态行、最后一腿留作未应答请求的独立行、live 事件 499；没有收口行时 serve.log 里这条链的最后一句是 `trying next`，后面既没有 commit 行也没有失败行，日检只能靠索引里「有腿无已提交行」反推。`forward.noteAbandonedChain` 在链已写过腿时落一行 `failover abandoned after N failed hop(s)`，N 是**该请求跨 pass 写下的腿数**（`serveState.legs`），归因沿用决策 63 的 cause 约定（对端离开 Info；没有 executor 行的站点上的服务端关闭 Warn；hop 已执行的服务端关闭已有 executor 自己的行，不重复）。

- 没有任何 hop 失败就离开的调用方照旧不打行——没有打开的叙事需要收口，扇出型客户端的日常取消量级很大。
- 终止点共四处：serveOnce 的两个出口（循环顶部守卫、executor 结果）与 forward 的两处等待中止（冷却等待、并发等位等待），四处读同一个请求级计数 `serveState.legs`。serveOnce 的两个出口统一成「置位 → 收口 → break」同一形状，由 archtest `TestServeOnceClosesEveryAbandonedChain` 钉住——单个 pass 内循环顶部那个窗口只有微秒宽，行为测试驱动不到；跨 pass 的形状则可以（调用方在失败 pass 之后、下一 pass 排链之前离开，`failover_abandoned_multipass_test.go` 两个出口各一条）。**腿数必须跨 pass**（2026-12-10，12-09 日检）：此前 serveOnce 的两个出口只数本 pass 的腿、两处等待中止才数跨 pass 的总数，于是腿全部写在早先 pass 里的链在后续 pass 被终止时一行都不打——12-09 07:28:00，76 个在途的 aqp 请求在 2 毫秒内一起 `unexpected EOF`，11 条链随后应答，另外 65 条只剩一腿、没有终态行：65 个只有腿的请求、0 行收口，serve.log 里 65 条链都停在 `trying next`（两处等待中止当时就按跨 pass 计数、会打行，所以这 65 条只能是从 serveOnce 的两个出口离开的）。
- 不写 request-log 行：未应答请求「保留最新一腿独立成行」的查询契约不变，变的只有运行日志。

**锁定测试**：

- `internal/targetexec/executor_stream_abort_test.go`（`closedPeerWriter` 复刻 bufio 粘滞写失败、`flowingBody` 复刻数据先到的时序，普通与 keepalive 两条拷贝路径；`TestExecutorZeroByteStreamAbortedBeforeFirstByte` 钉住首字节前中止的五类归因——断连/服务端强关不合成，调度超时/上游读错/干净空 200 交付终态且零 TTFT）。
- `internal/app/forward_first_byte_test.go` 的 `TestForward_ZeroByteStreamDoesNotRecordFirstByteOrQualitySample` 与 `internal/app/forward_zero_byte_terminal_test.go` 的 `TestForward_ZeroByteStreamDeliversErrorTerminal`（转发管线端到端：调用方已离开 vs 仍连着）与 `TestForward_ZeroByteStreamCountsAsEmptyOKBadRun`（`empty_ok` 按上游字节计）。
- `internal/targetexec/executor_client_stall_test.go`（⑤：`stalledPeerWriter` 复刻 deadline 粘滞写失败的归因，`testsyn.SilentPeerListener` 下六种阻塞位置的端到端返回/归因）。
- `internal/targetexec/executor_converted_stream_abort_test.go`（转换流上游断连 / 客户端取消 / keepalive 取消 / 调度超时 / 完整对照；上游断连的 per-request 行必须带 `upstream read error: unexpected EOF`）。
- `internal/targetexec/executor_stream_cancel_test.go`、`internal/targetexec/executor_server_close_test.go`（进程关闭强关：①③④ 含 keepalive 拷贝路径、提交前，以及调用方 deadline 与对端离开两个对照）。
- `internal/targetexec/executor_stream_read_error_test.go`（`<读错误>`：`TestExecutorStreamCutLogsTheUpstreamReadError`——出数据后连接被断、HTTP/2 流被重置、未出数据、watcher 放弃判定四类都带上读错误，干净 EOF 的对照行逐字不变；`TestReadErrorTextIsOneBoundedLine`、`TestFlushCopyHeartbeatReturnsTheReadError`）。
- `internal/cli/serve/shutdown_inflight_test.go`（gate 两条关闭路径的 cause、StopAccepting 不取消在途、对端断连保持默认 cause）。
- `internal/protocol/stream_terminal_watch_test.go`（`TestTerminalWatcher_SynthesizedTerminalStartsOnItsOwnLine`：合成终态自成一行、一事件）与 `internal/app/stream_terminal_test.go`（`TestForward_ChatPassthroughTruncationAfterUnterminatedLineKeepsErrorChunkFramed`：同协议透传截断端到端）与 `internal/forward/failover_abandoned_test.go`、`internal/forward/failover_abandoned_wait_test.go`（决策 64 的收口行：四类终止点 × 两类 cause）与 `internal/forward/failover_abandoned_multipass_test.go`（腿写在早先 pass、调用方在后续 pass 离开：serveOnce 两个出口各收口一行且计数跨 pass，服务端强关不重复打行）。
- `internal/protocol/stream_terminal_watch_evidence_test.go`（三协议判定访问器 + 摘录边界）、`internal/protocol/stream_terminal_observe_test.go`（只观察 watcher 三协议只报告不追加）。
## 请求映射（anthropic ↔ openai-chat，既有不变）

- `tools` / `tool_choice` 双向映射，`any ↔ required`。
- assistant `tool_use` ↔ OpenAI `tool_calls`，arguments 使用 JSON 字符串。
- `stop_sequences` ↔ `stop`（数组）；chat 的单字符串 `stop`（OpenAI 合法形态）
  包装为单元素数组，不再被静默丢弃；chat→r 方向字符串形态同样计入丢弃告警。
- user `tool_result` 转成独立 `role: tool`，其余 text/image 聚合回 user。
- 连续 tool 消息合并到同一 user turn。
- Anthropic role 必须交替；首消息不是 user 时插入占位。
- image ↔ `image_url` data URL；chat→a 方向 data URI 只认 `;base64,` 形态（media_type 取 `;base64,` 前的**裸 MIME**，charset 等参数截断），非 base64 的 percent-encoded data URI 丢弃 + `convertWarn`（无 Anthropic 等价 source 形态）。
- `parallel_tool_calls` ↔ `disable_parallel_tool_use`。
- `tool_choice=none` 不携带 disable_parallel_tool_use。
- chat `max_completion_tokens` 优先于 `max_tokens`；`reasoning_effort` → `thinking`（best-effort budget 阶梯，与 responses 方向共用）。
- 单 part 消息仅当该 part 是 text 时才简化为字符串；单个 image part（无 `text` 键）保留数组，否则 content 坍缩为 nil 静默丢图（user/assistant 两分支同规则，cc-switch 同款）。
- chat→a 的 system/tool 消息 content 为 parts 数组时抽取 text part（块间 "\n" 连接），content 缺失 → 空串（绝不产生字面量 `"null"`）；多条 system 消息以 "\n" 拼接。a→chat 的 system 多文本块同样以 "\n" 连接。
- 响应 refusal：content part `{"type":"refusal","refusal":...}` 与 message 级 `refusal` 字段（含流式 `delta.refusal`）映射为 text block（cc-switch 同款）；stop/finish 语义映射已有。
- 非流式 chat 响应 `choices` 为空按上游失败处理（转换报错 fail-closed，对齐决策 1「空 200 视为模型失败」，见 `docs/architecture/routing-and-failure.md`「模型级失败」），不再合成 `content:[]` + `end_turn` 的合法空消息；**有 choices 但无任何 content/refusal/tool_calls 时合成单个空 text 块**（空 content 数组不是合法 anthropic 消息，与 r→a 同款）。
- 跨协议 HTTP 4xx 不进入成功响应转换器：`convertErrorResponse` 保留 status、message、code/param 与 request_id，并翻译为客户端错误 envelope；无 `error` 键的裸 `{"type":"error",...}` 信封按顶层字段转换（字面 `"error"` 不当错误类型，回退 status 推导）；FastAPI 风格 `{"detail":...}`（codex/ChatGPT 后端）按 detail 作为 message 转换。**无法解析或无法识别的错误体绝不使转换失败**：合成为携带截断原文（≤500 rune）或 status 兜底文案的目标协议 envelope——失败关闭会把可转述的 400 升级成掩盖上游诊断的 "response conversion failed" 502。Responses 非流式 `status:"failed"|"cancelled"` 即使缺少 `error` 对象也必须转换失败，不得合成空成功响应。
- 响应 `reasoning_content` ↔ thinking block（非流式置于 text 前；流式 `thinking_delta` 独立 block 生命周期；多个 thinking 块合并为 reasoning_content 时以 `\n\n` 分隔）。stop 语义：`content_filter ↔ refusal`；`pause_turn`→`stop`（best-effort）。a→chat 非流式合成 chat.completion 带 `created`（Unix 秒）；chat→a 合成响应恒带 `"stop_sequence"` 键（无则 null，与流式路径一致）。

## 流式映射（anthropic ↔ openai-chat，既有不变）

OpenAI → Anthropic：

- 为每个 OpenAI index 分配 block index；
- `input_json_delta` 原样传递；
- 并行工具调用交错时整块缓冲，按顺序完整结束；
- finish 延迟到 trailing usage；
- error chunk 转成 Anthropic error event。

Anthropic → OpenAI：

- 只有当前 block 是 `tool_use` 时才发送 tool argument delta；
- 空 arguments 补 `{}`；
- finished gate 防止重复 finish；每个 chunk 带 `created`（流开始时刻，整条流恒定）与 `model`；finish chunk 只带 finish_reason，usage 独立成空 `choices:[]` chunk 紧随其后（include_usage 契约），再发 `data: [DONE]`；finish 后的 content/tool 帧被 post-terminal guard 抑制；
- error event 转成 OpenAI error chunk，其后不补 usage chunk / `[DONE]`（fail-closed，与 r→chat 一致）。

## Tool ID

OpenAI/Responses → Anthropic 的 tool use id 必须满足 `^[a-zA-Z0-9_-]+$`（r→a 的 call_id 是自由形态如 `call.a`，请求、非流式响应与流式三路径共用同一清洗语义）。同一调用内 tool_use/tool_result 使用 per-conversion memo 保持成对映射；纯函数映射必须确定性。**同一请求内两个不同原始 id 清洗后碰撞**（如 `call.a` 与 `call_a` 都得 `call_a`）时，按出现顺序加 `_2`/`_3` 后缀去重，保持 use/result 配对（Switchyard FNV-1a 后缀解决同一问题）。**无 id 的 tool_call 不共享占位符**：每次出现分配新的 `toolu_empty_N`，无 id 的 tool_result 按出现顺序与这些占位符位置配对（chat→a 与 r→a 同规则）。

可选字段（call_id/name/arguments/model/id/stop_reason 等）缺失时**绝不产生字面量 `"null"`**——取值统一用 `strOpt`/`strKey`（`strOf(nil)` 会渲染成 `"null"` 字符串并击穿 `firstNonEmpty` 回退）。缺失时的具体行为：function_call `arguments` 缺省 `"{}"`（空串会让下游 `JSON.parse("")` 失败；r→chat 非流式响应路径同样遵守，不再渲染字面 `"null"`）；chat→r 请求里 `name` 缺失时按 `call_id` 从同请求较前项回填（replace-style 客户端只回传 id）并 `convertWarn`；流式合成缺失 tool id 时回退到合成的 item id（`fc_item_<idx>`）。

## Usage

- Anthropic → OpenAI 请求注入 `stream_options.include_usage`；r→chat 的流式请求同样注入（kimi/MiniMax 类上游否则流式 usage 全 0）。下发侧遵守同一契约：finish chunk 只带 finish_reason，usage 独立成空 `choices:[]` chunk 紧随其后，然后 `data: [DONE]`（a→chat、r→chat 同形，干净流上无条件下发）。
- OpenAI → Anthropic：`input = prompt − cached − cache_creation`，clamp 到非负，并设置 cache read/creation。cache_creation 识别直传 `cache_creation_input_tokens` 与 `prompt_tokens_details.cache_write_tokens` 两种拼写（直传优先），cache write 必须从 input 双减，否则在 input 与 cache 桶重复计数。流式路径同语义。
- Anthropic → OpenAI：prompt 包含 input、cache read、cache creation，并输出 `prompt_tokens_details.cached_tokens`。
- Responses 方向同一约定（OpenAI inclusive）：a→r 的 `input_tokens` = input + cache_read + cache_creation，`cache_read` → `input_tokens_details.cached_tokens`；r→a 反向拆分（clamp 非负）——cache write 同样双减：r→a 识别直传 `cache_creation_input_tokens`（优先）与 `input_tokens_details.cache_write_tokens`（兜底），产出 `cache_creation_input_tokens`，`input = input − cached − cache_write`，流式路径同语义；chat↔r 双向透传 `cached_tokens`（`prompt_tokens_details`↔`input_tokens_details`）和 `reasoning_tokens`（`completion_tokens_details`↔`output_tokens_details`）。流式路径同语义（a→r 从 `message_start`/`message_delta` usage 按字段存在性累计，不用缺省值覆盖）。
- 流式 stats 计数器（`internal/observe/counters` 的 `UsageScanner`，stats store 的 CacheRead 唯一写入方）只看客户端协议字节，按上述线上形状解码三种客户端协议的 usage：anthropic `message_start`/`message_delta`、chat trailing usage chunk（含 `prompt_tokens_details.cached_tokens`，deepseek 拼写 `prompt_cache_hit_tokens` 兜底）、responses `response.completed` 快照（含 `input_tokens_details.cached_tokens`）。cache 桶的合并规则按形态分：无类型帧与两帧重复同一累计值的方言（deepseek `cache_read_input_tokens:256` 两帧同现）只计一次；zhipu/aqp 首帧为 0/null、真值只在 `message_delta`。anthropic 帧整体按终帧读取：`message_delta` 是终端 usage 帧（计数累计，显式零同样是终值），它携带的字段即该流的最终值，它省略的字段（原生 anthropic 只带 `output_tokens`）沿用 `message_start`——与 a→chat 转换器读取侧"按字段存在性更新"及 requestlog `extractSSEUsage` 同一规则。逐字段取 MAX 曾在此充当该规则并重复计费：kimi-code 在终帧把 input 挪进 cache_read（`message_start` input 222/cache_read 0，`message_delta` input 0/cache_read 222，MAX 记成 222+222），step-plan 原生 `/v1/messages` 在 `message_start` 把整个 prompt 报成占位拆分（input 1 + cache_read prompt−1），真拆分只在 `message_delta`。**anthropic 流里只有这两类帧是 usage 帧**（2026-12-05 日检）：step-plan 自 2026-12-05 起还在每个 `content_block_delta` 的顶层重复同一占位拆分（`output_tokens` 随生成递增）；这种带事件类型、既非 `message_start` 也非 `message_delta` 的帧在索引侧曾落进「无类型帧逐字段取最大」的槽位，收尾的跨形态合并又让占位值盖过终帧的真实拆分——11 笔请求在索引里多出 259,353 cache_read（首轮终帧 input 245,820 / cache_read 0 被索引成 245,819 命中），计数侧只读这两类帧所以读数正确、两侧分歧。现状：流的其余帧（规范封闭事件集里的 `content_block_start`/`content_block_delta`/`content_block_stop`/`message_stop`/`ping`/`error`）不是 usage 帧，其 usage 对象两侧都不计，终帧之后出现的同样不计；流在终帧前中止时仍只有 `message_start` 读数（step-plan 下即占位拆分），不取这些帧上的 interim 读数（决策 73）。**取舍**：不把这些帧当 interim 读数（即与 `message_start` 同等待遇、由终帧按字段存在性替换），是因为那是账本语义的扩展——终帧前中止的流 output 会从「`message_start` 读数」变成「中止时已生成的 token」，必须两侧同时改（启动重建用索引读数覆盖历史分钟桶，形态内规则不同构就静默改写历史），而这类流的 cache 份额仍是占位值、并不会更准；修复当日的样本都带终帧，没有实例需要它，故按既有规则与两侧同构约束取保守项，是否为截断流引入 interim 读数待裁决。修复只影响此后的索引投影，已入库的行不回填（索引是派生视图，全量重建才重算）；占位值曾让这类流绕过聚合落盘（`aggregateStream` 只在折叠体与原始流的 usage 读数相等时才存聚合 JSON）。锁定测试 `internal/observe/requestlog/sessions_usage_terminal_test.go`（`TestExtractUsageAnthropicNonTerminalFramesAreNotUsageFrames`）、`internal/app/r6_usage_ledger_matrix_test.go`（`TestUsageLedgerMatrix_MultiFrameSequences` 的两条 per-delta 样本）与 `internal/app/request_log_usage_dialect_test.go`（`TestForward_RequestLog_AnthropicPerDeltaUsageDialect`：经真实聚合器的转发管线端到端，记录聚合落盘）。anthropic 帧在独立槽位定型后于 Commit 折入跨形态总量（input/output 相加，cache 桶取 MAX——这是计数侧与索引侧之间唯一**有意的**跨形态差异，索引侧逐字段取 MAX）。形态内规则与 requestlog `extractSSEUsage` 逐条同构：chat 方言帧（识别条件同 `chatPromptTokens`：`prompt_tokens` 或 `prompt_cache_hit_tokens` 非零且无 `message.usage`）的 Input/CacheRead/CacheCreation 是 `prompt_tokens` 的同一个拆分，整体取自 `prompt_tokens` 最大的一帧（并列取后到），Output 取各帧最大值；`message_start` 四字段逐字段取 MAX（含 `output_tokens`——流在 `message_delta` 前中止时它是唯一的 output 读数）；`message_delta` 携带的字段按存在性替换、Output 取各帧最大值；流的其余帧不是 usage 帧、不计；responses 客户端流是快照语义，四字段逐字段取 MAX，chat 读数在 Commit 与之逐字段取 MAX。converted 路由 `prompt_tokens` 只在尾帧到达。旧的「不下降即快照替换、下降即增量相加」启发式已删除（仓内无逐 chunk 增量发射器，该分支会把份额帧间增长误读成增量并重复计一次 input）。**非流式响应**（decisions 全量、stream:false 的 chat/anthropic/responses、上游 SSE 聚合回 JSON 的转换响应）走 Commit 时整 body JSON usage 补解析（首字节 `{` 判定 JSON 模式、4 MiB 保留上限、SSE 已计数则跳过防双算），分桶语义与 SSE 路径完全一致（openai input 为 prompt_tokens 含 cache 读、cache 桶 per-field MAX）。

## 有损字段

SSE 读取按规范折叠多行 `data:`（连续 `data:` 行在分派空行处以 `\n` 拼接为一个 payload，六个流式转换器与 `parseWireSSE` 聚合路径一致；无尾空行的尾帧在 EOF 分派）。LLM 上游实践全部单行，多行仅出现在方言网关。对漏写帧间空行、导致多个完整 JSON payload 被折叠到同一帧的非规范网关，解析器逐 data 行恢复；每个恢复帧使用该 data 行读取时对应的 `event:`，不能把最后一个 event 套给全部 payload，遇到协议终态后不再处理同一折叠帧中的后续数据。聚合路径 `parseWireSSE` 与流式 reader 同款逐行恢复（恢复时 convertWarn；恢复出的字面 `[DONE]` 行是显式终止符，其后行不再处理）。anthropic↔chat 流式 reader 额外：容忍流首一个 UTF-8 BOM；折叠帧中恢复出的 `[DONE]` 行判为终止符；chat→anthropic reader 识别 `event: error` 帧（payload 无 error 键时经 `chatSSEErrorOf` 提取 message/detail，cc-switch extract_chat_sse_error）。

剩余有损项主要是尚未实现降级的 server tools（如 computer）、未知 role/content 和 chat `input_audio`。

### 能力矩阵的机器可读面

上述拒绝/降级清单同时以机器可读形式暴露（`internal/protocol/capability_matrix.go`）：

- **`ConversionCapabilities(from, to)`**：按 pair 查询 `Refused`（scanner 会 fail-closed 拒绝的特性名）与 `Lossy`（有损但可转换）两个列表；
- **`ConversionDoctorLines(backend)`**：doctor 用的每入站协议一行摘要；
- **`TestCapabilityMatrix*` 一致性测试**：钉死「声明 == 执行」且**双向**——矩阵里声明的每条拒绝都拿最小 fixture 喂真实 scanner 验证确实被拒、feature 名一致；反向测试遍历每个 pair × scanner 全部拒绝特性（fixture 词汇表由源码守卫 `TestRefusedFixtureVocabularyIsClosed` 钉死与 `convert_capabilities.go` 的发射集一致，新增拒绝面先在那里红），漏报（scanner 拒了矩阵没声明）与虚报（矩阵声明了 scanner 放行）都失败；decisions 六组 stub 全部声明为整协议拒绝。若 scanner 行为变化而矩阵未更新，测试即红。

这是 doctor 路由 dry-run 转换报告的数据源（`ConversionDoctorLines`），也是未来 Web UI 呈现转换能力的数据源——UI 或 CLI 需要展示「某个 pair 支持什么」时应消费此 API 而非硬编码。已知无法表达的请求特性优先由 capability scanner 拒绝；仅响应侧或可安全降级的差异使用 `convertWarn`。document/file、hosted web/tool search、tool_result 图片/错误标记、reasoning replay 和引用均已保留或采用明确降级。跨协议目标为 Anthropic 时，会在 system、最后一个 tool、最后一条 user content 注入 ephemeral cache breakpoint；原协议 cache_control 仍不逐点一一映射。

涉及 responses 的方向（`internal/protocol/convert_responses.go`）：reasoning、citations、document/file、工具与 usage 按上述规则保留。多模态**输出**仍有损：Responses 协议没有通用 image output item，上游返回的图片输出会告警。`stop`/`stop_sequences`→r 和 `text.format`→a 无对应。`top_k`、`seed`、penalties、metadata、service_tier、store 等非核心提示不跨协议；其中 metadata.user_id 仅以哈希形式用于 `prompt_cache_key`。

reasoner/thinking/MiMo 等需要 reasoning replay 的模型在 anthropic↔openai-chat 转换路由上仍会丢 thinking（replay **cache** 未实现；replay **envelope** 已有——签名块经 `reasoning_details` 扩展往返，客户端不回放该扩展时才丢，能力矩阵 Lossy 条目按此措辞）；anthropic↔responses 方向 signature↔encrypted_content 双射可保 reasoning，**chat↔responses 方向只保文本**：reasoning 文本经 `reasoning_content` 存活、签名/encrypted_content 双向丢弃（矩阵 o↔r 条目已声明）。`ConfigRoutingWarnings` 只负责警告，不代表已实现 replay cache。

## 结构化转换诊断（diagnostics.go）

请求侧的丢弃/降级站点（下文一处例外除外）已迁移为 `warnDiag(d, code, msg)` 双写：日志行为不变，同时按稳定
code 收集进 `RequestOptions.Diag`（`targetexec.Plan` 每次尝试携带一个收集器，经
`Scope.Log.Diagnostics` 落入 request log 的 `diagnostics` 字段）。code 清单：`stop_dropped`、
`response_format_dropped`、`empty_json_schema_dropped`、`unknown_role_dropped`、
`unknown_block`/`unknown_part`/`unknown_item`/`unknown_tool_type`、`non_text_block_dropped`/
`non_text_part_dropped`、`server_tool_dropped`、`block_dropped`、`cache_control_dropped`、
`data_uri_dropped`、`file_id_degraded`、`media_degraded`（目标无视觉时 tool 结果图片塌缩为
占位文本——strict 模式同样拒绝，能力门控不再是无感盲区）、`tool_args_raw`/`tool_args_wrapped`、
`orphan_reasoning_dropped`、`reasoning_dropped`、`reasoning_context_dropped`、`tool_name_missing`、
`unknown_effort`（未知非空 reasoning effort clamp 到 high——strict 模式同样拒绝）、
`legacy_functions_dropped`/`legacy_function_call_dropped`/`legacy_function_result_dropped`
（chat→r 对遗留 function 形态的丢弃：请求级 `functions`/`function_call` 参数〔Responses 只有
`tools`/`tool_choice`〕、没有 name/arguments 的遗留 assistant `function_call`、没有 name/content
或找不到配对 `function_call` 的 `role:function` 结果——strict 模式同样拒绝）。
`StrictLossy` 未配 `Diag` 时 `convertRequestFor` 自动补一个收集器（否则静默失效）。
响应/流式路径与 responses_state 的孤儿修复仍走 convertWarn（Phase 2）。

请求侧仍只打 convertWarn 的站点——没有稳定 code，不进 request log 的 `diagnostics`，strict 模式也不会因它拒绝：

- a→r 对 anthropic 专有 web_search 字段（`max_uses`/`blocked_domains`）的降级：工具本身保留
  （`allowed_domains` 映射为 `filters.allowed_domains`），属可安全降级的部分损失，有意不列入清单。

**strict 模式**（config `conversion.strict_lossy`，默认关）：任一诊断触发即以
`unsupportedConversionError`（`Feature: strict_lossy:<codes>`）拒绝该次转换——完全复用
capability scanner 的 target 跳过与 400 信封通道，proxy 无特判。strict 只作用于请求侧
（提交后的响应转换无法回退，failover 无意义）。拒绝集就是**全部**已收集 code 的集合，
包括语义上无损的项（`cache_control_dropped`、`tool_args_wrapped` 等）：strict 的契约是
“零诊断”而非“零数据损失”，属有意设计；新增诊断 code 默认进入拒绝集。

## 接线要求

- 跨协议请求的后处理(Anthropic cache breakpoint 注入、图片缩减、codex 参数剥离)共享同一次 decode/encode(UseNumber 保留数字字面量,防大整数雪球 id 损坏);树未变更时保留 pair 转换器的原始字节。
- 响应转换必须是最内层 reader；logger 与 usage scanner 只能看到客户端协议字节。
- **响应 model 归一化（provider alias）**：target 真实模型与 calledModel（暴露名）不一致时，executor 在 commit 前把客户端可见字节里的 model 改写回 calledModel（`internal/protocol/model_normalize.go` 的 `NormalizeResponseModel` / `NormalizeSSEModelStream`）。覆盖每条客户端路径：非流式 JSON 顶层 model（透传与转换后的字节统一后处理）、openai SSE 每 chunk 顶层 model、anthropic `message_start` 的嵌套 `message.model`（改写后整流快进透传）、responses 快照的 `response.model`。改写是结构化 splice（解析 JSON token 流后只替换 model 值），绝不裸字符串替换——生成内容里的 `"model":"x"` 字面量不受影响，未命中改写的字节原样保留。定位语义是 decoder token walk 的（`decodeTopLevelStringValue`：首个键解码后**精确**等于 `model` 且值为 JSON 字符串的顶层成员；其前成员值须合法、其后字节不检查）；字节级快路（`scanTopLevelStringValue`）覆盖上游 chunk 在 model 之前实际携带的成员——无转义的键、无转义/控制字节的字符串、合法 JSON 数字与 true/false/null——只在能给出与 decoder 相同结论时作答，遇转义、容器或畸形 token 一律交回 decoder。openai SSE 每流只把 model 编码一次，帧组装/改写在每流复用缓冲里完成（无逐 chunk 分配），不含 `"model"` 键字面量（也无 `\u` 转义）的帧直接透传；anthropic/responses 同样按 `"message"`/`"response"` 键预筛。跨多行 `data:` 的 payload 改写后**每个 payload 行各自保持 `data: ` 前缀**（此前整段折进一行，续行丢掉字段名、客户端收到截断 JSON）。归一化是 best-effort：只改写上游**已给出**的 model 值，上游没返回 model 字段（或非 JSON body）时字节原样透传，绝不凭空注入；只有 body 读取失败与转换读取失败一致 fail-closed（502）。归一化位于 logger/usage **内层**，因此请求日志记录的是归一化后的客户端字节；target == calledModel 时归一化完全不启用，零拷贝透传字节级不变。请求方向行为不变（`Plan.RewriteModel` 仍改写上更名）。**取舍**（决策 33）：calledModel 是唯一客户端可见名——客户端（尤其把响应 model 记入 session、resume 时按它寻路的 agent）只能看到自己调用过的名字，上游名永不泄漏；`provider/model` 前缀调用（响应 echo 完整前缀形态）与显式 `claude-*` 别名路由同样覆盖。历史 Shadow 记录只进 request log、不回客户端，不参与归一化。锁定测试 `internal/app/alias_response_model_test.go`（`TestForward_AliasResponseModelNormalizationE2E`）、`internal/targetexec/executor_model_normalize_test.go`（`TestExecutorNormalizes*`）。
- 非流式响应在 commit header 前转换，失败返回 502，禁止提交错误协议 body。上游 content-type 缺失/非 `text/event-stream` 时先嗅探帧格式（`event:`/`data:`/`id:`/`retry:` 字段或 `:` comment heartbeat；codex 实测空 CT 流式响应），按流式路径转换；usageScanner 同样吃嗅探结果。嗅探对所有 <300 响应执行（透传路径的 usageScanner/responses-state 也依赖它），但只保证读满首个可用数据块：首块已能定判（如 `: ping` 心跳）就立即按 SSE 处理，不再为填满 16 字节窗口而阻塞；仅当首块是空白或标记被截断（`ev`+`ent:`）时才继续读满窗口。
- 跨协议请求内联图片默认限制为 4 MiB / 4096px；上游返回 413 时仅重试一次，以 1 MiB / 2048px 重新编码 JPEG。非图片字段不改写，无法解码或超过 64 MiB 的图片不在请求路径展开。
- 非流式读取上限 64 MiB。
- SSE 单行上限 8 MiB，超限要记录错误。
- 客户端断开后停止读取上游。

## 回归测试

以下纯 codec/state/framing 测试位于 `internal/protocol/`；名称以
`TestForward_` 开头的 Proxy 接线测试位于 `internal/app`，防止 codec 正确但 transport
接线错误。

- `TestProtocolConversionRegistryIsComplete` 断言 12 组跨协议 pair 均同时注册
  request、response、stream codec；未知协议与同协议不得命中注册表。
- decisions 协议（`internal/protocol/decisions_test.go`）：`BuildSystemOneBody`/
  `ParseSystemOneResponse` 编解码（含 OpenRouter 附加字段容忍、空 answers/坏 body 拒绝）、
  `/v1/decisions` ↔ `/systemone` 路径恒等、6 组 chat↔decisions pair 全部 fail-closed
  （typed unsupported）、decisions↔decisions 字节级透传。
- 同协议逐字节透传（`TestConvertFault_SameProtocolPassthrough`：anthropic/responses 两方向请求与响应均 byte-identical，端到端）。
- 同协议透传截断 fail-closed（`internal/protocol/stream_terminal_watch_test.go` + `internal/app/stream_terminal_test.go`）：三协议截断合成对应错误终态（anthropic `event: error` / chat error chunk 无 `[DONE]` / responses `response.failed` 带追踪 id）；仅命名在 `event:` 行上的 error/message_stop/response.failed 方言帧不重复合成；超 8 MiB 单行禁用终态判定且字节不变；完整流、裸 `message_stop`、无 `[DONE]` 的 finish_reason、上游自带错误终态均字节不变不合成；读错误先送合成终态再返错；空 body（干净 EOF、读错、只有注释行、首个 data 行到一半）在调用方仍连着时合成同一终帧、调用方已离开则保持为空（`TestTerminalWatcher_EmptyStreamSynthesizesTerminal` / `TestTerminalWatcher_NeverStartedTerminalIsDeliverableGated`）；单字节 chunk 边界与折叠 data 行分类不变；端到端 anthropic/chat 透传截断复刻 zhipu 事故形态；合成终态的分帧（`TestTerminalWatcher_SynthesizedTerminalStartsOnItsOwnLine` + `internal/app/stream_terminal_test.go` 的 `TestForward_ChatPassthroughTruncationAfterUnterminatedLineKeepsErrorChunkFramed`）：非 data / data / event / 注释残行、无空行收尾的完整 data 行、干净边界，三协议各自逐字节。
- 提交后流中止归因（`internal/protocol/stream_terminal_watch_evidence_test.go` + `internal/targetexec/executor_stream_abort_test.go`；转换流为 `internal/protocol/stream_terminal_observe_test.go` + `internal/targetexec/executor_converted_stream_abort_test.go`）：`TerminalSeen` / `UpstreamErrorTerminal` / `UpstreamErrorEvidence` 对三协议每种收尾形态的精确判定，摘录的上限、rune 边界与单行保证；executor 侧四类行精确整行断言——对端写失败先于上游终态（普通与 keepalive 两条拷贝路径都打 client 断开行、且不得误判上游截断）、上游错误终态（Warn 带摘录、字节原样到客户端、不重复合成、不得归因 client）、上游已送达终态后的写失败与完整流均不打行；只观察 watcher 三协议只报告不追加字节，转换流的上游断连 / 客户端取消 / keepalive 取消 / 调度超时 / 完整对照各自落对应归因行。
- tools、并行工具、图片、usage 双向转换（anthropic↔openai-chat）。
- 交错 tool delta 和 trailing usage。
- 转换失败发生在 commit 前。
- request log 捕获客户端协议而非上游协议。
- responses 方向：4 个请求 + 4 个响应 + 文本/工具流式转换（`internal/protocol/convert_responses_test.go`），以及 anthropic/chat 客户端经 `protocol:responses` 目标的端到端（`TestForward_*ToResponses_NonStream`）。
- 流式 6 方向均已覆盖：responses→{a,chat}、{a,chat}→responses 和 anthropic↔chat；`internal/protocol/convert_responses_stream_test.go` 用 `drainSSE`（`internal/protocol/convert_sse_test.go`）断言事件**序列**、合成 item id（`msg_item_/fc_item_/rs_item_`）和 added/done 配对，含并行交错 tool_calls、reasoning 流、EOF fail-closed 与错误事件。跨方向 EOF 矩阵和未闭合 tool arguments 见 `internal/protocol/convert_review_fix_test.go`。
- 空/错误 content-type 的 framing 嗅探见 `internal/protocol/stream_mode_test.go`：除 event/data 外覆盖 id/retry/comment heartbeat、分段 marker、heartbeat 不阻塞，以及 heartbeat 后跨协议端到端流式转换，防止误入非流式 JSON 分支。
- reasoning/encrypted_content 映射（`internal/protocol/convert_reasoning_test.go`）：`thinking`+`signature` ↔ reasoning `summary.text`+`encrypted_content` ↔ chat `reasoning_content`，请求/响应/流式三层 + `budget_tokens`↔`effort`。
- reasoning effort 枚举层与阶梯（`internal/protocol/convert_effort_profile_test.go`、`internal/provider/reasoning_effort_test.go`、`internal/targetexec/plan_test.go` 的 `TestPlanConvertBodyThreadsEffortProfile`）：`ChatEffortProfile` 各 provider 枚举映射与 model 门控（kimi-k3 vs k2.x、glm-5.3 vs 5.2 vs 4.6、qwen3.8）、thinking/enable_thinking 方言 + 枚举渲染、`EnumOnly` 替代 switch、未知 effort clamp high + `unknown_effort` 诊断（r→chat/r→a/chat→a 三调用点）、nil-Enum 纯 switch 回归；透传半边：`internal/protocol/effort_passthrough_test.go`（首个成员、字节保真、嵌套/散文命中不动、成员之前畸形不改写、恒等映射返回原切片）、`TestChatEffortProfile_PassthroughFlag`、`internal/targetexec/plan_test.go` 的 `TestPlanConvertBodyMapsPassthroughEffortEnum`（协议对与 `Passthrough` 标志两道门）、`internal/app/forward_passthrough_effort_test.go` 的 `TestForward_PassthroughEffortEnumE2E`（真实 step-plan provider 经完整 forward 管线，上游收到的 body 逐字节断言）；阶梯值与全 rung 断言见 `TestConvertReasoning_EffortMapping`/`TestSpecFix_EffortLadderAllRungs`。
- 容错与终态（`internal/protocol/convert_fault_test.go`）：未知事件/畸形 JSON 帧跳过、`response.failed`/`response.incomplete` 分支、重复 `response.completed` 终态唯一、非 JSON/非对象 arguments 保真包装（`{"raw":…}`/`{"value":…}`，`parseToolArgs`）、孤儿 tool 对、末帧无尾换行、8MiB 行上限告警、responses 方向图片映射、未知 block/part/item/event 的 `convertWarn` 全覆盖（J）。
- Switchyard 移植用例（`internal/protocol/convert_borrowed_parity_test.go`）：done 帧全量 arguments 与 delta 流不重复（r→a/r→chat 双向）、裸 `message_stop` 不重置 max_tokens 终态、敌意 tool id 的 use/result 一致清洗、data-URI 变体（charset 参数取裸 MIME、非 base64 丢弃告警）、穿插 assistant 消息保持 tool_calls→tool 相邻、同一逻辑响应的缓冲与流式转换语义等价。
- 回环矩阵（`internal/protocol/convert_roundtrip_matrix_test.go`）：请求 2-hop（a→chat→a、a→r→a）与 3-hop（a→r→chat→a、a→chat→r→a）语义投影守恒（system/model/max_tokens/texts/tool_use/tool_result 有序等价），以及文本+usage 响应的 a→chat→a 回环。
- Switchyard 移植第二波（`internal/protocol/convert_p1_parity_test.go`）：a→chat finish 的 `total_tokens` 重算、anthropic 方言源以 `[DONE]` 终止（含其后垃圾帧不泄漏）、SSE 解析器健壮性（1 字节分片喂入含跨 chunk UTF-8、CRLF 帧、语义级逐帧等价比较）、legacy `function`/未知 role 丢弃必告警、json_schema 边角（空包装丢弃告警、嵌套 type 不覆盖判别式）、空 chat 响应合成空 text 块、tool id 清洗碰撞去重、合成 completed 快照的必填字段完备性（id/object/created_at/status/model/output/usage）、kitchen-sink 未知 part/block/item 三方向不泄漏且已知内容存活。
- 三向审计补齐的映射（`internal/protocol/convert_gap_test.go`）：usage cache/reasoning details 四方向（流式+非流式）、`content_filter`/`refusal`/`incomplete_details.reason` 语义、failed/cancelled fail-closed、hosted web_search 保留与 unsupported server tools 过滤、r→a 首消息占位、`max_completion_tokens`、`response_format`↔`text.format`、responses 四方向 `parallel_tool_calls`；`redacted_thinking` 与 chat→a reasoning 见 `internal/protocol/convert_reasoning_test.go`。
- tool_result 媒体改投（`internal/protocol/convert_media_test.go`）：a→chat / a→r / r→chat 三方向各覆盖纯图、多图（含 url source）、无图回归；视觉门控见 `internal/protocol/convert_fixups_test.go`（占位文本、能力查找顺序、三方向无视觉路径）。
- 占位 reasoning_content 与 sequence_number（`internal/protocol/convert_fixups_test.go`）：thinking 方言注入/不覆盖/不越界注入，两个合成方向 0..N 连续递增。
- MCP namespace 与 hosted fallback（`internal/protocol/convert_namespace_test.go`）：经 Chat/Anthropic target 的压平、历史 call + tool_choice、无 namespace no-op、撞名 fail-closed、restore map 反查、非流式/流式 round-trip、未命中透传、80 字符截断一致、流式 added 帧还原，以及 web_search/tool_search function fallback。
- custom/freeform 工具（`internal/protocol/convert_custom_tool_test.go` + `internal/protocol/convert_parity_test.go`）：定义/历史包装、非流式解包（含 parse 失败兜底）、流式渐进解包（前缀跨 chunk、`\n`/`\"`/`\uXXXX` 跨 chunk 截断）、cc-switch `restores_custom_tool_input_stream_events` 移植、reasoning effort 四方言 + 池虚拟名归一。
- responses 方向 P0 修复：r→a 缺省/显式 null `max_output_tokens` 注入默认 max_tokens、r→chat 流式注入 `stream_options.include_usage`、system/developer role 双向折叠（r→a 顶层 system / a→r instructions）、a→r 孤立 reasoning item 丢弃（`internal/protocol/convert_responses_test.go`）；流式 done-only tool call 补建与 delta 先于 added 的缓冲回放（`internal/protocol/convert_parity_test.go` 的 `TestParity_DoneOnlyToolCallSynthesized` / `TestParity_ArgsDeltaBeforeAdded`）。
- responses 方向 P1 修复：a→r `reasoning.summary:"auto"`（chat→r 的 `reasoning_effort` 映射同样恒带 `summary:"auto"`）+ codex `include:["reasoning.encrypted_content"]`（后者在 `internal/provider/provider_usecase_test.go`）、reasoning 方言穷举（reasoning 对象/reasoning_details，流式+非流式）、r→chat reasoning user 边界回溯、合成流 done/completed 帧完整 item + 空块无 done、r→a cache_write 双减、r→a tool 输出 parts 数组拆块、流式 incomplete 读 usage、流式 completed cancelled/error fail-closed、refusal 正文保留、tool_use 缺 input arguments 兜底 `"{}"`、chat→r 流式 `event: error` 判错。
- responses 方向第三批（codex 0.145 抓包驱动）：additional_tools 合并（`TestConvertResponsesRequestTo{OpenAI,Anthropic}_AdditionalTools`）、namespace 容器展开（`TestNSFlatten_NamespaceContainer` / `TestNSRestoreMap_NamespaceContainerInAdditionalTools`，含嵌套 fail-closed 与 field 形同名）、adaptive thinking/output_config.effort（`TestConvertAnthropicRequestToResponses_AdaptiveThinking` 三态+disabled）、内联 `<think>` 拆分（非流式 `TestConvertOpenAIResponseToResponses_InlineThink`、流式 `TestParity_ChatToResponses_InlineThinkStream` 含跨 chunk/未闭合/非前导）、prompt_cache_key 注入与透传（`TestConvertAnthropicRequestToResponses_PromptCacheKey`）、strict 透传（`TestConvertOpenAIRequestToResponses_ToolStrict`）、reasoning.context 丢弃告警（`TestConvertResponsesRequestToOpenAI_ReasoningContextWarns`）。
- codex 路由：`ProtocolHint("codex")=="responses"`,转发路径经 `forward.PlanTarget` 自动回退到该 hint,所以缺 `protocol:` 的显式路由也会自动转换(不再告警、不再生成 Chat Completions hint、不再带 WireProtocolNote)。
- 错误与整形审计回归（`internal/protocol/convert_review_fix_test.go`）：6 个跨协议方向 × 400/403/404 错误 envelope、端到端 4xx status/message、同协议 responses→codex `Plan.ConvertBody` 字节级透传不剥离（转换方向的 codex 预剥离见 `TestConvertGap_CodexStripsUnsupportedParams`）、全部 system/developer 折叠、普通消息 URL 图片、status-only failed/cancelled，以及 6 个流式方向 EOF fail-closed。
- 低危评审修复（同上测试文件 + `internal/protocol/convert_namespace_test.go`/`internal/protocol/convert_test.go`/`internal/protocol/convert_reasoning_test.go`/`internal/protocol/convert_responses_stream_test.go`）：流式 r→a 引用链接按 block 去重、hosted fallback 名两方向撞名 fail-closed、裸 `{"type":"error"}` 错误信封转换、nsFlattenName rune 边界截断、多 thinking 块 `\n\n` 分隔（请求/响应两方向）、chat→a parts content 的 message 级 annotations 追加来源链接、空 thinking 文本的 reasoning_details 项不回放。
- SSE 帧组装与终止符评审修复：`[DONE]` 作为 a→chat 显式终止符（其后已识别事件帧不处理、finish+`[DONE]` 不等上游 EOF、无 `message_delta` 时不追加 "terminated before a terminal event" 错误 chunk，`internal/protocol/convert_p1_parity_test.go`）；`appendSSEData` 空 data 行按 HTML spec 折叠（`data:`+`data: x` → `"\nx"`，帧开启与载荷为空的哨兵分离，`internal/protocol/convert_multiline_sse_test.go`）；responses 状态记录按折叠帧整体解析（多行 `response.output_item.done` 不再逐行丢失，`internal/protocol/responses_state_test.go`）；`convertWarn` 去重集合 1024 上限（防客户端可控内容无限增长，超帽不去重但仍记录，`internal/protocol/convert_polish_test.go`）；chat→r 的 file_id 与 file_url/file_data 并存时保留源、仅丢弃 file_id 并发 `file_id_degraded` 诊断（`internal/protocol/convert_protocol_completeness_test.go`）。
- 无 type 的 message 简写项归一化（`internal/protocol/convert_responses_test.go` 的 `TestConvertResponsesRequest_TypesLessMessageItems`）：`{role, content}` 简写（含字符串 content）在 r→a/r→chat 两方向转为正常消息，不再被当未知 item 丢弃。
- 规范符合性修复（`internal/protocol/convert_specfix_chat_test.go`/`convert_specfix_responses_test.go`/`convert_specfix_stream_test.go`/`convert_specfix_bridge_test.go`）：错误流后禁止合成 `[DONE]`、chunk/响应对象必填 `created`/`created_at`/递增 `sequence_number`、独立空 choices usage chunk（include_usage 形态）、effort→budget 钳制（min（阶梯, max_tokens−1)、≤1024 不发声）、r→a tool id 清洗与无 id 占位符位置配对、chat→r refusal 保留（非流式 refusal part + 流式 `response.refusal.*` 事件）、done-only/completed-only 内容回退（含 added 已建块但无 delta 的 message done 帧合成，`convert_parity_test.go` 的 added-without-deltas 用例）、聚合对 failed/cancelled/非空 error fail-closed 与 `parseWireSSE` 逐行恢复（含折叠 `[DONE]` 终止）、流首 BOM 容忍、`event: error` 帧、JSON→SSE 桥的 chunk 必带 created 与独立 usage chunk（`stream_mode_test.go` 的桥契约用例）、合成 Responses 必填键补齐与 item id/annotations。
