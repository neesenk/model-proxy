package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	configdomain "model-proxy/internal/config"
	runtimestate "model-proxy/internal/runtime"
)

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
