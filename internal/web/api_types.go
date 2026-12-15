// Package web owns the embedded admin UI, HTTP routing, JSON presentation,
// login-session transport, and the admin application service (AdminService).
//
// Runtime state and mutations enter through Ports so this package never imports
// the composition root.
package web

import (
	"context"
	"encoding/json"
	"time"

	"model-proxy/internal/catalog"
	"model-proxy/internal/observe/requestlog"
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
// catalog.PriceAliasKey(provider, upstreamModel) → exposed alias name, so a
// metered upstream name with no catalog entry (kimi-code's "k3") falls back
// to its exposed name's price ("kimi-k3").
type PricingSnapshot struct {
	Catalog   *catalog.PriceCatalog
	Overrides map[string]catalog.PriceOverride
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
// distinguishable from an explicit value.
// Everything not represented here stays YAML-only.
type ConfigSettings struct {
	LogLevel   string           `json:"log_level"`
	LogFile    string           `json:"log_file"`
	Scheduling ConfigScheduling `json:"scheduling"`
	RequestLog ConfigRequestLog `json:"request_log"`
	Stats      ConfigStats      `json:"stats"`
}

// ConfigScheduling mirrors scheduling.* — every field defaults in code, so an
// empty string / nil pointer means "use the default".
type ConfigScheduling struct {
	CircuitThreshold  *int   `json:"circuit_threshold"`
	CircuitCooldown   string `json:"circuit_cooldown"`
	CircuitPersist    string `json:"circuit_persist"`
	RateLimitBackoff  string `json:"rate_limit_backoff"`
	QuotaCooldown     string `json:"quota_cooldown"`
	ModelLockout      string `json:"model_lockout"`
	RetryWait         string `json:"retry_wait"`
	UpstreamTimeout   string `json:"upstream_timeout"`
	StickyDwell       string `json:"sticky_dwell"`
	LoadBalanceDwell  string `json:"load_balance_dwell"`
	QuotaPollInterval string `json:"quota_poll_interval"`
	QuotaSwitchMargin *int   `json:"quota_switch_margin"`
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

// TakeoverClient is one built-in client's projected state for GET /api/takeover.
// Current/Expected carry the drift detail only when TakenOver && !DriftOK.
type TakeoverClient struct {
	Name        string `json:"name"`
	Protocol    string `json:"protocol,omitempty"`
	Format      string `json:"format"`
	Description string `json:"description,omitempty"`
	File        string `json:"file"`
	Installed   bool   `json:"installed"`
	TakenOver   bool   `json:"taken_over"`
	DriftOK     bool   `json:"drift_ok"`
	Current     string `json:"current,omitempty"`
	Expected    string `json:"expected,omitempty"`
	HasMCP      bool   `json:"has_mcp"`
}

// TakeoverSurface is the GET /api/takeover response.
type TakeoverSurface struct {
	Clients   []TakeoverClient `json:"clients"`
	BackupDir string           `json:"backup_dir"`
	Models    []string         `json:"models"`
	MCP       []string         `json:"mcp"`
}

// TakeoverRunRequest is the POST /api/takeover (and preview) body: the client
// (""/"all" = batch), model/mcp scope, and optional subset selections.
type TakeoverRunRequest struct {
	Client string   `json:"client"`
	Scope  string   `json:"scope"`
	MCP    []string `json:"mcp"`
	Models []string `json:"models"`
}

// TakeoverApplied is one rewritten client in a TakeoverRunResult.
type TakeoverApplied struct {
	Name string `json:"name"`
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
	Warnings []string `json:"warnings,omitempty"`
}

// TakeoverPreviewWrite is one client config file a takeover would write
// (POST /api/takeover/preview).
type TakeoverPreviewWrite struct {
	Client  string   `json:"client"`
	Format  string   `json:"format"`
	Notes   []string `json:"notes,omitempty"`
	File    string   `json:"file"`
	Exists  bool     `json:"exists"`
	Content string   `json:"content"`
}

// TakeoverPreview is the POST /api/takeover/preview response.
type TakeoverPreview struct {
	Client string                 `json:"client"`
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

// RouteTestTarget is one route target of a `test <model>` run: a real probe
// (ok/status/latency), or — when the operator disabled the target — a skipped
// row: no request was sent, ok is false and reason says why.
type RouteTestTarget struct {
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	OK         bool   `json:"ok"`
	HTTPStatus int    `json:"http_status"`
	Reason     string `json:"reason,omitempty"`
	LatencyMs  int64  `json:"latency_ms"`
	Skipped    bool   `json:"skipped,omitempty"`
}

// RouteTestResult is the POST /api/routes/test response: one row per route
// target of an exposed model, in scheduling (priority) order — a real upstream
// probe, or a skipped row for an operator-disabled target.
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
}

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
