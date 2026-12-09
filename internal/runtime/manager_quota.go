package runtime

import (
	"sort"
	"time"

	"model-proxy/internal/provider"
)

// QuotaRecoveredClearCooldown clears a provider's 429 rate-limit cooldown when
// a freshly committed quota snapshot is POSITIVE evidence that its budget is
// available: error-free, plan-billed, inside the freshness window, with
// remaining budget in every window, and not explicitly denied by the upstream
// (quotaProvesBudgetAvailable owns the rule). A 429 cooldown is a PREDICTION
// of when the budget recovers (reset hint / Retry-After / kind default); the
// quota poll is the MEASUREMENT — when the measurement contradicts the
// prediction, the prediction must not keep the provider frozen (the bug:
// zhipu's 5h window reset while a stale 429 hint kept it "limited" for 80+
// more minutes).
//
// Scope is deliberately narrow: only rateLimitedUntil is cleared — the
// operator freeze (frozen) and the failure-count circuit (circuitOpenUntil)
// are independent signals a quota measurement says nothing about. Any cooldown
// KIND is cleared: providers like zhipu return ambiguous 429 bodies
// ("并发限制/余额不足") that classify as transient while actually being budget
// exhaustion, and the transient backoff default (rate_backoff, 30s) is cheap
// to re-learn if the 429 was a genuine per-request rate limit. The caller
// gates by generation; returns the sorted names whose cooldown was cleared
// (for logging/tests). Callers: the periodic poll (PollAll) and the manual
// per-account refresh (PollOne) — NOT the 429-triggered RefreshOne, which
// must not fight the backoff it just observed.
func (m *Manager) QuotaRecoveredClearCooldown(names []string, now time.Time, maxAge time.Duration, generation uint64) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.generationMatchesLocked(generation) {
		return nil
	}
	var cleared []string
	for _, name := range names {
		if !quotaProvesBudgetAvailable(m.quotas[name], now, maxAge) {
			continue
		}
		state := m.health[name]
		if state == nil || !now.Before(state.rateLimitedUntil) {
			continue
		}
		state.rateLimitedUntil = time.Time{}
		state.rateLimitKind = Transient
		cleared = append(cleared, name)
	}
	sort.Strings(cleared)
	return cleared
}

// quotaProvesBudgetAvailable reports whether a quota snapshot positively
// proves the provider's budget is usable right now: plan billing, no fetch
// error, fresh inside the freshness window, no exhausted window (every
// window carries remaining budget — an exhausted 5h or weekly window would
// keep the 429 prediction alive), and no explicit upstream denial. An
// Allowed=false verdict is negative recovery evidence even beside windows
// with budget: the upstream measured that calls are not allowed, so the 429
// prediction must stand. Allowed=nil keeps the window-only reading and
// Allowed=true still needs every window with budget (true never overrides an
// exhausted window). Absence of proof (stale, errored, unknown billing) is
// NOT proof of recovery and must not clear anything.
func quotaProvesBudgetAvailable(snapshot *provider.QuotaSnapshot, now time.Time, maxAge time.Duration) bool {
	if snapshot == nil || snapshot.Err != "" || snapshot.Billing != provider.BillingPlan {
		return false
	}
	if maxAge > 0 && now.Sub(snapshot.AsOf) > maxAge {
		return false
	}
	if snapshot.Allowed != nil && !*snapshot.Allowed {
		return false
	}
	if len(snapshot.Windows) == 0 {
		return false
	}
	for i := range snapshot.Windows {
		if snapshot.Windows[i].RemainingPct <= 0 {
			return false
		}
	}
	return true
}

// quotaSyncFailedKeepsExisting reports whether an incoming quota snapshot
// must NOT replace the stored one: a FAILED sync (Err != "") never mutates the
// last known-good state. Quota snapshots are backend-synced observations with
// a last-known-good contract — serve the previous tier/surplus until a
// SUCCESSFUL poll switches over; an errored fetch is "no information", not a
// downgrade to unknown (that path is reserved for honest staleness aging
// after 3× poll interval without a successful sync). First observations
// (nothing stored yet) are still stored so operators can see WHY the tier is
// unknown.
func quotaSyncFailedKeepsExisting(existing, incoming *provider.QuotaSnapshot) bool {
	return incoming != nil && incoming.Err != "" && existing != nil
}

func (m *Manager) MergeQuotas(snapshots map[string]*provider.QuotaSnapshot, generation uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if !m.generationMatchesLocked(generation) {
		return false
	}
	for name, snapshot := range snapshots {
		if quotaSyncFailedKeepsExisting(m.quotas[name], snapshot) {
			continue
		}
		m.quotas[name] = cloneQuota(snapshot)
	}
	return true
}

// QuotaCommitResult is the honest three-state outcome of a quota commit: the
// bool "accepted" signal could not distinguish a snapshot that was actually
// committed from a failed sync that kept the last-known-good entry (a no-op),
// so callers persisted and debounced as if something had changed.
type QuotaCommitResult int

const (
	// QuotaCommitRejected: generation mismatch — nothing happened.
	QuotaCommitRejected QuotaCommitResult = iota
	// QuotaCommitKept: the incoming snapshot was a FAILED sync and an entry
	// already existed, so the last-known-good entry was kept untouched. No
	// state changed; the caller must not persist, debounce, or report a
	// successful refresh.
	QuotaCommitKept
	// QuotaCommitApplied: the incoming snapshot was committed (a successful
	// sync, or a first observation with no existing entry).
	QuotaCommitApplied
)

// CommitQuota applies one quota snapshot like SetQuota but reports the honest
// outcome (see QuotaCommitResult).
func (m *Manager) CommitQuota(name string, snapshot *provider.QuotaSnapshot, generation uint64) QuotaCommitResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if !m.generationMatchesLocked(generation) {
		return QuotaCommitRejected
	}
	if quotaSyncFailedKeepsExisting(m.quotas[name], snapshot) {
		return QuotaCommitKept
	}
	m.quotas[name] = cloneQuota(snapshot)
	return QuotaCommitApplied
}

// SetQuota reports whether the write was ACCEPTED for the generation. A
// failed sync is accepted but commits nothing (last-known-good keep), so
// callers that must distinguish a committed snapshot from a kept no-op use
// CommitQuota.
func (m *Manager) SetQuota(name string, snapshot *provider.QuotaSnapshot, generation uint64) bool {
	return m.CommitQuota(name, snapshot, generation) != QuotaCommitRejected
}

func (m *Manager) Quota(name string) *provider.QuotaSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneQuota(m.quotas[name])
}

func (m *Manager) Quotas() map[string]*provider.QuotaSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneQuotas(m.quotas)
}

func (m *Manager) ClearQuotas(generation uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if !m.generationMatchesLocked(generation) {
		return false
	}
	m.quotas = make(map[string]*provider.QuotaSnapshot)
	return true
}

func cloneQuotas(in map[string]*provider.QuotaSnapshot) map[string]*provider.QuotaSnapshot {
	out := make(map[string]*provider.QuotaSnapshot, len(in))
	for key, value := range in {
		out[key] = cloneQuota(value)
	}
	return out
}

func cloneQuota(in *provider.QuotaSnapshot) *provider.QuotaSnapshot {
	if in == nil {
		return nil
	}
	out := *in
	if in.Allowed != nil {
		allowed := *in.Allowed
		out.Allowed = &allowed
	}
	out.Notes = append([]string(nil), in.Notes...)
	out.Windows = append([]provider.QuotaWindow(nil), in.Windows...)
	for i := range out.Windows {
		out.Windows[i].Details = append([]provider.QuotaDetail(nil), in.Windows[i].Details...)
	}
	return &out
}
