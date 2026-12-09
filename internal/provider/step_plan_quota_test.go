package provider

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func stepPlanUsageBody(observed int64, allowed bool, buckets string) string {
	return fmt.Sprintf(`{"schema_version":1,"observed_at_ms":%d,"scope":"personal_account","account":{"id":"acct"},"plan":{"state":"known","family":"token","name":"Token-Plus","subscription":{"id":"sub","expires_at_ms":1769875200000}},"quota":{"state":"known","allowed":%t,"reason":null,"windows":[],"credit_buckets":%s}}`, observed, allowed, buckets)
}

func TestParseStepPlanQuotaOfficialShape(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	body := `{"schema_version":1,"observed_at_ms":1767196800000,"scope":"personal_account","account":{"id":"123456789012345678"},"plan":{"state":"known","family":"token","name":"Token-Plus-月付-官方原价","subscription":{"id":"123456","expires_at_ms":1769875200000}},"quota":{"state":"known","allowed":true,"reason":null,"windows":[],"credit_buckets":[{"type":"subscription","total":"1600000000","remaining":"983000000","used_percent":38.5625,"resets_at_ms":null,"expires_at_ms":1769875200000}]}}`
	s, err := ParseStepPlanQuota([]byte(body), now)
	if err != nil {
		t.Fatalf("ParseStepPlanQuota: %v", err)
	}
	if s.Billing != BillingPlan || s.Account != "123456789012345678" || s.Plan != "Token-Plus-月付-官方原价" {
		t.Fatalf("identity/billing = %+v", s)
	}
	// The official sample's observed_at_ms (1767196800000) is
	// 2025-12-31T16:00:00Z — 2026-01-01 00:00 Beijing time, 8h before the
	// local now. The parser records the upstream observation instant in AsOf,
	// never the local clock. That stamp is not the freshness clock: the quota
	// tracker (FetchQuota) and the CLI `usage` re-stamp AsOf with their own
	// local time, and freshness is the time since the last successful sync —
	// a just-synced observation does not go stale merely because its
	// observed_at_ms lags. See docs/backend-contracts.md, section "StepFun
	// Step Plan 契约" — 时间戳与新鲜度.
	if !s.AsOf.Equal(time.UnixMilli(1767196800000).UTC()) || s.Allowed == nil || !*s.Allowed || s.Err != "" {
		t.Fatalf("time/allowed/error = %+v", s)
	}
	if len(s.Windows) != 1 {
		t.Fatalf("windows = %+v, want one aggregate", s.Windows)
	}
	w := s.Windows[0]
	if !w.Ultimate || w.Short || w.Kind != "money" || w.Label != "Step Plan Credit" || w.Duration != 0 || !w.ResetsAt.IsZero() {
		t.Fatalf("window markers/reset = %+v", w)
	}
	if math.Abs(s.RemainingPct-0.614375) > 1e-12 || math.Abs(w.RemainingPct-s.RemainingPct) > 1e-12 {
		t.Fatalf("remaining ratio snapshot=%v window=%v", s.RemainingPct, w.RemainingPct)
	}
	if w.Total != 1600000000 || w.Used != 617000000 {
		t.Fatalf("Credit amounts = %+v", w)
	}
	// expires_at_ms 1769875200000 renders in UTC as 2026-01-31T16:00:00Z
	// (2026-02-01 00:00 Beijing time).
	joined := strings.Join(s.Notes, "\n")
	for _, want := range []string{"2026-01-31T16:00:00Z", stepPlanConsoleURL} {
		if !strings.Contains(joined, want) {
			t.Errorf("Notes missing %q: %s", want, joined)
		}
	}
}

func TestParseStepPlanQuotaAggregatesBucketsAndKeepsDeniedCreditTruthful(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	buckets := `[{"type":"subscription","total":"100","remaining":"0","resets_at_ms":null,"expires_at_ms":null},{"type":"topup","total":"100","remaining":"50","resets_at_ms":null,"expires_at_ms":null}]`
	s, err := ParseStepPlanQuota([]byte(stepPlanUsageBody(now.UnixMilli(), true, buckets)), now)
	if err != nil {
		t.Fatal(err)
	}
	if s.RemainingPct != 0.25 || len(s.Windows) != 1 || s.Windows[0].RemainingPct != 0.25 {
		t.Fatalf("aggregate = %+v", s)
	}
	zeroBody := strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, buckets), `"remaining":"50"`, `"remaining":"0"`, 1)
	zero, err := ParseStepPlanQuota([]byte(zeroBody), now)
	if err != nil {
		t.Fatal(err)
	}
	if zero.RemainingPct != 0 || len(zero.Windows) != 1 || zero.Windows[0].RemainingPct != 0 {
		t.Fatalf("all-empty aggregate = %+v", zero)
	}

	deniedBody := strings.Replace(stepPlanUsageBody(now.UnixMilli(), false, buckets), `"reason":null`, `"reason":"plan paused"`, 1)
	deniedBody = strings.Replace(deniedBody, `"plan":{"state":"known"`, `"plan":{"state":"inactive"`, 1)
	denied, err := ParseStepPlanQuota([]byte(deniedBody), now)
	if err != nil {
		t.Fatal(err)
	}
	if denied.Allowed == nil || *denied.Allowed || denied.RemainingPct != 0.25 || denied.Err != "" {
		t.Fatalf("denied snapshot = %+v", denied)
	}
	if !strings.Contains(strings.Join(denied.Notes, "\n"), "plan paused") {
		t.Fatalf("denial reason missing: %q", denied.Notes)
	}
}

func TestParseStepPlanQuotaEmptyBuckets(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, allowed := range []bool{true, false} {
		s, err := ParseStepPlanQuota([]byte(stepPlanUsageBody(now.UnixMilli(), allowed, `[]`)), now)
		if err != nil {
			t.Fatal(err)
		}
		if s.RemainingPct != -1 || len(s.Windows) != 0 || s.Allowed == nil || *s.Allowed != allowed {
			t.Fatalf("allowed=%v snapshot=%+v", allowed, s)
		}
	}
}

func TestParseStepPlanQuotaResetAndExpirySemantics(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reset := now.Add(24 * time.Hour).UnixMilli()
	expires := now.Add(time.Hour).UnixMilli()
	one := fmt.Sprintf(`[{"type":"subscription","total":"100","remaining":"50","resets_at_ms":%d,"expires_at_ms":%d}]`, reset, expires)
	s, err := ParseStepPlanQuota([]byte(stepPlanUsageBody(now.UnixMilli(), true, one)), now)
	if err != nil {
		t.Fatal(err)
	}
	w := s.Windows[0]
	if !w.ResetsAt.Equal(time.UnixMilli(reset).UTC()) || w.ResetsAt.Equal(time.UnixMilli(expires).UTC()) || w.Duration != 30*24*time.Hour {
		t.Fatalf("single subscription reset/duration = %+v", w)
	}

	twoSame := fmt.Sprintf(`[{"type":"subscription","total":"100","remaining":"50","resets_at_ms":%d},{"type":"topup","total":"100","remaining":"50","resets_at_ms":%d}]`, reset, reset)
	s, err = ParseStepPlanQuota([]byte(stepPlanUsageBody(now.UnixMilli(), true, twoSame)), now)
	if err != nil {
		t.Fatal(err)
	}
	if s.Windows[0].ResetsAt.IsZero() || s.Windows[0].Duration != 0 {
		t.Fatalf("multi-bucket reset must not invent pace: %+v", s.Windows[0])
	}

	twoDifferent := fmt.Sprintf(`[{"type":"subscription","total":"100","remaining":"50","resets_at_ms":%d},{"type":"topup","total":"100","remaining":"50","resets_at_ms":%d}]`, reset, reset+1000)
	s, err = ParseStepPlanQuota([]byte(stepPlanUsageBody(now.UnixMilli(), true, twoDifferent)), now)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Windows[0].ResetsAt.IsZero() {
		t.Fatalf("different bucket resets must not aggregate: %+v", s.Windows[0])
	}
}

func TestParseStepPlanQuotaRejectsInvalidMeasurements(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	validBucket := `[{"type":"subscription","total":"100","remaining":"50"}]`
	huge := strings.Repeat("9", 400)
	underflowTotal := "1" + strings.Repeat("0", 400)
	cases := map[string]string{
		"not json":             `{`,
		"unknown schema":       strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, validBucket), `"schema_version":1`, `"schema_version":2`, 1),
		"unknown quota state":  strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, validBucket), `"state":"known","allowed"`, `"state":"unknown","allowed"`, 1),
		"missing allowed":      strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, validBucket), `"allowed":true,`, ``, 1),
		"missing observed":     strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, validBucket), fmt.Sprintf(`"observed_at_ms":%d`, now.UnixMilli()), `"observed_at_ms":0`, 1),
		"future observed":      stepPlanUsageBody(now.Add(2*time.Minute).UnixMilli(), true, validBucket),
		"fractional credit":    `[{"type":"subscription","total":"100.5","remaining":"50"}]`,
		"negative credit":      `[{"type":"subscription","total":"100","remaining":"-1"}]`,
		"remaining over total": `[{"type":"subscription","total":"100","remaining":"101"}]`,
		"nonpositive total":    `[{"type":"subscription","total":"0","remaining":"0"}]`,
		"overflow":             fmt.Sprintf(`[{"type":"subscription","total":"%s","remaining":"%s"}]`, huge, huge),
		"ratio underflow":      fmt.Sprintf(`[{"type":"subscription","total":"%s","remaining":"1"}]`, underflowTotal),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if name == "fractional credit" || name == "negative credit" || name == "remaining over total" || name == "nonpositive total" || name == "overflow" || name == "ratio underflow" {
				body = stepPlanUsageBody(now.UnixMilli(), true, body)
			}
			if s, err := ParseStepPlanQuota([]byte(body), now); err == nil || s != nil {
				t.Fatalf("snapshot=%+v err=%v, want nil snapshot and explicit error", s, err)
			}
		})
	}
}

// stepPlanBucket builds one credit_buckets element. kind goes through %q, so
// a newline or any other byte reaches the parser exactly as escaped JSON.
func stepPlanBucket(kind, total, remaining, extra string) string {
	return fmt.Sprintf(`{"type":%q,"total":%q,"remaining":%q%s}`, kind, total, remaining, extra)
}

// Notes are the display surface of the per-bucket truth (CLI `usage`, Web UI,
// /api/status). Whatever the upstream puts into a bucket type, they must stay
// single-line and bounded: at most 8 bucket lines followed by one omission
// count, with the console supplement always last. The aggregate stays exact
// across every bucket, listed or omitted.
func TestParseStepPlanQuotaNotesAreBoundedAndSingleLine(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	expires := now.Add(48 * time.Hour).UnixMilli()
	longKind := "topup\n" + strings.Repeat("x", 80)
	buckets := []string{
		stepPlanBucket("subscription", "100", "40", ""),
		stepPlanBucket("", "10", "5", ""),
		stepPlanBucket(longKind, "10", "5", fmt.Sprintf(`,"expires_at_ms":%d`, expires)),
	}
	for i := 0; i < 6; i++ {
		buckets = append(buckets, stepPlanBucket("topup", "10", "5", ""))
	}
	body := stepPlanUsageBody(now.UnixMilli(), true, "["+strings.Join(buckets, ",")+"]")
	s, err := ParseStepPlanQuota([]byte(body), now)
	if err != nil {
		t.Fatalf("ParseStepPlanQuota: %v", err)
	}
	wantNotes := []string{
		"Subscription expires at 2026-01-31T16:00:00Z",
		"Credit bucket subscription: 40 / 100 remaining",
		"Credit bucket unknown: 5 / 10 remaining",
		// display.Truncate: newline run collapsed, 40-byte cap + ellipsis.
		"Credit bucket topup " + strings.Repeat("x", 34) + "...: 5 / 10 remaining; expires at 2026-01-03T00:00:00Z",
		// Buckets 4-8 fill the 8-line budget; the 9th is only counted.
		"Credit bucket topup: 5 / 10 remaining",
		"Credit bucket topup: 5 / 10 remaining",
		"Credit bucket topup: 5 / 10 remaining",
		"Credit bucket topup: 5 / 10 remaining",
		"Credit bucket topup: 5 / 10 remaining",
		"1 additional Credit buckets omitted",
		"Usage & subscription: " + stepPlanConsoleURL,
	}
	if !reflect.DeepEqual(s.Notes, wantNotes) {
		t.Fatalf("Notes = %q\nwant %q", s.Notes, wantNotes)
	}
	// 1×(100/40) + 8×(10/5): total 180, remaining 80, used 100.
	if math.Abs(s.RemainingPct-80.0/180.0) > 1e-12 || s.Windows[0].Total != 180 || s.Windows[0].Used != 100 {
		t.Fatalf("aggregate over nine buckets = %+v", s)
	}
}

// The eligibility and plan lines explain WHY calls may be refused without
// touching the Credit numbers: a denial shows its upstream reason (or a
// generic line when none is given), an unknown plan state is surfaced as
// metadata only, and both are capped and flattened like every other Note.
func TestParseStepPlanQuotaEligibilityAndPlanNotes(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const (
		subNote     = "Subscription expires at 2026-01-31T16:00:00Z"
		consoleNote = "Usage & subscription: " + stepPlanConsoleURL
		deniedNote  = "Call eligibility: upstream reports calls are not allowed"
	)
	plain := stepPlanUsageBody(now.UnixMilli(), true, `[]`)
	denied := stepPlanUsageBody(now.UnixMilli(), false, `[]`)
	withReason := func(body, reason string) string {
		return strings.Replace(body, `"reason":null`, `"reason":`+fmt.Sprintf("%q", reason), 1)
	}
	withPlanState := func(body, state string) string {
		return strings.Replace(body, `"plan":{"state":"known"`, `"plan":{"state":`+fmt.Sprintf("%q", state), 1)
	}
	withoutPlanState := strings.Replace(plain, `"plan":{"state":"known",`, `"plan":{`, 1)
	cases := map[string]struct {
		body string
		want []string
	}{
		"allowed without reason": {plain, []string{subNote, consoleNote}},
		"allowed with reason":    {withReason(plain, "soft limit ahead"), []string{subNote, "Call eligibility: soft limit ahead", consoleNote}},
		"denied without reason":  {denied, []string{subNote, deniedNote, consoleNote}},
		"denied with reason":     {withReason(denied, "plan paused"), []string{subNote, "Call eligibility: plan paused", consoleNote}},
		"denied blank reason":    {withReason(denied, "   "), []string{subNote, deniedNote, consoleNote}},
		"unknown plan state":     {withPlanState(denied, "inactive"), []string{"Plan state: inactive", subNote, deniedNote, consoleNote}},
		"absent plan state":      {withoutPlanState, []string{subNote, consoleNote}},
		"state and reason capped": {
			withReason(withPlanState(denied, strings.Repeat("s", 100)), strings.Repeat("r", 300)+"\ntail"),
			[]string{
				"Plan state: " + strings.Repeat("s", 80) + "...",
				subNote,
				"Call eligibility: " + strings.Repeat("r", 200) + "...",
				consoleNote,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s, err := ParseStepPlanQuota([]byte(tc.body), now)
			if err != nil {
				t.Fatalf("ParseStepPlanQuota: %v", err)
			}
			if !reflect.DeepEqual(s.Notes, tc.want) {
				t.Fatalf("Notes = %q\nwant %q", s.Notes, tc.want)
			}
			// Notes are joined line by line downstream: none may carry a
			// raw line break of its own.
			for _, note := range s.Notes {
				if strings.ContainsAny(note, "\r\n") {
					t.Errorf("Note is not single-line: %q", note)
				}
			}
		})
	}
}

// Every field the verdict, the clock or the reset logic depends on must be
// well-typed and sane, or the whole reading is rejected (nil snapshot + error):
// a body followed by more JSON, a mistyped allowed, a fractional observation
// time and non-positive reset/expiry stamps are all "no measurement", never a
// value the scheduler could act on.
func TestParseStepPlanQuotaRejectsMalformedFields(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	plain := stepPlanUsageBody(now.UnixMilli(), true, `[]`)
	oneBucket := stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"100","remaining":"50"}]`)
	cases := map[string]string{
		"trailing json":            plain + ` {}`,
		"trailing garbage":         plain + `x`,
		"json null body":           `null`,
		"allowed wrong type":       strings.Replace(plain, `"allowed":true`, `"allowed":"true"`, 1),
		"observed fractional":      strings.Replace(plain, fmt.Sprintf(`"observed_at_ms":%d`, now.UnixMilli()), `"observed_at_ms":1.5`, 1),
		"zero reset":               strings.Replace(oneBucket, `"remaining":"50"`, `"remaining":"50","resets_at_ms":0`, 1),
		"negative reset":           strings.Replace(oneBucket, `"remaining":"50"`, `"remaining":"50","resets_at_ms":-1`, 1),
		"zero bucket expiry":       strings.Replace(oneBucket, `"remaining":"50"`, `"remaining":"50","expires_at_ms":0`, 1),
		"zero subscription expiry": strings.Replace(plain, `"subscription":{"id":"sub","expires_at_ms":1769875200000}`, `"subscription":{"id":"sub","expires_at_ms":0}`, 1),
		"null credit":              strings.Replace(oneBucket, `"total":"100"`, `"total":null`, 1),
		"exponent credit":          strings.Replace(oneBucket, `"total":"100"`, `"total":"1e3"`, 1),
		"missing credit":           strings.Replace(oneBucket, `"type":"subscription","total":"100",`, `"type":"subscription",`, 1),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if s, err := ParseStepPlanQuota([]byte(body), now); err == nil || s != nil {
				t.Fatalf("snapshot=%+v err=%v, want nil snapshot and explicit error", s, err)
			}
		})
	}
}

// The 30-day nominal cycle belongs to the plan's own 月池 only: a lone bucket
// of another type (a 30d booster pack, or an untyped one) may report a reset
// time, but it must not borrow the subscription's pace cycle.
func TestParseStepPlanQuotaPaceOnlyForLoneSubscriptionBucket(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reset := now.Add(72 * time.Hour).UnixMilli()
	for _, kind := range []string{"subscription", "topup", ""} {
		buckets := `[` + stepPlanBucket(kind, "100", "50", fmt.Sprintf(`,"resets_at_ms":%d`, reset)) + `]`
		s, err := ParseStepPlanQuota([]byte(stepPlanUsageBody(now.UnixMilli(), true, buckets)), now)
		if err != nil {
			t.Fatalf("kind %q: ParseStepPlanQuota: %v", kind, err)
		}
		w := s.Windows[0]
		if !w.ResetsAt.Equal(time.UnixMilli(reset).UTC()) {
			t.Fatalf("kind %q: ResetsAt = %v, want the bucket's own reset", kind, w.ResetsAt)
		}
		want := time.Duration(0)
		if kind == "subscription" {
			want = 30 * 24 * time.Hour
		}
		if w.Duration != want {
			t.Fatalf("kind %q: Duration = %v, want %v", kind, w.Duration, want)
		}
	}
}
