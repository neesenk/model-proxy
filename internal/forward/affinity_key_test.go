// affinity_key_test.go — the routing-sticky (affinity) key derived at the
// forward boundary: x-claude-code-session-id first, then the body's
// conversation-grade spec fields, then the other allowlisted session
// headers, then metadata.user_id. The trusted session key (guard, latch,
// repeat turn) stays the header alone.
package forward

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
)

// affinityScheduleKeys serves one openai-protocol request through the harness
// (single target answering 200) and returns the sessionKey of every
// scheduling-port call, in call order.
func affinityScheduleKeys(t *testing.T, headers map[string]string, body string) []string {
	t.Helper()
	h := newHarness()
	up := newFakeUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	})
	var keys []string
	h.svc.Schedule = func(_ *Config, _ map[string]string, _, sessionKey string, _ bool, targets []RouteTarget, _ map[string]bool, _ uint64) ([]RouteTarget, string, string) {
		keys = append(keys, sessionKey)
		return targets, "", ""
	}
	snap := h.snapshot(&Config{
		Providers: map[string]Provider{"a": {Provider: "test-static", OpenAIBaseURL: up.srv.URL}},
		Routes:    map[string][]RouteTarget{"m": {{Provider: "a", Model: "m"}}},
	})
	w := h.serve(snap, "openai", "/v1/chat/completions", body, headers)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body)
	}
	return keys
}

// TestScheduleReceivesAffinityKey pins the affinity-key precedence at the
// scheduling port. Before the fix the port only ever saw
// x-claude-code-session-id, so spec-conforming OpenAI/Anthropic clients
// (session id in the body) were sessionless and — under load_balance —
// rotated per request.
func TestScheduleReceivesAffinityKey(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		body    string
		want    string
	}{
		{name: "trusted header", headers: map[string]string{"x-claude-code-session-id": "hdr-1"}, body: `{"model":"m","prompt_cache_key":"pck-1"}`, want: "hdr-1"},
		{name: "prompt_cache_key", body: `{"model":"m","prompt_cache_key":"pck-1"}`, want: "pck-1"},
		{name: "client_metadata.session_id outranks prompt_cache_key", body: `{"model":"m","client_metadata":{"session_id":"codex-1"},"prompt_cache_key":"pck-1"}`, want: "codex-1"},
		{name: "conversation field outranks a native session header", headers: map[string]string{"x-session-id": "native-1"}, body: `{"model":"m","prompt_cache_key":"pck-1"}`, want: "pck-1"},
		{name: "native session header outranks metadata.user_id", headers: map[string]string{"x-session-id": "native-1"}, body: `{"model":"m","metadata":{"user_id":"user-9"}}`, want: "native-1"},
		{name: "metadata.user_id alone", body: `{"model":"m","metadata":{"user_id":"user-9"}}`, want: "user-9"},
		{name: "malformed native header is skipped", headers: map[string]string{"x-session-id": strings.Repeat("x", 300), "x-opencode-session": "opencode-1"}, body: `{"model":"m"}`, want: "opencode-1"},
		{name: "no identity anywhere", body: `{"model":"m","messages":[]}`, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := affinityScheduleKeys(t, tc.headers, tc.body)
			if len(keys) != 1 || keys[0] != tc.want {
				t.Fatalf("schedule session keys = %q, want [%q]", keys, tc.want)
			}
		})
	}
}

// TestCrossRouteScheduleReceivesAffinityKey: the request-aware planner's
// cross-route pool is scheduled under the same affinity key as the route's
// own chain (both the "m" schedule and the synthetic "m#req" pool), so a
// rerouted conversation keeps one binding identity across both.
func TestCrossRouteScheduleReceivesAffinityKey(t *testing.T) {
	h := newHarness()
	upstreams := map[string]*fakeUpstream{}
	providers := map[string]Provider{}
	for _, name := range []string{"a", "b", "x", "y"} {
		upstreams[name] = newFakeUpstream(t, r6AnthropicOKResponder("ok-"+name))
		providers[name] = Provider{AnthropicBaseURL: upstreams[name].srv.URL, Provider: "test-static"}
	}
	var calls []string
	h.svc.Schedule = func(_ *Config, _ map[string]string, exposed, sessionKey string, _ bool, targets []RouteTarget, _ map[string]bool, _ uint64) ([]RouteTarget, string, string) {
		calls = append(calls, exposed+"="+sessionKey)
		return targets, "", ""
	}
	snap := h.snapshot(&Config{
		Providers: providers,
		Routes: map[string][]RouteTarget{
			"m": {{Provider: "a", Model: "ma"}, {Provider: "b", Model: "mb"}},
			"n": {{Provider: "x", Model: "mx"}, {Provider: "y", Model: "my"}},
		},
	})
	snap.Catalog = r6RerouteCatalog()
	body := strings.Replace(r6ImageRequest, `{"model":"m",`, `{"model":"m","prompt_cache_key":"pck-x",`, 1)
	w := h.serve(snap, "anthropic", "/v1/messages", body, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body)
	}
	want := []string{"m=pck-x", "m#req=pck-x"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("schedule calls = %q, want %q", calls, want)
	}
}

// TestLatchStaysOnTrustedSession: the escalation latch is keyed by the
// TRUSTED session only. A request whose identity lives in the body gets
// affinity for scheduling but never a latch entry; the same failure with the
// header does latch.
func TestLatchStaysOnTrustedSession(t *testing.T) {
	serve := func(t *testing.T, headers map[string]string) *harness {
		t.Helper()
		h := newHarness()
		up := newFakeUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "down", http.StatusServiceUnavailable)
		})
		cfg := &Config{
			Providers: map[string]Provider{"a": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
			Routes:    map[string][]RouteTarget{"m": {{Provider: "a", Model: "m"}}},
			RoutePolicies: map[string]RoutePolicy{"m": {
				Escalation: &configdomain.EscalationConfig{BadSignals: []string{"upstream_error"}, Consecutive: 1, Target: RouteTarget{Provider: "a", Model: "m"}},
			}},
		}
		h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", `{"model":"m","prompt_cache_key":"pck-1","messages":[{"role":"user","content":"hi"}]}`, headers)
		return h
	}

	bodyOnly := serve(t, nil)
	if _, ok := bodyOnly.state.LatchValue("pck-1", "m"); ok {
		t.Fatal("body-derived identity must not key the latch")
	}

	withHeader := serve(t, map[string]string{"x-claude-code-session-id": "hdr-1"})
	if latch, ok := withHeader.state.LatchValue("hdr-1", "m"); !ok || latch.Target != "a/m" {
		t.Fatalf("trusted-header latch = %+v (ok=%v), want the escalation target", latch, ok)
	}
}

// stickyRefresh is one RefreshSticky call the pipeline made on the harness's
// RouteState.
type stickyRefresh struct {
	exposed, sessionKey, provider string
	scheduledAt, now              time.Time
}

// TestServeRefreshesReportedBindingAtResponseEnd: the scheduling port reports
// the binding it wrote (third return); when the request ends the pipeline
// re-stamps exactly that (route, session, provider) through RouteState, so
// the dwell clock starts at the response's end. A port that wrote nothing
// (x-mp-sticky: off, force-provider) gives the pipeline nothing to refresh.
func TestServeRefreshesReportedBindingAtResponseEnd(t *testing.T) {
	cases := []struct {
		name      string
		headers   map[string]string
		stickyTo  string
		wantCalls int
	}{
		{name: "reported binding is refreshed", headers: map[string]string{"x-claude-code-session-id": "s1"}, stickyTo: "a", wantCalls: 1},
		{name: "nothing written, nothing refreshed", headers: map[string]string{"x-claude-code-session-id": "s1", "x-mp-sticky": "off"}, wantCalls: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness()
			up := newFakeUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
			})
			h.svc.Schedule = func(_ *Config, _ map[string]string, _, _ string, _ bool, targets []RouteTarget, _ map[string]bool, _ uint64) ([]RouteTarget, string, string) {
				return targets, "", tc.stickyTo
			}
			snap := h.snapshot(&Config{
				Providers: map[string]Provider{"a": {Provider: "test-static", OpenAIBaseURL: up.srv.URL}},
				Routes:    map[string][]RouteTarget{"m": {{Provider: "a", Model: "m"}}},
			})
			before := time.Now()
			w := h.serve(snap, "openai", "/v1/chat/completions", `{"model":"m","messages":[]}`, tc.headers)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body)
			}
			calls := h.state.refreshed()
			if len(calls) != tc.wantCalls {
				t.Fatalf("refresh calls = %+v, want %d", calls, tc.wantCalls)
			}
			if tc.wantCalls == 0 {
				return
			}
			call := calls[0]
			if call.exposed != "m" || call.sessionKey != "s1" || call.provider != "a" {
				t.Fatalf("refresh = %+v, want route m / session s1 / provider a", call)
			}
			if call.scheduledAt.Before(before) || call.now.Before(call.scheduledAt) {
				t.Fatalf("refresh scheduled at %v / stamped %v around a request that started %v: the stamp must be the response's end", call.scheduledAt, call.now, before)
			}
		})
	}
}
