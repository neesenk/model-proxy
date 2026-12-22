// services.go — the process-lifetime dependency bundle and consumer-owned
// ports the forward pipeline runs against, plus the pipeline engine itself.
package forward

import (
	"context"
	"net/http"
	"time"

	"model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/protocol"
)

// Services bundles the process-lifetime dependencies the request pipeline
// needs. internal/app assembles it from Proxy's process services; every field
// is a stable pointer or port that survives reload. Generation-owned values
// (config, providers, routes) never appear here — they ride the per-request
// Snapshot.
type Services struct {
	Client         Doer                          // upstream HTTP client (default / fallback)
	Metrics        *counters.MetricsStore        // request counters; nil only in degenerate setups
	Tokens         *counters.TokenCounter        // SSE-scanned token usage; nil only in degenerate setups
	Agents         *counters.AgentCounter        // per-agent (UA) counters; nil only in degenerate setups
	Events         *counters.Hub                 // live request monitor fan-out hub
	ResponsesState *protocol.ResponsesStateStore // previous_response_id replay; nil = off
	ReqLog         *requestlog.Logger            // per-request access log; nil = disabled
	// ClientFor resolves the upstream client for one route target from the
	// request snapshot's config (app: Proxy.clientFor — per-provider proxy_url
	// → global proxy → env → system → direct). Nil falls back to Client.
	ClientFor func(cfg *Config, parentOf map[string]string, provider string) Doer

	// NewState binds the app-owned mutable health/circuit/concurrency adapter
	// (State) to one request snapshot and its frozen Runtime (scheduling +
	// generation).
	NewState func(Snapshot, Runtime) State
	// NewEffects binds app-owned observation (metrics, request log, live
	// events, tokens, agents, attempt quality) to one runtime generation:
	// the samples that are generation-gated (quality, error rate) are
	// recorded under the request's own generation.
	NewEffects func(generation uint64) Effects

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

	// Now is the clock of the request's slot-wait time budget; nil = time.Now.
	// It is the one duration the pipeline adds up across its own waits, so it
	// is the one place a test hands in a clock it advances itself.
	Now func() time.Time

	// Optional operational-alert observers (nil-safe; wired by internal/app).
	OnAuthError      func(provider string, status int, detail string)
	OnTransportError func(provider string, detail string)
	OnRouteExhausted func(exposed string, status, hops, passes int, lastErr string)
}

// WaitState is the single-snapshot availability view of a route's targets for
// the post-pass wait-retry decision: cooldown status, slot-waitable targets,
// and TOCTOU untried recovery evaluated atomically under one lock.
type WaitState struct {
	AllDown          bool
	AllRateLimited   bool
	Earliest         time.Time
	Waitable         []RouteTarget
	RecoveredUntried bool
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
	// EvaluateWaitState inspects targets' health, quota, concurrency slots,
	// and TOCTOU recovery for the wait-retry decision in one atomic snapshot.
	EvaluateWaitState(targets []RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) WaitState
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
func (p pipeline) clientFor(cfg *Config, parentOf map[string]string, provider string) Doer {
	if p.svc.ClientFor != nil {
		if client := p.svc.ClientFor(cfg, parentOf, provider); client != nil {
			return client
		}
	}
	return p.svc.Client
}

// publishTerminalEvent emits a live "end" event for a request that ends before
// the normal start/commit flow (see PublishTerminalEvent).
func (p pipeline) publishTerminalEvent(requestID string, r *http.Request, proto, exposed string, status int) {
	PublishTerminalEvent(p.svc.Events, requestID, r, proto, exposed, status, p.sessionHeaders)
}
