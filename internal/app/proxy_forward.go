// proxy_forward.go — the thin app-side shim into internal/forward: one snapshot
// capture, one Services assembly, one Serve call. The pipeline itself (routing,
// guard, failover and route policy) lives in internal/forward.
package app

import (
	"context"
	"net/http"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/forward"
	"model-proxy/internal/targetexec"
)

// forward proxies a request to the upstream selected by the route for the
// requested model (see internal/forward.Serve for the routing/failover
// contract). This shim owns the two app-side red lines: the runtime snapshot
// is captured ONCE here (the lock is NOT held during forwarding, which streams
// for minutes on SSE), and every process-lifetime dependency reaches the
// pipeline through the assembled Services bundle — the pipeline never sees
// Proxy and never takes p.mu.
func (p *Proxy) forward(proto string, w http.ResponseWriter, r *http.Request, requestID string) {
	forward.Serve(p.forwardServices(), proxyRouteState{proxy: p}, p.SnapshotRuntime(), proto, w, r, requestID)
}

// forwardServices assembles the process-lifetime dependency bundle for the
// forward pipeline. Built per request (a cheap struct of stable pointers +
// ports): optional services like the request log are attached after Proxy
// construction, so a construction-time bundle would freeze nils.
func (p *Proxy) forwardServices() forward.Services {
	return forward.Services{
		Client:         p.client,
		ClientFor:      p.clientFor,
		Metrics:        p.metrics,
		Tokens:         p.tokens,
		Agents:         p.agents,
		Events:         p.events,
		SessionScan:    p.sessionScan,
		Adjudicator:    p.adjudicatorPort(),
		ResponsesState: p.responsesState,
		ReqLog:         p.reqLog,
		NewHealthGate: func(snap forward.Snapshot) targetexec.HealthGate {
			return proxyHealthGate{proxy: p, snapshot: snap}
		},
		NewEffects: func(generation uint64) targetexec.Effects {
			return targetExecutionEffects{proxy: p, generation: generation}
		},
		Schedule: func(cfg *configdomain.Config, parentOf map[string]string, exposed, sessionKey string, stickyOff bool, targets []configdomain.RouteTarget, routeKeys map[string]bool, generation uint64) ([]configdomain.RouteTarget, string, string) {
			return p.schedule(cfg, parentOf, exposed, sessionKey, stickyOff, targets, routeKeys, generation)
		},
		ResolverState: p,
	}
}

// proxyRouteState adapts Proxy's pin/cooldown scheduling queries to
// forward.RouteState. The generation-tagged logic itself stays in
// proxy_schedule.go / proxy_read_endpoints.go.
type proxyRouteState struct {
	proxy *Proxy
}

func (s proxyRouteState) PinForces(exposed string, ordered []configdomain.RouteTarget, parentOf map[string]string) bool {
	return s.proxy.pinForces(exposed, ordered, parentOf)
}

func (s proxyRouteState) FilterDisabledTargets(targets []configdomain.RouteTarget, parentOf map[string]string) []configdomain.RouteTarget {
	return s.proxy.filterDisabledTargets(targets, parentOf)
}

func (s proxyRouteState) CooldownState(targets []configdomain.RouteTarget, now time.Time, quotaMaxAge time.Duration) (allDown, allRateLimited bool, earliest time.Time) {
	return s.proxy.cooldownState(targets, now, quotaMaxAge)
}

func (s proxyRouteState) HasRecoveredUntried(targets []configdomain.RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) bool {
	return s.proxy.hasRecoveredUntried(targets, tried, now, quotaMaxAge)
}

func (s proxyRouteState) SlotWaitTargets(targets []configdomain.RouteTarget, now time.Time, quotaMaxAge time.Duration) []configdomain.RouteTarget {
	return s.proxy.slotWaitTargets(targets, now, quotaMaxAge)
}

func (s proxyRouteState) WaitInflightSlot(targets []configdomain.RouteTarget, quotaMaxAge, max time.Duration, ctx context.Context) bool {
	_, canceled := s.proxy.waitInflightSlot(targets, quotaMaxAge, max, ctx)
	return canceled
}

func (s proxyRouteState) QuotaFreshnessMaxAge(cfg *configdomain.Config) time.Duration {
	return s.proxy.quotaFreshnessMaxAge(cfg)
}

func (s proxyRouteState) LatchValue(sessionKey, route string) (forward.Latch, bool) {
	return s.proxy.latchValue(sessionKey, route)
}

func (s proxyRouteState) RecordLatchOutcome(outcome forward.LatchOutcome, generation uint64) bool {
	return s.proxy.recordLatchOutcome(outcome, generation)
}

func (s proxyRouteState) RefreshSticky(exposed, sessionKey, provider string, scheduledAt, now time.Time, generation uint64) bool {
	return s.proxy.refreshSticky(exposed, sessionKey, provider, scheduledAt, now, generation)
}

func (s proxyRouteState) CheckRepeatTurn(sessionKey, route, turnKey string, now time.Time, window time.Duration, generation uint64) bool {
	return s.proxy.checkRepeatTurn(sessionKey, route, turnKey, now, window, generation)
}
