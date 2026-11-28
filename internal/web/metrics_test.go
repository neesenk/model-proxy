package web

import (
	"strings"
	"testing"

	"model-proxy/internal/appapi"
)

// escapeLabel follows the Prometheus text-exposition rules: ONLY backslash,
// double-quote and newline are escaped. Go's %q would also emit \t, \u0007
// etc., which a Prometheus parser rejects — everything else passes raw.
func TestEscapeLabelPrometheusRules(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain", "plain"},
		{"a\tb", "a\tb"}, // tab passes through RAW (never \t)
		{"a\ab", "a\ab"}, // bell passes through raw (never \a or \u0007)
		{"a\"b", "a\\\"b"},
		{"a\\b", "a\\\\b"},
		{"a\nb", "a\\nb"},
		{"x\\\"\ny", "x\\\\\\\"\\ny"},
	}
	for _, tc := range cases {
		if got := escapeLabel(tc.in); got != tc.want {
			t.Errorf("escapeLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A provider key containing a tab, quote and backslash must produce an exact,
// parseable exposition line — raw tab, escaped quote/backslash.
func TestRenderPrometheusEscapesProviderLabel(t *testing.T) {
	name := "evil\t\"\\provider"
	v := appapi.Dashboard{
		Counters: map[string]appapi.Metrics{
			name: {Requests: 7, LatencySum: 70, TTFTSum: 35, FirstByteCount: 7},
		},
	}
	body := renderPrometheus(v)
	wantRequests := "model_proxy_requests_total{provider=\"evil\t\\\"\\\\provider\"} 7\n"
	if !strings.Contains(body, wantRequests) {
		t.Fatalf("exposition missing exactly-escaped series line %q;\nbody:\n%s", wantRequests, body)
	}
	wantSum := "model_proxy_latency_milliseconds_sum{provider=\"evil\t\\\"\\\\provider\"} 70\n"
	if !strings.Contains(body, wantSum) {
		t.Fatalf("exposition missing exactly-escaped sum line %q;\nbody:\n%s", wantSum, body)
	}
	// A %q rendering would have escaped the tab — assert it is absent.
	if strings.Contains(body, `evil\t`) {
		t.Fatalf("exposition contains Go-style \\t escaping (invalid Prometheus);\nbody:\n%s", body)
	}
}

// The first-byte sample count is exposed beside the latency/ttft sums it
// divides: rate(sum) / rate(samples) is the streamed-answer mean, and the
// HELP text must name that denominator — "sum / requests_total" silently
// understates it for any provider with buffered answers.
func TestRenderPrometheusFirstByteSamples(t *testing.T) {
	v := appapi.Dashboard{
		Counters: map[string]appapi.Metrics{
			"p": {Requests: 7, LatencySum: 70, TTFTSum: 35, FirstByteCount: 2},
		},
	}
	body := renderPrometheus(v)
	if want := "model_proxy_first_byte_samples_total{provider=\"p\"} 2\n"; !strings.Contains(body, want) {
		t.Errorf("exposition missing the sample-count series %q;\nbody:\n%s", want, body)
	}
	for _, metric := range []string{"model_proxy_latency_milliseconds_sum", "model_proxy_ttft_milliseconds_sum"} {
		if help := "# HELP " + metric + " Cumulative millisecond sum over committed responses; average = sum / requests_total."; strings.Contains(body, help) {
			t.Errorf("%s still documents the requests denominator: %q", metric, help)
		}
	}
	if !strings.Contains(body, "average = sum / first_byte_samples_total") {
		t.Errorf("exposition does not name the first-byte sample denominator;\nbody:\n%s", body)
	}
}

// A provider key containing a newline and non-ASCII (Chinese) characters must
// also render a legal exposition: newline escaped as \n, multibyte UTF-8
// passing through raw.
func TestRenderPrometheusEscapesNewlineAndUnicodeLabel(t *testing.T) {
	name := "智谱\nAI"
	v := appapi.Dashboard{
		Counters: map[string]appapi.Metrics{
			name: {Requests: 3, LatencySum: 30, FirstByteCount: 3},
		},
	}
	body := renderPrometheus(v)
	want := "model_proxy_requests_total{provider=\"智谱\\nAI\"} 3\n"
	if !strings.Contains(body, want) {
		t.Fatalf("exposition missing exactly-escaped series line %q;\nbody:\n%s", want, body)
	}
	// The raw newline must never reach the exposition: it would terminate the
	// sample line and corrupt parsing.
	if strings.Contains(body, "智谱\nAI") {
		t.Fatalf("exposition contains raw newline inside label;\nbody:\n%s", body)
	}
}
