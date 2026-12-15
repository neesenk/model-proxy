# 客户端接管（Client Takeover）

`model-proxy takeover` 与 Web UI Takeover 页共用 `internal/takeover` 的唯一实现：安全备份原客户端配置 → 幂等写入指向代理的模型与 MCP 配置 → 一键按备份还原。

## 内置客户端

固定内置 5 个主流编码客户端（`takeover.Clients()`），每个客户端对应一个固定协议与纯渲染函数（不再提供 YAML 模板引擎、用户自定义模板目录或 split 多变体拆分）：

| 客户端 | 协议 | 格式 | 主配置文件 | 独立 MCP 文件 | 附加文件 |
|---|---|---|---|---|---|
| `claude` | `anthropic` | `json` | `~/.claude/settings.json` | `~/.claude.json` (`mcpServers`) | — |
| `codex` | `responses` | `toml` | `~/.codex/config.toml` | 同主文件 (`[mcp_servers.*]`) | `~/.codex/model-proxy-models.json`（restore 时删除） |
| `kimi` | `openai` | `toml` | `~/.kimi-code/config.toml` | `~/.kimi-code/mcp.json` (`mcpServers`) | — |
| `opencode` | `anthropic` | `json` | `~/.config/opencode/opencode.json` | 同主文件 (`mcp`) | — |
| `pi` | `anthropic` | `json` | `~/.pi/agent/models.json` | `~/.pi/agent/mcp.json` (`mcpServers`) | — |

## 机制契约

- **备份与还原**：备份落在 `<configDir>/.model-proxy/<client>.bak` 与 `<client>.bak.meta`（记录 `backed_up_at`、`sha256`、`path` 与可选 `scope`）；独立 MCP 文件另存 `<client>-mcp.bak`（若接管前该独立 MCP 文件尚不存在，则记录 `<client>-mcp.created` 标记，不创建 `.bak`）。按 `scope` 精确落盘：`scope="model"` 只备份主配置、`scope="mcp"` 只备份/标记独立 MCP 文件；已有备份不覆盖，重复 takeover / Re-takeover 始终保留最初原件，并在 `.bak.meta` 中合并放宽 `scope`（如 `mcp` 后再以 `model`/`all` 接管会放宽为全量，以便漂移检测生效）。`restore` 先校验 `sha256`（meta 缺失/无 sha256 时降级告警后继续；不匹配则 fail-closed 拒绝）再原子写回并删除 `.bak`/`.bak.meta`，对 `<client>-mcp.created` 标记则删除新建的 MCP 文件与标记本身（`codex` 一并删除 `model-proxy-models.json`）。
- **原子写与权限保留**：所有写入通过同目录 temp + `Sync` + `Chmod` + `Rename` 完成，保留原文件权限位（新文件默认 `0600`）。
- **旧版本留下的备份**：上一版本按所应用的协议变体命名备份（`pi-openai`、`pi-responses`、`opencode-openai`、`opencode-responses`），并支持已移除的客户端（`gemini-cli`、`hermes`、`stepcode`、`workbuddy`、`zcode`，含其 `-openai`/`-responses` 变体）。这些名字仅可还原（`internal/takeover/legacy.go`）：`restore pi` 在没有 `pi.bak` 时先全量校验再还原所有存在的变体备份，主名备份存在时（旧版 `--mode split` 并存场景）也会一并还原缺口部分并清理同客户端的残留变体标记；`restore all`/`restore` 同时还原已移除客户端的备份；`restore zcode`、`restore pi-openai` 可按名还原；drift 把变体备份视为已接管。`takeover pi`/`takeover opencode` 在只有变体备份时拒绝执行并提示先 `restore`——否则新备份会把仍指向代理的文件当作「原件」保存。上一版本 `created:true` 的备份按「删除接管时新建的文件」还原。
- **安装判定与批处理**：`ClientInstalled` 检查主配置文件是否存在；`takeover all` / `restore all` 跳过缺失文件或无备份的客户端，单名客户端缺失返回错误。
- **范围与子集**：`TakeoverOptions` 支持 `Scope`（`""`/`"all"` 全部 / `"model"` 仅模型 / `"mcp"` 仅 MCP；`"all"` 归一为 `""`）及可选 `Models` / `MCP` 子集数组（Web 确认弹窗勾选；当 `Scope != "mcp"` 且显式传入空切片 `Models: []string{}` 时校验拒绝）。MCP 默认面 = 全部启用的 `mcp_routes` + 未被启用路由聚合的启用 `mcp` server；旧代理 MCP 条目按 URL 前缀清理，不碰用户自定义条目；`kimi` 重接管会清理不再选择的 `provider = "model-proxy"` 旧模型块。
- **可服务模型裁剪**：`ModelFactsFor` 仅输出 chat 可达路由（排除 decisions-only 模型如 `typesafe/jev`），并剔除全部目标被 `disabled_models.json` 禁用或全部目标所属 provider 未登录的路由（所有 provider 都未登录时保留全量以兼容首次 `config init`）。
- **Forward API Key 嵌入与预览脱敏**：启用 `web.auth.api_keys_file` 时，真实落盘自动嵌入首个 key（provider 块与 MCP `Authorization: Bearer` 头同路）；`PreviewWritesOpts` 使用同一组纯渲染函数在内存中干跑（零临时文件、零写盘；含 `codex` 在 `Scope != "mcp"` 且有选中模型时同步预览的 `~/.codex/model-proxy-models.json`），将当前 `api_keys_file` 中所有 key 脱敏回 `PROXY_MANAGED`，且仅在内容实际命中并脱敏了 key 时附带提示说明。
- **轻量漂移检测**：`CheckDrift` 对存在 `.bak`、`-mcp.bak` 或 `-mcp.created` 标记的客户端认定为已接管；仅存在 `-mcp.*`（无主配置 `.bak`）或 `.bak.meta` 记录 `scope: "mcp"` 时豁免模型指针漂移（`OK=true`），其余情况调用各自 Go 方法读取当前代理指针（`base_url` / `baseURL` / `ANTHROPIC_BASE_URL` / `model_provider`）并与期望值比对，供 `doctor --live` 与 Web UI `changed externally` 徽章（含 `current`/`expected` 详情）共用。
- **TOML 安全合并**：`codex` / `kimi` 复用 `SetTOMLTopKey` / `ReplaceOrAppendTOMLSection`（语义 key-path 匹配、保留注释/格式/BOM、对数组表/内联表冲突 fail-closed）。
