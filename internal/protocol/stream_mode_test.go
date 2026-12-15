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

// WantsStream is on the per-request hot path and reads ONLY the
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
			if got := WantsStream([]byte(tc.body)); got != tc.want {
				t.Fatalf("WantsStream(%s) = %v, want %v", tc.body, got, tc.want)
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

// Regression: a content_block_start with no content_block arriving after
// deltas for the same index stored a nil block, and the delta write-back
// panicked with "assignment to entry in nil map" (crashing the request-log
// writer goroutine under aggregate_streams).
func TestAggregateAnthropicSSENilContentBlockDoesNotPanic(t *testing.T) {
	raw := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"m\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":null}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	out, err := AggregateSSEQuiet([]byte(raw), "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(out, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 2 || msg.Content[0]["text"] != "hi" {
		t.Fatalf("content = %#v", msg.Content)
	}
	if _, ok := msg.Content[1]["input"].(map[string]any); !ok {
		t.Fatalf("block 1 input = %#v", msg.Content[1]["input"])
	}
}

// Regression: one field of an unexpected JSON type (arguments sent as an
// object, a numeric id) made the typed decode fail and the whole chunk —
// finish_reason, usage, tool_calls — was dropped.
func TestAggregateChatSSEKeepsChunkWithMistypedField(t *testing.T) {
	raw := "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"f\",\"arguments\":\"{\\\"a\\\":1}\"}}]}}]}\n\n" +
		"data: {\"id\":7,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":{\"x\":1}}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\n" +
		"data: [DONE]\n\n"
	out, err := AggregateSSEQuiet([]byte(raw), "openai")
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Usage   map[string]any `json:"usage"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("choices = %#v", resp.Choices)
	}
	calls := resp.Choices[0].Message.ToolCalls
	if len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Function.Name != "f" || calls[0].Function.Arguments != `{"a":1}` {
		t.Fatalf("tool_calls = %#v", calls)
	}
	if resp.Usage["completion_tokens"] != float64(4) {
		t.Fatalf("usage = %#v", resp.Usage)
	}
}

// The anthropic delta fast path: a mistyped sibling field (index as string is
// tolerated by intOf; signature as number is skipped) keeps the text delta.
func TestAggregateAnthropicSSEDeltaMistypedFieldKeepsText(t *testing.T) {
	raw := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\",\"signature\":5}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	out, err := AggregateSSEQuiet([]byte(raw), "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"text":"ok"`) {
		t.Fatalf("aggregated = %s", out)
	}
}
