package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
)

// TestForward_FirstByteSamplesOnlyFromStreamedAnswers pins the first-byte
// metrics through the forward path (docs/web-api.md «延迟与失败口径»): LAT
// (upstream headers) and TTFT are sampled only from answers that streamed. A
// buffered answer is a request and a duration but brings no first byte, so it
// adds to neither sum nor the sample count both averages divide by
// (2026-11-27: 118 non-stream calls of 55–100s raised every account's mean by
// 34–55%). The agent dimension follows the same rule. The upstream delays
// before answering so a wrongly recorded buffered sample would be measurable.
func TestForward_FirstByteSamplesOnlyFromStreamedAnswers(t *testing.T) {
	const completion = `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`
	const stream = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The generation time under test: a buffered answer's first byte
		// recorded as a sample in spite of the rule must be measurable.
		time.Sleep(8 * time.Millisecond)
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("content-type", "text/event-stream")
			io.WriteString(w, stream)
			return
		}
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, completion)
	}))
	defer up.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"fb-buffered": {OpenAIBaseURL: up.URL, Provider: testProviderID},
			"fb-stream":   {OpenAIBaseURL: up.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"fb-buffered": {{Provider: "fb-buffered", Model: "fb-buffered-rt"}},
			"fb-stream":   {{Provider: "fb-stream", Model: "fb-stream-rt"}},
		},
	}
	p := newTestProxy(t, cfg)
	for name := range cfg.Providers {
		p.providers[name] = &testProv{key: name}
	}
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	// post drives one request as a "curl" client (so the agent dimension is
	// populated too) and returns the committed metrics snapshot.
	post := func(body string) counters.ProviderMetricsSnapshot {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, px.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("User-Agent", "curl/8.0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatalf("read response: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		model := "fb-buffered-rt"
		provider := "fb-buffered"
		if strings.Contains(body, "fb-stream") {
			model, provider = "fb-stream-rt", "fb-stream"
		}
		// The first-byte sample is recorded in the same Committed effect as
		// the request counter — waiting for the counter waits for the sample.
		pmKey := counters.PMKey{Provider: provider, Model: model}
		snap := awaitCommitMetrics(t, p, pmKey)[pmKey]
		if snap.Requests != 1 {
			t.Fatalf("%s: committed requests = %d, want 1", model, snap.Requests)
		}
		return snap
	}

	buffered := post(`{"model":"fb-buffered","messages":[{"role":"user","content":"hi"}]}`)
	if buffered.FirstByteCount != 0 || buffered.LatencySum != 0 || buffered.TTFTSum != 0 {
		t.Errorf("buffered answer recorded first-byte evidence: samples=%d latency=%d ttft=%d, want none", buffered.FirstByteCount, buffered.LatencySum, buffered.TTFTSum)
	}
	if buffered.DurationSum < 8 {
		t.Errorf("buffered answer duration = %dms, want the upstream's wait (full call time is still recorded)", buffered.DurationSum)
	}

	streamed := post(`{"model":"fb-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if streamed.FirstByteCount != 1 || streamed.LatencySum < 4 || streamed.TTFTSum < streamed.LatencySum || streamed.DurationSum < 8 {
		t.Errorf("streamed answer = samples=%d latency=%d ttft=%d duration=%d, want one sample carrying the upstream's ~8ms wait", streamed.FirstByteCount, streamed.LatencySum, streamed.TTFTSum, streamed.DurationSum)
	}

	agents := p.agents.Snapshot()
	if got := agents[counters.AgentKey{Agent: "curl", Provider: "fb-buffered", Model: "fb-buffered-rt"}]; got.Requests != 1 || got.FirstByteCount != 0 || got.TTFTSum != 0 {
		t.Errorf("agent row for the buffered answer = %+v, want the request and no first-byte sample", got)
	}
	if got := agents[counters.AgentKey{Agent: "curl", Provider: "fb-stream", Model: "fb-stream-rt"}]; got.Requests != 1 || got.FirstByteCount != 1 || got.TTFTSum == 0 {
		t.Errorf("agent row for the streamed answer = %+v, want one first-byte sample", got)
	}
}

// TestForward_ZeroByteStreamDoesNotRecordFirstByteOrQualitySample: regression
// (2026-12-02 17:38–17:44: upstream returned 200 SSE headers and stalled until
// the client timed out before any body byte arrived). Such a response must log
// client-disconnect attribution, still count the committed request/duration,
// and record NO first_byte_count, TTFTSum, LatencySum, or quality-EWMA TTFT.
// Ordering is a channel hand-off: the upstream signals once its 200 headers are
// flushed, and the client cancels only after that signal, so no body byte can
// precede the cancel and no sleep is involved.
func TestForward_ZeroByteStreamDoesNotRecordFirstByteOrQualitySample(t *testing.T) {
	headersSent := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(headersSent)
		<-r.Context().Done()
	}))
	defer up.Close()

	cfg := &configdomain.Config{
		Scheduling: configdomain.Scheduling{StreamKeepalive: "20ms"},
		Providers: map[string]configdomain.Provider{
			"fb-zero": {OpenAIBaseURL: up.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"fb-zero": {{Provider: "fb-zero", Model: "fb-zero-rt"}},
		},
	}
	p := newTestProxy(t, cfg)
	p.mu.Lock()
	p.providers["fb-zero"] = &testProv{key: "fb-zero"}
	p.mu.Unlock()
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	logs := captureServeLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, px.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"fb-zero","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "curl/8.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	<-headersSent
	cancel()
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	pmKey := counters.PMKey{Provider: "fb-zero", Model: "fb-zero-rt"}
	snap := awaitCommitMetrics(t, p, pmKey)[pmKey]
	if snap.Requests != 1 {
		t.Fatalf("Requests = %d, want 1", snap.Requests)
	}
	if snap.FirstByteCount != 0 || snap.LatencySum != 0 || snap.TTFTSum != 0 {
		t.Errorf("zero-byte stream recorded first-byte metrics: samples=%d lat=%d ttft=%d, want none",
			snap.FirstByteCount, snap.LatencySum, snap.TTFTSum)
	}
	if q := p.runtimeState.Dashboard(time.Now()).Quality["fb-zero"].TTFTMilliseconds; q != 0 {
		t.Errorf("zero-byte stream polluted scheduling quality TTFT = %dms, want 0", q)
	}
	if gotLogs := logs.text(); !strings.Contains(gotLogs, "client disconnected mid-stream before its terminal — nothing synthesized; not an upstream fault") {
		t.Errorf("expected client-disconnect attribution line in serve.log:\n%s", gotLogs)
	}
}
