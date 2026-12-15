package app

import (
	"bytes"
	"context"
	"io"
	"log"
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

// serveLog is a log sink safe to read while request goroutines still write.
type serveLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *serveLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *serveLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureServeLog(t *testing.T) *serveLog {
	t.Helper()
	sink := &serveLog{}
	original := log.Writer()
	log.SetOutput(sink)
	t.Cleanup(func() { log.SetOutput(original) })
	return sink
}

// postUnstuckErr sends one request with the per-request sticky opt-out and
// returns transport/read errors instead of calling t.Fatal, making it safe to
// invoke from child goroutines.
func postUnstuckErr(url, body string) (int, string, http.Header, error) {
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return 0, "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-mp-sticky", "off")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return 0, "", nil, err
	}
	return resp.StatusCode, string(got), resp.Header, nil
}

// postUnstuck sends one request with the per-request sticky opt-out, so every
// request is scheduled from scratch by priority. Must only be called on the
// test goroutine.
func postUnstuck(t *testing.T, url, body string) (int, string, http.Header) {
	t.Helper()
	status, got, header, err := postUnstuckErr(url, body)
	if err != nil {
		t.Fatal(err)
	}
	return status, got, header
}

// concurrencyRoute is a two-provider route — a first by priority, b the
// fallback — served by the given upstreams.
func concurrencyRoute(t *testing.T, a, b *fakeUpstream) (*Proxy, *httptest.Server) {
	t.Helper()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {OpenAIBaseURL: a.srv.URL, Provider: testProviderID},
			"b": {OpenAIBaseURL: b.srv.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{"m1": {
			{Provider: "a", Model: "m1", Priority: 1},
			{Provider: "b", Model: "m1", Priority: 2},
		}},
	}
	proxy, _, _ := newReqLogProxy(t, cfg)
	proxy.providers["a"] = dialectProv("a", provider.StepPlanErrorTranslator{})
	proxy.providers["b"] = &testProv{key: "b"}
	server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(server.Close)
	return proxy, server
}

// holder is a request parked inside upstream a, occupying its only slot
// until released.
type holder struct {
	release chan struct{}
	once    sync.Once
	arrived chan struct{}
}

func newHolder(t *testing.T) *holder {
	h := &holder{release: make(chan struct{}), arrived: make(chan struct{}, 1)}
	t.Cleanup(h.free)
	return h
}

// hold is the upstream behaviour: the holderHit-th request is the holder's
// own — it signals its arrival, then blocks until freed. later serves every
// other request.
func (h *holder) hold(holderHit int, later http.HandlerFunc) func(hit int, w http.ResponseWriter, r *http.Request) {
	return func(hit int, w http.ResponseWriter, r *http.Request) {
		if hit != holderHit {
			later(w, r)
			return
		}
		h.arrived <- struct{}{}
		<-h.release
		staticResponder(http.StatusOK, `{"ok":"holder"}`)(w, r)
	}
}

func (h *holder) free() { h.once.Do(func() { close(h.release) }) }

const concurrencyChatBody = `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`

// TestForward_SaturatedAccountIsSkippedWithoutUpstreamCall: an account whose
// concurrency limit is known is routed around while its slots are full — the
// scheduler never hands it the request, so no upstream round trip is spent
// on a 429. The limit comes from the upstream's own 429, which caps the
// account without benching it for a cooldown.
func TestForward_SaturatedAccountIsSkippedWithoutUpstreamCall(t *testing.T) {
	logs := captureServeLog(t)
	held := newHolder(t)
	defer held.free()
	a := newHitFakeUpstream(t, func(hit int, w http.ResponseWriter, r *http.Request) {
		if hit == 1 {
			staticResponder(http.StatusTooManyRequests, `{"error":{"message":"concurrency reached, current: 2, limit: 1","type":"rate_limited"}}`)(w, r)
			return
		}
		held.hold(2, staticResponder(http.StatusOK, `{"ok":"direct"}`))(hit, w, r)
	})
	b := newFakeUpstream(t, staticResponder(http.StatusOK, `{"ok":"fallback"}`))
	proxy, server := concurrencyRoute(t, a, b)
	url := server.URL + "/v1/chat/completions"

	// The upstream states its limit on a 429: the request fails over and the
	// account is capped at one concurrent request.
	status, got, _ := postUnstuck(t, url, concurrencyChatBody)
	if status != http.StatusOK || !strings.Contains(got, "fallback") {
		t.Fatalf("first request = %d %s, want the fallback's 200", status, got)
	}
	if cap := proxy.runtimeState.Concurrency("a"); cap != (runtimestate.ConcurrencyStatus{Cap: 1, Stated: true}) {
		t.Fatalf("concurrency of a = %+v, want a stated cap of 1", cap)
	}
	if !strings.Contains(logs.text(), "429 states a concurrency limit of 1 — dispatch capped") {
		t.Errorf("serve.log does not name the learned limit:\n%s", logs.text())
	}

	// One request takes the single slot and stays there.
	holderDone := make(chan int, 1)
	go func() {
		status, _, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("holder postUnstuck: %v", err)
		}
		holderDone <- status
	}()
	<-held.arrived

	// The next request goes straight to the sibling: a is never contacted.
	status, got, _ = postUnstuck(t, url, concurrencyChatBody)
	if status != http.StatusOK || !strings.Contains(got, "fallback") {
		t.Fatalf("request beside a saturated account = %d %s, want the fallback's 200", status, got)
	}
	if a.hits() != 2 {
		t.Errorf("upstream a hits = %d, want 2 (the 429 and the holder); a saturated account must not be contacted", a.hits())
	}

	// The slot frees with the holder, and the account takes traffic again.
	held.free()
	if status := <-holderDone; status != http.StatusOK {
		t.Fatalf("holder = %d, want 200", status)
	}
	status, got, _ = postUnstuck(t, url, concurrencyChatBody)
	if status != http.StatusOK || !strings.Contains(got, "direct") {
		t.Fatalf("request after the slot freed = %d %s, want a's 200", status, got)
	}
	// The slot goes back once the response is fully written: the client can
	// read the last byte a moment before the executor's deferred release runs.
	testsyn.WaitUntil(t, "a's slot to be released", func() bool {
		return proxy.runtimeState.Concurrency("a") == (runtimestate.ConcurrencyStatus{Cap: 1, Stated: true})
	})
}

// TestForward_PinDispatchesIntoASaturatedAccount: a pin is a hard choice.
// The pinned account gets the request even at its limit — no redirect, no
// wait — and the request still occupies a slot while it runs.
func TestForward_PinDispatchesIntoASaturatedAccount(t *testing.T) {
	held := newHolder(t)
	defer held.free()
	a := newHitFakeUpstream(t, held.hold(1, staticResponder(http.StatusOK, `{"ok":"pinned"}`)))
	b := newFakeUpstream(t, staticResponder(http.StatusOK, `{"ok":"fallback"}`))
	proxy, server := concurrencyRoute(t, a, b)
	url := server.URL + "/v1/chat/completions"
	proxy.runtimeState.NoteConcurrencyLimit("a", 1, 0, proxy.runtimeState.Generation())
	proxy.runtimeState.SetPin("m1", runtimestate.Pin{Provider: "a"})

	holderDone := make(chan int, 1)
	go func() {
		status, _, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("holder postUnstuck: %v", err)
		}
		holderDone <- status
	}()
	<-held.arrived

	status, got, _ := postUnstuck(t, url, concurrencyChatBody)
	if status != http.StatusOK || !strings.Contains(got, "pinned") {
		t.Fatalf("pinned request into a saturated account = %d %s, want a's own 200", status, got)
	}
	if a.hits() != 2 || b.hits() != 0 {
		t.Errorf("hits a/b = %d/%d, want 2/0 (dispatched into the pin, never redirected)", a.hits(), b.hits())
	}
	held.free()
	if status := <-holderDone; status != http.StatusOK {
		t.Fatalf("holder = %d, want 200", status)
	}
}

// TestForward_AllTargetsSaturatedWaitsForASlot: when every target is at its
// limit the request parks, and the request that frees a slot wakes it — it
// is served, not answered 429.
func TestForward_AllTargetsSaturatedWaitsForASlot(t *testing.T) {
	logs := captureServeLog(t)
	held := newHolder(t)
	defer held.free()
	a := newHitFakeUpstream(t, held.hold(1, staticResponder(http.StatusOK, `{"ok":"after-slot"}`)))
	proxy, _, _ := newReqLogProxy(t, &configdomain.Config{
		Providers:  map[string]configdomain.Provider{"a": {OpenAIBaseURL: a.srv.URL, Provider: testProviderID}},
		Routes:     map[string][]configdomain.RouteTarget{"m1": {{Provider: "a", Model: "m1"}}},
		Scheduling: configdomain.Scheduling{RetryWait: "5s"},
	})
	proxy.providers["a"] = &testProv{key: "a"}
	proxy.runtimeState.NoteConcurrencyLimit("a", 1, 0, proxy.runtimeState.Generation())
	server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(server.Close)
	url := server.URL + "/v1/chat/completions"

	holderDone := make(chan int, 1)
	go func() {
		status, _, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("holder postUnstuck: %v", err)
		}
		holderDone <- status
	}()
	<-held.arrived

	second := make(chan int, 1)
	go func() {
		status, body, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("second postUnstuck: %v", err)
		} else if !strings.Contains(body, "after-slot") {
			status = http.StatusTeapot
		}
		second <- status
	}()
	// The second request is parked once serve.log reports the wait; only then
	// does freeing the holder prove the wake-up.
	testsyn.WaitUntil(t, "the saturated wait to begin", func() bool {
		return strings.Contains(logs.text(), "every target is at its concurrency limit — waiting up to 5s for a slot")
	})
	held.free()

	if status := <-holderDone; status != http.StatusOK {
		t.Fatalf("holder = %d, want 200", status)
	}
	if status := <-second; status != http.StatusOK {
		t.Fatalf("request parked on a saturated route = %d, want 200 after a slot freed", status)
	}
	if a.hits() != 2 {
		t.Errorf("upstream a hits = %d, want 2 (holder, then the woken request)", a.hits())
	}
}

// TestForward_AllTargetsSaturatedAnswers429AfterTheWaits: a slot that never
// frees within the budget ends in 429 with a one-second Retry-After.
func TestForward_AllTargetsSaturatedAnswers429AfterTheWaits(t *testing.T) {
	held := newHolder(t)
	defer held.free()
	a := newHitFakeUpstream(t, held.hold(1, staticResponder(http.StatusOK, `{"ok":"later"}`)))
	proxy, _, _ := newReqLogProxy(t, &configdomain.Config{
		Providers:  map[string]configdomain.Provider{"a": {OpenAIBaseURL: a.srv.URL, Provider: testProviderID}},
		Routes:     map[string][]configdomain.RouteTarget{"m1": {{Provider: "a", Model: "m1"}}},
		Scheduling: configdomain.Scheduling{RetryWait: "20ms"},
	})
	proxy.providers["a"] = dialectProv("a", provider.StepPlanErrorTranslator{})
	proxy.runtimeState.NoteConcurrencyLimit("a", 1, 0, proxy.runtimeState.Generation())
	server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(server.Close)
	url := server.URL + "/v1/chat/completions"

	holderDone := make(chan int, 1)
	go func() {
		status, _, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("holder postUnstuck: %v", err)
		}
		holderDone <- status
	}()
	<-held.arrived

	status, _, header := postUnstuck(t, url, concurrencyChatBody)
	if status != http.StatusTooManyRequests || header.Get("Retry-After") != "1" {
		t.Fatalf("request on a route that stayed saturated = %d Retry-After %q, want 429 with Retry-After 1", status, header.Get("Retry-After"))
	}
	if a.hits() != 1 {
		t.Errorf("upstream a hits = %d, want 1 (only the holder; the parked request was never sent)", a.hits())
	}
	held.free()
	if status := <-holderDone; status != http.StatusOK {
		t.Fatalf("holder = %d, want 200", status)
	}
}

// TestForward_PinnedHopFailureWaitsForASlotLikeAnyOtherRequest: "a pin does
// not wait" is about dispatch — the pinned account is dispatched into even
// while saturated. It is not an exemption from the wait-retry loop: once the
// pinned hop has failed and the account is still saturated, the request
// parks for a slot exactly like any other (the way a pinned route has always
// waited out a cooldown) and is re-dispatched to the pinned account, never
// elsewhere. Only x-mp-force-provider skips the wait.
func TestForward_PinnedHopFailureWaitsForASlotLikeAnyOtherRequest(t *testing.T) {
	logs := captureServeLog(t)
	held := newHolder(t)
	defer held.free()
	a := newHitFakeUpstream(t, func(hit int, w http.ResponseWriter, r *http.Request) {
		switch hit {
		case 1:
			held.hold(hit, staticResponder(http.StatusOK, `{"ok":"holder"}`))(hit, w, r)
		case 2:
			// The pinned hop overshoots the stated limit and the upstream says so.
			staticResponder(http.StatusTooManyRequests, `{"error":{"message":"concurrency reached, current: 2, limit: 1","type":"rate_limited"}}`)(w, r)
		default:
			staticResponder(http.StatusOK, `{"ok":"pinned"}`)(w, r)
		}
	})
	b := newFakeUpstream(t, staticResponder(http.StatusOK, `{"ok":"fallback"}`))
	proxy, server := concurrencyRoute(t, a, b)
	url := server.URL + "/v1/chat/completions"
	proxy.runtimeState.NoteConcurrencyLimit("a", 1, 0, proxy.runtimeState.Generation())
	proxy.runtimeState.SetPin("m1", runtimestate.Pin{Provider: "a"})

	holderDone := make(chan int, 1)
	go func() {
		status, _, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("holder postUnstuck: %v", err)
		}
		holderDone <- status
	}()
	<-held.arrived

	pinned := make(chan int, 1)
	go func() {
		status, _, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("pinned postUnstuck: %v", err)
		}
		pinned <- status
	}()
	// The pinned hop is dispatched at once (into the saturated account), gets
	// the 429, and parks for a slot instead of answering.
	testsyn.WaitUntil(t, "the pinned request to park after its failed hop", func() bool {
		return a.hits() == 2 && strings.Contains(logs.text(), "every target is at its concurrency limit — waiting up to")
	})

	held.free()
	if status := <-holderDone; status != http.StatusOK {
		t.Fatalf("holder = %d, want 200", status)
	}
	if status := <-pinned; status != http.StatusOK {
		t.Fatalf("pinned request after its failed hop = %d, want 200 once the pinned account had a slot", status)
	}
	if a.hits() != 3 || b.hits() != 0 {
		t.Errorf("hits a/b = %d/%d, want 3/0 (holder, the refused hop, the retried hop — all on the pin)", a.hits(), b.hits())
	}
}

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
		status, body, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("postUnstuckErr: %v", err)
		}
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
	var releaseOnce sync.Once
	freeA := func() { releaseOnce.Do(func() { close(releaseA) }) }
	a := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		aArrived <- struct{}{}
		select {
		case <-releaseA:
		case <-r.Context().Done():
			return
		}
		staticResponder(http.StatusServiceUnavailable, `{"error":"upstream unavailable"}`)(w, r)
	})
	// Registered AFTER newFakeUpstream's t.Cleanup(a.srv.Close) so LIFO unblocks first.
	t.Cleanup(freeA)
	b := newFakeUpstream(t, staticResponder(http.StatusOK, `{"ok":"recovered-sibling"}`))
	proxy, server := concurrencyRoute(t, a, b)
	url := server.URL + "/v1/chat/completions"
	proxy.runtimeState.NoteConcurrencyLimit("b", 1, 0, proxy.runtimeState.Generation())
	slot, _ := proxy.runtimeState.TakeInflightSlot("b") // saturated when the chain is scheduled

	answer := make(chan reqAnswer, 1)
	go func() {
		status, body, _, err := postUnstuckErr(url, concurrencyChatBody)
		if err != nil {
			t.Errorf("postUnstuckErr: %v", err)
		}
		answer <- reqAnswer{status: status, body: body}
	}()
	<-aArrived // the chain is [a]: b was saturated when it was scheduled
	// b's slot frees while a is still hanging; only then does a fail.
	if _, raised := proxy.runtimeState.ReleaseInflightSlot(slot, runtimestate.InflightNoVerdict); raised {
		t.Fatal("releasing the held slot raised the stated cap")
	}
	freeA()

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

// An all-targets-failed chain used to leave no trace of its ending in
// serve.log: each hop logged "… failed (status N); trying next", and then the
// client was answered 502/429 with nothing more — on 2026-12-07 a status scan
// of serve.log showed 0×502 while 277 requests had been answered 502 (the
// request-log rows and the stats counter held the only record). The chain now
// closes with one Warn line, the way a chain the caller abandons closes with
// "failover abandoned after N failed hop(s)".

// terminalLines returns the serve.log lines that close a failover chain,
// without their timestamp prefix.
func terminalLines(log string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "all targets failed — ") {
			out = append(out, strings.TrimPrefix(line[strings.Index(line, "[proto="):], "[proto=openai "))
		}
	}
	return out
}

// TestForward_AllTargetsFailedClosesTheChainInServeLogE2E: hard failures end the
// chain at the end of the first pass — two hops, one answer, one closing line.
func TestForward_AllTargetsFailedClosesTheChainInServeLogE2E(t *testing.T) {
	logs := captureServeLog(t)
	a := newFakeUpstream(t, staticResponder(http.StatusServiceUnavailable, `{"error":"unavailable"}`))
	b := newFakeUpstream(t, staticResponder(http.StatusServiceUnavailable, `{"error":"unavailable"}`))
	_, server := concurrencyRoute(t, a, b)

	status, _, _ := postUnstuck(t, server.URL+"/v1/chat/completions", concurrencyChatBody)
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", status)
	}
	got := terminalLines(logs.text())
	if len(got) != 1 || got[0] != `model=m1] all targets failed — 2 hop(s) tried across 1 pass(es); answering 502 to the client` {
		t.Fatalf("closing lines = %q, want exactly one naming two hops, one pass and the 502;\nserve.log:\n%s", got, logs.text())
	}
	if hops := strings.Count(logs.text(), "; trying next"); hops != 2 {
		t.Errorf("hop lines = %d, want 2 — the closing line's hop count must be the chain's", hops)
	}
}

// TestForward_SaturatedRouteExhaustionClosesTheChainInServeLogE2E: a route that
// stays saturated spends its whole round budget without one dispatch — three
// passes, zero hops — and the 429 it ends in is the line's status.
func TestForward_SaturatedRouteExhaustionClosesTheChainInServeLogE2E(t *testing.T) {
	logs := captureServeLog(t)
	a := newFakeUpstream(t, staticResponder(http.StatusOK, `{"ok":"never"}`))
	proxy, _, _ := newReqLogProxy(t, &configdomain.Config{
		Providers:  map[string]configdomain.Provider{"a": {OpenAIBaseURL: a.srv.URL, Provider: testProviderID}},
		Routes:     map[string][]configdomain.RouteTarget{"m1": {{Provider: "a", Model: "m1"}}},
		Scheduling: configdomain.Scheduling{RetryWait: "20ms"},
	})
	proxy.providers["a"] = &testProv{key: "a"}
	proxy.runtimeState.NoteConcurrencyLimit("a", 1, 0, proxy.runtimeState.Generation())
	slot, _ := proxy.runtimeState.TakeInflightSlot("a") // the account's only slot stays taken
	server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(server.Close)

	status, _, header := postUnstuck(t, server.URL+"/v1/chat/completions", concurrencyChatBody)
	if _, raised := proxy.runtimeState.ReleaseInflightSlot(slot, runtimestate.InflightNoVerdict); raised {
		t.Fatal("releasing the held slot raised the stated cap")
	}
	if status != http.StatusTooManyRequests || header.Get("Retry-After") != "1" {
		t.Fatalf("status = %d Retry-After %q, want 429 with Retry-After 1", status, header.Get("Retry-After"))
	}
	got := terminalLines(logs.text())
	if len(got) != 1 || got[0] != `model=m1] all targets failed — 0 hop(s) tried across 3 pass(es); answering 429 to the client` {
		t.Fatalf("closing lines = %q, want exactly one naming zero hops, three passes and the 429;\nserve.log:\n%s", got, logs.text())
	}
	if a.hits() != 0 {
		t.Errorf("upstream a hits = %d, want 0 (a saturated account is never contacted)", a.hits())
	}
}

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
