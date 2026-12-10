package forward

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// TestCallDecisions_RateLimitAccounting: the decisions selector leg acts on
// what the one classification entry says, the way the executor does. A 429 and
// a non-429 status whose body proves a spent budget (a vendor translator or
// the body-proven rule — decisions 66 and 74) are the same event for this leg:
// the account is cooled down, the leg counts as rate limited, and nothing is
// recorded against the provider's breaker. The leg used to consult the
// translation only inside its `status == 429` branch, so the translated 402 was
// booked as an ordinary failure with no cooldown (R7 review, 2026-12-09).
func TestCallDecisions_RateLimitAccounting(t *testing.T) {
	const quota = `{"error":{"message":"insufficient_quota: quota exceeded","type":"insufficient_quota"}}`
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		rateLimit bool
	}{
		{"429", http.StatusTooManyRequests, quota, true},
		{"402 whose body proves a spent budget", http.StatusPaymentRequired, quota, true},
		{"402 without quota wording", http.StatusPaymentRequired, `{"error":"payment required"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newFakeUpstream(t, r6DecisionsStatusResponder(tc.status, tc.body))
			h, p, in := r6DecisionsHarness(t, up)
			res := p.callDecisions(context.Background(), in)
			if res.Err == nil {
				t.Fatal("selector result has no error, want the failed leg")
			}
			metrics := r6DecisionsMetrics(h)
			if tc.rateLimit {
				if !errors.Is(res.Err, errDecisionLegUnavailable) {
					t.Errorf("res.Err = %v, want errDecisionLegUnavailable", res.Err)
				}
				if len(h.gate.rateLimits) == 0 {
					t.Errorf("gate recorded no cooldown: the leg must cool the account down like the executor does")
				}
				if h.gate.failures["p"] != 0 {
					t.Errorf("gate failures = %d, want 0 (a rate limit is not a breaker tick)", h.gate.failures["p"])
				}
				if metrics.RateLimited429 != 1 || metrics.Failures != 0 {
					t.Errorf("metrics = RateLimited429 %d / Failures %d, want 1 / 0", metrics.RateLimited429, metrics.Failures)
				}
				return
			}
			if got := res.Err.Error(); got != "upstream status 402" {
				t.Errorf("res.Err = %q, want an ordinary leg failure", got)
			}
			if len(h.gate.rateLimits) != 0 {
				t.Errorf("gate recorded a cooldown %v for a 402 that proves nothing", h.gate.rateLimits)
			}
			if metrics.RateLimited429 != 0 || metrics.Failures != 1 {
				t.Errorf("metrics = RateLimited429 %d / Failures %d, want 0 / 1", metrics.RateLimited429, metrics.Failures)
			}
		})
	}
}
