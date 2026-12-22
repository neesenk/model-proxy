// proxy.go — Proxy state (generationState/processServices) and its construction, close, and process-lifetime component wiring.
package app

import (
	"context"
	"fmt"
	"model-proxy/internal/accounts"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	mcpkg "model-proxy/internal/mcp"
	observealert "model-proxy/internal/observe/alert"
	obscounters "model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/protocol"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
	"model-proxy/internal/routing"
	runtimestate "model-proxy/internal/runtime"
	runtimewire "model-proxy/internal/runtime/wirecap"
	"model-proxy/internal/upstreamproxy"
	"model-proxy/internal/webauth"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// generationState holds everything swapped as one reload generation under p.mu
// (proxy_reload.go's locked section is the swap definition). Embedded in Proxy
// so promoted selectors (p.cfg, p.providers, ...) stay unchanged.
type generationState struct {
	cfg       *configdomain.Config
	providers map[string]provider.Provider // provider name → Provider (shared)

	// Credential-pool unrolling (buildProviders). For a pooled parent,
	// poolIndex[parent] = its sorted virtual ids ("name#<id>") and parentOf is
	// the inverse. Guards: same as generationState — rebuilt on reload under
	// p.mu; pool spread is owned by runtimeState.
	poolIndex      map[string][]string        // parent name → sorted virtual ids
	parentOf       map[string]string          // virtual id → parent name
	expandedRoutes map[string][]configdomain. // exposed model → expanded targets (explicit + derived)
			RouteTarget
	routeKeys     map[string]bool            // key set of expandedRoutes; generation-owned, shared by the scheduling hot path
	derivedRoutes map[string][]configdomain. // exposed model → targets auto-aggregated from provider model lists (for names not in cfg.Routes)
			RouteTarget
	routeWarnings []string // routing hazard warnings; surfaced in `models` CLI + /api/status

	// adminAuth/apiKeys are the S2 optional-auth sources (webauth), swapped on
	// reload with the config generation. Atomic pointers so the request path
	// reads them without the repository lock.
	adminAuth atomic.Pointer[webauth.Source]
	apiKeys   atomic.Pointer[webauth.Source]
}

// processServices holds process-lifetime services that survive reload.
// Embedded in Proxy so promoted selectors (p.metrics, p.reqLog, ...) stay
// unchanged.
type processServices struct {
	lifecycle        *runtimestate.Lifecycle
	runtimeState     runtimestate.Manager
	client           *http.Client
	quota            *runtimestate.QuotaTracker    // background quota poller; nil only in degenerate tests
	metrics          *obscounters.MetricsStore     // request counters (atomic); nil only in degenerate tests
	tokens           *obscounters.TokenCounter     // SSE-scanned token usage; nil only in degenerate tests
	agents           *obscounters.AgentCounter     // per-agent (UA) request/token counters; nil only in degenerate tests
	stats            *observestats.Store           // SQLite persistence for per-minute buckets; nil in tests (runtime services open it)
	flusher          *observestats.Flusher         // per-minute diff loop; nil in tests (runProxy starts it)
	reqLog           *requestlog.Logger            // per-request access log (full bodies); nil = disabled (default) or init failure
	reqLogStarted    bool                          // lifecycle owns loop/shutdown only when started by startRuntimeServices
	reqLogIndex      *requestlog.Index             // write-through SQLite index over the request log; nil = disabled or open failed
	mcpReqLog        *requestlog.Logger            // split MCP stream (kind="mcp" records) when request_log.mcp_split is on; nil = MCP records share reqLog
	mcpReqLogIndex   *requestlog.Index             // write-through SQLite index over the split MCP stream; nil = mcp_split off or open failed
	mcpReqLogStarted bool                          // lifecycle owns the split stream's loop/shutdown only when started by startRuntimeServices
	mcpSessions      *mcpkg.SessionTable           // /mcp/ gateway session table (local→upstream session + pinned account); process-lifetime cross-generation state, lazy expiry, never serialized or logged
	mcpRR            atomic.Uint64                 // /mcp/ account round-robin counter for sessionless requests
	mcpStdio         *mcpStdioRegistry             // /mcp/ stdio children (one per session/sub-session); killed on session eviction and Close
	mcpStats         *obscounters.MCPStats         // /mcp/ per-name call counters (process-lifetime in-memory counters, also fed to the persistent mcp_buckets flusher; deliberately separate from the LLM metrics pipeline)
	responsesState   *protocol.ResponsesStateStore // previous_response_id replay for Responses clients bridged to stateless backends
	events           *obscounters.Hub              // live request monitor fan-out hub (SSE /api/events); always non-nil
	alerts           *observealert.Manager         // background operational alert dispatcher (SeaTalk notification-service); nil until StartRuntimeServices (or test injection)
	alertStorePath   string                        // optional override for ~/.model-proxy/alert.json (empty = config.AlertStorePath; tests inject isolated paths)
	catalog          *catalog.Catalog              // models.dev metadata (context window + modalities) for request-aware routing; survives reload; refreshed async best-effort; nil = unavailable, degrade gracefully
	// Catalog refresh state, guarded by p.mu like catalog: the background
	// refresh's single-flight flag, when a failed refresh may be retried, and
	// how many in a row failed — for the line that reports the streak's end.
	catalogRefreshing bool
	catalogRetryAt    time.Time
	catalogFailures   int
	// Pricing state (guarded by Proxy.pricingMu, the cross-group lock): the
	// catalog handed to request paths — the last refresh's result, else the
	// disk cache seeded at boot — the background refresh's single-flight
	// flag, the failure backoff, and the refresh description (endpoint, cache
	// file, TTL) that state was computed for. Never fetched on a request.
	pricing           *catalog.PriceCatalog
	pricingRefreshing bool
	pricingRetryAt    time.Time
	pricingKey        string

	// Upstream proxy resolution (internal/upstreamproxy): the resolver caches
	// OS system-proxy detection once per process; the transport pool is keyed
	// by effective proxy identity and survives reload like the default client.
	proxyResolver *upstreamproxy.Resolver
	transportsMu  sync.Mutex
	transports    map[string]*http.Transport

	wireProbe bool
	// keyRefreshBeat is the provider key refresh loop's beat (zero = the
	// providerKeyRefreshBeat constant; tests shorten it). Set before
	// StartRuntimeServices admits the loop, never changed afterwards.
	keyRefreshBeat time.Duration
	// The catalog refresh loop's settings (zero = the code constants; tests
	// shorten them). Same discipline as keyRefreshBeat.
	catalogBeat         time.Duration
	catalogBackoff      time.Duration
	catalogFetchTimeout time.Duration
	// Model-level protocol capabilities (chat/anthropic/responses per model),
	// persisted in their own model_caps.json (path derived from the quota
	// state path). Same leaf-lock + survives-reload discipline as wireCaps.
	modelCaps     runtimewire.ModelStore
	modelCapsPath string
	// modelCapsFileBaseline is the mtime (UnixNano) of the on-disk
	// model_caps.json state the in-memory ModelStore was last derived from —
	// recorded at boot restore and at every reload re-read — or of the
	// daemon's own last successful persist. An async persist whose target
	// file is NEWER than this baseline skips the write: a CLI `models
	// refresh` (or any external writer) published fresher verdicts, and
	// overwriting them with the daemon's older snapshot would resurrect the
	// split-brain the reload re-read fixed. Atomic: written by boot/reload
	// (outside p.mu), read+updated by the quota-tracked persist goroutine.
	modelCapsFileBaseline atomic.Int64
	// modelCapsPersistMu serializes the daemon-side model_caps.json critical
	// sections: persistModelCapsNow's stat→adopt/save→re-baseline, and
	// reload's re-read+re-baseline. Two async persists interleaving could
	// otherwise see the file written by their OWN earlier critical section as
	// "newer than baseline" (the baseline note lags the rename; a zero
	// baseline accepts any file) and adopt their own stale snapshot back over
	// in-memory verdicts — erasing probe results that landed in between (the
	// CI TransientFailure flake). Lock order: never acquire p.mu while holding
	// this — the guarded sections touch only the file and atomics (the
	// adoption path's cfgSnapshot takes p.mu.RLock; reload's guarded section
	// runs before its p.mu.Lock).
	modelCapsPersistMu sync.Mutex
	// wireProbeMu serializes wire/model probe passes (TryLock/Lock in
	// runWireProbePass). Rapid SIGHUP storms each dispatch a pass; unserialized
	// passes probe the same rate-limited upstreams concurrently, stacking 429
	// bursts (the observed BigModel "? unknown" flapping). A queued pass
	// re-reads the current generation at its own start, so serializing never
	// probes a stale one.
	wireProbeMu sync.Mutex
	// wireProbePending marks that ONE follow-up probe pass is already queued
	// behind the running one (runWireProbePass's single-flight coalescing):
	// further dispatches return immediately instead of stacking a full pass
	// per SIGHUP onto the quota poller WaitGroup.
	wireProbePending atomic.Bool
	// wireProbeRetryMu/Pending serialize the outer transient-retry chain with
	// the same single-flight + one coalesced follower discipline as each pass.
	wireProbeRetryMu      sync.Mutex
	wireProbeRetryPending atomic.Bool
	// Operator disabled-model override's persistence (disabled_models.json,
	// same state directory as model_caps.json). The runtime Manager owns the
	// live set; this path + mutex own the file rewrite after every toggle
	// (see model_disable_store.go).
	disabledModelsPath string
	disabledModelsMu   sync.Mutex
}

// Proxy holds the compiled provider instances + the config.
type Proxy struct {
	mu               sync.RWMutex  // guards generationState across reload (held by handler for the request)
	configGeneration atomic.Uint64 // incremented on every successful reload
	generationState
	processServices
	// pricingMu guards the pricing state in processServices (pricing,
	// pricingRefreshing, pricingRetryAt, pricingKey): a cross-group lock, so
	// it lives here like mu.
	pricingMu sync.Mutex
	// pricingLoader refreshes the pricing catalog OFF the request path
	// (production: catalog.EnsureFreshPricing; hand-built test proxies leave it nil
	// and stay offline, like catalogLoader).
	pricingLoader func(catalog.RefreshOptions) (*catalog.PriceCatalog, error)
	closeOnce     sync.Once
	// catalogLoader loads the models.dev catalog off the request path (boot,
	// and reload's best-effort refresh). Production wiring is
	// catalog.EnsureFresh over configdomain.ModelsCatalogRefreshOptions, set
	// once by NewProxyWithStatePath before any goroutine can read it; tests
	// replace it so a load never reaches the real network or writes the
	// shared test HOME.
	catalogLoader func(catalog.RefreshOptions) (*catalog.Catalog, error)
	// pprofEnabled (MP_PPROF=1 at construction) exposes /debug/pprof/ on the
	// proxy handler for live profiling. Opt-in: profiles can carry request
	// data in heap samples, so the endpoint is off by default.
	pprofEnabled bool
}

// applyAuthSources swaps the S2 auth sources to match a config generation.
// Sources cache their token files internally (webauth cacheTTL), so swapping
// here only re-points at (possibly changed) paths. Caller holds p.mu on
// reload; the constructor calls it before serving.
// implOrFirstPooled resolves name's runtime impl from the given maps, falling
// back to the first pooled virtual's impl: the forward path binds the first
// virtual's credentials, so probe/refresh passes must use the same impl.
func implOrFirstPooled(provs map[string]provider.Provider, poolIndex map[string][]string, name string) provider.Provider {
	impl := provs[name]
	if impl == nil {
		if vids := poolIndex[name]; len(vids) > 0 {
			impl = provs[vids[0]]
		}
	}
	return impl
}

// bindStopToCancel cancels ctx when the stop channel closes (or ctx finishes
// by other means); the watcher goroutine exits on either arm, so nothing
// leaks. Callers needing a shutdown grace window keep their own watcher.
func bindStopToCancel(ctx context.Context, cancel context.CancelFunc, stop <-chan struct{}) {
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
}

func (p *Proxy) applyAuthSources(cfg *configdomain.Config) {
	p.adminAuth.Store(webauth.NewSource(cfg.Web.Auth.AdminTokenFile))
	p.apiKeys.Store(webauth.NewSource(cfg.Web.Auth.APIKeysFile))
}

func NewProxy(cfg *configdomain.Config) *Proxy {
	home, _ := os.UserHomeDir()
	p := NewProxyWithStatePath(cfg, filepath.Join(home, ".model-proxy", "quota_state.json"))
	// Production only: probe wire capabilities asynchronously at boot (the
	// injectable constructor leaves probing off; tests drive it synchronously).
	p.wireProbe = true
	p.startWireCapProbe()
	return p
}

// NewProxyWithStatePath is the injectable constructor used by tests so every
// Proxy owns an isolated state file before the tracker loads or starts.
func NewProxyWithStatePath(cfg *configdomain.Config, qpath string) *Proxy {
	// Apply the configured credentials mode (`credentials:`) before any pool
	// I/O: the account store and the web/login save paths resolve stores through
	// the accounts process default. Reload re-applies per config.
	accounts.SetProcessCredentialsMode(cfg.CredentialsMode())
	// Publish the config-level global proxy for the automatic chain
	// (env → system → direct) used by non-forwarding outbound calls
	// (usage/quota/login/pricing). Reload re-publishes it per generation.
	upstreamproxy.SetDefaultProxy(cfg.Proxy)
	built := providerbuild.BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), providerbuild.BuildOpts())
	transport := newUpstreamTransport(http.ProxyFromEnvironment)
	p := &Proxy{
		generationState: generationState{
			cfg:       cfg,
			providers: built.Providers,
			poolIndex: built.PoolIndex,
			parentOf:  built.ParentOf,
		},
		processServices: processServices{
			lifecycle:     runtimestate.NewLifecycle(),
			client:        &http.Client{Timeout: 0, Transport: transport},
			proxyResolver: upstreamproxy.NewResolver(),
			transports:    map[string]*http.Transport{},
		},
		// Read once here (not per request): MP_PPROF=1 turns on /debug/pprof/.
		pprofEnabled:  os.Getenv("MP_PPROF") == "1",
		catalogLoader: catalog.EnsureFresh,
		pricingLoader: catalog.EnsureFreshPricing,
	}
	p.runtimeState.ReplaceGeneration(1, providerKeySet(built.Providers))
	p.configGeneration.Store(1)
	p.applyAuthSources(cfg)
	// MCP gateway session table: reload must not drop live client sessions;
	// entries pin their account by id and fail closed later if a new generation removes it.
	p.mcpSessions = mcpkg.NewSessionTable(512, 30*time.Minute)
	// Stdio children die with their session (TTL/LRU/DELETE) via the table's
	// eviction callback; Proxy.Close reaps the rest.
	p.mcpStdio = newMCPStdioRegistry()
	p.mcpSessions.SetOnEvict(p.mcpOnMCPSessionEvict)
	p.mcpStats = obscounters.NewMCPStats()
	p.derivedRoutes = routing.DeriveRoutesFrom(cfg)
	p.expandedRoutes = p.buildExpandedRoutes(authNotReady(built.Providers))
	p.routeKeys = routeKeySet(p.expandedRoutes)
	// Config-time routing hazards (reasoning-replay models behind conversion,
	// missing protocol: on hint providers): appended to the warnings channel
	// (/api/status + `models` CLI) AND logged — the operator should see them at
	// boot, not only when they open the dashboard.
	if hw := routing.ConfigRoutingWarnings(cfg, p.expandedRoutes); len(hw) > 0 {
		p.routeWarnings = append(p.routeWarnings, hw...)
		for _, w := range hw {
			logx.Warnf("[startup] ⚠ %s", w)
		}
	}
	// The tracker reads cfg/providers asynchronously via the snapshot closures
	// (each takes p.mu.RLock), so reloads are picked up without recreating it.
	p.quota = runtimestate.NewQuotaTracker(qpath,
		func() *configdomain.Config { return p.cfgSnapshot() },
		func() map[string]provider.Provider { return p.providerSnapshot() },
		&p.runtimeState)
	p.quota.Generation = p.configGeneration.Load
	p.quota.FullSnapshot = p.snapshotPersistedState
	p.quota.OnSyncOutcome = p.alertQuotaSyncOutcome
	p.quota.Start()
	p.metrics = obscounters.NewMetricsStore()
	// SSE token counter. Persistence (baseline restore + per-minute flush) is
	// projected by statsFlusher into internal/observe/stats.Store, opened only
	// by lifecycle services so direct-NewProxy tests stay in-memory.
	p.tokens = obscounters.NewTokenCounter()
	// Per-agent counters (detected from the client UA). Flushed alongside the
	// minute buckets by the same flusher; nil-stats tests keep them in-memory.
	p.agents = obscounters.NewAgentCounter()
	p.responsesState = protocol.NewResponsesStateStore(protocol.ResponsesStatePath(qpath))
	p.modelCapsPath = runtimewire.ModelCapsPath(qpath)
	// Live request monitor hub (SSE /api/events). Always on — empty unless a Web
	// UI client subscribes; publish is non-blocking so it never stalls forward.
	p.events = obscounters.NewHub()
	// Seed the operator disabled-model override from disabled_models.json
	// (same state directory as the quota state). This is the restart/refresh
	// survival path for the Web Status→Models toggles: reload keeps the set in
	// memory, a fresh process re-seeds from here. Not fingerprint-gated —
	// see runtime/disabled_file.go for the reasoning.
	p.disabledModelsPath = runtimewire.DisabledModelsPath(qpath)
	if qpath != "" {
		p.alertStorePath = filepath.Join(filepath.Dir(qpath), "alert.json")
	}
	p.seedDisabledModels()
	// Restore the per-route sticky selections persisted before the last restart,
	// so the proxy resumes parking on the same providers (prompt-cache-friendly).
	// Gated like the health restore below: a file with a MISMATCHING config
	// fingerprint belongs to a different config (or a test binary sharing the
	// state file) — its route→provider parks must not leak over (route names
	// like "m1" collide across configs even when providers don't). Legacy
	// files without a fingerprint keep the historical restore behavior.
	fp := healthConfigFingerprint(cfg)
	fpMatch := p.quota.LoadedHealthFP == "" || p.quota.LoadedHealthFP == fp
	if p.quota.LoadedHealthFP != "" && !fpMatch {
		// Quota snapshots are provider/account observations too. A changed provider
		// identity or endpoint must not inherit the old file's scheduling tier.
		p.quota.ClearForGeneration(p.configGeneration.Load())
	}
	if loaded := p.quota.LoadedSticky; len(loaded) > 0 && fpMatch {
		p.runtimeState.RestoreSticky(loaded)
	}
	// Restore frozen health state (rate-limit/circuit cooldowns, operator
	// freezes, model lockouts, learned param blocklist) persisted before the
	// last restart — ONLY when the file's config fingerprint matches the
	// current config: health is keyed by provider name, so without the gate a
	// different config (or a test binary sharing the state file) would inherit
	// cooldowns onto unrelated same-named providers. Expired cooldowns
	// self-heal by being dropped; operator freezes have no expiry and restore
	// as-is. A restored circuit gets a full failure count so its next failure
	// re-opens it immediately (same semantics as before).
	if loaded := p.quota.LoadedHealth; len(loaded) > 0 && p.quota.LoadedHealthFP != "" && p.quota.LoadedHealthFP == fp {
		p.runtimeState.RestoreHealth(loaded, time.Now(), cfg.Scheduling.Threshold())
	}
	if loaded, err := runtimewire.LoadModelCapsFile(p.modelCapsPath); err != nil {
		logx.Warnf("[modelcaps] %v; starting empty", err)
	} else if len(loaded) > 0 {
		p.modelCaps.Restore(loaded, protocolFingerprints(cfg))
	}
	// Baseline the async-persist skip guard at whatever the boot restore just
	// saw on disk (zero when the file is absent): a CLI refresh writing after
	// this point counts as an external write.
	p.noteModelCapsFileState()
	return p
}

// Close releases every Proxy-owned background component and performs final
// flushes. It is idempotent; lifecycle admission is closed before waiting so a
// concurrent reload cannot add a catalog refresh behind shutdown.
func (p *Proxy) Close() {
	p.closeOnce.Do(p.closeRuntimeServices)
}

// resetStats zeroes all call-statistics state: the in-memory metrics + token
// counters, the persisted SQLite bucket history, and the flusher's diff
// baseline (so the next flush sees zero delta rather than zero-minus-old
// negatives). Drives POST /api/tokens/reset ("reset counters").
func (p *Proxy) resetStats() error {
	// When a flusher exists, delegate to flusher.reset which does the full stats
	// reset (counters + DB + baseline) UNDER the flusher's lock — preventing a
	// concurrent per-minute flush from writing stale deltas to the just-cleared
	// DB (the resetStats vs flush race).
	if p.flusher != nil {
		if err := p.flusher.Reset(); err != nil {
			return fmt.Errorf("reset persisted stats: %w", err)
		}
	} else {
		// Non-flusher path (degenerate tests): clear durable state first. If that
		// fails, keep the in-memory totals so a later restart cannot resurrect a
		// history the user was told had been reset.
		if p.stats != nil {
			if err := p.stats.Reset(); err != nil {
				return fmt.Errorf("reset persisted stats: %w", err)
			}
		}
		if p.metrics != nil {
			p.metrics.Reset()
		}
		if p.tokens != nil {
			p.tokens.Reset()
		}
		if p.agents != nil {
			p.agents.Reset()
		}
		if p.mcpStats != nil {
			p.mcpStats.Reset()
		}
	}
	return nil
}
