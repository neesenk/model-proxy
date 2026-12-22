# AGENTS.md - model-proxy 仓库规则

本文件只保留全仓硬规则和文档入口。精确实现契约在 `docs/` 专题文档；目标目录中更近的 `AGENTS.md` 优先。`CLAUDE.md` 指向这里。

## 定位与边界

model-proxy 是单进程模块化单体：根 `package main` 只负责进程入口，`internal/app` 是组合根，`internal/forward` 拥有请求转发管线（snapshot + HTTP 请求 → 响应 commit 或终态错误），`internal/cli*` 拥有命令和进程生命周期，其余 `internal/` package 各自拥有领域实现，`internal/web` 拥有 Web/API transport。完整 owner 与依赖图见 `docs/architecture/overview.md`。

## 红线

1. 每个请求只捕获一次 `RuntimeSnapshot`；异步分支只能使用该快照，禁止重读 reload-owned 状态。
2. 跨域取锁遵守 [运行态锁顺序](docs/architecture/runtime-state.md#锁顺序)。状态锁内只做内存操作，禁止反向取锁。后台任务必须有 owner、stop、wait 和 final flush。
3. nil runtime impl、请求/响应转换失败必须 fail-closed；凭据不得进入 config、代码、日志、测试输出或文档示例。
4. pin/force-provider 是硬选择，不得跨 route failover。
5. 模块边界只进不出；直接仓库依赖和关键 owner/callsite 由 `internal/archtest` 的闭合契约保护，不能只放宽测试来迁就实现。
6. 实现、测试、文档和示例必须同步；用户可见变化更新 `README.md` 与 `config init` 内置模板（`internal/config` 的 `DefaultConfigYAML`；仓库根 `config.yaml` 是本机配置，不入库），内部契约更新对应专题文档。

## 文档路由

只读取当前任务需要的文档：

| 范围 | 权威文档 |
|---|---|
| 全局架构、owner、配置边界 | `docs/architecture/overview.md`；配置陷阱另见 `docs/engineering/pitfalls.md` |
| forward、failover、cooldown、runtime、账号池 | `docs/architecture/routing-and-failure.md`、`docs/architecture/runtime-state.md`、`docs/architecture/provider-pools.md` |
| request routing、catalog、implicit routes | `docs/architecture/request-routing.md` |
| 协议转换、Provider、凭据/login | `docs/architecture/protocol-conversion.md`、`internal/provider/AGENTS.md`、`docs/backend-contracts.md` |
| request log、live | `docs/architecture/observe.md` |
| MCP 网关（mcp: 配置、/mcp/ 端点、会话粘滞） | `docs/architecture/mcp.md` |
| Web/API/UI | `docs/web-api.md`；前端硬规则另读 `internal/web/assets/AGENTS.md`，页面/组件实现细节见 `docs/frontend.md` |
| CLI、serve、daemon、进程生命周期 | `CLI.md`、`docs/architecture/overview.md`、`docs/engineering/pitfalls.md` |
| 测试、覆盖率、构建、架构 guard | `docs/engineering/testing.md` |
| 代码精简、冗余清理与测试资产合并 | `docs/engineering/code-slimming.md` |
| takeover | `docs/client-takeover.md` |
| 有意行为的索引（规则与取舍在所属模块专题，编号不变） | `docs/decisions/intentional-behaviors.md` |

## 工作规则

- 先读取上表中的相关专题及目标目录最近的 `AGENTS.md`，不要把领域契约复制回根文件。
- 保留用户和其他任务的现有改动；未经要求不 commit、push、reset 或清理工作区。
- 重启运行中的 `serve` 用 `scripts/restart_serve.sh`（`--build` 构建先行、快照 `model-proxy.old` 再切换；`serve stop` → 等端口释放 → `serve daemon` 拉起 → 失败先 stop 再回滚旧二进制，一次调用内原子完成），禁止把停/启拆到两次调用——中间的下线窗口会断连把它当 LLM 网关的工具链；陷阱背景见 `docs/engineering/pitfalls.md` 条目 24b，手动等价模板见 `CLI.md`「手动重启」。
- 请求体、响应体、cookie、token、API key 等敏感数据只在必要范围内读取，不得写入日志、测试输出或文档示例。
- 一个事实只保留一个权威定义：实现契约进对应 `docs/architecture/` 专题，跨模块陷阱进 `docs/engineering/pitfalls.md`；有意行为的规则与取舍归所属模块专题（段首标 `（决策 N）`），`docs/decisions/intentional-behaviors.md` 只留索引，新增决策的做法见该文件开头。

## 测试核心约定

- 测试是行为与架构的可执行契约。bug 修复必须有回归用例；禁止靠删除/弱化断言、测试侧默认值、宽泛 fallback 或无条件 `Skip` 变绿。`Skip` 只用于明确的外部前置条件。
- 断言必须覆盖可观察语义：精确检查 status、终态、关键字段、身份和副作用，并优先解析结构化输出。源码/AST 测试只保护无法通过行为观察的 owner/wiring，且必须限定精确符号和调用点。
- race-clean 只是必要条件。并发和生命周期测试使用 channel、barrier、context、fake clock 或包内窄 seam，不用固定 `Sleep` 证明时序；不得遗留 goroutine、写真实 HOME、访问真实凭据/上游或向真实用户进程发信号。
- 纯行为测试跟随 owner package；跨模块 wiring 留在 composition/integration 测试。不要在 fixture 中复制生产实现或暴露可变全局测试 hook。coverage baseline/floor、race、跨平台构建和架构 guard 都是门禁，但不能替代语义断言。
- 回归测试就地归档：修 bug 或审查补测必须追加到对应领域/被测文件同名的既有 `*_test.go` / `*.test.mjs` 并复用既有夹具，禁止新建 `review_repro_test.*`、`repro_*`、`fix_*`、`bugfix_*` 等按事件/单 bug 命名的碎片测试文件（由 `internal/archtest` `TestNoEventNamedTestFiles` 守卫）。

## 验证

开发中只跑与当前改动有关的用例、包或单条架构守卫。全仓测试、race 矩阵、覆盖率、静态分析和架构巡检只在整个任务准备交付时，按改动范围集中验证一轮。必跑门禁、结果复用和纯文档检查见[验证时机](docs/engineering/testing.md#验证时机)。
