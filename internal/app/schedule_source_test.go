// schedule_source_test.go — composition coverage for the Bifrost-borrowed
// scheduling semantics: schedule.source provenance in the request log, the
// x-mp-sticky: off per-request override, and session-key hygiene at the
// forward boundary. Cross-module wiring lives here (owner-package behavior
// is pinned in internal/runtime and internal/protocol).
package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/forward"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	"model-proxy/internal/testsyn"
)

// scheduleSourceFixture builds a proxy with one route over two providers and
// a request logger; the shared upstream answers 200. The quota snapshots are
// set AFTER construction on generation 1 (the fixture's generation).
func scheduleSourceFixture(t *testing.T) (*Proxy, string) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(upstream.Close)

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {Provider: testProviderID, OpenAIBaseURL: upstream.URL},
			"b": {Provider: testProviderID, OpenAIBaseURL: upstream.URL},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m": {{Provider: "a", Model: "m"}, {Provider: "b", Model: "m"}},
		},
	}
	p := newTestProxy(t, cfg)
	p.providers["a"] = &testProv{key: "ka"}
	p.providers["b"] = &testProv{key: "kb"}
	now := time.Now()
	p.runtimeState.SetQuota("a", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, AsOf: now,
		RemainingPct: .5,
		Windows:      []provider.QuotaWindow{{Ultimate: true, RemainingPct: .5, Total: 100, ResetsAt: now, Duration: time.Hour}},
	}, 1)
	p.runtimeState.SetQuota("b", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, AsOf: now,
		RemainingPct: 1,
		Windows:      []provider.QuotaWindow{{Ultimate: true, RemainingPct: 1, Total: 100, ResetsAt: now, Duration: time.Hour}},
	}, 1)

	logDir := t.TempDir()
	p.reqLog = requestlog.New(requestlog.Options{Directory: logDir, MaxFileSize: 1 << 20, MaxBodyBytes: 1 << 10})
	p.reqLogStarted = p.lifecycle.Run(func(<-chan struct{}) { p.reqLog.Run() })
	t.Cleanup(p.Close)

	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(px.Close)
	return p, px.URL
}

// postWithSession posts with an optional session header and optional
// x-mp-sticky override, returning the client-visible status.
func postScheduleProbe(t *testing.T, url, body, session, stickyHeader string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if session != "" {
		req.Header.Set("x-claude-code-session-id", session)
	}
	if stickyHeader != "" {
		req.Header.Set("x-mp-sticky", stickyHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// awaitRecordCount waits for visibility in the asynchronous request log.
func awaitRecordCount(t *testing.T, dir string, n int) {
	t.Helper()
	testsyn.WaitUntil(t, fmt.Sprintf("%d request-log records flushed", n), func() bool {
		return len(allRecords(t, dir)) >= n
	})
}

// TestScheduleSourceLogged: the request log records which scheduling engine
// produced the try order — quota for a fresh binding, sticky for a held
// (session, route) binding, force when a force-provider override collapsed
// the chain before ranking.
func TestScheduleSourceLogged(t *testing.T) {
	p, base := scheduleSourceFixture(t)
	cases := []struct{ marker, source, provider string }{
		{"schedule-fresh", "quota", "b"},
		{"schedule-repeat-one", "sticky", "b"},
		{"schedule-repeat-two", "sticky", "b"},
		{"schedule-forced", "force", "a"},
	}
	for _, tc := range cases {
		body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, tc.marker)
		req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-claude-code-session-id", "s1")
		if tc.source == "force" {
			req.Header.Set("x-mp-force-provider", tc.provider)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status=%d, want 200", tc.marker, resp.StatusCode)
		}
	}
	awaitRecordCount(t, p.reqLog.Directory(), len(cases))
	records := allRecords(t, p.reqLog.Directory())
	check := func(t *testing.T, records []requestlog.Record) {
		t.Helper()
		if len(records) != len(cases) {
			t.Fatalf("got %d records, want one per request (%d)", len(records), len(cases))
		}
		for _, tc := range cases {
			rec := recordContaining(t, records, tc.marker)
			if rec.Schedule == nil || rec.Schedule.Source != tc.source || rec.Provider != tc.provider {
				t.Fatalf("%s: got schedule=%+v provider=%q, want %s/%s", tc.marker, rec.Schedule, rec.Provider, tc.source, tc.provider)
			}
		}
	}
	check(t, records)

	t.Run("cross-second", func(t *testing.T) {
		// Replay the real records in submission order with the fresh request
		// just before a second boundary. Only the timestamps are synthetic.
		var rows []requestlog.Record
		for i, tc := range cases {
			rec := recordContaining(t, records, tc.marker)
			rec.Ts = "2026-01-01T00:00:01Z"
			if i == 0 {
				rec.Ts = "2026-01-01T00:00:00Z"
			}
			rows = append(rows, rec)
		}
		dir := t.TempDir()
		writeReqLog(t, dir, "requests-20260101.log", rows)
		check(t, allRecords(t, dir))
	})
}

// TestStickyOffOverrideComposition: x-mp-sticky: off makes the request pick
// fresh (source stays quota, not sticky) and leaves the existing binding
// untouched — no refresh, no new entry.
func TestStickyOffOverrideComposition(t *testing.T) {
	p, base := scheduleSourceFixture(t)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

	if code := postScheduleProbe(t, base+"/v1/chat/completions", body, "s1", ""); code != 200 {
		t.Fatalf("parking request status = %d, want 200", code)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 1)
	key := runtimestate.StickyKey("s1", "m")
	parked, ok := p.runtimeState.Sticky(key)
	if !ok || parked.Provider == "" {
		t.Fatalf("session binding after first request = %+v (ok=%v), want a committed park", parked, ok)
	}
	parkedSince := parked.Since

	if code := postScheduleProbe(t, base+"/v1/chat/completions", strings.Replace(body, "hi", "hi-override", 1), "s1", "off"); code != 200 {
		t.Fatalf("override request status = %d, want 200", code)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 2)

	// The override request must NOT report the sticky engine.
	records := allRecords(t, p.reqLog.Directory())
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	overridden := recordContaining(t, records, "hi-override")
	if overridden.Schedule == nil || overridden.Schedule.Source != "quota" {
		t.Fatalf("override record schedule = %+v, want source quota (affinity opted out)", overridden.Schedule)
	}
	// The pre-existing binding survived untouched (same Since — no refresh).
	entry, ok := p.runtimeState.Sticky(key)
	if !ok || !entry.Since.Equal(parkedSince) {
		t.Fatalf("binding after override = %+v (ok=%v), want Since unchanged at %v", entry, ok, parkedSince)
	}
}

// recordContaining picks the record whose request body carries marker — two
// requests of one test can land in the SAME second, and the query's timestamp
// sort is not stable for equal keys, so records[len-1] is a coin flip between
// them. Addressing by content removes the order dependence.
func recordContaining(t *testing.T, records []requestlog.Record, marker string) requestlog.Record {
	t.Helper()
	for _, r := range records {
		if strings.Contains(r.RequestBody, marker) {
			return r
		}
	}
	t.Fatalf("no record carries marker %q in %d records", marker, len(records))
	return requestlog.Record{}
}

// TestStickyOffOverrideUnknownValueIgnored: only the exact value "off" (any
// case) opts out — a typo must not change routing.
func TestStickyOffOverrideUnknownValueIgnored(t *testing.T) {
	p, base := scheduleSourceFixture(t)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

	if code := postScheduleProbe(t, base+"/v1/chat/completions", body, "s1", ""); code != 200 {
		t.Fatalf("parking request status = %d, want 200", code)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 1)
	if code := postScheduleProbe(t, base+"/v1/chat/completions", strings.Replace(body, "hi", "hi-typo", 1), "s1", "no"); code != 200 {
		t.Fatalf("typo request status = %d, want 200", code)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 2)
	records := allRecords(t, p.reqLog.Directory())
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	latest := recordContaining(t, records, "hi-typo")
	if latest.Schedule == nil || latest.Schedule.Source != "sticky" {
		t.Fatalf("typo record schedule = %+v, want sticky (unknown override values are ignored)", latest.Schedule)
	}
}

// TestForceProviderDoesNotWriteSticky: a force-provider override is a one-shot
// intent for THIS request, never an affinity signal. Scheduling a
// force-narrowed chain must not commit the forced provider into any sticky
// slot: the session-keyed one (a forced probe would hijack the conversation's
// binding) nor the route-keyed fallback (sessionless force traffic shares that
// slot with every other sessionless client — the write would drag them all
// onto the forced provider for a full dwell).
func TestForceProviderDoesNotWriteSticky(t *testing.T) {
	p, base := scheduleSourceFixture(t)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

	// Park a session binding first (fixture quotas rank provider b first).
	if code := postScheduleProbe(t, base+"/v1/chat/completions", body, "s1", ""); code != 200 {
		t.Fatalf("parking request status = %d, want 200", code)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 1)
	key := runtimestate.StickyKey("s1", "m")
	parked, ok := p.runtimeState.Sticky(key)
	if !ok || parked.Provider == "" {
		t.Fatalf("session binding after first request = %+v (ok=%v), want a committed park", parked, ok)
	}
	parkedSince := parked.Since

	// Forced request carrying that session: the binding must survive
	// untouched — same provider, same Since, no hijack onto "a".
	forced, _ := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(strings.Replace(body, "hi", "hi-forced", 1)))
	forced.Header.Set("Content-Type", "application/json")
	forced.Header.Set("x-claude-code-session-id", "s1")
	forced.Header.Set("x-mp-force-provider", "a")
	resp, err := http.DefaultClient.Do(forced)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("session forced request status = %d, want 200", resp.StatusCode)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 2)
	entry, ok := p.runtimeState.Sticky(key)
	if !ok || entry.Provider != parked.Provider || !entry.Since.Equal(parkedSince) {
		t.Fatalf("session binding after forced request = %+v (ok=%v), want unchanged %+v (no hijack onto forced provider)", entry, ok, parked)
	}

	// Sessionless forced request: must not create the route-key binding at all
	// — that slot is shared with every sessionless client on the route.
	forcedAnon, _ := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(strings.Replace(body, "hi", "hi-anon-forced", 1)))
	forcedAnon.Header.Set("Content-Type", "application/json")
	forcedAnon.Header.Set("x-mp-force-provider", "a")
	resp2, err := http.DefaultClient.Do(forcedAnon)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("sessionless forced request status = %d, want 200", resp2.StatusCode)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 3)
	if entry, ok := p.runtimeState.Sticky("m"); ok {
		t.Fatalf("route-key sticky written by the forced request: %+v — sessionless force traffic must not park the shared slot on the forced provider", entry)
	}
}

// TestDebugRoutePreviewMatchesForceProviderRules: the /debug/route preview
// carries the force-provider rules of the live path. A session parked on one
// provider previews a request forced to the other as force → that provider —
// the same schedule.source the real request logs — instead of reporting an
// engine ranking of the narrowed chain.
func TestDebugRoutePreviewMatchesForceProviderRules(t *testing.T) {
	p, base := scheduleSourceFixture(t)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	if code := postScheduleProbe(t, base+"/v1/chat/completions", body, "s1", ""); code != 200 {
		t.Fatalf("parking request status = %d, want 200", code)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 1)
	preview := func(forced string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/debug/route", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-claude-code-session-id", "s1")
		if forced != "" {
			req.Header.Set("x-mp-force-provider", forced)
		}
		rec := httptest.NewRecorder()
		p.Handler(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("preview status = %d, body = %s", rec.Code, rec.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("preview json: %v, body = %s", err, rec.Body)
		}
		return out
	}
	first := func(out map[string]any) string {
		t.Helper()
		ordered, _ := out["ordered"].([]any)
		if len(ordered) == 0 {
			t.Fatalf("preview has no ordered targets: %v", out)
		}
		return ordered[0].(map[string]any)["provider"].(string)
	}

	// Control: without the override the parked session previews as sticky.
	if parked := preview(""); parked["schedule_source"] != "sticky" || first(parked) != "b" {
		t.Fatalf("parked preview = source %v ordered %v, want sticky on b", parked["schedule_source"], parked["ordered"])
	}
	forced := preview("a")
	if ordered, _ := forced["ordered"].([]any); len(ordered) != 1 {
		t.Fatalf("forced preview ordered = %v, want the narrowed single target", forced["ordered"])
	}
	if forced["schedule_source"] != "force" || first(forced) != "a" {
		t.Fatalf("forced preview = source %v ordered %v, want force on a", forced["schedule_source"], forced["ordered"])
	}
}

// TestScheduleSourceForceVocabulary: forward cannot import runtime, so its
// force constant is pinned equal here — the two vocabularies must never
// drift apart.
func TestScheduleSourceForceVocabulary(t *testing.T) {
	if forward.ScheduleSourceForce != runtimestate.ScheduleSourceForce {
		t.Fatalf("forward.ScheduleSourceForce = %q, runtime.ScheduleSourceForce = %q — vocabulary drifted",
			forward.ScheduleSourceForce, runtimestate.ScheduleSourceForce)
	}
}

// TestInvalidSessionHeaderFallsBackToRouteKey: a malformed session header
// (oversized / control bytes) is treated as NO session — the sticky falls
// back to the bare route key instead of grouping under a mangled identity.
func TestInvalidSessionHeaderFallsBackToRouteKey(t *testing.T) {
	p, base := scheduleSourceFixture(t)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

	if code := postScheduleProbe(t, base+"/v1/chat/completions", body, strings.Repeat("x", 300), ""); code != 200 {
		t.Fatalf("oversized-session request status = %d, want 200", code)
	}
	dash := p.runtimeState.Dashboard(time.Now())
	for key := range dash.Sticky {
		if strings.HasPrefix(key, strings.Repeat("x", 256)) {
			t.Fatalf("oversized session key entered the sticky map: %q", key)
		}
	}
	if entry, ok := dash.Sticky["m"]; !ok || entry.Provider == "" {
		t.Fatalf("route-key sticky = %+v (ok=%v), want the sessionless fallback binding", entry, ok)
	}

	// Control bytes cannot cross a real HTTP client (net/http rejects the
	// header), so drive the forward handler directly — the hygiene contract
	// is about what the PIPELINE accepts, not what a spec-conforming client
	// can send.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-claude-code-session-id", "bad\x00session")
	w := httptest.NewRecorder()
	p.forward("openai", w, req, nextRequestID())
	if w.Code != 200 {
		t.Fatalf("control-byte-session forward status = %d, want 200", w.Code)
	}
	for key := range p.runtimeState.Dashboard(time.Now()).Sticky {
		if strings.Contains(key, "bad\x00session") {
			t.Fatalf("control-byte session key entered the sticky map: %q", key)
		}
	}
}
