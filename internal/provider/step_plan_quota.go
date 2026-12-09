package provider

// step_plan_quota.go holds Step Plan's usage query and parser: usageURL/Quota
// (the HTTP adapter over the shared usageGet pipeline) and ParseStepPlanQuota
// (the pure, clock-injected parser of the official /usage body).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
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
		State         string                 `json:"state"`
		Allowed       *bool                  `json:"allowed"`
		Reason        *string                `json:"reason"`
		Windows       []json.RawMessage      `json:"windows"`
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

// stepPlanParsedBucket is one validated Credit bucket: exact integer amounts
// plus the parsed expiry (zero when absent).
type stepPlanParsedBucket struct {
	kind             string
	total, remaining *big.Int
	expires          time.Time
}

// ParseStepPlanQuota turns the official Step Plan /usage body (schema_version
// 1) into a quota snapshot. `now` is the local clock the upstream observation
// time is checked against.
//
// A body that is not a measurement — unknown schema or quota.state, a missing
// allowed, an absent/future observed_at_ms, a Credit amount that is not a
// decimal integer within [0,total], or a magnitude that does not fit float64 —
// yields (nil, error): an invalid reading is a sync error, never a partial or
// guessed snapshot. quota.state "known" with allowed=false IS a measurement:
// it parses to a BillingPlan snapshot carrying Allowed=false beside the true
// Credit numbers, so a denial never masquerades as an exhausted budget (or the
// reverse).
//
// All credit_buckets aggregate into ONE ultimate "money" window
// (total = Σtotal, used = Σtotal − Σremaining); the ratio comes from those
// sums, not from used_percent. resets_at_ms becomes the window's ResetsAt only
// when every bucket reports the same non-zero reset; expires_at_ms is display
// metadata and never invents a reset. Only a lone `subscription` bucket with a
// reset gets the 30-day nominal Duration (pace); otherwise Duration is 0.
// quota.windows has no documented element shape and is not guessed into
// windows.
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
		return 0, fmt.Errorf("credit amount is not representable as float64")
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

// usageURL is the Step Plan usage endpoint: cfg.UsageURL when set (an
// explicit test/mirror override), else <openai_base_url>/usage — the default
// config yields the official https://api.stepfun.com/step_plan/v1/usage.
// Returns "" when neither is set (not configured → Quota reports a sync error
// without a request).
func (p *StepPlanProvider) usageURL() string {
	if p.cfg.UsageURL != "" {
		return p.cfg.UsageURL
	}
	if p.cfg.OpenAIBaseURL == "" {
		return ""
	}
	return strings.TrimRight(p.cfg.OpenAIBaseURL, "/") + "/usage"
}

// Quota GETs the official usage endpoint and parses the Step Plan usage body.
// On any failure (auth, HTTP, non-usage body) returns a BillingUnknown snapshot
// carrying the error (never a non-nil error) so the scheduler treats Step Plan
// as unmeasured rather than crashing the poll; the manager keeps its
// last-known-good snapshot. An explicit allowed=false is NOT a failure — it is
// a successful BillingPlan measurement carrying Allowed=false and the true
// Credit numbers (ParseStepPlanQuota).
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
