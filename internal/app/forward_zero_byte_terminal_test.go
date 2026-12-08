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

// zeroByteSSEUpstream is an upstream that commits 200 text/event-stream
// headers, holds until the test closes release, then severs the connection
// without a body byte (the proxy reads an unexpected EOF). entered carries
// the moment the headers went out.
func zeroByteSSEUpstream(t *testing.T) (srv *httptest.Server, entered <-chan time.Time, release chan struct{}) {
	t.Helper()
	enteredCh := make(chan time.Time, 1)
	releaseCh := make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		enteredCh <- time.Now()
		<-releaseCh
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	}))
	t.Cleanup(srv.Close)
	return srv, enteredCh, releaseCh
}

// chatAnswer is one client's whole view of a chat completion.
type chatAnswer struct {
	status int
	body   string
	err    error
}

// postChat posts one chat completion (optional headers) and reports what the
// client received. Goroutine-safe (no testing.T): for a request that has to
// run while the test holds the upstream.
func postChat(url, body string, headers map[string]string) chatAnswer {
	req, err := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return chatAnswer{err: err}
	}
	req.Header.Set("content-type", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return chatAnswer{err: err}
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return chatAnswer{status: resp.StatusCode, body: string(raw)}
}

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
	up, entered, release := zeroByteSSEUpstream(t)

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

	served := make(chan chatAnswer, 1)
	go func() {
		served <- postChat(px.URL, `{"model":"zb-m","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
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

// TestForward_ZeroByteStreamCountsAsEmptyOKBadRun: the empty_ok escalation
// signal judges a committed 200 by the answer's UPSTREAM bytes. A stream the
// upstream ended before its first data line is that signal's own case — but
// with the caller still connected the proxy appends its error terminal, so
// the client-facing byte count is not zero. Judged on client bytes the
// request was recorded as a GOOD run (one that resets a latch's bad-run
// streak) instead of the bad run it is. The client's EOF is the sync point:
// an HTTP/1.1 response ends only after the handler returns, and the latch
// outcome is recorded inside it, before that return.
func TestForward_ZeroByteStreamCountsAsEmptyOKBadRun(t *testing.T) {
	up, entered, release := zeroByteSSEUpstream(t)
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zb": {OpenAIBaseURL: up.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"zb-m": {{Provider: "zb", Model: "zb-rt"}},
		},
		RoutePolicies: map[string]configdomain.RoutePolicy{
			"zb-m": {
				Escalation: &configdomain.EscalationConfig{
					BadSignals:  []string{"empty_ok"},
					Consecutive: 1,
					Target:      configdomain.RouteTarget{Provider: "zb", Model: "zb-rt"},
					Dwell:       "30m",
				},
			},
		},
	}
	p, _, _ := newReqLogProxy(t, cfg)
	p.mu.Lock()
	p.providers["zb"] = &testProv{key: "zb"}
	p.mu.Unlock()
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(px.Close)

	const session = "sess-empty-ok"
	served := make(chan chatAnswer, 1)
	go func() {
		served <- postChat(px.URL, `{"model":"zb-m","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"x-claude-code-session-id": session})
	}()
	<-entered
	close(release)
	got := <-served
	if got.err != nil {
		t.Fatalf("client request failed: %v (the headers were committed before the cut, so the answer must complete)", got.err)
	}
	if got.status != http.StatusOK || !strings.Contains(got.body, `"error"`) {
		t.Fatalf("client answer = status %d body %q, want 200 carrying the proxy-written error terminal", got.status, got.body)
	}
	if latch, ok := p.runtimeState.LatchValue(session, "zb-m"); !ok || latch.Target != "zb/zb-rt" {
		t.Fatalf("latch after the zero-byte answer = %+v ok=%v, want the escalation target zb/zb-rt: an upstream that answered nothing is an empty_ok bad run", latch, ok)
	}
}
