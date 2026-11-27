package app

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
)

// TestForward_QualityTTFTOnlyFromStreamedAnswers pins which committed answers
// feed the scheduling quality EWMA (docs/architecture/runtime-state.md «Quality
// 打分») through the forward path: only an answer that streamed carries a
// first-token observation. A buffered answer — the upstream's complete JSON, or
// a stream the proxy folds into JSON for a non-stream caller — writes its first
// byte only once the whole answer exists, so its TTFT is the generation time.
// 2026-11-27: the day's 118 non-stream image calls (55–100s each) all sampled
// the 10s reference cap into the serving accounts' EWMAs. The upstream delays
// before answering so a wrongly folded TTFT would be measurable; the same
// upstream answering a stream caller is the control.
func TestForward_QualityTTFTOnlyFromStreamedAnswers(t *testing.T) {
	const completion = `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`
	const stream = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\n" +
		"data: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The generation time under test: a buffered TTFT folded in spite of
		// the fix must be measurable, so the whole answer lands after a wait.
		time.Sleep(8 * time.Millisecond)
		body, _ := io.ReadAll(r.Body)
		// qt-fold-rt is a stream-only upstream: it answers SSE even though
		// the converted request asked for a complete answer.
		if bytes.Contains(body, []byte(`"stream":true`)) || bytes.Contains(body, []byte("qt-fold-rt")) {
			w.Header().Set("content-type", "text/event-stream")
			io.WriteString(w, stream)
			return
		}
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, completion)
	}))
	defer up.Close()

	// qt-fold speaks chat on the wire: the Anthropic caller below reaches it
	// through conversion, so the stream-only upstream's answer has to be
	// folded into a JSON message.
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"qt-buffered": {OpenAIBaseURL: up.URL, Provider: testProviderID},
			"qt-fold":     {OpenAIBaseURL: up.URL, Provider: testProviderID},
			"qt-stream":   {OpenAIBaseURL: up.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"qt-buffered": {{Provider: "qt-buffered", Model: "qt-buffered-rt"}},
			"qt-fold":     {{Provider: "qt-fold", Model: "qt-fold-rt", Protocol: "openai"}},
			"qt-stream":   {{Provider: "qt-stream", Model: "qt-stream-rt"}},
		},
	}
	p := newTestProxy(t, cfg)
	for name := range cfg.Providers {
		p.providers[name] = &testProv{key: name}
	}
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	// post drives one request and pins the shape the client received, so each
	// row is proven to be the arrival shape it claims.
	post := func(path, body, provider, model, contentType, marker string) {
		t.Helper()
		resp, err := http.Post(px.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, contentType) || !bytes.Contains(got, []byte(marker)) {
			t.Fatalf("%s: response is %s %q, want %s containing %q", path, ct, got, contentType, marker)
		}
		// The quality sample is recorded in the same Committed effect as the
		// request counter — waiting for the counter waits for the sample.
		key := counters.PMKey{Provider: provider, Model: model}
		if snap := awaitCommitMetrics(t, p, key)[key]; snap.Requests != 1 {
			t.Fatalf("%s: committed requests = %d, want 1", path, snap.Requests)
		}
	}
	post("/v1/chat/completions", `{"model":"qt-buffered","messages":[{"role":"user","content":"hi"}]}`,
		"qt-buffered", "qt-buffered-rt", "application/json", `"object":"chat.completion"`)
	post("/v1/messages", `{"model":"qt-fold","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		"qt-fold", "qt-fold-rt", "application/json", `"type":"message"`)
	post("/v1/chat/completions", `{"model":"qt-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		"qt-stream", "qt-stream-rt", "text/event-stream", "chat.completion.chunk")

	quality := p.runtimeState.Dashboard(time.Now()).Quality
	for _, buffered := range []string{"qt-buffered", "qt-fold"} {
		if got := quality[buffered].TTFTMilliseconds; got != 0 {
			t.Errorf("buffered answer on %s folded its TTFT into the quality EWMA: %dms, want no sample", buffered, got)
		}
	}
	// Control: the streamed answer's first token is evidence — the upstream's
	// wait, well under the 10s reference cap.
	if got := quality["qt-stream"].TTFTMilliseconds; got < 4 || got > 9000 {
		t.Errorf("streamed answer TTFT = %dms, want the upstream's ~8ms first-token wait", got)
	}
}
