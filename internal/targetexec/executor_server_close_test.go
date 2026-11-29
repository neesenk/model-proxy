package targetexec

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
)

// Regression (serve audit 2026-11-29): the 02:50 restart's drain deadline
// force-closed two in-flight streams (31s and 34s into generation, ~700 KB of
// reasoning delivered each), and serve.log said twice "client disconnected
// mid-stream — synthesized terminal not delivered; not an upstream fault".
// The shutdown — not the client — closed those connections, and a daily audit
// counts such lines as client walk-aways. net/http cancels a request context
// with a bare context.Canceled whoever closes the connection, so the executor
// could not tell them apart. The HTTP drain gate now cancels admitted request
// contexts with an explicit cause BEFORE force-closing (cli/serve
// TransportHandlerGate.CancelInFlight) and context.Cause carries it here. The
// orchestration outcome is unchanged — the connection is gone either way —
// only the attribution names the server.

// errServerForcedClose stands in for the drain gate's cause.
var errServerForcedClose = errors.New("shutdown: HTTP drain deadline exceeded, connection force-closed")

// serverClosesOnFirstWrite replays the gate's force-close order on a real
// connection: the request context ends with the explicit cause, then the next
// client write hits the dead conn (closedPeerWriter's sticky error) while
// buffered upstream data is still arriving.
type serverClosesOnFirstWrite struct {
	closedPeerWriter
	cancel context.CancelCauseFunc
	once   sync.Once
}

func (writer *serverClosesOnFirstWrite) Write(p []byte) (int, error) {
	writer.once.Do(func() { writer.cancel(errServerForcedClose) })
	return writer.closedPeerWriter.Write(p)
}

// parkedUntilContextDoer is an upstream that has not answered when the
// request context ends — the pre-commit shape of a force-close.
type parkedUntilContextDoer struct{}

func (*parkedUntilContextDoer) Do(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// Path ①: the watcher synthesized a terminal (the cancel interrupted the
// parked upstream Read) for a client connection the server itself closed.
func TestExecutorStreamServerCloseIsLoggedAsServerClose(t *testing.T) {
	logs := captureLogs(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil).WithContext(ctx)
	doer := &parkedSSEDoer{headersServed: make(chan struct{})}
	done := make(chan Result, 1)
	go func() {
		done <- (Executor{Client: doer, State: &executorState{}}).Execute(streamingAttempt(t, request, httptest.NewRecorder()))
	}()
	<-doer.headersServed
	cancel(errServerForcedClose)
	select {
	case result := <-done:
		if !result.Committed {
			t.Fatalf("result = %+v; headers had committed, the stream copy must finish committed", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after the server closed the connection")
	}

	logged := logs.String()
	assertLoggedOnce(t, logged,
		"[proto=openai provider=upstream] server closed the client connection mid-stream — synthesized terminal not delivered; not an upstream fault ("+errServerForcedClose.Error()+")")
	if strings.Contains(logged, "client disconnected") {
		t.Fatalf("the server's own force-close was attributed to the client:\n%s", logged)
	}
}

// Path ③: buffered upstream data trips the client write before any upstream
// end is observed — nothing is synthesized, and the line must still name the
// server.
func TestExecutorStreamServerCloseBeforeTerminalIsLoggedAsServerClose(t *testing.T) {
	logs := captureLogs(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil).WithContext(ctx)
	body := &flowingBody{chunks: 3, closed: make(chan struct{})}
	writer := &serverClosesOnFirstWrite{cancel: cancel}
	result := (Executor{Client: &flowingSSEDoer{body: body}, State: &executorState{}}).Execute(
		streamingAttemptWithRuntime(t, Runtime{}, request, writer))
	if !result.Committed {
		t.Fatalf("result = %+v; headers had committed, the stream copy must finish committed", result)
	}
	if body.served < 2 {
		t.Fatalf("served = %d chunks; want the failing write to be preceded by flowing upstream data", body.served)
	}

	logged := logs.String()
	assertLoggedOnce(t, logged,
		"[proto=openai provider=upstream] server closed the client connection mid-stream before its terminal — nothing synthesized; not an upstream fault ("+errServerForcedClose.Error()+")")
	if strings.Contains(logged, "client disconnected") {
		t.Fatalf("the server's own force-close was attributed to the client:\n%s", logged)
	}
}

// Path ④ on both copy paths: the converter appended its fail-closed error
// terminal for a client connection the server itself closed.
func TestExecutorConvertedStreamServerCloseIsLoggedAsServerClose(t *testing.T) {
	for name, runtime := range map[string]Runtime{
		"plain copy":     {},
		"keepalive copy": {Scheduling: configdomain.Scheduling{StreamKeepalive: "1h"}},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil).WithContext(ctx)
			writer := &clientLeavesOnFirstWrite{ResponseWriter: httptest.NewRecorder(), cancel: func() { cancel(errServerForcedClose) }}
			result := (Executor{Client: &parkedAnthropicDoer{}, State: &executorState{}}).Execute(
				convertedStreamingAttempt(t, runtime, request, writer))
			if !result.Committed {
				t.Fatalf("result = %+v; headers had committed, the stream copy must finish committed", result)
			}

			logged := logs.String()
			assertLoggedOnce(t, logged,
				"[proto=openai provider=upstream] server closed the client connection mid-stream — converted error terminal not delivered; not an upstream fault ("+errServerForcedClose.Error()+")")
			if strings.Contains(logged, "client disconnected") {
				t.Fatalf("the server's own force-close was attributed to the client:\n%s", logged)
			}
		})
	}
}

// Pre-commit: the server closes the connection while the upstream has not
// answered. The attempt ends exactly as a client walk-away does (no verdict,
// no failover), but serve.log must say who closed it — an in-flight handler
// cut before its first byte is otherwise invisible (no attribution line, no
// request-log row) and the drain warn's handler count cannot be reconciled.
func TestExecutorServerCloseBeforeUpstreamAnswerIsLoggedAsServerClose(t *testing.T) {
	logs := captureLogs(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errServerForcedClose)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil).WithContext(ctx)
	result := (Executor{Client: &parkedUntilContextDoer{}, State: &executorState{}}).Execute(
		streamingAttempt(t, request, httptest.NewRecorder()))
	if result.Committed || result.Outcome != OutcomeClientGone {
		t.Fatalf("result = %+v; a closed client connection before the upstream answered must stay OutcomeClientGone", result)
	}
	assertLoggedOnce(t, logs.String(),
		"[proto=openai provider=upstream] server closed the client connection before the upstream answered — attempt abandoned without a verdict ("+errServerForcedClose.Error()+")")
}

// Control: a CLIENT that walks away before the upstream answers stays
// unlogged — the routine case must not start producing lines.
func TestExecutorClientGoneBeforeUpstreamAnswerStaysUnlogged(t *testing.T) {
	logs := captureLogs(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil).WithContext(ctx)
	result := (Executor{Client: &parkedUntilContextDoer{}, State: &executorState{}}).Execute(
		streamingAttempt(t, request, httptest.NewRecorder()))
	if result.Committed || result.Outcome != OutcomeClientGone {
		t.Fatalf("result = %+v", result)
	}
	if logged := logs.String(); strings.Contains(logged, "server closed") || strings.Contains(logged, "disconnected") {
		t.Fatalf("a client walk-away before the upstream answered must not log an attribution line:\n%s", logged)
	}
}

// Control: a DEADLINE on the request context also arrives with a non-default
// cause, but it is a timeout, not a closed connection — it keeps the
// documented caller-deadline attribution instead of being read as the server
// closing the connection. The context is expired up front, so nothing here
// depends on timing.
func TestExecutorStreamCallerDeadlineIsNotLoggedAsServerClose(t *testing.T) {
	logs := captureLogs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil).WithContext(ctx)
	result := (Executor{Client: &parkedSSEDoer{headersServed: make(chan struct{})}, State: &executorState{}}).Execute(
		streamingAttempt(t, request, httptest.NewRecorder()))
	if !result.Committed {
		t.Fatalf("result = %+v; headers had committed, the stream copy must finish committed", result)
	}

	logged := logs.String()
	if strings.Contains(logged, "server closed") {
		t.Fatalf("a caller deadline was attributed to the server closing the connection:\n%s", logged)
	}
	assertLoggedOnce(t, logged,
		"[proto=openai provider=upstream] client disconnected mid-stream — synthesized terminal not delivered; not an upstream fault")
}
