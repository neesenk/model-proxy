package targetexec

import (
	"bytes"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"time"

	configdomain "model-proxy/internal/config"
)

const (
	RateLimitTransient RateLimitKind = "transient"
	RateLimitQuota     RateLimitKind = "quota"
	RateLimitDaily     RateLimitKind = "daily"
	// RateLimitConcurrency: the account's limit on SIMULTANEOUS requests is
	// reached (step-plan "concurrency reached, current: 11, limit: 10"; the
	// wording may also carry no number). It has no time horizon — it lifts
	// the moment a request completes — so nothing is cooled down: the
	// account's learned cap plus its in-flight count are what keep the next
	// request off it.
	RateLimitConcurrency RateLimitKind = "concurrency"
	maxResetHint                       = 7 * 24 * time.Hour
)

var (
	// concurrencyLimitRe reads the limit an upstream states in a 429 body
	// ("concurrency reached, current: 11, limit: 10", "concurrency limit of 5").
	concurrencyLimitRe = regexp.MustCompile(`(?i)concurren\w*.{0,60}?\blimit\D{1,12}(\d{1,4})`)
	// concurrencyWordRe matches an upstream naming concurrency at all.
	concurrencyWordRe = regexp.MustCompile(`(?i)concurren|并发`)
)

var dailyQuotaMarkers = [][]byte{
	[]byte("today's quota"),
	[]byte("todays quota"),
	[]byte("daily quota"),
	[]byte("daily limit"),
	[]byte("per-day"),
	[]byte("per day quota"),
	[]byte("每日限额"),
	[]byte("每日额度"),
	[]byte("日配额"),
	[]byte("今日额度"),
}

var quotaExhaustedMarkers = [][]byte{
	[]byte("insufficient_quota"),
	[]byte("insufficient quota"),
	[]byte("insufficient balance"),
	[]byte("quota_exceeded"),
	[]byte("quota exceeded"),
	[]byte("exceeded your current quota"),
	[]byte("quota exhausted"),
	[]byte("quota_exhausted"),
	[]byte("usage limit"),
	[]byte("credit balance"),
	[]byte("balance not enough"),
	[]byte("account balance"),
	[]byte("余额不足"),
	[]byte("额度不足"),
	[]byte("配额不足"),
	[]byte("套餐额度"),
	[]byte("配额已用完"),
	[]byte("额度已用完"),
	// OpenRouter 402s prove exhaustion via error.metadata.limit_source
	// (openrouter_credits / openrouter_key_limit /
	// openrouter_in_flight_budget) or the classic credits message;
	// backend-contracts.md pins the body-proven quota-denied path for them.
	[]byte("limit_source"),
	[]byte("not enough credits"),
	// aqp (compass) answers a project out of budget with 402 and a retcode
	// envelope that spells none of the quota words (2026-12-01: committed raw
	// to a batch client while the route's other accounts served it).
	[]byte("no available budget"),
}

var (
	retryAfterRe    = regexp.MustCompile(`(?i)retry[ -]?after[^0-9]{0,20}(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)`)
	resetInRe       = regexp.MustCompile(`(?i)resets?\s*(?:after|in)[^0-9]{0,20}((?:\d+\s*[hms]\s*){1,3})`)
	resetInWordsRe  = regexp.MustCompile(`(?i)resets?\s*(?:after|in)[^0-9]{0,20}(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)`)
	cnResetHintRe   = regexp.MustCompile(`(\d+)\s*(个)?\s*(天|小时|时|分钟|分|秒)\s*(?:之)?后\s*(?:再)?(?:重试|重发|重置|恢复|尝试|再试|试|开放)`)
	rfc3339KeyedRe  = regexp.MustCompile(`(?i)(?:reset|retry)[^\n]{0,40}?(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:Z|[+-]\d{2}:?\d{2}))`)
	durationTokenRe = regexp.MustCompile(`(\d+)\s*([hms])`)
)

// RateLimitKind classifies which upstream budget a 429 says is exhausted.
type RateLimitKind string

// RateLimitDecision is the pure 429 policy result, calculated before any
// runtime mutation so every caller (normal routing and decisions) uses one rule.
type RateLimitDecision struct {
	Until time.Time
	Kind  RateLimitKind
	// ConcurrencyLimit is the simultaneous-request limit the upstream itself
	// stated in the 429 body; 0 = it stated none.
	ConcurrencyLimit int
	// ConcurrencyInflight is how many OTHER requests the account was already
	// running when the rejected one was dispatched — the request's own
	// vantage point, set only by ParseRateLimitFor.
	ConcurrencyInflight int
}

// ParseRateLimit applies daily-before-quota classification. An explicit body
// reset hint wins over Retry-After, which wins over the scheduling default.
func ParseRateLimit(response *http.Response, bodyPeek []byte, now time.Time, scheduling configdomain.Scheduling) RateLimitDecision {
	return ParseRateLimitFor(response, bodyPeek, now, scheduling, 0)
}

// ParseRateLimitFor is ParseRateLimit from one request's vantage point:
// inflight is how many other requests the account was already running when
// the rejected one was dispatched. Precedence for a 429 carrying no quota or
// daily proof:
//
//   - the upstream states a concurrency limit → RateLimitConcurrency with it;
//   - the body dates its limit (reset hint) or the response carries a usable
//     Retry-After → that horizon stands, as before: a dated limit is
//     time-based whatever else was in flight;
//   - other requests were in flight → RateLimitConcurrency inferred from
//     their number;
//   - alone on the account → the transient default: a 429 with no company is
//     a rate limit, a plan window or another consumer, not concurrency.
func ParseRateLimitFor(response *http.Response, bodyPeek []byte, now time.Time, scheduling configdomain.Scheduling, inflight int) RateLimitDecision {
	kind := classify429(bodyPeek)
	if kind == RateLimitTransient {
		if limit, ok := parseConcurrencyLimit(bodyPeek); ok {
			return RateLimitDecision{Until: now, Kind: RateLimitConcurrency, ConcurrencyLimit: limit, ConcurrencyInflight: inflight}
		}
		if inflight >= 1 && !hasTimeHint(response, bodyPeek, now) {
			return RateLimitDecision{Until: now, Kind: RateLimitConcurrency, ConcurrencyInflight: inflight}
		}
	}
	return parseTimedRateLimit(response, bodyPeek, now, scheduling, kind)
}

// parseConcurrencyLimit reads the simultaneous-request limit an upstream
// states in its 429 body. ok is false when it names none — including when it
// only names concurrency without a number ("Too many concurrent requests").
func parseConcurrencyLimit(body []byte) (int, bool) {
	if len(body) == 0 || !concurrencyWordRe.Match(body) {
		return 0, false
	}
	m := concurrencyLimitRe.FindSubmatch(body)
	if len(m) != 2 {
		return 0, false
	}
	limit, err := strconv.Atoi(string(m[1]))
	if err != nil || limit < 1 {
		return 0, false
	}
	return limit, true
}

// hasTimeHint reports whether the 429 dates its own limit: a body reset hint
// or a Retry-After the timed parser would honor.
func hasTimeHint(response *http.Response, bodyPeek []byte, now time.Time) bool {
	if _, ok := parseResetHint(bodyPeek, now); ok {
		return true
	}
	if response == nil {
		return false
	}
	retryAfter := response.Header.Get("Retry-After")
	if _, err := strconv.Atoi(retryAfter); err == nil {
		return true
	}
	_, err := http.ParseTime(retryAfter)
	return err == nil
}

// parseTimedRateLimit is the time-horizon half of the classification: body
// reset hint, then Retry-After, then the kind's scheduling default.
func parseTimedRateLimit(response *http.Response, bodyPeek []byte, now time.Time, scheduling configdomain.Scheduling, kind RateLimitKind) RateLimitDecision {
	if until, ok := parseResetHint(bodyPeek, now); ok {
		return RateLimitDecision{Until: until, Kind: kind}
	}
	if response != nil {
		if retryAfter := response.Header.Get("Retry-After"); retryAfter != "" {
			// Same 7-day cap and overflow clamp as the body reset hints: a
			// huge seconds value overflows time.Duration×Second into the
			// past (silently disabling the cooldown) or freezes the provider
			// until restart. Clamp the SECONDS before the multiplication.
			if seconds, err := strconv.Atoi(retryAfter); err == nil {
				if seconds < 0 {
					seconds = 0
				}
				if cap := int(maxResetHint / time.Second); seconds > cap {
					seconds = cap
				}
				return RateLimitDecision{Until: now.Add(time.Duration(seconds) * time.Second), Kind: kind}
			}
			if until, err := http.ParseTime(retryAfter); err == nil {
				if until.Before(now) {
					until = now
				}
				if max := now.Add(maxResetHint); until.After(max) {
					until = max
				}
				return RateLimitDecision{Until: until, Kind: kind}
			}
		}
	}
	switch kind {
	case RateLimitDaily:
		return RateLimitDecision{Until: time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location()), Kind: kind}
	case RateLimitQuota:
		return RateLimitDecision{Until: now.Add(scheduling.QuotaCooldownDuration()), Kind: kind}
	default:
		return RateLimitDecision{Until: now.Add(scheduling.RateBackoff()), Kind: kind}
	}
}

func classify429(body []byte) RateLimitKind {
	lower := bytes.ToLower(body)
	for _, marker := range dailyQuotaMarkers {
		if bytes.Contains(lower, marker) {
			return RateLimitDaily
		}
	}
	for _, marker := range quotaExhaustedMarkers {
		if bytes.Contains(lower, marker) {
			return RateLimitQuota
		}
	}
	return RateLimitTransient
}

// ParseQuotaDenied reports whether a non-429 response body proves plan or
// quota exhaustion (kimi-code answers the exhausted 5-hour coding-plan window
// with 403 "You've reached your 5-hour usage limit"). ok=false means the body
// carries no quota proof and the caller must keep its generic status
// handling; a positive verdict reuses ParseRateLimit for kind and horizon so
// every caller applies one classification rule.
func ParseQuotaDenied(response *http.Response, bodyPeek []byte, now time.Time, scheduling configdomain.Scheduling) (RateLimitDecision, bool) {
	if len(bodyPeek) == 0 || classify429(bodyPeek) == RateLimitTransient {
		return RateLimitDecision{}, false
	}
	return ParseRateLimit(response, bodyPeek, now, scheduling), true
}

func parseResetHint(body []byte, now time.Time) (time.Time, bool) {
	if len(body) == 0 {
		return time.Time{}, false
	}
	var until time.Time
	if m := retryAfterRe.FindSubmatch(body); m != nil {
		if d, ok := hintDuration(m[1], m[2]); ok {
			until = now.Add(d)
		}
	}
	if until.IsZero() {
		if m := resetInRe.FindSubmatch(body); m != nil {
			var total time.Duration
			for _, tok := range durationTokenRe.FindAllSubmatch(m[1], -1) {
				if d, ok := hintDuration(tok[1], tok[2]); ok {
					total += d
				}
			}
			if total > 0 {
				until = now.Add(total)
			}
		}
	}
	if until.IsZero() {
		if m := resetInWordsRe.FindSubmatch(body); m != nil {
			if d, ok := hintDuration(m[1], m[2]); ok {
				until = now.Add(d)
			}
		}
	}
	if until.IsZero() {
		if m := cnResetHintRe.FindSubmatch(body); m != nil {
			if d, ok := cnHintDuration(m[1], m[3]); ok {
				until = now.Add(d)
			}
		}
	}
	if until.IsZero() {
		if m := rfc3339KeyedRe.FindSubmatch(body); m != nil {
			if parsed, err := time.Parse(time.RFC3339, string(m[1])); err == nil {
				until = parsed
			}
		}
	}
	if until.IsZero() {
		return time.Time{}, false
	}
	if until.Before(now) {
		return now, true
	}
	if max := now.Add(maxResetHint); until.After(max) {
		return max, true
	}
	return until, true
}

// cnHintDuration is hintDuration for the Chinese unit words of cnResetHintRe
// (天/小时/时/分钟/分/秒). Same clamp rules as hintDuration.
func cnHintDuration(number, unit []byte) (time.Duration, bool) {
	n, err := strconv.Atoi(string(number))
	if err != nil || n < 0 {
		return 0, false
	}
	var scale time.Duration
	switch string(unit) {
	case "天":
		scale = 24 * time.Hour
	case "小时", "时":
		scale = time.Hour
	case "分钟", "分":
		scale = time.Minute
	default: // 秒
		scale = time.Second
	}
	if n > int(math.MaxInt64/int64(scale)) {
		return maxResetHint, true
	}
	return time.Duration(n) * scale, true
}

func hintDuration(number, unit []byte) (time.Duration, bool) {
	n, err := strconv.Atoi(string(number))
	if err != nil || n < 0 {
		return 0, false
	}
	var scale time.Duration
	switch string(bytes.ToLower(unit)) {
	case "d", "day", "days":
		scale = 24 * time.Hour
	case "h", "hr", "hrs", "hour", "hours":
		scale = time.Hour
	case "m", "min", "mins", "minute", "minutes":
		scale = time.Minute
	default:
		scale = time.Second
	}
	if n > int(math.MaxInt64/int64(scale)) {
		return maxResetHint, true
	}
	return time.Duration(n) * scale, true
}
