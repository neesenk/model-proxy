package stats

import (
	"model-proxy/internal/observe/logx"
	"time"

	obscounters "model-proxy/internal/observe/counters"
)

// BootstrapResult carries the opened Store plus the Flusher seeded with the
// cumulative baseline. Both are nil when the store could not be opened.
type BootstrapResult struct {
	Store   *Store
	Flusher *Flusher
}

// Bootstrap opens the durable Store, imports the legacy token file once,
// restores cumulative hot counters into metrics + tokens, and seeds the
// flusher's diff baseline. Stats deliberately survives config reload
// generations, so the caller (Proxy runtime services) owns the returned
// instances across reloads. On open failure it logs and returns zero values —
// the proxy keeps running with in-memory-only counters.
//
// providerRenames re-keys persisted history BEFORE the baseline restore (see
// RenameProviderKey): both the buckets on disk and the seeded in-memory
// counters then live under the new keys, so the cumulative /api/tokens view
// and range queries agree. Rename failures degrade to keeping history under
// the old key (logged), never abort the store.
func Bootstrap(
	path string,
	retention time.Duration,
	homeDir string,
	metrics *obscounters.MetricsStore,
	tokens *obscounters.TokenCounter,
	agents *obscounters.AgentCounter,
	providerRenames map[string]string,
	ledgerIndex string,
	opts ...FlusherOption,
) BootstrapResult {
	store, err := Open(Options{Path: path, Retention: retention})
	if err != nil {
		logx.Warnf("[stats] open failed (%s): %v - running without persisted stats", path, err)
		return BootstrapResult{}
	}

	// Rewrite the pre-cutoff token columns from the request-log ledger BEFORE
	// the baseline restore: the historical buckets carry the pre-89630e1
	// mis-ledgers, and the seeded in-memory counters must land on the corrected
	// values. Failures degrade to keeping the committed values (logged).
	if ledgerIndex != "" {
		if _, _, err := store.RebuildTokenLedger(ledgerIndex); err != nil {
			logx.Warnf("[stats] usage ledger rebuild failed: %v (historical token buckets keep their committed values)", err)
		}
	}

	if count, err := store.ImportLegacyTokens(LegacyTokensPath(homeDir)); err != nil {
		logx.Warnf("[stats] legacy token_usage.json migration failed: %v", err)
	} else if count > 0 {
		logx.Infof("[stats] imported %d entries from legacy token_usage.json", count)
	}

	for from, to := range providerRenames {
		moved, err := store.RenameProviderKey(from, to)
		if err != nil {
			logx.Warnf("[stats] provider key migration %s → %s failed: %v (history stays under %s)", from, to, err, from)
			continue
		}
		if moved > 0 {
			logx.Infof("[stats] migrated %d bucket row(s) from provider key %s → %s", moved, from, to)
		}
	}

	baseline, err := store.LoadCumulative()
	if err != nil {
		logx.Warnf("[stats] load baseline failed: %v", err)
		baseline = map[Key]Counters{}
	}
	for key, base := range baseline {
		runtimeKey := obscounters.PMKey{Provider: key.Provider, Model: key.Model}
		metrics.Seed(runtimeKey, obscounters.ProviderMetricsSnapshot{
			Requests: base.Requests, Failovers: base.Failovers,
			RateLimited429: base.RateLimited429, Failures: base.Failures,
			LastRequestAt: base.LastRequestAt, LatencySum: base.LatencySum,
			TTFTSum: base.TTFTSum, FirstByteCount: base.FirstByteCount, DurationSum: base.DurationSum,
			GenerationSum: base.GenSum,
		})
		tokens.Seed(runtimeKey, obscounters.TokenUsage{
			Input: base.Input, Output: base.Output,
			CacheCreation: base.CacheCreation, CacheRead: base.CacheRead,
			Requests: base.TokenRequests,
		})
	}
	agentBaseline, err := store.LoadCumulativeAgents()
	if err != nil {
		logx.Warnf("[stats] load agent baseline failed: %v", err)
		agentBaseline = map[AgentKey]AgentCounters{}
	}
	for key, base := range agentBaseline {
		agents.Seed(obscounters.AgentKey{Agent: key.Agent, Provider: key.Provider, Model: key.Model},
			obscounters.AgentCount{
				Requests: base.Requests, Input: base.Input, Output: base.Output,
				CacheCreation: base.CacheCreation, CacheRead: base.CacheRead,
				LatencySum: base.LatencySum, Failures: base.Failures,
				// TTFT/Duration/Generation must ride the seed too: the
				// flusher's diff baseline (LoadCumulativeAgents) carries them,
				// and a counter seeded without them restarts at zero — every
				// post-restart agent delta would clamp to zero until the
				// in-memory total catches up with the whole history.
				TTFTSum: base.TTFTSum, FirstByteCount: base.FirstByteCount, DurationSum: base.DurationSum,
				GenerationSum: base.GenSum,
			})
	}
	return BootstrapResult{
		Store:   store,
		Flusher: NewFlusher(store, metrics, tokens, agents, baseline, agentBaseline, opts...),
	}
}
