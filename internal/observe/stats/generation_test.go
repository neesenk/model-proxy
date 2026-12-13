package stats

import "testing"

func TestGenerationWindowMs(t *testing.T) {
	cases := []struct {
		name         string
		totalMs      uint64
		ttftMs       uint64
		bodyReads    int
		outputTokens uint64
		want         uint64
	}{
		// Streamed call: TTFT well inside the call, body spread over many
		// reads, sane implied rate → the generation window is observable.
		{"streamed window", 4000, 1000, 40, 500, 3000},
		{"streamed small output", 2000, 1200, 6, 100, 800},
		// Buffered/non-streamed: no first-read stamp (ttft 0) → full call.
		{"missing ttft", 4000, 0, 40, 500, 4000},
		// Buffered: first byte is effectively the last (ttft ≥ duration) →
		// full call. Exact equality is the long-standing fallback.
		{"ttft swallows call", 4000, 4000, 1, 500, 4000},
		{"ttft beyond call", 4000, 9000, 1, 500, 4000},
		// Near-miss bulk: the regression this file exists for. A 415s call
		// (20596 output) whose first byte arrived 4ms before its last used to
		// read as a 4ms decode window → 5,149,000 tok/s.
		{"near-miss bulk few reads", 415379, 415375, 1, 20596, 415379},
		// The same body split by TCP into several reads is still a transfer
		// tail: the implied rate guard catches it.
		{"near-miss bulk split reads", 415379, 415375, 7, 20596, 415379},
		// A max_tokens-capped burst (8192 tokens landing in a 1.5s tail after
		// a 59s wait) implies ~4.9k tok/s — an artifact band observed live.
		{"burst tail artifact", 60145, 58673, 8, 8192, 60145},
		// Healthy small-window legs near the real rate ceiling (observed up
		// to ~950 tok/s) keep their windows.
		{"fast but plausible stream", 10447, 9686, 12, 745, 761},
		// Zero output (truncated/aborted stream, zero-byte 200, or upstream
		// without usage): tokens are uncounted in the tok/s numerator, so its
		// wall-clock time must not pollute gen_ms_sum (2026-12-13: 281 dead
		// 0-output aqp streams added 37,583s to gen_ms_sum and dragged daily
		// tok/s down 36.8%).
		{"zero output streamed excluded", 3000, 1000, 10, 0, 0},
		{"zero output truncated few reads excluded", 252278, 31964, 2, 0, 0},
		{"zero output missing ttft excluded", 145504, 0, 1, 0, 0},
		// No call time recorded at all.
		{"zero duration", 0, 500, 10, 500, 0},
	}
	for _, tc := range cases {
		if got := GenerationWindowMs(tc.totalMs, tc.ttftMs, tc.bodyReads, tc.outputTokens); got != tc.want {
			t.Errorf("GenerationWindowMs(%d,%d,%d,%d) = %d, want %d (%s)",
				tc.totalMs, tc.ttftMs, tc.bodyReads, tc.outputTokens, got, tc.want, tc.name)
		}
	}
}
