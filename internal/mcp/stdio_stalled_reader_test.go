package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestHelperProcessStalledReader doubles as an MCP server that stops reading
// its stdin — alive, and responsive a moment ago: a server blocked in a
// synchronous tool call, an event loop that no longer drains. It answers
// ordinary requests at once. Once it has read both the request "arm" and the
// request "witness" (either order) it answers "arm", consumes exactly one byte
// of whatever the proxy writes next, answers "witness", and never reads again.
// That byte is how a test learns its next write is in progress: from the "arm"
// answer on, the write can only end by its deadline or by Close.
func TestHelperProcessStalledReader(t *testing.T) {
	if os.Getenv("MCP_STDIO_STALLED_READER") != "1" {
		t.Skip("not a helper subprocess")
	}
	os.Exit(runStalledReader())
}

func runStalledReader() int {
	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	respond := func(id, result string) {
		fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, result)
		out.Flush()
	}
	haveArm, haveWitness := false, false
	for !haveArm || !haveWitness {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return 95
		}
		var v struct {
			ID json.RawMessage `json:"id"`
		}
		if json.Unmarshal(line, &v) != nil || len(v.ID) == 0 {
			continue // notification or opaque line
		}
		switch string(v.ID) {
		case `"arm"`:
			haveArm = true
		case `"witness"`:
			haveWitness = true
		default:
			respond(string(v.ID), `{}`)
		}
	}
	respond(`"arm"`, `{}`)
	// Nothing but the test's next frame can be in the pipe here: the "arm"
	// answer is the last thing written before it, so the byte read now is that
	// frame's first.
	if _, err := os.Stdin.Read(make([]byte, 1)); err != nil {
		return 94
	}
	respond(`"witness"`, `{}`)
	// Linger the way the grandchild fixture does: a read on a pipe nobody
	// writes to. No timer and no exit of its own — only a kill ends it.
	r, w, err := os.Pipe()
	if err != nil {
		return 93
	}
	_, _ = r.Read(make([]byte, 1))
	_ = w.Close()
	return 0
}

// stdioCallResult is one Call's outcome, carried across a goroutine.
type stdioCallResult struct {
	payload []byte
	err     error
}

// startStalledReaderConn launches the stalled-reader child and brings it to
// the stall: "arm" and "witness" are in flight, and by the time it returns the
// child has answered "arm" and reads no more lines. It returns the conn and
// the channel of the still-pending "witness" call, which the child answers
// after consuming one byte of the next frame the proxy writes.
func startStalledReaderConn(t *testing.T) (conn *StdioConn, witness <-chan stdioCallResult) {
	t.Helper()
	conn, err := StartStdio(
		[]string{os.Args[0], "-test.run=^TestHelperProcessStalledReader$"},
		[]string{"MCP_STDIO_STALLED_READER=1", "PATH=" + os.Getenv("PATH")},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	armed := make(chan stdioCallResult, 1)
	witnessCh := make(chan stdioCallResult, 1)
	go func() {
		payload, err := conn.Call(ctx, []byte(`{"jsonrpc":"2.0","id":"witness","method":"tools/list"}`))
		witnessCh <- stdioCallResult{payload, err}
	}()
	go func() {
		payload, err := conn.Call(ctx, []byte(`{"jsonrpc":"2.0","id":"arm","method":"tools/list"}`))
		armed <- stdioCallResult{payload, err}
	}()
	select {
	case got := <-armed:
		if got.err != nil {
			t.Fatalf("arming the stall: %v", got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the child never answered \"arm\": it did not reach the stall")
	}
	return conn, witnessCh
}

// stdioBigFrame is a request far larger than a pipe buffer (64 KiB at most on
// the platforms this runs on): with the child not reading, its write fills the
// buffer and parks.
func stdioBigFrame() []byte {
	return []byte(`{"jsonrpc":"2.0","id":"big","method":"tools/call","params":{"pad":"` +
		strings.Repeat("x", 256*1024) + `"}}`)
}

// TestStdioConn_StalledStdinWriteEndsAtTheCallDeadline: ctx bounds the whole
// Call, the stdin write included. A child that is alive but no longer reads its
// input leaves a frame larger than the pipe buffer parked in Write — before
// the fix forever, since nothing looked at ctx until the write returned, and
// the caller that would have torn the wedged session down is that very Call.
// The deadline must end it, as the same deadline ends a hung response wait.
func TestStdioConn_StalledStdinWriteEndsAtTheCallDeadline(t *testing.T) {
	conn, _ := startStalledReaderConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := conn.Call(ctx, stdioBigFrame())
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled write: err = %v, want the call's deadline (context.DeadlineExceeded) — the caller treats it as a timed-out call and tears the session down", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Call is parked in the stdin write: a child that stopped reading its input holds the caller past its deadline")
	}
}

// TestStdioConn_StalledStdinWriteDoesNotParkOtherCallers: one parked stdin
// write must not hold up the rest of the conn. The read loop takes the pending
// map's lock to deliver a response; with the write made under that same lock,
// a response the child had already sent waits behind the write until the
// write's deadline — every caller on the conn stalls with the one wedged
// write. Here the child answers "witness" while the big frame's write is
// parked: that answer must reach its caller before anything ends the write.
func TestStdioConn_StalledStdinWriteDoesNotParkOtherCallers(t *testing.T) {
	conn, witness := startStalledReaderConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stalled := make(chan error, 1)
	go func() {
		_, err := conn.Call(ctx, stdioBigFrame())
		stalled <- err
	}()
	select {
	case got := <-witness:
		if got.err != nil || !strings.Contains(string(got.payload), `"id":"witness"`) {
			t.Fatalf("witness call while a sibling write was stalled = %s (%v), want the child's answer", got.payload, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a response for another call was not delivered while a sibling call's stdin write was stalled")
	}
	// The write is still parked at this point: the child reads no more, and
	// Close is what releases it (closing stdin fails a parked write).
	select {
	case err := <-stalled:
		t.Fatalf("the stalled write ended before Close: err = %v", err)
	default:
	}
	conn.Close()
	select {
	case err := <-stalled:
		if err == nil {
			t.Fatal("the stalled write reported success after the child was killed")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not release the write parked on the child's stdin")
	}
}

// TestStdioConn_StdinWriteDeadlineBelongsToItsCall: the deadline that bounds
// a write is set on the pipe, which every later write shares. It must not
// outlive the call that brought it: after a call with no time left fails at
// once, the next call on the same conn — a healthy child, no deadline — must
// go through.
func TestStdioConn_StdinWriteDeadlineBelongsToItsCall(t *testing.T) {
	conn := startHelperConn(t)
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := conn.Call(expired, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("call with no time left: err = %v, want context.DeadlineExceeded", err)
	}
	resp, err := conn.Call(context.Background(), []byte(`{"jsonrpc":"2.0","id":2,"method":"initialize"}`))
	if err != nil || !strings.Contains(string(resp), `"fake-stdio"`) {
		t.Fatalf("next call on the same conn = %s (%v), want it served: the pipe kept the previous call's deadline", resp, err)
	}
}
