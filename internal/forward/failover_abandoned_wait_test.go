package forward

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// cancelOnCooldownRead wraps the harness state so that the first
// CooldownState read — which forward performs right after a failed pass,
// before it decides whether to wait — ends the caller's context. By then the
// legs of that pass are written and the wait has not begun, so the wait aborts
// on entry with no timing dependency.
type cancelOnCooldownRead struct {
	*fakeRouteState
	onRead func()
	once   sync.Once
}

func (s *cancelOnCooldownRead) EvaluateWaitState(targets []RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) WaitState {
	s.once.Do(s.onRead)
	return s.fakeRouteState.EvaluateWaitState(targets, tried, now, quotaMaxAge)
}

// TestServeClientGoneDuringCooldownWaitAfterFailedPassLogsAbandonedChain: the
// cooldown wait is the other place a chain with written legs ends on the
// caller's context. Every target failed (each leg logged "…; trying next"),
// forward decides to wait for the cooldown, and the client gives up during
// the wait: 499, no terminal row — and the same closing line the in-flight
// case gets, so the chain does not end at "trying next" either.
func TestServeClientGoneDuringCooldownWaitAfterFailedPassLogsAbandonedChain(t *testing.T) {
	up := newFakeUpstream(t, r6DecisionsStatusResponder(http.StatusTooManyRequests, `{"error":"rate limited"}`))
	logs := r6CaptureLogs(t)
	h := newHarness()
	base := newFakeRouteState(1)
	base.allDown, base.allRateLimited, base.earliestIn = true, true, time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := &cancelOnCooldownRead{fakeRouteState: base, onRead: cancel}
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "1h"},
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(openaiChatBody())).WithContext(ctx)
	Serve(h.svc, state, h.snapshot(cfg), "openai", httptest.NewRecorder(), r, "req-gone")

	if ends := h.endEvents("req-gone"); len(ends) != 1 || ends[0].Status != statusClientGone {
		t.Fatalf("end events = %+v, want one 499 (client closed)", ends)
	}
	if up.hits() != 1 {
		t.Fatalf("upstream hits = %d, want 1 (the failed pass only; nothing retried after the client left)", up.hits())
	}
	want := "[proto=openai model=m] failover abandoned after 1 failed hop(s): the client disconnected before the next attempt answered — the last leg stays as an unanswered request's row"
	if got := abandonedChainLines(logs); len(got) != 1 || got[0] != want {
		t.Errorf("abandoned-chain log = %q, want exactly one line %q", got, want)
	}
}

// TestServeClientGoneDuringInflightWaitAfterFailedPassLogsAbandonedChain: the
// concurrency-slot wait is the third place a chain with written legs ends on
// the caller's context — every target skipped as saturated (each leg logged
// "skipped (concurrency saturated); trying next"), forward parks for a slot,
// the client leaves. Same closing line.
func TestServeClientGoneDuringInflightWaitAfterFailedPassLogsAbandonedChain(t *testing.T) {
	up := newFakeUpstream(t, r6DecisionsStatusResponder(http.StatusTooManyRequests, `{"error":"rate limited"}`))
	logs := r6CaptureLogs(t)
	h := newHarness()
	allSaturated(h)
	h.state.waitSlot = func(time.Duration) (bool, bool) { return false, true }
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "3s"},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if ends := h.endEvents("req-test"); len(ends) != 1 || ends[0].Status != statusClientGone {
		t.Fatalf("end events = %+v, want one 499 (client closed)", ends)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("body = %q, want nothing written to a client that left", w.Body.String())
	}
	want := "[proto=openai model=m] failover abandoned after 1 failed hop(s): the client disconnected before the next attempt answered — the last leg stays as an unanswered request's row"
	if got := abandonedChainLines(logs); len(got) != 1 || got[0] != want {
		t.Errorf("abandoned-chain log = %q, want exactly one line %q", got, want)
	}
}
