package wirecap

import (
	"reflect"
	"testing"
	"time"
)

func TestDiffUpstreamModels(t *testing.T) {
	now := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	previous := map[string]ModelUpstream{
		"kept":      {FirstSeen: now.Add(-time.Hour), LastSeen: now.Add(-time.Hour), Present: true},
		"delisted":  {FirstSeen: now.Add(-time.Hour), LastSeen: now.Add(-time.Hour), Present: true},
		"returning": {FirstSeen: now.Add(-2 * time.Hour), LastSeen: now.Add(-2 * time.Hour), Present: false, Dropped: true},
	}
	added, delisted := DiffUpstreamModels(previous, []string{"kept"}, []string{"kept", "brand-new", "returning"})
	if !reflect.DeepEqual(added, []string{"brand-new", "returning"}) {
		t.Errorf("added = %v, want [brand-new returning]", added)
	}
	if !reflect.DeepEqual(delisted, []string{"delisted"}) {
		t.Errorf("delisted = %v, want [delisted]", delisted)
	}
}

func TestDiffUpstreamModelsFirstRefreshUsesConfigBaseline(t *testing.T) {
	added, delisted := DiffUpstreamModels(nil, []string{"configured", "config-only"}, []string{"configured", "upstream-only"})
	if !reflect.DeepEqual(added, []string{"upstream-only"}) {
		t.Errorf("added = %v, want [upstream-only]", added)
	}
	if !reflect.DeepEqual(delisted, []string{"config-only"}) {
		t.Errorf("delisted = %v, want [config-only]", delisted)
	}
}

func TestMergeUpstreamModelsPreservesHistoryAndOutcomes(t *testing.T) {
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	previous := map[string]ModelUpstream{
		"known-drop": {FirstSeen: first, LastSeen: first, Present: true, Dropped: true},
		"delisted":   {FirstSeen: first, LastSeen: first, Present: true, Pending: true},
	}
	merged := MergeUpstreamModels(previous, []string{"config-only"}, []string{"known-drop", "fresh"}, now)
	if got := merged["known-drop"]; !got.FirstSeen.Equal(first) || !got.LastSeen.Equal(now) || !got.Present || !got.Dropped {
		t.Errorf("known-drop = %+v, want preserved first-seen/drop and fresh last-seen/present", got)
	}
	if got := merged["delisted"]; got.Present || !got.Pending {
		t.Errorf("delisted = %+v, want not present with pending history", got)
	}
	if got := merged["fresh"]; !got.FirstSeen.Equal(now) || !got.LastSeen.Equal(now) || !got.Present {
		t.Errorf("fresh = %+v, want first/last seen now and present", got)
	}
	if got := merged["config-only"]; got.Present {
		t.Errorf("config-only = %+v, want delisted baseline entry", got)
	}
}

func TestModelStoreReplaceUpstreamPreservesMatrixAndFingerprintGuard(t *testing.T) {
	now := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	store := &ModelStore{}
	store.Restore(map[string]ProviderModelCaps{}, map[string]string{"p": "fp"})
	store.Put("p", "fp", "m", ModelProtocols{Chat: Yes}, now)
	upstream := map[string]ModelUpstream{"m": {FirstSeen: now, LastSeen: now, Present: true}}
	store.ReplaceUpstream("p", "fp", upstream)
	matrix, ok := store.Get("p", "m")
	if !ok || matrix.Chat != Yes {
		t.Fatalf("matrix after upstream replace = %+v, %v", matrix, ok)
	}
	store.ReplaceProviderModels("p", "fp", map[string]ModelProtocols{"m": {Chat: No}}, now)
	if got := store.Upstream("p")["m"]; !got.Present {
		t.Fatalf("matrix replace wiped upstream ledger: %+v", got)
	}
	store.ReplaceUpstream("p", "stale", map[string]ModelUpstream{})
	if got := store.Upstream("p")["m"]; !got.Present {
		t.Fatalf("stale-fingerprint write changed ledger: %+v", got)
	}
}
