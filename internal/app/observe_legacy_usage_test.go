package app

import "testing"

// legacyResponseUsage is the parser the request-log index uses to re-derive
// usage for pre-upgrade lines (no `usage` field): it must read both a plain
// JSON response and an SSE stream, the two body shapes the old writer logged.
func TestLegacyResponseUsageReadsJSONAndSSE(t *testing.T) {
	jsonBody := `{"id":"m","type":"message","usage":{"input_tokens":12,"output_tokens":5,"cache_read_input_tokens":3}}`
	got, ok := legacyResponseUsage(jsonBody)
	if !ok || got.Input != 12 || got.Output != 5 || got.CacheRead != 3 {
		t.Fatalf("JSON body usage = %+v, %v", got, ok)
	}
	sse := "data: {\"id\":\"c\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"c\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4}}\n\n" +
		"data: [DONE]\n\n"
	got, ok = legacyResponseUsage(sse)
	if !ok || got.Input != 9 || got.Output != 4 {
		t.Fatalf("SSE body usage = %+v, %v", got, ok)
	}
	if _, ok := legacyResponseUsage(`{"error":{"message":"boom"}}`); ok {
		t.Fatal("a body without usage reported usage")
	}
}
