// Package status owns the daemon status read commands: `serve status`
// (providers/schedule/quota/tokens/logs), `schedule`, and `routes`.
package cli

import (
	"encoding/json"
	"fmt"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
	"model-proxy/internal/upstreamproxy"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// StatusOpts selects what serve status fetches/renders.
type StatusOpts struct {
	Logs  bool // include the Logs section (--logs)
	LogsN int  // number of log lines (default 20)
	JSON  bool // dump merged raw JSON (--json)
}

// compactNum delegates to CompactNum (single owner for
// terminal number rendering shared by stats/status).
func compactNum(n uint64) string { return CompactNum(n) }

// renderAvgMs returns an average in ms (sum/denominator) as a display string,
// or "—" when the denominator is zero.
func RenderAvgMs(sum, reqs uint64) string {
	if reqs == 0 {
		return "—"
	}
	return compactNum(sum / reqs)
}

// formatClock renders a unix-seconds timestamp as local HH:MM:SS, or "—" when ≤0.
func FormatClock(unixSec int64) string {
	if unixSec <= 0 {
		return "—"
	}
	return time.Unix(unixSec, 0).Local().Format("15:04:05")
}

// renderProviders renders the Providers table: one row per health entry (sorted),
// with counters looked up by name. The API only emits circuit_until /
// rate_limited_until when they are in the future, so field presence ⇒ active.
func RenderProviders(st *StatusResp) string {
	names := make([]string, 0, len(st.Health))
	for n := range st.Health {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d)\n", display.Bold("Providers"), len(names))
	hdr := fmt.Sprintf("  %s  %s  %8s  %9s  %5s  %8s  %6s  %6s  %s",
		display.Pad("PROVIDER", 16), display.Pad("HEALTH", 13), "REQS", "FAILOVERS", "429", "FAILURES", "LAT", "TTFT", "LAST")
	fmt.Fprintln(&b, display.Dim(hdr))
	for _, name := range names {
		label, color := HealthLabel(st.Health[name])
		c := st.Counters[name]
		fmt.Fprintf(&b, "  %s  %s  %8s  %9s  %5s  %8s  %6s  %6s  %s\n",
			display.Pad(name, 16),
			color(display.Pad(label, 13)),
			compactNum(c.Requests),
			compactNum(c.Failovers),
			compactNum(c.RateLimited),
			compactNum(c.Failures),
			// LAT/TTFT average over the first-byte samples (streamed answers),
			// not over requests: a buffered answer counts as a request but brings
			// no first byte, so dividing by requests understated both columns.
			RenderAvgMs(c.LatencySum, c.FirstByteCount),
			RenderAvgMs(c.TTFTSum, c.FirstByteCount),
			FormatClock(c.LastRequestAt))
	}
	return b.String()
}

// healthLabel returns the visible label + color func for a provider's health cell.
func HealthLabel(h StatusHealth) (string, func(string) string) {
	switch {
	case h.CircuitState == "open":
		return "circuit open", display.Red
	case h.CircuitState == "half_open":
		return "half-open", display.Red
	case h.RateLimitedUntil != "" && h.RateLimitKind == "quota":
		return "rl:quota", display.Yellow
	case h.RateLimitedUntil != "" && h.RateLimitKind == "daily":
		return "rl:daily", display.Yellow
	case h.RateLimitedUntil != "":
		return "rate-limited", display.Yellow
	case h.Available:
		return "available", display.Green
	default:
		return "unavailable", display.Dim
	}
}

// renderTokens renders the per provider/model token-usage table, sorted by
// provider then model, with totals in the header.
func RenderTokens(t *TokensResp) string {
	if len(t.Usage) == 0 {
		return ""
	}
	sort.Slice(t.Usage, func(i, j int) bool {
		if t.Usage[i].Provider != t.Usage[j].Provider {
			return t.Usage[i].Provider < t.Usage[j].Provider
		}
		return t.Usage[i].Model < t.Usage[j].Model
	})
	var totalReqs uint64
	for _, e := range t.Usage {
		totalReqs += e.Requests
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d %s · %s requests)\n",
		display.Bold("Tokens"), len(t.Usage), Plural(len(t.Usage), "model", "models"), compactNum(totalReqs))
	hdr := fmt.Sprintf("  %-14s %-22s %10s %10s %10s %10s %10s",
		"PROVIDER", "MODEL", "INPUT", "OUTPUT", "CACHE-CR", "CACHE-RD", "REQUESTS")
	fmt.Fprintln(&b, display.Dim(hdr))
	for _, e := range t.Usage {
		fmt.Fprintf(&b, "  %-14s %-22s %10s %10s %10s %10s %10s\n",
			e.Provider, e.Model,
			compactNum(e.Input), compactNum(e.Output),
			compactNum(e.CacheCreation), compactNum(e.CacheRead),
			compactNum(e.Requests))
	}
	return b.String()
}

// renderLogs renders the recent log lines (only with --logs).
func RenderLogs(l *LogsResp) string {
	if len(l.Lines) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (last %d)\n", display.Bold("Logs"), len(l.Lines))
	for _, line := range l.Lines {
		fmt.Fprintf(&b, "  %s\n", line)
	}
	return b.String()
}

// renderQuota renders per-provider quota windows as label (+ ultimate/short tag)
// + remaining % + bar + reset time. A window that is neither Ultimate nor Short
// (e.g. volcengine daily/weekly, codex primary/weekly, zhipu TIME_LIMIT) gets no
// tag rather than being mislabeled "(short)".
func RenderQuota(st *StatusResp) string {
	names := make([]string, 0, len(st.Quota))
	for n := range st.Quota {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d)\n", display.Bold("Quota"), len(names))
	for _, name := range names {
		q := st.Quota[name]
		header := name
		if q.Account != "" {
			header += " · " + q.Account
		}
		if q.Plan != "" {
			header += " · " + q.Plan
		}
		fmt.Fprintf(&b, "  %s\n", display.Bold(header))
		if q.Err != "" {
			fmt.Fprintf(&b, "      %s\n", display.Dim("no data ("+quotaFailureText(name, q.Err)+")"))
			continue
		}
		if q.SyncErr != "" {
			// A kept last-known-good snapshot whose latest sync failed: the
			// windows below are stale and this line says why. (The field was
			// not decoded here before — the CLI showed old numbers as fresh.)
			fmt.Fprintf(&b, "      %s\n", display.Dim("stale — latest sync failed ("+quotaFailureText(name, q.SyncErr)+")"))
		}
		for _, w := range q.Windows {
			label := w.Label
			switch {
			case w.Ultimate:
				label += " (ultimate)"
			case w.Short:
				label += " (short)"
			}
			pctStr := "—"
			usedPct := 0
			if w.RemainingPct >= 0 {
				pct := int(w.RemainingPct*100 + 0.5) // round to nearest %; text and bar share it
				pctStr = fmt.Sprintf("%d%%", pct)
				usedPct = 100 - pct
			}
			resets := ""
			if !w.ResetsAt.IsZero() {
				resets = display.Dim("  resets " + display.FormatResetAt(w.ResetsAt.UnixMilli()))
			}
			fmt.Fprintf(&b, "      %s  %5s  %s%s\n",
				display.Pad(label, 22), pctStr, display.ProgressBar(usedPct, 16), resets)
		}
	}
	return b.String()
}

// quotaFailureText explains one quota failure for the terminal: a proxy that
// could not be dialed gets the one-line explanation and the fix ahead of the
// raw text; anything else is the raw error alone. key is the quota key
// ("codex" or "aqp#<account>") — the fix names its parent provider.
func quotaFailureText(key, raw string) string {
	if u, ok := upstreamproxy.ParseUnreachable(raw); ok {
		return u.Describe() + " — fix: model-proxy provider set " + strings.SplitN(key, "#", 2)[0] + " --proxy-url <URL|off|inherit>; raw: " + raw
	}
	return raw
}

// renderStatus fetches the daemon's status endpoints and returns either the
// rendered terminal view or the merged JSON (opts.JSON). listen is the daemon's
// "host:port" (cfg.Listen); the http:// scheme is added here. Fetch plan:
// /api/status always; /api/tokens always; /api/logs?tail=N once, only when
// opts.Logs (shared by the JSON and render paths; a non-200 is "no logs", not
// embedded as data).
func RenderStatus(listen string, opts StatusOpts) (string, error) {
	base := "http://" + listen
	statusBody, err := daemonGetWebAPI(listen, "/api/status", "web UI endpoints not available — is web.enabled true on the daemon?")
	if err != nil {
		return "", err
	}

	var tokensBody []byte
	if tb, ts, terr := DaemonGet(base, "/api/tokens"); terr == nil && ts == http.StatusOK {
		tokensBody = tb
	}

	var logsBody []byte
	logsOK := false
	if opts.Logs {
		lb, ls, e := DaemonGet(base, "/api/logs?tail="+strconv.Itoa(opts.LogsN))
		logsBody, logsOK = lb, (e == nil && ls == 200)
	}

	if opts.JSON {
		merged := map[string]json.RawMessage{"status": json.RawMessage(statusBody)}
		if len(tokensBody) > 0 {
			merged["tokens"] = json.RawMessage(tokensBody)
		}
		if logsOK {
			merged["logs"] = json.RawMessage(logsBody)
		}
		enc, _ := json.MarshalIndent(merged, "", "  ")
		return string(enc), nil
	}

	var st StatusResp
	if err := json.Unmarshal(statusBody, &st); err != nil {
		return "", fmt.Errorf("parse status response: %v", err)
	}
	var tok TokensResp
	if len(tokensBody) > 0 {
		if err := json.Unmarshal(tokensBody, &tok); err != nil {
			return "", fmt.Errorf("parse tokens response: %v", err)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s · %s · %s\n\n",
		display.Bold("model-proxy"), display.Dim("v"+st.Version), display.Dim(st.Uptime), display.Dim(st.Listen))
	AppendSection(&b, RenderProviders(&st))
	AppendSection(&b, RenderSchedule(&st))
	AppendSection(&b, RenderQuota(&st))
	if len(st.Warnings) > 0 {
		AppendSection(&b, RenderWarnings(&st))
	}
	AppendSection(&b, RenderTokens(&tok))
	if logsOK {
		var lg LogsResp
		if err := json.Unmarshal(logsBody, &lg); err != nil {
			return "", fmt.Errorf("parse logs response: %v", err)
		}
		AppendSection(&b, RenderLogs(&lg))
	}
	return b.String(), nil
}

// renderWarnings renders the implicit-route ambiguity warnings (a model served
// by >1 logged-in provider with no explicit route). Mirrors the `models` CLI.
func RenderWarnings(st *StatusResp) string {
	if len(st.Warnings) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  routing warnings\n", display.Yellow("⚠"))
	for _, w := range st.Warnings {
		fmt.Fprintf(&b, "  %s\n", w)
	}
	return b.String()
}

// cmdServeStatus prints a terminal-optimized snapshot of the running daemon's
// state — the same data the Web UI's Status tab shows: providers health +
// counters, schedule, quota, tokens, and optionally recent logs. One-shot.
func CmdServeStatus(args []string, cfg *configdomain.Config) {
	opts := ParseStatusFlags(args)
	out, err := RenderStatus(cfg.Listen, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s %s\n", display.Red("✗"), err.Error())
		os.Exit(1)
	}
	fmt.Print(out)
}

// parseStatusFlags scans serve-status args for --json and --logs [N] (default
// N=20). Both "--logs 50" and "--logs=50" are accepted. --config is intentionally
// ignored here — configPath handles it.
func ParseStatusFlags(args []string) StatusOpts {
	o := StatusOpts{LogsN: 20}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--json":
			o.JSON = true
		case a == "--logs":
			o.Logs = true
			if i+1 < len(args) {
				if n, err := strconv.Atoi(args[i+1]); err == nil && n > 0 {
					o.LogsN = n
					i++
				}
			}
		case strings.HasPrefix(a, "--logs="):
			o.Logs = true
			if n, err := strconv.Atoi(strings.TrimPrefix(a, "--logs=")); err == nil && n > 0 {
				o.LogsN = n
			}
		}
	}
	return o
}

// CmdSchedule queries the running daemon's /debug/schedule endpoint and prints
// which provider each model is currently scheduled to (first-choice + ordered
// list + sticky state). The daemon (`model-proxy serve`) must be running.
func CmdSchedule(args []string, cfg *configdomain.Config) {
	body, status, err := DaemonGet("http://"+cfg.Listen, "/debug/schedule")
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s cannot reach daemon at %s: %v\nis `model-proxy serve` running?\n",
			display.Red("✗"), cfg.Listen, err)
		os.Exit(1)
	}
	if status != 200 {
		fmt.Fprintf(os.Stderr, "%s daemon returned HTTP %d: %s\n", display.Red("✗"), status, display.Truncate(string(body), 200))
		os.Exit(1)
	}
	var st StatusSchedule
	if err := json.Unmarshal(body, &st); err != nil {
		fmt.Fprintf(os.Stderr, "%s parse schedule response: %v\n", display.Red("✗"), err)
		os.Exit(1)
	}
	if len(st.Models) == 0 {
		fmt.Println("(no routes)")
		return
	}
	fmt.Print(RenderScheduleRoutes(st.Models, ""))
}

// AppendSection writes a non-empty section followed by one blank separator.
func AppendSection(b *strings.Builder, s string) {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return
	}
	b.WriteString(s)
	b.WriteString("\n\n")
}

// RenderScheduleRoutes renders the schedule section of status/doctor reports.
func RenderScheduleRoutes(models map[string]StatusRoute, ind string) string {
	names := make([]string, 0, len(models))
	for n := range models {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, m := range names {
		ri := models[m]
		fmt.Fprintf(&b, "%s%s → %s\n", ind, display.Bold(m), display.Green(ri.First))
		if ri.Pin != "" {
			exp := ""
			if ri.PinExpires != "" {
				exp = display.Dim(" (" + ri.PinExpires + ")")
			}
			fmt.Fprintf(&b, "%s    %s%s%s\n", ind, display.Yellow("pinned: "), ri.Pin, exp)
		}
		if ri.Strategy != "" {
			fmt.Fprintf(&b, "%s    %s%s\n", ind, display.Dim("strategy: "), ri.Strategy)
		}
		for _, pool := range ri.Pools {
			fmt.Fprintf(&b, "%s    %s %s (%d accounts, %d available)\n",
				ind, display.Dim("pool:"), display.Bold(pool.Parent), pool.Accounts, pool.Available)
		}
		for _, t := range ri.Ordered {
			extra := ""
			if !t.Available {
				extra += " " + display.Red("(unavailable)")
			}
			if t.Peak {
				extra += " " + display.Yellow("peak")
			}
			fmt.Fprintf(&b, "%s    %s %s  surplus %+.2f  p%d%s\n",
				ind, display.Pad(t.Provider, 14), display.Gray(display.Pad(t.Tier, 13)), t.Surplus, t.Priority, extra)
		}
		if ri.Sticky != "" {
			dwell := ""
			if ri.DwellRem > 0 {
				dwell = fmt.Sprintf(", %.0fs dwell left", ri.DwellRem)
			}
			fmt.Fprintf(&b, "%s    %s%s%s\n", ind, display.Dim("sticky: "), ri.Sticky, display.Dim(dwell))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// RenderSchedule renders the serve-status Schedule section: header + per-route
// renderer at 2-space indent.
func RenderSchedule(st *StatusResp) string {
	if len(st.Schedule.Models) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d %s)\n", display.Bold("Schedule"), len(st.Schedule.Models), Plural(len(st.Schedule.Models), "route", "routes"))
	b.WriteString(RenderScheduleRoutes(st.Schedule.Models, "  "))
	return b.String()
}
