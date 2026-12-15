package provider

import (
	"net/http"
	"testing"
	"time"
)

type testRateLimitScheduling struct {
	quotaCooldown time.Duration
	rateBackoff   time.Duration
}

func TestClassify429(t *testing.T) {
	cases := []struct {
		body string
		want RateLimitKind
	}{
		{`{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`, RateLimitQuota},
		{`{"msg":"套餐额度已用完"}`, RateLimitQuota},
		{`{"error":"credit balance too low"}`, RateLimitQuota},
		{`{"error":"You have used up today's quota, resets at midnight"}`, RateLimitDaily},
		{`{"msg":"daily quota exhausted"}`, RateLimitDaily},
		{`{"msg":"每日限额已达上限"}`, RateLimitDaily},
		{`{"error":"rate limit reached, retry after 20s"}`, RateLimitTransient},
		{`{"error":"too many requests"}`, RateLimitTransient},
		{`{"message":"Requests rate limit exceeded"}`, RateLimitTransient},
		{`{"error":{"code":"Insufficient_Quota","message":"You Exceeded Your Current Quota"}}`, RateLimitQuota},
		{`{"error":"Daily Quota Exhausted"}`, RateLimitDaily},
		{`{"error":"Too Many Requests"}`, RateLimitTransient},
		{``, RateLimitTransient},
	}
	for _, test := range cases {
		if got := classify429([]byte(test.body)); got != test.want {
			t.Errorf("classify429(%q) = %v, want %v", test.body, got, test.want)
		}
	}
}

// decideRateLimit is the 429 path's policy read end to end for a provider
// that translates nothing: the single entry classifies the answer by the
// common rules, then the policy decides the cooldown.
func decideRateLimit(header http.Header, body []byte, now time.Time, scheduling testRateLimitScheduling, inflight int) RateLimitDecision {
	reply := UpstreamReply{Status: http.StatusTooManyRequests, Header: header, Body: body}
	return DecideRateLimit(ClassifyFailure(nil, reply), reply, now, scheduling.quotaCooldown, scheduling.rateBackoff, inflight)
}

// TestClassifyFailureBodyProvenQuota: an answer that proves a spent budget
// with its BODY (not its status) is a quota rate limit through the single
// entry — the same kind and horizon a 429 carrying that proof yields.
func TestClassifyFailureBodyProvenQuota(t *testing.T) {
	now := time.Date(2026, 9, 20, 22, 0, 0, 0, time.UTC)
	scheduling := testRateLimitScheduling{rateBackoff: 60 * time.Second, quotaCooldown: 2 * time.Hour}
	proved := []byte(`{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`)

	for _, status := range []int{http.StatusPaymentRequired, http.StatusForbidden} {
		reply := UpstreamReply{Status: status, Body: proved}
		translation := ClassifyFailure(nil, reply)
		if translation.Fault != FaultRateLimited || translation.Limit != RateLimitQuota {
			t.Fatalf("status %d with a quota-proving body = %+v, want rate-limited quota", status, translation)
		}
		if got := DecideRateLimit(translation, reply, now, scheduling.quotaCooldown, scheduling.rateBackoff, 0); got.Kind != RateLimitQuota || got.Until != now.Add(2*time.Hour) {
			t.Errorf("status %d decision = %+v, want the quota cooldown until %v", status, got, now.Add(2*time.Hour))
		}
	}

	for name, body := range map[string][]byte{
		"plain":     []byte(`{"error":"forbidden"}`),
		"empty":     nil,
		"transient": []byte(`{"error":"too many requests"}`),
	} {
		// Transient rate-limit phrasing proves nothing about quota on a 403.
		if got := ClassifyFailure(nil, UpstreamReply{Status: http.StatusForbidden, Body: body}); got.Fault == FaultRateLimited {
			t.Errorf("%s 403 body classified as rate-limited: %+v", name, got)
		}
	}
}

func TestParseResetHint(t *testing.T) {
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		body string
		want time.Duration
		ok   bool
	}{
		{`{"error":"rate limit, retry after 20 seconds"}`, 20 * time.Second, true},
		{`{"error":"retry after 20s"}`, 20 * time.Second, true},
		{`{"error":"retry after 5 minutes"}`, 5 * time.Minute, true},
		{`{"error":"quota reset after 2h5m"}`, 2*time.Hour + 5*time.Minute, true},
		{`{"error":"Resets in 164h27m24s"}`, 164*time.Hour + 27*time.Minute + 24*time.Second, true},
		{`{"error":"reset in 2 hours"}`, 2 * time.Hour, true},
		{`{"error":"reset_at":"2026-07-21T13:30:00Z"}`, 90 * time.Minute, true},
		// Chinese phrasings: rate-limit and quota bodies of GLM/Qwen/Kimi
		// answer with 数字+单位+后+动词. magpie shipped the same family
		// (#1669): without it these fall back to the short transient backoff
		// even when the vendor stated the exact window.
		{`{"error":{"message":"请求过于频繁，请 30 秒后重试","code":"429"}}`, 30 * time.Second, true},
		{`{"error":{"code":"1302","message":"您的额度将在 2 小时后重置"}}`, 2 * time.Hour, true},
		{`{"error":{"message":"触发限流，请在 5分钟 后重试一次"}}`, 5 * time.Minute, true},
		{`{"error":{"message":"已达到今日上限，12小时后再试"}}`, 12 * time.Hour, true},
		{`{"error":{"message":"服务繁忙，请 1 个小时后重试"}}`, time.Hour, true},
		{`{"error":{"message":"请求过于频繁，请稍后重试"}}`, 0, false},
		{`{"error":"too many requests"}`, 0, false},
		{``, 0, false},
	}
	for _, test := range cases {
		got, ok := parseResetHint([]byte(test.body), now)
		if ok != test.ok {
			t.Errorf("parseResetHint(%q) ok = %v, want %v", test.body, ok, test.ok)
			continue
		}
		if ok {
			delta := got.Sub(now)
			if delta < test.want-time.Second || delta > test.want+time.Second {
				t.Errorf("parseResetHint(%q) = %v, want ~%v", test.body, delta, test.want)
			}
		}
	}
}

func TestParseResetHint_Clamps(t *testing.T) {
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	if got, ok := parseResetHint([]byte(`{"reset_at":"2026-07-20T00:00:00Z"}`), now); !ok || !got.Equal(now) {
		t.Errorf("past hint = %v,%v, want now,true", got, ok)
	}
	got, ok := parseResetHint([]byte(`{"reset_at":"2026-08-20T00:00:00Z"}`), now)
	if !ok || got.Sub(now) != maxResetHint {
		t.Errorf("far-future hint = %v (%v), want capped at %v", got, ok, maxResetHint)
	}
}

func TestHintDuration_Overflow(t *testing.T) {
	if duration, ok := hintDuration([]byte("99999999999"), []byte("days")); !ok || duration != maxResetHint {
		t.Errorf("overflow days = %v,%v, want %v,true", duration, ok, maxResetHint)
	}
	if duration, ok := hintDuration([]byte("99999999999999999"), []byte("h")); !ok || duration != maxResetHint {
		t.Errorf("overflow hours = %v,%v, want %v,true", duration, ok, maxResetHint)
	}
	if duration, ok := hintDuration([]byte("5"), []byte("h")); !ok || duration != 5*time.Hour {
		t.Errorf("normal = %v,%v, want 5h,true", duration, ok)
	}
}

func TestParseResetHint_RFC3339Keyed(t *testing.T) {
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	if _, ok := parseResetHint([]byte(`{"event":"logged at 2026-07-21T13:30:00Z"}`), now); ok {
		t.Error("bare timestamp without reset/retry keyword must not be a hint")
	}
	if got, ok := parseResetHint([]byte(`{"reset_at":"2026-07-21T13:30:00Z"}`), now); !ok || got.Sub(now) != 90*time.Minute {
		t.Errorf("keyed timestamp = %v,%v, want +90m,true", got, ok)
	}
}

func TestParseRateLimit(t *testing.T) {
	location := time.FixedZone("test-local", 8*60*60)
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, location)
	scheduling := testRateLimitScheduling{rateBackoff: 60 * time.Second, quotaCooldown: 2 * time.Hour}

	response := &http.Response{Header: http.Header{"Retry-After": []string{"120"}}}
	decision := decideRateLimit(response.Header, nil, now, scheduling, 0)
	if decision.Until.Sub(now) != 120*time.Second || decision.Kind != RateLimitTransient {
		t.Errorf("seconds Retry-After = %+v, want transient +120s", decision)
	}

	response.Header.Set("Retry-After", "-5")
	decision = decideRateLimit(response.Header, nil, now, scheduling, 0)
	if !decision.Until.Equal(now) {
		t.Errorf("negative Retry-After = %+v, want now", decision)
	}

	future := now.Add(2 * time.Hour)
	response.Header.Set("Retry-After", future.UTC().Format(http.TimeFormat))
	decision = decideRateLimit(response.Header, nil, now, scheduling, 0)
	if decision.Until.Unix() != future.Unix() {
		t.Errorf("HTTP-date Retry-After = %v, want %v", decision.Until, future)
	}

	past := now.Add(-time.Hour)
	response.Header.Set("Retry-After", past.UTC().Format(http.TimeFormat))
	decision = decideRateLimit(response.Header, nil, now, scheduling, 0)
	if !decision.Until.Equal(now) {
		t.Errorf("past HTTP-date = %v, want now", decision.Until)
	}

	response.Header.Del("Retry-After")
	decision = decideRateLimit(response.Header, nil, now, scheduling, 0)
	if decision.Until.Sub(now) != time.Minute {
		t.Errorf("missing Retry-After = %+v, want transient +60s", decision)
	}

	response.Header.Set("Retry-After", "not-a-number-or-date")
	decision = decideRateLimit(response.Header, nil, now, scheduling, 0)
	if decision.Until.Sub(now) != time.Minute {
		t.Errorf("garbage Retry-After = %+v, want transient +60s", decision)
	}

	response.Header.Set("Retry-After", "120")
	decision = decideRateLimit(response.Header, []byte(`{"error":"quota_exhausted, reset after 2h5m"}`), now, scheduling, 0)
	if decision.Until.Sub(now) != 2*time.Hour+5*time.Minute || decision.Kind != RateLimitQuota {
		t.Errorf("body hint should win over header: %+v", decision)
	}

	response.Header.Del("Retry-After")
	decision = decideRateLimit(response.Header, []byte(`{"error":"insufficient_quota"}`), now, scheduling, 0)
	if decision.Until.Sub(now) != 2*time.Hour || decision.Kind != RateLimitQuota {
		t.Errorf("quota default = %+v, want quota +2h", decision)
	}

	decision = decideRateLimit(response.Header, []byte(`{"error":"today's quota exhausted"}`), now, scheduling, 0)
	midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, location)
	if !decision.Until.Equal(midnight) || decision.Kind != RateLimitDaily {
		t.Errorf("daily default = %+v, want daily until %v", decision, midnight)
	}

	decision = decideRateLimit(nil, nil, now, scheduling, 0)
	if decision.Until.Sub(now) != time.Minute || decision.Kind != RateLimitTransient {
		t.Errorf("nil response = %+v, want transient default", decision)
	}
}

func TestParseRateLimitPrecedenceAndBoundaries(t *testing.T) {
	location := time.FixedZone("provider-local", -7*60*60)
	now := time.Date(2026, 7, 21, 23, 59, 59, 0, location)
	scheduling := testRateLimitScheduling{rateBackoff: 60 * time.Second, quotaCooldown: 2 * time.Hour}

	// The daily marker must win even when the body also contains generic quota.
	daily := decideRateLimit(nil, []byte(`daily quota exhausted: quota exceeded`), now, scheduling, 0)
	wantMidnight := time.Date(2026, 7, 22, 0, 0, 0, 0, location)
	if daily.Kind != RateLimitDaily || !daily.Until.Equal(wantMidnight) {
		t.Fatalf("daily precedence = %+v, want daily until %v", daily, wantMidnight)
	}

	// A body reset is authoritative even when an HTTP Retry-After disagrees.
	response := &http.Response{Header: http.Header{"Retry-After": []string{"1"}}}
	bodyHint := decideRateLimit(response.Header, []byte(`daily quota exhausted; reset after 3h`), now, scheduling, 0)
	if bodyHint.Kind != RateLimitDaily || bodyHint.Until.Sub(now) != 3*time.Hour {
		t.Fatalf("body hint precedence = %+v", bodyHint)
	}

	// An HTTP Retry-After remains authoritative over a quota default.
	header := decideRateLimit(http.Header{"Retry-After": []string{"5"}}, []byte(`insufficient_quota`), now, scheduling, 0)
	if header.Kind != RateLimitQuota || header.Until.Sub(now) != 5*time.Second {
		t.Fatalf("header precedence = %+v", header)
	}

	// Body-duration overflow, past reset and the seven-day horizon are clamped.
	overflow := decideRateLimit(nil, []byte(`retry after 999999999999999 days`), now, scheduling, 0)
	if overflow.Until.Sub(now) != maxResetHint {
		t.Fatalf("overflow clamp = %+v", overflow)
	}
	past := decideRateLimit(nil, []byte(`reset_at 2026-07-20T00:00:00-07:00`), now, scheduling, 0)
	if !past.Until.Equal(now) {
		t.Fatalf("past clamp = %+v, want %v", past, now)
	}
	future := decideRateLimit(nil, []byte(`reset_at 2026-08-20T00:00:00-07:00`), now, scheduling, 0)
	if future.Until.Sub(now) != maxResetHint {
		t.Fatalf("future clamp = %+v", future)
	}
}

// TestParseRateLimitHeaderClamp: the header Retry-After path must obey the
// same 7-day cap and overflow clamp as the body reset hints — an int64
// overflow (seconds ≈ 1e14 wraps the duration into the past, silently
// disabling the cooldown) or a far-future HTTP-date (freezes the provider
// until restart) must both clamp to maxResetHint.
func TestParseRateLimitHeaderClamp(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	scheduling := testRateLimitScheduling{rateBackoff: 60 * time.Second, quotaCooldown: 2 * time.Hour}

	response := &http.Response{Header: http.Header{}}
	response.Header.Set("Retry-After", "100000000000000") // 1e14s — overflows Duration×Second
	decision := decideRateLimit(response.Header, nil, now, scheduling, 0)
	if until := decision.Until; until.Sub(now) > maxResetHint || until.Before(now) {
		t.Errorf("overflow Retry-After = %v (Δ%v), want clamped to ≤ +7d and not in the past", until, until.Sub(now))
	}

	response.Header.Set("Retry-After", "10000000") // ~115.7 days — no overflow, over the cap
	decision = decideRateLimit(response.Header, nil, now, scheduling, 0)
	if decision.Until.Sub(now) != maxResetHint {
		t.Errorf("over-cap Retry-After = Δ%v, want +7d", decision.Until.Sub(now))
	}

	future := now.Add(30 * 24 * time.Hour)
	response.Header.Set("Retry-After", future.UTC().Format(http.TimeFormat))
	decision = decideRateLimit(response.Header, nil, now, scheduling, 0)
	if decision.Until.Sub(now) != maxResetHint {
		t.Errorf("far-future HTTP-date = Δ%v, want +7d", decision.Until.Sub(now))
	}
}

func TestDecideRateLimitExplicitTransientSkipsConcurrencyInference(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const (
		quotaCooldown = time.Hour
		rateBackoff   = 60 * time.Second
	)
	reply := UpstreamReply{
		Status: http.StatusTooManyRequests,
		Body:   []byte(`{"message":"{\"error\":{\"type\":\"rate_limit_error\",\"code\":\"429005\",\"message\":\"Requests exceed the current model 4000 rate limit. Please reduce the request frequency.\"}}"}`),
	}

	// Explicit LimitTransient from a vendor translator (e.g. aqp 429005) must
	// keep timed rateBackoff cooldown and NOT be coerced into an inferred
	// concurrency cap even when peer requests are in flight and no time hint
	// is present.
	explicit := DecideRateLimit(
		Translation{Fault: FaultRateLimited, Limit: LimitTransient},
		reply, now, quotaCooldown, rateBackoff, 2,
	)
	if explicit.Kind != RateLimitTransient {
		t.Fatalf("explicit LimitTransient kind = %q, want %q", explicit.Kind, RateLimitTransient)
	}
	if explicit.ConcurrencyLimit != 0 {
		t.Fatalf("explicit LimitTransient ConcurrencyLimit = %d, want 0", explicit.ConcurrencyLimit)
	}
	if got := explicit.Until.Sub(now); got != rateBackoff {
		t.Fatalf("explicit LimitTransient horizon = %v, want %v", got, rateBackoff)
	}

	// Bare 429 (translation.Limit == "") with peers in flight and no time hint
	// must still infer RateLimitConcurrency.
	inferred := DecideRateLimit(
		Translation{Fault: FaultRateLimited},
		UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"error":"too many requests"}`)},
		now, quotaCooldown, rateBackoff, 2,
	)
	if inferred.Kind != RateLimitConcurrency {
		t.Fatalf("bare 429 with inflight=2 kind = %q, want %q", inferred.Kind, RateLimitConcurrency)
	}
	if !inferred.Until.Equal(now) || inferred.ConcurrencyInflight != 2 {
		t.Fatalf("inferred concurrency = %+v, want Until=%v ConcurrencyInflight=2", inferred, now)
	}
}
