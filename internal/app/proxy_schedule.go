// proxy_schedule.go — quota-aware scheduling: config route/pin inputs adapted onto the runtime Manager, plus the read-only /debug/schedule status projection from one detached dashboard snapshot.
package app

import (
	"encoding/json"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	"sort"
	"time"
)

// declaredBillingClass maps a provider's explicit `billing:` label to the
// scheduling class; empty or invalid stays BillingUnknown (only explicit
// declarations deputize for a missing measurement — see runtime's
// effectiveBilling).
func declaredBillingClass(pconf configdomain.Provider) provider.BillingClass {
	switch pconf.Billing {
	case "plan":
		return provider.BillingPlan
	case "pay-as-you-go":
		return provider.BillingPayG
	}
	return provider.BillingUnknown
}

// pinEntry is a manual route→provider pin (model-proxy pin <route> <provider>
// --ttl). expiresAt zero = no expiry (until unpin). The runtime Manager owns
// storage; this private value is the application/Web compatibility projection.
type pinEntry struct {
	provider  string
	expiresAt time.Time
}

// schedule returns targets in try-order using quota-aware ranking:
//
//	tier: plan < unknown < payg (pay-as-you-go is strict last-resort)
//	within tier: priority asc (config), then surplus desc (breaks priority ties)
//
// Sticky routing keeps the current provider for sticky_dwell (cache-friendly),
// then re-selects the best unless the best's only edge is a sub-margin surplus gain
// (priority beats surplus; surplus only matters at equal priority). The binding
// is keyed by (session, route) — runtime.StickyKey — so a session switching
// models starts an independent binding. The second return names the engine
// that produced the first target (runtime.ScheduleSource*), threaded to the
// request log; stickyOff (x-mp-sticky: off) suppresses affinity read/write
// for this one request. The third return names the provider the (session,
// route) slot was bound to, "" when nothing was written — forward re-stamps
// it at the request's end (proxyRouteState.RefreshSticky).
func (p *Proxy) schedule(cfg *configdomain.Config, parentOf map[string]string, exposed, sessionKey string, stickyOff bool, targets []configdomain.RouteTarget, routeKeys map[string]bool, generations ...uint64) ([]configdomain.RouteTarget, string, string) {
	now := time.Now()
	ordered, stickyToSet, source := p.decideOrder(cfg, parentOf, exposed, sessionKey, targets, now, true, stickyOff, routeKeys, generations...)
	if stickyToSet != "" {
		// Commit sticky on the (session, route) key (fallback to the exposed
		// model for non-session clients), so one conversation parks on one
		// provider and distinct conversations spread across the pool.
		p.runtimeState.SetSticky(
			runtimestate.StickyKey(sessionKey, exposed),
			runtimestate.Sticky{Provider: stickyToSet, Since: now},
			runtimestate.GenerationArg(generations),
		)
	}
	return ordered, source, stickyToSet
}

// refreshSticky re-stamps the binding schedule() wrote for (sessionKey,
// exposed) at scheduledAt with now, the request's end — the binding's dwell
// is idle time since the last response. Generation-gated by the runtime.
func (p *Proxy) refreshSticky(exposed, sessionKey, provider string, scheduledAt, now time.Time, generation uint64) bool {
	return p.runtimeState.RefreshSticky(
		runtimestate.StickyKey(sessionKey, exposed),
		runtimestate.Sticky{Provider: provider, Since: now},
		scheduledAt,
		generation,
	)
}

// setPin installs a manual route→provider pin (hot-switch). ttl <= 0 means no
// expiry (pin until clearPin). The provider must be a target of the route (after
// virtual/pool expansion) or setPin returns false — a pin to a provider the route
// can't reach would silently do nothing, so reject it up front with a clear error.
func (p *Proxy) setPin(route, provider string, ttl time.Duration) (pinEntry, bool) {
	now := time.Now()
	p.mu.RLock()
	expanded := p.expandedRoutes
	parentOf := p.parentOf
	p.mu.RUnlock()
	targets, ok := expanded[route]
	if !ok {
		return pinEntry{}, false
	}
	matches := false
	for _, t := range targets {
		if t.Provider == provider || parentOf[t.Provider] == provider {
			matches = true
			break
		}
	}
	if !matches {
		return pinEntry{}, false
	}
	pe := pinEntry{provider: provider}
	if ttl > 0 {
		pe.expiresAt = now.Add(ttl)
	}
	p.runtimeState.SetPin(route, runtimestate.Pin{
		Provider:  pe.provider,
		ExpiresAt: pe.expiresAt,
	})
	return pe, true
}

// clearPin removes a route's manual pin (no-op if none).
func (p *Proxy) clearPin(route string) bool {
	return p.runtimeState.ClearPin(route)
}

// listPins returns the active pins (provider + expiry), dropping expired ones.
func (p *Proxy) listPins() map[string]pinEntry {
	now := time.Now()
	pins := p.runtimeState.Pins(now)
	out := make(map[string]pinEntry, len(pins))
	for route, pin := range pins {
		out[route] = pinEntry{provider: pin.Provider, expiresAt: pin.ExpiresAt}
	}
	return out
}

// fullRuntimeTargets projects config route targets into the runtime
// scheduling view INCLUDING per-parent metadata (priority, peak multiplier,
// declared billing class) resolved via ProviderConfig — the shape
// DecideOrder/PreviewOrder rank on. parentOf resolves pooled virtual ids to
// their parent's config (billing/peak are parent-level, not per-account).
func fullRuntimeTargets(cfg *configdomain.Config, parentOf map[string]string, targets []configdomain.RouteTarget, now time.Time) []runtimestate.Target {
	out := make([]runtimestate.Target, len(targets))
	for i, t := range targets {
		pconf, _ := configdomain.ProviderConfig(cfg, parentOf, t.Provider)
		out[i] = runtimestate.Target{
			Provider:       t.Provider,
			Parent:         parentOf[t.Provider],
			Model:          t.Model,
			Priority:       t.Priority,
			PeakMultiplier: pconf.PeakMultiplier(now),
			Billing:        declaredBillingClass(pconf),
		}
	}
	return out
}

// runtimeTargetsBare projects just provider+model: the cooldown/recovery
// checks key on the provider alone — no parent link, no scheduling metadata.
func runtimeTargetsBare(targets []configdomain.RouteTarget) []runtimestate.Target {
	out := make([]runtimestate.Target, len(targets))
	for i, t := range targets {
		out[i] = runtimestate.Target{Provider: t.Provider, Model: t.Model}
	}
	return out
}

// scheduleInput fills the cfg-derived fields shared by every DecideOrder/
// PreviewOrder call site; callers overlay Exposed/SessionKey/Commit/
// QuotaMaxAge/Generation (each site differs on exactly those).
func scheduleInput(cfg *configdomain.Config, exposed string, targets []runtimestate.Target, routeKeys map[string]bool, now time.Time) runtimestate.ScheduleInput {
	return runtimestate.ScheduleInput{
		Exposed: exposed,
		// The route's scheduling strategy (inline `strategy:` in the routes
		// block; quota unless declared). Synthetic cross-route keys
		// ("<route>#req"/"<route>#ctx") resolve to the base route's strategy.
		Strategy:  cfg.RouteStrategyFor(exposed),
		Targets:   targets,
		RouteKeys: routeKeys,
		Dwell:     cfg.Scheduling.Dwell(),
		// Each binding's idle horizon follows its OWN route's strategy (the
		// sweep covers every route's bindings, not just this input's).
		DwellForRoute: func(route string) time.Duration {
			return cfg.Scheduling.DwellFor(cfg.RouteStrategyFor(route))
		},
		SwitchMargin:      cfg.Scheduling.SwitchMargin(),
		Now:               now,
		QualityErrWeight:  cfg.Scheduling.QualityErrorWeightValue(),
		QualityTTFTWeight: cfg.Scheduling.QualityTTFTWeightValue(),
	}
}

// pinForces reports whether an active pin for `exposed` is in effect over the
// given ordered targets (i.e. decideOrder narrowed to the pinned provider). When
// true, forward treats the route as pinned-exclusive: request-aware routing is
// skipped (no reroute away from the pin) and tryTarget bypasses the circuit.
func (p *Proxy) pinForces(exposed string, ordered []configdomain.RouteTarget, parentOf map[string]string) bool {
	targets := make([]runtimestate.Target, len(ordered))
	for index, target := range ordered {
		targets[index] = runtimestate.Target{
			Provider: target.Provider,
			Parent:   parentOf[target.Provider],
			Model:    target.Model,
		}
	}
	return p.runtimeState.PinForces(exposed, targets, time.Now())
}

// decideOrder computes the try-order for targets and the provider to park sticky
// on ("" = leave the current sticky untouched), WITHOUT mutating sticky (the
// counter bump when commit=true is the one exception — it advances the per-parent
// round-robin, not sticky). schedule() commits the sticky on the (session, route)
// key; scheduleStatus() (the /debug/schedule endpoint) calls this with commit=false
// for a read-only peek. parentOf resolves pooled virtual ids to their parent's
// config (billing/peak are parent-level, not per-account) AND drives per-parent
// round-robin assignment of new sessions.
func (p *Proxy) decideOrder(cfg *configdomain.Config, parentOf map[string]string, exposed, sessionKey string, targets []configdomain.RouteTarget, now time.Time, commit, stickyOff bool, routeKeys map[string]bool, generations ...uint64) (ordered []configdomain.RouteTarget, stickyToSet, source string) {
	input := scheduleInput(cfg, exposed, fullRuntimeTargets(cfg, parentOf, targets, now), routeKeys, now)
	input.SessionKey = sessionKey
	input.IgnoreSticky = stickyOff
	input.QuotaMaxAge = p.quotaFreshnessMaxAge(cfg)
	input.Commit = commit
	input.Generation = runtimestate.GenerationArg(generations)
	result := p.runtimeState.DecideOrder(input)
	ordered = make([]configdomain.RouteTarget, 0, len(result.Order))
	for _, index := range result.Order {
		ordered = append(ordered, targets[index])
	}
	return ordered, result.StickyProvider, result.Source
}

// scheduleStatus builds a read-only JSON snapshot of what each route would
// schedule right now: the first-choice provider, the full ordered list (with
// tier/surplus/availability/peak per provider), and the current sticky selection
// (+ dwell remaining). Used by the /debug/schedule endpoint. It does NOT mutate
// sticky — it previews the detached Manager dashboard snapshot.
//
// Credential pools are surfaced (Task 9 observability): each virtual in `ordered`
// carries its `pool_parent`, and each route whose targets share a pool carries a
// `pools` summary (parent + total accounts + how many are currently available).
// Existing fields are unchanged — consumers that don't read the new fields see
// the same shape as before.
func (p *Proxy) scheduleStatus() []byte {
	now := time.Now()
	p.mu.RLock()
	cfg := p.cfg
	expanded := p.expandedRoutes
	parentOf := p.parentOf
	poolIndex := p.poolIndex
	RuntimeSnapshot := p.runtimeState.Dashboard(now)
	p.mu.RUnlock()
	return scheduleStatusFromSnapshot(
		cfg,
		expanded,
		parentOf,
		poolIndex,
		RuntimeSnapshot,
		credentialErrClasses(p.quota.SyncErrors()),
		now,
	)
}

// credentialErrClasses projects the tracker's raw sync-error records into the
// provider → credential-class map the schedule preview badges nodes with
// (nil-safe on a nil map / quota-disabled Proxy: nothing to badge).
func credentialErrClasses(errs map[string]runtimestate.QuotaSyncError) map[string]string {
	if len(errs) == 0 {
		return nil
	}
	out := make(map[string]string, len(errs))
	for key, e := range errs {
		if class := runtimestate.CredentialErrClass(e.Err); class != "" {
			out[key] = class
		}
	}
	return out
}

// scheduleStatusFromSnapshot is deliberately pure with respect to Proxy and
// Manager state. Both /debug/schedule and /api/status pass one dashboard
// snapshot captured alongside one config generation; the displayed ordering,
// health, quota facts, pin, sticky, and spread position therefore cannot mix
// independent runtime reads. credErrs is the tracker-side credential-class
// projection of failed quota syncs (credentialErrClasses): ranking still uses
// the last-known-good snapshots by design, so the badge is the display's way
// of saying "this node's credential is dead even though it ranks here".
func scheduleStatusFromSnapshot(
	cfg *configdomain.Config,
	expanded map[string][]configdomain.RouteTarget,
	parentOf map[string]string,
	poolIndex map[string][]string,
	RuntimeSnapshot runtimestate.DashboardSnapshot,
	credErrs map[string]string,
	now time.Time,
) []byte {
	avail := func(name string) bool {
		state, ok := RuntimeSnapshot.Providers[name]
		return !ok || state.Available
	}
	// A forwarding-path credential denial badges the node the way a failed
	// sync's credential class does (see provInfo.Credential): the node still
	// ranks here, but the badge explains why it keeps failing over — for the
	// console-only providers it is the ONLY credential signal. The poll's
	// class wins for a key both sources describe.
	if len(RuntimeSnapshot.CredentialDenials) > 0 {
		merged := make(map[string]string, len(credErrs)+len(RuntimeSnapshot.CredentialDenials))
		for name, class := range credErrs {
			merged[name] = class
		}
		for name, denial := range RuntimeSnapshot.CredentialDenials {
			if merged[name] == "" {
				merged[name] = denial.Class
			}
		}
		credErrs = merged
	}

	type provInfo struct {
		Provider   string  `json:"provider"`
		PoolParent string  `json:"pool_parent,omitempty"`
		Priority   int     `json:"priority"`
		Tier       string  `json:"tier"`
		Surplus    float64 `json:"surplus"`
		// QualityPenalty is subtracted from Surplus for ordering — surfacing it
		// explains WHY a quota-rich but degrading provider sank in the order.
		QualityPenalty float64 `json:"quality_penalty"`
		Available      bool    `json:"available"`
		Peak           bool    `json:"peak"`
		// Credential badges a node whose most recent quota sync failed with a
		// CREDENTIAL-class error ("session-expired" / "not-logged-in" /
		// "auth", classified by runtime.CredentialErrClass from the tracker's
		// sync-error record — NOT from the kept snapshot, which by design
		// still carries the last-known-good numbers). Ranking is unchanged:
		// the badge explains why a top-ranked node keeps failing over, it
		// does not re-rank. Omitted when the last sync succeeded or failed
		// non-credential (network blip, 5xx).
		Credential string `json:"credential,omitempty"`
		// BillingDeclared is the config `billing:` label (metadata only — the
		// scheduling tier above stays measured-only by design). Surfaced so the
		// UI can annotate unmeasured nodes with their declared billing class
		// instead of a flat "unmeasured"; omitted when the config declares none.
		BillingDeclared string `json:"billing_declared,omitempty"`
	}
	type poolInfo struct {
		Parent    string `json:"parent"`
		Accounts  int    `json:"accounts"`
		Available int    `json:"available"`
	}
	type routeInfo struct {
		First string `json:"first"`
		// Strategy is the route's scheduling strategy (the routes block's
		// inline `strategy:`): present only when a route opts out of the
		// default quota ranking ("load_balance" = even round-robin rotation).
		Strategy string     `json:"strategy,omitempty"`
		Ordered  []provInfo `json:"ordered"`
		Sticky   string     `json:"sticky,omitempty"`
		DwellRem float64    `json:"sticky_dwell_remaining_sec,omitempty"`
		// StickySessions counts live (session, route) bindings parked on this
		// route (each dwells independently); the sessionless `sticky` field
		// above covers only the route-keyed fallback binding.
		StickySessions int        `json:"sticky_sessions,omitempty"`
		Pools          []poolInfo `json:"pools,omitempty"`
		Pin            string     `json:"pin,omitempty"`
		PinExpires     string     `json:"pin_expires,omitempty"`
		// Blocked explains WHY the route currently schedules nothing (one
		// entry per servable target, backend-derived — the UI never
		// re-classifies). Only present when ordered is empty; a route with
		// servable targets never carries it. Operator-disabled targets never
		// appear here — disable is deliberate, reversible operator state
		// (Status→Models), not a scheduling anomaly needing explanation.
		Blocked []blockedInfo `json:"blocked,omitempty"`
		// Skipped is the partial-chain counterpart of Blocked: one entry per
		// route target the availability filter (circuit / quota exhaustion /
		// rate limit / freeze) left OUT of the chain, with the same
		// reason/until shape. Without it a silently skipped fallback is
		// indistinguishable from a misconfigured route. Operator-disabled
		// targets never appear here either (same rationale as Blocked); pin
		// narrowing never produces entries (the preview chain is computed
		// with pins ignored).
		Skipped []blockedInfo `json:"skipped,omitempty"`
	}

	models := map[string]routeInfo{}
	routeKeys := make(map[string]bool, len(expanded))
	for k := range expanded {
		routeKeys[k] = true
	}
	for exposed, targets := range expanded {
		runtimeTargets := fullRuntimeTargets(cfg, parentOf, targets, now)
		// Operator disabled-model override: a route whose EVERY target is
		// disabled is hidden from /v1/models and cannot be served — listing it
		// here would render an empty chain block on the Status→Schedule page.
		// Partially disabled routes keep listing (their remaining chain already
		// excludes the disabled targets — PreviewOrder filters candidates).
		if RuntimeSnapshot.RouteFullyDisabled(runtimeTargets) {
			continue
		}
		baseInput := scheduleInput(cfg, exposed, runtimeTargets, routeKeys, now)
		baseInput.QuotaMaxAge = 3 * cfg.Scheduling.PollInterval()
		baseInput.Generation = RuntimeSnapshot.Generation
		// Surface an active manual pin (hot-switch) so /debug/schedule shows WHY
		// a route is narrowed to one provider, plus its expiry. The pin is
		// OVERLAID on the default scheduling chain rather than replacing it:
		// `ordered` carries the unpinned chain (IgnorePins — what unpinning
		// restores) while `first` stays the EFFECTIVE choice, computed from
		// the pin-applied preview.
		pin, pinned := RuntimeSnapshot.Pins[exposed]
		ri := routeInfo{}
		// Annotate only non-default strategies (the repo's schedule-JSON
		// convention: default-state fields stay omitted; "quota" is the
		// historical behavior and needs no annotation).
		if strategy := cfg.RouteStrategyFor(exposed); strategy != configdomain.RouteStrategyQuota {
			ri.Strategy = strategy
		}
		if pinned {
			ri.Pin = pin.Provider
			ri.PinExpires = pin.ExpiresLabel(now)
			if eff := RuntimeSnapshot.PreviewOrder(baseInput); len(eff.Order) > 0 {
				ri.First = targets[eff.Order[0]].Provider
			}
			baseInput.IgnorePins = true
		}
		decision := RuntimeSnapshot.PreviewOrder(baseInput)
		ordered := make([]configdomain.RouteTarget, 0, len(decision.Order))
		for _, index := range decision.Order {
			ordered = append(ordered, targets[index])
		}
		if !pinned && len(ordered) > 0 {
			ri.First = ordered[0].Provider
		}
		// Empty chain: explain why (quota exhaustion / cooldown / freeze per
		// servable target — operator-disabled targets are omitted by
		// blockedReasons) instead of leaving the UI to say just "no
		// providers".
		if len(ordered) == 0 {
			ri.Blocked = blockedReasons(RuntimeSnapshot, runtimeTargets, now, 3*cfg.Scheduling.PollInterval())
		} else {
			// Partial chain: surface the targets left OUT of the chain with
			// their reasons (availability filter — the preview ignores pins,
			// so pin narrowing never lands here; operator-disabled targets are
			// omitted by blockedReasons). Every available non-disabled
			// candidate is in decision.Order by construction, so
			// not-in-Order ⟺ excluded with a classifiable reason.
			inOrder := make([]bool, len(runtimeTargets))
			for _, index := range decision.Order {
				inOrder[index] = true
			}
			var skippedTargets []runtimestate.Target
			for i, rt := range runtimeTargets {
				if !inOrder[i] {
					skippedTargets = append(skippedTargets, rt)
				}
			}
			if len(skippedTargets) > 0 {
				ri.Skipped = blockedReasons(RuntimeSnapshot, skippedTargets, now, 3*cfg.Scheduling.PollInterval())
			}
		}
		// Track which parents appear in `ordered` so the route-level `pools`
		// summary can be emitted. A parent may have more accounts in poolIndex
		// than are currently in `ordered` (some unavailable) — Accounts uses
		// poolIndex (total), Available counts only those in `ordered`.
		parentSeen := map[string]bool{}
		for orderIndex, t := range ordered {
			targetIndex := decision.Order[orderIndex]
			pconf, _ := configdomain.ProviderConfig(cfg, parentOf, t.Provider)
			parent := parentOf[t.Provider]
			if parent != "" {
				parentSeen[parent] = true
			}
			ri.Ordered = append(ri.Ordered, provInfo{
				Provider:        t.Provider,
				PoolParent:      parent,
				Priority:        t.Priority,
				Tier:            billingClassName(decision.Facts[targetIndex].Billing),
				Surplus:         decision.Facts[targetIndex].Surplus,
				QualityPenalty:  decision.Facts[targetIndex].QualityPenalty,
				Available:       avail(t.Provider),
				Peak:            pconf.PeakMultiplier(now) > 1,
				Credential:      credErrs[t.Provider],
				BillingDeclared: pconf.Billing,
			})
		}
		if len(parentSeen) > 0 {
			parents := make([]string, 0, len(parentSeen))
			for pp := range parentSeen {
				parents = append(parents, pp)
			}
			sort.Strings(parents)
			for _, parent := range parents {
				availCount := 0
				for _, t := range ordered {
					if parentOf[t.Provider] == parent && avail(t.Provider) {
						availCount++
					}
				}
				ri.Pools = append(ri.Pools, poolInfo{
					Parent:    parent,
					Accounts:  len(poolIndex[parent]),
					Available: availCount,
				})
			}
		}
		// The route's own dwell: a load_balance route keeps sessions for
		// load_balance_dwell, the rest for sticky_dwell.
		dwell := cfg.Scheduling.DwellFor(cfg.RouteStrategyFor(exposed))
		if cur := RuntimeSnapshot.Sticky[exposed]; cur.Provider != "" {
			ri.Sticky = cur.Provider
			if rem := dwell - now.Sub(cur.Since); rem > 0 && rem < dwell {
				ri.DwellRem = rem.Seconds()
			}
		}
		// Session bindings are (session, route)-keyed (runtime.StickyKey);
		// surface how many live conversations are parked on this route so
		// per-route granularity is visible in the Status view.
		if sessions := runtimestate.CountRouteSessionSticky(
			RuntimeSnapshot.Sticky, exposed, now, dwell,
		); sessions > 0 {
			ri.StickySessions = sessions
		}
		models[exposed] = ri
	}
	out, _ := json.Marshal(map[string]any{"models": models})
	return out
}

// billingClassName renders a BillingClass for the /debug/schedule + doctor output.
func billingClassName(b provider.BillingClass) string {
	switch b {
	case provider.BillingPlan:
		return "plan"
	case provider.BillingPayG:
		return "pay-as-you-go"
	default:
		return "unknown"
	}
}

// blockedInfo is one target's down classification for the empty-chain
// schedule case, most-explanatory reason first: frozen > rate-limited >
// quota-exhausted > circuit > concurrency-saturated > model-locked >
// unavailable. Derived from the same detached dashboard snapshot the schedule
// preview used.
type blockedInfo struct {
	Provider string `json:"provider"`
	Reason   string `json:"reason"`
	Until    string `json:"until,omitempty"` // RFC3339 recovery hint when known
}

// blockedReasons classifies every SERVABLE target a route could not schedule
// (the empty-chain Blocked list and the partial-chain Skipped tail share it)
// so the Status→Schedule view can show WHY instead of a bare "no providers" —
// the same facts the availability filter used (frozen / rate-limit / quota
// exhaustion / circuit / concurrency saturation / model lock), read from the
// same detached dashboard
// snapshot (single source, no second lock). Operator-disabled targets are
// dropped entirely: the disable is deliberate, reversible operator state
// surfaced in Status→Models, not a scheduling anomaly the chain should
// re-advertise; a not-fully-disabled route always keeps at least one
// non-disabled target, so Blocked is never emptied by this filter.
func blockedReasons(snapshot runtimestate.DashboardSnapshot, targets []runtimestate.Target, now time.Time, quotaMaxAge time.Duration) []blockedInfo {
	out := make([]blockedInfo, 0, len(targets))
	for _, target := range targets {
		if snapshot.TargetDisabledSnapshot(target) {
			continue
		}
		info := blockedInfo{Provider: target.Provider, Reason: "unavailable"}
		state, hasState := snapshot.Providers[target.Provider]
		until := func(t time.Time) string {
			if t.IsZero() || !t.After(now) {
				return ""
			}
			return t.UTC().Format(time.RFC3339)
		}
		switch {
		case hasState && state.Frozen:
			info.Reason = "frozen"
		case hasState && now.Before(state.RateLimitedUntil):
			info.Reason, info.Until = "rate-limited", until(state.RateLimitedUntil)
		case runtimestate.QuotaExhaustedUntil(snapshot.Quotas[target.Provider], now, quotaMaxAge) != (time.Time{}):
			info.Reason = "quota-exhausted"
			info.Until = until(runtimestate.QuotaExhaustedUntil(snapshot.Quotas[target.Provider], now, quotaMaxAge))
		case hasState && (state.CircuitState == "open" || state.CircuitState == "half_open"):
			info.Reason, info.Until = "circuit", until(state.CircuitOpenUntil)
		case hasState && state.ConcurrencyCap > 0 && state.Inflight >= state.ConcurrencyCap:
			// Busy, not broken: a slot frees when one of the account's
			// requests completes, so there is no dated recovery hint.
			info.Reason = "concurrency-saturated"
		default:
			for _, lock := range snapshot.ModelLocks[target.Provider] {
				if lock.Model == target.Model && now.Before(lock.LockedUntil) {
					info.Reason, info.Until = "model-locked", until(lock.LockedUntil)
					break
				}
			}
		}
		out = append(out, info)
	}
	return out
}
