# 客户端 Takeover 契约

## 适用范围

修改 `takeover` / `restore`、客户端模板、模板解析或渲染引擎时必读。

实现归属：备份/恢复、模板引擎与内嵌预设归 `internal/takeover`
（`RunTakeover` / `RunRestore` / `RunTakeoverReportOpts` / `RunRestoreReport` /
`CheckDrift` / `ListClients` / `LoadTemplates` / `PresetTemplateYAML` / `BackupDir`；带完整选项的
入口是 `*Opts` 形态——Web 的 `POST /api/takeover` 走 `RunTakeoverReportOpts`，`RunTakeoverReport` /
`PreviewWrites` 是测试与无选项调用方用的便捷形态，`TemplateByName` 只是按名取单个模板的
辅助函数，都不是接管的实现 owner；引擎在 `template.go`，预设在 `presets/*.yaml`）；`internal/cli`
（`commands.go` 的 `RunTakeover` / `RunRestore`）只解析参数、加载 config 并注入
模型事实（catalog 加载与 source 标记留在 CLI 层）；doctor 的漂移检测
（`CheckTakeoverDrift`）是 `takeover.CheckDrift` 的薄包装。WebUI 面（Takeover tab）
经 `/api/takeover` 一族端点消费同一实现（`internal/admin/takeover.go` 只做投影与
目录解析，见 `docs/web-api.md`）。

## 模板机制

每个客户端一个 YAML 模板。解析顺序：内嵌预设（`internal/takeover/presets/`）
← 用户覆盖（`~/.model-proxy/takeover-templates/<name>.yaml`，同名替换预设，
新名新增客户端）。模板名 = 文件名去 `.yaml`。`takeover list` 显示解析结果
（含来源 preset/用户目录）。config.yaml 的 `takeover:` 块已移除（tombstone：
残留即报迁移错误）——改路径/provider_id/proxy_url 一律通过模板。

```yaml
description: 人类可读描述(takeover list 显示)
file: ~/.claude/settings.json     # 客户端配置文件(~ 展开),必填
create: true                       # 可选(默认 false):文件不存在时也接管——空 .bak + created:true
                                   # meta 标记代替内容备份,restore 把文件删回"不存在"
                                   # (stepcode 的可选 models.json、zcode 的 provider_config.json);
                                   # `all` 仅当父目录存在(agent 已安装)时才创建,单独指定客户端总是创建
format: json                       # json | toml | env | yaml,必填
client: claude                     # 客户端族(默认 = 模板名,即单变体族)
protocol: anthropic                # anthropic | openai | responses;多变体族必填且互不相同
base_url: bare                     # bare(默认) | v1(追加 /v1)
provider_id: model-proxy           # 默认 model-proxy;写同一文件的变体必须用不同 id
proxy_url: ""                      # 可选;默认 http://<listen>
display_name: model-proxy          # 可选,TOML name = "..." 用

json:                              # format=json:dotted.path → 值(嵌套 map/list 皆可)
  set:
    env.ANTHROPIC_BASE_URL: "{{base_url}}"
    env.ANTHROPIC_AUTH_TOKEN: "{{token}}"
  drift_path: env.ANTHROPIC_BASE_URL   # doctor 漂移探针(JSON 路径,期望值为 base_url)

toml:                              # format=toml:文本行编辑(无 TOML decoder)
  top_keys: {model_provider: '"{{provider_id}}"'}   # 顶层键(值原样写入,字符串自带引号;语义匹配见下)
  sections:                        # replace-or-append(语义匹配见下)
    - name: 'model_providers."{{provider_id}}"'
      body: |
        name = "{{display_name}}"
        base_url = "{{base_url}}"
        wire_api = "responses"

variants:                          # 多协议 agent 单文档声明(opencode/pi 预设的形态):
  - name: pi                       #   每变体一份协议身份(name/protocol/base_url/
    protocol: anthropic            #   provider_id)与写入块(json/models),展开成
    base_url: bare                 #   独立模板——族选择/split 分区/备份单元/CLI
    json: {…}                      #   `takeover <变体名>` 全部按展开后模板工作
  - name: pi-openai                # 顶层只留共享字段(description/file/format/
    protocol: openai               #   client);mcp 块可顶层共享(渲染与变体无关)
    base_url: v1                   #   顶层出现写入块/协议身份与 variants 互斥(校验拒绝)

env:                               # format=env:KEY=VALUE 文件(注释/未管键保留)
  set: {GOOGLE_GEMINI_BASE_URL: "{{base_url}}", GEMINI_API_KEY: "{{token}}"}

yaml:                              # format=yaml:dotted.path → 值(嵌套 map/list 皆可)——
  set:                             #   注释保留的 YAML 编辑(yaml.v3 节点手术,hermes 的
    model.provider: "{{provider_id}}"   #   config.yaml 自身就是 round-trip 写回;
    providers.{{provider_id}}.base_url: "{{base_url}}"   # 重复键收敛、缺失键追加)
  drift_path: providers.{{provider_id}}.base_url   # 漂移探针(map 路径,期望值 = base_url)

models:                            # 可选:按暴露模型逐个输出元数据
  shape: opencode | pi | kimi | zcode | workbuddy  # 集合渲染器(含元数据默认值);
                                   #   zcode/workbuddy 是 Go 侧数组 upsert 合并(见预设表)
  json_path: provider.{{provider_id}}.models   # opencode/pi:集合注入点(zcode 不用——数组合并在 Go 侧)
  toml_section: 'models."{{model.id}}"'        # kimi:每模型段名
  toml_body: |                     # 支持 {{model.id}} {{model.context}} {{model.output}} {{provider_id}}
    provider = "{{provider_id}}"               #   及 kimi 能力块 {{model.capabilities}} {{model.efforts}}
    model = "{{model.id}}"
    max_context_size = {{model.context}}
  also_remove: 'models.{{model.id}}'           # 可选:写前清理旧段(如未加引号的遗留块)

mcp:                               # 可选:把网关 mcp:/mcp_routes: 面写成客户端 MCP 配置
  file: ~/.claude.json             # 可选:MCP 存于独立文件时(claude/kimi/pi/stepcode;缺省写主文件,如 opencode/codex)——独立备份单元 <name>-mcp,与主文件格式无关
  format: json                     # 独立文件的语法:json(默认,mcpServers 形状) | toml(stepcode 的 config.toml [mcp_servers] 段);不带 file 时省略(主文件 format 决定)
  json_path: mcpServers            # json/yaml:对象注入点(claude 的 ~/.claude.json;opencode: mcp;hermes: mcp_servers)
  json_entry: {type: http, url: "{{mcp.url}}"}  # 每条目值模板(占位符见下)
  toml_section: 'mcp_servers."{{mcp.name}}"'   # toml:每条目段名
  include_routed_members: false    # 可选(默认 false):被 mcp_routes 聚合的成员 server 不再单独写条目——route 是规范入口,成员直连会造成客户端工具重叠;true 恢复全量投影
  toml_body: |
    url = "{{mcp.url}}"
```

占位符：`{{proxy_url}}` `{{base_url}}` `{{token}}`(配置了 `web.auth.api_keys_file` 时 = `webauth.FirstToken` 取到的**首个真实 forward key**——非回环部署的转发面要求真实 key；未配置时 = `PROXY_MANAGED`)
`{{provider_id}}` `{{display_name}}`；模型循环内另有 `{{model.id}}`
`{{model.context}}` `{{model.output}}`；mcp 条目循环内另有 `{{mcp.name}}` `{{mcp.url}}`
（url = `<proxy>/mcp/<name>`，按名排序）。**默认面 = 全部 route + 未被任何启用 route
聚合的 server**：被聚合的成员默认不单独投影（route 已覆盖其能力，重复直连会让客户端
看到重叠工具）；`include_routed_members: true` 恢复全量。禁用的 server/route 不投影
（其 `/mcp/` 端点 404，写入即死条目）；禁用的 route 不拥有成员——其成员回退直连投影，
能力保持可达。显式 MCP 子集（CLI `--mcp` / Web 确认对话框 chip）在全量面上选择：点名
被裁剪的成员 = 显式要求直连，优于默认裁剪。kimi 形状另有
`{{model.capabilities}}`（models.dev 元数据派生的 TOML 能力数组，见下节）与
`{{model.efforts}}`（`support_efforts` + `default_effort` 两行块，模型无 effort
档位时渲染为空——写空档位会破坏 kimi-cli 的 effort 选择器）。

mcp 渲染是**合并语义**：先清理指向本代理 `/mcp/` 的陈旧条目（JSON/YAML 按 url 前缀、TOML 按
段名前缀+正文 URL 匹配），再写入当前面；用户自有 MCP 条目保留；网关面无条目时不动客户端
配置。env 格式不支持 mcp 块（校验拒绝）。独立 mcp 文件按其 `format:` 渲染（json 默认 /
toml），接管前不存在的独立 mcp 文件（pi 的
`~/.pi/agent/mcp.json` 常见——只有 pi-mcp-adapter 写过设置才会存在）无备份可做，takeover
创建它（toml 独立文件仅在网关面非空时创建，空面不落空文件）；restore 因无 `<name>-mcp.bak`
不动它（删除可能丢失客户端接管后写入的状态），残留的网关条目随代理下线自然失效。

## 协议感知变体选择

单协议 agent（claude、codex、gemini-cli）只有一种写法，按它支持的协议写。
多协议 agent（pi、opencode、stepcode、zcode、hermes）每种协议一个模板变体，用 `client:` 归族、
`protocol:` 标注（pi 族：pi=anthropic / pi-openai=openai / pi-responses=responses；
opencode 族：opencode=anthropic / opencode-openai=openai / opencode-responses=responses；
stepcode 族同 pi 命名：stepcode=anthropic / stepcode-openai=openai / stepcode-responses=responses；
zcode 族同命名：zcode=anthropic / zcode-openai=openai / zcode-responses=responses；
hermes 族同命名：hermes=anthropic / hermes-openai=openai / hermes-responses=responses）。**takeover 的目标是让 agent 用 provider 原生
协议直连模型**——协议与上游一致时是字节级透传，不一致才走
`internal/protocol` 转换（开销与兼容性边界见
`docs/architecture/protocol-conversion.md`）。`--mode` 决定多协议族怎么写：

- **unified（默认）**：按族选一个变体写入。统计每条暴露路由首选目标
  （priority 最小）的原生协议（`routing.NativeProtocolsWithVerdict`，判定
  顺序：显式 `protocol:` > `ProtocolHint` > daemon 逐模型探测结论
  （`model_caps.json`，fingerprint 校验防陈旧：探测 no 推翻端点声明、yes
  可补出静态拿不到的 responses 腿）> 声明的 `anthropic_base_url`/
  `openai_base_url`（responses 无探测结果时不静态声明）），覆盖最多的协议
  胜出，平手（含完全无信号）回退与族同名的默认变体；覆盖之外的模型走
  协议转换。选择理由与仍需转换的模型会打在日志里。
- **split**：每种原生协议写一个配置项，暴露模型按原生协议划分到各配置项
  （`splitAssignment`：多原生/未知协议模型归默认变体，无模型的变体不产出
  空配置项），每个模型都是透传。共享同一客户端文件的多个变体顺序写入，
  因此 RunTakeover 一律两阶段执行（先全部备份再全部改写），保证每个变体的
  备份都是原始文件而不是上一个变体的改写结果。
- **协议值（anthropic|openai|responses）**：带协议偏好的 unified——族里
  有该协议的变体就钉到它（不看原生覆盖率，其余模型走转换，日志列出）；
  没有该变体的族回退 unified 自动选择（没有就用默认方式）。
- **交互选择**：TTY 下未给 `--mode` 且 split 会写出与 unified 不同的配置项
  集合（`SplitWouldChange`，即路由横跨多种原生协议）时，takeover 提示用户
  二选一；管道/脚本默认 unified。
- 精确模板名（pi-openai）始终钉住该变体，不参与模式与自动选择。
- 多变体族的校验是硬约束：族内每个变体必须声明 `protocol` 且互不相同，
  否则 LoadTemplates 直接报错（fail-closed，不猜）。
- restore 不做协议选择：备份标记属于当初实际接管的变体，配置可能已变，
  族名恢复会展开到族内全部变体、跳过无备份者。

**chat 可达面**：takeover 只写 chat 协议（anthropic|openai|responses）可达的模型
（`routing.ChatReachableRoutes`）：任一 route target 原生讲 chat 协议、或协议未知
（可能透传/转换，保守 abstain）即保留；全部 target 只讲 chat 之外的协议（今天即

decisions——typesafe/jev，无 chat 转换，`internal/protocol` 注册的是 fail-closed
stub）的模型从模型面（pi/opencode/kimi/codex 的模型清单、`{{model.primary}}` 排序）、
split 分区、协议覆盖统计与 Web 对话框 chip 中整体剔除（CLI/Web 运行日志列出被剔除
模型及原因）。写入一个永远调不通的模型条目只会让 agent 在选择器里踩雷。

**operator 禁用面**：同一模型面还剔除了 operator 禁用模型开关
（`disabled_models.json`，Web Status→Models 的每行开关）**全部目标都被禁用**的
暴露名——与 `GET /v1/models` 的隐藏集合一致（部分禁用的多 provider 模型保留，
照常 failover 到存活目标）。WebUI 路径读 daemon 内存中的实时集合，CLI 路径读
持久化文件（组合根在每次开关后原子重写，两者一致）；文件损坏时 fail-open
（不过滤，被禁模型仍会写回），但该降级会进 takeover 的 warnings 通道（CLI
stderr 的 `warning:` 行与 Web 的 report.Warnings），不再只是一条日志。被剔除模型同样在运行日志
中列出及原因。写入一个请求只会 404 `model … is disabled` 的模型条目同样是死条目。

**未登录面**：生效路由表对**没有任何账号凭据的 provider**（从未 `login` 的
opencode-go、凭据池 0 账号墓碑、构建失败）整体剔除——这些模型不进
`GET /v1/models`、请求终局 not-found。takeover 的模型面在线下镜像同一剔除
（`providerbuild.AuthenticatedProviders`，同一 BuildProviders pass + 各 impl 的
`AuthReady`，池化虚拟账号折回父名，只出布尔值、凭据值不出 providerbuild）；
任一 target 的 provider 已登录即保留（多 provider 模型照常 failover）。**abstain**：全部 provider 都未登录时（fresh `config init`）
不过滤——login 后重新 takeover 补全。被剔除模型在运行日志列出及原因
（`login` + reload 后重新 takeover 即回归）。

## 内嵌预设

| 模板 | file | format | 要点 |
|---|---|---|---|
| claude | `~/.claude/settings.json` | json | env 注入 `ANTHROPIC_BASE_URL`(bare)+ `ANTHROPIC_AUTH_TOKEN`；Claude Code 自拼 `/v1/messages`。**同一模板还接管 MCP**：`mcp.file: ~/.claude.json`（Claude Code 的 user-scope MCP 存在与主配置不同的文件）——一次 takeover 同时落两个文件，各自独立备份单元（`claude.bak` / `claude-mcp.bak`），restore 一并恢复 |
| opencode(单文档 3 变体) | `~/.config/opencode/opencode.json` | json | 变体 = 协议档位:`@ai-sdk/anthropic`(自拼 `/messages`)/ `@ai-sdk/openai-compatible`(Chat Completions,provider_id `model-proxy-openai`)/ `@ai-sdk/openai`(Responses,provider_id `model-proxy-responses`),base_url 均 /v1 + 全量模型(opencode 形状)+ 顶层共享 mcp 块 |
| pi(单文档 3 变体) | `~/.pi/agent/models.json` | json | 变体 = 协议档位:`anthropic-messages`(base_url 裸,pi 自拼 `/v1/messages`)/ `openai-completions` / `openai-responses`(base_url 带 /v1,独立 provider_id)+ 全量模型(pi 形状)。**同一模板还接管 MCP**:`mcp.file: ~/.pi/agent/mcp.json`(pi 核心无内建 MCP,靠扩展读该 Pi 全局文件;条目 `{type: http, url, headers.Authorization}` ——主流 pi-mcp-adapter 忽略 type 按 url 判别、pi-mcp-client 显式校验 type;勿用 `transport` 字段:严格实现会拒绝未知字段整文件报错)——顶层共享 mcp 块,变体间共享一个 aux 文件,独立备份单元 `<variant>-mcp.bak`,restore 一并恢复 |
| stepcode(单文档 3 变体) | `~/.stepcode/models.json` | json | Step Code 派生自 pi,models.json 同 pi 形状(`providers.<id>` + baseUrl/api/apiKey/models,compat 字段同 schema)。变体 = 协议档位:`anthropic-messages`(base_url 裸)/ `openai-completions` / `openai-responses`(base_url 带 /v1,独立 provider_id)+ 全量模型(pi 形状)。**`create: true`**:models.json 是 Step Code 的可选文件(只有自定义模型才存在),文件不存在也接管,restore 删回不存在。**同一模板还接管 MCP**:`mcp.file: ~/.stepcode/config.toml` + `format: toml`——Step Code 的统一 TOML 配置,MCP 在 `[mcp_servers."<name>"]` 段(url + `http_headers` 条目,HTTP transport);根表设置与用户条目保留,独立备份单元 `<variant>-mcp.bak`,restore 一并恢复 |
| zcode(单文档 3 变体) | `~/.zcode/v2/provider_config.json` | json | ZCode(zai-org/ZCode)的 personal provider 层:`schemaVersion: 1` 规则文档,`config.providerConfigRules.providerRules` 一条 provider 规则(api-key 占位 + `personalModelIds`/`modelOrder` 全量模型)+ `config.modelConfigRules.providerModelRules` 每模型一条规则(contextWindow/输入模态/tool_call/effort 档位来自 models.dev;reasoning map 由 ZCode 内置 per-api-type 规则供给,只写 values/max)+ `config.defaultModelSelection` 指向主模型(effort 档取最高)。**数组按 providerId upsert 合并**:我们 id 的旧条目删除重排,用户在 UI 里加的其他 personal provider/规则原样保留(形状 zcode 的 Go 侧合并,json.set 的整组替换表达不了)。变体 = 协议档位:`anthropic-messages`(base_url 裸)/ `openai-chat-completions` / `openai-responses`(base_url 带 /v1,独立 provider_id)——api.type 从变体 `protocol:` 派生,故 zcode 形状强制声明 protocol。**`create: true`**。漂移探针穿越规则数组按 providerId 匹配(不靠位置索引)。**同一模板还接管 MCP**:`mcp.file: ~/.zcode/cli/config.json`,`mcp.servers` 嵌套键写 `{type: http, url, headers.Authorization}` 条目,独立备份单元 `<variant>-mcp.bak` |
| hermes(单文档 3 变体) | `~/.hermes/config.yaml` | yaml | Nous Research 的 Hermes Agent:`providers.<id>` 命名 provider(base_url/api_key 占位/api_mode 按协议档位:`anthropic_messages`(base_url 裸,Anthropic SDK 自拼 `/v1/messages`)/ `chat_completions` / `codex_responses`(base_url 带 /v1))+ `model.provider`/`model.default` 选择器(指向主模型)+ 条目级 `session_affinity_header: x-session-id`(hermes 每请求带会话 id,代理默认允许列表直接归因)。**format=yaml 是注释保留编辑**(hermes 自身用 ruamel round-trip 写回该文件)。模型目录不落盘——hermes 按 `{base_url}/models` 实时发现(代理的 `/v1/models` 即全量暴露面)。hermes 同时只能选中一个 provider:unified 是正常模式,split 下多个命名条目共存、选择器后写者胜。**同一模板还接管 MCP**:顶层 `mcp_servers` map 写 `{url}` 条目(hermes 按 url 判别 HTTP transport),与主文件同文档合并 |
| workbuddy | `~/.workbuddy/models.json` | json | 腾讯 WorkBuddy 桌面端的本地自定义模型:**数组按 vendor 标记 upsert 合并**(形状 workbuddy 的 Go 侧渲染;数组根文件提升为 `{models: [...]}` 写回——app 两种都收)——`vendor = provider_id` 标记我们的条目(重接管删除重排,URL 变更/模型收缩同步),用户自加的自定义模型原样保留。条目:id/name(暴露名)、url(`/v1`——agent 归一化自拼 `/chat/completions`,WorkBuddy 自定义模型只讲 OpenAI Chat)、apiKey 占位、maxInputTokens/maxOutputTokens、supportsToolCall/supportsImages/supportsReasoning 来自 models.dev(无元数据不写该能力)。单协议族(chat 唯一 wire)。**`create: true`**。**同一模板还接管 MCP**:`mcp.file: ~/.workbuddy/mcp.json`,`mcpServers` 写 `{url}` 条目(runtime 自动 streamableHttp→sse 回退),独立备份单元 `workbuddy-mcp.bak` |
| codex | `~/.codex/config.toml` | toml | `[model_providers."<id>"]`(wire_api=responses,base_url 带 /v1——codex 拼 base_url+/responses)+ 顶层 `model_provider` 选择器 + **模型目录**：`~/.codex/model-proxy-models.json`(shape codex,每暴露模型一条 ModelInfo：visibility=list、context/effort 档位/输入模态来自 models.dev)+ 顶层 `model_catalog_json` 指向它——codex 加载后**替换**内置目录，/model 选择器即列出全部代理模型；restore 一并删除目录文件。Codex 兼容不变量（回归钉死在 `codex_compat_test.go`，来自 cc-switch 3.20.x–4.0 的踩坑记录）：`auth.json` 永不被接管写入（非第三方凭据载体，凭据只在代理侧）；选择器 `model_provider` 与 provider 段名同源 `{{provider_id}}`（不得分叉）；段内 `requires_openai_auth = true`（Codex 第三方鉴权路由语义）；`mcp_servers` 条目不写 `type` 键（新版 Codex 拒绝未知键） |
| kimi | `~/.kimi-code/config.toml` | toml | `[providers."<id>"]`(`openai`,带 /v1——kimi-cli 2.x 移除了 `openai_legacy` 运行时类型,模型 wire protocol 从 provider type 解析,缺失即报 `must declare a wire protocol`)+ 每模型 `[models."<name>"]`(provider/model/max_context_size/capabilities,可选 support_efforts+default_effort;点号名必须引号;无元数据回退 `routing.DefaultModelMetadata.Context`)。**同一模板还接管 MCP**:`mcp.file: ~/.kimi-code/mcp.json`(Kimi Code 的 MCP 配置独立于 config.toml,`mcpServers` 条目携 `url`+`headers.Authorization`)——独立备份单元 `kimi-mcp.bak`,restore 一并恢复 |
| gemini-cli | `~/.gemini/.env` | env | `GOOGLE_GEMINI_BASE_URL`(带 /v1)+ `GEMINI_API_KEY` 占位 |
| （opencode 三变体） | 同上 | json | 附 `mcp` 块：`mcp` 节写 remote 型条目（enabled: true，`headers.Authorization` 同嵌） |
| （codex） | 同上 | toml | 附 `mcp` 块：`[mcp_servers."<name>"]` 段写网关条目（url + `http_headers`） |

凭据在回环部署（未配 `web.auth.api_keys_file`）一律占位符 `PROXY_MANAGED`，真实 key 只在代理侧；**非回环部署**（api_keys_file 已配）写入首个真实 key（`renderContext.managedToken`，zcode/workbuddy 内嵌 preset 同款），否则客户端会被转发面 401。preview/确认对话框等**显示面**把真实 key 脱敏回 `PROXY_MANAGED` 并加注记（`PreviewWritesOpts`），落盘内容仍为真实 key。脱敏集合是**当前** `web.auth.api_keys_file` 里的 key：客户端文件自有条目里残留的历史/已吊销 forward key 不在脱敏范围内（预览观看者即该文件的所有者；受管条目落盘时必被当前 token 覆写，不受影响）。

**MCP 条目鉴权**：`/mcp/*` 走与 `/v1/*` 相同的 api-key 门禁，网关 MCP 条目因此与 provider 块同路嵌凭据——`{{token}}` 以 `Authorization: Bearer` 写入：pi/claude/kimi/zcode/opencode 走 JSON `headers` 字段，codex/stepcode 走 TOML `http_headers`（字段名逐一按客户端 schema 实证：pi 的 `McpHttpServerConfig.headers` d.ts、kimi 内嵌 schema 文档、zcode 配置指南、opencode remote 型、codex/stepcode bundle 内 rmcp 的 `http_headers` 解析；哨兵/真实 key 与 preview 脱敏同 provider 块规则）。**workbuddy/hermes 暂不嵌**——两者未实证到 header 能力，写未知字段有被严格解析器整文件拒绝的风险；非回环部署下这两个客户端经代理的 MCP 会 401，需手工处理或后续实证补齐，回环部署不受影响。codex 的 **LLM** 凭据仍不经 `{{token}}`（auth.json/import 通道），非回环部署需按 codex 自身配置手工带 key；MCP 的 `http_headers` 不属于该通道，照常嵌入。

**pi 会话归因**：pi 的 anthropic-messages 与 openai-completions 路径只在
`model.compat.sendSessionAffinityHeaders` 为 true 时才发 `x-session-affinity`
（openai-responses 默认就发）。`piModelsCollection` 给每个模型写入
`compat: {sendSessionAffinityHeaders: true}`,因此 takeover 后的 pi 请求带会话
UUID，代理据此填请求日志 `session_id` 与 live 事件 `session_id`（见
`docs/web-api.md` 的 `/api/events`、Live 会话分析）。stepcode 复用同一 pi 形状渲染
（其 models.json compat schema 与 pi 一致），会话归因同样开箱即用。zcode 客户端
原生发 `x-session-id`（在代理默认 `session_headers` 允许列表内），takeover 后
无需任何配置即获得会话归因。

**无会话头客户端的归因（spec body 字段）**：严格按 OpenAI/Anthropic API spec
实现的 agent（Kimi Code、Codex）不发自定义会话头，而是把稳定会话 id 放在
请求体 spec 字段里——Codex Responses 的 `client_metadata.session_id`、
OpenAI Chat/Responses 的 `prompt_cache_key`（Moonshot
文档：coding agent 传 session id，会话恢复后保持不变）、Anthropic Messages
的 `metadata.user_id`（MoonshotAI/kimi-code#3506 开发者确认）。代理在 `session_headers` 允许列表
全空时按此优先级提取（`protocol.SessionIDFromBody`）：takeover 后的 kimi
请求无需任何配置即获得请求日志/live 事件的会话归因；需要会话亲和头的
上游（opencode-go 的 `x-opencode-session`）同样以
「原生会话头 > body 字段 > 合成值」的优先级镜像同一 id，保持上游路由与
prompt cache 命中率。该 id 还可作为调度粘滞的会话键（排在 `x-claude-code-session-id`
之后，取法见 `docs/architecture/routing-and-failure.md`「会话键的取法」），但只限
观测、镜像与路由亲和——不进 guard 安全决策与 route_policy 的 latch。

## 能力元数据（models.dev → 客户端能力声明）

models.dev 是能力的唯一外部事实源；`internal/catalog` 投影 `tool_call`/`reasoning`/
`modalities.input`/`reasoning_options`(effort 档位,`none` 是思考开关不算档位)。
takeover 把它们翻译成各客户端的模型能力声明——**没有元数据就不写该能力**（宁可保守
也不虚构）：

- **kimi**（用户实测报告的回归）：`capabilities` 数组逐项派生——`thinking`+
  `always_thinking` ← reasoning；`image_in`/`video_in` ← 输入模态；`tool_use` ←
  tool_call；`dynamically_loaded_tools` ← tool_call 且有 effort 档位（kimi 官方
  托管配置 4/4 吻合：k3/kimi-for-coding/k3-256k 有、highspeed 无）。
  `support_efforts` ← effort 档位原样；`default_effort` ← 最高档（models.dev 无逐
  模型默认值标记，kimi 官方默认不一致:kimi-for-coding=max、k3=high——takeover 取
  最高档暴露全部能力，用户可在 config.toml 或模板覆盖里改）。无元数据 →
  `capabilities = []`（等价于今天的能力缺失行为，而非虚构能力）。
- **pi**：`reasoning: true` + `input`（text/image，pi schema 只收这两值）+ 窗口
  元数据已有；缺 `reasoning` 会让 pi 把思考模型当纯聊天模型（既有行为已覆盖）。
- **opencode**：模型 schema 的 `reasoning`/`tool_call` 布尔 + `modalities` 照写；
  缺失会让 opencode 隐藏思考/工具能力。
- **zcode**：`providerModelRules` 每模型 `properties`（contextWindow、inputFormat
  逐模态、supportsToolCall）+ `optionSpecs`（maxOutputTokens.max、reasoning 模型的
  effort 档位 values；无档位写 `["disabled","enabled"]` 开关——ZCode 内置规则同款；
  非 reasoning 模型不写 reasoningLevel）。reasoning effort → wire 参数的 map 由 ZCode
  内置的 per-api-type 规则（`modelApiRules`，匹配 `.*`）供给，takeover 不重复生成。
  默认模型选择的 reasoningLevel 取主模型最高档（无档位但有 reasoning 取 `enabled`，
  非 reasoning 省略 options——写了模型不支持的档位会过不了 selection 校验）。
- **workbuddy**：`maxInputTokens`/`maxOutputTokens` 照写（缺元数据回退保守默认），
  `supportsToolCall`/`supportsImages`/`supportsReasoning` 只在 models.dev 断言时写
  （app 对可选布尔只做类型检查，缺失即不支持——与"不虚构能力"同义）。
- **claude / codex / gemini-cli**：配置 schema 无逐模型能力声明（claude 只有 env、
  codex 的 `model_reasoning_effort` 是用户偏好而非能力声明、gemini-cli 是 env 键），
  无需也无处可写——复查确认。

`catalog.parse` 同时修正 models.dev 当前 api.json 的 `tool_call` 顶层位置（旧投影
读 `features.tool_call`，实测 7838/7838 个模型都在顶层——旧代码恒 false）；磁盘缓存
`models_cache.json` 旧格式缺 `efforts` 字段，刷新（`models pull` / Web 的 Refresh
Catalog）后生效。

## 机制契约（与模板机制无关的部分不变）

- 备份位于 `<configDir>/.model-proxy/<client>.bak`(+ sha256 meta)；
- `takeover all` / `restore all` 遇到未安装客户端时跳过并继续；单独指定客户端而文件不存在时返回硬错误（`create: true` 模板例外：文件不存在也接管——空 `.bak` + `created: true` meta 标记代替内容备份，restore 把文件删回"不存在"；`all` 仅当父目录存在即 agent 已安装时才创建）；未知模板/族名是硬错误（列出可用模板与族）；`takeover all` 每族只应用自动选中的一个变体（见上文协议感知变体选择）；
- takeover 前必须备份，restore 后不得保留代理专属残片；
- 对**已接管**客户端再次 takeover 是受支持的一等操作（CLI 直接重复 `takeover <client>`，
  Web 的 Re-takeover 按钮走同一 `RunTakeover`）：幂等备份保留**原始**备份不被覆盖，
  只重写模板管理的条目——同步新增模型/MCP 无需先 restore；
- restore 成功即结束接管：删除 `<client>.bak` 与 `<client>.bak.meta` 标记，
  drift 检查（以 `.bak` 是否存在作为"已接管"标记）随后报告该客户端未接管，
  再次 takeover 会重新备份而不是沿用陈旧备份；恢复前的 sha256 完整性校验
  （fail-closed）不受影响；
- 所有客户端写回（JSON 改写、TOML 改写、env 改写、restore）一律 temp+fsync+rename 原子写；
  **保留目标文件既有权限位**（这些文件常含真实 API key，硬编码 0644 会把 0600 放宽成全局可读），
  新建文件统一 0600；
- **操作意图日志（op journal）**：takeover/restore 在首个 mutation 前把操作意图
  （op、clients、将触及的文件、开始时间）原子写入 `<bakDir>/op-journal.json`（0600），
  仅在全部成功完成后删除——进程中途退出（含 daemon 内 Web 触发的接管）会留下残留
  journal，下一次 takeover/restore 检出后必须 warning 透出（CLI stderr + report.Warnings →
  Web 警告条）再以新记录取代：备份幂等保留、改写幂等，重跑同一操作即收敛，无需单独 replay。
  journal 写不进/读出错降级为 warning，不阻断操作（单文件原子写保证操作本身安全）；
- **写后回读校验（readback）**：每个客户端改写完成后立即用该模板的 drift 探针重读目标
  文件，探针读到的值不等于接管意图值即硬失败（`verify: post-write readback …`）——编辑器/
  渲染器静默没落 key 这类失败必须当场暴露，不能等 doctor 事后报漂移；无 drift 探针的模板
  与 mcp-scope 接管豁免（与 CheckDrift 同一规则）；
- 渲染幂等：重复 takeover 不产生重复段/键（replace-or-append / key set）；
- **重接管安全（语义匹配 + 去重）**：客户端会重写自己的配置文件（kimi-cli 把
  `[providers."model-proxy"]` 归一成 `[providers.model-proxy]`、手工编辑加 `export `
  前缀），重接管绝不能盲 append。TOML 编辑器（`internal/takeover/tomlkeys.go` 的
  key-path 解析）把目标名与文件里的 header 都解析成点分 key 路径再比较——引号
  风格（`"x"`/`'x'`/裸）、括号内空白归一后同一张表只认一个：首个匹配原地替换并
  归一回模板拼法，后续重复段（历史上坏 append 的残留）全部收敛删除；顶层键同
  理去重；`also_remove` 与 MCP 陈旧段清理同一语义。同名 `[[array]]` 表与**以 key 行
  定义（或经点分 key 隐式创建）的同名表**（`providers.mp = {…}`、
  `providers.mp.base_url = 1`、父路径上的内联表 `providers = {…}`）都是硬冲突：
  在其上写普通表段会重复定义 key（TOML 直接解析失败），编辑器 fail-closed 报错、
  文件保持不动（key 行冲突按 TOML 表定义规则判定——目标自身段/更深层段内的
  body key 与点分旁系下的新子表是合法写回，不误拒）。行扫描器跟踪多行字符串
  （`"""`/`'''`）与跨行数组（未闭合 `[ ]` 计深）：其中的 header 形行与 `[` 行首行是
  值内容，不参与段匹配与段边界判定；UTF-8 BOM（U+FEFF，Windows 记事本
  「UTF-8 with BOM」）在每个编辑器入口剥除、写回时原样保留——BOM 不致盲匹配、
  无变化时字节不变；MCP 陈旧段清理保留原行尾（CRLF 文件零删除时字节不变）。注意语义边界：未加引号的点分
  id（`models.glm-5.3-flash`）在 TOML 里是另一张表，不与引号形式互配。env 编辑器
  同契约：受管 KEY 的重复行与 `export ` 前缀收敛成单行规范形。doctor 的
  toml 漂移探针同样按语义找段，客户端改拼法不误报；
- 漂移探针模板驱动：json 用 `drift_path`，toml 有 `model_provider` top_key 时
  codex 式（选择器 + 段 base_url）否则 kimi 式（首个段 base_url），env 取渲染值
  等于 base_url 的键；无探针信息的自定义模板显示 `(no drift probe)`。json 探针
  穿越数组时按元素的 `providerId`（zcode 规则数组）或 `vendor`（workbuddy 自定义
  模型）匹配我们管理的条目——UI 可能重排，不靠位置索引；workbuddy 的全部自有条目
  共享同一 url，首个 vendor 命中即正确探针。纯 map 路径行为不变。
