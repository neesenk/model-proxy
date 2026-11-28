package web

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"model-proxy/internal/appapi"
)

// handleMetrics serves GET /metrics — a Prometheus text-exposition (format
// version 0.0.4) of the per-provider counter snapshot. Series are derived from
// the same detached Dashboard snapshot as /api/status (no new lock surface;
// the read view owns Proxy lock discipline). Virtual counter keys (guard,
// attempts, routing and legacy fusion) surface as ordinary providers, matching their
// /api/stats semantics. guardBrowserOrigin applies: scrapers send no browser
// identity headers and pass untouched.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	auth := s.captureAdminAuth()
	if !s.guardAdminAuth(w, r, auth) {
		return
	}
	if !guardBrowserOrigin(w, r, auth.enabled, s.browserListen) {
		return
	}
	if r.Method != http.MethodGet {
		writeJSONErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	v := s.reads.Dashboard(time.Now())
	body := renderPrometheus(v)
	w.Header().Set("content-type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(body))
}

// escapeLabel escapes a Prometheus text-exposition label value: only
// backslash, double-quote and newline are escaped (\\, \" and \n are the only
// sequences the format defines); every other byte passes through raw. Go's
// %q is NOT valid here — it emits \t, \u0007 etc., which a Prometheus parser
// rejects.
func escapeLabel(s string) string {
	if !strings.ContainsAny(s, "\\\"\n") {
		return s
	}
	return strings.NewReplacer(
		"\\", "\\\\",
		"\"", "\\\"",
		"\n", "\\n",
	).Replace(s)
}

// renderPrometheus renders the exposition body. Provider label values are
// config keys / virtual ids; escapeLabel keeps the output well-formed even if
// a name ever contains reserved characters.
func renderPrometheus(v appapi.Dashboard) string {
	var b strings.Builder

	help := func(name, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n", name, help, name)
	}

	names := make([]string, 0, len(v.Counters))
	for name := range v.Counters {
		names = append(names, name)
	}
	sort.Strings(names)

	type series struct {
		metric string
		value  func(m appapi.Metrics) uint64
	}
	counters := []series{
		{"model_proxy_requests_total", func(m appapi.Metrics) uint64 { return m.Requests }},
		{"model_proxy_failures_total", func(m appapi.Metrics) uint64 { return m.Failures }},
		{"model_proxy_failovers_total", func(m appapi.Metrics) uint64 { return m.Failovers }},
		{"model_proxy_rate_limited_429_total", func(m appapi.Metrics) uint64 { return m.RateLimited429 }},
	}
	for _, se := range counters {
		help(se.metric, "Cumulative counter from the proxy's in-memory metrics store, aggregated by provider (virtual keys: guard, attempts, fusion, routing).")
		for _, name := range names {
			m := v.Counters[name]
			if m.Requests == 0 && m.Failures == 0 && m.Failovers == 0 && m.RateLimited429 == 0 {
				continue // no traffic on this provider — skip zero series
			}
			fmt.Fprintf(&b, "%s{provider=\"%s\"} %d\n", se.metric, escapeLabel(name), se.value(m))
		}
	}
	// First-byte series: the sums cover streamed answers only and divide by
	// their own sample count — a buffered answer is a request but brings no
	// first byte, so "sum / requests_total" would understate both means.
	type firstByteSeries struct {
		metric string
		help   string
		value  func(m appapi.Metrics) uint64
	}
	firstByte := []firstByteSeries{
		{"model_proxy_latency_milliseconds_sum", "Cumulative milliseconds from send to the upstream's response headers over committed streamed answers; average = sum / first_byte_samples_total.", func(m appapi.Metrics) uint64 { return m.LatencySum }},
		{"model_proxy_ttft_milliseconds_sum", "Cumulative milliseconds from send to the first byte written to the client over committed streamed answers; average = sum / first_byte_samples_total.", func(m appapi.Metrics) uint64 { return m.TTFTSum }},
		{"model_proxy_first_byte_samples_total", "Streamed answers behind the latency and ttft sums — their denominator. Buffered (non-stream) answers count as requests but bring no first byte.", func(m appapi.Metrics) uint64 { return m.FirstByteCount }},
	}
	for _, se := range firstByte {
		help(se.metric, se.help)
		for _, name := range names {
			m := v.Counters[name]
			if m.FirstByteCount == 0 {
				continue // no first-byte sample — nothing to average
			}
			fmt.Fprintf(&b, "%s{provider=\"%s\"} %d\n", se.metric, escapeLabel(name), se.value(m))
		}
	}
	return b.String()
}
