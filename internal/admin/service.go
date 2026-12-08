// Package admin owns the Web admin application service: it implements the
// consumer-owned appapi.ReadAPI / appapi.CommandAPI ports consumed by
// internal/web, projecting detached runtime snapshots into JSON-safe DTOs and
// executing all credential/config mutations. It never imports the composition
// root, the HTTP transport, or the CLI: every Proxy touchpoint reaches the
// package through the narrow copy-by-value Ports below, whose closures capture
// *Proxy and own lock discipline (p.mu / SnapshotRuntime) in internal/app.
package admin

import (
	"context"
	"net/http"
	"time"

	"model-proxy/internal/accounts"
	"model-proxy/internal/appapi"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/login"
	obscounters "model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/pricing"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// Ports are the narrow capabilities the admin service needs from the
// composition root. Closures capture *Proxy in internal/app and take
// p.mu / SnapshotRuntime internally, so this package never touches locks or
// reload-owned state directly. Functions returning maps/slices derived from
// reload-owned state must return copies — never live map references.
type Ports struct {
	// refreshJobs is the Service-owned async models-refresh registry. New
	// initializes it per Service so tests and daemons never share job state.
	refreshJobs *modelsRefreshJobs
	// ConfigFile returns the daemon config path (flag-owned, not
	// reload-owned). A nil func reports the empty path.
	ConfigFile func() string

	// Config returns a shallow copy of the current generation's config; the
	// Providers/Routes maps are generation-immutable and read-only to callers.
	Config func() *configdomain.Config
	// ProviderConfig resolves one provider entry from the current generation.
	ProviderConfig func(name string) (configdomain.Provider, bool)
	// ProviderConfigs returns a fresh map copy of the current generation's
	// provider entries.
	ProviderConfigs func() map[string]configdomain.Provider
	// LogFile returns the current generation's configured log path.
	LogFile func() string

	// DashboardState captures one generation-consistent dashboard snapshot:
	// exactly one runtime Manager dashboard read under one root read lock,
	// with the schedule preview derived from that same capture (the schedule
	// projection is shared with the proxy's /debug/schedule surface and stays
	// composition-root owned).
	DashboardState func(now time.Time) DashboardState

	// RequestLogDirectory reports the request-log directory ("" when the
	// request log is disabled).
	RequestLogDirectory func() string
	// MCPRequestLogDirectory reports the split MCP stream's directory
	// ("" when request_log.mcp_split is off or the request log is disabled).
	// kind=mcp queries and detail fallthroughs route there instead of the
	// requests- stream.
	MCPRequestLogDirectory func() string
	// MCPState returns the detached MCP gateway state (config shape + live
	// session gauges) for the /api/mcp projection. Nil = MCP surface reports
	// empty.
	MCPState func() MCPState
	// RequestLogIndex returns the process-lifetime tailing SQLite index over
	// the request-log directory (nil when the request log is disabled or the
	// index failed to open). The index is set once at startup and never
	// swapped, so the closure needs no lock. Read paths fall back to directory
	// scans when it is nil.
	RequestLogIndex func() *requestlog.Indexer
	// TokenUsage returns the token counter snapshot (nil when disabled).
	TokenUsage func() map[obscounters.TokenKey]obscounters.TokenUsage
	// AgentUsage returns the agent counter snapshot (nil when disabled) —
	// the cumulative agent-dimension counterpart of TokenUsage.
	AgentUsage func() map[obscounters.AgentKey]obscounters.AgentCount
	// TokenUsageRange/AgentUsageRange aggregate persisted minute buckets with
	// from <= minute <= to (either bound <= 0 unbounded) — the range
	// counterparts backing the /api/tokens time selector (empty maps, nil
	// error, when the store is disabled).
	TokenUsageRange func(from, to int64) (map[observestats.Key]observestats.Counters, error)
	AgentUsageRange func(from, to int64) (map[observestats.AgentKey]observestats.AgentCounters, error)
	// StatsSince returns the oldest persisted bucket minute across both stats
	// tables (unix seconds, 0 when empty) — the anchor for the cumulative
	// usage "Since" label.
	StatsSince func() int64
	// StatsRange/AgentStats/Analytics query the stats store; the closures
	// return empty (non-nil) slices when the store is disabled. Analytics
	// reads the (provider, model) calendar buckets; AnalyticsAgents is the
	// agent-dimension form over agent_buckets. AnalyticsAgentNames lists
	// the window's distinct agents (the /api/analytics suggestion facet).
	StatsRange          func(from, to int64, provider, model string, bucketSecs int64) ([]observestats.Bucket, error)
	AgentStats          func(from, to int64, agent, provider, model string, bucketSecs int64) ([]observestats.AgentBucket, error)
	Analytics           func(from, to int64, provider, model, granularity string) ([]observestats.AnalyticsBucket, error)
	AnalyticsAgents     func(from, to int64, agent, provider, model, granularity string) ([]observestats.AnalyticsBucket, error)
	AnalyticsAgentNames func(from, to int64, provider, model string) []string
	// MCPAnalytics queries persisted MCP usage buckets for the
	// /api/mcp/analytics endpoint. The closure returns an empty slice and nil
	// error when the stats store is disabled; store errors are returned as-is.
	// The second return carries the per-tool (name, tool) dimension.
	MCPAnalytics func(from, to int64, granularity, name, tool string) ([]observestats.MCPBucketRow, []observestats.MCPToolBucketRow, error)
	// Pins returns the active pins (expired ones already dropped).
	Pins func() map[string]PinState
	// ModelCapsSnapshot returns the startup protocol probe's detached
	// per-provider model capability matrix (empty, non-nil map when nothing
	// was probed yet). The ModelStore owns its own leaf lock, so the closure
	// does not take p.mu.
	ModelCapsSnapshot func() map[string]runtimewire.ProviderModelCaps
	// ModelsCatalogCache loads the models.dev cache from disk — never a
	// network refresh — memoized on the file's (mtime, size) so the Status
	// page's 5s /api/models poll costs one stat per tick (catalog.DiskCache,
	// owned by the composition root). Nil degrades to the zero catalog status.
	ModelsCatalogCache func(path string) *catalog.Catalog
	// Pricing returns the pricing catalog (immutable after publication), a
	// detached copy of the configured overrides, and the provider alias map
	// (pricing.AliasKey(provider, upstreamModel) → exposed name).
	Pricing func() (catalog *pricing.Catalog, overrides map[string]pricing.Override, aliases map[string]string)

	// ResetStats clears request counters and persisted stats.
	ResetStats func() error
	// ResetHealth clears circuit/model-lock health for one provider (or all
	// when name is empty) and reports the cleared entries.
	ResetHealth func(name string) (cleared []string, locks int)
	// FreezeHealth marks one provider as operator-frozen — excluded from
	// scheduling until ResetHealth — and reports the matched entries. Unlike
	// ResetHealth, freeze always requires an explicit name (pooled parent =
	// all its virtual accounts); an empty name matches nothing. known is the
	// universe of runtime provider keys; a nil known lets the composition root
	// derive it from the current generation (config names + pooled virtual
	// account keys) under the same lock as the parentOf read.
	FreezeHealth func(name string, known []string) (frozen []string)
	// SetModelDisabled toggles the operator disabled-model override for one
	// (provider, model): disabled targets are dropped from scheduling and
	// from the exposed /v1/models list. Persisted by the composition root
	// (disabled_models.json) — survives reloads, restarts and model refreshes
	// (unlike pins, which stay memory-only). The port error is the persist
	// failure: the in-memory toggle is already live, the error tells the
	// caller the NEXT process would not keep it.
	SetModelDisabled func(provider, model string, disabled bool) error
	// DisabledModels projects the override as a detached, sorted provider →
	// models map for GET /api/models.
	DisabledModels func() map[string][]string
	// Quota* drive the background quota tracker; QuotaEnabled reports whether
	// the tracker exists at all (degenerate configs run without one).
	QuotaEnabled func() bool
	QuotaPollOne func(name string) bool
	// QuotaHasProvider reports whether name is a provider the tracker polls,
	// so callers can tell an unknown key apart from a failed (kept) sync.
	QuotaHasProvider func(name string) bool
	QuotaPollAll     func(now time.Time)
	QuotaPersist     func() error
	// SetPin pins a route to one provider; ok is false when the route is
	// unknown or the provider is not one of its targets.
	SetPin func(route, provider string, ttl time.Duration) (expiresAt time.Time, ok bool)
	// ClearPin removes a route pin.
	ClearPin func(route string) bool
	// Reload hot-reloads the config file. A *ReloadAppliedWarning error means
	// the new generation is live but runtime-state durability is degraded;
	// any other error means the runtime kept the old generation.
	Reload func(configFile string) error
	// ProbeRuntime captures config and provider implementations from exactly
	// one runtime snapshot, so an account probe can never pair one config
	// generation with another generation's impl.
	ProbeRuntime func() (cfg *configdomain.Config, providers map[string]provider.Provider)
	// RouteProbeImpl resolves one provider's probe implementation the way the
	// forward path binds credentials: the parent impl, or the first pooled
	// virtual account's impl when pooled (nil when unavailable). Used by the
	// route-target probe (TestRoute, the `test <model>` daemon twin).
	RouteProbeImpl func(name string) provider.Provider
	// ProbeMCP runs the MCP handshake against one mcp: server through its
	// configured credentials (implemented by the composition root, which owns
	// the credential injection and stdio spawning; internal/admin must not
	// import internal/mcp). Network I/O happens after the port's own snapshot
	// discipline, never under a lock.
	ProbeMCP func(ctx context.Context, name string) (appapi.MCPProbeResult, error)
	// LocateGuardHits re-runs guard detection over one persisted request body
	// and returns located, display-ready matches (masked snippets, never raw
	// secret bytes) for the security-explain surface. Implemented by the
	// composition root, which owns the current-generation guard scanner;
	// internal/admin must not import internal/guard (archtest DAG).
	LocateGuardHits func(body []byte, kind string, names []string) ([]appapi.SecurityMatch, error)
	// AdjudicationBlocks snapshots the persisted guard-adjudication session
	// blocks (nil = channel absent; the service reports an empty list).
	AdjudicationBlocks func() []appapi.SecurityBlock
	// AdjudicationUnblock removes one session block (false = not blocked).
	// The removal cascades the operator's risk judgment to the content
	// behind the verdict (see adjudicate.Service.Unblock).
	AdjudicationUnblock func(sessionID string) bool
	// AdjudicationAllowed snapshots the operator content overrides.
	AdjudicationAllowed func() []appapi.SecurityAllowed
	// AdjudicationDisallow revokes one content override (false = not found).
	AdjudicationDisallow func(hash string) bool
	// AdjudicationRecent snapshots the recent-verdict ring, newest first.
	AdjudicationRecent func() []appapi.SecurityAdjudication
	// AdjudicationStats reports the channel's LLM usage (calls + tokens).
	AdjudicationStats func() appapi.SecurityAdjudicationStats
	// AdjudicationEnabled reports whether guard.adjudicate is currently on
	// (the current generation's switch; nil = off).
	AdjudicationEnabled func() bool
	// ModelRefreshRuntime captures config, pooled implementation, probe policy
	// and the upstream ledger together. ModelCapsReplace/ModelUpstreamReplace
	// only accept the captured endpoint fingerprint.
	ModelRefreshRuntime  func(name string) ModelRefreshRuntime
	ModelCapsReplace     func(name, fingerprint string, models map[string]runtimewire.ModelProtocols) bool
	ModelUpstreamReplace func(name, fingerprint string, upstream map[string]runtimewire.ModelUpstream) bool

	// Login constructor seams. Production wires the login package defaults;
	// tests point them at stub endpoints after construction.
	NewAqpClient    func(storePath string) *login.AqpClient
	NewCodexOptions func() *login.CodexLoginServerOptions

	// HomeDir returns the user's home directory root for takeover operations
	// (user template dir <home>/.model-proxy/takeover-templates and the
	// models.dev catalog cache). A nil func or empty result falls back to
	// accounts.HomeDir(). Tests inject t.TempDir() so takeover never touches
	// the real HOME.
	HomeDir func() string
	// TakeoverAuthenticatedProviders projects which config-level providers
	// can authenticate right now (the same offline AuthReady projection a
	// takeover run prunes by), computed ONCE per config generation and
	// cached by the composition root: the takeover read/preview endpoints
	// resolve it on every request (the template editor previews on a
	// sub-second debounce) and a full BuildProviders pass costs a pool load
	// plus an AuthReady per provider — keychain mode spawns one security
	// subprocess per account field. The returned map is shared cache state
	// and must be treated as read-only. A nil func degrades to computing
	// the set per call via takeover.AuthenticatedProviders (tests).
	TakeoverAuthenticatedProviders func() map[string]bool
}

// ModelRefreshRuntime is an immutable, single-generation model refresh input.
type ModelRefreshRuntime struct {
	Config      *configdomain.Config
	Provider    provider.Provider
	Fingerprint string
	Client      *http.Client
	// Disabled is the provider's operator disabled-model set (the runtime
	// Manager projection). Disabled models are not probed by the refresh;
	// they ride along in the kept list and their stored verdicts are
	// preserved verbatim in the cache replace.
	Disabled map[string]bool
	// StoredModelCaps reads one model's currently stored verdict matrix —
	// the cache-preservation seam for disabled models (not probed ≠ dropped).
	// Nil-safe: a nil seam reports no entry.
	StoredModelCaps func(model string) (runtimewire.ModelProtocols, bool)
	// Upstream is the provider's upstream listing ledger captured in the same
	// generation. The async job diffs and updates this snapshot without
	// re-reading reload-owned runtime state.
	Upstream map[string]runtimewire.ModelUpstream
}

// DashboardState is one generation-consistent capture behind Dashboard. Every
// field derives from a single root read lock plus the process-lifetime
// counter/cache leaves, so config and runtime state cannot cross generations.
type DashboardState struct {
	Listen        string
	RouteWarnings []string
	Runtime       runtimestate.DashboardSnapshot
	QuotaEnabled  bool
	StartedAt     time.Time
	Counters      map[string]obscounters.ProviderMetricsSnapshot
	// Schedule is the schedule preview JSON derived from Runtime by the
	// composition root (shared with /debug/schedule).
	Schedule []byte
	// QuotaSyncErrs is the quota tracker's record of each key's most recent
	// FAILED sync (nil when none / quota disabled). The Runtime snapshot keeps
	// the last-known-good quotas on failure, so this is the only place the
	// failure itself is visible; Dashboard attaches it to the quota entries as
	// SyncErr/SyncErrAt, and the composition root feeds its credential-class
	// projection into the schedule preview.
	QuotaSyncErrs map[string]runtimestate.QuotaSyncError
}

// PinState is the detached projection of one active route pin.
type PinState struct {
	Provider  string
	ExpiresAt time.Time
}

// ReloadAppliedWarning marks a reload that applied the new generation but
// degraded runtime-state durability. The composition root converts its own
// applied-warning error into this type at the port boundary; the message
// format is part of the HTTP surface and must stay stable.
type ReloadAppliedWarning struct{ Err error }

func (e *ReloadAppliedWarning) Error() string { return "reload applied with warning: " + e.Err.Error() }
func (e *ReloadAppliedWarning) Unwrap() error { return e.Err }

// Service is the Web admin application service consumed by internal/web
// through appapi.ReadAPI / appapi.CommandAPI. It owns projection from
// root-private runtime values to JSON-safe DTOs and all credential/config
// mutations; it does not own HTTP routing, sessions, or locks.
type Service struct {
	ports Ports
}

// New builds the admin service around the given composition-root ports.
func New(ports Ports) *Service {
	if ports.refreshJobs == nil {
		ports.refreshJobs = newModelsRefreshJobs()
	}
	return &Service{ports: ports}
}

func (s *Service) currentConfigFile() string {
	if s == nil || s.ports.ConfigFile == nil {
		return ""
	}
	return s.ports.ConfigFile()
}

// homeDir resolves the disk root for every admin surface that touches user
// files (models.dev cache, takeover dirs, account pools): the HomeDir port
// when set to a non-empty value, the real user home otherwise. Tests inject
// t.TempDir() so those surfaces stay hermetic.
func (s *Service) homeDir() string {
	if s.ports.HomeDir != nil {
		if h := s.ports.HomeDir(); h != "" {
			return h
		}
	}
	return accounts.HomeDir()
}
