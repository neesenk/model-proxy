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
	"model-proxy/internal/provider"
)

// TestForward_BodyProvenQuotaFailsOverE2E pins the body-proven quota path end
// to end, through the real handler and request log (contract:
// docs/architecture/routing-and-failure.md 「错误翻译协议」 and 「普通转发的
// 403 归因」, docs/backend-contracts.md). An upstream answering a non-429
// denial whose body proves a spent budget is out of budget, not judging the
// request, so the leg takes the reactive cooldown + failover path (like 429),
// and the attempt row keeps the upstream's answer — this path once returned no
// evidence, so every body-proven quota leg read "502, 0 bytes" under a
// `failed (status 0)` line. The NEXT request is scheduled past the cooled
// account. Every shape is the bytes recorded on the wire, and each is read by
// the double that speaks that vendor's error dialect — a vendor's wording
// means something only on that vendor:
//
//   - aqp, 2026-12-01 00:03:05: 402 {"retcode":40200,"message":"Project: <id>,
//     no available budget"}, committed raw to a batch client while the route's
//     other accounts served the same model.
//   - step-plan, 2026-12-07 04:12 on: 402 {"error":{"message":"you have no
//     left credit for step plan","type":"insufficient_credit"}} for EVERY
//     request of an account whose Credit 月池 was spent — 1,487 terminal 402s
//     by 07:38 (about a tenth of the day's traffic) because the body matched
//     no quota marker: no cooldown, so every load-balanced pass kept putting
//     the spent account first, and the denial went to the client as-is while
//     the sibling account served the same route.
func TestForward_BodyProvenQuotaFailsOverE2E(t *testing.T) {
	const fallback = `{"choices":[{"message":{"role":"assistant","content":"fallback"}}]}`
	stepPlanCredit := `{"error":{"message":"you have no left credit for step plan","type":"insufficient_credit"}}`
	denials := []struct {
		name string
		body string
		// speaks builds the provider the denied account is served by.
		speaks func(key string) provider.Provider
	}{
		{
			name:   "aqp budget",
			body:   `{"retcode":40200,"message":"Project: 0123456789abcdef0123456789abcdef, no available budget"}`,
			speaks: func(key string) provider.Provider { return dialectProv(key, provider.AqpErrorTranslator{}) },
		},
		{
			name:   "step-plan credit",
			body:   stepPlanCredit,
			speaks: func(key string) provider.Provider { return dialectProv(key, provider.StepPlanErrorTranslator{}) },
		},
	}

	type rig struct {
		proxy *Proxy
		ups   []*fakeUpstream
		dir   string
		drain func()
		send  func() (int, string)
	}
	// newRig builds one route whose targets answer, in priority order, with
	// the given responders; they are named a, b, … by position and served by
	// the provider speaks builds. drain flushes the request log so its rows
	// can be queried.
	newRig := func(t *testing.T, speaks func(string) provider.Provider, responders ...http.HandlerFunc) rig {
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
			proxy.providers[name] = speaks(name)
		}
		server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
		t.Cleanup(server.Close)
		return rig{proxy: proxy, ups: ups, dir: dir, drain: drain, send: func() (int, string) {
			return post(t, server.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`)
		}}
	}

	// assertLogEvidence checks the request log after drain for two answered
	// requests: exactly two 200 rows from provider b — the first with a's hop
	// folded in, the second without any hop (a was cooled by then) — and
	// exactly one leg record holding that hop's observed 402 and the upstream
	// error body.
	assertLogEvidence := func(t *testing.T, r rig, denial string) {
		t.Helper()
		summaries, err := requestlog.QuerySummaries(r.dir, requestlog.Filter{})
		if err != nil {
			t.Fatalf("query summaries: %v", err)
		}
		if len(summaries) != 2 {
			t.Fatalf("list rows = %+v, want exactly the two answered rows (leg folded)", summaries)
		}
		wantHops := []requestlog.FailedHop{{Provider: "a", Status: http.StatusPaymentRequired, Attempt: 0}}
		withHop := 0
		for _, row := range summaries {
			if row.AttemptOnly || row.Status != http.StatusOK || row.Provider != "b" {
				t.Errorf("list row = attempt_only:%v status:%d provider:%q, want the fallback's 200", row.AttemptOnly, row.Status, row.Provider)
			}
			switch len(row.FailedHops) {
			case 0:
			case 1:
				withHop++
				hop := row.FailedHops[0]
				if hop.Provider != wantHops[0].Provider || hop.Status != wantHops[0].Status || hop.Attempt != wantHops[0].Attempt {
					t.Errorf("failed_hops = %+v, want the denied account's 402 %+v", row.FailedHops, wantHops)
				}
			default:
				t.Errorf("failed_hops = %+v, want at most the denied account's single 402", row.FailedHops)
			}
		}
		if withHop != 1 {
			t.Errorf("answered rows carrying the denied account's hop = %d, want exactly 1", withHop)
		}
		var legs int
		for _, record := range allRecords(t, r.dir) {
			if !record.AttemptOnly {
				continue
			}
			legs++
			if record.Provider != "a" || record.Status != http.StatusPaymentRequired || record.ResponseBody != denial {
				t.Errorf("leg record = provider %q status %d body %q, want the denied account's 402 and its upstream error body", record.Provider, record.Status, record.ResponseBody)
			}
		}
		if legs != 1 {
			t.Errorf("leg records = %d, want 1", legs)
		}
	}

	for _, denial := range denials {
		t.Run(denial.name, func(t *testing.T) {
			t.Run("fails over, cools the account, and the next request skips it", func(t *testing.T) {
				r := newRig(t, denial.speaks, staticResponder(http.StatusPaymentRequired, denial.body), staticResponder(http.StatusOK, fallback))
				for i := 0; i < 2; i++ {
					code, body := r.send()
					if code != http.StatusOK || !strings.Contains(body, "fallback") {
						t.Fatalf("request %d: status = %d body = %s, want the next target's 200 (the raw 402 is not committed)", i+1, code, body)
					}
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
				// The spent account is asked exactly once: the denial cools it,
				// so the second request must not be dispatched into it again.
				if a, b := r.ups[0].hits(), r.ups[1].hits(); a != 1 || b != 2 {
					t.Errorf("hits = %d/%d, want 1/2 (the second request skips the cooled account)", a, b)
				}
				// The answered rows are completed at response-body Close inside
				// the post-copy commit path — a Content-Length client can finish
				// reading first, and draining before that drops the row. Wait
				// for both commit metrics (recorded right after) so drain
				// flushes them.
				committed := counters.PMKey{Provider: "b", Model: "m1"}
				waitUntil(t, "commit metrics for both requests", func() bool {
					return r.proxy.metrics.Snapshot()[committed].Requests >= 2
				})
				r.drain()
				assertLogEvidence(t, r, denial.body)
			})

			t.Run("last candidate answers the rate-limit terminal, not the raw 402", func(t *testing.T) {
				r := newRig(t, denial.speaks, staticResponder(http.StatusPaymentRequired, denial.body))
				code, body := r.send()
				if code != http.StatusTooManyRequests || !strings.Contains(body, "rate-limited") {
					t.Errorf("status = %d body = %q, want the proxy's 429 rate-limit terminal (the denial is not passed through)", code, body)
				}
			})
		})
	}

	// The other half of the contract: off its vendor the very bytes that bench
	// a step-plan account are an ordinary 402 — the forward path reads no
	// vendor's wording itself (docs/architecture/routing-and-failure.md
	// 「错误翻译协议」).
	t.Run("a vendor's wording is read only on that vendor", func(t *testing.T) {
		neutral := func(key string) provider.Provider { return &testProv{key: key} }
		r := newRig(t, neutral, staticResponder(http.StatusPaymentRequired, stepPlanCredit), staticResponder(http.StatusOK, fallback))
		code, body := r.send()
		if code != http.StatusPaymentRequired || body != stepPlanCredit {
			t.Fatalf("status = %d body = %q, want the raw 402 committed as-is", code, body)
		}
		now := time.Now()
		if a, b := r.ups[0].hits(), r.ups[1].hits(); a != 1 || b != 0 {
			t.Errorf("hits = %d/%d, want 1/0: an unproven 402 is the client's answer, not a reason to fail over", a, b)
		}
		// An account the health state never heard about is not benched.
		if health, ok := r.proxy.runtimeState.Dashboard(now).Providers["a"]; ok &&
			(health.RateLimitedUntil.After(now) || health.ConsecutiveFailures != 0) {
			t.Errorf("a was benched by another vendor's wording: %+v", health)
		}
	})
}
