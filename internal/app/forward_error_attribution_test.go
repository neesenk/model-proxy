package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	"model-proxy/internal/web"
)

// vendorRig is one route whose targets answer, in priority order, with given
// responders; they are named a, b, … by position and are served by the
// provider speaks builds — a vendor's wording means something only on that
// vendor. drain flushes the request log so its rows can be queried.
type vendorRig struct {
	proxy *Proxy
	ups   []*fakeUpstream
	dir   string
	drain func()
	send  func() (int, string)
}

func newVendorRig(t *testing.T, speaks func(string) provider.Provider, responders ...http.HandlerFunc) vendorRig {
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
	return vendorRig{proxy: proxy, ups: ups, dir: dir, drain: drain, send: func() (int, string) {
		return post(t, server.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`)
	}}
}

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

	// assertLogEvidence checks the request log after drain for two answered
	// requests: exactly two 200 rows from provider b — the first with a's hop
	// folded in, the second without any hop (a was cooled by then) — and
	// exactly one leg record holding that hop's observed 402 and the upstream
	// error body.
	assertLogEvidence := func(t *testing.T, r vendorRig, denial string) {
		t.Helper()
		idx, err := requestlog.OpenIndex(r.dir, "")
		if err != nil {
			t.Fatalf("open index: %v", err)
		}
		defer idx.Close()
		summaries, _, err := idx.SummariesWithFacets(requestlog.Filter{})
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
				r := newVendorRig(t, denial.speaks, staticResponder(http.StatusPaymentRequired, denial.body), staticResponder(http.StatusOK, fallback))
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
				r := newVendorRig(t, denial.speaks, staticResponder(http.StatusPaymentRequired, denial.body))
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
		r := newVendorRig(t, neutral, staticResponder(http.StatusPaymentRequired, stepPlanCredit), staticResponder(http.StatusOK, fallback))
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

// TestForward_Upstream403AttributionE2E pins the upstream-403 attribution end
// to end (contract: docs/architecture/routing-and-failure.md, 「普通转发的
// 403 归因」). A 403 is classified by its evidence, not by its status: a
// machine account-disablement code is an account fact (circuit tick +
// failover, like an exhausted 401 — and on the last candidate a proxy 502,
// never a pass-through of the account error); a recognised gateway refusal is
// no provider's fault (failover only; the last candidate keeps the raw 403);
// anything else, a generic HTML page included, is a plain 4xx commit.
func TestForward_Upstream403AttributionE2E(t *testing.T) {
	const (
		nginxDenial = "<html>\n<head><title>403 Forbidden</title></head>\n<body>\n<center><h1>403 Forbidden</h1></center>\n<hr><center>nginx</center>\n</body>\n</html>"
		genericHTML = "<html><title>403 Forbidden</title></html>"
		disabled    = `{"error":{"code":"account_disabled","message":"account closed"}}`
		suspended   = `{"error":{"code":"account_suspended","message":"account suspended"}}`
		fallback    = `{"choices":[{"message":{"role":"assistant","content":"fallback"}}]}`
	)
	htmlDenial := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, body)
		}
	}

	type rig struct {
		proxy *Proxy
		ups   []*fakeUpstream
		send  func() (int, string)
	}
	// newRig builds one route whose targets answer, in priority order, with
	// the given responders; they are named a, b, … by position.
	newRig := func(t *testing.T, responders ...http.HandlerFunc) rig {
		t.Helper()
		cfg := &configdomain.Config{
			Providers: map[string]configdomain.Provider{},
			Routes:    map[string][]configdomain.RouteTarget{},
		}
		keys := map[string]string{}
		ups := make([]*fakeUpstream, 0, len(responders))
		for i, respond := range responders {
			name := string(rune('a' + i))
			ups = append(ups, newFakeUpstream(t, respond))
			cfg.Providers[name] = configdomain.Provider{OpenAIBaseURL: ups[i].srv.URL, Provider: testProviderID}
			cfg.Routes["m1"] = append(cfg.Routes["m1"], configdomain.RouteTarget{Provider: name, Model: "m1", Priority: i + 1})
			keys[name] = name
		}
		proxy := newProxyWithStatic(t, cfg, keys)
		px := httptest.NewServer(http.HandlerFunc(proxy.Handler))
		t.Cleanup(px.Close)
		return rig{proxy: proxy, ups: ups, send: func() (int, string) {
			return post(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`)
		}}
	}
	accountFailures := func(p *Proxy, provider string) int {
		status, ok := p.runtimeState.Dashboard(time.Now()).Providers[provider]
		if !ok {
			return 0
		}
		return status.ConsecutiveFailures
	}
	metricsOf := func(p *Proxy, provider string) counters.ProviderMetricsSnapshot {
		return p.metrics.Snapshot()[counters.PMKey{Provider: provider, Model: "m1"}]
	}

	t.Run("account disablement fails over and ticks the account circuit", func(t *testing.T) {
		r := newRig(t, staticResponder(http.StatusForbidden, disabled), staticResponder(http.StatusOK, fallback))
		code, body := r.send()
		if code != http.StatusOK || !strings.Contains(body, "fallback") {
			t.Fatalf("status = %d body = %s, want the fallback target's 200", code, body)
		}
		if r.ups[0].hits() != 1 || r.ups[1].hits() != 1 {
			t.Errorf("hits = %d/%d, want 1/1", r.ups[0].hits(), r.ups[1].hits())
		}
		if got := accountFailures(r.proxy, "a"); got != 1 {
			t.Errorf("account failures for a = %d, want 1 (disablement is an account fact)", got)
		}
		if m := metricsOf(r.proxy, "a"); m.Failovers != 1 || m.Failures != 0 {
			t.Errorf("metrics for a = failovers %d / failures %d, want 1/0 (circuit only, like an exhausted 401)", m.Failovers, m.Failures)
		}
		if r.proxy.modelLocked("a", "m1", time.Now()) {
			t.Error("model locked: an account fact must not lock (provider, model)")
		}
	})

	t.Run("gateway refusal fails over without any failure accounting", func(t *testing.T) {
		r := newRig(t, htmlDenial(nginxDenial), staticResponder(http.StatusOK, fallback))
		code, body := r.send()
		if code != http.StatusOK || !strings.Contains(body, "fallback") {
			t.Fatalf("status = %d body = %s, want the fallback target's 200", code, body)
		}
		if got := accountFailures(r.proxy, "a"); got != 0 {
			t.Errorf("account failures for a = %d, want 0 (a gateway refusal is not the account's failure)", got)
		}
		if m := metricsOf(r.proxy, "a"); m.Failovers != 1 || m.Failures != 0 {
			t.Errorf("metrics for a = failovers %d / failures %d, want 1/0", m.Failovers, m.Failures)
		}
		if r.proxy.modelLocked("a", "m1", time.Now()) {
			t.Error("model locked after a gateway refusal")
		}
	})

	t.Run("last-candidate gateway refusal keeps the upstream 403", func(t *testing.T) {
		r := newRig(t, htmlDenial(nginxDenial))
		code, body := r.send()
		if code != http.StatusForbidden || body != nginxDenial {
			t.Errorf("status = %d body = %q, want the upstream 403 and its page passed through", code, body)
		}
		if got := accountFailures(r.proxy, "a"); got != 0 {
			t.Errorf("account failures for a = %d, want 0", got)
		}
	})

	t.Run("generic HTML 403 is committed as an ordinary 4xx", func(t *testing.T) {
		r := newRig(t, htmlDenial(genericHTML))
		code, body := r.send()
		if code != http.StatusForbidden || body != genericHTML {
			t.Errorf("status = %d body = %q, want the generic 403 committed as-is", code, body)
		}
		if got := accountFailures(r.proxy, "a"); got != 0 {
			t.Errorf("account failures for a = %d, want 0 (an HTML content type alone proves nothing)", got)
		}
		if r.proxy.modelLocked("a", "m1", time.Now()) {
			t.Error("model locked after a generic 403")
		}
	})

	t.Run("last-candidate account disablement ends in the proxy 502", func(t *testing.T) {
		r := newRig(t, staticResponder(http.StatusForbidden, suspended))
		code, body := r.send()
		if code != http.StatusBadGateway || !strings.Contains(body, "all targets failed") {
			t.Errorf("status = %d body = %q, want the 502 terminal (the account error is not passed through)", code, body)
		}
		if got := accountFailures(r.proxy, "a"); got != 1 {
			t.Errorf("account failures for a = %d, want 1", got)
		}
	})
}

// TestForward_ContentRefusal451FailsOverE2E pins the 2026-12-15 step-plan
// censorship refusals end to end (04:33:06, 17:06:25, 19:52:04), through the
// real handler and request log (contract: docs/architecture/
// routing-and-failure.md 「模型级失败」, docs/backend-contracts.md StepFun).
// step-plan answered 451 {"error":{"message":"The content you provided or
// machine outputted is blocked.","type":"censorship_blocked"}} while the
// route's other accounts served the same model, and each one went to the
// client as a terminal 451 — the first candidate that drew it was treated as
// the request's answer. The refusal is about the request, not the account:
// with a sibling left the request fails over to it, and the refusing account
// is neither cooled nor ticked; the last candidate passes the 451 through. The
// leg keeps the upstream's answer for the operator.
func TestForward_ContentRefusal451FailsOverE2E(t *testing.T) {
	const (
		blocked  = `{"error":{"message":"The content you provided or machine outputted is blocked.","type":"censorship_blocked"}}`
		fallback = `{"choices":[{"message":{"role":"assistant","content":"fallback"}}]}`
	)
	// The refusing account speaks step-plan's dialect; a vendor's wording is
	// read only there.
	stepPlan := func(key string) provider.Provider {
		return dialectProv(key, provider.StepPlanErrorTranslator{})
	}
	// assertNotBenched checks that the account carries no cooldown, no open
	// circuit and no failure streak — a content refusal blamed nobody.
	assertNotBenched := func(t *testing.T, r vendorRig, provider string) {
		t.Helper()
		now := time.Now()
		if health, ok := r.proxy.runtimeState.Dashboard(now).Providers[provider]; ok &&
			(health.RateLimitedUntil.After(now) || health.CircuitOpenUntil.After(now) || health.ConsecutiveFailures != 0) {
			t.Errorf("%s was benched by a content refusal: %+v", provider, health)
		}
		if r.proxy.modelLocked(provider, "m1", now) {
			t.Errorf("model locked on %s: a content refusal must not lock (provider, model)", provider)
		}
		if m := r.proxy.metrics.Snapshot()[counters.PMKey{Provider: provider, Model: "m1"}]; m.Failures != 0 {
			t.Errorf("failure metric for %s = %d, want 0", provider, m.Failures)
		}
	}

	t.Run("a sibling serves the request; the refusal is nobody's fault", func(t *testing.T) {
		r := newVendorRig(t, stepPlan, staticResponder(http.StatusUnavailableForLegalReasons, blocked), staticResponder(http.StatusOK, fallback))
		code, body := r.send()
		if code != http.StatusOK || !strings.Contains(body, "fallback") {
			t.Fatalf("status = %d body = %s, want the sibling target's 200", code, body)
		}
		if a, b := r.ups[0].hits(), r.ups[1].hits(); a != 1 || b != 1 {
			t.Errorf("hits = %d/%d, want 1/1", a, b)
		}
		assertNotBenched(t, r, "a")
		if m := r.proxy.metrics.Snapshot()[counters.PMKey{Provider: "a", Model: "m1"}]; m.Failovers != 1 {
			t.Errorf("failovers for a = %d, want 1", m.Failovers)
		}

		// The answered row is completed at response-body Close inside the
		// post-copy commit path; wait for the commit metric (recorded right
		// after) so drain flushes it.
		waitUntil(t, "commit metric for the answered request", func() bool {
			return r.proxy.metrics.Snapshot()[counters.PMKey{Provider: "b", Model: "m1"}].Requests >= 1
		})
		r.drain()
		idx, err := requestlog.OpenIndex(r.dir, "")
		if err != nil {
			t.Fatalf("open index: %v", err)
		}
		defer idx.Close()
		summaries, _, err := idx.SummariesWithFacets(requestlog.Filter{})
		if err != nil {
			t.Fatalf("query summaries: %v", err)
		}
		if len(summaries) != 1 {
			t.Fatalf("list rows = %+v, want exactly the answered row (leg folded)", summaries)
		}
		row := summaries[0]
		if row.AttemptOnly || row.Status != http.StatusOK || row.Provider != "b" {
			t.Errorf("list row = attempt_only:%v status:%d provider:%q, want the sibling's 200", row.AttemptOnly, row.Status, row.Provider)
		}
		if len(row.FailedHops) != 1 || row.FailedHops[0].Provider != "a" || row.FailedHops[0].Status != http.StatusUnavailableForLegalReasons || row.FailedHops[0].Attempt != 0 {
			t.Errorf("failed_hops = %+v, want a's 451 folded in", row.FailedHops)
		}
		legs := 0
		for _, record := range allRecords(t, r.dir) {
			if !record.AttemptOnly {
				continue
			}
			legs++
			if record.Provider != "a" || record.Status != http.StatusUnavailableForLegalReasons || record.ResponseBody != blocked {
				t.Errorf("leg record = provider %q status %d body %q, want a's 451 and the upstream error body", record.Provider, record.Status, record.ResponseBody)
			}
		}
		if legs != 1 {
			t.Errorf("leg records = %d, want 1", legs)
		}
	})

	t.Run("last candidate passes the 451 through, still nobody's fault", func(t *testing.T) {
		r := newVendorRig(t, stepPlan, staticResponder(http.StatusUnavailableForLegalReasons, blocked))
		code, body := r.send()
		if code != http.StatusUnavailableForLegalReasons || body != blocked {
			t.Errorf("status = %d body = %q, want the upstream 451 passed through as-is", code, body)
		}
		assertNotBenched(t, r, "a")
	})

	// The other half of the contract: off its vendor the very bytes are an
	// ordinary 4xx — the forward path reads no vendor's wording itself.
	t.Run("a vendor's wording is read only on that vendor", func(t *testing.T) {
		neutral := func(key string) provider.Provider { return &testProv{key: key} }
		r := newVendorRig(t, neutral, staticResponder(http.StatusUnavailableForLegalReasons, blocked), staticResponder(http.StatusOK, fallback))
		code, body := r.send()
		if code != http.StatusUnavailableForLegalReasons || body != blocked {
			t.Fatalf("status = %d body = %q, want the raw 451 committed as-is", code, body)
		}
		if a, b := r.ups[0].hits(), r.ups[1].hits(); a != 1 || b != 0 {
			t.Errorf("hits = %d/%d, want 1/0: an unproven 451 is the client's answer, not a reason to fail over", a, b)
		}
	})
}

// TestForward_GatewayRefusalStormOpensCircuit pins the 2026-11-26 storm. A
// network switch put compass/aqp behind the gateway's security policy for
// four hours; every call to those accounts came back as the stock nginx 403
// page, and because a refusal was accounted nowhere nothing ever opened — 188
// requests paid 479 failed legs walking the refused accounts first. The
// refusal is about the network path, not the key: it is never a credential
// problem (no denial, no banner) and never a failure metric — but six in a
// row open the account's circuit, and from then on a request skips the
// account without a round trip and goes straight to the sibling.
func TestForward_GatewayRefusalStormOpensCircuit(t *testing.T) {
	logs := captureServeLog(t)
	const (
		nginxDenial = "<html>\n<head><title>403 Forbidden</title></head>\n<body>\n<center><h1>403 Forbidden</h1></center>\n<hr><center>nginx</center>\n</body>\n</html>"
		fallback    = `{"choices":[{"message":{"role":"assistant","content":"fallback"}}]}`
	)
	refusing := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, nginxDenial)
	})
	sibling := newFakeUpstream(t, staticResponder(http.StatusOK, fallback))
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {OpenAIBaseURL: refusing.srv.URL, Provider: testProviderID},
			"b": {OpenAIBaseURL: sibling.srv.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{"m1": {
			{Provider: "a", Model: "m1", Priority: 1},
			{Provider: "b", Model: "m1", Priority: 2},
		}},
		// persist 0: the refusal count alone opens (the span gate is the
		// runtime package's to pin); a long cooldown keeps it open here.
		Scheduling: configdomain.Scheduling{CircuitPersist: "0", CircuitCooldown: "1h"},
	}
	proxy := newProxyWithStatic(t, cfg, map[string]string{"a": "a", "b": "b"})
	px := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(px.Close)
	send := func(what string) {
		t.Helper()
		code, body := post(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`)
		if code != http.StatusOK || !strings.Contains(body, "fallback") {
			t.Fatalf("%s: status = %d body = %s, want the sibling's 200", what, code, body)
		}
	}
	healthy := func() bool { return proxy.runtimeState.TargetHealthy("a", "m1", time.Now()) }

	// Below the threshold the account keeps taking its turn first.
	for i := 1; i < runtimestate.GatewayRefusalThreshold; i++ {
		send(fmt.Sprintf("refusal %d", i))
	}
	if got := refusing.hits(); got != runtimestate.GatewayRefusalThreshold-1 {
		t.Fatalf("refused upstream hits = %d, want %d", got, runtimestate.GatewayRefusalThreshold-1)
	}
	if !healthy() {
		t.Fatalf("%d consecutive refusals made the account unavailable; the threshold is %d. state=%+v modelLocked=%v concurrency=%+v\n%s",
			runtimestate.GatewayRefusalThreshold-1, runtimestate.GatewayRefusalThreshold,
			proxy.runtimeState.Dashboard(time.Now()).Providers["a"], proxy.modelLocked("a", "m1", time.Now()), proxy.runtimeState.Concurrency("a"), logs.text())
	}

	// The sixth refusal opens it…
	send("the refusal that opens the circuit")
	if healthy() {
		t.Fatalf("%d consecutive refusals did not open the circuit", runtimestate.GatewayRefusalThreshold)
	}
	if status, ok := proxy.runtimeState.Dashboard(time.Now()).Providers["a"]; !ok || status.CircuitState != "open" {
		t.Fatalf("circuit state of a = %+v, want open", status)
	}

	// …and the next request no longer pays for it: no round trip to the
	// refused account, the sibling answers straight away. (An open circuit is
	// filtered at scheduling — the account simply is not a candidate any
	// more; the executor's `skipped (circuit open …)` line belongs to a
	// circuit that opens between scheduling and dispatch.)
	send("the request after the circuit opened")
	if got := refusing.hits(); got != runtimestate.GatewayRefusalThreshold {
		t.Fatalf("refused upstream hits = %d, want it untouched at %d once its circuit is open", got, runtimestate.GatewayRefusalThreshold)
	}
	if got := sibling.hits(); got != runtimestate.GatewayRefusalThreshold+1 {
		t.Fatalf("sibling hits = %d, want every request served", got)
	}
	for _, line := range strings.Split(logs.text(), "\n") {
		if strings.Contains(line, "credential") || strings.Contains(line, "denied the account") {
			t.Errorf("a gateway refusal was logged as a credential problem: %s", line)
		}
	}

	// A refusal is never the account's failure and never its credential.
	if m := proxy.metrics.Snapshot()[counters.PMKey{Provider: "a", Model: "m1"}]; m.Failures != 0 {
		t.Errorf("failure metric for a = %d, want 0 (a gateway refusal is not a failure)", m.Failures)
	}
	if status := proxy.runtimeState.Dashboard(time.Now()); status.Providers["a"].ConsecutiveFailures != 0 || len(status.CredentialDenials) != 0 {
		t.Errorf("a = %+v denials = %+v, want no hard failure and no credential denial", status.Providers["a"], status.CredentialDenials)
	}
	if proxy.modelLocked("a", "m1", time.Now()) {
		t.Error("model locked: a gateway refusal must not lock (provider, model)")
	}
}

// TestForward_LapsedPlanSubscriptionFailsOverE2E pins the 2026-11-25 step-plan
// incident end to end, through the real handler and request log (contract:
// docs/architecture/routing-and-failure.md, 「普通转发的 403 归因」). An
// account whose plan subscription lapsed answers every request with HTTP 400
// {"error":{"message":"you have no active step plan subscription",
// "type":"request_params_invalid"}}. That is an account fact, not a verdict on
// the request: the leg fails over to the next target and the client gets that
// target's answer. The deployed build committed 11 of these 400s as terminal
// responses while both sibling accounts served the same route. The account
// takes one circuit tick and no failure metric (like an exhausted 401); on the
// last candidate the proxy answers with its own 502 instead of passing the
// account error through. The upstream body is the leg's request-log evidence
// either way.
func TestForward_LapsedPlanSubscriptionFailsOverE2E(t *testing.T) {
	const (
		lapsed   = `{"error":{"message":"you have no active step plan subscription","type":"request_params_invalid"}}`
		fallback = `{"choices":[{"message":{"role":"assistant","content":"fallback"}}]}`
	)
	// The wire shape observed in the incident: a JSON error body served as
	// text/plain.
	lapsedResponder := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, lapsed)
	}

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
	newRig := func(t *testing.T, loadBalance bool, responders ...http.HandlerFunc) rig {
		t.Helper()
		cfg := &configdomain.Config{
			Providers: map[string]configdomain.Provider{},
			Routes:    map[string][]configdomain.RouteTarget{},
		}
		if loadBalance {
			cfg.RouteStrategies = map[string]string{"m1": configdomain.RouteStrategyLoadBalance}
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
			// The accounts answer in step-plan's dialect.
			proxy.providers[name] = dialectProv(name, provider.StepPlanErrorTranslator{})
		}
		server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
		t.Cleanup(server.Close)
		return rig{proxy: proxy, ups: ups, dir: dir, drain: drain, send: func() (int, string) {
			return post(t, server.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`)
		}}
	}
	accountFailures := func(p *Proxy, provider string) int {
		status, ok := p.runtimeState.Dashboard(time.Now()).Providers[provider]
		if !ok {
			return 0
		}
		return status.ConsecutiveFailures
	}
	// assertAccountFact checks the attribution's footprint on one target: a
	// circuit tick per lapsed answer, no failure metric, no model lock.
	assertAccountFact := func(t *testing.T, r rig, i int, ticks int) {
		t.Helper()
		name := string(rune('a' + i))
		if got := accountFailures(r.proxy, name); got != ticks {
			t.Errorf("account failures for %s = %d, want %d (a lapsed subscription is an account fact)", name, got, ticks)
		}
		if m := r.proxy.metrics.Snapshot()[counters.PMKey{Provider: name, Model: "m1"}]; m.Failovers != uint64(ticks) || m.Failures != 0 {
			t.Errorf("metrics for %s = failovers %d / failures %d, want %d/0 (circuit only, like an exhausted 401)", name, m.Failovers, m.Failures, ticks)
		}
		if r.proxy.modelLocked(name, "m1", time.Now()) {
			t.Errorf("model locked on %s: an account fact must not lock (provider, model)", name)
		}
	}
	// assertLogEvidence checks the request log after drain: exactly one
	// answered row carrying the given terminal status/provider, with the
	// lapsed account's hop folded in, and exactly one leg record holding that
	// hop's observed 400 and the upstream error body.
	assertLogEvidence := func(t *testing.T, r rig, status int, provider string) {
		t.Helper()
		idx, err := requestlog.OpenIndex(r.dir, "")
		if err != nil {
			t.Fatalf("open index: %v", err)
		}
		defer idx.Close()
		summaries, _, err := idx.SummariesWithFacets(requestlog.Filter{})
		if err != nil {
			t.Fatalf("query summaries: %v", err)
		}
		if len(summaries) != 1 {
			t.Fatalf("list rows = %+v, want exactly the answered row (leg folded)", summaries)
		}
		row := summaries[0]
		if row.AttemptOnly || row.Status != status || row.Provider != provider {
			t.Errorf("list row = attempt_only:%v status:%d provider:%q, want status %d from %q", row.AttemptOnly, row.Status, row.Provider, status, provider)
		}
		wantHops := []requestlog.FailedHop{{Provider: "a", Status: http.StatusBadRequest, Attempt: 0}}
		if len(row.FailedHops) != len(wantHops) || row.FailedHops[0].Provider != wantHops[0].Provider || row.FailedHops[0].Status != wantHops[0].Status || row.FailedHops[0].Attempt != wantHops[0].Attempt {
			t.Errorf("failed_hops = %+v, want the lapsed account's 400 %+v", row.FailedHops, wantHops)
		}
		var legs int
		for _, record := range allRecords(t, r.dir) {
			if !record.AttemptOnly {
				continue
			}
			legs++
			if record.Provider != "a" || record.Status != http.StatusBadRequest || record.ResponseBody != lapsed {
				t.Errorf("leg record = provider %q status %d body %q, want the lapsed account's 400 and its upstream error body", record.Provider, record.Status, record.ResponseBody)
			}
		}
		if legs != 1 {
			t.Errorf("leg records = %d, want 1", legs)
		}
	}

	t.Run("lapsed account fails over to the next target", func(t *testing.T) {
		r := newRig(t, false, lapsedResponder, staticResponder(http.StatusOK, fallback))
		code, body := r.send()
		if code != http.StatusOK || !strings.Contains(body, "fallback") {
			t.Fatalf("status = %d body = %s, want the next target's 200", code, body)
		}
		if r.ups[0].hits() != 1 || r.ups[1].hits() != 1 {
			t.Errorf("hits = %d/%d, want 1/1", r.ups[0].hits(), r.ups[1].hits())
		}
		assertAccountFact(t, r, 0, 1)
		// The answered row is completed at response-body Close inside the
		// post-copy commit path — a Content-Length client can finish reading
		// first, and draining before that drops the row (the leg, written
		// synchronously in the forward loop, would then stand alone). Wait for
		// the commit metrics (recorded right after) so drain flushes it.
		awaitCommitMetrics(t, r.proxy, counters.PMKey{Provider: "b", Model: "m1"})
		r.drain()
		assertLogEvidence(t, r, http.StatusOK, "b")
	})

	t.Run("last candidate ends in the proxy 502", func(t *testing.T) {
		r := newRig(t, false, lapsedResponder)
		code, body := r.send()
		if code != http.StatusBadGateway || !strings.Contains(body, "all targets failed") {
			t.Fatalf("status = %d body = %q, want the 502 terminal (the account error is not passed through)", code, body)
		}
		assertAccountFact(t, r, 0, 1)
		r.drain()
		assertLogEvidence(t, r, http.StatusBadGateway, "(failover)")
	})

	// The incident's own shape: a load-balanced pool of three accounts, the
	// middle one lapsed. Rotation keeps landing requests on it; none of them
	// may absorb its 400.
	t.Run("no request in a rotating pool absorbs the account's 400", func(t *testing.T) {
		ok := staticResponder(http.StatusOK, fallback)
		r := newRig(t, true, ok, lapsedResponder, ok)
		for i := 0; i < 3; i++ {
			code, body := r.send()
			if code != http.StatusOK || !strings.Contains(body, "fallback") {
				t.Fatalf("request %d: status = %d body = %s, want a sibling's 200", i+1, code, body)
			}
		}
		if hits := r.ups[1].hits(); hits == 0 {
			t.Fatal("rotation never reached the lapsed account, so the scenario was not exercised")
		}
		assertAccountFact(t, r, 1, r.ups[1].hits())
	})
}

// TestForward_CredentialDenialSurfacesInStatusE2E pins the second source of
// the credential surfaces end to end through the real handler (contract:
// docs/web-api.md `credential_alerts` / `quota[name].denial`, docs/frontend.md
// 「全局凭据横幅」). The quota poll never records these failures — a
// console-only key can be revoked without the poll noticing, and step-plan's
// measured /usage poll is no credential verdict either (a successful
// measurement, even an allowed=false one, neither raises nor clears a
// denial) — so the account attributions the executor proves must reach
// /api/status on their own: the global banner's alert list, the Accounts
// pill's per-account `denial`, and the schedule node's credential badge
// (which explains why the node keeps failing over). All three clear on the
// account's next 2xx.
func TestForward_CredentialDenialSurfacesInStatusE2E(t *testing.T) {
	const (
		lapsed   = `{"error":{"message":"you have no active step plan subscription","type":"request_params_invalid"}}`
		fallback = `{"choices":[{"message":{"role":"assistant","content":"fallback"}}]}`
		request  = `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`
	)
	cases := []struct {
		name      string
		status    int
		body      string
		wantClass string
	}{
		{name: "lapsed plan subscription", status: http.StatusBadRequest, body: lapsed, wantClass: "plan-inactive"},
		{name: "revoked key", status: http.StatusUnauthorized, body: `{"error":{"message":"Invalid API key","type":"invalid_request_error"}}`, wantClass: "auth"},
		{name: "account disabled", status: http.StatusForbidden, body: `{"error":{"code":"account_disabled"}}`, wantClass: "account-disabled"},
	}
	type alert struct {
		Key   string `json:"key"`
		Class string `json:"class"`
		Err   string `json:"err"`
		Since int64  `json:"since"`
	}
	// statusPayload is the slice of /api/status the credential surfaces read.
	type statusPayload struct {
		CredentialAlerts []alert `json:"credential_alerts"`
		Quota            map[string]struct {
			Denial *alert `json:"denial"`
		} `json:"quota"`
		Schedule struct {
			Models map[string]struct {
				Ordered []struct {
					Provider   string `json:"provider"`
					Credential string `json:"credential"`
				} `json:"ordered"`
			} `json:"models"`
		} `json:"schedule"`
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var denied atomic.Bool
			denied.Store(true)
			a := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if !denied.Load() {
					staticResponder(http.StatusOK, fallback)(w, r)
					return
				}
				w.Header().Set("content-type", "text/plain; charset=utf-8")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			b := newFakeUpstream(t, staticResponder(http.StatusOK, fallback))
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
			for _, name := range []string{"a", "b"} {
				proxy.runtimeState.SetQuota(name, &provider.QuotaSnapshot{Billing: provider.BillingUnknown}, 1)
			}
			server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
			t.Cleanup(server.Close)
			// x-mp-sticky: off keeps every request on the plain priority order,
			// so the recovery request is guaranteed to reach the account.
			send := func() int {
				t.Helper()
				req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(request))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("x-mp-sticky", "off")
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if _, err := io.ReadAll(resp.Body); err != nil {
					t.Fatal(err)
				}
				return resp.StatusCode
			}
			// The status projection through the proxy's REAL admin ports (the
			// web layer only maps this DTO onto the wire).
			service := web.NewAdminService(proxy.adminPorts(func() string { return "" }, nil, nil))
			status := func() statusPayload {
				t.Helper()
				dashboard := service.Dashboard(time.Now())
				payload := statusPayload{CredentialAlerts: make([]alert, 0, len(dashboard.CredentialAlerts))}
				for _, a := range dashboard.CredentialAlerts {
					payload.CredentialAlerts = append(payload.CredentialAlerts, alert{Key: a.Key, Class: a.Class, Err: a.Err, Since: a.Since})
				}
				quotaJSON, err := json.Marshal(dashboard.Quota)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(quotaJSON, &payload.Quota); err != nil {
					t.Fatalf("quota projection: %v\n%s", err, quotaJSON)
				}
				if err := json.Unmarshal(dashboard.Schedule, &payload.Schedule); err != nil {
					t.Fatalf("schedule projection: %v\n%s", err, dashboard.Schedule)
				}
				return payload
			}
			badges := func(payload statusPayload) map[string]string {
				out := map[string]string{}
				for _, node := range payload.Schedule.Models["m1"].Ordered {
					out[node.Provider] = node.Credential
				}
				return out
			}

			if code := send(); code != http.StatusOK {
				t.Fatalf("client status = %d, want the next target's 200", code)
			}
			got := status()
			if len(got.CredentialAlerts) != 1 || got.CredentialAlerts[0].Key != "a" || got.CredentialAlerts[0].Class != tc.wantClass ||
				got.CredentialAlerts[0].Err != tc.body || got.CredentialAlerts[0].Since == 0 {
				t.Fatalf("credential_alerts = %+v, want exactly one entry for a: class %q, the upstream evidence, a since", got.CredentialAlerts, tc.wantClass)
			}
			if d := got.Quota["a"].Denial; d == nil || d.Class != tc.wantClass || d.Err != tc.body || d.Since == 0 {
				t.Errorf("quota[a].denial = %+v, want class %q with the upstream evidence", d, tc.wantClass)
			}
			if d := got.Quota["b"].Denial; d != nil {
				t.Errorf("quota[b].denial = %+v, want none for the healthy sibling", d)
			}
			if gotBadges := badges(got); gotBadges["a"] != tc.wantClass || gotBadges["b"] != "" {
				t.Errorf("schedule credential badges = %+v, want %q on a only", gotBadges, tc.wantClass)
			}

			// Recovery: the account's next 2xx proves the credential and
			// clears every surface.
			denied.Store(false)
			if code := send(); code != http.StatusOK {
				t.Fatalf("client status after recovery = %d, want 200", code)
			}
			got = status()
			if gotBadges := badges(got); len(got.CredentialAlerts) != 0 || got.Quota["a"].Denial != nil || gotBadges["a"] != "" {
				t.Fatalf("surfaces after recovery = alerts %+v / denial %+v / badges %+v, want all clear", got.CredentialAlerts, got.Quota["a"].Denial, gotBadges)
			}
		})
	}
}
