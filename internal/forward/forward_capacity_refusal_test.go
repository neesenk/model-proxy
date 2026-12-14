package forward

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"model-proxy/internal/observe/requestlog"
)

// The 2026-12-14 17:49:50 burst (4 terminal 502s in 1.1 s beside two accounts
// serving 200s): every upstream "concurrency reached" refusal of a request the
// learned cap had room for was accounted as a failed round, and two of those
// ended a request as "all targets failed". A concurrency refusal is capacity,
// not failure — the same class as the gate's "concurrency saturated" skip,
// which never spent a round — so it costs the request no retry round; the
// wait it opens is bounded by the slot budget alone (2×retry_wait from the
// first one).

// capacityRefusal is route "m" on one two-slot account with another request
// running on it: the test's request is dispatched under the stated cap, and
// the account's markerless 429 — with company in flight — reads as a
// concurrency refusal. After every pass the wait layer sees the account as
// down with a horizon, which is what the runtime ledger's hold on a refused
// account looks like.
type capacityRefusal struct {
	h     *harness
	rows  func() []requestlog.Record
	logs  *bytes.Buffer
	gate  *fakeHealthGate
	held  InflightSlot
	busy  *fakeUpstream
	cfg   *Config
	clock *slotClock
}

// newCapacityRefusal builds the route on the given account behaviour; spend
// makes every look at the budget clock a second of the 2×retry_wait budget.
func newCapacityRefusal(t *testing.T, spend bool, respond http.HandlerFunc) *capacityRefusal {
	t.Helper()
	h, rows := newTerminalLogHarness(t)
	r := &capacityRefusal{h: h, rows: rows, logs: r6CaptureLogs(t), gate: newFakeHealthGate(), clock: newSlotClock()}
	h.svc.NewState = func(Snapshot, Runtime) State { return r.gate }
	if spend {
		h.svc.Now = func() time.Time {
			r.clock.Advance(time.Second)
			return r.clock.Now()
		}
	} else {
		h.svc.Now = r.clock.Now
	}
	r.busy = newFakeUpstream(t, respond)
	r.cfg = &Config{
		Providers:  map[string]Provider{"busy": {OpenAIBaseURL: r.busy.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "busy", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "3s"},
	}
	r.gate.RecordConcurrencyLimit("busy", RateLimitDecision{ConcurrencyLimit: 2})
	r.held, _ = r.gate.TakeInflight("busy") // another request keeps running on the account
	h.state.allDown = true
	h.state.earliestIn = time.Millisecond
	return r
}

func (r *capacityRefusal) serve() *httptest.ResponseRecorder {
	return r.h.serve(r.h.snapshot(r.cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
}

func (r *capacityRefusal) count(line string) int { return strings.Count(r.logs.String(), line) }

// refusing answers the account's concurrency 429 for the first `refusals`
// requests, then falls through to admit.
func refusing(refusals int, admit http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	seen := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen++
		refuse := seen <= refusals
		mu.Unlock()
		if refuse {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"too many requests"}}`))
			return
		}
		admit(w, r)
	}
}

// TestServeConcurrencyRefusalsSpendNoRetryRound: three refusals in a row and
// the account still has not failed — the fourth dispatch is admitted, and the
// request is served. Before the fix the second refusal was the request's last
// round: answered 429 while the account was about to admit it.
func TestServeConcurrencyRefusalsSpendNoRetryRound(t *testing.T) {
	r := newCapacityRefusal(t, false, refusing(3, openaiOKResponder("admitted")))

	w := r.serve()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "admitted") {
		t.Fatalf("status = %d body = %s, want the account's 200 on the dispatch after three refusals\nserve.log:\n%s", w.Code, w.Body.String(), r.logs.String())
	}
	if r.busy.hits() != 4 {
		t.Errorf("upstream hits = %d, want 4 (three refusals, the admitted dispatch)", r.busy.hits())
	}
	// Every refusal is on record — a leg row and its "trying next" line — and
	// none of them closed the chain.
	legs, terminal := splitTerminalRows(t, r.rows())
	if len(legs) != 3 {
		t.Errorf("legs = %+v, want the three refusals", legs)
	}
	for _, leg := range legs {
		if leg.Provider != "busy" || leg.Status != http.StatusTooManyRequests {
			t.Errorf("leg = %+v, want the account's 429", leg)
		}
	}
	// (The harness's fake effects write no row for a committed response, so
	// the three legs are the whole record here.)
	if terminal != nil {
		t.Errorf("terminal row = %+v, want none: the request was served, not answered by the proxy", terminal)
	}
	if got := r.count("failed (status 429); trying next"); got != 3 {
		t.Errorf("'failed (status 429); trying next' lines = %d, want 3", got)
	}
	if got := r.count("all targets failed"); got != 0 {
		t.Errorf("'all targets failed' lines = %d, want 0: capacity refusals are not a failed chain\nserve.log:\n%s", got, r.logs.String())
	}
}

// TestServeCapacityRefusalsAreBoundedByTheSlotBudget: an account that keeps
// refusing does not keep the request forever. The refusals spend no retry
// round, so what ends the request is the slot budget — 2×retry_wait from the
// first wait — and the answer is the refusal's own class, 429.
func TestServeCapacityRefusalsAreBoundedByTheSlotBudget(t *testing.T) {
	r := newCapacityRefusal(t, true, refusing(1<<30, openaiOKResponder("never")))

	w := r.serve()
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d Retry-After %q, want 429 with a Retry-After\nserve.log:\n%s", w.Code, w.Header().Get("Retry-After"), r.logs.String())
	}
	// Seven passes: the first and one per second of the 6s budget, each a
	// dispatched refusal.
	const closing = "[proto=openai model=m] all targets failed — 7 hop(s) tried across 7 pass(es); answering 429 to the client"
	if got := closingLines(r.logs); len(got) != 1 || got[0] != closing {
		t.Errorf("closing lines = %q, want exactly one %q;\nserve.log:\n%s", got, closing, r.logs.String())
	}
	if r.busy.hits() != 7 {
		t.Errorf("upstream hits = %d, want 7 (one refusal per pass)", r.busy.hits())
	}
	legs, terminal := splitTerminalRows(t, r.rows())
	if len(legs) != 7 || terminal == nil || terminal.Status != http.StatusTooManyRequests || terminal.Attempt != 7 {
		t.Errorf("rows = %d legs, terminal %+v; want seven refusal legs and the 429 as attempt 7", len(legs), terminal)
	}
}
