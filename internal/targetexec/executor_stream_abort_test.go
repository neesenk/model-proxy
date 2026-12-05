package targetexec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/protocol"
)

// Regression (serve audit 2026-11-22): 51 passthrough streams were cut before
// their terminal and left NO line in serve.log — 35 of them force-closed by the
// 21:14 restart's drain deadline, 16 by client disconnects. The terminal
// watcher only reports an end it OBSERVED (upstream EOF/read error); when the
// client-side write fails first, the copy loop returns streamClientGone before
// the watcher ever sees the upstream end, so nothing is synthesized and the
// attribution switch below it is skipped entirely. The same day 40
// streams ended with an upstream error chunk (200 committed, then
// `{"error":{"message":"upstream stream terminated unexpectedly"}}`) — also
// invisible in serve.log, because an upstream error terminal deliberately
// suppresses synthesis AND the log that hangs off it.

// upstreamErrorChunk is the observed live mid-stream abort frame (11-22, 40×): an
// error chunk with no finish_reason and no [DONE].
const upstreamErrorChunk = `data: {"error":{"message":"upstream stream terminated unexpectedly","type":"api_error","code":null,"param":null}}` + "\n\n"

// closedPeerWriter models a net/http response writer whose client connection
// is gone (client disconnect or the server's own shutdown force-close): the
// first small Write still lands in the response bufio buffer and returns nil,
// the Flush onto the dead conn fails silently (http.Flusher.Flush has no error
// return), and only the NEXT Write surfaces the sticky error.
var errClosedPeer = errors.New("write tcp: use of closed network connection")

type closedPeerWriter struct {
	writes int
}

func (writer *closedPeerWriter) Header() http.Header { return make(http.Header) }
func (writer *closedPeerWriter) WriteHeader(int)     {}
func (*closedPeerWriter) Flush()                     {}
func (writer *closedPeerWriter) Write(p []byte) (int, error) {
	writer.writes++
	if writer.writes >= 2 {
		return 0, errClosedPeer
	}
	return len(p), nil
}

// flowingBody keeps yielding non-terminal deltas (the upstream is still
// generating) and only parks once every part was served — the reader-behind-
// writer shape of 37 concurrent streams at a drain deadline, where buffered
// upstream data wins the race against context-cancel propagation.
type flowingBody struct {
	// parts, when set, is served one per Read (distinct arrival shapes);
	// otherwise `chunks` copies of parkedChunk are.
	parts  []string
	chunks int
	served int
	// readsAfterParts counts Reads that reached the parked tail.
	readsAfterParts int
	closed          chan struct{}
	closeOnce       sync.Once
}

func (body *flowingBody) Read(p []byte) (int, error) {
	part := parkedChunk
	if body.parts != nil {
		if body.served >= len(body.parts) {
			body.readsAfterParts++
			<-body.closed
			return 0, io.EOF
		}
		part = body.parts[body.served]
	} else if body.served >= body.chunks {
		body.readsAfterParts++
		<-body.closed
		return 0, io.EOF
	}
	body.served++
	return copy(p, part), nil
}

func (body *flowingBody) Close() error {
	body.closeOnce.Do(func() { close(body.closed) })
	return nil
}

type flowingSSEDoer struct{ body *flowingBody }

func (doer *flowingSSEDoer) Do(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       doer.body,
	}, nil
}

// streamingAttemptWithRuntime is streamingAttempt for attempts that need a
// scheduling config (the keepalive copy path keys off StreamKeepalive).
func streamingAttemptWithRuntime(t *testing.T, runtime Runtime, request *http.Request, writer http.ResponseWriter) Attempt {
	t.Helper()
	return attemptWithRuntimeBody(t, runtime, request, writer, `{"model":"model","stream":true,"messages":[]}`)
}

// attemptWithRuntimeBody is streamingAttemptWithRuntime with the client's
// request body chosen by the caller (streaming or not).
func attemptWithRuntimeBody(t *testing.T, runtime Runtime, request *http.Request, writer http.ResponseWriter, body string) Attempt {
	t.Helper()
	plan := NewPlan(PlanInput{
		Target:          configdomain.RouteTarget{Provider: "upstream", Model: "model"},
		ProviderConfig:  configdomain.Provider{Provider: "test", OpenAIBaseURL: "https://upstream.test"},
		Provider:        &executorTestProvider{},
		ClientProtocol:  protocol.OpenAI,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/chat/completions",
	})
	return NewAttempt(runtime, plan,
		Exchange{Request: request, Writer: writer, Body: []byte(body)},
		Scope{}, Policy{})
}

// TestExecutorStreamPeerClosedWhileDataFlowsIsLoggedAsClientDisconnect: the
// client connection is lost while the upstream still streams and no terminal
// has arrived — serve.log must carry the client-disconnect attribution line
// (it used to carry nothing at all).
func TestExecutorStreamPeerClosedWhileDataFlowsIsLoggedAsClientDisconnect(t *testing.T) {
	logs := captureLogs(t)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	body := &flowingBody{chunks: 3, closed: make(chan struct{})}
	result := (Executor{Client: &flowingSSEDoer{body: body}, State: &executorState{}}).Execute(
		streamingAttemptWithRuntime(t, Runtime{}, request, &closedPeerWriter{}))
	if !result.Committed {
		t.Fatalf("result = %+v; headers had committed, the stream copy must finish committed", result)
	}
	assertLoggedOnce(t, logs.String(),
		"[proto=openai provider=upstream] client disconnected mid-stream before its terminal — nothing synthesized; not an upstream fault")
	if strings.Contains(logs.String(), "upstream stream ended") {
		t.Fatalf("client-side write failure was misattributed as an upstream truncation:\n%s", logs.String())
	}
}

// Same shape on the production copy path: stream_keepalive > 0 selects
// flushCopyHeartbeat, whose reader goroutine delivers the buffered delta that
// trips the sticky write error before any context cancel reaches the Read.
func TestExecutorStreamKeepalivePeerClosedWhileDataFlowsIsLoggedAsClientDisconnect(t *testing.T) {
	logs := captureLogs(t)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	body := &flowingBody{chunks: 3, closed: make(chan struct{})}
	runtime := Runtime{Scheduling: configdomain.Scheduling{StreamKeepalive: "1h"}}
	result := (Executor{Client: &flowingSSEDoer{body: body}, State: &executorState{}}).Execute(
		streamingAttemptWithRuntime(t, runtime, request, &closedPeerWriter{}))
	if !result.Committed {
		t.Fatalf("result = %+v; headers had committed, the stream copy must finish committed", result)
	}
	assertLoggedOnce(t, logs.String(),
		"[proto=openai provider=upstream] client disconnected mid-stream before its terminal — nothing synthesized; not an upstream fault")
}

// Control: once the upstream delivered its terminal, a later write failure cut
// nothing upstream — it is not a mid-stream disconnect and must stay unlogged.
// The terminal arrives in its OWN read so the failing write is the one that
// carried it: the watcher scans on read, before the write can fail.
func TestExecutorStreamPeerClosedAfterTerminalIsNotLoggedAsDisconnect(t *testing.T) {
	logs := captureLogs(t)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	doer := &flowingSSEDoer{body: &flowingBody{parts: []string{parkedChunk, "data: [DONE]\n\n"}, closed: make(chan struct{})}}
	result := (Executor{Client: doer, State: &executorState{}}).Execute(
		streamingAttemptWithRuntime(t, Runtime{}, request, &closedPeerWriter{}))
	if !result.Committed {
		t.Fatalf("result = %+v", result)
	}
	if doer.body.served != 2 || doer.body.readsAfterParts != 0 {
		t.Fatalf("served = %d, parked reads = %d; want the failing write to be the one carrying [DONE]",
			doer.body.served, doer.body.readsAfterParts)
	}
	if strings.Contains(logs.String(), "disconnected") || strings.Contains(logs.String(), "upstream stream ended") {
		t.Fatalf("a complete upstream stream must not log a stream abort:\n%s", logs.String())
	}
}

// TestExecutorStreamUpstreamErrorTerminalIsLogged: the upstream itself ends a
// committed 200 stream with an error terminal (passed through untouched, never
// re-synthesized). serve.log must name the upstream failure — the request log
// records it as a plain status 200, so this line is the only failure evidence.
func TestExecutorStreamUpstreamErrorTerminalIsLogged(t *testing.T) {
	logs := captureLogs(t)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	doer := &sequenceDoer{responses: []*http.Response{{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(bytes.NewBufferString(parkedChunk + upstreamErrorChunk)),
	}}}
	writer := httptest.NewRecorder()
	result := (Executor{Client: doer, State: &executorState{}}).Execute(
		streamingAttemptWithRuntime(t, Runtime{}, request, writer))
	if !result.Committed {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(writer.Body.String(), upstreamErrorChunk) {
		t.Fatalf("the upstream error terminal must reach the client byte-identical:\n%s", writer.Body.String())
	}
	if strings.Contains(writer.Body.String(), "ended without a terminal finish_reason") {
		t.Fatal("an upstream error terminal must not be re-synthesized")
	}
	logged := logs.String()
	assertLoggedOnce(t, logged,
		"[proto=openai provider=upstream] upstream error terminal ended the stream — forwarded to the client as-is, nothing synthesized: "+
			`{"error":{"message":"upstream stream terminated unexpectedly","type":"api_error","code":null,"param":null}}`)
	if strings.Contains(logged, "client disconnected") {
		t.Fatalf("an upstream failure was attributed to the client:\n%s", logged)
	}
}

// Control: a complete passthrough stream leaves no stream-end line at all.
func TestExecutorStreamCompletePassthroughLogsNoStreamEnd(t *testing.T) {
	logs := captureLogs(t)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	complete := parkedChunk + `data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"
	doer := &sequenceDoer{responses: []*http.Response{{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(bytes.NewBufferString(complete)),
	}}}
	result := (Executor{Client: doer, State: &executorState{}}).Execute(
		streamingAttemptWithRuntime(t, Runtime{}, request, httptest.NewRecorder()))
	if !result.Committed {
		t.Fatalf("result = %+v", result)
	}
	if logged := logs.String(); strings.Contains(logged, "stream ended") || strings.Contains(logged, "disconnected") || strings.Contains(logged, "error terminal") {
		t.Fatalf("a complete upstream stream must not log a stream abort:\n%s", logged)
	}
}

// zeroByteErrBody returns an error on its very first Read (zero bytes ever
// delivered), optionally waiting for a context to cancel first.
type zeroByteErrBody struct {
	waitCtx context.Context
	err     error
}

func (b *zeroByteErrBody) Read([]byte) (int, error) {
	if b.waitCtx != nil {
		<-b.waitCtx.Done()
		return 0, b.waitCtx.Err()
	}
	return 0, b.err
}

func (*zeroByteErrBody) Close() error { return nil }

type doerFunc func(*http.Request) (*http.Response, error)

func (fn doerFunc) Do(req *http.Request) (*http.Response, error) { return fn(req) }

// zeroByteTerminal is the protocol-native terminal a passthrough OpenAI stream
// gets when the upstream ends without one — the same bytes for a stream cut
// mid-answer and for one that never started.
const zeroByteTerminal = "data: {\"error\":{\"code\":null,\"message\":\"upstream stream ended without a terminal finish_reason\",\"param\":null,\"type\":\"api_error\"}}\n\n"

// TestExecutorZeroByteStreamAbortedBeforeFirstByte: the five ways a 200
// text/event-stream answer can end before its first body byte (2026-12-02:
// 15 such streams left zero attribution lines and fabricated TTFT into
// first_byte_count / quality EWMA; 2026-12-03: 30 more reached a batch client
// as "200 + empty body"). While the caller is still there the stream is
// terminated fail-closed — the client receives the protocol-native error
// terminal instead of a bare empty 200 — and the abort is attributed in
// serve.log. When the caller already left, nothing is synthesized and the
// exchange stays as the client saw it. Either way the committed attempt
// reports TTFTMilliseconds=0 and Streamed=false: a proxy-written terminal is
// no first token. The clean empty 200 keeps its model lock, which now keys on
// upstream bytes rather than on the bytes the client saw.
func TestExecutorZeroByteStreamAbortedBeforeFirstByte(t *testing.T) {
	// assertNoFirstToken pins the committed attempt: no first-byte evidence.
	assertNoFirstToken := func(t *testing.T, attempt AttemptDTO) {
		t.Helper()
		if attempt.Streamed || attempt.TTFTMilliseconds != 0 {
			t.Fatalf("zero-byte commit fabricated first-byte evidence: streamed=%v ttft=%d",
				attempt.Streamed, attempt.TTFTMilliseconds)
		}
		if attempt.UpstreamBodyStarted == nil || attempt.UpstreamBodyStarted() {
			t.Fatalf("UpstreamBodyStarted must be set and report that no upstream byte arrived (nil=%v)", attempt.UpstreamBodyStarted == nil)
		}
	}

	t.Run("client disconnect before first byte", func(t *testing.T) {
		logs := captureLogs(t)
		reqCtx, cancel := context.WithCancel(context.Background())
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil).WithContext(reqCtx)
		doer := doerFunc(func(upstreamReq *http.Request) (*http.Response, error) {
			// Cancel client context once upstream headers return, before any body byte.
			time.AfterFunc(5*time.Millisecond, cancel)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       &zeroByteErrBody{waitCtx: upstreamReq.Context()},
			}, nil
		})
		state := &executorState{}
		effects := &executorEffects{}
		recorder := httptest.NewRecorder()
		result := (Executor{Client: doer, State: state, Effects: effects}).Execute(
			streamingAttemptWithRuntime(t, Runtime{}, request, recorder))
		if !result.Committed || effects.commits != 1 {
			t.Fatalf("result=%+v commits=%d", result, effects.commits)
		}
		assertLoggedOnce(t, logs.String(),
			"[proto=openai provider=upstream] client disconnected mid-stream before its terminal — nothing synthesized; not an upstream fault")
		if got := recorder.Body.String(); got != "" {
			t.Fatalf("a client that already left must not have a terminal written into its exchange, got %q", got)
		}
		if state.modelFailures != 0 {
			t.Fatalf("client disconnect must not lock model: modelFailures=%d", state.modelFailures)
		}
		assertNoFirstToken(t, effects.lastCommit)
	})

	t.Run("server force-close before first byte", func(t *testing.T) {
		logs := captureLogs(t)
		reqCtx, cancel := context.WithCancelCause(context.Background())
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil).WithContext(reqCtx)
		cause := errors.New("shutdown: HTTP drain deadline exceeded, connection force-closed")
		doer := doerFunc(func(upstreamReq *http.Request) (*http.Response, error) {
			time.AfterFunc(5*time.Millisecond, func() { cancel(cause) })
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       &zeroByteErrBody{waitCtx: upstreamReq.Context()},
			}, nil
		})
		effects := &executorEffects{}
		recorder := httptest.NewRecorder()
		result := (Executor{Client: doer, State: &executorState{}, Effects: effects}).Execute(
			streamingAttemptWithRuntime(t, Runtime{}, request, recorder))
		if !result.Committed {
			t.Fatalf("result=%+v", result)
		}
		assertLoggedOnce(t, logs.String(),
			"[proto=openai provider=upstream] server closed the client connection mid-stream before its terminal — nothing synthesized; not an upstream fault ("+cause.Error()+")")
		if got := recorder.Body.String(); got != "" {
			t.Fatalf("a connection the server is closing must not have a terminal written into it, got %q", got)
		}
		assertNoFirstToken(t, effects.lastCommit)
	})

	t.Run("scheduling timeout before first byte delivers the terminal", func(t *testing.T) {
		logs := captureLogs(t)
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
		doer := doerFunc(func(upstreamReq *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       &zeroByteErrBody{waitCtx: upstreamReq.Context()},
			}, nil
		})
		runtime := Runtime{Scheduling: configdomain.Scheduling{UpstreamTimeout: "20ms"}}
		effects := &executorEffects{}
		recorder := httptest.NewRecorder()
		result := (Executor{Client: doer, State: &executorState{}, Effects: effects}).Execute(
			streamingAttemptWithRuntime(t, runtime, request, recorder))
		if !result.Committed {
			t.Fatalf("result=%+v", result)
		}
		assertLoggedOnce(t, logs.String(),
			"[proto=openai provider=upstream] scheduling timeout ended the stream before its first data line — synthesized terminal delivered")
		if got := recorder.Body.String(); got != zeroByteTerminal {
			t.Fatalf("client bytes = %q, want the protocol-native terminal %q", got, zeroByteTerminal)
		}
		assertNoFirstToken(t, effects.lastCommit)
	})

	t.Run("upstream read error before first byte delivers the terminal", func(t *testing.T) {
		logs := captureLogs(t)
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
		doer := &sequenceDoer{responses: []*http.Response{{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       &zeroByteErrBody{err: io.ErrUnexpectedEOF},
		}}}
		state := &executorState{}
		effects := &executorEffects{}
		recorder := httptest.NewRecorder()
		result := (Executor{Client: doer, State: state, Effects: effects}).Execute(
			streamingAttemptWithRuntime(t, Runtime{}, request, recorder))
		if !result.Committed {
			t.Fatalf("result=%+v", result)
		}
		logged := logs.String()
		assertLoggedOnce(t, logged,
			"[proto=openai provider=upstream] upstream stream ended before its first data line — synthesized a protocol-native error terminal for the client (delivered)")
		if strings.Contains(logged, "nothing synthesized") || strings.Contains(logged, "zero-byte body") {
			t.Fatalf("upstream read error must neither read as an unsynthesized abort nor lock the model:\n%s", logged)
		}
		if got := recorder.Body.String(); got != zeroByteTerminal {
			t.Fatalf("client bytes = %q, want the protocol-native terminal %q", got, zeroByteTerminal)
		}
		if state.modelFailures != 0 {
			t.Fatalf("upstream read error must not lock model: modelFailures=%d", state.modelFailures)
		}
		assertNoFirstToken(t, effects.lastCommit)
	})

	t.Run("clean empty 200 locks the model and still delivers the terminal", func(t *testing.T) {
		logs := captureLogs(t)
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
		doer := &sequenceDoer{responses: []*http.Response{{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}}}
		state := &executorState{}
		effects := &executorEffects{}
		recorder := httptest.NewRecorder()
		result := (Executor{Client: doer, State: state, Effects: effects}).Execute(
			streamingAttemptWithRuntime(t, Runtime{}, request, recorder))
		if !result.Committed {
			t.Fatalf("result=%+v", result)
		}
		logged := logs.String()
		assertLoggedOnce(t, logged,
			"[proto=openai provider=upstream] 200 with zero-byte body — model locked post-commit; next request fails over")
		assertLoggedOnce(t, logged,
			"[proto=openai provider=upstream] upstream stream ended before its first data line — synthesized a protocol-native error terminal for the client (delivered)")
		if got := recorder.Body.String(); got != zeroByteTerminal {
			t.Fatalf("client bytes = %q, want the protocol-native terminal %q", got, zeroByteTerminal)
		}
		if state.modelFailures != 1 {
			t.Fatalf("clean empty 200 modelFailures = %d, want 1", state.modelFailures)
		}
		assertNoFirstToken(t, effects.lastCommit)
	})
}

// watcherLineCap mirrors protocol's SSE line cap (sseScanBuf, unexported): a
// single line beyond it makes the passthrough terminal watcher give up for the
// rest of the stream — it keeps forwarding bytes untouched but synthesizes
// nothing on any later end, since it can no longer prove a terminal is
// missing. Should the cap move, the oversized line below stops tripping the
// watcher and the test that serves it fails loudly instead of passing vacuously.
const watcherLineCap = 8 << 20

// oversizedLineBody serves one SSE data line beyond the watcher's cap, with no
// newline anywhere, and then ends: with err at once, or — with ctx set, the
// upstream request's context — once that context expires, like a transport
// body whose Read fails at the scheduling timeout.
type oversizedLineBody struct {
	line []byte
	ctx  context.Context
	err  error
}

func (body *oversizedLineBody) Read(p []byte) (int, error) {
	if len(body.line) > 0 {
		n := copy(p, body.line)
		body.line = body.line[n:]
		return n, nil
	}
	if body.ctx != nil {
		<-body.ctx.Done()
		return 0, body.ctx.Err()
	}
	return 0, body.err
}

func (*oversizedLineBody) Close() error { return nil }

// TestExecutorStreamReadFailureAfterWatcherGaveUpIsLogged: the passthrough
// watcher gave up on an oversized line (terminal detection disabled, nothing
// synthesized on any later end) and the upstream body then failed its Read.
// Neither the synthesized-terminal arm nor the client-gone arm of the
// attribution switch applies to that end, so without the read-failure case the
// stream leaves no line at all — a 200 whose answer the upstream cut,
// invisible in serve.log. The line names the scheduling timeout when the
// request's own deadline ended the read, and the upstream otherwise; either
// way the bytes reach the client untouched, with nothing appended.
func TestExecutorStreamReadFailureAfterWatcherGaveUpIsLogged(t *testing.T) {
	line := []byte("data: " + strings.Repeat("x", watcherLineCap+1))
	const (
		upstreamLine  = "[proto=openai provider=upstream] upstream stream read failed before its terminal — nothing synthesized"
		deadlineLine  = "[proto=openai provider=upstream] scheduling timeout ended the stream before its terminal — nothing synthesized"
		synthesizedIn = "synthesized a protocol-native error terminal"
	)
	t.Run("upstream read error", func(t *testing.T) {
		logs := captureLogs(t)
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
		body := &oversizedLineBody{line: line, err: io.ErrUnexpectedEOF}
		doer := doerFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       body,
			}, nil
		})
		recorder := httptest.NewRecorder()
		result := (Executor{Client: doer, State: &executorState{}}).Execute(
			streamingAttemptWithRuntime(t, Runtime{}, request, recorder))
		if !result.Committed {
			t.Fatalf("result=%+v; headers had committed, the stream copy must finish committed", result)
		}
		if !bytes.Equal(recorder.Body.Bytes(), line) {
			t.Fatalf("client bytes = %d (want %d, the oversized line alone — nothing synthesized)\n...%q",
				recorder.Body.Len(), len(line), recorder.Body.Bytes()[max(0, recorder.Body.Len()-160):])
		}
		logged := logs.String()
		assertLoggedOnce(t, logged, upstreamLine)
		if strings.Contains(logged, deadlineLine) || strings.Contains(logged, synthesizedIn) {
			t.Fatalf("an upstream read failure with a live deadline was attributed otherwise:\n%s", logged)
		}
	})
	t.Run("scheduling timeout", func(t *testing.T) {
		logs := captureLogs(t)
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
		body := &oversizedLineBody{line: line}
		doer := doerFunc(func(upstreamReq *http.Request) (*http.Response, error) {
			// ctx is the upstream request's context, set before any reader
			// goroutine exists.
			body.ctx = upstreamReq.Context()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       body,
			}, nil
		})
		// The body serves the whole line whatever the clock says and only then
		// waits for the deadline, so the watcher has always given up by the
		// time the read fails — the end does not depend on how slow the 8 MiB
		// copy is.
		runtime := Runtime{Scheduling: configdomain.Scheduling{UpstreamTimeout: "40ms"}}
		recorder := httptest.NewRecorder()
		result := (Executor{Client: doer, State: &executorState{}}).Execute(
			streamingAttemptWithRuntime(t, runtime, request, recorder))
		if !result.Committed {
			t.Fatalf("result=%+v; headers had committed, the stream copy must finish committed", result)
		}
		if !bytes.Equal(recorder.Body.Bytes(), line) {
			t.Fatalf("client bytes = %d (want %d, the oversized line alone — nothing synthesized)\n...%q",
				recorder.Body.Len(), len(line), recorder.Body.Bytes()[max(0, recorder.Body.Len()-160):])
		}
		logged := logs.String()
		assertLoggedOnce(t, logged, deadlineLine)
		if strings.Contains(logged, upstreamLine) || strings.Contains(logged, synthesizedIn) {
			t.Fatalf("a read ended by the scheduling timeout was attributed otherwise:\n%s", logged)
		}
	})
}

func assertLoggedOnce(t *testing.T, logged, want string) {
	t.Helper()
	if n := strings.Count(logged, want); n != 1 {
		t.Fatalf("serve.log lines containing %q = %d, want exactly 1:\n%s", want, n, logged)
	}
}
