package app

import (
	"net/http"
	"strings"
	"testing"

	runtimestate "model-proxy/internal/runtime"
	"model-proxy/internal/testsyn"
)

// The 2026-12-07 all-targets-failed burst (277 terminal 502s): the head
// account failed (aqp: EOF on every in-flight request at once) while the only
// sibling was at its concurrency limit (step-plan: saturated). The scheduler
// leaves a saturated account out of the chain, so the pass ran on the head
// alone — and the wait layer, which only looked at the chain a pass ran on,
// never saw the saturated sibling: no slot wait, an immediate 502.
//
// Both tests hold the sibling's slot by hand (TakeInflightSlot on the runtime
// Manager): the state a long in-flight request leaves behind, without a
// network holder whose release could race the assertion.

// reqAnswer is one request's terminal answer as the client saw it.
type reqAnswer struct {
	status int
	body   string
}

// TestForward_FailedHeadWaitsForSaturatedSiblingSlot: a head that fails while
// its sibling is saturated parks the request for that sibling's slot — the
// way an all-saturated route always has — and is served by the sibling once
// the slot frees. Before the fix the request was answered 502 at once.
func TestForward_FailedHeadWaitsForSaturatedSiblingSlot(t *testing.T) {
	logs := captureServeLog(t)
	a := newFakeUpstream(t, staticResponder(http.StatusServiceUnavailable, `{"error":"upstream unavailable"}`))
	b := newFakeUpstream(t, staticResponder(http.StatusOK, `{"ok":"after-slot"}`))
	proxy, server := concurrencyRoute(t, a, b)
	url := server.URL + "/v1/chat/completions"
	proxy.runtimeState.NoteConcurrencyLimit("b", 1, 0, proxy.runtimeState.Generation())
	slot, _ := proxy.runtimeState.TakeInflightSlot("b") // b's only slot is taken

	answer := make(chan reqAnswer, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		status, body, _ := postUnstuck(t, url, concurrencyChatBody)
		answer <- reqAnswer{status: status, body: body}
	}()
	// The request either parks on the saturated sibling or is answered at once
	// (the answer itself stays in `second` for the assertion below).
	testsyn.WaitUntil(t, "the request to park or be answered", func() bool {
		if strings.Contains(logs.text(), "waiting up to") {
			return true
		}
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	if _, raised := proxy.runtimeState.ReleaseInflightSlot(slot, runtimestate.InflightNoVerdict); raised {
		t.Fatal("releasing the held slot raised the stated cap")
	}

	if got := <-answer; got.status != http.StatusOK || !strings.Contains(got.body, "after-slot") {
		t.Fatalf("request whose head failed beside a saturated sibling = %d %s, want the sibling's 200 once it freed a slot\nserve.log:\n%s", got.status, got.body, logs.text())
	}
	if !strings.Contains(logs.text(), "the tried target(s) failed and every remaining target is at its concurrency limit — waiting up to") {
		t.Errorf("serve.log does not report the slot wait:\n%s", logs.text())
	}
	// The woken pass goes straight for the sibling's slot: the head failed just
	// before the park and is not run again (a lost race for the slot would
	// otherwise drag the head through every wake — 12-09 19:08).
	if a.hits() != 1 || b.hits() != 1 {
		t.Errorf("hits a/b = %d/%d, want 1/1 (a fails in the pass that opens the wait, b serves the woken request)", a.hits(), b.hits())
	}
}

// TestForward_FailedPassTakesSiblingThatFreedItsSlotMidPass: the slow shape of
// the same day (245 of the 277) — the head took 100–180 s to fail, and by
// then the sibling had a free slot, but the chain had been scheduled minutes
// earlier without it. A sibling that recovered while the pass ran is the
// ordinary recovered-untried case: it is re-scheduled at once, no wait.
func TestForward_FailedPassTakesSiblingThatFreedItsSlotMidPass(t *testing.T) {
	logs := captureServeLog(t)
	aArrived, releaseA := make(chan struct{}, 4), make(chan struct{})
	a := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		aArrived <- struct{}{}
		<-releaseA
		staticResponder(http.StatusServiceUnavailable, `{"error":"upstream unavailable"}`)(w, r)
	})
	b := newFakeUpstream(t, staticResponder(http.StatusOK, `{"ok":"recovered-sibling"}`))
	proxy, server := concurrencyRoute(t, a, b)
	url := server.URL + "/v1/chat/completions"
	proxy.runtimeState.NoteConcurrencyLimit("b", 1, 0, proxy.runtimeState.Generation())
	slot, _ := proxy.runtimeState.TakeInflightSlot("b") // saturated when the chain is scheduled

	answer := make(chan reqAnswer, 1)
	go func() {
		status, body, _ := postUnstuck(t, url, concurrencyChatBody)
		answer <- reqAnswer{status: status, body: body}
	}()
	<-aArrived // the chain is [a]: b was saturated when it was scheduled
	// b's slot frees while a is still hanging; only then does a fail.
	if _, raised := proxy.runtimeState.ReleaseInflightSlot(slot, runtimestate.InflightNoVerdict); raised {
		t.Fatal("releasing the held slot raised the stated cap")
	}
	close(releaseA)

	if got := <-answer; got.status != http.StatusOK || !strings.Contains(got.body, "recovered-sibling") {
		t.Fatalf("request whose sibling freed its slot mid-pass = %d %s, want the re-scheduled sibling's 200", got.status, got.body)
	}
	if a.hits() != 2 || b.hits() != 1 {
		t.Errorf("hits a/b = %d/%d, want 2/1 (a fails in both passes, b serves the re-scheduled request)", a.hits(), b.hits())
	}
	if strings.Contains(logs.text(), "waiting up to") {
		t.Errorf("a recovered sibling is re-scheduled without a wait; serve.log:\n%s", logs.text())
	}
}
