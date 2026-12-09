# Step Plan Quota Query and Scheduling Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Query StepFun's official Step Plan usage endpoint for every bound account, preserve its real Credit/eligibility state, and use that state in existing scheduling, recovery, persistence, CLI, and `/api/status` paths.

**Architecture:** Add a Step Plan-owned HTTP/parser adapter that emits the existing `provider.QuotaSnapshot`. Add a generic nullable `Allowed` verdict to that snapshot and consume it in the single runtime availability/recovery functions; all existing pollers, failover, preview, persistence, and API projections remain the owners of their current responsibilities.

**Tech Stack:** Go 1.27.4, standard library `encoding/json`, `math/big`, `net/http`, `httptest`, existing model-proxy quota/display/runtime helpers. No new dependency.

## Global Constraints

- Official endpoint: `GET https://api.stepfun.com/step_plan/v1/usage`, Bearer auth, schema version `1`.
- `Allowed=nil` means “not reported”; existing providers and old state files must behave exactly as before.
- `Allowed=false` is a successful measurement, not a sync error; HTTP/shape/time/Credit failures keep last-known-good.
- Aggregate all Credit buckets before marking the ultimate window; never invent a reset from `expires_at_ms` or parse undocumented `quota.windows` elements.
- Every request keeps the existing single `RuntimeSnapshot`; no new background job, config field, Web endpoint, or Step Plan-specific scheduling branch.
- Pin/force-provider, freeze, circuit, concurrency, and other providers' behavior remain unchanged.
- Tests use `httptest`, temp HOME/files, and fake keys only. Never access real credentials or upstreams and never print secrets.
- Preserve the existing `config.yaml` modification; this task does not edit `config.yaml`.
- Do not commit, push, reset, clean, deploy, or restart `serve`; the user did not request those actions.
- Follow `docs/engineering/testing.md`: focused tests during tasks, one full verification round at delivery.

## File Structure

- Create `internal/provider/step_plan_quota.go`: Step Plan usage URL, HTTP query, official response parser, Credit aggregation.
- Create `internal/provider/step_plan_quota_test.go`: official fixture, parser boundaries, Credit arithmetic, reset/expiry semantics.
- Modify `internal/provider/provider.go`: nullable `QuotaSnapshot.Allowed` contract.
- Modify `internal/provider/step_plan.go`: remove console-only `Quota`, retain provider registration/protocol behavior; update comments.
- Modify `internal/provider/step_plan_test.go`: HTTP/auth/account-isolation and CLI usage behavior.
- Modify `internal/provider/usage_display.go`: Step Plan real quota output with failure fallback.
- Create `internal/runtime/manager_allowed_test.go`: explicit denial scheduling, preview, cooldown, recovery, stale behavior.
- Modify `internal/runtime/manager_schedule.go`: one availability/recovery-bound implementation for zero budget or explicit denial.
- Modify `internal/runtime/manager_quota.go`: recovery gate and detached `Allowed` copy.
- Modify `internal/runtime/manager_snapshot_test.go`: pointer deep-copy regression.
- Modify `internal/runtime/quota_tracker.go` and `internal/runtime/quota_tracker_test.go`: nullable persistence round-trip and legacy nil restore.
- Modify `internal/app/proxy_snapshot.go` and `internal/app/quota_test.go`: production FullSnapshot persistence mapping.
- Modify `internal/admin/read_test.go`: `/api/status` quota serialization evidence; no admin production change is needed.
- Modify `docs/backend-contracts.md`, `docs/architecture/runtime-state.md`, `docs/architecture/routing-and-failure.md`, `docs/web-api.md`, `README.md`, `CLI.md`, `internal/config/default_template.go`: synchronized authoritative contracts and examples.

---

### Task 1: Step Plan Usage Parser and HTTP Query

**Files:**
- Create: `internal/provider/step_plan_quota.go`
- Create: `internal/provider/step_plan_quota_test.go`
- Modify: `internal/provider/provider.go:43-69`
- Modify: `internal/provider/step_plan.go:8-105`
- Modify: `internal/provider/step_plan_test.go:1-127`

**Interfaces:**
- Consumes: existing `usageGet`, `quotaFormatSnapshot`, `AuthHeaders`, `Config.UsageURL`, `Config.OpenAIBaseURL`, `Config.Headers`, `Config.ProxyURL`.
- Produces: `ParseStepPlanQuota(body []byte, now time.Time) (*QuotaSnapshot, error)`, `(*StepPlanProvider).usageURL() string`, real `(*StepPlanProvider).Quota()`, and `QuotaSnapshot.Allowed *bool` for Tasks 2–4.

- [ ] **Step 1: Write failing parser tests**

Create `internal/provider/step_plan_quota_test.go` with deterministic time and exact window assertions:

```go
package provider

import (
	"fmt"
	"math"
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
	s, err := ParseStepPlanQuota(body, now)
	if err != nil {
		t.Fatalf("ParseStepPlanQuota: %v", err)
	}
	if s.Billing != BillingPlan || s.Account != "123456789012345678" || s.Plan != "Token-Plus-月付-官方原价" {
		t.Fatalf("identity/billing = %+v", s)
	}
	if !s.AsOf.Equal(now) || s.Allowed == nil || !*s.Allowed || s.Err != "" {
		t.Fatalf("time/allowed/error = %+v", s)
	}
	if len(s.Windows) != 1 {
		t.Fatalf("windows = %+v, want one aggregate", s.Windows)
	}
	w := s.Windows[0]
	if !w.Ultimate || w.Short || w.Kind != "money" || w.Duration != 0 || !w.ResetsAt.IsZero() {
		t.Fatalf("window markers/reset = %+v", w)
	}
	if math.Abs(s.RemainingPct-0.614375) > 1e-12 || math.Abs(w.RemainingPct-s.RemainingPct) > 1e-12 {
		t.Fatalf("remaining ratio snapshot=%v window=%v", s.RemainingPct, w.RemainingPct)
	}
	if w.Total != 1600000000 || w.Used != 617000000 {
		t.Fatalf("Credit amounts = %+v", w)
	}
	joined := strings.Join(s.Notes, "\n")
	for _, want := range []string{"2026-02-01T00:00:00Z", stepPlanConsoleURL} {
		if !strings.Contains(joined, want) {
			t.Errorf("Notes missing %q: %s", want, joined)
		}
	}
}

func TestParseStepPlanQuotaAggregatesBucketsAndKeepsDeniedCreditTruthful(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	buckets := `[{"type":"subscription","total":"100","remaining":"0","resets_at_ms":null,"expires_at_ms":null},{"type":"topup","total":"100","remaining":"50","resets_at_ms":null,"expires_at_ms":null}]`
	s, err := ParseStepPlanQuota(stepPlanUsageBody(now.UnixMilli(), true, buckets), now)
	if err != nil {
		t.Fatal(err)
	}
	if s.RemainingPct != 0.25 || len(s.Windows) != 1 || s.Windows[0].RemainingPct != 0.25 {
		t.Fatalf("aggregate = %+v", s)
	}
	zeroBody := strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, buckets), `"remaining":"50"`, `"remaining":"0"`, 1)
	zero, err := ParseStepPlanQuota(zeroBody, now)
	if err != nil {
		t.Fatal(err)
	}
	if zero.RemainingPct != 0 || len(zero.Windows) != 1 || zero.Windows[0].RemainingPct != 0 {
		t.Fatalf("all-empty aggregate = %+v", zero)
	}

	deniedBody := strings.Replace(stepPlanUsageBody(now.UnixMilli(), false, buckets), `"reason":null`, `"reason":"plan paused"`, 1)
	deniedBody = strings.Replace(deniedBody, `"plan":{"state":"known"`, `"plan":{"state":"inactive"`, 1)
	denied, err := ParseStepPlanQuota(deniedBody, now)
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
		s, err := ParseStepPlanQuota(stepPlanUsageBody(now.UnixMilli(), allowed, `[]`), now)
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
	s, err := ParseStepPlanQuota(stepPlanUsageBody(now.UnixMilli(), true, one), now)
	if err != nil {
		t.Fatal(err)
	}
	w := s.Windows[0]
	if !w.ResetsAt.Equal(time.UnixMilli(reset).UTC()) || w.ResetsAt.Equal(time.UnixMilli(expires).UTC()) || w.Duration != 30*24*time.Hour {
		t.Fatalf("single subscription reset/duration = %+v", w)
	}

	twoSame := fmt.Sprintf(`[{"type":"subscription","total":"100","remaining":"50","resets_at_ms":%d},{"type":"topup","total":"100","remaining":"50","resets_at_ms":%d}]`, reset, reset)
	s, err = ParseStepPlanQuota(stepPlanUsageBody(now.UnixMilli(), true, twoSame), now)
	if err != nil {
		t.Fatal(err)
	}
	if s.Windows[0].ResetsAt.IsZero() || s.Windows[0].Duration != 0 {
		t.Fatalf("multi-bucket reset must not invent pace: %+v", s.Windows[0])
	}

	twoDifferent := fmt.Sprintf(`[{"type":"subscription","total":"100","remaining":"50","resets_at_ms":%d},{"type":"topup","total":"100","remaining":"50","resets_at_ms":%d}]`, reset, reset+1000)
	s, err = ParseStepPlanQuota(stepPlanUsageBody(now.UnixMilli(), true, twoDifferent), now)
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
		"not json":          `{`,
		"unknown schema":    strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, validBucket), `"schema_version":1`, `"schema_version":2`, 1),
		"unknown quota state": strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, validBucket), `"state":"known","allowed"`, `"state":"unknown","allowed"`, 1),
		"missing allowed":   strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, validBucket), `"allowed":true,`, ``, 1),
		"missing observed":  strings.Replace(stepPlanUsageBody(now.UnixMilli(), true, validBucket), `"observed_at_ms":1767196800000`, `"observed_at_ms":0`, 1),
		"future observed":   stepPlanUsageBody(now.Add(2*time.Minute).UnixMilli(), true, validBucket),
		"fractional credit": `[{"type":"subscription","total":"100.5","remaining":"50"}]`,
		"negative credit":   `[{"type":"subscription","total":"100","remaining":"-1"}]`,
		"remaining over total": `[{"type":"subscription","total":"100","remaining":"101"}]`,
		"nonpositive total": `[{"type":"subscription","total":"0","remaining":"0"}]`,
		"overflow":          fmt.Sprintf(`[{"type":"subscription","total":"%s","remaining":"%s"}]`, huge, huge),
		"ratio underflow":   fmt.Sprintf(`[{"type":"subscription","total":"%s","remaining":"1"}]`, underflowTotal),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if name == "fractional credit" || name == "negative credit" || name == "remaining over total" || name == "nonpositive total" || name == "overflow" || name == "ratio underflow" {
				body = stepPlanUsageBody(now.UnixMilli(), true, body)
			}
			if s, err := ParseStepPlanQuota(body, now); err == nil || s != nil {
				t.Fatalf("snapshot=%+v err=%v, want nil snapshot and explicit error", s, err)
			}
		})
	}
}
```

- [ ] **Step 2: Run parser tests and confirm the new API is absent**

Run: `go test ./internal/provider -run '^TestParseStepPlanQuota' -count=1`

Expected: compile FAIL, including `undefined: ParseStepPlanQuota` and the not-yet-defined `Allowed` field.

- [ ] **Step 3: Add the nullable snapshot verdict and complete parser**

Add to `provider.QuotaSnapshot` after `RemainingPct`:

```go
	// Allowed is the upstream's explicit call-eligibility verdict.
	// nil means not reported; false is a measured denial; true does not
	// override an exhausted window.
	Allowed *bool
```

Create `internal/provider/step_plan_quota.go`:

```go
package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"strings"
	"time"

	"model-proxy/internal/display"
)

const stepPlanObservedClockSkew = time.Minute

type stepPlanUsageResponse struct {
	SchemaVersion int   `json:"schema_version"`
	ObservedAtMS  int64 `json:"observed_at_ms"`
	Account       struct {
		ID string `json:"id"`
	} `json:"account"`
	Plan struct {
		State        string `json:"state"`
		Name         string `json:"name"`
		Subscription *struct {
			ExpiresAtMS *int64 `json:"expires_at_ms"`
		} `json:"subscription"`
	} `json:"plan"`
	Quota struct {
		State         string                `json:"state"`
		Allowed       *bool                 `json:"allowed"`
		Reason        *string               `json:"reason"`
		Windows       []json.RawMessage     `json:"windows"`
		CreditBuckets []stepPlanCreditBucket `json:"credit_buckets"`
	} `json:"quota"`
}

type stepPlanCreditBucket struct {
	Type        string      `json:"type"`
	Total       json.Number `json:"total"`
	Remaining   json.Number `json:"remaining"`
	ResetsAtMS  *int64      `json:"resets_at_ms"`
	ExpiresAtMS *int64      `json:"expires_at_ms"`
}

type stepPlanParsedBucket struct {
	kind             string
	total, remaining *big.Int
	expires          time.Time
}

func ParseStepPlanQuota(body []byte, now time.Time) (*QuotaSnapshot, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var u stepPlanUsageResponse
	if err := dec.Decode(&u); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("response contains trailing JSON")
	}
	if u.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported schema_version %d", u.SchemaVersion)
	}
	if u.Quota.State != "known" {
		return nil, fmt.Errorf("quota.state %q is not a measurement", u.Quota.State)
	}
	if u.Quota.Allowed == nil {
		return nil, fmt.Errorf("quota.allowed is required")
	}
	if u.ObservedAtMS <= 0 {
		return nil, fmt.Errorf("observed_at_ms must be positive")
	}
	observed := time.UnixMilli(u.ObservedAtMS).UTC()
	if observed.After(now.Add(stepPlanObservedClockSkew)) {
		return nil, fmt.Errorf("observed_at_ms %s is in the future", observed.Format(time.RFC3339))
	}

	allowed := *u.Quota.Allowed
	s := &QuotaSnapshot{
		Billing:      BillingPlan,
		RemainingPct: -1,
		Account:      u.Account.ID,
		Plan:         u.Plan.Name,
		Allowed:      &allowed,
		AsOf:         observed,
	}
	if u.Plan.State != "" && u.Plan.State != "known" {
		s.Notes = append(s.Notes, "Plan state: "+display.Truncate(u.Plan.State, 80))
	}
	if u.Plan.Subscription != nil {
		expires, err := stepPlanTimestamp(u.Plan.Subscription.ExpiresAtMS)
		if err != nil {
			return nil, fmt.Errorf("subscription expiry: %w", err)
		}
		if !expires.IsZero() {
			s.Notes = append(s.Notes, "Subscription expires at "+expires.Format(time.RFC3339))
		}
	}
	if u.Quota.Reason != nil && strings.TrimSpace(*u.Quota.Reason) != "" {
		s.Notes = append(s.Notes, "Call eligibility: "+display.Truncate(*u.Quota.Reason, 200))
	} else if !allowed {
		s.Notes = append(s.Notes, "Call eligibility: upstream reports calls are not allowed")
	}
	if len(u.Quota.CreditBuckets) == 0 {
		s.Notes = append(s.Notes, "Usage & subscription: "+stepPlanConsoleURL)
		return s, nil
	}

	var totalSum, remainingSum big.Int
	parsed := make([]stepPlanParsedBucket, 0, len(u.Quota.CreditBuckets))
	var commonReset time.Time
	sameReset := true
	for i, bucket := range u.Quota.CreditBuckets {
		total, err := stepPlanCreditInteger(bucket.Total)
		if err != nil {
			return nil, fmt.Errorf("credit_buckets[%d].total: %w", i, err)
		}
		remaining, err := stepPlanCreditInteger(bucket.Remaining)
		if err != nil {
			return nil, fmt.Errorf("credit_buckets[%d].remaining: %w", i, err)
		}
		if total.Sign() <= 0 {
			return nil, fmt.Errorf("credit_buckets[%d].total must be positive", i)
		}
		if remaining.Sign() < 0 || remaining.Cmp(total) > 0 {
			return nil, fmt.Errorf("credit_buckets[%d].remaining must be within [0,total]", i)
		}
		reset, err := stepPlanTimestamp(bucket.ResetsAtMS)
		if err != nil {
			return nil, fmt.Errorf("credit_buckets[%d] reset: %w", i, err)
		}
		expires, err := stepPlanTimestamp(bucket.ExpiresAtMS)
		if err != nil {
			return nil, fmt.Errorf("credit_buckets[%d] expiry: %w", i, err)
		}
		if i == 0 {
			commonReset = reset
		} else if !reset.Equal(commonReset) {
			sameReset = false
		}
		totalSum.Add(&totalSum, total)
		remainingSum.Add(&remainingSum, remaining)
		parsed = append(parsed, stepPlanParsedBucket{kind: bucket.Type, total: total, remaining: remaining, expires: expires})
	}

	ratio, _ := new(big.Rat).SetFrac(&remainingSum, &totalSum).Float64()
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || (remainingSum.Sign() > 0 && ratio == 0) {
		return nil, fmt.Errorf("aggregate Credit remaining ratio is not representable")
	}
	total, err := stepPlanFiniteFloat(&totalSum)
	if err != nil {
		return nil, err
	}
	usedSum := new(big.Int).Sub(&totalSum, &remainingSum)
	used, err := stepPlanFiniteFloat(usedSum)
	if err != nil {
		return nil, err
	}
	window := QuotaWindow{
		Label: "Step Plan Credit", Kind: "money", Used: used, Total: total,
		RemainingPct: ratio, Ultimate: true,
	}
	if sameReset {
		window.ResetsAt = commonReset
	}
	if len(parsed) == 1 && parsed[0].kind == "subscription" && !commonReset.IsZero() {
		window.Duration = 30 * 24 * time.Hour
	}
	s.RemainingPct = ratio
	s.Windows = []QuotaWindow{window}

	const maxBucketNotes = 8
	for i, bucket := range parsed {
		if i == maxBucketNotes {
			s.Notes = append(s.Notes, fmt.Sprintf("%d additional Credit buckets omitted", len(parsed)-i))
			break
		}
		kind := display.Truncate(bucket.kind, 40)
		if kind == "" {
			kind = "unknown"
		}
		note := fmt.Sprintf("Credit bucket %s: %s / %s remaining", kind, bucket.remaining.String(), bucket.total.String())
		if !bucket.expires.IsZero() {
			note += "; expires at " + bucket.expires.Format(time.RFC3339)
		}
		s.Notes = append(s.Notes, note)
	}
	s.Notes = append(s.Notes, "Usage & subscription: "+stepPlanConsoleURL)
	return s, nil
}

func stepPlanCreditInteger(number json.Number) (*big.Int, error) {
	text := number.String()
	value, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return nil, fmt.Errorf("%q is not a decimal integer", display.Truncate(text, 64))
	}
	return value, nil
}

func stepPlanFiniteFloat(value *big.Int) (float64, error) {
	converted, _ := new(big.Float).SetInt(value).Float64()
	if math.IsInf(converted, 0) || math.IsNaN(converted) {
		return 0, fmt.Errorf("Credit amount is not representable as float64")
	}
	return converted, nil
}

func stepPlanTimestamp(ms *int64) (time.Time, error) {
	if ms == nil {
		return time.Time{}, nil
	}
	if *ms <= 0 {
		return time.Time{}, fmt.Errorf("timestamp %d must be positive", *ms)
	}
	return time.UnixMilli(*ms).UTC(), nil
}
```

- [ ] **Step 4: Run parser tests**

Run: `gofmt -w internal/provider/provider.go internal/provider/step_plan_quota.go internal/provider/step_plan_quota_test.go && go test ./internal/provider -run '^TestParseStepPlanQuota' -count=1`

Expected: PASS. The tests pin Ultimate/Short, Duration, ResetsAt, and the exact RemainingPct source.

- [ ] **Step 5: Replace the console-only test with failing HTTP/auth/isolation tests**

In `internal/provider/step_plan_test.go`, replace `TestStepPlan_Quota_BillingUnknownWithConsoleURL` and add:

```go
func TestStepPlan_Quota_FetchesOfficialUsage(t *testing.T) {
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/step_plan/v1/usage" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-step-testkey1234567890" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q", got)
		}
		_, _ = w.Write([]byte(stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"1600000000","remaining":"983000000","resets_at_ms":null,"expires_at_ms":1769875200000}]`)))
	}))
	defer srv.Close()
	p := newStepPlanForTest(t, &Config{OpenAIBaseURL: srv.URL + "/step_plan/v1"})
	s, err := p.Quota()
	if err != nil || s.Err != "" || s.Billing != BillingPlan || s.RemainingPct != 0.614375 {
		t.Fatalf("Quota = %+v, err=%v", s, err)
	}
	if !strings.Contains(strings.Join(s.Notes, "\n"), stepPlanConsoleURL) {
		t.Fatalf("console supplement missing: %q", s.Notes)
	}
}

func TestStepPlan_Quota_HTTPFailuresAreSyncErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"message":"rejected"}}`))
			}))
			defer srv.Close()
			p := newStepPlanForTest(t, &Config{UsageURL: srv.URL})
			s, err := p.Quota()
			if err != nil || s.Billing != BillingUnknown || !strings.Contains(s.Err, fmt.Sprintf("HTTP %d", status)) {
				t.Fatalf("Quota = %+v, err=%v", s, err)
			}
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				if !strings.Contains(s.Err, "check API key") {
					t.Fatalf("auth hint missing: %q", s.Err)
				}
			}
		})
	}
}

func TestStepPlan_Quota_BoundKeyIsolation(t *testing.T) {
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remaining := "25"
		if r.Header.Get("Authorization") == "Bearer BOUND-B" {
			remaining = "75"
		}
		body := stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"100","remaining":"`+remaining+`"}]`)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		key  string
		want float64
	}{{"BOUND-A", 0.25}, {"BOUND-B", 0.75}} {
		p := newStepPlanForTest(t, &Config{BoundAPIKey: tc.key, OpenAIBaseURL: srv.URL})
		s, err := p.Quota()
		if err != nil || s.RemainingPct != tc.want {
			t.Fatalf("key %s: snapshot=%+v err=%v", tc.key, s, err)
		}
	}
}
```

Add `fmt` and `time` to the test imports.

- [ ] **Step 6: Run HTTP tests against the old Quota and confirm failure**

Run: `go test ./internal/provider -run '^TestStepPlan_Quota_' -count=1`

Expected: FAIL because the old implementation never calls the test server and returns `BillingUnknown`.

- [ ] **Step 7: Wire the real query and remove console-only claims**

Delete the old `Quota` method and `time` import from `step_plan.go`. Update its type comments to say the official `/usage` endpoint supplies Credit/eligibility while 402/subscription errors remain reactive safeguards. Keep `stepPlanConsoleURL` as a supplemental link.

Append to `step_plan_quota.go` (adding `net/http` to imports):

```go
func (p *StepPlanProvider) usageURL() string {
	if p.cfg.UsageURL != "" {
		return p.cfg.UsageURL
	}
	if p.cfg.OpenAIBaseURL == "" {
		return ""
	}
	return strings.TrimRight(p.cfg.OpenAIBaseURL, "/") + "/usage"
}

func (p *StepPlanProvider) Quota() (*QuotaSnapshot, error) {
	url := p.usageURL()
	if url == "" {
		return &QuotaSnapshot{Billing: BillingUnknown, Err: "openai_base_url not set"}, nil
	}
	headers := map[string]string{"Accept": "application/json"}
	for k, v := range p.cfg.Headers {
		headers[k] = v
	}
	body, fail, ok := usageGet(url, p.cfg.ProxyURL, p.AuthHeaders, headers, func(code int) string {
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			return fmt.Sprintf("HTTP %d — check API key", code)
		}
		return fmt.Sprintf("HTTP %d", code)
	})
	if !ok {
		return fail, nil
	}
	s, err := ParseStepPlanQuota(body, time.Now())
	if err != nil {
		return quotaFormatSnapshot("not step-plan usage format: "+err.Error(), body), nil
	}
	return s, nil
}
```

- [ ] **Step 8: Run the complete provider checkpoint**

Run: `gofmt -w internal/provider/step_plan.go internal/provider/step_plan_quota.go internal/provider/step_plan_test.go && go test ./internal/provider -count=1`

Expected: PASS, including every pre-existing provider test. Review the diff; do not commit.

---

### Task 2: Explicit Eligibility in Scheduling and Recovery

**Files:**
- Create: `internal/runtime/manager_allowed_test.go`
- Modify: `internal/runtime/manager_schedule.go:608-650`
- Modify: `internal/runtime/manager_quota.go:53-75,180-190`
- Modify: `internal/runtime/manager_snapshot_test.go`
- Modify: `internal/runtime/quota_recovery_test.go`

**Interfaces:**
- Consumes: `QuotaSnapshot.Allowed *bool` from Task 1.
- Produces: unified explicit-denial behavior for DecideOrder, PreviewOrder, CooldownState, HasRecoveredUntried, and QuotaRecoveredClearCooldown.

- [ ] **Step 1: Write failing scheduling, cooldown, recovery, and deep-copy tests**

Create `internal/runtime/manager_allowed_test.go`:

```go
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
		Targets: []Target{{Provider: "fresh", Priority: 1}, {Provider: "denied", Priority: 1}},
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
```

Add to `TestDashboardPreviewMatchesNonCommittingDecisionAndIsFullyDetached`:

```go
	allowed := true
	quota.Allowed = &allowed
```

After mutating the other detached fields, add:

```go
	*snapshot.Quotas["pool#a"].Allowed = false
```

Extend the final detached assertion with:

```go
	if again.Quotas["pool#a"].Allowed == nil || !*again.Quotas["pool#a"].Allowed {
		t.Fatal("dashboard Allowed pointer aliases manager state")
	}
```

In `TestQuotaRecoveredClearCooldownSparesFrozenAndCircuit`, set an explicit true verdict on the recovered snapshot; keep the existing frozen/circuit assertions unchanged:

```go
	recovered := recoveredSnapshot(now, 1)
	allowed := true
	recovered.Allowed = &allowed
	m.SetQuota("zhipu", recovered, 0)
```

Replace the previous direct `m.SetQuota("zhipu", recoveredSnapshot(now, 1), 0)` line with that block.

- [ ] **Step 2: Run the new tests and confirm missing behavior**

Run: `go test ./internal/runtime -run 'ExplicitQuota|AllowedTrue|QuotaRecoveryRequiresExplicitAllowed|DashboardPreviewMatchesNonCommitting' -count=1`

Expected: compile PASS after Task 1, but FAIL: denied accounts remain schedulable, denial can clear cooldown, and the Allowed pointer aliases manager state.

- [ ] **Step 3: Implement one availability rule, recovery gate, and deep copy**

Replace `QuotaExhaustedUntil` in `manager_schedule.go` with:

```go
func QuotaExhaustedUntil(snapshot *provider.QuotaSnapshot, now time.Time, maxAge time.Duration) time.Time {
	if snapshot == nil || snapshot.Billing != provider.BillingPlan || snapshot.Err != "" {
		return time.Time{}
	}
	if now.Sub(snapshot.AsOf) > maxAge {
		return time.Time{}
	}
	exhausted := snapshot.Allowed != nil && !*snapshot.Allowed
	until := snapshot.AsOf.Add(maxAge)
	for i := range snapshot.Windows {
		window := &snapshot.Windows[i]
		if !window.Ultimate {
			continue
		}
		if window.RemainingPct == 0 {
			exhausted = true
		}
		if window.ResetsAt.After(now) && window.ResetsAt.Before(until) {
			until = window.ResetsAt
		}
	}
	if !exhausted {
		return time.Time{}
	}
	if until.Before(now) {
		until = now
	}
	return until
}
```

Update its comment and the `quotaExhausted` comment: fresh plan snapshots exclude either an exactly-zero ultimate or an explicit `Allowed=false`; stale/error/non-plan snapshots fail open.

Add to `quotaProvesBudgetAvailable` immediately after the freshness check:

```go
	if snapshot.Allowed != nil && !*snapshot.Allowed {
		return false
	}
```

Update the function comment to include an explicit denial as negative recovery evidence.

Add pointer detachment in `cloneQuota` after `out := *in`:

```go
	if in.Allowed != nil {
		allowed := *in.Allowed
		out.Allowed = &allowed
	}
```

- [ ] **Step 4: Run runtime tests**

Run: `gofmt -w internal/runtime/manager_schedule.go internal/runtime/manager_quota.go internal/runtime/manager_allowed_test.go internal/runtime/manager_snapshot_test.go internal/runtime/quota_recovery_test.go && go test ./internal/runtime -count=1`

Expected: PASS, including all existing nil-Allowed scheduling and recovery tests. Review the diff; do not commit.

---

### Task 3: Persistence, API Projection, and CLI Usage

**Files:**
- Modify: `internal/runtime/quota_tracker.go:700-711,739-745,826-829`
- Modify: `internal/runtime/quota_tracker_test.go`
- Modify: `internal/app/proxy_snapshot.go:296-307`
- Modify: `internal/app/quota_test.go:207-263`
- Modify: `internal/admin/read_test.go:28-71`
- Modify: `internal/provider/usage_display.go:403-410`
- Modify: `internal/provider/step_plan_test.go`

**Interfaces:**
- Consumes: Task 1 parser/HTTP and Task 2 detached snapshots.
- Produces: durable `allowed,omitempty`, PascalCase `/api/status.quota[name].Allowed`, and real `usage step-plan` output.

- [ ] **Step 1: Write failing standalone and daemon persistence tests**

Add to `internal/runtime/quota_tracker_test.go`:

```go
func TestPersistLoadRoundTripsAllowedAndLegacyNil(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"step-plan": {}}}
	path := filepath.Join(t.TempDir(), "q.json")
	newTracker := func() *QuotaTracker {
		return NewQuotaTracker(path, func() *configdomain.Config { return cfg },
			func() map[string]provider.Provider { return map[string]provider.Provider{"step-plan": planQuota(0.5)} }, newTestManager(0))
	}
	tr := newTracker()
	allowed := false
	tr.SetSnapshot("step-plan", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, RemainingPct: 0.5, Allowed: &allowed, AsOf: time.Now(),
	})
	if err := tr.Persist(); err != nil {
		t.Fatal(err)
	}
	fresh := newTracker()
	fresh.Load()
	got := fresh.Snapshot("step-plan")
	if got == nil || got.Allowed == nil || *got.Allowed {
		t.Fatalf("restored Allowed = %+v", got)
	}

	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	legacy := `{"providers":{"step-plan":{"billing":1,"remaining_pct":0.5,"windows":[],"as_of":"2026-12-09T00:00:00Z"}}}`
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyTracker := NewQuotaTracker(legacyPath, func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider { return map[string]provider.Provider{"step-plan": planQuota(0.5)} }, newTestManager(0))
	legacyTracker.Load()
	if got := legacyTracker.Snapshot("step-plan"); got == nil || got.Allowed != nil {
		t.Fatalf("legacy Allowed must restore as nil: %+v", got)
	}
}
```

Add `TestQuotaPersist_DaemonAllowedRoundTrip` to `internal/app/quota_test.go` using the real Proxy FullSnapshot branch:

```go
func TestQuotaPersist_DaemonAllowedRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"step-plan": {OpenAIBaseURL: "http://x", Provider: testProviderID}},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	statePath := filepath.Join(t.TempDir(), "quota_state.json")
	p1 := newTestProxyAt(t, cfg, statePath)
	allowed := false
	p1.quota.SetSnapshot("step-plan", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, RemainingPct: 0.5, Allowed: &allowed, AsOf: time.Now(),
	})
	if err := p1.quota.Persist(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk struct {
		Providers map[string]runtimestate.PersistedQuotaSnapshot `json:"providers"`
	}
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	persisted := onDisk.Providers["step-plan"]
	if persisted.Allowed == nil || *persisted.Allowed {
		t.Fatalf("daemon persisted Allowed = %+v", persisted.Allowed)
	}
	p2 := newTestProxyAt(t, cfg, statePath)
	restored := p2.quota.Snapshot("step-plan")
	if restored == nil || restored.Allowed == nil || *restored.Allowed {
		t.Fatalf("daemon restored Allowed = %+v", restored)
	}
}
```

- [ ] **Step 2: Run persistence tests before wiring**

Run: `go test ./internal/runtime ./internal/app -run 'AllowedAndLegacyNil|DaemonAllowedRoundTrip' -count=1`

Expected: compile FAIL because `PersistedQuotaSnapshot.Allowed` is not defined.

- [ ] **Step 3: Add all persistence mappings**

Add to `runtime.PersistedQuotaSnapshot`:

```go
	Allowed *bool `json:"allowed,omitempty"`
```

Add `Allowed: v.Allowed` alongside `Billing`/`RemainingPct` in all three mappings:

- tracker fallback `Persist`: add the field to the `out[k]` literal;
- tracker `Load`: add the field to the `quota[k]` literal;
- app `snapshotPersistedState`: add the field to the `providers[k]` literal.

Use this exact field list shape in each:

```go
		Billing: v.Billing, RemainingPct: v.RemainingPct, Allowed: v.Allowed,
		Windows: v.Windows, Notes: v.Notes, AsOf: v.AsOf, Err: v.Err,
```

Change the Notes comment: console URLs remain for mimo/qwen-plan; Step Plan now persists official usage Notes and eligibility rather than being described as console-only.

- [ ] **Step 4: Run persistence tests**

Run: `gofmt -w internal/runtime/quota_tracker.go internal/runtime/quota_tracker_test.go internal/app/proxy_snapshot.go internal/app/quota_test.go && go test ./internal/runtime ./internal/app -run 'AllowedAndLegacyNil|DaemonAllowedRoundTrip|DaemonNotesRoundTrip' -count=1`

Expected: PASS; both tracker branches and legacy missing-field nil semantics are covered.

- [ ] **Step 5: Add API serialization evidence and a failing CLI behavior test**

In `internal/admin/read_test.go`'s `TestDashboardProjection`, initialize the quota fixture and assert the serialized field:

```go
	allowed := false
	state.Runtime.Quotas["up"].Allowed = &allowed
```

Place this after `state` is constructed and before the existing service construction. After `dashboard := service.Dashboard(now)`, add:

```go
	encodedQuota, err := json.Marshal(dashboard.Quota["up"])
	if err != nil {
		t.Fatal(err)
	}
	var quotaFields map[string]any
	if err := json.Unmarshal(encodedQuota, &quotaFields); err != nil {
		t.Fatal(err)
	}
	if value, present := quotaFields["Allowed"]; !present || value != false {
		t.Fatalf("/api/status quota Allowed = %v, present=%v; JSON=%s", value, present, encodedQuota)
	}
```

Add `TestStepPlanUsage_SuccessAndFailureFallback` to `step_plan_test.go`:

```go
func TestStepPlanUsage_SuccessAndFailureFallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"1600000000","remaining":"983000000","resets_at_ms":null,"expires_at_ms":1769875200000}]`)))
	}))
	defer srv.Close()
	p := newStepPlanForTest(t, &Config{UsageURL: srv.URL, Models: []string{"step-5-preview"}})
	out := captureStdoutProvider(func() {
		if err := p.Usage(); err != nil {
			t.Fatalf("Usage: %v", err)
		}
	})
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	for _, want := range []string{"Token-Plus", "Step Plan Credit", "38.6% used", stepPlanConsoleURL} {
		if !strings.Contains(out, want) {
			t.Errorf("usage output missing %q:\n%s", want, out)
		}
	}

	failed := newStepPlanForTest(t, &Config{UsageURL: deadURL, Models: []string{"step-5-preview"}})
	fallback := captureStdoutProvider(func() {
		if err := failed.Usage(); err != nil {
			t.Fatalf("Usage fallback: %v", err)
		}
	})
	for _, want := range []string{"Usage:", stepPlanConsoleURL, "step-5-preview"} {
		if !strings.Contains(fallback, want) {
			t.Errorf("fallback output missing %q:\n%s", want, fallback)
		}
	}
}
```

- [ ] **Step 6: Run the CLI test against console-only display**

Run: `go test ./internal/provider -run '^TestStepPlanUsage_' -count=1`

Expected: FAIL because the old display never queries the server or prints the real plan/window.

- [ ] **Step 7: Implement Step Plan Usage display**

Replace `StepPlanProvider.Usage` in `usage_display.go`:

```go
func (p *StepPlanProvider) Usage() error {
	fmt.Printf("%s %s\n", display.Dim("Provider:  "), display.Bold(display.Blue(p.providerName)))
	s, err := p.Quota()
	if err != nil || s == nil || s.Err != "" || s.Billing != BillingPlan {
		why := "unavailable"
		if err != nil {
			why = err.Error()
		} else if s != nil && s.Err != "" {
			why = s.Err
		}
		fmt.Printf("%s %s\n", display.Dim("Usage:      "), display.Red("("+why+")"))
		fmt.Printf("%s %s\n", display.Dim("Details:    "), display.Cyan(stepPlanConsoleURL))
		listConfigModels(p.cfg.Models)
		return nil
	}
	if s.Plan != "" {
		fmt.Printf("%s %s\n", display.Dim("Plan:       "), display.Magenta(s.Plan))
	}
	DecorateExhaustionEta(p.providerName, s)
	printQuotaSnapshot(s)
	return nil
}
```

No admin production change: `admin.Dashboard` already serializes the detached `QuotaSnapshot`, including the new exported field.

- [ ] **Step 8: Run the combined behavior checkpoint**

Run: `gofmt -w internal/provider/usage_display.go internal/provider/step_plan_test.go internal/admin/read_test.go && go test ./internal/provider ./internal/runtime ./internal/app ./internal/admin -count=1`

Expected: PASS. Review the diff; do not commit.

---

### Task 4: Contract Documentation and Delivery Verification

**Files:**
- Modify: `docs/backend-contracts.md:97-108`
- Modify: `docs/architecture/runtime-state.md:7-25,96-109,150-154,424-432`
- Modify: `docs/architecture/routing-and-failure.md:181-189,223-230`
- Modify: `docs/web-api.md:40,53`
- Modify: `README.md:247`
- Modify: `CLI.md:384-387,506-507`
- Modify: `internal/config/default_template.go:224-231`

**Interfaces:**
- Consumes: all behavior from Tasks 1–3.
- Produces: accurate operator/provider/runtime/API contracts and reproducible verification results.

- [ ] **Step 1: Synchronize the StepFun backend contract**

In `docs/backend-contracts.md`:

- Document the official `GET /step_plan/v1/usage`, Bearer auth, schema 1, `observed_at_ms`, `quota.state=known`, nullable `Allowed` mapping, Credit string integers, reset-versus-expiry distinction, and documented 401 envelope.
- State that all buckets aggregate into one ultimate money window; undocumented `quota.windows` elements are not guessed.
- State that fresh `allowed=false` or aggregate zero removes the account through the common quota availability rule; `allowed=false` is not a sync error.
- Retain the 2026-10 historical 404/connect-RPC probe as dated history, explicitly superseded by the newly documented Bearer endpoint; remove the present-tense claims “无公开 Credit 用量接口” and “Quota() 返回 BillingUnknown”.
- Keep `/v1/accounts` explicitly identified as the separate pay-as-you-go balance.

Use this contract sentence verbatim for scheduling:

```text
2026-12-09 起，Quota() 查询官方 GET /step_plan/v1/usage；新鲜 quota.state=known 快照的 allowed=false 与聚合 Credit 余量=0 都经统一 quota availability 规则排除普通调度/failover，allowed=false 不篡改真实余量、不记同步错误；stale/error 快照继续 fail-open 到反应式 402/429 冷却。
```

- [ ] **Step 2: Synchronize runtime, routing, and Web/API contracts**

In `docs/architecture/runtime-state.md`:

- Add Step Plan `/step_plan/v1/usage` to the measured plan provider table.
- Define `Allowed=nil/false/true`, pointer deep-copy, persistence, stale fail-open, and positive-recovery rules.
- Change availability text from only “ultimate RemainingPct==0” to “ultimate==0 OR explicit Allowed=false”; no ultimate is required for explicit denial.
- Remove Step Plan from the list of providers whose `Quota()` never performs HTTP and can only obtain credential denials from forwarding.

In `docs/architecture/routing-and-failure.md`:

- Update the quota exhaustion matrix row and recovery explanation with the same OR rule.
- Keep pin/force-provider wording unchanged.
- Explain that `allowed=false` retains real Credit numbers and `quota.reason` instead of becoming a synthetic zero.

In `docs/web-api.md`:

- Document `quota[name].Allowed` as PascalCase nullable boolean: absent/null = unreported, false = explicit denial, true = explicit eligibility that does not override zero windows.
- Document reason/expiry Notes and `allowed` persistence.
- Remove the statement that Step Plan `Quota()` always succeeds without HTTP; forwarding-path credential denial remains an independent signal.

In `docs/web-api.md` `/api/accounts` text, keep the generic Refresh usage guarantee but no longer imply every provider is console-only.

- [ ] **Step 3: Synchronize operator examples and config template**

Replace `README.md:247` with:

```text
model-proxy usage step-plan        # 查询官方 Step Plan Credit/资格状态（失败时输出订阅页 URL + 列模型）
```

Update `CLI.md`:

- Login validation still uses `/models` by default; do not claim there is no public usage API. Explain that default login intentionally keeps `/models` validation while `Quota()` derives `/usage` from `openai_base_url`.
- The Step Plan `Usage` row now documents plan/account, aggregate Credit bar, per-bucket/expiry/reason Notes, console supplement, and failure fallback.
- Remove Step Plan from the “qwen-plan/step-plan 同模式 console-only” wording on the mimo row.

Replace the default template's outdated comment lines with:

```go
  # /v1/messages). Quota() derives /usage from openai_base_url for the official
  # Credit/eligibility query; no usage_url override is needed. /v1/accounts reads
  # the SEPARATE pay-as-you-go balance; 'login step-plan' still validates the key by
  # probing openai_base_url/models. stepaudio-* voice models use separate audio
```

Do not edit `config.yaml`.

- [ ] **Step 4: Run focused consistency checks**

Run:

```bash
rg -n "step-plan.*console-only|Step Plan Credit.*仅控制台|step-plan.*无公开|step-plan.*永远成功|step-plan.*零 HTTP" README.md CLI.md docs/backend-contracts.md docs/architecture docs/web-api.md docs/frontend.md internal/config internal/provider internal/runtime
```

Expected: no outdated present-tense contract. Dated historical descriptions and qwen-plan/mimo-only statements are allowed; inspect every hit instead of deleting history.

Run: `git diff --check`

Expected: no output.

- [ ] **Step 5: Run final formatting, tests, race, static, coverage, benchmark, and builds**

From the repository root, run each command and retain its actual result:

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
go test -race ./... -count=1
scripts/static.sh
scripts/cover.sh
go test ./... -run='^$' -bench=. -benchtime=1x
scripts/build.sh
scripts/build.sh linux/amd64
scripts/build.sh windows/amd64
```

Expected: `gofmt -l .` prints nothing; every other command exits 0. Coverage must meet the existing package floors. Benchmark smoke must contain no failing benchmark or non-200 fixture assertion. If a command fails, fix the cause and rerun the affected check plus any later check whose input changed; never claim success from an earlier run.

- [ ] **Step 6: Review final diff without committing**

Run:

```bash
git status --short
git diff --stat
git diff -- internal/provider internal/runtime internal/app internal/admin internal/config/default_template.go README.md CLI.md docs
```

Confirm:

- `config.yaml` still appears only with the user's pre-existing modification and is absent from this task's diff.
- No generated binary, credential, real response, `cov.out`, or `coverage.html` is staged or committed (nothing is staged at all).
- Every new behavior has a semantic regression test and every outdated contract touched by the feature is synchronized.
- Report tests honestly, including any pre-existing or unresolved failure. Stop without commit, push, deployment, or `serve` restart.
