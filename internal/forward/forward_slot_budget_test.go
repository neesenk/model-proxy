package forward

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/targetexec"
)

// The 2026-12-09 19:08 burst (13 terminal 502s, each within 1–2 s of its first
// failed hop): the head failed, the only sibling was at its concurrency limit,
// and every pass ran the head again — three passes, the head tried three
// times, the sibling refused by the gate two or three times. A wake that lost
// the race for the slot still spent one of the request's two retry rounds. A
// slot wait is bounded by time now — 2×retry_wait from the first park, what
// the two rounds could wait before — and the pass after a wait goes for the
// slot, not back through the head: a lost race costs the request nothing but
// the time it parked.

// slotClock is the slot-wait budget's clock (Services.Now): a park advances it
// by the time the request spent parked, so budgets are spent in virtual time.
type slotClock struct {
	mu sync.Mutex
	t  time.Time
}

func newSlotClock() *slotClock { return &slotClock{t: time.Now()} }

func (c *slotClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *slotClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// slotRace is route "m" — head (always 503) then busy (busyAnswer) — on a
// harness with the request log and serve.log captured. busy is a one-slot
// account whose slot is taken when the first pass runs.
type slotRace struct {
	h     *harness
	rows  func() []requestlog.Record
	logs  *bytes.Buffer
	clock *slotClock
	gate  *fakeHealthGate
	head  *fakeUpstream
	busy  *fakeUpstream
	cfg   *Config
	held  targetexec.InflightSlot
	// waits is every bound the pipeline parked with, in order.
	waits []time.Duration
}

func newSlotRace(t *testing.T, busyAnswer http.HandlerFunc) *slotRace {
	t.Helper()
	h, rows := newTerminalLogHarness(t)
	r := &slotRace{h: h, rows: rows, logs: r6CaptureLogs(t), clock: newSlotClock(), gate: newFakeHealthGate()}
	h.svc.Now = r.clock.Now
	h.svc.NewHealthGate = func(Snapshot) targetexec.HealthGate { return r.gate }
	r.head = newFakeUpstream(t, unavailable)
	r.busy = newFakeUpstream(t, busyAnswer)
	r.cfg = &Config{
		Providers: map[string]Provider{
			"head": {OpenAIBaseURL: r.head.srv.URL, Provider: "test-static"},
			"busy": {OpenAIBaseURL: r.busy.srv.URL, Provider: "test-static"},
		},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "head", Model: "real-model"}, {Provider: "busy", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "3s"},
	}
	r.gate.RecordConcurrencyLimit("busy", 1, 0, 1) // a one-slot sibling
	r.held, _ = r.gate.TakeInflight("busy")        // whose slot is taken
	h.saturate("busy")
	h.state.freeProviders = map[string]bool{"head": true} // the failed head is not what the wait is for
	return r
}

// park is one park: a second passes and the sibling's running request
// completes. lose hands the freed slot to a competing request before this one
// gets to it — the lost race of every slot wait with a queue behind it.
func (r *slotRace) park(lose bool) (bool, bool) {
	r.clock.Advance(time.Second)
	r.gate.ReleaseInflight(r.held, targetexec.InflightNoVerdict)
	if lose {
		r.held, _ = r.gate.TakeInflight("busy")
	}
	return true, false
}

func (r *slotRace) serve() *httptest.ResponseRecorder {
	return r.h.serve(r.h.snapshot(r.cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
}

func (r *slotRace) count(line string) int { return strings.Count(r.logs.String(), line) }

// scheduleLikeProduction drops busy from the chain whenever the gate has it
// saturated — what the runtime scheduler does with an account at its limit.
// A pass that finds the slot gone again then has an empty chain.
func (r *slotRace) scheduleLikeProduction() {
	r.h.svc.Schedule = droppingSchedule(func(t RouteTarget) bool {
		if t.Provider != "busy" {
			return false
		}
		r.gate.mu.Lock()
		defer r.gate.mu.Unlock()
		return r.gate.inflight["busy"] >= r.gate.concurrencyCap["busy"]
	})
}

// triedAfterFirstPark lists the tried set of every HasRecoveredUntried query
// made once the request had parked once: one per pass after a park.
func (r *slotRace) triedAfterFirstPark() []map[string]bool {
	s := r.h.state
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if len(s.triedQueries) < 2 {
		return nil
	}
	return s.triedQueries[1:]
}

// TestServeLostSlotRacesKeepTheRequestWaiting: four wakes in a row are lost,
// the fifth frees the slot for this request. It is served by the sibling —
// not answered 502 after two losses — and the losses cost it no retry round,
// no request-log row and no serve.log line. The scheduler is the production
// shape: a slot taken again is dropped from the chain, so each lost pass has
// an empty chain.
func TestServeLostSlotRacesKeepTheRequestWaiting(t *testing.T) {
	const lost = 4
	r := newSlotRace(t, openaiOKResponder("after-slot"))
	r.scheduleLikeProduction()
	r.h.state.waitSlot = func(max time.Duration) (bool, bool) {
		r.waits = append(r.waits, max)
		return r.park(len(r.waits) <= lost)
	}

	w := r.serve()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "after-slot") {
		t.Fatalf("status = %d body = %s, want the sibling's 200 after the lost races\nserve.log:\n%s", w.Code, w.Body.String(), r.logs.String())
	}
	// Four parks of retry_wait, then one bounded by the 2s the budget has left.
	want := []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second, 3 * time.Second, 2 * time.Second}
	if !reflect.DeepEqual(r.waits, want) {
		t.Errorf("slot waits = %v, want %v", r.waits, want)
	}
	// The pass after a slot wait goes for the slot. It does not run back
	// through the head that failed a moment ago — and tells the wait layer so.
	if r.head.hits() != 1 || r.busy.hits() != 1 {
		t.Errorf("hits head/busy = %d/%d, want 1/1", r.head.hits(), r.busy.hits())
	}
	queries := r.triedAfterFirstPark()
	if len(queries) != lost {
		t.Fatalf("wait-layer queries after the first park = %d, want one per lost race (%d)", len(queries), lost)
	}
	for i, tried := range queries {
		if !tried["head"] {
			t.Errorf("query %d after a park hands the wait layer tried=%v: the head must read as tried, or the layer answers 'recovered, untried' and the full pass re-runs for it", i+1, tried)
		}
	}
	// (The harness's fake effects write no row for a committed response, so
	// the legs are the whole record here.)
	legs, _ := splitTerminalRows(t, r.rows())
	if len(legs) != 1 || legs[0].Provider != "head" || legs[0].Status != http.StatusServiceUnavailable {
		t.Errorf("legs = %+v, want the head's 503 alone: the lost races wrote nothing", legs)
	}
	if got := r.count("waiting up to 3s for a slot"); got != 1 {
		t.Errorf("'waiting up to 3s for a slot' lines = %d, want 1: a re-park is not news", got)
	}
	if got := r.count("skipped (concurrency saturated); trying next"); got != 0 {
		t.Errorf("'skipped (concurrency saturated)' lines = %d, want 0", got)
	}
}

// TestServeSlotWaitBudgetEndsLikeTheRounds: a slot that never falls to this
// request ends in the same answer the round budget used to give — once the
// time budget is spent. Each park is bounded by retry_wait and by what remains
// of the budget.
func TestServeSlotWaitBudgetEndsLikeTheRounds(t *testing.T) {
	r := newSlotRace(t, openaiOKResponder("after-slot"))
	r.h.state.waitSlot = func(max time.Duration) (bool, bool) {
		r.waits = append(r.waits, max)
		return r.park(true)
	}

	w := r.serve()
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: the head's hard failure stays the terminal class\nserve.log:\n%s", w.Code, r.logs.String())
	}
	// 2×retry_wait = 6s, spent one second per park: four parks of 3s, then
	// only what is left.
	want := []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second, 3 * time.Second, 2 * time.Second, time.Second}
	if !reflect.DeepEqual(r.waits, want) {
		t.Errorf("slot waits = %v, want %v", r.waits, want)
	}
	// Seven passes (the first and one per lost race), two hops: the lost races
	// tried nothing.
	const closing = "[proto=openai model=m] all targets failed — 2 hop(s) tried across 7 pass(es); answering 502 to the client"
	if !strings.Contains(r.logs.String(), closing) {
		t.Errorf("serve.log has no closing line %q:\n%s", closing, r.logs.String())
	}
	legs, terminal := splitTerminalRows(t, r.rows())
	if len(legs) != 2 {
		t.Errorf("legs = %+v, want 2: the lost races wrote nothing", legs)
	}
	if terminal == nil || terminal.Status != http.StatusBadGateway || terminal.Attempt != 2 {
		t.Errorf("terminal row = %+v, want the 502 as attempt 2", terminal)
	}
	if r.head.hits() != 1 || r.busy.hits() != 0 {
		t.Errorf("hits head/busy = %d/%d, want 1/0", r.head.hits(), r.busy.hits())
	}
	if got := r.count("waiting up to 3s for a slot"); got != 1 {
		t.Errorf("'waiting up to 3s for a slot' lines = %d, want 1", got)
	}
}

// TestServeAllSaturatedSlotBudgetEndsIn429: the all-saturated route keeps its
// 429 + Retry-After: 1 — after the budget, not after two lost races.
func TestServeAllSaturatedSlotBudgetEndsIn429(t *testing.T) {
	h, rows := newTerminalLogHarness(t)
	logs := r6CaptureLogs(t)
	clock := newSlotClock()
	h.svc.Now = clock.Now
	up := newFakeUpstream(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) })
	gate := newFakeHealthGate()
	h.svc.NewHealthGate = func(Snapshot) targetexec.HealthGate { return gate }
	gate.RecordConcurrencyLimit("up", 1, 0, 1)
	held, _ := gate.TakeInflight("up")
	allSaturated(h)
	var waits []time.Duration
	h.state.waitSlot = func(max time.Duration) (bool, bool) {
		waits = append(waits, max)
		clock.Advance(time.Second)
		gate.ReleaseInflight(held, targetexec.InflightNoVerdict)
		held, _ = gate.TakeInflight("up") // a competitor takes the freed slot every time
		return true, false
	}
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "3s"},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("status = %d retry-after = %q, want 429 / 1\nserve.log:\n%s", w.Code, w.Header().Get("Retry-After"), logs.String())
	}
	if len(waits) != 6 {
		t.Errorf("slot waits = %v, want six parks that spend the 6s budget", waits)
	}
	if up.hits() != 0 {
		t.Errorf("upstream hits = %d, want 0: the account was never dispatched to", up.hits())
	}
	const closing = "[proto=openai model=m] all targets failed — 1 hop(s) tried across 7 pass(es); answering 429 to the client"
	if !strings.Contains(logs.String(), closing) {
		t.Errorf("serve.log has no closing line %q:\n%s", closing, logs.String())
	}
	legs, terminal := splitTerminalRows(t, rows())
	if len(legs) != 1 || terminal == nil || terminal.Status != http.StatusTooManyRequests || terminal.Attempt != 1 {
		t.Errorf("rows = legs %+v terminal %+v, want the one refusal that opened the wait and the 429 as attempt 1", legs, terminal)
	}
}

// TestServeFailedSlotRoundStillSpendsARetryRound: the bound that is left
// alone. Winning the slot and failing on it is a real round — two of those end
// the request as before, a lost race in between notwithstanding.
func TestServeFailedSlotRoundStillSpendsARetryRound(t *testing.T) {
	r := newSlotRace(t, unavailable)
	r.h.state.waitSlot = func(time.Duration) (bool, bool) {
		r.waits = append(r.waits, 0)
		switch len(r.waits) {
		case 1, 3: // the sibling's request completes and the slot falls to this request
			return r.park(false)
		default: // woken again, the slot goes to a competitor first
			return r.park(true)
		}
	}

	w := r.serve()
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 after two failed rounds on the sibling\nserve.log:\n%s", w.Code, r.logs.String())
	}
	if r.busy.hits() != 2 || r.head.hits() != 1 {
		t.Errorf("hits busy/head = %d/%d, want 2/1", r.busy.hits(), r.head.hits())
	}
	if len(r.waits) != 3 {
		t.Errorf("slot waits = %d, want three: the second failed round is the last", len(r.waits))
	}
}

// TestServeSlotWaitNonSaturatedSkipSpendsARetryRound: only a saturated skip
// that wrote no evidence is a lost slot race. A post-wait pass that reaches a
// different pre-dispatch gate (model lock / open circuit) writes a leg and a
// request-log row, so it is a real pass and spends a retry round like any other.
func TestServeSlotWaitNonSaturatedSkipSpendsARetryRound(t *testing.T) {
	r := newSlotRace(t, unavailable)
	r.scheduleLikeProduction()
	r.h.state.waitSlot = func(max time.Duration) (bool, bool) {
		r.waits = append(r.waits, max)
		r.clock.Advance(time.Second)
		r.gate.ReleaseInflight(r.held, targetexec.InflightNoVerdict)
		r.gate.mu.Lock()
		r.gate.modelLockedSet["busy/real-model"] = true
		r.gate.mu.Unlock()
		return true, false
	}

	w := r.serve()
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502\nserve.log:\n%s", w.Code, r.logs.String())
	}
	const skip = "skipped (model locked); trying next"
	if got := strings.Count(r.logs.String(), skip); got != 2 {
		t.Fatalf("model-lock skip lines = %d, want 2: the initial pass plus two real skipped retry rounds end the request\nserve.log:\n%s", got, r.logs.String())
	}
	const closing = "[proto=openai model=m] all targets failed — 3 hop(s) tried across 3 pass(es); answering 502 to the client"
	if !strings.Contains(r.logs.String(), closing) {
		t.Fatalf("serve.log has no closing line %q:\n%s", closing, r.logs.String())
	}
}

// TestServeSlotRetryTakesATargetThatBecameAvailable: the pass after a slot
// wait still runs whatever became schedulable meanwhile — only the targets
// that failed before the wait are left out of it.
func TestServeSlotRetryTakesATargetThatBecameAvailable(t *testing.T) {
	h, head, busy, cfg := saturatedSiblingRoute(t)
	logs := r6CaptureLogs(t)
	late := newFakeUpstream(t, openaiOKResponder("late-arrival"))
	cfg.Providers["late"] = Provider{OpenAIBaseURL: late.srv.URL, Provider: "test-static"}
	cfg.Routes["m"] = append(cfg.Routes["m"], RouteTarget{Provider: "late", Model: "real-model"})
	available := false
	h.svc.Schedule = droppingSchedule(func(t RouteTarget) bool { return t.Provider == "late" && !available })
	gate := newFakeHealthGate()
	h.svc.NewHealthGate = func(Snapshot) targetexec.HealthGate { return gate }
	gate.RecordConcurrencyLimit("busy", 1, 0, 1)
	held, _ := gate.TakeInflight("busy")
	h.saturate("busy")
	h.state.freeProviders = map[string]bool{"head": true}
	h.state.waitSlot = func(time.Duration) (bool, bool) {
		available = true // a third account recovers while the request is parked
		gate.ReleaseInflight(held, targetexec.InflightNoVerdict)
		held, _ = gate.TakeInflight("busy") // … and the sibling's slot goes to someone else
		return true, false
	}

	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "late-arrival") {
		t.Fatalf("status = %d body = %s, want the account that became available\nserve.log:\n%s", w.Code, w.Body.String(), logs.String())
	}
	if late.hits() != 1 || busy.hits() != 0 || head.hits() != 1 {
		t.Errorf("hits late/busy/head = %d/%d/%d, want 1/0/1", late.hits(), busy.hits(), head.hits())
	}
}
