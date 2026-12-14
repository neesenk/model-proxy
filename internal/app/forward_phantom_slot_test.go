package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	"model-proxy/internal/testsyn"
)

// The 2026-12-14 17:49:50 burst (4 terminal 502s, 11 chains their clients
// abandoned, 14 upstream "concurrency reached" 429s in 600 ms): aqp dropped
// ~30 in-flight requests at once, they failed over to two step-plan accounts
// at their learned caps, and the requests parked for a slot. The clients —
// already ~178 s into their requests — walked away one after another, and
// each walk-away freed a slot the LEDGER handed on at once: the upstream went
// on running the abandoned request and kept counting it, so the request woken
// into the freed slot was answered "concurrency reached, current: 13, limit:
// 12". That 429 cooled nothing down and left the slot "free" again, so every
// parked request took the same refusal in turn (~70 ms apart), and each cost
// one of the request's two retry rounds: two rounds later, "all targets
// failed" — 502 to the client while both accounts were serving 200s.

// TestForward_ConcurrencyRefusalUnderLearnedCapWaitsForTheUpstream: a 429 that
// refuses a request the learned cap had room for is the upstream saying it is
// fuller than the ledger knows. The request is not answered with it — it waits,
// and is served once the upstream really has a slot.
func TestForward_ConcurrencyRefusalUnderLearnedCapWaitsForTheUpstream(t *testing.T) {
	logs := captureServeLog(t)
	abandonedArrived, phantomGone := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	endGeneration := func() { once.Do(func() { close(phantomGone) }) }
	a := newHitFakeUpstream(t, func(hit int, w http.ResponseWriter, r *http.Request) {
		if hit == 1 {
			// The abandoned request: the upstream finishes generating on its
			// own schedule, whatever the proxy does with its connection.
			abandonedArrived <- struct{}{}
			<-phantomGone
			return
		}
		select {
		case <-phantomGone:
			staticResponder(http.StatusOK, `{"ok":"real-slot"}`)(w, r)
		default:
			// Full past the stated limit while the abandoned request counts.
			staticResponder(http.StatusTooManyRequests, `{"error":{"message":"concurrency reached, current: 2, limit: 1","type":"rate_limited"}}`)(w, r)
		}
	})
	// Registered after the upstream's own cleanup so LIFO ends the generation first.
	t.Cleanup(endGeneration)
	proxy, _, _ := newReqLogProxy(t, &configdomain.Config{
		Providers:  map[string]configdomain.Provider{"a": {OpenAIBaseURL: a.srv.URL, Provider: testProviderID}},
		Routes:     map[string][]configdomain.RouteTarget{"m1": {{Provider: "a", Model: "m1"}}},
		Scheduling: configdomain.Scheduling{RetryWait: "2s"},
	})
	proxy.providers["a"] = dialectProv("a", provider.StepPlanErrorTranslator{})
	proxy.runtimeState.NoteConcurrencyLimit("a", 1, 0, proxy.runtimeState.Generation())
	server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(server.Close)
	url := server.URL + "/v1/chat/completions"

	// One request takes the account's only slot; its client walks away before
	// the upstream answered, and the ledger hands the slot back at once.
	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan struct{})
	go func() {
		defer close(abandoned)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(concurrencyChatBody))
		if err != nil {
			t.Errorf("build abandoned request: %v", err)
			return
		}
		req.Header.Set("x-mp-sticky", "off")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-abandonedArrived
	cancel()
	<-abandoned
	testsyn.WaitUntil(t, "the ledger to release the abandoned request's slot", func() bool {
		return proxy.runtimeState.Concurrency("a").Inflight == 0
	})

	answer := make(chan reqAnswer, 1)
	go func() {
		status, body, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("postUnstuckErr: %v", err)
		}
		answer <- reqAnswer{status: status, body: body}
	}()
	// The ledger's free slot is refused: upstream, the abandoned request still
	// occupies it.
	testsyn.WaitUntil(t, "the upstream to refuse the request woken into the freed slot", func() bool {
		return a.hits() >= 2
	})
	// …and the request is still waiting, not answered. The upstream finishes
	// the abandoned generation; the next dispatch is the one the cap admits.
	select {
	case got := <-answer:
		t.Fatalf("request answered %d %s while the upstream still counted the abandoned request; want it to wait for capacity\nserve.log:\n%s", got.status, got.body, logs.text())
	default:
	}
	endGeneration()
	select {
	case got := <-answer:
		if got.status != http.StatusOK || !strings.Contains(got.body, "real-slot") {
			t.Fatalf("request = %d %s, want the account's 200 once the upstream had a slot\nserve.log:\n%s", got.status, got.body, logs.text())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("request still unanswered 10s after the upstream freed the slot\nserve.log:\n%s", logs.text())
	}
	if a.hits() != 3 {
		t.Errorf("upstream a hits = %d, want 3 (the abandoned request, one refusal, the admitted dispatch)", a.hits())
	}
	if strings.Contains(logs.text(), "all targets failed") {
		t.Errorf("a request that only met capacity refusals must not end as all-targets-failed:\n%s", logs.text())
	}
	if !strings.Contains(logs.text(), "dispatch held") {
		t.Errorf("serve.log does not name the hold the refusal put on the account:\n%s", logs.text())
	}
	// The admitted request's slot goes back when its Execute returns, which
	// can be after the client has read the whole answer.
	testsyn.WaitUntil(t, "the ledger to release the admitted request's slot", func() bool {
		return proxy.runtimeState.Concurrency("a").Inflight == 0
	})
	if cap := proxy.runtimeState.Concurrency("a"); cap != (runtimestate.ConcurrencyStatus{Cap: 1, Stated: true}) {
		t.Errorf("concurrency of a = %+v, want the stated cap of 1 kept and no in-flight request", cap)
	}
}

// TestForward_CapacityRefusalsKeepWaitingUntilTheSlotBudget: with the upstream
// slot never freed, the request waits out its whole slot budget (2×retry_wait)
// — refusals and the empty passes the account's hold produces between them
// cost no retry round — probing less and less often, and only then is
// answered, with the refusal's own class. The production scheduler leaves a
// held account out of the chain, so every refusal is followed by a pass that
// tries nothing; that pass must not spend a round either.
func TestForward_CapacityRefusalsKeepWaitingUntilTheSlotBudget(t *testing.T) {
	logs := captureServeLog(t)
	abandonedArrived, quit := make(chan struct{}, 1), make(chan struct{})
	a := newHitFakeUpstream(t, func(hit int, w http.ResponseWriter, r *http.Request) {
		if hit == 1 {
			abandonedArrived <- struct{}{}
			<-quit // the abandoned generation outlasts the test
			return
		}
		staticResponder(http.StatusTooManyRequests, `{"error":{"message":"concurrency reached, current: 2, limit: 1","type":"rate_limited"}}`)(w, r)
	})
	t.Cleanup(func() { close(quit) }) // before the upstream's own cleanup (LIFO)
	proxy, _, _ := newReqLogProxy(t, &configdomain.Config{
		Providers:  map[string]configdomain.Provider{"a": {OpenAIBaseURL: a.srv.URL, Provider: testProviderID}},
		Routes:     map[string][]configdomain.RouteTarget{"m1": {{Provider: "a", Model: "m1"}}},
		Scheduling: configdomain.Scheduling{RetryWait: "200ms"},
	})
	proxy.providers["a"] = dialectProv("a", provider.StepPlanErrorTranslator{})
	proxy.runtimeState.NoteConcurrencyLimit("a", 1, 0, proxy.runtimeState.Generation())
	server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(server.Close)
	url := server.URL + "/v1/chat/completions"

	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan struct{})
	go func() {
		defer close(abandoned)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(concurrencyChatBody))
		if err != nil {
			t.Errorf("build abandoned request: %v", err)
			return
		}
		req.Header.Set("x-mp-sticky", "off")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-abandonedArrived
	cancel()
	<-abandoned
	testsyn.WaitUntil(t, "the ledger to release the abandoned request's slot", func() bool {
		return proxy.runtimeState.Concurrency("a").Inflight == 0
	})

	status, _, header := postUnstuck(t, url, concurrencyChatBody)
	if status != http.StatusTooManyRequests || header.Get("Retry-After") == "" {
		t.Fatalf("request = %d Retry-After %q, want 429 with a Retry-After once the slot budget is spent\nserve.log:\n%s", status, header.Get("Retry-After"), logs.text())
	}
	// retry_wait 200ms: holds of 5ms, 10ms, 20ms, then 40ms (the ceiling)
	// inside the 400ms budget — at least six refusals in all, where two cost
	// the request its last round before.
	if hits := a.hits(); hits < 3+6 {
		t.Errorf("upstream a hits = %d, want at least 9 (the abandoned request and six refusals across the budget)", hits)
	}
	for _, held := range []string{"dispatch held 5ms", "dispatch held 10ms", "dispatch held 20ms", "dispatch held 40ms"} {
		if !strings.Contains(logs.text(), held) {
			t.Errorf("serve.log has no %q: the hold must double while the refusals continue\n%s", held, logs.text())
		}
	}
	if got := terminalLines(logs.text()); len(got) != 1 || !strings.HasSuffix(got[0], "answering 429 to the client") {
		t.Errorf("closing lines = %q, want exactly one 429 closing line\nserve.log:\n%s", got, logs.text())
	}
}
