// web_adapter.go — Web/admin composition adapter: the transport-owned Web server shell and the Proxy-to-admin narrow copy-by-value ports.
package app

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"model-proxy/internal/accounts"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/login"
	obscounters "model-proxy/internal/observe/counters"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/probe"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
	runtimewire "model-proxy/internal/runtime/wirecap"
	webtransport "model-proxy/internal/web"
	"model-proxy/internal/webauth"
)

// WebServer is the composition adapter around the transport-owned Web server.
// Mutable fields are retained only as construction/test seams; HTTP routing,
// sessions, assets, and background-task ownership live in internal/web.
type WebServer struct {
	server *webtransport.Server
	api    *webtransport.AdminService
	// adminAuth binds the proxy's S2 admin-auth source (reload-swapped); a
	// closure, not a *Proxy retention, keeps the root adapter composition-only.
	adminAuth  func() *webauth.Source
	configFile string
	logFile    string
	events     http.HandlerFunc

	newAqpClientFn  func() *login.AqpClient
	newCodexOptions func() *login.CodexLoginServerOptions
}

func NewWebServer(proxy *Proxy, configFile string) *WebServer {
	runtime := proxy.SnapshotRuntime()
	browserListen := ""
	if runtime.Cfg != nil {
		browserListen = runtime.Cfg.Listen
	}
	server := &WebServer{
		adminAuth:       proxy.adminAuth.Load,
		configFile:      configFile,
		newAqpClientFn:  login.NewAqpClient,
		newCodexOptions: defaultCodexLoginOptions,
	}
	server.api = webtransport.NewAdminService(proxy.adminPorts(
		func() string { return server.configFile },
		func() *login.AqpClient { return server.newAqpClientFn() },
		func() *login.CodexLoginServerOptions { return server.newCodexOptions() },
	))
	// The live SSE stream is served by the web transport's /api/ subtree; the
	// hub itself stays owned by the Proxy (snapshot/event producers publish
	// there), so only the handler is injected. See webtransport.Options.Events.
	server.events = func(w http.ResponseWriter, r *http.Request) {
		obscounters.ServeEvents(proxy.events, w, r)
	}
	transport, err := webtransport.New(webtransport.Options{
		Service:       server.api,
		Version:       Version,
		Events:        server.events,
		AdminAuth:     server.adminAuth,
		BrowserListen: browserListen,
		LogFile:       func() string { return server.logFile },
	})
	if err != nil {
		panic("construct Web transport: " + err.Error())
	}
	server.server = transport
	return server
}

func (server *WebServer) Register(mux *http.ServeMux) {
	server.server.Register(mux)
}

func (server *WebServer) Start() bool {
	return server.server.Start()
}

func (server *WebServer) Close() {
	server.server.Close()
}

// SetLogFile records the daemon log path shown in the UI.
func (server *WebServer) SetLogFile(path string) { server.logFile = path }

// defaultCodexLoginOptions wires production codex OAuth endpoints.
func defaultCodexLoginOptions() *login.CodexLoginServerOptions {
	options := &login.CodexLoginServerOptions{}
	options.Defaults()
	return options
}

// takeoverAuthProvidersCache memoizes providerbuild's offline
// authenticated-provider projection (which config-level providers can
// authenticate right now) per config generation. The takeover read/preview
// endpoints resolve the set on every request — the template editor previews
// on a sub-second debounce — and one computation costs a full BuildProviders
// pass (per-provider pool load + AuthReady; keychain mode spawns one
// security subprocess per account field), so per-request compute is
// untenable. Login/logout and config edits mutate credentials only through a
// reload, which bumps the generation counter and invalidates the cache; the
// set therefore always matches what the running daemon's effective routing
// table can actually serve.
type takeoverAuthProvidersCache struct {
	// generation reads the live config generation; compute runs the offline
	// BuildProviders projection. Both are injected so the cache stays a
	// pure memoizer (tests drive it with counters, no Proxy).
	generation func() uint64
	compute    func() map[string]bool
	mu         sync.Mutex
	gen        uint64
	set        map[string]bool
}

// Get returns the authenticated-provider set for the current generation,
// computing it at most once per generation. The compute runs OUTSIDE the
// cache mutex and never under p.mu (credential-store I/O under a lock is a
// red line); concurrent callers may compute twice, which is harmless. The
// returned map is shared cache state — callers must not mutate it.
func (c *takeoverAuthProvidersCache) Get() map[string]bool {
	gen := c.generation()
	c.mu.Lock()
	if c.set != nil && c.gen == gen {
		set := c.set
		c.mu.Unlock()
		return set
	}
	c.mu.Unlock()
	set := c.compute()
	if c.generation() != gen {
		// A reload interleaved with the compute: the result belongs to no
		// single generation — return it uncached so the next call recomputes.
		return set
	}
	c.mu.Lock()
	c.gen = gen
	c.set = set
	c.mu.Unlock()
	return set
}

// adminPorts adapts Proxy state to the admin service's Ports. Every method
// owns lock discipline (p.mu / SnapshotRuntime stays here) and returns detached
// snapshots — never live map references into reload-owned state.
func (p *Proxy) adminPorts(
	configFile func() string,
	newAqpClient func() *login.AqpClient,
	newCodexOptions func() *login.CodexLoginServerOptions,
) webtransport.Ports {
	authProviders := &takeoverAuthProvidersCache{
		generation: p.configGeneration.Load,
		compute: func() map[string]bool {
			cfg := p.snapshotConfig()
			if cfg == nil {
				return map[string]bool{}
			}
			return providerbuild.AuthenticatedProvidersForHome(cfg, accounts.HomeDir())
		},
	}
	ports := webtransport.Ports{
		ConfigFile:                     configFile,
		Config:                         p.snapshotConfig,
		MCPState:                       p.mcpSurface,
		DashboardState:                 p.dashboardState,
		RequestLogDirectory:            p.reqLog.Directory,
		MCPRequestLogDirectory:         p.mcpRequestLogDirectory,
		RequestLogIndex:                p.reqLogIndex,
		MCPRequestLogIndex:             p.mcpReqLogIndex,
		TokenUsage:                     p.tokenUsageSnapshot,
		AgentUsage:                     p.agentUsageSnapshot,
		Stats:                          p.stats,
		Pins:                           p.pinStates,
		ModelCapsSnapshot:              p.modelCaps.Snapshot,
		Pricing:                        p.webPricing,
		ResetStats:                     p.resetStats,
		ResetHealth:                    p.resetHealth,
		FreezeHealth:                   p.freezeHealth,
		SetModelDisabled:               p.setModelDisabled,
		DisabledModels:                 p.runtimeState.DisabledModels,
		QuotaEnabled:                   func() bool { return p.quota != nil },
		QuotaPollOne:                   func(name string) bool { return p.quota.PollOne(name) },
		QuotaHasProvider:               func(name string) bool { return p.quota.HasProvider(name) },
		QuotaPollAll:                   func(now time.Time) { p.quota.PollAll(now) },
		QuotaPersist:                   func() error { return p.quota.Persist() },
		SetPin:                         p.webSetPin,
		ClearPin:                       p.clearPin,
		Reload:                         p.webReload,
		ProbeRuntime:                   p.probeRuntime,
		ProbeMCP:                       p.probeMCP,
		ModelRefreshRuntime:            p.modelRefreshRuntime,
		ModelCapsReplace:               p.replaceModelCapsMatrix,
		ModelUpstreamReplace:           p.replaceModelUpstream,
		NewAqpClient:                   newAqpClient,
		NewCodexOptions:                newCodexOptions,
		HomeDir:                        accounts.HomeDir,
		TakeoverAuthenticatedProviders: authProviders.Get,
	}
	if p.stats == nil {
		ports.MCPAnalytics = func(int64, int64, string, string, string) ([]observestats.MCPBucketRow, []observestats.MCPToolBucketRow, error) {
			return nil, nil, errors.New("MCP stats store is not available")
		}
	}
	return ports
}

func (p *Proxy) mcpRequestLogDirectory() string {
	if p.mcpReqLog == nil {
		return ""
	}
	return p.mcpReqLog.Directory()
}

func (p *Proxy) tokenUsageSnapshot() map[obscounters.TokenKey]obscounters.TokenUsage {
	if p.tokens == nil {
		return nil
	}
	return p.tokens.Snapshot()
}

func (p *Proxy) agentUsageSnapshot() map[obscounters.AgentKey]obscounters.AgentCount {
	if p.agents == nil {
		return nil
	}
	return p.agents.Snapshot()
}

func (p *Proxy) pinStates() map[string]webtransport.PinState {
	pins := p.listPins()
	out := make(map[string]webtransport.PinState, len(pins))
	for route, pin := range pins {
		out[route] = webtransport.PinState{Provider: pin.Provider, ExpiresAt: pin.ExpiresAt}
	}
	return out
}

func (p *Proxy) webPricing() (*catalog.PriceCatalog, map[string]catalog.PriceOverride, map[string]string) {
	overrides, cat, aliases := p.detachedPricing()
	return cat, overrides, aliases
}

func (p *Proxy) setModelDisabled(provider, model string, disabled bool) error {
	p.runtimeState.SetModelDisabled(provider, model, disabled)
	return p.persistDisabledModels()
}

func (p *Proxy) webSetPin(route, provider string, ttl time.Duration) (time.Time, bool) {
	entry, ok := p.setPin(route, provider, ttl)
	return entry.ExpiresAt, ok
}

func (p *Proxy) webReload(configFile string) error {
	err := p.Reload(configFile)
	if err == nil {
		return nil
	}
	var applied *ReloadAppliedWarning
	if errors.As(err, &applied) {
		return &webtransport.ReloadAppliedWarning{Err: applied.Err}
	}
	return err
}

func (p *Proxy) probeRuntime() (*configdomain.Config, map[string]provider.Provider) {
	runtime := p.SnapshotRuntime()
	return runtime.Cfg, runtime.Providers
}

func (p *Proxy) mcpSurface() webtransport.MCPSurface {
	p.mu.RLock()
	cfg := p.cfg
	providers := p.providers
	poolIndex := p.poolIndex
	p.mu.RUnlock()
	counts := p.mcpSessions.ServerCounts()
	stats := p.mcpStats.Snapshot()
	state := webtransport.MCPSurface{}
	for name, srv := range cfg.MCP {
		st := stats[name]
		transport := srv.Transport
		if transport == "" {
			transport = "streamable"
		}
		accountCount := 0
		if srv.MCPAuthMode() == "provider" {
			if ids, ok := poolIndex[srv.Provider]; ok {
				accountCount = len(ids)
			} else if _, ok := providers[srv.Provider]; ok {
				accountCount = 1
			}
		}
		state.Servers = append(state.Servers, webtransport.MCPServerInfo{
			Name:         name,
			Enabled:      srv.MCPEffectiveEnabled(),
			Transport:    transport,
			Auth:         srv.MCPAuthMode(),
			Provider:     srv.Provider,
			URL:          srv.URL,
			Command:      strings.Join(srv.Command, " "),
			Accounts:     accountCount,
			Sessions:     counts[name],
			Calls:        st.Calls,
			Errors:       st.Errors,
			AvgLatencyMs: st.AvgLatencyMs,
		})
	}
	for name, route := range cfg.MCPRoutes {
		st := stats[name]
		rs := webtransport.MCPRouteInfo{
			Name:         name,
			Enabled:      route.MCPRouteEffectiveEnabled(),
			Sessions:     counts[name],
			Calls:        st.Calls,
			Errors:       st.Errors,
			AvgLatencyMs: st.AvgLatencyMs,
		}
		for _, t := range route.Targets {
			rs.Targets = append(rs.Targets, webtransport.MCPRouteTargetInfo{Server: t.Server, Tools: len(t.Tools)})
		}
		state.Routes = append(state.Routes, rs)
	}
	return state
}

func (p *Proxy) dashboardState(now time.Time) webtransport.DashboardState {
	p.mu.RLock()
	cfg := p.cfg
	warnings := append([]string(nil), p.routeWarnings...)
	expanded := p.expandedRoutes
	parentOf := p.parentOf
	poolIndex := p.poolIndex
	runtimeSnapshot := p.runtimeState.Dashboard(now)
	p.mu.RUnlock()
	syncErrs := p.quota.SyncErrors()
	return webtransport.DashboardState{
		Listen:        cfg.Listen,
		RouteWarnings: warnings,
		Runtime:       runtimeSnapshot,
		QuotaEnabled:  p.quota != nil,
		StartedAt:     p.metrics.StartedAt(),
		Counters:      p.metrics.AggregateByProvider(),
		QuotaSyncErrs: syncErrs,
		Schedule: scheduleStatusFromSnapshot(
			cfg,
			expanded,
			parentOf,
			poolIndex,
			runtimeSnapshot,
			credentialErrClasses(syncErrs),
			p.quotaFreshnessMaxAge(cfg),
			now,
		),
	}
}

func (p *Proxy) modelRefreshRuntime(name string) webtransport.ModelRefreshRuntime {
	p.mu.RLock()
	cfg := p.cfg
	parentOf := p.parentOf
	impl := implOrFirstPooled(p.providers, p.poolIndex, name)
	vids := p.poolIndex[name]
	p.mu.RUnlock()
	fp := providerbuild.ProtocolConfigFingerprint(cfg.Providers[name])
	storedModels, upstream := p.modelCaps.ProviderState(name, fp)
	return webtransport.ModelRefreshRuntime{
		Config:      cfg,
		Provider:    impl,
		Fingerprint: fp,
		Client:      &http.Client{Timeout: probe.BoundModelProbeTimeout(cfg.Scheduling.Timeout()), Transport: p.transportFor(cfg, parentOf, name)},
		Disabled:    disabledModelSet(p.runtimeState.DisabledModels(), vids, name),
		StoredModelCaps: func(model string) (runtimewire.ModelProtocols, bool) {
			mp, ok := storedModels[model]
			return mp, ok
		},
		Upstream: upstream,
	}
}

func (p *Proxy) replaceModelCapsMatrix(name, fingerprint string, models map[string]runtimewire.ModelProtocols) bool {
	return p.replaceModelCaps(name, fingerprint, func() {
		p.modelCaps.ReplaceProviderModels(name, fingerprint, models, time.Now())
	})
}

func (p *Proxy) replaceModelUpstream(name, fingerprint string, upstream map[string]runtimewire.ModelUpstream) bool {
	return p.replaceModelCaps(name, fingerprint, func() {
		p.modelCaps.ReplaceUpstream(name, fingerprint, upstream)
	})
}

func (p *Proxy) replaceModelCaps(name, fingerprint string, apply func()) bool {
	if !p.applyModelCaps(name, fingerprint, apply) {
		return false
	}
	p.persistModelCaps()
	return true
}

// applyModelCaps is replaceModelCaps' locked half. The unlock is deferred: web
// tasks recover panics, and a leaked read lock would block every later reload.
func (p *Proxy) applyModelCaps(name, fingerprint string, apply func()) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	provCfg, ok := p.cfg.Providers[name]
	if !ok || providerbuild.ProtocolConfigFingerprint(provCfg) != fingerprint {
		return false
	}
	apply()
	return true
}

// disabledModelSet projects one provider's disabled-model list from the
// Manager's full map into a lookup set (nil-safe). poolVids are the provider's
// pool virtual ids: a model disabled for ANY virtual account is out of
// rotation there (same key expansion as TargetDisabled), so it belongs in the
// set even though the store keys it under the virtual id.
func disabledModelSet(byProvider map[string][]string, poolVids []string, provider string) map[string]bool {
	set := map[string]bool{}
	for _, m := range byProvider[provider] {
		set[m] = true
	}
	for _, vid := range poolVids {
		for _, m := range byProvider[vid] {
			set[m] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}
