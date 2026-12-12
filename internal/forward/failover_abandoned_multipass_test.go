package forward

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"model-proxy/internal/observe/requestlog"
)

// perPassSchedule stands in for a scheduler whose availability picture changes
// between passes: scheduling call N returns only chains[N-1]. The sibling a
// pass leaves out was unavailable when that pass was scheduled (saturated,
// cooling, model-locked) and is back by the next one — the state forward
// re-reads after every failed pass. Later calls repeat the last chain.
func perPassSchedule(chains ...[]RouteTarget) func(*Config, map[string]string, string, string, bool, []RouteTarget, map[string]bool, uint64) ([]RouteTarget, string, string) {
	var calls atomic.Int32
	return func(_ *Config, _ map[string]string, _, _ string, _ bool, _ []RouteTarget, _ map[string]bool, _ uint64) ([]RouteTarget, string, string) {
		n := int(calls.Add(1)) - 1
		if n >= len(chains) {
			n = len(chains) - 1
		}
		return chains[n], "", ""
	}
}

// laterPassMoment is when the caller leaves relative to the later pass.
type laterPassMoment int

const (
	// laterPassWhileHopInFlight: the later pass's hop is blocked upstream and
	// the caller cancels once it is in flight — the executor's client-gone
	// exit.
	laterPassWhileHopInFlight laterPassMoment = iota
	// laterPassBeforeNextHop: the caller cancels on forward's first state
	// re-read after the failed pass — the legs are written, the next pass has
	// not been scheduled — so the later pass stops at its loop-top guard
	// before any hop runs.
	laterPassBeforeNextHop
)

// TestServeClientGoneInLaterPassAfterFailedHopLogsAbandonedChain: a chain can
// carry its legs in an earlier pass — the first pass tried the target that was
// available and failed, a sibling recovered, forward re-ran scheduling — and
// the caller leaves during the later pass. Both serveOnce exits (the loop-top
// guard and a hop that returns client-gone) used to count only the hops of the
// CURRENT pass, so a chain whose legs all belonged to an earlier pass closed
// with no line at all: serve.log ended it at the first pass's "…; trying next"
// and it read as lost. 2026-12-09 07:28:00 had 65 at once: 76 in-flight aqp
// requests hit unexpected EOF within two milliseconds, 11 chains answered
// afterwards, and the other 65 were left with one leg and no terminal row —
// 65 leg-only requests, zero closing lines. The closing line must speak and
// count every leg the chain wrote.
func TestServeClientGoneInLaterPassAfterFailedHopLogsAbandonedChain(t *testing.T) {
	const want = "[proto=openai model=m] failover abandoned after 1 failed hop(s): the client disconnected before the next attempt answered — the last leg stays as an unanswered request's row"

	t.Run("the next pass's hop is in flight: the executor exit", func(t *testing.T) {
		logs, legs, terminal := serveAbandonedAcrossPasses(t, laterPassWhileHopInFlight, nil, 1)

		if terminal != nil {
			t.Errorf("client-gone request logged a terminal row %+v — it never answered the client", terminal)
		}
		if len(legs) != 1 || legs[0].Status != http.StatusServiceUnavailable {
			t.Fatalf("legs = %+v, want the first pass's 503 leg kept as the request's newest row", legs)
		}
		if got := abandonedChainLines(logs); len(got) != 1 || got[0] != want {
			t.Errorf("abandoned-chain log = %q, want exactly one line %q", got, want)
		}
	})

	t.Run("the caller leaves between the passes: the loop-top guard", func(t *testing.T) {
		logs, legs, terminal := serveAbandonedAcrossPasses(t, laterPassBeforeNextHop, nil, 1)

		if terminal != nil {
			t.Errorf("client-gone request logged a terminal row %+v — it never answered the client", terminal)
		}
		if len(legs) != 1 || legs[0].Status != http.StatusServiceUnavailable {
			t.Fatalf("legs = %+v, want the first pass's 503 leg kept as the request's newest row", legs)
		}
		if got := abandonedChainLines(logs); len(got) != 1 || got[0] != want {
			t.Errorf("abandoned-chain log = %q, want exactly one line %q", got, want)
		}
	})

	t.Run("server force-close on the later hop: the executor's own line closes the chain, forward adds none", func(t *testing.T) {
		logs, _, _ := serveAbandonedAcrossPasses(t, laterPassWhileHopInFlight, func() (context.Context, func()) {
			ctx, cancel := context.WithCancelCause(context.Background())
			return ctx, func() { cancel(errors.New("shutdown: test force-close")) }
		}, 1)

		if got := abandonedChainLines(logs); len(got) != 0 {
			t.Errorf("a server close on an executed hop already has its line; forward must not add %q", got)
		}
		const executorLine = "[proto=openai provider=blocked] server closed the client connection before the upstream answered — attempt abandoned without a verdict (shutdown: test force-close)"
		if got := strings.Count(logs.String(), executorLine); got != 1 {
			t.Errorf("server-close lines = %d, want exactly one %q; log output:\n%s", got, executorLine, logs.String())
		}
	})

	t.Run("three passes: the count covers every leg the chain wrote", func(t *testing.T) {
		logs, legs, terminal := serveAbandonedAcrossPasses(t, laterPassWhileHopInFlight, nil, 2)
		const wantThree = "[proto=openai model=m] failover abandoned after 2 failed hop(s): the client disconnected before the next attempt answered — the last leg stays as an unanswered request's row"
		if terminal != nil {
			t.Errorf("client-gone request logged a terminal row %+v — it never answered the client", terminal)
		}
		if len(legs) != 2 {
			t.Fatalf("legs = %+v, want the 503 legs of the first two passes", legs)
		}
		if got := abandonedChainLines(logs); len(got) != 1 || got[0] != wantThree {
			t.Errorf("abandoned-chain log = %q, want exactly one line %q", got, wantThree)
		}
	})
}

// cancelOnFirstStateRead ends the caller's context on the first CooldownState
// read: forward performs it right after a failed pass, before deciding whether
// to run another, so the next pass opens on an already-dead context with no
// timing dependency.
type cancelOnFirstStateRead struct {
	*fakeRouteState
	leave func()
	once  sync.Once
}

func (s *cancelOnFirstStateRead) EvaluateWaitState(targets []RouteTarget, tried map[string]bool, now time.Time, quotaMaxAge time.Duration) WaitState {
	s.once.Do(s.leave)
	return s.fakeRouteState.EvaluateWaitState(targets, tried, now, quotaMaxAge)
}

// serveAbandonedAcrossPasses runs one request over failingPasses+1 passes:
// each of the first failingPasses passes schedules one 503-answering target
// ALONE (the rest of the route was unavailable when it was scheduled) and
// writes one leg; forward finds the recovered sibling `blocked` and re-runs
// scheduling; `blocked` is the next pass's single target. The caller leaves at
// moment (newCallerContext nil: a peer that walks away). It returns the
// captured log, the request-log legs and the terminal row (nil: none is
// written).
func serveAbandonedAcrossPasses(t *testing.T, moment laterPassMoment, newCallerContext func() (context.Context, func()), failingPasses int) (*bytes.Buffer, []requestlog.Record, *requestlog.Record) {
	t.Helper()
	unavailable := r6DecisionsStatusResponder(http.StatusServiceUnavailable, `{"error":"unavailable"}`)
	first := newFakeUpstream(t, unavailable)
	second := newFakeUpstream(t, unavailable)
	hit := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce atomic.Bool
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit <- struct{}{}
		// Go's http1 transport does not promptly close an outbound connection
		// that carried a request BODY when the round trip is canceled, so the
		// handler's r.Context() never fires: release explicitly.
		<-release
	}))
	defer blocked.Close()
	defer func() {
		if releaseOnce.CompareAndSwap(false, true) {
			close(release)
		}
	}()

	logs := r6CaptureLogs(t)
	h, rows := newTerminalLogHarness(t)
	h.state.recoveredUntried = true // the sibling the failed pass left out is back
	targets := []RouteTarget{{Provider: "first", Model: "x"}}
	chains := [][]RouteTarget{targets[:1]}
	if failingPasses == 2 {
		targets = append(targets, RouteTarget{Provider: "second", Model: "y"})
		chains = append(chains, targets[1:2])
	}
	targets = append(targets, RouteTarget{Provider: "blocked", Model: "z"})
	chains = append(chains, targets[len(targets)-1:])
	h.svc.Schedule = perPassSchedule(chains...)
	cfg := terminalRowConfig(
		map[string]Provider{
			"first":   {OpenAIBaseURL: first.srv.URL, Provider: "test-static"},
			"second":  {OpenAIBaseURL: second.srv.URL, Provider: "test-static"},
			"blocked": {OpenAIBaseURL: blocked.URL, Provider: "test-static"},
		},
		targets...,
	)
	cfg.Scheduling = Scheduling{RetryWait: "3s"}
	snap := h.snapshot(cfg)

	if newCallerContext == nil {
		newCallerContext = func() (context.Context, func()) {
			return context.WithCancel(context.Background())
		}
	}
	ctx, leave := newCallerContext()
	var state RouteState = h.state
	if moment == laterPassBeforeNextHop {
		state = &cancelOnFirstStateRead{fakeRouteState: h.state, leave: leave}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(openaiChatBody())).WithContext(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(h.svc, state, snap, "openai", httptest.NewRecorder(), r, "req-test")
	}()

	if moment == laterPassWhileHopInFlight {
		<-hit // the later pass's hop is in flight; the earlier legs are written
		leave()
	}
	<-served
	if releaseOnce.CompareAndSwap(false, true) {
		close(release)
	}
	if moment == laterPassBeforeNextHop && len(hit) != 0 {
		t.Errorf("the blocked hop ran although the caller left before the next pass")
	}
	if second.hits() != failingPasses-1 {
		t.Errorf("second hits = %d, want %d", second.hits(), failingPasses-1)
	}

	legs, terminal := splitTerminalRows(t, rows())
	return logs, legs, terminal
}
