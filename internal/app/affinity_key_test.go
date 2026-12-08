// affinity_key_test.go — composition coverage for the routing-sticky key at
// the forward boundary: spec-conforming OpenAI clients carry their session in
// the body (prompt_cache_key) and send no x-claude-code-session-id; a
// load_balance route must park them like header-bearing sessions instead of
// rotating every request. The key precedence itself is pinned in
// internal/forward; this file proves the production schedule seam honors it,
// and that a binding's dwell clock starts when the response ends.
package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/requestlog"
	runtimestate "model-proxy/internal/runtime"
)

// holdGate lets a fixture upstream hold one request mid-response until the
// test releases it (channel hand-off, no timing).
type holdGate struct {
	hit     chan struct{} // one token when the held request reaches the upstream
	release chan struct{} // closed by the test to let the response finish
}

// bodySessionFixture builds a load_balance route over three providers with a
// request logger; the shared upstream answers 200, holding any request that
// carries the "dwell-hold" marker until hold.release closes (nil hold = no
// holding).
func bodySessionFixture(t *testing.T, hold *holdGate) (*Proxy, string) {
	t.Helper()
	return stickyFixture(t, hold, map[string]string{"m": configdomain.RouteStrategyLoadBalance})
}

// stickyFixture is bodySessionFixture with the route's strategy chosen by the
// caller (nil = the default quota ranking, where a sessionless request parks
// on the bare route key).
func stickyFixture(t *testing.T, hold *holdGate, strategies map[string]string) (*Proxy, string) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold != nil {
			raw, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if strings.Contains(string(raw), "dwell-hold") {
				hold.hit <- struct{}{}
				<-hold.release
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(upstream.Close)

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {Provider: testProviderID, OpenAIBaseURL: upstream.URL},
			"b": {Provider: testProviderID, OpenAIBaseURL: upstream.URL},
			"c": {Provider: testProviderID, OpenAIBaseURL: upstream.URL},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m": {{Provider: "a", Model: "m"}, {Provider: "b", Model: "m"}, {Provider: "c", Model: "m"}},
		},
		RouteStrategies: strategies,
	}
	p := newTestProxy(t, cfg)
	p.providers["a"] = &testProv{key: "ka"}
	p.providers["b"] = &testProv{key: "kb"}
	p.providers["c"] = &testProv{key: "kc"}

	logDir := t.TempDir()
	p.reqLog = requestlog.New(requestlog.Options{Directory: logDir, MaxFileSize: 1 << 20, MaxBodyBytes: 1 << 10})
	p.reqLogStarted = p.lifecycle.Run(func(<-chan struct{}) { p.reqLog.Run() })
	t.Cleanup(p.Close)

	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(px.Close)
	return p, px.URL
}

// postBodySessionErr posts one chat request carrying the marker and, when key
// is non-empty, prompt_cache_key — with no session header at all (an empty key
// sends no body session field either: a sessionless request). It is the
// goroutine-safe form (no testing.T use) for requests driven from a goroutine.
func postBodySessionErr(base, marker, key string) error {
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, marker)
	if key != "" {
		body = fmt.Sprintf(`{"model":"m","prompt_cache_key":%q,"messages":[{"role":"user","content":%q}]}`, key, marker)
	}
	resp, err := http.Post(base+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status = %d, want 200", marker, resp.StatusCode)
	}
	return nil
}

func postBodySession(t *testing.T, base, marker, key string) {
	t.Helper()
	if err := postBodySessionErr(base, marker, key); err != nil {
		t.Fatal(err)
	}
}

// TestLoadBalanceStickyKeyFromBodySession: without x-claude-code-session-id
// the body's prompt_cache_key is the session — the same key parks on the
// provider its first request took (source sticky), a different key rotates
// to the next slot. Before the fix every request was sessionless: all four
// rotated (a, b, c, a) with source load_balance.
func TestLoadBalanceStickyKeyFromBodySession(t *testing.T) {
	p, base := bodySessionFixture(t, nil)
	steps := []struct{ marker, key, source, provider string }{
		{"body-session-first", "pck-1", "load_balance", "a"},
		{"body-session-same-key", "pck-1", "sticky", "a"},
		{"body-session-other-key", "pck-2", "load_balance", "b"},
		{"body-session-back-to-first", "pck-1", "sticky", "a"},
	}
	for _, step := range steps {
		postBodySession(t, base, step.marker, step.key)
	}
	awaitRecordCount(t, p.reqLog.Directory(), len(steps))
	records := allRecords(t, p.reqLog.Directory())
	if len(records) != len(steps) {
		t.Fatalf("got %d records, want one per request (%d)", len(records), len(steps))
	}
	for _, step := range steps {
		rec := recordContaining(t, records, step.marker)
		if rec.Schedule == nil || rec.Schedule.Source != step.source || rec.Provider != step.provider {
			t.Fatalf("%s: got schedule=%+v provider=%q, want %s/%s", step.marker, rec.Schedule, rec.Provider, step.source, step.provider)
		}
	}
}

// TestDebugRoutePreviewBindsOnBodySession: the /debug/route preview derives
// the same affinity key as the forward path — a body-session request previews
// as parked on the provider its real request took, instead of previewing an
// unrelated rotation slot.
func TestDebugRoutePreviewBindsOnBodySession(t *testing.T) {
	p, base := bodySessionFixture(t, nil)
	postBodySession(t, base, "body-session-park", "pck-1")
	awaitRecordCount(t, p.reqLog.Directory(), 1)

	body := `{"model":"m","prompt_cache_key":"pck-1","messages":[{"role":"user","content":"preview"}]}`
	resp, err := http.Post(base+"/debug/route?proto=openai", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		SessionKey     string           `json:"session_key"`
		ScheduleSource string           `json:"schedule_source"`
		Ordered        []map[string]any `json:"ordered"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("preview json: %v", err)
	}
	if resp.StatusCode != http.StatusOK || len(out.Ordered) == 0 {
		t.Fatalf("preview status = %d ordered = %v, want 200 with a chain", resp.StatusCode, out.Ordered)
	}
	if out.SessionKey != "pck-1" || out.ScheduleSource != "sticky" || out.Ordered[0]["provider"] != "a" {
		t.Fatalf("preview = session_key %q source %q first %v, want the pck-1 binding on a (sticky)", out.SessionKey, out.ScheduleSource, out.Ordered[0]["provider"])
	}
}

// TestStickyDwellStartsAtResponseEnd: a response that outlasts the dwell
// must not expire its own conversation. The binding is re-stamped when the
// response ends, so the next turn of the same session still finds it parked
// (source sticky). Before the fix the stamp stayed at schedule time and the
// next decision swept the entry as idle, re-rotating the session.
func TestStickyDwellStartsAtResponseEnd(t *testing.T) {
	hold := &holdGate{hit: make(chan struct{}, 1), release: make(chan struct{})}
	p, base := bodySessionFixture(t, hold)
	postBodySession(t, base, "dwell-park", "pck-1")
	awaitRecordCount(t, p.reqLog.Directory(), 1)
	key := runtimestate.StickyKey("pck-1", "m")
	parked, ok := p.runtimeState.Sticky(key)
	if !ok || parked.Provider == "" {
		t.Fatalf("binding after the parking request = %+v (ok=%v)", parked, ok)
	}

	// The second request of the session is mid-response on its parked slot.
	done := make(chan error, 1)
	go func() { done <- postBodySessionErr(base, "dwell-hold", "pck-1") }()
	<-hold.hit
	// The response has outlasted any dwell: the binding's stamp is two days
	// old while the request is still in flight.
	stale := time.Now().Add(-48 * time.Hour)
	p.runtimeState.SetSticky(key, runtimestate.Sticky{Provider: parked.Provider, Since: stale}, 1)
	close(hold.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 2)

	entry, ok := p.runtimeState.Sticky(key)
	if !ok || !entry.Since.After(stale.Add(47*time.Hour)) {
		t.Fatalf("binding after the long response = %+v (ok=%v), want its stamp moved to the response's end", entry, ok)
	}

	postBodySession(t, base, "dwell-after-long-response", "pck-1")
	awaitRecordCount(t, p.reqLog.Directory(), 3)
	rec := recordContaining(t, allRecords(t, p.reqLog.Directory()), "dwell-after-long-response")
	if rec.Schedule == nil || rec.Schedule.Source != "sticky" || rec.Provider != parked.Provider {
		t.Fatalf("turn after the long response: schedule=%+v provider=%q, want sticky on %q", rec.Schedule, rec.Provider, parked.Provider)
	}
}

// TestStickyDwellRouteKeyedBindingStampedAtResponseEnd: a request with no
// session key binds the bare route key. Only the request that (re)selects
// that binding writes it, and its dwell then counts from THAT response's end —
// the same idle-time clock as a session binding — while the requests that
// merely keep the binding never move it.
func TestStickyDwellRouteKeyedBindingStampedAtResponseEnd(t *testing.T) {
	hold := &holdGate{hit: make(chan struct{}, 1), release: make(chan struct{})}
	// Quota ranking: sessionless traffic parks on the route key (load_balance
	// rotates sessionless requests instead and writes no binding).
	p, base := stickyFixture(t, hold, nil)

	// The binding request is mid-response on the provider it just bound.
	done := make(chan error, 1)
	go func() { done <- postBodySessionErr(base, "dwell-hold-route-key", "") }()
	<-hold.hit
	parked, ok := p.runtimeState.Sticky("m")
	if !ok || parked.Provider == "" {
		t.Fatalf("route-keyed binding while the binding request is in flight = %+v (ok=%v)", parked, ok)
	}
	// The binding's stamp is two days old while the response is still running.
	stale := time.Now().Add(-48 * time.Hour)
	p.runtimeState.SetSticky("m", runtimestate.Sticky{Provider: parked.Provider, Since: stale}, 1)
	close(hold.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	awaitRecordCount(t, p.reqLog.Directory(), 1)
	stamped, ok := p.runtimeState.Sticky("m")
	if !ok || stamped.Provider != parked.Provider || !stamped.Since.After(stale.Add(47*time.Hour)) {
		t.Fatalf("route-keyed binding after the response = %+v (ok=%v), want its stamp moved to the response's end", stamped, ok)
	}

	// A request that merely keeps the binding writes nothing and moves nothing.
	postBodySession(t, base, "route-key-kept-turn", "")
	awaitRecordCount(t, p.reqLog.Directory(), 2)
	kept, ok := p.runtimeState.Sticky("m")
	if !ok || !kept.Since.Equal(stamped.Since) {
		t.Fatalf("route-keyed binding after a kept request = %+v (ok=%v), want the stamp unchanged at %v", kept, ok, stamped.Since)
	}
	rec := recordContaining(t, allRecords(t, p.reqLog.Directory()), "route-key-kept-turn")
	if rec.Schedule == nil || rec.Schedule.Source != "sticky" || rec.Provider != parked.Provider {
		t.Fatalf("kept turn: schedule=%+v provider=%q, want sticky on %q", rec.Schedule, rec.Provider, parked.Provider)
	}
}
