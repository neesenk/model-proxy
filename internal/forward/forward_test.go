package forward

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/protocol"
	"model-proxy/internal/provider"
	runtimedomain "model-proxy/internal/runtime"
)

func openaiOKResponder(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"id":"chatcmpl_1","choices":[{"index":0,"message":{"role":"assistant","content":`+strconv_(text)+`},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	}
}

func strconv_(s string) string {
	return `"` + s + `"`
}

func openaiChatBody() string {
	return `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
}

// TestServeHappyPathCommit: a routed openai request reaches the upstream,
// commits its 2xx and closes the live event pair.
func TestServeHappyPathCommit(t *testing.T) {
	up := newFakeUpstream(t, openaiOKResponder("hello"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:    map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "hello") {
		t.Fatalf("body missing upstream content: %s", w.Body.String())
	}
	if !strings.Contains(up.lastBody(), "real-model") {
		t.Errorf("upstream body missing rewritten model: %s", up.lastBody())
	}
	// The commit end event is published by the app-side Effects adapter
	// (targetExecutionEffects), not by the pipeline — here the fake effects
	// sink observes the commit through the port.
	if h.fx.committed != 1 {
		t.Errorf("effects committed = %d, want 1", h.fx.committed)
	}
	if h.gate.successes["up"] != 1 {
		t.Errorf("gate successes = %d, want 1", h.gate.successes["up"])
	}
}

// TestServeRejectsBeforeRouting: the three pre-routing terminals — unreadable
// model field, unrouted model, oversized body — each close with a terminal
// live event and no upstream call.
func TestServeRejectsBeforeRouting(t *testing.T) {
	up := newFakeUpstream(t, openaiOKResponder("hello"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:    map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
	}
	snap := h.snapshot(cfg)

	w := h.serve(snap, "openai", "/v1/chat/completions", `{"nomodel":true}`, nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("missing model status = %d, want 400", w.Code)
	}

	w = h.serve(snap, "openai", "/v1/chat/completions", `{"model":"ghost","messages":[]}`, nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "not found in routes") {
		t.Errorf("unrouted model status = %d body = %s, want 502", w.Code, w.Body.String())
	}

	small := h.snapshot(&Config{
		MaxRequestBodyBytes: 16,
		Providers:           cfg.Providers,
		Routes:              cfg.Routes,
	})
	w = h.serve(small, "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body status = %d, want 413", w.Code)
	}

	if up.hits() != 0 {
		t.Errorf("upstream hits = %d, want 0 (all terminals precede routing)", up.hits())
	}
	if ends := h.endEvents("req-test"); len(ends) != 3 {
		t.Errorf("terminal end events = %d, want 3 (one per terminal)", len(ends))
	}
}

// TestServeClaudeAliasRoute: an anthropic client's claude-* name resolves via
// an explicit alias route; the upstream sees the route's target model (the
// post-claude_mapping alias mechanism).
func TestServeClaudeAliasRoute(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{"up": {AnthropicBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:    map[string][]RouteTarget{"claude-sonnet": {{Provider: "up", Model: "glm-5"}}},
	}
	body := `{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
	w := h.serve(h.snapshot(cfg), "anthropic", "/v1/messages", body, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	if !strings.Contains(up.lastBody(), "glm-5") {
		t.Errorf("upstream body = %s, want alias route target model glm-5", up.lastBody())
	}
	if up.paths[0] != "/v1/messages" {
		t.Errorf("anthropic keeps /v1 prefix: path = %s", up.paths[0])
	}
}

// TestServeProviderPrefixedModel: a "provider/model" called name (no exact
// route key) decomposes — route by the bare model narrowed to the named
// provider; an exact route key named "p/m" still wins; unknown prefixes and
// providers not serving the model 502.
func TestServeProviderPrefixedModel(t *testing.T) {
	upA := newFakeUpstream(t, openaiOKResponder("from-a"))
	upB := newFakeUpstream(t, openaiOKResponder("from-b"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{
			"a": {OpenAIBaseURL: upA.srv.URL, Provider: "test-static"},
			"b": {OpenAIBaseURL: upB.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{
			"glm":  {{Provider: "a", Model: "glm-a"}, {Provider: "b", Model: "glm-b"}},
			"solo": {{Provider: "a", Model: "x"}},
		},
	}
	snap := h.snapshot(cfg)
	chat := func(model string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
	}

	// 1) "b/glm" → only b is hit, upstream sees the target's real model.
	w := h.serve(snap, "openai", "/v1/chat/completions", chat("b/glm"), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "from-b") {
		t.Fatalf("b/glm: status = %d body = %s", w.Code, w.Body.String())
	}
	if upA.hits() != 0 || upB.hits() != 1 {
		t.Errorf("hits a=%d b=%d, want 0/1", upA.hits(), upB.hits())
	}
	if !strings.Contains(upB.lastBody(), "glm-b") {
		t.Errorf("upstream body = %s, want glm-b", upB.lastBody())
	}

	// 2) unknown prefix → treated as a plain (unrouted) model name → 502.
	w = h.serve(snap, "openai", "/v1/chat/completions", chat("ghost/glm"), nil)
	if w.Code != http.StatusBadGateway {
		t.Errorf("ghost/glm: status = %d, want 502", w.Code)
	}

	// 3) provider not serving the model → 502, no upstream call.
	w = h.serve(snap, "openai", "/v1/chat/completions", chat("b/solo"), nil)
	if w.Code != http.StatusBadGateway {
		t.Errorf("b/solo: status = %d, want 502", w.Code)
	}
	if upA.hits() != 0 || upB.hits() != 1 {
		t.Errorf("after misses: hits a=%d b=%d, want 0/1", upA.hits(), upB.hits())
	}

	// 4) an exact route key literally named "b/glm" wins over decomposition.
	cfgExact := &Config{
		Providers: cfg.Providers,
		Routes: map[string][]RouteTarget{
			"glm":   cfg.Routes["glm"],
			"b/glm": {{Provider: "a", Model: "glm-a"}},
		},
	}
	w = h.serve(h.snapshot(cfgExact), "openai", "/v1/chat/completions", chat("b/glm"), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "from-a") {
		t.Errorf("exact route precedence: status = %d body = %s, want from-a", w.Code, w.Body.String())
	}
}

// TestServeOpenAIStripsV1Prefix: an openai client path loses its /v1 prefix
// (the provider base URL carries its own version segment).
func TestServeOpenAIStripsV1Prefix(t *testing.T) {
	up := newFakeUpstream(t, openaiOKResponder("hello"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL + "/v3", Provider: "test-static"}},
		Routes:    map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body.String())
	}
	if up.paths[0] != "/v3/chat/completions" {
		t.Errorf("path = %s, want /v3/chat/completions (/v1 stripped)", up.paths[0])
	}
}

// TestForceProviderDisabledTarget400: a force-provider naming a target the
// operator disabled is a distinct 400 from the typo case — the message must
// say "disabled" so `replay --to` / debugging doesn't chase a routing typo
// that isn't there. Hard-fail either way (pin/force never fails over), and
// neither the disabled target nor the route's other providers are called.
func TestForceProviderDisabledTarget400(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	other := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{
			"up":    {OpenAIBaseURL: up.srv.URL, Provider: "test-static"},
			"other": {OpenAIBaseURL: other.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{"m": {{Provider: "up", Model: "mm"}, {Provider: "other", Model: "mm"}}},
	}
	snap := h.snapshot(cfg)
	h.state.disabled = map[string]bool{"up": true}
	w := h.serve(snap, "openai", "/v1/chat/completions", openaiChatBody(), map[string]string{"x-mp-force-provider": "up"})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "is disabled for model") {
		t.Errorf("force-provider disabled status = %d body = %s, want 400 with the disabled attribution", w.Code, w.Body.String())
	}
	if up.hits() != 0 || other.hits() != 0 {
		t.Errorf("upstream hits = up:%d other:%d, want 0/0 (400 before any dispatch)", up.hits(), other.hits())
	}
	// A name that was never a target of the route keeps the typo message.
	w = h.serve(snap, "openai", "/v1/chat/completions", openaiChatBody(), map[string]string{"x-mp-force-provider": "typo"})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "is not a target") {
		t.Errorf("force-provider typo status = %d body = %s, want 400 not-a-target", w.Code, w.Body.String())
	}
}

// TestServeAllTargetsHardFail502: every target failing hard ends in an honest
// 502 with a closing end event (and agent failure attribution).
func TestServeAllTargetsHardFail502(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:    map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "all targets failed") {
		t.Fatalf("status = %d body = %s, want 502", w.Code, w.Body.String())
	}
	if ends := h.endEvents("req-test"); len(ends) != 1 || ends[0].Status != 502 {
		t.Errorf("end events = %+v, want one 502", ends)
	}
	if h.gate.failures["up"] == 0 {
		t.Error("provider failure never recorded on the gate")
	}
}

// TestServeRateLimitedTerminal429: a pure rate-limit failure class answers 429
// with Retry-After when the earliest recovery is beyond the wait window.
func TestServeRateLimitedTerminal429(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	h := newHarness()
	h.state.allRateLimited = true
	h.state.earliestIn = 2 * time.Minute
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "1ms"},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d body = %s, want 429", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("429 terminal must carry Retry-After")
	}
	if _, ok := h.gate.rateLimits["up"]; !ok {
		t.Error("rate limit never recorded on the gate")
	}
}

// TestServeCooldownWaitRetryThenCommit: when every target is cooling and the
// earliest recovery is inside retry_wait, the pipeline waits it out and
// re-runs the pass instead of erroring immediately.
func TestServeCooldownWaitRetryThenCommit(t *testing.T) {
	var hits int
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		openaiOKResponder("recovered")(w, r)
	})
	h := newHarness()
	h.state.allDown = true
	h.state.allRateLimited = true
	h.state.earliestIn = 25 * time.Millisecond
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "2s"},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "recovered") {
		t.Fatalf("status = %d body = %s, want the post-wait commit", w.Code, w.Body.String())
	}
	if up.hits() != 2 {
		t.Errorf("upstream hits = %d, want 2 (failed pass + retried pass)", up.hits())
	}
}

// TestServeClientGoneDuringCooldownWait: a client disconnect during the wait
// aborts the retry loop with a 499 live event and no written status.
func TestServeClientGoneDuringCooldownWait(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTooManyRequests) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newHarness()
	h.state.allDown = true
	h.state.allRateLimited = true
	h.state.earliestIn = time.Minute
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "1h"},
	}
	snap := h.snapshot(cfg)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(openaiChatBody())).WithContext(ctx)
	w := httptest.NewRecorder()
	// Cancel deterministically once Serve enters the cooldown wait (after
	// trying the upstream once and reading EarliestCooldown) instead of a 20ms sleep.
	state := &cancelOnCooldownRead{fakeRouteState: h.state, onRead: cancel}
	Serve(h.svc, state, snap, "openai", w, r, "req-gone")
	if got := up.hits(); got != 1 {
		t.Errorf("upstream hits = %d, want 1 (cancel must happen during cooldown wait, not before the hop)", got)
	}
	ends := h.endEvents("req-gone")
	if len(ends) != 1 || ends[0].Status != statusClientGone {
		t.Errorf("end events = %+v, want one 499 (client closed)", ends)
	}
}

// TestServeRecoveredUntriedRetriesImmediately: the TOCTOU path — a cooled-down
// target recovered mid-pass but was never tried — re-runs the pass at once.
func TestServeRecoveredUntriedRetriesImmediately(t *testing.T) {
	var hits int
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		openaiOKResponder("second-pass")(w, r)
	})
	h := newHarness()
	h.state.recoveredUntried = true
	cfg := &Config{
		Providers:  map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "1s"},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "second-pass") {
		t.Fatalf("status = %d body = %s, want the immediate-retry commit", w.Code, w.Body.String())
	}
}

// TestServeFailoverToSecondTarget: the first target failing hard falls through
// to the next route target in order.
func TestServeFailoverToSecondTarget(t *testing.T) {
	bad := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	good := newFakeUpstream(t, openaiOKResponder("fallback"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{
			"bad":  {OpenAIBaseURL: bad.srv.URL, Provider: "test-static"},
			"good": {OpenAIBaseURL: good.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{"m": {{Provider: "bad", Model: "x"}, {Provider: "good", Model: "y"}}},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fallback") {
		t.Fatalf("status = %d body = %s, want the fallback commit", w.Code, w.Body.String())
	}
	if bad.hits() != 1 || good.hits() != 1 {
		t.Errorf("hits bad=%d good=%d, want 1/1", bad.hits(), good.hits())
	}
}

// TestServeUnknownProviderTargetSkipped: a target naming an unknown provider is
// skipped at plan time; with no servable target the pass ends in 502.
func TestServeUnknownProviderTargetSkipped(t *testing.T) {
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{},
		Routes:    map[string][]RouteTarget{"m": {{Provider: "ghost", Model: "x"}}},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (no servable target)", w.Code)
	}
}

// TestServeConversionUnsupportedFailsClosed400: an unconvertible client
// feature (n>1 for an anthropic backend) fails closed with the unsupported
// conversion 400 — the unconverted body never reaches the backend.
func TestServeConversionUnsupportedFailsClosed400(t *testing.T) {
	up := newFakeUpstream(t, openaiOKResponder("never"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{"up": {AnthropicBaseURL: up.srv.URL, Provider: "test-static"}},
		Routes:    map[string][]RouteTarget{"m": {{Provider: "up", Model: "real-model", Protocol: "anthropic"}}},
	}
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"n":2}`
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", body, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %s, want 400 unsupported conversion", w.Code, w.Body.String())
	}
	if up.hits() != 0 {
		t.Errorf("upstream hits = %d, want 0 (fail closed before send)", up.hits())
	}
}

// TestForceProvider (moved from app): header wins over query; nil-safe.
func TestForceProvider(t *testing.T) {
	request := &http.Request{
		Header: http.Header{"X-Mp-Force-Provider": []string{"header-provider"}},
		URL:    &url.URL{RawQuery: "force_provider=query-provider"},
	}
	if got := ForcedProviderFromRequest(request); got != "header-provider" {
		t.Errorf("header precedence = %q, want header-provider", got)
	}
	request.Header.Del("x-mp-force-provider")
	if got := ForcedProviderFromRequest(request); got != "query-provider" {
		t.Errorf("query fallback = %q, want query-provider", got)
	}
	if got := ForcedProviderFromRequest(nil); got != "" {
		t.Errorf("nil request = %q, want empty", got)
	}
	if got := ForcedProviderFromRequest(&http.Request{}); got != "" {
		t.Errorf("nil URL = %q, want empty", got)
	}
}

// TestScheduleForceRules: the two force-provider rules the live path and the
// /debug/route preview share. A forced request opts out of session affinity
// exactly like x-mp-sticky: off, and its schedule source of record is the
// override, never the engine that ranked the narrowed chain.
func TestScheduleForceRules(t *testing.T) {
	for _, tc := range []struct {
		stickyOff, wantOff bool
		forced             string
	}{
		{stickyOff: false, forced: "", wantOff: false},
		{stickyOff: true, forced: "", wantOff: true},
		{stickyOff: false, forced: "a", wantOff: true},
		{stickyOff: true, forced: "a", wantOff: true},
	} {
		if got := ScheduleStickyOff(tc.stickyOff, tc.forced); got != tc.wantOff {
			t.Errorf("ScheduleStickyOff(stickyOff=%v, forced=%q) = %v, want %v", tc.stickyOff, tc.forced, got, tc.wantOff)
		}
	}
	if got := ScheduleSourceOf("quota", "a"); got != ScheduleSourceForce {
		t.Errorf("forced source = %q, want %q", got, ScheduleSourceForce)
	}
	if got := ScheduleSourceOf("sticky", ""); got != "sticky" {
		t.Errorf("unforced source = %q, want the engine's value untouched", got)
	}
}

// TestPublishTerminalEvent: the terminal live event carries the request id,
// detected agent, protocol, exposed name, status, and the session id resolved
// from the configured header allowlist.
func TestPublishTerminalEvent(t *testing.T) {
	h := newHarness()
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	r.Header.Set("User-Agent", "claude-cli/1.0")
	r.Header.Set("x-session-affinity", "sess-1")
	PublishTerminalEvent(h.events, "req-term", r, "anthropic", "glm", 400, configdomain.DefaultSessionHeaders)
	ends := h.endEvents("req-term")
	if len(ends) != 1 {
		t.Fatalf("end events = %+v, want exactly 1", ends)
	}
	e := ends[0]
	if e.Status != 400 || e.Protocol != "anthropic" || e.Exposed != "glm" || e.Agent == "" {
		t.Errorf("event = %+v, want status 400 with proto/exposed/agent", e)
	}
	if e.SessionID != "sess-1" {
		t.Errorf("session id = %q, want sess-1", e.SessionID)
	}
}

// TestServeFailoverLegCarriesFailureEvidence pins the 2026-11-11 incident
// contract end to end: a target whose upstream answers 401 must leave a
// request-log leg row carrying the OBSERVED status (401, not a synthetic
// 502) and the upstream denial body as response_body. Before the fix the leg
// serialized an empty body and a gateway-synthesized 502, so an aqp session
// expiry was indistinguishable from a server fault on the Requests page.
// TestServeFailoverWarnCarriesAttemptStatus: the failover warn line must
// carry the failed leg's HTTP status — a plain 429/5xx leg produces no
// provider-level error line in serve.log, so without the status here a
// serve-log-only investigation cannot answer "why did this target fail".
func TestServeFailoverWarnCarriesAttemptStatus(t *testing.T) {
	bad := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	})
	good := newFakeUpstream(t, openaiOKResponder("fallback"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{
			"bad":  {OpenAIBaseURL: bad.srv.URL, Provider: "test-static"},
			"good": {OpenAIBaseURL: good.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{"m": {{Provider: "bad", Model: "x"}, {Provider: "good", Model: "y"}}},
	}

	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(original)
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	log.SetOutput(original)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fallback") {
		t.Fatalf("status = %d body = %s, want the fallback commit", w.Code, w.Body.String())
	}
	if !strings.Contains(logs.String(), `failed (status 429); trying next`) {
		t.Errorf("failover warn missing the leg status:\n%s", logs.String())
	}
}

func TestServeFailoverLegCarriesFailureEvidence(t *testing.T) {
	bad := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":{"message":"Session expired"}}`))
	})
	good := newFakeUpstream(t, openaiOKResponder("fallback"))
	h := newHarness()
	logDir := t.TempDir()
	reqLog := requestlog.New(requestlog.Options{Directory: logDir, MaxBodyBytes: 1 << 20})
	go reqLog.Run()
	t.Cleanup(reqLog.Shutdown)
	h.svc.ReqLog = reqLog

	cfg := &Config{
		Providers: map[string]Provider{
			"bad":  {OpenAIBaseURL: bad.srv.URL, Provider: "test-static"},
			"good": {OpenAIBaseURL: good.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{"m": {{Provider: "bad", Model: "x"}, {Provider: "good", Model: "y"}}},
	}
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fallback") {
		t.Fatalf("status = %d body = %s, want the fallback commit", w.Code, w.Body.String())
	}
	reqLog.Shutdown()

	idx, err := requestlog.OpenIndex(logDir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	detail, err := idx.Records(requestlog.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	// Committed-row logging is app-owned (internal/app target pipeline) and
	// outside this harness — the leg row written by forward is the contract
	// under test here.
	if len(detail) != 1 || !detail[0].AttemptOnly || detail[0].Provider != "bad" {
		t.Fatalf("records = %+v, want exactly the bad-target leg", detail)
	}
	leg := detail[0]
	if leg.Status != http.StatusUnauthorized {
		t.Errorf("leg status = %d, want 401 (the observed upstream status)", leg.Status)
	}
	if !strings.Contains(leg.ResponseBody, "Session expired") {
		t.Errorf("leg response_body = %q, want the upstream denial as evidence", leg.ResponseBody)
	}
}

// TestServeModelLockedTargetSkipsWithReason: a target whose model is locked
// (an earlier zero-byte 200 recorded the lock) is denied by the pre-dispatch
// model-lock gate. Before the fix that denial logged a bare "failed (status
// 0); trying next" — no reason, and the promised "upstream error:" line never
// exists for gate denials (transport errors carry 502 and log it). The skip
// must name its gate so serve.log answers "why did this target not serve"
// without joining the request log.
func TestServeModelLockedTargetSkipsWithReason(t *testing.T) {
	locked := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	})
	good := newFakeUpstream(t, openaiOKResponder("fallback"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{
			"locked": {OpenAIBaseURL: locked.srv.URL, Provider: "test-static"},
			"good":   {OpenAIBaseURL: good.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{"m": {{Provider: "locked", Model: "x"}, {Provider: "good", Model: "y"}}},
	}
	h.gate.mu.Lock()
	h.gate.modelLockedSet["locked/x"] = true // the real manager sets this from a zero-byte 200
	h.gate.mu.Unlock()

	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(original)
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	log.SetOutput(original)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fallback") {
		t.Fatalf("status = %d (body %s); want 200 served by the fallback", w.Code, w.Body.String())
	}
	if locked.hits() != 0 {
		t.Fatalf("locked upstream hits = %d; the gate must deny before dispatch", locked.hits())
	}
	if !strings.Contains(logs.String(), "skipped (model locked)") {
		t.Fatalf("skip line missing the model-lock reason:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "failed (status 0)") {
		t.Fatalf("gate denial logged as a status-0 failure:\n%s", logs.String())
	}
}

// realManagerState adapts a real runtime.Manager to forward.State so
// executor tests observe actual health/half-open/model-lock/concurrency state.
type realManagerState struct {
	m   *runtimedomain.Manager
	gen uint64
}

func (s *realManagerState) ModelLocked(target RouteTarget, now time.Time) bool {
	return s.m.ModelLocked(target.Provider, target.Model, now)
}
func (s *realManagerState) TakeHalfOpenSlot(name string) bool {
	return s.m.TakeHalfOpenSlot(name, s.gen)
}
func (s *realManagerState) ReleaseHalfOpenSlot(name string) {
	s.m.ReleaseHalfOpenSlot(name, s.gen)
}
func (s *realManagerState) RecordSuccess(target RouteTarget) {
	s.m.RecordSuccess(target.Provider, target.Model, s.gen)
}
func (s *realManagerState) RecordFailure(name string) {
	s.m.RecordFailure(name, 1, time.Minute, 0, s.gen)
}
func (s *realManagerState) RecordGatewayRefusal(name string) {
	s.m.RecordGatewayRefusal(name, 6, time.Minute, s.gen)
}
func (s *realManagerState) RecordCredentialDenied(string, CredentialDenialKind, []byte) {}
func (s *realManagerState) RecordModelFailure(target RouteTarget) {
	s.m.RecordModelFailure(target.Provider, target.Model, 10*time.Minute, s.gen)
}
func (s *realManagerState) RecordRateLimit(name string, decision RateLimitDecision) {
	s.m.RecordRateLimit(name, decision.Until, runtimedomain.RateLimitTransient, s.gen)
}
func (s *realManagerState) RecordConcurrencyLimit(name string, decision RateLimitDecision) (int, bool) {
	return s.m.NoteConcurrencyLimit(name, decision.ConcurrencyLimit, decision.ConcurrencyInflight, s.gen)
}
func (s *realManagerState) NoteConcurrencyRefusal(name string, inflight int, retryWait time.Duration) time.Duration {
	return s.m.NoteConcurrencyRefusal(name, inflight, retryWait, s.gen)
}
func (s *realManagerState) NoteWireResponsesMiss(RouteTarget) {}
func (s *realManagerState) TakeInflight(name string) (InflightSlot, bool) {
	slot, ok := s.m.TakeInflightSlot(name)
	return InflightSlot{Provider: slot.Provider, Level: slot.Level}, ok
}
func (s *realManagerState) ReleaseInflight(slot InflightSlot, outcome InflightOutcome) (int, bool) {
	return s.m.ReleaseInflightSlot(runtimedomain.InflightSlot{Provider: slot.Provider, Level: slot.Level}, runtimedomain.InflightOutcome(outcome))
}

// F1 [P0]: Half-open probe hitting concurrency-type 429 never releases
// halfOpenInFlight, permanently deadlocking the account out of scheduling.
func TestRepro_HalfOpenConcurrency429DeadlocksAccount(t *testing.T) {
	m := &runtimedomain.Manager{}
	m.ReplaceGeneration(1, nil)
	// Trip circuit with a past expiry so the account is in half-open state.
	m.RecordFailure("step-plan", 1, -time.Second, 0, 1)

	state := &realManagerState{m: m, gen: 1}
	resp429 := testResponse(http.StatusTooManyRequests, `{"error":{"message":"concurrency reached, current: 2, limit: 2","type":"rate_limited"}}`)
	doer := &sequenceDoer{responses: []*http.Response{resp429}}

	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	plan := NewPlan(PlanInput{
		Target:          configdomain.RouteTarget{Provider: "step-plan", Model: "step-5"},
		ProviderConfig:  configdomain.Provider{Provider: "step-plan", OpenAIBaseURL: "https://upstream.test"},
		Provider:        &stepPlanTestProvider{},
		ClientProtocol:  protocol.OpenAI,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/chat/completions",
	})
	attempt := NewAttempt(Runtime{}, plan,
		Exchange{Request: req, Writer: httptest.NewRecorder(), Body: []byte(`{"model":"step-5","messages":[]}`)},
		Scope{}, Policy{})

	res := (Executor{Client: doer, State: state}).Execute(attempt)
	if res.Outcome != OutcomeRateLimited {
		t.Fatalf("first attempt outcome = %v, want OutcomeRateLimited", res.Outcome)
	}
	if !m.TakeHalfOpenSlot("step-plan", 1) {
		t.Fatalf("BUG REPRODUCED: halfOpenInFlight leaked after concurrency 429; TakeHalfOpenSlot permanently returns false (account deadlocked)")
	}
}

type stepPlanTestProvider struct{ executorTestProvider }

func (*stepPlanTestProvider) TranslateError(reply provider.UpstreamReply) (provider.Translation, bool) {
	return (provider.StepPlanErrorTranslator{}).TranslateError(reply)
}

// F2 [P1]: Last candidate returning 2xx with Content-Length: 0 records a model
// lock, then immediately calls RecordSuccess which deletes that model lock and
// wipes circuit failure state.
func TestRepro_LastTargetZeroLength2xxModelLockClearedByRecordSuccess(t *testing.T) {
	m := &runtimedomain.Manager{}
	m.ReplaceGeneration(1, nil)
	m.RecordFailure("upstream", 3, time.Minute, 0, 1)

	state := &realManagerState{m: m, gen: 1}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "Content-Length": []string{"0"}},
		Body:       io.NopCloser(bytes.NewReader(nil)),
	}
	doer := &sequenceDoer{responses: []*http.Response{resp}}

	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/messages", nil)
	plan := NewPlan(PlanInput{
		Target:          configdomain.RouteTarget{Provider: "upstream", Model: "m1"},
		ProviderConfig:  configdomain.Provider{Provider: "test", OpenAIBaseURL: "https://upstream.test"},
		Provider:        &executorTestProvider{},
		ClientProtocol:  protocol.Anthropic,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/messages",
	})
	attempt := NewAttempt(Runtime{}, plan,
		Exchange{Request: req, Writer: httptest.NewRecorder(), Body: []byte(`{"model":"m1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)},
		Scope{}, Policy{LastTarget: true})

	_ = (Executor{Client: doer, State: state}).Execute(attempt)
	if !m.ModelLocked("upstream", "m1", time.Now()) {
		t.Fatalf("BUG REPRODUCED: model lock for 2xx Content-Length: 0 on last target was erased by subsequent RecordSuccess")
	}
}

// F3 [P1]: After slot wait wakes up and withoutProviders empties ordered,
// forward.go discards res.schedulerDropped and falls back to unfiltered raw
// targets, letting an unfit target trigger RecoveredUntried and immediately
// retry the just-failed head.
func TestRepro_AfterSlotWaitEmptyOrderedFallsBackToUnfitTargets(t *testing.T) {
	h := newHarness()
	clock := newSlotClock()
	h.svc.Now = clock.Now
	gate := newFakeHealthGate()
	h.svc.NewState = func(Snapshot, Runtime) State { return gate }

	head := newFakeUpstream(t, unavailable)
	busy := newFakeUpstream(t, okJSON(`{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	unfit := newFakeUpstream(t, okJSON(`{"id":"2","choices":[{"message":{"role":"assistant","content":"unfit"}}]}`))

	cfg := &Config{
		Providers: map[string]Provider{
			"head":  {OpenAIBaseURL: head.srv.URL, Provider: "test-static"},
			"busy":  {OpenAIBaseURL: busy.srv.URL, Provider: "test-static"},
			"unfit": {OpenAIBaseURL: unfit.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{
			"m": {
				{Provider: "head", Model: "vision-a"},
				{Provider: "busy", Model: "vision-b"},
				{Provider: "unfit", Model: "text-only"},
			},
		},
		Scheduling: Scheduling{RetryWait: "3s"},
	}

	mgr := &runtimedomain.Manager{}
	mgr.ReplaceGeneration(1, nil)
	mgr.NoteConcurrencyLimit("busy", 1, 0, 1)
	mgr.TakeInflightSlot("busy")
	gate.RecordConcurrencyLimit("busy", RateLimitDecision{ConcurrencyLimit: 1})
	gate.TakeInflight("busy")

	realState := &managerBackedRouteState{fakeRouteState: newFakeRouteState(1), mgr: mgr}
	h.svc.Schedule = droppingSchedule(func(t RouteTarget) bool { return t.Provider == "busy" })

	cat := catalog.New(map[string]catalog.Model{
		"vision-a":  {Context: 128000, Modalities: catalog.Modalities{Input: []string{"text", "image"}}},
		"vision-b":  {Context: 128000, Modalities: catalog.Modalities{Input: []string{"text", "image"}}},
		"text-only": {Context: 128000, Modalities: catalog.Modalities{Input: []string{"text"}}},
	})

	parks := 0
	realState.waitHook = func() bool {
		parks++
		clock.Advance(4 * time.Second)
		return false // not canceled: woke up for next pass
	}

	snap := h.snapshot(cfg)
	snap.Catalog = cat
	imgBody := `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`
	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", bytes.NewBufferString(imgBody))
	rec := httptest.NewRecorder()
	Serve(h.svc, realState, snap, "openai", rec, req, "req-repro-f3")

	if head.hits() != 1 {
		t.Fatalf("BUG REPRODUCED: head was hit %d times (want 1); empty ordered after slot wait fell back to raw targets including unfit sibling, causing RecoveredUntried immediate retry of head (parks=%d)",
			head.hits(), parks)
	}
}

func okJSON(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}
}

type managerBackedRouteState struct {
	*fakeRouteState
	mgr      *runtimedomain.Manager
	waitHook func() bool
}

func (s *managerBackedRouteState) EvaluateWaitState(targets []RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) WaitState {
	rt := make([]runtimedomain.Target, len(targets))
	for i, t := range targets {
		rt[i] = runtimedomain.Target{Provider: t.Provider, Model: t.Model}
	}
	ws := s.mgr.EvaluateWaitState(rt, tried, now, quotaMaxAge)
	waitable := make([]RouteTarget, len(ws.Waitable))
	for i, t := range ws.Waitable {
		waitable[i] = RouteTarget{Provider: t.Provider, Model: t.Model}
	}
	return WaitState{
		AllDown:          ws.AllDown,
		AllRateLimited:   ws.AllRateLimited,
		Earliest:         ws.Earliest,
		Waitable:         waitable,
		RecoveredUntried: ws.RecoveredUntried,
	}
}

func (s *managerBackedRouteState) WaitInflightSlot(_ []RouteTarget, _ time.Duration, _ time.Duration, _ context.Context) bool {
	if s.waitHook != nil {
		return s.waitHook()
	}
	return false
}

// F4 [P1]: PinForces is evaluated before forcedProvider narrows targets, so a
// pin on provider B leaks force=true onto a one-shot x-mp-force-provider: A
// request and bypasses A's model lock.
func TestRepro_PinForcesComputedBeforeForcedProviderNarrowing(t *testing.T) {
	h := newHarness()
	mgr := &runtimedomain.Manager{}
	mgr.ReplaceGeneration(1, nil)
	mgr.SetPin("m", runtimedomain.Pin{Provider: "B"})
	mgr.RecordModelFailure("A", "m-a", 10*time.Minute, 1)

	upA := newFakeUpstream(t, okJSON(`{"id":"a","choices":[{"message":{"role":"assistant","content":"A"}}]}`))
	upB := newFakeUpstream(t, okJSON(`{"id":"b","choices":[{"message":{"role":"assistant","content":"B"}}]}`))
	cfg := &Config{
		Providers: map[string]Provider{
			"A": {OpenAIBaseURL: upA.srv.URL, Provider: "test-static"},
			"B": {OpenAIBaseURL: upB.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{
			"m": {
				{Provider: "A", Model: "m-a"},
				{Provider: "B", Model: "m-b"},
			},
		},
	}

	h.svc.NewState = func(Snapshot, Runtime) State { return &realManagerState{m: mgr, gen: 1} }
	rs := &pinManagerRouteState{fakeRouteState: newFakeRouteState(1), mgr: mgr}

	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", bytes.NewBufferString(openaiChatBody()))
	req.Header.Set("x-mp-force-provider", "A")
	rec := httptest.NewRecorder()
	Serve(h.svc, rs, h.snapshot(cfg), "openai", rec, req, "req-repro-f4")

	if upA.hits() > 0 {
		t.Fatalf("BUG REPRODUCED: x-mp-force-provider: A bypassed A's active model lock (upA hits=%d, status=%d) because PinForces ran before forcedProvider narrowing while route was pinned to B",
			upA.hits(), rec.Code)
	}
}

type pinManagerRouteState struct {
	*fakeRouteState
	mgr *runtimedomain.Manager
}

func (s *pinManagerRouteState) PinForces(exposed string, ordered []RouteTarget, parentOf map[string]string) bool {
	rt := make([]runtimedomain.Target, len(ordered))
	for i, t := range ordered {
		rt[i] = runtimedomain.Target{Provider: t.Provider, Parent: parentOf[t.Provider], Model: t.Model}
	}
	return s.mgr.PinForces(exposed, rt, time.Now())
}

// F6 [P1]: Pre-dispatch gate refusal (OutcomeSkipped / SkipReasonSaturated)
// unconditionally sets res.tried[t.Provider] = true; when the slot frees before
// EvaluateWaitState runs, RecoveredUntried is false and the request gets 502
// with zero upstream attempts.
func TestRepro_OutcomeSkippedSaturatedMarkedTriedCauses502(t *testing.T) {
	h := newHarness()
	mgr := &runtimedomain.Manager{}
	mgr.ReplaceGeneration(1, nil)
	mgr.NoteConcurrencyLimit("busy", 1, 0, 1)

	busy := newFakeUpstream(t, okJSON(`{"id":"ok","choices":[{"message":{"role":"assistant","content":"served"}}]}`))
	cfg := &Config{
		Providers: map[string]Provider{
			"busy": {OpenAIBaseURL: busy.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{
			"m": {{Provider: "busy", Model: "real-model"}},
		},
		Scheduling: Scheduling{RetryWait: "3s"},
	}

	var intercepted atomic.Bool
	var competitorSlot runtimedomain.InflightSlot
	h.svc.NewState = func(Snapshot, Runtime) State {
		return &raceReleaseOnSkipState{
			realManagerState: &realManagerState{m: mgr, gen: 1},
			onFirstTake: func() {
				if intercepted.CompareAndSwap(false, true) {
					competitorSlot, _ = mgr.TakeInflightSlot("busy")
				}
			},
			onFirstRelease: func() {
				mgr.ReleaseInflightSlot(competitorSlot, runtimedomain.InflightSucceeded)
			},
		}
	}
	rs := &managerBackedRouteState{fakeRouteState: newFakeRouteState(1), mgr: mgr}

	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", bytes.NewBufferString(openaiChatBody()))
	rec := httptest.NewRecorder()
	Serve(h.svc, rs, h.snapshot(cfg), "openai", rec, req, "req-repro-f6")

	if rec.Code != http.StatusOK || busy.hits() == 0 {
		t.Fatalf("BUG REPRODUCED: request returned HTTP %d with %d upstream hits after losing TakeInflight race and slot immediately freeing before EvaluateWaitState (OutcomeSkipped was marked in res.tried)",
			rec.Code, busy.hits())
	}
}

type raceReleaseOnSkipState struct {
	*realManagerState
	onFirstTake    func()
	onFirstRelease func()
	releasedOnce   atomic.Bool
}

func (s *raceReleaseOnSkipState) TakeInflight(name string) (InflightSlot, bool) {
	if s.onFirstTake != nil {
		s.onFirstTake()
	}
	return s.realManagerState.TakeInflight(name)
}

func (s *raceReleaseOnSkipState) ReleaseInflight(slot InflightSlot, outcome InflightOutcome) (int, bool) {
	c, ch := s.realManagerState.ReleaseInflight(slot, outcome)
	if outcome == InflightNoVerdict && s.releasedOnce.CompareAndSwap(false, true) && s.onFirstRelease != nil {
		s.onFirstRelease()
	}
	return c, ch
}

// F8 [P1]: After 8f95336e stripped the response body from AqpKeyProvider.mint,
// executor.go:259's GatewayRefusalText(err.Error()) always returns false on an
// auth-layer nginx 403 page, silently breaking Decision 56 gateway-refusal
// circuit accounting.
func TestRepro_AqpMintGatewayRefusal403NoLongerTriggersCircuit(t *testing.T) {
	mintSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<html><head><title>403 Forbidden</title></head><body><center><h1>403 Forbidden</h1></center><hr><center>nginx/1.25.3</center></body></html>")
	}))
	defer mintSrv.Close()

	store := &memBlobStore{blob: []byte(`{"sso_session_cookie":"SSO_C=fake"}`)}
	aqpAuth := provider.NewAqpKeyProviderWithStore(mintSrv.URL, store)
	aqpProv := &aqpAuthProviderAdapter{auth: aqpAuth}

	gate := newFakeHealthGate()
	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	plan := NewPlan(PlanInput{
		Target:          configdomain.RouteTarget{Provider: "aqp", Model: "m1"},
		ProviderConfig:  configdomain.Provider{Provider: "aqp", OpenAIBaseURL: "https://upstream.test"},
		Provider:        aqpProv,
		ClientProtocol:  protocol.OpenAI,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/chat/completions",
	})
	attempt := NewAttempt(Runtime{}, plan,
		Exchange{Request: req, Writer: httptest.NewRecorder(), Body: []byte(`{"model":"m1","messages":[]}`)},
		Scope{}, Policy{})

	res := (Executor{Client: &sequenceDoer{}, State: gate}).Execute(attempt)
	if res.AttemptStatus != http.StatusForbidden {
		t.Fatalf("AttemptStatus = %d, want 403 (body=%q)", res.AttemptStatus, string(res.AttemptBody))
	}
	if gate.gatewayRefusals["aqp"] != 1 {
		t.Fatalf("BUG REPRODUCED: auth-layer nginx 403 from real AqpKeyProvider.mint recorded gatewayRefusals=%d (want 1); AttemptBody=%q",
			gate.gatewayRefusals["aqp"], string(res.AttemptBody))
	}
}

type aqpAuthProviderAdapter struct {
	executorTestProvider
	auth *provider.AqpKeyProvider
}

func (p *aqpAuthProviderAdapter) AuthHeaders(req *http.Request) error {
	return p.auth.Inject(req)
}

type memBlobStore struct{ blob []byte }

func (s *memBlobStore) Load() ([]byte, error) { return s.blob, nil }
func (s *memBlobStore) Save(v []byte) error   { s.blob = v; return nil }
func (s *memBlobStore) Delete() error         { s.blob = nil; return nil }

// The 2026-12-14 17:49:50 burst (4 terminal 502s in 1.1 s beside two accounts
// serving 200s): every upstream "concurrency reached" refusal of a request the
// learned cap had room for was accounted as a failed round, and two of those
// ended a request as "all targets failed". A concurrency refusal is capacity,
// not failure — the same class as the gate's "concurrency saturated" skip,
// which never spent a round — so it costs the request no retry round; the
// wait it opens is bounded by the slot budget alone (2×retry_wait from the
// first one).

// capacityRefusal is route "m" on one two-slot account with another request
// running on it: the test's request is dispatched under the stated cap, and
// the account's markerless 429 — with company in flight — reads as a
// concurrency refusal. After every pass the wait layer sees the account as
// down with a horizon, which is what the runtime ledger's hold on a refused
// account looks like.
type capacityRefusal struct {
	h     *harness
	rows  func() []requestlog.Record
	logs  *bytes.Buffer
	gate  *fakeHealthGate
	held  InflightSlot
	busy  *fakeUpstream
	cfg   *Config
	clock *slotClock
}

// newCapacityRefusal builds the route on the given account behaviour; spend
// makes every look at the budget clock a second of the 2×retry_wait budget.
func newCapacityRefusal(t *testing.T, spend bool, respond http.HandlerFunc) *capacityRefusal {
	t.Helper()
	h, rows := newTerminalLogHarness(t)
	r := &capacityRefusal{h: h, rows: rows, logs: r6CaptureLogs(t), gate: newFakeHealthGate(), clock: newSlotClock()}
	h.svc.NewState = func(Snapshot, Runtime) State { return r.gate }
	if spend {
		h.svc.Now = func() time.Time {
			r.clock.Advance(time.Second)
			return r.clock.Now()
		}
	} else {
		h.svc.Now = r.clock.Now
	}
	r.busy = newFakeUpstream(t, respond)
	r.cfg = &Config{
		Providers:  map[string]Provider{"busy": {OpenAIBaseURL: r.busy.srv.URL, Provider: "test-static"}},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "busy", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "3s"},
	}
	r.gate.RecordConcurrencyLimit("busy", RateLimitDecision{ConcurrencyLimit: 2})
	r.held, _ = r.gate.TakeInflight("busy") // another request keeps running on the account
	h.state.allDown = true
	h.state.earliestIn = time.Millisecond
	return r
}

func (r *capacityRefusal) serve() *httptest.ResponseRecorder {
	return r.h.serve(r.h.snapshot(r.cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
}

func (r *capacityRefusal) count(line string) int { return strings.Count(r.logs.String(), line) }

// refusing answers the account's concurrency 429 for the first `refusals`
// requests, then falls through to admit.
func refusing(refusals int, admit http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	seen := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen++
		refuse := seen <= refusals
		mu.Unlock()
		if refuse {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"too many requests"}}`))
			return
		}
		admit(w, r)
	}
}

// TestServeConcurrencyRefusalsSpendNoRetryRound: three refusals in a row and
// the account still has not failed — the fourth dispatch is admitted, and the
// request is served. Before the fix the second refusal was the request's last
// round: answered 429 while the account was about to admit it.
func TestServeConcurrencyRefusalsSpendNoRetryRound(t *testing.T) {
	r := newCapacityRefusal(t, false, refusing(3, openaiOKResponder("admitted")))

	w := r.serve()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "admitted") {
		t.Fatalf("status = %d body = %s, want the account's 200 on the dispatch after three refusals\nserve.log:\n%s", w.Code, w.Body.String(), r.logs.String())
	}
	if r.busy.hits() != 4 {
		t.Errorf("upstream hits = %d, want 4 (three refusals, the admitted dispatch)", r.busy.hits())
	}
	// Every refusal is on record — a leg row and its "trying next" line — and
	// none of them closed the chain.
	legs, terminal := splitTerminalRows(t, r.rows())
	if len(legs) != 3 {
		t.Errorf("legs = %+v, want the three refusals", legs)
	}
	for _, leg := range legs {
		if leg.Provider != "busy" || leg.Status != http.StatusTooManyRequests {
			t.Errorf("leg = %+v, want the account's 429", leg)
		}
	}
	// (The harness's fake effects write no row for a committed response, so
	// the three legs are the whole record here.)
	if terminal != nil {
		t.Errorf("terminal row = %+v, want none: the request was served, not answered by the proxy", terminal)
	}
	if got := r.count("failed (status 429); trying next"); got != 3 {
		t.Errorf("'failed (status 429); trying next' lines = %d, want 3", got)
	}
	if got := r.count("all targets failed"); got != 0 {
		t.Errorf("'all targets failed' lines = %d, want 0: capacity refusals are not a failed chain\nserve.log:\n%s", got, r.logs.String())
	}
}

// TestServeCapacityRefusalsAreBoundedByTheSlotBudget: an account that keeps
// refusing does not keep the request forever. The refusals spend no retry
// round, so what ends the request is the slot budget — 2×retry_wait from the
// first wait — and the answer is the refusal's own class, 429.
func TestServeCapacityRefusalsAreBoundedByTheSlotBudget(t *testing.T) {
	r := newCapacityRefusal(t, true, refusing(1<<30, openaiOKResponder("never")))

	w := r.serve()
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d Retry-After %q, want 429 with a Retry-After\nserve.log:\n%s", w.Code, w.Header().Get("Retry-After"), r.logs.String())
	}
	// Seven passes: the first and one per second of the 6s budget, each a
	// dispatched refusal.
	const closing = "[proto=openai model=m] all targets failed — 7 hop(s) tried across 7 pass(es); answering 429 to the client"
	if got := closingLines(r.logs); len(got) != 1 || got[0] != closing {
		t.Errorf("closing lines = %q, want exactly one %q;\nserve.log:\n%s", got, closing, r.logs.String())
	}
	if r.busy.hits() != 7 {
		t.Errorf("upstream hits = %d, want 7 (one refusal per pass)", r.busy.hits())
	}
	legs, terminal := splitTerminalRows(t, r.rows())
	if len(legs) != 7 || terminal == nil || terminal.Status != http.StatusTooManyRequests || terminal.Attempt != 7 {
		t.Errorf("rows = %d legs, terminal %+v; want seven refusal legs and the 429 as attempt 7", len(legs), terminal)
	}
}
