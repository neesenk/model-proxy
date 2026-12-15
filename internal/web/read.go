package web

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"model-proxy/internal/accounts"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	obscounters "model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/provider"
	"model-proxy/internal/routing"
	runtimestate "model-proxy/internal/runtime"
	"model-proxy/internal/upstreamproxy"
)

// quotaSnapshotWithSyncErr serializes one quota entry whose most recent sync
// FAILED while a last-known-good snapshot is being kept: the plain snapshot
// fields (embedded, unchanged shape) plus SyncErr/SyncErrAt describing the
// failure, and — when the forwarding path also proved the account's
// credential dead — that denial. Defined at the projection boundary so the
// provider-layer QuotaSnapshot type stays free of tracker-owned observational
// fields.
type quotaSnapshotWithSyncErr struct {
	provider.QuotaSnapshot
	SyncErr   string
	SyncErrAt time.Time
	Denial    *CredentialDenial `json:"denial,omitempty"`
}

// quotaSnapshotWithDenial is the sibling for an account whose latest sync
// SUCCEEDED but whose credential the forwarding path proved dead — always
// the console-only providers (qwen-plan, mimo, static), whose poll never
// fails, and a polled provider whenever its sync went through: the plain
// snapshot fields plus the denial, and no SyncErr/SyncErrAt, because the sync
// did not fail.
type quotaSnapshotWithDenial struct {
	provider.QuotaSnapshot
	Denial CredentialDenial `json:"denial"`
}

func denialView(denial runtimestate.CredentialDenial) CredentialDenial {
	return CredentialDenial{Class: denial.Class, Err: denial.Err, Since: denial.Since.Unix()}
}

// Dashboard projects the captured generation-consistent state into the
// detached transport DTO. The port owns the lock capture; this method owns
// only the presentation mapping.
func (s *AdminService) Dashboard(now time.Time) Dashboard {
	state := s.ports.DashboardState(now)
	runtimeSnapshot := state.Runtime

	health := make(map[string]any, len(runtimeSnapshot.Providers))
	for name, providerState := range runtimeSnapshot.Providers {
		entry := map[string]any{
			"circuit_state": providerState.CircuitState,
			"available":     providerState.Available,
		}
		if providerState.Frozen {
			entry["frozen"] = true
		}
		if now.Before(providerState.CircuitOpenUntil) {
			entry["circuit_until"] = providerState.CircuitOpenUntil.UTC().Format(time.RFC3339)
		}
		if now.Before(providerState.RateLimitedUntil) {
			entry["rate_limited_until"] = providerState.RateLimitedUntil.UTC().Format(time.RFC3339)
			entry["rate_limit_kind"] = providerState.RateLimitKind.String()
		}
		// Concurrency is reported, never folded into `available`: an account
		// at its simultaneous-request limit is busy, not down.
		if providerState.Inflight > 0 || providerState.ConcurrencyCap > 0 {
			entry["inflight"] = providerState.Inflight
		}
		if providerState.ConcurrencyCap > 0 {
			entry["concurrency_cap"] = providerState.ConcurrencyCap
			if providerState.ConcurrencyStated {
				entry["concurrency_cap_stated"] = true
			}
		}
		health[name] = entry
	}
	modelLocks := map[string][]map[string]any{}
	for providerName, locks := range runtimeSnapshot.ModelLocks {
		for _, lock := range locks {
			modelLocks[providerName] = append(modelLocks[providerName], map[string]any{
				"model": lock.Model,
				"until": lock.LockedUntil.UTC().Format(time.RFC3339),
			})
		}
	}

	var quota map[string]any
	if state.QuotaEnabled {
		if snapshots := runtimeSnapshot.Quotas; snapshots != nil {
			quota = make(map[string]any, len(snapshots))
			for key, snapshot := range snapshots {
				if snapshot == nil {
					quota[key] = snapshot
					continue
				}
				// Project the current billing period's start onto a detached
				// copy (UsageWindow — the provider layer's single definition of
				// the quota-aligned usage window, same ultimate-window semantics
				// the scheduler paces against). Runtime state stays untouched;
				// zero UsageFrom = not resolvable.
				cp := *snapshot
				cp.UsageFrom, _ = snapshot.UsageWindow(now)
				// A FAILED sync keeps the last-known-good snapshot in Runtime
				// (quotaSyncFailedKeepsExisting), so the failure is attached
				// here instead — same JSON shape plus SyncErr/SyncErrAt, so the
				// UI can badge an expired credential next to the aging numbers
				// instead of rendering them as fresh. Keys without a recorded
				// failure serialize exactly as before.
				//
				// A forwarding-path credential denial (runtime.CredentialDenials)
				// attaches alongside as a signal independent of the poll: it is
				// the only credential signal for providers whose poll never
				// contacts the upstream, and a polled provider's sync outcome
				// neither raises nor replaces it, so the Accounts pill must not
				// need a failed sync to show it.
				denial, denied := runtimeSnapshot.CredentialDenials[key]
				if syncErr, failed := state.QuotaSyncErrs[key]; failed && syncErr.Err != "" {
					projection := quotaSnapshotWithSyncErr{QuotaSnapshot: cp, SyncErr: syncErr.Err, SyncErrAt: syncErr.At}
					if denied {
						view := denialView(denial)
						projection.Denial = &view
					}
					quota[key] = projection
					continue
				}
				if denied {
					quota[key] = quotaSnapshotWithDenial{QuotaSnapshot: cp, Denial: denialView(denial)}
					continue
				}
				quota[key] = cp
			}
		}
	}

	// Banner-class credential failures from two sources, one entry per key,
	// sorted for a deterministic response. (1) The tracker's failed-sync
	// records, session-expired / auth only: a successful sync clears the
	// record there, so this source self-clears on recovery with no extra
	// state. (2) The forwarding-path credential denials the executor proved
	// for an account — a source independent of the poll, and the only one for
	// providers whose Quota() never contacts the upstream; the account's next
	// 2xx clears those. When both exist for one key the poll's record wins: it
	// carries the provider's own error text and already sorted the account into
	// session-expired vs auth.
	// A non-banner sync failure (network blip) never masks a denial.
	credentialAlerts := make([]CredentialAlert, 0, len(state.QuotaSyncErrs)+len(runtimeSnapshot.CredentialDenials))
	bannerSyncKeys := make(map[string]bool, len(state.QuotaSyncErrs))
	for key, syncErr := range state.QuotaSyncErrs {
		if class := runtimestate.CredentialAlertClass(syncErr.Err); class != "" {
			credentialAlerts = append(credentialAlerts, CredentialAlert{
				Key:   key,
				Class: class,
				Err:   syncErr.Err,
				Since: syncErr.At.Unix(),
			})
			bannerSyncKeys[key] = true
		}
	}
	for key, denial := range runtimeSnapshot.CredentialDenials {
		if bannerSyncKeys[key] {
			continue
		}
		credentialAlerts = append(credentialAlerts, CredentialAlert{
			Key:   key,
			Class: denial.Class,
			Err:   denial.Err,
			Since: denial.Since.Unix(),
		})
	}
	sort.Slice(credentialAlerts, func(i, j int) bool { return credentialAlerts[i].Key < credentialAlerts[j].Key })

	counters := make(map[string]Metrics, len(state.Counters))
	for name, counter := range state.Counters {
		counters[name] = Metrics{
			Requests:       counter.Requests,
			Failovers:      counter.Failovers,
			RateLimited429: counter.RateLimited429,
			Failures:       counter.Failures,
			LastRequestAt:  counter.LastRequestAt,
			LatencySum:     counter.LatencySum,
			TTFTSum:        counter.TTFTSum,
			FirstByteCount: counter.FirstByteCount,
		}
	}

	return Dashboard{
		// Truncate to whole seconds: Go's Duration.String() would render
		// nanosecond precision ("4m26.428520875s") — noise for a header label.
		Uptime:           time.Since(state.StartedAt).Truncate(time.Second).String(),
		Listen:           state.Listen,
		Health:           health,
		ModelLocks:       modelLocks,
		Quota:            quota,
		Schedule:         append(json.RawMessage(nil), state.Schedule...),
		Counters:         counters,
		Warnings:         append([]string(nil), state.RouteWarnings...),
		CredentialAlerts: credentialAlerts,
		CredentialStore:  accounts.ProcessBackend().String(),
	}
}

func (s *AdminService) LogFile() string {
	if s.ports.Config == nil {
		return ""
	}
	cfg := s.ports.Config()
	if cfg == nil {
		return ""
	}
	return cfg.LogFile
}

func (s *AdminService) RequestLogDirectory() string {
	if s.ports.RequestLogDirectory == nil {
		return ""
	}
	return s.ports.RequestLogDirectory()
}

// RequestLogQueries returns the request-log SQLite query port (nil when the
// request log is disabled or its index is unavailable).
func (s *AdminService) RequestLogQueries() RequestLogQueries {
	if s.ports.RequestLogIndex == nil {
		return nil
	}
	return requestLogQueries{
		index:    s.ports.RequestLogIndex,
		mcpIndex: s.ports.MCPRequestLogIndex,
	}
}

// requestLogQueries routes LLM and split-MCP reads to their SQLite indexes.
type requestLogQueries struct {
	index    *requestlog.Index
	mcpIndex *requestlog.Index
}

func (q requestLogQueries) SummariesWithFacets(filter requestlog.Filter) ([]requestlog.Summary, requestlog.Facets, error) {
	if q.mcpIndex != nil && filter.Kind == "mcp" {
		return q.mcpIndex.SummariesWithFacets(filter)
	}
	if q.mcpIndex != nil && filter.Kind == "" {
		filter.Kind = "llm"
	}
	return q.index.SummariesWithFacets(filter)
}

func (q requestLogQueries) KeyUsage(filter requestlog.Filter, keyID string) ([]requestlog.KeyUsageEntry, error) {
	return q.index.KeyUsage(filter, keyID)
}

func (q requestLogQueries) Detail(requestID, stream string) ([]requestlog.Record, error) {
	if stream == "mcp" && q.mcpIndex != nil {
		return q.mcpIndex.Detail(requestID)
	}
	records, err := q.index.Detail(requestID)
	if err != nil {
		return nil, err
	}
	if len(records) > 0 || q.mcpIndex == nil || stream == "llm" {
		return records, nil
	}
	return q.mcpIndex.Detail(requestID)
}

func (q requestLogQueries) SessionSummaries(limit int, costOf func(provider, model string, usage requestlog.Usage) float64) ([]requestlog.SessionSummary, error) {
	return q.index.SessionSummaries(limit, costOf)
}

func (s *AdminService) Accounts() []ProviderAccounts {
	configs := s.providerConfigs()
	out := make([]ProviderAccounts, 0, len(configs))
	for name, config := range configs {
		list, pooled, err := providerAccountList(name, config)
		if err != nil {
			logx.Warnf("[admin] provider %q account projection unavailable: %v", name, err)
		}
		out = append(out, ProviderAccounts{
			Name:       name,
			ProviderID: config.Provider,
			Billing:    config.Billing,
			Pooled:     pooled,
			Accounts:   list,
			ProxyURL:   upstreamproxy.Redact(config.ProxyURL),
		})
	}
	return out
}

// providerAccountList is the single account-list projection for one
// provider: GET /api/accounts rows and the DeleteProvider zero-account guard
// both read it. A store read failure is returned: DeleteProvider propagates it
// as a refusal, while Accounts logs it and keeps the provider in the list.
func providerAccountList(name string, config configdomain.Provider) ([]Account, bool, error) {
	list := []Account{}
	snapshot, err := accounts.NewStore(accounts.HomeDir()).LoadSnapshot(name, config.Provider)
	if err != nil {
		return nil, false, fmt.Errorf("read provider %q account store: %w", name, err)
	}
	for _, account := range snapshot.Pool.Accounts {
		list = append(list, Account{
			ID:      account.ID,
			Label:   account.Label,
			AddedAt: account.AddedAt,
			Email:   account.Email,
		})
	}
	// Every logged-in provider uses a plural pool whose runtime state is keyed
	// by virtual id ("name#<accountID>"). The UI derives quota/usage keys from
	// this flag.
	return list, snapshot.Source == accounts.SourcePlural, nil
}

// Tokens projects the per-(provider, model) token usage rows. from <= 0 &&
// to <= 0 is the cumulative hot-counter view; any bound > 0 aggregates
// persisted minute buckets (Requests is the persisted token_requests count
// there).
func tokenUsageRow(provider, model string, in, out, cc, cr, requests uint64) TokenUsage {
	return TokenUsage{
		Provider:      provider,
		Model:         model,
		Input:         in,
		Output:        out,
		CacheCreation: cc,
		CacheRead:     cr,
		Total:         in + out + cc + cr,
		Requests:      requests,
	}
}

func (s *AdminService) Tokens(from, to int64) ([]TokenUsage, error) {
	if from > 0 || to > 0 {
		if s.ports.Stats == nil {
			return []TokenUsage{}, nil
		}
		snapshot, err := s.ports.Stats.LoadCumulativeRange(from, to)
		if err != nil {
			return nil, err
		}
		out := make([]TokenUsage, 0, len(snapshot))
		for key, counters := range snapshot {
			if obscounters.IsVirtualProvider(key.Provider) {
				continue
			}
			out = append(out, tokenUsageRow(key.Provider, key.Model,
				counters.Input, counters.Output, counters.CacheCreation, counters.CacheRead, counters.TokenRequests))
		}
		return out, nil
	}
	snapshot := s.ports.TokenUsage()
	out := make([]TokenUsage, 0, len(snapshot))
	for key, usage := range snapshot {
		if obscounters.IsVirtualProvider(key.Provider) {
			continue
		}
		out = append(out, tokenUsageRow(key.Provider, key.Model,
			usage.Input, usage.Output, usage.CacheCreation, usage.CacheRead, usage.Requests))
	}
	return out, nil
}

// Agents collapses the agent counters into one row per agent with a
// per-(provider, model) breakdown (the agent-dimension counterpart of Tokens;
// same reset semantics and the same range semantics: from <= 0 && to <= 0 is
// the cumulative view, any bound > 0 aggregates persisted minute buckets).
// Agents sort by total tokens desc (heaviest first, name tiebreak); each
// agent's models sort the same way.
func (s *AdminService) Agents(from, to int64) ([]AgentUsage, error) {
	if from > 0 || to > 0 {
		if s.ports.Stats == nil {
			return []AgentUsage{}, nil
		}
		snapshot, err := s.ports.Stats.LoadCumulativeAgentsRange(from, to)
		if err != nil {
			return nil, err
		}
		counts := make(map[obscounters.AgentKey]obscounters.AgentCount, len(snapshot))
		for key, counters := range snapshot {
			counts[obscounters.AgentKey{Agent: key.Agent, Provider: key.Provider, Model: key.Model}] = obscounters.AgentCount{
				Requests:      counters.Requests,
				Input:         counters.Input,
				Output:        counters.Output,
				CacheCreation: counters.CacheCreation,
				CacheRead:     counters.CacheRead,
			}
		}
		return aggregateAgentUsage(counts), nil
	}
	return aggregateAgentUsage(s.ports.AgentUsage()), nil
}

// aggregateAgentUsage groups one (agent, provider, model) counter snapshot
// into the nested per-agent + per-model payload.
func aggregateAgentUsage(snapshot map[obscounters.AgentKey]obscounters.AgentCount) []AgentUsage {
	byAgent := map[string]*AgentUsage{}
	for key, usage := range snapshot {
		total := usage.Input + usage.Output + usage.CacheCreation + usage.CacheRead
		agent := byAgent[key.Agent]
		if agent == nil {
			agent = &AgentUsage{Agent: key.Agent}
			byAgent[key.Agent] = agent
		}
		agent.Requests += usage.Requests
		agent.Input += usage.Input
		agent.Output += usage.Output
		agent.CacheCreation += usage.CacheCreation
		agent.CacheRead += usage.CacheRead
		agent.Total += total
		agent.Models = append(agent.Models, AgentModelUsage{
			Provider:      key.Provider,
			Model:         key.Model,
			Requests:      usage.Requests,
			Input:         usage.Input,
			Output:        usage.Output,
			CacheCreation: usage.CacheCreation,
			CacheRead:     usage.CacheRead,
			Total:         total,
		})
	}
	out := make([]AgentUsage, 0, len(byAgent))
	for _, agent := range byAgent {
		sort.Slice(agent.Models, func(i, j int) bool {
			if agent.Models[i].Total != agent.Models[j].Total {
				return agent.Models[i].Total > agent.Models[j].Total
			}
			if agent.Models[i].Provider != agent.Models[j].Provider {
				return agent.Models[i].Provider < agent.Models[j].Provider
			}
			return agent.Models[i].Model < agent.Models[j].Model
		})
		out = append(out, *agent)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Agent < out[j].Agent
	})
	return out
}

// StatsSince reports the oldest persisted bucket minute (unix seconds, 0 when
// no history) — the anchor for the cumulative usage "Since" label.
func (s *AdminService) StatsSince() int64 {
	if s.ports.Stats == nil {
		return 0
	}
	return s.ports.Stats.EarliestMinute()
}

// MCPStatsSince implements MCPStatsSinceReader: the oldest persisted
// bucket minute across all stats tables (0 when nothing is persisted yet).
func (s *AdminService) MCPStatsSince() int64 {
	if s.ports.Stats == nil {
		return 0
	}
	return s.ports.Stats.EarliestMinuteAll()
}

// Stats projects the stored minute buckets.
func (s *AdminService) Stats(query StatsQuery) ([]observestats.Bucket, error) {
	if s.ports.Stats == nil {
		return []observestats.Bucket{}, nil
	}
	return s.ports.Stats.QueryRange(query.From, query.To, query.Provider, query.Model, query.BucketSecs)
}

func (s *AdminService) AgentStats(query AgentStatsQuery) ([]observestats.AgentBucket, error) {
	if s.ports.Stats == nil {
		return []observestats.AgentBucket{}, nil
	}
	return s.ports.Stats.QueryAgents(query.From, query.To, query.Agent, query.Provider, query.Model, query.BucketSecs)
}

// Analytics projects the calendar-hour/day/month buckets and drops the virtual
// counter namespaces (attempts/routing and legacy fusion rows): they are
// request counters, not upstream usage, so they would otherwise surface as
// billable models with zero tokens and an "unpriced" hint. By="agent" switches to the
// agent_buckets dimension (grouped by agent/provider/model); a missing
// stats store behaves like a disabled store (empty result). By=model
// with a non-empty Agent ALSO reads agent_buckets (the only table carrying
// the agent dimension — the equality filter makes its agent grouping a
// no-op); the projection clears Agent so the series still key by
// provider+model, and that table's absent failover/429 counters stay zero.
func (s *AdminService) Analytics(query AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
	if s.ports.Stats == nil {
		return []observestats.AnalyticsBucket{}, nil
	}
	var (
		buckets []observestats.AnalyticsBucket
		err     error
	)
	if query.By == "agent" || query.Agent != "" {
		buckets, err = s.ports.Stats.QueryAnalyticsAgents(query.From, query.To, query.Agent, query.Provider, query.Model, query.Granularity)
	} else {
		buckets, err = s.ports.Stats.QueryAnalytics(query.From, query.To, query.Provider, query.Model, query.Granularity)
	}
	if err != nil {
		return nil, err
	}
	out := make([]observestats.AnalyticsBucket, 0, len(buckets))
	for _, b := range buckets {
		if obscounters.IsVirtualProvider(b.Provider) {
			continue
		}
		if query.By != "agent" {
			b.Agent = ""
		}
		out = append(out, b)
	}
	return out, nil
}

// AnalyticsAgentNames lists the distinct agents with traffic in the window
// (provider/model filtered; the agent filter itself is deliberately ignored
// by the store so the suggestion list keeps offering alternatives). A
// missing store behaves like a disabled store.
func (s *AdminService) AnalyticsAgentNames(query AnalyticsQuery) []string {
	if s.ports.Stats == nil {
		return []string{}
	}
	names, err := s.ports.Stats.QueryAgentNames(query.From, query.To, query.Provider, query.Model)
	if err != nil {
		return []string{}
	}
	return names
}

func (s *AdminService) Pricing() PricingSnapshot {
	catalog, overrides, aliases := s.ports.Pricing()
	return PricingSnapshot{
		Catalog:   catalog,
		Overrides: overrides,
		Aliases:   aliases,
	}
}

func (s *AdminService) Pins() []Pin {
	snapshot := s.ports.Pins()
	out := make([]Pin, 0, len(snapshot))
	for route, pin := range snapshot {
		out = append(out, Pin{
			Route:     route,
			Provider:  pin.Provider,
			ExpiresAt: pin.ExpiresAt,
		})
	}
	return out
}

// ModelsDocument projects the startup protocol probe's capability matrix into
// the transport DTO. The port already returns a detached deep copy; this method
// owns only the Verdict → string presentation mapping. Providers present in the
// snapshot with no models keep their fingerprint/probed_at with an empty (never
// nil) models map so the UI can show "probed, no models recorded". The catalog
// block is a disk-only read of the models.dev cache ((*catalog.DiskCache).Load —
// never a network refresh); an unreadable/absent cache degrades to the zero status.
// The match list mirrors routing.HydrateModels on the live config against that
// same cache (catalog_alias applied), so the card shows exactly the metadata
// source the next reload/takeover will use; catalog_ids is the sorted picker
// list for assigning aliases to unmatched models. The same single
// HydrateModels traversal also feeds the unprobed projection (see
// unprobedProjection).
func (s *AdminService) ModelsDocument() ModelsDocument {
	document := ModelsDocument{Providers: map[string]ProviderModelCaps{}, Match: []ModelMatchEntry{}, Disabled: map[string][]string{}, Unprobed: map[string][]string{}, Refreshes: s.modelsRefreshStatuses()}
	cat := s.modelsCatalogCache()
	document.Catalog = modelsCatalogStatus(cat)
	if s.ports.DisabledModels != nil {
		if disabled := s.ports.DisabledModels(); disabled != nil {
			document.Disabled = disabled
		}
	}
	var cfg *configdomain.Config
	if s.ports.Config != nil {
		cfg = s.ports.Config()
	}
	// One HydrateModels traversal feeds all three config-scoped projections:
	// the served-model filter on Providers (so stale/dropped entries in the
	// probe store can never appear as un-disableable ghost rows), the match
	// list, and the unprobed gap.
	var sources map[string]map[string]routing.ModelSource
	if cfg != nil {
		_, sources = routing.HydrateModels(cfg, cat)
	}
	if s.ports.ModelCapsSnapshot != nil {
		for name, caps := range s.ports.ModelCapsSnapshot() {
			var allowed map[string]routing.ModelSource
			if cfg != nil {
				if _, exists := cfg.Providers[name]; !exists {
					continue
				}
				allowed = sources[name]
			}
			models := make(map[string]ModelProtocols, len(caps.Models))
			for model, mp := range caps.Models {
				if cfg != nil {
					if _, served := allowed[model]; !served {
						continue
					}
				}
				models[model] = ModelProtocols{
					Chat:           mp.Chat.String(),
					Anthropic:      mp.Anthropic.String(),
					Responses:      mp.Responses.String(),
					ChatCause:      string(mp.ChatCause),
					AnthropicCause: string(mp.AnthropicCause),
					ResponsesCause: string(mp.ResponsesCause),
				}
			}
			document.Providers[name] = ProviderModelCaps{
				Fingerprint: caps.Fingerprint,
				ProbedAt:    caps.ProbedAt,
				Models:      models,
			}
		}
	}
	document.Match = modelsMatchProjection(cfg, sources)
	document.Unprobed = unprobedProjection(document.Providers, sources)
	if cat != nil && cat.Count() > 0 {
		document.CatalogIDs = cat.Names()
	}
	return document
}

// modelsCatalogCache fetches the models.dev cache through the service-owned
// memoized disk cache (catalog.DiskCache — never a network refresh). Same
// HomeDir port policy as PullModelsCatalog. An unreadable cache yields nil.
func (s *AdminService) modelsCatalogCache() *catalog.Catalog {
	if s.modelsCatalog == nil {
		return nil
	}
	return s.modelsCatalog.Load(configdomain.ModelsCatalogPath(s.homeDir()))
}

func modelsCatalogStatus(cat *catalog.Catalog) ModelsCatalogStatus {
	if cat == nil {
		return ModelsCatalogStatus{}
	}
	status := ModelsCatalogStatus{Count: cat.Count(), ETag: cat.ETag()}
	if fetched := cat.FetchedAt(); !fetched.IsZero() {
		status.FetchedAt = &fetched
	}
	return status
}

// modelsMatchProjection lists every model HydrateModels hydrates (provider
// models ∪ route targets, deduplicated per provider) with its catalog-match
// state. The matched flag reuses HydrateModels' own source verdict so the card
// can never disagree with runtime hydration; catalog_id is the effective lookup
// id (catalog_alias target when set, else the model id). The HydrateModels
// traversal itself is hoisted to the caller (ModelsDocument) so the same pass
// also feeds unprobedProjection — pass a nil sources map alongside a non-nil
// cfg only when the match list is deliberately empty.
func modelsMatchProjection(cfg *configdomain.Config, sources map[string]map[string]routing.ModelSource) []ModelMatchEntry {
	out := []ModelMatchEntry{}
	if cfg == nil {
		return out
	}
	providers := make([]string, 0, len(sources))
	for name := range sources {
		providers = append(providers, name)
	}
	sort.Strings(providers)
	for _, name := range providers {
		models := make([]string, 0, len(sources[name]))
		for model := range sources[name] {
			models = append(models, model)
		}
		sort.Strings(models)
		for _, model := range models {
			entry := ModelMatchEntry{
				Provider:  name,
				Model:     model,
				CatalogID: model,
				Matched:   sources[name][model] == routing.SrcModelsDev,
			}
			if alias := cfg.Providers[name].CatalogAlias[model]; alias != "" {
				entry.CatalogID = alias
				entry.Aliased = true
			}
			out = append(out, entry)
		}
	}
	return out
}

// unprobedProjection lists, per provider, the configured models with no record
// in the probe store: the HydrateModels configured set (provider models ∪
// route targets) minus the stored verdict keys. Disabled models are never
// probed, so a model disabled before its first successful probe appears here
// and nowhere in Providers — the field lets the UI reconcile its model list
// with the configured set (provider.json). Providers with no gap are omitted;
// nil sources (no live config) yields an empty map.
func unprobedProjection(providers map[string]ProviderModelCaps, sources map[string]map[string]routing.ModelSource) map[string][]string {
	out := map[string][]string{}
	for name, configured := range sources {
		stored := providers[name].Models
		gap := make([]string, 0, len(configured))
		for model := range configured {
			if _, ok := stored[model]; !ok {
				gap = append(gap, model)
			}
		}
		if len(gap) == 0 {
			continue
		}
		sort.Strings(gap)
		out[name] = gap
	}
	return out
}

func (s *AdminService) ConfigDocument() (ConfigDocument, error) {
	path := s.currentConfigFile()
	data, err := os.ReadFile(path)
	if err != nil {
		return ConfigDocument{}, err
	}
	// Providers resolve exactly as the running daemon resolves them:
	// provider.json with any inline providers: merged over it.
	providers, err := configdomain.ResolveProviders(data, configdomain.ProviderStorePathUnder(s.homeDir()))
	if err != nil {
		return ConfigDocument{}, err
	}
	config, err := configdomain.LoadConfigEffective(path, data, providers)
	if err != nil {
		return ConfigDocument{}, err
	}
	providerModels := make(map[string][]string, len(config.Providers))
	providerMeta := make(map[string]ConfigProviderMeta, len(config.Providers))
	for name, providerConfig := range config.Providers {
		providerModels[name] = append([]string(nil), providerConfig.Models...)
		providerMeta[name] = ConfigProviderMeta{
			Priority:         providerConfig.Priority,
			Alias:            providerConfig.Alias,
			ProxyURL:         upstreamproxy.Redact(providerConfig.ProxyURL),
			OpenAIBaseURL:    providerConfig.OpenAIBaseURL,
			AnthropicBaseURL: providerConfig.AnthropicBaseURL,
			UsageURL:         providerConfig.UsageURL,
			Billing:          providerConfig.Billing,
		}
	}
	table := routing.RouteTable(config)
	routes := make(map[string][]ConfigRouteTarget, len(table))
	for exposed, targets := range table {
		row := make([]ConfigRouteTarget, 0, len(targets))
		for _, target := range targets {
			row = append(row, ConfigRouteTarget{
				Provider: target.Provider,
				Model:    target.Model,
				Priority: target.Priority,
			})
		}
		routes[exposed] = row
	}
	return ConfigDocument{
		YAML: string(data),
		Summary: ConfigSummary{
			Listen:        config.Listen,
			ProviderCount: len(config.Providers),
			RouteCount:    len(table),
		},
		ProviderModels: providerModels,
		ProviderMeta:   providerMeta,
		Routes:         routes,
		// Explicit per-route scheduling strategies (routes: map form). Derived
		// routes never carry one; absent names use the default quota ranking.
		RouteStrategies: config.RouteStrategies,
		Settings:        configSettings(config),
	}, nil
}

// configSettings projects the scalar blocks the Config tab edits through forms.
// Raw file values win; only log_level/log_file carry the loader's defaults (the
// form diffs against the loaded value, so an untouched field is never written).
func configSettings(config *configdomain.Config) ConfigSettings {
	settings := ConfigSettings{
		LogLevel: config.LogLevel,
		LogFile:  config.LogFile,
		Scheduling: ConfigScheduling{
			CircuitThreshold:  optionalInt(config.Scheduling.CircuitThreshold),
			CircuitCooldown:   config.Scheduling.CircuitCooldown,
			CircuitPersist:    config.Scheduling.CircuitPersist,
			RateLimitBackoff:  config.Scheduling.RateLimitBackoff,
			QuotaCooldown:     config.Scheduling.QuotaCooldown,
			ModelLockout:      config.Scheduling.ModelLockout,
			RetryWait:         config.Scheduling.RetryWait,
			UpstreamTimeout:   config.Scheduling.UpstreamTimeout,
			StickyDwell:       config.Scheduling.StickyDwell,
			LoadBalanceDwell:  config.Scheduling.LoadBalanceDwell,
			QuotaPollInterval: config.Scheduling.QuotaPollInterval,
			QuotaSwitchMargin: optionalInt(config.Scheduling.QuotaSwitchMargin),
		},
		RequestLog: ConfigRequestLog{
			Enabled:      config.RequestLog.Enabled,
			Dir:          config.RequestLog.Dir,
			MaxFileSize:  config.RequestLog.MaxFileSize,
			MaxBodyBytes: config.RequestLog.MaxBodyBytes,
			Retention:    config.RequestLog.Retention,
			HotRetention: config.RequestLog.HotRetention,
			MCPSplit:     config.RequestLog.MCPSplit,
			MCPDir:       config.RequestLog.MCPDir,
		},
		Stats: ConfigStats{
			DBPath:    config.Stats.DBPath,
			Retention: config.Stats.Retention,
		},
	}
	return settings
}

// optionalInt maps the zero value ("key absent") to a nil JSON pointer.
func optionalInt(value int) *int {
	if value == 0 {
		return nil
	}
	return &value
}

// Presets exposes the shared preset catalog for the web Add-Provider wizard.
func (s *AdminService) Presets() []configdomain.Preset {
	catalog, err := configdomain.ListPresets()
	if err != nil {
		return nil // template drift surfaces through the CLI surface; UI degrades to empty
	}
	return catalog
}
