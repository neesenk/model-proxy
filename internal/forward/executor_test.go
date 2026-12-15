package forward

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/protocol"
	"model-proxy/internal/provider"
)

type executorTestProvider struct {
	refreshes int
	authErr   error
	// refreshErr, when set, is what Refresh returns — the 401-then-failed-
	// refresh path (the credential is rejected again and the account is
	// denied, not retried).
	refreshErr error
}

func (p *executorTestProvider) AuthHeaders(*http.Request) error { return p.authErr }
func (p *executorTestProvider) Refresh() error                  { p.refreshes++; return p.refreshErr }
func (p *executorTestProvider) RewriteRequest(url string, body []byte, _ string) (string, []byte) {
	return url, body
}
func (*executorTestProvider) FetchModels(context.Context) ([]string, error) { return nil, nil }
func (*executorTestProvider) Quota() (*provider.QuotaSnapshot, error)       { return nil, nil }
func (*executorTestProvider) ProbeRequest(string) provider.ProbeRequest {
	return provider.ProbeRequest{}
}
func (*executorTestProvider) ExtraHeaders(*http.Request, []byte, string, string) {}
func (*executorTestProvider) FilterModelIDs(ids []string) ([]string, []string)   { return ids, nil }

type sequenceDoer struct {
	responses []*http.Response
	// errors, when non-nil at a call index, makes that call fail with the
	// error instead of returning the (then unused) response slot.
	errors []error
	bodies [][]byte
	calls  int
}

func (d *sequenceDoer) Do(request *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(request.Body)
	d.bodies = append(d.bodies, body)
	var err error
	if d.calls < len(d.errors) {
		err = d.errors[d.calls]
	}
	response := d.responses[d.calls]
	d.calls++
	if err != nil {
		return nil, err
	}
	return response, nil
}

type executorState struct {
	failures, modelFailures, releases, success, rateLimits, learned int
	// gatewayRefusals counts RecordGatewayRefusal — the edge/WAF 403 streak
	// that opens the circuit on its own (never a failure, never a credential).
	gatewayRefusals   int
	wireMisses        int
	rateLimitDecision RateLimitDecision
	denials           []recordedDenial
}

// recordedDenial is one credential denial the executor reported to the state
// port (State.RecordCredentialDenied).
type recordedDenial struct {
	provider string
	kind     CredentialDenialKind
	evidence string
}

func (*executorState) ModelLocked(configdomain.RouteTarget, time.Time) bool { return false }
func (*executorState) TakeHalfOpenSlot(string) bool                         { return true }
func (s *executorState) ReleaseHalfOpenSlot(string)                         { s.releases++ }
func (s *executorState) RecordSuccess(configdomain.RouteTarget)             { s.success++ }
func (s *executorState) RecordFailure(string)                               { s.failures++ }
func (s *executorState) RecordGatewayRefusal(string)                        { s.gatewayRefusals++ }
func (s *executorState) RecordModelFailure(configdomain.RouteTarget)        { s.modelFailures++ }
func (s *executorState) RecordCredentialDenied(provider string, kind CredentialDenialKind, evidence []byte) {
	s.denials = append(s.denials, recordedDenial{provider: provider, kind: kind, evidence: string(evidence)})
}
func (s *executorState) RecordRateLimit(_ string, decision RateLimitDecision) {
	s.rateLimits++
	s.rateLimitDecision = decision
}
func (s *executorState) NoteWireResponsesMiss(configdomain.RouteTarget)          { s.wireMisses++ }
func (*executorState) TakeInflight(string) (InflightSlot, bool)                  { return InflightSlot{}, true }
func (*executorState) ReleaseInflight(InflightSlot, InflightOutcome) (int, bool) { return 0, false }
func (s *executorState) RecordConcurrencyLimit(_ string, decision RateLimitDecision) (int, bool) {
	s.learned++
	s.rateLimitDecision = decision
	return decision.ConcurrencyLimit, true
}
func (*executorState) NoteConcurrencyRefusal(string, int, time.Duration) time.Duration { return 0 }

type executorEffects struct {
	failovers, failures, rateLimits, logs, commits int
	lastCommit                                     AttemptDTO
}

func (effects *executorEffects) Failover(configdomain.RouteTarget)    { effects.failovers++ }
func (effects *executorEffects) Failure(configdomain.RouteTarget)     { effects.failures++ }
func (effects *executorEffects) RateLimited(configdomain.RouteTarget) { effects.rateLimits++ }
func (effects *executorEffects) LogAttempt(AttemptDTO)                { effects.logs++ }
func (*executorEffects) CaptureResponse(body io.ReadCloser, _ AttemptDTO) io.ReadCloser {
	return body
}
func (*executorEffects) CaptureUsage(
	body io.ReadCloser,
	_ AttemptDTO,
	_ func(Usage),
) io.ReadCloser {
	return body
}
func (effects *executorEffects) Committed(attempt AttemptDTO) {
	effects.commits++
	effects.lastCommit = attempt
}

type executorResponses struct {
	jsonRecords int
	sseRecords  int
	body        []byte
}

func (responses *executorResponses) RecordJSON(_ string, _ []any, body []byte) bool {
	responses.jsonRecords++
	responses.body = append([]byte(nil), body...)
	return true
}

func (responses *executorResponses) RecordSSE(_ string, _ []any, body []byte) bool {
	responses.sseRecords++
	responses.body = append([]byte(nil), body...)
	return true
}

func testResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewBufferString(body))}
}
func testAttempt(provider provider.Provider, body string, policy Policy) (Attempt, *httptest.ResponseRecorder) {
	writer := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	plan := NewPlan(PlanInput{Target: configdomain.RouteTarget{Provider: "upstream", Model: "model"}, ProviderConfig: configdomain.Provider{Provider: "test", OpenAIBaseURL: "https://upstream.test"}, Provider: provider, ClientProtocol: protocol.OpenAI, BackendProtocol: protocol.OpenAI, ClientPath: "/v1/chat/completions"})
	return NewAttempt(Runtime{}, plan, Exchange{Request: request, Writer: writer, Body: []byte(body)}, Scope{}, policy), writer
}

func TestExecutorRetries401Then200(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, writer := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{responses: []*http.Response{testResponse(401, "no"), testResponse(200, `{"ok":true}`)}}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || doer.calls != 2 || provider.refreshes != 1 || state.success != 1 ||
		state.failures != 0 || effects.failures != 0 || effects.failovers != 0 ||
		effects.logs != 1 || effects.commits != 1 || writer.Code != 200 {
		t.Fatalf("result=%+v calls=%d refresh=%d state=%+v effects=%+v status=%d",
			result, doer.calls, provider.refreshes, state, effects, writer.Code)
	}
}

func TestExecutorExhausted401RecordsFailoverWithoutFailureMetric(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{responses: []*http.Response{
		testResponse(http.StatusUnauthorized, "first"),
		testResponse(http.StatusUnauthorized, "second"),
	}}
	state := &executorState{}
	effects := &executorEffects{}

	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)

	if result.Committed || result.Outcome != OutcomeFailedHard ||
		doer.calls != 2 || provider.refreshes != 1 ||
		state.failures != 1 || state.success != 0 || state.rateLimits != 0 ||
		effects.failovers != 1 || effects.failures != 0 || effects.rateLimits != 0 ||
		effects.logs != 0 || effects.commits != 0 {
		t.Fatalf("result=%+v calls=%d refresh=%d state=%+v effects=%+v",
			result, doer.calls, provider.refreshes, state, effects)
	}
	// The terminal 401 must carry the upstream's denial body as the leg's
	// failure evidence (same peek discipline as 429/5xx) — a bare 401 with an
	// empty body leaves the Requests page nothing to explain the failover.
	if result.AttemptStatus != http.StatusUnauthorized {
		t.Errorf("AttemptStatus = %d, want 401", result.AttemptStatus)
	}
	if body := string(result.AttemptBody); body != "second" {
		t.Errorf("AttemptBody = %q, want the second (terminal) 401 body", body)
	}
}

// TestExecutor401WithFailedRefreshDeniesWithoutRetry: a 401 whose auth refresh
// FAILS is terminal on this target — no second dispatch (the refreshed request
// would be the same rejected credential) — and the account is reported as
// credential-denied with the upstream's own body as evidence: the denial is
// what the credential banner and the Accounts page read (the quota poller
// alone never saw step-plan's lapsed plan). The circuit still ticks and the
// caller still fails over, but the failure metric stays untouched, exactly
// like an exhausted refresh. The refresh failure itself is logged.
func TestExecutor401WithFailedRefreshDeniesWithoutRetry(t *testing.T) {
	logs := captureLogs(t)
	provider := &executorTestProvider{refreshErr: errors.New("refresh denied")}
	attempt, _ := testAttempt(provider, `{"model":"model"}`, Policy{})
	doer := &sequenceDoer{responses: []*http.Response{
		testResponse(http.StatusUnauthorized, `{"error":{"message":"session expired"}}`),
	}}
	state := &executorState{}
	effects := &executorEffects{}

	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)

	if result.Committed || result.Outcome != OutcomeFailedHard ||
		doer.calls != 1 || provider.refreshes != 1 ||
		state.failures != 1 || state.success != 0 || state.rateLimits != 0 ||
		effects.failovers != 1 || effects.failures != 0 || effects.commits != 0 {
		t.Fatalf("result=%+v calls=%d refresh=%d state=%+v effects=%+v — a failed refresh must not redispatch",
			result, doer.calls, provider.refreshes, state, effects)
	}
	if result.AttemptStatus != http.StatusUnauthorized ||
		!bytes.Contains(result.AttemptBody, []byte("session expired")) {
		t.Errorf("leg evidence = status %d body %q, want the observed 401 with the upstream's denial body",
			result.AttemptStatus, result.AttemptBody)
	}
	if len(state.denials) != 1 {
		t.Fatalf("credential denials = %+v, want exactly one", state.denials)
	}
	denial := state.denials[0]
	if denial.provider != "upstream" || denial.kind != DenialAuth ||
		!strings.Contains(denial.evidence, "session expired") {
		t.Errorf("denial = %+v, want upstream/DenialAuth carrying the upstream's denial body", denial)
	}
	if !strings.Contains(logs.String(), "auth refresh failed") ||
		!strings.Contains(logs.String(), "refresh denied") {
		t.Errorf("serve.log lacks the refresh-failure evidence:\n%s", logs.String())
	}
}

func TestExecutorDeveloperRoleRetryDoesNotConsume401Retry(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{"model":"model","messages":[{"role":"developer","content":"sys"}]}`, Policy{LastTarget: true})
	doer := &sequenceDoer{responses: []*http.Response{testResponse(400, `{"error":{"message":"messages.role: invalid developer role"}}`), testResponse(401, "no"), testResponse(200, "ok")}}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || doer.calls != 3 || provider.refreshes != 1 ||
		state.failures != 0 || effects.failures != 0 || effects.failovers != 0 ||
		bytes.Contains(doer.bodies[1], []byte(`"developer"`)) ||
		bytes.Contains(doer.bodies[2], []byte(`"developer"`)) {
		t.Fatalf("result=%+v calls=%d refresh=%d state=%+v effects=%+v retry2=%s retry3=%s",
			result, doer.calls, provider.refreshes, state, effects, doer.bodies[1], doer.bodies[2])
	}
}

func TestExecutorContextOverflowOnlyAbandonsForLargerTarget(t *testing.T) {
	provider := &executorTestProvider{}
	state := &executorState{}
	attempt, writer := testAttempt(provider, `{}`, Policy{LastTarget: true, ContextRetry: func() []configdomain.RouteTarget { return nil }})
	effects := &executorEffects{}
	result := (Executor{
		Client: &sequenceDoer{responses: []*http.Response{testResponse(400, `context_length_exceeded`)}}, State: state, Effects: effects,
	}).Execute(attempt)
	if !result.Committed || writer.Code != 400 {
		t.Fatalf("empty retry must commit: %+v status=%d", result, writer.Code)
	}
	attempt, _ = testAttempt(provider, `{}`, Policy{ContextRetry: func() []configdomain.RouteTarget { return []configdomain.RouteTarget{{Provider: "larger"}} }})
	effects = &executorEffects{}
	result = (Executor{
		Client: &sequenceDoer{responses: []*http.Response{testResponse(400, `context_length_exceeded`)}}, State: state, Effects: effects,
	}).Execute(attempt)
	if result.Committed || len(result.Retried) != 1 || effects.failovers != 1 || effects.failures != 0 {
		t.Fatalf("larger retry = %+v effects=%+v", result, effects)
	}
}

func TestExecutorVerdict404DoesNotLockModel(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{}`, Policy{})
	plan := attempt.Plan()
	plan.viaResponsesVerdict = true
	attempt = NewAttempt(attempt.Runtime(), plan, attempt.Exchange(), attempt.Scope(), attempt.Policy())
	state := &executorState{}
	result := (Executor{Client: &sequenceDoer{responses: []*http.Response{testResponse(404, "missing")}}, State: state}).Execute(attempt)
	if result.Committed || state.wireMisses != 1 || state.modelFailures != 0 {
		t.Fatalf("verdict 404 = %+v misses=%d locks=%d", result, state.wireMisses, state.modelFailures)
	}
	attempt, _ = testAttempt(provider, `{}`, Policy{})
	state = &executorState{}
	(Executor{Client: &sequenceDoer{responses: []*http.Response{testResponse(404, "missing")}}, State: state}).Execute(attempt)
	if state.modelFailures != 1 {
		t.Fatalf("ordinary 404 locks=%d", state.modelFailures)
	}
}

func TestExecutor429And5xxFailover(t *testing.T) {
	provider := &executorTestProvider{}
	for _, status := range []int{429, 503} {
		attempt, _ := testAttempt(provider, `{}`, Policy{})
		state := &executorState{}
		effects := &executorEffects{}
		response := testResponse(status, "err")
		if status == 429 {
			response.Header.Set("Retry-After", "120")
		}
		before := time.Now()
		result := (Executor{
			Client: &sequenceDoer{responses: []*http.Response{response}}, State: state, Effects: effects,
		}).Execute(attempt)
		after := time.Now()
		if result.Committed || effects.failovers != 1 ||
			(status == 429 && (result.Outcome != OutcomeRateLimited || state.rateLimits != 1 ||
				effects.rateLimits != 1 || effects.failures != 0 || state.rateLimitDecision.Kind != RateLimitTransient ||
				state.rateLimitDecision.Until.Before(before.Add(120*time.Second)) ||
				state.rateLimitDecision.Until.After(after.Add(120*time.Second)))) ||
			(status == 503 && (result.Outcome != OutcomeFailedHard || state.failures != 1 || effects.failures != 1 ||
				effects.rateLimits != 0 || state.rateLimits != 0)) {
			t.Fatalf("status %d result=%+v state=%+v effects=%+v", status, result, state, effects)
		}
	}
}

// kimi-code answers the exhausted 5-hour coding-plan window with 403
// "You've reached your 5-hour usage limit" — that body must route into the
// reactive rate-limit cooldown + failover path (same as 429), not the
// plain-4xx commit that keeps dispatching into the dead account.
func assertExecutorQuotaRateLimit(t *testing.T, tr provider.ErrorTranslator, status int, body, wantSubstr string) {
	t.Helper()
	attempt, _ := testAttempt(dialect(tr), `{}`, Policy{})
	state, effects := &executorState{}, &executorEffects{}
	before := time.Now()
	result := (Executor{
		Client: &sequenceDoer{responses: []*http.Response{testResponse(status, body)}}, State: state, Effects: effects,
	}).Execute(attempt)
	if result.Committed || result.Outcome != OutcomeRateLimited || state.rateLimits != 1 ||
		effects.rateLimits != 1 || effects.failovers != 1 || effects.failures != 0 ||
		state.rateLimitDecision.Kind != RateLimitQuota ||
		state.rateLimitDecision.Until.Before(before) {
		t.Fatalf("%d quota result=%+v state=%+v effects=%+v", status, result, state, effects)
	}
	if result.AttemptStatus != status || !bytes.Contains(result.AttemptBody, []byte(wantSubstr)) {
		t.Errorf("%d quota leg evidence: status=%d body=%q", status, result.AttemptStatus, result.AttemptBody)
	}
}

type concurrencyLimitTranslator struct{}

func (concurrencyLimitTranslator) TranslateError(reply provider.UpstreamReply) (provider.Translation, bool) {
	if reply.Status == http.StatusServiceUnavailable {
		return provider.Translation{
			Fault:            provider.FaultRateLimited,
			Limit:            provider.LimitConcurrency,
			ConcurrencyLimit: 3,
		}, true
	}
	return provider.Translation{}, false
}

func TestExecutor_Non429ConcurrencyRateLimitCallsRecordConcurrencyLimit(t *testing.T) {
	attempt, _ := testAttempt(dialect(concurrencyLimitTranslator{}), `{}`, Policy{})
	state, effects := &executorState{}, &executorEffects{}
	result := (Executor{
		Client: &sequenceDoer{responses: []*http.Response{testResponse(http.StatusServiceUnavailable, `{"error":"too many concurrent requests"}`)}},
		State:  state, Effects: effects,
	}).Execute(attempt)
	if result.Committed || result.Outcome != OutcomeRateLimited {
		t.Fatalf("result = %+v, want uncommitted OutcomeRateLimited", result)
	}
	if state.learned != 1 {
		t.Fatalf("state.learned = %d, want 1 (RecordConcurrencyLimit must be called for non-429 RateLimitConcurrency)", state.learned)
	}
	if state.rateLimits != 0 {
		t.Fatalf("state.rateLimits = %d, want 0 (RecordRateLimit must NOT be called for RateLimitConcurrency)", state.rateLimits)
	}
	if state.rateLimitDecision.Kind != RateLimitConcurrency || state.rateLimitDecision.ConcurrencyLimit != 3 {
		t.Fatalf("rateLimitDecision = %+v, want Kind=concurrency Limit=3", state.rateLimitDecision)
	}
	if effects.rateLimits != 1 || effects.failovers != 1 || effects.failures != 0 {
		t.Fatalf("effects = %+v, want rateLimits=1 failovers=1 failures=0", effects)
	}
}

func TestExecutor403QuotaBodyRateLimits(t *testing.T) {
	body := `{"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends. To continue now, purchase extra usage or upgrade your plan: https://www.kimi.com/membership/subscription?tab=quota"}}`
	assertExecutorQuotaRateLimit(t, provider.KimiCodeErrorTranslator{}, 403, body, "usage limit")
}

// step-plan answers its spent Credit 月池 with a 402 whose body proves it —
// two shapes on record (docs/backend-contracts.md, StepFun Step Plan) — and
// its translator turns either into the common quota rate limit: reactive
// cooldown + failover instead of committing the raw denial. The second shape
// is the 2026-12-07 incident: 1,487 of these were committed raw in one
// morning while the route's sibling account served it.
func TestExecutor402QuotaBodyRateLimits(t *testing.T) {
	shapes := map[string]string{
		"quota_exceeded":      `{"error":{"type":"quota_exceeded","message":"Step Plan credit exhausted. Purchase a booster pack or wait for the monthly reset."}}`,
		"insufficient_credit": `{"error":{"message":"you have no left credit for step plan","type":"insufficient_credit"}}`,
	}
	for name, body := range shapes {
		t.Run(name, func(t *testing.T) {
			assertExecutorQuotaRateLimit(t, provider.StepPlanErrorTranslator{}, 402, body, body)
		})
	}
}

// OpenRouter answers credit exhaustion with 402 error.metadata.limit_source
// (openrouter_credits / openrouter_key_limit /
// openrouter_in_flight_budget) — the body-proven quota rule must catch that
// shape too (backend-contracts.md), or the raw 402 keeps committing with no
// cooldown and no failover.
func TestExecutor402OpenRouterLimitSourceRateLimits(t *testing.T) {
	body := `{"error":{"message":"Not enough credits: 0.05 required, but only 0.02 remaining. Please add more credits and try again.","code":402,"metadata":{"limit_source":"openrouter_credits"}}}`
	assertExecutorQuotaRateLimit(t, provider.OpenRouterErrorTranslator{}, 402, body, "limit_source")
}

// aqp (compass) answers a project out of budget with 402 and a retcode
// envelope that spells none of the quota markers — "Project: <id>, no
// available budget" (2026-12-01 00:03:05, committed raw to a batch client
// while the route's other accounts served it). The body-proven quota
// rule must catch that shape too: reactive cooldown + failover, not the raw
// denial.
func TestExecutor402AqpBudgetBodyRateLimits(t *testing.T) {
	body := `{"retcode":40200,"message":"Project: 0123456789abcdef0123456789abcdef, no available budget"}`
	assertExecutorQuotaRateLimit(t, provider.AqpErrorTranslator{}, 402, body, "no available budget")
}

// A 402 without quota proof in the body must keep the generic path: committed
// to the client as-is, no cooldown, no failover (payment-required is not
// inherently quota exhaustion).
func TestExecutor402PlainBodyCommits(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{}`, Policy{})
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{
		Client: &sequenceDoer{responses: []*http.Response{testResponse(402, `{"error":{"message":"payment required"}}`)}}, State: state, Effects: effects,
	}).Execute(attempt)
	if !result.Committed || state.rateLimits != 0 || effects.rateLimits != 0 || effects.failovers != 0 {
		t.Fatalf("402 plain result=%+v state=%+v effects=%+v", result, state, effects)
	}
}

// A 403 without quota proof in the body must keep the generic path: committed
// to the client as-is, no cooldown, no failover (intentional-behaviors #3).
func TestExecutor403PlainBodyCommits(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{}`, Policy{})
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{
		Client: &sequenceDoer{responses: []*http.Response{testResponse(403, `{"error":"forbidden"}`)}}, State: state, Effects: effects,
	}).Execute(attempt)
	if !result.Committed || state.rateLimits != 0 || effects.rateLimits != 0 || effects.failovers != 0 {
		t.Fatalf("plain 403 result=%+v state=%+v effects=%+v", result, state, effects)
	}
}

func TestExecutor451ContentRefusalFailsOverAndLastCommits(t *testing.T) {
	body := `{"error":{"message":"The content you provided or machine outputted is blocked.","type":"censorship_blocked"}}`

	// Non-last candidate: fails over cleanly with zero circuit/cooldown/failure accounting.
	attempt, _ := testAttempt(dialect(provider.StepPlanErrorTranslator{}), `{}`, Policy{LastTarget: false})
	state := &executorState{}
	effects := &executorEffects{}
	res := (Executor{
		Client: &sequenceDoer{responses: []*http.Response{testResponse(http.StatusUnavailableForLegalReasons, body)}}, State: state, Effects: effects,
	}).Execute(attempt)
	if res.Committed || res.Outcome != OutcomeFailedHard || res.AttemptStatus != http.StatusUnavailableForLegalReasons {
		t.Fatalf("non-last 451 result=%+v, want OutcomeFailedHard 451", res)
	}
	if effects.failovers != 1 || state.failures != 0 || state.rateLimits != 0 || effects.failures != 0 || effects.rateLimits != 0 {
		t.Fatalf("non-last 451 accounting state=%+v effects=%+v, want failover only (zero blame)", state, effects)
	}

	// Last candidate: commits the raw 451 straight to the client without account blame.
	lastAttempt, rec := testAttempt(dialect(provider.StepPlanErrorTranslator{}), `{}`, Policy{LastTarget: true})
	lastState := &executorState{}
	lastEffects := &executorEffects{}
	lastRes := (Executor{
		Client: &sequenceDoer{responses: []*http.Response{testResponse(http.StatusUnavailableForLegalReasons, body)}}, State: lastState, Effects: lastEffects,
	}).Execute(lastAttempt)
	if !lastRes.Committed || rec.Code != http.StatusUnavailableForLegalReasons || rec.Body.String() != body {
		t.Fatalf("last 451 res=%+v code=%d body=%q, want committed raw 451", lastRes, rec.Code, rec.Body.String())
	}
	if lastState.failures != 0 || lastState.rateLimits != 0 || lastEffects.failovers != 0 {
		t.Fatalf("last 451 accounting state=%+v effects=%+v, want zero account blame", lastState, lastEffects)
	}
}

func TestExecutor403FailureScope(t *testing.T) {
	const nginx = "<html>\n<head><title>403 Forbidden</title></head>\n<body>\n<center><h1>403 Forbidden</h1></center>\n<hr><center>nginx</center>\n</body>\n</html>"
	// 2026-11-23 compass WAF incident: the gateway answered every shopee/aqp
	// call with the stock nginx denial page over CRLF line endings (146
	// bytes, observed verbatim in the request log) while the deployed build
	// committed 2056 of them as terminal 403s. Both line-ending shapes of the
	// same document must keep classifying as a gateway refusal.
	const nginxCRLF = "<html>\r\n<head><title>403 Forbidden</title></head>\r\n<body>\r\n<center><h1>403 Forbidden</h1></center>\r\n<hr><center>nginx</center>\r\n</body>\r\n</html>\r\n"
	const model = "<html><body>no access to model</body></html>"
	const gatewayDiagnostic = "upstream gateway refused the request"
	// A gateway refusal is accounted on the account's gateway-refusal streak
	// alone (refusals): it opens the circuit like a failure, only later, and
	// is never a failure, a model lock or a credential record — the refusal
	// is about the network path, not the key. The last candidate commits the
	// raw 403 (no failover effect) and still counts.
	cases := []struct {
		name, body, contentType, challenge string
		last, commit                       bool
		accountFailures, modelFailures     int
		refusals                           int
		evidence                           string
	}{
		{name: "stock gateway", body: nginx, contentType: "text/html", refusals: 1, evidence: gatewayDiagnostic},
		{name: "stock gateway CRLF (2026-11-23 compass WAF)", body: nginxCRLF, contentType: "text/html", refusals: 1, evidence: gatewayDiagnostic},
		{name: "gateway with wrong MIME", body: nginx, contentType: "application/json", refusals: 1, evidence: gatewayDiagnostic},
		{name: "last gateway", body: nginx, last: true, commit: true, refusals: 1},
		{name: "explicit challenge", body: "browser check", challenge: "challenge", refusals: 1, evidence: gatewayDiagnostic},
		{name: "model denial takes priority", body: model, challenge: "challenge", modelFailures: 1, evidence: model},
		{name: "last model denial", body: model, last: true, commit: true, modelFailures: 1},
		{name: "account disabled", body: `{"error":{"code":"account_disabled"}}`, accountFailures: 1, evidence: "upstream denied the account"},
		{name: "account deactivated", body: `{"error":{"code":"account_deactivated"}}`, accountFailures: 1, evidence: "upstream denied the account"},
		{name: "last account suspended", body: `{"error":{"code":"account_suspended"}}`, last: true, accountFailures: 1, evidence: "upstream denied the account"},
		{name: "generic HTML", body: "<html><title>403 Forbidden</title></html>", contentType: "text/html", commit: true},
		{name: "unknown resource", body: "<html>resource does not exist</html>", commit: true},
		{name: "incidental account code", body: `{"metadata":{"code":"account_disabled"}}`, commit: true},
		{name: "endpoint permission", body: `{"error":{"code":"permission_denied","message":"operation not supported by this endpoint"}}`, commit: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := &executorTestProvider{}
			attempt, writer := testAttempt(provider, "{}", Policy{LastTarget: tc.last})
			resp := testResponse(http.StatusForbidden, tc.body)
			resp.Header.Set("Content-Type", tc.contentType)
			resp.Header.Set("Cf-Mitigated", tc.challenge)
			state, effects := &executorState{}, &executorEffects{}
			result := (Executor{Client: &sequenceDoer{responses: []*http.Response{resp}}, State: state, Effects: effects}).Execute(attempt)
			if state.failures != tc.accountFailures || state.modelFailures != tc.modelFailures || state.gatewayRefusals != tc.refusals || state.rateLimits != 0 || effects.failures != 0 || provider.refreshes != 0 || len(state.denials) != tc.accountFailures {
				t.Fatalf("state=%+v effects=%+v refreshes=%d", state, effects, provider.refreshes)
			}
			if tc.commit {
				if !result.Committed || writer.Code != 403 || writer.Body.String() != tc.body || effects.commits != 1 || effects.failovers != 0 || state.releases != 1 {
					t.Fatalf("commit=%v status=%d body=%q effects=%+v releases=%d", result.Committed, writer.Code, writer.Body.String(), effects, state.releases)
				}
				return
			}
			if result.Committed || result.Outcome != OutcomeFailedHard || result.AttemptStatus != 403 || string(result.AttemptBody) != tc.evidence || effects.failovers != 1 || effects.commits != 0 || writer.Body.Len() != 0 || state.releases != 1-tc.accountFailures {
				t.Fatalf("result=%+v effects=%+v releases=%d", result, effects, state.releases)
			}
		})
	}
}

// TestExecutorLapsedPlanSubscriptionFailsOver pins the 2026-11-25 step-plan
// incident at the policy level. An account whose Step Plan subscription had
// lapsed answered every request shape with HTTP 400
// {"error":{"message":"you have no active step plan subscription",
// "type":"request_params_invalid"}} — a generic error type, the proof only in
// the message — and 11 terminal 400s reached the client while both sibling
// accounts served the same route. The sentence is step-plan's dialect: its
// translator proves it (TestStepPlanTranslateError pins the wording). What it
// then does is common policy: a lapsed subscription is an ACCOUNT fact, so one
// circuit tick + failover with no failure metric, like an exhausted 401 — the
// last candidate included, the account error is never passed through, and the
// upstream body rides along as the leg's evidence. The sentence is the
// evidence, not the status: the executor reads every failed answer's body
// before it judges it. A plan that merely excludes one model is the adjacent
// non-match: an ordinary 4xx commit with zero accounting.
func TestExecutorLapsedPlanSubscriptionFailsOver(t *testing.T) {
	const lapsed = `{"error":{"message":"you have no active step plan subscription","type":"request_params_invalid"}}`
	cases := []struct {
		name, body string
		status     int
		last       bool
		commit     bool
	}{
		{name: "lapsed subscription", body: lapsed, status: http.StatusBadRequest},
		{name: "last candidate", body: lapsed, status: http.StatusBadRequest, last: true},
		{name: "same sentence on 403", body: lapsed, status: http.StatusForbidden},
		{
			// Only a body the executor reads can carry the sentence: this
			// status was never read for evidence before, so the same answer
			// used to be an ordinary commit.
			name:   "same sentence on a status no rule used to read",
			body:   lapsed,
			status: http.StatusMethodNotAllowed,
		},
		{
			// An account fact outranks the model lock: a body carrying both
			// benches the account, never just the model.
			name:   "account fact outranks the model lock",
			body:   `{"error":{"message":"model not found: you have no active step plan subscription"}}`,
			status: http.StatusBadRequest,
		},
		{
			name:   "plan tier excludes the model",
			body:   `{"error":{"message":"your active step plan subscription does not include model step-5-preview","type":"request_params_invalid"}}`,
			status: http.StatusBadRequest,
			commit: true,
		},
		{name: "ordinary bad request", body: `{"error":{"message":"messages: invalid role","type":"request_params_invalid"}}`, status: http.StatusBadRequest, commit: true},
		{
			// An error body echoing request content is not a statement
			// about the account: only the envelope's own message counts.
			name:   "request content echoing the sentence",
			body:   `{"error":{"code":"request_params_invalid","message":"invalid user field"},"request":{"user":"no active step plan subscription"}}`,
			status: http.StatusBadRequest,
			commit: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := dialect(provider.StepPlanErrorTranslator{})
			attempt, writer := testAttempt(prov, "{}", Policy{LastTarget: tc.last})
			// The wire shape observed in the request log: a JSON error body
			// served as text/plain.
			resp := testResponse(tc.status, tc.body)
			resp.Header.Set("Content-Type", "text/plain; charset=utf-8")
			state, effects := &executorState{}, &executorEffects{}
			result := (Executor{Client: &sequenceDoer{responses: []*http.Response{resp}}, State: state, Effects: effects}).Execute(attempt)
			accountFailures := 1
			if tc.commit {
				accountFailures = 0
			}
			if state.failures != accountFailures || state.modelFailures != 0 || state.rateLimits != 0 || state.learned != 0 ||
				effects.failures != 0 || effects.rateLimits != 0 || prov.refreshes != 0 || len(state.denials) != accountFailures {
				t.Fatalf("state=%+v effects=%+v refreshes=%d", state, effects, prov.refreshes)
			}
			if tc.commit {
				if !result.Committed || writer.Code != tc.status || writer.Body.String() != tc.body || effects.commits != 1 || effects.failovers != 0 || state.releases != 1 {
					t.Fatalf("commit=%v status=%d body=%q effects=%+v releases=%d", result.Committed, writer.Code, writer.Body.String(), effects, state.releases)
				}
				return
			}
			if result.Committed || result.Outcome != OutcomeFailedHard || result.AttemptStatus != tc.status || string(result.AttemptBody) != tc.body ||
				state.denials[0].kind != DenialPlanInactive || state.denials[0].evidence != tc.body ||
				effects.failovers != 1 || effects.commits != 0 || writer.Body.Len() != 0 || state.releases != 0 {
				t.Fatalf("result=%+v denials=%+v effects=%+v releases=%d", result, state.denials, effects, state.releases)
			}
		})
	}

	// The narrowing: off its vendor the sentence is an ordinary 400 — the
	// common layer reads no vendor's wording.
	attempt, writer := testAttempt(&executorTestProvider{}, "{}", Policy{})
	state, effects := &executorState{}, &executorEffects{}
	result := (Executor{Client: &sequenceDoer{responses: []*http.Response{testResponse(http.StatusBadRequest, lapsed)}}, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || writer.Code != http.StatusBadRequest || writer.Body.String() != lapsed || state.failures != 0 || len(state.denials) != 0 || effects.failovers != 0 {
		t.Fatalf("off the vendor: committed=%v status=%d state=%+v effects=%+v, want an ordinary 4xx commit", result.Committed, writer.Code, state, effects)
	}
}

// TestExecutorQuotaProofOutranksSubscriptionAttribution: through step-plan's
// own translator a body that carries both a quota proof and the
// lapsed-subscription statement keeps the quota verdict — a rate-limit
// cooldown with a horizon, not a circuit tick.
func TestExecutorQuotaProofOutranksSubscriptionAttribution(t *testing.T) {
	attempt, writer := testAttempt(dialect(provider.StepPlanErrorTranslator{}), "{}", Policy{})
	body := `{"error":{"code":"quota_exceeded","message":"quota exceeded: you have no active step plan subscription"}}`
	state, effects := &executorState{}, &executorEffects{}
	result := (Executor{Client: &sequenceDoer{responses: []*http.Response{testResponse(http.StatusPaymentRequired, body)}}, State: state, Effects: effects}).Execute(attempt)
	if result.Committed || result.Outcome != OutcomeRateLimited || writer.Body.Len() != 0 {
		t.Fatalf("result=%+v, want the rate-limited outcome", result)
	}
	if state.rateLimits != 1 || state.rateLimitDecision.Kind != RateLimitQuota || state.failures != 0 || state.modelFailures != 0 {
		t.Errorf("state=%+v, want one quota cooldown and no circuit tick", state)
	}
	if effects.rateLimits != 1 || effects.failovers != 1 || effects.failures != 0 || effects.commits != 0 {
		t.Errorf("effects=%+v", effects)
	}
}

// TestExecutorRecordsCredentialDenialOnlyForAccountAttributions: the three
// account attributions (401 after refresh, account-disablement code, lapsed
// plan subscription) each report ONE credential denial to the state port —
// the record the operator surfaces (credential banner, Accounts pill,
// schedule badge) read, so a dead account cannot hide behind its siblings
// carrying the traffic. Every other failure class stays silent: a model
// denial, a quota cooldown, a gateway refusal, a 5xx or a pre-wire
// auth-layer failure is not something the operator must fix on the account
// (auth-layer failures are the quota poll's to report).
func TestExecutorRecordsCredentialDenialOnlyForAccountAttributions(t *testing.T) {
	const lapsed = `{"error":{"message":"you have no active step plan subscription","type":"request_params_invalid"}}`
	const disabled = `{"error":{"code":"account_disabled"}}`
	cases := []struct {
		name     string
		statuses []int
		bodies   []string
		authErr  error
		noImpl   bool
		// stepPlan: the body is step-plan's dialect, read through its real
		// translator.
		stepPlan     bool
		wantKind     CredentialDenialKind
		wantEvidence string
	}{
		{name: "lapsed plan subscription", statuses: []int{400}, bodies: []string{lapsed}, stepPlan: true, wantKind: DenialPlanInactive, wantEvidence: lapsed},
		{name: "account disabled", statuses: []int{403}, bodies: []string{disabled}, wantKind: DenialAccountDisabled, wantEvidence: disabled},
		{name: "401 after refresh", statuses: []int{401, 401}, bodies: []string{"first", "second"}, wantKind: DenialAuth, wantEvidence: "second"},
		{name: "5xx", statuses: []int{500}, bodies: []string{"boom"}},
		{name: "model denied", statuses: []int{404}, bodies: []string{"model not found"}},
		{name: "rate limited", statuses: []int{429}, bodies: []string{"slow down"}},
		{name: "quota denied", statuses: []int{402}, bodies: []string{`{"error":{"code":"insufficient_quota"}}`}},
		{name: "gateway refusal", statuses: []int{403}, bodies: []string{"<html><head><title>403 Forbidden</title></head><body><center><h1>403 Forbidden</h1></center><hr><center>nginx</center></body></html>"}},
		{name: "generic 403", statuses: []int{403}, bodies: []string{`{"error":{"message":"forbidden"}}`}},
		{name: "auth-layer failure", statuses: []int{200}, bodies: []string{"ok"}, authErr: errors.New("mint aqp key: HTTP 401: Session expired")},
		{name: "no provider implementation", statuses: []int{200}, bodies: []string{"ok"}, noImpl: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := &executorTestProvider{authErr: tc.authErr}
			var impl provider.Provider = prov
			if tc.stepPlan {
				impl = &vendorDialect{executorTestProvider: executorTestProvider{authErr: tc.authErr}, ErrorTranslator: provider.StepPlanErrorTranslator{}}
			}
			if tc.noImpl {
				impl = nil
			}
			attempt, _ := testAttempt(impl, "{}", Policy{})
			responses := make([]*http.Response, len(tc.statuses))
			for i := range responses {
				responses[i] = testResponse(tc.statuses[i], tc.bodies[i])
			}
			state, effects := &executorState{}, &executorEffects{}
			(Executor{Client: &sequenceDoer{responses: responses}, State: state, Effects: effects}).Execute(attempt)
			if tc.wantKind == "" {
				if len(state.denials) != 0 {
					t.Fatalf("denials = %+v, want none", state.denials)
				}
				return
			}
			if len(state.denials) != 1 {
				t.Fatalf("denials = %+v, want exactly one", state.denials)
			}
			if got := state.denials[0]; got.provider != "upstream" || got.kind != tc.wantKind || got.evidence != tc.wantEvidence {
				t.Fatalf("denial = %+v, want kind %q with the upstream evidence %q", got, tc.wantKind, tc.wantEvidence)
			}
		})
	}
}

// TestExecutorAuthLayerFailureKeepsObservedStatus pins the 2026-11-23 compass
// WAF behavior: while the gateway blocked it, every aqp call failed in
// AuthHeaders with "mint aqp key: HTTP 403: <html>" (521 legs over ~2h). The
// leg must fail over immediately, carry the auth endpoint's observed 403 (not
// the synthetic 502) with the error text as body evidence, and never dispatch
// an upstream request nor tick the failure circuit. When the error carries the
// gateway's refusal page it is the same network-path refusal as on the wire
// (2026-11-26): one tick on the gateway-refusal streak, logged as a gateway
// refusal — and still never a failure or a credential record.
func TestExecutorAuthLayerFailureKeepsObservedStatus(t *testing.T) {
	cases := []struct {
		name, body, wantLog string
		refusals            int
	}{
		{
			name: "a 403 that is not the gateway page",
			body: "<html>",
			// An auth failure with no gateway evidence keeps its meaning:
			// no accounting here at all (the quota poll reports credentials).
			wantLog: "[proto=openai provider=upstream] auth error: ",
		},
		{
			name: "the gateway's refusal page",
			// The live shape: the stock page flattened and cut at 200
			// bytes (display.Truncate), inside the server banner.
			body:     "<html> <head><title>403 Forbidden</title></head> <body> <center><h1>403 Forbidden</h1></center> <hr><center>nginx</cente...",
			refusals: 1,
			wantLog:  "[proto=openai provider=upstream] gateway refused at the auth layer: ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			provider := &executorTestProvider{authErr: fmt.Errorf("mint aqp key: %w: %s",
				provider.HTTPStatusError{Code: http.StatusForbidden}, tc.body)}
			attempt, writer := testAttempt(provider, "{}", Policy{})
			doer := &sequenceDoer{responses: []*http.Response{testResponse(200, "ok")}}
			state, effects := &executorState{}, &executorEffects{}
			result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
			if result.Committed || result.Outcome != OutcomeFailedHard || result.AttemptStatus != http.StatusForbidden ||
				!strings.Contains(string(result.AttemptBody), "mint aqp key") || result.Retried != nil {
				t.Fatalf("result=%+v", result)
			}
			if doer.calls != 0 {
				t.Fatalf("auth failure must not dispatch upstream, calls=%d", doer.calls)
			}
			if effects.failovers != 1 || effects.failures != 0 || effects.commits != 0 || provider.refreshes != 0 || writer.Body.Len() != 0 {
				t.Fatalf("effects=%+v refreshes=%d", effects, provider.refreshes)
			}
			if state.releases != 1 || state.failures != 0 || state.rateLimits != 0 || len(state.denials) != 0 {
				t.Fatalf("state=%+v", state)
			}
			if state.gatewayRefusals != tc.refusals {
				t.Fatalf("gateway refusals = %d, want %d", state.gatewayRefusals, tc.refusals)
			}
			assertLoggedOnce(t, logs.String(), tc.wantLog)
			if tc.refusals == 0 && strings.Contains(logs.String(), "gateway refused") {
				t.Fatalf("a non-gateway auth failure was logged as a gateway refusal:\n%s", logs.String())
			}
		})
	}
}

func TestExecutorCommitUsesShapedBody(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{"model":"model","messages":[{"role":"developer","content":"be brief"}]}`, Policy{LastTarget: true})
	doer := &sequenceDoer{responses: []*http.Response{testResponse(400, `messages.role: invalid developer role`), testResponse(200, "ok")}}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: &executorState{}, Effects: effects}).Execute(attempt)
	if !result.Committed || effects.commits != 1 || !bytes.Contains(effects.lastCommit.Body, []byte(`"system"`)) ||
		!bytes.Equal(doer.bodies[1], effects.lastCommit.Body) {
		t.Fatalf("commit body = %s effects=%+v", effects.lastCommit.Body, effects)
	}
}

func TestExecutorRecordsModeAdaptedResponsesStateOnce(t *testing.T) {
	provider := &executorTestProvider{}
	writer := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/responses", nil)
	plan := NewPlan(PlanInput{
		Target: configdomain.RouteTarget{Provider: "upstream", Model: "chat-model"},
		ProviderConfig: configdomain.Provider{
			Provider: "test", OpenAIBaseURL: "https://upstream.test",
		},
		Provider:        provider,
		ClientProtocol:  protocol.Responses,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/responses",
	})
	attempt := NewAttempt(
		Runtime{},
		plan,
		Exchange{
			Request: request,
			Writer:  writer,
			Body:    []byte(`{"model":"chat-model","stream":true,"messages":[]}`),
		},
		Scope{
			ResponsesHistory: []any{"history"},
			ResponsesSession: "session",
		},
		Policy{LastTarget: true},
	)
	responses := &executorResponses{}
	upstream := `{"id":"chat-1","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
	result := (Executor{
		Client:    &sequenceDoer{responses: []*http.Response{testResponse(http.StatusOK, upstream)}},
		State:     &executorState{},
		Responses: responses,
	}).Execute(attempt)
	if !result.Committed || responses.sseRecords != 1 || responses.jsonRecords != 0 {
		t.Fatalf("result=%+v responses=%+v", result, responses)
	}
	if !bytes.Contains(responses.body, []byte("response.completed")) ||
		!bytes.Equal(responses.body, writer.Body.Bytes()) {
		t.Fatalf("recorded=%q client=%q", responses.body, writer.Body.Bytes())
	}
}

// TestExecutorCommittedStreamedFlag: the committed attempt reports whether
// its answer streamed end to end — the upstream produced it incrementally
// AND the client body is that stream — because only then is TTFT the wait for
// the first token (the app folds it into the scheduling quality EWMA). Every
// buffered shape writes its first byte only once the whole answer exists: a
// non-stream upstream, a JSON answer expanded to SSE for a stream caller, a
// stream folded into JSON for a non-stream caller.
func TestExecutorCommittedStreamedFlag(t *testing.T) {
	streamCall := `{"model":"k3","stream":true,"messages":[]}`
	bufferedCall := `{"model":"k3","messages":[]}`
	cases := []struct {
		name        string
		clientProto protocol.Protocol
		clientBody  string
		upstream    string
		contentType string
		want        bool
	}{
		{name: "passthrough stream", clientProto: protocol.OpenAI, clientBody: streamCall, upstream: aliasChatSSE, contentType: "text/event-stream", want: true},
		{name: "passthrough buffered", clientProto: protocol.OpenAI, clientBody: bufferedCall, upstream: aliasChatCompletion, contentType: "application/json", want: false},
		{name: "stream caller, buffered upstream expanded to SSE", clientProto: protocol.Responses, clientBody: streamCall, upstream: aliasChatCompletion, contentType: "application/json", want: false},
		{name: "non-stream caller, streaming upstream folded to JSON", clientProto: protocol.Responses, clientBody: bufferedCall, upstream: aliasChatSSE, contentType: "text/event-stream", want: false},
		{name: "converted stream", clientProto: protocol.Responses, clientBody: streamCall, upstream: aliasChatSSE, contentType: "text/event-stream", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Same-name target and called model: no alias rewrite, so the
			// passthrough rows stay on the zero-copy path.
			attempt, writer := modelNormalizeAttempt(tc.clientProto, protocol.OpenAI, aliasTargetModel, aliasTargetModel, tc.clientBody)
			upstream := testResponse(http.StatusOK, tc.upstream)
			upstream.Header.Set("content-type", tc.contentType)
			effects := &executorEffects{}
			result := (Executor{
				Client:  &sequenceDoer{responses: []*http.Response{upstream}},
				State:   &executorState{},
				Effects: effects,
			}).Execute(attempt)
			if !result.Committed || writer.Code != http.StatusOK || effects.commits != 1 {
				t.Fatalf("result=%+v client status=%d commits=%d body=%s", result, writer.Code, effects.commits, writer.Body.String())
			}
			if got := effects.lastCommit.Streamed; got != tc.want {
				t.Fatalf("Streamed = %v, want %v (client body %q, upstream %s)", got, tc.want, writer.Body.Bytes()[:min(40, writer.Body.Len())], tc.contentType)
			}
		})
	}
}

// fastFailConnError builds the production error shape: *url.Error wrapping the
// connection-level sentinel, exactly what http.Client.Do surfaces when the
// peer severs an established connection mid-exchange.
func fastFailConnError(unwrapped error) error {
	return &url.Error{Op: "Post", URL: "https://upstream.test/v1/chat/completions", Err: unwrapped}
}

// TestExecutorRedispatchesFastFailConnThen200: one unexpected-EOF on an
// established connection is absorbed by a same-target redispatch — committed
// 200, two Do calls, and NO failure recorded (the breaker must not see the
// blip at all when the fresh connection succeeds).
func TestExecutorRedispatchesFastFailConnThen200(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, writer := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{
		errors:    []error{fastFailConnError(io.ErrUnexpectedEOF), nil},
		responses: []*http.Response{nil, testResponse(200, `{"ok":true}`)},
	}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || doer.calls != 2 || provider.refreshes != 0 ||
		state.success != 1 || state.failures != 0 || state.releases != 0 ||
		effects.failures != 0 || effects.failovers != 0 || effects.commits != 1 || writer.Code != 200 {
		t.Fatalf("result=%+v calls=%d state=%+v effects=%+v status=%d",
			result, doer.calls, state, effects, writer.Code)
	}
	if string(doer.bodies[0]) != string(doer.bodies[1]) {
		t.Fatalf("redispatch mutated the body: %q vs %q", doer.bodies[0], doer.bodies[1])
	}
}

// TestExecutorRedispatchesAddrNotAvailThen200: EADDRNOTAVAIL on an established
// connection's read (macOS: the connection's local address vanished — a default
// interface switch or a TUN adapter rebuild, 2026-12-04 18:08–18:22) is the
// same external-path hiccup as ECONNRESET: a fresh connection works, so one
// same-target redispatch must absorb it WITHOUT recording a failure. Treating
// it as a provider hard failure instead charged the circuit + failure metric
// and burned a cross-target failover hop for 92 requests that day — the waves
// at 18:18:43/18:20:04 landed after the network was already back.
func TestExecutorRedispatchesAddrNotAvailThen200(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, writer := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{
		errors:    []error{fastFailConnError(syscall.EADDRNOTAVAIL), nil},
		responses: []*http.Response{nil, testResponse(200, `{"ok":true}`)},
	}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || doer.calls != 2 || provider.refreshes != 0 ||
		state.success != 1 || state.failures != 0 || state.releases != 0 ||
		effects.failures != 0 || effects.failovers != 0 || effects.commits != 1 || writer.Code != 200 {
		t.Fatalf("result=%+v calls=%d state=%+v effects=%+v status=%d",
			result, doer.calls, state, effects, writer.Code)
	}
}

// TestExecutorRedispatchesGoAwayThen200: a server-initiated HTTP/2 GOAWAY
// (upstream connection recycle) takes the same fast-fail redispatch path —
// the stream was past LastStreamID, the server never processed the request,
// so one fresh-connection redispatch on the SAME target is safe. Observed
// live as periodic LastStreamID≈2000 ErrCode=NO_ERROR recycles killing every
// in-flight request at once (2026-10-14); without this, GOAWAY burned a
// failover hop plus a circuit tick for a routine connection recycle.
func TestExecutorRedispatchesGoAwayThen200(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, writer := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{
		errors: []error{
			fastFailConnError(goAwayTestError()),
			nil,
		},
		responses: []*http.Response{nil, testResponse(200, `{"ok":true}`)},
	}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || doer.calls != 2 || provider.refreshes != 0 ||
		state.success != 1 || state.failures != 0 ||
		effects.failures != 0 || effects.failovers != 0 || effects.commits != 1 || writer.Code != 200 {
		t.Fatalf("result=%+v calls=%d state=%+v effects=%+v status=%d",
			result, doer.calls, state, effects, writer.Code)
	}
}

// TestExecutorRedispatchesHTTP2ForceCloseThen200: the local HTTP/2 transport
// force-closes a client connection whose write side is dead, and every other
// in-flight stream on it fails with errClientConnForceClosed before any
// response header. That is the same external-path hiccup as the broken pipe
// that triggered it: one same-target redispatch on a fresh connection, and on
// success no failure is counted. Before this, one dead connection on
// 2026-12-07 12:35:09 cost 7 circuit ticks and 7 failover hops.
func TestExecutorRedispatchesHTTP2ForceCloseThen200(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, writer := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{
		errors: []error{
			fastFailConnError(errors.New("http2: client connection force closed via ClientConn.Close")),
			nil,
		},
		responses: []*http.Response{nil, testResponse(200, `{"ok":true}`)},
	}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || doer.calls != 2 || provider.refreshes != 0 ||
		state.success != 1 || state.failures != 0 ||
		effects.failures != 0 || effects.failovers != 0 || effects.commits != 1 || writer.Code != 200 {
		t.Fatalf("result=%+v calls=%d state=%+v effects=%+v status=%d",
			result, doer.calls, state, effects, writer.Code)
	}
}

// goAwayTestError reproduces the production error shape: *url.Error wrapping
// net/http's HTTP/2 goAwayError message verbatim as captured from the live
// daemon log (2026/10/15 00:10:32).
func goAwayTestError() error {
	return errors.New(`http2: server sent GOAWAY and closed the connection; LastStreamID=1999, ErrCode=NO_ERROR, debug=""`)
}

// TestExecutorFastFailConnTwiceCountsOnceAndFailsOver: when the redispatch
// also fast-fails, the whole exchange counts as ONE failure (not two) and the
// request fails over.
func TestExecutorFastFailConnTwiceCountsOnceAndFailsOver(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{
		errors: []error{
			fastFailConnError(io.ErrUnexpectedEOF),
			fastFailConnError(syscall.ECONNRESET),
		},
		responses: []*http.Response{nil, nil},
	}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if result.Committed || result.Outcome != OutcomeFailedHard || doer.calls != 2 ||
		state.failures != 1 || state.success != 0 ||
		effects.failovers != 1 || effects.failures != 1 || effects.commits != 0 {
		t.Fatalf("result=%+v calls=%d state=%+v effects=%+v",
			result, doer.calls, state, effects)
	}
}

// TestExecutorTimeoutErrorNotRedispatched: timeouts never take the fast-fail
// path — their wall-time budget is already spent, retrying would double the
// caller's wait. Single Do call, straight to failure + failover.
func TestExecutorTimeoutErrorNotRedispatched(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{
		errors:    []error{fastFailConnError(context.DeadlineExceeded)},
		responses: []*http.Response{nil},
	}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if result.Committed || result.Outcome != OutcomeFailedHard || doer.calls != 1 ||
		state.failures != 1 || effects.failovers != 1 || effects.failures != 1 {
		t.Fatalf("result=%+v calls=%d state=%+v effects=%+v",
			result, doer.calls, state, effects)
	}
}

// TestExecutorFastFailConnDoesNotConsume401Slot: the redispatch is an
// independent retry slot — a connection blip followed by a stale-key 401 still
// gets its refresh retry, and the request commits.
func TestExecutorFastFailConnDoesNotConsume401Slot(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, writer := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
	doer := &sequenceDoer{
		errors: []error{
			fastFailConnError(io.ErrUnexpectedEOF),
			nil,
			nil,
		},
		responses: []*http.Response{
			nil,
			testResponse(401, "stale key"),
			testResponse(200, `{"ok":true}`),
		},
	}
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || doer.calls != 3 || provider.refreshes != 1 ||
		state.success != 1 || state.failures != 0 || effects.commits != 1 || writer.Code != 200 {
		t.Fatalf("result=%+v calls=%d refresh=%d state=%+v effects=%+v status=%d",
			result, doer.calls, provider.refreshes, state, effects, writer.Code)
	}
}

// 2xx + HTML is a relay/WAW fake success: it must fail over with 5xx-style
// provider accounting (breaker tick, failure metric, failover effect) instead
// of committing markup to the client. Both detection arms — Content-Type
// text/html and a JSON-typed body that opens with an HTML prefix.
func TestExecutorFakeAPIReplyFailsOver(t *testing.T) {
	loginPage := "<!DOCTYPE html><html><head><title>Sign in to relay</title></head><body>login</body></html>"
	cases := []struct {
		name        string
		contentType string
		body        string
	}{
		{"content type html", "text/html; charset=utf-8", loginPage},
		{"html body with json content type", "application/json", loginPage},
	}
	for _, tc := range cases {
		provider := &executorTestProvider{}
		attempt, writer := testAttempt(provider, `{}`, Policy{LastTarget: true})
		response := testResponse(200, tc.body)
		response.Header.Set("Content-Type", tc.contentType)
		state := &executorState{}
		effects := &executorEffects{}
		result := (Executor{Client: &sequenceDoer{responses: []*http.Response{response}}, State: state, Effects: effects}).Execute(attempt)
		if result.Committed || result.Outcome != OutcomeFailedHard || result.AttemptStatus != http.StatusBadGateway ||
			state.failures != 1 || state.modelFailures != 0 || state.success != 0 ||
			effects.failures != 1 || effects.failovers != 1 || effects.commits != 0 ||
			writer.Body.Len() != 0 || !bytes.Contains(result.AttemptBody, []byte("Sign in to relay")) {
			t.Fatalf("%s: result=%+v state=%+v effects=%+v written=%q body=%q",
				tc.name, result, state, effects, writer.Body.String(), result.AttemptBody)
		}
	}
}

// The head peek must not disturb real commits: a plain JSON 200 still commits
// byte-identically, and a JSON body that merely mentions HTML later is not a
// verdict.
func TestExecutorRealAPIReplyCommitsAfterPeek(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, writer := testAttempt(provider, `{}`, Policy{LastTarget: true})
	body := `{"id":"x","choices":[{"message":{"content":"<html> docs"}}]}`
	response := testResponse(200, body)
	response.Header.Set("Content-Type", "application/json")
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{Client: &sequenceDoer{responses: []*http.Response{response}}, State: state, Effects: effects}).Execute(attempt)
	if !result.Committed || state.failures != 0 || effects.failovers != 0 || state.success != 1 ||
		writer.Code != 200 || writer.Body.String() != body {
		t.Fatalf("result=%+v state=%+v effects=%+v status=%d body=%q",
			result, state, effects, writer.Code, writer.Body.String())
	}
}

// A 5xx whose body proves a content refusal fails over WITHOUT provider
// failure accounting: no breaker tick, no failure metric — the account is
// healthy, the request content is the problem (magpie content-refusal bucket;
// its misreading once silently benched every account for days).
func TestExecutorContentRefusal5xxFailsOverWithoutCooldown(t *testing.T) {
	provider := &executorTestProvider{}
	attempt, _ := testAttempt(provider, `{}`, Policy{LastTarget: true})
	refusal := `{"error":{"message":"Output blocked by content filtering policy","type":"server_error"}}`
	state := &executorState{}
	effects := &executorEffects{}
	result := (Executor{
		Client:  &sequenceDoer{responses: []*http.Response{testResponse(http.StatusBadGateway, refusal)}},
		State:   state,
		Effects: effects,
	}).Execute(attempt)
	if result.Committed || result.Outcome != OutcomeFailedHard || result.AttemptStatus != http.StatusBadGateway ||
		state.failures != 0 || state.releases != 1 || effects.failures != 0 || effects.failovers != 1 ||
		!bytes.Equal(result.AttemptBody, []byte(refusal)) {
		t.Fatalf("result=%+v state=%+v effects=%+v", result, state, effects)
	}
}
