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
