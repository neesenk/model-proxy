package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/requestlog"
)

// anthropicPassthroughModel is the model name the streams below carry
// themselves: the passthrough has nothing to normalize.
const anthropicPassthroughModel = "deepseek-v4.1-flash"

// forwardAnthropicPassthrough streams one upstream anthropic body through the
// proxy's /v1/messages passthrough with the request log aggregating, asserts
// the client got the upstream bytes verbatim, and returns the proxy (its live
// token counter still readable) together with the drained request-log records.
func forwardAnthropicPassthrough(t *testing.T, stream []byte) (*Proxy, []requestlog.Record) {
	t.Helper()
	const model = anthropicPassthroughModel
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write(stream)
	}))
	defer upstream.Close()
	proxy := newTestProxy(t, &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"backend": {OpenAIBaseURL: upstream.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			model: {{Provider: "backend", Model: model, Protocol: "anthropic"}},
		},
	})
	proxy.providers["backend"] = &testProv{key: "test-token"}
	dir := t.TempDir()
	proxy.initRequestLog(configdomain.RequestLogConfig{Enabled: true, Dir: dir, AggregateStreams: true})
	proxy.reqLogStarted = proxy.lifecycle.Run(func(<-chan struct{}) { proxy.reqLog.Run() })
	proxy.reqLogIndexStarted = proxy.lifecycle.Run(func(<-chan struct{}) { proxy.reqLogIndex.Run() })
	server := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	defer server.Close()

	code, clientBody := post(t, server.URL+"/v1/messages",
		`{"model":"`+model+`","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK || clientBody != string(stream) {
		t.Fatalf("client = (%d, %q), want the upstream stream byte-for-byte", code, clientBody)
	}
	awaitCommitMetrics(t, proxy, counters.PMKey{Provider: "backend", Model: model})
	proxy.Close() // drains the request logger
	records := allRecords(t, dir)
	if len(records) != 1 {
		t.Fatalf("request log record count = %d, want 1", len(records))
	}
	return proxy, records
}

// TestForward_RequestLog_AnthropicTerminalUsageDialect: a passthrough
// anthropic stream whose message_delta replaces the figures message_start
// reported (step-plan's placeholder split, recorded from the 2026-11-24
// serve logs) reads as one ledger everywhere the request is accounted — the
// live token counter and the request-log record — and, now that the usage
// projection agrees with the stream fold, is stored as its aggregated JSON.
// The usage-equality gate used to keep every such stream raw and index the
// placeholder cache_read instead (94,668 cache-read tokens that day where the
// terminal frames reported 60,160).
func TestForward_RequestLog_AnthropicTerminalUsageDialect(t *testing.T) {
	stream, err := os.ReadFile(filepath.Join("..", "..", "testdata", "wire", "anthropic_step-plan_tool.sse"))
	if err != nil {
		t.Fatal(err)
	}
	proxy, records := forwardAnthropicPassthrough(t, stream)
	want := counters.TokenUsage{Input: 5670, Output: 672, CacheRead: 4864, Requests: 1}
	assertAnthropicPassthroughLedgers(t, proxy, records[0], stream, want)
}

// TestForward_RequestLog_AnthropicPerDeltaUsageDialect: step-plan's wire shape
// recorded on 2026-12-05 — the message_start placeholder split is ALSO repeated
// at the top level of every content_block_delta frame. Those frames are not
// usage frames: the live counter never read them, but the index ledger folded
// them into its untyped per-field maximum, so a stream read differently from
// its own fold — that tripped the usage-equality gate of aggregateStream (all
// 11 such records of the day were stored as raw SSE) and indexed the
// placeholder cache_read (259,353 tokens the terminal frames never reported).
func TestForward_RequestLog_AnthropicPerDeltaUsageDialect(t *testing.T) {
	const placeholder = `{"input_tokens":1,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":10533}`
	frame := func(event, data string) string { return "event: " + event + "\ndata: " + data + "\n\n" }
	const interim = `,"cache_creation_input_tokens":0,"cache_read_input_tokens":10533}`
	// Built here, not recorded: the recorded fixtures hold real session content.
	stream := strings.Join([]string{
		frame("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"`+anthropicPassthroughModel+`","content":[],"stop_reason":null,"usage":`+placeholder+`}}`),
		frame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		frame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"he"},"usage":{"input_tokens":1,"output_tokens":8`+interim+`}`),
		frame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"llo"},"usage":{"input_tokens":1,"output_tokens":671`+interim+`}`),
		frame("content_block_stop", `{"type":"content_block_stop","index":0}`),
		frame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":5670,"output_tokens":672,"cache_creation_input_tokens":0,"cache_read_input_tokens":4864}}`),
		frame("message_stop", `{"type":"message_stop"}`),
	}, "")
	proxy, records := forwardAnthropicPassthrough(t, []byte(stream))
	want := counters.TokenUsage{Input: 5670, Output: 672, CacheRead: 4864, Requests: 1}
	assertAnthropicPassthroughLedgers(t, proxy, records[0], []byte(stream), want)
}

// assertAnthropicPassthroughLedgers checks the three readings of one streamed
// request: the live token counter, the request-log record's storage form
// (aggregated, wire size kept), and the usage projected from the stored body.
func assertAnthropicPassthroughLedgers(t *testing.T, proxy *Proxy, record requestlog.Record, stream []byte, want counters.TokenUsage) {
	t.Helper()
	key := counters.TokenKey{Provider: "backend", Model: anthropicPassthroughModel}
	if got := proxy.tokens.Snapshot()[key]; got != want {
		t.Errorf("committed tokens = %+v, want %+v", got, want)
	}
	if !record.ResponseAggregated || record.ResponseSize != int64(len(stream)) {
		t.Errorf("record aggregated=%v size=%d, want aggregated with wire size %d", record.ResponseAggregated, record.ResponseSize, len(stream))
	}
	if got, want := requestlog.ExtractUsage(record.ResponseBody), (requestlog.Usage{Input: want.Input, Output: want.Output, CacheRead: want.CacheRead}); got != want {
		t.Errorf("usage projected from the logged record = %+v, want %+v", got, want)
	}
}
