package forward

import (
	"bytes"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/observe/logx"
)

// An all-targets-failed chain used to leave no trace of its ending in
// serve.log: each hop logged "… failed (status N); trying next", and then the
// client was answered 502/429 with nothing more. The request-log terminal row
// and the stats counter held the only record — a status scan of serve.log read
// 0×502 on 2026-12-07 while 277 requests had been answered 502. The chain now
// closes with one line, the way a chain the caller abandons closes with
// "failover abandoned after N failed hop(s)".

// closingLines returns the serve.log lines that close an all-targets-failed
// chain.
func closingLines(logs *bytes.Buffer) []string {
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, "all targets failed — ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestServeAllTargetsFailedClosesTheChainInServeLog: hard failures end the
// chain at the end of the first pass. The line's hop count is the number of
// hop lines above it — the terminal request-log row's attempt index.
func TestServeAllTargetsFailedClosesTheChainInServeLog(t *testing.T) {
	first := newFakeUpstream(t, r6DecisionsStatusResponder(http.StatusServiceUnavailable, `{"error":"unavailable"}`))
	second := newFakeUpstream(t, r6DecisionsStatusResponder(http.StatusServiceUnavailable, `{"error":"unavailable"}`))
	logs := r6CaptureLogs(t)
	// An operator filtering serve.log at warn — where the hop lines already
	// live — must see how the chain ended too.
	logx.SetLevel("warn")
	h, rows := newTerminalLogHarness(t)
	cfg := terminalRowConfig(
		map[string]Provider{
			"first":  {OpenAIBaseURL: first.srv.URL, Provider: "test-static"},
			"second": {OpenAIBaseURL: second.srv.URL, Provider: "test-static"},
		},
		RouteTarget{Provider: "first", Model: "x"},
		RouteTarget{Provider: "second", Model: "y"},
	)
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	const want = "[proto=openai model=m] all targets failed — 2 hop(s) tried across 1 pass(es); answering 502 to the client"
	if got := closingLines(logs); len(got) != 1 || got[0] != want {
		t.Errorf("closing lines = %q, want exactly one %q;\nserve.log:\n%s", got, want, logs.String())
	}
	if hops := strings.Count(logs.String(), "; trying next"); hops != 2 {
		t.Errorf("hop lines = %d, want 2 — the closing line must account for every hop line of the chain", hops)
	}
	legs, terminal := splitTerminalRows(t, rows())
	if terminal == nil || terminal.Attempt != 2 || len(legs) != 2 {
		t.Errorf("rows = %d legs, terminal attempt %v — want 2 legs and the terminal row at attempt 2, the closing line's hop count", len(legs), terminal)
	}
}

// TestServeFailedPassesAddUpInTheClosingLine: a chain that waits out the
// cooldown and fails again closes once, counting the hops and passes of the
// whole request — one hop per pass, three passes. The harness has no request
// log here: the line is serve.log's own record and must not ride on that log
// being enabled.
func TestServeFailedPassesAddUpInTheClosingLine(t *testing.T) {
	up := newFakeUpstream(t, r6DecisionsStatusResponder(http.StatusTooManyRequests, `{"error":"rate limited"}`))
	logs := r6CaptureLogs(t)
	h := newHarness()
	// All cooling, recovering inside the retry wait (a decision-relative
	// horizon, see fakeRouteState.earliestIn): every pass ends in a real
	// cooldown wait until the round budget is spent.
	h.state.allDown, h.state.allRateLimited, h.state.earliestIn = true, true, 25*time.Millisecond
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "2s"},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (rate-limit class only)", w.Code)
	}
	if up.hits() != 3 {
		t.Fatalf("upstream hits = %d, want 3 (one per pass)", up.hits())
	}
	const want = "[proto=openai model=m] all targets failed — 3 hop(s) tried across 3 pass(es); answering 429 to the client"
	if got := closingLines(logs); len(got) != 1 || got[0] != want {
		t.Errorf("closing lines = %q, want exactly one %q;\nserve.log:\n%s", got, want, logs.String())
	}
}

// TestServeAllTargetsSkippedClosesTheChainInServeLog: a pass whose every hop
// is denied before dispatch opens a hop line ("skipped (…); trying next"), so
// the ending is closed the same way — and the answer is the 429 the pure
// rate-limit class earns. The pass that opens the wait writes the line and the
// row; each pass after a park that freed nothing finds the account as
// saturated as before and writes neither (forward_slot_budget_test.go). The
// scheduler of this harness is a passthrough, so the saturated target reaches
// the executor's gate; with the production scheduler it is dropped from the
// chain and nothing is attempted at all (internal/app
// TestForward_SaturatedRouteExhaustionClosesTheChainInServeLogE2E:
// "0 hop(s) tried across 3 pass(es)").
func TestServeAllTargetsSkippedClosesTheChainInServeLog(t *testing.T) {
	up := newFakeUpstream(t, openaiOKResponder("never reached"))
	logs := r6CaptureLogs(t)
	h := newHarness()
	allSaturated(h)
	clock := newSlotClock()
	h.svc.Now = clock.Now
	var waits []time.Duration
	h.state.waitSlot = func(max time.Duration) (bool, bool) {
		waits = append(waits, max)
		clock.Advance(max) // the park runs its full course and no slot frees
		return false, false
	}
	h.gate.RecordConcurrencyLimit("up", RateLimitDecision{ConcurrencyLimit: 1, ConcurrencyInflight: 1})
	held, _ := h.gate.TakeInflight("up") // the account's only slot stays taken
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "3s"},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	h.gate.ReleaseInflight(held, 0)

	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d Retry-After %q, want 429 with a Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
	if up.hits() != 0 {
		t.Fatalf("upstream hits = %d, want 0 (a saturated target is never contacted)", up.hits())
	}
	const skipLine = "[proto=openai model=m] target 0 (up/real-model) skipped (concurrency saturated); trying next"
	if got := strings.Count(logs.String(), skipLine); got != 1 {
		t.Errorf("skip lines = %d, want 1 (the pass that opened the wait);\nserve.log:\n%s", got, logs.String())
	}
	// Two parks of retry_wait spend the 2×retry_wait budget; the request then
	// ends as the spent rounds used to end it.
	if want := []time.Duration{3 * time.Second, 3 * time.Second}; !reflect.DeepEqual(waits, want) {
		t.Errorf("slot waits = %v, want %v", waits, want)
	}
	const want = "[proto=openai model=m] all targets failed — 1 hop(s) tried across 3 pass(es); answering 429 to the client"
	if got := closingLines(logs); len(got) != 1 || got[0] != want {
		t.Errorf("closing lines = %q, want exactly one %q;\nserve.log:\n%s", got, want, logs.String())
	}
}
