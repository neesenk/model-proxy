package targetexec

import (
	"io"
	"net/http"
	"testing"
	"time"

	"model-proxy/internal/testsyn"
)

// stallingFirstDoer parks its FIRST dispatch on a release channel — the test
// goroutine decides when the hop's first try ends — and answers it with the
// configured outcome; every later dispatch answers 200 immediately.
type stallingFirstDoer struct {
	firstErr  error
	firstResp *http.Response
	entered   chan time.Time
	release   chan struct{}
	calls     int
}

func (d *stallingFirstDoer) Do(*http.Request) (*http.Response, error) {
	d.calls++
	if d.calls == 1 {
		d.entered <- time.Now()
		<-d.release
		if d.firstErr != nil {
			return nil, d.firstErr
		}
		return d.firstResp, nil
	}
	return testResponse(http.StatusOK, `{"ok":true}`), nil
}

// TestExecutorCommittedTimingSpansInPlaceRetries: the timing a committed
// attempt reports — its origin (Started) and the latencies derived from it
// (UpstreamMilliseconds, TTFTMilliseconds, TotalMilliseconds) — spans the
// WHOLE hop, every same-target in-place retry included. A redispatch or an
// auth refresh is not a new hop: the caller waited through the earlier try,
// and a clock restarted at the last dispatch hid that wait from the request
// log's latency_ms/ttft_ms, the LAT/TTFT samples and the scheduling quality
// EWMA (2026-12-03: a 60s stall before an unexpected EOF committed as 51s
// with TTFT 30s). A failed leg's wall time already spans its retries (forward
// stamps hopStarted before Execute); the committed hop keeps the same origin.
func TestExecutorCommittedTimingSpansInPlaceRetries(t *testing.T) {
	cases := []struct {
		name      string
		firstErr  error
		firstResp *http.Response
	}{
		{name: "fast-fail redispatch", firstErr: fastFailConnError(io.ErrUnexpectedEOF)},
		{name: "401 auth refresh", firstResp: testResponse(http.StatusUnauthorized, "expired")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := &executorTestProvider{}
			attempt, writer := testAttempt(provider, `{"model":"model"}`, Policy{LastTarget: true})
			doer := &stallingFirstDoer{
				firstErr:  tc.firstErr,
				firstResp: tc.firstResp,
				entered:   make(chan time.Time, 1),
				release:   make(chan struct{}),
			}
			state := &executorState{}
			effects := &executorEffects{}
			done := make(chan struct{})
			go func() {
				defer close(done)
				(Executor{Client: doer, State: state, Effects: effects}).Execute(attempt)
			}()
			var firstEntered time.Time
			select {
			case firstEntered = <-doer.entered:
			case <-done:
				t.Fatal("Execute returned before dispatching to the upstream")
			}
			// The first try parks until the clock has demonstrably moved: it
			// then lasted at least hopStall — a lower bound the committed
			// timing must carry (decision-relative window, no fixed sleep).
			const hopStall = 5 * time.Millisecond
			testsyn.WaitUntil(t, "clock advanced past the first try", func() bool {
				return time.Since(firstEntered) >= hopStall
			})
			close(doer.release)
			<-done

			if doer.calls != 2 || effects.commits != 1 || writer.Code != http.StatusOK || state.failures != 0 {
				t.Fatalf("calls=%d effects=%+v state=%+v status=%d", doer.calls, effects, state, writer.Code)
			}
			got := effects.lastCommit
			if got.Started.After(firstEntered) {
				t.Fatalf("committed timing origin restarted at the retry: Started=%s is after the first dispatch (%s) — the caller's wait through the first try is dropped",
					got.Started.Format(time.RFC3339Nano), firstEntered.Format(time.RFC3339Nano))
			}
			// Milliseconds() truncates; hopStall is the guaranteed wall time of
			// the first try alone, so every whole-hop duration clears stallFloor.
			const stallFloor = int64(4)
			if got.UpstreamMilliseconds < stallFloor || got.TTFTMilliseconds < stallFloor || got.TotalMilliseconds < stallFloor {
				t.Fatalf("committed latencies measure from the retry only: upstream=%dms ttft=%dms total=%dms, each must cover the first try (>= %dms)",
					got.UpstreamMilliseconds, got.TTFTMilliseconds, got.TotalMilliseconds, stallFloor)
			}
		})
	}
}
