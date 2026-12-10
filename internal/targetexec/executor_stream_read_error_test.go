package targetexec

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A committed stream whose upstream body read fails used to log only that
// the stream "ended before its terminal": the copy loop classified the end
// (streamUpstreamErr) and dropped the error itself. 2026-12-09: 274 aqp
// streams were ended by the upstream before their terminal, most of them in
// same-instant batches, and serve.log could not say whether the connection
// broke (unexpected EOF), an HTTP/2 stream was reset, or the upstream merely
// closed the body — the shapes that tell a cut from a clean early end. The two upstream-fault lines
// now carry the read error; a clean EOF keeps its line as it was.

// cutAfterDataBody serves data lines with no terminal, then fails the next
// Read with err — an answer cut mid-way.
type cutAfterDataBody struct {
	data   string
	err    error
	served bool
}

func (b *cutAfterDataBody) Read(p []byte) (int, error) {
	if !b.served {
		b.served = true
		return copy(p, b.data), nil
	}
	return 0, b.err
}

func (*cutAfterDataBody) Close() error { return nil }

// sseResponse is a 200 event-stream over body.
func sseResponse(body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
}

// executeStream runs one passthrough streaming attempt through a fresh
// executor with its serve.log captured.
func executeStream(t *testing.T, body io.ReadCloser) (Result, *httptest.ResponseRecorder, string) {
	t.Helper()
	logs := captureLogs(t)
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
	recorder := httptest.NewRecorder()
	result := (Executor{Client: &sequenceDoer{responses: []*http.Response{sseResponse(body)}}, State: &executorState{}}).
		Execute(streamingAttempt(t, request, recorder))
	return result, recorder, logs.String()
}

const (
	synthesizedLine   = "[proto=openai provider=upstream] upstream stream ended before its terminal sequence — synthesized a protocol-native error terminal for the client (delivered)"
	unsynthesizedLine = "[proto=openai provider=upstream] upstream stream read failed before its terminal — nothing synthesized"
)

func TestExecutorStreamCutLogsTheUpstreamReadError(t *testing.T) {
	t.Run("cut after data: the connection broke", func(t *testing.T) {
		result, _, logged := executeStream(t, &cutAfterDataBody{data: parkedChunk, err: io.ErrUnexpectedEOF})
		if !result.Committed {
			t.Fatalf("result = %+v, want committed", result)
		}
		assertLoggedOnce(t, logged, synthesizedLine+" (upstream read error: unexpected EOF)")
	})

	t.Run("cut after data: an HTTP/2 stream reset", func(t *testing.T) {
		reset := errors.New("http2: stream error: Stream ID 31; PROTOCOL_ERROR; received from peer")
		_, _, logged := executeStream(t, &cutAfterDataBody{data: parkedChunk, err: reset})
		assertLoggedOnce(t, logged, synthesizedLine+" (upstream read error: http2: stream error: Stream ID 31; PROTOCOL_ERROR; received from peer)")
	})

	t.Run("cut before any data", func(t *testing.T) {
		result, _, logged := executeStream(t, &zeroByteErrBody{err: io.ErrUnexpectedEOF})
		if !result.Committed {
			t.Fatalf("result = %+v, want committed", result)
		}
		assertLoggedOnce(t, logged,
			"[proto=openai provider=upstream] upstream stream ended before its first data line — synthesized a protocol-native error terminal for the client (delivered) (upstream read error: unexpected EOF)")
	})

	t.Run("a clean early end names no read error", func(t *testing.T) {
		// The upstream closed the body without a terminal: nothing failed, so
		// the line stays exactly as it was.
		_, _, logged := executeStream(t, io.NopCloser(bytes.NewBufferString(parkedChunk)))
		assertLoggedOnce(t, logged, synthesizedLine+"\n")
		if strings.Contains(logged, "upstream read error") {
			t.Fatalf("a clean EOF is reported with a read error:\n%s", logged)
		}
	})

	t.Run("after the watcher gave up", func(t *testing.T) {
		line := []byte("data: " + strings.Repeat("x", watcherLineCap+1))
		logs := captureLogs(t)
		request := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/chat/completions", nil)
		recorder := httptest.NewRecorder()
		result := (Executor{Client: &sequenceDoer{responses: []*http.Response{sseResponse(&oversizedLineBody{line: line, err: io.ErrUnexpectedEOF})}}, State: &executorState{}}).
			Execute(streamingAttempt(t, request, recorder))
		if !result.Committed {
			t.Fatalf("result = %+v, want committed", result)
		}
		assertLoggedOnce(t, logs.String(), unsynthesizedLine+" (upstream read error: unexpected EOF)")
	})
}

// TestReadErrorTextIsOneBoundedLine: the error text goes into a single log
// line, so it cannot carry line breaks, and it is bounded.
func TestReadErrorTextIsOneBoundedLine(t *testing.T) {
	long := errors.New("read tcp 10.0.0.1:1->10.0.0.2:443: read: connection reset by peer\nsecond line\r\n\tthird" + strings.Repeat("x", 1000))
	got := readErrorText(long)
	if strings.ContainsAny(got, "\n\r\t") {
		t.Fatalf("read error text spans lines or carries control characters: %q", got)
	}
	if len(got) > readErrorTextCap+16 {
		t.Fatalf("read error text is %d bytes, want it bounded near %d", len(got), readErrorTextCap)
	}
	if !strings.HasPrefix(got, "read tcp 10.0.0.1:1->10.0.0.2:443: read: connection reset by peer") {
		t.Fatalf("read error text lost its head: %q", got)
	}
	if got := readErrorText(errors.New("unexpected EOF")); got != "unexpected EOF" {
		t.Fatalf("short read error text = %q, want it verbatim", got)
	}
}

// TestFlushCopyHeartbeatReturnsTheReadError: the heartbeat copier reports the
// body's read error with streamUpstreamErr the way flushCopy does — the
// attribution line names it whichever copier ran.
func TestFlushCopyHeartbeatReturnsTheReadError(t *testing.T) {
	pipeReader, pipeWriter := io.Pipe()
	cut := errors.New("unexpected EOF")
	go pipeWriter.CloseWithError(cut)
	end, readErr := flushCopyHeartbeat(httptest.NewRecorder(), pipeReader, pipeReader, time.Hour)
	if end != streamUpstreamErr || !errors.Is(readErr, cut) {
		t.Fatalf("end = %v err = %v, want the upstream read error carried out of the heartbeat copier", end, readErr)
	}
}
