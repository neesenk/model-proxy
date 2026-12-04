package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
	"model-proxy/internal/testsyn"
)

// TestForward_ZeroByteStreamDeliversErrorTerminal: regression (2026-12-03:
// 30 committed 200 text/event-stream answers reached a batch client as "200 +
// empty body" — the upstream sent its headers and the connection died before
// the first data byte). The response headers were already committed, so no
// failover was possible; the stream must at least end fail-closed — the
// client receives the protocol-native error terminal instead of a bare empty
// 200, which lenient clients read as a zero-chunk success. The proxy-written
// terminal is no first token: no first_byte_count / TTFT / quality sample,
// and the request-log row keeps ttft_ms = 0. (A client that already left is
// the other half of the rule: see
// TestForward_ZeroByteStreamDoesNotRecordFirstByteOrQualitySample.)
//
// The upstream holds its headers for a demonstrable while before the cut —
// a channel hand-off released once the clock has moved — so a TTFT wrongly
// stamped on the proxy's terminal would be measurable. No sleep is involved.
func TestForward_ZeroByteStreamDeliversErrorTerminal(t *testing.T) {
	const terminal = `data: {"error":{"code":null,"message":"upstream stream ended without a terminal finish_reason","param":null,"type":"api_error"}}` + "\n\n"
	entered := make(chan time.Time, 1)
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// 200 SSE headers are flushed, then — once the test has held the
		// answer past the stall — the connection is severed without a body
		// byte: the proxy reads an unexpected EOF.
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		entered <- time.Now()
		<-release
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	}))
	defer up.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zb": {OpenAIBaseURL: up.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"zb-m": {{Provider: "zb", Model: "zb-rt"}},
		},
	}
	p, dir, drain := newReqLogProxy(t, cfg)
	p.mu.Lock()
	p.providers["zb"] = &testProv{key: "zb"}
	p.mu.Unlock()
	logs := captureServeLog(t)
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	type answer struct {
		status int
		body   string
		err    error
	}
	served := make(chan answer, 1)
	go func() {
		resp, err := http.Post(px.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"zb-m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			served <- answer{err: err}
			return
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		served <- answer{status: resp.StatusCode, body: string(body)}
	}()
	headersAt := <-entered
	const stall = 5 * time.Millisecond
	testsyn.WaitUntil(t, "clock advanced past the stalled upstream headers", func() bool {
		return time.Since(headersAt) >= stall
	})
	close(release)
	got := <-served
	if got.err != nil {
		t.Fatalf("client request failed: %v (the headers were committed before the cut, so the answer must complete)", got.err)
	}
	if got.status != http.StatusOK || got.body != terminal {
		t.Fatalf("client answer = status %d body %q, want 200 with the protocol-native error terminal %q", got.status, got.body, terminal)
	}

	key := counters.PMKey{Provider: "zb", Model: "zb-rt"}
	snap := awaitCommitMetrics(t, p, key)[key]
	if snap.Requests != 1 || snap.FirstByteCount != 0 || snap.LatencySum != 0 || snap.TTFTSum != 0 {
		t.Errorf("metrics = requests %d samples %d latency %d ttft %d, want the request and no first-byte sample (the terminal is proxy-written)",
			snap.Requests, snap.FirstByteCount, snap.LatencySum, snap.TTFTSum)
	}
	if q := p.runtimeState.Dashboard(time.Now()).Quality["zb"].TTFTMilliseconds; q != 0 {
		t.Errorf("the proxy-written terminal polluted scheduling quality TTFT = %dms, want 0", q)
	}

	drain()
	rows := allRecords(t, dir)
	if len(rows) != 1 || rows[0].AttemptOnly || rows[0].Status != http.StatusOK || rows[0].Provider != "zb" {
		t.Fatalf("request-log rows = %+v, want exactly the committed 200 from zb", rows)
	}
	if rows[0].ResponseBody != terminal {
		t.Errorf("request-log response body = %q, want the terminal the client received %q", rows[0].ResponseBody, terminal)
	}
	if rows[0].LatencyMs < 4 {
		t.Errorf("request-log latency_ms = %d, want the stalled wait (>= 4ms)", rows[0].LatencyMs)
	}
	if rows[0].TTFTMs != 0 {
		t.Errorf("request-log ttft_ms = %d, want 0: no upstream byte ever arrived", rows[0].TTFTMs)
	}
	if got := logs.text(); !strings.Contains(got, "upstream stream ended before its first data line — synthesized a protocol-native error terminal for the client (delivered)") {
		t.Errorf("expected the before-first-data-line attribution in serve.log:\n%s", got)
	}
}
