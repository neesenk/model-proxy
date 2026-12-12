package app

import (
	"encoding/json"
	"io"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// ---- protocol_conversion_integration_test.go ----

// TestForward_ConvertRequestFail_Closed (regression #9, request side): when a
// cross-protocol request's conversion fails, the unconverted body must NOT be
// sent to the backend (it would ship an Anthropic body to an OpenAI endpoint).
// Pre-fix the conversion error was logged and the original body forwarded anyway.
func TestForward_ConvertRequestFail_Closed(t *testing.T) {
	var upstreamHits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"ok":true}`))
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

	// extractModel returns "claude-x" (fast path reads 3 tokens, ignores the
	// rest), but the full JSON is malformed so convertRequest fails.
	code, _ := post(t, px.URL+"/v1/messages", `{"model":"claude-x","messages":[BAD`)

	if upstreamHits != 0 {
		t.Errorf("upstream hit %d time(s), want 0 (conversion failed → must not send the Anthropic body to the OpenAI endpoint)", upstreamHits)
	}
	if code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502 (fail-closed: no target served)", code)
	}
}

// TestForward_ConvertResponseFail_Closed (regression #9, response side): when a
// cross-protocol response's conversion fails, the client must get a 502 — NOT the
// backend's body in the wrong protocol behind the upstream's 2xx status. Pre-fix
// the 2xx status was committed before conversion, then the raw body was passed
// through ("best-effort").
func TestForward_ConvertResponseFail_Closed(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{not valid json`)) // upstream 2xx, but unparseable body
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

	code, body := post(t, px.URL+"/v1/messages", `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)

	if code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502 (conversion failed → must not return a wrong-protocol 2xx body)", code)
	}
	if strings.Contains(body, "not valid json") {
		t.Errorf("client received the raw backend body (fail-open): %q", body)
	}
}

// TestForward_Convert_LogsClientProtocolBody is the F2 regression: when protocol
// conversion AND request logging are both on, the logged bytes must be the
// CLIENT-protocol body (what the client received), not the backend's native
// bytes. Before the fix, newCaptureReader wrapped resp.Body and logged the openai
// JSON (or empty, since resp.Body was already read+closed for non-stream convert).
func TestForward_Convert_LogsClientProtocolBody(t *testing.T) {
	const openaiResp = `{"id":"abc","model":"gpt-x","choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(openaiResp))
	}))
	defer up.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"claude-x": {{Provider: "oai", Model: "gpt-x", Protocol: "openai"}}},
	}
	p, dir, shutdown := newReqLogProxy(t, cfg)
	p.providers["oai"] = &testProv{key: "k"}
	defer shutdown()
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	code, clientBody := post(t, px.URL+"/v1/messages", `{"model":"claude-x","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("client status = %d, want 200: %s", code, clientBody)
	}

	// Client received the Anthropic conversion.
	if !strings.Contains(clientBody, `"type":"message"`) || !strings.Contains(clientBody, `"text":"hello"`) {
		t.Fatalf("client did not get anthropic body: %s", clientBody)
	}
	// The request log must record the SAME anthropic body the client got — NOT the
	// openai `choices` shape, and NOT empty. The record is enqueued from the
	// handler goroutine after the body copy, so wait for the commit metrics
	// before draining the logger (post() returning does not imply the record
	// was enqueued yet).
	awaitCommitMetrics(t, p, counters.PMKey{Provider: "oai", Model: "gpt-x"})
	shutdown()
	recs := allRecords(t, dir)
	if len(recs) != 1 {
		t.Fatalf("expected 1 log record, got %d", len(recs))
	}
	rb := recs[0].ResponseBody
	if !strings.Contains(rb, `"type":"message"`) || !strings.Contains(rb, `"text":"hello"`) {
		t.Errorf("logged body is not the client-protocol body (F2 regression):\n%s", rb)
	}
	if strings.Contains(rb, `"choices"`) {
		t.Errorf("logged body leaked the backend's native openai shape:\n%s", rb)
	}
	if rb == "" {
		t.Error("logged body is empty (resp.Body was read+closed before capture)")
	}
}

// TestForward_Convert_StreamingCountsTokens is the F5 regression: token stats
// must NOT be permanently 0 on converted routes. Forward (anthropic client →
// openai backend) injects stream_options.include_usage and the transformer
// carries completion_tokens into message_delta; reverse (openai client →
// anthropic backend) emits a final chunk carrying usage. The usageScanner sees
// the converted stream and attributes tokens to (provider, model).
func TestForward_Convert_StreamingCountsTokens(t *testing.T) {
	// Forward: openai backend streams a usage-bearing final chunk.
	fwdUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify the converted request asked for usage.
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"include_usage":true`) {
			t.Errorf("converted openai request did not request include_usage: %s", string(b))
		}
		w.Header().Set("content-type", "text/event-stream")
		io.WriteString(w, `data: {"model":"gpt-x","choices":[{"delta":{"content":"hi"}}]}`+"\n\n")
		io.WriteString(w, `data: {"model":"gpt-x","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":7}}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer fwdUp.Close()
	fwdCfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: fwdUp.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"claude-x": {{Provider: "oai", Model: "gpt-x", Protocol: "openai"}}},
	}
	fp := newTestProxy(t, fwdCfg)
	fp.providers["oai"] = &testProv{key: "k"}
	fpx := httptest.NewServer(http.HandlerFunc(fp.Handler))
	defer fpx.Close()
	req, _ := http.NewRequest(http.MethodPost, fpx.URL+"/v1/messages", strings.NewReader(`{"model":"claude-x","max_tokens":50,"messages":[{"role":"user","content":"hi"}],"stream":true}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	// Output (7) AND input (10) must be attributed: the transformer carries the
	// trailing prompt_tokens into message_delta.usage.input_tokens, and the
	// usageScanner reads input_tokens there (openai delivers prompt_tokens at the
	// trailing chunk, after message_start already fired with 0).
	if got := fp.tokens.Snapshot()[counters.PMKey{Provider: "oai", Model: "gpt-x"}]; got.Output != 7 || got.Input != 10 {
		t.Errorf("forward converted tokens: input=%d output=%d want 10/7", got.Input, got.Output)
	}

	// Reverse: anthropic backend streams usage-bearing message_start/delta.
	revUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		io.WriteString(w, `event: message_start`+"\n"+`data: {"type":"message_start","message":{"usage":{"input_tokens":12}}}`+"\n\n")
		io.WriteString(w, `event: content_block_delta`+"\n"+`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"yo"}}`+"\n\n")
		io.WriteString(w, `event: message_delta`+"\n"+`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`+"\n\n")
		io.WriteString(w, `event: message_stop`+"\n"+`data: {"type":"message_stop"}`+"\n\n")
	}))
	defer revUp.Close()
	revCfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"ant": {AnthropicBaseURL: revUp.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"gpt-x": {{Provider: "ant", Model: "claude", Protocol: "anthropic"}}},
	}
	rp := newTestProxy(t, revCfg)
	rp.providers["ant"] = &testProv{key: "k"}
	rpx := httptest.NewServer(http.HandlerFunc(rp.Handler))
	defer rpx.Close()
	req2, _ := http.NewRequest(http.MethodPost, rpx.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-x","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if got := rp.tokens.Snapshot()[counters.PMKey{Provider: "ant", Model: "claude"}]; got.Input != 12 || got.Output != 4 {
		t.Errorf("reverse converted tokens: input=%d output=%d want 12/4 (F5: transformer emits usage chunk)", got.Input, got.Output)
	}
}

// ---- protocol_integration_support_test.go ----

func unmarshalMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("unmarshal %q: %v", body, err)
	}
	return value
}

func asMap(value any) map[string]any {
	result, _ := value.(map[string]any)
	return result
}

func strOpt(value any) string {
	result, _ := value.(string)
	return result
}

func strOf(value any) string {
	if result, ok := value.(string); ok {
		return result
	}
	body, _ := json.Marshal(value)
	return strings.Trim(string(body), `"`)
}

func intOf(value any) int {
	switch number := value.(type) {
	case float64:
		return int(number)
	case int:
		return number
	default:
		return 0
	}
}

func mustJSONStr(t *testing.T, value string) string {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

type sseEvent struct {
	event string
	data  string
}

func drainSSE(t *testing.T, reader io.Reader) []sseEvent {
	t.Helper()
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("drainSSE read: %v", err)
	}
	return parseSSE(string(raw))
}

func parseSSE(raw string) []sseEvent {
	var events []sseEvent
	pending := ""
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case line == "":
			pending = ""
		case strings.HasPrefix(line, "event:"):
			pending = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			events = append(events, sseEvent{
				event: pending,
				data:  strings.TrimSpace(strings.TrimPrefix(line, "data:")),
			})
			pending = ""
		}
	}
	return events
}

func sseEventType(event sseEvent) string {
	if event.event != "" {
		return event.event
	}
	if event.data == "[DONE]" {
		return "[DONE]"
	}
	var body map[string]any
	if json.Unmarshal([]byte(event.data), &body) == nil {
		if typ := strOpt(body["type"]); typ != "" {
			return typ
		}
		if object := strOpt(body["object"]); object != "" {
			return object
		}
	}
	return event.data
}

func sseEventTypes(events []sseEvent) []string {
	types := make([]string, 0, len(events))
	for _, event := range events {
		types = append(types, sseEventType(event))
	}
	return types
}

func sseCount(events []sseEvent, typ string) int {
	count := 0
	for _, event := range events {
		if sseEventType(event) == typ {
			count++
		}
	}
	return count
}

func sseFilter(events []sseEvent, typ string) []sseEvent {
	var filtered []sseEvent
	for _, event := range events {
		if sseEventType(event) == typ {
			filtered = append(filtered, event)
		}
	}
	return filtered
}

func assertNoSSEError(t *testing.T, events []sseEvent) {
	t.Helper()
	for _, event := range events {
		if event.event == "error" {
			t.Fatalf("unexpected SSE error event: %s", event.data)
		}
		var body map[string]any
		if json.Unmarshal([]byte(event.data), &body) == nil && body["error"] != nil {
			t.Fatalf("unexpected SSE error payload: %s", event.data)
		}
	}
}

func sseDataMap(t *testing.T, event sseEvent) map[string]any {
	t.Helper()
	return unmarshalMap(t, []byte(event.data))
}

const responsesTextSSE = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"gpt-x"}}` + "\n\n" +
	"event: response.output_item.added\n" +
	`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_0","role":"assistant","content":[]}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"hel"}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"lo"}` + "\n\n" +
	"event: response.output_item.done\n" +
	`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_0","status":"completed"}}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-x","usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}` + "\n\n"

// ---- protocol_capabilities_integration_test.go ----

// (TestWriteUnsupportedConversionError_ProtocolEnvelopes moved to
// internal/protocol — owner package of the error-envelope writer.)

func TestForward_UnsupportedTargetFallsThroughToCompatibleProtocol(t *testing.T) {
	var anthropicCalls atomic.Int32
	anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicCalls.Add(1)
		t.Error("unsupported converted target was called")
	}))
	defer anthropic.Close()
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"id":"c","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer chat.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"ant":  {Provider: testProviderID, AnthropicBaseURL: anthropic.URL, OpenAIBaseURL: anthropic.URL},
			"chat": {Provider: testProviderID, OpenAIBaseURL: chat.URL},
		},
		Routes: map[string][]configdomain.RouteTarget{"m": {
			{Provider: "ant", Model: "claude", Protocol: "anthropic", Priority: 0},
			{Provider: "chat", Model: "gpt", Protocol: "openai", Priority: 1},
		}},
	}
	p := newTestProxy(t, cfg)
	p.providers["ant"] = &testProv{key: "k"}
	p.providers["chat"] = &testProv{key: "k"}
	server := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer server.Close()

	code, body := post(t, server.URL+"/v1/chat/completions", `{"model":"m","n":2,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK || anthropicCalls.Load() != 0 || !strings.Contains(body, `"content":"ok"`) {
		t.Fatalf("status=%d anthropic_calls=%d body=%s", code, anthropicCalls.Load(), body)
	}
}

// ---- proxy_protocol_integration_test.go ----

// --- UC1: anthropic request resolved via explicit alias route + forwarded with /v1 kept ---

// --- UC2: openai request strips the client /v1 prefix ---
