package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
)

// ---- forward_edge_scenario_test.go ----

// TestForward_CommittedSSEStreamMidFailureIsNotRecalled pins the "commit means
// no recall" end state: once an SSE stream has bytes committed to the client,
// an upstream dying mid-stream must NOT trigger failover — the client keeps
// the committed prefix, no fallback request is sent, and the post-commit death
// is not miscounted as a pre-commit hard failure (circuit untouched).
func TestForward_CommittedSSEStreamMidFailureIsNotRecalled(t *testing.T) {
	streamPrefix := "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"tial\"}}]}\n\n"
	var pHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pHits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		io.WriteString(w, streamPrefix)
		if f, ok := w.(http.Flusher); ok {
			f.Flush() // commits the prefix to the proxy (and on to the client)
		}
		// Die mid-stream: httptest recovers the panic and drops the
		// connection, so the proxy sees the stream break after the prefix.
		panic("upstream died mid-stream")
	}))
	defer primary.Close()
	fallback := newFakeUpstream(t, staticResponder(200, `{"ok":true}`))

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"primary":  {OpenAIBaseURL: primary.URL, Provider: testProviderID},
			"fallback": {OpenAIBaseURL: fallback.srv.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m1": {
				{Provider: "primary", Model: "m1", Priority: 1},
				{Provider: "fallback", Model: "m1", Priority: 2},
			},
		},
		Scheduling: configdomain.Scheduling{CircuitThreshold: 3, CircuitPersist: "0"},
	}
	p, dir, shutdown := newReqLogProxy(t, cfg)
	defer shutdown()
	p.providers["primary"] = &testProv{key: "p"}
	p.providers["fallback"] = &testProv{key: "f"}
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(px.URL+"/v1/chat/completions", "application/json",
		stringReader(`{"model":"m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("client post: %v", err)
	}
	// The stream broke mid-transfer: the read may end in EOF or an unexpected-
	// EOF error — both are valid observations of the committed-prefix contract.
	got, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(got), streamPrefix) {
		t.Fatalf("client did not receive the committed prefix verbatim (readErr=%v):\n%s", readErr, got)
	}

	// No recall: failover after commit must not send a fallback request.
	if got := pHits.Load(); got != 1 {
		t.Errorf("primary hits = %d, want 1", got)
	}
	if len(fallback.models()) != 0 {
		t.Errorf("fallback was hit %d time(s) after a COMMITTED stream died — commit must mean no recall", len(fallback.models()))
	}

	// The request still reaches its terminal state: one committed end event
	// (status 200, the committed response) and a request-log record carrying
	// the partial stream the client saw. Both the end event and the record are
	// emitted from the handler goroutine after the client may have already
	// observed the broken stream, so poll for the end event instead of
	// asserting it immediately.
	deadline := time.Now().Add(2 * time.Second)
	found := false
	endStatus := 0
	for time.Now().Before(deadline) && !found {
		for _, e := range p.events.Snapshot() {
			if e.Type == "end" && e.Provider == "primary" {
				endStatus = e.Status
			}
		}
		for _, r := range allRecords(t, dir) {
			if r.Provider == "primary" && r.Status == 200 && strings.Contains(r.ResponseBody, "tial") {
				found = true
				break
			}
		}
		if !found {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if endStatus != 200 {
		t.Errorf("end event status = %d, want 200 (committed)", endStatus)
	}
	if !found {
		t.Error("no request-log record for the committed partial stream")
	}

	// Post-commit death is not a pre-commit hard failure: circuit untouched.
	if h, ok := p.runtimeState.Dashboard(time.Now()).Providers["primary"]; ok &&
		(h.ConsecutiveFailures != 0 || h.CircuitOpenUntil.After(time.Now())) {
		t.Errorf("mid-stream death poisoned the circuit: %+v", h)
	}
}

// TestForward_DialRefusedFailsOver covers the transport-level failure class:
// every other failover test injects an HTTP error (5xx/429/401), never a
// connection that cannot be established at all. A dial-refused primary must
// fail over to the sibling target with the client still getting a 200, and the
// network failure must land in health as a hard failure.
func TestForward_DialRefusedFailsOver(t *testing.T) {
	// Reserve a port, then close its listener: dialing it is refused.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	fallback := newFakeUpstream(t, staticResponder(200, `{"ok":true}`))

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"primary":  {OpenAIBaseURL: deadURL, Provider: testProviderID},
			"fallback": {OpenAIBaseURL: fallback.srv.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m1": {
				{Provider: "primary", Model: "m1", Priority: 1},
				{Provider: "fallback", Model: "m1", Priority: 2},
			},
		},
		Scheduling: configdomain.Scheduling{CircuitThreshold: 3, CircuitPersist: "0", RetryWait: "0"},
	}
	p := newProxyWithStatic(t, cfg, map[string]string{"primary": "p", "fallback": "f"})
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	code, body := post(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	if code != 200 || body != `{"ok":true}` {
		t.Fatalf("dial-refused failover: status=%d body=%s, want 200 with the fallback body", code, body)
	}
	if len(fallback.models()) != 1 {
		t.Errorf("fallback seen %d time(s), want 1", len(fallback.models()))
	}
	h, ok := p.runtimeState.Dashboard(time.Now()).Providers["primary"]
	if !ok {
		t.Fatal("primary health missing after dial refusal")
	}
	if h.ConsecutiveFailures != 1 {
		t.Errorf("dial refusal recorded as %d consecutive failures, want 1 (hard failure)", h.ConsecutiveFailures)
	}
}

// ---- forward_events_test.go ----

// TestForward_EarlyEventsHaveRequestID (bug 7): live events published on the
// EARLY-return paths (missing model 400, unrouted model 502) used to carry an
// empty request_id — requestID was generated deep in forward (at the
// start-event), after these returns. The contract (observe
// "forward 产生 start/end，含稳定 request_id；400/502 终局也必须产生
// end") requires every event to carry a stable id so start↔end pairing works.
// Non-LLM paths (proto=="") are the exception: they 502 without a live event,
// so browser probes cannot pollute the Live view.
func TestForward_EarlyEventsHaveRequestID(t *testing.T) {
	cfg, _ := configdomain.LoadConfigFromBytes("test", []byte(testConfigYAML("routes:\n  glm: [{provider: zhipu, model: glm}]\n")))
	p := newTestProxy(t, cfg)

	eventCursor := 0
	endEventIDs := func() []string {
		recent := p.events.Snapshot()
		var ids []string
		for _, e := range recent[eventCursor:] {
			if e.Type == "end" {
				ids = append(ids, e.RequestID)
			}
		}
		eventCursor = len(recent)
		return ids
	}
	do := func(body, path string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		p.Handler(rec, req)
		return rec.Code
	}

	// Missing model field → 400 terminal end event with a non-empty request_id.
	if code := do(`{"stream":false}`, "/v1/chat/completions"); code != http.StatusBadRequest {
		t.Errorf("missing-model: status=%d, want 400", code)
	}
	ids := endEventIDs()
	if len(ids) == 0 {
		t.Fatalf("missing-model: expected an end event, got none")
	}
	for _, id := range ids {
		if id == "" {
			t.Errorf("missing-model end event has empty request_id")
		}
	}

	// Model not in routes → 502 terminal end event with a non-empty request_id.
	if code := do(`{"model":"no-such-route","stream":false}`, "/v1/chat/completions"); code != http.StatusBadGateway {
		t.Errorf("model-not-found: status=%d, want 502", code)
	}
	ids = endEventIDs()
	if len(ids) == 0 {
		t.Fatalf("model-not-found: expected an end event, got none")
	}
	for _, id := range ids {
		if id == "" {
			t.Errorf("model-not-found end event has empty request_id")
		}
	}

	// Unknown path (proto=="") → 502 WITHOUT a live event: the Live monitor is
	// an LLM-request view, so browser probes (/.well-known/..., favicon) and
	// stray paths must not appear. Unrouted MODEL requests (above) still emit a
	// terminal end because proto is non-empty there.
	for _, path := range []string{"/v1/no-such-path", "/.well-known/appspecific/com.doesnotexist.json", "/favicon.ico"} {
		if code := do(`{}`, path); code != http.StatusBadGateway {
			t.Errorf("unknown-path %s: status=%d, want 502", path, code)
		}
	}
	if ids := endEventIDs(); len(ids) != 0 {
		t.Fatalf("unknown-path: expected no live event, got %v", ids)
	}
}

// ---- forward_stream_mode_test.go ----

func TestForwardAdaptsUpstreamSSEToClientJSON(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-x","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`+"\n\n")
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"claude-x": {{Provider: "oai", Model: "gpt-x", Protocol: "openai"}}},
	}
	p := newTestProxy(t, cfg)
	p.providers["oai"] = &testProv{key: "k"}
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(px.URL+"/v1/messages", "application/json", strings.NewReader(
		`{"model":"claude-x","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("content-type"), "application/json") {
		t.Fatalf("status=%d content-type=%q body=%s", resp.StatusCode, resp.Header.Get("content-type"), body)
	}
	if !strings.Contains(string(body), `"type":"message"`) || !strings.Contains(string(body), `"text":"hello"`) {
		t.Fatalf("client did not receive Anthropic JSON: %s", body)
	}
}

func TestForwardAdaptsUpstreamJSONToClientSSE(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"gpt-x","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"codex-x": {{Provider: "oai", Model: "gpt-x", Protocol: "openai"}}},
	}
	p := newTestProxy(t, cfg)
	p.providers["oai"] = &testProv{key: "k"}
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(px.URL+"/v1/responses", "application/json", strings.NewReader(
		`{"model":"codex-x","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("content-type"), "text/event-stream") {
		t.Fatalf("status=%d content-type=%q body=%s", resp.StatusCode, resp.Header.Get("content-type"), body)
	}
	if !strings.Contains(string(body), "event: response.completed") || !strings.Contains(string(body), `"text":"hello"`) {
		t.Fatalf("client did not receive Responses SSE: %s", body)
	}
}

// TestForwardConvertsSSEAfterCommentHeartbeat verifies the full routing path,
// not just the framing helper. A cross-protocol upstream with no Content-Type
// may legally start with an SSE comment; it must stay on the streaming converter
// instead of being buffered and parsed as non-stream JSON.
func TestForwardConvertsSSEAfterCommentHeartbeat(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A nil Content-Type value suppresses net/http's automatic sniffing so
		// this exercises the proxy's empty-header fallback.
		w.Header()["Content-Type"] = nil
		io.WriteString(w, ": ping\n\n")
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-x","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`+"\n\n")
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"claude-x": {{Provider: "oai", Model: "gpt-x", Protocol: "openai"}}},
	}
	p := newTestProxy(t, cfg)
	p.providers["oai"] = &testProv{key: "k"}
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Post(px.URL+"/v1/messages", "application/json", strings.NewReader(
		`{"model":"claude-x","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "event: message_start") ||
		!strings.Contains(string(body), `"text":"hello"`) ||
		!strings.Contains(string(body), "event: message_stop") {
		t.Fatalf("client did not receive converted Anthropic SSE: %s", body)
	}
}

// ---- deepseek_forward_test.go ----

// newDeepSeekTestProxy wires a real DeepSeekProvider (via NewProxy/buildProviders)
// against two mock upstreams — openaiURL (openai_base_url) and anthropicURL
// (anthropic_base_url) — with a fake key file under a temp HOME. Returns the
// proxy's test server.
func newDeepSeekTestProxy(t *testing.T, openaiURL, anthropicURL string) *httptest.Server {
	t.Helper()
	tmpHome := t.TempDir()
	setPoolHome(t, tmpHome)
	writePoolFile(t, "deepseek", "deepseek", "sk-test-ds")
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"deepseek": {OpenAIBaseURL: openaiURL, AnthropicBaseURL: anthropicURL, Provider: "deepseek"},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"deepseek-v4-pro": {{Provider: "deepseek", Model: "deepseek-v4-pro"}},
		},
	}
	p := newTestProxy(t, cfg)
	return httptest.NewServer(http.HandlerFunc(p.Handler))
}

type dsHit struct {
	path string
	auth string
	xkey string
}

// The proxy forwards by protocol: anthropic requests hit anthropic_base_url,
// openai requests hit openai_base_url. Verifies the protocol→endpoint
// routing that openai_base_url/anthropic_base_url config provides.
func TestForward_DeepSeekRoutesByProtocol(t *testing.T) {
	var openaiHit, anthropicHit dsHit
	openaiUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openaiHit = dsHit{path: r.URL.Path, auth: r.Header.Get("Authorization"), xkey: r.Header.Get("x-api-key")}
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer openaiUp.Close()
	anthropicUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicHit = dsHit{path: r.URL.Path, auth: r.Header.Get("Authorization"), xkey: r.Header.Get("x-api-key")}
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer anthropicUp.Close()

	px := newDeepSeekTestProxy(t, openaiUp.URL, anthropicUp.URL)
	defer px.Close()

	// 1) anthropic POST /v1/messages → anthropic_base_url, NOT the openai base.
	postOK(t, px.URL+"/v1/messages", `{"model":"deepseek-v4-pro","messages":[]}`)
	if anthropicHit.path == "" {
		t.Error("anthropic request: expected to hit anthropic upstream")
	}
	if openaiHit.path != "" {
		t.Error("anthropic request: should not hit openai upstream")
	}
	if anthropicHit.path != "/v1/messages" {
		t.Errorf("anthropic upstream path: got %q, want /v1/messages", anthropicHit.path)
	}
	if anthropicHit.auth != "Bearer sk-test-ds" {
		t.Errorf("anthropic Authorization: got %q, want Bearer sk-test-ds", anthropicHit.auth)
	}
	if anthropicHit.xkey != "sk-test-ds" {
		t.Errorf("anthropic x-api-key: got %q, want sk-test-ds", anthropicHit.xkey)
	}

	// 2) openai POST /v1/chat/completions → openai_base_url, NOT anthropic_base_url.
	openaiHit, anthropicHit = dsHit{}, dsHit{}
	postOK(t, px.URL+"/v1/chat/completions", `{"model":"deepseek-v4-pro","messages":[]}`)
	if openaiHit.path == "" {
		t.Error("openai request: expected to hit openai upstream")
	}
	if anthropicHit.path != "" {
		t.Error("openai request: should not hit anthropic upstream")
	}
	if openaiHit.path != "/chat/completions" {
		t.Errorf("openai upstream path: got %q, want /chat/completions", openaiHit.path)
	}
	// P0-1: assert exact auth values on the openai path too
	if openaiHit.auth != "Bearer sk-test-ds" {
		t.Errorf("openai Authorization: got %q, want Bearer sk-test-ds", openaiHit.auth)
	}
	if openaiHit.xkey != "sk-test-ds" {
		t.Errorf("openai x-api-key: got %q, want sk-test-ds", openaiHit.xkey)
	}
}

// TestForward_PassthroughEffortEnumE2E pins the step-plan effort enum on the
// wire through the full forward pipeline. A chat-native client's
// reasoning_effort "none" must leave the proxy as the vendor's "low" — the
// endpoint ignores every out-of-enum value, so the 2026-11-28 batch that asked
// for no reasoning got default-effort reasoning instead — while every other
// byte of the same-protocol body (key order, the model rename aside, escaped
// prose that merely mentions the key) stays exactly as the client sent it.
func TestForward_PassthroughEffortEnumE2E(t *testing.T) {
	// step-plan is a real apikey provider id: its targets only enter the
	// routing table once a credential is stored, so give it an isolated HOME.
	setPoolHome(t, t.TempDir())
	writePoolFile(t, "step-plan", "step-plan", "sk-test-step")
	up := newFakeUpstream(t, staticResponder(200, `{"id":"chatcmpl-1","object":"chat.completion","model":"step-5-preview","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"step-plan": {Provider: "step-plan", OpenAIBaseURL: up.srv.URL}},
		Routes:    map[string][]configdomain.RouteTarget{"m": {{Provider: "step-plan", Model: "step-5-preview"}}},
	}
	p := newTestProxy(t, cfg)
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	const clientBody = `{"model":"m","reasoning_effort":"none","stream":false,"messages":[{"role":"user","content":"\"reasoning_effort\":\"none\" in prose"}]}`
	code, rb := post(t, px.URL+"/v1/chat/completions", clientBody)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, rb)
	}
	if up.hits() != 1 {
		t.Fatalf("upstream hits = %d, want 1", up.hits())
	}
	want := `{"model":"step-5-preview","reasoning_effort":"low","stream":false,"messages":[{"role":"user","content":"\"reasoning_effort\":\"none\" in prose"}]}`
	if got := up.lastBody(); got != want {
		t.Errorf("upstream body = %s\nwant              %s", got, want)
	}
	if strings.Contains(up.lastBody(), `"reasoning_effort":"none"`) {
		t.Error("out-of-enum reasoning_effort reached the vendor verbatim")
	}
}

// TestForward_DecisionsPassthroughAndFailClosedE2E pins the standalone
// POST /v1/decisions surface backed by a typesafe provider:
//   - a decisions-protocol request reaches <decisions_base_url>/systemone
//     with Bearer auth and returns the typed System One JSON response intact;
//   - a chat-protocol request targeting the same decisions-only model fails
//     closed with HTTP 400 (unsupported_protocol_conversion) and sends zero
//     requests upstream.
func TestForward_DecisionsPassthroughAndFailClosedE2E(t *testing.T) {
	setPoolHome(t, t.TempDir())
	writePoolFile(t, "typesafe", "typesafe", "sk-test-typesafe")

	var gotPath, gotAuth string
	const upstreamReply = `{"id":"sys1-1","model":"jev-1.13.0","answers":{"route":{"choice":"fast","probabilities":{"fast":0.91,"deep":0.09}}},"usage":{"input_tokens":12,"output_tokens":0}}`
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(upstreamReply))
	})

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"typesafe": {
				Provider:         "typesafe",
				DecisionsBaseURL: up.srv.URL + "/v1",
				Models:           []string{"jev-1.13.0"},
			},
		},
	}
	p := newTestProxy(t, cfg)
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	// 1. Standalone POST /v1/decisions succeeds and maps to /v1/systemone.
	const decReq = `{"model":"jev-1.13.0","state":"user asks a simple question","questions":{"route":{"type":"choice","choices":["fast","deep"]}}}`
	code, rb := post(t, px.URL+"/v1/decisions", decReq)
	if code != http.StatusOK {
		t.Fatalf("POST /v1/decisions status = %d: %s", code, rb)
	}
	if up.hits() != 1 {
		t.Fatalf("upstream hits = %d, want 1", up.hits())
	}
	if gotPath != "/v1/systemone" {
		t.Errorf("upstream path = %q, want /v1/systemone", gotPath)
	}
	if gotAuth != "Bearer sk-test-typesafe" {
		t.Errorf("upstream Authorization = %q, want Bearer sk-test-typesafe", gotAuth)
	}
	if up.lastBody() != decReq {
		t.Errorf("upstream body = %s, want verbatim passthrough %s", up.lastBody(), decReq)
	}
	if rb != upstreamReply {
		t.Errorf("response body = %s, want %s", rb, upstreamReply)
	}

	// 2. Chat client hitting the decisions-only model fails closed (400, 0 upstream hits).
	const chatReq = `{"model":"jev-1.13.0","messages":[{"role":"user","content":"hi"}]}`
	code, rb = post(t, px.URL+"/v1/chat/completions", chatReq)
	if code != http.StatusBadRequest {
		t.Fatalf("POST /v1/chat/completions status = %d, want 400: %s", code, rb)
	}
	if !strings.Contains(rb, "unsupported_protocol_conversion") {
		t.Errorf("400 body = %q, want unsupported_protocol_conversion", rb)
	}
	if up.hits() != 1 {
		t.Errorf("upstream hits after chat refusal = %d, want still 1 (fail-closed)", up.hits())
	}
}

// TestForward_AliasResponseModelNormalizationE2E pins the end-to-end contract
// of a provider-alias route (exposed kimi-k3 → upstream k3): the REQUEST is
// rewritten to the upstream model, but the RESPONSE's model field is
// normalized back to the called name on buffered and streamed client paths.
func TestForward_AliasResponseModelNormalizationE2E(t *testing.T) {
	hits := 0
	var upstreamModel string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		upstreamModel = req.Model
		if req.Stream {
			w.Header().Set("content-type", "text/event-stream")
			io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"k3\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n")
			io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"k3\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"k3","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"z": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"kimi-k3": {{Provider: "z", Model: "k3"}}},
	}
	p := newTestProxy(t, cfg)
	p.providers["z"] = &testProv{key: "k"}
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	do := func(body string) (string, http.Header) {
		req, _ := http.NewRequest(http.MethodPost, px.URL+"/v1/chat/completions", strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req.WithContext(context.Background()))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d: %s", resp.StatusCode, b)
		}
		return string(b), resp.Header
	}

	body := `{"model":"kimi-k3","messages":[{"role":"user","content":"same"}]}`
	first, _ := do(body)
	var parsed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(first), &parsed); err != nil {
		t.Fatalf("client body does not parse: %v (%s)", err, first)
	}
	if parsed.Model != "kimi-k3" {
		t.Errorf("buffered response model = %q, want called model kimi-k3 (%s)", parsed.Model, first)
	}
	if upstreamModel != "k3" {
		t.Errorf("upstream request model = %q, want rewritten k3", upstreamModel)
	}

	// Streaming passthrough: every chunk's model is the called name.
	streamed, _ := do(`{"model":"kimi-k3","stream":true,"messages":[{"role":"user","content":"same"}]}`)
	if strings.Contains(streamed, `"model":"k3"`) {
		t.Errorf("upstream model leaked into client stream: %s", streamed)
	}
	if got := strings.Count(streamed, `"model":"kimi-k3"`); got != 2 {
		t.Errorf("normalized chunks = %d, want 2: %s", got, streamed)
	}
	if !strings.HasSuffix(streamed, "data: [DONE]\n\n") {
		t.Errorf("stream terminator damaged: %q", streamed)
	}
}

// TestForward_RequestAwareRerouteLogsScheduleNote: request-aware routing must
// leave a trace — the per-target fit verdicts ride both the x-mp-reroute
// response header and the request log's schedule.note
// (docs/architecture/routing-and-failure.md). The note reached the header and
// the all-targets-failed terminal row, but the committed row — the row an
// answered request actually gets — dropped it: forward projected only the
// scheduling source into the executor's log context. A request that fits
// every target is the control: no header, no note.
func TestForward_RequestAwareRerouteLogsScheduleNote(t *testing.T) {
	var textHit bool
	textUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		textHit = true
		w.Write([]byte(`{}`))
	}))
	defer textUp.Close()
	visionUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{}`))
	}))
	defer visionUp.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"text-p":   {OpenAIBaseURL: textUp.URL, Provider: testProviderID},
			"vision-p": {OpenAIBaseURL: visionUp.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"glm": {
				{Provider: "text-p", Model: "text", Priority: 1},
				{Provider: "vision-p", Model: "vision", Priority: 2},
			},
		},
	}
	proxy, dir, shutdown := newReqLogProxy(t, cfg)
	proxy.providers["text-p"] = &testProv{key: "t"}
	proxy.providers["vision-p"] = &testProv{key: "v"}
	proxy.catalog = testCatalog(map[string]struct {
		Context int64
		Input   []string
	}{
		"text":   {Context: 8000, Input: []string{"text"}},
		"vision": {Context: 8000, Input: []string{"text", "image"}},
	})
	server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	defer server.Close()

	post := func(body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req.WithContext(context.Background()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Fatalf("read response: %v", err)
		}
		return resp
	}

	// An image request: the text-only priority-1 target does not fit and is
	// dropped — the reroute the note must describe.
	const imageBody = `{"model":"glm","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64"}}]}]}`
	imageResp := post(imageBody)
	if imageResp.StatusCode != 200 || textHit {
		t.Fatalf("image request: status=%d textHit=%v, want 200 answered by the vision target only", imageResp.StatusCode, textHit)
	}
	headerNote := imageResp.Header.Get("x-mp-reroute")
	if !strings.HasPrefix(headerNote, "request-aware: dropped text-p/text: ") {
		t.Fatalf("x-mp-reroute = %q, want the fit verdict of the dropped target", headerNote)
	}

	// Control: a text request fits both targets, so nothing is rerouted.
	const textBody = `{"model":"glm","messages":[{"role":"user","content":"hi"}]}`
	textResp := post(textBody)
	if textResp.StatusCode != 200 {
		t.Fatalf("text request: status=%d, want 200", textResp.StatusCode)
	}
	if note := textResp.Header.Get("x-mp-reroute"); note != "" {
		t.Fatalf("text request carries x-mp-reroute = %q, want none", note)
	}

	// Each answered row is completed at response-body Close inside the
	// post-copy commit path — a Content-Length client can finish reading
	// first, and draining before that drops the row. Wait for the commit
	// metrics (recorded right after) so the drain below flushes both rows.
	awaitCommitMetrics(t, proxy, counters.PMKey{Provider: "vision-p", Model: "vision"})
	awaitCommitMetrics(t, proxy, counters.PMKey{Provider: "text-p", Model: "text"})
	shutdown()
	records := allRecords(t, dir)
	if len(records) != 2 {
		t.Fatalf("records = %d, want the two committed rows", len(records))
	}
	for _, record := range records {
		if record.Schedule == nil {
			t.Fatalf("record %q has no schedule decision", record.RequestBody)
		}
		want := ""
		if record.RequestBody == imageBody {
			want = headerNote
		}
		if record.Schedule.Note != want {
			t.Errorf("record %q schedule.note = %q, want %q (the same trace as the response header)", record.RequestBody, record.Schedule.Note, want)
		}
	}
}
