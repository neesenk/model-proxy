// proxy_read_endpoints.go — application-to-Manager health/cooldown/param-block adapter, plus the read-only /debug/route preview endpoint.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/forward"
	"model-proxy/internal/observe/counters"
	"model-proxy/internal/protocol"
	"model-proxy/internal/routing"
	runtimestate "model-proxy/internal/runtime"
	"model-proxy/internal/targetexec"
	"net/http"
	"strings"
	"time"
)

// quotaFreshnessMaxAge keeps every consumer of the quota-snapshot freshness
// window (scheduling skip, failure classification) on the SAME frozen source
// the quota poll ticker captured at Start — a hot quota_poll_interval change
// must not split the window from the actual polling cadence (pitfalls #29).
// The fallback covers degenerate trackers in tests.
func (p *Proxy) quotaFreshnessMaxAge(fallback *configdomain.Config) time.Duration {
	if p.quota != nil {
		return p.quota.FreshnessMaxAge()
	}
	return 3 * fallback.Scheduling.PollInterval()
}

func (p *Proxy) takeHalfOpenSlot(name string, generations ...uint64) bool {
	return p.runtimeState.TakeHalfOpenSlot(
		name,
		runtimestate.GenerationArg(generations),
	)
}

func (p *Proxy) releaseHalfOpenSlot(name string, generations ...uint64) {
	p.runtimeState.ReleaseHalfOpenSlot(
		name,
		runtimestate.GenerationArg(generations),
	)
}

func (p *Proxy) recordSuccess(name, model string, generations ...uint64) {
	p.runtimeState.RecordSuccess(
		name,
		model,
		runtimestate.GenerationArg(generations),
	)
}

// recordAttemptQuality feeds a committed attempt's TTFT into the provider's
// quality EWMA (scheduling penalty signal). Only called for successful
// commits — terminal errors flow through recordFailure instead.
func (p *Proxy) recordAttemptQuality(name string, ttft time.Duration, generations ...uint64) {
	p.runtimeState.RecordAttemptQuality(
		name,
		ttft,
		runtimestate.GenerationArg(generations),
	)
}

// recordFailure increments a provider's consecutive failures and opens the
// circuit (for cooldown) once the streak reaches the threshold AND has
// persisted for Scheduling.Persist. Clears any half-open slot.
func (p *Proxy) recordFailure(name string, sched configdomain.Scheduling, generations ...uint64) {
	p.runtimeState.RecordFailure(
		name,
		sched.Threshold(),
		sched.Cooldown(),
		sched.Persist(),
		runtimestate.GenerationArg(generations),
	)
}

// recordGatewayRefusal counts an edge/WAF 403 on the account's gateway-refusal
// streak: the circuit's own cooldown and half-open probe, none of the failure
// or credential accounting.
func (p *Proxy) recordGatewayRefusal(name string, sched configdomain.Scheduling, generations ...uint64) {
	p.runtimeState.RecordGatewayRefusal(
		name,
		sched.Cooldown(),
		sched.Persist(),
		runtimestate.GenerationArg(generations),
	)
}

// modelLocked is the lock-taking variant for tryTarget's entry check.
func (p *Proxy) modelLocked(provider, model string, now time.Time) bool {
	return p.runtimeState.ModelLocked(provider, model, now)
}

// recordModelFailure locks (provider, model) for model_lockout. Model-level
// failures (404 / model-denied / empty 200) never touch the account's circuit
// breaker — the account may serve its other models fine.
func (p *Proxy) recordModelFailure(provider, model string, sched configdomain.Scheduling, generations ...uint64) {
	p.runtimeState.RecordModelFailure(
		provider,
		model,
		sched.ModelLockoutDuration(),
		runtimestate.GenerationArg(generations),
	)
}

// resetHealth clears frozen runtime health state (circuit-open cooldowns,
// rate-limit cooldowns, model lockouts) so the named provider — or every
// provider when name == "" — is retried immediately instead of waiting out a
// possibly hours-long cooldown (quota-exhausted 429s). Learned param
// blocklists, sticky routes, and pins are NOT cleared (request-shape
// knowledge / routing decisions, not frozen health). A pooled parent name
// matches all its virtual accounts (same matching as pins). Returns the
// cleared provider names + the number of model locks removed.
func (p *Proxy) resetHealth(name string) (cleared []string, locks int) {
	p.mu.RLock()
	parentOf := p.parentOf
	p.mu.RUnlock()
	return p.runtimeState.ResetHealth(name, parentOf)
}

// freezeHealth marks the matched providers as operator-frozen (excluded from
// scheduling until unfreeze). Unlike resetHealth, freeze always requires an
// explicit target — an empty name matches nothing (no freeze-all). Match
// semantics otherwise mirror resetHealth; unlike it, the match iterates the
// KNOWN universe of runtime provider keys — the current generation's provider
// impls (config names + pooled virtual `name#id` keys) — so a never-failed
// provider (no health entry yet) can be frozen too. A nil known derives that
// universe from the current generation under the same read lock as parentOf,
// so the two can never cross generations.
func (p *Proxy) freezeHealth(name string, known []string) (frozen []string) {
	p.mu.RLock()
	parentOf := p.parentOf
	if known == nil {
		known = make([]string, 0, len(p.providers))
		for key := range p.providers {
			known = append(known, key)
		}
	}
	p.mu.RUnlock()
	return p.runtimeState.FreezeHealth(name, parentOf, known)
}

// cooldownState inspects a route's target providers' health (and quota
// exhaustion — skipped targets never earn a health entry) for the wait-retry
// decision: allDown = EVERY target is currently unavailable; allRateLimited =
// every down reason is rate-limit/quota class (the honest terminal status is
// then 429, not 502); earliest = soonest recovery across targets.
func (p *Proxy) cooldownState(targets []configdomain.RouteTarget, now time.Time, quotaMaxAge time.Duration) (allDown, allRateLimited bool, earliest time.Time) {
	return p.runtimeState.CooldownState(runtimeTargetsBare(targets), now, quotaMaxAge)
}

// hasRecoveredUntried reports the TOCTOU case: a target is available now but was
// NOT tried in the failed pass — its cooldown lapsed mid-pass while a sibling
// re-failed, OR every target recovered simultaneously after schedule dropped them
// all. The caller answers with an immediate zero-wait re-schedule instead of a
// terminal error. No "at least one other target still cooling" precondition: that
// made the all-recover-simultaneously case terminally fail. The round budget in
// forward (≤2 retries) bounds the loop. Quota-exhausted (skipped) targets never
// count as recovered.
func (p *Proxy) hasRecoveredUntried(targets []configdomain.RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) bool {
	return p.runtimeState.HasRecoveredUntried(runtimeTargetsBare(targets), tried, now, quotaMaxAge)
}

// slotWaitTargets reports which targets are unavailable solely because their
// concurrency slots are full — each becomes schedulable the moment one of its
// requests completes. A route with one is worth a bounded wait rather than an
// immediate error, and the wait parks on exactly these. The runtime answers
// in (provider, model); the caller's own target values are returned.
func (p *Proxy) slotWaitTargets(targets []configdomain.RouteTarget, now time.Time, quotaMaxAge time.Duration) []configdomain.RouteTarget {
	waitable := p.runtimeState.SlotWaitTargets(runtimeTargetsBare(targets), now, quotaMaxAge)
	if len(waitable) == 0 {
		return nil
	}
	out := make([]configdomain.RouteTarget, 0, len(waitable))
	for _, target := range targets {
		for _, w := range waitable {
			if w.Provider == target.Provider && w.Model == target.Model {
				out = append(out, target)
				break
			}
		}
	}
	return out
}

// waitInflightSlot parks the caller until one of the targets frees a
// concurrency slot, max elapses, or ctx ends. It is the event-driven sibling
// of the cooldown wait: a slot frees when a request completes, not at a
// dated moment.
func (p *Proxy) waitInflightSlot(targets []configdomain.RouteTarget, quotaMaxAge, max time.Duration, ctx context.Context) (freed, canceled bool) {
	return p.runtimeState.WaitInflightSlot(runtimeTargetsBare(targets), quotaMaxAge, max, ctx)
}

// latchValue reads the (session, route) latch from the runtime Manager and
// projects it into the forward package's consumer-owned value type.
func (p *Proxy) latchValue(sessionKey, route string) (forward.Latch, bool) {
	v, ok := p.runtimeState.LatchValue(sessionKey, route)
	return forward.Latch{Target: v.Target, Since: v.Since, BadRuns: v.BadRuns}, ok
}

// recordLatchOutcome forwards one request outcome to the runtime Manager's
// atomic latch recorder: the expiry check, streak increment/reset and
// escalation happen in ONE Manager critical section (no read-modify-write
// window across concurrent requests of the same session). The generation
// comes from the request snapshot.
func (p *Proxy) recordLatchOutcome(outcome forward.LatchOutcome, generation uint64) bool {
	return p.runtimeState.RecordLatchOutcome(runtimestate.LatchOutcome{
		SessionKey:  outcome.SessionKey,
		Route:       outcome.Route,
		Now:         outcome.Now,
		Dwell:       outcome.Dwell,
		Consecutive: outcome.Consecutive,
		Target:      outcome.Target,
		BadSignals:  outcome.BadSignals,
		Good:        outcome.Good,
	}, generation)
}

// checkRepeatTurn adapts runtime.Manager.CheckRepeatTurn for the forward RouteState
// port. The window is caller-supplied (escalation.dwell).
func (p *Proxy) checkRepeatTurn(sessionKey, route, turnKey string, now time.Time, window time.Duration, generation uint64) bool {
	return p.runtimeState.CheckRepeatTurn(sessionKey, route, turnKey, now, window, generation)
}

// learnParamBlock records an upstream-rejected top-level request parameter for
// a (provider, model); subsequent requests strip it preemptively
// (applyParamBlock). Scoped per MODEL: one model's quirk (e.g. reasoning
// models rejecting temperature) must not strip params for its siblings.
// Reports whether the parameter is newly learned (for log-once).
func (p *Proxy) learnParamBlock(provider, model, param string, generations ...uint64) (isNew bool) {
	return p.runtimeState.LearnParamBlock(
		provider,
		model,
		param,
		runtimestate.GenerationArg(generations),
	)
}

// applyParamBlock strips every learned-unsupported top-level parameter for the
// (provider, model) from the outgoing body. The dialect lessons rewrite
// instead of strip: ParamDeveloperRole renames developer→system roles,
// ParamThinkingAdaptive rewrites budget thinking to the adaptive spelling.
// Best-effort: a non-JSON body (or one the params aren't in) passes through
// unchanged.
func (p *Proxy) applyParamBlock(provider, model string, body []byte) []byte {
	for _, param := range p.runtimeState.ParamBlock(provider, model) {
		switch param {
		case targetexec.ParamDeveloperRole:
			if nb, did := targetexec.RenameDeveloperRole(body); did {
				body = nb
			}
			continue
		case targetexec.ParamThinkingAdaptive:
			if nb, did := targetexec.RewriteThinkingAdaptive(body); did {
				body = nb
			}
			continue
		}
		if nb, did := targetexec.StripTopLevelParam(body, param); did {
			body = nb
		}
	}
	return body
}

// recordRateLimit marks a provider rate-limited until `until` (extends if later),
// records the exhaustion class for display, and clears any half-open slot. Does
// not count toward the circuit. It then triggers an async quota refresh of the
// provider so its snapshot is fresh when the rate-limit clears.
func (p *Proxy) recordRateLimit(name string, until time.Time, kind runtimestate.RateLimitKind, generations ...uint64) {
	generation := runtimestate.GenerationArg(generations)
	if !p.runtimeState.RecordRateLimit(name, until, kind, generation) {
		return
	}
	if p.quota != nil {
		// refreshAsync is tracked + stop-aware: a 429-triggered refresh can't
		// outlive Proxy.Close (no persist after the final flush).
		p.quota.RefreshAsync(name, generation)
	}
}

// recordCredentialDenied stores the credential failure the executor PROVED
// for one account (targetexec's account attributions: an upstream 401 after
// refresh, an account-disablement code, a lapsed plan subscription). It is
// what the credential banner, the Accounts pill and the schedule badge read
// for providers whose quota poll never contacts the upstream; the lifecycle
// (cleared by the account's next success, pruned to live keys on reload) is
// runtime.Manager.RecordCredentialDenial's.
func (p *Proxy) recordCredentialDenied(name, class string, evidence []byte, generations ...uint64) {
	p.runtimeState.RecordCredentialDenial(
		name,
		class,
		string(evidence),
		runtimestate.GenerationArg(generations),
	)
}

// takeInflight / releaseInflight are the occupancy ledger against the runtime
// Manager, shared by the executor (through proxyHealthGate) and the guard
// adjudication exchange: one slot per request against an account, from
// dispatch to completion. Not generation-gated: a running request is a fact
// about the process whatever generation captured it. The release's outcome is
// the request's upstream verdict (runtimestate.InflightOutcome) — only a
// verdict moves an inferred concurrency cap.
func (p *Proxy) takeInflight(provider string) (runtimestate.InflightSlot, bool) {
	return p.runtimeState.TakeInflightSlot(provider)
}

func (p *Proxy) releaseInflight(slot runtimestate.InflightSlot, outcome runtimestate.InflightOutcome) (int, bool) {
	return p.runtimeState.ReleaseInflightSlot(slot, outcome)
}

// recordConcurrencyLimit stores what a 429 proved about an account's
// concurrency limit (the upstream's statement, or the requests that were in
// flight when an unstated 429 came) and returns the cap now in force with
// whether this report moved it. The lifecycle is
// runtime.Manager.NoteConcurrencyLimit's.
func (p *Proxy) recordConcurrencyLimit(provider string, limit, inflight int, generations ...uint64) (int, bool) {
	return p.runtimeState.NoteConcurrencyLimit(provider, limit, inflight, runtimestate.GenerationArg(generations))
}

// serveRoutePreview answers "where would this request go RIGHT NOW?" — the
// same early forward steps (model extraction, route lookup,
// pin / force narrowing, scheduling preview, per-target request-fit verdicts)
// with NO upstream call and NO scheduler mutation (the ordering comes from the
// detached Manager preview, same as /debug/schedule). POST the body exactly as
// the client would send it; ?proto= overrides the protocol (default anthropic)
// and the x-mp-force-provider header participates like in a real request, as
// does the routing affinity key (x-claude-code-session-id, else the body's
// session fields, else the other allowlisted session headers).
func (p *Proxy) serveRoutePreview(w http.ResponseWriter, r *http.Request) {
	writeJSON := func(status int, v any) {
		data, err := json.Marshal(v)
		if err != nil {
			http.Error(w, "marshal preview: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(status)
		w.Write(data)
	}
	proto := r.URL.Query().Get("proto")
	if proto == "" {
		proto = "anthropic"
	}
	if proto != "anthropic" && proto != "openai" && proto != "responses" && proto != "decisions" {
		writeJSON(http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("unknown proto %q", proto)})
		return
	}

	// One config generation + one detached runtime dashboard, same pairing as
	// scheduleStatus: the ordering/health/quota/pin facts below cannot mix
	// independent reads.
	now := time.Now()
	p.mu.RLock()
	cfg := p.cfg
	expanded := p.expandedRoutes
	parentOf := p.parentOf
	routeKeys := p.routeKeys
	cat := p.catalog
	dash := p.runtimeState.Dashboard(now)
	guardScanner := p.guardScanner
	p.mu.RUnlock()

	maxBody := cfg.MaxRequestBodyBytesValue()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	r.Body.Close()
	if err != nil {
		writeJSON(http.StatusBadRequest, map[string]any{"error": "read body: " + err.Error()})
		return
	}
	if int64(len(body)) > maxBody {
		writeJSON(http.StatusRequestEntityTooLarge, map[string]any{"error": "request body exceeds max_request_body_bytes"})
		return
	}
	// The same affinity key as the forward path (trusted header → body spec
	// fields → other session headers), derived from the body AS RECEIVED —
	// below the guard may hand back a redacted copy, and the live path reads
	// the session before the guard runs.
	affinityKey := forward.AffinityKey(r, body, cfg.RequestLog.ResolvedSessionHeaders())

	out := map[string]any{
		"protocol": proto,
		"agent":    counters.DetectAgent(r),
	}
	calledModel := protocol.ExtractModel(body)
	out["called_model"] = calledModel
	if calledModel == "" {
		out["route_found"] = false
		out["error"] = `missing or unparseable "model" field in request body`
		writeJSON(http.StatusOK, out)
		return
	}
	exposed := calledModel
	targets := expanded[exposed]
	prefixForced := ""
	if len(targets) == 0 {
		if pref, bare, isPrefix := routing.SplitProviderPrefix(cfg.Providers, calledModel); isPrefix {
			exposed = bare
			prefixForced = pref
			targets = routing.FilterTargetsByProvider(expanded[exposed], parentOf, pref)
		}
	}
	// Same operator disabled-model filter as forward's route lookup: disabled
	// targets are not candidates, and a fully disabled route previews as
	// route_found:false with the disabled reason. Pre-filter list kept for the
	// force-provider error attribution (disabled vs not-a-target), same as
	// forward.
	preDisabledTargets := targets
	targets = p.filterDisabledTargets(targets, parentOf)
	if len(targets) == 0 {
		out["exposed"] = exposed
		if prefixForced != "" {
			out["provider_prefix"] = prefixForced
		}
		out["route_found"] = false
		out["error"] = fmt.Sprintf("model %q is disabled", calledModel)
		writeJSON(http.StatusOK, out)
		return
	}
	out["exposed"] = exposed
	if prefixForced != "" {
		out["provider_prefix"] = prefixForced
	}
	out["route_found"] = true
	force := false
	if pin, ok := dash.Pins[exposed]; ok {
		for _, target := range targets {
			if target.Provider == pin.Provider || parentOf[target.Provider] == pin.Provider {
				force = true
				out["pinned"] = pin.Provider
				break
			}
		}
	}
	forcedProvider := forward.ForcedProviderFromRequest(r)
	if forcedProvider == "" {
		forcedProvider = prefixForced
	}
	if forcedProvider != "" {
		out["force_provider"] = forcedProvider
		narrowed := routing.FilterTargetsByProvider(targets, parentOf, forcedProvider)
		if len(narrowed) == 0 {
			out["ordered"] = []any{}
			if len(routing.FilterTargetsByProvider(preDisabledTargets, parentOf, forcedProvider)) > 0 {
				out["error"] = fmt.Sprintf("force-provider %q is disabled for model %q (operator toggle; re-enable it or drop the override)", forcedProvider, exposed)
			} else {
				out["error"] = fmt.Sprintf("force-provider %q is not a target for model %q", forcedProvider, exposed)
			}
			writeJSON(http.StatusOK, out)
			return
		}
		targets = narrowed
	}

	// The live path applies the outbound guard before request-profile planning.
	// Reuse its pure per-request decision here, but
	// deliberately omit live-only observation/session mutation.
	guardDecision := forward.EvaluateRequestGuard(cfg.Guard, guardScanner, body)
	blockKind, blockNames := guardDecision.Blocks(cfg.Guard)
	guardState := map[string]any{
		"secrets_action": cfg.Guard.SecretsAction(),
		"paths_action":   cfg.Guard.PathsAction(),
		"blocked":        blockKind != "",
	}
	if len(guardDecision.Secrets) > 0 {
		guardState["secrets"] = guardDecision.Secrets
	}
	if len(guardDecision.StrongPath) > 0 {
		guardState["strong_paths"] = guardDecision.StrongPath
	}
	if len(guardDecision.WeakPath) > 0 {
		guardState["weak_paths"] = guardDecision.WeakPath
	}
	if len(guardDecision.Secrets) > 0 && cfg.Guard.SecretsAction() == "redact" {
		guardState["body_redacted"] = true
	}
	out["guard"] = guardState
	body = guardDecision.ForwardBody
	if blockKind != "" {
		out["ordered"] = []any{}
		out["error"] = fmt.Sprintf("guard would block %s: %s", blockKind, strings.Join(blockNames, ", "))
		writeJSON(http.StatusOK, out)
		return
	}

	if affinityKey != "" {
		out["session_key"] = affinityKey
	}
	stickyOff := forward.StickyOverrideFromRequest(r)
	if stickyOff {
		out["sticky"] = "off"
	}
	input := scheduleInput(cfg, exposed, fullRuntimeTargets(cfg, parentOf, targets, now), routeKeys, now)
	input.SessionKey = affinityKey
	// The live path's affinity and source-of-record rules (forward.ScheduleStickyOff /
	// forward.ScheduleSourceOf), so the preview orders what a real request gets.
	input.IgnoreSticky = forward.ScheduleStickyOff(stickyOff, forcedProvider)
	input.QuotaMaxAge = 3 * cfg.Scheduling.PollInterval()
	input.Generation = dash.Generation
	decision := dash.PreviewOrder(input)
	if source := forward.ScheduleSourceOf(decision.Source, forcedProvider); source != "" {
		out["schedule_source"] = source
	}

	// Per-target fit verdicts against the request profile — the same facts
	// planner.Apply uses to narrow the route.
	profile := routing.Profile{}
	profileApplies := cat != nil && !force && forcedProvider == ""
	if profileApplies {
		profile = routing.ProfileRequest(body)
		out["request_profile"] = map[string]any{
			"estimated_tokens": profile.EstimatedTokens,
			"has_image":        profile.HasImage,
			"has_tools":        profile.HasTools,
		}
	}
	type previewTarget struct {
		Provider       string  `json:"provider"`
		Model          string  `json:"model"`
		Priority       int     `json:"priority"`
		Tier           string  `json:"tier"`
		Surplus        float64 `json:"surplus"`
		QualityPenalty float64 `json:"quality_penalty"`
		Available      bool    `json:"available"`
		Fits           bool    `json:"fits"`
		FitReason      string  `json:"fit_reason,omitempty"`
	}
	ordered := make([]previewTarget, 0, len(decision.Order))
	avail := func(name string) bool {
		state, ok := dash.Providers[name]
		return !ok || state.Available
	}
	for _, index := range decision.Order {
		t := targets[index]
		pt := previewTarget{
			Provider:       t.Provider,
			Model:          t.Model,
			Priority:       t.Priority,
			Tier:           billingClassName(decision.Facts[index].Billing),
			Surplus:        decision.Facts[index].Surplus,
			QualityPenalty: decision.Facts[index].QualityPenalty,
			Available:      avail(t.Provider),
			Fits:           true,
		}
		if profileApplies {
			pt.Fits, pt.FitReason = routing.FitVerdict(
				cat,
				routing.CapabilitiesFor(cfg, parentOf, t),
				t.Model,
				profile,
			)
		}
		ordered = append(ordered, pt)
	}
	out["ordered"] = ordered
	if cur := dash.Sticky[exposed]; cur.Provider != "" {
		out["sticky"] = cur.Provider
	}
	writeJSON(http.StatusOK, out)
}
