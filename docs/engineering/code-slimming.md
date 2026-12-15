# 代码精简与重构操作手册（Code Slimming Playbook）

本文档沉淀 `model-proxy` 多轮代码与测试减脂实战中验证有效的分级策略、硬锚点清单、AST 批量操作手法与回归验证流程。适用于后续的死代码清理、模块收敛、过度设计降维与测试体量治理。

> 门禁命令与覆盖率/时序基线以 [testing.md](testing.md) 为准，本文不重复其定义。

---

## 1. 四档推进顺序（先稳后狠，绝不混做）

每次治理按风险由低到高分档执行，**禁止把"清理死代码"和"砍功能/改契约"混在同一个变更批次**：

1. **第一档：纯死代码与过往兼容层**（零争议、优先做）
   - 零调用端点/函数、废弃配置键/查询参数、旧迁移兼容字段、过期手工脚手架。
   - 删除前做全仓引用确认（含 `internal/web/assets/` 前端、`CLI.md`、`docs/`、`internal/archtest/`）。
2. **第二档：零功能损失的架构收敛**（对外行为不变、收益最大）
   - 合并为历史隔离拆出的薄中间包（如合并只被单方调用的转发子包，消除跨包回调胶水）。
   - 收口重复的横切样板（如 CLI 侧统一 HTTP/JSON 客户端、运行态多维度状态评估合批为单锁调用）。
   - 合并前先对照 `docs/architecture/overview.md` 与 `internal/archtest/architecture_dependency_dag_contract_test.go` 确认依赖方向合法。
3. **第三档：过度设计降维**（必须逐项由人拍板）
   - 对照代理的真实规模与威胁边界，将脱离主职责的重型子系统收回最小清晰实现（如用直写索引 + 轮转/压缩/过期替代分布式存储引擎；用直接映射替代通用模板 DSL 与事务日志）。
   - **硬规则**：列出"过度设计项 + 保留能力 + 删除部分 + 替代方案"的对照清单，由维护者逐项拍板后再动手，**绝不擅自裁剪可见功能**。
4. **第四档：测试资产减脂**（零覆盖率回退、零断言弱化）
   - 仅移除有严格证据链的重复用例、合并按特性历史叠加的碎片测试文件、抽提重复夹具。

---

## 2. 动刀前必查的 5 类硬锚点

在删除、重命名或合并任何文件/测试前，先扫清以下 5 类隐性依赖，避免改完触发连锁返工：

1. **架构守卫与快照白名单（`internal/archtest/`）**
   - `timing_discipline_contract_test.go` 的 `testSleepSnapshot` 按 `(文件路径, 顶层函数名)` 双向精确锁 `time.Sleep` 计数。
   - **省力技巧**：合并测试文件时，保留被白名单点名的文件名作为合并目标，并将被锁函数留在原文件内，即可实现 **0 处 `archtest` 修改**。
   - `architecture_dependency_dag_contract_test.go` 与各类 owner/callsite 契约受红线 5 保护，禁止靠放宽守卫迁就重构。
2. **文档锁定的契约测试表**
   - `docs/engineering/testing.md` 中的「转发管线端到端契约（forward e2e）」表、`CLI.md` 末尾的「契约改动清单」明确点名的锁定测试**不得当作重复用例误删**；如其所在文件合并改名，必须同步更新文档路径。
3. **子进程自调用与源码自读钩子**
   - `-test.run=TestHelperProcess`、`TestDeepSeekChildProc`、`TestStopDaemonHelper` 等自孵化子进程入口函数名严禁改名。
   - 源码自读测试（如 `os.ReadFile("subprocess_test_support_test.go")` 按缩进正则解析分发映射）依赖固定文件名与格式，保持该文件原样不动。
   - 含 `runtime.Caller(0)` 定位仓库根目录的测试可移动，但需核对相对层级及报错提示文案。
4. **平台构建标签与包声明隔离**
   - 带 `//go:build !windows` / `//go:build windows` 等构建标签的文件（如 `detach_unix_test.go`、`detach_windows_test.go`、`supervisor_lifecycle_test.go`）必须保持独立，**禁止**并入无标签文件。
   - 同目录下 `package foo`（白盒）与 `package foo_test`（黑盒）分组独立合并；`TestMain` 与包级 `init()` 在合并时确认全包唯一。
5. **跨层测试的真实覆盖归属（反直觉陷阱）**
   - 表面看似"双层重复"的测试常常覆盖不同生产代码：例如 `internal/web` 的 Handler 测试注入 `readAPIStub`/`commandFake`，只有 Service 测试真正执行 `*AdminService`；`internal/app` 的 E2E 测试覆盖 `internal/app` 自身接线代码，`internal/forward` 单测无法替代。
   - **删除准入门槛**：每条 `DELETE` 候选必须具备三段证据——`待删用例` → `严格覆盖它的保留用例` → `证明无任何独特断言或生产代码分支丢失`。缺证据一律保留。

---

## 3. 标准执行流水线

### Step 1：记录基线
在动手前记录目标包的量化基线（文件数、测试/生产 LOC、`go test -cover -count=1` 覆盖率与耗时），作为验收对照：

```bash
go test -cover -count=1 ./internal/<pkg1> ./internal/<pkg2>
```

### Step 2：并行只读审计（先看清再改）
对大规模目录（如数十个碎片文件），按包/领域并行做只读审计，产出结构化清单：
- **带证据链的 `DELETE` 列表**（精确到 `file:TestName` 与覆盖它的保留用例）；
- **重复夹具清单**（同包内功能等价的临时文件写入、stdin/stderr 捕获、stub server、fake proxy 等）；
- **文件合并分组表**（按包名、build tag、硬锚点与 import alias 一致性分组）。

### Step 3：AST 工具化执行，减少手工搬运错误
批量裁剪声明和合并 Go 文件优先用短小的 `go/ast` / `go/parser` / `go/format` 一次性脚本（放临时 scratch 目录，不入库）：
- **删声明**：按精确顶层 `FuncDecl`/`TypeSpec` 名称裁剪，连带其前置 doc comment 一并移除，不误伤相邻代码。
- **合并文件**：解析同包多文件，自动汇总去重 `import` 并 `go/format` 格式化；遇到**同 import path 使用不同 alias** 或**非首文件含 `//go:build`** 时**直接 fail-fast**，在源头拦截冲突。
- **重要提醒**：`go run` 不接受 `*_test.go` 作为参数，先 `go build` 编译工具二进制再调用。

### Step 4：单包快回路验证
每完成一个包的清理/合并，立即跑单包覆盖率比对，确认：
- 编译通过且无残留未用 import；
- 覆盖率与 Step 1 基线持平（**0.0% 下降**，且满足 80% 底线）。

### Step 5：僵尸代码与过期文档反扫
1. 跑 `./scripts/static.sh`：重点利用 `staticcheck` 的 `U1000` 清理删除测试后遗留的孤立 helper，并确认 `dupl` 保持 `0/0`。
2. 按 `git status` 中已删除/已合并的旧文件名反扫 `docs/`、`README.md`、`CLI.md`，清零全部过期路径引用（红线 6）。

### Step 6：大重构后的独立对抗式复核
凡涉及第一至第三档的大跨度生产代码重构（跨包合并、并发/状态机改写、大块功能移除），在收尾前必须做一轮**多视角只读复审**：
- 对每个疑似回归点，**先写最小复现单测证伪或坐实**，再做最小修复，不靠肉眼猜测；
- 核对是否存在未清理的工作区脏文件或误改（例如保持用户既有本地配置修改原样）。

### Step 7：全仓交付门禁
按 [testing.md § 验证时机](testing.md#验证时机) 集中跑完一整轮终验：
- `gofmt -w . && git diff --check`
- `go vet ./...`
- `./scripts/static.sh`（`staticcheck`、`errcheck`、`dupl 0/0`、`govulncheck`）
- 跨平台构建（`linux/amd64` + `windows/amd64`）
- `./scripts/cover.sh`（确认全仓与分包覆盖率无回退，清理 `cov.out`/`coverage.html`）
- `go test -race -shuffle=on`（覆盖全部受影响包与 `./internal/archtest`）
- `CLICOLOR_FORCE=1 go test ./internal/display ./internal/cli -count=1`（改动 CLI/display 时）

---

## 4. 不可突破的红线

- **只删不增**：允许抽提共享测试夹具或收口重复胶水，但不得借精简之名引入新抽象层、新配置开关或新框架。
- **行为与断言等价**：禁止通过删弱断言、放宽错误匹配、加无条件 `Skip` 或放宽 `archtest` 让构建变绿。
- **防反弹门禁**：回归测试一律就地追加到所属领域的既有 `*_test.go` / `*.test.mjs` 并复用既有夹具；禁止新建按审查事件或单 bug 命名的碎片测试文件（`internal/archtest` 的 `TestNoEventNamedTestFiles` 在 CI 强制拦截 `review_repro` / `repro_*` / `fix_*` / `bugfix_*` 等命名）。确需新增的升级过渡兼容层须在注释注明退出条件，过窗即按第一档整块删除。
- **三方同步**：生产代码、测试、文档/契约清单在同一轮内同步闭环。
- **保护工作区**：只动本次任务范围，绝不顺手回滚或清理其他未提交改动。
