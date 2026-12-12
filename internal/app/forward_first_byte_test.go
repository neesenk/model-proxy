package app

import (
	"bytes"
	"context"
	"fmt"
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

// TestForward_ZeroByteStreamDoesNotRecordFirstByteSample: regression
// (2026-12-02 17:38–17:44: upstream returned 200 SSE headers and stalled until
// the client timed out before any body byte arrived). Such a response must log
// client-disconnect attribution, still count the committed request/duration,
// and record NO first_byte_count, TTFTSum, or LatencySum.
// Ordering is a channel hand-off: the upstream signals once its 200 headers are
// flushed, and the client cancels only after that signal, so no body byte can
// precede the cancel and no sleep is involved.
func TestForward_ZeroByteStreamDoesNotRecordFirstByteSample(t *testing.T) {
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
	if gotLogs := logs.text(); !strings.Contains(gotLogs, "client disconnected mid-stream before its terminal — nothing synthesized; not an upstream fault") {
		t.Errorf("expected client-disconnect attribution line in serve.log:\n%s", gotLogs)
	}
}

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
// terminal is no first token: no first_byte_count / TTFT sample,
// and the request-log row keeps ttft_ms = 0. (A client that already left is
// the other half of the rule: see
// TestForward_ZeroByteStreamDoesNotRecordFirstByteSample.)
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

// TestForward_CommittedTimingSpansFastFailRedispatch pins the client-visible
// side of the hop clock (2026-12-03 daily check): a request whose first
// dispatch stalls on a connection that then dies without a response byte is
// redispatched on the same target and commits — and its request-log
// latency_ms/ttft_ms plus its LAT/TTFT/duration samples carry the stall. The
// executor used to restart its clock at the redispatch, so a 60s wait before
// an unexpected EOF committed as 51s with TTFT 30s: the request log
// under-read the client's wait and the scheduling quality EWMA scored the
// account by the second try alone. The stall is a channel hand-off released
// once the clock has demonstrably moved — no sleep (a failed leg's wall time
// already spans the same retries; see TestServeLegCarriesHopLatencyAndUpstreamModel).
func TestForward_CommittedTimingSpansFastFailRedispatch(t *testing.T) {
	const stream = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	entered := make(chan time.Time, 1)
	release := make(chan struct{})
	up := newHitFakeUpstream(t, func(hit int, w http.ResponseWriter, _ *http.Request) {
		if hit == 1 {
			// First dispatch: the request was fully received, then — once the
			// test has held the answer past the stall — the connection is
			// severed without a response byte; the proxy reads an EOF.
			entered <- time.Now()
			<-release
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		io.WriteString(w, stream)
	})
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"ff": {OpenAIBaseURL: up.srv.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"m1": {{Provider: "ff", Model: "m1"}}},
	}
	p, dir, drain := newReqLogProxy(t, cfg)
	p.mu.Lock()
	p.providers["ff"] = &testProv{key: "ff"}
	p.mu.Unlock()
	server := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(server.Close)

	type answer struct {
		status int
		body   string
		err    error
	}
	served := make(chan answer, 1)
	go func() {
		resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"m1","stream":true,"messages":[{"role":"user","content":"ping"}]}`))
		if err != nil {
			served <- answer{err: err}
			return
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		served <- answer{status: resp.StatusCode, body: string(body)}
	}()
	firstEntered := <-entered
	const stall = 5 * time.Millisecond
	testsyn.WaitUntil(t, "clock advanced past the stalled first dispatch", func() bool {
		return time.Since(firstEntered) >= stall
	})
	close(release)
	got := <-served
	if got.err != nil || got.status != http.StatusOK || !strings.Contains(got.body, "[DONE]") {
		t.Fatalf("client answer = %+v, want the redispatched 200 stream", got)
	}
	if up.hits() != 2 {
		t.Fatalf("upstream hits = %d, want 2 (stalled dispatch + redispatch on the same target)", up.hits())
	}

	// The first-byte sample is recorded in the same Committed effect as the
	// request counter — waiting for the counter waits for the sample.
	key := counters.PMKey{Provider: "ff", Model: "m1"}
	snap := awaitCommitMetrics(t, p, key)[key]
	// Milliseconds() truncates; the stall alone guarantees more than floor.
	const floor = uint64(4)
	if snap.Requests != 1 || snap.FirstByteCount != 1 ||
		snap.LatencySum < floor || snap.TTFTSum < floor || snap.DurationSum < floor {
		t.Errorf("committed samples = requests %d samples %d latency %dms ttft %dms duration %dms, want one first-byte sample carrying the stalled first try (>= %dms each)",
			snap.Requests, snap.FirstByteCount, snap.LatencySum, snap.TTFTSum, snap.DurationSum, floor)
	}

	// The request-log row is what the Requests page and the index show.
	drain()
	rows := allRecords(t, dir)
	if len(rows) != 1 || rows[0].AttemptOnly || rows[0].Status != http.StatusOK || rows[0].Provider != "ff" {
		t.Fatalf("request-log rows = %+v, want exactly the redispatched 200 (a same-target redispatch is not a hop, so there is no leg)", rows)
	}
	if rows[0].LatencyMs < int64(floor) || rows[0].TTFTMs < int64(floor) {
		t.Errorf("request-log row = latency_ms %d ttft_ms %d, want both to cover the stalled first try (>= %dms)", rows[0].LatencyMs, rows[0].TTFTMs, floor)
	}
}

// TestForward_ClientStopsReadingIsBoundedByUpstreamTimeout: the production
// path end to end — proxy handler, request log, forward's byte-counting
// writer, the executor's timing writer, the connection. A peer that keeps
// its connection but reads nothing parked two handlers for 8h+ on
// 2026-11-26 (they only ended on a restart's forced close). The account's
// in-flight slot must come back once the request's upstream timeout (plus the
// tail grace) has expired, the account must stay schedulable (a stalled
// client is not an upstream fault), and serve.log must name the stopped
// reader.
func TestForward_ClientStopsReadingIsBoundedByUpstreamTimeout(t *testing.T) {
	logs := captureServeLog(t)
	const budget = 250 * time.Millisecond
	goroutines := testsyn.Goroutines()
	t.Cleanup(func() { testsyn.LeakCheck(t, goroutines, "stalled-client forward") })

	// Streaming requests get an endless stream; anything else is served
	// normally, so the account's schedulability can be probed afterwards.
	frame := bytes.Repeat([]byte(`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"hi"}}]}`+"\n\n"), 512)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"stream":true`) {
			staticResponder(http.StatusOK, `{"ok":"direct"}`)(w, r)
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		for {
			if _, err := w.Write(frame); err != nil {
				return
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			default:
			}
		}
	}))
	t.Cleanup(upstream.Close)

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {OpenAIBaseURL: upstream.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{"m1": {
			{Provider: "a", Model: "m1", Priority: 1},
		}},
		Scheduling: configdomain.Scheduling{UpstreamTimeout: budget.String(), StreamKeepalive: "20ms"},
	}
	proxy, _, _ := newReqLogProxy(t, cfg)
	proxy.providers["a"] = &testProv{key: "a"}

	// The stalled peer connects over an unbuffered pipe: its first response
	// byte is already blocked, with no kernel socket buffers to fill first.
	listener := testsyn.NewSilentPeerListener()
	finished := make(chan struct{}, 1)
	server := &httptest.Server{
		Listener: listener,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxy.Handler(w, r)
			finished <- struct{}{}
		})},
	}
	server.Start()
	t.Cleanup(server.Close)

	client, err := listener.Connect()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	body := `{"model":"m1","stream":true,"messages":[{"role":"user","content":"ping"}]}`
	sent := time.Now()
	if _, err := fmt.Fprintf(client, "POST /v1/chat/completions HTTP/1.1\r\nHost: proxy.test\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
		t.Fatal(err)
	}

	// The request is dispatched and holds the account's slot while its
	// response sits behind the silent peer.
	testsyn.WaitUntil(t, "the stalled request to occupy account a", func() bool {
		return proxy.runtimeState.Concurrency("a").Inflight == 1
	})

	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatalf("proxy handler still parked in the client write %v after its %v upstream timeout expired", 10*time.Second, budget)
	}
	if elapsed := time.Since(sent); elapsed < 2*budget-20*time.Millisecond {
		t.Fatalf("handler returned after %v, before the %v budget + tail grace expired", elapsed, budget)
	}
	if inflight := proxy.runtimeState.Concurrency("a").Inflight; inflight != 0 {
		t.Fatalf("account a still holds %d in-flight request(s); a stalled peer must not pin its occupancy", inflight)
	}

	// The stalled line is the only stream attribution; nothing blames the
	// upstream, and the account keeps serving.
	const stalled = "client stopped reading — a client write blocked past the upstream timeout; stream abandoned; not an upstream fault"
	if n := strings.Count(logs.text(), stalled); n != 1 {
		t.Fatalf("serve.log lines naming the stalled client = %d, want exactly 1:\n%s", n, logs.text())
	}
	if logged := logs.text(); strings.Contains(logged, "upstream error") || strings.Contains(logged, "scheduling timeout") || strings.Contains(logged, "client disconnected mid-stream") {
		t.Fatalf("a stalled client was misattributed:\n%s", logged)
	}
	probe := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(probe.Close)
	status, got, _ := postUnstuck(t, probe.URL+"/v1/chat/completions", concurrencyChatBody)
	if status != http.StatusOK || !strings.Contains(got, "direct") {
		t.Fatalf("request after the stall = %d %s, want account a's 200", status, got)
	}
}
