package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"model-proxy/internal/catalog"
	"model-proxy/internal/upstreamproxy"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen   string `yaml:"listen"`
	LogLevel string `yaml:"log_level"`
	LogFile  string `yaml:"log_file"`
	// LogRotateMaxSize caps the serve log's size before copy+truncate
	// rotation (startup-only, like log_level); 0 disables rotation. Absent
	// keys default to DefaultLogRotateMaxSize — rawConfig's pointer field
	// distinguishes "unset" from an explicit 0.
	LogRotateMaxSize int64 `yaml:"-"`
	// LogRotateKeep is how many rotated serve-log archives to retain; an
	// absent key defaults to DefaultLogRotateKeep at parse time.
	LogRotateKeep int                      `yaml:"-"`
	Providers     map[string]Provider      `yaml:"providers"`
	Routes        map[string][]RouteTarget `yaml:"-"`
	// IgnoredProviders names the stored providers (name → provider_id) left
	// out because their provider_id was removed from this build
	// (LoadEffectiveConfigFrom; see IgnoredProviderWarnings).
	IgnoredProviders map[string]string `yaml:"-"`
	// RouteStrategies holds per-route scheduling strategies declared inline
	// in the routes: block (the map form `{strategy: <name>, targets: [...]}`),
	// keyed by exposed route name. Absent entry = RouteStrategyQuota (the
	// default quota-aware ranking). Populated by LoadConfigFromBytes from the
	// same routes: block — never parsed from a separate YAML key, so a
	// strategy can never reference a route that does not carry its targets.
	RouteStrategies map[string]string `yaml:"-"`
	// Proxy is the global upstream proxy default (http/https/socks5 URL, or
	// "off" to force direct). Empty = automatic chain: environment variables
	// (HTTPS_PROXY/HTTP_PROXY/NO_PROXY) → OS system proxy → direct. A
	// provider's proxy_url overrides it for that provider's forwarded traffic.
	Proxy      string                 `yaml:"proxy"`
	Scheduling Scheduling             `yaml:"scheduling"`
	Web        WebConfig              `yaml:"web"`
	Stats      StatsConfig            `yaml:"stats"`
	RequestLog RequestLogConfig       `yaml:"request_log"`
	Pricing    PricingConfig          `yaml:"pricing"`
	Prices     map[string]PriceConfig `yaml:"prices"`
	// MCP declares remote MCP (Model Context Protocol) backends exposed by
	// the gateway at /mcp/<name>: provider-backed servers reuse the
	// provider's credential pool, `auth: none` servers are anonymous public
	// endpoints. Empty/missing = the /mcp/ surface is off. See
	// docs/architecture/mcp.md.
	MCP map[string]MCPServer `yaml:"mcp"`
	// MCPRoutes declares aggregated MCP routes (mcp_routes:): one canonical
	// tool surface over several mcp: servers with tools/call failover. Shares
	// the /mcp/<name> namespace with MCP (collisions are a validation error).
	MCPRoutes map[string]MCPRoute `yaml:"mcp_routes"`
	// MaxRequestBodyBytes caps the accepted inbound request body; larger
	// bodies are rejected with 413 before any routing work, bounding per-
	// request memory (the body is fully buffered for routing/conversion).
	MaxRequestBodyBytes int64 `yaml:"max_request_body_bytes"`
	// Credentials selects where credential secret VALUES live: "file"
	// (default — pools keep secrets inline in the 0600 pool JSON) or
	// "keychain" (pool secret values go to the OS keychain per entry via
	// internal/accounts and the pool file keeps metadata only; oversized OAuth
	// blobs fall back inline). Keychain mode is fail-closed: an unreachable
	// backend errors instead of silently serving plaintext files. Switching
	// keychain→file restores pool secrets from the keychain per entry (partial
	// restore keeps metadata and asks for re-login of missing accounts).
	Credentials string `yaml:"credentials"`
	// Conversion tunes protocol-conversion behavior.
	Conversion ConversionConfig `yaml:"conversion"`
}

// ConversionConfig configures protocol conversion. strict_lossy (default
// false) refuses lossy-but-degradable request conversions — the target is
// skipped exactly like a capability-scanner verdict, and a route with no
// non-lossy target answers 400 instead of silently degrading content.
type ConversionConfig struct {
	StrictLossy bool `yaml:"strict_lossy"`
}

// StrictLossyValue reports whether strict-lossy mode is enabled.
func (c ConversionConfig) StrictLossyValue() bool { return c.StrictLossy }

// MaxRequestBodyBytesValue returns the inbound request-body cap in bytes,
// defaulting to 64 MiB (aligned with the upstream response read cap). Values
// <= 0 fall back to the default.
func (c Config) MaxRequestBodyBytesValue() int64 {
	if c.MaxRequestBodyBytes > 0 {
		return c.MaxRequestBodyBytes
	}
	return 64 << 20
}

// CredentialsMode returns the apikey-pool storage backend: "file" when unset
// (the default) or the configured value lowercased. validate restricts the
// field to the closed set file|keychain.
func (c Config) CredentialsMode() string {
	mode := strings.ToLower(strings.TrimSpace(c.Credentials))
	if mode == "" {
		return "file"
	}
	return mode
}

// LogDir returns the root directory that holds all rotating JSONL logs.
func LogDir(home string) string {
	return filepath.Join(home, ".model-proxy", "log")
}

// WebAuthConfig configures the optional S2 auth layer. Both surfaces stay
// UNauthenticated when unset (the loopback-trust default). Setting a file
// enables constant-time bearer auth for that surface; `serve validate`
// REQUIRES both files before a non-loopback listen is accepted.
type WebAuthConfig struct {
	AdminTokenFile string `yaml:"admin_token_file"`
	APIKeysFile    string `yaml:"api_keys_file"`
}

// WebConfig toggles the admin UI (/ui + /api). Defaults to enabled.
type WebConfig struct {
	Enabled bool          `yaml:"enabled"`
	Auth    WebAuthConfig `yaml:"auth"`
}

// StatsConfig configures SQLite-backed call-statistics persistence (per
// provider x model x minute buckets). Defaults: db_path ~/.model-proxy/stats.db,
// retention 720h (30 days); retention 0 keeps history forever.
type StatsConfig struct {
	DBPath    string `yaml:"db_path"`
	Retention string `yaml:"retention"`
}

// ResolvedDBPath returns the SQLite stats DB path, defaulting to
// ~/.model-proxy/stats.db.
func (s StatsConfig) ResolvedDBPath() string {
	if s.DBPath != "" {
		return ExpandPath(s.DBPath)
	}
	return filepath.Join(homeDir(), ".model-proxy", "stats.db")
}

// RetentionDuration returns the bucket retention duration, defaulting to 30 days.
// 0 or "0" keeps history forever.
func (s StatsConfig) RetentionDuration() time.Duration {
	if s.Retention == "" {
		return 720 * time.Hour
	}
	if d, err := time.ParseDuration(s.Retention); err == nil {
		return d
	}
	return 720 * time.Hour
}

// PricingConfig configures the analytics equivalent-cost pricing source
// (OpenRouter catalog, cached). Defaults: enabled, 24h TTL, the OpenRouter
// endpoint. enabled=false → no fetch; cost shows n/a everywhere.
type PricingConfig struct {
	Enabled   bool   `yaml:"enabled"`
	TTL       string `yaml:"ttl"`
	SourceURL string `yaml:"source_url"`
}

// IsEnabled reports whether catalog pricing is enabled.
func (p PricingConfig) IsEnabled() bool { return p.Enabled }

// TTLDuration returns the catalog cache TTL, defaulting to 24h. A TTL that
// parses to zero or less means the default too — the rule catalog.EnsureFreshPricing
// applies — never "always stale": the request path decides freshness with
// this value, and a non-positive one would judge every refresh it starts
// stale on arrival and start another after each backoff.
func (p PricingConfig) TTLDuration() time.Duration {
	if p.TTL == "" {
		return catalog.DefaultTTL
	}
	if d, err := time.ParseDuration(p.TTL); err == nil && d > 0 {
		return d
	}
	return catalog.DefaultTTL
}

// ResolvedSourceURL returns the pricing endpoint. Precedence: config `source_url` >
// MP_PRICING_URL env (mirrors MP_MODELSDEV_URL) > OpenRouter default.
func (p PricingConfig) ResolvedSourceURL() string {
	if p.SourceURL != "" {
		return p.SourceURL
	}
	return pricingEndpoint() // MP_PRICING_URL env, else OpenRouter default
}

// pricingEndpoint returns the catalog endpoint, overridable via MP_PRICING_URL.
func pricingEndpoint() string {
	if value := os.Getenv("MP_PRICING_URL"); value != "" {
		return value
	}
	return catalog.DefaultPricingEndpoint
}

// PriceConfig is a per-model price override in USD per MILLION tokens (human
// units); converted to USD/token at lookup (÷ 1e6). cache_read/cache_write
// default to 0.
type PriceConfig struct {
	Input      float64 `yaml:"input"`
	Output     float64 `yaml:"output"`
	CacheRead  float64 `yaml:"cache_read"`
	CacheWrite float64 `yaml:"cache_write"`
}

// RequestLogConfig configures per-request access logging: the full request +
// response bodies of each committed upstream call are written as JSONL lines to
// a rotating file under dir for offline analysis (prompt replay, failure
// debugging, agent behavior). Defaults to DISABLED (zero hot-path overhead).
// Changing enabled requires a restart (reload does not rebuild the logger).
//
// Rotation: a file is closed (and renamed requests-<start>--<end>.log) when the
// next line would exceed max_file_size (default 1 GiB) OR the calendar day
// changes since the file was opened - so even a quiet day yields at most one
// file per day. max_body_bytes (default 5 MiB) caps each captured body, marking
// truncation past it to bound memory. retention (default 720h = 30 days; "0" =
// keep forever) controls a periodic sweep that deletes rotated files older
// than the window; the active file is never deleted.
//
// mcp_split (default false) routes MCP gateway records (kind="mcp") to their
// own stream: mcp-YYYYMMDD.log files under mcp_dir (default
// ~/.model-proxy/log/mcp) sharing this block's size/body/retention/hot_retention
// policy (the split stream is zstd-archived past the hot window too).
// The requests- stream and its SQLite index go back to LLM-only traffic;
// /api/requests?kind=mcp reads the split stream via directory scan. Like the
// rest of the block, changing it requires a restart.
type RequestLogConfig struct {
	Enabled      bool   `yaml:"enabled"`
	Dir          string `yaml:"dir"`
	MaxFileSize  int64  `yaml:"max_file_size"`
	MaxBodyBytes int    `yaml:"max_body_bytes"`
	Retention    string `yaml:"retention"`
	// HotRetention is the hot window after which rotated files are
	// zstd-archived (requests-*.log.zst, offline-only: indexed queries and
	// the Requests page cover hot files only; decompress with
	// `zstd -d < file.zst | jq`). Default "168h" (7 days); "0" keeps every
	// file plain for its whole retention. Must be < retention (or retention
	// "0" = keep forever); restart-only like the rest of the block.
	HotRetention string `yaml:"hot_retention"`
	// MCPSplit moves kind="mcp" records to a dedicated mcp- stream under
	// MCPDir instead of mixing them into the requests- files.
	MCPSplit bool   `yaml:"mcp_split"`
	MCPDir   string `yaml:"mcp_dir"`
	// SessionHeaders is the ordered allowlist of client request headers whose
	// first non-empty value becomes the request's session id (request-log
	// `session_id` and live /api/events `session_id`). Defaults to
	// DefaultSessionHeaders.
	SessionHeaders []string `yaml:"session_headers"`
	// DiskGuard bounds this block's streams' disk usage; see DiskGuardConfig.
	// Defaults to the armed built-ins (rawConfig presets them like the guard
	// bools, so an absent block guards while `enabled: false` opts out).
	DiskGuard DiskGuardConfig `yaml:"disk_guard"`
	// AggregateStreams stores a completed 2xx SSE answer as its aggregated
	// JSON response (flagged response_aggregated) instead of the raw stream —
	// a streamed answer is ~100 bytes of chunk envelope per output token.
	// Truncated, non-2xx, unterminated or in-stream-error streams keep the
	// raw bytes. Restart-only like the rest of the block. Default off.
	AggregateStreams bool `yaml:"aggregate_streams"`
}

// DiskGuardConfig arms the request-log disk-space guard: when the volume
// holding a stream's directory drops below MinFreeBytes free bytes or its
// used share reaches MaxUsedPercent, the hourly sweep deletes that stream's
// rotated files oldest-first until the condition clears. The active file and
// index.db are never deleted; the trailing index drops vanished files on its
// next reconcile (the prune contract). A condition <= 0 disarms that
// condition; Enabled false disarms the guard.
type DiskGuardConfig struct {
	Enabled        bool  `yaml:"enabled"`
	MinFreeBytes   int64 `yaml:"min_free_bytes"`
	MaxUsedPercent int   `yaml:"max_used_percent"`
}

// Built-in disk-guard defaults: a 50GiB free floor and a 95% usage ceiling.
// A burst logging day (~95GiB observed on 2026-11-12) outruns any age window;
// the floor is what keeps the volume alive.
const (
	DefaultDiskGuardMinFreeBytes   = 50 << 30
	DefaultDiskGuardMaxUsedPercent = 95
)

// Built-in serve.log rotation defaults: rotate at 128MiB, keep 4 archives.
const (
	DefaultLogRotateMaxSize = 128 << 20
	DefaultLogRotateKeep    = 4
)

// GuardArmed reports whether the disk guard should run for a stream.
func (d DiskGuardConfig) GuardArmed() bool {
	return d.Enabled && (d.MinFreeBytes > 0 || d.MaxUsedPercent > 0)
}

// DefaultSessionHeaders is the built-in session-header allowlist, tried in
// order (first non-empty wins). Coding agents disagree on the header: Claude
// Code sends x-claude-code-session-id, pi (anthropic/openai-completions when
// compat.sendSessionAffinityHeaders is on) and OpenCode send x-session-affinity
// (+ x-session-id), OpenCode's own provider sends x-opencode-session.
// x-client-request-id is deliberately excluded: pi reuses it as its session id
// but other clients use it per request.
var DefaultSessionHeaders = []string{
	"x-claude-code-session-id",
	"x-session-affinity",
	"x-session-id",
	"x-opencode-session",
}

// ResolvedSessionHeaders returns the configured session-header allowlist or the
// built-in default when unset.
func (r RequestLogConfig) ResolvedSessionHeaders() []string {
	if len(r.SessionHeaders) > 0 {
		return r.SessionHeaders
	}
	return DefaultSessionHeaders
}

// ResolvedDir returns the request-log directory, defaulting to
// ~/.model-proxy/log/requests.
func (r RequestLogConfig) ResolvedDir() string {
	if r.Dir != "" {
		return ExpandPath(r.Dir)
	}
	return filepath.Join(LogDir(homeDir()), "requests")
}

// ResolvedMCPDir returns the split MCP stream's directory, defaulting to
// ~/.model-proxy/log/mcp (sibling of the requests/security streams).
func (r RequestLogConfig) ResolvedMCPDir() string {
	if r.MCPDir != "" {
		return ExpandPath(r.MCPDir)
	}
	return filepath.Join(LogDir(homeDir()), "mcp")
}

// MaxFileSizeBytes returns the per-file rotation cap in bytes, defaulting to 1 GiB.
// Values <= 0 fall back to the default.
func (r RequestLogConfig) MaxFileSizeBytes() int64 {
	if r.MaxFileSize > 0 {
		return r.MaxFileSize
	}
	return 1 << 30 // 1 GiB
}

// MaxBodyBytesValue returns the per-body capture cap in bytes, defaulting to 5 MiB.
// Values <= 0 fall back to the default.
func (r RequestLogConfig) MaxBodyBytesValue() int {
	if r.MaxBodyBytes > 0 {
		return r.MaxBodyBytes
	}
	return 5 * 1024 * 1024
}

// RetentionDuration returns the rotated-file retention duration, defaulting to 30 days.
// "0" or a zero duration means keep forever (no sweep).
func (r RequestLogConfig) RetentionDuration() time.Duration {
	if r.Retention == "" {
		return 720 * time.Hour
	}
	if d, err := time.ParseDuration(r.Retention); err == nil {
		return d
	}
	return 720 * time.Hour
}

// HotRetentionDuration returns the hot window after which rotated files are
// zstd-archived, defaulting to 7 days. "0" or a zero duration keeps every
// file plain for its whole retention (archiving disabled).
func (r RequestLogConfig) HotRetentionDuration() time.Duration {
	if r.HotRetention == "" {
		return 168 * time.Hour
	}
	if d, err := time.ParseDuration(r.HotRetention); err == nil {
		return d
	}
	return 168 * time.Hour
}

// Scheduling configures failover health (circuit breaker, rate-limit skip) and
// sticky routing. Durations are parsed from strings (e.g. "10m", "60s") via
// time.ParseDuration; unset/invalid values fall back to the defaults shown below.
type Scheduling struct {
	CircuitThreshold  int    `yaml:"circuit_threshold"`   // consecutive failures → open circuit (default 3)
	CircuitCooldown   string `yaml:"circuit_cooldown"`    // circuit open duration, then half-open 1 probe (default 10m)
	CircuitPersist    string `yaml:"circuit_persist"`     // consecutive failures must ALSO span at least this long before the circuit opens — external-network noise tolerance: one event that kills N in-flight connections must not read as N independent provider deaths (default 6s; "0" = open on threshold alone)
	RateLimitBackoff  string `yaml:"rate_limit_backoff"`  // 429 with no Retry-After/hint, transient class: skip this long, then probe (default 60s)
	QuotaCooldown     string `yaml:"quota_cooldown"`      // 429 classified quota-exhausted with no reset hint: skip this long (default 1h; daily class locks to midnight)
	ModelLockout      string `yaml:"model_lockout"`       // model-level failure (404 / model-denied / empty 200): lock (provider,model) this long (default 10m)
	RetryWait         string `yaml:"retry_wait"`          // all targets cooling down: wait ≤ this for the earliest expiry and retry (≤2×) instead of an immediate error; a slot wait parks ≤ this at a time and ≤2× in total per request (default 10s; "0" disables)
	UpstreamTimeout   string `yaml:"upstream_timeout"`    // per-upstream-request timeout (default 1800s)
	StreamKeepalive   string `yaml:"stream_keepalive"`    // SSE comment heartbeat into client-facing streams after this much upstream silence (default 15s; "0" disables)
	StickyDwell       string `yaml:"sticky_dwell"`        // idle time since the session's last response ended before a parked session binding is re-evaluated (default 1m)
	LoadBalanceDwell  string `yaml:"load_balance_dwell"`  // load_balance routes: idle time a session keeps its rotation slot before re-rotating (default 30m)
	QuotaPollInterval string `yaml:"quota_poll_interval"` // background poll cadence (default 5m)
	QuotaSwitchMargin int    `yaml:"quota_switch_margin"` // switch if another plan provider's effective remaining beats current by ≥ this many pct points (default 15)
}

func (s Scheduling) Threshold() int {
	if s.CircuitThreshold > 0 {
		return s.CircuitThreshold
	}
	return 3
}
func parseDurationOrDefault(raw string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(raw); err == nil {
		return d
	}
	return def
}

func (s Scheduling) Cooldown() time.Duration {
	return parseDurationOrDefault(s.CircuitCooldown, 10*time.Minute)
}
func (s Scheduling) Persist() time.Duration {
	return parseDurationOrDefault(s.CircuitPersist, 6*time.Second)
}
func (s Scheduling) RateBackoff() time.Duration {
	return parseDurationOrDefault(s.RateLimitBackoff, 60*time.Second)
}
func (s Scheduling) QuotaCooldownDuration() time.Duration {
	return parseDurationOrDefault(s.QuotaCooldown, time.Hour)
}
func (s Scheduling) ModelLockoutDuration() time.Duration {
	return parseDurationOrDefault(s.ModelLockout, 10*time.Minute)
}
func (s Scheduling) RetryWaitDuration() time.Duration {
	return parseDurationOrDefault(s.RetryWait, 10*time.Second)
} // "0" disables the cooldown wait-retry
func (s Scheduling) Timeout() time.Duration {
	return parseDurationOrDefault(s.UpstreamTimeout, 1800*time.Second)
}
func (s Scheduling) Keepalive() time.Duration {
	return parseDurationOrDefault(s.StreamKeepalive, 15*time.Second)
}                                         // "0" disables the stream heartbeat
func (s Scheduling) Dwell() time.Duration { return parseDurationOrDefault(s.StickyDwell, time.Minute) }

// LoadBalanceDwellDuration is how long an idle session keeps its rotation
// slot on a load_balance route. It is a dwell of its own because expiry means
// something different there: quota only re-evaluates the ranking after
// sticky_dwell (a sub-margin gain keeps the session parked), load_balance
// rotates to the NEXT slot — a short window would bounce a conversation
// across targets on every pause.
func (s Scheduling) LoadBalanceDwellDuration() time.Duration {
	return parseDurationOrDefault(s.LoadBalanceDwell, 30*time.Minute)
}

// DwellFor resolves the idle horizon of a (session, route) binding from its
// route's strategy (configdomain.RouteStrategy*): the single place the two
// dwells are told apart, used by the scheduler input, the idle sweep and the
// schedule projections alike.
func (s Scheduling) DwellFor(strategy string) time.Duration {
	if strategy == RouteStrategyLoadBalance {
		return s.LoadBalanceDwellDuration()
	}
	return s.Dwell()
}
func (s Scheduling) PollInterval() time.Duration {
	return parseDurationOrDefault(s.QuotaPollInterval, 5*time.Minute)
}
func (s Scheduling) SwitchMargin() float64 {
	if s.QuotaSwitchMargin > 0 {
		return float64(s.QuotaSwitchMargin) / 100.0
	}
	return 0.15
}

type Provider struct {
	// OpenAIBaseURL is the default upstream base — used for the OpenAI protocol
	// (/chat/completions, /responses) plus /models and usage. AnthropicBaseURL
	// optionally overrides it for anthropic (/v1/messages) requests; if unset,
	// OpenAIBaseURL serves both protocols. DecisionsBaseURL optionally overrides
	// it for decisions (/v1/decisions → upstream /systemone) requests; if unset,
	// OpenAIBaseURL serves decisions too (OpenRouter serves /systemone on the
	// same base as chat). OpenAI/Decisions bases must include their version
	// segment (e.g. .../v1) since the proxy strips the client's /v1; the
	// anthropic base must NOT (the proxy keeps the client's /v1/messages path).
	// json tags mirror the yaml names for the provider.json store
	// (internal/providerstore): one struct, two serializations, no duplicate
	// schema to keep in sync.
	OpenAIBaseURL    string `yaml:"openai_base_url" json:"openai_base_url,omitempty"`
	AnthropicBaseURL string `yaml:"anthropic_base_url" json:"anthropic_base_url,omitempty"`
	DecisionsBaseURL string `yaml:"decisions_base_url" json:"decisions_base_url,omitempty"`
	Provider         string `yaml:"provider_id" json:"provider_id,omitempty"`
	// ProxyURL overrides the top-level proxy for this provider (http/https/
	// socks5 URL, or "off" to force direct). Empty = follow the global chain.
	// Governs forwarded traffic (resolved in
	// internal/app proxy_transport.go) and this provider's account-maintenance
	// calls (usage/quota/mint/models fetches, resolved via
	// upstreamproxy.ProviderTransport) — a provider only reachable through its
	// own proxy must not have its maintenance calls forced onto the global
	// chain. The interactive `login` flows are the remaining global-only
	// surface.
	ProxyURL   string `yaml:"proxy_url" json:"proxy_url,omitempty"`
	AqpMintURL string `yaml:"aqp_mint_url" json:"aqp_mint_url,omitempty"` // aqp only
	// AqpKeyTTL is how long aqp uses a minted key before the proxy's
	// background refresh replaces it (a duration string, default
	// DefaultAqpKeyTTL). aqp only.
	AqpKeyTTL     string            `yaml:"aqp_key_ttl" json:"aqp_key_ttl,omitempty"`
	ClientVersion string            `yaml:"client_version,omitempty" json:"client_version,omitempty"`
	Headers       map[string]string `yaml:"headers" json:"headers,omitempty"`
	UsageURL      string            `yaml:"usage_url" json:"usage_url,omitempty"`
	// Models is the list of real model names this provider serves — a managed
	// whitelist (kept in sync by `models refresh`). Metadata (context/output/
	// modalities) is NOT stored here; it is sourced at runtime from models.dev
	// (or conservative defaults) by hydrateModels.
	Models []string `yaml:"models" json:"models,omitempty"`
	// Priority is the provider-wide route-target priority inherited by every
	// model this provider serves (lower = tried first within a tier/quota
	// band). Auto-derived routes always use it; an explicit route target that
	// omits its own priority falls back to it as well.
	Priority int `yaml:"priority" json:"priority,omitempty"`
	// Alias renames one real model for routing: key = a model name in Models,
	// value = the exposed name clients call. The route target still forwards
	// the real upstream model name, so providers that name the same model
	// differently (e.g. kimi-code's "k3" vs everyone else's "kimi-k3") can be
	// aggregated under one exposed name. Responses are normalized back to the
	// exposed name before commit (docs/architecture/protocol-conversion.md).
	Alias map[string]string `yaml:"alias" json:"alias,omitempty"`
	// CatalogAlias maps a real model id (key, must appear in Models) to the
	// models.dev catalog id used for metadata lookup — the escape hatch for
	// providers whose upstream model id doesn't match the catalog's global
	// name (e.g. a reseller's "kimi-k2" vs the catalog's "kimi-k2-0905-preview").
	// Unlike Alias it never changes routing or the names clients see; it only
	// steers HydrateModels' catalog lookup (docs/architecture/request-routing.md).
	CatalogAlias map[string]string `yaml:"catalog_alias" json:"catalog_alias,omitempty"`
	// Capabilities is a manual per-model capability override — the escape hatch
	// for models the models.dev catalog doesn't know (codex/aqp/volcengine blind
	// spots). Keys are model names (validate requires them to appear in Models);
	// values are drawn from {image, tools}. For a DECLARED model the request-fit
	// check follows this list exactly ([image] = image yes, tools no), ignoring
	// the catalog; undeclared models keep catalog behavior. Context-window checks
	// always come from the catalog (capabilities declare no window).
	Capabilities map[string][]string `yaml:"capabilities" json:"capabilities,omitempty"`
	// PeakHours is this provider's set of peak segments (each "HH:MM-HH:MM" in
	// local time). Peak is folded into effective remaining quota: the per-segment
	// multiplier discounts a provider's remaining quota while it is inside a peak
	// window, so a peak provider is deprioritized (scheduled later within its
	// tier/quota band) rather than tried in a separate group.
	PeakHours PeakConfig `yaml:"peak_hours" json:"peak_hours,omitempty"`
	// Billing is "plan" (default, quota-bound) or "pay-as-you-go" (strict
	// last-resort: used only when all plan providers are unavailable). A
	// fresh quota MEASUREMENT always decides the scheduling tier; this label
	// only fills the tier gap when no measurement exists (an unmeasured but
	// declared plan/payg ranks with its real class instead of a middling
	// "unknown" tier) — it never overrides a measurement.
	Billing string `yaml:"billing" json:"billing,omitempty"`
}

// DefaultAqpKeyTTL is how long aqp uses a minted key when
// providers.<name>.aqp_key_ttl says nothing. It took the place of a 50-minute
// constant on 2026-12-10: the mint response carries no expiry, and a key the
// upstream rejects is replaced at once on the 401 path, so six hours is the
// operator's trial value rather than a bound the upstream documents. The
// provider package keeps the twin it falls back to (the two do not import
// each other); a build test pins them equal.
const DefaultAqpKeyTTL = 6 * time.Hour

// AqpKeyTTLDuration is the configured aqp key TTL, or DefaultAqpKeyTTL when
// unset. Validation rejects what does not parse or is shorter than the
// refresh loop's beat, so the fallback here only covers a hand-built Provider.
func (p Provider) AqpKeyTTLDuration() time.Duration {
	if d, err := time.ParseDuration(p.AqpKeyTTL); err == nil && d > 0 {
		return d
	}
	return DefaultAqpKeyTTL
}

// ExposedModelName returns the name a model of this provider is exposed as:
// its alias when one is configured, the model name itself otherwise. Route
// derivation aggregates targets under this name while the target's Model field
// keeps forwarding the real upstream name.
func (p Provider) ExposedModelName(model string) string {
	if a, ok := p.Alias[model]; ok && a != "" {
		return a
	}
	return model
}

// ExposedModelNames returns the set of exposed model names derived from every
// provider's models (aliases applied). Explicit route keys extend this set at
// the call site (see Config.RouteExposedNames).
func (c *Config) ExposedModelNames() map[string]bool {
	out := make(map[string]bool)
	for _, prov := range c.Providers {
		for _, m := range prov.Models {
			out[prov.ExposedModelName(m)] = true
		}
	}
	return out
}

// RouteExposedNames returns every callable exposed model name: explicit route
// keys plus the names derived from providers. Route-policy keys are validated
// against this set.
func (c *Config) RouteExposedNames() map[string]bool {
	out := c.ExposedModelNames()
	for exposed := range c.Routes {
		out[exposed] = true
	}
	return out
}

// RouteNames returns sorted callable exposed model names (explicit routes plus
// names derived from provider model lists) for status/error messages.
func (c *Config) RouteNames() string {
	names := make([]string, 0, len(c.RouteExposedNames()))
	for n := range c.RouteExposedNames() {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// ProviderNames returns sorted config provider names for error messages.
func (c *Config) ProviderNames() string {
	names := make([]string, 0, len(c.Providers))
	for n := range c.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// PeakSegment is one peak-hours window with its consumption multiplier.
type PeakSegment struct {
	Window     string  `yaml:"window" json:"window"`
	Multiplier float64 `yaml:"multiplier" json:"multiplier,omitempty"` // 0 → default (2.0) at validate time
}

// PeakConfig is a provider's set of peak segments. It unmarshals from three
// YAML shapes: a single string ("09:00-18:00"), a list of strings, or a list
// of {window, multiplier} maps.
type PeakConfig []PeakSegment

func (p *PeakConfig) UnmarshalYAML(value *yaml.Node) error {
	// Case 1: single string.
	var single string
	if value.Decode(&single) == nil && single != "" {
		*p = PeakConfig{{Window: single}}
		return nil
	}
	// Case 2/3: a sequence.
	var seq []yaml.Node
	if err := value.Decode(&seq); err != nil {
		return err
	}
	out := make(PeakConfig, 0, len(seq))
	for _, el := range seq {
		// Only accept string scalars ("09:00-18:00") or mapping nodes
		// ({window, multiplier}). Reject integers/floats/bools — yaml.v3
		// silently coerces int→string, which would create bogus windows.
		if el.Kind == yaml.ScalarNode && el.Tag != "!!str" && el.Tag != "" {
			return fmt.Errorf("peak_hours element %q: must be a string \"HH:MM-HH:MM\" or a {window, multiplier} map (got %s)", el.Value, el.Tag)
		}
		var s string
		if el.Decode(&s) == nil && s != "" {
			out = append(out, PeakSegment{Window: s})
			continue
		}
		if el.Kind == yaml.MappingNode {
			var seg PeakSegment
			if err := el.Decode(&seg); err != nil {
				return err
			}
			out = append(out, seg)
			continue
		}
		return fmt.Errorf("peak_hours element %q: must be a string \"HH:MM-HH:MM\" or a {window, multiplier} map", el.Value)
	}
	*p = out
	return nil
}

// PeakMultiplier returns the multiplier of whichever peak segment `now` falls
// into (1.0 if none / no segments). Used to discount effective remaining quota.
func (p Provider) PeakMultiplier(now time.Time) float64 {
	now = now.Local()
	m := now.Hour()*60 + now.Minute()
	for _, seg := range p.PeakHours {
		start, end, ok := parseHHMMRange(seg.Window)
		if !ok {
			continue
		}
		var inside bool
		if start <= end {
			inside = m >= start && m < end
		} else {
			inside = m >= start || m < end // wrap-around
		}
		if inside {
			if seg.Multiplier > 0 {
				return seg.Multiplier
			}
			return DefaultPeakMultiplier
		}
	}
	return 1.0
}

const DefaultPeakMultiplier = 2.0

// parseHHMMRange parses a local-time window in HH:MM-HH:MM form.
func parseHHMMRange(value string) (start, end int, ok bool) {
	parts := strings.Split(value, "-")
	if len(parts) != 2 {
		return 0, 0, false
	}
	start, startOK := parseHHMM(parts[0])
	end, endOK := parseHHMM(parts[1])
	if !startOK || !endOK {
		return 0, 0, false
	}
	return start, end, true
}

// parseHHMM parses a local wall-clock time and returns minutes since midnight.
func parseHHMM(value string) (int, bool) {
	value = strings.TrimSpace(value)
	parts := strings.Split(value, ":")
	if len(parts) != 2 {
		return 0, false
	}
	hour, hourErr := strconv.Atoi(parts[0])
	minute, minuteErr := strconv.Atoi(parts[1])
	if hourErr != nil || minuteErr != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, false
	}
	return hour*60 + minute, true
}

// Route scheduling-strategy names: the closed vocabulary a route's inline
// `strategy:` accepts (the map form of a routes: entry). The quota strategy
// is the default and reproduces the historical quota-aware ranking
// (tier → priority → surplus); load_balance rotates evenly over the route's
// available targets instead of ranking them, each session parking on the slot
// it was assigned (for load_balance_dwell of idle time). The runtime
// scheduling core keys off these same values; Scheduling.DwellFor resolves
// each strategy's idle horizon.
const (
	RouteStrategyQuota       = "quota"
	RouteStrategyLoadBalance = "load_balance"
)

// RouteStrategyFor resolves the effective scheduling strategy for one
// schedule key: the route's declared strategy, defaulting to quota. The
// request-aware planner schedules cross-route pools under synthetic keys
// ("<route>#req" / "<route>#ctx"); the suffix is stripped so those pools
// keep the base route's strategy.
func (c Config) RouteStrategyFor(scheduleKey string) string {
	if base, _, found := strings.Cut(scheduleKey, "#"); found {
		scheduleKey = base
	}
	if strategy := c.RouteStrategies[scheduleKey]; strategy != "" {
		return strategy
	}
	return RouteStrategyQuota
}

// RouteTarget is one upstream destination for an exposed model name. A route maps
// an exposed name to an ordered list of targets; the proxy picks one by scheduling
// (by tier/quota band, peak folded into effective remaining) and fails over to the
// next on error.
type RouteTarget struct {
	Provider string `yaml:"provider"`           // config providers[] key
	Model    string `yaml:"model"`              // real model name at that provider
	Priority int    `yaml:"priority,omitempty"` // lower = tried first within a tier/quota band; unset (0) inherits the provider's priority
	// Protocol declares the backend wire protocol ("anthropic", "openai",
	// "responses", or "decisions"). Empty means the client protocol is
	// forwarded unchanged.
	// Set it only when the target requires cross-protocol conversion; the exact
	// conversion contract belongs to internal/protocol.
	Protocol string `yaml:"protocol"`
}

// UnmarshalYAML accepts the compact scalar form "provider/model" (model may
// itself contain "/") or the full map form — the map form is required when
// setting priority/protocol. Integer/bool scalars are rejected explicitly:
// yaml.v3 would otherwise coerce them into a bogus provider name.
func (t *RouteTarget) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		if value.Tag != "!!str" && value.Tag != "" {
			return fmt.Errorf("route target %q: must be a \"provider/model\" string or a {provider, model, ...} map (got %s)", value.Value, value.Tag)
		}
		provider, model, ok := strings.Cut(value.Value, "/")
		if !ok || provider == "" || model == "" {
			return fmt.Errorf("route target %q: compact form must be \"provider/model\"", value.Value)
		}
		t.Provider, t.Model = provider, model
		return nil
	}
	type plain RouteTarget
	return value.Decode((*plain)(t))
}

// routeDefinition is one raw routes: value: the historical plain target
// list, or the map form `{strategy: <name>, targets: [...]}` that selects a
// scheduling strategy for the route. LoadConfigFromBytes normalizes both into
// Config.Routes (+ Config.RouteStrategies when a strategy is declared), so
// every other consumer keeps reading map[string][]RouteTarget unchanged and
// the list form stays byte-for-byte compatible.
type routeDefinition struct {
	strategy string
	targets  []RouteTarget
}

// UnmarshalYAML accepts both route forms:
//
//	routes:
//	  model-a:              # list form — default (quota) strategy
//	    - provider/model
//	  model-b:              # map form — strategy + targets
//	    strategy: load_balance
//	    targets:
//	      - provider/model
//
// The map form REQUIRES targets (strategy alone is not a route); the targeted
// error beats yaml's opaque "cannot unmarshal" message. Strategy values are
// validated by Config.Validate (unknown names fail config load).
func (d *routeDefinition) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.SequenceNode:
		return value.Decode(&d.targets)
	case yaml.MappingNode:
		type rawRouteDefinition struct {
			Strategy string        `yaml:"strategy"`
			Targets  []RouteTarget `yaml:"targets"`
		}
		var raw rawRouteDefinition
		if err := value.Decode(&raw); err != nil {
			return err
		}
		if raw.Targets == nil {
			return fmt.Errorf("route map form must declare a targets: list — strategy alone is not a route")
		}
		d.strategy = strings.TrimSpace(raw.Strategy)
		d.targets = raw.Targets
		return nil
	default:
		return fmt.Errorf("route must be a target list or a {strategy, targets} map (got %s)", value.ShortTag())
	}
}

// ExpandPath expands ~ and the env: prefix.
func ExpandPath(p string) string {
	if p == "" {
		return p
	}
	if strings.HasPrefix(p, "env:") {
		return os.Getenv(p[4:])
	}
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func homeDir() string {
	home, _ := os.UserHomeDir()
	return home
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return LoadConfigFromBytes(path, data)
}

// LoadConfigFromBytes parses + validates config bytes. The path is retained for
// call-site symmetry with LoadConfig; parsing reads nothing from it and current
// diagnostics do not include the file name. Shared by disk loads and the web
// layer's validate-before-write path (which passes "").
func LoadConfigFromBytes(_ string, data []byte) (*Config, error) {
	cfg, err := parseConfigBytes(data)
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// parseConfigBytes is the parse+normalize half without validation, shared by
// LoadConfigFromBytes and LoadConfigEffective (which swaps in the store's
// provider set before validating).
func parseConfigBytes(data []byte) (*Config, error) {
	// Embed Config inline so new top-level Config fields are decoded directly
	// without a parallel field mirror. Only fields needing custom YAML decoding
	// (pointer-vs-zero rotation keys, dual-shape routes, and removed-feature
	// tombstones) live on the wrapper struct.
	type rawConfig struct {
		Config `yaml:",inline"`
		// Pointers distinguish an absent rotate key (default applies) from an
		// explicit 0 (rotation off) — the same values would collapse in a
		// plain int64.
		LogRotateMaxSize *int64                     `yaml:"log_rotate_max_size"`
		LogRotateKeep    *int                       `yaml:"log_rotate_keep"`
		Routes           map[string]routeDefinition `yaml:"routes"`
		// Removed-feature tombstones: fail loudly so legacy deployments (in
		// particular security-sensitive guard: configs) never degrade silently
		// into no-ops.
		Guard               *yaml.Node `yaml:"guard"`
		RoutePolicy         *yaml.Node `yaml:"route_policy"`
		ClaudeMapping       *yaml.Node `yaml:"claude_mapping"`
		Takeover            *yaml.Node `yaml:"takeover"`
		Cache               *yaml.Node `yaml:"cache"`
		Fusion              *yaml.Node `yaml:"fusion"`
		Budgets             *yaml.Node `yaml:"budgets"`
		Eval                *yaml.Node `yaml:"eval"`
		Shadow              *yaml.Node `yaml:"shadow"`
		ShadowSampleRate    *yaml.Node `yaml:"shadow_sample_rate"`
		ShadowMaxConcurrent *yaml.Node `yaml:"shadow_max_concurrent"`
	}
	raw := rawConfig{
		Config: Config{
			Listen:   "127.0.0.1:15721",
			LogLevel: "info",
			Web:      WebConfig{Enabled: true},
			Pricing:  PricingConfig{Enabled: true},
			RequestLog: RequestLogConfig{DiskGuard: DiskGuardConfig{
				Enabled:        true,
				MinFreeBytes:   DefaultDiskGuardMinFreeBytes,
				MaxUsedPercent: DefaultDiskGuardMaxUsedPercent,
			}},
		},
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	tombstones := []struct {
		key  string
		node *yaml.Node
		hint string
	}{
		{"guard", raw.Guard, "outbound secret guard / adjudicate has been removed; remove the guard: block (do not rely on it for DLP)"},
		{"route_policy", raw.RoutePolicy, "route_policy has been removed; remove the route_policy: block"},
		{"claude_mapping", raw.ClaudeMapping, "claude_mapping has been removed; use routes: instead"},
		{"takeover", raw.Takeover, "takeover: config block has been removed; use `model-proxy takeover`"},
		{"cache", raw.Cache, "cache: has been removed; remove the cache: block"},
		{"fusion", raw.Fusion, "fusion: has been removed; remove the fusion: block"},
		{"budgets", raw.Budgets, "budgets: has been removed; remove the budgets: block"},
		{"eval", raw.Eval, "eval: has been removed; remove the eval: block"},
		{"shadow", raw.Shadow, "shadow: has been removed; remove the shadow: block"},
		{"shadow_sample_rate", raw.ShadowSampleRate, "shadow_sample_rate: has been removed"},
		{"shadow_max_concurrent", raw.ShadowMaxConcurrent, "shadow_max_concurrent: has been removed"},
	}
	for _, ts := range tombstones {
		if ts.node != nil {
			return nil, fmt.Errorf("removed config key %q: %s", ts.key, ts.hint)
		}
	}
	var schedTombstones struct {
		Scheduling struct {
			QualityErrorWeight *yaml.Node `yaml:"quality_error_weight"`
			QualityTTFTWeight  *yaml.Node `yaml:"quality_ttft_weight"`
		} `yaml:"scheduling"`
	}
	if err := yaml.Unmarshal(data, &schedTombstones); err == nil {
		if schedTombstones.Scheduling.QualityErrorWeight != nil {
			return nil, fmt.Errorf("removed config key %q: quality EWMA weights have been removed", "scheduling.quality_error_weight")
		}
		if schedTombstones.Scheduling.QualityTTFTWeight != nil {
			return nil, fmt.Errorf("removed config key %q: quality EWMA weights have been removed", "scheduling.quality_ttft_weight")
		}
	}
	cfg := &raw.Config
	// Rotation keys: absent -> built-in default, explicit 0 max -> rotation
	// off, negative -> configuration error naming the key.
	if raw.LogRotateMaxSize != nil {
		if *raw.LogRotateMaxSize < 0 {
			return nil, fmt.Errorf("log_rotate_max_size must be >= 0 (0 disables serve.log rotation), got %d", *raw.LogRotateMaxSize)
		}
		cfg.LogRotateMaxSize = *raw.LogRotateMaxSize
	} else {
		cfg.LogRotateMaxSize = DefaultLogRotateMaxSize
	}
	if raw.LogRotateKeep != nil {
		if *raw.LogRotateKeep < 0 {
			return nil, fmt.Errorf("log_rotate_keep must be >= 0 (0 keeps no archive), got %d", *raw.LogRotateKeep)
		}
		cfg.LogRotateKeep = *raw.LogRotateKeep
	} else {
		cfg.LogRotateKeep = DefaultLogRotateKeep
	}
	// Normalize the routes block: both the historical list form and the map
	// form ({strategy, targets}) land in the same two projections — targets
	// for every consumer, strategies for the scheduling seam only.
	routes := make(map[string][]RouteTarget, len(raw.Routes))
	strategies := make(map[string]string, len(raw.Routes))
	for name, definition := range raw.Routes {
		routes[name] = definition.targets
		if definition.strategy != "" {
			strategies[name] = definition.strategy
		}
	}
	cfg.Routes = routes
	cfg.RouteStrategies = strategies
	cfg.Web.Auth.AdminTokenFile = ExpandPath(cfg.Web.Auth.AdminTokenFile)
	cfg.Web.Auth.APIKeysFile = ExpandPath(cfg.Web.Auth.APIKeysFile)
	cfg.LogFile = ExpandPath(cfg.LogFile)
	return cfg, nil
}

// LoadConfigEffective parses config bytes with the providers map REPLACED by
// external (the provider.json store's resolved set — already the
// yaml-over-store merge) before validation. This is how a post-migration
// config.yaml (providers stripped into the store) still validates as a whole:
// cross-provider checks (route targets and policies referencing providers, the
// at-least-one-provider rule) run against the effective set. external may be
// nil for a strict-equivalent load.
func LoadConfigEffective(_ string, data []byte, external map[string]Provider) (*Config, error) {
	cfg, err := parseConfigBytes(data)
	if err != nil {
		return nil, err
	}
	if external != nil {
		cfg.Providers = external
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// isLoopbackListen reports whether the listen address binds to loopback only.
func isLoopbackListen(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireAuthForNonLoopback is the S2 gate: a non-loopback listen (LAN/team
// deployment) is accepted ONLY when both serving surfaces are authenticated —
// the admin surface (web.auth.admin_token_file; also guards the admin
// endpoints that ride the proxy handler when web.enabled is false) and the
// forward surface (web.auth.api_keys_file, one key per line — takeover
// configs must carry a real key instead of the PROXY_MANAGED sentinel).
// Loopback keeps the historical no-auth default with both files optional.
func requireAuthForNonLoopback(c *Config) error {
	if isLoopbackListen(c.Listen) {
		return nil
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q is invalid (%v) — use HOST:PORT", c.Listen, err)
	}
	if c.Web.Auth.AdminTokenFile == "" {
		return fmt.Errorf("listen %q is not loopback — set web.auth.admin_token_file before exposing the admin API/UI to a network", c.Listen)
	}
	if c.Web.Auth.APIKeysFile == "" {
		return fmt.Errorf("listen %q is not loopback — set web.auth.api_keys_file before exposing the forward endpoints to a network", c.Listen)
	}
	return nil
}

// validate returns nil if the config is valid. On failure it returns an error
// with a human-readable message including a hint for fixing the issue.
func (c *Config) validate() error {
	if c.Listen == "" {
		return fmt.Errorf("listen is empty — set `listen: 127.0.0.1:PORT` in config")
	}
	if err := requireAuthForNonLoopback(c); err != nil {
		return err
	}
	// credentials: closed backend set (default file).
	if mode := c.CredentialsMode(); mode != "file" && mode != "keychain" {
		return fmt.Errorf("credentials %q invalid — use file or keychain", c.Credentials)
	}
	// log_level: closed enum (empty = the info default applied by Load).
	switch c.LogLevel {
	case "", "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log_level %q invalid — use debug, info, warn or error", c.LogLevel)
	}
	if len(c.Providers) == 0 {
		return fmt.Errorf("no providers configured — add at least one under `providers:`")
	}
	if err := upstreamproxy.ValidateSetting(c.Proxy); err != nil {
		return fmt.Errorf("proxy: %w", err)
	}
	if err := ValidateProviders(c.Providers); err != nil {
		return err
	}
	return c.validateRouting()
}

// ValidateProviders applies every per-provider rule (base URLs, provider_id
// enum, URL shapes, header indirection, proxy_url, peak_hours, billing, and
// alias/capabilities/catalog_alias key hygiene). Exported for the provider.json
// store (internal/providerstore), which must enforce the same contract on
// write; config.validate() runs it for yaml-loaded sets.
func ValidateProviders(providers map[string]Provider) error {
	for name, p := range providers {
		// A provider needs at least one upstream base URL. openai_base_url is the
		// default (same-protocol openai forwarding); anthropic_base_url is used by
		// anthropic same-protocol forwarding AND protocol:anthropic conversion
		// targets; decisions_base_url serves decisions-protocol targets (falling
		// back to openai_base_url when unset). Requiring openai_base_url
		// specifically would force a dummy value on pure-anthropic or
		// pure-decisions backends, so accept any of the three.
		if p.OpenAIBaseURL == "" && p.AnthropicBaseURL == "" && p.DecisionsBaseURL == "" {
			return fmt.Errorf("provider %q: set at least one of openai_base_url / anthropic_base_url / decisions_base_url", name)
		}
		if p.Provider == "" {
			return fmt.Errorf("provider %q: provider_id is empty — set `provider_id:` (e.g. zhipu, aqp, codex, deepseek, openrouter, opencode-go)", name)
		}
		if !knownProviderIDs[p.Provider] {
			return fmt.Errorf("provider %q: unknown provider_id %q — valid: aqp, codex, zhipu, deepseek, volcengine, kimi-code, static, qwen-plan, step-plan, typesafe, openrouter, opencode-go", name, p.Provider)
		}
		// anthropic_base_url should NOT end with /v1 (proxy keeps client's /v1 for anthropic).
		if p.AnthropicBaseURL != "" && (strings.HasSuffix(p.AnthropicBaseURL, "/v1") || strings.HasSuffix(p.AnthropicBaseURL, "/v1/")) {
			return fmt.Errorf("provider %q: anthropic_base_url ends with /v1 — the proxy keeps the client's /v1/messages path; remove the trailing /v1", name)
		}
		// Base URLs must be absolute http(s) URLs with a host (same shape as the
		// mcp url check): a value without scheme or host would only surface at
		// request-build time deep in the forward path.
		for _, base := range []struct{ field, value string }{
			{"openai_base_url", p.OpenAIBaseURL},
			{"anthropic_base_url", p.AnthropicBaseURL},
			{"decisions_base_url", p.DecisionsBaseURL},
		} {
			if base.value == "" {
				continue
			}
			if u, err := url.Parse(base.value); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("provider %q: %s %q is not a valid http(s) URL — include the scheme and host (e.g. https://api.example.com/v1)", name, base.field, base.value)
			}
		}
		// usage_url should use https.
		if p.UsageURL != "" && !strings.HasPrefix(p.UsageURL, "https://") && !strings.HasPrefix(p.UsageURL, "http://") {
			return fmt.Errorf("provider %q: usage_url %q is not a valid URL", name, p.UsageURL)
		}
		// headers: credential-bearing names must use env:VAR indirection —
		// same rule as mcp: headers (red line 3: credentials never land in
		// config). Benign names (client hints, tracing ids) keep literal
		// values; env: references resolve at send time (ResolveHeaderValue).
		for h, v := range p.Headers {
			if headerNameSensitive(h) && !envRefValid(v) {
				return fmt.Errorf("provider %q: headers[%q] must use env:VAR indirection (e.g. env:MY_API_TOKEN) — literal values on credential headers are rejected so credentials never land in config (same rule as mcp: headers)", name, h)
			}
		}
		if err := upstreamproxy.ValidateSetting(p.ProxyURL); err != nil {
			return fmt.Errorf("provider %q: proxy_url: %w", name, err)
		}
		// aqp_key_ttl: a duration of at least one minute. The background
		// refresh looks once a minute, so a shorter one could never take
		// effect — and a typo would otherwise silently mean the default.
		if d, err := time.ParseDuration(p.AqpKeyTTL); p.AqpKeyTTL != "" && (err != nil || d < time.Minute) {
			return fmt.Errorf("provider %q: aqp_key_ttl %q must be a duration of at least 1m (e.g. 6h)", name, p.AqpKeyTTL)
		}
		// peak_hours: each segment window must be a valid HH:MM-HH:MM range.
		for i, seg := range p.PeakHours {
			start, end, ok := parseHHMMRange(seg.Window)
			if !ok {
				return fmt.Errorf("provider %q: peak_hours segment %d %q is malformed — expected \"HH:MM-HH:MM\"", name, i, seg.Window)
			}
			if start == end {
				return fmt.Errorf("provider %q: peak_hours segment %d %q has zero-width window", name, i, seg.Window)
			}
			if seg.Multiplier < 0 {
				return fmt.Errorf("provider %q: peak_hours segment %d multiplier %v must be > 0", name, i, seg.Multiplier)
			}
		}
		// billing: only known values.
		if p.Billing != "" && p.Billing != "plan" && p.Billing != "pay-as-you-go" {
			return fmt.Errorf("provider %q: billing %q invalid — use \"plan\" or \"pay-as-you-go\"", name, p.Billing)
		}
		// alias: keys must name a model in models: and produce distinct exposed
		// names — anything else is a typo that would silently never aggregate.
		// Every exposed name is recorded, native ones included, so the check
		// is order-independent (an alias colliding with another model's
		// native name is caught whichever comes first in models:).
		seenExposed := map[string]string{}
		for _, m := range p.Models {
			e := p.ExposedModelName(m)
			if seenExposed[e] != "" && seenExposed[e] != m {
				return fmt.Errorf("provider %q: alias exposes %q for both %q and %q — one exposed name must map to one upstream model", name, e, seenExposed[e], m)
			}
			seenExposed[e] = m
		}
		for model, exposed := range p.Alias {
			if exposed == "" {
				return fmt.Errorf("provider %q: alias[%q] is empty — set it to the exposed model name or drop the entry", name, model)
			}
			if !slices.Contains(p.Models, model) {
				return fmt.Errorf("provider %q: alias key %q is not in its models: list — likely a typo; add the model to models: or fix the key", name, model)
			}
		}
		// capabilities: keys must name a model in models: (anything else is
		// almost certainly a typo that would silently never match); values must
		// be known capability names.
		for model, caps := range p.Capabilities {
			if !slices.Contains(p.Models, model) {
				return fmt.Errorf("provider %q: capabilities key %q is not in its models: list — likely a typo; add the model to models: or fix the key", name, model)
			}
			for _, c := range caps {
				if c != "image" && c != "tools" {
					return fmt.Errorf("provider %q: capabilities[%q]: unknown capability %q — valid values: image, tools", name, model, c)
				}
			}
		}
		// catalog_alias: same key rule as capabilities (typo guard), plus the
		// mapped catalog id must be non-empty.
		for model, catalogID := range p.CatalogAlias {
			if catalogID == "" {
				return fmt.Errorf("provider %q: catalog_alias[%q] is empty — set it to the models.dev catalog id or drop the entry", name, model)
			}
			if !slices.Contains(p.Models, model) {
				return fmt.Errorf("provider %q: catalog_alias key %q is not in its models: list — likely a typo; add the model to models: or fix the key", name, model)
			}
		}
	}
	return nil
}

// validateRouting is validate()'s tail: the cross-referential checks that read
// the merged provider set (route strategies/targets/policies, ...). Split from
// validate so ValidateProviders can be its own function without moving the
// provider rule body around the file.
func (c *Config) validateRouting() error {
	for exposed, strategy := range c.RouteStrategies {
		switch strategy {
		case RouteStrategyQuota, RouteStrategyLoadBalance:
		default:
			return fmt.Errorf("route %q: unknown strategy %q — must be %q or %q", exposed, strategy, RouteStrategyQuota, RouteStrategyLoadBalance)
		}
	}
	for exposed, targets := range c.Routes {
		if len(targets) == 0 {
			return fmt.Errorf("route %q: no targets — add at least one {provider, model}", exposed)
		}
		for i, t := range targets {
			if t.Provider == "" {
				return fmt.Errorf("route %q target %d: provider is empty", exposed, i)
			}
			if t.Model == "" {
				return fmt.Errorf("route %q target %d: model is empty", exposed, i)
			}
			if _, ok := c.Providers[t.Provider]; !ok {
				return fmt.Errorf("route %q target %d: provider %q not defined under providers: — check spelling or add the provider", exposed, i, t.Provider)
			}
			// Protocol conversion (#11): a target declaring protocol:anthropic
			// needs the provider's anthropic_base_url (and protocol:openai /
			// protocol:responses need openai_base_url — responses reuses the
			// OpenAI base, e.g. codex's openai_base_url is its /responses
			// endpoint); without it the converted request has no upstream base
			// URL and 400s at runtime. Catch it at validate time.
			if t.Protocol != "" {
				prov := c.Providers[t.Provider]
				if err := checkTargetProtocol(fmt.Sprintf("route %q target %d", exposed, i), t, prov); err != nil {
					return err
				}
			}
		}
	}
	// mcp: gateway server declarations (names, urls, auth combinations,
	// provider references, custom auth headers).
	if err := c.validateMCP(); err != nil {
		return err
	}
	// mcp_routes: aggregated tool surfaces over mcp: servers.
	if err := c.validateMCPRoutes(); err != nil {
		return err
	}
	// Explicit data locations must be absolute after ~ / env: expansion (unset
	// = the home-derived defaults, see ResolvedDir / ResolvedMCPDir /
	// ResolvedDBPath). The daemon may be started from any working directory
	// (launchd, cron, scripts, `serve` restarts), so a relative path would
	// silently write the request log, the MCP stream or the stats DB to a
	// CWD-dependent location.
	for _, dataPath := range []struct{ field, value, def string }{
		{"request_log.dir", c.RequestLog.Dir, "~/.model-proxy/log/requests"},
		{"request_log.mcp_dir", c.RequestLog.MCPDir, "~/.model-proxy/log/mcp"},
		{"stats.db_path", c.Stats.DBPath, "~/.model-proxy/stats.db"},
	} {
		if dataPath.value != "" && !filepath.IsAbs(ExpandPath(dataPath.value)) {
			return fmt.Errorf("%s %q must be an absolute path (or unset for the default %s) — the daemon may start from any working directory, so a relative path would write to a CWD-dependent location", dataPath.field, dataPath.value, dataPath.def)
		}
	}
	// NOTE: duplicate priorities within a route are intentionally allowed. The
	// scheduler (proxy.go decideOrder) ranks by tier -> priority -> surplus, so
	// same-priority targets form a surplus-competed pool (higher-surplus wins;
	// sticky switching only on a margin edge). Do NOT re-add a duplicate-priority
	// rejection here - it contradicts the scheduling contract (AGENTS.md
	// "quota-aware scheduling").

	// Duration strings (pitfalls #14): apart from fields whose contract
	// explicitly allows "0" (retry_wait disables the cooldown wait;
	// stream_keepalive disables the SSE heartbeat; stats / request_log
	// retention "0" keeps history forever; request_log hot_retention "0"
	// disables archiving), a SET duration must parse and be positive — e.g.
	// upstream_timeout: "0s" would silently remove the only timeout bound on
	// upstream requests.
	durationChecks := []struct {
		field     string
		value     string
		allowZero bool
	}{
		{"scheduling.upstream_timeout", c.Scheduling.UpstreamTimeout, false},
		{"scheduling.circuit_cooldown", c.Scheduling.CircuitCooldown, false},
		{"scheduling.circuit_persist", c.Scheduling.CircuitPersist, true},
		{"scheduling.rate_limit_backoff", c.Scheduling.RateLimitBackoff, false},
		{"scheduling.quota_cooldown", c.Scheduling.QuotaCooldown, false},
		{"scheduling.model_lockout", c.Scheduling.ModelLockout, false},
		{"scheduling.sticky_dwell", c.Scheduling.StickyDwell, false},
		{"scheduling.load_balance_dwell", c.Scheduling.LoadBalanceDwell, false},
		{"scheduling.quota_poll_interval", c.Scheduling.QuotaPollInterval, false},
		{"scheduling.retry_wait", c.Scheduling.RetryWait, true},
		{"scheduling.stream_keepalive", c.Scheduling.StreamKeepalive, true},
		{"pricing.ttl", c.Pricing.TTL, false},
		{"stats.retention", c.Stats.Retention, true},
		{"request_log.retention", c.RequestLog.Retention, true},
		{"request_log.hot_retention", c.RequestLog.HotRetention, true},
	}
	for _, check := range durationChecks {
		if check.value == "" {
			continue
		}
		parsed, err := time.ParseDuration(check.value)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q", check.field, check.value)
		}
		if parsed < 0 || (parsed == 0 && !check.allowZero) {
			note := ""
			if check.allowZero {
				note = ` (or "0")`
			}
			return fmt.Errorf("%s: duration %q must be positive%s", check.field, check.value, note)
		}
	}
	// The hot window must sit strictly inside total retention: an archive
	// transition at/after the retention cutoff would compress files the
	// retention sweep is about to delete. hot_retention "0" (archiving
	// disabled) is always valid; retention "0" (keep forever) bounds
	// nothing. An unset hot_retention takes its 168h default here on purpose
	// (fail-closed over silently shrinking the window), so a retention
	// shorter than the default is rejected until hot_retention is set
	// explicitly. Runs after the duration checks, which is what makes both
	// accessors trustworthy: each falls back to its default on a value the
	// loop above already rejected.
	if hot := c.RequestLog.HotRetentionDuration(); hot > 0 {
		if retention := c.RequestLog.RetentionDuration(); retention > 0 && hot >= retention {
			// An unset key fails the check through its default; name that
			// default instead of showing empty parens for a key the user
			// never wrote.
			hotKey, retentionKey := c.RequestLog.HotRetention, c.RequestLog.Retention
			if hotKey == "" {
				hotKey = "unset, default 168h"
			}
			if retentionKey == "" {
				retentionKey = "unset, default 720h"
			}
			return fmt.Errorf(
				"request_log.hot_retention (%s) must be < request_log.retention (%s); use \"0\" to disable archiving",
				hotKey, retentionKey)
		}
	}
	return nil
}

// checkTargetProtocol validates a target's declared backend protocol against
// the closed wire-protocol set — wire.Parse (internal/protocol/wire, a leaf
// re-exported by internal/protocol) is the single source of truth for the
// legal values — and against the provider's
// base URLs: protocol:anthropic needs anthropic_base_url, openai/responses
// need openai_base_url (responses reuses the OpenAI base, e.g. codex's
// openai_base_url is its /responses endpoint), decisions needs
// decisions_base_url or the openai_base_url fallback (OpenRouter serves
// /systemone on the chat base). `what` is the caller's error prefix.
func checkTargetProtocol(what string, t RouteTarget, prov Provider) error {
	if t.Protocol == "" {
		return nil
	}
	switch t.Protocol {
	case "anthropic":
		if prov.AnthropicBaseURL == "" {
			return fmt.Errorf("%s: protocol:anthropic but provider %q has no anthropic_base_url — conversion needs it", what, t.Provider)
		}
	case "openai", "responses":
		if prov.OpenAIBaseURL == "" {
			return fmt.Errorf("%s: protocol:%s but provider %q has no openai_base_url — conversion needs it", what, t.Protocol, t.Provider)
		}
	case "decisions":
		if prov.DecisionsBaseURL == "" && prov.OpenAIBaseURL == "" {
			return fmt.Errorf("%s: protocol:decisions but provider %q has no decisions_base_url (or openai_base_url fallback)", what, t.Provider)
		}
	default:
		return fmt.Errorf("%s: protocol %q is not \"anthropic\", \"openai\", \"responses\", or \"decisions\"", what, t.Protocol)
	}
	return nil
}

// ProviderConfig resolves the Provider config for name, resolving a
// credential-pool virtual id ("name#<accountID>") back to its parent. parentOf
// is the snapshot taken alongside the config; for a non-virtual name (incl.
// single-account providers), parentOf[name] is "" and the config is read
// directly. Returns the zero Provider (ok=false) if neither name nor a parent
// is found — callers treat that as an unknown provider.
func ProviderConfig(cfg *Config, parentOf map[string]string, name string) (Provider, bool) {
	if parent := parentOf[name]; parent != "" {
		name = parent
	}
	p, ok := cfg.Providers[name]
	return p, ok
}
