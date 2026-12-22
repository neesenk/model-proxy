// proxy_read_endpoints.go — application-to-Manager health/cooldown adapter.
package app

import (
	"context"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/forward"
	runtimestate "model-proxy/internal/runtime"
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

func (p *Proxy) takeHalfOpenSlot(name string, generation uint64) bool {
	return p.runtimeState.TakeHalfOpenSlot(name, generation)
}

func (p *Proxy) releaseHalfOpenSlot(name string, generation uint64) {
	p.runtimeState.ReleaseHalfOpenSlot(name, generation)
}

func (p *Proxy) recordSuccess(name, model string, generation uint64) {
	p.runtimeState.RecordSuccess(name, model, generation)
}

// recordFailure increments a provider's consecutive failures and opens the
// circuit (for cooldown) once the streak reaches the threshold AND has
// persisted for Scheduling.Persist. Clears any half-open slot.
func (p *Proxy) recordFailure(name string, sched configdomain.Scheduling, generation uint64) {
	if p.runtimeState.RecordFailure(
		name,
		sched.Threshold(),
		sched.Cooldown(),
		sched.Persist(),
		generation,
	) {
		p.alertCircuitOpen(name, sched.Cooldown())
	}
}

// modelLocked is the lock-taking variant for tryTarget's entry check.
func (p *Proxy) modelLocked(provider, model string, now time.Time) bool {
	return p.runtimeState.ModelLocked(provider, model, now)
}

// recordModelFailure locks (provider, model) for model_lockout. Model-level
// failures (404 / model-denied / empty 200) never touch the account's circuit
// breaker — the account may serve its other models fine.
func (p *Proxy) recordModelFailure(provider, model string, sched configdomain.Scheduling, generation uint64) {
	p.runtimeState.RecordModelFailure(
		provider,
		model,
		sched.ModelLockoutDuration(),
		generation,
	)
}

// resetHealth clears frozen runtime health state (circuit-open cooldowns,
// rate-limit cooldowns, model lockouts) so the named provider — or every
// provider when name == "" — is retried immediately instead of waiting out a
// possibly hours-long cooldown (quota-exhausted 429s). Sticky routes and pins
// are NOT cleared (routing decisions, not frozen health). A pooled parent name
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

// evaluateWaitState inspects a route's targets under one Manager lock for the
// post-pass wait-retry decision: cooldown status, slot-waitable targets, and
// TOCTOU untried recovery.
func (p *Proxy) evaluateWaitState(targets []configdomain.RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) forward.WaitState {
	ws := p.runtimeState.EvaluateWaitState(runtimeTargetsBare(targets), tried, now, quotaMaxAge)
	var waitable []configdomain.RouteTarget
	if len(ws.Waitable) > 0 {
		waitable = make([]configdomain.RouteTarget, 0, len(ws.Waitable))
		for _, target := range targets {
			for _, w := range ws.Waitable {
				if w.Provider == target.Provider && w.Model == target.Model {
					waitable = append(waitable, target)
					break
				}
			}
		}
	}
	return forward.WaitState{
		AllDown:          ws.AllDown,
		AllRateLimited:   ws.AllRateLimited,
		Earliest:         ws.Earliest,
		Waitable:         waitable,
		RecoveredUntried: ws.RecoveredUntried,
	}
}

// waitInflightSlot parks the caller until one of the targets frees a
// concurrency slot, max elapses, or ctx ends. It is the event-driven sibling
// of the cooldown wait: a slot frees when a request completes, not at a
// dated moment.
func (p *Proxy) waitInflightSlot(targets []configdomain.RouteTarget, quotaMaxAge, max time.Duration, ctx context.Context) (freed, canceled bool) {
	return p.runtimeState.WaitInflightSlot(runtimeTargetsBare(targets), quotaMaxAge, max, ctx)
}

// recordRateLimit marks a provider rate-limited until `until` (extends if later),
// records the exhaustion class for display, and clears any half-open slot. Does
// not count toward the circuit. It then triggers an async quota refresh of the
// provider so its snapshot is fresh when the rate-limit clears.
func (p *Proxy) recordRateLimit(name string, until time.Time, kind runtimestate.RateLimitKind, generation uint64) {
	if !p.runtimeState.RecordRateLimit(name, until, kind, generation) {
		return
	}
	if p.quota != nil {
		// refreshAsync is tracked + stop-aware: a 429-triggered refresh can't
		// outlive Proxy.Close (no persist after the final flush).
		p.quota.RefreshAsync(name, generation)
	}
}
