package counters

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDetectAgent(t *testing.T) {
	cases := []struct {
		name string
		ua   string
		hdr  map[string]string
		want string
	}{
		{"claude session header", "", map[string]string{"x-claude-code-session-id": "s"}, "claude-code"},
		// UA takes precedence over x-claude-code-session-id: non-Claude clients
		// may reuse that header for session stickiness while identifying
		// themselves in User-Agent.
		{"ua beats claude session header", "ssc-analysis/1.0", map[string]string{"x-claude-code-session-id": "s"}, "ssc-analysis"},
		{"known ua beats claude session header", "codex_cli_rs/0.5.0", map[string]string{"x-claude-code-session-id": "s"}, "codex"},
		{"claude-cli ua", "claude-cli/1.2.3", nil, "claude-code"},
		{"codex ua", "codex_cli_rs/0.5.0", nil, "codex"},
		{"opencode ua", "opencode/0.1", nil, "opencode"},
		{"pi ua", "pi/2.0", nil, "pi"},
		// pi-ai (pi >= 0.85) sends "pi (<platform> <release>; <arch>)" for LLM calls.
		{"pi ai ua", "pi (darwin 25.6.0; arm64)", nil, "pi"},
		{"pi ai ua embedded", "somehost pi (darwin 25.6.0; arm64)", nil, "pi"},
		{"pi ua with version detail", "pi/0.85.1 (darwin; node/v26.8.1; arm64)", nil, "pi"},
		{"not pi (substring)", "pinecone/1.0", nil, "pinecone"},
		{"not pi (prefix only)", "pip/24.0", nil, "pip"},
		{"no ua", "", nil, "unknown"},
		// Unrecognized UAs fall back to their product token instead of a flat
		// "other", so unknown clients stay distinguishable.
		{"unrecognized curl", "curl/8.0", nil, "curl"},
		{"unrecognized go", "Go-http-client/2.0", nil, "go-http-client"},
		{"unrecognized python", "python-requests/2.31.0", nil, "python-requests"},
		{"unrecognized caps lowered", "OpenAI/JS 4.2", nil, "openai"},
		{"unrecognized truncated", "a-very-long-client-product-name/9.9.9", nil, "a-very-long-client-produ"},
		// No usable product token: label with the raw UA instead of "other".
		{"garbage raw ua", "()/*", nil, "()/*"},
		{"punct ua", "/§!", nil, "/\u00a7!"},
		{"whitespace collapsed", "  ()  /*  ", nil, "()-/*"},
		{"whitespace only", "   ", nil, "other"},
	}
	for _, c := range cases {
		r := &http.Request{Header: http.Header{}}
		if c.ua != "" {
			r.Header.Set("user-agent", c.ua)
		}
		for k, v := range c.hdr {
			r.Header.Set(k, v)
		}
		if got := DetectAgent(r); got != c.want {
			t.Errorf("%s: DetectAgent = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestMetricsStore(t *testing.T) {
	s := NewMetricsStore()
	k := PMKey{Provider: "p", Model: "m"}
	s.Inc("p", "m", EvRequests)
	s.Inc("p", "m", EvRequests)
	s.Inc("p", "m", EvFailures)
	s.AddLatency("p", "m", 100, 40)

	snap := s.Snapshot()[k]
	if snap.Requests != 2 || snap.Failures != 1 || snap.LatencySum != 100 || snap.TTFTSum != 40 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if s.StartedAt().IsZero() {
		t.Error("StartedAt must be set")
	}

	agg := s.AggregateByProvider()["p"]
	if agg.Requests != 2 || agg.Failures != 1 {
		t.Errorf("aggregate = %+v", agg)
	}

	s.Seed(k, ProviderMetricsSnapshot{Requests: 10})
	if got := s.Snapshot()[k].Requests; got != 10 {
		t.Errorf("after Seed Requests = %d, want 10", got)
	}

	s.Reset()
	if len(s.Snapshot()) != 0 {
		t.Error("Reset must clear all entries")
	}
}

// TestMetricsStoreFirstByteSamples: AddLatency folds one observation's
// upstream-header latency and first byte into the sums AND counts the sample
// — the latency/ttft averages divide by FirstByteCount, not requests, so a
// buffered answer (which records nothing) cannot dilute them. The
// routing-observation series passes ttft 0 and still counts its latency
// sample. The count rides every projection the sums ride: snapshot,
// per-provider aggregate, seed and the in-memory half of a provider-key
// rename.
func TestMetricsStoreFirstByteSamples(t *testing.T) {
	s := NewMetricsStore()
	s.Inc("p", "m", EvRequests)
	s.Inc("p", "m", EvRequests)
	s.Inc("p", "m", EvRequests) // the third request was a buffered answer
	s.AddLatency("p", "m", 300, 320)
	s.AddLatency("p", "m", 500, 540)
	s.AddLatency("routing", "decision", 7, 0)

	snap := s.Snapshot()[PMKey{Provider: "p", Model: "m"}]
	if snap.LatencySum != 800 || snap.TTFTSum != 860 || snap.FirstByteCount != 2 {
		t.Fatalf("snapshot = %+v, want latency 800 / ttft 860 over 2 samples", snap)
	}
	if agg := s.AggregateByProvider()["p"]; agg.FirstByteCount != 2 {
		t.Errorf("aggregate = %+v, want 2 samples", agg)
	}
	routing := s.Snapshot()[PMKey{Provider: "routing", Model: "decision"}]
	if routing.LatencySum != 7 || routing.TTFTSum != 0 || routing.FirstByteCount != 1 {
		t.Errorf("routing observation = %+v, want one latency sample and no first byte", routing)
	}

	s.Seed(PMKey{Provider: "p", Model: "m"}, ProviderMetricsSnapshot{Requests: 10, LatencySum: 1000, FirstByteCount: 4})
	if got := s.Snapshot()[PMKey{Provider: "p", Model: "m"}].FirstByteCount; got != 4 {
		t.Errorf("after Seed FirstByteCount = %d, want 4", got)
	}
	s.AdoptProviderKey("p", "q")
	if got := s.Snapshot()[PMKey{Provider: "q", Model: "m"}].FirstByteCount; got != 4 {
		t.Errorf("after AdoptProviderKey FirstByteCount = %d, want the 4 moved samples", got)
	}
	s.Reset()
	if len(s.Snapshot()) != 0 {
		t.Error("Reset must clear all entries")
	}
}

func TestMetricsStoreConcurrent(t *testing.T) {
	s := NewMetricsStore()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				s.Inc("p", "m", EvRequests)
			}
		}()
	}
	wg.Wait()
	if got := s.Snapshot()[PMKey{Provider: "p", Model: "m"}].Requests; got != 800 {
		t.Errorf("concurrent Requests = %d, want 800", got)
	}
}

func TestTokenCounter(t *testing.T) {
	tc := NewTokenCounter()
	k := TokenKey{Provider: "p", Model: "m"}
	tc.Commit(k, TokenUsage{Input: 5, Output: 7, Requests: 1})
	tc.Commit(k, TokenUsage{Input: 5, Output: 3, Requests: 1})
	snap := tc.Snapshot()[k]
	if snap.Input != 10 || snap.Output != 10 || snap.Requests != 2 {
		t.Fatalf("snapshot = %+v", snap)
	}
	tc.Seed(k, TokenUsage{Input: 100})
	if got := tc.Snapshot()[k].Input; got != 100 {
		t.Errorf("after Seed Input = %d, want 100", got)
	}
	tc.Reset()
	if len(tc.Snapshot()) != 0 {
		t.Error("Reset must clear")
	}
}

func TestAgentCounter(t *testing.T) {
	a := NewAgentCounter()
	a.IncRequests("codex", "p", "m")
	a.AddTokens("codex", "p", "m", TokenUsage{Input: 3, Output: 4, CacheCreation: 1, CacheRead: 6})
	a.AddLatency("codex", "p", "m", 25, 5)
	a.AddDuration("codex", "p", "m", 1200)
	a.IncFailure("codex", "p", "m")

	got := a.Snapshot()[AgentKey{Agent: "codex", Provider: "p", Model: "m"}]
	if got.Requests != 1 || got.Input != 3 || got.Output != 4 ||
		got.CacheCreation != 1 || got.CacheRead != 6 ||
		got.LatencySum != 25 || got.TTFTSum != 5 || got.FirstByteCount != 1 ||
		got.DurationSum != 1200 || got.Failures != 1 {
		t.Fatalf("snapshot = %+v", got)
	}
	a.Reset()
	if len(a.Snapshot()) != 0 {
		t.Error("Reset must clear")
	}
}

func TestUsageScannerCommit(t *testing.T) {
	tc := NewTokenCounter()
	k := TokenKey{Provider: "p", Model: "m"}
	var agentSeen TokenUsage
	body := io.NopCloser(strings.NewReader(
		"data: {\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":5}}\n\n"))
	s := NewUsageScanner(body, k, tc, func(u TokenUsage) { agentSeen = u })
	if _, err := io.Copy(io.Discard, s); err != nil {
		t.Fatal(err)
	}
	snap := tc.Snapshot()[k]
	if snap.Input != 12 || snap.Output != 5 {
		t.Fatalf("committed = %+v", snap)
	}
	if agentSeen.Input != 12 {
		t.Errorf("agent callback = %+v", agentSeen)
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// sevenByteReader forces every Read to return at most 7 bytes so SSE lines
// split across chunks — exercising the scanner's partial-line reassembly.
type sevenByteReader struct{ r *strings.Reader }

func (c *sevenByteReader) Read(p []byte) (int, error) {
	if len(p) > 7 {
		p = p[:7]
	}
	return c.r.Read(p)
}

// TestUsageScannerShapesAndChunking: anthropic message_start/message_delta and
// openai usage lines all count (the chat frames merge into one cumulative
// reading — the largest-prompt frame's input, the maximum output; a smaller
// repeat adds nothing — and input sums both shapes' contributions); plain
// delta lines without a "usage" key count nothing; lines split across Read
// calls reassemble; an over-cap line is skipped without poisoning the next
// one (the last frame carries the larger prompt and output readings, so a
// scanner that lost it would under-report).
func TestUsageScannerShapesAndChunking(t *testing.T) {
	tc := NewTokenCounter()
	k := TokenKey{Provider: "p", Model: "m"}
	stream := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7,\"cache_read_input_tokens\":3}}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"plain delta\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2}}\n\n" +
		"data: {\"pad\":\"" + strings.Repeat("x", 70*1024) + "\"}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":900,\"completion_tokens\":5}}\n\n"
	s := NewUsageScanner(io.NopCloser(&sevenByteReader{r: strings.NewReader(stream)}), k, tc, nil)
	if _, err := io.Copy(io.Discard, s); err != nil {
		t.Fatal(err)
	}
	snap := tc.Snapshot()[k]
	want := TokenUsage{Input: 907, Output: 9, CacheRead: 3, Requests: 1}
	if snap != want {
		t.Fatalf("committed = %+v, want %+v", snap, want)
	}
}

// TestUsageScannerChatCacheSpellings pins the chat dialect's cache shares.
// The READ side has its own wire-shape and fallback tests; what they never
// carry is the WRITE share — this stream covers both write spellings (the
// converter's prompt_tokens_details.cache_write_tokens and the anthropic
// direct cache_creation_input_tokens) alongside openai's cached_tokens and
// deepseek's prompt_cache_hit_tokens. prompt_tokens is INCLUSIVE of the
// shares, so the reported input is prompt_tokens minus the two (the
// anthropic-normalized ledger requestlog.ExtractUsage keeps), and the split is
// taken TOGETHER from the frame with the largest prompt_tokens (usage chunks
// repeat cumulative counters), never field by field: pairing the early
// frame's input with the later frame's cache share would bill it twice.
func TestUsageScannerChatCacheSpellings(t *testing.T) {
	tc := NewTokenCounter()
	k := TokenKey{Provider: "p", Model: "m"}
	stream := "data: {\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":10,\"prompt_cache_hit_tokens\":100,\"prompt_tokens_details\":{\"cache_write_tokens\":5}}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":1200,\"completion_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":900},\"cache_creation_input_tokens\":40}}\n\n" +
		// A smaller trailing reading (a late frame that repeats less of the
		// cumulative counter): the split must stay with the LARGEST frame, not
		// the latest one — under latest-wins this frame's 1100/50/7 would
		// replace the answer. Output takes the max over every frame too (20,
		// not this frame's 5).
		"data: {\"usage\":{\"prompt_tokens\":1100,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":50},\"cache_creation_input_tokens\":7}}\n\n"
	s := NewUsageScanner(io.NopCloser(strings.NewReader(stream)), k, tc, nil)
	if _, err := io.Copy(io.Discard, s); err != nil {
		t.Fatal(err)
	}
	// The second frame has the largest prompt_tokens, so the whole split comes
	// from it: 1200 inclusive − 900 read − 40 written = 260 of fresh input.
	want := TokenUsage{Input: 260, Output: 20, CacheRead: 900, CacheCreation: 40, Requests: 1}
	if snap := tc.Snapshot()[k]; snap != want {
		t.Fatalf("committed = %+v, want %+v (inclusive prompt_tokens split, taken from the largest frame)", snap, want)
	}
}

// scanWireFixture replays one recorded wire stream through a UsageScanner and
// returns the committed usage.
func scanWireFixture(t *testing.T, name string) TokenUsage {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "..", "testdata", "wire", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tc := NewTokenCounter()
	k := TokenKey{Provider: "p", Model: "m"}
	s := NewUsageScanner(f, k, tc, nil)
	if _, err := io.Copy(io.Discard, s); err != nil {
		t.Fatal(err)
	}
	return tc.Snapshot()[k]
}

// TestUsageScannerAnthropicCacheWireShapes pins usage accounting on real
// recorded anthropic-protocol streams. message_delta is the terminal usage
// frame: a field it carries — including an explicit zero — is the stream's
// final value, and message_start supplies only what it omits (same rule as
// requestlog.ExtractUsage). Dialects that send zero/null usage in
// message_start still count (zhipu, aqp); ones whose terminal frame replaces
// the message_start figures are read off the terminal frame (kimi-code moves
// input into cache_read, step-plan reports a placeholder split at
// message_start — regression, serve audit 2026-11-24); and one repeating the
// same cumulative values in BOTH frames counts them once (deepseek).
func TestUsageScannerAnthropicCacheWireShapes(t *testing.T) {
	cases := []struct {
		fixture string
		want    TokenUsage
	}{
		// message_start all-zero usage; message_delta carries input 12, output 3.
		{"anthropic_zhipu.sse", TokenUsage{Input: 12, Output: 3, Requests: 1}},
		// message_start cache fields null; message_delta cache_read 64.
		{"anthropic_aqp_tool.sse", TokenUsage{Input: 112, Output: 11, CacheRead: 64, Requests: 1}},
		// message_start input 222 / cache_read 0; message_delta input 0 /
		// cache_read 222 — 222 prompt tokens, every one a cache read.
		{"anthropic_kimi-code_tool.sse", TokenUsage{Output: 82, CacheRead: 222, Requests: 1}},
		// message_start input 1 / cache_read 10533 (the whole prompt);
		// message_delta input 5670 / cache_read 4864 (the real split).
		{"anthropic_step-plan_tool.sse", TokenUsage{Input: 5670, Output: 672, CacheRead: 4864, Requests: 1}},
	}
	for _, c := range cases {
		if got := scanWireFixture(t, c.fixture); got != c.want {
			t.Errorf("%s: committed = %+v, want %+v", c.fixture, got, c.want)
		}
	}

	// deepseek repeats the same cumulative values in message_start AND
	// message_delta — they count once (naive += would give 512 cache reads).
	got := scanWireFixture(t, "anthropic_deepseek_tool.sse")
	if want := (TokenUsage{Input: 39, Output: 72, CacheRead: 256, Requests: 1}); got != want {
		t.Errorf("deepseek double-frame usage: committed = %+v, want %+v", got, want)
	}
}

// TestUsageScannerChatCachedTokensWireShapes pins cache accounting on real
// recorded chat-protocol streams: cached prompt tokens ride in
// usage.prompt_tokens_details.cached_tokens (deepseek also spells them
// prompt_cache_hit_tokens). Input keeps the anthropic-normalized ledger —
// prompt_tokens INCLUDES the cached share, so the share is subtracted and
// never lands in both Input and CacheRead.
func TestUsageScannerChatCachedTokensWireShapes(t *testing.T) {
	cases := []struct {
		fixture string
		want    TokenUsage
	}{
		{"chat_deepseek_tool.sse", TokenUsage{Input: 39, Output: 70, CacheRead: 256, Requests: 1}},
		{"chat_shopee.sse", TokenUsage{Input: 7, Output: 3, CacheRead: 4, Requests: 1}},
		// prompt_tokens_details present with cached_tokens 0 → no cache credit.
		{"chat_zhipu.sse", TokenUsage{Input: 12, Output: 389, Requests: 1}},
	}
	for _, c := range cases {
		if got := scanWireFixture(t, c.fixture); got != c.want {
			t.Errorf("%s: committed = %+v, want %+v", c.fixture, got, c.want)
		}
	}
}

// prompt_cache_hit_tokens without prompt_tokens_details still counts (the
// deepseek spelling, details preferred when both are present); its share is
// likewise deducted from Input.
func TestUsageScannerChatPromptCacheHitFallback(t *testing.T) {
	stream := "data: {\"choices\":[]}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":300,\"completion_tokens\":10,\"prompt_cache_hit_tokens\":128}}\n\n"
	tc := NewTokenCounter()
	k := TokenKey{Provider: "deepseek", Model: "d"}
	s := NewUsageScanner(io.NopCloser(strings.NewReader(stream)), k, tc, nil)
	if _, err := io.Copy(io.Discard, s); err != nil {
		t.Fatal(err)
	}
	if got := tc.Snapshot()[k]; got.CacheRead != 128 || got.Input != 172 {
		t.Errorf("committed = %+v, want cache_read=128 input=172 (300−128)", got)
	}
}

// TestUsageScannerResponsesWireShapes pins usage accounting for /v1/responses
// client streams: one cumulative snapshot in response.completed (usage null on
// in_progress frames), cached input in input_tokens_details.cached_tokens —
// inclusive of the input_tokens total, so the share is deducted from Input.
func TestUsageScannerResponsesWireShapes(t *testing.T) {
	cases := []struct {
		fixture string
		want    TokenUsage
	}{
		{"responses_shopee.sse", TokenUsage{Input: 7, Output: 3, CacheRead: 4, Requests: 1}},
		{"responses_aqp.sse", TokenUsage{Input: 19, Output: 144, Requests: 1}},
	}
	for _, c := range cases {
		if got := scanWireFixture(t, c.fixture); got != c.want {
			t.Errorf("%s: committed = %+v, want %+v", c.fixture, got, c.want)
		}
	}
}

// TestUsageScannerInclusiveInputSplitIsRegressionOfHitRateBug: the recorded
// aqp/kimi-k3 incident shape — one openai usage chunk whose prompt is almost
// entirely cached. Before the normalization the cached share landed in BOTH
// Input and CacheRead, so the analytics hit rate (cache_read over the full
// prompt workload) read ~50% while the request log's normalized buckets read
// ~99.8%; cost double-billed the share at the full prompt rate too. Repeated
// cumulative chunks must merge to the last snapshot's uncached share.
func TestUsageScannerInclusiveInputSplitIsRegressionOfHitRateBug(t *testing.T) {
	k := TokenKey{Provider: "aqp", Model: "kimi-k3"}
	chat := "data: {\"usage\":{\"completion_tokens\":527,\"prompt_tokens\":335426,\"total_tokens\":335953,\"prompt_tokens_details\":{\"cached_tokens\":334848}}}\n\n"
	u := scanBody(k, chat, 64)
	if u != (TokenUsage{Input: 578, Output: 527, CacheRead: 334848, Requests: 1}) {
		t.Errorf("chat: committed = %+v, want input=578 (335426−334848) output=527 cache_read=334848", u)
	}
	resp := "data: {\"response\":{\"usage\":{\"input_tokens\":335426,\"output_tokens\":527,\"input_tokens_details\":{\"cached_tokens\":334848}}}}\n\n"
	u = scanBody(k, resp, 64)
	if u != (TokenUsage{Input: 578, Output: 527, CacheRead: 334848, Requests: 1}) {
		t.Errorf("responses: committed = %+v, want input=578 output=527 cache_read=334848", u)
	}
	repeat := "data: {\"usage\":{\"prompt_tokens\":1500,\"completion_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":600}}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":1500,\"completion_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":600}}}\n\n"
	u = scanBody(k, repeat, 64)
	if u != (TokenUsage{Input: 900, Output: 10, CacheRead: 600, Requests: 1}) {
		t.Errorf("repeated cumulative: committed = %+v, want input=900 output=10 cache_read=600", u)
	}
}

func TestMCPStats(t *testing.T) {
	s := NewMCPStats()
	s.Record("web-search", 200, 100)
	s.Record("web-search", 200, 300)
	s.Record("web-search", 502, 50)
	s.Record("exa", 200, 10)
	snap := s.Snapshot()
	ws := snap["web-search"]
	if ws.Calls != 3 || ws.Errors != 1 || ws.AvgLatencyMs != 150 {
		t.Fatalf("web-search = %+v", ws)
	}
	if snap["exa"].Calls != 1 || snap["exa"].Errors != 0 {
		t.Fatalf("exa = %+v", snap["exa"])
	}
	if ws.LastCallAt == 0 {
		t.Fatal("LastCallAt not set")
	}
	// nil receiver and empty name are safe no-ops.
	var nilStats *MCPStats
	nilStats.Record("x", 200, 1)
	s.Record("", 200, 1)
	if len(s.Snapshot()) != 2 {
		t.Fatalf("snapshot = %v", s.Snapshot())
	}

	raw := s.RawSnapshot()["web-search"]
	if raw.Calls != 3 || raw.Errors != 1 || raw.LatencySum != 450 || raw.LastCallAt == 0 {
		t.Errorf("raw snapshot = %+v, want calls=3 errors=1 latencySum=450", raw)
	}
	if len(nilStats.RawSnapshot()) != 0 {
		t.Errorf("nil RawSnapshot = %v", nilStats.RawSnapshot())
	}

	s.Reset()
	if len(s.RawSnapshot()) != 0 {
		t.Errorf("after Reset: %v", s.RawSnapshot())
	}
	nilStats.Reset()
}

// TestUsageScannerPassthroughIsByteIdentical: the scanner must forward the
// stream to the client byte-for-byte, including lines it cannot parse.
func TestUsageScannerPassthroughIsByteIdentical(t *testing.T) {
	stream := []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\ndata: garbage\n\n")
	var sink bytes.Buffer
	tc := NewTokenCounter()
	s := NewUsageScanner(io.NopCloser(bytes.NewReader(stream)), TokenKey{Provider: "p", Model: "m"}, tc, nil)
	if _, err := io.Copy(&sink, s); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sink.Bytes(), stream) {
		t.Errorf("passthrough not byte-identical:\nwant %q\ngot  %q", stream, sink.Bytes())
	}
}

// TestUsageScannerOversizedLinePassthrough: an over-capacity line is skipped
// for scanning but still reaches the client unmodified, and the scanner keeps
// counting the frames after it.
func TestUsageScannerOversizedLinePassthrough(t *testing.T) {
	huge := bytes.Repeat([]byte("x"), 80_000)
	stream := append([]byte("data: "), huge...)
	stream = append(stream, []byte("\n\ndata: {\"usage\":{\"prompt_tokens\":3}}\n\n")...)
	tc := NewTokenCounter()
	var sink bytes.Buffer
	s := NewUsageScanner(io.NopCloser(bytes.NewReader(stream)), TokenKey{Provider: "p", Model: "m"}, tc, nil)
	if _, err := io.Copy(&sink, s); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sink.Bytes(), stream) {
		t.Error("oversized passthrough mismatch")
	}
	if got := tc.Snapshot()[TokenKey{Provider: "p", Model: "m"}].Input; got != 3 {
		t.Errorf("usage after oversized line = %d, want 3", got)
	}
}

// TestTokenCounterConcurrent: 50 concurrent committers to the SAME key plus a
// concurrent snapshot reader must not lose increments (and must be race-clean;
// the pre-fix commit mutated TokenUsage fields after releasing tc.mu).
func TestTokenCounterConcurrent(t *testing.T) {
	tc := NewTokenCounter()
	key := TokenKey{Provider: "p", Model: "m"}
	const committers = 50

	var snapDone sync.WaitGroup
	snapDone.Add(1)
	stopSnap := make(chan struct{})
	go func() {
		defer snapDone.Done()
		for {
			select {
			case <-stopSnap:
				return
			default:
				_ = tc.Snapshot()
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(committers)
	start := make(chan struct{})
	for i := 0; i < committers; i++ {
		go func() {
			defer wg.Done()
			<-start
			tc.Commit(key, TokenUsage{Input: 1, Output: 1})
		}()
	}
	close(start) // release all committers together to maximize contention
	wg.Wait()
	close(stopSnap)
	snapDone.Wait()

	got := tc.Snapshot()[key]
	if got.Input != committers {
		t.Errorf("Input = %d, want %d (lost increments)", got.Input, committers)
	}
	if got.Output != committers {
		t.Errorf("Output = %d, want %d (lost increments)", got.Output, committers)
	}
	if got.Requests != committers {
		t.Errorf("Requests = %d, want %d", got.Requests, committers)
	}
}

// Gateways exist that repeat the CUMULATIVE usage counters on every
// usage-bearing SSE frame (step-plan emits openai usage per chunk). Totals
// must equal the LAST snapshot, never the sum — summation once inflated a
// single request into hundreds of millions of tokens in the stats buckets.
func TestUsageScannerRepeatedCumulativeChunks(t *testing.T) {
	var logged TokenUsage
	tc := NewTokenCounter()
	body := io.NopCloser(strings.NewReader(
		"data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10}}\n\n" +
			"data: {\"usage\":{\"prompt_tokens\":150000,\"completion_tokens\":800}}\n\n" +
			"data: {\"usage\":{\"prompt_tokens\":187654,\"completion_tokens\":1050}}\n\n"))
	s := NewUsageScanner(body, TokenKey{Provider: "p", Model: "m"}, tc, func(u TokenUsage) { logged = u })
	_, _ = io.ReadAll(io.MultiReader(s))
	_ = s.Close()
	if logged.Input != 187654 || logged.Output != 1050 {
		t.Fatalf("cumulative chunks must merge by last/max, got in=%d out=%d", logged.Input, logged.Output)
	}
	// anthropic message_delta repetition: same rule.
	var logged2 TokenUsage
	body2 := io.NopCloser(strings.NewReader(
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":900}}}\n\n" +
			"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":42}}\n\n" +
			"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":4242}}\n\n"))
	s2 := NewUsageScanner(body2, TokenKey{Provider: "p", Model: "m"}, NewTokenCounter(), func(u TokenUsage) { logged2 = u })
	_, _ = io.ReadAll(io.MultiReader(s2))
	_ = s2.Close()
	if logged2.Input != 900 || logged2.Output != 4242 {
		t.Fatalf("anthropic repeated delta frames must merge by last/max, got in=%d out=%d", logged2.Input, logged2.Output)
	}
}
