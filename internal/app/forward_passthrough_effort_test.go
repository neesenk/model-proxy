package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	configdomain "model-proxy/internal/config"
)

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
