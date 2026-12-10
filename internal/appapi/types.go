// Package web owns the embedded admin UI, HTTP routing, JSON presentation,
// login-session transport, and Web-scoped background tasks.
//
// Application state and mutations stay behind consumer-owned ReadAPI and
// CommandAPI ports so this package never imports the composition root.
package appapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"model-proxy/internal/adjudicate"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/presets"
	"model-proxy/internal/pricing"
)

// Metrics is the JSON-safe projection of one provider's process counters.
type Metrics struct {
	Requests       uint64 `json:"requests"`
	Failovers      uint64 `json:"failovers"`
	RateLimited429 uint64 `json:"rate_limited_429"`
	Failures       uint64 `json:"failures"`
	LastRequestAt  int64  `json:"last_request_at"`
	LatencySum     uint64 `json:"latency_ms_sum"`
	TTFTSum        uint64 `json:"ttft_ms_sum"`
	// FirstByteCount is the number of latency observations behind the two sums
	// (streamed answers on the forward path): avg = sum / first_byte_count.
	FirstByteCount uint64 `json:"first_byte_count"`
}

// CredentialAlert is one runtime provider key with a credential failure
// severe enough to raise the global Web banner. Two sources, one entry per
// key: a failed quota sync whose error class is session-expired/auth (see
// runtime.CredentialAlertClass; not-logged-in and non-credential failures are
// excluded), or a credential denial the forwarding path proved for the
// account (runtime.CredentialDenial: an upstream 401 after refresh, an
// account-disablement code, a lapsed plan subscription — class
// auth/account-disabled/plan-inactive). A banner-class sync record outranks
// the denial for the same key. Sorted by Key at the projection boundary.
type CredentialAlert struct {
	Key   string `json:"key"`
	Class string `json:"class"`
	Err   string `json:"err"`
	Since int64  `json:"since"`
}

// CredentialDenial is the forwarding-path credential failure of one account
// as projected onto its /api/status quota entry (`quota[name].denial` — the
// Accounts pill's source). Same class vocabulary as CredentialAlert; Since is
// the unix time of the dead episode's first observation.
type CredentialDenial struct {
	Class string `json:"class"`
	Err   string `json:"err"`
	Since int64  `json:"since"`
}

// Dashboard is one detached, generation-consistent status snapshot.
type Dashboard struct {
	Uptime     string
	Listen     string
	Health     map[string]any
	ModelLocks map[string][]map[string]any
	Quota      map[string]any
	Schedule   json.RawMessage
	Counters   map[string]Metrics
	Warnings   []string
	// CredentialAlerts surfaces banner-class credential failures (nil/empty
	// when every key recovered: a successful sync clears the poll's record,
	// the account's next 2xx clears a forwarding-path denial).
	CredentialAlerts []CredentialAlert
	// CredentialStore names the resolved credstore backend ("keychain" or
	// "file") so the Status surface shows where credentials live at rest.
	CredentialStore string
}

// Account is deliberately incapable of carrying a credential.
type Account struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	AddedAt string `json:"added_at"`
	Email   string `json:"email,omitempty"`
}

// ProviderAccounts is one configured provider and its public account metadata.
type ProviderAccounts struct {
	Name       string `json:"name"`
	ProviderID string `json:"provider_id"`
	// Pooled reports whether this provider runs on a plural credential pool
	// (runtime keys are virtual "name#<accountID>" per account). False for the
	// OAuth providers (aqp/codex, single credential) and for legacy singular
	// file-backed providers (plain-name key). The UI derives each account's
	// quota/usage key from this flag.
	Pooled bool `json:"pooled"`
	// Billing is payment-method metadata only (what the upstream charges). It
	// is NOT a quota-query or scheduling input: whether a provider's quota can
	// be polled/displayed is decided by the provider implementation (a
	// configured usage_url, an endpoint it derives itself, or its own
	// console-only snapshot), never by this label.
	Billing  string    `json:"billing"`
	Accounts []Account `json:"accounts"`
	// ProxyURL is the provider's configured proxy_url with any userinfo
	// removed ("" = it inherits the global proxy chain) — what the Accounts
	// page needs to explain a proxy-unreachable sync failure.
	ProxyURL string `json:"proxy_url,omitempty"`
}

// TokenUsage is one flattened provider/model usage counter. Total is the
// display total across all four token buckets (input + output + cache_creation
// + cache_read): the buckets are anthropic-normalized (input excludes cached
// tokens), so the total is their plain sum.
type TokenUsage struct {
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Input         uint64 `json:"input"`
	Output        uint64 `json:"output"`
	CacheCreation uint64 `json:"cache_creation"`
	CacheRead     uint64 `json:"cache_read"`
	Total         uint64 `json:"total"`
	Requests      uint64 `json:"requests"`
}

// AgentUsage is the agent-dimension counterpart of TokenUsage: one agent's
// cumulative usage, served alongside TokenUsage in GET /api/tokens (same
// in-memory since-daemon-start window, reset together by
// POST /api/tokens/reset). Range-windowed agent queries stay on
// GET /api/agents (persisted agent_buckets). The top-level fields are the
// per-agent totals across every (provider, model) the agent touched; Models
// carries the per-(provider, model) breakdown. Total has the same
// four-bucket-sum definition as TokenUsage.Total, at both levels.
type AgentUsage struct {
	Agent         string            `json:"agent"`
	Requests      uint64            `json:"requests"`
	Input         uint64            `json:"input"`
	Output        uint64            `json:"output"`
	CacheCreation uint64            `json:"cache_creation"`
	CacheRead     uint64            `json:"cache_read"`
	Total         uint64            `json:"total"`
	Models        []AgentModelUsage `json:"models"`
}

// AgentModelUsage is one (provider, model) row of an agent's breakdown.
type AgentModelUsage struct {
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Requests      uint64 `json:"requests"`
	Input         uint64 `json:"input"`
	Output        uint64 `json:"output"`
	CacheCreation uint64 `json:"cache_creation"`
	CacheRead     uint64 `json:"cache_read"`
	Total         uint64 `json:"total"`
}

// Pin is the public projection of one manual route pin.
// MCPSurface is the JSON-safe projection of the MCP gateway: configured
// servers and aggregated routes plus live session gauges. Credential-adjacent
// config (auth_header names, env indirections) and URLs are config shape,
// never secret VALUES (the credential red line applies: no keys, no header
// values, no resolved env).
type MCPSurface struct {
	Servers []MCPServerInfo `json:"servers"`
	Routes  []MCPRouteInfo  `json:"routes"`
}

// MCPServerInfo is one mcp: server entry plus its live session gauge.
type MCPServerInfo struct {
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	Transport string `json:"transport"` // streamable | sse | stdio
	Auth      string `json:"auth"`      // provider | none
	Provider  string `json:"provider,omitempty"`
	URL       string `json:"url,omitempty"`
	Command   string `json:"command,omitempty"`  // stdio only, argv joined
	Accounts  int    `json:"accounts,omitempty"` // live pool accounts (provider-backed)
	Sessions  int    `json:"sessions"`           // live gateway sessions bound to this server
	// Process-lifetime call counters from the MCP gateway's own stats channel
	// (not the LLM metrics store — MCP carries no tokens).
	Calls        uint64 `json:"calls"`
	Errors       uint64 `json:"errors"`         // terminal exchanges with status >= 400
	AvgLatencyMs uint64 `json:"avg_latency_ms"` // mean wall-clock ms per terminal exchange
}

// MCPRouteInfo is one mcp_routes: entry plus its live session gauge.
type MCPRouteInfo struct {
	Name         string               `json:"name"`
	Enabled      bool                 `json:"enabled"`
	Targets      []MCPRouteTargetInfo `json:"targets"`
	Sessions     int                  `json:"sessions"`
	Calls        uint64               `json:"calls"`
	Errors       uint64               `json:"errors"`
	AvgLatencyMs uint64               `json:"avg_latency_ms"`
}

// MCPRouteTargetInfo is one route target (member server + tool count).
type MCPRouteTargetInfo struct {
	Server string `json:"server"`
	Tools  int    `json:"tools"`
}

// MCPAnalyticsQuery describes one persisted MCP usage aggregation read.
// From/To are unix seconds, inclusive. Granularity defaults to "day" in the
// transport; Name (exposed server or route) and Tool are optional filters.
type MCPAnalyticsQuery struct {
	From        int64
	To          int64
	Granularity string
	Name        string
	Tool        string
}

// MCPAnalyticsResult is the transport projection for GET /api/mcp/analytics.
// Series are grouped by exposed name; ToolSeries are grouped by (name, tool)
// and carry the tools/call dimension only. Each series carries one point per
// calendar bucket that had traffic in the inclusive [from,to] window.
type MCPAnalyticsResult struct {
	Granularity string                   `json:"granularity"`
	From        int64                    `json:"from"`
	To          int64                    `json:"to"`
	Series      []MCPAnalyticsSeries     `json:"series"`
	ToolSeries  []MCPToolAnalyticsSeries `json:"tool_series"`
}

// MCPAnalyticsSeries is one MCP server or route's bucketed usage.
type MCPAnalyticsSeries struct {
	Name   string              `json:"name"`
	Points []MCPAnalyticsPoint `json:"points"`
	Totals MCPAnalyticsTotals  `json:"totals"`
}

// MCPToolAnalyticsSeries is one (server-or-route, tool) pair's bucketed
// tools/call usage. Tool is the client-facing name (canonical for route
// exchanges). Rows only exist from the moment the tool dimension was added,
// so older history has no tool rows.
type MCPToolAnalyticsSeries struct {
	Name   string              `json:"name"`
	Tool   string              `json:"tool"`
	Points []MCPAnalyticsPoint `json:"points"`
	Totals MCPAnalyticsTotals  `json:"totals"`
}

// MCPAnalyticsPoint is one calendar bucket of MCP terminal exchanges.
// AvgLatencyMs is the request-weighted mean latency for the bucket.
type MCPAnalyticsPoint struct {
	Ts           int64   `json:"ts"`
	Calls        uint64  `json:"calls"`
	Errors       uint64  `json:"errors"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
}

// MCPAnalyticsTotals rolls up every point in the series: calls and errors are
// summed, avg_latency_ms is the request-weighted mean across all points, and
// last_call_at is the maximum last_call_at observed.
type MCPAnalyticsTotals struct {
	Calls        uint64  `json:"calls"`
	Errors       uint64  `json:"errors"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
	LastCallAt   int64   `json:"last_call_at"`
}

type Pin struct {
	Route     string
	Provider  string
	ExpiresAt time.Time
}

// PricingSnapshot contains detached pricing inputs used for analytics
// presentation. Catalog is immutable after publication. Aliases maps
// pricing.AliasKey(provider, upstreamModel) → exposed alias name, so a
// metered upstream name with no catalog entry (kimi-code's "k3") falls back
// to its exposed name's price ("kimi-k3").
type PricingSnapshot struct {
	Catalog   *pricing.Catalog
	Overrides map[string]pricing.Override
	Aliases   map[string]string
}

// ConfigRouteTarget is the JSON shape returned by GET /api/config.
type ConfigRouteTarget struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Priority int    `json:"priority"`
}

// ConfigSummary is the small structured summary paired with raw YAML.
type ConfigSummary struct {
	Listen        string `json:"listen"`
	ProviderCount int    `json:"provider_count"`
	RouteCount    int    `json:"route_count"`
}

// ConfigProviderMeta is the per-provider routing metadata paired with the
// model lists: the provider-level priority every derived target inherits, the
// model → exposed-name alias map, and the settings the Accounts-page provider
// settings dialog edits.
type ConfigProviderMeta struct {
	Priority int               `json:"priority"`
	Alias    map[string]string `json:"alias"`
	// ProxyURL is the configured proxy_url with any userinfo removed (""
	// = inherit, "off" = direct); the base URLs and billing are the raw store
	// values ("" = unset).
	ProxyURL         string `json:"proxy_url,omitempty"`
	OpenAIBaseURL    string `json:"openai_base_url,omitempty"`
	AnthropicBaseURL string `json:"anthropic_base_url,omitempty"`
	UsageURL         string `json:"usage_url,omitempty"`
	Billing          string `json:"billing,omitempty"`
}

// ConfigDocument is the complete transport projection for GET /api/config.
// Routes is the EFFECTIVE table (derived from provider model lists, explicit
// routes: entries overriding per name), so every callable model appears.
// RouteStrategies maps the explicit routes that declare a scheduling
// strategy (routes: map form, including an explicit "quota") to it; a name
// absent from the map uses the default quota ranking. Key set ⊆ Routes.
type ConfigDocument struct {
	YAML            string                         `json:"yaml"`
	Summary         ConfigSummary                  `json:"summary"`
	ProviderModels  map[string][]string            `json:"provider_models"`
	ProviderMeta    map[string]ConfigProviderMeta  `json:"provider_meta"`
	Routes          map[string][]ConfigRouteTarget `json:"routes"`
	RouteStrategies map[string]string              `json:"route_strategies,omitempty"`
	Settings        ConfigSettings                 `json:"settings"`
}

// ConfigSettings is the structured projection of the scalar config blocks the
// Config tab edits through forms instead of the Raw YAML editor. Values are the
// RAW file values (empty/zero = key absent, so the form shows the code default
// as a placeholder); the two exceptions are log_level/log_file, which the loader
// fills with its effective defaults. Optional ints are pointers so "unset" is
// distinguishable from an explicit 0 (quality weights: 0 disables the signal).
// Everything not represented here stays YAML-only.
type ConfigSettings struct {
	LogLevel   string           `json:"log_level"`
	LogFile    string           `json:"log_file"`
	Scheduling ConfigScheduling `json:"scheduling"`
	RequestLog ConfigRequestLog `json:"request_log"`
	Stats      ConfigStats      `json:"stats"`
	Guard      ConfigGuard      `json:"guard"`
}

// ConfigGuard mirrors guard.* for the Config tab's Guard form: the scalar
// switches plus the user-declared rule lists the Guard rules editor edits
// (extra_patterns / extra_paths). adjudicate stays YAML-only — it is an
// explicit opt-in exception (decision 36), not a form toggle.
type ConfigGuard struct {
	Secrets       string               `json:"secrets"`
	Paths         string               `json:"paths"`
	KnownSecrets  bool                 `json:"known_secrets"`
	Decode        bool                 `json:"decode"`
	Audit         bool                 `json:"audit"`
	SessionScan   bool                 `json:"session_scan"`
	AuditPath     string               `json:"audit_path"`
	ExtraPatterns []ConfigGuardPattern `json:"extra_patterns,omitempty"`
	ExtraPaths    []string             `json:"extra_paths,omitempty"`
}

// ConfigGuardPattern is one user-declared secret pattern (gitleaks
// extend-style): Regex plus an optional Literal pre-filter that must be a
// guaranteed substring of every regex match.
type ConfigGuardPattern struct {
	Name    string `json:"name"`
	Regex   string `json:"regex"`
	Literal string `json:"literal,omitempty"`
}

// ConfigScheduling mirrors scheduling.* — every field defaults in code, so an
// empty string / nil pointer means "use the default".
type ConfigScheduling struct {
	CircuitThreshold   *int   `json:"circuit_threshold"`
	CircuitCooldown    string `json:"circuit_cooldown"`
	CircuitPersist     string `json:"circuit_persist"`
	RateLimitBackoff   string `json:"rate_limit_backoff"`
	QuotaCooldown      string `json:"quota_cooldown"`
	ModelLockout       string `json:"model_lockout"`
	RetryWait          string `json:"retry_wait"`
	UpstreamTimeout    string `json:"upstream_timeout"`
	StickyDwell        string `json:"sticky_dwell"`
	LoadBalanceDwell   string `json:"load_balance_dwell"`
	QuotaPollInterval  string `json:"quota_poll_interval"`
	QuotaSwitchMargin  *int   `json:"quota_switch_margin"`
	QualityErrorWeight *int   `json:"quality_error_weight"`
	QualityTTFTWeight  *int   `json:"quality_ttft_weight"`
}

// ConfigRequestLog mirrors request_log.* (whole block is restart-only).
type ConfigRequestLog struct {
	Enabled      bool   `json:"enabled"`
	Dir          string `json:"dir"`
	MaxFileSize  int64  `json:"max_file_size"`
	MaxBodyBytes int    `json:"max_body_bytes"`
	Retention    string `json:"retention"`
	HotRetention string `json:"hot_retention"`
	MCPSplit     bool   `json:"mcp_split"`
	MCPDir       string `json:"mcp_dir"`
}

// ConfigStats mirrors stats.* (db_path/retention are restart-only).
type ConfigStats struct {
	DBPath    string `json:"db_path"`
	Retention string `json:"retention"`
}

// ModelProtocols is one model's three-protocol probe verdict matrix, with each
// leg as the stable verdict string ("yes"/"no"/"unknown").
type ModelProtocols struct {
	Chat           string `json:"chat"`
	Anthropic      string `json:"anthropic"`
	Responses      string `json:"responses"`
	ChatCause      string `json:"chat_cause,omitempty"`
	AnthropicCause string `json:"anthropic_cause,omitempty"`
	ResponsesCause string `json:"responses_cause,omitempty"`
}

// ProviderModelCaps is one provider's probed model-capability projection for
// GET /api/models. Fingerprint invalidates the whole entry on protocol-relevant
// config change; ProbedAt is the provider's latest probe/correction time.
type ProviderModelCaps struct {
	Fingerprint string                    `json:"fingerprint"`
	ProbedAt    time.Time                 `json:"probed_at"`
	Models      map[string]ModelProtocols `json:"models"`
}

// ModelsCatalogStatus is the models.dev metadata cache's on-disk state,
// surfaced on GET /api/models for the Status page's Model Catalog card. A
// zero count with no fetched_at means no cache has been pulled yet. The read
// is disk-only — it never triggers a network refresh.
type ModelsCatalogStatus struct {
	Count     int        `json:"count"`
	FetchedAt *time.Time `json:"fetched_at,omitempty"`
	ETag      string     `json:"etag,omitempty"`
}

// ModelMatchEntry is one configured model's catalog-match state for the Model
// Catalog card: whether HydrateModels' lookup finds the model in the models.dev
// cache, and which catalog id the lookup uses (the provider's catalog_alias
// target when aliased, else the model id itself). Entries mirror HydrateModels'
// model set — each provider's models plus route-referenced models, deduplicated
// per provider — sorted by provider then model.
type ModelMatchEntry struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	CatalogID string `json:"catalog_id"`
	Matched   bool   `json:"matched"`
	Aliased   bool   `json:"aliased"`
}

// ModelsDocument is the transport projection for GET /api/models: the startup
// protocol probe's verdicts per provider and model, the models.dev cache's
// on-disk status, the configured-model match list against that cache, and the
// sorted catalog id list for the match picker. Providers with no probe data
// are omitted; an empty store projects
// `{"providers":{},"catalog":{"count":0},"match":[],"disabled":{},"unprobed":{}}`.
// CatalogIDs is empty when no cache has been pulled. Disabled is the operator
// disabled-model override (provider → sorted model ids) — those models are
// hidden from GET /v1/models and never scheduled. Unprobed lists, per
// provider, the configured models (provider models ∪ explicit route targets —
// the same HydrateModels traversal Match uses) that have NO record in the
// probe store: disabled models are never probed, so a model disabled before
// its first probe appears here and nowhere in Providers — the field lets the
// UI reconcile its list with the configured set (provider.json).
type ModelsDocument struct {
	Providers  map[string]ProviderModelCaps   `json:"providers"`
	Catalog    ModelsCatalogStatus            `json:"catalog"`
	Match      []ModelMatchEntry              `json:"match"`
	CatalogIDs []string                       `json:"catalog_ids,omitempty"`
	Disabled   map[string][]string            `json:"disabled"`
	Unprobed   map[string][]string            `json:"unprobed"`
	Refreshes  map[string]ModelsRefreshStatus `json:"refreshes,omitempty"`
}

// ModelsRefreshDrop is one model dropped by the models-refresh endpoint probe,
// with the per-leg reason summary (same rendering as the CLI's drop summary).
type ModelsRefreshDrop struct {
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// ModelsRefreshResult carries either the immediate upstream diff or the final
// probe/config outcome of a models refresh. UpstreamAdded/UpstreamDelisted are
// the listing changes; Probing/Total describe an accepted background job;
// Pending lists new models with no positive protocol evidence yet. Legacy
// synchronous responses omit the new optional fields.
type ModelsRefreshResult struct {
	Provider         string              `json:"provider"`
	Kept             []string            `json:"kept"`
	Added            []string            `json:"added"`
	Removed          []string            `json:"removed"`
	PolicyDropped    []string            `json:"policy_dropped"`
	ProbeDropped     []ModelsRefreshDrop `json:"probe_dropped"`
	UpstreamAdded    []string            `json:"upstream_added,omitempty"`
	UpstreamDelisted []string            `json:"upstream_delisted,omitempty"`
	Pending          []string            `json:"pending,omitempty"`
	Warning          string              `json:"warning,omitempty"`
	ConfigUpdated    bool                `json:"config_updated"`
	Probing          bool                `json:"probing,omitempty"`
	Total            int                 `json:"total,omitempty"`
	Force            bool                `json:"force,omitempty"`
}

// ModelsRefreshStatus is the server-owned progress of one provider's async
// refresh. Result starts as the immediate upstream diff and is replaced by the
// final probe/config outcome when the job finishes. Total/Completed count the
// current probe round: a retrying round covers only the models it re-probes
// and starts again from zero.
type ModelsRefreshStatus struct {
	State      string               `json:"state"`
	StartedAt  time.Time            `json:"started_at"`
	FinishedAt *time.Time           `json:"finished_at,omitempty"`
	Total      int                  `json:"total"`
	Completed  int                  `json:"completed"`
	Result     *ModelsRefreshResult `json:"result,omitempty"`
	Error      string               `json:"error,omitempty"`
}

// ModelsRefreshJob is the web-owned asynchronous half of a prepared refresh.
// Run records progress and terminal state; Abort covers task-admission failure.
type ModelsRefreshJob interface {
	Run(context.Context) error
	Result() ModelsRefreshResult
	Abort(error)
}

// ModelsRefreshPrepareAPI is implemented by the admin service. The web
// transport uses it instead of the legacy synchronous RefreshModels method so
// the request returns the upstream diff before probing starts.
type ModelsRefreshPrepareAPI interface {
	PrepareModelsRefresh(ctx context.Context, provider string, force bool) (ModelsRefreshResult, ModelsRefreshJob, error)
}

// StatsQuery is the normalized query passed through the read port.
type StatsQuery struct {
	From       int64
	To         int64
	Provider   string
	Model      string
	BucketSecs int64
}

// AgentStatsQuery is the agent-dimension form of StatsQuery.
type AgentStatsQuery struct {
	From       int64
	To         int64
	Agent      string
	Provider   string
	Model      string
	BucketSecs int64
}

// AnalyticsQuery describes one calendar aggregation read. By selects the
// grouping dimension: ""/"model" reads minute_buckets grouped by
// (provider, model); "agent" reads agent_buckets grouped by
// (agent, provider, model) — Agent narrows that view to one agent.
type AnalyticsQuery struct {
	From        int64
	To          int64
	Provider    string
	Model       string
	Agent       string
	Granularity string
	By          string
}

// SecurityQuery is the normalized audit-log query passed through the read
// port. From/To are unix milliseconds, inclusive; zero means unbounded.
type SecurityQuery struct {
	Kind      string
	From, To  int64
	Limit     int
	RequestID string
}

// SecurityRecord is the JSON-safe projection of one security audit record
// (served from the queryable SQLite store; the ignored-tier low verdicts
// never enter the store). Names carries pattern/path-category names only —
// matched content never enters this DTO (the seclog red line applies to the
// projection too); Reason/Evidence/Model are the scrubbed LLM verdict
// attribution.
type SecurityRecord struct {
	Ts        int64    `json:"ts"`
	Kind      string   `json:"kind"`
	RequestID string   `json:"request_id,omitempty"`
	SessionID string   `json:"session_id,omitempty"`
	Agent     string   `json:"agent,omitempty"`
	Protocol  string   `json:"protocol,omitempty"`
	Exposed   string   `json:"exposed,omitempty"`
	Names     []string `json:"names,omitempty"`
	Action    string   `json:"action,omitempty"`
	// Verdict is non-empty on records from (or fail-opened out of) the AI
	// second-opinion channel: high | medium | error | skipped. Empty for
	// classic immediate records, including exact-match interceptions.
	Verdict  string `json:"verdict,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Model    string `json:"model,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// SecurityResult is one audit-log query outcome: Enabled reports whether the
// security audit log is persisted (guard.audit on and its directory present),
// Records holds matches newest first, and Skipped counts unreadable lines.
type SecurityResult struct {
	Enabled bool             `json:"enabled"`
	Records []SecurityRecord `json:"records"`
	Skipped int              `json:"skipped"`
	// Counts is the SERVER-side verdict aggregation over the same window as
	// Records (kind/from/to; the KPI tiles read this instead of counting the
	// client-merged feed — that counted the in-memory ring and drifted on
	// restart). Low comes from the adjudication service's cumulative counter
	// (lows never enter the queryable store by design).
	Counts *SecurityVerdictCounts `json:"counts,omitempty"`
	// CountsError marks the verdict aggregation as unavailable (the counts
	// query failed while the records query succeeded): Counts stays absent so
	// the client can render "unavailable" instead of misleading zeros.
	CountsError string `json:"counts_error,omitempty"`
}

// SecurityVerdictCounts is the verdict digest of one audit window.
type SecurityVerdictCounts struct {
	High    int64 `json:"high"`
	Medium  int64 `json:"medium"`
	Error   int64 `json:"error"`
	Skipped int64 `json:"skipped"`
	Low     int64 `json:"low"`
}

// Security-explain statuses (SecurityExplainResult.Status).
const (
	SecurityExplainOK                 = "ok"
	SecurityExplainNoRequestLog       = "no_request_log"
	SecurityExplainNotFound           = "not_found"
	SecurityExplainRedacted           = "redacted"
	SecurityExplainCrossRequest       = "cross_request"
	SecurityExplainScannerUnavailable = "scanner_unavailable"
)

// SecurityMatch is one re-located occurrence of a recorded guard-hit name
// inside the persisted request body. The context window around the match is
// pre-split into Pre/Hit/Post (never byte offsets — the web UI slices JS
// UTF-16 strings); secret-kind hits and ANY other secret overlapping the
// window are masked (prefix + … + suffix), path hits are shown verbatim (a
// path is not a credential). Located is false when the name could not be
// re-located on the stored body (rule removed since, body stored
// post-redact, or a cross-request channel like known_secret_fragmented) —
// Regex/Source/Explanation still describe it.
type SecurityMatch struct {
	Name        string `json:"name"`
	Strength    string `json:"strength,omitempty"`
	Regex       string `json:"regex,omitempty"`
	Source      string `json:"source,omitempty"`
	Explanation string `json:"explanation,omitempty"`
	Pre         string `json:"pre,omitempty"`
	Hit         string `json:"hit,omitempty"`
	Post        string `json:"post,omitempty"`
	Located     bool   `json:"located"`
}

// SecurityExplainResult is the on-demand analysis of one audit record: the
// original request body is fetched from the request log and re-scanned with
// the current guard scanner. Nothing is persisted — the explain surface
// derives from data the admin can already read via /api/requests/<id>.
type SecurityExplainResult struct {
	Status    string          `json:"status"`
	RequestID string          `json:"request_id"`
	Kind      string          `json:"kind"`
	Matches   []SecurityMatch `json:"matches"`
	// Adjudications are the AI second-opinion verdicts recorded for THIS
	// request (audit-log verdict records, enriched from the live ring when
	// still resident): the LLM judgment rides the analyze view.
	Adjudications []SecurityExplainAdjudication `json:"adjudications,omitempty"`
}

// SecurityExplainAdjudication is one recorded LLM judgment attached to an
// explain result. Reason is the judgment logic and Evidence the factual basis
// the model cited (both scrubbed before storage).
type SecurityExplainAdjudication struct {
	Rule     string `json:"rule"`
	Verdict  string `json:"verdict"`
	Reason   string `json:"reason,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Model    string `json:"model,omitempty"`
	Ts       int64  `json:"ts,omitempty"`
	Cached   bool   `json:"cached,omitempty"`
}

// SecurityBlock is one persisted guard-adjudication session block: a high
// verdict under guard.adjudicate.block_session. It survives restarts and
// clears only through the explicit unblock surface (CLI / WebUI). Aliased to
// the adjudicate package's snapshot type (flat JSON via embedding) so the
// field set has one owner.
type SecurityBlock = adjudicate.BlockEntry

// SecurityAllowed is one operator content override: hit bytes released by a
// session unblock's cascade (or a future explicit allow surface). Same alias
// convention — the adjudicate package owns the field set.
type SecurityAllowed = adjudicate.AllowedEntry

// SecurityAdjudicationStats is the LLM usage accounting of the adjudication
// channel: real model calls and their token totals. Cache hits cost nothing
// and are not counted.
type SecurityAdjudicationStats struct {
	Calls        int64 `json:"calls"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	// LowVerdicts is the cumulative suppressed-low count (persisted in
	// guard_stats.json, covers cached echoes): rows stay ring-only.
	LowVerdicts int64 `json:"low_verdicts"`
}

// SecurityAdjudicationFeed is the payload of GET /api/security/adjudications:
// the recent-verdict ring plus the channel's LLM usage stats.
type SecurityAdjudicationFeed struct {
	Adjudications []SecurityAdjudication    `json:"adjudications"`
	Stats         SecurityAdjudicationStats `json:"stats"`
	// Enabled reports whether guard.adjudicate is currently on (the current
	// generation's switch) — the leaderboard's "enable to suppress noise"
	// hint keys off it, distinguishing off from merely quiet.
	Enabled bool `json:"enabled"`
}

// SecurityAdjudication is one recent AI second-opinion verdict from the
// bounded in-memory ring (newest first). Verdict is high | medium | low |
// error | skipped; Reason/Evidence are the scrubbed, length-capped model
// judgment logic and factual basis. Aliased to the adjudicate package's
// Result — same owner, same JSON shape.
type SecurityAdjudication = adjudicate.Result

// ErrGuardScannerUnavailable is returned through the admin LocateGuardHits
// port when the current generation has no guard scanner (guard disabled or
// its construction failed). SecurityExplain maps it to the
// scanner_unavailable status instead of a generic error.
var ErrGuardScannerUnavailable = errors.New("guard scanner unavailable in the current generation")

// ValidationIssue is one config lint finding returned by POST
// /api/config/validate. Line is 1-based; 0 means the problem cannot be pinned
// to a source line (whole-document errors such as "no providers configured").
type ValidationIssue struct {
	Line    int    `json:"line"`
	Message string `json:"message"`
}

// EditRequest is a structured config mutation.
type EditRequest struct {
	Kind string         `json:"kind"`
	Name string         `json:"name"`
	Data map[string]any `json:"data"`
}

// AccountInput is the credential input accepted by the account-add endpoint.
// It must never be logged or returned from this package.
type AccountInput struct {
	APIKey    string `json:"api_key"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	Label     string `json:"label"`
	Replace   bool   `json:"replace"`
}

// MutationResult reports a durable account mutation plus any reload warning.
type MutationResult struct {
	ID      string
	Warning string
}

// ProviderDeleteResult reports a completed DeleteProvider: the explicit
// routes that lost the provider's targets, the routes removed because no
// target remained (both sorted, never nil), and an applied-with-warning
// reload message.
type ProviderDeleteResult struct {
	RoutesUpdated []string
	RoutesRemoved []string
	Warning       string
}

// ProviderAddRequest is the Accounts-page Add Provider form: a preset
// template or a static definition, an optional token (routed to the account
// store — it must never land in provider.json), and an optional model list.
// The token must never be logged or returned.
type ProviderAddRequest struct {
	Name             string   `json:"name"`
	Preset           string   `json:"preset,omitempty"`
	ProviderID       string   `json:"provider_id,omitempty"`
	OpenAIBaseURL    string   `json:"openai_base_url,omitempty"`
	AnthropicBaseURL string   `json:"anthropic_base_url,omitempty"`
	UsageURL         string   `json:"usage_url,omitempty"`
	Billing          string   `json:"billing,omitempty"`
	ProxyURL         string   `json:"proxy_url,omitempty"`
	Priority         int      `json:"priority,omitempty"`
	Token            string   `json:"token,omitempty"`
	Models           []string `json:"models,omitempty"`
}

// ProviderAddResult reports a durable provider-add plus the follow-up
// account creation (when a token was supplied).
type ProviderAddResult struct {
	Name           string   `json:"name"`
	Status         string   `json:"status"`
	Warnings       []string `json:"warnings"`
	ReloadWarning  string   `json:"reload_warning,omitempty"`
	AccountID      string   `json:"account_id,omitempty"`
	AccountWarning string   `json:"account_warning,omitempty"`
}

// ProviderModelsPreviewRequest carries the Add Provider form's transient
// fields for a read-only model-list fetch. The token must never be logged or
// returned.
type ProviderModelsPreviewRequest struct {
	Preset           string `json:"preset,omitempty"`
	ProviderID       string `json:"provider_id,omitempty"`
	OpenAIBaseURL    string `json:"openai_base_url,omitempty"`
	AnthropicBaseURL string `json:"anthropic_base_url,omitempty"`
	Token            string `json:"token,omitempty"`
}

// ProbeResult is one active account probe projection.
type ProbeResult struct {
	OK         bool
	HTTPStatus int
	Reason     string
	Provider   string
	AccountID  string
	Model      string
	Latency    time.Duration
}

// LoginUpdate is a detached async-login session state.
type LoginUpdate struct {
	State   string `json:"state"`
	Detail  string `json:"detail"`
	Result  string `json:"result"`
	Warning string `json:"warning"`
}

// LoginJob completes provider-specific polling and credential persistence.
// Cancellation is honored until the application-defined credential commit.
type LoginJob interface {
	Run(context.Context) LoginUpdate
}

// LoginStart carries the transport-visible bootstrap values and its owned job.
type LoginStart struct {
	Provider  string
	LoginURL  string
	VerifyURL string
	UserCode  string
	Job       LoginJob
}

// HTTPError lets the application port select a stable HTTP status without
// exposing root-private error types to the transport.
type HTTPError struct {
	Status  int
	Message string
}

func (err *HTTPError) Error() string {
	if err == nil {
		return ""
	}
	return err.Message
}

// NewHTTPError constructs a transport-classified application error.
func NewHTTPError(status int, message string) error {
	return &HTTPError{Status: status, Message: message}
}

// ---- takeover (client config takeover surface) ----

// TakeoverClient is one client template's projected state for the
// GET /api/takeover surface. Current/Expected carry the drift detail only
// when TakenOver && !DriftOK.
type TakeoverClient struct {
	Name         string `json:"name"`
	Family       string `json:"family"`
	Protocol     string `json:"protocol,omitempty"`
	Format       string `json:"format"`
	Source       string `json:"source"` // preset | user
	Description  string `json:"description,omitempty"`
	File         string `json:"file"`
	Installed    bool   `json:"installed"`
	TakenOver    bool   `json:"taken_over"`
	DriftOK      bool   `json:"drift_ok"`
	Current      string `json:"current,omitempty"`
	Expected     string `json:"expected,omitempty"`
	AutoSelected bool   `json:"auto_selected"`
	SplitChanges bool   `json:"split_changes,omitempty"`
	// HasMCP reports whether the template writes an MCP surface — the
	// takeover dialog offers the mcp scope checkbox only when it does.
	HasMCP bool `json:"has_mcp"`
}

// TakeoverSurface is the GET /api/takeover response. AutoSelected previews
// the variant the requested mode would write per family (multi-variant
// families only — single-variant families stay unmarked).
type TakeoverSurface struct {
	Clients      []TakeoverClient `json:"clients"`
	TemplatesDir string           `json:"templates_dir"`
	BackupDir    string           `json:"backup_dir"`
	// Models lists the exposed model names (route table keys) and MCP the
	// gateway server/route names — the takeover dialog's subset selections.
	Models []string `json:"models"`
	MCP    []string `json:"mcp"`
}

// TakeoverTemplateDoc is one template's raw YAML document (user override when
// present, else the embedded preset) for the template editor.
type TakeoverTemplateDoc struct {
	Name   string `json:"name"`
	Source string `json:"source"` // preset | user
	YAML   string `json:"yaml"`
	Path   string `json:"path,omitempty"` // user override file path
}

// TakeoverRunRequest is the POST /api/takeover (and preview) body: the
// client ("" = batch), protocol mode, model/mcp scope, and optional SUBSET
// selections (nil MCP/Models = everything the gateway exposes).
type TakeoverRunRequest struct {
	Client string   `json:"client"`
	Mode   string   `json:"mode"`
	Scope  string   `json:"scope"`
	MCP    []string `json:"mcp"`
	Models []string `json:"models"`
	// TemplateBody is preview-only (POST /api/takeover/preview with
	// template_body): renders this UNSAVED draft YAML instead of the disk
	// template — the template editor's live preview. The run endpoint
	// ignores it.
	TemplateBody string `json:"template_body,omitempty"`
}

// TakeoverApplied is one rewritten client in a TakeoverRunResult; Note is the
// protocol auto-selection rationale when one applied.
type TakeoverApplied struct {
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
}

// TakeoverRunResult is the POST /api/takeover response.
type TakeoverRunResult struct {
	Status   string            `json:"status"`
	Applied  []TakeoverApplied `json:"applied"`
	Skipped  []string          `json:"skipped"`
	Warnings []string          `json:"warnings"`
}

// TakeoverRestoreResult is the POST /api/takeover/restore response.
type TakeoverRestoreResult struct {
	Status   string   `json:"status"`
	Restored []string `json:"restored"`
	Skipped  []string `json:"skipped"`
	// Warnings carries the op-journal notices (an interrupted previous op,
	// or a journal that could not be written/cleared) — same rendering as
	// the takeover run warnings.
	Warnings []string `json:"warnings,omitempty"`
}

// TakeoverPreviewWrite is one client config file a takeover would write
// (POST /api/takeover/preview). Split mode may merge several variants into
// one file; Templates lists them in application order and Content is the
// final merged document — byte-identical to what the real run would leave.
type TakeoverPreviewWrite struct {
	Templates []string `json:"templates"`
	Notes     []string `json:"notes,omitempty"`
	File      string   `json:"file"`
	Exists    bool     `json:"exists"`
	Content   string   `json:"content"`
}

// TakeoverPreview is the POST /api/takeover/preview response: the dry-run
// rendering behind the Web takeover confirmation dialog.
type TakeoverPreview struct {
	Client string                 `json:"client"`
	Mode   string                 `json:"mode"`
	Writes []TakeoverPreviewWrite `json:"writes"`
}

// ---- diagnostics: replay / route test / catalog pull ----

// ReplayResult is the POST /api/replay response: one logged request re-sent
// to the proxy with a one-shot x-mp-force-provider pin (same semantics as
// `model-proxy replay <id> --to <provider>` — no global pin, no failover
// change). Status is the upstream
// exchange's HTTP status; Body carries the response (SSE streams included),
// capped at the replay body cap with Truncated marking the cut.
type ReplayResult struct {
	Status    int    `json:"status"`
	Body      string `json:"body"`
	Truncated bool   `json:"truncated,omitempty"`
	LatencyMs int64  `json:"latency_ms"`
}

// RouteTestTarget is one probed route target of a `test <model>` run.
type RouteTestTarget struct {
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	OK         bool   `json:"ok"`
	HTTPStatus int    `json:"http_status"`
	Reason     string `json:"reason,omitempty"`
	LatencyMs  int64  `json:"latency_ms"`
}

// RouteTestResult is the POST /api/routes/test response: one real upstream
// probe per route target of an exposed model, in scheduling (priority) order.
type RouteTestResult struct {
	Model   string            `json:"model"`
	Results []RouteTestTarget `json:"results"`
}

// ModelsCatalogPull is the POST /api/models/catalog/refresh response (the
// daemon twin of `model-proxy models pull`).
type ModelsCatalogPull struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
	ETag   string `json:"etag,omitempty"`
}

// RequestLogQueries is the read port over the request-log store consumed by
// the /api/requests and /api/sessions handlers. The production implementation
// is the tailing SQLite index (*requestlog.Indexer) with a directory-scan
// fallback inside admin; every method carries the exact semantics of the
// requestlog scan function of the same name (filter mapping, newest-first
// top-K, facets collected before the filter, detail including bodies).
// GuardAnnotations is the admin-only join extension: the decorated port
// correlates guard hits/LLM verdicts/unblocks onto request ids; the raw
// requestlog implementation returns nil (the request log knows nothing about
// guard state).
type RequestLogQueries interface {
	SummariesWithFacets(requestlog.Filter) ([]requestlog.Summary, requestlog.Facets, error)
	// Detail returns the full records for one request id. stream is a routing
	// hint from the caller's view: "mcp" reads the split MCP stream only
	// (an MCP id never lives in the requests index — the hint avoids the
	// slow index-miss fallback), "llm" reads the requests store, "" tries
	// the requests store first and falls through to the split stream.
	Detail(requestID, stream string) ([]requestlog.Record, error)
	// SessionSummaries aggregates per-session traffic over the request log.
	// The index path answers exactly — every retained record of a kept session
	// counts, matching the un-windowed /api/requests?session= drill-down; the
	// directory-scan fallback (index unavailable) keeps a bounded newest-N
	// window and can under-report sessions older than it. limit keeps the
	// most recently active sessions.
	SessionSummaries(limit int, costOf func(provider, model string, usage requestlog.Usage) float64) ([]requestlog.SessionSummary, error)
	// KeyUsage aggregates per-forward-key usage (LLM records, historical
	// shadow rows excluded); keyID "" = every key. Index-backed when
	// available, with a JSONL scan fallback otherwise.
	KeyUsage(filter requestlog.Filter, keyID string) ([]requestlog.KeyUsageEntry, error)
	GuardAnnotations(requestIDs []string) map[string][]requestlog.GuardMark
}

// ReadAPI is the complete read-only capability consumed by the Web transport.
type ReadAPI interface {
	Dashboard(time.Time) Dashboard
	LogFile() string
	RequestLogDirectory() string
	// RequestLogQueries returns the request-log query port; nil means the
	// request log is disabled and handlers answer their {enabled:false} shape.
	RequestLogQueries() RequestLogQueries
	Accounts() []ProviderAccounts
	// Tokens/Agents project the usage counters. from <= 0 && to <= 0 is the
	// all-time cumulative view (hot counters); any bound > 0 aggregates
	// persisted minute buckets with from <= minute <= to (the /api/tokens
	// time-range selector).
	Tokens(from, to int64) ([]TokenUsage, error)
	Agents(from, to int64) ([]AgentUsage, error)
	StatsSince() int64
	Stats(StatsQuery) ([]observestats.Bucket, error)
	AgentStats(AgentStatsQuery) ([]observestats.AgentBucket, error)
	Analytics(AnalyticsQuery) ([]observestats.AnalyticsBucket, error)
	// AnalyticsAgentNames lists the distinct agents with traffic in the
	// query's window (provider/model filtered; the agent filter itself is
	// ignored so the suggestion list keeps offering alternatives). Never nil.
	AnalyticsAgentNames(AnalyticsQuery) []string
	Pricing() PricingSnapshot
	Pins() []Pin
	Security(SecurityQuery) (SecurityResult, error)
	// SecurityExplain re-locates one audit record's hits inside the persisted
	// request body (on-demand, nothing persisted). kind must be secret or
	// path; names are the audit record's pattern/category names.
	SecurityExplain(requestID, kind string, names []string) (SecurityExplainResult, error)
	SecurityBlocks() []SecurityBlock
	// SecurityAllowed lists the operator content overrides (session-unblock
	// cascade; hash-keyed, never the bytes themselves).
	SecurityAllowed() []SecurityAllowed
	SecurityAdjudications() SecurityAdjudicationFeed
	ConfigDocument() (ConfigDocument, error)
	// ModelsDocument projects the startup protocol probe's per-provider model
	// capability matrix (internal/runtime/wirecap ModelStore snapshot).
	ModelsDocument() ModelsDocument
	// Presets lists the provider preset catalog (internal/presets) for the
	// web Add-Provider wizard.
	Presets() []presets.Preset
	// MCPSurface projects the MCP gateway (config mcp:/mcp_routes: plus live
	// session gauges) for the /api/mcp read endpoint.
	MCPSurface() MCPSurface
	// MCPAnalytics projects persisted MCP usage buckets for the
	// /api/mcp/analytics endpoint. A nil or disabled stats store returns an
	// empty result (no series) and no error; a query error is returned as-is.
	MCPAnalytics(MCPAnalyticsQuery) (MCPAnalyticsResult, error)
	// TakeoverSurface projects the takeover template/client state (takeover
	// status + drift probe per client) for the /api/takeover read endpoint.
	// mode selects which per-family variant the auto_selected marker previews
	// ("" = unified); unknown modes are a 400-class error.
	TakeoverSurface(mode string) (TakeoverSurface, error)
	// PreviewTakeover dry-renders what POST /api/takeover would write for the
	// request (same resolution path) WITHOUT touching any real file;
	// semantics and error classes mirror the run command.
	// managedOnly=false renders the merged final document over a private
	// copy of the real client file; true renders only the template's own
	// entries (the template editor view). scope: ""|"model"|"mcp".
	PreviewTakeover(req TakeoverRunRequest, managedOnly bool) (TakeoverPreview, error)
	// TakeoverTemplate returns one template's raw YAML document — the user
	// override when present, else the embedded preset (404 when neither).
	TakeoverTemplate(name string) (TakeoverTemplateDoc, error)
}

// MCPStatsSinceReader is the optional MCP-aware companion of ReadAPI's
// StatsSince: it reports the oldest persisted bucket minute across ALL stats
// tables — the LLM pair (minute_buckets, agent_buckets) that StatsSince
// covers PLUS the MCP pair (mcp_buckets, mcp_tool_buckets). All-time
// (from=0) windows on MCP surfaces must anchor on it: MCP usage can predate
// the first LLM bucket, and clamping to the LLM-only StatsSince silently
// drops that older MCP history (docs/web-api.md /api/mcp/analytics). The
// production reads chain implements it (the web_adapter composition wraps
// the admin service, whose ports are frozen at the LLM-only StatsSince); a
// reads port without it keeps the StatsSince clamp.
type MCPStatsSinceReader interface {
	MCPStatsSince() int64
}

// CommandAPI is the complete mutation/active-probe capability consumed by the
// Web transport.
// APIKey is one forward key in the management view. The token itself never
// appears here: ID is sha256(token)[:8] and Prefix is a display-safe head.
type APIKey struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Prefix      string `json:"prefix"`
	CreatedAt   string `json:"created_at,omitempty"`
	LastUsedMs  int64  `json:"last_used_ms,omitempty"`
	Requests24h int64  `json:"requests_24h"`
}

// APIKeyCreated is the create response: the FULL token appears exactly once,
// here — never in listings.
type APIKeyCreated struct {
	APIKey
	Token string `json:"token"`
}

// KeysResult is the GET /api/keys response: Enabled=false means auth is off
// (loopback deployment) and the page shows its empty state instead of a list.
type KeysResult struct {
	Enabled bool     `json:"enabled"`
	Keys    []APIKey `json:"keys"`
}

type CommandAPI interface {
	// APIKeys lists the forward keys with usage enrichment (last use and
	// 24h request count from the request-log index). Enabled=false (the
	// KeysResult shape) covers loopback deployments with no api_keys_file.
	APIKeys() (KeysResult, error)
	// CreateAPIKey mints a new forward key with the given label and appends
	// it to the configured api_keys file.
	CreateAPIKey(label string) (APIKeyCreated, error)
	// SetAPIKeyLabel changes one forward key's label (metadata only — the
	// token, its sha256 id and all usage attribution stay untouched; the
	// serving gate never reads labels). An empty label clears it (back to
	// the unlabeled display).
	SetAPIKeyLabel(id, label string) error
	// RevokeAPIKey removes the key whose sha256 id matches; the file edit
	// takes effect on the serving gate within its TTL (10s).
	RevokeAPIKey(id string) error
	// APIKeyUsage aggregates one key's model call volume over the window.
	APIKeyUsage(id string, from, to time.Time) ([]requestlog.KeyUsageEntry, error)
	ResetStats() error
	RefreshQuota(provider string) bool
	// QuotaProviderKnown tells an unknown quota key (404) apart from a failed
	// sync that kept the last-known-good snapshot (502).
	QuotaProviderKnown(provider string) bool
	ResetHealth(provider string) ([]string, int, error)
	// FreezeHealth marks one provider as operator-frozen until ResetHealth;
	// unlike ResetHealth it always requires an explicit provider (no
	// freeze-all). Persist-then-return semantics mirror ResetHealth (the
	// error means the in-memory freeze is live but durable state is stale).
	FreezeHealth(provider string) ([]string, error)
	// SetModelDisabled toggles the operator disabled-model override for one
	// (provider, model): disabled targets are excluded from scheduling and
	// from the exposed /v1/models list (persisted in disabled_models.json —
	// survives reloads, restarts and model refreshes, unlike pins).
	// Validation is fail-closed: an unknown provider or a model the provider
	// does not serve is a client error. The error may also be a persist
	// failure AFTER the in-memory toggle applied (same persist-then-return
	// semantics as FreezeHealth).
	SetModelDisabled(provider, model string, disabled bool) error
	SetPin(route, provider string, ttl time.Duration) (Pin, bool)
	ClearPin(route string) bool
	// SecurityUnblock removes one persisted guard-adjudication session block.
	SecurityUnblock(sessionID string) error
	// SecurityDisallow revokes one content override — the content returns to
	// fresh adjudication on its next occurrence.
	SecurityDisallow(hash string) error
	SaveConfig([]byte) error
	// ValidateConfig lints candidate config bytes without persisting anything;
	// an empty result means valid.
	ValidateConfig([]byte) []ValidationIssue
	EditConfig(EditRequest) error
	AddAccount(context.Context, string, AccountInput) (MutationResult, error)
	ProbeAccount(context.Context, string, string) (ProbeResult, error)
	RemoveAccount(string, string) (MutationResult, error)
	// RenameAccount changes an account's display label (metadata only — no
	// credential, key or reload semantics). OAuth providers (aqp/codex) reject
	// the rename (their label is the SSO email).
	RenameAccount(string, string, string) (MutationResult, error)
	// BeginLogin starts the async aqp/codex login. accountID, when non-empty,
	// is a TARGETED re-login of that pooled account: the completed flow must
	// authorize the same upstream identity (an empty string = plain add).
	BeginLogin(context.Context, string, string) (LoginStart, error)
	// AddPreset merges a preset's template provider block into the live
	// config (fail-closed on validation) and hot-reloads; warnings are the
	// implicit-routing ambiguity model names for the UI to surface, and a
	// failed reload is reported separately as reloadWarning (the merged
	// block is already persisted). Credentials are added afterwards through
	// AddAccount/BeginLogin as usual.
	AddPreset(name string) (warnings []string, reloadWarning string, err error)
	// AddProvider is the Accounts-page Add Provider form: a preset template
	// or a static definition persisted into the provider.json store (the
	// yaml providers: section is absorbed by the same mutation), followed by
	// an optional token routed into the account store. The token never
	// reaches provider.json and never comes back in the result.
	AddProvider(ctx context.Context, request ProviderAddRequest) (ProviderAddResult, error)
	// DeleteProvider removes a provider with zero accounts from the
	// provider.json store, strips it from every explicit route (a route left
	// empty is removed) and hot-reloads (404 unknown, 409 when accounts
	// remain); Warning carries an applied-with-warning reload.
	DeleteProvider(ctx context.Context, name string) (ProviderDeleteResult, error)
	// PreviewProviderModels fetches the upstream /models list for the Add
	// Provider form's transient fields WITHOUT persisting anything — no
	// provider is created, nothing reloads.
	PreviewProviderModels(ctx context.Context, request ProviderModelsPreviewRequest) ([]string, error)
	// RefreshModels is the legacy synchronous form of `model-proxy models
	// refresh <provider>`: fetch the provider's live model list, probe every
	// candidate with the 3-protocol matrix, overwrite the provider's models in
	// the store with the kept subset, hot-reload, and replace the cached
	// verdicts with the fresh matrix. It keeps no upstream ledger and has no
	// force/pending handling; production serves POST /api/models/refresh
	// through ModelsRefreshPrepareAPI (the asynchronous job) instead. Its
	// safety net mirrors the CLI's: a fetch/probe outage never wipes models:,
	// the list is written unvalidated with a warning instead.
	RefreshModels(ctx context.Context, provider string) (ModelsRefreshResult, error)
	// ProbeMCP runs the MCP handshake (initialize + tools/list) against one
	// mcp: server through its configured credentials — the daemon twin of
	// `model-proxy mcp test <name>`. A route name aggregates the route's
	// enabled member servers through the gateway's canonical merge (the Web
	// Routes detail view); the CLI twin stays member-only.
	ProbeMCP(ctx context.Context, name string) (MCPProbeResult, error)
	// RunTakeover is the daemon twin of `model-proxy takeover [client]
	// [--mode]` (client "" / "all" = batch; mode "" = unified — the Web has
	// no interactive prompt). Backup/rewrite semantics are the CLI's.
	RunTakeover(req TakeoverRunRequest) (TakeoverRunResult, error)
	// RestoreTakeover is the daemon twin of `model-proxy restore [client]`.
	RestoreTakeover(client string) (TakeoverRestoreResult, error)
	// SaveTakeoverTemplate validates and writes a user takeover template
	// (<templatesDir>/<name>.yaml), fail-closed: the candidate must parse and
	// keep the merged template set (presets + user overrides) loadable.
	SaveTakeoverTemplate(name string, yaml []byte) error
	// DeleteTakeoverTemplate removes a user takeover template; deleting a
	// built-in preset (no user override on disk) is rejected.
	DeleteTakeoverTemplate(name string) error
	// Replay re-sends one logged request to the proxy's own forward endpoint
	// with a one-shot force-provider pin (the daemon twin of
	// `model-proxy replay <id> --to <provider>`). The upstream exchange
	// completes for any status — ReplayResult carries it; errors are only
	// "cannot replay" conditions (no record, shadow record, truncated
	// capture, unknown provider, network failure).
	Replay(ctx context.Context, id, provider string) (ReplayResult, error)
	// TestRoute probes every route target of one exposed model with a real
	// minimal upstream request (the daemon twin of `model-proxy test
	// <model>`), in scheduling (priority) order.
	TestRoute(ctx context.Context, model string) (RouteTestResult, error)
	// PullModelsCatalog force-refreshes the models.dev metadata cache (the
	// daemon twin of `model-proxy models pull`). The refreshed cache is picked
	// up by the next reload/takeover; the runtime is not reloaded here.
	PullModelsCatalog(ctx context.Context) (ModelsCatalogPull, error)
}

// MCPProbeResult is one mcp: server (or aggregated route) handshake outcome
// (the /api/mcp/test response). OK=false carries Error; `tools` is the plain
// name list, while `tool_details` pairs each name with its description (no
// schemas, no credentials anywhere). Route probes set Route and report the
// aggregated canonical surface: ServerName is the route name,
// TargetsProbed/TargetsTotal count the enabled members that answered.
type MCPProbeResult struct {
	OK            bool            `json:"ok"`
	Error         string          `json:"error,omitempty"`
	Route         bool            `json:"route,omitempty"`
	ServerName    string          `json:"server_name,omitempty"`
	ServerVersion string          `json:"server_version,omitempty"`
	Protocol      string          `json:"protocol,omitempty"`
	Sessionful    bool            `json:"sessionful,omitempty"`
	Stdio         bool            `json:"stdio,omitempty"`
	TargetsProbed int             `json:"targets_probed,omitempty"`
	TargetsTotal  int             `json:"targets_total,omitempty"`
	Tools         []string        `json:"tools,omitempty"`
	ToolDetails   []MCPToolDetail `json:"tool_details,omitempty"`
	LatencyMs     int64           `json:"latency_ms"`
}

// MCPToolDetail is one tools/list entry projected for the Web UI: name +
// description only.
type MCPToolDetail struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// RequirePorts validates that both application ports are present. It is
// exported so the transport package can fail fast during construction.
func RequirePorts(reads ReadAPI, commands CommandAPI) error {
	if reads == nil {
		return fmt.Errorf("appapi ReadAPI is nil")
	}
	if commands == nil {
		return fmt.Errorf("appapi CommandAPI is nil")
	}
	return nil
}
