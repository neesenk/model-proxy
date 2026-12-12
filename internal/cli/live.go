package cli

import (
	"encoding/json"
	"fmt"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
	"model-proxy/internal/routing"
	"model-proxy/internal/takeover"
	"sort"
	"strconv"
	"strings"
	"time"
)

// doctor_live.go implements `model-proxy doctor --live`: a read-only, live
// counterpart to the offline doctor. It answers "why is my agent stuck right
// now" by aggregating the daemon's /api/status (health, model locks, quota,
// schedule, warnings), the request log's recent failures, and local takeover
// pointer drift into a conclusion-first report. Pure diagnosis — it changes
// nothing on the daemon; the only disk write is the security-audit record for
// a drifted client (guard.audit on, see auditTakeoverDrift).

// doctorRequestsResp decodes the parts of /api/requests doctor --live reads.
type doctorRequestsResp struct {
	Enabled bool `json:"enabled"`
	Records []struct {
		Ts        string `json:"ts"` // RFC3339 UTC
		Exposed   string `json:"exposed"`
		Provider  string `json:"provider"`
		Status    int    `json:"status"`
		LatencyMs int64  `json:"latency_ms"`
	} `json:"records"`
}

// doctorLive reports whether args contain --live. Manual scan, same convention
// as parseStatusFlags (no flag package); --config is handled by configPath.
func DoctorLive(args []string) bool {
	for _, a := range args {
		if a == "--live" {
			return true
		}
	}
	return false
}

// renderDoctorLive fetches the running daemon's status (+ recent failed
// requests) and checks local takeover pointer drift, then renders the
// conclusion-first diagnosis. cfg supplies the listen address, the takeover
// pointer expectations, and the offline route→target expansion used to name
// recovery candidates when a route is fully down (the daemon's schedule only
// lists currently schedulable targets, so a down route arrives with an empty
// ordered list). cfgPath locates the takeover backup markers
// (<configDir>/.model-proxy/). Errors mirror renderStatus exactly.
func RenderDoctorLive(cfg *configdomain.Config, cfgPath string) (string, error) {
	base := "http://" + cfg.Listen
	statusBody, err := daemonGetWebAPI(cfg.Listen, "/api/status", "web UI endpoints not available — is web.enabled true on the daemon?")
	if err != nil {
		return "", err
	}

	// Recent failures are context, not verdict: a fetch failure or a disabled
	// request_log degrades to a dim note, never to a command error.
	reqBody, reqStatus, reqErr := DaemonGet(base, "/api/requests?errors=1&limit=5")

	var st StatusResp
	if err := json.Unmarshal(statusBody, &st); err != nil {
		return "", fmt.Errorf("parse status response: %v", err)
	}
	drift := CheckTakeoverDrift(cfg, takeover.BackupDir(cfgPath))

	var b strings.Builder
	fmt.Fprintf(&b, "%s · %s\n", display.Bold("model-proxy doctor --live"), display.Dim(base))
	fmt.Fprintf(&b, "%s daemon running (v%s, uptime %s)\n\n", display.Green("✓"), st.Version, st.Uptime)
	AppendSection(&b, RenderDiagnosis(cfg, &st, drift))
	AppendSection(&b, RenderSchedule(&st))
	if reqErr == nil && reqStatus == 200 {
		AppendSection(&b, RenderDoctorFailures(reqBody))
	}
	AppendSection(&b, RenderDoctorTakeover(drift))
	return b.String(), nil
}

// diagLine is one conclusion row: severity 0 = ✗ (down), 1 = ⚠ (risk), 2 = ✓
// (healthy route landing). hints are optional indented follow-ups (the "what
// to do about it"), each carrying an action-level tag: [可立即执行] for a
// ready-to-run CLI command, [需要凭据] for a fix that needs login, [需要改配置]
// for one that names the config key to edit.
type diagLine struct {
	sev   int
	text  string
	hints []string
}

// renderDiagnosis applies the doctor --live verdict rules, most severe first:
// route fully down → pin active → first-choice quota nearly exhausted →
// daemon warnings → takeover drift; healthy routes close the section with
// their current landing. All data comes from /api/status + the local drift
// check; nothing is probed live.
func RenderDiagnosis(cfg *configdomain.Config, st *StatusResp, drift []takeover.ClientDrift) string {
	now := time.Now()
	routeTable := routing.RouteTable(cfg)

	routes := make([]string, 0, len(st.Schedule.Models))
	for r := range st.Schedule.Models {
		routes = append(routes, r)
	}
	sort.Strings(routes)

	var errs, warns, oks []diagLine
	for _, r := range routes {
		ri := st.Schedule.Models[r]
		availN := 0
		for _, t := range ri.Ordered {
			if t.Available {
				availN++
			}
		}
		if ri.Pin != "" {
			text := fmt.Sprintf("route %q pinned to %s — no failover while pinned (if %s goes down, the route goes down)",
				r, ri.Pin, ri.Pin)
			if ri.PinExpires != "" {
				text += " (" + ri.PinExpires + ")"
			}
			warns = append(warns, diagLine{1, text, []string{"[可立即执行] model-proxy unpin " + r}})
		}
		if availN == 0 {
			targets := LiveTargets(cfg, routeTable, r)
			n := len(targets)
			if n == 0 {
				// Route unknown to this config (CLI and daemon configs differ):
				// still report the outage, just without recovery detail.
				n = len(ri.Ordered)
			}
			text := fmt.Sprintf("route %q: %d %s all unavailable", r, n, Plural(n, "target", "targets"))
			var hints []string
			if rec, ok := EarliestRecovery(st, targets, now); ok {
				text += fmt.Sprintf(" — earliest recovery %s (%s, %s)",
					rec.until.Local().Format("15:04"), rec.provider, rec.kind)
				hints = append(hints, "[可立即执行] model-proxy unfreeze "+poolParent(rec.provider)+"，或等冷却到期自动恢复")
				if rec.kind == "quota cooldown" || rec.kind == "daily cooldown" {
					hints = append(hints, quotaFixHint(cfg, poolParent(rec.provider), r))
				}
			}
			errs = append(errs, diagLine{0, text, hints})
			continue
		}
		if q, ok := st.Quota[ri.First]; ok && q.RemainingPct >= 0 && q.RemainingPct <= 0.05 {
			text := fmt.Sprintf("route %q: %s quota nearly exhausted (%d%% remaining)",
				r, ri.First, int(q.RemainingPct*100+0.5))
			var hints []string
			if alt := availableAlt(ri, ri.First); alt != "" {
				hints = append(hints, "[可立即执行] model-proxy pin "+r+" "+poolParent(alt)+"，临时钉到备用 provider（unpin 恢复）")
			}
			hints = append(hints, quotaFixHint(cfg, poolParent(ri.First), r))
			warns = append(warns, diagLine{1, text, hints})
		}
		line := fmt.Sprintf("route %q → %s", r, ri.First)
		if q, ok := st.Quota[ri.First]; ok && q.RemainingPct >= 0 {
			line += fmt.Sprintf(" (%d%% remaining)", int(q.RemainingPct*100+0.5))
		}
		oks = append(oks, diagLine{2, line, nil})
	}
	for _, w := range st.Warnings {
		warns = append(warns, diagLine{1, w, []string{"[需要改配置] 按提示修改 config.yaml，然后 model-proxy serve reload 生效"}})
	}
	for _, d := range drift {
		if d.Taken && !d.OK {
			warns = append(warns, diagLine{1, fmt.Sprintf("takeover drift: %s (%s points to %s, want %s)",
				d.Client, d.File, d.Current, d.Expected),
				[]string{"[可立即执行] model-proxy takeover " + d.Client + "（要还原客户端则 model-proxy restore " + d.Client + "）"}})
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", display.Bold("Diagnosis"))
	if len(errs) == 0 && len(warns) == 0 {
		fmt.Fprintf(&b, "  %s\n", display.Green("✓ no problems found"))
	}
	emit := func(l diagLine) {
		mark := display.Green("✓")
		switch l.sev {
		case 0:
			mark = display.Red("✗")
		case 1:
			mark = display.Yellow("⚠")
		}
		fmt.Fprintf(&b, "  %s %s\n", mark, l.text)
		for _, h := range l.hints {
			fmt.Fprintf(&b, "    %s\n", display.Dim("→ "+h))
		}
	}
	for _, l := range errs {
		emit(l)
	}
	for _, l := range warns {
		emit(l)
	}
	for _, l := range oks {
		emit(l)
	}
	return b.String()
}

// poolParent maps a pooled virtual id ("parent#<account>") back to the config
// provider name the CLI commands (login/pin/unfreeze) take.
func poolParent(name string) string {
	if i := strings.IndexByte(name, '#'); i > 0 {
		return name[:i]
	}
	return name
}

// availableAlt returns the first available schedule target whose provider
// differs from first — the provider a temporary pin could move the route to.
func availableAlt(ri StatusRoute, first string) string {
	for _, t := range ri.Ordered {
		if t.Available && t.Provider != first {
			return t.Provider
		}
	}
	return ""
}

// quotaFixHint suggests the right quota remedy: every provider pools accounts
// via login, so adding another account gains quota headroom; unknown providers
// fall back to adding another route target or waiting out the reset.
func quotaFixHint(cfg *configdomain.Config, parent, route string) string {
	if _, ok := cfg.Providers[parent]; ok {
		if _, pooled := PoolVirtuals(cfg, parent); pooled {
			return "[需要凭据] model-proxy login " + parent + "（账号池 provider 可再加一个账号分担配额）"
		}
		return "[需要凭据] model-proxy login " + parent + "（登录后进账号池）"
	}
	return "[需要改配置] config.yaml 的 routes." + route + " 增加备用 target，或等待配额重置"
}

// liveTargets expands a route's targets to the (provider, model) pairs the
// daemon schedules over: pool parents become their virtual account ids,
// matching the keys /api/status uses in health and model_locks. Returns nil
// when the route is unknown to this config.
func LiveTargets(cfg *configdomain.Config, routeTable map[string][]configdomain.RouteTarget, route string) []configdomain.RouteTarget {
	targets, ok := routeTable[route]
	if !ok {
		return nil
	}
	var out []configdomain.RouteTarget
	for _, t := range targets {
		if vids, pooled := PoolVirtuals(cfg, t.Provider); pooled {
			for _, vid := range vids {
				out = append(out, configdomain.RouteTarget{Provider: vid, Model: t.Model, Priority: t.Priority})
			}
			continue
		}
		out = append(out, t)
	}
	return out
}

// recovery is the soonest moment a down route's target becomes usable again.
type recovery struct {
	provider string
	kind     string // display label: quota/daily/rate-limit cooldown, circuit breaker, model lock
	until    time.Time
}

// earliestRecovery scans a down route's targets for their cooldown horizons —
// 429 rate-limit, circuit breaker, and (provider, model) lockout — and returns
// the soonest. Model locks are matched by the target's model, not just the
// provider, so a lock on the provider's OTHER models doesn't mislead.
func EarliestRecovery(st *StatusResp, targets []configdomain.RouteTarget, now time.Time) (recovery, bool) {
	var best recovery
	found := false
	consider := func(provider, kind, untilStr string) {
		if untilStr == "" {
			return
		}
		t, err := time.Parse(time.RFC3339, untilStr)
		if err != nil || !now.Before(t) {
			return
		}
		if !found || t.Before(best.until) {
			best = recovery{provider, kind, t}
			found = true
		}
	}
	for _, tgt := range targets {
		h := st.Health[tgt.Provider]
		kind := "rate-limit cooldown"
		switch h.RateLimitKind {
		case "quota":
			kind = "quota cooldown"
		case "daily":
			kind = "daily cooldown"
		}
		consider(tgt.Provider, kind, h.RateLimitedUntil)
		consider(tgt.Provider, "circuit breaker", h.CircuitUntil)
		for _, l := range st.ModelLocks[tgt.Provider] {
			if tgt.Model == "" || l.Model == tgt.Model {
				consider(tgt.Provider, "model lock", l.Until)
			}
		}
	}
	return best, found
}

// renderDoctorFailures renders the last few failed requests as context for the
// verdict. request_log defaults to off, so the disabled case is a dim hint,
// not an error.
func RenderDoctorFailures(body []byte) string {
	var rr doctorRequestsResp
	if err := json.Unmarshal(body, &rr); err != nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", display.Bold("Recent failures"))
	switch {
	case !rr.Enabled:
		fmt.Fprintf(&b, "  %s\n", display.Dim("request_log disabled — set request_log.enabled in config to record requests"))
	case len(rr.Records) == 0:
		fmt.Fprintf(&b, "  %s\n", display.Dim("none recorded"))
	default:
		for _, r := range rr.Records {
			ts := r.Ts
			if t, err := time.Parse(time.RFC3339, r.Ts); err == nil {
				ts = t.Local().Format("15:04:05")
			}
			statusColor := display.Yellow
			if r.Status >= 500 {
				statusColor = display.Red
			}
			route := r.Exposed
			if route == "" {
				route = display.Dim("(no route)")
			}
			fmt.Fprintf(&b, "  %s  %s → %s  %s  %dms\n",
				display.Dim(ts), route, r.Provider, statusColor(strconv.Itoa(r.Status)), r.LatencyMs)
		}
		// Actionable follow-ups, deduped per provider/route: a 429 points at a
		// live cooldown (unfreeze), a 5xx at a link worth re-probing (test).
		seen429 := map[string]bool{}
		seen5xx := map[string]bool{}
		for _, r := range rr.Records {
			switch {
			case r.Status == 429 && r.Provider != "" && !seen429[r.Provider]:
				seen429[r.Provider] = true
				fmt.Fprintf(&b, "  %s\n", display.Dim("→ [可立即执行] model-proxy unfreeze "+poolParent(r.Provider)+"，若 "+r.Provider+" 仍在 429 冷却"))
			case r.Status >= 500 && r.Exposed != "" && !seen5xx[r.Exposed]:
				seen5xx[r.Exposed] = true
				fmt.Fprintf(&b, "  %s\n", display.Dim("→ [可立即执行] model-proxy test "+r.Exposed+"，探测该路由各 target 链路"))
			}
		}
	}
	return b.String()
}

// renderDoctorTakeover renders the one-line takeover state: per client either
// not taken over, ✓ (pointer intact), or ✗ drift (details in Diagnosis).
func RenderDoctorTakeover(drift []takeover.ClientDrift) string {
	parts := make([]string, 0, len(drift))
	for _, d := range drift {
		switch {
		case !d.Taken:
			parts = append(parts, d.Client+" "+display.Dim("not taken over"))
		case d.OK:
			parts = append(parts, d.Client+" "+display.Green("✓"))
		default:
			parts = append(parts, d.Client+" "+display.Red("✗ drift"))
		}
	}
	return display.Bold("Takeover") + "\n  " + strings.Join(parts, "  ·  ") + "\n"
}

// CheckTakeoverDrift compares every taken-over client's proxy pointer against
// the value takeover would write today (delegates to takeover.CheckDrift).
func CheckTakeoverDrift(cfg *configdomain.Config, bakDir string) []takeover.ClientDrift {
	return takeover.CheckDrift(cfg, bakDir)
}
