# CLI 契约（命令行逻辑 + 信息展示契约）

本文档是 model-proxy CLI 的**唯一对外行为契约**：每个子命令做什么、stdout/stderr 的精确格式与文案、退出码。根 `AGENTS.md` 只负责把 CLI 修改路由到本文档，不再维护重复命令表。

> **变更控制**：本文档记录的 stdout/stderr 格式、文案、退出码是**稳定契约**，脚本和用户依赖它们。**修改这些契约前必须先与用户确认**（见 `CLAUDE.md` 的对应指令）。新增字段/列允许追加（向后兼容），但不得改动既有行的格式或删改既有文案。契约改动需同步更新本文档 + 相关测试（`*_test.go` 里的 `strings.Contains` 断言）。

---

## 全局约定

### 实现边界

`main` 函数只把 `os.Args`、`os.Stdin`、`os.Stdout`、`os.Stderr` 绑定到根
`package main` 的 `application.Run`，并把其返回值交给 OS 进程退出。`application`
是实际进程 composition owner，拥有命令表和 `serveAssembly`；其 `Run` 是可测试的
顶层入口：它直接处理无参数、顶层/子命令 help、未知命令及其 exit code，并通过统一
表分发已知命令（唯一 CLI 分发入口）。现阶段已知命令
由兼容 adapter 调用既有 handler；这些 handler 的进程 I/O、`log.Fatal` / `os.Exit`
语义仍保持不变，不代表所有命令都已经改成注入流或返回 exit code。

`serveAssembly` 拥有 `serve` 命令及前台/worker signal、HTTP server 生命周期；
其 `applicationRuntime` 在配置和进程日志准备后构造 `Proxy`、调用
`startRuntimeServices`、装配 mux/Web、投影 reload、交出 transport task，并以
`Close` 结束 Proxy 生命周期。可复用 HTTP drain primitive 留在
`internal/cli/serve/shutdown.go`；daemon/supervisor 的 signal 与 pid/probe 编排位于
`internal/cli/serve/supervisor.go`。child process
detach 属性的平台差异位于 `internal/cli/serve/detach_unix.go` / `internal/cli/serve/detach_windows.go`。

这是内部装配边界的收敛，不改变命令、输出或退出码。

### 退出码

| 码 | 含义 | 触发点 |
|---|---|---|
| `0` | 成功 | 命令正常返回；`serve` worker 收到 SIGINT/SIGTERM 后完成 transport drain 和 final flush（`runProxyProcess`） |
| `1` | 运行时错误 | 顶层无参数/未知命令由 `Application.Run` 返回 1；既有 handler 继续通过 `log.Fatal(...)` 或显式 `os.Exit(1)` 处理 config 无效、daemon 不可达、响应解析失败、未知子命令/参数 |

真实 CLI 路径**不使用** exit 2。

`Application.Run` 自己处理的顶层分支只返回 exit code、不终止进程；已知命令 handler
仍可能按既有契约终止进程。`log.Printf` 写入 stderr；故 stderr 是
诊断/进度/告警/错误的统一流。

### 流约定

- **stdout** = 命令的结果数据（表格、列表、JSON、状态行）。脚本应只读 stdout。
- **stderr** = 进度提示、告警、错误、`log.*` 输出。面向人，不面向脚本。
- **时间戳**：stderr 是交互终端（isatty）时，CLI 命令的 log 行不带日期时间前缀
  （`stripLogTimestampsForTerminal`，cli 包 init 按 os.Stderr 判定，与
  `display.DecideLogColor` 同款 init 时机）——面向人的输出不应该是日志文件格式；
  管道/重定向/文件保留标准库默认 `LstdFlags` 时间戳（CI、收集场景）。
  serve 系命令启动时显式 `log.SetFlags(LstdFlags|Lmicroseconds)` 覆盖该判定，运行日志
  恒带时间戳。
- 例外：`takeover`/`restore` 的逐客户端进度走 `log.Printf`（stderr）；`models refresh` 的 diff 与通知行（`upstream: added/delisted ...`、`config: added/removed ...`、`config: pending ...`、fallback 通知）走 stderr；`doctor` 的 `✗ config invalid` 走 **stdout**（`fmt.Println`，见 §12）。
- **serve.log 轮转**：顶层 `log_rotate_max_size`（缺省 134217728=128MB；显式 `0` 关闭）与
  `log_rotate_keep`（缺省 4）在 serve 进程内做 copy+truncate 轮转——supervisor/worker 共享
  继承的 O_APPEND fd，rename 会把写入留在旧 inode，故归档为 `serve-YYYYMMDD-HHMMSS.log`
  快照、原文件 truncate 归零；copy 与 truncate 之间写入的行会丢（copytruncate 语义，面向人的
  运行日志可接受）。startup-only 同 `log_level`；`serve.log` 文件名不变，pidfile 派生与
  restart 脚本不受影响。failover 警告行携带失败腿状态（语义权威在
  `docs/architecture/routing-and-failure.md`）：
  `target N (<provider>/<model>) failed (status <code>); trying next`——传输层错误带
  502（专属的 `upstream error:` 行就在上方），零字节 2xx / 模型拒答 / auth 错误 / 配额耗尽（含非 429 的
  402/403）带观测到的真实状态；status 0 只剩本端构造请求与鉴权头解析失败两种（没有上游应答，
  未回填状态码），request-log attempt 腿仍以 502 落档。派发前门禁拒绝（model lock / 熔断开路 / 并发饱和——账号
  已学到并发上限且在途已满）另打
  `target N (<provider>/<model>) skipped (<reason>); trying next`（无网络接触、无熔断
  计数，attempt 腿以 502 + 原因文本落档）。全链失败的终局另有一行收口（Warn
  `all targets failed — <hops> hop(s) tried across <passes> pass(es); answering <status> to the client`：
  跳数与轮数都是整条请求的累计，状态即客户端拿到的 502/429）。流式应答中途终止另有归因行：client 断开
  （Info，两种形态：watcher 已合成终态但未送达、或对端先于上游终态消失而拷贝循环
  因写失败先行退出——两者都是"非上游故障"；上游已送达终态之后的写失败不算中途
  终止、不打行）、服务端自己强关连接（Warn `server closed the client connection
  mid-stream … (<cause>)`：进程关停 drain 超时后的强关，或 Serve 自身失败后的 teardown
  关闭，cause 以 `shutdown:` 开头；上游尚未应答时另有
  `server closed the client connection before the upstream answered — attempt
  abandoned without a verdict`。编排结果与 client 断开相同，只是归因措辞不同）、对端停止读取（Warn `client stopped reading — a client write blocked
  past the upstream timeout; stream abandoned; not an upstream fault`：连接未断但对端不再
  读取，客户端写阻塞跨过本请求 `upstream_timeout` 截止时刻加尾宽限，流被放弃、不计熔断；
  契约在 `docs/architecture/routing-and-failure.md`「客户端写入上限」）、调度超时（Warn：
  终态已送达）、上游流先于终止序列结束
  （Warn：合成协议原生错误终态交付客户端、不视为成功完整流）、上游自带错误终态结束流
  （Warn：原样转发客户端、不重复合成，行内带单行有界摘录——该应答在 request log
  里是普通 status 200，此行是唯一失败证据）；跨协议转换流（例如 openai 客户端
  读 anthropic 上游）同样逐事件落归因行——client 断开（Info）、调度超时（Warn）、
  转换流以错误终态结束（Warn，行内带摘录），`[convert] WARN … scanner error` 仍按
  进程去重、只记底层错误类别。语义权威与判定边界在
  `docs/architecture/protocol-conversion.md`。request-log 磁盘护栏见
  `request_log.disk_guard`（缺省 enabled/50GiB/95%），契约在
  `docs/architecture/observe.md`。

### 着色

两套独立开关：

- `display.ColorEnabled`（`internal/display/display.go`）— stdout 着色；CLI 与 provider
  usage 输出直接使用该包的 `Green`/`Red`/`Yellow`/`Dim`/`Bold`/`Blue`/`Cyan`/`Gray`
  等 helper。
- `display.LogColorEnabled` — stderr/log 着色（`LogColor`/`StatusColor`，运行时日志用）。

两者都遵循：`NO_COLOR` 非空 -> 关；`CLICOLOR_FORCE` 非 0/空 -> 开；否则按 fd 是否 tty 自动。**管道/重定向到文件时着色自动关闭**，故脚本看到的 stdout 是纯文本。契约文案里的 `cGreen("✓")` 等表示「着色开启时包 ANSI，关闭时原样」。

### 通用辅助函数

| 函数 | 行为 |
|---|---|
| `mask(id)` | 账号 id 掩码：首 2 + `…` + 末 2（如 `ab…ef`）。账号 id 在 `logout`/`login` 确认行、`usage` 池化块头用。`/api/accounts` 返回**不掩码**的 id（UI 要用它删除）。 |
| `truncate(s, n)` | 先把换行序列（`\r\n`/`\n`/`\r`）折成单个空格，再 `s[:n]+"..."`（n 之外截断）——结果恒为单行，用于嵌入单行错误/日志的上游错误体摘录。 |
| `compactNum(n)` | 紧凑数字（千位 K / 百万 M），用于计数器列。 |
| `pad(s, n)` | 左对齐补空格到 n 列；`len(s)>=n` 时原样（不截断）。 |
| `providerNames(cfg)` | 配置里的 provider 名，逗号分隔，**已排序**。用于「unknown provider」错误。 |
| `routeNames(cfg)` | 路由名，逗号分隔，**已排序**。用于 `serve` 启动日志。 |

### 全局选项

- `--config <PATH>` — 配置文件路径。查找顺序：显式 > `~/.model-proxy/config.yaml` > `./config.yaml`。所有命令通用。
- `--log-file <PATH>` — 仅 `serve`：覆盖 config 的 `log_file`。
- `-h, --help` — 打印帮助（顶层或 `model-proxy <cmd> -h` 打印 `cmdHelp[cmd]`）。

### daemon 鉴权（S2，非回环部署）

`listen` 非 loopback 时 daemon 两个面都要求凭据（`web.auth`，见
`docs/web-api.md`）。CLI 与 daemon 通信（`status`/`doctor --live`/`schedule`/
`replay`/`pin`/`stats`/`models pull`/…）由共享客户端
`internal/daemonctl` **自动附带**：命令加载 config 时（`cliframework.LoadCmdConfig`
→ `ApplyProcessConfig`；`doctor` 自管错误处理、单独调用同一接线）读取
`web.auth.admin_token_file` / `api_keys_file` 的首个 token，按请求路径选择面——
`/api`、`/metrics`、`/debug` 带 admin token，`/v1`、`/mcp` 带 forward key，其余
（`/health`）不附。文件未配置（回环部署）保持无头历史行为；配置但读不到时**不附
任何凭据**（daemon 401 如实报错，绝不猜占位值）；调用方已设 Authorization/
x-api-key 时永不覆盖。`replay` 的回环 `/v1/*` 转发（CLI 与 `/api/replay` 孪生）
同样附带 forward key。

---

## 1. `serve` — 启动代理

```
serve [daemon|stop|reload|status] [--config PATH] [--log-file PATH]
```

### 子命令分发（`cli_serve.go` 的 `cmdServe`）

| 调用 | 行为 |
|---|---|
| `serve`（无子命令） | 前台运行（`runProxy`）：加载 config、起 runtime services、注册 mux，以显式 `http.Server` 提供服务。 |
| `serve daemon` | `daemonize`：分离一个 supervisor 进程（setsid，stdio -> log 文件），父进程立即返回。 |
| `serve stop` | `CmdStop`：读 pid 文件，SIGTERM 等待 ≤15s，超时 SIGKILL。 |
| `serve reload` | `CmdReload`：读 pid 文件，SIGHUP supervisor（转发给 worker 热重载）。 |
| `serve status` | `cmdServeStatus`：见 §11。 |

### `serve daemon` stdout（成功）

```
model-proxy daemonized: supervisor pid=<PID> log=<LOGFILE> pidfile=<PIDFILE>
  stop with: kill -TERM <PID>  (or kill -TERM $(cat <PIDFILE>))
```

失败：`log.Fatal(err)` -> stderr + exit 1（config 加载失败 / 无 log_file / 启动 supervisor 失败 / **已有 daemon 在运行**）。

已有 daemon 在运行（pid 文件指向活进程）时拒绝启动，避免第二个 supervisor 覆盖 pid 文件后 `serve stop` 停错进程、原 daemon 变孤儿：
```
model-proxy is already running (supervisor pid=<PID>); use `serve stop` first, or `serve status` to inspect
```

前台 `serve`（无子命令）同样不接管已被活进程持有的 pid 文件
（`ClaimForegroundPidFile`）：daemon 在跑时前台进程不覆盖该文件、退出时也不
删除它，避免夺走 daemon 的 `serve stop`/`reload` 入口；退出清理只删除仍指向
本进程的 pid 文件（`ReleasePidFileIfOwned`）。

### `serve stop` 输出

| 场景 | 流 | 文案 |
|---|---|---|
| pid 文件不存在 | stdout | `No daemon running. (pid file not found: <PIDFILE>)`（黄色） |
| 进程已不在（stale pid） | stdout | `Daemon not running. (removed stale pid file <PIDFILE>)`（黄色）；删 stale pid 文件 |
| 正常 | stdout | `Stopping model-proxy daemon (pid=<PID>)...` -> `✓ Stopped.`（绿） |
| 15s 未退出 | stderr | `graceful stop timed out, sending SIGKILL to <PID>` -> stdout `✓ Killed.`（绿） |

失败：`log.Fatal`（config 加载失败 / pid 非法 / 信号发送失败）-> stderr + exit 1。

### `serve reload` 输出

| 场景 | 流 | 文案 |
|---|---|---|
| pid 文件不存在 | stdout | `No daemon running. (pid file not found: <PIDFILE>)`（黄） |
| 进程已不在 | stdout | `Daemon not running. (removed stale pid file)`（黄） |
| 正常 | stdout | `Reloading model-proxy daemon (pid=<PID>)...` -> `✓ Reload signal sent. Check logs for [reload] lines.`（绿） |

reload 结果在 daemon 的 **log 文件**里（`[reload] config reloaded successfully (providers: ..., routes: ...)` 或 `[reload] FAILED: ... (keeping old config)`），不在 CLI stdout。

### 前台 `serve` 启动日志（stderr，`log.Printf`）

- `model-proxy listening on <LISTEN> (routes: <routeNames>)`
- 收到 SIGHUP：`[reload] SIGHUP received, reloading config from <PATH>` + 上述结果行。
- 收到 SIGINT/SIGTERM：停止 SIGHUP reload，取消并等待 Web session GC/异步登录
  轮询，再停止接入并最多等待 8 秒让在途请求完成；已进入凭据落盘 commit 的登录
  会完成 save+reload。随后 final flush request log、Responses state、stats 和
  quota，正常退出。8 秒内未 drain 时先以显式 cause 取消在途请求的 request context，
  再强制关闭活动连接，并记录
  `[shutdown] HTTP drain exceeded 8s (...); forcing active connections closed (in-flight handlers: N)`
  （N = deadline 时刻仍未返回的已接纳 handler 数——以 LLM 流式应答为主，非流式在途
  请求、`/api/events` 订阅等同样计入，所以 N 不等于被截断的流数，是它的上界）；handler
  完成退栈后继续 final flush。被强关的流在 executor 侧落
  `server closed the client connection mid-stream … (shutdown: HTTP drain deadline
  exceeded, connection force-closed)` 归因行，不计入 client 断开——`client disconnected`
  行因此可以单独当作客户端行为统计。只有走 LLM 转发管线的请求会落归因行（`/api/events`
  订阅、中途被关的非流式应答不落），所以本行的 N 仍是上界。
  Web 页唯一的长连接是 Live 页的 `/api/events` 订阅：进程服务器开始 drain 时事件 hub 先
  收到通知（transport task），每条事件流以一帧 `retry: 1000` + 具名 `shutdown` 事件（`event: shutdown`，data `{"type":"shutdown"}`） 收尾后
  handler 立即返回——开着 Live 页重启时 daemon 只等自己的 final flush（实测 SIGTERM 后
  ~20ms 退出），不再被占到 8 秒。页面收到该帧后显示「服务重启中」并由浏览器 EventSource
  自动重连；落在 drain 中门禁上的请求得到类型化应答
  `503 {"error":"server is shutting down","code":"shutting_down"}` + `Retry-After: 1`。

### 手动重启（换二进制后）：停+启必须原子完成

开发机上 `model-proxy serve` 常同时是 coding agent 自己的 LLM 网关。把 kill 和
start 拆到两次工具调用/两个终端步饗，中间的下线窗口会让依赖它的 agent 下一次
模型调用直接 `Connection error`——连生成下一条重启命令都做不到，形成自锁
（陷阱条目见 `docs/engineering/pitfalls.md` #24b）。推荐用封装好的脚本（端口默认从
config.yaml 的 `listen:` 解析，`--build` 先构建再切换，拉起的是 **daemon**
supervisor+worker，新二进制起不来时自动回滚到 `model-proxy.old` 再拉起并 exit 1）：

```sh
scripts/restart_serve.sh --build          # 构建 + 快照(.old) + 切换 + daemon 重启 + 失败回滚
```

脚本的完整顺序（一次调用内原子完成）：`go build -o model-proxy.new` →
`cp model-proxy model-proxy.old`（回滚快照，仅换入新二进制时创建）→ `mv .new
model-proxy`（unix inode rename，不动运行中的进程）→ `serve stop`（daemon
supervisor 或占 pidfile 的前台 serve，优雅→SIGKILL；脚本自管的 `--log-file`
pidfile 与 config `log_file:`/`$TMPDIR` 派生两处都探测）→ 端口残留 SIGINT→
SIGKILL 兜底 → 等端口释放 → `serve daemon --log-file serve.log` → 等端口监听
（含 1s settle 复查，防"绑定即崩"的假成功）。失败回滚：先 `serve stop` 掉起不来的
新 daemon（否则 pidfile 存活会让回滚的 daemonize 拒绝启动）→ `mv model-proxy.old
model-proxy` → 重新 daemon；回滚成功 **exit 1**（含义是"未部署"，网关在旧二进制上
服务），双败则明确报 DOWN。因此 config 建议显式设置 `log_file:`（本仓为
`~/model-proxy/serve.log`）：脚本 daemon、裸 `serve stop`/`serve status`、
login/logout 的 SIGHUP 全部经 `<log>.pid` 找到同一个 daemon。

手动等价做法仍是**单条命令**完成切换：

```sh
# 1) 先构建（不动运行中的进程）：
go build -o model-proxy.new . && cp model-proxy model-proxy.old && mv model-proxy.new model-proxy
# 2) 原子切换（停+启一体，下线窗口 <1s；daemon 模式）：
./model-proxy serve stop; \
  PIDS=$(lsof -tiTCP:<PORT> -sTCP:LISTEN); [ -n "$PIDS" ] && kill -INT $PIDS; \
  while lsof -tiTCP:<PORT> -sTCP:LISTEN >/dev/null 2>&1; do sleep 0.1; done; \
  ./model-proxy serve daemon --log-file serve.log && \
  for i in $(seq 1 60); do lsof -tiTCP:<PORT> -sTCP:LISTEN >/dev/null 2>&1 && break; sleep 0.1; done
# 3) 2) 失败（端口没回来）时回滚：
./model-proxy serve stop; mv model-proxy.old model-proxy && ./model-proxy serve daemon --log-file serve.log
```

`serve stop` 发 SIGTERM 触发优雅退出（supervisor 转发 worker：drain + final
flush）；端口按 config.yaml 的 `listen:` 替换（本仓开发机为 15722）。只杀端口
监听者对 daemon 模式只杀掉 worker，supervisor 约 1 秒后就会重拉它抢回端口（见
`docs/engineering/pitfalls.md` #24b）——必须先停 pidfile 属主。

### 性能剖析（可选）

- 环境变量 `MP_PPROF=1` 启动(前台或 daemon 均继承)后,proxy handler 暴露
  `http://127.0.0.1:<LISTEN>/debug/pprof/`(与 `/debug/schedule` 同一浏览器来源
  防护)。默认关闭:heap profile 可能携带请求数据采样,仅调试时开启,配合
  `go tool pprof` 使用。
- serve 进程在 `GOMEMLIMIT` 未设置时默认套 1GiB 软 GC 上限
  (`internal/cli/serve/memlimit.go`,启动日志可见);操作者显式设置的
  `GOMEMLIMIT`(含经 supervisor 继承的)永远优先。常驻堆仅数十 MB,正常流量
  完全碰不到上限;它是历史堆失控(request-log indexer 整批持有 body、analytics
  逐行时区加载把 RSS 顶到数 GB)的保险丝——逼近时 GC 更勤快而非进程 OOM。

---

## 2. `takeover <client>` — 接管客户端配置

```
takeover <client>   # client = 模板名（takeover list 查看）| all
takeover list       # 可用模板:内置预设 + ~/.model-proxy/takeover-templates 覆盖
```

逻辑（`internal/takeover/takeover.go` 的 `RunTakeover`）：备份每个客户端配置（verbatim + sha256 meta，幂等）到 `<configDir>/.model-proxy/`，再按**模板**改写指向代理。客户端集合来自模板解析（`internal/takeover` 的内嵌 presets + `~/.model-proxy/takeover-templates/<name>.yaml` 用户覆盖/新增，同名覆盖预设），不再读 config 的 `takeover:` 块（已移除，残留即报迁移错误）。模板声明：目标 `file`、`format`（json|toml|env）、`create`（文件不存在也接管，restore 删回不存在——stepcode 的可选 models.json、zcode 的 provider_config.json）、`base_url`（bare|v1）、`provider_id`、`proxy_url`（默认 http://<listen>）、格式专属补丁（json.set / toml.top_keys+sections / env.set，支持 `{{base_url}}/{{token}}/{{provider_id}}/{{display_name}}/{{proxy_url}}` 占位）与可选 `models:` 块（opencode/pi/kimi/zcode 等模型元数据形状，hydrate models.dev）。未知 client 名是硬错误（列出可用模板）。接管/还原在首个 mutation 前把操作意图写入 `<configDir>/.model-proxy/op-journal.json`（全部成功才删除；残留即上次中断，本次以 warning 透出并收敛），改写后按模板 drift 探针做回读校验（没落 key 当场报错）——契约细节见 `docs/client-takeover.md`「机制契约」。

### 输出

- **stderr**（`log.Printf`，每客户端两行）：
  ```
  takeover <client>: <FILE> (backup -> <BAKDIR>/)
    ✓ <client> done
  ```
  `restore` 对应：`restore <client>: <FILE> (from <BAKDIR>/)` -> `  ✓ <client> restored`。
- **stderr 跳过**（仅 `all`：某客户端配置文件不存在 -> agent 未安装时，跳过该客户端继续其余）：
  ```
    ~ <client> skipped (config not present: <FILE>)
  ```
  `restore all` 对应：`  ~ <client> skipped (no backup in <BAKDIR>/)`。单客户端（`takeover <client>`）缺文件仍是硬错误——`create: true` 模板（stepcode 的可选 models.json、zcode 的 provider_config.json）例外：缺文件也接管，以空 `.bak` + `created: true` meta 标记代替内容备份，restore 把文件删回"不存在"（`all` 仅当父目录存在即 agent 已安装时才创建）。
- **stderr 告警**（仅带 models: 块的模板，某个模型无 models.dev 元数据时，每个模型一行）：
  ```
  warning: model <MODEL> at <PROVIDER>: no models.dev metadata - wrote defaults (ctx=200000 out=16384 text-only)
  ```
- **stderr 漂移警示**（改写成功后立即对本次接管的 client 复检 proxy 指针，复用 `doctor --live` 的模板化漂移检测；仅仍有漂移时每个 client 一行）：
  ```
    ⚠ <client> drift detected right after takeover: <FILE> points to <CURRENT>, want <EXPECTED>
  ```
  `guard.audit` 开启时按 doctor 同款语义追加一条 kind=drift 安全审计记录（agent=takeover，同日同 client 去重，见 §19）；审计追加失败只 stderr 提示。漂移不影响 exit code。`restore` 不做该校验（恢复原状是预期）。

失败：`log.Fatal(err)` -> stderr + exit 1（config 加载失败 / 模板解析失败 / 未知 client / 备份失败 / 改写失败）。kimi 模板写 `~/.kimi-code/config.toml`：注入 `[providers."model-proxy"]`（`type = "openai"`，base_url 带 `/v1`）+ 每个暴露模型一个 `[models."<name>"]` 块；开启 `web.auth.api_keys_file` 后需把 `PROXY_MANAGED` 占位 key 换成文件里的真实 key。

---

## 3. `restore <client>` — 还原客户端配置

```
restore <client>   # client = 模板名（takeover list 查看）| all
```

逻辑（`internal/takeover/takeover.go` 的 `RunRestore`）：从 `<BAKDIR>/<client>.bak` verbatim 复制回原路径。输出同 §2 的 restore 行。失败：`log.Fatal` -> stderr + exit 1（无备份 -> `no backup for <client> in <BAKDIR>: ...`）。

---

## 4. `login <provider>` — 登录

```
login <provider> [--label <name>] [--replace]
                 [--from-env VAR [--from-env-ak VAR --from-env-sk VAR] | --from-codex]
```

逻辑（`internal/cli/login/login.go` 的 `CmdLogin`）：经 `RunProviderLogin` 按 `provider_id` 分派。aqp=SSO、codex=OAuth device flow、static/zhipu/deepseek/kimi-code/mimo/qwen-plan/step-plan/typesafe/openrouter/opencode-go=apikey 池、volcengine=apikey+AK/SK 三元组池。成功后 `MaybeReloadDaemon`（热重载运行中的 serve，无 daemon 时静默 no-op）。`add` 命令复用同一分派。

包切分：`internal/cli/login` 只是交互 shell（命令编排、flag 解析、stdin 提示、终端输出、loopback 回调页、daemon nudge）；传输中立核心在 `internal/login`（codex device flow、AQP SSO 客户端、apikey/volcengine 池的校验/去重/写入/删除），Web 层（`internal/app`）与 shell 驱动同一核心。交互式输入 API key 时终端**明文回显**是有意的：stdin 同时服务管道/脚本输入（`echo key | model-proxy login …`），`term.ReadPassword` 会破坏非终端输入；凭据不会进入日志，回显只存在于用户自己的终端缓冲。

### 凭据存储后端（config `credentials:` 统一开关 + env override）

两类凭据共用一个开关：config 顶层 `credentials: file|keychain`（默认 file），同时驱动 apikey 池与 codex/aqp OAuth store。env `MP_CRED_STORE`（`file|keychain|auto`）保留为**仅 OAuth 侧的显式 override**：优先级 env 非空 > config > 默认 file；`auto` = 按 keychain 可达性探测（收敛前的旧默认，现为 opt-in）。env 与 config 不一致时 `config check` 和启动/reload 日志各打一行，列出两侧生效值与来源（env/config/default）。

codex/aqp OAuth store 经 `credstore.Ref` 读写：`file` = 历史行为（0600 明文文件 + temp+fsync+rename 原子写）；`keychain` = 整 blob 一条 keychain 记录，后端不可达时 fail-closed 报错。keychain Save/Load 同时维护无秘密的 0600 `<path>.keychain-origin`（旧 keychain-only 条目首读补写）；首次读到遗留明文文件会懒迁移进 keychain 并把原文件改名为 `<path>.migrated.bak`（保留一代回滚）。OAuth blob 不做 keychain→file 自动回迁（与历史 env 切换一致）——切回 file 需重新 login；logout 在当前 keychain 模式或来源标记/迁移档案存在时清理 keychain，失败保留来源标记供跨模式重试，纯 file 历史不碰 keychain。

apikey 池（`<name>_apikeys.json` 与遗留单账号文件）：`keychain` 模式下 `accounts.Store` 把 api_key/access_key/secret_key 逐条写入 OS keychain（经 credstore 的 entry API，service `model-proxy`，键 `<providerName>/<accountId>/<field>`），池文件只留 `{id, label, added_at}` 元数据；明文池与遗留文件在首次读取时懒迁移（池文件原地重写为纯元数据，遗留文件改名 `.migrated.bak`）。保存时先写 keychain 再写元数据；删除账号时先删 keychain 条目成功才落元数据，避免"元数据没了秘密还留钥匙串"的孤儿。keychain 不可达一律 fail-closed 报错，不静默回落明文。**反向回迁**：file 模式读到纯元数据池时按条目恢复；只有全部凭据完整且推导 ID 与原 metadata/keychain namespace 一致才写 0600 明文池，不完整 Volcengine AK/SK、缺条目或非规范 ID 均保留为 `ReloginNeeded`。普通 Save 不得遗漏尚未处理的 metadata ID；放弃账号需显式 logout。完整回迁先写无秘密、0600 的 `<pool>.keychain-origin`，读路径保留 keychain 副本；`Store.RemoveAccount`/`RemoveAllAccounts` 在 logout 时按标记清理，失败保留 pool/标记供重试，纯 file 无标记不碰 keychain。模式经 `accounts.SetProcessCredentialsMode` 在 config 加载点（`LoadCmdConfig`/`CmdLogin`/`config check`/serve 构造与 reload）同时应用到池后端与 credstore OAuth 模式，未加载 config 的调用点保持 file 默认。

测试二进制默认解析为 file 模式，绝不触碰真实 keychain；keychain 语义测试用 `keyring.MockInit()` 内存 mock。

### 通用

- 无 provider 参数 -> stdout 打印 usage + `available providers:` 列表（每行 `  <name> (provider=<provider_id>)`），exit 0。
- 未知 provider -> stderr `unknown provider "<NAME>"; available: <providerNames>` + exit 1。
- 任意登录失败 -> stderr `login failed: <err>` + exit 1。

### aqp（SSO，`RunLogin`）

stdout（引导浏览器）：
```
Open a browser (or copy the link below into one) to complete your company Google login:
  <LOGIN_URL>

After logging in, the browser will try to redirect back to this machine...
Once you've finished logging in (or the redirect above succeeded), come back here and press ENTER...
```
回调收到后：`[GoogleGateway] Received login-complete signal, checking AQP session` / `[GoogleGateway] Ignoring OAuth callback code/state (AQP Soup SSO flow)`。成功：
```
[GoogleGateway] login complete: <EMAIL> (project=<PROJECT_ID>)
  store: <STORE_PATH>

Login complete. You can now run `model-proxy serve`.
```

### codex（OAuth device flow，`internal/cli/login/codex_login.go` 的 `runCodexLoginFlow`，由 `login.go` 的 `RunProviderLogin` 分派）

stdout：
```
Requesting device code from OpenAI...

  Open this URL: <VERIFY_URL>
  Enter code:   <USER_CODE>

Waiting for authorization (15 min timeout)...
Authorized. Exchanging code for tokens...
✓ codex OAuth tokens saved to <AUTHFILE>
  account_id: <ACCOUNT_ID>

You can now use codex-native models (gpt-5.5) through the proxy.
```

### apikey 类（zhipu/deepseek/kimi-code/mimo/qwen-plan/step-plan/typesafe/openrouter/opencode-go，`runApiKeyLoginWithInput`）

- stdout 提示：`Enter API key for <PROVNAME>: `（stdin 读 key）。
- stderr（当存在可校验端点时）：`Validating API key...`。校验端点由 `apiKeyValidationURL` 解析：配了 `usage_url` 的用它（zhipu/deepseek/**kimi-code** 均配；mimo 无计费端点故不配，回退 `/models`）；**未配 `usage_url` 的回退 `openai_base_url/models`**（qwen-plan 无公开用量接口，不配 `usage_url`；step-plan 虽有官方用量端点，默认 login 仍有意保持 `/models` 校验——`Quota()` 的 `/usage` 由 `openai_base_url` 派生、不依赖 `usage_url`，无需为此改配），openai base 也没有时回退 **`decisions_base_url/models`**（typesafe：纯 decisions provider）。校验 = GET 该端点 with `Authorization: Bearer <key>`；**401/403 或网络错误** → `login failed: validation failed: HTTP <N>: <BODY>`（exit 1，**不写池**）；其余状态码（200/404 等）= key 通过（写池）。usage 拒后的 `/models` 二次回退**只对能拒 key 的 /models 生效**：openrouter 的 `/models` 公开且忽略 Bearer（坏 key 也 200），usage 端点（`/api/v1/key`）拒了就是拒了（`provider.ModelsAuthless`，opencode-go 同列）。**`ModelsAuthless` 且无 `usage_url`**（opencode-go）时校验端点永远不能拒 key，登录跳过 Bearer GET、改用候选 key 发一次最小真实请求（provider `ProbeRequest` → `openai_base_url/chat/completions`，第一个 config 模型）：401/403/信封鉴权失败/网络错误 → `login failed: validation failed: …`（exit 1，不写池）；**429/5xx → 无法判定**（exit 1、不写池，报 `key validation inconclusive` 提示稍后重试——探测已被计费，但限流/上游故障说明不了 key 好坏）；其余状态放行——三态判定契约详见 backend-contracts.md。
- 重复 id 且非 `--replace` -> stdout 提示 `Account "<LABEL>" is already logged in. Replace its key? [y/N] `；答非 y -> `login cancelled`（exit 1）。
- 成功 stdout：`✓ Saved account <MASKED_ID> (<LABEL>)`（绿）。

### volcengine（`runVolcengineLoginWithInput`）

stdout 依次提示（stdin 读三元组）：
```
Ark API Key (对话用，控制台创建): 
Volcengine Access Key ID (GetAFPUsage 用，IAM 密钥): 
Volcengine Secret Access Key: 
```
- stderr（配了 `usage_url` 或填了 AK/SK）：`Validating credentials...`。校验在 `addVolcengineAccount` 内顺序执行：先 GET `/api/plan/v3/models` with `Authorization: Bearer <Ark key>`（**401/403 或网络错误** → `login failed: validation failed: ...`，exit 1，**不落盘**）；通过后，若 AK/SK 都非空，再签名 GetAFPUsage（失败 → 同上 exit 1，不落盘）。
- AK/SK 可缺省（仅 chat 账号），但**必须成对**：只填 AK 不填 SK（或反之）→ `login failed: AccessKey and SecretKey must both be set, or both be empty for a chat-only account`（exit 1，不落盘）。
- 成功同 apikey：`✓ Saved account <MASKED_ID> (<LABEL>)`（绿）。

### 凭据导入（`internal/cli/login/import.go`，免粘贴）

两条非交互导入路径，成功后同样走 `MaybeReloadDaemon` 热重载。**安全约定：导入的 secret 值从不回显、不进日志/错误信息；错误只点名文件/字段/变量名；成功输出只有掩码账号 id。**

- `login codex --from-codex`（`RunCodexImport`）：读取官方 codex CLI 登录态 `~/.codex/auth.json`（格式 `{"OPENAI_API_KEY", "tokens": {id_token, access_token, refresh_token, account_id}, "last_refresh"}`），三个 token 必须非空，经 `provider.WriteCodexAuthFile` 写入本代理的 `<provName>_oauth_auth.json`（`auth_mode=chatgpt`，`account_id` 缺省时从 id_token JWT 解析，`last_refresh` 沿用源文件）。仅对 `provider_id: codex` 的条目有效（其他 provider → `--from-codex is only valid for codex providers ...`，exit 1）；与 `--from-env*` 互斥。
  - stdout：`✓ Imported codex CLI credentials → <AUTHFILE>` + `  account_id: <MASKED>` + 一行提示（导入的 access_token 可能已过期，代理在 refresh_token 有效时按需 refresh）。
  - 文件缺失 → `codex CLI credentials not found at <PATH> (run \`codex login\` first, ...)`；非法 JSON → `<PATH> is not valid JSON (...)`（不引用文件内容）；缺 token → `<PATH> is missing tokens.<FIELD> (...)`；apikey 模式（有 `OPENAI_API_KEY` 无 tokens）→ `<PATH> is an apikey-mode codex CLI login ...`（改用交互 device flow）。均 exit 1、不落盘。
- `login <provider> --from-env VAR`（`runFromEnvLogin`）：apikey 类 provider 从环境变量读 key，之后与交互登录完全同路（校验、去重、`--label`/`--replace`、重复 id 的 stdin 确认）。变量不存在或为空 → `environment variable <VAR> is not set or empty`（exit 1）。codex/aqp 不支持（报错并提示 `--from-codex`/SSO）。
- volcengine 追加 `--from-env-ak VAR` / `--from-env-sk VAR`（可选、成对，语义同交互）：三值全从环境读，**不触发 AK/SK 的 stdin 提示**（`runVolcengineLoginFromEnv`）；单独用 ak/sk flag 而无 `--from-env`、或对非 volcengine 用 ak/sk flag 均报错 exit 1。

---

## 4b. `presets list` / `add <preset>` — 预设目录与一键接入

```
presets list [--config PATH]
add <preset> [--config PATH] [--label NAME] [--replace]
             [--api-key-env ENV] [--yes]
```

逻辑（`internal/cli/presets/presets.go`）：

- 目录**派生自内置注释模板**（`configdomain.DefaultConfigYAML`），过滤到已注册实现的 provider_id；`aqp` 因内网 SSO 端点不进公共目录。模板即权威，无第二份 endpoint/模型知识。
- `add`：① 干跑合并——算出"模板 provider 条目并入 provider store 后"的 effective 配置（`PreviewMergeBlock`，与 `MergeBlock` 同一合并逻辑）并校验，**不落盘**；② 歧义门——对合并后 effective 配置计算：preset 模型同时出现在其他已配置 provider 且无显式 `routes:` 条目时，非 TTY 拒绝 exit 1（提示 `--yes`），TTY 询问 y/N；拒绝时 store 与 config.yaml 都字节不变（无凭据的 provider 条目绝不能进入下一次 reload）；③ 门通过才经 `MergeBlock` 写入 provider.json store（同一 mutation 吸收并剥离 config.yaml 残留的 `providers:` 段；条目已存在则跳过，幂等）；④ 复用 `login.RunProviderLogin` 登录；⑤ `MaybeReloadDaemon` 热重载；⑥ 打印 `model-proxy test <首个模型>` 下一步。
- `--api-key-env ENV`：从环境变量读 API key（脚本化，不落 stdin 历史）。变量为空 -> stderr 报错 exit 1。
- 未知 preset -> stderr 列出全部可用 preset + exit 1。config.yaml 不存在 -> 提示 `config init` + exit 1。

---

## 5. `logout <provider>` — 登出

```
logout <provider> [--label <name>] [--all]
```

逻辑（`cmdLogout`）：aqp/codex/无池文件 -> 单文件 `Logout()`；有池文件 -> 池路径（`--all` 清空 / `--label` 删指定 / 否则交互式列号选择）。

### 输出

| 场景 | 流 | 文案 |
|---|---|---|
| 无 provider 参数 | stdout | `usage: model-proxy logout <provider> [--label <name>] [--all]` + `available providers:` 列表，exit 0 |
| 未知 provider | stderr | `unknown provider "<NAME>"; available: <providerNames>` + exit 1 |
| aqp/codex/单文件成功 | stdout | `✓ Logged out`（绿） |
| 池为空 | stdout | `Not logged in.`（黄） |
| 交互式选择（池） | stdout | `Accounts for <PROVNAME>:` + 每行 `  <N>) <LABEL>  (#<MASKED_ID>  added <ADDED_AT>)` + `Remove which (number)? `（stdin） |
| `--all` 成功 | stdout | `✓ Removed all accounts from <PROVNAME>`（绿） |
| `--label`/选中单号成功 | stdout | `✓ Removed account <MASKED_ID>`（绿） |
| `--label` 未命中 | stderr | `no account labeled "<LABEL>" in <PROVNAME>` + exit 1 |
| 选号非法 | stderr | `invalid selection` + exit 1 |

成功后 `maybeReloadDaemon`。

---

## 6. `usage [provider]` — 用量

```
usage [provider]   # 无参数 = 所有已配置 provider
```

逻辑（`internal/cli/stats/usage.go` 的 `CmdUsage` -> `PrintProviderUsage` -> `provider.Provider.Usage()`）：无参数时
按 provider 名排序逐个打印，块间用 `usageDivider` 分隔。未知 provider -> stderr
`unknown provider ...` + exit 1。

### 分隔符

```
const usageDivider = "────────────────────────────────────────"
```
仅块**之间**打印，不在首块前/末块后。

### 池化 provider（≥2 账号，`PrintProviderUsage`）

每账号一块，块间 `usageDivider`，每块首行：
```
<LABEL> (<MASKED_ID>)
```
然后为该账号构建绑定凭据的虚拟 provider，并调用它的 `Usage()`；账号间不得共享
凭据或绕过统一 Provider 接口。

### 单账号/非池化（aqp/codex）

`p.Usage()` 失败 -> stdout `  (usage unavailable: <ERR>)`（黄）。取数因**出站代理拨号失败**而失败时，先打一行黄色说明 `Proxy <ADDR> is unreachable (<CAUSE>) — fix: model-proxy provider set <NAME> --proxy-url <URL|off|inherit>`，再打原始错误行（证据保留）。

### 每个 provider 展示契约（首行固定）

**所有 provider 的展示函数首行必须是**：
```
Provider:   <PROVNAME>
```
（`cDim("Provider:  ")` + `cBold(cBlue(provName))`，两空格对齐）。这是 `usage`（无参数）多块输出一致性的硬约束（Provider 接口注释规定）。

| provider | 关键行（首行之后） |
|---|---|
| aqp (`AqpProvider.Usage`) | `Account:    <EMAIL>`；`Project ID: <ID>`；`Usage:      [<BAR>] <PCT>% used · $<USAGE> / $<TOTAL>  (balance $<BAL>, <PLAN>, <YEAR>-<MONTH>)`；`Store:      <PATH>` |
| codex (`CodexProvider.Usage`) | `Account:   <EMAIL|"(unknown)">`；`Plan:      <PLAN_TYPE>`；`Credits:   unlimited`/`has credits (<BAL>)`/`none`；`Rate Limit:` 状态；`Usage:` `limit reached` 或 `[<BAR>] <PCT>% used · <USED> / <TOTAL> credits, resets <DUR>` |

> `<PCT>` 为已用百分比，统一保留小数点后一位（如 `56.8%`、`25.0%`）。
| zhipu (`ZhipuProvider.Usage`) | 5h/weekly token 限额 + 月度时间限额（带进度条）；`TIME_LIMIT` 按 MCP 工具（search-prime/web-reader/zread）分解；回退：OpenAI 风格模型列表 |
| deepseek (`DeepSeekProvider.Usage`) | `Available:  no (insufficient balance)`（余额不足时）；各币种 `total/granted/topped-up` 余额 |
| volcengine (`VolcengineProvider.Usage`) | 无 AK/SK：`Note:` 说明 + 列 config 模型；有 AK/SK：`Plan: <PLAN_TYPE>` + `AFPFiveHour/Daily/Weekly/Monthly` 各窗口 Quota/Used/Remaining/ResetTime |
| kimi-code (`KimiCodeProvider.Usage`) | `Plan:       Kimi Code membership`；`Weekly limit`（Ultimate，7d）+ `5h limit`（Short，5h）+ 其他限额窗口（带进度条/重置时间）+ `Extra usage`/`Monthly cap` 钱包窗口（`n/a`）。取自 `/usages`。拉取失败：`Usage:      (<ERR>)`（红色；错误串为空时打印 `(unavailable)`) + 控制台提示 + 列 config 模型 |
| step-plan (`StepPlanProvider.Usage`) | `Plan:       <套餐名>`（上游给了才打）；窗口行 `Step Plan Credit`（有 Credit 桶时；Ultimate：全部桶聚合为一条进度条，可带重置时间/耗尽 ETA）及其下的 `Usage:` 数字行；Notes：`Call eligibility: …`（调用资格及上游给的原因）、`Credit bucket <type>: <remaining> / <total> remaining[; expires at …]`（逐桶余量与到期，至多 8 条）、`Subscription expires at …`、`Plan state: …`（非 known 时）、`Usage & subscription: <控制台 URL>`（补充入口）。取自 `GET <openai_base_url>/usage`（官方 `/step_plan/v1/usage`）。拉取失败：`Usage:      (<ERR>)`（红色）+ `Details:    <控制台 URL>` + 列 config 模型 |
| mimo (`MiMoProvider.Usage`) | `Billing:    pay-as-you-go (no API-key billing endpoint)`；`Usage:` 两行 Notes（控制台 URL）+ 列 config 模型（qwen-plan 同模式；余额端点走浏览器 SSO cookie，API key 拿不到） |
| openrouter (`OpenRouterProvider.Usage`) | `Account:   <key label>`；`Billing:   prepaid credits (pay-as-you-go)`；窗口行：Key credit cap（可选，带剩余百分比）/ Spend (today|this week|this month)（带 UTC 重置倒计时）/ Free-model req/day；Notes：充值页 URL（+free tier 标记）。取自 `GET /api/v1/key` |
| opencode-go (`OpenCodeGoProvider.Usage`) | `Plan:       OpenCode Go`；窗口行 `5h limit`/`Weekly limit`（Short，5h/7d）+ `Monthly limit`（Ultimate，带进度条/重置时间/耗尽 ETA）。取自 `GET <openai_base_url>/usage`（percent=已用百分比；端点未公开）。拉取失败：`Usage:      (<ERR>)`（红色；错误串为空时打印 `(unavailable)`) + 控制台提示 + 列 config 模型 |

重置时间格式：`<duration>(at <time>)`；`FormatResetAt`：今天显示 `HH:MM`，否则 `MM-DD HH:MM`。

---

## 7. `models` — 模型列表

```
models [provider]
models refresh <provider> [--force]
models peek <provider>
models pull
```

### `models [provider]`（`cmdModels`，无 `refresh`/`pull`）

stdout 表格（`printAllModels`），表头：
```
PROVIDER       MODEL ID               NAME                 CTX         OUTPUT    MODALITIES        SRC         PROTOCOLS
```
列宽：PROVIDER 12 / MODEL ID 22 / NAME 20 / CTX 10 / OUTPUT 8 / MODALITIES 16 / SRC 10 / PROTOCOLS 12（`pad`，左对齐）。每 provider 一组模型（config 名 ∪ hydrate 元数据键，排序）。`SRC` = `models.dev` / `default` / 空。`PROTOCOLS` 是 `~/.model-proxy/model_caps.json` 的只读投影（`loadModelCapsProjection`）：仅当存储的 fingerprint 与 provider 当前 protocol 配置（`providerbuild.ProtocolConfigFingerprint`）一致时使用，否则视为无数据；文件缺失/malformed 静默降级。每模型渲染 Yes 腿按 chat/ant/resp 顺序以 `/` 连接（如 `chat/resp`）；无条目或全 unknown -> `-`；全 No -> `none`。

- 未知 provider -> stderr `unknown provider "<NAME>"; available: <providerNames>` + exit 1。

### `models peek <provider>`（只读拉取上游 /models，不落盘）

`FetchProviderModels` 一次真实拉取（凭据/代理与 refresh 同路径），stdout 逐行输出上游 id（上游自报 display name 时附加在右侧），尾部提示 `models refresh` 写回可调用子集。**不写 store、不探测、不 reload**——Web Add Provider 表单 Fetch 预览（`POST /api/providers/models-preview`）的 CLI 孪生。未知 provider → stderr `unknown provider` + exit 1；上游不可达（未登录/无 /models 端点/网络）→ stderr 原因 + exit 1。

### `models pull`（强制刷新 models.dev 缓存）

stdout：`models.dev catalog refreshed: <N> unique models, etag <ETAG>`。网络错误、
非 2xx、malformed 200 或无 cache 的异常 304：有旧 cache 时 stderr 告警并继续
使用旧值；无可用 cache 时 stderr + exit 1（`log.Fatal`），且不会写入坏响应。

### `models refresh <provider> [--force]`（`cmdModels` refresh 分支 + `probeAndWriteModelsWithUpstream`）

写回目标：`~/.model-proxy/provider.json`（provider store，`WriteProviderModels` →
`providerstore.Mutate`——锁内 RMW + 整体 effective 校验 fail-closed）。同一 mutation 会
吸收 config.yaml 残留的 `providers:` 段（并入 store 后剥离，时间戳备份），随后
`maybeReloadDaemon` 热重载。

候选集：`FetchModels()` 成功 -> `mergeModelIDs(existing, fetched)`；**`FetchModels` 失败（无 `/models` 端点 / 未登录 / 网络错）-> fallback**：stderr 通知 + `mergeStringIDs(existing, routeModelsForProvider(cfg, prov))`。然后统一走 `probeAndWriteModels`。

fetch 成功后先向 stderr 打印 `upstream: added N -> [...]` / `upstream: delisted N -> [...]`（首次以 config 为基线，之后以 `model_caps.json` 的 upstream 台账为基线），再做协议探测。默认跳过两类台账已知的模型——已确定性淘汰且仍在上游列表的，以及未配置且末次探测只有 quota/auth unknown 的（都不自动重探）；`--force` 全量重检。已配置模型始终重验，新模型至少一腿 Yes 才写入 config，全 unknown 的新模型只打印 `config: pending ...`，不落 provider.json。已探到 Yes 但写配置失败的模型下一轮仍是候选。单腿超时取 `min(upstream_timeout,30s)`。

**上游 display name（`provider.ModelInfoLister`，fetch 成功时）**：实现了该可选接口的 provider（kimi-code）会把上游自报的展示名逐行打到 stderr：
```
upstream model name: <ID> -> <DISPLAY_NAME>
```
仅当 display name 存在且 ≠ id 时打印。背景：上游可能在**稳定 id 背后换模型**（Kimi Code 把 "K2.8 Preview" 塞进 `kimi-for-coding`，id 不变、模型已换）——id 集合永远显不了形，上游自报名是唯一信号（也是厂商 CLI 展示给用户的名字）。

**stderr 通知**（第一行无条件打印，第二行仅 fetch 失败回退时）：
```
Refreshing models from <PROVNAME>...
models endpoint unavailable for <PROVNAME> (<ERR>); probing route-configured models instead
```
fallback 且无候选（无 `/models` 且无路由指向它）时追加：
```
no models to probe for <PROVNAME> (no /models endpoint and no routes target it); add routes targeting <PROVNAME> first
```

**stdout（`printKeptModels`，最终保留列表，先于摘要）**：
```
MODEL ID                       NAME                  CTX         OUTPUT    INPUT MODALITIES    SRC         PROTOCOLS
<kept rows>
provider: <PROVNAME>: <N> models
```
列宽：MODEL ID 26 / NAME 20 / CTX 10 / OUTPUT 8 / INPUT MODALITIES 18 / SRC 10 / PROTOCOLS 12。空集 -> stdout `(no models)`（黄）。`PROTOCOLS` 直接取本次探测刚算出的矩阵（不经文件往返），渲染规则同 `models` 列表。**NAME 列优先显示上游自报的 display name**（本次 fetch 的 live 数据，仅 ModelInfoLister provider 有），回落到 id——上游在稳定 id 背后换模型时，这里是唯一可见信号。

**探测与 model_caps.json**：`checkProviderModels` 对每个候选 id 跑 3 协议矩阵探测（`probe.ProbeModelProtocols`：chat / anthropic / responses 腿，anthropic 腿仅在配置 `anthropic_base_url` 时探测），每腿经 `wirecap.ClassifyModelStatus` 归类 Yes/No/Unknown。**已配置模型任一腿 Yes 即保留；没有任何被探测腿结论 No（全部被探测腿 Unknown——瞬态 429/5xx/auth）也保留**（无否定信息不得当成不可调用写回删除——allProbeFailed 兜底只保护已配置模型，护不住单个被限流的模型；未配置 base 的腿是定义上 No，不算否定证据）；**新模型必须至少一腿 Yes 才写入**，其余 drop 或进入 pending（operator disabled 的 model 不探测且无条件保留——disable 是轮换选择不是能力事实，其已存 verdict 原样保留在 model_caps.json；探全失败的 safety net 只按被探测子集判定，disabled rider 不掩盖探测中断）。decisions 协议的 provider（typesafe，无 chat base）不走矩阵：每个候选用实现自己的 System One 探测（`probe.CallableWithEvidence`），单个探测经同一个 `ClassifyModelStatus` 归类、适用同一条保留规则——只有 No（404 / 模型级拒绝措辞）才 drop，已配置模型的瞬态 429/5xx/auth 与网络错误都是 Unknown 而保留，新模型仍须该探测答出 Yes 才写入——decisions 在 chat 矩阵里没有腿，这份肯定证据不体现在矩阵上，探测步骤另以「已证明可调用」的集合（`callable`）把它交给新模型规则与 upstream 台账的 `callable` 字段（2026-12-09 之前新模型规则从矩阵腿上读证据，decisions 的新模型因此一律进 pending、写不进配置）；且保留的模型照常进入返回矩阵与 model_caps.json（chat 三腿恒 No），不会因一次上游抖动从 `/api/models` 消失。已知限制：新 decisions 模型首次探测遇到瞬态失败（5xx/429/网络错误）时会进 pending，但台账的 `pending` 仍取自 no/no/no 矩阵、恒为 false，之后的默认 refresh 不再探测它，要 `--force` 才会重试。探测成功后把该 provider 的新鲜矩阵写入 `~/.model-proxy/model_caps.json`（fingerprint = `providerbuild.ProtocolConfigFingerprint`，best-effort：失败仅 stderr 告警，不影响 refresh；`perr` 时不写；同 fingerprint 下未知腿合并回已存结论——`wirecap.MergeOnUnknown`，瞬态 429/超时不再把已结论腿降级为 `? unknown`；provider 条目另有 `upstream` 台账（每模型的 `first_seen`/`last_seen`/`present`/`callable`/`dropped`/`pending`），供下次 diff 与默认跳过使用，fingerprint 变化时与矩阵一起失效；整文件读-改-写带 mtime 冲突守卫：写前发现文件被 daemon async persist 等并发写者改动时重新 Load 合并再写，不用旧快照覆盖别人的新 verdict），并在**模型集有变化、verdict 或 upstream 台账已成功落盘时** SIGHUP 运行中的 daemon（daemon reload 从磁盘重读 model_caps.json，否则 CLI 写入对运行中 daemon 不可见；落盘失败仅 stderr 告警且不通知——通知只会让 daemon 重读旧文件）。

**stderr 摘要（`printFilterSummary`，列表之后）**：先空行；有 drop 时：
```
filtered out <N> model(s):
  <MODEL>                       excluded by filter rule          # 策略（regex）drop
  <MODEL>                       not callable on any protocol - <LEGS SUMMARY>   # 探测 drop
```
`<LEGS SUMMARY>` 为逐腿摘要，以 ` / ` 连接，如 `chat HTTP 404: <code>: <msg> / anthropic not probed (no base) / responses HTTP 400: invalid model`。全失败（`allProbeFailed`）时表头改为 `filtered out <N> model(s) - probe failed for ALL (likely not logged in / network):`，每行 reason 前缀 `probe failed (login/network?) - `。探测 infra 不可用（`perr != nil`）-> `endpoint probe skipped (<ERR>); list written unvalidated`。

**stderr diff 行（`writeProviderModels` 写盘后，仅当 `kept != existing`）**：
```
config: added <N> -> [<ADDED...>]
config: removed <N> -> [<REMOVED...>]
```
`added`/`removed` 来自 `diffStringSets`，已排序。无变化 -> 不写盘、不打 config diff；verdict 或 upstream 台账已成功落盘时仍 SIGHUP 运行中的 daemon。写盘失败 -> stderr `writing models to config: <ERR>` + exit 1（`log.Fatal`）。写盘成功后 `maybeReloadDaemon`（无 daemon/陈旧 pid 文件时静默；daemon 存活但 SIGHUP 发送失败时打 stderr `warning: could not signal daemon ... run `model-proxy serve reload``——否则本次写入要等下次 reload 才生效而用户无感知）。

退出码：成功 0；未知 provider / 写盘失败 -> 1。

---

## 8. `config init|print|check` — 配置管理

```
config init|print|check
```

### `config init`

写 `config.yaml` 到 **CWD**。stdout：`wrote config.yaml`。失败 -> stderr + exit 1。
**CWD 已存在 `config.yaml` 时拒绝覆盖**（保留原文件，stderr + exit 1）——避免一次误操作抹掉现有配置。

**交互式向导**（仅当 stdin 是真实 TTY；管道/重定向/`/dev/null` 保持上面的静态模板行为不变，脚本无感）：依次做四件事——

1. 探测本机已安装的编程客户端（各 takeover 模板声明的 config 路径存在性——预设含 claude/opencode/codex/pi/stepcode/kimi/gemini-cli，复用 takeover 包的路径知识），列出探测结果；
2. 逐个询问启用哪些 provider（清单 = 内置模板 providers ∩ provider 注册表，不硬编码第二份），提示形如 `Enable zhipu (provider=zhipu, 10 models)? [y/N] `（一律默认 N，EOF = N）；
3. 写出**最小 config.yaml**：只含选中 provider 的块（routes 全部自动推导）；落盘前重新 validate（fail-closed）。一个都没选 -> stderr `no providers selected — config.yaml not written` + exit 1；
4. 探测到客户端时询问 `Take over detected client configs now (...)? [y/N] `，确认则当场执行 takeover（幂等备份机制与 `takeover` 命令相同）；最后打印下一步命令：每个选中 provider 的 `model-proxy login <name>`、（未执行 takeover 时）每个探测到客户端的 `model-proxy takeover <client>`、`model-proxy serve`、`model-proxy test <model>`（首个选中 provider 的首个模型，暴露名含 alias）。

模板里的 `scheduling:` 整块默认是注释掉的（每行带 `(default N)`）：所有字段都有代码默认（`internal/config` 的 accessor），不写即用默认，需覆盖时取消注释对应行。`config check` 的 `scheduling:` 摘要行始终打印**生效值**（已覆盖则显覆盖值，未配则显代码默认）。`--config` 与其他命令一致、位置无关（`config --config X check` 与 `config check --config X` 等价）。

### `config print`

stdout：
```
listen: <LISTEN>
provider <NAME>: openai_base_url=<URL> provider_id=<ID> priority=<P> (<N> models)
...
route <EXPOSED>: <N> targets
...
```

### `config check`

- 无效 -> `log.Fatal`（stderr）+ exit 1。
- 有效 -> stdout `✓ config valid`（绿）+ 缩进摘要：
  ```
    listen:    <LISTEN>
    log_file:  <LOGFILE>
    providers: <N>
      <NAME>: <URL> (<ID>, <N> models)
      ...
    routes:    <N> (derived from provider model lists; explicit routes override)
      <EXPOSED>: <N> targets
      ...
    scheduling: threshold=<T> cooldown=<D> persist=<D> rate_backoff=<D> timeout=<D> dwell=<D>
    credentials: pools=<MODE> (<SOURCE>) oauth=<MODE> (<SOURCE>)
    guard: secrets=<ACTION> known_secrets=<BOOL> decode=<BOOL> paths=<ACTION> audit=<BOOL>
      audit_path: <PATH>
      patterns: built-in tables (embedded) + <N> custom (<NAME>, ...)
      extra_paths: <N>
  ```
  guard 段为生效值（load 默认值已应用；`RenderGuardSummary`）：内置规则表嵌入在二进制里，只报「embedded」不报条数——这样 CLI 不需要依赖 internal/guard；自定义扩展（`guard.extra_patterns` 计数 + name 列表、`guard.extra_paths` 计数）来自 config 结构。`credentials:` 行报池/OAuth 两侧各自的凭据存储模式与来源（env/config/default）；env 与 config 不一致时其后追加黄色 `⚠` 提示行。

### 通用

- 无子命令 -> stdout `usage: model-proxy config [init|print|check]` + exit 1。
- 未知子命令 -> stderr `unknown config subcommand: <SUB>` + exit 1。
- config 加载失败（`print`/`check`）-> `log.Fatal`（stderr）+ exit 1（`doctor` 的「无效 config」例外走 stdout，见 §12）。

### Route target 字段（`routes:` 下每个 target）

```yaml
routes:
  <exposed>:
    - {provider: <name>, model: <upstream-model>, priority: <int>, protocol: <anthropic|openai>}
```

- `provider` / `model`：必填。`model` 是该 provider 的真实上游模型名（请求转发时 rewrite 进 body）。
- `priority`：可选，整数，低 = 优先（同 tier/quota band 内先试）；空 = 0。
- `protocol`：可选，**协议转换** (#11)。声明该后端说的协议；与客户端协议不同时，proxy 双向转换（request+response+streaming，含 tools/tool_use/tool_result/image）。空 = 与客户端同协议（字节透传，默认）。
  - `validate` 会校验：`protocol: anthropic` 的 target 其 provider 必须配 `anthropic_base_url`（`protocol: openai` 同理需 `openai_base_url`），否则报错。
  - 已保留：文档/文件、`tool_result` 图片与 `is_error`、Responses `web_search`/`tool_search`、跨协议到 Anthropic 时自动生成的 cache breakpoint。剩余有损项主要是 anthropic↔chat 的 thinking、尚无降级实现的 server tool（如 computer）和 chat `input_audio`。`doctor` 会列出转换路由与剩余有损项。
  - 纯 anthropic 后端可只配 `anthropic_base_url`（provider 校验已放宽为「至少一个 base URL」）。

---

## 8b. `routes [model]` — 路由表查询（离线，不需 daemon）

```
routes            # 列出全部暴露模型的推导路由表
routes <model>    # 单个模型的路由详情
```

逻辑（`internal/cli/status/routes.go` 的 `CmdRoutes`）：纯 config 计算（`routing.RouteTable` —— provider models 按暴露名聚合，alias 改名，priority 继承 provider；显式 `routes:` 覆盖同名推导路由），不访问 daemon。

### stdout（列表模式）

```
MODEL                        TARGETS (in scheduling order)
glm-5.3                      zhipu/glm-5.3 → aqp/glm-5.3 → shopee/glm-5.3 → volcengine/glm-5.3
kimi-k3                      kimi-code/k3 → aqp/kimi-k3 → shopee/kimi-k3 → volcengine/kimi-k3
```
- 目标按 `(priority, provider)` 排序；`provider/上游真实模型名`，别名模型显示真实名。
- 无路由 -> `(no routes)` + exit 0。

### stdout（详情模式）

```
route kimi-k3 — 4 target(s)
  alias of kimi-code/k3
  • kimi-code    model=k3                       priority=1 tier=plan
  • aqp          model=kimi-k3                  priority=2 tier=plan
```
- 第二行来源说明：alias / `derived from provider model lists` / `explicit routes: entry (overrides derivation)`。
- 目标声明协议时追加 `protocol: <P> (declared)` 行。

### 失败（stderr + exit 1）

| 场景 | 文案 |
|---|---|
| 未知模型 | `✗ no route for model "<M>"; available: <SORTED_NAMES>` |

---

## 9. `schedule` — 调度查询（需 daemon）

```
schedule   # 查询运行中 daemon 的 GET /debug/schedule
```

逻辑（`internal/cli/status/schedule.go` 的 `CmdSchedule`）：HTTP GET `http://<LISTEN>/debug/schedule`，10s 超时，渲染 `clicommon.RenderScheduleRoutes`（`internal/cli/clicommon/common.go`，与 `serve status` 共享）。

### stdout（`renderScheduleRoutes`，每路由一块）

```
<MODEL> → <FIRST_CHOICE_PROVIDER>
    pinned: <PROVIDER> (<到期>)                          # 仅当该路由有 pin
    <PROVIDER> <TIER>  surplus <+0.00>  p<PRIORITY><EXTRA>
    ...
    sticky:  <STICKY_PROVIDER>, <N>s dwell left      # 仅当有 sticky
```
- `<EXTRA>`：不可用时追加 ` (unavailable)`（红）；peak 时追加 ` peak`（黄）。
- 池化 provider 在 ordered 上方多一行：`    pool: <PARENT> (<N> accounts, <M> available)`。
- route 声明了非默认调度策略时多一行：`    strategy: <NAME>`（如 `load_balance`；默认 quota 不标）。
- 每路由块后一空行。
- 无路由 -> stdout `(no routes)` + exit 0。

### 失败（stderr + exit 1）

| 场景 | 文案 |
|---|---|
| 不可达 | `✗ cannot reach daemon at <LISTEN>: <ERR>` + 换行 `is `model-proxy serve` running?` |
| 非 200 | `✗ daemon returned HTTP <CODE>: <BODY_TRUNC_200>` |
| 解析失败 | `✗ parse schedule response: <ERR>` |

---

## 10. `stats` — 调用统计（需 daemon + web.enabled）

```
stats [--from TIME] [--to TIME] [--provider P] [--model M] [--bucket B] [--granularity day|month] [--cost] [--json]
```

逻辑（`internal/cli/stats/stats.go` 的 `CmdStats` -> `RenderStats`）：GET `http://<LISTEN>/api/stats?...`，10s 超时。`--from`/`--to` = 相对时长（`1h`、`7d`）/ `now` / unix 秒 / RFC3339（相对形式在 CLI 侧按调用时刻换算成 unix 秒，`--to now` 留给 daemon 自己的 now，绝对形式原样透传——`clicommon.SetTimeWindow`，形式定义与 `audit` 同源；其它拼写在 CLI 侧报错、不发请求：stderr `✗ --from "<VALUE>": use now, a duration (1h, 7d), unix seconds, or RFC3339` + exit 1）；默认 60min 前..now；`--bucket` 仅展示聚合（`1m`/`10m`/`1h`，存储恒为 1 分钟）；`--json` 原样返回。

> `--granularity day|month` 或 `--cost` 任一存在时，改走 `/api/analytics`（按自然日/月聚合，存储恒为 1 分钟），表格头与列由 `formatAnalyticsTable` 渲染（见下）。两者都省略时输出与原 `stats` 完全一致。

### 摘要行（人类可读模式）

所有人类可读（非 `--json`）输出的**第一行**是一句话摘要，由已取回的查询结果直接聚合，不再发第二次请求：

```
今天 214 请求 · 成功率 97.2% · 等价成本 $3.21 · kimi-code 承担 61%
```

- 窗口名：`[from, to]` 落在当天内显示 `今天`，否则 `MM-DD HH:MM ~ MM-DD HH:MM`。
- `成功率` = `(requests − failures − 429) / requests`（`/api/stats`、`/api/agents` 路径；`/api/analytics` 无失败计数，该段省略），下限钳到 0.0%。
- `等价成本`：仅 `/api/analytics` 且窗口内至少一个已定价点时出现（未定价点不计入）。
- `承担 <P>%`：请求数占比最高的 provider（stats/analytics）；`--by-agent` 时为总 token（input+output+cache_create+cache_read）占比最高的 agent（与表格排序一致）。
- 无数据：摘要行为 `<窗口> 暂无数据`（后续仍打印原有的 `(no stats in range ...)` 行）。

`--json` 输出结构不变（原样透传，无摘要行）。

### stdout（表格，`formatStatsTable`）

表头（`bucketLabel`：60->`1m`、3600 整除->`Nh`、否则`<min>m`）：
```
provider         model               <BUCKET>      reqs failover     429     fail     input    output   lat(ms)  ttft(ms)
```
每行：`<PROVIDER(16)> <MODEL(18)> <MM-DD HH:MM(12)> <reqs(8)> <failover(8)> <429(8)> <fail(8)> <input(10)> <output(10)> <lat(ms)(8)> <ttft(ms)(8)>`（`compactNum`）。`lat(ms)`/`ttft(ms)` = 该桶内**流式应答**的平均上游响应头时延 / 平均首字时延（毫秒，`latency_ms_sum`/`ttft_ms_sum` ÷ `first_byte_count` 四舍五入——非流式应答不计样本；0 表示无样本）。

空结果 -> stdout `(no stats in range <FROM> .. <TO>, bucket <BUCKET>)` + 换行（`FROM`/`TO` = `MM-DD HH:MM`）。

`--json` -> stdout 原始 JSON（`StatsResp`）。

### `--granularity` / `--cost`（`renderAnalytics` -> `/api/analytics`）

任一存在时改走 `/api/analytics`：`--granularity day|month`（仅 `--cost` 时默认 `day`）按自然日/月聚合（存储恒为 1 分钟）；`--cost` 额外追加等价成本列（未知价格 = `n/a`）。表格（`formatAnalyticsTable`）：

```
provider         model               <day|month>     reqs      input    output      cost
```

每行 = 一个 (provider, model) 在窗口内的 SUM（reqs/input/output）；`cost` 列仅 `--cost` 时出现，已定价 = `$X.XX`（点相加），未定价 = `n/a`。`--json` -> stdout 原始 `/api/analytics` 响应（`AnalyticsResp`）。两者都省略 = 走 `/api/stats`，输出与原 `stats` 完全一致。

### `--by-agent`（`renderAgents` -> `/api/agents`）

带 `--by-agent` 时改走 `/api/agents`（agent 维度：哪个客户端发的请求），把窗口内所有 (agent, provider, model, minute) 桶按 agent 折叠成「谁在烧我的配额」汇总表，按总 token（input+output+cache_create+cache_read）降序：

```
agent / model            reqs     input     output  cache_create  cache_read     total      lat     fail
```

每行 = `<AGENT(24)> <reqs(8)> <input(10)> <output(10)> <cache_create(12)> <cache_read(11)> <total(10)> <lat(8)> <fail(8)>`（`compactNum`；`lat` 为流式应答的平均延迟，÷ `first_byte_count`），每个 agent 行下按 token 降序缩进列出其 per-(provider, model) 分解行。`--from`/`--to`/`--bucket` 仍适用；`--provider`/`--model`/`--agent` 过滤在此模式同样生效（作为 query 参数传给 `/api/agents` 由服务端过滤）。`--json` -> stdout 原始 `/api/agents` 响应（`AgentResp`）。agent 识别见 `DetectAgent`——按 `User-Agent`：`claude-cli`/`claude-code` -> `claude-code`，`codex` -> `codex`，`opencode` -> `opencode`，`pi/` -> `pi`；完全没有 UA 时才看 `x-claude-code-session-id`（带该头记 `claude-code`，否则 `unknown`）；其余 -> UA 派生标签（产品 token，如 `curl`），纯空白 UA 才是 `other`（权威定义见 `docs/web-api.md`「agent 维度」）。

> 解析失败时，analytics 路径的报错为 `parse analytics response: <ERR>`（与 `/api/stats` 路径的 `parse stats response: <ERR>` 对应，见下节）。

### 失败（stderr `✗ <ERR>` + exit 1）

- 不可达：`cannot reach daemon at <LISTEN>: <ERR>` + 换行 `is `model-proxy serve` running?`
- 404：`web UI endpoints not available - is web.enabled true on the daemon?`
- 非 200：`daemon returned HTTP <CODE>: <BODY_TRUNC_200>`
- 解析失败：`parse stats response: <ERR>`

---

## 11. `serve status` — 终端状态面板（需 daemon + web.enabled）

```
serve status [--logs [N]] [--json] [--config PATH]
```

逻辑（`internal/cli/status/status.go` 的 `CmdServeStatus` -> `RenderStatus`）：GET `/api/status` + `/api/tokens`（带 `--logs` 再加 `/api/logs?tail=N`，默认 N=20）。`--json` 合并 `{status, tokens[, logs]}` 原样输出。

### stdout（渲染，各段由 `appendSection` 以空行分隔）

**头部**：
```
model-proxy  v<VERSION> · <UPTIME> · <LISTEN>
```

**Providers (N)**（`renderProviders`）— 表头 + 每行：
```
  PROVIDER          HEALTH        REQS  FAILOVERS   429  FAILURES    LAT   TTFT  LAST
  <NAME(16)>  <HEALTH(13)>  <reqs(8)>  <failover(9)>  <429(5)>  <fail(8)>  <lat(6)>  <ttft(6)>  <CLOCK>
```
`HEALTH` ∈ `available`(绿) / `circuit open`(红) / `half-open`(红) / `rate-limited`(黄) / `rl:quota`(黄) / `rl:daily`(黄) / `unavailable`(dim)（`rl:*` 是 429 分类为配额耗尽/日配额的限频，含冷却倒计时语义同 `rate-limited`）。`LAT`/`TTFT` = 流式应答的平均上游响应头时延/首字节时延（和 ÷ `first_byte_count`，`renderAvgMs`；非流式应答不计样本，无样本显示 `—`）。`LAST` = `formatClock(LastRequestAt)`。

**Schedule (N route[s])**（`renderSchedule`，2 空格缩进的 `renderScheduleRoutes`）— 同 §9。

**Quota (N)**（`renderQuota`）— 每 provider 一块：
```
  <NAME>[ · <ACCOUNT>][ · <PLAN>]
      <LABEL>[(ultimate)|(short)]  <PCT%|—>  <BAR(16)>  resets <RESET_AT>
```
`q.Err` 非空 -> `      no data (<ERR>)`(dim)。`<BAR>` = `progressBar(usedPct, 16)`。`<PCT>` 为该窗口的**剩余**百分比，四舍五入到整数（如 `61%`）；未测量（`RemainingPct<0`）打印 `—`。进度条按已用比例（100 − 剩余）绘制。`resets` 仅当 `ResetsAt` 非零（`FormatResetAt`）。两处代理相关的补充：①错误是**出站代理拨号失败**时写作 `Proxy <ADDR> is unreachable (<CAUSE>) — fix: model-proxy provider set <PROVIDER> --proxy-url <URL|off|inherit>; raw: <ERR>`（拿不到代理地址时开头为 `The proxy is unreachable`；`<PROVIDER>` 取配额键的父 provider）；②`q.SyncErr` 非空而 `Err` 为空（留有旧快照、最近一次同步失败）时先打 `      stale — latest sync failed (<同①>)`(dim)，再照常列窗口——此前 CLI 不解码 `SyncErr`，旧数字被当成新鲜数据。

**routing warnings**（仅当有 `st.Warnings`）：
```
⚠  routing warnings
  <WARNING>
```

**Tokens (N model[s] · <TOTAL> requests)**（`renderTokens`）— 表头 + 每行：
```
  PROVIDER       MODEL                  INPUT    OUTPUT  CACHE-CR  CACHE-RD  REQUESTS
  <PROV(14)> <MODEL(22)> <input(10)> <output(10)> <ccr(10)> <crd(10)> <reqs(10)>
```

**Logs (last N)**（仅 `--logs`，且 `/api/logs` 200）：
```
Logs (last <N>)
  <LINE>
```

`--json` -> stdout 合并 JSON（`json.MarshalIndent` 2 空格）。

### 失败（stderr `✗ <ERR>` + exit 1）

同 §10 的 4 类（不可达 / 404-web.enabled / 非200 / 解析失败），文案一致。`config` 加载失败 -> `log.Fatal`（stderr）+ exit 1。

---

## 12. `doctor` — 调度诊断（离线 dry-run / `--live` 实时）

```
doctor [--live]
```

逻辑（`cmdDoctor` -> `DoctorWithCfg`）：纯 config 离线诊断，无 live quota（全部 unknown -> tier 然后 priority）。

### stdout

```
✓ config valid
credentials: <BACKEND> (0600 files under ~/.model-proxy | OS keychain)                            # 非 keychain 后端为灰显；keychain 绿显

Providers
  <NAME(12)> <TIER(13)>  quota=<SOURCE>  peak=<PEAK>[  pool: <N> accounts]

Routes (dry-run: no live quota → priority order; tier is a runtime measurement — see doctor --live)
  <EXPOSED>
    <PROVIDER(12)>  p<PRIORITY>
        ↔ <INBOUND>→<P>: refuses <F1, F2, …>[; lossy: <降级清单>]                                  # target 声明 protocol: 时，每个需转换的入站协议一行（能力矩阵驱动：refuses=scanner fail-closed 拒绝面，lossy=文档化降级）
        ↔ <INBOUND>→<P>: refused (no conversion exists)                                            # 整协议拒绝（decisions 对）
        ⚠ reasoning-required model behind openai-chat conversion — … (replay cache not implemented) # reasoning 模型 + openai-chat 转换时（计入 warning 数；responses 目标不警告——signature↔encrypted_content 可保）
        ⚠ no protocol: declared, but <ID> speaks <P> — …; add protocol: <P>                        # 缺 protocol: 且 provider 有协议 hint 时（计入 warning 数）
        pool: <N> accounts (round-robin session-sticky; no live quota → falls back to priority)    # 池化时
        <VIRTUAL_ID>                                                                               # 每个虚拟 id
    ⚠ no plan provider — only pay-as-you-go                                                        # 该路由全部 target 的 billing=pay-as-you-go 时（计入 warning 数；billing 未设按 plan 默认）

Scheduling
  sticky_dwell=<D>  load_balance_dwell=<D>  quota_poll_interval=<D>  quota_switch_margin=<N> pts  circuit=(threshold <T>, cooldown <D>)

<⚠ N warning(s) | ✓ no warnings>
```
- `<TIER>` = `plan` / `pay-as-you-go`。路由行**没有** tier 列：离线没有测量，config billing 标签不得冒充测量（tier 看 `doctor --live`）。
- `quota_switch_margin=<N> pts` 是生效值：未配置时为默认 15（与调度器读到的 `SwitchMargin()` 一致），不显示配置里的原始整数。
- `<SOURCE>` = `QuotaSourceLabel(provider_id)`：aqp=`monthly_usage`、codex=`wham/usage`、zhipu=`quota/limit`、volcengine=`GetAFPUsage (AK/SK)`、deepseek=`user/balance`、kimi-code=`usages`、openrouter=`api/v1/key`、step-plan=`usage`、opencode-go=`usage`、其他=`(none → unknown at runtime)`（额度只在控制台可见或没有额度面的 provider）。各 provider 的额度面以 `docs/architecture/runtime-state.md`「配额归一化」的表为准。
- `<PEAK>` = `PeakSummary`：`09:00-12:00(×2), 14:00-18:00(×2)` 或 `-`。
- 末行：`⚠ <N> warning(s)`（黄）或 `✓ no warnings`（绿）。返回值 = warning 数。

### 失败

config 无效 -> **stdout** `✗ config invalid:  <ERR>`（红）+ exit 1（`doctor` 的无效路径走 stdout + exit 1，`config check` 则是 stderr `log.Fatal`，见 §8）。

### `doctor --live` — 实时诊断（需 running daemon + web.enabled）

```
doctor --live [--config PATH]
```

逻辑（`internal/cli/doctor/live.go` 的 `RenderDoctorLive`）：连 daemon `GET /api/status` + `GET /api/requests?errors=1&limit=5`，叠加本地 takeover 漂移检查（`<configDir>/.model-proxy/<client>.bak` 存在 = 已接管，校验该 client 配置里的 proxy 指针是否仍等于该 takeover 模板会写入的值——模板 `base_url`/`proxy_url` 推导，默认 `http://<listen>`），输出**结论先行**报告，回答「agent 为什么不动了」。对 daemon 纯只读；唯一磁盘副作用：检出漂移的 client 在 `guard.audit` 开启时追加一条安全审计记录（见 §19）。有 `--live` 时离线报告不再输出。

### stdout

```
model-proxy doctor --live · http://<LISTEN>
✓ daemon running (v<VERSION>, uptime <UPTIME>)

Diagnosis
  ✗ route "<R>": <N> targets all unavailable — earliest recovery <HH:MM> (<PROVIDER>, <CAUSE>)
    → [可立即执行] model-proxy unfreeze <PROVIDER>，或等冷却到期自动恢复
    → [需要凭据] model-proxy login <PROVIDER>（账号池 provider 可再加一个账号分担配额）   # CAUSE 为 quota/daily cooldown 且 provider 可池化时
    → [需要凭据] model-proxy login <PROVIDER>（登录后进账号池）                     # CAUSE 为 quota/daily cooldown 且 provider 尚未池化（aqp/codex 的单账号形态除外）时
    → [需要改配置] config.yaml 的 routes.<R> 增加备用 target，或等待配额重置            # CAUSE 为 quota/daily cooldown 且 provider 为单账号（aqp/codex）时
  ⚠ route "<R>" pinned to <P> — no failover while pinned (…)        # pin 生效时
    → [可立即执行] model-proxy unpin <R>
  ⚠ route "<R>": <P> quota nearly exhausted (<N>% remaining)        # 首选 provider RemainingPct ≤ 5%
    → [可立即执行] model-proxy pin <R> <ALT>，临时钉到备用 provider（unpin 恢复）        # 存在其他可用 target 时
    → [需要凭据] model-proxy login <P> / [需要改配置] config.yaml 的 routes.<R> …        # 同上按 provider 是否可池化二选一
  ⚠ <daemon warnings 原样透传>
    → [需要改配置] 按提示修改 config.yaml，然后 model-proxy serve reload 生效
  ⚠ takeover drift: <CLIENT> (<FILE> points to <CURRENT>, want <EXPECTED>)
    → [可立即执行] model-proxy takeover <CLIENT>（要还原客户端则 model-proxy restore <CLIENT>）
  ✓ route "<R>" → <P> (<N>% remaining)                              # 健康 route 的当前落点

Schedule (<N> routes)                                               # 与 serve status 的 Schedule 节同一渲染

Recent failures
  <HH:MM:SS>  <ROUTE> → <PROVIDER>  <STATUS>  <LATENCY>ms           # request_log 开启时，最近 ≤5 条 status≥400
  → [可立即执行] model-proxy unfreeze <PROVIDER>，若 <PROVIDER> 仍在 429 冷却          # 有 429 记录时（按 provider 去重）
  → [可立即执行] model-proxy test <ROUTE>，探测该路由各 target 链路                   # 有 5xx 记录时（按 route 去重）

Takeover
  claude ✓  ·  opencode ✗ drift  ·  codex not taken over  ·  pi ✓
```

- 每条诊断发现的修复建议以分级标签开头：`[可立即执行]` = 现成 CLI 命令；`[需要凭据]` = 需要登录/账号的命令；`[需要改配置]` = 指出要改的 config 键。建议里的 provider 一律用池父名（虚拟 id `parent#<account>` 归一到 `parent`）。
- 结论区按严重度排序：✗ route 全灭 -> ⚠（pin / 配额将尽 / warnings / takeover 漂移）-> ✓ 健康 route 落点；无 ✗/⚠ 时首行 `✓ no problems found`。
- route 全灭判定：schedule `ordered` 中 `available=true` 数为 0。daemon 的 decideOrder 只返回当前可调度目标（全灭时 `ordered` 为空），故 target 数与恢复时间候选由 CLI 端从生效路由表（推导 + 显式 routes）+ 池展开推导；`<CAUSE>` = `quota cooldown` / `daily cooldown` / `rate-limit cooldown` / `circuit breaker` / `model lock`，跨目标取最早恢复（模型锁按 target 的 model 精确匹配，数据源为 `/api/status` 的 `model_locks`）。
- `request_log` 未开启时 Recent failures 节是一行 dim 提示（`request_log disabled — …`），不算错误；无任何失败记录时显示 `none recorded`。
- takeover 三态：`not taken over`（无 .bak）/ `✓`（指针相符）/ `✗ drift`（指针不符、文件丢失或不可读；漂移细节进结论区）。漂移检查覆盖全部 takeover 模板，各 client 期望值与 takeover 写入完全一致：claude `env.ANTHROPIC_BASE_URL`、opencode `provider[<pid>].options.baseURL`（含 `/v1` 后缀）、codex `model_provider` + `[model_providers."<pid>"]` 的 `base_url`、pi/stepcode `providers[<pid>].baseUrl`（同 pi 形状）、zcode 规则数组里按 providerId 匹配到的 provider 规则的 `config.api.baseUrl`、hermes（`~/.hermes/config.yaml`）`providers.<pid>.base_url`、workbuddy 自定义模型数组里按 vendor 匹配到的条目 `url`、gemini-cli `GOOGLE_GEMINI_BASE_URL`（带 `/v1` 后缀）、kimi（`~/.kimi-code/config.toml`）`providers."<pid>".base_url`；mcp-only 模板（claude-mcp）无漂移探针，豁免漂移判定（`(no drift probe)`）。
- 漂移审计：`guard.audit` 开启（默认）时，每个漂移 client 追加一条 `kind=drift`、`agent=doctor` 的安全审计记录（`seclog.AppendSync`），`detail` 只含 `client=<名> expected=<期望host> actual=<实际host>`——`net/url` 解析取 `Host`，永不含 URL 路径与查询串；无 scheme 的指针（`evil-host:8317/v1` 会被误解析为 scheme）回退取第一个 `/` 前的部分（过滤控制字符），非 URL 占位值（含空格/括号的 `(file missing)` 等）归一为 `(no-url)`。**同一 client 当天已有 drift 记录则不重复追加**（漂移通常持续到用户修复；去重查询失败不阻断追加）。`guard.audit: false` 不写；append 失败只降级为 stderr `⚠ security audit append failed: <ERR>`，doctor 输出与 exit code 不变。

### 失败（stderr `✗ <ERR>` + exit 1）

同 §10 的 4 类（不可达 / 404-web.enabled / 非200 / 解析失败），文案一致。config 无效同离线路径：**stdout** `✗ config invalid:  <ERR>` + exit 1。

---

## 13. `test <model>` — 端到端链路探测（不需 daemon）

```
test <model> [--config PATH]
```

逻辑（`internal/cli/models/test.go` 的 `CmdTest`）：离线解析 `<model>` 的路由目标（生效路由表 = 推导聚合 + 显式 routes 覆盖，按 priority 升序），对**每个**目标由 `probeRouteTarget` 调用 `internal/probe.Exchange` 发一次真实最小上游请求（复用 `models refresh` 的 per-provider base/path/auth 接线）。不查询/不改动运行态。

### stdout（每目标一行）

成功：`✓ <MODEL> → <PROVIDER> (<UPSTREAM_MODEL>) — HTTP <CODE> (<LATENCY>)`（绿）。失败：`✗ <MODEL> → <PROVIDER> (<UPSTREAM_MODEL>) — HTTP <CODE>: <REASON> (<LATENCY>)`（红，有上游响应时）或 `✗ … — <REASON> (<LATENCY>)`（无上游响应，如 build/auth/网络错误，不显示伪造的 `HTTP 0`）。

### 退出码

0 = 至少一个目标 2xx；1 = 全部失败（或无路由）。无路由时 stderr `✗ no route for model "<MODEL>"; available routes: <ROUTE,…>` + exit 1。

---

## 13b. `mcp` — MCP 网关服务器管理（离线，不需 daemon）

```
mcp [list] [--config PATH]
mcp test <name> [--config PATH]
```

管理 config `mcp:` 节声明的 MCP 网关服务器（daemon 经 `/mcp/<name>` 暴露，见
`docs/research/design-mcp-gateway.md`）。实现：`internal/cli/mcp`；握手（initialize +
notifications/initialized + tools/list，JSON 与 SSE 分帧响应都支持）归
`internal/mcp.Probe`。出站代理与 daemon 转发同一解析顺序：`mcp.<name>.proxy_url` → 所属 provider 的
`proxy_url` → 全局链（同 `/mcp/<name>` 的 `mcpClientFor`，规则见 `docs/architecture/mcp.md`「CLI」）。

### `mcp list` stdout

无配置时一行 `no mcp servers configured — add an mcp: section to config.yaml`；否则
`NAME / ENABLED / AUTH / PROVIDER / URL` 表（按名排序，disabled 的 ENABLED 列
为暗色 `no`）。有 `mcp_routes:` 时追加 `ROUTE / ENABLED / TARGETS (failover order)` 表
（成员以 `server (N tools) → …` 链式展示）。

### `mcp test <name>` stdout

成功：`✓ <name> → <serverInfo.name> <version> (<protocol>, sessionful|stateless|stdio)[ via <account>] — N tools (<latency>)`（绿）+ 缩进工具名列表（超过 12 个折叠为 `… and N more`；HTTP/SSE 探测带 description 的工具另起一行缩进显示描述——`transport: stdio` 的探测只列工具名，不显示描述行）。provider 型服务器用池内第一个可用账号注入凭据（`auth_header` 自定义头经 `provider.KeyReporter` 取原始 key）；`auth: none` 不注入、不显示 `via`。`transport: stdio` 服务器在**本地拉起子进程**探测（env 解析与 daemon 相同：
`${account.api_key}`/`env:VAR`），结果显示 `stdio` 标记。
<name> 为路由名时不执行：stderr 提示路由是聚合面，引导改测成员 server 或经 daemon 的 `/mcp/<route>` 探测（exit 1）。

stdio 探测失败（`stdio start:` / `initialize:` / `tools/list:` 既有文案与格式不变）时，若子进程
已经退出，错误带退出状态——`stdio: child exited (exit status N)`，被信号杀死时是
`stdio: child exited (signal: <name>)`——并在该行下**追加一行**缩进诊断：
`  <退出状态>; stderr: <末 512 字节的 stderr 尾巴，单行>`（stderr 为空时只有退出状态；被截断的
尾巴以 `…` 开头）——子进程拿到的环境变量里，除 PATH/HOME/TMPDIR/LANG/LC_ALL/LC_CTYPE/TZ 之外
长度 ≥8 字节的值都已替换为 `<redacted:NAME>`，原始 stderr 永不输出（2026-11-26 起追加）。

### 退出码

0 = 握手成功；1 = 未知服务器名、服务器 disabled、无已登录账号、OAuth provider
配了自定义 auth_header、或上游 HTTP/RPC 错误（stderr `✗ …` 红）。

---

## 13c. `mcp-server` — 内置 stdio MCP 工具服务器（网关子进程，非交互）

```
mcp-server <name>
```

随二进制内置的 MCP 工具服务器，按 stdio 传输契约运行（stdin/stdout 上的换行分隔
JSON-RPC 2.0）。设计用途是网关的 `transport: stdio` 子进程：config 以
`command: [<model-proxy 路径>, mcp-server, <name>]` 引用**同一份已部署二进制**，
凭据经 `env: {…: "${account.api_key}"}` 模板注入——不引入 npx/node 外部运行时，
普通二进制重建即随车更新。实现：`internal/cli/mcpserver`；它直接持有注入的
stdin/stdout（不经 `ProcessCommand` 适配器，网关交互契约测试对这类流式绑定持显式
白名单）。

### 服务器清单

| name | 工具 | 上游 | env |
|---|---|---|---|
| `deepseek-search` | `web_search`（query/count/need_content）、`url_fetch`（url） | DeepSeek `/v1/tools/search`、`/v1/tools/fetch`（Bearer；按成功次数计费，账号级各 5 QPS） | `DEEPSEEK_API_KEY`（必需，缺失时调用 fail-closed 报工具错误）、`DEEPSEEK_BASE_URL`（默认 `https://api.deepseek.com`，不带 `/v1`） |

工具语义：参数契约违规（缺 query、count 越界、非法 url 等）在**任何出站前**答
JSON-RPC `-32602`（不计费的失败）；上游失败（402/429/5xx、网络错误）答
`isError: true` 的正常 tools/call 结果——failover 语义与每 server 子进程上限归
`docs/architecture/mcp.md`。结果超过 stdio 帧上界（`internal/mcp.MaxFrameBytes`）时按文本截断并追加 `[truncated: N bytes omitted — the result exceeded the stdio frame limit]` 标记（正常结果，非 `isError`）；单次 API 响应读取上界为帧上界的 2 倍，超出答 `isError` 工具错误。`initialize` 回显客户端 protocolVersion；
ping/tools/list 本地应答。

手动运行仅用于排障：自行 export 凭据 env 后 `echo '<initialize JSON>' |
model-proxy mcp-server deepseek-search`。未知 `<name>` exit 1；stdin EOF 正常退出 0。

---

## 14. `pin` / `unpin` — 手动钉住路由 provider（热切换，需 daemon + web.enabled）

```
pin [<route> <provider>] [--ttl DUR] [--config PATH]
unpin <route> [--config PATH]
```

逻辑（`internal/cli/admin/pin.go` 的 `CmdPin`）：不改 yaml，临时把某路由钉到一个 provider。`pin` 经 `POST /api/pin` 由 `internal/web` transport 的 `CommandAPI` 写入 daemon 的 `internal/runtime.Manager`；`Manager.DecideOrder` 在 availability 过滤前对该路由做独占过滤——**只保留被钉 provider 的 target，不故障转移**（池化 provider 按父名钉，如 `zhipu` 钉住所有 `zhipu#<id>` 虚拟）。`--ttl` 到期 / `unpin` / daemon 重启即失效（纯内存）；operator pin 有意跨 config reload 保留。`pin`（无参数）`GET /api/pin` 列出活跃 pin；`unpin` `DELETE /api/pin?route=`。活跃 pin 在 `schedule` / `/debug/schedule` 每路由块标 `pinned: <PROVIDER> (<expires in …>)`。

### stdout

`pin <route> <provider>` 成功：`✓ pinned <ROUTE> → <PROVIDER> (<no expiry … | expires <RFC3339>>)`。`pin`（列表）：表头 `ROUTE PROVIDER EXPIRES` + 每行，或 `(no active pins)`。`unpin`：`✓ unpinned <ROUTE>` 或 `• no pin on <ROUTE>`（灰）。

### 失败（stderr `✗ <ERR>` + exit 1）

- 不可达：`cannot reach daemon at <LISTEN>: <ERR>` + 换行 `is `model-proxy serve` running?`
- 路由/provider 无效（400）：`cannot pin "<ROUTE>" to "<PROVIDER>": no such route, or the route has no target for that provider`
- `--ttl` 非法：`invalid --ttl "<V>" (use a Go duration like 1h, 30m, 2h45m)`

---

## 15. `replay` — 用另一后端重答（需 daemon + request_log）

```
replay <id> --to <provider> [--config PATH]
```

逻辑（`internal/cli/diag/replay.go` 的 `CmdReplay`）：从 daemon 的 `GET /api/requests/<id>` 取回原请求（method/path/body，需 `request_log.enabled`），再以 `x-mp-force-provider: <provider>` 头把同一 body 重发到 proxy（该头对**这一条请求**做一次性 provider 钉死，不动全局 pin），把新后端的响应写 stdout，用于并排对比。只能重放仍在可查窗口内的记录（热窗 `request_log.hot_retention`，见 `docs/web-api.md` 的 `/api/requests` 行）；全链失败（代理回 502/429）的请求其终态行同样保存请求体，可以重放。

### stdout

新后端的响应原文（raw body，SSE 则为原始事件流）。

### stderr

进度行：`• replay <ID> → <PROVIDER> (HTTP <CODE>)`（灰）。失败：`✗ <REASON>` + exit 1。

### 失败（stderr `✗ <ERR>` + exit 1）

- 不可达：`cannot reach daemon: <ERR>`
- 无日志：`no request log for id <ID> (is request_log.enabled on?)`（404——request_log 未开，或该记录已滚出热窗成为离线归档；提示文案不区分这两种成因）
- 记录无 body：`record <ID> has no captured request body`
- 上游 ≥400：`✗ <BODY_TRUNC_400>`

> 历史兼容：旧 request log 可能包含 `shadow:true`、`request_id: shadow-<原id>` 的记录。它们仍可在 Requests 页查看，`GET /api/requests` 继续支持 `shadow=only|exclude` 过滤，但 `replay` 会拒绝这些记录。顶层 Shadow 转发与聚合报告已移除，不再产生新的 Shadow 记录。

---

## 17. `unfreeze` / `freeze` — 清理 / 手动冻结 provider 状态（需 daemon + web.enabled）

```
unfreeze [provider] [--config PATH]
freeze <provider> [--config PATH]
```

逻辑（`internal/cli/admin/unfreeze.go` 的 `CmdUnfreeze`）：经 `POST /api/health/reset`（`internal/web` transport 的 `CommandAPI`）清 daemon 内存里的**冻结运行态**——熔断开路冷却、429 限频冷却（含 quota/daily 类的长冷却）、模型级锁定（model lockout）、学到的并发上限（上游明说的与推断的都清，在途计数不动）——目标 provider 下次请求立即重试，不再等冷却到期。不带参数清全部 provider；池化父名清其全部虚拟账号（同 pin 的匹配语义）。**不清** sticky、pin、已学习的剥参 blocklist（请求体知识，非冻结态），也不清转发路径的凭据拒绝记录（unfreeze 是「现在重试」，凭据并没有恢复——横幅、Accounts 标记与 Schedule 徽标常驻到该账号下一次 2xx，见 `docs/architecture/runtime-state.md`）。用于异常边界：账号已充值、429 误分类、上游窗口提前重置、并发上限学错等。请求体为空=清全部；**畸形 JSON 返回 400（防误清全部）**；清理后**同步落盘成功才返回 200**（否则 500）——持久化在 `quota_state.json` 的冻结态同步被清后状态覆盖，不会在下轮配额落盘前因重启复活。

`freeze`（`internal/cli/admin/freeze.go` 的 `CmdFreeze`，经 `POST /api/health/freeze`）是反向操作：把 provider 显式标记为 operator-frozen，调度永远跳过它，直到 `unfreeze` 清除。与熔断/限频不同，该冻结**无到期时间、成功/失败/限频记录均不清除**，并随 `quota_state.json` 的 `health` 段（`frozen: true`）落盘、按同一 config 指纹门控跨重启恢复。**freeze 必须显式指定 provider**（池化父名冻结其全部虚拟账号；也可直接冻结单个虚拟账号 `provider#id`）——没有 freeze-all（全冻结路由 = 自我断供，逃生口 unfreeze 才保留 no-arg = all）；不带参数是 usage 错误（exit 1），API 空/缺 `provider` 返回 400 `provider is required`。从未失败过的 provider（无 health 条目）也可冻结（惰性建条目）。**不动** sticky、pin、quota、模型锁与剥参 blocklist；unknown provider 名匹配为空。与 unfreeze 同样：畸形 JSON 返回 400，落盘成功才返回 200（否则 500，内存态已生效但持久化滞后）。全冻结路由的请求按既有 all-down 分类终局 502（frozen 不是 rate-limit 类 down 原因，无等待重试）。**MCP 网关同一语义**：`provider:` 型 server / 路由 target / Web 探测的账号选号都排除冻结账号（限速/熔断同样排除新流量）；已绑定会话的账号被冻结 → 清会话答 410 重新 initialize（瞬态冷却不打断绑定）；池全冻结答 503、路由工具声明者全冻结答 -32000（均点名 frozen，详见 `docs/architecture/mcp.md`）。

### stdout

- unfreeze 有清理：`✓ unfroze <all providers|PROVIDER>: <NAME(, NAME…)> (+<N> model lock(s))`（绿；NAME 为被清的 provider——有冷却条目的，或并发上限被清除的；两者都没有、仅有锁时显示 `(no provider cooldowns)`）
- unfreeze 无冻结态：`• no frozen state on <all providers|PROVIDER>`（灰）
- freeze 有匹配：`✓ froze <PROVIDER>: <NAME(, NAME…)>`（绿）
- freeze 无匹配：`• no matching provider for <PROVIDER>`（灰）

### 失败（stderr `✗ <ERR>` + exit 1）

- freeze 不带参数：`✗ usage: model-proxy freeze <provider>`
- 不可达：`cannot reach daemon at <LISTEN>: <ERR>` + 换行 `is `model-proxy serve` running?`
- daemon 非 200：响应体截断 200 字符

---

## 18. `wire record` — 录制上游 SSE 黄金流（离线，凭据来自 login）

```
wire record <provider> [--model M] [--prompt P] [--out DIR]
```

逻辑（`internal/cli/diag/wire.go` 的 `CmdWireRecord`）：对 provider 的三个端点各发 `stream=true` 最小请求（`/responses`、`/chat/completions` 走 `openai_base_url`；`/v1/messages` 走 `anthropic_base_url`，缺省回落 `openai_base_url`），把**原始响应字节**写入 `<out>/<proto>_<provider><scenario>.sse`（`--out` 默认 `testdata/wire/`，供 `internal/protocol/convert_golden_test.go` 回放）。每端点录 3 个场景：**text**（无后缀，prompt 一句话）、**`_tool`**（工具调用：`get_weather` 工具 + 祈使句 prompt，`tool_choice` 保持 `auto`——强制值会被 thinking-mode 后端 400）、**`_thinking`**（开启推理：responses 用 `reasoning.effort:low`、chat 用 `reasoning_effort:low`、anthropic 用 `thinking.budget_tokens`）——后两个覆盖工具调用/思考流这些纯文本流碰不到的转换硬路径，不支持的场景按失败写 `.err`。请求构造与 forward 同序：RewriteRequest → AuthHeaders → 配置 `headers` → ExtraHeaders（`/v1/messages` 预置 `anthropic-version`）；单请求 30s 超时；`--model` 缺省取 provider 首个模型/首个路由目标。responses 请求的两个特殊性：input 用 list 形式（codex 拒绝字符串简写）、不带 `max_output_tokens`（codex 400）。

### stdout / stderr

- 成功：`  ✓ <proto> → <out>/<proto>_<provider>.sse (<N> bytes)`
- 端点无 base url：`  - <proto>: skipped (no base url)`
- 非 2xx：状态码 + body 摘录（≤4KiB）写入 `<proto>_<provider>.err`，stderr `✗ <proto>: HTTP <status> — wrote <ERRFILE> (existing .sse untouched)`；**不覆盖已有 .sse**。任一端点失败则 exit 1。

凭据来自 `login`（providerImplFor）；录制文件只含响应字节，但 prompt/模型输出仍可能敏感——提交前人工审查。

---

## 19. `audit` — 安全审计日志（离线，不需 daemon）

```
audit [--stats] [--from TIME] [--to TIME] [--kind KIND] [--limit N] [--json] [--config PATH]
```

逻辑（`internal/cli/audit/audit.go` 的 `CmdAudit` -> `RenderAudit`）：离线直读 seclog 目录——`guard.audit_path`（默认 `~/.model-proxy/log/security/security.log`）取 `filepath.Dir`，查询其中的 `security.db`（SQLite，审计的唯一查询面；daemon 不在也能查，同 `doctor` 离线语义）。同目录的 `security-*.log` 全量 JSONL 留痕不参与查询。config 加载失败 -> `log.Fatal`（stderr）+ exit 1（同 `stats`）。

- `--from` / `--to`：`now`、时长（`1h`/`30m`，表示"多久之前"；另接受整数天数后缀 `7d`）、unix 秒、RFC3339；默认不限（闭区间，毫秒精度）。负时长（如 `-1h`/`-7d`）报错；`--from` 晚于 `--to` -> `✗ --from is after --to (empty window)` + exit 1。
- `--kind`：`secret` | `path` | `drift`；其他值 -> stderr `✗ invalid --kind "<V>": must be secret, path, or drift` + exit 1。
- `--limit N`：只保留最新 N 条（默认 50；`0` = 全部；负数/非整数 -> stderr `✗ invalid --limit: must be a non-negative integer (default 50, 0 = no cap)` + exit 1；`--stats` 下忽略）。
- `--stats`：聚合视图替代原始记录——对**过滤后的全集**统计（忽略 `--limit`，改用内部上限 10000 条，超出按最新优先截断）：总数 + 按 kind 命中数、命中名（`names` 展开）top 10、agent top 10、按 action 计数。可与 `--from`/`--to`/`--kind` 组合。
- `--json`：stdout 为 records 数组原样 JSON（`seclog.Record`，最新在前；空结果为 `[]`），供 jq。与 `--stats` 组合时输出聚合对象：`{"from":ms,"to":ms,"total":N,"by_kind":{...},"by_action":{...},"top_names":[{"name","count"}],"top_agents":[...]}`（`from`/`to` 为查询窗口，`0`/不限则省略；列表按 count 降序、name 升序）。
- 未识别 flag/位置参数 -> `✗ unknown flag "<A>"` + exit 1；`--from`/`--to`/`--kind`/`--limit` 缺值 -> `✗ <FLAG> requires a value` + exit 1（`--config` 及其值由 configPath 消费，不算未知）。

### stdout（表格，`FormatAuditTable`）

```
time           kind    agent         route             names                 action  detail
<MM-DD HH:MM:SS(14)> <kind(7)> <agent(12)> <exposed(16)> <逗号连接(20)> <action(7)> <detail>
```

记录按时间倒序（最新在前）。表格列：`time kind agent route names action verdict detail`——`verdict` 仅 AI 二次判定（`guard.adjudicate`）来源的记录有值：`high`＝模型判真实泄露；`medium`＝形似风险但窗口内无法确证（只记录、不拉黑）；`error`/`skipped`＝判定调用失败/队列满等，fail-open 回到经典立即记录；`low`（忽略档）只写全量 JSONL、不进 SQLite，CLI 永远查不到；经典立即记录（精确匹配拦截、drift）为空。判定记录的模型判断在独立字段 `reason`（判定逻辑，≤200 字符）与 `evidence`（事实依据，≤300 字符），两者均经 scrub（控制字符过滤 + 命中内容掩码为 `[MASKED]`），随 `--json` 输出可见；表格 `detail` 列渲染的是 `Record.Detail`（drift 归因、精确匹配拦截的凭据溯源等自由文本）。空结果 -> `(no security audit records in <DIR>)`；目录不存在 -> `(no security audit records yet — <DIR> does not exist)`（均 exit 0）。查询直读 SQLite，一行要么是一条完整记录要么不存在——`Skipped` 恒为 0（`(<N> unreadable line(s) skipped)` 输出分支仅为兼容保留，实际不会打印）。detail 列渲染前过滤控制字符（`\n`/`\t`/ANSI 转义等 -> 空格），防生产者破坏表格。

### stdout（`--stats` 聚合，`FormatAuditStats`）

```
security audit stats  range: <YYYY-MM-DD HH:MM:SS|-> .. <同上|->  total: <N> record(s)

by kind
  <kind>      <count(右对齐6)>
top names (top 10)
  <name>      <count>
top agents (top 10)
  <agent>     <count>
by action
  <action>    <count>
```

首行 range 是查询窗口（不限显示 `-`，非数据 min/max）。各段按 count 降序、name 升序；空段（如无 action）整段省略。`total` 为 0 时只输出首行 + `(no security audit records in <DIR>)`。

---

## 20. `guard` — AI 二次判定会话拦截管理（需 daemon）

```
guard blocks [--json] [--config PATH]
guard unblock <session-id> [--config PATH]
guard allowed [--json] [--config PATH]
guard disallow <content-hash> [--config PATH]
```

`guard.adjudicate` 开启且 `block_session: true` 时，pattern 命中被指定模型判为 **high** 的会话会被拉黑（400 拒绝该会话后续请求，直至显式解除）；拉黑状态持久化（`~/.model-proxy/guard_blocks.json`）跨重启保留。本命令是解除面之一（另一面是 WebUI Security 页的 Blocked sessions 表）。

**unblock 即终审**：拉黑条目记录判定背后的内容哈希，解除会话时级联把 repeat 拦截索引条目移入操作员豁免表（`~/.model-proxy/guard_allowed.json`，只存 hash）——同样字节不再被拦截、也不再送判（判定模型不翻操作员的案），verdict 缓存对应键同步删除；豁免可审计/可撤销。无哈希的旧条目（升级前创建）只放行会话，下次 repeat 重新拉黑时新条目即带哈希。

- `guard blocks`：GET `/api/security/blocks`，按时间新到旧列出（session、rule、kind、ts、reason、request、model、解除命令提示）；空表输出 `• no adjudicated-blocked sessions`。`--json` 原样输出数组。
- `guard unblock <session-id>`：DELETE `/api/security/blocks/<id>`，成功输出 `✓ unblocked session <id> — requests are admitted again; the verdict's content joins the operator override table`；未知会话 404（exit 1）。
- `guard allowed`：GET `/api/security/allowed`，列出操作员内容豁免（hash、rule、kind、source、ts、撤销命令提示）；空表输出 `• no operator content overrides`。`--json` 原样输出数组。
- `guard disallow <content-hash>`：DELETE `/api/security/allowed/<hash>`，撤销一条豁免——后续同字节回归逐次新判；未知 hash 404（exit 1）。
- 错误路径：daemon 不可达 / HTTP 非 200 → `✗ <message>` exit 1；无子命令或未知子命令 → usage exit 1。
- 实现与锁定测试：`internal/cli/guard/guard.go`、`guard_cli_test.go`；判定链路本体见 `internal/adjudicate`，契约见 `docs/architecture/guard.md`「AI 二次判定（`internal/adjudicate`）」，用法见 README「出站安全扫描与审计」。

---

## 21. `routing report` — 路由策略离线对账（离线，不需 daemon）

```
routing report [--route NAME] [--since DUR|TIME] [--retry-window DUR] [--json] [--config PATH]
```

逻辑（`internal/cli/diag/routing_report.go` 的 `CmdRouting` -> `CmdRoutingReport`）：经 `requestlog.QueryIndexedMetadata` 离线只读请求日志索引（`<request_log.dir>/index.db`），不访问 daemon；CLI 不直接持有 SQLite schema 或 JSONL seek 逻辑。索引只覆盖热窗（`request_log.hot_retention`），`--since` 超出热窗的部分没有数据。输出四类报告：

1. **弱标签成功率**：按 (route, grade) 汇总 `ok`（HTTP 200 + response_size>0 + 无错误类 diagnostics）、`no_retry`（同 SessionID+TurnKey 在 retry-window 内无重发）、`no_escalation`（同 SessionID 后续未触发 latch 升级）；三者全过 = `weak_ok`。
2. **Selector 混淆矩阵**：预测档（`routing.selector.choice`） vs 实际生效档（`routing.grade`），按 difficulty 分桶（low<0.3 / mid<0.7 / high≥0.7），`enforced=true` 与 shadow 分组。
3. **成本基线**：用 `internal/pricing` 价格表计算实际成本 vs「全走该 route 最贵档」基线，未定价部分列为 `unknown`。
4. **判定开销**：`route-select-*` decisions 调用次数、延迟、token 占比。

### stdout（表格）

表头分四段输出：

```
Weak labels by route/grade
ROUTE            GRADE           SAMPLES       OK   NO_RETRY   NO_ESC   WEAK_OK

Selector enforce matrix / Selector shadow matrix
DIFF       PREDICTED        ACTUAL           GRADE            SAMPLES   WEAK_OK

Cost baseline
ROUTE            SAMPLES     ACTUAL    BASELINE    UNKNOWN

Decision overhead
decision requests: N
total latency: N ms (avg N ms)
decision tokens: N (X.XX% of all tokens)
```

- 无请求日志目录 -> stdout `(no request log directory — enable request_log to collect routing data)` + exit 0。
- 有日志目录但尚无索引 -> stdout `(no request log index yet — routing data will appear after the indexer runs)` + exit 0。
- 窗口内无业务请求 -> stdout `(no routing business requests in range)` + exit 0。
- 末尾固定打印弱标签偏差免责说明：
  ```
  Note: weak labels are biased — users may not retry even when dissatisfied.
  Low-confidence / low weak-ok regions should be calibrated with independent labels.
  ```

### `--json`

原样输出聚合后的结构化 JSON（`routingReport` 结构；字段无 json tag → **PascalCase**：`WeakLabelSummary`、`SelectorMatrix`、`Cost`、`Overhead`、`WindowStart`、`WindowEnd` 等）。

### 失败（stderr `✗ <ERR>` + exit 1）

- 索引无法打开：`cannot open request log index: <ERR>`
- 索引查询失败：`query request log index: <ERR>`

锁定测试：`internal/cli/diag/routing_report_test.go`（弱标签聚合、混淆矩阵、成本基线、空窗/无数据路径、JSON 结构）。

---

## 22. `provider` — provider.json store 的增删改（离线写 + daemon 热重载）

```
provider add <name> --base-url URL [--anthropic-url URL] [--usage-url URL]
               [--billing plan|pay-as-you-go] [--priority N] [--model M ...]
               [--api-key-env VAR] [--proxy-url URL|off] [--no-login] [--yes]
provider rm <name> [--yes]
provider set <name> [--base-url URL] [--anthropic-url URL] [--usage-url URL]
               [--billing B] [--priority N] [--model M ...]
               [--proxy-url URL|off|inherit]
```

逻辑（`internal/cli/provider`）：custom OpenAI 兼容端点的一等添加面（provider_id 恒 `static`——厂商协议走 `presets add`/模板；与 Web Accounts 页 Add Provider 的 custom 模式同底座）。

- **add**：写 provider.json store（`providerstore.Mutate`：锁内 RMW + 整体 effective 校验 fail-closed + 吸收 config.yaml 残留 `providers:` 段）→ 凭据步骤（`--api-key-env VAR` 脚本式 / TTY 交互 prompt（复用 `login` 流程）/ 非 TTY 无凭据时提示后跳过，`--no-login` 显式跳过）→ `MaybeReloadDaemon` 热重载。歧义门与 `presets add` 同款：新模型与既有 provider 重叠且无显式 route 时，非 TTY 需 `--yes`、TTY 询问 y/N。重名报错并指向 `provider set`。`--model` 可重复。
- **rm**：确认（TTY y/N / 非 TTY 需 `--yes`）后从 store 删除；有 route 仍引用该 provider 时整体校验拒绝（错误原文指出具体 route）。**凭据池保留**（`logout <name>` 才清凭据），退出提示说明。Web Accounts 页的 Delete Provider（`DELETE /api/providers/<name>`）是另一条路径：要求零账号（否则 409），并自动从显式路由剪掉该 provider 的 target（剪空的路由整条删除），见 `docs/web-api.md`。
- **set**：只改显式给出的 flag；`--model M ...` 整体替换模型列表（`models refresh` 之外的程序化维护口）。
- **`--proxy-url <URL|off|inherit>`**（`add`/`set`）：该 provider 出站代理的三态——`URL`（http/https/socks5）经该代理、`off` 显式直连、`inherit`（仅 `set`）清除该键、回到继承全局链（顶层 `proxy` → 环境变量 → 系统代理 → 直连）。`set` 对任意已存在的 provider 生效（含 aqp/codex 这类厂商 provider）；校验与落盘走同一条 `providerstore.Mutate` 管线。`set` 成功后在 `✓ updated provider` 下另打一行结果（URL 去掉 userinfo），形如 `proxy_url = http://127.0.0.1:7897` / `proxy_url = off (direct)` / `proxy_url cleared — follows the global proxy setting`；`add` 落盘后不回显 proxy_url。Web 端的对应入口是 Accounts 页 provider 行的 ⚙ 设置浮层（`docs/frontend.md`）。
- 全部子命令落盘后 best-effort `serve reload`（daemon 未运行则下次启动生效）。

stdout/stderr 归属：交互提示与结果走 stdout；✗ 错误走 stderr + exit 1。

---

## 24. `prune` — 一次性清理 request log（离线，不需 daemon）

`prune <days> [--dry-run] [--config PATH]`

一次性删除 request log 目录（`request_log.dir` 与 `request_log.mcp_dir`，存在即清理）里早于 N 天的轮转文件（`requests-*` / `mcp-*`）与其 `.log.zst` 冷层归档，时龄语义与 daemon 自动 retention sweep 相同：`.log` 按 mtime，`.zst` 归档按文件名 YYYYMMDD 日戳（其 mtime 是压缩时刻）；日戳无法解析的 `.zst` 不删也不列，在途的 `.zst.tmp` 同样不删不列（`--dry-run` 也不列）；当天活跃文件永不删，`index.db` 及非日志文件不碰。**不影响配置**——不读也不改 `request_log.retention`，自动清理照常运行；这是手动的一次性空间回收。尾部 SQLite 索引自行一致：daemon 的 reconcile（或下次启动重建）会删掉已消失文件对应的行。`--dry-run` 只列出待删文件与体积，不删除。days 必须为正整数；request-log 目录不存在时 exit 1。

---

## 契约改动清单（改动时须核对）

改契约时，除更新本文档外，还需同步这些测试断言（`strings.Contains` 精确文案）：

- `internal/cli/models/models_cli_test.go`：`models refresh` 的 `config: added/removed ...`、fallback 通知、`models pull`；`internal/cli/cli_takeover_test.go`：takeover/restore。
- `internal/cli/models/models_cli_test.go`：`models refresh` 未知/无参数 provider；`internal/cli/config/subcommand_test.go`：`config` 子命令。
- `internal/cli/models/models_check_test.go`：`PrintKeptModels` / `PrintFilterSummary` 输出。
- `internal/cli` 的 serve status / stats `render*` 函数均有 httptest 单测锁文案。
- `internal/provider/*_test.go`：`usage` 展示的 `Provider:` 首行 + 配额窗口标记。
- `internal/cli/audit/audit_cli_test.go`：`audit` 表格/`--json` 输出、flag 与时间解析错误文案；`internal/cli/doctor/doctor_drift_audit_test.go`：漂移审计记录（host-only detail、当日去重、audit 关闭）。
- `internal/cli/stats/r6_time_window_test.go`：`stats`/analytics/agents 三条读路径实际发出的 `from`/`to`；`internal/cli/clicommon/r6_timearg_test.go`：时间参数形式定义。
- `internal/cli/diag/routing_report_test.go`：`routing report` 弱标签聚合、selector 混淆矩阵、成本基线、判定开销、空窗/无数据路径、`--json` 结构。
- `internal/cli/status/routes_cmd_test.go`：`routes` 列表/详情/未知模型输出；`internal/cli/help_sync_test.go`：命令注册表 ↔ `-h` 清单/`Help` map/CLI.md 章节/测试子进程分发的双向同步契约；`internal/archtest` 的 `NewApplication` 注册数 ↔ `Commands` 字面量条目数自洽契约（ProcessCommand 均匀绑定 + 流式直绑白名单 `streamBoundCommands`）。
- `internal/cli/mcpserver/deepseek_test.go`：deepseek-search 工具面、参数契约违规 -32602 且零出站、上游失败 isError 文案、凭据 env 契约；`deepseek_child_test.go`：自孵化子进程端到端（initialize/通知静默/tools/call + `${account.api_key}` 注入键直达 API 的 Authorization）；`r6_frame_limit_test.go`：超限结果截断 + 网关 conn 端到端；`r6_frame_bound_test.go`：写出收敛点的帧上界守卫。
- `internal/app/web_config_test.go` + `internal/web/jstests/contract.test.mjs`：`GET /api/config` 文档键 ↔ `appapi.ConfigDocument` 字段 ↔ 前端 `configCache` 读取字段的同步契约。

新增列/字段允许（追加式，向后兼容）；改动既有列宽、既有文案、退出码、stdout/stderr 归属**需先与用户确认**。
