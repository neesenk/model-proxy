package forward

import (
	"net/http"
	"testing"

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
			name: "developer role is renamed and retried", status: http.StatusBadRequest,
			request:     `{"model":"m","messages":[{"role":"developer","content":"d"}]}`,
			translation: provider.Translation{Fault: provider.FaultDeveloperRole},
		},
		{
			name: "thinking is rewritten and retried", status: http.StatusBadRequest,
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
			if !result.Committed || writer.Code != http.StatusOK || doer.calls != 2 || effects.failovers != 0 {
				t.Fatalf("committed=%v status=%d calls=%d state=%+v effects=%+v, want one in-place retry, then the 200", result.Committed, writer.Code, doer.calls, state, effects)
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
