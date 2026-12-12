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
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/requestlog"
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
