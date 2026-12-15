package forward

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/protocol"
	"model-proxy/internal/provider"
)

// inflightState is the executor state port backed by a real in-flight ledger
// and learned cap, so the executor's slot discipline is observed through the
// same contract the runtime Manager implements.
type inflightState struct {
	executorState
	cap      int
	inflight int
	// released records the outcome of every release, in order.
	released []InflightOutcome
	// notes records every RecordConcurrencyLimit call as {stated limit,
	// other requests in flight at dispatch}.
	notes []concurrencyNote
	// statedCap marks a cap the upstream stated; refusals records every
	// NoteConcurrencyRefusal as {other requests in flight, retry_wait} and
	// answers each with the base share of retry_wait.
	statedCap bool
	refusals  []refusalNote
}

type refusalNote struct {
	inflight  int
	retryWait time.Duration
}

type concurrencyNote struct{ limit, inflight int }

func (s *inflightState) TakeInflight(provider string) (InflightSlot, bool) {
	slot := InflightSlot{Provider: provider, Level: s.inflight}
	s.inflight++
	return slot, s.cap == 0 || slot.Level < s.cap
}

func (s *inflightState) ReleaseInflight(_ InflightSlot, outcome InflightOutcome) (int, bool) {
	s.inflight--
	s.released = append(s.released, outcome)
	return s.cap, false
}

// closedCircuitState is an inflightState whose half-open probe gate refuses.
type closedCircuitState struct{ *inflightState }

func (*closedCircuitState) TakeHalfOpenSlot(string) bool { return false }

func (s *inflightState) RecordConcurrencyLimit(_ string, decision RateLimitDecision) (int, bool) {
	s.notes = append(s.notes, concurrencyNote{limit: decision.ConcurrencyLimit, inflight: decision.ConcurrencyInflight})
	changed := true
	switch {
	case decision.ConcurrencyLimit > 0:
		changed = s.cap != decision.ConcurrencyLimit || !s.statedCap
		s.cap, s.statedCap = decision.ConcurrencyLimit, true
	case s.statedCap || decision.ConcurrencyInflight < 1:
		changed = false
	case s.cap == 0 || decision.ConcurrencyInflight < s.cap:
		s.cap = decision.ConcurrencyInflight
	}
	return s.cap, changed
}

func (s *inflightState) NoteConcurrencyRefusal(_ string, inflight int, retryWait time.Duration) time.Duration {
	s.refusals = append(s.refusals, refusalNote{inflight: inflight, retryWait: retryWait})
	return retryWait / 40
}

// hold occupies n slots of the account the way running requests would.
func (s *inflightState) hold(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, ok := s.TakeInflight("upstream"); !ok {
			t.Fatalf("holder %d refused on an account that must admit it", i)
		}
	}
}

// authFailAttempt is streamingGateAttempt against a provider whose auth
// layer fails, so the executor stops after taking its slot but before
// building the upstream request.
func authFailAttempt(t *testing.T) Attempt {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	plan := NewPlan(PlanInput{
		Target:          configdomain.RouteTarget{Provider: "upstream", Model: "model"},
		ProviderConfig:  configdomain.Provider{Provider: "test", OpenAIBaseURL: "https://upstream.test"},
		Provider:        &executorTestProvider{authErr: fmt.Errorf("mint aqp key: HTTP 401")},
		ClientProtocol:  protocol.OpenAI,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/chat/completions",
	})
	return NewAttempt(Runtime{}, plan,
		Exchange{Request: request, Writer: httptest.NewRecorder(), Body: []byte(`{"model":"model","stream":true,"messages":[]}`)},
		Scope{}, Policy{})
}

// TestExecutorSkipsSaturatedAccountBeforeDispatch: once an account's
// concurrency limit is learned, a request that would exceed it is refused
// before any network contact — the same pre-dispatch class as a model lock or
// an open circuit — and the refused take is still released. Before this the
// request was sent, the upstream answered 429, and the account was benched
// for the whole transient cooldown.
func TestExecutorSkipsSaturatedAccountBeforeDispatch(t *testing.T) {
	state := &inflightState{cap: 1}
	state.hold(t, 1)
	doer := &sequenceDoer{responses: []*http.Response{testResponse(http.StatusOK, `{"ok":true}`)}}
	result := (Executor{Client: doer, State: state}).Execute(streamingGateAttempt(t))
	if result.Committed || result.Outcome != OutcomeSkipped {
		t.Fatalf("result = %+v; want OutcomeSkipped, uncommitted", result)
	}
	if !strings.Contains(result.SkipReason, "concurrency saturated") {
		t.Fatalf("SkipReason = %q, want it to name concurrency saturation", result.SkipReason)
	}
	if doer.calls != 0 {
		t.Fatalf("upstream Do calls = %d; a saturated account must not be contacted", doer.calls)
	}
	if state.inflight != 1 || len(state.released) != 1 {
		t.Fatalf("in flight = %d, releases = %v; want only the holder left after one release", state.inflight, state.released)
	}
	// The refused take never reached the upstream: its release carries no
	// verdict, so the account's cap probe does not read it as a failure.
	if state.released[0] != InflightNoVerdict {
		t.Fatalf("refused take released as %v, want InflightNoVerdict", state.released[0])
	}
	// No provider verdict: nothing for the circuit, the failure metric or the
	// half-open probe slot.
	if state.failures != 0 || state.releases != 0 || state.rateLimits != 0 || state.success != 0 {
		t.Fatalf("saturation skip mutated provider health: %+v", &state.executorState)
	}
}

// TestExecutorForceDispatchesSaturatedAccount: a pin is a hard choice — the
// request goes out even when the account's slots are full, and it still
// occupies one while it runs.
func TestExecutorForceDispatchesSaturatedAccount(t *testing.T) {
	state := &inflightState{cap: 1}
	state.hold(t, 1)
	doer := &sequenceDoer{responses: []*http.Response{testResponse(http.StatusOK, `{"ok":true}`)}}
	attempt := streamingGateAttempt(t)
	attempt = NewAttempt(attempt.Runtime(), attempt.Plan(), attempt.Exchange(), attempt.Scope(), Policy{Force: true, LastTarget: true})
	result := (Executor{Client: doer, State: state}).Execute(attempt)
	if !result.Committed || doer.calls != 1 {
		t.Fatalf("result = %+v calls = %d; want the pinned request dispatched and committed", result, doer.calls)
	}
	if state.inflight != 1 || len(state.released) != 1 || state.released[0] != InflightSucceeded {
		t.Fatalf("in flight = %d, releases = %v; want the forced request counted, then released as a success", state.inflight, state.released)
	}
}

// panicDoer makes the transport blow up inside Execute.
type panicDoer struct{}

func (panicDoer) Do(*http.Request) (*http.Response, error) { panic("transport exploded") }

// TestExecutorReleasesInflightOnEveryExit: whatever way an attempt ends, the
// slot it took goes back — a leaked slot would read as permanent saturation.
// The release reports how the request ended, and only the upstream's own
// answer is a verdict: a 2xx is the probe-up success, anything else the
// upstream answered (or a transport that never answered) is a failure, and an
// attempt the gates or the auth layer stopped before dispatch — or the caller
// abandoned — carries no verdict at all.
func TestExecutorReleasesInflightOnEveryExit(t *testing.T) {
	// clientGone builds an attempt whose caller already left: the transport
	// fails while the request context is canceled.
	clientGone := func(t *testing.T) (Attempt, *sequenceDoer, *inflightState) {
		doer := &sequenceDoer{responses: []*http.Response{nil}, errors: []error{context.Canceled}}
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
		ctx, cancel := context.WithCancel(request.Context())
		cancel()
		return streamingAttempt(t, request.WithContext(ctx), httptest.NewRecorder()), doer, &inflightState{}
	}
	cases := []struct {
		name      string
		responses []*http.Response
		errors    []error
		wantDo    int
		want      InflightOutcome
	}{
		{"transport error", nil, []error{errors.New("boom")}, 1, InflightFailed},
		{"401 after refresh", []*http.Response{testResponse(http.StatusUnauthorized, "no"), testResponse(http.StatusUnauthorized, "no")}, nil, 2, InflightFailed},
		{"429", []*http.Response{testResponse(http.StatusTooManyRequests, `{"error":"slow down"}`)}, nil, 1, InflightFailed},
		{"5xx", []*http.Response{testResponse(http.StatusInternalServerError, `{"error":"down"}`)}, nil, 1, InflightFailed},
		{"2xx", []*http.Response{testResponse(http.StatusOK, `{"ok":true}`)}, nil, 1, InflightSucceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doer := &sequenceDoer{responses: tc.responses, errors: tc.errors}
			if len(tc.responses) == 0 {
				doer.responses = []*http.Response{nil}
			}
			state := &inflightState{}
			_ = (Executor{Client: doer, State: state}).Execute(streamingGateAttempt(t))
			if doer.calls != tc.wantDo || state.inflight != 0 || len(state.released) != 1 || state.released[0] != tc.want {
				t.Fatalf("calls = %d, in flight = %d, releases = %v; want %d calls, no leak, released as %v", doer.calls, state.inflight, state.released, tc.wantDo, tc.want)
			}
		})
	}
	t.Run("client gone", func(t *testing.T) {
		attempt, doer, state := clientGone(t)
		_ = (Executor{Client: doer, State: state}).Execute(attempt)
		// The caller left: the upstream was asked but its answer is nobody's
		// to read — not a verdict on the account (the client-cancel rule the
		// circuit already follows).
		if state.inflight != 0 || len(state.released) != 1 || state.released[0] != InflightNoVerdict {
			t.Fatalf("in flight = %d, releases = %v; want the slot released with no verdict", state.inflight, state.released)
		}
	})
	t.Run("circuit open", func(t *testing.T) {
		state := &closedCircuitState{&inflightState{}}
		doer := &sequenceDoer{responses: []*http.Response{testResponse(http.StatusOK, `{"ok":true}`)}}
		_ = (Executor{Client: doer, State: state}).Execute(streamingGateAttempt(t))
		if doer.calls != 0 || state.inflight != 0 || len(state.released) != 1 || state.released[0] != InflightNoVerdict {
			t.Fatalf("calls = %d, in flight = %d, releases = %v; want no dispatch and the slot released with no verdict", doer.calls, state.inflight, state.released)
		}
	})
	t.Run("auth error before dispatch", func(t *testing.T) {
		state := &inflightState{}
		doer := &sequenceDoer{responses: []*http.Response{testResponse(http.StatusOK, `{"ok":true}`)}}
		_ = (Executor{Client: doer, State: state}).Execute(authFailAttempt(t))
		if doer.calls != 0 || state.inflight != 0 || len(state.released) != 1 || state.released[0] != InflightNoVerdict {
			t.Fatalf("calls = %d, in flight = %d, releases = %v; want no dispatch and the slot released with no verdict", doer.calls, state.inflight, state.released)
		}
	})
	t.Run("panic", func(t *testing.T) {
		state := &inflightState{}
		defer func() {
			if recover() == nil {
				t.Fatal("the panicking transport did not panic")
			}
			if state.inflight != 0 || len(state.released) != 1 {
				t.Fatalf("in flight = %d, releases = %v after a panic; want the slot released", state.inflight, state.released)
			}
		}()
		_ = (Executor{Client: panicDoer{}, State: state}).Execute(streamingGateAttempt(t))
	})
}

// TestExecutorConcurrency429TeachesLimitInsteadOfCooldown: a 429 that proves
// a concurrency limit updates the account's cap and starts no time cooldown —
// the cap plus the in-flight count are what keep the next request off the
// account. The proof is the upstream's own statement (read by its vendor's
// translator — the stated wording below is step-plan's, its dialect carried
// by the double), or the proxy's own observation that other requests were
// running when the 429 came; a 429 with nothing else in flight is not about
// concurrency and keeps the ordinary transient cooldown.
func TestExecutorConcurrency429TeachesLimitInsteadOfCooldown(t *testing.T) {
	stated := `{"error":{"message":"concurrency reached, current: 3, limit: 2","type":"rate_limited"}}`
	markerless := `{"type":"error","error":{"type":"rate_limit_error","code":"1302","message":"[1302][您的账户已达到速率限制，请您控制请求频率][20261126001642]"}}`
	cases := []struct {
		name      string
		body      string
		held      int
		wantNote  concurrencyNote
		cooldowns int
	}{
		{"upstream states the limit", stated, 2, concurrencyNote{limit: 2, inflight: 2}, 0},
		{"the stated wording off its vendor is an unqualified 429", stated, 0, concurrencyNote{}, 1},
		{"inferred from requests in flight", markerless, 4, concurrencyNote{limit: 0, inflight: 4}, 0},
		{"nothing else in flight is not concurrency", markerless, 0, concurrencyNote{}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := &inflightState{}
			state.hold(t, tc.held)
			doer := &sequenceDoer{responses: []*http.Response{testResponse(http.StatusTooManyRequests, tc.body)}}
			// Only the first case's upstream speaks step-plan's dialect.
			var attempt Attempt
			if tc.wantNote.limit > 0 {
				attempt = streamingGateAttemptSpeaking(t, dialect(provider.StepPlanErrorTranslator{}))
			} else {
				attempt = streamingGateAttempt(t)
			}
			result := (Executor{Client: doer, State: state}).Execute(attempt)
			if result.Committed || result.Outcome != OutcomeRateLimited || result.AttemptStatus != http.StatusTooManyRequests {
				t.Fatalf("result = %+v; want an uncommitted rate-limited leg carrying the 429", result)
			}
			if tc.cooldowns == 0 {
				if len(state.notes) != 1 || state.notes[0] != tc.wantNote {
					t.Fatalf("concurrency notes = %+v; want exactly %+v", state.notes, tc.wantNote)
				}
				if state.rateLimits != 0 {
					t.Fatalf("time cooldowns recorded = %d; a concurrency limit is not a time horizon", state.rateLimits)
				}
			} else if len(state.notes) != 0 || state.rateLimits != 1 || state.rateLimitDecision.Kind != RateLimitTransient {
				t.Fatalf("notes = %+v, cooldowns = %d (%+v); want the plain transient cooldown and no cap", state.notes, state.rateLimits, state.rateLimitDecision)
			}
			if state.inflight != tc.held {
				t.Fatalf("in flight = %d after the leg; want the %d holders only", state.inflight, tc.held)
			}
		})
	}
}

// TestParseRateLimitConcurrency: a 429 whose body states a concurrency limit
// is read as such by every caller (the limit is the vendor's translator's to
// read — the stated wording below is step-plan's); a markerless 429 is
// concurrency only from the vantage point of a request that had company, and
// a quota or daily proof always outranks that inference.
func TestParseRateLimitConcurrency(t *testing.T) {
	now := time.Now()
	scheduling := configdomain.Scheduling{}
	stated := []byte(`{"error":{"message":"concurrency reached, current: 11, limit: 10","type":"rate_limited"}}`)
	statedBy := func(impl provider.Provider) RateLimitDecision {
		reply := UpstreamReply{Status: http.StatusTooManyRequests, Body: stated}
		return provider.DecideRateLimit(provider.ClassifyFailure(impl, reply), reply, now, scheduling.QuotaCooldownDuration(), scheduling.RateBackoff(), 0)
	}
	decideRateLimit := func(header http.Header, body []byte, now time.Time, scheduling configdomain.Scheduling, inflight int) RateLimitDecision {
		reply := UpstreamReply{Status: http.StatusTooManyRequests, Header: header, Body: body}
		return provider.DecideRateLimit(provider.ClassifyFailure(nil, reply), reply, now, scheduling.QuotaCooldownDuration(), scheduling.RateBackoff(), inflight)
	}
	if got := statedBy(dialect(provider.StepPlanErrorTranslator{})); got != (RateLimitDecision{Kind: RateLimitConcurrency, ConcurrencyLimit: 10, ConcurrencyInflight: 0, Until: now}) {
		t.Fatalf("stated limit = %+v, want concurrency / 10 / 0", got)
	}
	// Off its vendor the wording states nothing: alone on the account it is
	// the transient cooldown (with company the vantage-point rule infers one).
	if got := statedBy(&executorTestProvider{}); got.Kind != RateLimitTransient || got.ConcurrencyLimit != 0 {
		t.Fatalf("stated wording off its vendor = %+v, want the transient cooldown and no stated limit", got)
	}

	markerless := []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"1302","message":"[1302][您的账户已达到速率限制，请您控制请求频率][20261126001642]"}}`)
	if got := decideRateLimit(nil, markerless, now, scheduling, 4); got != (RateLimitDecision{Kind: RateLimitConcurrency, ConcurrencyInflight: 4, Until: now}) {
		t.Fatalf("markerless with company = %+v, want concurrency inferred at 4", decideRateLimit(nil, markerless, now, scheduling, 4))
	}
	if got := decideRateLimit(nil, markerless, now, scheduling, 0); got.Kind != RateLimitTransient || got.Until != now.Add(scheduling.RateBackoff()) {
		t.Fatalf("markerless alone = %+v, want the unchanged transient cooldown", decideRateLimit(nil, markerless, now, scheduling, 0))
	}
	if got := decideRateLimit(nil, []byte(`{"error":{"message":"Too many concurrent requests"}}`), now, scheduling, 3); got.Kind != RateLimitConcurrency || got.ConcurrencyLimit != 0 || got.ConcurrencyInflight != 3 {
		t.Fatalf("concurrency in words without a number = %+v, want concurrency inferred at 3", got)
	}

	quota := []byte(`{"error":{"message":"You exceeded your current quota","code":"insufficient_quota"}}`)
	if got := decideRateLimit(nil, quota, now, scheduling, 5); got.Kind != RateLimitQuota || got.ConcurrencyInflight != 0 {
		t.Fatalf("quota proof with company = %+v, want quota with no concurrency inference", got)
	}
	// A reset hint is the upstream dating its own limit: time-based, so the
	// hint wins over what the request's company would suggest.
	if got := decideRateLimit(nil, []byte(`rate limit exceeded, retry after 30s`), now, scheduling, 5); got.Kind != RateLimitTransient || got.Until != now.Add(30*time.Second) {
		t.Fatalf("markerless 429 with a reset hint = %+v, want the transient horizon from the hint", got)
	}
	if got := decideRateLimit(http.Header{"Retry-After": []string{"7"}}, markerless, now, scheduling, 5); got.Kind != RateLimitTransient || got.Until != now.Add(7*time.Second) {
		t.Fatalf("markerless 429 with Retry-After = %+v, want the transient horizon from the header", got)
	}
}

// TestExecutorConcurrency429UnderStatedCapHoldsTheAccount: a concurrency 429
// that refused a request the stated cap had room for leaves the cap alone and
// starts no cooldown — and is reported as what it is, the upstream counting a
// request the ledger released, so the account is held off dispatch for a share
// of retry_wait. The leg still carries the 429 and the result names it a
// concurrency refusal; the hold is named in serve.log. The 2026-12-14 17:49:50
// burst answered 4 requests 502 because such refusals read as plain 429s.
func TestExecutorConcurrency429UnderStatedCapHoldsTheAccount(t *testing.T) {
	logs := r6CaptureLogs(t)
	state := &inflightState{cap: 2, statedCap: true}
	state.hold(t, 1) // another request runs on the account; this one takes the slot under the cap
	doer := &sequenceDoer{responses: []*http.Response{testResponse(http.StatusTooManyRequests, `{"error":{"message":"concurrency reached, current: 3, limit: 2","type":"rate_limited"}}`)}}
	attempt := streamingGateAttemptSpeaking(t, dialect(provider.StepPlanErrorTranslator{}))

	result := (Executor{Client: doer, State: state}).Execute(attempt)
	if result.Committed || result.Outcome != OutcomeRateLimited || result.AttemptStatus != http.StatusTooManyRequests || !result.Concurrency {
		t.Fatalf("result = %+v; want an uncommitted leg carrying the 429, flagged as a concurrency refusal", result)
	}
	if len(state.notes) != 1 || state.notes[0] != (concurrencyNote{limit: 2, inflight: 1}) {
		t.Errorf("concurrency notes = %+v, want the restated limit with one other request in flight", state.notes)
	}
	if state.rateLimits != 0 {
		t.Errorf("time cooldowns recorded = %d; a refusal under the stated cap is not a time-horizon cooldown", state.rateLimits)
	}
	want := []refusalNote{{inflight: 1, retryWait: attempt.Runtime().Scheduling.RetryWaitDuration()}}
	if len(state.refusals) != 1 || state.refusals[0] != want[0] || want[0].retryWait <= 0 {
		t.Errorf("refusal notes = %+v, want exactly %+v", state.refusals, want)
	}
	if !strings.Contains(logs.String(), "dispatch held ") || strings.Contains(logs.String(), "dispatch capped") {
		t.Errorf("serve.log must name the hold and not a cap change:\n%s", logs.String())
	}
	if state.inflight != 1 {
		t.Errorf("in flight = %d after the leg; want the holder alone", state.inflight)
	}
}

// TestExecutorAqpFrequencyLimitWithCompanyStaysATimeCooldown: 2026-12-15
// 11:40:52 compass answered 120 s after dispatch with 429 `429005` — a model
// frequency limit in its own words. One other request was running on the
// account at dispatch, so the vantage-point rule read the 429 as concurrency
// and lowered aqp's cap to 1; seventeen minutes of thin traffic were not
// enough to probe it back up, the load moved to two step-plan accounts, both
// saturated, and two requests were answered 429 when their slot budget ran
// out. A 429 that the vendor's translator proves to be a frequency limit
// keeps the timed cooldown whatever else was in flight: the leg carries the
// 429, the account gets no cap, and serve.log names no cap change.
func TestExecutorAqpFrequencyLimitWithCompanyStaysATimeCooldown(t *testing.T) {
	logs := r6CaptureLogs(t)
	state := &inflightState{}
	state.hold(t, 1) // one other request runs on the account, as at 11:38:51
	body := `{"message":"{\"error\":{\"type\":\"rate_limit_error\",\"code\":\"429005\",\"message\":\"Requests exceed the current model 4000 rate limit. Please reduce the request frequency or contact Tencent Cloud support to request a higher limit.\",\"message_zh\":\"请求超过当前模型的 4000 限流阈值，请降低访问频率或联系腾讯云售后申请更高限额。\",\"source\":\"gateway\",\"request_id\":\"585e0f09-1a2e-4b46-939e-426045276d4b\"}}\n","retcode":42900}`
	doer := &sequenceDoer{responses: []*http.Response{testResponse(http.StatusTooManyRequests, body)}}
	attempt := streamingGateAttemptSpeaking(t, dialect(provider.AqpErrorTranslator{}))

	before := time.Now()
	result := (Executor{Client: doer, State: state}).Execute(attempt)
	after := time.Now()
	if result.Committed || result.Outcome != OutcomeRateLimited || result.AttemptStatus != http.StatusTooManyRequests {
		t.Fatalf("result = %+v; want an uncommitted rate-limited leg carrying the 429", result)
	}
	if result.Concurrency {
		t.Errorf("result = %+v; a frequency limit is not a concurrency refusal", result)
	}
	if len(state.notes) != 0 || state.cap != 0 {
		t.Errorf("concurrency notes = %+v, cap = %d; want no cap learned (the 429 cost the account 17 minutes at cap 1)", state.notes, state.cap)
	}
	if state.rateLimits != 1 || state.rateLimitDecision.Kind != RateLimitTransient || state.rateLimitDecision.ConcurrencyInflight != 0 {
		t.Errorf("cooldowns = %d (%+v); want exactly one transient time horizon and no inferred concurrency", state.rateLimits, state.rateLimitDecision)
	}
	backoff := attempt.Runtime().Scheduling.RateBackoff()
	if until := state.rateLimitDecision.Until; until.Before(before.Add(backoff)) || until.After(after.Add(backoff)) {
		t.Errorf("cooldown until %v; want rate_limit_backoff (%v) from the 429", until, backoff)
	}
	if strings.Contains(logs.String(), "concurrency cap lowered") {
		t.Errorf("serve.log must not name a cap change:\n%s", logs.String())
	}
	if state.inflight != 1 {
		t.Errorf("in flight = %d after the leg; want the holder alone", state.inflight)
	}
}
