package wirecap

import (
	"maps"
	"sort"
	"time"
)

// ModelUpstream is one upstream model's listing history and latest refresh
// outcome. Callable means at least one protocol proved Yes (a config write
// that failed afterwards must remain a candidate); Dropped means a definitive
// not-callable verdict; Pending means a transient unknown still deserves an
// asynchronous retry. Neither field is a routing verdict: those stay in
// ModelProtocols.
type ModelUpstream struct {
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Present   bool      `json:"present"`
	Callable  bool      `json:"callable,omitempty"`
	Dropped   bool      `json:"dropped,omitempty"`
	Pending   bool      `json:"pending,omitempty"`
}

// DiffUpstreamModels compares a live upstream list with the previous ledger.
// The first refresh has no ledger, so the configured model set is the baseline
// instead of reporting every upstream id as newly discovered. A previously
// delisted id that returns counts as added again.
func DiffUpstreamModels(previous map[string]ModelUpstream, existing, fetched []string) (added, delisted []string) {
	existingSet := make(map[string]bool, len(existing))
	for _, id := range existing {
		existingSet[id] = true
	}
	fetchedSet := make(map[string]bool, len(fetched))
	for _, id := range fetched {
		fetchedSet[id] = true
	}
	if len(previous) == 0 {
		for _, id := range fetched {
			if !existingSet[id] {
				added = append(added, id)
			}
		}
		for _, id := range existing {
			if !fetchedSet[id] {
				delisted = append(delisted, id)
			}
		}
	} else {
		for _, id := range fetched {
			if record, ok := previous[id]; !ok || !record.Present {
				added = append(added, id)
			}
		}
		delistedSet := map[string]bool{}
		for id, record := range previous {
			if record.Present && !fetchedSet[id] {
				delistedSet[id] = true
			}
		}
		for _, id := range existing {
			if _, known := previous[id]; !known && !fetchedSet[id] {
				delistedSet[id] = true
			}
		}
		for id := range delistedSet {
			delisted = append(delisted, id)
		}
	}
	sort.Strings(added)
	sort.Strings(delisted)
	return added, delisted
}

// MergeUpstreamModels folds one successful live-list fetch into the ledger.
// Outcome fields (Dropped/Pending) survive listing changes; the async probe
// phase updates them separately after it has real evidence.
func MergeUpstreamModels(previous map[string]ModelUpstream, existing, fetched []string, now time.Time) map[string]ModelUpstream {
	out := maps.Clone(previous)
	if out == nil {
		out = map[string]ModelUpstream{}
	}
	for _, id := range existing {
		if _, ok := out[id]; !ok {
			out[id] = ModelUpstream{FirstSeen: now}
		}
	}
	fetchedSet := make(map[string]bool, len(fetched))
	for _, id := range fetched {
		fetchedSet[id] = true
	}
	for id, record := range out {
		if !fetchedSet[id] {
			record.Present = false
			out[id] = record
		}
	}
	for _, id := range fetched {
		record := out[id]
		if record.FirstSeen.IsZero() {
			record.FirstSeen = now
		}
		record.LastSeen = now
		record.Present = true
		out[id] = record
	}
	return out
}
