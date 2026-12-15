package provider

import (
	"net/http"
	"testing"
)

// TestStepPlanTranslateError pins Step Plan's error dialect against the
// bodies recorded on the wire. The translator maps each answer to the common
// fault it means; what that fault then does (cooldown, failover, circuit) is
// the forward path's policy and is not decided here.
func TestStepPlanTranslateError(t *testing.T) {
	const (
		spentCredit = `{"error":{"message":"you have no left credit for step plan","type":"insufficient_credit"}}`
		lapsedPlan  = `{"error":{"message":"you have no active step plan subscription","type":"request_params_invalid"}}`
	)
	translated := []struct {
		name  string
		reply UpstreamReply
		want  Translation
	}{
		{
			// 2026-12-07 04:12:38 on: every request of one account, about a
			// tenth of the day's traffic, committed raw while the sibling
			// account served the same route.
			name:  "spent Credit pool is a 402 that means rate limited (quota)",
			reply: UpstreamReply{Status: 402, Body: []byte(spentCredit)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitQuota},
		},
		{
			name:  "either half of the spent-credit envelope proves it",
			reply: UpstreamReply{Status: 402, Body: []byte(`{"error":{"type":"insufficient_credit"}}`)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitQuota},
		},
		{
			// The shape recorded in backend-contracts.md: the same spent pool
			// under its older code.
			name:  "quota_exceeded on a 402",
			reply: UpstreamReply{Status: 402, Body: []byte(`{"error":{"type":"quota_exceeded","message":"Step Plan credit exhausted. Purchase a booster pack or wait for the monthly reset."}}`)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitQuota},
		},
		{
			// One body carrying both statements keeps the quota verdict: a
			// cooldown with a horizon, not a circuit tick.
			name:  "a quota proof outranks the plan statement",
			reply: UpstreamReply{Status: 402, Body: []byte(`{"error":{"code":"quota_exceeded","message":"quota exceeded: you have no active step plan subscription"}}`)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitQuota},
		},
		{
			name:  "the plan sentence is matched case-insensitively",
			reply: UpstreamReply{Status: 400, Body: []byte(`{"error":{"message":"You have no active Step Plan subscription","type":"request_params_invalid"}}`)},
			want:  Translation{Fault: FaultAccountDenied, Denial: DenialPlanInactive},
		},
		{
			// The sentence is the evidence, not the status it arrived on.
			name:  "the plan sentence on a 403",
			reply: UpstreamReply{Status: 403, Body: []byte(lapsedPlan)},
			want:  Translation{Fault: FaultAccountDenied, Denial: DenialPlanInactive},
		},
		{
			// An account fact outranks the model lock: a body carrying both
			// benches the account, never just the model.
			name:  "the plan sentence beside a model-not-found statement",
			reply: UpstreamReply{Status: 400, Body: []byte(`{"error":{"message":"model not found: you have no active step plan subscription"}}`)},
			want:  Translation{Fault: FaultAccountDenied, Denial: DenialPlanInactive},
		},
		{
			name:  "lapsed plan is an account denial",
			reply: UpstreamReply{Status: 400, Body: []byte(lapsedPlan)},
			want:  Translation{Fault: FaultAccountDenied, Denial: DenialPlanInactive},
		},
		{
			name:  "concurrency limit the upstream states",
			reply: UpstreamReply{Status: 429, Body: []byte(`{"error":{"message":"concurrency reached, current: 13, limit: 12","type":"rate_limited"}}`)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitConcurrency, ConcurrencyLimit: 12},
		},
		{
			name:  "concurrency wording without a number still names the limit kind",
			reply: UpstreamReply{Status: 429, Body: []byte(`{"error":{"message":"concurrency reached","type":"rate_limited"}}`)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitConcurrency},
		},
		{
			name:  "451 censorship_blocked is content refusal",
			reply: UpstreamReply{Status: http.StatusUnavailableForLegalReasons, Body: []byte(`{"error":{"message":"The content you provided or machine outputted is blocked.","type":"censorship_blocked"}}`)},
			want:  Translation{Fault: FaultContentRefusal},
		},
	}
	var translator StepPlanErrorTranslator
	for _, test := range translated {
		t.Run(test.name, func(t *testing.T) {
			got, ok := translator.TranslateError(test.reply)
			if !ok {
				t.Fatalf("TranslateError(%d %s) = not translated, want %+v", test.reply.Status, test.reply.Body, test.want)
			}
			if got != test.want {
				t.Errorf("TranslateError(%d %s) = %+v, want %+v", test.reply.Status, test.reply.Body, got, test.want)
			}
		})
	}

	// Everything else is not this vendor's evidence: the forward path's
	// common rules apply to the answer unchanged.
	untranslated := []struct {
		name  string
		reply UpstreamReply
	}{
		{"ordinary 402", UpstreamReply{Status: 402, Body: []byte(`{"error":{"message":"payment required"}}`)}},
		{
			// The code is read from the envelope's own fields, not matched as
			// loose text: a request echoing it says nothing about the account.
			name:  "the quota code echoed outside the envelope",
			reply: UpstreamReply{Status: 400, Body: []byte(`{"error":{"message":"invalid user field"},"request":{"note":"quota_exceeded"}}`)},
		},
		{"plain rate limit", UpstreamReply{Status: 429, Body: []byte(`{"error":{"message":"rate limited","type":"rate_limited"}}`)}},
		{"unrelated 451", UpstreamReply{Status: http.StatusUnavailableForLegalReasons, Body: []byte(`{"error":{"message":"unavailable","type":"other"}}`)}},
		{"censorship_blocked on 400", UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`{"error":{"message":"The content you provided or machine outputted is blocked.","type":"censorship_blocked"}}`)}},
		{"plan that excludes the model is a statement about the model", UpstreamReply{Status: 400, Body: []byte(`{"error":{"message":"your active step plan subscription does not include model step-5","type":"request_params_invalid"}}`)}},
		{"the plan sentence outside the envelope's own message", UpstreamReply{Status: 400, Body: []byte(`{"error":{"message":"bad request"},"echo":{"text":"you have no active step plan subscription"}}`)}},
		{"non-JSON body", UpstreamReply{Status: 402, Body: []byte(`<html>you have no left credit for step plan</html>`)}},
		{"success", UpstreamReply{Status: 200, Body: []byte(`{"error":{"type":"insufficient_credit"}}`)}},
	}
	for _, test := range untranslated {
		t.Run(test.name, func(t *testing.T) {
			if got, ok := translator.TranslateError(test.reply); ok {
				t.Errorf("TranslateError(%d %s) = %+v, want not translated", test.reply.Status, test.reply.Body, got)
			}
		})
	}
}

// TestStepPlanProviderTranslatesErrors pins the wiring: the provider the
// forward path holds implements the translator seam, so its dialect is
// consulted without the forward path knowing the vendor.
func TestStepPlanProviderTranslatesErrors(t *testing.T) {
	var impl Provider = &StepPlanProvider{}
	translator, ok := impl.(ErrorTranslator)
	if !ok {
		t.Fatal("*StepPlanProvider does not implement ErrorTranslator")
	}
	if got, ok := translator.TranslateError(UpstreamReply{Status: 402, Body: []byte(`{"error":{"message":"you have no left credit for step plan","type":"insufficient_credit"}}`)}); !ok || got.Fault != FaultRateLimited {
		t.Errorf("through the Provider interface = %+v ok=%v, want FaultRateLimited", got, ok)
	}
}
