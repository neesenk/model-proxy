package runtime

import (
	"testing"
	"time"
)

// F5 [P1]: EvaluateWaitState ignores modelLocks in slotFreeLocked and
// waitableLocked. A model-locked sibling B causes RecoveredUntried=true
// (retrying already-failed A immediately) and, if also saturated, puts
// model-locked B into Waitable.
func TestRepro_EvaluateWaitStateIgnoresModelLock(t *testing.T) {
	now := time.Now()
	m := newTestManager(1)
	m.RecordModelFailure("B", "m1", 10*time.Minute, 1)

	targets := []Target{
		{Provider: "A", Model: "m1"},
		{Provider: "B", Model: "m1"},
	}
	// Scenario 1: A was tried and failed; B is model-locked.
	ws := m.EvaluateWaitState(targets, map[string]bool{"A": true}, now, 0)
	if ws.RecoveredUntried {
		t.Errorf("BUG REPRODUCED (1): EvaluateWaitState reported RecoveredUntried=true because model-locked B was treated as slotFreeLocked")
	}

	// Scenario 2: A is rate-limited, B is model-locked and saturated.
	m.RecordRateLimit("A", now.Add(2*time.Second), RateLimitTransient, 1)
	m.NoteConcurrencyLimit("B", 1, 0, 1)
	m.TakeInflightSlot("B")
	ws2 := m.EvaluateWaitState(targets, map[string]bool{"A": true}, now, 0)
	if len(ws2.Waitable) != 0 {
		t.Errorf("BUG REPRODUCED (2): EvaluateWaitState included model-locked B in Waitable=%+v", ws2.Waitable)
	}
}

// F7 [P1]: EvaluateWaitState does not check state.frozen before rateLimited in
// its all-down branch. A frozen account with an unexpired rate limit (or
// saturation) is misclassified as AllRateLimited=true with a future Earliest,
// causing a 429 and useless sleep instead of terminal 502.
func TestRepro_EvaluateWaitStateFrozenPlusRateLimitedMisclassified(t *testing.T) {
	now := time.Now()
	m := newTestManager(1)
	m.RecordRateLimit("A", now.Add(2*time.Second), RateLimitTransient, 1)
	m.FreezeHealth("A", nil, []string{"A"})

	ws := m.EvaluateWaitState([]Target{{Provider: "A", Model: "m1"}}, nil, now, 0)
	if !ws.AllDown {
		t.Fatalf("expected AllDown=true for frozen account")
	}
	if ws.AllRateLimited {
		t.Errorf("BUG REPRODUCED: frozen+rate-limited account misclassified as AllRateLimited=true (causes 429 instead of 502)")
	}
	if ws.Earliest.After(now) {
		t.Errorf("BUG REPRODUCED: frozen+rate-limited account returned future Earliest=%v (causes useless wait for permanently frozen account)", ws.Earliest.Sub(now))
	}
}

// P2 #19: TakeHalfOpenSlot omits state.frozen check, so an account frozen while
// its circuit expiry has elapsed still hands out a half-open slot.
func TestRepro_TakeHalfOpenSlotIgnoresFrozen(t *testing.T) {
	now := time.Now()
	m := newTestManager(1)
	m.mu.Lock()
	m.health["A"] = &providerHealth{
		circuitOpenUntil: now.Add(-time.Second),
		frozen:           true,
	}
	m.mu.Unlock()

	if m.TakeHalfOpenSlot("A", 1) {
		t.Fatalf("BUG REPRODUCED: TakeHalfOpenSlot returned true for a frozen account")
	}
}
