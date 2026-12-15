# Request log 与实时观测

## 适用范围

修改 request log、`internal/forward/bodycapture.go`、live events 或 replay
时必读。API 字段另见 `docs/web-api.md`。

## Live events

`internal/observe/counters.Hub` 保存最近事件并做非阻塞 fan-out。慢订阅者
丢事件，不能反压请求路径；每条事件对每个订阅者**恰好投递一次**——订阅注册、recent
快照复制与 publish 的订阅者快照加载全部串行化在同一把锁内，一条事件要么出现在订阅者的
recent 快照里，要么出现在订阅流里，不会两者都出现（COW 化时曾在 Unlock 后才加载快照，
重新打开过双投递窗口；锁定测试 `TestHubPublishSubscribeExactlyOnce`）；`/api/events` 的 SSE/keepalive 由应用层
`internal/app/proxy_http.go` 与 `internal/web/server.go` 服务（events 包只提供
`ServeEvents` handler，不拥有 HTTP 路由）。

ring 按协议分环：`protocol="mcp"` 的事件进 MCP 环，其余（LLM 协议路径与独立事件）进 model 环，各自独立淘汰（容量 model 2000 条 /
MCP 500 条——MCP 每次交换只发 start/end 两条，500 条已覆盖约 250 次交换）
——重 model 流式流量（progress 事件每 16 KiB 一条）不再把 MCP 历史挤出
live 视图（反向同理）。`Subscribe`/`Snapshot` 返回按 ts 升序合并的两环重放；
ring 内保留的 progress 事件 `text` 截断到 4 KiB（rune 边界，实时订阅者收
全量前缀，只有留存副本受限），环内存上限 (2000 + 500) × 4 KiB。

forward 产生 start/end，包含 agent、protocol、provider、status、latency、tokens（end 另带 `cache_read`/`cache_creation`，omitempty）和稳定 request_id。400/502 终局也必须产生 end。进入 live/请求日志的是 LLM 协议路径（`/v1/messages`、`/v1/chat/completions`、`/v1/responses`、`/v1/decisions`）与 MCP 网关交换（`/mcp/<name>`，`protocol="mcp"`、request log `kind="mcp"`，见 `mcp.md`）；未知路径（浏览器 `/.well-known/...` 探测、favicon、迷路 GET）在 handler 层直接 502，**不产生 live 事件、不写请求日志**（unrouted model 仍是非空 proto，照旧产生终局 end）。`GET /api/events` 先重放 ring，再推送 SSE，15 秒 keepalive。daemon 关停时 `Hub.Shutdown`（由 transport stop 触发）让每条事件流以一帧 `retry: 1000` + 具名 `shutdown` 事件（`event: shutdown`，data `{"type":"shutdown"}`） 收尾后返回——开着 Live 页的页面不再把正在 drain 的进程占到 8 秒 deadline，Web 端据此进入「服务重启中」并靠浏览器自动重连（规则见 `docs/frontend.md`「自动刷新 tick 盘点」）。

## Request log

`replay` 使用 request_log 的原始客户端 body 和原 path，通过 force-provider 重发。
拒绝历史 Shadow record、非 `/v1` 路径和截断 body。

request log 是异步、非阻塞、owner-only 的 JSONL。每条记录可选地携带 `turn_key`——写入时从 request body 提取的对话轮次指纹（携带真实文本的 user 消息数 + 最后一条真实 user 文本的哈希；tool_result 块不算，agent 注入的 `<system-reminder>`/`<git-context>` 信封会被剥离、既不计数也不作为提取文本，因此 agentic 轮次内消息增长或追加 reminder 时指纹恒定），供 UI Trace 时间线按轮次分段；旧记录或无法提取 user 文本时为空/省略。

`profile` 是请求画像与上下文构成的持久化投影（committed 记录携带；
attempt-only 失败腿与字段存在前的旧记录省略）。产生权威在 `internal/routing`
（`ProfileRequest`/`CountRoles`——与 request-aware 路由用的是同一组 body 事实），
在 `internal/forward` 中直接投影为 `requestlog.RequestProfile`（经 `Scope.Log` 直传
`requestlog.BuildInput`）。字段：`est_tokens`（输入 token 估算，口径同路由画像：CJK 每字符 1 token、
其余约 4 字节 1 token、base64 长段排除）、`image`/`tools`/`follow_up`（布尔，省略假值）、
`roles`（对话构成计数：`system`〔含 openai developer role 与 anthropic 顶层 system 字段〕/
`user`/`assistant`/`tool`〔openai tool+function role 与 anthropic tool_result 块〕）。
UI Requests 详情的 meta 条渲染为一行（magpie context 网格的日志字段版：不打开 body
即可回答"这次请求的窗口被什么填满"）。计数是 marker 级扫描，只在 request_log 开启时
为已提交请求付费，且每请求至多一次（`serveState` 缓存）。

`schedule` 是调度器视角的补充元数据（每条 attempt 记录一层）：`source` 命名该 pass 的调度引擎（`quota`/`sticky`/`pin`/`load_balance`/`force`——`force` 标记请求被 force-provider 收窄到单 provider）。索引侧作为 JSON TEXT 列持久化，旧行保持 NULL。

**MCP 拆分流（`request_log.mcp_split`，默认关）**：开启后 `kind="mcp"` 记录写入
独立的 `mcp-YYYYMMDD-NNNN.log` 流（目录 `mcp_dir`，默认 `~/.model-proxy/log/mcp`，
与主 `requests-` 流共享 `max_file_size`/`max_body_bytes`/`retention`/`hot_retention`/`disk_guard` 策略，
并各自维护独立的直写 SQLite 索引（默认前缀 `requests-` 为 `index.db`；非默认 `FilePrefix` 如 `mcp-` 为 `<filePrefix>index.db` 即 `mcp-index.db`，即使 `mcp_dir == dir` 也不与主索引冲突））。`requestlog.Options.FilePrefix` 参数化流前缀；
web 适配层（`internal/app/web_adapter.go`）将 `kind=mcp` 查询路由至 `mcpIndex`，其余查询钉在 LLM 行（`kind ""` 等价 `"llm"`，
旧文件里的历史 mcp 行不再出现在默认视图与 facets），`Detail` 对两流做先 `index` 后 `mcpIndex` 的 fallthrough。
拆分流 restart-only，与主 logger 同生命周期。

协议转换后的响应流与 Responses state/request log 共用
`internal/forward.BodyCaptureReader`：reader 只负责有界 tee、完整长度和
Close-once 回调，日志 schema、入队与 replay 判断不进入 transport primitive。

**统一持久化与直写 SQLite 索引（`internal/observe/requestlog`）**：
- **写入与轮转（`logger.go`）**：单包拥有非阻塞队列、单 writer goroutine、按天+大小轮转（`<prefix>YYYYMMDD-NNNN.log`，**切分直接递增序号开新文件、永不改名**，同日重启续写最新未满段，首次写入才懒建文件，目录 `0700` / 文件 `0600`）、过期删除（`retention`，`.log` 按 mtime、`.log.zst` 按文件名 YYYYMMDD 日戳）、**磁盘护栏**（`disk_guard`，缺省 enabled/50GiB/95%，unix `Statfs` / windows `GetDiskFreeSpaceEx`，按名序删最旧轮转 `.log`/`.log.zst` 至条件解除，报告在途 `.zst.tmp` 占用，永不删活动文件与 `index.db`）、以及 CLI 一键清理（`Prunable`/`Prune`）。
- **冷层归档（`hot_retention`）**：默认 168h、`0` 禁用、restart-only（加载期校验 `hot_retention < retention`）。每小时 sweep 清理孤儿 `.zst.tmp` 后唤醒旁路归档 goroutine，顺序将超过热窗的非活跃 `.log` 原子压缩为 `X.log.zst`（`X.log.zst.tmp` → rename → remove，崩溃重跑幂等），完成后同步删除其在 `index.db` 中的行；`.zst` 为纯离线归档（`zstd -d | jq`），查询与 Requests 页的可查窗口即热窗。
- **实时 Usage 落盘**：转发热路径的 `counters.UsageScanner` 是唯一的四桶 token 账本（`Input`/`Output`/`CacheRead`/`CacheCreation`），请求完成时直接将观测到的非零 `Usage` 持久化到 `Record.Usage`（无论响应体是否截断）。`Index` 直接读取该字段，不再重复反序列化响应体。
- **流应答聚合落盘（`request_log.aggregate_streams`，默认关、restart-only）**：在 writer goroutine 中经组合根注入的 `protocol.AggregateSSEQuiet` 将 2xx 未截断 LLM SSE 应答折叠为 JSON（`response_aggregated:true`，`response_size`/`response_headers` 仍描述线上字节；因 `Record.Usage` 已由热路径 `UsageScanner` 落盘，聚合不影响索引/会话统计）。
- **直写 SQLite 索引（`index.go`）**：`requestlog.OpenIndex(dir, prefix)`（及启动期非阻塞的 `OpenIndexDeferred`，将初始 `Sync()` 交给 `Logger.Run()` 后台执行，避免大日志目录阻断端口监听；`Run` 先同步完成首轮过期清理/磁盘护栏再把这次启动 Sync 放在**独立 goroutine** 上，writer 从第一刻起照常把记录写进 JSONL——schema 升级强制的全量重建可能耗时数分钟，阻塞 writer 会让 2048 槽队列溢出丢记录、并让 Shutdown 等完整个重建。启动 Sync 期间 write-through 插入与冷层归档均被推迟（避免 `archiveWorker` / `PruneMissing` 并发删旧文件并调用 `DeleteFile` 导致在途重建复活幽灵行），结束后再唤醒归档并由可中断的追平 `syncStop(l.done)` 补齐；启动 Sync 观察 `l.done`，Shutdown 时停在已提交的游标处（`errSyncStopped`），`Run` 等它退出后，若仍处于 `startupSyncing` 或 `indexSyncNeeded` 则统一以有界预算（`defaultShutdownSyncBudget` 2s）跑一次追平 `syncStop` 把本次运行写下的记录索引进去，超出预算的剩余部分留给下次启动——Sync 按批提交游标，截断是安全的）为默认前缀打开 `<dir>/index.db`、为非默认前缀打开 `<dir>/<filePrefix>index.db`（如 `mcp-index.db`；WAL、`busy_timeout(5000)`、`synchronous(NORMAL)`、最多 4 并发连接支持读写并发；新建与重建启用 `PRAGMA auto_vacuum = INCREMENTAL`，历史库死页占比 >50% 且 >16 MiB 时启动自动 `VACUUM` 收敛，`DeleteFile` 后执行有界 `PRAGMA incremental_vacuum`；`openAndInitIndex` 将打开、`ensureSchema()` 与死页收敛整体纳入一次删库自愈重试，`PRAGMA user_version` 变更自动重建表并由 `Sync()` 跳过大 body 仅反序列化元数据补扫；补扫遇到没有 `usage` 字段的 2xx 行——上一版本只把用量留在 `response_body` 里——经组合根注入的 `Index.SetLegacyUsage`（`internal/app` 的 `legacyResponseUsage`，与实时计数同一个 `counters.UsageScanner`）只解码该行的 `response_body` 重新推导用量，否则升级后热窗口内的旧请求在 Sessions/Keys/Requests 中全部显示 0 token、$0）。writer goroutine 异步计算 `turn_key` 并每写完一批 JSONL（至多 64 条合并一事务）即直插元数据与 `(file, offset, length)` 坐标进 SQLite（无独立 250ms 后台 tailer，无改名追踪）；若 `InsertBatch` 瞬时失败则标记 `indexSyncNeeded` 并在后续批/sweep/关停时由 `Sync()` 从 `files.size_indexed` 追平，不跳过失败区间；`sweep`/`guard`/`archive` 删除文件后同步调用 `Index.DeleteFile`，外部 `prune` 删文件在 sweep 的 `PruneMissing()` 或 `Detail` 遇到 `ENOENT` 时自动清行。
- **唯一查询路径**：`SummariesWithFacets`（WHERE 映射 `Filter`，`ts_ms` 区间走 `idx_records_ts_ms`，failover 腿折入已提交行的 `failed_hops`，未应答请求保留最新一腿；facets 按 `Kind` 过滤且排除 `attempt_only` 并在池账号上剥离 `#accountID`）、`Detail`/`Records`（按 `(file, offset, length)` seek 读回完整 body）、`SessionSummaries`（过滤 `kind = ''` 并跳过空 `provider`/`model`，对每个入列 session 的全部留存热窗精确聚合，排名走 `idx_records_ts_session`）、`KeyUsage`（按 `(api_key, called_model, provider)` 聚合 LLM 记录）。

`internal/app/observe_adapters.go` 负责把 `RequestLogConfig` 适配为 `OpenIndex` + `requestlog.New`；`internal/observe/requestlog.BuildInput` 负责 `LogCtx`/HTTP/`RouteTarget` 到 `Input` 的映射。


## 回归测试

- request log 写入/不改名轮转/同日续写/聚合落盘/retention/disk_guard/zstd 冷归档/prune（`internal/observe/requestlog/logger_test.go`）。
- request log 直写索引/损坏自愈/`user_version` 重建/截断重同步/failover 折叠/facets/Detail seek 与 ENOENT 清理/Sessions/KeyUsage/MCP 拆分前缀（`internal/observe/requestlog/index_test.go`）。
- lifecycle 在 shutdown 后拒绝新任务，并等待已接纳的后台任务退出（`internal/app/lifecycle_test.go`）。
