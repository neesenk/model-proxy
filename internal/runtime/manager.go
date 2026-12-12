// Package runtime owns the mutable, generation-scoped routing state used by
// the proxy. It deliberately depends only on provider value types: config,
// HTTP, persistence, and Web presentation remain composition-root concerns.
package runtime

import (
	"sync"
	"time"

	"model-proxy/internal/provider"
)

// Manager owns all mutable routing state behind one mutex. The zero value is
// ready for use; maps are allocated lazily by mutating methods.
type Manager struct {
	mu sync.Mutex

	generation uint64
	health     map[string]*providerHealth
	sticky     map[string]Sticky
	pins       map[string]Pin
	modelLocks map[ModelKey]*modelLock
	// disabledModels is the operator disable override (Web Status→Models
	// toggle): a disabled (provider, model) is excluded from scheduling and
	// from the exposed model list. It deliberately survives hot reloads
	// (ReplaceGeneration keeps it) and — unlike pins — is persisted by the
	// composition root (disabled_models.json), so restarts and model
	// refreshes keep it too (RestoreDisabledModels is the seed path).
	disabledModels map[ModelKey]bool
	spread         map[string]uint64
	// rr holds the per-route round-robin counters for load_balance
	// scheduling, keyed by schedule key (the exposed route name, or the
	// planner's synthetic "<route>#req"/"<route>#ctx" pool keys). Like
	// spread it is generation-scoped routing state: reset by
	// ReplaceGeneration, advanced only by committed schedules, and projected
	// read-only into the dashboard snapshot so PreviewOrder reproduces the
	// live rotation without consuming it.
	rr     map[string]uint64
	quotas map[string]*provider.QuotaSnapshot
	// denials holds the forwarding-path credential failures (CredentialDenial)
	// per runtime provider key. Unlike health it is an observed fact about
	// the credential, not config-coupled scheduling state: ReplaceGeneration
	// only prunes it to the live key set, and a success — not a reload or an
	// unfreeze — is what clears an entry (Manager.RecordCredentialDenial).
	denials map[string]CredentialDenial
	// concurrency is the per-account in-flight ledger and learned concurrency
	// limit (see manager_concurrency.go). In-flight counts are facts about
	// running requests, so ReplaceGeneration prunes the map to the live key
	// set and ResetHealth clears only the caps.
	concurrency map[string]*concurrencyState
	// slotFree is the broadcast channel the requests parked in
	// WaitInflightSlot share; slotWaiters counts them. Closed and retired on
	// every release while anyone waits (wakeSlotWaitersLocked).
	slotFree    chan struct{}
	slotWaiters int
	// now is the clock seam for failure-streak timing (RecordFailure's persist
	// gate). nil = wall clock; in-package tests inject a fake so streak spans
	// are advanced deterministically instead of sleeping. Struct-literal
	// construction stays valid via nowTime.
	now func() time.Time
}

// nowTime returns the injected clock, or the wall clock when unset.
func (m *Manager) nowTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *Manager) ensureLocked() {
	if m.health == nil {
		m.health = make(map[string]*providerHealth)
	}
	if m.sticky == nil {
		m.sticky = make(map[string]Sticky)
	}
	if m.pins == nil {
		m.pins = make(map[string]Pin)
	}
	if m.modelLocks == nil {
		m.modelLocks = make(map[ModelKey]*modelLock)
	}
	if m.disabledModels == nil {
		m.disabledModels = make(map[ModelKey]bool)
	}
	if m.spread == nil {
		m.spread = make(map[string]uint64)
	}
	if m.rr == nil {
		m.rr = make(map[string]uint64)
	}
	if m.quotas == nil {
		m.quotas = make(map[string]*provider.QuotaSnapshot)
	}
	if m.denials == nil {
		m.denials = make(map[string]CredentialDenial)
	}
	if m.concurrency == nil {
		m.concurrency = make(map[string]*concurrencyState)
	}
}

func (m *Manager) generationMatchesLocked(generation uint64) bool {
	return generation == 0 || generation == m.generation
}

func (m *Manager) Generation() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.generation
}

// ReplaceGeneration atomically swaps the config generation: it clears state
// tied to the old config (health, sticky, model locks, param blocks, spread,
// quality) while preserving operator pins and the operator disabled-model
// override. Quotas are BACKEND-SYNCED observations, not config-coupled state:
// wiping them on reload demoted every provider to the unmeasured tier for the
// seconds the post-reload poll needs, flipping tier ordering (a declared-plan
// provider jumped above a measured-plan provider with better priority — the
// opencode-go incident). The cache therefore survives the swap and is
// only PRUNED, in the same critical section, against liveQuotaKeys — the
// runtime provider key set (config names plus pooled "name#<accountID>"
// virtuals), so a swapped-out provider or logged-out account drops its stale
// entry atomically with the generation change. A successful poll switches
// entries over afterwards, a failed one keeps them (MergeQuotas/SetQuota
// guard), and honest staleness aging (3× poll interval) still degrades
// entries no successful sync refreshes.
func (m *Manager) ReplaceGeneration(generation uint64, liveQuotaKeys map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.generation = generation
	m.health = make(map[string]*providerHealth)
	m.sticky = make(map[string]Sticky)
	m.modelLocks = make(map[ModelKey]*modelLock)
	m.spread = make(map[string]uint64)
	m.rr = make(map[string]uint64)
	for name := range m.quotas {
		if !liveQuotaKeys[name] {
			delete(m.quotas, name)
		}
	}
	// Credential denials are pruned, not cleared: a swapped-out provider or a
	// removed account drops its record with the generation change, while an
	// account that is still configured keeps the banner up across the reload
	// (the credential did not recover because something else was reloaded).
	for name := range m.denials {
		if !liveQuotaKeys[name] {
			delete(m.denials, name)
		}
	}
	// Same pruning for the concurrency ledger: a surviving account keeps its
	// learned limit and its running requests, a removed one drops out (a
	// request of its own still running then releases into nothing). A request
	// parked in WaitInflightSlot on a removed account is woken: nothing can
	// free a slot there any more, and the waiter re-reads its targets.
	pruned := false
	for name := range m.concurrency {
		if !liveQuotaKeys[name] {
			delete(m.concurrency, name)
			pruned = true
		}
	}
	if pruned {
		m.wakeSlotWaitersLocked()
	}
}
