package app

import (
	"encoding/json"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---- schedule_parse_status_test.go ----

// --- billingClassName all tiers ---

func TestBillingClassName(t *testing.T) {
	if got := billingClassName(provider.BillingPlan); got != "plan" {
		t.Errorf("plan=%q", got)
	}
	if got := billingClassName(provider.BillingPayG); got != "pay-as-you-go" {
		t.Errorf("payg=%q", got)
	}
	if got := billingClassName(provider.BillingUnknown); got != "unknown" {
		t.Errorf("unknown=%q", got)
	}
}

// TestScheduleStatus_PoolGrouping verifies the /debug/schedule JSON makes the
// credential pool visible: each virtual in `ordered` carries a pool_parent
// marker, and the route carries a `pools` summary (parent + total accounts).
// Backward-compatible: existing fields (provider/priority/tier/surplus/...)
// remain unchanged.
func TestScheduleStatus_PoolGrouping(t *testing.T) {
	dir := t.TempDir()
	setPoolHome(t, dir)
	writePoolFile(t, "zhipu", "zhipu", "K1", "K2", "K3")
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {OpenAIBaseURL: "http://x", Provider: "zhipu"},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"glm-5.2": {{Provider: "zhipu", Model: "glm-5.2", Priority: 1}},
		},
	}
	p := newTestProxy(t, cfg)
	data := p.scheduleStatus()

	var st struct {
		Models map[string]struct {
			Ordered []struct {
				Provider   string `json:"provider"`
				PoolParent string `json:"pool_parent"`
				Priority   int    `json:"priority"`
				Tier       string `json:"tier"`
				Available  bool   `json:"available"`
			} `json:"ordered"`
			Pools []struct {
				Parent   string `json:"parent"`
				Accounts int    `json:"accounts"`
			} `json:"pools"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("parse: %v body=%s", err, string(data))
	}
	ri, ok := st.Models["glm-5.2"]
	if !ok {
		t.Fatalf("glm-5.2 missing from status; body=%s", string(data))
	}
	if len(ri.Ordered) != 3 {
		t.Fatalf("want 3 ordered virtuals, got %d (body=%s)", len(ri.Ordered), string(data))
	}
	for _, o := range ri.Ordered {
		if o.PoolParent != "zhipu" {
			t.Errorf("virtual %q: pool_parent=%q want zhipu", o.Provider, o.PoolParent)
		}
		if !strings.HasPrefix(o.Provider, "zhipu#") {
			t.Errorf("provider %q is not a virtual id", o.Provider)
		}
	}
	if len(ri.Pools) != 1 || ri.Pools[0].Parent != "zhipu" || ri.Pools[0].Accounts != 3 {
		t.Errorf("pools = %+v, want one pool {zhipu, 3 accounts}", ri.Pools)
	}
}

// TestScheduleStatus_NoPoolWhenSingle verifies pool_parent + pools are OMITTED
// for routes whose targets are not pooled (backward-compat: no spurious fields
// for non-pooled providers).
func TestScheduleStatus_NoPoolWhenSingle(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{"a": {}},
		map[string][]configdomain.RouteTarget{"m": {{Provider: "a", Priority: 1}}})
	staticSurplus(p, "a", 0.5, 0.5)
	var st struct {
		Models map[string]struct {
			Ordered []struct {
				Provider   string `json:"provider"`
				PoolParent string `json:"pool_parent"`
			} `json:"ordered"`
			Pools []struct {
				Parent string `json:"parent"`
			} `json:"pools"`
		} `json:"models"`
	}
	if err := json.Unmarshal(p.scheduleStatus(), &st); err != nil {
		t.Fatal(err)
	}
	m := st.Models["m"]
	if len(m.Ordered) != 1 || m.Ordered[0].Provider != "a" {
		t.Fatalf("ordered=%+v want [a]", m.Ordered)
	}
	if m.Ordered[0].PoolParent != "" {
		t.Errorf("non-pooled provider has pool_parent=%q want empty", m.Ordered[0].PoolParent)
	}
	if len(m.Pools) != 0 {
		t.Errorf("non-pooled route has pools=%+v want empty", m.Pools)
	}
}

// ---- cooldown_test.go ----

// TestServeOnce_EffectiveTargetsReflectsScheduledSet moved to internal/forward
// (serve_test.go) with the serveOnce pipeline it exercises.

// ---- cooldown_wait_test.go ----

// cooldownCfg builds a two-target route over the given upstreams with the
// wait-retry knobs set for fast tests (retry_wait 10s = real default; short
// backoffs elsewhere).
func cooldownCfg(primary, fallback *fakeUpstream, retryWait string) *configdomain.Config {
	return &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"primary":  {OpenAIBaseURL: primary.srv.URL, Provider: testProviderID},
			"fallback": {OpenAIBaseURL: fallback.srv.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m1": {
				{Provider: "primary", Model: "m1", Priority: 1},
				{Provider: "fallback", Model: "m1", Priority: 2},
			},
		},
		Scheduling: configdomain.Scheduling{
			CircuitThreshold: 3, CircuitCooldown: "5m", RateLimitBackoff: "10s",
			UpstreamTimeout: "5s", StickyDwell: "0s", RetryWait: retryWait,
		},
	}
}

// TestCooldownWait_ShortCooldownSucceeds: every target 429s with a 1s
// Retry-After → instead of an immediate error the proxy waits out the cooldown
// and the retried pass succeeds.
func TestCooldownWait_ShortCooldownSucceeds(t *testing.T) {
	once429 := func() func(int) (int, string, http.Header, time.Duration) {
		return func(c int) (int, string, http.Header, time.Duration) {
			if c == 1 {
				return 429, `{"e":"rate"}`, intHdr("Retry-After", "1"), 0
			}
			return 200, `{"ok":true}`, nil, 0
		}
	}
	primary := newHitFakeUpstream(t, hitScript(once429()))
	fallback := newHitFakeUpstream(t, hitScript(once429()))
	cfg := cooldownCfg(primary, fallback, "10s")
	_, px := newModelLockProxy(t, cfg)

	start := time.Now()
	st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	elapsed := time.Since(start)
	if st != 200 {
		t.Fatalf("status = %d, want 200 (wait + retry should recover)", st)
	}
	if elapsed < 900*time.Millisecond {
		t.Errorf("elapsed = %v, want ≥ ~1s (the cooldown was waited out)", elapsed)
	}
	if got := primary.hits(); got != 2 {
		t.Errorf("primary hits = %d, want 2 (429 then recovered probe)", got)
	}
	if got := fallback.hits(); got != 1 {
		t.Errorf("fallback hits = %d, want 1 (only the first pass)", got)
	}
}

// TestCooldownWait_LongCooldown429: every target rate-limited for 60s (beyond
// retry_wait) → no waiting; terminal 429 + Retry-After, not an opaque 502.
func TestCooldownWait_LongCooldown429(t *testing.T) {
	always429 := func(int) (int, string, http.Header, time.Duration) {
		return 429, `{"e":"rate"}`, intHdr("Retry-After", "60"), 0
	}
	primary := newHitFakeUpstream(t, hitScript(always429))
	fallback := newHitFakeUpstream(t, hitScript(always429))
	cfg := cooldownCfg(primary, fallback, "10s")
	_, px := newModelLockProxy(t, cfg)

	start := time.Now()
	resp, err := http.Post(px.URL+"/v1/chat/completions", "application/json", stringReader(`{"model":"m1","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	ra := resp.Header.Get("Retry-After")
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Errorf("status = %d, want 429 (pure rate-limit terminal)", resp.StatusCode)
	}
	if secs, _ := strconv.Atoi(ra); secs < 50 || secs > 61 {
		t.Errorf("Retry-After = %q, want ~60", ra)
	}
	if elapsed > 5*time.Second {
		t.Errorf("elapsed = %v, want no waiting (cooldown beyond retry_wait)", elapsed)
	}
}

// TestCooldownWait_MixedFailures502: a hard-failing target (500) mixed with a
// rate-limited one → NOT a pure rate-limit situation → terminal stays 502.
func TestCooldownWait_MixedFailures502(t *testing.T) {
	primary := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 500, `{"e":"broken"}`, nil, 0
	}))
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 429, `{"e":"rate"}`, intHdr("Retry-After", "60"), 0
	}))
	cfg := cooldownCfg(primary, fallback, "10s")
	_, px := newModelLockProxy(t, cfg)

	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`); st != 502 {
		t.Errorf("status = %d, want 502 (hard failure mixed in)", st)
	}
}

// TestCooldownWait_Disabled: retry_wait "0" disables waiting; classification
// still applies (429 terminal), and the answer is immediate.
func TestCooldownWait_Disabled(t *testing.T) {
	always429 := func(int) (int, string, http.Header, time.Duration) {
		return 429, `{"e":"rate"}`, intHdr("Retry-After", "1"), 0
	}
	primary := newHitFakeUpstream(t, hitScript(always429))
	fallback := newHitFakeUpstream(t, hitScript(always429))
	cfg := cooldownCfg(primary, fallback, "0")
	_, px := newModelLockProxy(t, cfg)

	start := time.Now()
	st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	elapsed := time.Since(start)
	if st != 429 {
		t.Errorf("status = %d, want 429", st)
	}
	if elapsed > time.Second {
		t.Errorf("elapsed = %v, want no waiting (retry_wait disabled)", elapsed)
	}
	if got := primary.hits(); got != 1 {
		t.Errorf("primary hits = %d, want 1 (no retry rounds)", got)
	}
}

// TestCooldownWait_RetriesExhausted: cooldowns keep being re-armed on every
// retry → after the round budget is spent the proxy gives up with the terminal
// 429 (+ Retry-After). Assertions are on the FINAL STATE and the total wait
// budget — NOT on exact per-round hit counts, which legitimately vary by
// millisecond-level cooldown stagger (a pass may skip a still-cooling target).
func TestCooldownWait_RetriesExhausted(t *testing.T) {
	always429 := func(int) (int, string, http.Header, time.Duration) {
		return 429, `{"e":"rate"}`, intHdr("Retry-After", "1"), 0
	}
	primary := newHitFakeUpstream(t, hitScript(always429))
	fallback := newHitFakeUpstream(t, hitScript(always429))
	cfg := cooldownCfg(primary, fallback, "10s")
	_, px := newModelLockProxy(t, cfg)

	start := time.Now()
	resp, err := http.Post(px.URL+"/v1/chat/completions", "application/json", stringReader(`{"model":"m1","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	ra := resp.Header.Get("Retry-After")
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Errorf("status = %d, want 429 (retries exhausted, pure rate-limit terminal)", resp.StatusCode)
	}
	if secs, _ := strconv.Atoi(ra); secs < 1 {
		t.Errorf("Retry-After = %q, want ≥ 1 (earliest cooldown horizon)", ra)
	}
	// Budget: 1 initial pass + ≤2 retry rounds. A retry round may be a ~1s sleep
	// OR a zero-wait recovered-target re-pass, so wall-clock varies by
	// millisecond-level cooldown stagger: [~1s, ~6s].
	if elapsed < 900*time.Millisecond {
		t.Errorf("elapsed = %v, want ≥ ~0.9s (at least one cooldown wait)", elapsed)
	}
	if elapsed > 6*time.Second {
		t.Errorf("elapsed = %v, exceeds the total wait budget", elapsed)
	}
	// At least one retry round must have happened (initial 2 hits + ≥2 more).
	if got := primary.hits() + fallback.hits(); got < 4 {
		t.Errorf("total hits = %d, want ≥ 4 (initial pass + retry rounds)", got)
	}
	// Upper bound: initial 2 hits + ≤2 retry rounds × 2 targets = ≤6. Catches a
	// retry-budget off-by-one (e.g. round < 5) that the lower bound can't.
	if got := primary.hits() + fallback.hits(); got > 6 {
		t.Errorf("total hits = %d, want ≤ 6 (initial pass + ≤2 retry rounds)", got)
	}
}

// TestCooldownWait_RecoveredTargetGetsAChance (P0-5 TOCTOU): one target keeps
// re-arming its 429 while the other recovers — the recovered target must be
// tried (zero-wait re-schedule), never skipped to a premature 502/429.
func TestCooldownWait_RecoveredTargetGetsAChance(t *testing.T) {
	primary := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 429, `{"e":"rate"}`, intHdr("Retry-After", "1"), 0 // never recovers
	}))
	fallback := newHitFakeUpstream(t, hitScript(func(c int) (int, string, http.Header, time.Duration) {
		if c == 1 {
			return 429, `{"e":"rate"}`, intHdr("Retry-After", "1"), 0
		}
		return 200, `{"ok":true}`, nil, 0 // recovers after the first 429
	}))
	cfg := cooldownCfg(primary, fallback, "10s")
	_, px := newModelLockProxy(t, cfg)

	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`); st != 200 {
		t.Errorf("status = %d, want 200 (recovered fallback must be tried)", st)
	}
	if got := fallback.hits(); got < 2 {
		t.Errorf("fallback hits = %d, want ≥ 2 (429, then the recovered serve)", got)
	}
}

// TestScheduleStatus_BillingDeclaredOnUnmeasured pins the display split: the
// scheduling tier stays MEASURED-only (an unmeasured provider is "unknown"
// regardless of its config `billing:` label), but the declared label rides
// along as billing_declared so the UI can annotate "plan (unmeasured)" /
// "pay-as-you-go (unmeasured)" instead of collapsing every unmeasured
// provider into one indistinguishable label. Omitted when the config
// declares none.
func TestScheduleStatus_BillingDeclaredOnUnmeasured(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{
			"console-plan": {Provider: testProviderID, Billing: "plan"},
			"console-payg": {Provider: testProviderID, Billing: "pay-as-you-go"},
			"undeclared":   {Provider: testProviderID},
		},
		map[string][]configdomain.RouteTarget{
			"m": {
				{Provider: "console-plan", Priority: 1},
				{Provider: "console-payg", Priority: 2},
				{Provider: "undeclared", Priority: 3},
			},
		})
	// No quota snapshots: every tier is unmeasured.
	var st struct {
		Models map[string]struct {
			Ordered []struct {
				Provider        string  `json:"provider"`
				Tier            string  `json:"tier"`
				BillingDeclared string  `json:"billing_declared"`
				Surplus         float64 `json:"surplus"`
			} `json:"ordered"`
		} `json:"models"`
	}
	if err := json.Unmarshal(p.scheduleStatus(), &st); err != nil {
		t.Fatal(err)
	}
	ordered := st.Models["m"].Ordered
	if len(ordered) != 3 {
		t.Fatalf("ordered = %+v, want all three targets", ordered)
	}
	want := map[string]string{
		"console-plan": "plan",
		"console-payg": "pay-as-you-go",
		"undeclared":   "",
	}
	for _, o := range ordered {
		if o.Tier != "unknown" {
			t.Errorf("%s tier = %q, want unknown (measured-only tier must ignore the config label)", o.Provider, o.Tier)
		}
		if o.BillingDeclared != want[o.Provider] {
			t.Errorf("%s billing_declared = %q, want %q", o.Provider, o.BillingDeclared, want[o.Provider])
		}
	}
}

// TestScheduleStatus_BlockedReasonsOnEmptyChain pins the empty-chain
// explanation: when every target of a listed route is unschedulable, the
// projection carries one blocked entry per target with the most-explanatory
// reason and a recovery hint — the real-world case is a plan provider whose
// ultimate quota window measured 0% (e.g. kimi-code's weekly limit), which
// the availability filter skips to avoid a deterministic 429.
func TestScheduleStatus_BlockedReasonsOnEmptyChain(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{"a": {Provider: testProviderID}},
		map[string][]configdomain.RouteTarget{"m": {{Provider: "a", Priority: 1}}})
	// Fresh plan snapshot with the ultimate window fully spent.
	staticSurplus(p, "a", 0, 0)

	var st struct {
		Models map[string]struct {
			First   string `json:"first"`
			Ordered []struct {
				Provider string `json:"provider"`
			} `json:"ordered"`
			Blocked []struct {
				Provider string `json:"provider"`
				Reason   string `json:"reason"`
				Until    string `json:"until"`
			} `json:"blocked"`
		} `json:"models"`
	}
	if err := json.Unmarshal(p.scheduleStatus(), &st); err != nil {
		t.Fatal(err)
	}
	ri, ok := st.Models["m"]
	if !ok {
		t.Fatal("route m missing: an all-blocked route stays listed (not disabled, not impl-less)")
	}
	if len(ri.Ordered) != 0 || ri.First != "" {
		t.Fatalf("ordered = %+v first = %q, want empty chain", ri.Ordered, ri.First)
	}
	if len(ri.Blocked) != 1 {
		t.Fatalf("blocked = %+v, want one entry for target a", ri.Blocked)
	}
	b := ri.Blocked[0]
	if b.Provider != "a" || b.Reason != "quota-exhausted" {
		t.Fatalf("blocked entry = %+v, want a/quota-exhausted", b)
	}
	if b.Until == "" {
		t.Fatal("quota-exhausted carries no recovery hint (until)")
	}
	if _, err := time.Parse(time.RFC3339, b.Until); err != nil {
		t.Fatalf("until %q is not RFC3339: %v", b.Until, err)
	}
}

// TestScheduleStatus_BlockedReasonsDisabledVsDown pins that on a partially
// disabled route whose remaining targets are all down, the empty-chain
// blocked entries list only the SERVABLE targets' reasons — the
// operator-disabled target is omitted entirely (disable is deliberate
// operator state surfaced in Status→Models, not a scheduling anomaly), and
// the down target keeps its own classification instead of the fallback
// "unavailable".
func TestScheduleStatus_BlockedReasonsDisabledVsDown(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{"a": {Provider: testProviderID}, "b": {Provider: testProviderID}},
		map[string][]configdomain.RouteTarget{"m": {{Provider: "a", Model: "mm"}, {Provider: "b", Model: "mm"}}})
	p.runtimeState.SetModelDisabled("a", "mm", true)
	staticSurplus(p, "b", 0, 0)

	var st struct {
		Models map[string]struct {
			Blocked []struct {
				Provider string `json:"provider"`
				Reason   string `json:"reason"`
			} `json:"blocked"`
		} `json:"models"`
	}
	if err := json.Unmarshal(p.scheduleStatus(), &st); err != nil {
		t.Fatal(err)
	}
	ri, ok := st.Models["m"]
	if !ok {
		t.Fatal("route m missing: a partially disabled route stays listed")
	}
	if len(ri.Blocked) != 1 {
		t.Fatalf("blocked = %+v, want only the servable target b", ri.Blocked)
	}
	if ri.Blocked[0].Provider != "b" || ri.Blocked[0].Reason != "quota-exhausted" {
		t.Fatalf("blocked entry = %+v, want b/quota-exhausted", ri.Blocked[0])
	}
}

// TestScheduleStatus_SkippedReasonsOnPartialChain pins the partial-chain
// counterpart of the empty-chain `blocked` explanation: targets the
// availability filter (circuit / quota exhaustion) left OUT of an otherwise
// servable chain are listed under `skipped` with their reasons — a silently
// skipped fallback must be distinguishable from a misconfigured route. An
// operator-disabled target appears NOWHERE (not ordered, not skipped): the
// disable is deliberate operator state, not a scheduling anomaly. Available
// targets never appear there, and the empty-chain case keeps using `blocked`
// (never both).
func TestScheduleStatus_SkippedReasonsOnPartialChain(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{
			"ok":        {Provider: testProviderID},
			"down":      {Provider: testProviderID},
			"exhausted": {Provider: testProviderID},
			"dis":       {Provider: testProviderID},
		},
		map[string][]configdomain.RouteTarget{"m": {
			{Provider: "ok", Priority: 1},
			{Provider: "down", Priority: 2},
			{Provider: "exhausted", Priority: 3},
			{Provider: "dis", Model: "m", Priority: 4},
		}})
	// Circuit-open "down" (threshold 1: a single failure opens it) and spend
	// "exhausted"'s ultimate window completely; "ok" stays servable, "dis" is
	// operator-disabled.
	p.runtimeState.RecordFailure("down", 1, time.Hour, 0, 0)
	staticSurplus(p, "exhausted", 0, 0)
	p.runtimeState.SetModelDisabled("dis", "m", true)

	var st struct {
		Models map[string]struct {
			Ordered []struct {
				Provider string `json:"provider"`
			} `json:"ordered"`
			Blocked []struct {
				Provider string `json:"provider"`
			} `json:"blocked"`
			Skipped []struct {
				Provider string `json:"provider"`
				Reason   string `json:"reason"`
				Until    string `json:"until"`
			} `json:"skipped"`
		} `json:"models"`
	}
	if err := json.Unmarshal(p.scheduleStatus(), &st); err != nil {
		t.Fatal(err)
	}
	ri, ok := st.Models["m"]
	if !ok {
		t.Fatal("route m missing")
	}
	if len(ri.Ordered) != 1 || ri.Ordered[0].Provider != "ok" {
		t.Fatalf("ordered = %+v, want only ok", ri.Ordered)
	}
	if len(ri.Blocked) != 0 {
		t.Fatalf("blocked = %+v, want none on a partial chain", ri.Blocked)
	}
	if len(ri.Skipped) != 2 {
		t.Fatalf("skipped = %+v, want entries for down and exhausted only (dis omitted)", ri.Skipped)
	}
	byProvider := map[string]string{}
	for _, s := range ri.Skipped {
		byProvider[s.Provider] = s.Reason
	}
	if byProvider["dis"] != "" {
		t.Errorf("operator-disabled dis listed in skipped as %q; want omitted entirely", byProvider["dis"])
	}
	if byProvider["down"] != "circuit" {
		t.Errorf("down reason = %q, want circuit", byProvider["down"])
	}
	if byProvider["exhausted"] != "quota-exhausted" {
		t.Errorf("exhausted reason = %q, want quota-exhausted", byProvider["exhausted"])
	}
}

// A saturated account leaves the preview chain exactly like it leaves the
// real one (DecideOrder drops it), and the Status→Schedule view says why: a
// preview that still listed it showed a chain no request would follow, and
// without its own reason the account read as generically "unavailable".
func TestScheduleStatus_SaturatedAccountIsSkippedWithItsReason(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{
			"ok":   {Provider: testProviderID},
			"busy": {Provider: testProviderID},
		},
		map[string][]configdomain.RouteTarget{"m": {
			{Provider: "busy", Priority: 1},
			{Provider: "ok", Priority: 2},
		}})
	generation := p.runtimeState.Dashboard(time.Now()).Generation
	p.runtimeState.NoteConcurrencyLimit("busy", 1, 0, generation)
	slot, free := p.runtimeState.TakeInflightSlot("busy")
	if !free {
		t.Fatal("the first slot of a freshly capped account must be free")
	}
	defer p.runtimeState.ReleaseInflightSlot(slot, runtimestate.InflightFailed)

	var st struct {
		Models map[string]struct {
			Ordered []struct {
				Provider string `json:"provider"`
			} `json:"ordered"`
			Skipped []struct {
				Provider string `json:"provider"`
				Reason   string `json:"reason"`
			} `json:"skipped"`
		} `json:"models"`
	}
	if err := json.Unmarshal(p.scheduleStatus(), &st); err != nil {
		t.Fatal(err)
	}
	ri, ok := st.Models["m"]
	if !ok {
		t.Fatal("route m missing")
	}
	if len(ri.Ordered) != 1 || ri.Ordered[0].Provider != "ok" {
		t.Fatalf("ordered = %+v, want only ok: the preview must drop the saturated account like the real scheduling does", ri.Ordered)
	}
	if len(ri.Skipped) != 1 || ri.Skipped[0].Provider != "busy" || ri.Skipped[0].Reason != "concurrency-saturated" {
		t.Fatalf("skipped = %+v, want busy listed as concurrency-saturated", ri.Skipped)
	}
}

// TestScheduleTierDeclaredBillingFallback pins the app wiring of the tier
// rule "measurement wins, explicit `billing:` declaration fills the gap":
// an unmeasured but declared-plan provider competes INSIDE the plan tier
// (priority decides between same-class members) instead of a middling
// unknown tier that only drains after every measured plan is exhausted;
// a declared payg sinks to the payg tier.
func TestScheduleTierDeclaredBillingFallback(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{
			"measured":   {Provider: testProviderID},
			"declplan":   {Provider: testProviderID, Billing: "plan"},
			"declpayg":   {Provider: testProviderID, Billing: "pay-as-you-go"},
			"undeclared": {Provider: testProviderID},
		},
		map[string][]configdomain.RouteTarget{
			// Same tier, priority decides: measured plan (worse priority)
			// vs declared plan (better priority) — before the fix the
			// measured one won on tier regardless of priority.
			"same-class": {{Provider: "measured", Priority: 2}, {Provider: "declplan", Priority: 1}},
			// Declared plan outranks undeclared despite worse priority.
			"plan-vs-unknown": {{Provider: "undeclared", Priority: 1}, {Provider: "declplan", Priority: 2}},
			// Declared payg sinks below undeclared despite better priority.
			"payg-vs-unknown": {{Provider: "declpayg", Priority: 1}, {Provider: "undeclared", Priority: 2}},
		})
	staticSurplus(p, "measured", 0.5, 0.5)

	if got := firstProvider(p, "same-class"); got != "declplan" {
		t.Fatalf("same-class first = %q, want declplan (priority decides within the plan tier)", got)
	}
	if got := firstProvider(p, "plan-vs-unknown"); got != "declplan" {
		t.Fatalf("plan-vs-unknown first = %q, want declplan (declared plan ranks in the plan tier)", got)
	}
	if got := firstProvider(p, "payg-vs-unknown"); got != "undeclared" {
		t.Fatalf("payg-vs-unknown first = %q, want undeclared (declared payg ranks in the payg tier)", got)
	}
}

// TestScheduleStatus_CredentialBadge pins the credential-class sync-failure
// badge on schedule chain nodes: a provider whose most recent quota sync
// failed with a credential error (the tracker-side record — the kept
// last-known-good snapshot says nothing about it) carries `credential` with
// the classified token on every route it appears in, ranking is UNCHANGED
// (the badge explains, it does not re-rank), and non-credential failures or
// clean providers carry no badge at all.
func TestScheduleStatus_CredentialBadge(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{
			"dead":    {Provider: testProviderID},
			"blip":    {Provider: testProviderID},
			"healthy": {Provider: testProviderID},
		},
		map[string][]configdomain.RouteTarget{"m": {
			{Provider: "dead", Priority: 1},
			{Provider: "blip", Priority: 2},
			{Provider: "healthy", Priority: 3},
		}})
	now := time.Now()
	p.mu.RLock()
	cfg := p.cfg
	expanded := p.expandedRoutes
	parentOf := p.parentOf
	poolIndex := p.poolIndex
	snapshot := p.runtimeState.Dashboard(now)
	p.mu.RUnlock()

	var st struct {
		Models map[string]struct {
			Ordered []struct {
				Provider   string `json:"provider"`
				Credential string `json:"credential"`
			} `json:"ordered"`
		} `json:"models"`
	}
	data := scheduleStatusFromSnapshot(cfg, expanded, parentOf, poolIndex, snapshot,
		map[string]string{"dead": "session-expired", "blip": ""}, 3*cfg.Scheduling.PollInterval(), now)
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	ordered := st.Models["m"].Ordered
	if len(ordered) != 3 || ordered[0].Provider != "dead" {
		t.Fatalf("ordered = %+v, want dead first (badge must not re-rank)", ordered)
	}
	if ordered[0].Credential != "session-expired" {
		t.Errorf("dead credential = %q, want session-expired", ordered[0].Credential)
	}
	if ordered[1].Credential != "" || ordered[2].Credential != "" {
		t.Errorf("blip/healthy credential = %q/%q, want none (non-credential failure / clean)",
			ordered[1].Credential, ordered[2].Credential)
	}
}
