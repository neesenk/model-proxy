// services.go — the process-lifetime dependency bundle and consumer-owned
// ports the forward pipeline runs against, plus the pipeline engine itself.
package forward

import (
	"context"
	"net/http"
	"time"

	guardsession "model-proxy/internal/guard/session"
	"model-proxy/internal/observe/counters"
	observeevents "model-proxy/internal/observe/events"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/protocol"
	"model-proxy/internal/routing"
	"model-proxy/internal/targetexec"
)

// Services bundles the process-lifetime dependencies the request pipeline
// needs. internal/app assembles it from Proxy's process services; every field
// is a stable pointer or port that survives reload. Generation-owned values
// (config, providers, routes, guard) never appear here — they ride the
// per-request Snapshot.
type Services struct {
	Client         targetexec.Doer               // upstream HTTP client (default / fallback)
	Metrics        *counters.MetricsStore        // request counters; nil only in degenerate setups
	Tokens         *counters.TokenCounter        // SSE-scanned token usage; nil only in degenerate setups
	Agents         *counters.AgentCounter        // per-agent (UA) counters; nil only in degenerate setups
	Events         *observeevents.Hub            // live request monitor fan-out hub
	SessionScan    *guardsession.Store           // split-exfiltration session windows; nil = off
	ResponsesState *protocol.ResponsesStateStore // previous_response_id replay; nil = off
	ReqLog         *requestlog.Logger            // per-request access log; nil = disabled
	// Adjudicator is the process-lifetime AI second-opinion port for guard
	// pattern hits (nil = channel absent; the config gate lives in the
	// request snapshot's GuardConfig). Also enforces persisted high-verdict
	// session blocks.
	Adjudicator Adjudicator
	// ClientFor resolves the upstream client for one route target from the
	// request snapshot's config (app: Proxy.clientFor — per-provider proxy_url
	// → global proxy → env → system → direct). Nil falls back to Client.
	ClientFor func(cfg *Config, parentOf map[string]string, provider string) targetexec.Doer

	// NewHealthGate binds the app-owned health/circuit adapter
	// (targetexec.HealthGate) to the request snapshot's pool-virtual→parent
	// projection, so the wire-verdict 404 correction records under the
	// request's own generation parent.
	NewHealthGate func(Snapshot) targetexec.HealthGate
	// NewEffects binds app-owned observation (metrics, request log, live
	// events, tokens, agents, attempt quality) to one runtime generation:
	// the samples that are generation-gated (quality, error rate) are
	// recorded under the request's own generation. Nothing the effects do is
	// derived from config today — the day something is, it arrives here the
	// same way Schedule's config does, never read from reload-owned state.
	NewEffects func(generation uint64) targetexec.Effects

	// Schedule is the quota-aware scheduler (app: Proxy.schedule). The
	// generation argument binds the sticky/round-robin mutation to the
	// request's own snapshot generation. stickyOff (x-mp-sticky: off) opts
	// this request out of session affinity; the second return names the
	// engine that produced the first target (runtime.ScheduleSource*),
	// threaded to the request log as schedule.source. The third return names
	// the provider the scheduler bound the (sessionKey, exposed) slot to, ""
	// when it wrote no binding — what the pipeline re-stamps through
	// RouteState.RefreshSticky when the request ends.
	Schedule func(cfg *Config, parentOf map[string]string, exposed, sessionKey string, stickyOff bool, targets []RouteTarget, routeKeys map[string]bool, generation uint64) ([]RouteTarget, string, string)
	// ResolverState is the pool health/spread view routing.NewResolver needs
	// (app: Proxy). Used by decisions legs to pick a runnable virtual
	// out of a pooled parent.
	ResolverState routing.ResolverState

	// Now is the clock of the request's slot-wait time budget; nil = time.Now.
	// It is the one duration the pipeline adds up across its own waits, so it
	// is the one place a test hands in a clock it advances itself.
	Now func() time.Time
}

// RouteState is the consumer-owned pin/cooldown query surface the pipeline
// needs from the runtime Manager. internal/app implements it over Proxy's
// generation-tagged scheduling adapters.
type RouteState interface {
	// PinForces reports whether an active pin for `exposed` narrows the route
	// to the pinned provider (exclusive: no cross-route reroute, circuit
	// bypass).
	PinForces(exposed string, ordered []RouteTarget, parentOf map[string]string) bool
	// FilterDisabledTargets drops operator-disabled (provider, model) targets
	// (Web Status→Models toggle) from a route's target list. parentOf resolves
	// pooled virtual ids to their config-level parent so a parent-keyed
	// disable covers every account. The returned slice shares no state with
	// the runtime; when nothing is disabled the input slice is returned as-is.
	FilterDisabledTargets(targets []RouteTarget, parentOf map[string]string) []RouteTarget
	// CooldownState inspects the targets' health/quota for the wait-retry
	// decision: allDown = every target unavailable; allRateLimited = every
	// down reason is rate-limit/quota class; earliest = soonest recovery.
	CooldownState(targets []RouteTarget, now time.Time, quotaMaxAge time.Duration) (allDown, allRateLimited bool, earliest time.Time)
	// HasRecoveredUntried reports the TOCTOU case: a target is available now
	// but was NOT tried in the failed pass — answer with an immediate re-pass.
	HasRecoveredUntried(targets []RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) bool
	// SlotWaitTargets reports which of the targets are unavailable solely
	// because their concurrency slots are full — each becomes schedulable the
	// moment one of its requests completes. A route with one is worth a
	// bounded wait rather than an immediate error, and the wait parks on
	// exactly these.
	SlotWaitTargets(targets []RouteTarget, now time.Time, quotaMaxAge time.Duration) []RouteTarget
	// WaitInflightSlot parks until one of the targets frees a concurrency
	// slot, max elapses, or the context ends — which is the only outcome the
	// caller tells apart: canceled. Whether a slot actually freed is not
	// reported, because the next pass re-schedules either way (a slot may
	// have been taken again, or a target recovered for another reason). It
	// returns at once when a slot is already free, and without waiting when
	// no target could become schedulable by a freed slot.
	WaitInflightSlot(targets []RouteTarget, quotaMaxAge, max time.Duration, ctx context.Context) (canceled bool)
	// QuotaFreshnessMaxAge is the quota-snapshot freshness window shared by
	// the scheduling skip and the failure classification.
	QuotaFreshnessMaxAge(cfg *Config) time.Duration
	// LatchValue reads the current latch for (sessionKey, route), if any. The
	// caller (forward) decides whether the latch has expired.
	LatchValue(sessionKey, route string) (Latch, bool)
	// RecordLatchOutcome atomically applies one request outcome to the
	// (sessionKey, route) latch, generation-gated: the runtime Manager performs
	// the expiry check, the bad-run streak increment/reset and the escalation
	// in a single critical section, so concurrent requests of the same session
	// cannot lose updates. Returns true when the write was accepted.
	RecordLatchOutcome(outcome LatchOutcome, generation uint64) bool
	// CheckRepeatTurn reports whether the same conversational turn (turnKey)
	// was recently observed for this session and route, and records the current
	// observation. The window is caller-supplied (typically escalation.dwell).
	// The method is generation-gated and bounded; it returns false on generation
	// mismatch or missing keys.
	CheckRepeatTurn(sessionKey, route, turnKey string, now time.Time, window time.Duration, generation uint64) bool
	// RefreshSticky re-stamps the (sessionKey, route) binding the scheduler
	// wrote at scheduledAt with now — the time the request ended — so a
	// binding's dwell is idle time since the last response, not since the
	// request that produced it was scheduled. Generation-gated; true when
	// accepted. The runtime owns the three-way rule (a missing entry is
	// written back, the same provider is refreshed, a newer rebinding is left
	// alone).
	RefreshSticky(exposed, sessionKey, provider string, scheduledAt, now time.Time, generation uint64) bool
}

// pipeline is the request-forwarding engine: one Services bundle plus one
// RouteState port, shared by every request. It never sees internal/app's
// Proxy and never takes its lock — the lock discipline (single snapshot per
// request) is the caller's; the pipeline only consumes the frozen Snapshot.
type pipeline struct {
	svc            Services
	state          RouteState
	sessionHeaders []string
}

// schedule delegates to the injected scheduler port.
func (p pipeline) schedule(cfg *Config, parentOf map[string]string, exposed, sessionKey string, stickyOff bool, targets []RouteTarget, routeKeys map[string]bool, generation uint64) ([]RouteTarget, string, string) {
	return p.svc.Schedule(cfg, parentOf, exposed, sessionKey, stickyOff, targets, routeKeys, generation)
}

// clientFor resolves the per-target upstream client, falling back to the
// bundle-wide default when no resolver is installed.
func (p pipeline) clientFor(cfg *Config, parentOf map[string]string, provider string) targetexec.Doer {
	if p.svc.ClientFor != nil {
		if client := p.svc.ClientFor(cfg, parentOf, provider); client != nil {
			return client
		}
	}
	return p.svc.Client
}

// pinForces reports whether an active pin for `exposed` is in effect over the
// given ordered targets. When true, the route is pinned-exclusive:
// request-aware routing is skipped (no reroute away from the pin) and the
// attempt bypasses the circuit.
func (p pipeline) pinForces(exposed string, ordered []RouteTarget, parentOf map[string]string) bool {
	return p.state.PinForces(exposed, ordered, parentOf)
}

// filterDisabledTargets drops operator-disabled targets from a route's
// candidate list (see RouteState.FilterDisabledTargets).
func (p pipeline) filterDisabledTargets(targets []RouteTarget, parentOf map[string]string) []RouteTarget {
	return p.state.FilterDisabledTargets(targets, parentOf)
}

func (p pipeline) cooldownState(targets []RouteTarget, now time.Time, quotaMaxAge time.Duration) (allDown, allRateLimited bool, earliest time.Time) {
	return p.state.CooldownState(targets, now, quotaMaxAge)
}

func (p pipeline) hasRecoveredUntried(targets []RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) bool {
	return p.state.HasRecoveredUntried(targets, tried, now, quotaMaxAge)
}

func (p pipeline) slotWaitTargets(targets []RouteTarget, now time.Time, quotaMaxAge time.Duration) []RouteTarget {
	return p.state.SlotWaitTargets(targets, now, quotaMaxAge)
}

func (p pipeline) waitInflightSlot(targets []RouteTarget, quotaMaxAge, max time.Duration, ctx context.Context) bool {
	return p.state.WaitInflightSlot(targets, quotaMaxAge, max, ctx)
}

func (p pipeline) quotaFreshnessMaxAge(cfg *Config) time.Duration {
	return p.state.QuotaFreshnessMaxAge(cfg)
}

// publishTerminalEvent emits a live "end" event for a request that ends before
// the normal start/commit flow (see PublishTerminalEvent).
func (p pipeline) publishTerminalEvent(requestID string, r *http.Request, proto, exposed string, status int) {
	PublishTerminalEvent(p.svc.Events, requestID, r, proto, exposed, status, p.sessionHeaders)
}
