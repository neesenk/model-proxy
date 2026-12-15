package cli

import (
	"fmt"
	"os"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// splitCachedCallableIDs partitions ids into (probeIDs, cachedIDs,
// cachedProtocols), preserving input order. On a default (!force) refresh, a
// configured model that still appears in the live /models list (or when no live
// list was fetched) and already holds a complete, proven-callable verdict in
// model_caps.json under the provider's current protocol config fingerprint is
// reused without re-probing.
func splitCachedCallableIDs(
	cfg *configdomain.Config,
	provName string,
	ids, existing, fetched []string,
	liveList, force bool,
) (probeIDs, cachedIDs []string, cachedProtocols map[string]runtimewire.ModelProtocols) {
	if force || len(ids) == 0 || len(existing) == 0 {
		return ids, nil, nil
	}
	provCfg, ok := cfg.Providers[provName]
	if !ok {
		return ids, nil, nil
	}
	loaded, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil || loaded == nil {
		return ids, nil, nil
	}
	entry, ok := loaded[provName]
	if !ok || entry.Fingerprint != providerbuild.ProtocolConfigFingerprint(provCfg) || len(entry.Models) == 0 {
		return ids, nil, nil
	}
	existingSet := make(map[string]bool, len(existing))
	for _, id := range existing {
		existingSet[id] = true
	}
	var delistedSet map[string]bool
	if liveList {
		_, delisted := runtimewire.DiffUpstreamModels(entry.Upstream, existing, fetched)
		if len(delisted) > 0 {
			delistedSet = make(map[string]bool, len(delisted))
			for _, id := range delisted {
				delistedSet[id] = true
			}
		}
	}
	hint := provider.ProtocolHint(provCfg.Provider, "")
	nonMatrix := hint != "" && hint != "openai" && hint != "anthropic" && hint != "responses"
	probeIDs = make([]string, 0, len(ids))
	for _, id := range ids {
		if !existingSet[id] || delistedSet[id] {
			probeIDs = append(probeIDs, id)
			continue
		}
		mp, hasMP := entry.Models[id]
		if !hasMP {
			probeIDs = append(probeIDs, id)
			continue
		}
		up, hasUp := entry.Upstream[id]
		if !mp.CachedCallable(nonMatrix, up, hasUp) {
			probeIDs = append(probeIDs, id)
			continue
		}
		cachedIDs = append(cachedIDs, id)
		if cachedProtocols == nil {
			cachedProtocols = map[string]runtimewire.ModelProtocols{}
		}
		cachedProtocols[id] = mp
	}
	return probeIDs, cachedIDs, cachedProtocols
}

// filterKnownDroppedProbeIDs applies the persistent upstream ledger to the
// CLI's default refresh. Configured and transient-pending ids always probe;
// known settled upstream ids (dropped, quota/auth unknown) wait for --force.
func filterKnownDroppedProbeIDs(ids, existing []string, upstream map[string]runtimewire.ModelUpstream, force bool) []string {
	if force || len(upstream) == 0 {
		return append([]string(nil), ids...)
	}
	existingSet := map[string]bool{}
	for _, id := range existing {
		existingSet[id] = true
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		record, known := upstream[id]
		if existingSet[id] || !known || record.Pending || !record.Present || (!record.Dropped && record.Callable) {
			out = append(out, id)
		}
	}
	return out
}

// partitionNewUncalledModels retains configured models through inconclusive
// probes but requires the probe to have PROVED a new id callable (callable —
// CheckProviderModels) before it enters provider.json. The proof is read from
// the probe, never from the protocol matrix: a decisions-protocol model has
// no leg there (2026-12-09: while the proof was read off the matrix, every
// new decisions model was filed as pending).
func partitionNewUncalledModels(kept []string, callable map[string]bool, existing []string) (accepted, pending []string) {
	existingSet := map[string]bool{}
	for _, id := range existing {
		existingSet[id] = true
	}
	for _, id := range kept {
		if existingSet[id] || callable[id] {
			accepted = append(accepted, id)
		} else {
			pending = append(pending, id)
		}
	}
	return accepted, pending
}

func containsString(ids []string, target string) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

func loadUpstreamForRefresh(cfg *configdomain.Config, provName string) map[string]runtimewire.ModelUpstream {
	loaded, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil || loaded == nil {
		return nil
	}
	provCfg, ok := cfg.Providers[provName]
	if !ok {
		return nil
	}
	entry := loaded[provName]
	if entry.Fingerprint != providerbuild.ProtocolConfigFingerprint(provCfg) {
		return nil
	}
	return entry.Upstream
}

// persistUpstreamLedger records the live-list history and latest outcomes on
// the same model_caps.json entry as the protocol matrix. It uses the same
// best-effort whole-file mtime conflict guard as persistModelCaps. A model's
// `callable` is the probe's proof (CheckProviderModels) — the evidence the
// new-model rule acted on — not a reading of the matrix.
func persistUpstreamLedger(provName string, provCfg configdomain.Provider, existing, fetched []string, protocols map[string]runtimewire.ModelProtocols, callable, probePending map[string]bool, dropped []DropReason, pending, policyDropped []string) bool {
	path := modelCapsFilePath()
	fingerprint := providerbuild.ProtocolConfigFingerprint(provCfg)
	const maxAttempts = 3
	for attempt := 0; ; attempt++ {
		before := int64(-1)
		if fi, err := os.Stat(path); err == nil {
			before = fi.ModTime().UnixNano()
		}
		loaded, err := runtimewire.LoadModelCapsFile(path)
		if err != nil || loaded == nil {
			loaded = map[string]runtimewire.ProviderModelCaps{}
		}
		entry := loaded[provName]
		if entry.Fingerprint != fingerprint {
			entry = runtimewire.ProviderModelCaps{Fingerprint: fingerprint, ProbedAt: time.Now(), Models: map[string]runtimewire.ModelProtocols{}}
		}
		upstream := runtimewire.MergeUpstreamModels(entry.Upstream, existing, fetched, time.Now())
		for id := range protocols {
			record := upstream[id]
			record.Callable = callable[id]
			record.Dropped = false
			record.Pending = probePending[id]
			upstream[id] = record
		}
		for _, drop := range dropped {
			record := upstream[drop.Model]
			record.Callable = false
			record.Dropped = true
			record.Pending = false
			upstream[drop.Model] = record
		}
		for _, id := range pending {
			record := upstream[id]
			record.Callable = false
			record.Dropped = false
			// A model partitioned into pending has no positive proof yet, but
			// only a transient miss (a chat leg or the decisions probe unknown
			// for a transient reason — wirecap.ModelLegFold.Pending) is
			// re-probed by the next default refresh; a quota/auth-only answer
			// waits for --force (CLI.md) instead of burning probes on an
			// exhausted account.
			record.Pending = probePending[id]
			upstream[id] = record
		}
		for _, id := range policyDropped {
			record := upstream[id]
			record.Callable = false
			record.Dropped = true
			record.Pending = false
			upstream[id] = record
		}
		entry.Upstream = upstream
		loaded[provName] = entry
		if persistConflictSeam != nil {
			persistConflictSeam(path)
		}
		conflict := false
		if fi, err := os.Stat(path); err == nil {
			conflict = before < 0 || fi.ModTime().UnixNano() != before
		}
		if conflict && attempt+1 < maxAttempts {
			continue
		}
		if err := runtimewire.SaveModelCapsFile(path, loaded); err != nil {
			fmt.Fprintf(os.Stderr, "warning: persisting upstream model ledger to %s: %v\n", path, err)
			return false
		}
		return true
	}
}
