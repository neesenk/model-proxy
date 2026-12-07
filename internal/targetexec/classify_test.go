package targetexec

import (
	"net/http"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// translatingProvider stands in for a provider whose upstream has an error
// dialect of its own: every answer on the listed statuses means `translation`.
// It is the double for provider.ErrorTranslator. The common layer must drive
// every policy from the translation alone, so the double deliberately speaks
// no real vendor's wording and the bodies below are wordings the common rules
// have never seen.
type translatingProvider struct {
	executorTestProvider
	statuses    map[int]bool
	translation provider.Translation
}

func (p *translatingProvider) TranslateError(reply provider.UpstreamReply) (provider.Translation, bool) {
	if !p.statuses[reply.Status] {
		return provider.Translation{}, false
	}
	return p.translation, true
}

func onStatus(translation provider.Translation, statuses ...int) *translatingProvider {
	seen := make(map[int]bool, len(statuses))
	for _, status := range statuses {
		seen[status] = true
	}
	return &translatingProvider{statuses: seen, translation: translation}
}

// vendorDialect stands in for a provider answering in a vendor's error
// dialect: the neutral executor double carrying that vendor's REAL
// translator, the way the vendor's provider itself carries it. It is the
// double for every regression that was recorded on a vendor's wire.
type vendorDialect struct {
	executorTestProvider
	provider.ErrorTranslator
}

// dialect builds the double that answers in the error dialect the given
// translator renders.
func dialect(translator provider.ErrorTranslator) *vendorDialect {
	return &vendorDialect{ErrorTranslator: translator}
}

// TestClassifyFailureVendorWordingIsTheVendorsOwn is the narrowing the
// translation seam exists for: a vendor's wording means something only on
// that vendor. Through a provider that translates nothing, the very bytes
// that bench an account, cool it down or teach a lesson are an ordinary
// answer. One block per vendor whose dialect has been migrated.
func TestClassifyFailureVendorWordingIsTheVendorsOwn(t *testing.T) {
	spoken := []struct {
		vendor     string
		translator provider.ErrorTranslator
		replies    map[string]UpstreamReply
	}{
		{
			vendor:     "step-plan",
			translator: provider.StepPlanErrorTranslator{},
			replies: map[string]UpstreamReply{
				"spent credit 402":      {Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"you have no left credit for step plan","type":"insufficient_credit"}}`)},
				"lapsed plan 400":       {Status: http.StatusBadRequest, Body: []byte(`{"error":{"message":"you have no active step plan subscription","type":"request_params_invalid"}}`)},
				"concurrency limit 429": {Status: http.StatusTooManyRequests, Body: []byte(`{"error":{"message":"concurrency reached, current: 11, limit: 10"}}`)},
			},
		},
		{
			vendor:     "aqp",
			translator: provider.AqpErrorTranslator{},
			replies: map[string]UpstreamReply{
				"project out of budget 402": {Status: http.StatusPaymentRequired, Body: []byte(`{"retcode":40200,"message":"Project: 0123456789abcdef0123456789abcdef, no available budget"}`)},
				"model not served 400":      {Status: http.StatusBadRequest, Body: []byte(`{"retcode":40403,"message":"Model not supported by this endpoint"}`)},
				"thinking adaptive 400":     {Status: http.StatusBadRequest, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"\"thinking.type.enabled\" is not supported for this model. Use \"thinking.type.adaptive\""}}`)},
			},
		},
		{
			vendor:     "openrouter",
			translator: provider.OpenRouterErrorTranslator{},
			replies: map[string]UpstreamReply{
				"limit_source 402":       {Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"Not enough credits: 0.05 required, but only 0.02 remaining on your key.","code":402,"metadata":{"limit_source":"openrouter_credits"}}}`)},
				"credits message on 403": {Status: http.StatusForbidden, Body: []byte(`{"error":{"message":"Not enough credits: 10 required, but only 1 remaining."}}`)},
			},
		},
		{
			vendor:     "kimi-code",
			translator: provider.KimiCodeErrorTranslator{},
			replies: map[string]UpstreamReply{
				"spent plan window 403": {Status: http.StatusForbidden, Body: []byte(`{"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."}}`)},
				"developer role 400":    {Status: http.StatusBadRequest, Body: []byte(`{"error":{"message":"role 'developer' is not a valid role"}}`)},
			},
		},
		{
			vendor:     "deepseek",
			translator: provider.DeepSeekErrorTranslator{},
			replies: map[string]UpstreamReply{
				"developer role 400":       {Status: http.StatusBadRequest, Body: []byte("{\"error\":{\"message\":\"Failed to deserialize the JSON body into the target type: messages[0].role: unknown variant `developer`, expected one of `system`\"}}")},
				"developer role 422":       {Status: http.StatusUnprocessableEntity, Body: []byte("{\"error\":{\"message\":\"Failed to deserialize the JSON body into the target type: messages[0].role: unknown variant `developer`, expected one of `system`\"}}")},
				"insufficient balance 402": {Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"Insufficient Balance","type":"insufficient_balance","param":null,"code":"invalid_request_error"}}`)},
				"余额不足 402":                 {Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"余额不足，请充值后重试"}}`)},
			},
		},
		{
			vendor:     "zhipu",
			translator: provider.ZhipuErrorTranslator{},
			replies: map[string]UpstreamReply{
				"role information incorrect 400": {Status: http.StatusBadRequest, Body: []byte(`{"code":"1214","message":"角色信息不正确"}`)},
				"balance or resource pack 429":   {Status: http.StatusTooManyRequests, Body: []byte(`{"error":{"code":"1113","message":"余额不足或无可用资源包,请充值。"}}`)},
			},
		},
		{
			vendor:     "mimo",
			translator: provider.MiMoErrorTranslator{},
			replies: map[string]UpstreamReply{
				"account balance 402": {Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"Insufficient account balance"}}`)},
			},
		},
		{
			vendor:     "qwen-plan",
			translator: provider.QwenPlanErrorTranslator{},
			replies: map[string]UpstreamReply{
				"allocated quota exceeded 429": {Status: http.StatusTooManyRequests, Body: []byte(`{"code":"ArrearQuotaExceeded","message":"Allocated quota exceeded"}`)},
			},
		},
		{
			vendor:     "typesafe",
			translator: provider.TypeSafeErrorTranslator{},
			replies: map[string]UpstreamReply{
				"unknown model 400": {Status: http.StatusBadRequest, Body: []byte(`api_usage_error: Unknown model`)},
			},
		},
	}
	for _, spoken := range spoken {
		t.Run(spoken.vendor, func(t *testing.T) {
			for name, reply := range spoken.replies {
				t.Run(name, func(t *testing.T) {
					if got := ClassifyFailure(dialect(spoken.translator), reply); got.Fault == FaultNone {
						t.Errorf("on the vendor = %+v, want its dialect translated", got)
					}
					// The same bytes on a provider that translates nothing:
					// 429 is a rate limit by its status alone, everything else
					// is not a fault the common layer knows.
					want := FaultNone
					if reply.Status == http.StatusTooManyRequests {
						want = FaultRateLimited
					}
					if got := ClassifyFailure(&executorTestProvider{}, reply); got.Fault != want || got.Limit != "" || got.ConcurrencyLimit != 0 {
						t.Errorf("off the vendor = %+v, want fault %d with nothing read from the wording", got, want)
					}
				})
			}
		})
	}
}

// TestExecutorPolicyIsKeyedByTheTranslatedFault is the executable form of the
// seam: whatever status and wording a vendor answers, the policy is chosen by
// the common fault its translator reports — and the observed status and body
// ride along as the leg's evidence.
func TestExecutorPolicyIsKeyedByTheTranslatedFault(t *testing.T) {
	const dialect = `{"error":{"message":"wording the common layer has never seen"}}`
	cases := []struct {
		name        string
		status      int
		translation provider.Translation
		// want
		rateLimited                              bool
		limitKind                                provider.LimitKind
		denial                                   provider.DenialKind
		failures, modelFailures, gatewayRefusals int
	}{
		{name: "rate limited (quota), answered as a vendor's 402", status: http.StatusPaymentRequired,
			translation: provider.Translation{Fault: provider.FaultRateLimited, Limit: provider.LimitQuota},
			rateLimited: true, limitKind: provider.LimitQuota},
		{name: "rate limited (daily), answered as a vendor's 403", status: http.StatusForbidden,
			translation: provider.Translation{Fault: provider.FaultRateLimited, Limit: provider.LimitDaily},
			rateLimited: true, limitKind: provider.LimitDaily},
		{name: "account denied (lapsed plan), answered as a vendor's 400", status: http.StatusBadRequest,
			translation: provider.Translation{Fault: provider.FaultAccountDenied, Denial: provider.DenialPlanInactive},
			denial:      provider.DenialPlanInactive, failures: 1},
		{name: "account denied (disabled), answered as a vendor's 403", status: http.StatusForbidden,
			translation: provider.Translation{Fault: provider.FaultAccountDenied, Denial: provider.DenialAccountDisabled},
			denial:      provider.DenialAccountDisabled, failures: 1},
		{name: "model denied, answered as a vendor's 400", status: http.StatusBadRequest,
			translation: provider.Translation{Fault: provider.FaultModelDenied}, modelFailures: 1},
		{name: "content refusal on a 5xx", status: http.StatusBadGateway,
			translation: provider.Translation{Fault: provider.FaultContentRefusal}},
		{name: "gateway refusal on a 403", status: http.StatusForbidden,
			translation: provider.Translation{Fault: provider.FaultGatewayRefused}, gatewayRefusals: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempt, writer := testAttempt(onStatus(tc.translation, tc.status), "{}", Policy{})
			state, effects := &executorState{}, &executorEffects{}
			result := (Executor{
				Client: &sequenceDoer{responses: []*http.Response{testResponse(tc.status, dialect)}}, State: state, Effects: effects,
			}).Execute(attempt)
			if result.Committed || writer.Body.Len() != 0 {
				t.Fatalf("committed=%v body=%q, want the answer handled, not passed through", result.Committed, writer.Body.String())
			}
			// Some policies hand the leg a common wording instead of the
			// upstream body; every other leg carries what the upstream said.
			wantBody := dialect
			switch {
			case tc.denial == provider.DenialAccountDisabled:
				wantBody = "upstream denied the account"
			case tc.translation.Fault == provider.FaultGatewayRefused:
				wantBody = "upstream gateway refused the request"
			}
			if result.AttemptStatus != tc.status || string(result.AttemptBody) != wantBody {
				t.Errorf("leg evidence = status %d body %q, want the observed %d and %q", result.AttemptStatus, result.AttemptBody, tc.status, wantBody)
			}
			// Every policy here fails over to the next candidate.
			if effects.failovers != 1 {
				t.Errorf("failovers = %d, want 1", effects.failovers)
			}
			if tc.rateLimited {
				if result.Outcome != OutcomeRateLimited || state.rateLimits != 1 || state.rateLimitDecision.Kind != RateLimitKind(tc.limitKind) ||
					effects.rateLimits != 1 || state.failures != 0 || len(state.denials) != 0 {
					t.Fatalf("result=%+v state=%+v effects=%+v, want one %s cooldown and no circuit tick", result, state, effects, tc.limitKind)
				}
				return
			}
			if result.Outcome != OutcomeFailedHard || state.rateLimits != 0 || effects.rateLimits != 0 {
				t.Fatalf("result=%+v state=%+v effects=%+v, want a hard failure with no cooldown", result, state, effects)
			}
			wantDenials := 0
			if tc.denial != "" {
				wantDenials = 1
			}
			if state.failures != tc.failures || state.modelFailures != tc.modelFailures || state.gatewayRefusals != tc.gatewayRefusals ||
				effects.failures != 0 || len(state.denials) != wantDenials {
				t.Fatalf("state=%+v effects=%+v, want failures %d modelFailures %d gatewayRefusals %d denials %d", state, effects, tc.failures, tc.modelFailures, tc.gatewayRefusals, wantDenials)
			}
			if wantDenials == 1 && (state.denials[0].kind != CredentialDenialKind(tc.denial) || state.denials[0].evidence != dialect) {
				t.Errorf("denial = %+v, want %q with the upstream body as evidence", state.denials[0], tc.denial)
			}
		})
	}
}

// TestExecutorTranslatedRequestShapeLessonsRetryInPlace: the three
// learn-and-retry policies run off the translation too — an in-place retry on
// the same target, so no failover is counted.
func TestExecutorTranslatedRequestShapeLessonsRetryInPlace(t *testing.T) {
	ok := `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`
	cases := []struct {
		name        string
		status      int
		request     string
		translation provider.Translation
	}{
		{
			name: "unsupported parameter is learned and stripped", status: http.StatusBadRequest,
			request:     `{"model":"m","messages":[],"vendor_flag":true}`,
			translation: provider.Translation{Fault: provider.FaultUnsupportedParam, Param: "vendor_flag"},
		},
		{
			name: "developer role is learned and renamed", status: http.StatusBadRequest,
			request:     `{"model":"m","messages":[{"role":"developer","content":"d"}]}`,
			translation: provider.Translation{Fault: provider.FaultDeveloperRole},
		},
		{
			name: "thinking is learned and rewritten", status: http.StatusBadRequest,
			request:     `{"model":"m","thinking":{"type":"enabled","budget_tokens":1024}}`,
			translation: provider.Translation{Fault: provider.FaultThinkingAdaptive},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempt, writer := testAttempt(onStatus(tc.translation, tc.status), tc.request, Policy{})
			state, effects := &executorState{}, &executorEffects{}
			doer := &sequenceDoer{responses: []*http.Response{testResponse(tc.status, `vendor wording`), testResponse(http.StatusOK, ok)}}
			result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
			if !result.Committed || writer.Code != http.StatusOK || doer.calls != 2 || state.learned != 1 || effects.failovers != 0 {
				t.Fatalf("committed=%v status=%d calls=%d state=%+v effects=%+v, want one lesson, one in-place retry, then the 200", result.Committed, writer.Code, doer.calls, state, effects)
			}
		})
	}
}

// TestExecutorTranslatedContextOverflowRetriesLargerTargets: a context
// overflow the vendor spelled its own way still retries on larger-context
// targets, and only when there are any.
func TestExecutorTranslatedContextOverflowRetriesLargerTargets(t *testing.T) {
	overflow := provider.Translation{Fault: provider.FaultContextOverflow}
	larger := []configdomain.RouteTarget{{Provider: "wide", Model: "wide"}}

	attempt, _ := testAttempt(onStatus(overflow, http.StatusBadRequest), "{}", Policy{ContextRetry: func() []configdomain.RouteTarget { return larger }})
	effects := &executorEffects{}
	result := (Executor{Client: &sequenceDoer{responses: []*http.Response{testResponse(http.StatusBadRequest, `vendor wording`)}}, Effects: effects}).Execute(attempt)
	if result.Committed || len(result.Retried) != 1 || result.Retried[0] != larger[0] || effects.failovers != 1 {
		t.Fatalf("result=%+v effects=%+v, want the larger-context targets", result, effects)
	}

	attempt, writer := testAttempt(onStatus(overflow, http.StatusBadRequest), "{}", Policy{})
	result = (Executor{Client: &sequenceDoer{responses: []*http.Response{testResponse(http.StatusBadRequest, `vendor wording`)}}, Effects: effects}).Execute(attempt)
	if !result.Committed || writer.Code != http.StatusBadRequest {
		t.Fatalf("without a larger target: committed=%v status=%d, want the answer passed through", result.Committed, writer.Code)
	}
}

// TestDecideRateLimit takes the horizon from the translation first, then from
// the rules that name no vendor (Retry-After, the generic reset-hint grammar,
// the kind's scheduling default).
func TestDecideRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	scheduling := configdomain.Scheduling{RateLimitBackoff: "60s", QuotaCooldown: "2h"}

	if got := DecideRateLimit(provider.Translation{Fault: provider.FaultRateLimited, Limit: provider.LimitConcurrency, ConcurrencyLimit: 7}, UpstreamReply{Status: 429}, now, scheduling, 3); got != (RateLimitDecision{Until: now, Kind: RateLimitConcurrency, ConcurrencyLimit: 7, ConcurrencyInflight: 3}) {
		t.Errorf("stated concurrency limit = %+v", got)
	}
	quota := provider.Translation{Fault: provider.FaultRateLimited, Limit: provider.LimitQuota}
	if got := DecideRateLimit(quota, UpstreamReply{Status: 402}, now, scheduling, 0); got != (RateLimitDecision{Kind: RateLimitQuota, Until: now.Add(2 * time.Hour)}) {
		t.Errorf("quota default = %+v", got)
	}
	reset := now.Add(90 * time.Minute)
	if got := DecideRateLimit(provider.Translation{Fault: provider.FaultRateLimited, Limit: provider.LimitQuota, ResetAt: reset}, UpstreamReply{Status: 402}, now, scheduling, 0); got != (RateLimitDecision{Kind: RateLimitQuota, Until: reset}) {
		t.Errorf("vendor-stated reset = %+v", got)
	}
	if got := DecideRateLimit(quota, UpstreamReply{Status: 402, Header: http.Header{"Retry-After": []string{"120"}}}, now, scheduling, 0); got != (RateLimitDecision{Kind: RateLimitQuota, Until: now.Add(2 * time.Minute)}) {
		t.Errorf("Retry-After outranks the default = %+v", got)
	}
	// An unqualified rate limit leaves the kind to the common rules.
	if got := DecideRateLimit(provider.Translation{Fault: provider.FaultRateLimited}, UpstreamReply{Status: 429, Body: []byte(`{"error":{"code":"insufficient_quota"}}`)}, now, scheduling, 0); got.Kind != RateLimitQuota {
		t.Errorf("common quota code = %+v", got)
	}
	if got := DecideRateLimit(provider.Translation{Fault: provider.FaultRateLimited}, UpstreamReply{Status: 429, Body: []byte(`slow down`)}, now, scheduling, 0); got != (RateLimitDecision{Kind: RateLimitTransient, Until: now.Add(60 * time.Second)}) {
		t.Errorf("plain 429 = %+v", got)
	}
}
