package runtime

import (
	"sort"
	"time"
)

type providerHealth struct {
	consecutiveFailures int
	// streakStartedAt is when the current failure streak began (the failure
	// that took consecutiveFailures from 0 to 1). The circuit only opens when
	// the streak has ALSO persisted for Scheduling.Persist(): one external-
	// network event (proxy chain recycle, LB roll) kills N in-flight requests
	// within milliseconds, and without the span gate that single event reads
	// as N independent provider-death observations. Zero value means "no
	// streak yet" — a later RecordFailure stamps it on the 0→1 transition.
	streakStartedAt time.Time
	// gatewayRefusals counts CONSECUTIVE gateway refusals (edge/WAF 403s,
	// provider.GatewayRefused) on a streak of their own, stamped at the 0→1
	// transition like the hard-failure streak. One refusal is cheap to absorb
	// and a WAF rule can be request-specific, so they open the circuit later
	// than hard failures (GatewayRefusalThreshold, not the configured
	// threshold) and never touch the hard-failure streak, the failure metric
	// or the credential record: a refusal says nothing about the key. The two
	// streaks share the circuit they open, its cooldown and its half-open
	// probe, and a success clears both.
	gatewayRefusals        int
	refusalStreakStartedAt time.Time
	circuitOpenUntil       time.Time
	rateLimitedUntil       time.Time
	rateLimitKind          RateLimitKind
	halfOpenInFlight       bool
	// frozen is the operator-set freeze (CLI freeze / POST /api/health/freeze):
	// the provider is excluded from scheduling until ResetHealth (unfreeze)
	// clears the entry. Success/failure/rate-limit recording never clears it.
	frozen bool
}

func (h *providerHealth) available(now time.Time) bool {
	if h.frozen {
		return false
	}
	if now.Before(h.rateLimitedUntil) {
		return false
	}
	if !h.circuitOpenUntil.IsZero() && now.Before(h.circuitOpenUntil) {
		return false
	}
	if !h.circuitOpenUntil.IsZero() &&
		!now.Before(h.circuitOpenUntil) &&
		h.halfOpenInFlight {
		return false
	}
	return true
}

type modelLock struct {
	failures    int
	lockedUntil time.Time
}

// ResetHealth clears circuit/rate-limit state, model locks and learned
// concurrency caps — the operator's escape hatch from a wrongly learned limit
// — preserving sticky, pins, learned parameters, spread counters, quotas and
// the in-flight counts (unfreeze cannot make running requests stop).
func (m *Manager) ResetHealth(name string, parentOf map[string]string) (cleared []string, locks int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	match := func(providerName string) bool {
		return name == "" || providerName == name || parentOf[providerName] == name
	}
	for providerName := range m.health {
		if match(providerName) {
			delete(m.health, providerName)
			cleared = append(cleared, providerName)
		}
	}
	for key := range m.modelLocks {
		if match(key.Provider) {
			delete(m.modelLocks, key)
			locks++
		}
	}
	// A cleared concurrency cap is cleared frozen state too: name the
	// account, or an unfreeze would report "nothing frozen" over a limit it
	// did clear. An account merely running requests is not.
	capped := false
	for name, state := range m.concurrency {
		if match(name) && state.cap > 0 {
			state.cap, state.stated, state.full, state.refusals = 0, false, 0, 0
			cleared = append(cleared, name)
			capped = true
		}
	}
	// Without a cap an account is never saturated: a request parked in
	// WaitInflightSlot on the cleared cap has its free slot this instant.
	if capped {
		m.wakeSlotWaitersLocked()
	}
	sort.Strings(cleared)
	return cleared, locks
}

// FreezeHealth marks the matched providers as operator-frozen: available()
// reports false (scheduling skips them) until ResetHealth (unfreeze) clears the
// entry. Unlike ResetHealth, freeze ALWAYS requires an explicit target — an
// empty name matches nothing (freeze-all is deliberately not offered; unfreeze
// keeps the no-arg = all escape hatch). A pooled parent name matches all its
// virtual accounts. The match iterates the KNOWN universe of runtime provider
// keys (config names plus pooled virtual account keys) instead of only
// existing health entries, so a never-failed provider can be frozen too;
// entries are created lazily for that. Quality EWMA, model locks, quotas,
// sticky, and pins are NOT touched. Returns the sorted matched names; an
// unknown (or empty) name matches nothing (empty result).
func (m *Manager) FreezeHealth(name string, parentOf map[string]string, known []string) (frozen []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if name == "" {
		return nil
	}
	match := func(providerName string) bool {
		return providerName == name || parentOf[providerName] == name
	}
	for _, providerName := range known {
		if !match(providerName) {
			continue
		}
		state := m.health[providerName]
		if state == nil {
			state = &providerHealth{}
			m.health[providerName] = state
		}
		state.frozen = true
		frozen = append(frozen, providerName)
	}
	sort.Strings(frozen)
	return frozen
}

func (m *Manager) TargetHealthy(providerName, model string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.health[providerName]
	return (state == nil || state.available(now)) &&
		!m.saturatedLocked(providerName) &&
		!m.modelLockedLocked(providerName, model, now)
}

// AccountHealthy reports whether a provider or pool virtual account may take
// NEW work: no operator freeze, rate-limit window, or open circuit — the
// availability half of TargetHealthy without the model lock (the MCP gateway
// picks accounts with no model dimension). Absent state is healthy, matching
// the scheduling default.
func (m *Manager) AccountHealthy(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.health[name]
	return state == nil || state.available(m.nowTime())
}

// AccountFrozen reports the operator freeze alone. Freeze must additionally
// break established MCP sessions pinned to the account (the credential has to
// stop being used entirely), while the transient cooldowns behind
// AccountHealthy must not — hence the split read.
func (m *Manager) AccountFrozen(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.health[name]
	return state != nil && state.frozen
}

// TakeHalfOpenSlot uses the current clock to preserve the existing request-path
// API. A stale request is allowed to finish but cannot mutate the new state.
func (m *Manager) TakeHalfOpenSlot(name string, generation uint64) bool {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.generationMatchesLocked(generation) {
		return true
	}
	state := m.health[name]
	if state == nil {
		return true
	}
	if state.frozen {
		return false
	}
	if now.Before(state.rateLimitedUntil) {
		return false
	}
	if state.circuitOpenUntil.IsZero() {
		return true
	}
	if now.Before(state.circuitOpenUntil) {
		return false
	}
	if state.halfOpenInFlight {
		return false
	}
	state.halfOpenInFlight = true
	return true
}

func (m *Manager) ReleaseHalfOpenSlot(name string, generation uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.generationMatchesLocked(generation) {
		return
	}
	if state := m.health[name]; state != nil {
		state.halfOpenInFlight = false
	}
}

func (m *Manager) RecordSuccess(name, model string, generation uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.generationMatchesLocked(generation) {
		return
	}
	if state := m.health[name]; state != nil {
		state.consecutiveFailures = 0
		state.streakStartedAt = time.Time{}
		state.gatewayRefusals = 0
		state.refusalStreakStartedAt = time.Time{}
		state.circuitOpenUntil = time.Time{}
		state.halfOpenInFlight = false
	}
	delete(m.modelLocks, ModelKey{Provider: name, Model: model})
	// A 2xx through this account is the credential proving itself: the
	// forwarding-path denial (if any) is over.
	delete(m.denials, name)
}

// RecordFailure increments a provider's consecutive-failure streak and opens
// the circuit once the streak reaches threshold AND has persisted for the
// persist window (0 = the threshold alone opens it). persist is a span gate,
// not a rate limit: each individual request still fails over immediately; the
// gate only delays when NEW requests stop considering this provider.
// Returns true when this call transitions the circuit into the open state.
func (m *Manager) RecordFailure(name string, threshold int, cooldown, persist time.Duration, generation uint64) bool {
	return m.recordCircuitStreak(name, threshold, cooldown, persist, generation, func(s *providerHealth) (*int, *time.Time) {
		return &s.consecutiveFailures, &s.streakStartedAt
	})
}

// GatewayRefusalThreshold is how many CONSECUTIVE gateway refusals (spanning
// persist like hard failures) open an account's circuit. Deliberately higher
// than the default failure threshold: a WAF rule can refuse single requests
// on an otherwise healthy path, and six in a row is a gateway refusing this
// client (2026-11-26: a network switch put compass/aqp behind their security
// policy for four hours; 188 requests paid 479 failed legs because nothing
// ever opened).
const GatewayRefusalThreshold = 6

// RecordGatewayRefusal counts one gateway refusal (an edge/WAF 403 —
// provider.GatewayRefused) towards the account's circuit and nothing else:
// no hard-failure streak, no failure metric, no quality sample, no credential
// record. Once GatewayRefusalThreshold consecutive refusals span persist the
// circuit opens for the same cooldown a hard failure gets, with the same
// single half-open probe afterwards.
// Returns true when this call transitions the circuit into the open state.
func (m *Manager) RecordGatewayRefusal(name string, cooldown, persist time.Duration, generation uint64) bool {
	return m.recordCircuitStreak(name, GatewayRefusalThreshold, cooldown, persist, generation, func(s *providerHealth) (*int, *time.Time) {
		return &s.gatewayRefusals, &s.refusalStreakStartedAt
	})
}

func (m *Manager) recordCircuitStreak(
	name string,
	threshold int,
	cooldown, persist time.Duration,
	generation uint64,
	streakFields func(*providerHealth) (*int, *time.Time),
) bool {
	now := m.nowTime()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if !m.generationMatchesLocked(generation) {
		return false
	}
	state := m.health[name]
	if state == nil {
		state = &providerHealth{}
		m.health[name] = state
	}
	wasOpen := !state.circuitOpenUntil.IsZero() && now.Before(state.circuitOpenUntil)
	count, started := streakFields(state)
	*count++
	if *count == 1 {
		*started = now
	}
	state.halfOpenInFlight = false
	if *count >= threshold && now.Sub(*started) >= persist {
		state.circuitOpenUntil = now.Add(cooldown)
		return !wasOpen
	}
	return false
}

func (m *Manager) modelLockedLocked(providerName, model string, now time.Time) bool {
	entry := m.modelLocks[ModelKey{Provider: providerName, Model: model}]
	return entry != nil && now.Before(entry.lockedUntil)
}

func (m *Manager) ModelLocked(providerName, model string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.modelLockedLocked(providerName, model, now)
}

func (m *Manager) RecordModelFailure(providerName, model string, lockout time.Duration, generation uint64) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if !m.generationMatchesLocked(generation) {
		return
	}
	key := ModelKey{Provider: providerName, Model: model}
	entry := m.modelLocks[key]
	if entry == nil {
		entry = &modelLock{}
		m.modelLocks[key] = entry
	}
	entry.failures++
	entry.lockedUntil = now.Add(lockout)
}

// CooldownState inspects a route's target providers for the wait-retry
// decision: allDown = EVERY target is currently unavailable (rate-limited,
// circuit-open / half-open probe in flight, OR skipped as freshly
// quota-exhausted); allRateLimited = none of the down reasons is a circuit
// (pure rate-limit/quota class — the honest terminal status is then 429, not
// 502); earliest = soonest recovery across targets (clamped to now; quota
// exhaustion recovers at the earlier of the window reset and the snapshot's
// staleness horizon). Model-level locks are not consulted — they make schedule
// drop the target, which leads here via the ordinary all-failed path.
//
// Quota exhaustion participates because the scheduling skip means an
// exhausted target never receives the upstream 429 that would otherwise
// teach health — without folding it in here, an all-exhausted route reads as
// "everything available" and terminates as a bare 502 with no Retry-After.
// Saturation participates the same way and for the same reason: the scheduler
// drops a saturated account before any upstream can 429.
// WaitState is the joint post-pass health/quota/concurrency snapshot for the
// forward wait-retry loop, captured under a single lock acquisition so
// AllDown, Waitable, and RecoveredUntried always observe one consistent state.
type WaitState struct {
	AllDown          bool
	AllRateLimited   bool
	Earliest         time.Time
	Waitable         []Target
	RecoveredUntried bool
}

// EvaluateWaitState inspects targets once under m.mu for the wait-retry
// decision: whether every target is unavailable (and whether all down reasons
// are rate-limit/quota/saturation), the soonest recovery horizon, which
// targets are blocked solely on full concurrency slots, and whether any
// available target was not tried in the finished pass.
func (m *Manager) EvaluateWaitState(targets []Target, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) WaitState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(targets) == 0 {
		return WaitState{}
	}
	var out WaitState
	anyFree := false
	eligible := 0
	for _, target := range targets {
		if m.modelLockedLocked(target.Provider, target.Model, now) {
			continue
		}
		eligible++
		if m.slotFreeLocked(target, now, quotaMaxAge) {
			anyFree = true
			if !tried[target.Provider] {
				out.RecoveredUntried = true
			}
		} else if m.waitableLocked(target, now, quotaMaxAge) {
			out.Waitable = append(out.Waitable, target)
		}
	}
	if anyFree || eligible == 0 {
		return out
	}

	out.AllDown, out.AllRateLimited = true, true
	for _, target := range targets {
		if m.modelLockedLocked(target.Provider, target.Model, now) {
			continue
		}
		state := m.health[target.Provider]
		var rateLimitUntil time.Time
		if state != nil && now.Before(state.rateLimitedUntil) {
			rateLimitUntil = state.rateLimitedUntil
		}
		if quotaUntil := QuotaExhaustedUntil(m.quotas[target.Provider], now, quotaMaxAge); quotaUntil.After(rateLimitUntil) {
			rateLimitUntil = quotaUntil
		}
		rateLimited := !rateLimitUntil.IsZero() || m.saturatedLocked(target.Provider)
		circuitOpen := state != nil && !state.circuitOpenUntil.IsZero() && now.Before(state.circuitOpenUntil)
		var until time.Time
		switch {
		case state != nil && state.frozen:
			// An operator freeze has no recovery horizon: it must not pull
			// Earliest down to now (that turned a sibling's short dated
			// cooldown wait into an immediate terminal with a full-backoff
			// Retry-After). It still is not a rate limit.
			out.AllRateLimited = false
			continue
		case rateLimited && circuitOpen:
			out.AllRateLimited = false
			until = rateLimitUntil
			if state.circuitOpenUntil.After(until) {
				until = state.circuitOpenUntil
			}
		case rateLimited:
			until = rateLimitUntil
		case circuitOpen:
			out.AllRateLimited = false
			until = state.circuitOpenUntil
		default:
			out.AllRateLimited = false
			until = now
		}
		if until.Before(now) {
			until = now
		}
		if out.Earliest.IsZero() || until.Before(out.Earliest) {
			out.Earliest = until
		}
	}
	if out.Earliest.IsZero() {
		// Every eligible target is frozen: no horizon to wait for.
		out.Earliest = now
	}
	return out
}

// CooldownState inspects a route's target providers for the wait-retry
// decision (delegates to EvaluateWaitState).
func (m *Manager) CooldownState(targets []Target, now time.Time, quotaMaxAge time.Duration) (allDown, allRateLimited bool, earliest time.Time) {
	ws := m.EvaluateWaitState(targets, nil, now, quotaMaxAge)
	return ws.AllDown, ws.AllRateLimited, ws.Earliest
}

// HasRecoveredUntried reports the TOCTOU case: a target is available now but
// was NOT tried in the failed pass (delegates to EvaluateWaitState).
func (m *Manager) HasRecoveredUntried(targets []Target, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) bool {
	return m.EvaluateWaitState(targets, tried, now, quotaMaxAge).RecoveredUntried
}

func (m *Manager) RecordRateLimit(name string, until time.Time, kind RateLimitKind, generation uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if !m.generationMatchesLocked(generation) {
		return false
	}
	state := m.health[name]
	if state == nil {
		state = &providerHealth{}
		m.health[name] = state
	}
	state.halfOpenInFlight = false
	if until.After(state.rateLimitedUntil) {
		state.rateLimitedUntil = until
		state.rateLimitKind = kind
	}
	return true
}
