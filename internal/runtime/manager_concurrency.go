package runtime

import (
	"context"
	"time"
)

// concurrencyGrowAfter is how many consecutive successful requests that
// exercised the current cap — each took its slot while cap−1 others were
// already running — an INFERRED cap needs before it is probed one higher.
// Twenty keeps the probe rare where the 429 rate at the cap is meaningful
// (at 10% per request, one probe in eight tries survives twenty) while still
// climbing back after a misread within a couple of minutes of full load.
const concurrencyGrowAfter = 20

// concurrencyCapMax bounds an inferred cap, so a run of luck on an account
// nobody else is using cannot grow it without limit.
const concurrencyCapMax = 64

// A concurrency refusal holds an account off dispatch for a share of the
// request's slot-wait bound (retry_wait), so the schedule always fits inside
// the 2×retry_wait a request may wait for capacity: the first refusal holds
// retry_wait/concurrencyHoldDivisor, each further one doubles it, and none
// exceeds retry_wait/concurrencyHoldCeilingDivisor. At the default 10s:
// 250ms, 500ms, 1s, 2s, 2s…
const (
	concurrencyHoldDivisor        = 40
	concurrencyHoldCeilingDivisor = 5
)

// concurrencyHold is how long the refusals-th consecutive refusal holds an
// account (retryWait <= 0 — waits disabled — holds nothing).
func concurrencyHold(retryWait time.Duration, refusals int) time.Duration {
	if retryWait <= 0 || refusals < 1 {
		return 0
	}
	ceiling := retryWait / concurrencyHoldCeilingDivisor
	hold := retryWait / concurrencyHoldDivisor
	for i := 1; i < refusals && hold < ceiling; i++ {
		hold *= 2
	}
	return min(hold, ceiling)
}

// InflightSlot identifies one request's occupancy of an account, from the
// moment TakeInflightSlot hands it out until ReleaseInflightSlot returns it.
type InflightSlot struct {
	Provider string
	// Level is how many OTHER requests the account was already running when
	// this one took its slot — the request's vantage point on the cap.
	Level int
}

// InflightOutcome is how the request that held a slot ended, as far as the
// account's concurrency is concerned.
type InflightOutcome uint8

const (
	// InflightNoVerdict: the upstream was never asked to admit this request —
	// a pre-dispatch gate refused it, or the caller walked away. Nothing was
	// learned about the limit, so the probe-up streak is left as it is.
	InflightNoVerdict InflightOutcome = iota
	// InflightFailed: dispatched, and the upstream did not answer 2xx.
	InflightFailed
	// InflightSucceeded: dispatched, and the upstream answered 2xx.
	InflightSucceeded
)

// ConcurrencyStatus is the read model of one account's concurrency.
type ConcurrencyStatus struct {
	// Inflight is the number of requests the proxy is running against the
	// account right now.
	Inflight int
	// Cap is the learned concurrency limit; 0 = none learned (unlimited).
	Cap int
	// Stated says the upstream itself named Cap; such a cap is a fact and is
	// neither trimmed by inference nor probed upward.
	Stated bool
}

// concurrencyState is an account's concurrency ledger. It is process state,
// not config-coupled scheduling state: ReplaceGeneration only prunes it to
// the live accounts (a surviving account keeps its cap and its running
// requests) and ResetHealth clears the cap but never the in-flight count —
// unfreeze cannot make running requests stop.
type concurrencyState struct {
	inflight int
	cap      int
	stated   bool
	// full counts consecutive successes that exercised the cap (the probe-up
	// streak of an inferred cap). A dispatched request the upstream did not
	// admit, or a concurrency 429, resets it; a request with no upstream
	// verdict (InflightNoVerdict) leaves it alone.
	full int
	// refusals counts consecutive upstream concurrency refusals of requests the
	// stated cap had room for (NoteConcurrencyRefusal): each hold doubles, and
	// the first admitted request ends the streak.
	refusals int
}

// saturatedLocked reports whether every learned slot of the account is taken.
func (m *Manager) saturatedLocked(provider string) bool {
	state := m.concurrency[provider]
	return state != nil && state.cap > 0 && state.inflight >= state.cap
}

// TakeInflightSlot registers one request against the account and reports
// whether it may be dispatched: false once the account's learned concurrency
// limit is reached. The slot is taken either way — a caller that dispatches
// regardless (a pin is a hard choice) really is running against the account —
// and must be released exactly once. Not generation-gated: an in-flight
// request is a fact about the process whatever generation captured it.
func (m *Manager) TakeInflightSlot(provider string) (InflightSlot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	state := m.concurrency[provider]
	if state == nil {
		state = &concurrencyState{}
		m.concurrency[provider] = state
	}
	slot := InflightSlot{Provider: provider, Level: state.inflight}
	state.inflight++
	return slot, state.cap == 0 || slot.Level < state.cap
}

// ReleaseInflightSlot returns a slot taken by TakeInflightSlot. Only an
// upstream verdict moves the probe-up streak of an inferred cap: a succeeded
// request that exercised the cap counts toward it, a failed one resets it,
// and one with no verdict — refused before dispatch, or abandoned by its
// caller — does neither. raised reports that this release lifted the cap to
// raisedTo. A release that leaves the account with a free slot wakes the
// requests parked in WaitInflightSlot.
func (m *Manager) ReleaseInflightSlot(slot InflightSlot, outcome InflightOutcome) (raisedTo int, raised bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.concurrency[slot.Provider]
	if state == nil {
		return 0, false // the account left the config while the request ran
	}
	if state.inflight > 0 {
		state.inflight--
	}
	switch outcome {
	case InflightSucceeded:
		raised = state.growLocked(slot.Level)
		state.refusals = 0 // admitted: the upstream had room after all
	case InflightFailed:
		state.full = 0 // the streak counts CONSECUTIVE successes
	}
	// Wake the waiters only when THIS release freed a slot: an account still
	// at its cap (a pinned dispatch overshooting it) or that never had one is
	// nobody's reason to wait. The wake is still a broadcast — every parked
	// request looks at its own targets — but a wake meant for another account
	// costs a waiter one locked re-check and a re-park, never a wait round.
	if state.cap > 0 && state.inflight < state.cap {
		m.wakeSlotWaitersLocked()
	}
	if state.inflight == 0 && state.cap == 0 {
		delete(m.concurrency, slot.Provider)
	}
	return state.cap, raised
}

// growLocked folds one successful release into the probe-up streak and raises
// an inferred cap after concurrencyGrowAfter consecutive full-occupancy
// successes. A success below full occupancy says nothing about the limit and
// leaves the streak alone.
func (state *concurrencyState) growLocked(level int) bool {
	if state.stated || state.cap == 0 || state.cap >= concurrencyCapMax || level < state.cap-1 {
		return false
	}
	state.full++
	if state.full < concurrencyGrowAfter {
		return false
	}
	state.full = 0
	state.cap++
	return true
}

// NoteConcurrencyLimit records what a 429 proved about an account's
// concurrency limit and returns the cap in force afterwards, with changed
// set when this call moved it:
//
//   - limit > 0: the upstream stated its own limit. That is the fact — set,
//     corrected only by a different statement, never trimmed by inference.
//   - limit == 0: the limit is inferred from inflight, the other requests the
//     account was running when the rejected one was dispatched. An inferred
//     cap only comes down, and an inference never trims a stated one.
//   - inflight == 0 with nothing stated: a 429 while nothing else ran is not
//     about concurrency (a rate limit, another consumer, a plan window) and
//     teaches nothing — the caller keeps the ordinary transient cooldown.
//
// Any concurrency 429 resets the probe-up streak. A stale generation cannot
// teach: the account set it describes is gone.
func (m *Manager) NoteConcurrencyLimit(provider string, limit, inflight int, generation uint64) (cap int, changed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if !m.generationMatchesLocked(generation) {
		return 0, false
	}
	if h := m.health[provider]; h != nil {
		h.halfOpenInFlight = false
	}
	state := m.concurrency[provider]
	if state == nil {
		state = &concurrencyState{}
		m.concurrency[provider] = state
	}
	state.full = 0
	switch {
	case limit > 0:
		changed = state.cap != limit || !state.stated
		state.cap, state.stated = limit, true
	case state.stated || inflight < 1:
	case state.cap == 0 || inflight < state.cap:
		state.cap, state.stated, changed = inflight, false, true
	}
	if changed {
		state.refusals = 0 // the limit moved: what the streak counted is history
	}
	return state.cap, changed
}

// NoteConcurrencyRefusal records a concurrency 429 that refused a request the
// account's STATED cap had room for — NoteConcurrencyLimit left the cap as it
// was and inflight (the other requests running at dispatch) was under it — and
// holds the account off dispatch for concurrencyHold(retryWait, streak). Such
// a refusal means the upstream counts more than the ledger does: a request
// the ledger released is still running upstream (2026-12-14 17:49:50: every
// client that walked away freed a step-plan slot the next parked request was
// refused on, 14 refusals in 600 ms and 4 terminal 502s). The hold is the
// account's ordinary rate-limit cooldown, so the scheduler leaves it out and
// the wait layer sees a horizon to wait for. The streak doubles the hold while
// refusals continue; the first admitted request ends it
// (ReleaseInflightSlot). Nothing is held — 0 — for a request dispatched at or
// over the cap (a pin's overshoot is expected), for an account whose cap is
// not the upstream's own statement, or from a stale generation.
func (m *Manager) NoteConcurrencyRefusal(provider string, inflight int, retryWait time.Duration, generation uint64) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if !m.generationMatchesLocked(generation) {
		return 0
	}
	state := m.concurrency[provider]
	if state == nil || !state.stated || inflight >= state.cap {
		return 0
	}
	streak := state.refusals + 1
	hold := concurrencyHold(retryWait, streak)
	if hold <= 0 {
		return 0
	}
	state.refusals = streak
	h := m.health[provider]
	if h == nil {
		h = &providerHealth{}
		m.health[provider] = h
	}
	h.halfOpenInFlight = false
	if until := m.nowTime().Add(hold); until.After(h.rateLimitedUntil) {
		h.rateLimitedUntil, h.rateLimitKind = until, Transient
	}
	return hold
}

// Concurrency is the read model of one account's concurrency.
func (m *Manager) Concurrency(provider string) ConcurrencyStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if state := m.concurrency[provider]; state != nil {
		return ConcurrencyStatus{Inflight: state.inflight, Cap: state.cap, Stated: state.stated}
	}
	return ConcurrencyStatus{}
}

// WaitInflightSlot parks the caller until one of the targets has a free
// concurrency slot — the moment a request completes on it, not a poll — and
// returns freed then. It returns at once when a slot is already free, and
// without waiting when no target could become schedulable by a freed slot
// (each is unavailable for another reason too: frozen, cooling, quota
// exhausted). quotaMaxAge is the scheduler's quota-snapshot freshness window.
// max bounds the wait (freed=false when it elapses) and the context ends it
// as canceled.
//
// The wake is a broadcast over every parked request, so a wake meant for
// another account's slot arrives here too: after each wake the targets are
// looked at again under the lock and the request parks again when none of
// them is free. Only a slot on one of ITS targets (or a cap cleared by
// unfreeze) ends the wait as freed — an unrelated completion never spends
// the caller's wait budget.
func (m *Manager) WaitInflightSlot(targets []Target, quotaMaxAge, max time.Duration, ctx context.Context) (freed, canceled bool) {
	timer := time.NewTimer(max)
	defer timer.Stop()
	for {
		now := time.Now()
		m.mu.Lock()
		if m.anySlotFreeLocked(targets, now, quotaMaxAge) {
			m.mu.Unlock()
			return true, false
		}
		if !m.anyWaitableLocked(targets, now, quotaMaxAge) {
			m.mu.Unlock()
			return false, false
		}
		if m.slotFree == nil {
			m.slotFree = make(chan struct{})
		}
		m.slotWaiters++
		wake := m.slotFree
		m.mu.Unlock()

		select {
		case <-wake:
			// A slot freed on some capped account, or a cap was cleared:
			// look again at these targets.
		case <-ctx.Done():
			m.unwaitSlotLocked(wake)
			return false, true
		case <-timer.C:
			m.unwaitSlotLocked(wake)
			// A release that raced the deadline still gets its look.
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.anySlotFreeLocked(targets, time.Now(), quotaMaxAge), false
		}
	}
}

// anySlotFreeLocked reports whether any target may be dispatched to now.
func (m *Manager) anySlotFreeLocked(targets []Target, now time.Time, quotaMaxAge time.Duration) bool {
	for _, target := range targets {
		if m.slotFreeLocked(target, now, quotaMaxAge) {
			return true
		}
	}
	return false
}

// anyWaitableLocked reports whether any target is unavailable solely because
// its slots are full — one a freed slot could make schedulable.
func (m *Manager) anyWaitableLocked(targets []Target, now time.Time, quotaMaxAge time.Duration) bool {
	for _, target := range targets {
		if m.waitableLocked(target, now, quotaMaxAge) {
			return true
		}
	}
	return false
}

// SlotWaitTargets returns the targets that are unavailable solely because
// their concurrency slots are full, in the given order: each becomes
// schedulable the moment one of its requests completes, with no time horizon
// to wait for. The wait-retry decision treats a route with one as worth a
// bounded wait, and parks on exactly these — a target with a free slot is not
// what such a wait is for.
func (m *Manager) SlotWaitTargets(targets []Target, now time.Time, quotaMaxAge time.Duration) []Target {
	return m.EvaluateWaitState(targets, nil, now, quotaMaxAge).Waitable
}

// schedulableLocked reports whether nothing but a full slot-set keeps the
// target out of scheduling: not frozen, cooling, circuit-open or model-locked,
// and its quota not exhausted.
func (m *Manager) schedulableLocked(target Target, now time.Time, quotaMaxAge time.Duration) bool {
	state := m.health[target.Provider]
	if state != nil && !state.available(now) {
		return false
	}
	if m.modelLockedLocked(target.Provider, target.Model, now) {
		return false
	}
	return QuotaExhaustedUntil(m.quotas[target.Provider], now, quotaMaxAge).IsZero()
}

// slotFreeLocked reports whether the target may be dispatched to right now.
func (m *Manager) slotFreeLocked(target Target, now time.Time, quotaMaxAge time.Duration) bool {
	return !m.saturatedLocked(target.Provider) && m.schedulableLocked(target, now, quotaMaxAge)
}

// waitableLocked reports whether the target is saturated and otherwise
// schedulable — unavailable solely because its slots are full.
func (m *Manager) waitableLocked(target Target, now time.Time, quotaMaxAge time.Duration) bool {
	return m.saturatedLocked(target.Provider) && m.schedulableLocked(target, now, quotaMaxAge)
}

// wakeSlotWaitersLocked broadcasts a freed slot to every parked waiter. The
// channel is closed and retired in one step: waiters deregister by identity,
// so a waiter that times out after the broadcast cannot touch the next
// generation of waiters.
func (m *Manager) wakeSlotWaitersLocked() {
	if m.slotWaiters > 0 {
		close(m.slotFree)
		m.slotFree = nil
		m.slotWaiters = 0
	}
}

// unwaitSlotLocked deregisters a waiter that stopped waiting on its own.
func (m *Manager) unwaitSlotLocked(wake chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.slotFree == wake {
		m.slotWaiters--
		if m.slotWaiters == 0 {
			m.slotFree = nil
		}
	}
}
