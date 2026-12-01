package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/requestlog"
)

// TestForward_BodyProvenQuotaFailsOverE2E pins the body-proven quota path end
// to end, through the real handler and request log (contract:
// docs/architecture/routing-and-failure.md 「普通转发的 403 归因」,
// docs/backend-contracts.md). An upstream answering a non-429 denial whose body
// proves quota exhaustion is out of budget, not judging the request:
// 2026-12-01 00:03:05 aqp answered 402 {"retcode":40200,"message":"Project:
// <id>, no available budget"} and the route committed it raw to a batch client
// while the route's other accounts served the same model. The leg takes the
// reactive cooldown + failover path (like 429), and the attempt row keeps the
// upstream's answer — this path used to return no evidence, so every
// body-proven quota leg read "502, 0 bytes" under a `failed (status 0)` line.
func TestForward_BodyProvenQuotaFailsOverE2E(t *testing.T) {
	const (
		aqpBudget = `{"retcode":40200,"message":"Project: 0123456789abcdef0123456789abcdef, no available budget"}`
		fallback  = `{"choices":[{"message":{"role":"assistant","content":"fallback"}}]}`
	)

	type rig struct {
		proxy *Proxy
		ups   []*fakeUpstream
		dir   string
		drain func()
		send  func() (int, string)
	}
	// newRig builds one route whose targets answer, in priority order, with
	// the given responders; they are named a, b, … by position. drain flushes
	// the request log so its rows can be queried.
	newRig := func(t *testing.T, responders ...http.HandlerFunc) rig {
		t.Helper()
		cfg := &configdomain.Config{
			Providers: map[string]configdomain.Provider{},
			Routes:    map[string][]configdomain.RouteTarget{},
		}
		ups := make([]*fakeUpstream, 0, len(responders))
		for i, respond := range responders {
			name := string(rune('a' + i))
			ups = append(ups, newFakeUpstream(t, respond))
			cfg.Providers[name] = configdomain.Provider{OpenAIBaseURL: ups[i].srv.URL, Provider: testProviderID}
			cfg.Routes["m1"] = append(cfg.Routes["m1"], configdomain.RouteTarget{Provider: name, Model: "m1", Priority: i + 1})
		}
		proxy, dir, drain := newReqLogProxy(t, cfg)
		for i := range responders {
			name := string(rune('a' + i))
			proxy.providers[name] = &testProv{key: name}
		}
		server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
		t.Cleanup(server.Close)
		return rig{proxy: proxy, ups: ups, dir: dir, drain: drain, send: func() (int, string) {
			return post(t, server.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`)
		}}
	}

	// assertLogEvidence checks the request log after drain: exactly one
	// answered 200 from provider b with a's hop folded in, and exactly one leg
	// record holding that hop's observed 402 and the upstream error body.
	assertLogEvidence := func(t *testing.T, r rig) {
		t.Helper()
		summaries, err := requestlog.QuerySummaries(r.dir, requestlog.Filter{})
		if err != nil {
			t.Fatalf("query summaries: %v", err)
		}
		if len(summaries) != 1 {
			t.Fatalf("list rows = %+v, want exactly the answered row (leg folded)", summaries)
		}
		row := summaries[0]
		if row.AttemptOnly || row.Status != http.StatusOK || row.Provider != "b" {
			t.Errorf("list row = attempt_only:%v status:%d provider:%q, want the fallback's 200", row.AttemptOnly, row.Status, row.Provider)
		}
		wantHops := []requestlog.FailedHop{{Provider: "a", Status: http.StatusPaymentRequired, Attempt: 0}}
		if len(row.FailedHops) != len(wantHops) || row.FailedHops[0].Provider != wantHops[0].Provider || row.FailedHops[0].Status != wantHops[0].Status || row.FailedHops[0].Attempt != wantHops[0].Attempt {
			t.Errorf("failed_hops = %+v, want the denied account's 402 %+v", row.FailedHops, wantHops)
		}
		var legs int
		for _, record := range allRecords(t, r.dir) {
			if !record.AttemptOnly {
				continue
			}
			legs++
			if record.Provider != "a" || record.Status != http.StatusPaymentRequired || record.ResponseBody != aqpBudget {
				t.Errorf("leg record = provider %q status %d body %q, want the denied account's 402 and its upstream error body", record.Provider, record.Status, record.ResponseBody)
			}
		}
		if legs != 1 {
			t.Errorf("leg records = %d, want 1", legs)
		}
	}

	t.Run("aqp's 402 budget denial fails over and cools the account", func(t *testing.T) {
		r := newRig(t, staticResponder(http.StatusPaymentRequired, aqpBudget), staticResponder(http.StatusOK, fallback))
		code, body := r.send()
		if code != http.StatusOK || !strings.Contains(body, "fallback") {
			t.Fatalf("status = %d body = %s, want the next target's 200 (the raw 402 is not committed)", code, body)
		}
		if r.ups[0].hits() != 1 || r.ups[1].hits() != 1 {
			t.Errorf("hits = %d/%d, want 1/1", r.ups[0].hits(), r.ups[1].hits())
		}
		now := time.Now()
		health, ok := r.proxy.runtimeState.Dashboard(now).Providers["a"]
		if !ok || !health.RateLimitedUntil.After(now) {
			t.Errorf("a is not rate-limited after a body-proven quota denial (present %t): %+v", ok, health)
		}
		if health.ConsecutiveFailures != 0 {
			t.Errorf("account failures for a = %d, want 0 (a quota denial is a cooldown, not a circuit tick)", health.ConsecutiveFailures)
		}
		if m := r.proxy.metrics.Snapshot()[counters.PMKey{Provider: "a", Model: "m1"}]; m.Failovers != 1 || m.Failures != 0 {
			t.Errorf("metrics for a = failovers %d / failures %d, want 1/0", m.Failovers, m.Failures)
		}
		if r.proxy.modelLocked("a", "m1", now) {
			t.Error("model locked on a: a quota denial must not lock (provider, model)")
		}
		// The answered row is completed at response-body Close inside the
		// post-copy commit path — a Content-Length client can finish reading
		// first, and draining before that drops the row. Wait for the commit
		// metrics (recorded right after) so drain flushes it.
		awaitCommitMetrics(t, r.proxy, counters.PMKey{Provider: "b", Model: "m1"})
		r.drain()
		assertLogEvidence(t, r)
	})

	t.Run("last candidate answers the rate-limit terminal, not the raw 402", func(t *testing.T) {
		r := newRig(t, staticResponder(http.StatusPaymentRequired, aqpBudget))
		code, body := r.send()
		if code != http.StatusTooManyRequests || !strings.Contains(body, "rate-limited") {
			t.Errorf("status = %d body = %q, want the proxy's 429 rate-limit terminal (the denial is not passed through)", code, body)
		}
	})
}
