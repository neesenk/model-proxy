package forward

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"model-proxy/internal/observe/requestlog"
)

// TestServeClientGoneAfterFailedHopLogsAbandonedChain: a caller that leaves
// while a redispatch is in flight ends the failover chain with nothing more
// in serve.log than the earlier "failed (status N); trying next" line — the
// next hop returns client-gone, no terminal row is written and the leg stays
// as an unanswered request's row. Without a closing line the chain reads as
// lost: 2026-11-30 had three (18:53:45 ×2, 21:14:46), each ending at
// "trying next" with neither a commit nor a failure behind it. The closing
// line must name the cause: a peer that walked away is not the server's own
// force-close (decision 63).
func TestServeClientGoneAfterFailedHopLogsAbandonedChain(t *testing.T) {
	t.Run("peer walked away: attributed to the client", func(t *testing.T) {
		logs, legs, terminal := serveAbandonedMidFailover(t, func() (context.Context, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			return ctx, cancel
		})

		if terminal != nil {
			t.Errorf("client-gone request logged a terminal row %+v — it never answered the client", terminal)
		}
		if len(legs) != 1 || legs[0].Status != http.StatusServiceUnavailable {
			t.Fatalf("legs = %+v, want the first hop's 503 leg kept as the request's newest row", legs)
		}
		want := "[proto=openai model=m] failover abandoned after 1 failed hop(s): the client disconnected before the next attempt answered — the last leg stays as an unanswered request's row"
		got := abandonedChainLines(logs)
		if len(got) != 1 || got[0] != want {
			t.Errorf("abandoned-chain log = %q, want exactly one line %q", got, want)
		}
		if strings.Contains(logs.String(), "server closed") {
			t.Errorf("a peer walk-away must not read as a server close; log output:\n%s", logs.String())
		}
	})

	t.Run("server force-close on a hop that ran: the executor's own line closes the chain, forward adds none", func(t *testing.T) {
		logs, _, _ := serveAbandonedMidFailover(t, func() (context.Context, func()) {
			ctx, cancel := context.WithCancelCause(context.Background())
			return ctx, func() { cancel(errors.New("shutdown: test force-close")) }
		})

		if got := abandonedChainLines(logs); len(got) != 0 {
			t.Errorf("a server close on an executed hop already has its line; forward must not add %q", got)
		}
		want := "[proto=openai provider=blocked] server closed the client connection before the upstream answered — attempt abandoned without a verdict (shutdown: test force-close)"
		if got := strings.Count(logs.String(), want); got != 1 {
			t.Errorf("server-close lines = %d, want exactly one %q; log output:\n%s", got, want, logs.String())
		}
		if strings.Contains(logs.String(), "client disconnected") {
			t.Errorf("a server force-close must not read as a client disconnect; log output:\n%s", logs.String())
		}
	})
}

// TestNoteAbandonedChainAttributesByCause pins the closing line's wording at
// the one site where no executor line exists — the loop-top guard that stops
// the chain before the next hop runs (hopExecuted=false): both causes speak,
// each in its own words. With hopExecuted=true a server close stays with the
// executor's line, and a chain that wrote no leg stays unlogged either way.
func TestNoteAbandonedChainAttributesByCause(t *testing.T) {
	peerCtx, peerLeave := context.WithCancel(context.Background())
	peerLeave()
	serverCtx, serverLeave := context.WithCancelCause(context.Background())
	serverLeave(errors.New("shutdown: test force-close"))
	const clientLine = "[proto=openai model=m] failover abandoned after 1 failed hop(s): the client disconnected before the next attempt answered — the last leg stays as an unanswered request's row"
	const serverLine = "[proto=openai model=m] failover abandoned after 1 failed hop(s): server closed the client connection before the next attempt answered (shutdown: test force-close)"

	cases := []struct {
		name        string
		failedHops  int
		ctx         context.Context
		hopExecuted bool
		wantLines   []string
	}{
		{name: "peer walked away, next hop never ran", failedHops: 1, ctx: peerCtx, wantLines: []string{clientLine}},
		{name: "peer walked away, next hop ran", failedHops: 1, ctx: peerCtx, hopExecuted: true, wantLines: []string{clientLine}},
		{name: "server closed, next hop never ran", failedHops: 1, ctx: serverCtx, wantLines: []string{serverLine}},
		{name: "server closed, next hop ran: the executor's line already says so", failedHops: 1, ctx: serverCtx, hopExecuted: true},
		{name: "no leg written: nothing to close (peer)", failedHops: 0, ctx: peerCtx},
		{name: "no leg written: nothing to close (server)", failedHops: 0, ctx: serverCtx},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := r6CaptureLogs(t)
			noteAbandonedChain("openai", "m", tc.failedHops, tc.ctx, tc.hopExecuted)
			var got []string
			if s := strings.TrimSpace(logs.String()); s != "" {
				got = strings.Split(s, "\n")
			}
			if strings.Join(got, "\n") != strings.Join(tc.wantLines, "\n") {
				t.Errorf("lines = %q, want %q", got, tc.wantLines)
			}
		})
	}
}

// TestServeClientGoneBeforeAnyHopFailedStaysUnlogged: a caller that leaves
// before any hop failed is routine and keeps leaving no line — nothing was
// opened that a closing line would close.
func TestServeClientGoneBeforeAnyHopFailedStaysUnlogged(t *testing.T) {
	up := newFakeUpstream(t, openaiOKResponder("never reached"))
	logs := r6CaptureLogs(t)
	h, rows := newTerminalLogHarness(t)
	cfg := terminalRowConfig(
		map[string]Provider{"up": {OpenAIBaseURL: up.srv.URL, Provider: "test-static"}},
		RouteTarget{Provider: "up", Model: "x"},
	)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // gone before the request is served: the first hop is already client-gone
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(openaiChatBody())).WithContext(ctx)
	Serve(h.svc, h.state, h.snapshot(cfg), "openai", httptest.NewRecorder(), r, "req-test")

	if up.hits() != 0 {
		t.Errorf("upstream hits = %d, want 0", up.hits())
	}
	if got := abandonedChainLines(logs); len(got) != 0 {
		t.Errorf("a caller that left before any hop failed must stay unlogged, got %q", got)
	}
	legs, terminal := splitTerminalRows(t, rows())
	if len(legs) != 0 || terminal != nil {
		t.Errorf("rows = legs %+v terminal %+v, want none", legs, terminal)
	}
}

// serveAbandonedMidFailover runs one request whose first hop answers 503 and
// whose second hop blocks until released, cancels the caller's context once
// that second hop is in flight (i.e. after the first leg was written), and
// returns the captured log, the request-log legs and the terminal row (nil:
// none is written). newCallerContext builds the request context and the
// function that ends it.
func serveAbandonedMidFailover(t *testing.T, newCallerContext func() (context.Context, func())) (*bytes.Buffer, []requestlog.Record, *requestlog.Record) {
	t.Helper()
	first := newFakeUpstream(t, r6DecisionsStatusResponder(http.StatusServiceUnavailable, `{"error":"unavailable"}`))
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
	fallback := newFakeUpstream(t, openaiOKResponder("never reached"))
	logs := r6CaptureLogs(t)
	h, rows := newTerminalLogHarness(t)
	cfg := terminalRowConfig(
		map[string]Provider{
			"first":    {OpenAIBaseURL: first.srv.URL, Provider: "test-static"},
			"blocked":  {OpenAIBaseURL: blocked.URL, Provider: "test-static"},
			"fallback": {OpenAIBaseURL: fallback.srv.URL, Provider: "test-static"},
		},
		RouteTarget{Provider: "first", Model: "x"},
		RouteTarget{Provider: "blocked", Model: "y"},
		RouteTarget{Provider: "fallback", Model: "z"},
	)
	snap := h.snapshot(cfg)
	ctx, leave := newCallerContext()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(openaiChatBody())).WithContext(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(h.svc, h.state, snap, "openai", httptest.NewRecorder(), r, "req-test")
	}()

	<-hit // the redispatch is in flight; the first hop's leg is already written
	leave()
	<-served
	if releaseOnce.CompareAndSwap(false, true) {
		close(release)
	}

	if fallback.hits() != 0 {
		t.Errorf("fallback hits = %d, want 0 (the chain stops at the client-gone hop)", fallback.hits())
	}
	legs, terminal := splitTerminalRows(t, rows())
	return logs, legs, terminal
}

func abandonedChainLines(logs *bytes.Buffer) []string {
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, "failover abandoned") {
			lines = append(lines, line)
		}
	}
	return lines
}
