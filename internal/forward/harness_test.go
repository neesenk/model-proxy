// harness_test.go — test fakes for the forward pipeline's consumer-owned
// ports (RouteState, State/Effects, resolver state) and the
// Services/Snapshot builders. These are minimal in-memory fakes; no
// production wiring is copied here.
package forward

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/provider"
	runtimedomain "model-proxy/internal/runtime"
)

// fakeProv implements provider.Provider as a static-key passthrough.
type fakeProv struct {
	key     string
	authErr error
}

func (f *fakeProv) AuthHeaders(req *http.Request) error {
	if f.authErr != nil {
		return f.authErr
	}
	req.Header.Set("Authorization", "Bearer "+f.key)
	return nil
}
func (f *fakeProv) Refresh() error { return nil }
func (f *fakeProv) RewriteRequest(url string, body []byte, path string) (string, []byte) {
	return url, body
}
func (f *fakeProv) FetchModels(context.Context) ([]string, error) { return nil, nil }
func (f *fakeProv) Quota() (*provider.QuotaSnapshot, error)       { return nil, nil }
func (f *fakeProv) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{Method: http.MethodPost, Path: "/chat/completions"}
}
func (f *fakeProv) ExtraHeaders(req *http.Request, _ []byte, sessionID string, path string) {
	// Test probe of the widened seam: echo the session id the executor handed
	// to the provider so harness tests can assert the forward-resolved client
	// session survives protocol conversion.
	if sessionID != "" {
		req.Header.Set("x-test-resolved-session", sessionID)
	}
}
func (f *fakeProv) FilterModelIDs(ids []string) (kept, dropped []string) { return ids, nil }

var _ provider.Provider = (*fakeProv)(nil)

// fakeHealthGate implements State with in-memory records.
type fakeHealthGate struct {
	mu           sync.Mutex
	halfOpenOpen map[string]bool // providers whose circuit is open (slot refused)
	failures     map[string]int
	// gatewayRefusals counts edge/WAF 403 refusals — the streak that opens
	// the circuit apart from failures (never a failure, never a credential).
	gatewayRefusals map[string]int
	modelFailures   map[string]int
	successes       map[string]int
	rateLimits      map[string]time.Time
	wireMisses      []string
	modelLockedSet  map[string]bool
	// concurrencyNotes records every RecordConcurrencyLimit report as
	// {provider, stated limit, other requests in flight}.
	concurrencyNotes []gateConcurrencyNote
	// concurrencyCap / inflight mirror the runtime ledger closely enough to
	// observe slot discipline: cap 0 = unlimited, inflight the live occupancy,
	// peakInflight the high-water mark a test can assert on. statedCap marks a
	// cap the upstream itself stated — a fact no inference trims, as in the
	// runtime ledger.
	concurrencyCap map[string]int
	statedCap      map[string]bool
	inflight       map[string]int
	peakInflight   map[string]int
	// inflightOutcomes records, per provider, the outcome of every release in
	// order — what the ledger is told about how each request ended.
	inflightOutcomes map[string][]InflightOutcome
	// refusalNotes records every NoteConcurrencyRefusal report as {provider,
	// other requests in flight, retry_wait}.
	refusalNotes []gateRefusalNote
}

type gateConcurrencyNote struct {
	provider string
	limit    int
	inflight int
}

func newFakeHealthGate() *fakeHealthGate {
	return &fakeHealthGate{
		halfOpenOpen:     map[string]bool{},
		failures:         map[string]int{},
		gatewayRefusals:  map[string]int{},
		modelFailures:    map[string]int{},
		successes:        map[string]int{},
		rateLimits:       map[string]time.Time{},
		modelLockedSet:   map[string]bool{},
		concurrencyCap:   map[string]int{},
		statedCap:        map[string]bool{},
		inflight:         map[string]int{},
		peakInflight:     map[string]int{},
		inflightOutcomes: map[string][]InflightOutcome{}}
}

func (g *fakeHealthGate) ModelLocked(target RouteTarget, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.modelLockedSet[target.Provider+"/"+target.Model]
}
func (g *fakeHealthGate) TakeHalfOpenSlot(provider string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.halfOpenOpen[provider]
}
func (g *fakeHealthGate) ReleaseHalfOpenSlot(provider string) {}
func (g *fakeHealthGate) RecordSuccess(target RouteTarget) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.successes[target.Provider]++
}
func (g *fakeHealthGate) RecordFailure(provider string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failures[provider]++
}
func (g *fakeHealthGate) RecordGatewayRefusal(provider string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gatewayRefusals[provider]++
}
func (g *fakeHealthGate) RecordModelFailure(target RouteTarget) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.modelFailures[target.Provider+"/"+target.Model]++
}
func (g *fakeHealthGate) RecordRateLimit(provider string, decision RateLimitDecision) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rateLimits[provider] = decision.Until
}
func (g *fakeHealthGate) RecordCredentialDenied(string, CredentialDenialKind, []byte) {
}
func (g *fakeHealthGate) NoteWireResponsesMiss(target RouteTarget) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wireMisses = append(g.wireMisses, target.Provider+"/"+target.Model)
}
func (g *fakeHealthGate) TakeInflight(provider string) (InflightSlot, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	slot := InflightSlot{Provider: provider, Level: g.inflight[provider]}
	g.inflight[provider]++
	if g.inflight[provider] > g.peakInflight[provider] {
		g.peakInflight[provider] = g.inflight[provider]
	}
	cap := g.concurrencyCap[provider]
	return slot, cap == 0 || slot.Level < cap
}
func (g *fakeHealthGate) ReleaseInflight(slot InflightSlot, outcome InflightOutcome) (int, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight[slot.Provider] > 0 {
		g.inflight[slot.Provider]--
	}
	g.inflightOutcomes[slot.Provider] = append(g.inflightOutcomes[slot.Provider], outcome)
	return g.concurrencyCap[slot.Provider], false
}

// releasedOutcomes returns the outcomes of every release on the provider, in
// order.
func (g *fakeHealthGate) releasedOutcomes(provider string) []InflightOutcome {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]InflightOutcome(nil), g.inflightOutcomes[provider]...)
}

func (g *fakeHealthGate) RecordConcurrencyLimit(provider string, decision RateLimitDecision) (int, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	limit, inflight := decision.ConcurrencyLimit, decision.ConcurrencyInflight
	g.concurrencyNotes = append(g.concurrencyNotes, gateConcurrencyNote{provider: provider, limit: limit, inflight: inflight})
	cap, changed := g.concurrencyCap[provider], false
	switch {
	case limit > 0:
		changed, cap = cap != limit || !g.statedCap[provider], limit
		g.statedCap[provider] = true
	case g.statedCap[provider] || inflight < 1:
	case cap == 0 || inflight < cap:
		changed, cap = true, inflight
	}
	g.concurrencyCap[provider] = cap
	return cap, changed
}

// NoteConcurrencyRefusal records the report and holds nothing: the runtime
// ledger's hold reaches forward as a horizon in the wait layer, which these
// tests script by hand (fakeRouteState).
func (g *fakeHealthGate) NoteConcurrencyRefusal(provider string, inflight int, retryWait time.Duration) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refusalNotes = append(g.refusalNotes, gateRefusalNote{provider: provider, inflight: inflight, retryWait: retryWait})
	return 0
}

type gateRefusalNote struct {
	provider  string
	inflight  int
	retryWait time.Duration
}

var _ State = (*fakeHealthGate)(nil)

// fakeEffects implements Effects with counters only.
type fakeEffects struct {
	mu          sync.Mutex
	failovers   int
	failures    int
	rateLimited int
	committed   int
	logged      int
}

func (e *fakeEffects) Failover(target RouteTarget) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failovers++
}
func (e *fakeEffects) Failure(target RouteTarget) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures++
}
func (e *fakeEffects) RateLimited(target RouteTarget) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rateLimited++
}
func (e *fakeEffects) LogAttempt(attempt AttemptDTO) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.logged++
}
func (e *fakeEffects) CaptureResponse(body io.ReadCloser, attempt AttemptDTO) io.ReadCloser {
	return body
}
func (e *fakeEffects) CaptureUsage(body io.ReadCloser, attempt AttemptDTO, observe func(Usage)) io.ReadCloser {
	return body
}
func (e *fakeEffects) Committed(attempt AttemptDTO) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.committed++
}

var _ Effects = (*fakeEffects)(nil)

// fakeRouteState implements RouteState with programmable answers. The
// pin/cooldown/disabled answers stay fake (the pipeline tests drive those
// seams directly), but the latch + repeat-turn state is owned by a REAL
// runtime.Manager: an earlier version of this fake carried a line-by-line
// twin of Manager.RecordLatchOutcome/CheckRepeatTurn, which meant the latch
// tests validated the copy instead of the production logic and could drift
// silently. forward's production code must not import internal/runtime (the
// dependency DAG; internal/app adapts between the two) — this TEST-only seam
// is the narrow exception that keeps the tests honest.
type fakeRouteState struct {
	pins           map[string]bool
	disabled       map[string]bool
	allDown        bool
	allRateLimited bool
	// earliestIn is the cooldown's remaining time reported to forward,
	// anchored at the DECISION's now (see CooldownState): DecideFailure
	// computes wait = earliest-now, so a decision-relative window makes the
	// wait-retry branch true by construction. An absolute earliest set at
	// test start instead decays while the in-flight round runs — on a slow,
	// race-instrumented CI runner one round can exceed any fixed margin and
	// flip the branch to the 429 terminal (the flake this seam prevents).
	earliestIn       time.Duration
	recoveredUntried bool
	// saturated stands in for the runtime Manager's SlotWaitTargets (at
	// least one target down solely because its concurrency slots are full);
	// waitSlot replaces its WaitInflightSlot. Both nil/zero = no saturation.
	saturated   bool
	waitSlot    func(max time.Duration) (freed, canceled bool)
	quotaMaxAge time.Duration
	// saturatedProviders, when non-nil, replaces the coarse `saturated` switch:
	// SlotWaitTargets names exactly the queried targets in the set (the runtime
	// Manager's waitableLocked, saturated-only).
	saturatedProviders map[string]bool
	// freeProviders, when non-nil, mirrors WaitInflightSlot's first check on
	// the runtime Manager: a target whose provider is in the set has a free
	// slot, so a wait over any set containing it returns at once — the wait
	// only parks when every target it names is blocked. waitSlot then stands
	// in for the park itself.
	freeProviders map[string]bool
	// waitQueried records the providers of every target set the wait layer was
	// asked about (SlotWaitTargets / HasRecoveredUntried): what forward let the
	// layer see. parkedOn records, per park, the targets it waited on.
	waitQueried [][]string
	parkedOn    [][]string
	// triedQueries keeps the tried set of every HasRecoveredUntried call: what
	// forward told the wait layer the finished pass had tried.
	triedQueries []map[string]bool
	// latch owns the (session, route) latch and repeat-turn window exactly
	// like production. Construction must go through newFakeRouteState so the
	// generation gate matches the harness snapshots (Generation 1).
	latch *runtimedomain.Manager
	// refreshMu guards refreshes, the RefreshSticky calls the pipeline made.
	refreshMu sync.Mutex
	refreshes []stickyRefresh
}

// RefreshSticky delegates to the real Manager (the production three-way rule)
// and records the call for assertions.
func (s *fakeRouteState) RefreshSticky(exposed, sessionKey, provider string, scheduledAt, now time.Time, generation uint64) bool {
	s.refreshMu.Lock()
	s.refreshes = append(s.refreshes, stickyRefresh{exposed: exposed, sessionKey: sessionKey, provider: provider, scheduledAt: scheduledAt, now: now})
	s.refreshMu.Unlock()
	return s.latch.RefreshSticky(runtimedomain.StickyKey(sessionKey, exposed), runtimedomain.Sticky{Provider: provider, Since: now}, scheduledAt, generation)
}

func (s *fakeRouteState) refreshed() []stickyRefresh {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	return append([]stickyRefresh(nil), s.refreshes...)
}

// newFakeRouteState builds a fakeRouteState whose real Manager sits at the
// given generation (harness snapshots use Generation 1).
func newFakeRouteState(generation uint64) *fakeRouteState {
	m := &runtimedomain.Manager{}
	m.ReplaceGeneration(generation, nil)
	return &fakeRouteState{pins: map[string]bool{}, latch: m}
}

func (s *fakeRouteState) PinForces(exposed string, ordered []RouteTarget, parentOf map[string]string) bool {
	return s.pins[exposed]
}
func (s *fakeRouteState) EvaluateWaitState(targets []RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) WaitState {
	s.noteWaitQuery(targets)
	s.refreshMu.Lock()
	s.triedQueries = append(s.triedQueries, tried)
	s.refreshMu.Unlock()
	var waitable []RouteTarget
	if s.saturatedProviders == nil {
		if s.saturated {
			waitable = targets
		}
	} else {
		waitable = make([]RouteTarget, 0, len(targets))
		for _, t := range targets {
			if s.saturatedProviders[t.Provider] {
				waitable = append(waitable, t)
			}
		}
	}
	return WaitState{
		AllDown:          s.allDown,
		AllRateLimited:   s.allRateLimited,
		Earliest:         now.Add(s.earliestIn),
		Waitable:         waitable,
		RecoveredUntried: s.recoveredUntried,
	}
}

// noteWaitQuery records one wait-layer query; waitSaw reports whether the
// named provider was ever in one.
func (s *fakeRouteState) noteWaitQuery(targets []RouteTarget) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	providers := make([]string, 0, len(targets))
	for _, t := range targets {
		providers = append(providers, t.Provider)
	}
	s.waitQueried = append(s.waitQueried, providers)
}

func (s *fakeRouteState) waitSaw(provider string) bool {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	for _, query := range s.waitQueried {
		for _, p := range query {
			if p == provider {
				return true
			}
		}
	}
	return false
}
func (s *fakeRouteState) WaitInflightSlot(targets []RouteTarget, quotaMaxAge, max time.Duration, ctx context.Context) bool {
	if s.freeProviders != nil {
		for _, t := range targets {
			if s.freeProviders[t.Provider] {
				return false // a slot is already free: the Manager returns at once
			}
		}
	}
	s.refreshMu.Lock()
	providers := make([]string, 0, len(targets))
	for _, t := range targets {
		providers = append(providers, t.Provider)
	}
	s.parkedOn = append(s.parkedOn, providers)
	s.refreshMu.Unlock()
	_, canceled := s.waitSlot(max)
	return canceled
}

// parkedOnProviders lists, per park, the providers the wait was parked on.
func (s *fakeRouteState) parkedOnProviders() [][]string {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	return append([][]string(nil), s.parkedOn...)
}
func (s *fakeRouteState) QuotaFreshnessMaxAge(cfg *Config) time.Duration { return s.quotaMaxAge }

func (s *fakeRouteState) FilterDisabledTargets(targets []RouteTarget, parentOf map[string]string) []RouteTarget {
	if len(s.disabled) == 0 {
		return targets
	}
	kept := make([]RouteTarget, 0, len(targets))
	for _, t := range targets {
		if s.disabled[t.Provider] {
			continue
		}
		kept = append(kept, t)
	}
	return kept
}

var _ RouteState = (*fakeRouteState)(nil)

// fakeUpstream records requests and answers with a programmable responder.
type fakeUpstream struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
	paths  []string
}

func newFakeUpstream(t *testing.T, respond http.HandlerFunc) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		f.mu.Lock()
		f.bodies = append(f.bodies, string(body))
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUpstream) hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func (f *fakeUpstream) lastBody() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		return ""
	}
	return f.bodies[len(f.bodies)-1]
}

// harness bundles one Services set, one RouteState and the fakes behind them.
type harness struct {
	svc    Services
	state  *fakeRouteState
	gate   *fakeHealthGate
	fx     *fakeEffects
	events *counters.Hub
}

func newHarness() *harness {
	gate := newFakeHealthGate()
	fx := &fakeEffects{}
	events := counters.NewHub()
	h := &harness{state: newFakeRouteState(1), gate: gate, fx: fx, events: events}
	h.state.quotaMaxAge = time.Minute
	h.svc = Services{
		Client:     &http.Client{Timeout: 30 * time.Second},
		Metrics:    counters.NewMetricsStore(),
		Tokens:     counters.NewTokenCounter(),
		Agents:     counters.NewAgentCounter(),
		Events:     events,
		NewState:   func(Snapshot, Runtime) State { return gate },
		NewEffects: func(generation uint64) Effects { return fx },
		Schedule:   passthroughSchedule,
	}
	return h
}

// passthroughSchedule keeps the route order (no health/quota filtering).
func passthroughSchedule(cfg *Config, parentOf map[string]string, exposed, sessionKey string, stickyOff bool, targets []RouteTarget, routeKeys map[string]bool, generation uint64) ([]RouteTarget, string, string) {
	return targets, "", ""
}

// snapshot builds a single-generation Snapshot over the given config; every
// configured provider gets a fakeProv implementation.
func (h *harness) snapshot(cfg *Config) Snapshot {
	providers := map[string]provider.Provider{}
	for name := range cfg.Providers {
		providers[name] = &fakeProv{key: "key-" + name}
	}
	routes := cfg.Routes
	return Snapshot{
		Cfg:            cfg,
		Generation:     1,
		Providers:      providers,
		PoolIndex:      map[string][]string{},
		ParentOf:       map[string]string{},
		ExpandedRoutes: routes,
		RouteKeys:      routeKeySetOf(routes),
	}
}

func routeKeySetOf(routes map[string][]RouteTarget) map[string]bool {
	keys := make(map[string]bool, len(routes))
	for k := range routes {
		keys[k] = true
	}
	return keys
}

// serve drives the pipeline once and returns the recorder.
func (h *harness) serve(snap Snapshot, proto, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	Serve(h.svc, h.state, snap, proto, w, r, "req-test")
	return w
}

// endEvents collects the hub's "end" events for one request id.
func (h *harness) endEvents(requestID string) []counters.Event {
	var out []counters.Event
	for _, e := range h.events.Snapshot() {
		if e.Type == "end" && e.RequestID == requestID {
			out = append(out, e)
		}
	}
	return out
}

func r6DecisionsStatusResponder(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func r6CaptureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	original, flags, level := log.Writer(), log.Flags(), logx.CurrentLevel()
	log.SetOutput(&logs)
	log.SetFlags(0)
	logx.SetLevel("info")
	t.Cleanup(func() {
		log.SetOutput(original)
		log.SetFlags(flags)
		logx.SetLevel(level.String())
	})
	return &logs
}
