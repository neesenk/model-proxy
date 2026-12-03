package runtime

import (
	"testing"
	"time"
)

// refreshStickyClock is the fixed clock of the RefreshSticky tests: a request
// scheduled at scheduledAt whose response ends 90s later.
var refreshStickyScheduled = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// TestRefreshStickyRestampsBindingAtResponseEnd: the scheduler writes a
// binding at schedule time; RefreshSticky re-stamps it when the request ends,
// so the dwell clock starts at the response's END — a response longer than the
// dwell used to expire its own conversation before the next turn.
func TestRefreshStickyRestampsBindingAtResponseEnd(t *testing.T) {
	t.Parallel()
	m := newTestManager(1)
	key := StickyKey("s1", "m")
	endedAt := refreshStickyScheduled.Add(90 * time.Second)
	m.SetSticky(key, Sticky{Provider: "a", Since: refreshStickyScheduled}, 1)

	if !m.RefreshSticky(key, Sticky{Provider: "a", Since: endedAt}, refreshStickyScheduled, 1) {
		t.Fatal("refresh of the scheduler's own binding must be accepted")
	}
	if got, ok := m.Sticky(key); !ok || got.Provider != "a" || !got.Since.Equal(endedAt) {
		t.Fatalf("binding = %+v (ok=%v), want a@%v", got, ok, endedAt)
	}
}

// TestRefreshStickyResurrectsBindingEvictedMidResponse: a response outlasting
// the dwell — the sweep (run by any other committed decision) evicts the
// entry while the request is still streaming. At response end the binding is
// written back, because the session was never idle.
func TestRefreshStickyResurrectsBindingEvictedMidResponse(t *testing.T) {
	t.Parallel()
	m := newTestManager(1)
	key := StickyKey("s1", "m")
	endedAt := refreshStickyScheduled.Add(90 * time.Second)

	if !m.RefreshSticky(key, Sticky{Provider: "a", Since: endedAt}, refreshStickyScheduled, 1) {
		t.Fatal("an evicted binding must be written back at response end")
	}
	if got, ok := m.Sticky(key); !ok || got.Provider != "a" || !got.Since.Equal(endedAt) {
		t.Fatalf("binding = %+v (ok=%v), want a@%v", got, ok, endedAt)
	}
}

// TestRefreshStickyKeepsNewerRebinding: a later request of the same session
// re-bound the key to another provider (the parked one went unavailable while
// this request was in flight). The earlier request ending must not drag the
// binding back to the provider it was scheduled on.
func TestRefreshStickyKeepsNewerRebinding(t *testing.T) {
	t.Parallel()
	m := newTestManager(1)
	key := StickyKey("s1", "m")
	reboundAt := refreshStickyScheduled.Add(time.Second)
	endedAt := refreshStickyScheduled.Add(90 * time.Second)
	// Request B (same session) re-bound the key one second after request A
	// was scheduled.
	m.SetSticky(key, Sticky{Provider: "b", Since: reboundAt}, 1)

	m.RefreshSticky(key, Sticky{Provider: "a", Since: endedAt}, refreshStickyScheduled, 1)
	if got, ok := m.Sticky(key); !ok || got.Provider != "b" || !got.Since.Equal(reboundAt) {
		t.Fatalf("binding = %+v (ok=%v), want the newer rebinding b@%v untouched", got, ok, reboundAt)
	}
}

// TestRefreshStickyGenerationGated: a request that outlives its config
// generation (reload mid-response) must not write into the new generation's
// sticky map.
func TestRefreshStickyGenerationGated(t *testing.T) {
	t.Parallel()
	m := newTestManager(1)
	key := StickyKey("s1", "m")
	endedAt := refreshStickyScheduled.Add(90 * time.Second)
	m.ReplaceGeneration(2, nil)

	if m.RefreshSticky(key, Sticky{Provider: "a", Since: endedAt}, refreshStickyScheduled, 1) {
		t.Fatal("a stale-generation refresh must be rejected")
	}
	if got, ok := m.Sticky(key); ok {
		t.Fatalf("stale refresh wrote %+v into the new generation", got)
	}
}
