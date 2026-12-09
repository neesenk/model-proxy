package runtime

import (
	"reflect"
	"testing"
	"time"

	"model-proxy/internal/provider"
)

func TestExplicitQuotaDenialSkipsStickyAndPreview(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	m := newTestManager(1)
	fresh := scheduleQuota(provider.BillingPlan, 0.5, now)
	denied := scheduleQuota(provider.BillingPlan, 0.8, now)
	allowed := false
	denied.Allowed = &allowed
	setScheduleQuota(t, m, "fresh", fresh, 1)
	setScheduleQuota(t, m, "denied", denied, 1)
	m.SetSticky(StickyKey("session", "route"), Sticky{Provider: "denied", Since: now}, 1)
	input := ScheduleInput{
		Exposed: "route", SessionKey: "session",
		Targets:   []Target{{Provider: "fresh", Priority: 1}, {Provider: "denied", Priority: 1}},
		RouteKeys: map[string]bool{"route": true}, Dwell: time.Hour,
		Now: now, QuotaMaxAge: time.Hour, Generation: 1,
	}
	result := m.DecideOrder(input)
	if !reflect.DeepEqual(result.Order, []int{0}) || result.StickyProvider != "fresh" {
		t.Fatalf("explicit denial must leave the chain before sticky: %+v", result)
	}
	if preview := m.Dashboard(now).PreviewOrder(input); !reflect.DeepEqual(preview.Order, []int{0}) {
		t.Fatalf("preview = %+v", preview)
	}

	stale := *denied
	stale.AsOf = now.Add(-2 * time.Hour)
	setScheduleQuota(t, m, "denied", &stale, 1)
	result = m.DecideOrder(input)
	if !reflect.DeepEqual(result.Order, []int{1, 0}) || result.StickyProvider != "denied" {
		t.Fatalf("stale denial must fail open: %+v", result)
	}
}

func TestExplicitQuotaDenialWithoutWindowDrivesRateLimitState(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	m := newTestManager(1)
	allowed := false
	setScheduleQuota(t, m, "step-plan#a", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, RemainingPct: -1, Allowed: &allowed, AsOf: now,
	}, 1)
	targets := []Target{{Provider: "step-plan#a", Model: "step-5-preview"}}
	allDown, allRateLimited, earliest := m.CooldownState(targets, now, time.Hour)
	if !allDown || !allRateLimited || !earliest.Equal(now.Add(time.Hour)) {
		t.Fatalf("CooldownState = %v %v %v", allDown, allRateLimited, earliest)
	}
	if m.HasRecoveredUntried(targets, nil, now, time.Hour) {
		t.Fatal("an explicitly denied target is not recovered")
	}
	if until := QuotaExhaustedUntil(m.Quota("step-plan#a"), now.Add(2*time.Hour), time.Hour); !until.IsZero() {
		t.Fatalf("stale explicit denial recovery bound = %v, want zero", until)
	}
}

func TestAllowedTrueDoesNotOverrideZeroUltimate(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	allowed := true
	s := scheduleQuota(provider.BillingPlan, 0, now)
	s.Allowed = &allowed
	if until := QuotaExhaustedUntil(s, now, time.Hour); until.IsZero() {
		t.Fatal("Allowed=true must not erase an exhausted ultimate window")
	}
}

func TestQuotaRecoveryRequiresExplicitAllowedWhenReported(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		allowed bool
		clear   bool
	}{{"denied", false, false}, {"allowed", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(0)
			m.RecordRateLimit("step-plan#a", now.Add(time.Hour), Quota, 0)
			s := recoveredSnapshot(now, 0.5)
			s.Allowed = &tc.allowed
			m.SetQuota("step-plan#a", s, 0)
			cleared := m.QuotaRecoveredClearCooldown([]string{"step-plan#a"}, now, time.Hour, 0)
			if (len(cleared) == 1) != tc.clear {
				t.Fatalf("cleared = %v, want clear=%v", cleared, tc.clear)
			}
		})
	}
}

// TestQuotaExhaustedUntilExplicitVerdictMatrix pins the single availability
// rule at its owner, one row per fact it must weigh:
//
//   - Allowed=nil is the window-only reading, exactly as before the verdict
//     existed (the top-level RemainingPct is never consulted).
//   - Allowed=false excludes a fresh, error-free plan snapshot when NO ultimate
//     window is at zero — with or without an ultimate window — bounded by the
//     EARLIER of a valid ultimate reset and the staleness horizon; only an
//     ULTIMATE reset bounds it. (A zero ultimate window keeps its own bound:
//     TestQuotaExhaustedUntilFirstZeroUltimateBoundsRecovery.)
//   - A denial carried by a stale, errored or non-plan snapshot fails open
//     exactly like a measured zero: the snapshot is not a measurement.
//   - Allowed=true excludes nothing on its own and never lifts a zero window.
func TestQuotaExhaustedUntilExplicitVerdictMatrix(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	const maxAge = time.Hour
	horizon, soon := now.Add(maxAge), now.Add(30*time.Minute)
	far, stale, zero := now.Add(3*time.Hour), now.Add(-2*time.Hour), time.Time{}
	// seen: observed 30m ago — still fresh, so its horizon is 30m out, not an hour.
	seen, seenHorizon := now.Add(-30*time.Minute), now.Add(30*time.Minute)
	plan, payg := provider.BillingPlan, provider.BillingPayG
	denied, allowed := false, true

	// The top-level RemainingPct is deliberately "unmeasured" (-1): the rule
	// must read the windows only.
	snapshot := func(verdict *bool, asOf time.Time, windows ...provider.QuotaWindow) *provider.QuotaSnapshot {
		return &provider.QuotaSnapshot{
			Billing: plan, RemainingPct: -1, Allowed: verdict, AsOf: asOf, Windows: windows,
		}
	}
	ultimate := func(remaining float64, resetsAt time.Time) provider.QuotaWindow {
		return provider.QuotaWindow{Ultimate: true, RemainingPct: remaining, ResetsAt: resetsAt}
	}
	budget, empty := ultimate(.8, soon), ultimate(0, soon)
	short := provider.QuotaWindow{Short: true, RemainingPct: .5, ResetsAt: soon}

	topLevelZero := snapshot(nil, now, budget)
	topLevelZero.RemainingPct = 0
	// The Go zero value (0) of the top-level RemainingPct on a denied,
	// windowless snapshot: the verdict alone must still exclude it.
	deniedTopLevelUnset := snapshot(&denied, now)
	deniedTopLevelUnset.RemainingPct = 0
	errored := snapshot(nil, now, empty)
	errored.Err = "http 503"
	deniedErrored := snapshot(&denied, now, budget)
	deniedErrored.Err = "http 503"
	paygZero, paygDenied := snapshot(nil, now, empty), snapshot(&denied, now, budget)
	paygZero.Billing, paygDenied.Billing = payg, payg

	cases := []struct {
		name     string
		snapshot *provider.QuotaSnapshot
		want     time.Time
	}{
		{"nil without window", snapshot(nil, now), zero},
		{"nil budget left", snapshot(nil, now, budget), zero},
		{"nil top-level zero but ultimate has budget", topLevelZero, zero},
		{"nil ultimate at zero no reset", snapshot(nil, now, ultimate(0, zero)), horizon},
		{"nil ultimate at zero no reset, observed 30m ago", snapshot(nil, seen, ultimate(0, zero)), seenHorizon},
		{"nil ultimate at zero reset inside horizon", snapshot(nil, now, empty), soon},
		{"nil stale zero", snapshot(nil, stale, empty), zero},
		{"nil errored zero", errored, zero},
		{"nil payg zero", paygZero, zero},

		{"denied without window", snapshot(&denied, now), horizon},
		{"denied without window, observed 30m ago", snapshot(&denied, seen), seenHorizon},
		{"denied without window, top-level remaining unset", deniedTopLevelUnset, horizon},
		{"denied budget left no reset", snapshot(&denied, now, ultimate(.8, zero)), horizon},
		{"denied budget left reset inside horizon", snapshot(&denied, now, budget), soon},
		{"denied budget left reset beyond horizon", snapshot(&denied, now, ultimate(.8, far)), horizon},
		{"denied ultimate at zero", snapshot(&denied, now, empty), soon},
		{"denied only a short window resets", snapshot(&denied, now, short), horizon},
		{"denied stale", snapshot(&denied, stale, budget), zero},
		{"denied errored", deniedErrored, zero},
		{"denied payg", paygDenied, zero},

		{"allowed without window", snapshot(&allowed, now), zero},
		{"allowed budget left", snapshot(&allowed, now, budget), zero},
		{"allowed ultimate at zero", snapshot(&allowed, now, empty), soon},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if until := QuotaExhaustedUntil(tc.snapshot, now, maxAge); !until.Equal(tc.want) {
				t.Fatalf("QuotaExhaustedUntil = %v, want %v", until, tc.want)
			}
		})
	}
}

// TestQuotaExhaustedUntilFirstZeroUltimateBoundsRecovery pins the part of the
// rule the Allowed verdict must never touch. With several ultimate windows the
// exhaustion is the FIRST window measured to exactly zero and only ITS reset
// bounds recovery — the pre-verdict rule, unchanged: a sibling ultimate window
// with budget left, or a later-listed zero window, must not shorten the bound
// through its own earlier reset. That holds for Allowed=nil and Allowed=true
// (never consulted) and for an explicit denial too, which is only consulted
// when NO ultimate window is at zero.
func TestQuotaExhaustedUntilFirstZeroUltimateBoundsRecovery(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	const maxAge = time.Hour
	horizon, soon, later := now.Add(maxAge), now.Add(30*time.Minute), now.Add(50*time.Minute)
	denied, allowed := false, true

	ultimate := func(remaining float64, resetsAt time.Time) provider.QuotaWindow {
		return provider.QuotaWindow{Ultimate: true, RemainingPct: remaining, ResetsAt: resetsAt}
	}
	// Each list pairs a zero ultimate window with a sibling whose reset is
	// earlier; "want" is the first zero window's own bound (its reset, capped
	// by the staleness horizon).
	shapes := []struct {
		name    string
		windows []provider.QuotaWindow
		want    time.Time
	}{
		{"zero first, budget sibling resets earlier",
			[]provider.QuotaWindow{ultimate(0, later), ultimate(.8, soon)}, later},
		{"zero listed second",
			[]provider.QuotaWindow{ultimate(.8, soon), ultimate(0, later)}, later},
		{"zero first without reset",
			[]provider.QuotaWindow{ultimate(0, time.Time{}), ultimate(.8, soon)}, horizon},
		{"zero first, reset beyond the horizon",
			[]provider.QuotaWindow{ultimate(0, now.Add(3*time.Hour)), ultimate(.8, soon)}, horizon},
		{"two zero windows, first resets later",
			[]provider.QuotaWindow{ultimate(0, later), ultimate(0, soon)}, later},
	}
	for _, verdict := range []struct {
		name string
		ptr  *bool
	}{{"nil", nil}, {"allowed", &allowed}, {"denied", &denied}} {
		for _, shape := range shapes {
			t.Run(verdict.name+"/"+shape.name, func(t *testing.T) {
				s := &provider.QuotaSnapshot{
					Billing: provider.BillingPlan, RemainingPct: -1, Allowed: verdict.ptr,
					AsOf: now, Windows: shape.windows,
				}
				if until := QuotaExhaustedUntil(s, now, maxAge); !until.Equal(shape.want) {
					t.Fatalf("QuotaExhaustedUntil = %v, want the first zero window's bound %v", until, shape.want)
				}
			})
		}
	}
}

// TestOperatorPinOutranksExplicitDenial: a pin stays the dominant decision
// (force > pin > sticky > engine) over an explicit denial exactly as over a
// measured zero budget — pin narrowing runs BEFORE the availability filter, so
// an operator who pins a denied account keeps it as the chain.
func TestOperatorPinOutranksExplicitDenial(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	m := newTestManager(1)
	denied := scheduleQuota(provider.BillingPlan, 0.8, now)
	allowed := false
	denied.Allowed = &allowed
	setScheduleQuota(t, m, "denied", denied, 1)
	input := ScheduleInput{
		Exposed: "route",
		Targets: []Target{{Provider: "denied", Priority: 1}, {Provider: "other", Priority: 1}},
		Now:     now, QuotaMaxAge: time.Hour, Generation: 1,
	}
	if result := m.DecideOrder(input); !reflect.DeepEqual(result.Order, []int{1}) {
		t.Fatalf("unpinned denial must leave the chain: %+v", result)
	}

	m.SetPin("route", Pin{Provider: "denied"})
	if result := m.DecideOrder(input); !reflect.DeepEqual(result.Order, []int{0}) ||
		result.StickyProvider != "denied" || result.Source != ScheduleSourcePin {
		t.Fatalf("pin must stay the dominant decision over an explicit denial: %+v", result)
	}
}

// TestLoadBalanceDropsExplicitlyDeniedStickyAccount: the load_balance rotation
// consumes the same availability filter as quota scheduling, so a session
// parked on an explicitly denied account is re-assigned instead of staying on
// an account that cannot be called.
func TestLoadBalanceDropsExplicitlyDeniedStickyAccount(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	m := newTestManager(1)
	denied := scheduleQuota(provider.BillingPlan, 0.8, now)
	allowed := false
	denied.Allowed = &allowed
	setScheduleQuota(t, m, "denied", denied, 1)
	m.SetSticky(StickyKey("session", "m"), Sticky{Provider: "denied", Since: now}, 1)
	input := loadBalanceInput("m", now, "denied", "other")
	input.SessionKey = "session"

	if result := m.DecideOrder(input); !reflect.DeepEqual(result.Order, []int{1}) ||
		result.StickyProvider != "other" || result.Source != ScheduleSourceLoadBalance {
		t.Fatalf("a session parked on a denied account must be re-assigned: %+v", result)
	}
}
