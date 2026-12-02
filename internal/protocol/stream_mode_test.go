package protocol

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
)

func TestAggregateAndSynthesizeAllProtocolStreams(t *testing.T) {
	cases := []struct {
		proto string
		json  string
		want  string
	}{
		{"openai", `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`, `"content":"hello"`},
		{"anthropic", `{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, `"text":"hello"`},
		{"responses", `{"id":"r1","object":"response","status":"completed","model":"m","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}`, `"text":"hello"`},
	}
	for _, tc := range cases {
		t.Run(tc.proto, func(t *testing.T) {
			stream, err := responseToSSE([]byte(tc.json), tc.proto)
			if err != nil {
				t.Fatal(err)
			}
			aggregated, err := aggregateSSEToResponse(stream, tc.proto)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(aggregated), tc.want) {
				t.Fatalf("round trip missing %s: %s", tc.want, aggregated)
			}
		})
	}
}

// requestWantsStream is on the per-request hot path and reads ONLY the
// top-level "stream" key: a literal boolean true counts, coercible lookalikes
// (string/number) and nested occurrences do not.
func TestRequestWantsStreamTopLevelBoolOnly(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"true", `{"model":"m","stream":true,"messages":[]}`, true},
		{"true first key", `{"stream":true}`, true},
		{"true spaced", `{"stream": true}`, true},
		{"false", `{"model":"m","stream":false}`, false},
		{"absent", `{"model":"m"}`, false},
		{"string true", `{"stream":"true"}`, false},
		{"number one", `{"stream":1}`, false},
		{"nested ignored", `{"messages":[{"content":"{\"stream\":true}"}]}`, false},
		{"nested object ignored", `{"a":{"stream":true},"stream":false}`, false},
		{"malformed", `not-json`, false},
		{"empty object", `{}`, false},
		{"array", `[1,2]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := requestWantsStream([]byte(tc.body)); got != tc.want {
				t.Fatalf("requestWantsStream(%s) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

// TestAggregateChatSSEStringShapedError: the SSE→JSON aggregation bridge must
// treat a string-form error payload ({"error":"rate limited"}) as a terminal
// error like the object form — not aggregate a "successful" response around it.
func TestAggregateChatSSEStringShapedError(t *testing.T) {
	raw := "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"error\":\"rate limited\"}\n\n"
	if _, err := aggregateSSEToResponse([]byte(raw), "openai"); err == nil {
		t.Fatal("string-form error chunk aggregated as a clean response, want an error")
	}
}

// The non-stream chat JSON → SSE bridge must emit spec-shaped chunks: every
// chat.completion.chunk carries the required created field (strict SDKs
// validate it per chunk), and usage rides its own empty-choices chunk before
// [DONE] — the same shape the streaming converters emit — instead of riding
// the finish_reason chunk.
func TestChatJSONToSSEChunkContract(t *testing.T) {
	body := `{"id":"c1","object":"chat.completion","created":1750000000,"model":"m",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream, err := responseToSSE([]byte(body), "openai")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(stream)), "\n\n")
	if len(lines) < 2 || lines[len(lines)-1] != "data: [DONE]" {
		t.Fatalf("stream does not end with [DONE]:\n%s", stream)
	}
	frames := lines[:len(lines)-1]
	var finishChunk, usageChunk map[string]any
	for _, ln := range frames {
		if !strings.HasPrefix(ln, "data: ") {
			t.Fatalf("unexpected non-data line %q", ln)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(ln, "data: ")), &m); err != nil {
			t.Fatalf("chunk %q is not JSON: %v", ln, err)
		}
		created, _ := m["created"].(float64)
		if created == 0 {
			t.Errorf("chunk without required created field: %s", ln)
		}
		if m["id"] != "c1" || m["object"] != "chat.completion.chunk" || m["model"] != "m" {
			t.Errorf("chunk missing identity fields: %s", ln)
		}
		choices, _ := m["choices"].([]any)
		if len(choices) == 0 {
			usageChunk = m
			continue
		}
		first, _ := choices[0].(map[string]any)
		if fr, ok := first["finish_reason"]; ok && fr != nil {
			finishChunk = m
			if _, hasUsage := m["usage"]; hasUsage {
				t.Errorf("finish chunk must not carry usage: %s", ln)
			}
		}
	}
	if finishChunk == nil {
		t.Fatal("no finish_reason chunk in the bridged stream")
	}
	if usageChunk == nil {
		t.Fatal("no empty-choices usage chunk before [DONE]")
	}
	usage, _ := usageChunk["usage"].(map[string]any)
	if usage == nil || usage["total_tokens"] != float64(7) {
		t.Errorf("usage chunk payload wrong: %v", usageChunk["usage"])
	}
}

// A chat response without a created field still bridges: every synthesized
// chunk falls back to the stream-start timestamp.
func TestChatJSONToSSEBackfillsCreated(t *testing.T) {
	body := `{"id":"c2","object":"chat.completion","model":"m",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}`
	stream, err := responseToSSE([]byte(body), "openai")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stream), `"created":`) {
		t.Fatalf("created was not backfilled:\n%s", stream)
	}
}

// TestWantsStreamDoesNotCopyTheBody: the stream flag is read on every
// forwarded attempt; the searcher must read the body in place instead of
// converting a (possibly multi-MB) body into a fresh string first.
func TestWantsStreamDoesNotCopyTheBody(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}],"stream":true}`)
	if !WantsStream(body) {
		t.Fatal("WantsStream = false, want true")
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const calls = 20
	for i := 0; i < calls; i++ {
		WantsStream(body)
	}
	runtime.ReadMemStats(&after)
	if perCall := (after.TotalAlloc - before.TotalAlloc) / calls; perCall > 64<<10 {
		t.Errorf("WantsStream allocated %d bytes per call on a %d-byte body; want no body copy", perCall, len(body))
	}
}

// TestAggregateSSEQuietDoesNotWarnOrPoisonConvertDedup: offline log compaction
// (request_log.aggregate_streams) sees mid-JSON truncated streams whenever an
// upstream severs a connection. AggregateSSEQuiet must neither emit [convert]
// WARN nor occupy convertWarnSeen — a later real live conversion must still
// emit its warning.
func TestAggregateSSEQuietDoesNotWarnOrPoisonConvertDedup(t *testing.T) {
	const truncated = "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"in\n\n" +
		"data: {\"error\":{\"message\":\"upstream stream ended without a terminal finish_reason\",\"type\":\"api_error\"}}\n\n"
	const multiUnparseable = "data: {bad1\ndata: {bad2\n\n"
	const merged = "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":null}]}\n" +
		"data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"b\"},\"finish_reason\":\"stop\"}]}\n\n"

	quietOut := captureConvertLog(t, func() {
		if _, err := AggregateSSEQuiet([]byte(truncated), OpenAI); err == nil {
			t.Errorf("AggregateSSEQuiet(truncated) succeeded, want error")
		}
		if _, err := AggregateSSEQuiet([]byte(multiUnparseable), OpenAI); err == nil {
			t.Errorf("AggregateSSEQuiet(multiUnparseable) succeeded, want error")
		}
		got, err := AggregateSSEQuiet([]byte(merged), OpenAI)
		if err != nil {
			t.Fatalf("AggregateSSEQuiet(merged) error = %v", err)
		}
		if !strings.Contains(string(got), `"content":"ab"`) {
			t.Fatalf("AggregateSSEQuiet(merged) = %s, want folded content", got)
		}
	})
	if quietOut != "" {
		t.Fatalf("AggregateSSEQuiet emitted conversion warning(s):\n%s", quietOut)
	}

	// Now verify the global dedup table was NOT poisoned: running the quiet
	// path and then the live path inside the same dedup epoch must still warn
	// on the live conversion.
	liveOut := captureConvertLog(t, func() {
		_, _ = AggregateSSEQuiet([]byte(truncated), OpenAI)
		_, _ = AggregateSSEQuiet([]byte(merged), OpenAI)
		if frames := parseFoldedSSEFrames[map[string]any](`{"id":"trunc`); len(frames) != 0 {
			t.Fatalf("parseFoldedSSEFrames(truncated) = %v, want nil", frames)
		}
		if _, err := AggregateSSE([]byte(merged), OpenAI); err != nil {
			t.Fatalf("AggregateSSE(merged) error = %v", err)
		}
	})
	if !strings.Contains(liveOut, "[convert] WARN: dropping unparseable SSE data payload") {
		t.Errorf("live unparseable warning was suppressed after AggregateSSEQuiet:\n%s", liveOut)
	}
	if !strings.Contains(liveOut, "SSE frames merged by a non-spec gateway") {
		t.Errorf("live merged-frames warning was suppressed after AggregateSSEQuiet:\n%s", liveOut)
	}
}
