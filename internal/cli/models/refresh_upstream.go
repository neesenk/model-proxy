package models

import (
	"fmt"
	"os"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/providerbuild"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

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
// probes but requires a positive Yes before a new id enters provider.json.
func partitionNewUncalledModels(kept []string, protocols map[string]runtimewire.ModelProtocols, existing []string) (accepted, pending []string) {
	existingSet := map[string]bool{}
	for _, id := range existing {
		existingSet[id] = true
	}
	for _, id := range kept {
		if existingSet[id] {
			accepted = append(accepted, id)
			continue
		}
		matrix := protocols[id]
		if matrix.Chat == runtimewire.Yes || matrix.Anthropic == runtimewire.Yes || matrix.Responses == runtimewire.Yes {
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
// best-effort whole-file mtime conflict guard as persistModelCaps.
func persistUpstreamLedger(provName string, provCfg configdomain.Provider, existing, fetched []string, protocols map[string]runtimewire.ModelProtocols, dropped []DropReason, pending, policyDropped []string) bool {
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
		for id, matrix := range protocols {
			record := upstream[id]
			record.Callable = matrix.Chat == runtimewire.Yes || matrix.Anthropic == runtimewire.Yes || matrix.Responses == runtimewire.Yes
			record.Dropped = false
			record.Pending = matrix.ProbePending()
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
			if matrix, ok := protocols[id]; ok {
				record.Pending = matrix.ProbePending()
			} else {
				record.Pending = true
			}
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
