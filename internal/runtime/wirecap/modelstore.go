package wirecap

import (
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

// ModelProtocols is one model's three-protocol capability matrix on its
// provider. A leg is No (never Unknown) when its base URL isn't configured —
// unsupported by definition, not by observation.
type ModelProtocols struct {
	Chat           Verdict       `json:"chat"`
	Anthropic      Verdict       `json:"anthropic"`
	Responses      Verdict       `json:"responses"`
	ChatCause      ModelLegCause `json:"chat_cause,omitempty"`
	AnthropicCause ModelLegCause `json:"anthropic_cause,omitempty"`
	ResponsesCause ModelLegCause `json:"responses_cause,omitempty"`
}

// MergeOnUnknown combines a freshly probed matrix with the previously stored
// one: a CONCLUDED leg (yes/no) from next overwrites old; an Unknown leg
// (transient 429/401/403/5xx/timeout — "no information") retains the previous
// conclusion. Without this, one rate-limited probe pass downgrades a
// known-good yes to unknown (the "? unknown" flapping observed on
// BigModel), and /api/models + verdict routing lose information a later
// pass must re-earn. next is returned unchanged when old agrees everywhere or
// next concluded everything.
func MergeOnUnknown(old, next ModelProtocols) ModelProtocols {
	merged := next
	merged.Chat, merged.ChatCause = mergeModelLeg(old.Chat, next.Chat, old.ChatCause, next.ChatCause)
	merged.Anthropic, merged.AnthropicCause = mergeModelLeg(old.Anthropic, next.Anthropic, old.AnthropicCause, next.AnthropicCause)
	merged.Responses, merged.ResponsesCause = mergeModelLeg(old.Responses, next.Responses, old.ResponsesCause, next.ResponsesCause)
	return merged
}

func mergeModelLeg(old, next Verdict, oldCause, nextCause ModelLegCause) (Verdict, ModelLegCause) {
	if next == Unknown && old != Unknown {
		return old, oldCause
	}
	return next, nextCause
}

// ProbePending reports whether any leg still needs an automatic probe. Legacy
// unknowns have no recorded cause and remain retryable; quota and auth
// unknowns are explicit account facts and wait for an operator refresh instead
// of being retried on every pass.
func (mp ModelProtocols) ProbePending() bool {
	for _, leg := range []struct {
		verdict Verdict
		cause   ModelLegCause
	}{{mp.Chat, mp.ChatCause}, {mp.Anthropic, mp.AnthropicCause}, {mp.Responses, mp.ResponsesCause}} {
		if leg.verdict == Unknown && (leg.cause == "" || leg.cause == ModelLegTransient) {
			return true
		}
	}
	return false
}

// Concluded reports whether every leg reached a final verdict (yes or no).
// Which unknown legs are re-probed is ProbePending's call, not this one's.
func (mp ModelProtocols) Concluded() bool {
	return mp.Chat != Unknown && mp.Anthropic != Unknown && mp.Responses != Unknown
}

// ProvenCallable reports whether at least one protocol leg in the 3-leg matrix
// has concluded Yes.
func (mp ModelProtocols) ProvenCallable() bool {
	return mp.Chat == Yes || mp.Anthropic == Yes || mp.Responses == Yes
}

// CachedCallable reports whether a stored matrix (already verified against the
// provider's current protocol config fingerprint) is a complete, proven-callable
// verdict that a default refresh can reuse without re-probing. Any probe-pending
// leg disqualifies it so a refresh finishes settling transient unknowns.
// Providers whose protocol sits outside the 3-leg chat/anthropic/responses
// matrix (nonMatrix = true, e.g. decisions) record No on every chat leg by
// design and prove callability through the upstream ledger instead.
func (mp ModelProtocols) CachedCallable(nonMatrix bool, upstream ModelUpstream, hasUpstream bool) bool {
	if mp.ProbePending() {
		return false
	}
	if nonMatrix {
		return hasUpstream && upstream.Callable && !upstream.Dropped && !upstream.Pending
	}
	return mp.ProvenCallable()
}

// ProviderModelCaps is one provider's persisted model-level capability state.
// Fingerprint invalidates the whole entry when the provider's
// protocol-relevant config changes (base urls / provider_id / headers) — a
// matching fingerprint means the verdicts are reused without re-probing (no
// TTL).
type ProviderModelCaps struct {
	Fingerprint string                    `json:"fingerprint"`
	ProbedAt    time.Time                 `json:"probed_at"`
	Models      map[string]ModelProtocols `json:"models"`
	Upstream    map[string]ModelUpstream  `json:"upstream,omitempty"`
}

// ModelStore owns the leaf lock and the (provider-parent, model) keyed
// capability map. Methods never call application code while holding the lock.
// The zero value is ready for use; the map is allocated lazily by Put.
//
// The expected-fingerprint map (installed by Restore) is the write guard: a
// probe pass from a superseded config generation must not write its verdicts
// back over the current generation's state. Put silently drops writes whose
// fingerprint does not match the expected one, so a slow old-generation pass
// racing a reload cannot resurrect stale verdicts.
type ModelStore struct {
	mu       sync.RWMutex
	caps     map[string]ProviderModelCaps
	expected map[string]string
	view     atomic.Pointer[ModelView]
}

// ModelView exposes only value lookups, so requests can share one published projection.
type ModelView struct{ caps map[string]ProviderModelCaps }

func (v ModelView) Get(parent, model string) (ModelProtocols, bool) {
	mp, ok := v.caps[parent].Models[model]
	return mp, ok
}

// View publishes the current matrix in O(1). The next writer detaches it
// before editing any nested model map. Unchanged views are read lock-free.
func (store *ModelStore) View() ModelView {
	if store == nil {
		return ModelView{}
	}
	if v := store.view.Load(); v != nil {
		return *v
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if v := store.view.Load(); v != nil {
		return *v
	}
	v := ModelView{caps: store.caps}
	store.view.Store(&v)
	return v
}

// detachLocked leaves all previously issued views pointing at immutable maps.
func (store *ModelStore) detachLocked() {
	if store.view.Load() != nil {
		store.caps = cloneModelCaps(store.caps)
		store.view.Store(nil)
	}
}

// Get returns one model's protocol matrix.
func (store *ModelStore) Get(parent, model string) (ModelProtocols, bool) {
	if store == nil {
		return ModelProtocols{}, false
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	entry, ok := store.caps[parent]
	if !ok {
		return ModelProtocols{}, false
	}
	mp, ok := entry.Models[model]
	return mp, ok
}

// ProviderFingerprint returns the fingerprint recorded for a provider.
func (store *ModelStore) ProviderFingerprint(parent string) (string, bool) {
	if store == nil {
		return "", false
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	entry, ok := store.caps[parent]
	return entry.Fingerprint, ok
}

// ProviderState returns detached copies of one provider's stored model
// capability matrix and upstream ledger ONLY when the entry's fingerprint
// matches the caller's current protocol config fingerprint. Missing entries or
// a stale fingerprint return (nil, nil), preventing callers from reusing
// verdicts computed against a superseded base URL or header set.
func (store *ModelStore) ProviderState(parent, fingerprint string) (map[string]ModelProtocols, map[string]ModelUpstream) {
	if store == nil || fingerprint == "" {
		return nil, nil
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	entry, ok := store.caps[parent]
	if !ok || entry.Fingerprint != fingerprint {
		return nil, nil
	}
	return maps.Clone(entry.Models), maps.Clone(entry.Upstream)
}

// Put records one model's protocol matrix, stamping the provider's
// fingerprint and probe time. The write is dropped when Restore installed an
// expected fingerprint for the provider and this one differs — the writer is
// a probe pass from a superseded config generation (pre-reload capture), and
// its verdicts describe a base URL the current config no longer has.
// When a matrix is already stored under the SAME fingerprint, an Unknown leg
// in the incoming matrix retains the stored conclusion (MergeOnUnknown): a
// transient upstream 429/timeout must not downgrade a concluded verdict.
func (store *ModelStore) Put(parent, fingerprint, model string, mp ModelProtocols, now time.Time) {
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if want, ok := store.expected[parent]; store.expected != nil && (!ok || want != fingerprint) {
		return
	}
	store.detachLocked()
	if store.caps == nil {
		store.caps = map[string]ProviderModelCaps{}
	}
	entry := store.caps[parent]
	if entry.Fingerprint != fingerprint {
		entry = ProviderModelCaps{Fingerprint: fingerprint}
	} else if prev, ok := entry.Models[model]; ok {
		mp = MergeOnUnknown(prev, mp)
	}
	entry.ProbedAt = now
	if entry.Models == nil {
		entry.Models = map[string]ModelProtocols{}
	}
	entry.Models[model] = mp
	store.caps[parent] = entry
}

// PruneModels drops verdicts for models not in keep under one provider — the
// current config generation no longer serves them (removed from models:/routes
// since the last probe pass). The protocol fingerprint does not cover the
// model list, so pruning is how dropped models leave the store (and the
// /api/models projection). Reports whether anything was removed.
func (store *ModelStore) PruneModels(parent string, keep map[string]bool) bool {
	if store == nil {
		return false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	entry, ok := store.caps[parent]
	if !ok {
		return false
	}
	pruned := false
	for model := range entry.Models {
		if !keep[model] {
			if !pruned {
				store.detachLocked()
				pruned = true
			}
			delete(store.caps[parent].Models, model)
		}
	}
	return pruned
}

// ReplaceProviderModels overwrites one provider's whole model set with a
// freshly probed matrix — used by models refresh (CLI `models refresh` and
// POST /api/models/refresh), which validates the full candidate set in one
// pass. Same stale-generation guard as Put: a refresh result computed against
// a superseded config generation is dropped. When the replaced entry shares
// the incoming fingerprint, per-model Unknown legs retain the stored
// conclusion (MergeOnUnknown) — a partially rate-limited refresh must not
// regress concluded verdicts to unknown (models absent from the new set are
// still dropped: refresh validates the FULL candidate set).
func (store *ModelStore) ReplaceProviderModels(parent, fingerprint string, models map[string]ModelProtocols, now time.Time) {
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if want, ok := store.expected[parent]; store.expected != nil && (!ok || want != fingerprint) {
		return
	}
	store.detachLocked()
	if store.caps == nil {
		store.caps = map[string]ProviderModelCaps{}
	}
	var prev ProviderModelCaps
	if old, ok := store.caps[parent]; ok && old.Fingerprint == fingerprint {
		prev = old
	}
	copied := make(map[string]ModelProtocols, len(models))
	for model, mp := range models {
		if p, ok := prev.Models[model]; ok {
			mp = MergeOnUnknown(p, mp)
		}
		copied[model] = mp
	}
	store.caps[parent] = ProviderModelCaps{
		Fingerprint: fingerprint,
		ProbedAt:    now,
		Models:      copied,
		Upstream:    maps.Clone(prev.Upstream),
	}
}

// MarkResponsesUnsupported corrects a stale positive model-level verdict
// after a verdict-selected /responses request receives a route-level 404.
// No-op when the (parent, model) entry doesn't exist — a verdict-driven choice
// implies one does.
func (store *ModelStore) MarkResponsesUnsupported(parent, model, fingerprint string, now time.Time) {
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	entry, ok := store.caps[parent]
	if !ok {
		return
	}
	// Generation gate, same discipline as Put's expected-fingerprint guard:
	// the 404 was observed against the requester's snapshot config, so a
	// mismatching (already-reloaded) entry must not be flipped — model-level
	// "no" outlives reloads and would pin the new generation to chat until
	// its own fingerprint changes. An empty fingerprint is never attributed.
	if fingerprint == "" || entry.Fingerprint != fingerprint {
		return
	}
	mp, ok := entry.Models[model]
	if !ok {
		return
	}
	store.detachLocked()
	entry = store.caps[parent]
	mp.Responses = No
	entry.Models[model] = mp
	entry.ProbedAt = now
	store.caps[parent] = entry
}

// Upstream returns one provider's detached upstream listing ledger.
func (store *ModelStore) Upstream(parent string) map[string]ModelUpstream {
	if store == nil {
		return nil
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	return maps.Clone(store.caps[parent].Upstream)
}

// ReplaceUpstream replaces only the upstream listing ledger, preserving the
// protocol matrix. The same expected-fingerprint generation gate as Put keeps
// a slow refresh from publishing a superseded config's list.
func (store *ModelStore) ReplaceUpstream(parent, fingerprint string, upstream map[string]ModelUpstream) {
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if want, ok := store.expected[parent]; store.expected != nil && (!ok || want != fingerprint) {
		return
	}
	store.detachLocked()
	if store.caps == nil {
		store.caps = map[string]ProviderModelCaps{}
	}
	entry := store.caps[parent]
	if entry.Fingerprint != fingerprint {
		entry = ProviderModelCaps{Fingerprint: fingerprint}
	}
	entry.Upstream = maps.Clone(upstream)
	store.caps[parent] = entry
}

// Snapshot returns a detached deep copy suitable for persistence or API
// projection.
func (store *ModelStore) Snapshot() map[string]ProviderModelCaps {
	if store == nil {
		return map[string]ProviderModelCaps{}
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	return cloneModelCaps(store.caps)
}

func cloneModelCaps(caps map[string]ProviderModelCaps) map[string]ProviderModelCaps {
	out := make(map[string]ProviderModelCaps, len(caps))
	for parent, entry := range caps {
		entry.Models = maps.Clone(entry.Models)
		entry.Upstream = maps.Clone(entry.Upstream)
		out[parent] = entry
	}
	return out
}

// Restore replaces the store with persisted entries whose fingerprint still
// matches the provider's current protocol-relevant config. Providers absent
// from fingerprints (deleted from config) are dropped. The fingerprint map is
// ALSO installed as the store's expected fingerprints, arming Put's
// stale-generation guard — callers must therefore re-Run Restore on every
// config generation swap (boot AND reload), not just at first load.
func (store *ModelStore) Restore(loaded map[string]ProviderModelCaps, fingerprints map[string]string) {
	if store == nil {
		return
	}
	next := make(map[string]ProviderModelCaps, len(loaded))
	for parent, entry := range loaded {
		fp, configured := fingerprints[parent]
		if configured && fp == entry.Fingerprint {
			entry.Models = maps.Clone(entry.Models)
			entry.Upstream = maps.Clone(entry.Upstream)
			next[parent] = entry
		}
	}
	expected := make(map[string]string, len(fingerprints))
	for parent, fp := range fingerprints {
		expected[parent] = fp
	}
	store.mu.Lock()
	store.caps = next
	store.expected = expected
	store.view.Store(nil)
	store.mu.Unlock()
}
