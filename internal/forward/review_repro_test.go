package forward

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/protocol"
	"model-proxy/internal/provider"
	runtimedomain "model-proxy/internal/runtime"
)

// realManagerState adapts a real runtime.Manager to forward.State so
// executor tests observe actual health/half-open/model-lock/concurrency state.
type realManagerState struct {
	m   *runtimedomain.Manager
	gen uint64
}

func (s *realManagerState) ModelLocked(target RouteTarget, now time.Time) bool {
	return s.m.ModelLocked(target.Provider, target.Model, now)
}
func (s *realManagerState) TakeHalfOpenSlot(name string) bool {
	return s.m.TakeHalfOpenSlot(name, s.gen)
}
func (s *realManagerState) ReleaseHalfOpenSlot(name string) {
	s.m.ReleaseHalfOpenSlot(name, s.gen)
}
func (s *realManagerState) RecordSuccess(target RouteTarget) {
	s.m.RecordSuccess(target.Provider, target.Model, s.gen)
}
func (s *realManagerState) RecordFailure(name string) {
	s.m.RecordFailure(name, 1, time.Minute, 0, s.gen)
}
func (s *realManagerState) RecordGatewayRefusal(name string) {
	s.m.RecordGatewayRefusal(name, 6, time.Minute, s.gen)
}
func (s *realManagerState) RecordCredentialDenied(string, CredentialDenialKind, []byte) {}
func (s *realManagerState) RecordModelFailure(target RouteTarget) {
	s.m.RecordModelFailure(target.Provider, target.Model, 10*time.Minute, s.gen)
}
func (s *realManagerState) RecordRateLimit(name string, decision RateLimitDecision) {
	s.m.RecordRateLimit(name, decision.Until, runtimedomain.RateLimitTransient, s.gen)
}
func (s *realManagerState) RecordConcurrencyLimit(name string, decision RateLimitDecision) (int, bool) {
	return s.m.NoteConcurrencyLimit(name, decision.ConcurrencyLimit, decision.ConcurrencyInflight, s.gen)
}
func (s *realManagerState) NoteConcurrencyRefusal(name string, inflight int, retryWait time.Duration) time.Duration {
	return s.m.NoteConcurrencyRefusal(name, inflight, retryWait, s.gen)
}
func (s *realManagerState) NoteWireResponsesMiss(RouteTarget) {}
func (s *realManagerState) TakeInflight(name string) (InflightSlot, bool) {
	slot, ok := s.m.TakeInflightSlot(name)
	return InflightSlot{Provider: slot.Provider, Level: slot.Level}, ok
}
func (s *realManagerState) ReleaseInflight(slot InflightSlot, outcome InflightOutcome) (int, bool) {
	return s.m.ReleaseInflightSlot(runtimedomain.InflightSlot{Provider: slot.Provider, Level: slot.Level}, runtimedomain.InflightOutcome(outcome))
}

// F1 [P0]: Half-open probe hitting concurrency-type 429 never releases
// halfOpenInFlight, permanently deadlocking the account out of scheduling.
func TestRepro_HalfOpenConcurrency429DeadlocksAccount(t *testing.T) {
	m := &runtimedomain.Manager{}
	m.ReplaceGeneration(1, nil)
	// Trip circuit with a past expiry so the account is in half-open state.
	m.RecordFailure("step-plan", 1, -time.Second, 0, 1)

	state := &realManagerState{m: m, gen: 1}
	resp429 := testResponse(http.StatusTooManyRequests, `{"error":{"message":"concurrency reached, current: 2, limit: 2","type":"rate_limited"}}`)
	doer := &sequenceDoer{responses: []*http.Response{resp429}}

	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	plan := NewPlan(PlanInput{
		Target:          configdomain.RouteTarget{Provider: "step-plan", Model: "step-5"},
		ProviderConfig:  configdomain.Provider{Provider: "step-plan", OpenAIBaseURL: "https://upstream.test"},
		Provider:        &stepPlanTestProvider{},
		ClientProtocol:  protocol.OpenAI,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/chat/completions",
	})
	attempt := NewAttempt(Runtime{}, plan,
		Exchange{Request: req, Writer: httptest.NewRecorder(), Body: []byte(`{"model":"step-5","messages":[]}`)},
		Scope{}, Policy{})

	res := (Executor{Client: doer, State: state}).Execute(attempt)
	if res.Outcome != OutcomeRateLimited {
		t.Fatalf("first attempt outcome = %v, want OutcomeRateLimited", res.Outcome)
	}
	if !m.TakeHalfOpenSlot("step-plan", 1) {
		t.Fatalf("BUG REPRODUCED: halfOpenInFlight leaked after concurrency 429; TakeHalfOpenSlot permanently returns false (account deadlocked)")
	}
}

type stepPlanTestProvider struct{ executorTestProvider }

func (*stepPlanTestProvider) TranslateError(reply provider.UpstreamReply) (provider.Translation, bool) {
	return (provider.StepPlanErrorTranslator{}).TranslateError(reply)
}

// F2 [P1]: Last candidate returning 2xx with Content-Length: 0 records a model
// lock, then immediately calls RecordSuccess which deletes that model lock and
// wipes circuit failure state.
func TestRepro_LastTargetZeroLength2xxModelLockClearedByRecordSuccess(t *testing.T) {
	m := &runtimedomain.Manager{}
	m.ReplaceGeneration(1, nil)
	m.RecordFailure("upstream", 3, time.Minute, 0, 1)

	state := &realManagerState{m: m, gen: 1}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "Content-Length": []string{"0"}},
		Body:       io.NopCloser(bytes.NewReader(nil)),
	}
	doer := &sequenceDoer{responses: []*http.Response{resp}}

	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/messages", nil)
	plan := NewPlan(PlanInput{
		Target:          configdomain.RouteTarget{Provider: "upstream", Model: "m1"},
		ProviderConfig:  configdomain.Provider{Provider: "test", OpenAIBaseURL: "https://upstream.test"},
		Provider:        &executorTestProvider{},
		ClientProtocol:  protocol.Anthropic,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/messages",
	})
	attempt := NewAttempt(Runtime{}, plan,
		Exchange{Request: req, Writer: httptest.NewRecorder(), Body: []byte(`{"model":"m1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)},
		Scope{}, Policy{LastTarget: true})

	_ = (Executor{Client: doer, State: state}).Execute(attempt)
	if !m.ModelLocked("upstream", "m1", time.Now()) {
		t.Fatalf("BUG REPRODUCED: model lock for 2xx Content-Length: 0 on last target was erased by subsequent RecordSuccess")
	}
}

// F3 [P1]: After slot wait wakes up and withoutProviders empties ordered,
// forward.go discards res.schedulerDropped and falls back to unfiltered raw
// targets, letting an unfit target trigger RecoveredUntried and immediately
// retry the just-failed head.
func TestRepro_AfterSlotWaitEmptyOrderedFallsBackToUnfitTargets(t *testing.T) {
	h := newHarness()
	clock := newSlotClock()
	h.svc.Now = clock.Now
	gate := newFakeHealthGate()
	h.svc.NewState = func(Snapshot, Runtime) State { return gate }

	head := newFakeUpstream(t, unavailable)
	busy := newFakeUpstream(t, okJSON(`{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	unfit := newFakeUpstream(t, okJSON(`{"id":"2","choices":[{"message":{"role":"assistant","content":"unfit"}}]}`))

	cfg := &Config{
		Providers: map[string]Provider{
			"head":  {OpenAIBaseURL: head.srv.URL, Provider: "test-static"},
			"busy":  {OpenAIBaseURL: busy.srv.URL, Provider: "test-static"},
			"unfit": {OpenAIBaseURL: unfit.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{
			"m": {
				{Provider: "head", Model: "vision-a"},
				{Provider: "busy", Model: "vision-b"},
				{Provider: "unfit", Model: "text-only"},
			},
		},
		Scheduling: Scheduling{RetryWait: "3s"},
	}

	mgr := &runtimedomain.Manager{}
	mgr.ReplaceGeneration(1, nil)
	mgr.NoteConcurrencyLimit("busy", 1, 0, 1)
	mgr.TakeInflightSlot("busy")
	gate.RecordConcurrencyLimit("busy", RateLimitDecision{ConcurrencyLimit: 1})
	gate.TakeInflight("busy")

	realState := &managerBackedRouteState{fakeRouteState: newFakeRouteState(1), mgr: mgr}
	h.svc.Schedule = droppingSchedule(func(t RouteTarget) bool { return t.Provider == "busy" })

	cat := catalog.New(map[string]catalog.Model{
		"vision-a":  {Context: 128000, Modalities: catalog.Modalities{Input: []string{"text", "image"}}},
		"vision-b":  {Context: 128000, Modalities: catalog.Modalities{Input: []string{"text", "image"}}},
		"text-only": {Context: 128000, Modalities: catalog.Modalities{Input: []string{"text"}}},
	})

	parks := 0
	realState.waitHook = func() bool {
		parks++
		clock.Advance(4 * time.Second)
		return false // not canceled: woke up for next pass
	}

	snap := h.snapshot(cfg)
	snap.Catalog = cat
	imgBody := `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`
	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", bytes.NewBufferString(imgBody))
	rec := httptest.NewRecorder()
	Serve(h.svc, realState, snap, "openai", rec, req, "req-repro-f3")

	if head.hits() != 1 {
		t.Fatalf("BUG REPRODUCED: head was hit %d times (want 1); empty ordered after slot wait fell back to raw targets including unfit sibling, causing RecoveredUntried immediate retry of head (parks=%d)",
			head.hits(), parks)
	}
}

func okJSON(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}
}

type managerBackedRouteState struct {
	*fakeRouteState
	mgr      *runtimedomain.Manager
	waitHook func() bool
}

func (s *managerBackedRouteState) EvaluateWaitState(targets []RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) WaitState {
	rt := make([]runtimedomain.Target, len(targets))
	for i, t := range targets {
		rt[i] = runtimedomain.Target{Provider: t.Provider, Model: t.Model}
	}
	ws := s.mgr.EvaluateWaitState(rt, tried, now, quotaMaxAge)
	waitable := make([]RouteTarget, len(ws.Waitable))
	for i, t := range ws.Waitable {
		waitable[i] = RouteTarget{Provider: t.Provider, Model: t.Model}
	}
	return WaitState{
		AllDown:          ws.AllDown,
		AllRateLimited:   ws.AllRateLimited,
		Earliest:         ws.Earliest,
		Waitable:         waitable,
		RecoveredUntried: ws.RecoveredUntried,
	}
}

func (s *managerBackedRouteState) WaitInflightSlot(_ []RouteTarget, _ time.Duration, _ time.Duration, _ context.Context) bool {
	if s.waitHook != nil {
		return s.waitHook()
	}
	return false
}

// F4 [P1]: PinForces is evaluated before forcedProvider narrows targets, so a
// pin on provider B leaks force=true onto a one-shot x-mp-force-provider: A
// request and bypasses A's model lock.
func TestRepro_PinForcesComputedBeforeForcedProviderNarrowing(t *testing.T) {
	h := newHarness()
	mgr := &runtimedomain.Manager{}
	mgr.ReplaceGeneration(1, nil)
	mgr.SetPin("m", runtimedomain.Pin{Provider: "B"})
	mgr.RecordModelFailure("A", "m-a", 10*time.Minute, 1)

	upA := newFakeUpstream(t, okJSON(`{"id":"a","choices":[{"message":{"role":"assistant","content":"A"}}]}`))
	upB := newFakeUpstream(t, okJSON(`{"id":"b","choices":[{"message":{"role":"assistant","content":"B"}}]}`))
	cfg := &Config{
		Providers: map[string]Provider{
			"A": {OpenAIBaseURL: upA.srv.URL, Provider: "test-static"},
			"B": {OpenAIBaseURL: upB.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{
			"m": {
				{Provider: "A", Model: "m-a"},
				{Provider: "B", Model: "m-b"},
			},
		},
	}

	h.svc.NewState = func(Snapshot, Runtime) State { return &realManagerState{m: mgr, gen: 1} }
	rs := &pinManagerRouteState{fakeRouteState: newFakeRouteState(1), mgr: mgr}

	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", bytes.NewBufferString(openaiChatBody()))
	req.Header.Set("x-mp-force-provider", "A")
	rec := httptest.NewRecorder()
	Serve(h.svc, rs, h.snapshot(cfg), "openai", rec, req, "req-repro-f4")

	if upA.hits() > 0 {
		t.Fatalf("BUG REPRODUCED: x-mp-force-provider: A bypassed A's active model lock (upA hits=%d, status=%d) because PinForces ran before forcedProvider narrowing while route was pinned to B",
			upA.hits(), rec.Code)
	}
}

type pinManagerRouteState struct {
	*fakeRouteState
	mgr *runtimedomain.Manager
}

func (s *pinManagerRouteState) PinForces(exposed string, ordered []RouteTarget, parentOf map[string]string) bool {
	rt := make([]runtimedomain.Target, len(ordered))
	for i, t := range ordered {
		rt[i] = runtimedomain.Target{Provider: t.Provider, Parent: parentOf[t.Provider], Model: t.Model}
	}
	return s.mgr.PinForces(exposed, rt, time.Now())
}

// F6 [P1]: Pre-dispatch gate refusal (OutcomeSkipped / SkipReasonSaturated)
// unconditionally sets res.tried[t.Provider] = true; when the slot frees before
// EvaluateWaitState runs, RecoveredUntried is false and the request gets 502
// with zero upstream attempts.
func TestRepro_OutcomeSkippedSaturatedMarkedTriedCauses502(t *testing.T) {
	h := newHarness()
	mgr := &runtimedomain.Manager{}
	mgr.ReplaceGeneration(1, nil)
	mgr.NoteConcurrencyLimit("busy", 1, 0, 1)

	busy := newFakeUpstream(t, okJSON(`{"id":"ok","choices":[{"message":{"role":"assistant","content":"served"}}]}`))
	cfg := &Config{
		Providers: map[string]Provider{
			"busy": {OpenAIBaseURL: busy.srv.URL, Provider: "test-static"},
		},
		Routes: map[string][]RouteTarget{
			"m": {{Provider: "busy", Model: "real-model"}},
		},
		Scheduling: Scheduling{RetryWait: "3s"},
	}

	var intercepted atomic.Bool
	var competitorSlot runtimedomain.InflightSlot
	h.svc.NewState = func(Snapshot, Runtime) State {
		return &raceReleaseOnSkipState{
			realManagerState: &realManagerState{m: mgr, gen: 1},
			onFirstTake: func() {
				if intercepted.CompareAndSwap(false, true) {
					competitorSlot, _ = mgr.TakeInflightSlot("busy")
				}
			},
			onFirstRelease: func() {
				mgr.ReleaseInflightSlot(competitorSlot, runtimedomain.InflightSucceeded)
			},
		}
	}
	rs := &managerBackedRouteState{fakeRouteState: newFakeRouteState(1), mgr: mgr}

	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", bytes.NewBufferString(openaiChatBody()))
	rec := httptest.NewRecorder()
	Serve(h.svc, rs, h.snapshot(cfg), "openai", rec, req, "req-repro-f6")

	if rec.Code != http.StatusOK || busy.hits() == 0 {
		t.Fatalf("BUG REPRODUCED: request returned HTTP %d with %d upstream hits after losing TakeInflight race and slot immediately freeing before EvaluateWaitState (OutcomeSkipped was marked in res.tried)",
			rec.Code, busy.hits())
	}
}

type raceReleaseOnSkipState struct {
	*realManagerState
	onFirstTake    func()
	onFirstRelease func()
	releasedOnce   atomic.Bool
}

func (s *raceReleaseOnSkipState) TakeInflight(name string) (InflightSlot, bool) {
	if s.onFirstTake != nil {
		s.onFirstTake()
	}
	return s.realManagerState.TakeInflight(name)
}

func (s *raceReleaseOnSkipState) ReleaseInflight(slot InflightSlot, outcome InflightOutcome) (int, bool) {
	c, ch := s.realManagerState.ReleaseInflight(slot, outcome)
	if outcome == InflightNoVerdict && s.releasedOnce.CompareAndSwap(false, true) && s.onFirstRelease != nil {
		s.onFirstRelease()
	}
	return c, ch
}

// F8 [P1]: After 8f95336e stripped the response body from AqpKeyProvider.mint,
// executor.go:259's GatewayRefusalText(err.Error()) always returns false on an
// auth-layer nginx 403 page, silently breaking Decision 56 gateway-refusal
// circuit accounting.
func TestRepro_AqpMintGatewayRefusal403NoLongerTriggersCircuit(t *testing.T) {
	mintSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<html><head><title>403 Forbidden</title></head><body><center><h1>403 Forbidden</h1></center><hr><center>nginx/1.25.3</center></body></html>")
	}))
	defer mintSrv.Close()

	store := &memBlobStore{blob: []byte(`{"sso_session_cookie":"SSO_C=fake"}`)}
	aqpAuth := provider.NewAqpKeyProviderWithStore(mintSrv.URL, store)
	aqpProv := &aqpAuthProviderAdapter{auth: aqpAuth}

	gate := newFakeHealthGate()
	req := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	plan := NewPlan(PlanInput{
		Target:          configdomain.RouteTarget{Provider: "aqp", Model: "m1"},
		ProviderConfig:  configdomain.Provider{Provider: "aqp", OpenAIBaseURL: "https://upstream.test"},
		Provider:        aqpProv,
		ClientProtocol:  protocol.OpenAI,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/chat/completions",
	})
	attempt := NewAttempt(Runtime{}, plan,
		Exchange{Request: req, Writer: httptest.NewRecorder(), Body: []byte(`{"model":"m1","messages":[]}`)},
		Scope{}, Policy{})

	res := (Executor{Client: &sequenceDoer{}, State: gate}).Execute(attempt)
	if res.AttemptStatus != http.StatusForbidden {
		t.Fatalf("AttemptStatus = %d, want 403 (body=%q)", res.AttemptStatus, string(res.AttemptBody))
	}
	if gate.gatewayRefusals["aqp"] != 1 {
		t.Fatalf("BUG REPRODUCED: auth-layer nginx 403 from real AqpKeyProvider.mint recorded gatewayRefusals=%d (want 1); AttemptBody=%q",
			gate.gatewayRefusals["aqp"], string(res.AttemptBody))
	}
}

type aqpAuthProviderAdapter struct {
	executorTestProvider
	auth *provider.AqpKeyProvider
}

func (p *aqpAuthProviderAdapter) AuthHeaders(req *http.Request) error {
	return p.auth.Inject(req)
}

type memBlobStore struct{ blob []byte }

func (s *memBlobStore) Load() ([]byte, error) { return s.blob, nil }
func (s *memBlobStore) Save(v []byte) error   { s.blob = v; return nil }
func (s *memBlobStore) Delete() error         { s.blob = nil; return nil }
