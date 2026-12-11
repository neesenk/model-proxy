# 测试与验证契约

## 适用范围

修改 Go 实现、构建脚本、并发状态机、Provider 或 Web UI 时按本文件选择验证范围。测试使用标准库 `testing`、`httptest`，不引入 testify。

真实代理上的交互式端到端验证（多轮 + 工具调用 + thinking × anthropic/chat/responses 三协议 ingress）不属于 Go 测试体系，用 `tools/agenttest`（基于 pi agent 接口，用法见其 README）；`tools/agenttest/e2e.mjs` 一键串联 `projects/` 下可插拔的真实 agent 项目、matrix 与后端日志/`/api/status` 分析。Go 单测不得依赖它或真实上游。

## 验证时机

- **开发中**用目标用例或受影响包验证当前改动。并发缺陷可定向跑 `-race` 复现，边界变更可用 `-run` 选择对应的架构守卫。测试评审和架构维护可以先读已有 CI 报告。缺少适用报告时，从本轮 diff、近期故障或上轮未决项选题。
- **整个任务准备交付时**，对最终工作树集中验证一轮。所有改动执行 `git diff --check`，涉及 `AGENTS.md` 或 `docs/` 时核对[文档修改检查清单](#文档修改检查清单)。纯文档任务至此完成。代码改动执行[基线命令](#基线命令)，再[按改动范围追加](#按改动范围追加)专项检查。需要本地补跑 `scripts/review_code.sh` 或用 `golangci-lint run ./...` 验证 depguard 时，也放在收尾。
- **同一任务的各轮修改和子任务共用验证结果**。本地或 CI 的成功结果，只要检查输入（含未提交改动）、范围和构建配置一致，就直接复用。例如，全量 `go test ./...` 已包含 `internal/archtest`，各审查工具的输出可直接从巡检脚本日志读取。失败先定向定位。收尾只补跑缺失、失败或因后续改动而失效的检查。

## 基线命令

代码改动的基线门禁从仓库根目录运行。

```bash
go vet ./...
go test ./... -count=1
go test -race ./... -count=1
gofmt -l .
scripts/static.sh
scripts/cover.sh
```

并发密集 package（per-request snapshot、reload swap、SSE fan-out、后台 flusher 所在的 `internal/app`、`internal/runtime/...`、`internal/targetexec`、`internal/guard`、`internal/accounts`、`internal/observe/...`）的快速 race 门禁由以下命令执行，适合提交前快速验证；全量 `go test -race ./...` 仍是权威门禁，不可被它替代：

```bash
scripts/race.sh
```

`scripts/cover.sh [threshold] [--no-enforce]` 生成 `cov.out` 和 `coverage.html`，默认列出低于 60% 的函数，并按 80% package baseline gate；profile 为 count 模式，另附「单路径块」清单——执行次数恰为 1 的覆盖块按文件聚合（covered 但没有第二个独立测试钉住该分支，是 Go 无原生分支覆盖下最接近的信号），top 文件即分支欠测 triage 的首选目标。该清单是报告不是门禁，其解析器与 floor 一样受 `--self-test` 契约覆盖。底层 `go test` 任一 package 失败、缺少预期 package 输出或缺少覆盖率百分比时，脚本必须非零退出，已有或不完整的 `cov.out` 不得形成假绿。无可覆盖语句的纯测试包（`[no statements]`，如 `internal/archtest`）是合法例外；有生产 statements 但无测试文件的包会打印裸 `coverage: 0.0%` 行，默认必须判失败，只有组合入口等确实无需包内单测的 package 才能显式列入 `scripts/cover.sh` 的 `no_test_exemptions`（当前仅根 package main）。历史上尚未达到 80% 的 package 不再使用可降到 0% 的 blanket exemption，而在 `coverage_floor_for` 中逐包记录明确 floor；低于 floor 必须失败，达到 floor 但低于 80% 显示 `gap`，新增可靠测试后同步提高 floor。`scripts/cover.sh --self-test` 校验 coverage 行解析、普通 package 的 80% 合同，以及所有历史 floor 都拒绝 0% 和 `floor - 0.1%`。

普通 package coverage 是包内测试视角；composition/integration 测试对 owner package 的执行归因需要按需使用 `go test -coverpkg=<owner packages> <test packages>` 复核，不能用跨包执行率替代逐包 floor。daemon process、浏览器 OAuth/SSO、交互 stdin 和真实上游 FetchModels 属于外部 I/O 路径；其控制状态机必须通过包内窄接口、可取消等待或受控 subprocess/fake 验证，不得为 coverage 向外暴露无约束 production hook，也不得向真实用户进程发送信号。

## 静态分析门禁（staticcheck + errcheck + dupl + govulncheck）

```bash
scripts/static.sh
```

四个工具构成 `go vet`/`gofmt` 之外的静态门禁，全部由 go.mod 的 `tool` 指令锁版本、经 `go tool` 运行，无需全局安装（随 module graph 一起下载），CI 与本地同一条 `scripts/static.sh`：

- **staticcheck**（bug 模式 SA\*、简化 S\*、重复导入 ST1019、死代码 U1000，含 `_test.go`）：发现即修复；确属有意行为才在精确位置 `//lint:ignore <CheckID> <reason>` 压制（如 ST1005：面向用户的 config 错误文案以 `:` 结尾复述 YAML 键名、带句号的完整句引导）。现有压制点集中在 `internal/config`、`internal/login`、`internal/providerbuild`，新增压制必须逐点带理由。U1000 是删除死代码的信号，不是静音检查的理由。
- **errcheck**（未检查的错误返回）：只查生产代码（`-ignoretests`——测试桩的写入/解码由后续断言自证）；有意的忽略必须在调用点写成显式 `_ =` / `_, _ =`（drain 拷贝、best-effort 清理删除、fire-and-forget 通知）；约定俗成无可操作的符号集（deferred Body/Rows/Stmt/DB Close、handler 写已断连客户端、CLI 显示流 `io.Writer` 的 fmt 打印等）收在 `scripts/errcheck-excludes.txt`，逐符号带理由注释，极少扩充。errcheck 默认排除（Builder/Buffer 写、fmt 到 os.Stdout/stderr 字面量等）仍然生效。
- **dupl**（copy/paste 重复，threshold 120 token）：ratchet 门禁——克隆组数不得超过 `scripts/dupl-baseline.txt`，去重落地后同提交降基线（同 coverage floor 契约）；刻意新增重复必须升基线并说明理由。已知生产克隆候选（后续专门去重，不顺手做；以 `go tool dupl -threshold 120 ./internal ./scripts` 的当前输出为准）：`internal/provider` kimi_code vs opencode_go 的配额窗口解析，以及四处包内成对分支——`internal/observe/stats/flusher.go`、`internal/adjudicate/state.go`、`internal/app/guard_adjudication.go`、`internal/protocol/convert_responses_stream.go`；其余 22 组都在测试文件里（多为 per-provider 夹具孪生）。
- **govulncheck**（符号级依赖漏洞扫描——本项目是应用不是库，只对自身代码可达的漏洞生效）：每次运行从 vuln.go.dev 拉取漏洞库。

升级版本（`go get -tool <path>@<version>`）新增的检查必须与对应修复同一提交落地，不引入 baseline 文件之外的豁免或 check 级开关。

依赖例行升级由 `.github/dependabot.yml` 驱动（golang + github-actions，weekly、分组开 PR）——govulncheck 只覆盖可达漏洞，例行升级 PR 恰好是本仓 CI 门禁可独立验证的最小变更单元。

## 定期代码简化审查

PR 和推送到 `main` 时，CI 的 `Code review candidates` 步骤运行 `scripts/review_code.sh`，工具版本由 `go.mod` 锁定。本地复查按[验证时机](#验证时机)使用同一命令。候选列在步骤日志中供审查，分析失败时脚本以非零状态退出。

- `unparam` 扫描生产代码中未导出函数的签名，报告未使用的参数或返回值、实参恒定等情况。简化签名前先核对真实调用点和接口约束。
- `deadcode` 先从仓库的全部可执行入口扫描，再加入各包测试入口。只在第一份报告出现的函数可能承担测试职责；两份都命中的优先核查。删除前须按相关平台和 build tags 复核，例如 `GOOS=windows GOARCH=amd64 scripts/review_code.sh`，并核对兼容契约。
- `gocognit` 按认知复杂度列出前十个生产函数，供维护者挑选分支和嵌套较多的代码审查。
- `goda` 按包列出当前构建中 `internal/` 范围内的直接依赖。复核架构契约时，沿实际依赖核对职责归属。

仍可达的单实现接口或单调用包装需沿调用链审查。承担锁、资源回收、平台隔离或实际测试替身职责的抽象，保留其边界。

同一 CI 中，`golangci-lint` 按 `.golangci.yml` 运行 `depguard`，违反 [CLI 测试辅助包的导入边界](../architecture/overview.md#cli-与进程入口) 会使 CI 失败。本地使用 `.github/workflows/ci.yml` 固定的版本执行 `golangci-lint run ./...`。全仓依赖名单与调用点由下文的架构契约测试检查。

## 构建验证

```bash
scripts/build.sh
scripts/build.sh linux/amd64
scripts/build.sh --strip all
```

项目使用 pure-Go `modernc.org/sqlite`，跨平台构建为 `CGO_ENABLED=0`。涉及 build tags、平台探测、daemon 或文件路径时至少补 Linux/Windows amd64 build。

发布流水线（`.goreleaser.yaml` + `.github/workflows/release.yml`，tag `v*` 触发）改动后跑 `goreleaser check` 与 `goreleaser release --snapshot --clean` 验证，勿推送 snapshot 产物。

## Benchmark 约束

`go test ./...` 不执行 benchmark，坏掉的基准（fixture 失效、断言 Fatalf、测到错误路径）会长期静默失真——已有教训：四个转发基准曾因 nil model_map 一直在测"无路由错误路径"。规则：

- 改动涉及基准覆盖的性能敏感路径（转发、转换、quota/调度、request log）时，追加 smoke：`go test ./... -run='^$' -bench=. -benchtime=1x`，必须全绿。
- 转发类基准若经 HTTP round-trip，必须断言响应 status==200（否则可能在测错误路径）；断言语义必须可观察（如提取出的 model 值），不能只跑循环。
- 基准 fixture 必须代表真实流量形态（如 LLM 客户端的 model 是首个 key）；偏离现实的 fixture 会逼出错误的优化方向。

## 断言要求

### Auth headers

断言精确值，不只检查非空：

- codex：完整 Bearer、`originator=codex_cli_rs`、`ChatGPT-Account-Id`；
- deepseek/volcengine：两种协议路径都断言 Bearer 和 `x-api-key`；
- aqp：断言注入的**精确 key**（stub 按换新次数给 key 编号）与**换新次数**——「请求不等换新」「并发共用一次换新」只有次数能证明，非空检查证明不了；删除任一换新分支（后台到期、无 key 同步换新、401 强制）或把等待上界拿掉，必须使测试失败。

删除任一 header 设置代码必须使测试失败。

### Quota windows

quota parser 测试必须断言：

- Ultimate / Short 标记；
- Duration；
- ResetsAt；
- 最终 RemainingPct 来源。

### 429 refresh

使用可控 fake provider 的真实 `Quota()` 调用观察 refresh，必须记录并断言具体
provider 名，不能只断言调用次数；不得为此在生产结构体增加 test-only hook。

### Route side effects

forward 测试至少断言：

- 实际命中的 provider；
- 上游 JSON 中改写后的 model；
- 客户端 status/body；
- 需要时断言 failover metrics 或 health state。

### Stats buckets

宽 bucket 查询需要断言各 counter 的 SUM、`MAX(last_request_at)` 和 bucket start floor，并再次以 60 秒粒度查询，证明底层仍无损保存分钟数据。

### 结果顺序与用例顺序

按位置断言前，先确认接口保证的顺序，避免依赖 map 遍历或存储层偶然的返回顺序。
例如按秒倒序时，构造跨秒记录和两条身份不同的同秒记录，交换同秒记录的插入顺序再测（仓内范例：`internal/observe/requestlog/query_same_second_test.go`，请求日志两条读引擎的同秒等价）。
直接检查返回序列的秒值非递增，并核对同秒组的成员及各自出现次数。契约另有次排序键或承诺保留输入顺序时，才断言组内先后。
若实现违反顺序承诺，用该样本复现缺陷。用 `Sleep` 错开样本，或先对返回结果重排再验证顺序，都会掩盖错误。

怀疑测试依赖其他用例先执行时，在目标包运行 `go test -count=1 -shuffle=on`。记录失败时的 seed，
用 `-shuffle=<seed>` 重跑同一组用例，定位并隔离共享状态。

### Concurrency

race-clean 只是必要条件。并发测试还必须断言功能不变量，例如 reload 期间旧请求完成且后续请求命中新配置。

异步测试优先使用 channel、barrier、context deadline 或可观察状态同步；不得以固定 `Sleep` 证明异步工作“已经完成”或“没有发生”。流式读取必须设置 deadline，并同时断言读取错误、字节数和内容。

### 状态机

新状态机至少覆盖成功、硬失败、限频、取消和 reload/重启。

### 模块归属

叶子包的纯行为测试与实现放在同一模块目录；composition root 只保留跨模块行为和
HTTP/CLI 生命周期集成测试。例如 `internal/observe/events/hub_test.go` 精确断言
ring cap、detached snapshot、取消订阅、慢消费者丢弃和终态查询；`internal/app` 只验证
forward 事件发布语义及 `/api/events` SSE 契约。测试不得为读取内部状态
而恢复根包 type alias、访问模块互斥锁或暴露 test-only 生产接口。

根包只保留进程边界测试（`main_test.go` 的 build version 注入、`cli_serve_test.go`
的 log_level 过滤），不再保留领域行为测试。CLI 子命令与进程生命周期集成测试归 `internal/cli`
（os.Exit/log.Fatal 命令经 subprocess harness 覆盖：共享实现在
`internal/cli/clitest`（`HelperProcess` / `RunCLI*` / 共享 fixture），每个命令包以
自己的 `TestHelperProcess` 注册本包 handler）；`app.NewRuntime`
装配行为测试归 `internal/app/runtime_test.go`；架构 AST 契约测试归
`internal/archtest`（纯测试包，经 `repoRoot` 定位模块根，调用点写模块根相对路径）。
跨文件共享 fixture 只保留在各包的 `*_test_support_test.go`，不得复制 helper 或
把 test-only hook 塞回生产结构。一个文件只覆盖一个清晰领域时不按行数强拆；
当同一 catch-all 文件混合 HTTP status、配置、账号、登录等独立契约时，必须按
领域拆分，并保持原测试名、断言与 cleanup 语义。

Provider 的 `Usage`、`Quota`、fetch/parse、认证和显示格式测试直接归
`internal/provider/*_test.go`；组合层（`internal/app`/`internal/cli`）只验证 YAML/账号池/build dispatch/CLI 输出等组合行为，
不得在 `_test.go` 重建已删除的 `show*Usage` / `fetch*Quota` 兼容函数后重复测试。

### 架构 DAG 与交互合同

`internal/archtest/architecture_dependency_dag_contract_test.go` 必须枚举全部生产 `internal` package，并按
`docs/architecture/overview.md` 的闭合 allowlist 检查直接仓库依赖和无环性。新增
`internal` 目录必须显式分类；不得通过跳过目录、只扫描部分文件或给未知 package
隐式空规则形成假绿，也不得使用 dot/blank repository import 绕过 matcher。依赖变更
应缩小或保持边界；确需扩大时先更新权威架构契约并说明 owner 关系。

生产包的 `_test.go` 不受 DAG import policy 检查（只有测试文件、没有生产文件的目录是例外，其测试文件
照查）：测试依赖历来比生产宽（fixture 需要跨包构造），「依赖图闭合」只在生产维度成立。要收紧，先改
`architecture_dependency_dag_contract_test.go` 的分类逻辑并同步本节。

外部依赖契约（`internal/archtest/architecture_external_imports_contract_test.go`）补上
DAG 之外的两条边：`internal/` 下所有 `.go` 文件（含测试）的外部 import 必须命中
闭合的 `externalImportAllowlist`（逐前缀带理由注释——depguard 的角色，仓内实现，
防 coding agent 静默长出依赖图）；`internal/testsyn` 等测试专用包只能被 `_test.go`
文件引用。stdlib 恒放行，`model-proxy/` 内部边归 DAG 管。守卫带合成正负对照
（合法形状放行、禁入 import 与生产文件引 testsyn 必红）。

架构交互 guard（`internal/archtest`）必须解析 Go AST/类型形状，断言构造器或 mutable owner 的精确生产
callsite；不能用注释/字符串包含、只断言“至少一次”，也不能只检查预期文件而不扫描
其他生产文件。受保护 owner 符号的引用必须保持已审查的直接形态：root 函数只允许
裸标识符调用，imported 构造器只允许 `pkg.F(...)`，imported 类型只允许 `pkg.T{...}`
或直接函数签名引用，受保护方法只允许 `receiver.Method(...)`。function value
（`f := pkg.NewPlan`）、method value（`fn := runtime.Execute`）、type alias
（`type E = pkg.Executor`）与 method expression（`(*pkg.T).Execute`）都计入引用点
集合，从而破坏 owner 唯一性断言而失败。通用 guard helper 要有 synthetic
positive/negative control，证明它既能接受合法图/调用点，也能抓到未知 package、越级
边、环、重复 owner 或上述 alias/method-value 绕过。跨调用的数据流合同必须从构造/执行赋值推导接收者，不能硬编码局部变量名或仅
比较词法先后；executor 必须使用对应 attempt 的 runtime，重试与选择器调用都使用请求开始时捕获的快照。静态合同只防止结构漂移，不能替代对应
HTTP/CLI、reload-generation、shutdown order 和并发行为测试。

Web transport 的 HTTP routing、JSON presentation、asset serving、login session
store 和 task owner 测试归 `internal/web/*_test.go`；`internal/app` 只保留真实应用
`ReadAPI` / `CommandAPI` 适配、mux composition 及 Web 与 daemon/Proxy lifecycle
的集成行为。测试通过端口和 HTTP 结果断言，不得让 `internal/web` import root 或为
读取 session/task 内部状态恢复 root-private hook。

协议转换后的客户端字节、client cancel、reload generation 与 live event
集成测试归 `internal/app` 和 `internal/targetexec` 各自的行为边界。

请求日志分两层。落盘 sink 的 writer rotation/权限、异步 drain/drop、retention/磁盘护栏/prune 与
zstd 冷层归档单测归 `internal/observe/logfile/*_test.go`；其上的 Logger 包装（入队丢弃、
关停排空、热窗透传）、Record 构造、header allowlist、top-K 查询、Summary 脱敏与查询
聚合单测归 `internal/observe/requestlog/*_test.go`；通用有界流捕获归
`internal/transport/bodycapture/reader_test.go`。`QueryIndexedMetadata` 的索引过滤、usage
投影、diagnostics/routing 保留与 body/header 剥离由 `index_query_test.go` 覆盖；CLI
`routing report` 只保留报告聚合测试，`internal/archtest` 禁止 `internal/cli/diag` 直接
import SQLite。`internal/app` 只保留原始请求体与上游改写
body 的映射、协议转换后客户端字节、HTTP list/detail 脱敏、replay 拒绝截断、
历史 Shadow 记录兼容以及 shutdown drain 顺序的集成测试。列表测试必须同时断言
request body、response body、response headers 均不出现，不能只检查其中一项。

route selector 的请求画像构造归 `internal/forward/selector_test.go`。
`internal/app` 只保留真实 resolver/target plan、reload generation、target
policy、stream/client response、metrics/events/request log 和 lifecycle drain 集成。

SQLite stats 的 schema/additive migration、legacy import、minute/agent upsert、
retention、raw/wide/calendar 查询与 query plan 测试归
`internal/observe/stats/*_test.go`；账本重建 SQL 与请求日志索引 schema 的契约由
`r6_ledger_rebuild_index_contract_test.go`（`stats_test`，用真实 `requestlog.Indexer` 建库跑一次
重建）钉住，迷你夹具只服务行为分支。`internal/app` 只保留 metrics/tokens/agents → flusher
投影、失败分钟批次重试、reset-vs-flush、Proxy final flush/Store close、HTTP JSON
shape 和 CLI 显示集成。宽 bucket 必须逐字段断言所有 additive counter、
`MAX(last_request_at)`、平均值与 bucket floor；shutdown 测试需重开数据库证明
final delta 恰好落盘一次，并覆盖一次瞬时 final-flush 失败后的 retry window；
持续失败测试必须证明 pending batch 有界、最早时间边界稳定且合并后累计量不丢；
SQLite 写锁测试必须证明 Store 的短 busy timeout 将单次锁等待限制在 1 秒内，
另以可取消 sink 证明 shutdown context 的 retry window。reset 测试需证明历史与
三个 counter 同步清零且首个 post-reset delta 不重复。Stats/Agents/Analytics
HTTP 测试必须覆盖筛选参数接线、nil Store 空数组与 Store 错误 500，CLI
`--json` 必须断言响应 body 字节级透传。

探测执行的纯测试归 `internal/probe/*_test.go`：`Do` 的请求构造配方
（Accept/BodyLimit、`/v1/messages` 的 anthropic-version 预置）、
max_completion_tokens 改名重试、`ProbeModelProtocols` 的三腿 base/body 规则
（未配置 base 的腿不探、impl 方言 body 优先、按腿重试）、`ProbeModels` 的
批量 fan-out（输入顺序保持、模型级并发上限）与 `PickModel` 的
选取顺序。wire capability 的 verdict JSON、freshness、provider 级与模型级
HTTP status 分类（`ClassifyStatus`/`ClassifyModelStatus` 表驱动）、两级协议
选择矩阵（`Resolve`/`ResolveModel`）、detached snapshot、404 纠正、按当前
provider/base URL 恢复，以及 ModelStore 与 model_caps.json 文件 round trip
的纯测试归 `internal/runtime/wirecap/*_test.go`（store_test.go、
modelstore_test.go）；`internal/app` 保留真实 HTTP probe、认证/header、
boot/reload 探测 pass（wirecap_test.go、modelcaps_test.go，含 fingerprint
变更重探、unknown 腿重探、ProtocolHint 合成矩阵）、forward 的两级协议选择、
runtime 404 纠正（provider 级与模型粒度）与持久化 round trip 的集成测试。
恢复测试必须覆盖“未知 parent + 空 base URL”不得被缺省 map lookup 误接纳。
CLI 侧的矩阵探测保留/丢弃判定、PROTOCOLS 列渲染与 model_caps.json 只读
投影（fingerprint 门控、畸形文件静默降级）测试归
`internal/cli/models/*_test.go`。daemon 孪生 `POST /api/models/refresh`
的 legacy 同步端口（fetch+探测+写 config+reload+缓存替换、全失败/impl 缺失的
unvalidated 安全网、reload 失败恢复 .bak、并发 provider 编辑冲突）测试归
`internal/admin/models_refresh_test.go`；生产走的异步 job——同步阶段先出 diff、known-dropped
默认跳过与 `force`、transient 新模型不入 config、已配置 transient 的重试轮——归
`internal/admin/models_refresh_async_test.go`，HTTP 接收与关停期接收失败（503）归
`internal/web/handlers_command_async_test.go`，transport context
接线归 `internal/web/handlers_command_test.go`，ModelRefreshRuntime/ModelCapsReplace
端口装配与 reload 前 fingerprint 拒绝归 `internal/app/proxy_read_view_test.go`。

配置锁等待取消归 `internal/configedit/lock_test.go`，
Provider 模型列表 HTTP 取消归 `internal/provider/models_context_test.go`。

generation-scoped health、sticky、pin、model lock、paramBlock、spread、quota、
schedule、persist/dashboard snapshot 的纯状态机测试归
`internal/runtime/manager*_test.go`。必须精确断言 generation 替换清理集合与 pin
保留、旧 generation mutation 拒绝、half-open 生命周期、429 horizon/kind、
model/param 隔离、quota 嵌套 slice 深拷贝、schedule commit gate、resolver spread
gate、quota projection 与 health/pin/sticky/spread 的单锁决策、Dashboard
PreviewOrder 的 order/sticky/facts parity 与无 mutation，以及并发 snapshot 的
generation 与内容不会混代。`internal/app` 只保留真实
forward/reload/HTTP/CLI/persistence/quota poll 编排；集成测试通过公开行为
或 detached snapshot 断言，不得访问 Manager mutex 或恢复第二份内部 map。

### 时序纪律契约

时间不得作为同步原语。本节是政策的唯一权威定义，执行在
`internal/archtest/timing_discipline_contract_test.go`（快照门禁，同
`scripts/cover.sh` 的 floor 模式）：

- **生产 `time.Sleep`** 只允许有界退避/节流（仲裁必须是信号、锁或 O_EXCL 等
  同步原语），精确登记；新增即 FAIL。
- **生产 `.ModTime`** 是文件状态观察值，不是互斥依据；凡「看起来陈旧就破坏
  互斥」的恢复路径必须有存活证据（pitfalls #40 池锁 PID 探活先例）。新增
  即 FAIL。
- **测试 `time.Sleep`** 按（文件, 顶层函数）登记数量：增加即 FAIL——先改成
  确定性同步（channel/barrier/轮询可观察量/决策相对窗口；被测延迟本身除外，
  如 TTFT hold、节流阀输入、慢腿现象）；减少也要收紧快照防基线漂移。
- 契约用 `MP_TIMING_REGEN=1 go test ./internal/archtest -run
  TestTimingDisciplineContract -v` 再生成当前清单，diff 审查后粘回 allowlist；
  新登记条目须附分类注释。采集器有合成正/负自控。
- `time.After` 的短窗窥探（超时即通过/证明未发生）与 Sleep 同罪但不可靠
  AST 判定，不在自动门禁内：新增亚秒级 `time.After` 窗口前先考虑确定性
  替代（join 后断言顺序、生产锚点 + 容差、channel 交棒）；现存 5 处
  （protocol_fault 心跳节拍、lifecycle/loopback 非发生窥探、
  target_pipeline 收集窗、keepalive 静默期）为已审计快照。

### 并发测试模式目录

并发测试的先后顺序必须来自同步，不来自时间（§时序纪律契约划禁区和门禁，
本节是正面目录——该用什么）。共享原语的权威提供者是 `internal/testsyn`
（`WaitUntil`/`WaitUntilFor` 轮询、`SlowRound` 对抗性慢轮注入、
`SilentPeerListener` 不读取的对端、`Goroutines`/`LeakCheck(For)` 泄漏核算）；新代码一律用它，各包存量
helper 在被触及时顺手替换。九个模式（每条带本仓真实范例）：

- **P1 轮询可观察量**：循环内先查谓词再退避（`WaitUntil`），顺序来自被轮询
  的可观察状态。范例：`awaitCommitMetrics`、`awaitRouteStats`。
- **P2 channel 交棒**：started/release/gate 门制造确定性交错，不睡出巧合。
  范例：`blockingQuotaProv`、wirecap serialization 的 `wireProbePending` 轮询。
- **P3 happens-before 断言**：等"完成信号物"落地（如 ring 的 `Cached` 条目、
  end 事件）之后，非发生断言才被同一同步边结算。范例：adjudicate 三处
  cached-replay 用例、`TestEmpty200_ClientCancelNoLock` 的 end 事件交棒。
- **P4 决策相对窗口**：时间输入锚定在决策时刻（fake 返回 `now.Add(w)`），
  分支在构造上为真，与在途轮次耗时解耦。范例：forward harness 的
  `earliestIn`（pitfalls #36 之后的修正形态）。
- **P5 下界断言**：join 之后断言耗时 ≥ 被测窗口——cancel 与 return 同点时，
  一条断言同时证明"等满"与"未提前"。范例：probe latency。
- **P6 join/barrier 汇合**：`wg.Wait`/channel close 之后再断言，绝不裸
  goroutine 断言。
- **P7 定向重复**：时序相关用例交付前 `go test -race -cpu 1,2 -count=N`
  定向重复——`-cpu 1` 的 syscall 返回点调度两次抓到默认调度抓不到的竞态
  （modelcaps persist 自采纳、forward 窗口）。
- **P8 对抗性慢轮**：窗口类测试用 `testsyn.SlowRound(≫窗口)` 再跑一遍，
  证明行为与轮次耗时无关。当前只有 `testsyn` 自身的用例演示这一注入；仓内还没有窗口类
  用例接入它，首选对象是 selector CooldownRetries 的 300ms 验证。
- **P9 不读取的对端**：测"客户端写阻塞"时对端用 `testsyn.SilentPeerListener`
  （无缓冲 `net.Pipe`，服务端的第一个应答字节就已阻塞），客户端发完请求后不读；
  返回时刻用 P5 下界断言钉住（≥ 预算 + 尾宽限）。不要用内核 socket 配小缓冲区：
  不读取的对端在 `Write` 阻塞前能吸收多少字节是平台状态（socket 缓冲、自动调优、
  零窗口探测退避）——macOS 回环上实测 `SetWriteBuffer/SetReadBuffer` 提示不可靠，
  每个 32KiB 写隔几十毫秒仍能通过，短预算的用例约四成概率在写阻塞前就以别的原因
  结束。范例：`TestExecutorClientStopsReadingIsBoundedByUpstreamTimeout`、
  `TestForward_ClientStopsReadingIsBoundedByUpstreamTimeout`。

**回归红规则**：并发类 bugfix 的回归用例必须先在未修复代码上演示过失败
（提交信息注明"修复前 -cpu X / 注入 Y 可靠复现"），与时序契约的 REGEN
一样是显式动作——没有红过的回归用例无法证明自己有牙齿。

**泄漏核算**：生命周期类测试（构造了带后台 owner 的组件）在构造前取
`testsyn.Goroutines()` 基线，Close/drain 之后 `testsyn.LeakCheck`；当前在
生命周期重组的用例中逐步推广（"不得遗留 goroutine"红线的机器检查）。

## 禁止的弱测试

- 只有 `t.Logf`，没有断言；
- 只在循环体、`if found` 或 `if err == nil` 中检查内容，预期成功的用例遇到空结果、未命中或意外错误仍通过。先断言所需的条数、目标是否存在或 `err` 的值。
- 条件恒真（如 `len(got) >= 0`）、从 `got` 原样生成 `want`，或用指向同一可变对象的引用比较修改前后。预期值应独立给出，比较变更时先保存独立快照。
- 错误的 `&&` / `||` 使单侧成功即可通过；
- 使用 `Contains(x) || Contains(y)`，panic stack 也可能误通过；
- 只断言“有请求”，不验证 model/header/status；
- 直接构造 `Config` 来代替 YAML 加载测试；
- 创建 `NewProxy` 后不隔离 HOME/state path 或不 cleanup；
- 时间竞态只跑一次，不做定向重复。

优先断言精确值或解析后的结构字段。评审时指出用例实际经过的分支，以及哪种错误会使哪条断言失败。对存疑的关键断言，用受控反例确认它在预期位置失败。

## 单元测试定期维护

从上次成功巡检的提交检查到当前 `HEAD`，优先复核行为已变但测试未变的代码和偶发失败的用例。复查上轮未决项，并轮查一个长期未审的包。
首次运行或基线已不在当前提交历史时，从近期修复选题，再按本文「模型覆盖度 triage」用覆盖率报告建立基线。

- 用例因 fixture 过期、走错入口或提前返回而测不到仍有效的契约时，**修复用例**并用反例验证它能捕获原先漏过的错误。历史 bug 修复后仍须保留相应的回归覆盖。
- **删除退役用例前**，从权威契约、实现和变更记录确认行为已移除且无兼容义务。记录依据，一并清理仅供该用例使用的 fixture。
- **合并或移除重复用例前**，比较触发条件、入口、可观察结果和能捕获的故障。命中同一函数或相同代码行不足以证明重复。
  保留独有的边界、负例、并发条件和清理逻辑，并注明每个移除的测试由哪个测试或具名子用例承接。

巡检报告记录提交范围、涉及的包和测试名、验证结果及遗留问题。未发现问题时可以零改动结束。

## 按改动范围追加

| 改动 | 追加验证 |
|---|---|
| Web JS | `node --check internal/web/assets/app.js internal/web/assets/pure.js` + `node --test internal/web/jstests/*.test.mjs`（Go 侧 `TestWebAssets*` 驱动；无 node 时 Skip，`MP_REQUIRE_NODE=1` 时缺 node 必须 FAIL，CI 以该开关运行；glob 中的浏览器 e2e 默认快速 Skip——耗时 UI 自动化是按需门禁，见「UI 浏览器 e2e」节，`MP_UI_E2E=1` 启用） |
| 并发、reload、持久化 | 定向 `go test -race -run ... -count=20` |
| build tags/平台代码 | Linux + Windows cross build |
| CLI 显示 | `CLI.md` 对应 stdout/stderr/exit code 测试 |
| Provider parser | 成功、错误、空 body、认证隔离 |
| SSE/转换 | client cancel、read error、trailing usage、逐字节输出 |
| 性能敏感路径 | `go test ./... -run='^$' -bench=. -benchtime=1x` smoke（见「Benchmark 约束」） |
| serve 重启脚本 | `go test ./scripts/restartserve -count=1`（真实二进制 + 真实 serve 进程，unix-only） |

## 测试数据安全

- 测试不得写真实 `~/.model-proxy`。
- state、credential、request log 使用 `t.TempDir()` 或显式注入 path。
- 后台 owner 必须提供 stop/wait；测试通过 `t.Cleanup` 关闭。
- 普通功能测试统一使用 `newTestProxy`；它在构造前注入独立 state path，并自动注册 `Proxy.Close`。`newTestProxy` 同时把 `p.catalogLoader` 替换为离线桩：`Reload` 的 models.dev 目录刷新默认不触网、不写共享测试 HOME（回归钉见 `TestReloadRefreshesCatalogThroughLoader`）；需要目录元数据的测试替换该桩或直接设置 `p.catalog`。需要验证重启恢复时使用 `newTestProxyAt` 显式共享同一个测试 state path，并在创建下一实例前关闭旧实例。仅验证生产构造器本身时可在隔离 HOME 下直接调用 `NewProxy`，并精确断言默认 state path。
- models.dev 目录的加载路径由 `internal/app` 的 `catalog_boot_test.go` 钉住：启动时磁盘缓存（不论新旧）先装入、超过 TTL 才后台刷新（`TestApplicationRuntimeServesTheCachedCatalogWhileItRefreshes` 走生产装配与进程内 models.dev stub，`TestStartCatalog*` 走 `catalogLoader` 桩），后台刷新在进程停止时中止（`TestCatalogRefreshStopsWithTheProcess` 不打桩加载器——被测的就是可中止的接线）；缓存读写内核归 `internal/catalog` 的 `source_test.go`（`TestLoadCachedServesAnyAgeWithoutFetching`、`TestFetchHTTPContextAbortsWhenTheContextEnds`）。等待一律用 channel，或 `BeginStop` 之后的 `Lifecycle.Wait` 作屏障——常驻的 guard 循环让未停止的 `Wait` 永不返回。
- models.dev 目录的「保持新鲜」由 `internal/app` 的 `catalog_refresh_test.go` 钉住：刷新失败后等退避再重试、到 TTL 自动换新（缓存写成「再过几十毫秒就过期」，不等待固定时长）、单飞、持续失败每个退避一次并随进程结束（泄漏核算）、无缓存时后台接手、守护进程拉取上限的接线（用 `catalogFetchTimeout` 缝缩短 + 进程内永不回应的 models.dev stub，不打桩加载器）、失败刷新不降级较新内存目录（`TestFailedCatalogRefreshDoesNotDowngradeNewerMemory`）。退避是否已过用直接改写 `catalogRetryAt` 表达，不靠等待；桩里「每次调用报一次到达」的 channel 发送必须对 release 也让步，否则断言失败时桩会永久卡住、`Close` 跟着卡住。经 `catalogLoader` 桩返回的目录要带真实的取回时间（`freshApplicationCatalog`）——`catalog.New` 的取回时间是零值，会被当成过期而招来一次后台刷新，和测试线程抢同一个变量。拉取的分阶段耗时归 `internal/catalog` 的 `fetch_progress_test.go`。
- 不涉及凭据语义的 `internal/app` 行为测试使用 `testProviderID`，不得借用 `static` 形成对账号文件策略的隐式依赖。必须从 YAML 加载真实 `provider_id: static` 的 reload/CLI 测试，使用 `useStaticProviderPools` 写入隔离 HOME 下的 plural pool；static 凭据边界本身则精确断言 missing、legacy、损坏/空 plural 均 fail-closed。
- 禁止在测试日志输出真实 token、cookie、prompt 或用户请求体。


## 协议转换的三层边界测试

协议转换（`internal/protocol/convert*.go`）在普通单测之外有三层补充覆盖，修改转换器时按需运行：

1. **黄金文件回放**（`internal/protocol/convert_golden_test.go` + `testdata/wire/<proto>_<provider|场景>.sse`）：目录下每个原始 SSE 流（按文件名前缀选源协议）喂给所有以该协议为源的转换器，断言不变量而非精确输出——不 panic、输出可解析为 SSE 帧、终态事件恰好一个、responses 目标 `output_item.added/done` 按 id+type 配对（failed 终态豁免）、无空 data 帧；以及**场景存活与语义断言**——输入流真实携带 tool call 或 reasoning 时，输出必须保留目标协议的对应形状；输入含非空正文或 reasoning 文本时，目标协议必须逐字保留；输入含正数 terminal usage 时，按各协议的 inclusive input/cache 口径归一后 input/output 必须精确相等，不允许按转换方向整体豁免。形状断言在压缩空白后匹配（zhipu 的 SSE JSON 带空格），标记精确化以防 `server_tool_use`、空 `tool_calls:[]` 误伤。种子为手写高保真流；真实上游流用 `model-proxy wire record <provider>` 录制进同一目录（每端点 text/_tool/_thinking 三场景；凭据来自 login，提交前人工审查脱敏，见 CLI.md §17）。
2. **Fuzz**（`internal/protocol/convert_fuzz_test.go` + `internal/protocol/testdata/fuzz/`）：`FuzzConvertRequest`（12 个请求/响应 converter 不 panic）、`FuzzConvertSSE`（6 个流式 transformer 不 panic、输出有界 `128×len+16KiB`，且终态唯一、clean/error 不混发、Responses added/done 配对）、`FuzzParseToolArgs`（确定性）、`FuzzSanitizeToolUseID`（确定性 + 字符集 `^[a-zA-Z0-9_-]+$`；空 id 的计数器占位是设计例外）。普通 `go test` 跑种子语料；真 fuzz 见「Fuzz 目标清单」。

3. **差分测试**（`internal/protocol/convert_differential_test.go` + `internal/protocol/testdata/differential/`）：输入流逐字取自 opencodex 测试（fixture 顶部注释注明来源文件），断言语义等价；有意分歧处（决策 10、11，索引见 `docs/decisions/intentional-behaviors.md`）按本仓语义断言并引用条目编号。

Fuzz 语料补充规则：`FuzzConvertSSE` 的 seed 阶段会从协议包读取模块根
`testdata/wire/*.sse`（≤64KiB）并全部加入语料；目录不可读或没有 `.sse` 时测试
必须失败，不能静默假绿。每次 `wire record` 录制的真实流自动成为 fuzz 输入，
无需手工同步。`internal/protocol/convert_golden_test.go` 还必须消费全部 `*.err`：
识别的 JSON error envelope 在每个跨协议目标下校验结构，HTML/空/未知 body
必须降级合成目标协议 envelope（携带截断原文），不得使转换失败（见下方 e2e 契约表）。

协议能力和语义边界还必须覆盖：已知不支持字段的客户端原生 400 与 compatible-target failover；tool_search_output 的 discovered tools 物化；citation 非流式/SSE 六方向；signed/redacted reasoning replay；prompt cache key/retention；previous_response_id 命中、miss 修复、TTL、重启恢复及仅 token-limit incomplete 可缓存。

## Fuzz 目标清单（`scripts/fuzz.sh`，手动定期）

种子随常规 `go test ./...` 跑（免费回归，crasher 语料提交后永久钉死）；探索性真 fuzz 用一条命令全量跑，默认每 target 15 秒、发版前 `scripts/fuzz.sh 120`。**新增 target 必须同提交登记本表和 `scripts/fuzz.sh`**；crasher 落在 `testdata/fuzz/<Target>/`，最小化、修复、连同语料文件一起提交。不变量锚定各面既有单元契约，不凭空发明：

| Target（包） | 锚定的不变量 |
|---|---|
| `FuzzConvertRequest`（protocol） | 12 个请求/响应 converter 任意输入不 panic |
| `FuzzConvertSSE`（protocol） | 6 个流式 transformer：不 panic、输出有界 `128×len+16KiB`、终态唯一、added/done 配对 |
| `FuzzParseToolArgs` / `FuzzSanitizeToolUseID`（protocol） | 确定性；sanitize 字符集 `^[a-zA-Z0-9_-]+$` |
| `FuzzParseWireSSE`（protocol） | wire 帧解析：错误⇒零事件、确定性、event 名与单行 data 必须逐字来自输入（recover 只切分不改写） |
| `FuzzExtractModelDifferential`（protocol） | sonic 流式快路径 == encoding/json 全量解析（有效且无重复 model 键的 body；重复键双方允许分歧） |
| `FuzzRequestWantsStreamDifferential`（protocol） | 同上，`stream` 仅字面 true 计真 |
| `FuzzScanSecretsAndPaths`（guard） | 任意字节不 panic、确定性、**任何报告通道与 redact 结果绝不携带已植入秘密**（凭据红线）、明文秘密必被 `known_secret` 检出并脱敏；探索跑同时充当 ReDoS 姿势检查（灾难回溯表现为 fuzz 超时而非断言失败） |
| `FuzzParseVolcengineQuota`（provider） | 恒四窗、固定序、恰一 Ultimate/Short、remaining 有限且 ∈ {-1} ∪ [0,∞)、快照基数 == Ultimate 窗（首跑即抓到 ±Inf 溢出，已修） |
| `FuzzYAMLSetGetRoundTrip`（takeover） | 敌意客户端配置：set→encode→reload 必须取回所设值、必可重载、顶层键零丢失 |

kimi/zhipu 的配额解析内嵌在带 I/O 的 `Usage()` 里尚未纯函数化，暂未入列；如需覆盖先重构出纯解析函数。

## 转发管线端到端契约（forward e2e，app 包）

走完整 `proxy.Handler → forward → targetexec` 链路的端到端契约。命名一律
`…E2E` 后缀；下表是这些行为的**权威清单**——修改行为必须同步更新本表、
实现注释、决策文档对应条目的索引行及其指向的专题，并保持锁定
测试绿；新增同类行为时必须同时新增 E2E 用例并登记本表。

| 契约 | 可观察行为 | 锁定测试（`internal/app/`） |
|---|---|---|
| developer-role 学习重试 | chat 上游 400 拒绝 `developer` role → 当次改写为 `system` 重试一次；课程持久化；后续请求预改写 | `TestForward_LearnsDeveloperRoleRename` |
| thinking_adaptive 学习重试 | anthropic 上游 400 要 adaptive thinking → 当次改写 `{"type":"adaptive"}` 重试一次；课程持久化；后续请求预改写 | `TestForward_LearnsThinkingAdaptiveE2E` |
| 错误体降级可见 | 跨协议客户端收到上游 4xx 的翻译 envelope（含 detail/空 body 的合成文案），status 保留、绝不升级 502 | `TestForward_ErrorDegradationVisibleE2E` |
| 模型拒绝新措辞边界 | retcode 40403 措辞计入模型拒绝（锁模型+failover）；相邻套餐层 "not supported" 措辞不锁 | `TestForward_ModelDeniedNewWordingE2E` |
| 上游 403 归因 | 账号停用码（`error.code` 为 `account_disabled`/`account_suspended`）：换下一候选并给该账号记一次熔断失败，末候选终态 502；标准 nginx 系（nginx / openresty / tengine）拦截页：非末候选换目标且零记账，末候选保留原始 403；通用 HTML 403 原样 commit | `TestForward_Upstream403AttributionE2E` |
| 套餐订阅失效归因 | 上游 400 的 `error.message` 明说账号无有效订阅（step-plan `you have no active step plan subscription`）：换下一候选并给该账号记一次熔断失败（零 failure metric、不锁模型），末候选终态 502；两种终态下该跳都以 400 + 上游错误体落腿；轮转池（load_balance 三账号、中间一个失效）无请求吸收该 400 | `TestForward_LapsedPlanSubscriptionFailsOverE2E` |
| 转发路径的凭据拒绝上页面 | 账号归因三类（订阅失效 400 / 刷新后仍 401 / 账号停用 403）经真实 admin 端口同时出现在三处：`credential_alerts`（key、类别、上游证据）、该账号 quota 条目的 `denial`、Schedule 节点 `credential` 徽标；健康兄弟账号三处皆无；账号下一次 2xx 后三处一起消失 | `TestForward_CredentialDenialSurfacesInStatusE2E` |
| 全链失败终态落行 | 所有候选失败（代理回 502）时请求落一行终态行（`provider="(failover)"`，status 与 body 是客户端实际收到的，请求体保留），每一跳都有 attempt_only 腿，列表折叠为一行终态 + `failed_hops`，终态行不贡献 token | `TestForward_AllTargetsFailedFoldsLegsIntoTerminalRow` |
| 请求感知改道留痕 | 图片请求裁掉无图像能力的首选目标：响应头 `x-mp-reroute` 与已提交请求日志行的 `schedule.note` 是同一条 fit 判词；全程不改道的请求两者皆无 | `TestForward_RequestAwareRerouteLogsScheduleNote` |
| 腿行描述自己的跳 | 每条 attempt_only 腿带该跳的墙钟延迟（真实上游往返 ≥ 夹具保证的下限、派发前门禁跳过低于它）与上游模型；`failed_hops[].latency_ms` 端到端带出真实跳的延迟 | `internal/forward` 的 `TestServeLegCarriesHopLatencyAndUpstreamModel`、`internal/app` 的 `TestForward_AllTargetsFailedFoldsLegsIntoTerminalRow` |
| 并发型 429 学上限、不冷却 | 上游明说 `limit: N` → 上限 N（权威）；未明说而派发时另有 K 个在途 → 推断上限降到 K；没有同伴 → 仍是 transient 冷却；带重置提示/Retry-After → 时间 horizon 优先 | `internal/targetexec` 的 `TestParseRateLimitConcurrency`、`TestExecutorConcurrency429TeachesLimitInsteadOfCooldown` |
| 账本与门禁（管理器） | 占位/释放配对且拒绝的占位也计数、明说上限权威、推断只降不升与满载上调、饱和离开调度但 MCP 选号不受影响、冷却判定按限频类无 horizon、unfreeze 清上限留在途、reload 剪枝、释放出空位即唤醒（无关账号的释放不结束等待；清除上限与移除账号同样唤醒） | `internal/runtime` 的 `manager_concurrency_test.go` |
| 预览与真实调度同判饱和 | 饱和账号在 `PreviewOrder` 与 `DecideOrder` 里同样被剔除；调度状态把它列进 `skipped` 并给出独立原因 `concurrency-saturated` | `internal/runtime` 的 `TestPreviewOrderDropsSaturatedAccountLikeDecideOrder`、`internal/app` 的 `TestScheduleStatus_SaturatedAccountIsSkippedWithItsReason` |
| 饱和账号不派发 | 真实 429 学到上限后，占满的账号不再被联系（请求直达兄弟账号），空位腾出后恢复 | `internal/app` 的 `TestForward_SaturatedAccountIsSkippedWithoutUpstreamCall` |
| 全部候选饱和 | 等空位（事件驱动，单次停驻 ≤ `retry_wait`，一个请求的停驻加起来 ≤ `2 × retry_wait`）：空位腾出则被服务；始终无位 → 429 + `Retry-After: 1`；客户端断开 499；`retry_wait: "0"` 不等待 | `internal/routing` 的 `TestDecideFailureSaturation`、`internal/forward` 的 `TestServeAllSaturated*`、`TestServeAllSaturatedSlotBudgetEndsIn429`、`TestServeClientGoneDuringInflightWait`、`internal/app` 的 `TestForward_AllTargetsSaturated*` |
| 等空位的时间预算 | 一个请求的等空位停驻加起来 ≤ `2 × retry_wait`，自第一次停驻起算（`Services.Now` 是时钟）。被唤醒后没抢到空位的那一轮不算轮次、不写请求日志行、不打 serve.log 行（再次停驻只打 Debug），请求停驻到拿到空位或预算用尽；预算用尽给出与轮次用尽相同的终局（全饱和 429 + `Retry-After: 1`，出现过硬失败 502）；醒来后拿到空位并失败的那一轮照旧计入 ≤2 轮；醒来后的那一轮不重试停驻之前刚失败的目标（它们对等待层仍是「已试」），期间新变得可调度的目标照常先试 | `internal/forward` 的 `forward_slot_budget_test.go`：`TestServeLostSlotRacesKeepTheRequestWaiting`（连输四次后拿到空位，由兄弟服务；生产形态的调度器）、`TestServeSlotWaitBudgetEndsLikeTheRounds`、`TestServeAllSaturatedSlotBudgetEndsIn429`、`TestServeFailedSlotRoundStillSpendsARetryRound`、`TestServeSlotRetryTakesATargetThatBecameAvailable` |
| 链首已试失败、兄弟饱和 | 不要求全down：凡仍健康的目标本 pass 都已试过且失败、没有可用未试的目标时，仅因并发占满而不可用的兄弟就是入口——等空位（只停在饱和目标上，时间预算 `2 × retry_wait`），醒来后直接去拿兄弟的空位、不重试刚失败的链首，空位腾出后由兄弟服务；调度在排链时丢掉的兄弟同样进入等待层（cooldown / TOCTOU / 等空位），兄弟在 pass 中途腾出空位则零等待重排；pin 之外、不适配、其它档位的被丢目标不触发等待 | `internal/routing` 的 `TestDecideFailureSaturatedSiblingBesideTriedTargets`、`TestPlannerFittingTargets`，`internal/runtime` 的 `TestCooldownStateTreatsSaturationAsRateLimitClass`，`internal/forward` 的 `TestServeTriedHeadAndSaturatedSiblingWaitsForASlot`、`TestServeWaitLayerSeesSiblingTheSchedulerDropped`、`TestServePinDoesNotWaitOnSiblingThePinLeftOut`、`TestServeUnfitDroppedSiblingDoesNotParkTheRequest`、`TestServeGradedRouteDoesNotWaitOnSiblingOutsideTheSelectedGrade`，`internal/app` 的 `TestForward_FailedHeadWaitsForSaturatedSiblingSlot`、`TestForward_FailedPassTakesSiblingThatFreedItsSlotMidPass` |
| 调用方终止的链落收口行 | 链已写过腿后被调用方终止（对端离开 / 服务端强关）时 serve.log 恰好一行 `failover abandoned after <hops> failed hop(s): …`，跳数是该请求**跨 pass** 写下的腿数——腿写在早先 pass、调用方在后续 pass 离开（serveOnce 的循环顶部守卫与 executor 出口）同样收口，与两处等待中止读同一计数；无终态行、最后一腿独立成行；已执行的 hop 上的服务端强关只有 executor 自己的行；没有任何腿就离开的调用方不打行 | `internal/forward` 的 `TestServeClientGoneAfterFailedHopLogsAbandonedChain`、`TestServeClientGoneDuringCooldownWaitAfterFailedPassLogsAbandonedChain`、`TestServeClientGoneDuringInflightWaitAfterFailedPassLogsAbandonedChain`、`TestServeClientGoneInLaterPassAfterFailedHopLogsAbandonedChain`、`TestServeClientGoneBeforeAnyHopFailedStaysUnlogged` |
| 全链失败的收口行 | serve.log 恰好一行 `all targets failed — <hops> hop(s) tried across <passes> pass(es); answering <status> to the client`（Warn）：跳数 = 该链的 hop 行数 = 终态请求行的 attempt 序号，pass 数跨轮累计（等冷却后重试的链 3 跳 3 轮；调度器丢掉全部饱和候选 0 跳 3 轮，上游零接触；等空位抢输的 pass 只计 pass 数、不计跳数），状态 = 客户端拿到的 502/429；request log 关闭时照落、按 warn 过滤仍可见 | `internal/forward` 的 `TestServeAllTargetsFailedClosesTheChainInServeLog`、`TestServeFailedPassesAddUpInTheClosingLine`、`TestServeAllTargetsSkippedClosesTheChainInServeLog`，`internal/app` 的 `TestForward_AllTargetsFailedClosesTheChainInServeLogE2E`、`TestForward_SaturatedRouteExhaustionClosesTheChainInServeLogE2E` |
| pin 命中饱和账号 | 照常派发到被 pin 的账号，不改道，派发前不等空位 | `internal/app` 的 `TestForward_PinDispatchesIntoASaturatedAccount` |
| 被 pin 的那一跳失败后 | 「pin 不等待」只管派发之前：被 pin 的账号仍饱和时，失败的 pinned 请求照常等空位（时间预算 `2 × retry_wait`），醒来后仍派给被 pin 的账号，绝不落到兄弟账号 | `internal/app` 的 `TestForward_PinnedHopFailureWaitsForASlotLikeAnyOtherRequest` |
| 无判词的占位不动上探 streak | 抢空位落选（派发前被并发门禁或半开门禁拒绝）、发送前的鉴权失败、客户端取消的占位，释放时报告无判词——既不计入满载成功，也不清零推断上限的上探 streak；派发后未获 2xx 才清零。形态：每次空位释放都让排队请求一起抢，落选者不清零，20 次满载成功后上限照常 +1 | `internal/runtime` 的 `TestReleaseInflightSlotNoVerdictLeavesProbeStreak`，`internal/targetexec` 的 `TestExecutorReleasesInflightOnEveryExit`（每个出口的结局）、`TestExecutorSkipsSaturatedAccountBeforeDispatch`，`internal/forward` 的 `TestServeRouteSelectorSkippedWhenAccountSaturated`、`TestServeLostSlotRaceReleasesNoVerdict`（两个请求都被调度器交给同一个空位，落选者的释放必须是无判词），`internal/app` 的 `TestInflightOutcomeMapsOntoTheLedger`（端口结局经 app 闸门原样到达账本） |
| 非执行器 seam 占位 | decisions selector leg 与 guard 判定 exchange 占在途位、走同一分类入口；饱和的 selector 账号不被调用；被门禁拒绝的 guard 判定派发（pin 到饱和账号）原样释放占位——该账号的在途数不因一次拒绝而永久 +1 | `internal/forward` 的 `TestServeRouteSelectorConcurrency429TeachesLimit`、`TestServeRouteSelectorSkippedWhenAccountSaturated`，`internal/app` 的 `TestGuardAdjudication_Concurrency429CapsJudgeAccount`、`TestScheduledExchange_SaturatedRefusalReleasesInflightSlot`，`internal/archtest` 的 `TestRateLimitPolicyArchitecture` |
| 厂商措辞只在所属厂商生效 | 同一份上游字节：在带该厂商真实翻译器的 provider 上 → 冷却/failover/账号归因；在不翻译的 provider 上 → 普通应答原样提交、零记账。策略只按翻译出的公共语义选（假翻译器逐一验证每种语义：限频四类预算、账号拒绝两种、模型拒绝、内容拒绝、网关拒绝、三条学习重试、上下文溢出） | `internal/targetexec` 的 `TestClassifyFailureVendorWordingIsTheVendorsOwn`、`TestExecutorPolicyIsKeyedByTheTranslatedFault`、`TestExecutorTranslatedRequestShapeLessonsRetryInPlace`，`internal/provider` 的 `TestStepPlanTranslateError`、`TestDeveloperRoleTranslateError`、`TestSpentBudgetTranslateError`（余额 / 配额 / 模型拒绝各家的在案措辞与互不认领），`internal/app` 的 `TestForward_BodyProvenQuotaFailsOverE2E`（真实翻译器端到端 + 收窄）；白名单与接线由 `internal/archtest` 的 `TestCommonVocabularyIsAFrozenAllowlist`、`TestCommonFailureVocabularyNamesNoVendor`、`TestVendorErrorTranslatorsAreWired`、`TestCommonRulesCarryNoInlineWording`、`TestTargetexecDeclaresNoVocabularyOutsideTheRuleFiles` 钉住 |
| 腿选择（unknown 优先于死腿） | 模型级当前腿 no 且存在 probed-yes/unknown 替代腿 → 请求实际打到替代腿的 wire 路径；全 no 维持原协议让错误浮现 | `TestModelCaps_Forward_UnknownLegBeatsDeadLegE2E` |
| 响应 model 归一化（alias） | alias 路由请求体 model 改写为上游名；响应 model 在 buffered 与 SSE 客户端路径上归一回 calledModel，上游名不泄漏 | `TestForward_AliasResponseModelNormalizationE2E` |
| 跨层一致性 | forward 与 takeover 在全部 verdict 叉积上都不使用 probed-no 腿（all-no 例外见条目 31） | `internal/takeover` 的 `TestProtocolLayersNeverPassThroughProbedNoLegs` |
| 零字节 2xx 流 fail-closed | 同协议透传的上游回了 200 流式响应头却在首个 data 行前结束：调用方仍连着时客户端收到代理合成的协议原生错误终帧（不是「200 + 空 body」）；该终帧不是首 token——不进 `first_byte_count`、TTFT 与调度质量分，请求日志 `ttft_ms = 0`；模型锁照记（决策 72） | `TestForward_ZeroByteStreamDeliversErrorTerminal`、`TestForward_ZeroByteStreamDoesNotRecordFirstByteOrQualitySample` |
| `empty_ok` 按上游字节计 | 上一行的零字节应答在 route 的 escalation 监听 `empty_ok` 时照记坏运行（代理终帧不算应答内容），不被记成清零计数的好运行 | `TestForward_ZeroByteStreamCountsAsEmptyOKBadRun` |
| 流被上游读断时归因行带上读错误 | 已提交的流因上游 body 读失败而结束：合成终态已送达的 Warn 行与 watcher 放弃判定后的 `nothing synthesized` 行都以 ` (upstream read error: <读错误>)` 结尾——连接被断（`unexpected EOF`）与 HTTP/2 流被重置各带原文，文本单行有界（≤200 字节）；干净 EOF（上游自己收尾了 body）时没有这个子句、行文逐字不变；调度超时与对端离开的行不带它；普通与 keepalive 两条拷贝路径都把读错误带出 | `internal/targetexec` 的 `TestExecutorStreamCutLogsTheUpstreamReadError`、`TestReadErrorTextIsOneBoundedLine`、`TestFlushCopyHeartbeatReturnsTheReadError` |

真实上游维度的对应验证由 `tools/agenttest` 承担（`sweep.mjs` 参数矩阵、
`codews.mjs` 编码工程、`compare.mjs` 原生/转换对比），发现的上游措辞回归
按上表沉淀为 E2E 用例。

## guard 端到端套件（`scripts/e2eguard`，手动运行，打真实环境）

`go run ./scripts/e2eguard -base-url http://127.0.0.1:15722 -model glm-5.3-flash`
是对**运行中的代理**做 guard/判定/关联全链路验证的端到端套件：13 个场景覆盖
干净请求、low 忽略档（ring-only、不落库、不拉黑）、判定缓存回放（不二次计费）、
high 判定→会话拉黑→unblock 留痕（kind=unblock 记录 + 原请求标注 + 复通）、
高危内容 repeat 拦截（同步 400、不再判定）、单请求多规则（逐规则标注）、
weak 路径忽略、无头请求判定、详情 guard 关联与用量记账。fixture 全部合成
（自标注 dummy key / 每次运行随机生成的 sk-proj- 形态替身 / 凭据**路径**而非
凭据值）；known-secret 精确匹配与跨请求分片通道刻意不在线上驱动（需要把真
凭据写进请求体，落请求日志违红线）——两者由 hermetic 集成测试覆盖。verdict
来自真实判定模型：fixture 措辞按判定 prompt 的分档语义工程化（dummy→low、
production key→high），判定漂移时场景 FAIL 并跳过依赖链（high 链路按构造依赖
high）。`-only a,b` 选子集，`-token`/`MP_ADMIN_TOKEN` 过 admin auth。套件自身
hermetic：`main_test.go` 用脚本化 fake daemon（guard 语义参考模型）+ httptest
wire-shape + 错误注入三套测试覆盖 harness。

## 模型覆盖度 triage（coding agent 契约，规则之外的托底层）

确定性门禁只知道数字，不知道哪条单见证分支是承重的。这一层**不写代码**：数据管道复用确定性工具，语义判断由 coding agent 按本契约执行（开发期模型调用走指令契约；产品运行时的模型调用——guard 判定、decisions selector——才进代码并受 fail-closed 契约约束，这是两类模型使用的分界线）。执行步骤：

1. 读取 `scripts/cover.sh` 已产出的 `cov.out` 与单路径块清单（count==1 覆盖块，按文件聚合排序）。需要生成或更新清单时按[验证时机](#验证时机)执行。
2. 取清单 top 文件（默认 8 个），逐文件提取弱块精确位置（cov.out 路径带 `model-proxy/` 前缀，按文件名过滤）：

   ```bash
   awk '$3==1 && $2>0 {print}' cov.out | grep 'internal/config/config.go'
   ```

   行格式 `file.go:start.col,end.col 语句数 执行次数`（grep 用完整路径片段，避免 `config/config.go` 同时命中 `internal/cli/config/` 与 `internal/config/`）。
3. 带上下文读源码（块前后到函数边界），必要时顺调用链查证该分支是否承重、拟建议的测试是否已存在——只看块内几行不足以定级。
4. 按固定 rubric 分级输出报告：
   - **HIGH**：承载仓库红线（AGENTS.md：fail-closed、单快照、锁序、pin 不 failover、凭据不进输出）或协议转换不变量（§协议转换的三层边界测试）、错误处理、用量/计费口径、锁与安全语义，且仅一个见证——必须点名第二个测试的名字及其要钉住的精确行为；
   - **MEDIUM**：用户可见但爆炸半径有限（CLI 文案、校验报错、HTTP JSON 形状）——给一条廉价表测；
   - **LOW**：一次性 init、纯排版、可证明良性——一句话说明理由，不展开。
   报告结尾给 top 5「下一个测试」排序；源码未读到的块如实标注，不得臆造。
5. 对高价值项可按本文件的断言与回归红规则补第二个独立测试。用目标用例验证行为，再用收尾覆盖率门禁的结果核对相应的单路径块是否减少。

边界：**advisory，绝不进 CI/门禁**——模型判断不阻塞构建；评审深度可随会话波动，但输入清单与 rubric 固定。

## soak 压测工具（`scripts/soak`，手动运行）

`go run ./scripts/soak` 是对**运行中的代理**做闭环稳态压测的工具（borrow 自
Switchyard soak 的场景思路）：7 个可复现场景（short 非流式、stream SSE 到 EOF、
longctx ≈48KiB 上下文、tools 工具流量、prefix 字节相同重复、errors 未知模型 502
风暴、cancel 200ms 客户端中途断开），`-scenario mix` 全跑，输出每场景
ok/err/错误率/p50/p95/p99/流式 TTFT/状态码分布，`-max-error-rate` 超阈退出非零
（error/cancel 场景按预期结果反转不计错）。场景截止时刻在途的请求标记 `aborted`
并剔除统计。它发送**真实请求**——`-model` 解析到的路由会消耗真实上游配额，长跑
前先指向 mock/dev 后端。工具自身的场景构造器与 harness 循环由
`scripts/soak/main_test.go` 用本地 httptest stub 验证（hermetic，不碰网络），属于
`go test ./...` 常规矩阵；race gate 覆盖其并发汇总。

## live e2e（真实上游，默认跳过）

`internal/app/live_e2e_test.go` 用**仓库根 `config.yaml`（可由 `MODEL_PROXY_LIVE_CONFIG` 覆盖）和 login 管理的真实凭据**（`~/.model-proxy`）端到端验证协议转换在真实 vendor 方言上的表现（mock 覆盖不了的差异：thinking 方言、视觉门控、custom 工具、占位 reasoning_content）。override 的绝对路径原样使用，相对路径按仓库根解析，不依赖 `go test` 的 package working directory。

- 运行：`MODEL_PROXY_LIVE=1 go test -run 'TestLive_' -count=1 -timeout 10m ./internal/app`。不设 `MODEL_PROXY_LIVE=1` 时全部 `t.Skip`，常规 `go test ./...` 保持 hermetic。
- 失败/跳过逻辑：显式启用 live 后 config 路径无法解析、文件缺失或内容无效 → FAIL（禁止整套假绿）；provider 缺失、未 login（无 runtime impl）→ skip；上游 429 / zhipu 资源包 1113 → skip（账号/资源问题，不是转换缺陷，注释区分）。其他 4xx/5xx 如实 FAIL。
- Responses round-trip 必须统一解析 SSE，并断言恰有一个 `response.completed`，且 `response.incomplete` / `response.failed` / error 为零；不得用 raw substring 或把 incomplete 当成功。强制工具场景还必须断言 call id/name/arguments 非空、arguments 为合法 JSON 且 `city` 精确为 `Paris`，禁止测试侧补默认参数。转换结果缺 reasoning/signature 等协议字段属于 FAIL，只有上条列出的外部前置条件可 skip。
- 路由换成测试给定的单目标（显式 `protocol:`，不依赖 wirecap verdict，避免 failover 干扰）；model 缺省取 provider.Models 最后一个（zhipu 旧模型受资源包限制会 429/1113，故取靠后的 glm-4.7）。
- 包级 TestMain 会把 HOME 重定向到临时目录，live helper 用包级 init 捕获的真实 HOME 还原后再构建 provider；配置始终通过上面的显式绝对路径加载。
- 成本：每个用例都是真实付费调用，prompt 必须极短、max_tokens 给小值（≤512）。
- 安全：响应 body 不打全量（失败 excerpt ≤500 字符）；禁止输出 API key/token/凭据。
- alias 响应 model 归一化的 live 对应用例是 `TestLive_AliasResponseModelNormalization`（hermetic 对应 `TestForward_AliasResponseModelNormalizationE2E`，见上方 forward e2e 契约表）：kimi-code 的 kimi-k3→k3 alias 形态下，chat buffered/SSE、anthropic 转换与 anthropic 透传（含 message_start 嵌套 model）五条客户端路径都必须回显 calledModel，并用 target-model commit metrics 证明上游确实收到 k3——缺了这条，上游若某天自己回显 kimi-k3，断言将失去对归一化的证明力。

## 重启脚本 e2e（`scripts/restartserve`，真实二进制，常规矩阵）

`scripts/restart_serve.sh` 的端到端契约由 `scripts/restartserve/`（纯测试包）承载：构建真实 model-proxy 二进制，在沙箱（`t.TempDir` HOME+TMPDIR、loopback 空闲端口、static provider）启动真实 serve 进程，再运行脚本并断言可观察语义——**热切换**（旧进程被停、端口换 pid 由脚本拉起的 **supervised daemon** 重新监听、`serve.pid` 落在 `--log-file` 旁、脚本管理的日志出现新实例 listening 行）与**冷启动**（无监听者时从 config.yaml 的 `listen:` 解析端口并拉起 daemon）、**daemon supervisor 停止**（旧 supervisor/worker 退出且旧 pidfile 被清除，绝不留下 supervisor 复活 worker）、**回滚**（坏二进制 → 恢复 `model-proxy.old`、旧二进制重新 daemon 并服务、exit 1「未部署」、`.old` 被消费）。测试清理先 `serve stop`（两处 pidfile 派生都探测）再按端口杀——只杀 worker 会被 supervisor 约 1s 后复活（pitfalls #24b）。旧进程退出用 cmd.Wait 回收后的 channel 判定（未回收的僵尸会让 kill(2) 假阳性）；并发/等待一律用轮询条件，不用固定 Sleep 赌时序。该套件通过 `unix` 构建条件限定平台；需要 lsof 的用例在缺少它时跳过。进入常规 `go test ./...` 与 race 矩阵。

## UI 浏览器 e2e（`internal/web/jstests/uie2e.test.mjs` / `uivisual.test.mjs` / `uishutdown.test.mjs`，按需门禁）

**不进每次修改的默认矩阵**——耗时 UI 自动化是阶段门禁：UI 改动提交前与发版前用
`MP_UI_E2E=1 node --test --test-concurrency=1 internal/web/jstests/uie2e.test.mjs internal/web/jstests/uivisual.test.mjs internal/web/jstests/uishutdown.test.mjs`（固定串行，避免多套浏览器 + serve 栈争用资源；`MP_UI_E2E=1 go test ./internal/web` 的 Go 驱动路径在开关打开时同样串行，`TestJSTestArgsSerializeBrowserE2E` 钉住）
显式运行。默认（无 `MP_UI_E2E`）三个文件快速 Skip，常规 `node --test jstests/*.test.mjs`
与 `go test ./internal/web` 不受影响；`MP_UI_E2E=1` 且无浏览器时 Skip，再加
`MP_REQUIRE_UI_E2E=1` 升级为 FAIL（同 `MP_REQUIRE_NODE` 模式）。

实现：真实浏览器端到端，不引入 npm 浏览器框架。共享 boot fixture 在 `uiboot.mjs`
（唯一事实源，不得复制）：构建真实二进制，沙箱启动 `serve`（temp HOME、loopback 端口、
static provider + **进程内 stub 上游**——终态 5xx 不经 capture 层、不落 request log，
因此必须用 200 round-trip 驱动；stub 是 loopback 常量响应，不是真实上游；守护进程会主动访问的两个
外部源——models.dev 与定价目录——都经 `MP_MODELSDEV_URL` / `MP_PRICING_URL` 指回这个 stub：沙箱 env
没有代理变量，漏掉任何一个都会让一批互不相关的用例在换过网络的机器上「等不到」而各自单跑是绿的，
2026-11-27 的定价源即此，见 pitfalls #46），经零依赖
CDP 驱动（`cdp.mjs`：Node 内置 WebSocket + 本地 Chromium/Chrome，发现链 `MP_BROWSER` →
playwright 缓存 → 系统安装）加载真实 `/ui/`。

- `uie2e.test.mjs`（行为流）：① shell 启动且零 JS 错误（预注入 error hook + CDP
  `exceptionThrown`/`console.error` 双通道收集）；② 九个 tab 点击后全部渲染非空面板；
  ③ 真实代理请求出现在 Requests UI——先断言 `/api/requests` 的服务端事实
  （`called_model`），再驱动 `#req-refresh` 等表格行出现；④ **交互场景，按模式族覆盖全
  UI**——点击展开族（Requests 行内详情开合、Config editor 折叠组、Security 命中行
  analyze〔含 guard 红线断言：完整秘密值绝不进 UI、掩码片段可见〕）、浮层族（combobox
  `data-popup` 开选关、Status Live 详情 dialog 开关、Token Usage 日历 popover 开选关）、
  下拉表单族（facet 填充的原生 select 过滤与还原）、懒加载族（Requests 虚拟滚动更旧页、
  chat 历史 “N earlier turns” 首次展开才解析渲染）、点击族（Accounts provider 导航）、
  **mutation 族**（Takeover 页真实 takeover/restore 闭环〔沙箱 HOME 里的伪 claude 配置被
  改写并逐字节恢复〕、模板编辑器 preset 查看→覆盖→校验拒绝→删除恢复、Requests 详情
  replay 条一次性 force-provider 重答、Schedule 卡 route test 逐 target 探测、Models 区
  catalog refresh 打进程内 stub 的 models.dev）、渲染族（各 tab 空态）、**并发门禁族**（对
  `/api/status` 打桩注入带上限的 health 条目：饱和目标在 Schedule 卡是 `route-node busy` 且
  `text-decoration: none`、熔断目标仍划删除线；Providers 卡饱和行出 Freeze + Clear cap 而非
  Unfreeze、药丸为 `Busy 8/8`；Clear cap 经主题确认框后发出只含该账号的 `/api/health/reset`）。
- `uivisual.test.mjs`（视觉检查，核心问题是「UI 是否正常渲染」）：逐 tab 断言核心内容
  **真实可见**（非零几何 + 非 visibility/display 隐藏，非仅 DOM 存在）+ 真实数据文本
  （dummy provider、m1 请求行、KPI 瓦片、YAML 内容、账号导航），无可见错误横幅
  （`.refresh-err`/`.msg.err`），零 JS 错误；每 tab 落一张 PNG 截图（签名 + 体积下限防
  空白页、跨 tab 互不相同防同一坏页），写入 `MP_UI_SHOTS` 或测试结束时打印的临时目录
  供人工复核。**列几何均衡**：表格铺满卡片内容盒（右侧无死空白，注意 clientWidth 含
  padding 要扣除）、八列契约每列非挤压宽度（≥24px 防挤到不可读）、列间不重叠、表头与
  数据行逐列对齐（fixed layout 同一 colgroup）。
- `uishutdown.test.mjs`（关停兼容，2026-11-26 日检）：页面唯一的长连接是 Live 页的 `/api/events`
  订阅，而 daemon 关停要等在途 handler 最多 8s——开着 Live 页时每次重启都被它占到 deadline。
  真实浏览器 + 沙箱 serve 的 stop → start（同 `scripts/restart_serve.sh` 的顺序，本套件中途停启
  **自己的**沙箱 serve，故独占一次 boot）：SIGTERM 后 daemon 必须远早于 deadline 退出（实测 ~20ms；
  修复前 8031ms + `HTTP drain exceeded … (in-flight handlers: 1)`）；从停机信号起采样顶栏，只能出现
  重启中（warn）而不能出现 `connection lost`（err），空 Live 表提示「服务重启中」、全程无 `.refresh-err`；
  daemon 回来后同一页面必须重新接上事件流——页面没有任何代码重建这条流，只有浏览器按帧里 `retry`
  的自动重连能把它接回来；恢复后驱动一条真实请求、其 live 行必须出现（新进程的事件环是空的，这一行
  只能来自实时订阅）。`uiboot.mjs` 为此把 serve 的 stderr 落到沙箱 `serve.log`，并把启动拆成
  `ctx.startProxy`/`ctx.waitProxyReady`。

实现陷阱（排障前先读）：页面在代理未就绪时导航会落 `chrome-error://` 并被 Chrome 换
文档，投向将死文档的点击全部丢失——boot 必须等「URL 正确 + readyState complete +
`.tab-panel.active`」而非仅 tab 按钮存在（按钮在静态 HTML 里，监听器由 deferred module
后绑）；点击激活后控件由异步 render 构建，立即点 `#req-refresh` 会空踏，必须随轮询
重点；展开行详情与在途 refresh 的 replaceChildren 重建竞争时详情行会被带走，展开点击
同样随轮询重点，且进入 Requests 页要等表签名静止再操作（重建发生在 detail fetch 在途
时会把详情行永久卡在 loading…——疑似真实 UI 缺陷，见会话记录）；Requests 表是虚拟滚动，
`tbody tr` 首行是 0 高度 `.req-spacer`，可见性断言要排除；跨场景共享页面状态时滚动位置
会残留（先滚到底的场景会污染后续“取首行=newest”的假设），按 `data-id` 精确选行；
request-log 索引异步 reconcile（~250ms），刚 commit 的记录未必立刻是 records[0]——按
可区分特征（如 request_size）轮询；chat 历史区挂 `content-visibility:auto`，未渲染子树
的 innerText 为空，必须用 textContent 断言；YAML 编辑器是 CodeMirror **5**，容器类名是
`.CodeMirror` 不是 `.cm-editor`；request log keyset 分页按秒推进，造滚动加载数据必须按
毫秒间隔铺开时间戳。static 池夹具（sha256 id 的 plural pool 文件）与 `internal/app` 的
`writePoolFile` 同形状。拉起的外部进程必须闭环回收：脚本经 nohup 拉起的 serve 会
reparent、不随测试退出（restartserve 按端口注册 cleanup，断言失败也回收）；浏览器 e2e
的 shutdown 先注册 exit 监听再发 SIGINT、drain 超时升级 SIGKILL，并挂 `process.on('exit')`
安全网——测试进程硬退出也不留 serve/浏览器残迹。

## 文档修改检查清单

修改 `AGENTS.md`（含目录级）或 `docs/` 下任何文档时，除 `git diff --check` 外逐项核对：

- 引用的每个文件路径真实存在（相对链接逐个点开）；
- 每个事实只有一个权威定义，其余位置是指针而非拷贝（根 `AGENTS.md` 工作规则「一个事实只保留一个权威定义」）；
- 不引入 `file.go:123` 式行号引用——行号必然腐烂，引用符号名/配置键/命令名；
- `docs/superpowers/` 的内容不得当作现状引用（历史档案，见其目录 AGENTS.md）；
- 新增专题前，确认现有权威文档确实无法承载；目录级 `AGENTS.md` 只写本目录独有的约束。
