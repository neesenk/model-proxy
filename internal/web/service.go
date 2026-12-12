// service.go owns the Web admin application service: AdminService projects
// detached runtime snapshots into JSON-safe DTOs and executes all
// credential/config mutations. Runtime state and mutations enter through Ports
// so internal/web never imports the composition root.
package web

import (
	"context"
	"net/http"
	"time"

	"model-proxy/internal/accounts"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/login"
	obscounters "model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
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
	// refreshJobs is the AdminService-owned async models-refresh registry. New
	// initializes it per AdminService so tests and daemons never share job state.
	refreshJobs *modelsRefreshJobs
	// ConfigFile returns the daemon config path (flag-owned, not
	// reload-owned). A nil func reports the empty path.
	ConfigFile func() string

	// Config returns a shallow copy of the current generation's config; the
	// Providers/Routes maps are generation-immutable and read-only to callers.
	Config func() *configdomain.Config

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
	MCPState func() MCPSurface
	// RequestLogIndex is the process-lifetime write-through SQLite index over
	// the request-log directory (nil when disabled or open failed).
	RequestLogIndex *requestlog.Index
	// MCPRequestLogIndex is the SQLite index over the split MCP request-log
	// directory when request_log.mcp_split is on (nil otherwise).
	MCPRequestLogIndex *requestlog.Index
	// TokenUsage returns the token counter snapshot (nil when disabled).
	TokenUsage func() map[obscounters.TokenKey]obscounters.TokenUsage
	// AgentUsage returns the agent counter snapshot (nil when disabled) —
	// the cumulative agent-dimension counterpart of TokenUsage.
	AgentUsage func() map[obscounters.AgentKey]obscounters.AgentCount
	// Stats is the process-lifetime SQLite usage-bucket store (nil when stats
	// persistence is disabled). Set once at startup and never swapped, so read
	// paths query it directly without a lock.
	Stats        *observestats.Store
	MCPAnalytics func(from, to int64, granularity, name, tool string) ([]observestats.MCPBucketRow, []observestats.MCPToolBucketRow, error)
	// Pins returns the active pins (expired ones already dropped).
	Pins func() map[string]PinState
	// ModelCapsSnapshot returns the startup protocol probe's detached
	// per-provider model capability matrix (empty, non-nil map when nothing
	// was probed yet). The ModelStore owns its own leaf lock, so the closure
	// does not take p.mu.
	ModelCapsSnapshot func() map[string]runtimewire.ProviderModelCaps
	// Pricing returns the pricing catalog (immutable after publication), a
	// detached copy of the configured overrides, and the provider alias map
	// (catalog.PriceAliasKey(provider, upstreamModel) → exposed name).
	Pricing func() (catalog *catalog.PriceCatalog, overrides map[string]catalog.PriceOverride, aliases map[string]string)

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
	ProbeMCP func(ctx context.Context, name string) (MCPProbeResult, error)
	// ModelRefreshRuntime captures config, pooled implementation, probe policy
	// and the upstream ledger together. ModelCapsReplace/ModelUpstreamReplace
	// only accept the captured endpoint fingerprint.
	ModelRefreshRuntime  func(name string) ModelRefreshRuntime
	ModelCapsReplace     func(name, fingerprint string, models map[string]runtimewire.ModelProtocols) bool
	ModelUpstreamReplace func(name, fingerprint string, upstream map[string]runtimewire.ModelUpstream) bool

	// Login constructor seams. Production wires the login package defaults;
	// tests point them at stub endpoints after construction.
	NewAqpClient    func() *login.AqpClient
	NewCodexOptions func() *login.CodexLoginServerOptions

	// HomeDir returns the user's home directory root for takeover operations
	// (built-in client config paths and the models.dev catalog cache). A nil
	// func or empty result falls back to accounts.HomeDir(). Tests inject
	// t.TempDir() so takeover never touches the real HOME.
	HomeDir func() string
	// TakeoverAuthenticatedProviders projects which config-level providers
	// can authenticate right now (the same offline AuthReady projection a
	// takeover run prunes by), computed ONCE per config generation and
	// cached by the composition root: the takeover read/preview endpoints
	// resolve it on every request, and a full BuildProviders pass costs a
	// pool load plus an AuthReady per provider — keychain mode spawns one
	// security subprocess per account field. The returned map is shared
	// cache state and must be treated as read-only. A nil func degrades to
	// computing the set per call via takeover.AuthenticatedProviders (tests).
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

// AdminService is the Web admin application service consumed by Server. It
// owns projection from root-private runtime values to JSON-safe DTOs and all
// credential/config mutations; it does not own HTTP routing, sessions, or locks.
type AdminService struct {
	ports         Ports
	modelsCatalog *catalog.DiskCache
}

// NewAdminService builds the admin service around the given composition-root ports.
func NewAdminService(ports Ports) *AdminService {
	if ports.refreshJobs == nil {
		ports.refreshJobs = newModelsRefreshJobs()
	}
	return &AdminService{
		ports:         ports,
		modelsCatalog: catalog.NewDiskCache(),
	}
}

func (s *AdminService) providerConfig(name string) (configdomain.Provider, bool) {
	if s.ports.Config == nil {
		return configdomain.Provider{}, false
	}
	cfg := s.ports.Config()
	if cfg == nil {
		return configdomain.Provider{}, false
	}
	p, ok := cfg.Providers[name]
	return p, ok
}

func (s *AdminService) providerConfigs() map[string]configdomain.Provider {
	if s.ports.Config == nil {
		return nil
	}
	cfg := s.ports.Config()
	if cfg == nil {
		return nil
	}
	return cfg.Providers
}

func (s *AdminService) currentConfigFile() string {
	if s == nil || s.ports.ConfigFile == nil {
		return ""
	}
	return s.ports.ConfigFile()
}

// homeDir resolves the disk root for every admin surface that touches user
// files (models.dev cache, takeover dirs, account pools): the HomeDir port
// when set to a non-empty value, the real user home otherwise. Tests inject
// t.TempDir() so those surfaces stay hermetic.
func (s *AdminService) homeDir() string {
	if s.ports.HomeDir != nil {
		if h := s.ports.HomeDir(); h != "" {
			return h
		}
	}
	return accounts.HomeDir()
}
