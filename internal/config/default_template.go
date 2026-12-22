package config

// DefaultConfigYAML is the template written by `model-proxy config init`.
// It is an INDEPENDENTLY curated artifact (new-user defaults + the embedded
// preset catalog for `presets list` / the Web Add-provider wizard) — NOT a
// mirror of any live config.yaml: the repo's config.yaml is the operator's
// running config, rewritten at runtime by the daemon (models refresh) and
// by hand, and is deliberately never compared against this template
// (TestDefaultTemplateSelfContained guards the template's own validity).
const DefaultConfigYAML = `# model-proxy config — standalone, portable to Linux.
# Paths support ~ expansion. env:ENV_VAR reads an environment variable.
# Order note (every provider's models: list): the wizard's suggested
# "model-proxy test" model is models[0] of the alphabetically-first selected
# provider — append new models at the tail instead of re-sorting, or the
# wizard hint silently shifts.

listen: 127.0.0.1:15721
log_level: info            # debug | info | warn | error
# Runtime log + pid file. Default when unset: /tmp/model-proxy.log (pid: /tmp/model-proxy.pid).
# Uncomment to override:
# log_file: /var/log/model-proxy/model-proxy.log
# Size-based rotation of the runtime log (copy+truncate; startup-only like log_level).
# Defaults when absent: rotate at 128MiB, keep 4 archives. Explicit 0 disables.
# log_rotate_max_size: 134217728
# log_rotate_keep: 4

# Upstream proxy. Resolution chain per request: providers.<name>.proxy_url ->
# this global setting -> HTTPS_PROXY/HTTP_PROXY env (+ NO_PROXY) -> OS system
# proxy -> direct. Value: http/https/socks5 URL (userinfo allowed), or 'off'
# to force direct and stop the chain. Auto-detected sources (env NO_PROXY /
# system proxy) bypass loopback destinations; an explicitly configured proxy
# URL applies to loopback too (e.g. a local debugging proxy). The OS system
# proxy is detected once per process
# (restart after changing it); PAC/WPAD is not evaluated. A provider's
# proxy_url overrides this chain for BOTH its forwarded traffic AND its
# account-maintenance calls (usage/quota/mint/models); only the interactive
# "login" flows follow the global chain alone.
# proxy: http://127.0.0.1:7890

# credentials: file         # file (default) | keychain — where credential secret
#                           # VALUES live, for all account pools (apikey and OAuth).
#                           # keychain stores secrets in the OS keychain (macOS
#                           # Keychain / Windows Credential Manager / Linux Secret
#                           # Service) and keeps only metadata in the pool JSON.
#                           # Keychain mode is fail-closed: an unreachable backend
#                           # errors instead of silently falling back to plaintext.

# Providers — upstream backends. Token files are auto-managed by login/logout
# at ~/.model-proxy/<provider_name>_<suffix>.json (no config needed).
# Optional per-provider upstream proxy: 'proxy_url: http://...' (or 'off')
# overrides the global proxy chain for that provider's forwarded traffic.
providers:
  aqp:
    openai_base_url: https://compass.llm.shopee.io/compass-api/v1
    anthropic_base_url: https://compass.llm.shopee.io/compass-api  # same base without /v1; proxy keeps the client /v1/messages path
    provider_id: aqp
    priority: 1   # provider-wide route priority (lower = tried first within a tier/quota band)
    aqp_mint_url: https://compass.llm.shopee.io/api/v1/cqp/ccswitch/api_key/get_or_generate
    # aqp_key_ttl: 6h              # how long a minted key is used before the background refresh (default 6h, min 1m)
    # peak_hours:                       # multi-segment, per-segment multiplier
    #   - {window: "14:00-18:00", multiplier: 2}
    models:
      - claude-fable-5-1
      - claude-opus-5
      - claude-sonnet-5
      - deepseek-v4-flash
      - deepseek-v4-pro
      - glm-5.3
      - glm-5.3-flash
      - gpt-5.6-luna
      - gpt-5.6-sol
      - gpt-5.6-terra
      - gpt-6-astra
      - gpt-6-luna
      - kimi-k3
      - claude-haiku-4-5
      - claude-opus-4-8
      - claude-opus-5-5
      - glm-5.2
      - gpt-5.4
      - gpt-5.5
      - gpt-6-sol
  codex:
    openai_base_url: https://chatgpt.com/backend-api/codex
    # client_version: "0.144.1"   # optional; auto-detected from codex CLI if omitted
    provider_id: codex
    priority: 1
    # gpt-5.4 omitted: upstream rejects it for ChatGPT-account Codex access
    # ("The 'gpt-5.4' model is not supported when using Codex with a ChatGPT account").
    models:
      - gpt-5.6-luna
      - gpt-5.6-sol
      - gpt-5.6-terra
      - gpt-6-astra
      - gpt-5.5
      - gpt-6-luna
      - gpt-6-sol
  # External provider (Zhipu BigModel — API key via login zhipu)
  # /models endpoint only lists 8 chat models; multimodal models exist but
  # must be added manually here (they use different API paths). Metadata
  # (context/output/modalities) is auto-sourced from models.dev at runtime.
  zhipu:
    openai_base_url: https://open.bigmodel.cn/api/paas/v4
    anthropic_base_url: https://open.bigmodel.cn/api/anthropic
    provider_id: zhipu
    priority: 2
    # capabilities:                    # optional: per-model capability declaration for request-aware
    #   glm-4v-plus: [image, tools]    # routing (values: image, tools). A model listed here is
                                       # authoritative — models.dev metadata is ignored for it.
    usage_url: https://open.bigmodel.cn/api/monitor/usage/quota/limit  # usage zhipu: 5h/weekly/monthly quota + token consumption
    models:
      - glm-4.5
      - glm-4.5-air
      - glm-4.6
      - glm-4.7
      - glm-5
      - glm-5-turbo
      - glm-5.1
      - glm-5.2
      - glm-5.3
      - glm-5.3-flash
      - glm-5.3-flashx
  # DeepSeek (API key via 'login deepseek'). One key serves both protocols; the
  # two endpoints are per-protocol: openai_base_url = OpenAI base, anthropic_base_url =
  # Anthropic base (no /v1; proxy keeps the client /v1/messages path).
  # Listed models are auto-exposed as routes (see routes: below).
  # DeepSeek's anthropic endpoint also auto-maps claude-opus*→deepseek-v4-pro and
  # claude-sonnet*/claude-haiku*→deepseek-v4-flash server-side.
  deepseek:
    openai_base_url: https://api.deepseek.com
    anthropic_base_url: https://api.deepseek.com/anthropic
    provider_id: deepseek
    priority: 3
    billing: pay-as-you-go
    usage_url: https://api.deepseek.com/user/balance
    models:
      - deepseek-flash
      - deepseek-v4-pro

  # Volcengine Ark (火山方舟, including 'Agent Plan'). API key via 'login volcengine'.
  # Two protocol bases: openai_base_url = Ark OpenAI base, anthropic_base_url =
  # Ark Anthropic-compatible base (no /v1; proxy keeps /v1/messages). usage_url is the
  # login-time key-validation endpoint (GET /models with Bearer; 401/403 rejects).
  volcengine:
    provider_id: volcengine
    priority: 3
    openai_base_url: https://ark.cn-beijing.volces.com/api/plan/v3
    anthropic_base_url: https://ark.cn-beijing.volces.com/api/plan
    usage_url: https://ark.cn-beijing.volces.com/api/plan/v3/models
    alias:
      deepseek-v4.1-flash: deepseek-flash
    models:
      - deepseek-v4-flash
      - deepseek-v4-pro
      - deepseek-v4.1-flash
      - doubao-embedding-vision
      - doubao-seed-2.1-pro
      - doubao-seed-2.1-turbo
      - doubao-seed-evolving
      - doubao-seedream-5.0-lite
      - glm-5.3
      - glm-5.3-flash
      - kimi-k2.7-code
      - kimi-k2.8-preview
      - kimi-k3
      - minimax-m3

  # Kimi Code (Moonshot membership coding plan). API key via 'login kimi-code'
  # (from https://www.kimi.com/code/console). Two protocol bases under one
  # gateway: openai_base_url = .../coding/v1, anthropic_base_url = .../coding
  # (no /v1; proxy keeps /v1/messages). usage_url is both the login-time
  # key-validation endpoint and the runtime quota poll target (GET /usages).
  # If you override openai_base_url, update usage_url to match (it does not
  # auto-derive at runtime). Poolable (repeat 'login').
  kimi-code:
    provider_id: kimi-code
    priority: 1
    openai_base_url: https://api.kimi.com/coding/v1
    anthropic_base_url: https://api.kimi.com/coding
    usage_url: https://api.kimi.com/coding/v1/usages
    # alias exposes k3 under the unified third-party name kimi-k3, so providers
    # naming the same model differently aggregate into one route. Requests are
    # rewritten to the upstream name "k3"; the response's model field is
    # normalized back to the called name, so clients only ever see "kimi-k3".
    # kimi-for-coding: Moonshot serves "K2.8 Preview" under this STABLE id (the
    # upstream swaps the model behind the id — 'models refresh' prints the
    # upstream display names so the swap is visible); exposed as
    # kimi-k2.8-preview to match what the model actually is.
    alias:
      k3: kimi-k3
      kimi-for-coding: kimi-k2.8-preview
    models:
      - k3
      - k3-256k
      - kimi-for-coding
      - kimi-for-coding-highspeed

  # Qianwen Token Plan 个人版 (千问 AI Token Plan personal edition). API key via
  # 'login qwen-plan' (from the Token Plan console; key format sk-sp-…). Two
  # protocol bases: openai_base_url = OpenAI-compatible base, anthropic_base_url
  # = Anthropic-compatible base (no /v1; proxy keeps /v1/messages). No usage_url
  # — personal-edition Credits usage (5h/7d windows) is console-only (no public
  # API); 'login qwen-plan' validates the key by probing openai_base_url/models.
  qwen-plan:
    provider_id: qwen-plan
    openai_base_url: https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1
    anthropic_base_url: https://token-plan.cn-beijing.maas.aliyuncs.com/apps/anthropic
    models:
      - qwen3.8-max-preview
      - qwen3.7-max
      - qwen3.7-plus
      - qwen3.6-flash
      - glm-5.2
      - deepseek-v4-pro

  # StepFun Step Plan (阶跃星辰订阅制 Coding Plan — Credit 月池, NOT the
  # pay-as-you-go 开放平台 channel). API key via 'login step-plan' (from
  # https://platform.stepfun.com/interface-key). Two protocol bases: openai_base_url
  # = .../step_plan/v1, anthropic_base_url = .../step_plan (no /v1; proxy keeps
  # /v1/messages). Quota() derives /usage from openai_base_url for the official
  # Credit/eligibility query; no usage_url override is needed. /v1/accounts reads
  # the SEPARATE pay-as-you-go balance; 'login step-plan' still validates the key by
  # probing openai_base_url/models. stepaudio-* voice models use separate audio
  # endpoints and stay out of the chat models: list. Poolable (repeat 'login').
  step-plan:
    provider_id: step-plan
    billing: plan          # 订阅制 Credit 月池（月内消耗、月末清零），非按量余额
    openai_base_url: https://api.stepfun.com/step_plan/v1
    anthropic_base_url: https://api.stepfun.com/step_plan
    models:
      - step-5-preview
      - step-3.7-flash
      - step-3.5-flash
      - step-3.5-flash-2603
      - step-router-v1

  # OpenRouter (https://openrouter.ai — aggregated model gateway, prepaid
  # credits). API key via 'login openrouter' (openrouter.ai/settings/keys).
  # One key (Authorization: Bearer) serves both protocols: openai_base_url =
  # /api/v1 (chat/completions, responses, models, key), anthropic_base_url =
  # /api (proxy keeps the client /v1/messages path — OpenRouter's Anthropic
  # Messages endpoint is /api/v1/messages). Model ids are VENDOR-PREFIXED
  # (anthropic/claude-*, openai/gpt-*, z-ai/glm-*, plus :free/:batch variants
  # — see openrouter.ai/models) and do NOT match models.dev's bare-name
  # metadata; declare capabilities: per model when the request-aware router
  # needs it. usage_url polls GET /key (day/week/month spend + optional
  # per-key credit cap); credit exhaustion surfaces as upstream 402.
  # Chat reasoning shape is the native reasoning:{effort} object. Poolable
  # (repeat 'login').
  openrouter:
    openai_base_url: https://openrouter.ai/api/v1
    anthropic_base_url: https://openrouter.ai/api
    provider_id: openrouter
    priority: 3
    billing: pay-as-you-go
    usage_url: https://openrouter.ai/api/v1/key
    models:
      - anthropic/claude-opus-5.5
      - anthropic/claude-sonnet-5
      - openai/gpt-6-luna
      - openai/gpt-5.5
      - deepseek/deepseek-v4-pro
      - z-ai/glm-5.3
      - moonshotai/kimi-k3
      - qwen/qwen3.8-flash
      - google/gemini-3.8-flash
      - x-ai/grok-4.7

  # OpenCode Go (https://opencode.ai/go — the OpenCode team's $10/month
  # SUBSCRIPTION for curated open coding models; NOT the pay-as-you-go Zen
  # gateway at /zen). API key via 'login opencode-go' (opencode.ai/auth →
  # sign in → subscribe to Go → copy API key). One key serves both protocols,
  # but the legs read different auth headers (the proxy dual-writes Bearer +
  # x-api-key): openai_base_url = /zen/go/v1 (chat/completions, responses,
  # models — Bearer), anthropic_base_url = /zen/go (proxy keeps the client
  # /v1/messages path — x-api-key only, verified live). Usage limits are
  # per-model monthly dollar amounts ($15/$30/$60 tiers) split into windows
  # (5h=20%, weekly=50%, monthly=100%); usage is polled via GET
  # <openai_base_url>/usage (undocumented endpoint; percent = used percent).
  # ExtraHeaders mirrors the client session header into x-opencode-session
  # for Go's routing/prompt-cache affinity; agents without a session header
  # get a synthesized per-request mp-<uuid> — upstream 400s MissingSessionID
  # otherwise). /models is public, so login validates the key with one
  # minimal real chat/completions request instead (a bad key is rejected at
  # login). Poolable (repeat 'login').
  opencode-go:
    openai_base_url: https://opencode.ai/zen/go/v1
    anthropic_base_url: https://opencode.ai/zen/go
    provider_id: opencode-go
    priority: 2
    billing: plan
    models:
      - kimi-k3
      - kimi-k2.7-code
      - glm-5.3
      - glm-5.3-flash
      - glm-5.2
      - deepseek-v4-pro
      - deepseek-v4-flash
      - deepseek-v4.1-flash
      - qwen3.7-max
      - qwen3.7-plus
      - minimax-m3
      - gpt-6-luna
      - gpt-5.6-luna
      - grok-4.7
      - mimo-v2.6-pro
      - longcat-2.0

  # TypeSafe System One decisions API (Jev): a decision model returning typed,
  # calibrated answers (choice/score/noul + probabilities) instead of text —
  # for routing/classification/scoring inside software, not chat. API key via
  # 'login typesafe' (console.typesafe.ai). Pure decisions-protocol provider:
  # decisions_base_url only (no chat protocols); clients call POST
  # /v1/decisions with {model, state, questions}; a chat-protocol client
  # hitting these models fails closed (no conversion exists). jev-latest
  # tracks the newest release; pin jev-1.13.0 (exact version) when tuned
  # thresholds must not drift. Note: /v1/models advertises the SHORT family
  # id (jev-1.13) which /systemone rejects — refresh rewrites it to jev-X.Y.0.
  typesafe:
    provider_id: typesafe
    billing: pay-as-you-go   # 按 token 计价（输入 $0.042/M、输出免费）
    decisions_base_url: https://api.typesafe.ai/v1
    models:
      - jev-latest
      - jev-1.13.0

# routes: AUTO-DERIVED — this block is intentionally omitted. Every provider
# model is exposed under its model name (or its provider-level alias) and all
# providers serving the same name aggregate into one route, ordered by provider
# priority (lower first), then billing tier and quota surplus; the proxy fails
# over to the next target on error. Either protocol may reach any exposed
# model; the protocol (from the request path) selects the upstream path + base
# URL. Set peak_hours on a provider to deprioritize it during its peak window.
# Inspect the derived table: 'model-proxy routes [model]' or the Web UI
# Config tab. An explicit routes: block is only needed for overrides — it
# replaces
# the derived route for that exposed name wholesale. A target is written as a
# compact "provider/model" string; the {provider, model, ...} map form is only
# needed when setting priority or protocol:
#   protocol: anthropic|openai — declare when the target requires cross-protocol
#     conversion, e.g. a Claude Code (anthropic) client hitting codex:
#     gpt-5.5: [{provider: codex, model: gpt-5.5, protocol: openai}]
#   strategy: quota|load_balance — per-route scheduling strategy (map form
#     with strategy + targets). quota (default) is the tier/priority/surplus
#     ranking above; load_balance spreads load at session granularity: each
#     new session takes the next available target round-robin and parks on it
#     for load_balance_dwell of idle time (prompt-cache friendly). The session
#     is x-claude-code-session-id, else the body's client_metadata.session_id /
#     prompt_cache_key (OpenAI SDK clients), else another session header, else
#     the body's metadata.user_id (a per-user label); requests carrying none
#     rotate per request, e.g.:
#     glm-5.3:
#       strategy: load_balance
#       targets: [zhipu/glm-5.3, aqp/glm-5.3]
# routes:
#   glm-5.2: [zhipu/glm-5.2, aqp/glm-5.2]
#   gpt-5.5: [{provider: codex, model: gpt-5.5, protocol: openai}]

# Scheduling: failover health (circuit breaker, rate-limit skip) + sticky routing.
# Every field has a code default (owned by internal/config), so this entire
# block can be omitted - the values below are listed commented-out for reference.
# Durations are strings (e.g. "10m", "60s"). Uncomment a line to override.
# scheduling:
#   circuit_threshold: 3        # (default 3)  consecutive failover-eligible failures -> open circuit (gateway/WAF 403 refusals open on their own count: 6 in a row)
#   circuit_cooldown: 10m       # (default 10m) circuit open duration, then half-open (1 probe)
#   circuit_persist: 6s         # (default 6s; "0" disables) failures must also span this long before the circuit opens (external-network noise tolerance)
#   rate_limit_backoff: 60s     # (default 60s) transient 429 with no reset hint/Retry-After: skip this long, then probe. A 429 that proves a concurrency limit never cools down — it caps the account's in-flight requests instead (docs/architecture/routing-and-failure.md)
#   quota_cooldown: 1h          # (default 1h)  429 classified quota-exhausted (balance/plan window) with no reset hint
#   model_lockout: 10m          # (default 10m) model-level failure (404 / model-denied / empty 200): lock (provider,model)
# Scheduling: every field has a code default (config.go accessors), so this
# block is usually unnecessary unless you need to override one of them.
#   retry_wait: 10s             # (default 10s; "0" disables) all targets cooling down or at their concurrency limits: wait ≤ this for the earliest expiry / a freed request slot and retry (≤2×)
#   upstream_timeout: 1800s     # (default 1800s) per-upstream-request timeout; also bounds client writes: a peer that stops reading gets its stream abandoned at this deadline (+ up to 5s)
#   stream_keepalive: 15s       # (default 15s; "0" disables) SSE comment heartbeat into client streams after this much upstream silence
#   sticky_dwell: 1m            # (default 1m) idle time (since the last response ended) before a parked session is re-evaluated against the ranking
#   load_balance_dwell: 30m     # (default 30m) load_balance routes only: idle time a session keeps its rotation slot; expiry rotates to the next slot
#   quota_poll_interval: 5m     # (default 5m)  background quota poll cadence
#   quota_switch_margin: 15     # (default 15)  switch sticky provider, and limit quota-pool rotation to accounts within this many pct points of the best score

# Per-request access log: writes the full request + response body of each
# committed upstream call as one JSONL line to a rotating file under dir, for
# offline analysis (prompt replay, failure debugging, agent behavior). Disabled
# by default (zero hot-path overhead). Restart the daemon after changing these
# (reload is not enough). Uncomment to enable:
# request_log:
#   enabled: true                       # default false
#   dir: ~/.model-proxy/log/requests    # default
#   max_file_size: 1073741824           # 1G per file (rotate on size or day)
#   max_body_bytes: 5242880             # 5MB cap per body (truncates past it)
#   retention: 720h                     # 30d; delete rotated files older than this; 0 = forever
#   hot_retention: 168h                 # 7d hot window: rotated files older than this are
#   # zstd-archived as <name>.log.zst (offline-only: the index, /api/requests and
#   # the Requests page cover hot files only; read: zstd -d < file.zst | jq).
#   # Must be < retention; "0" keeps every file plain (archiving off).
#   # Disk-space guard on top of retention: when the volume holding the log
#   # directory drops below min_free_bytes or reaches max_used_percent, the
#   # hourly sweep deletes this block's rotated files oldest-first until the
#   # condition clears (active file + index.db are never deleted). Defaults
#   # when the block is absent: enabled/50GiB/95%. 0 disarms one condition.
#   # disk_guard:
#   #   enabled: true
#   #   min_free_bytes: 53687091200
#   #   max_used_percent: 95
#   # Store a completed 2xx SSE answer as its aggregated JSON response
#   # (flagged response_aggregated; the client's bytes are unchanged). A
#   # streamed answer is ~100 bytes of chunk envelope per output token, the
#   # aggregate typically 20-40x smaller. Truncated, non-2xx, unterminated or
#   # in-stream-error streams keep the raw SSE. Default false.
#   # aggregate_streams: true
#   # Client session-id header allowlist (ordered; first non-empty wins); drives
#   # the request-log session_id + live /api/events session_id. Default:
#   # [x-claude-code-session-id, x-session-affinity, x-session-id, x-opencode-session]
#   # Header-less spec-conforming agents (Codex, Kimi Code) fall back to the
#   # body fields prompt_cache_key / metadata.user_id / client_metadata.session_id.
#   # session_headers: [x-claude-code-session-id, x-session-affinity]

# Web admin UI + JSON API (/ui/ + /api/). Enabled by default. Without the
# optional auth block below, listen must stay loopback (enforced at startup);
# configuring both auth files allows a non-loopback listen. Uncomment to disable:
# web:
#   enabled: false
#   # S2 可选鉴权（默认全部不配 = 回环免鉴权历史行为）。
#   # 配置后管理面（/api /ui /metrics）要求 Bearer/x-api-key 匹配 admin 文件；
#   # 转发面（/v1/* /messages /v1/models）要求匹配 api_keys 文件（每行一个 key，
#   # 支持 # 注释；文件编辑后 ≤10s 生效，无需重启）。
#   # 非 loopback listen 时两者必配，否则 validate 拒绝（fail-closed）。
#   # auth:
#   #   admin_token_file: ~/.model-proxy/admin_token
#   #   api_keys_file: ~/.model-proxy/api_keys
#
# # Prometheus 指标（GET /metrics，文本 exposition；随 web.enabled，
# # 未配 admin auth 时仅回环可信）：model_proxy_{requests,failures,failovers,
# # rate_limited_429}_total 与 latency/ttft 毫秒累计，按 provider 标签聚合。

# Call statistics (SQLite; per provider×model×minute buckets incl. latency/TTFT
# and per-agent dims; powers the 'stats' CLI and Web UI Analytics/Requests
# pages). Defaults shown; omit the block to accept them.
# stats:
#   db_path: ~/.model-proxy/stats.db    # default
#   retention: 720h                     # default 30d; 0 = keep forever

# Equivalent-cost analytics: token usage × OpenRouter price catalog (cached).
# pricing:
#   enabled: true                       # default; false → cost shows n/a everywhere
#   ttl: 24h                            # default catalog cache TTL; a stale catalog is refreshed in the background — requests never wait on the fetch
#   # source_url: https://openrouter.ai/api/v1/models  # default; MP_PRICING_URL env also works
# Per-model price overrides (USD per 1M tokens) for models the catalog misses:
# prices:
#   glm-5.2: {input: 0.60, output: 2.20, cache_read: 0.11}

# Operational alerting via notification-service (SeaTalk Bot, hot-reloadable).
# Like ~/.model-proxy/provider.json, all alert configuration lives in a single
# mode-0600 file ~/.model-proxy/alert.json (nothing enters config.yaml):
#   {
#     "version": 1,
#     "enabled": true,
#     "base_url": "http://127.0.0.1:18080",
#     "client_id": "model-proxy",
#     "client_secret": "<secret>",
#     "subject": "model-proxy",
#     "proxy_url": "off",
#     "cooldown": "30m",
#     "critical_alert": true,
#     "targets": [
#       {"type": "single", "email": "ops@example.com"},
#       {"type": "group", "group_id": "your_seatalk_group_id"}
#     ],
#     "rules": {"account": true, "network": true, "quota": true, "disk_guard": true, "recovery": true}
#   }
`
