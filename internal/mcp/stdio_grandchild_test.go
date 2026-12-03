package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestHelperProcessPipeHolder is the grandchild of TestHelperProcessWrapper:
// it keeps whatever it inherited open and blocks in a read on a pipe nobody
// writes to. No timer and no exit of its own — only a kill ends it, so a test
// decides exactly how long it lingers.
func TestHelperProcessPipeHolder(t *testing.T) {
	if os.Getenv("MCP_STDIO_HOLDER") != "1" {
		t.Skip("not a helper subprocess")
	}
	r, w, err := os.Pipe()
	if err != nil {
		os.Exit(98)
	}
	_, _ = r.Read(make([]byte, 1))
	_ = w.Close()
	os.Exit(0)
}

// TestHelperProcessWrapper doubles as a wrapper command — the process shape
// of `npx -y <server>`: the direct child takes one request, starts a
// grandchild that inherits its stdio, answers with the grandchild's pid, then
// acts out MCP_STDIO_WRAPPER:
//
//	wait          block until the grandchild exits (a healthy npx tree);
//	exit-stderr   exit at once, having given the grandchild the null device
//	              for stdout — only stderr stays held.
//
// The grandchild is started only after the request decoded: every exit path
// before it leaves nothing behind (the holder never exits on its own).
func TestHelperProcessWrapper(t *testing.T) {
	mode := os.Getenv("MCP_STDIO_WRAPPER")
	if mode == "" {
		t.Skip("not a helper subprocess")
	}
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		os.Exit(96)
	}
	holder := exec.Command(os.Args[0], "-test.run=^TestHelperProcessPipeHolder$")
	holder.Env = append(os.Environ(), "MCP_STDIO_HOLDER=1")
	holder.Stdin, holder.Stdout, holder.Stderr = os.Stdin, os.Stdout, os.Stderr
	if mode == "exit-stderr" {
		holder.Stdout = nil // os/exec's nil is the null device
	}
	if err := holder.Start(); err != nil {
		os.Exit(97)
	}
	fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"pid":%d}}`+"\n", req.ID, holder.Process.Pid)
	if mode != "exit-stderr" {
		_ = holder.Wait()
	}
	os.Exit(0)
}

// startWrapperConn launches the wrapper child and learns its grandchild's pid
// over the wire. Cleanup kills the grandchild first (cleanups run last-in,
// first-out) and closes the conn after it: with the grandchild gone, every
// reap path can complete whatever the code under test does.
func startWrapperConn(t *testing.T, mode string) *StdioConn {
	t.Helper()
	conn, err := StartStdio(
		[]string{os.Args[0], "-test.run=^TestHelperProcessWrapper$"},
		[]string{"MCP_STDIO_WRAPPER=" + mode, "PATH=" + os.Getenv("PATH")},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := conn.Call(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"wrapper/pid"}`))
	if err != nil {
		t.Fatalf("the wrapper did not answer: %v", err)
	}
	var reply struct {
		Result struct {
			PID int `json:"pid"`
		} `json:"result"`
	}
	if err := json.Unmarshal(resp, &reply); err != nil || reply.Result.PID <= 0 {
		t.Fatalf("wrapper answer = %s (%v), want the grandchild's pid", resp, err)
	}
	t.Cleanup(func() {
		if proc, err := os.FindProcess(reply.Result.PID); err == nil {
			_ = proc.Kill()
		}
	})
	return conn
}

// TestStdioConn_CloseIsBoundedWhenAGrandchildHoldsThePipes: Close kills the
// child and reaps it, but the reap — cmd.Wait — only returns once every
// holder of the child's pipes is gone, and a wrapper's grandchild (npx →
// server) holds all of them while it finishes a call, or forever. Close must
// give up on the grandchild after stdioReapGrace instead of parking its
// caller: the first caller is Proxy.Close's killAll, with every final flush
// queued behind it (the supervisor SIGKILLs a worker that does not finish in
// 10s). Before the fix this Close waited for the grandchild's whole lifetime.
func TestStdioConn_CloseIsBoundedWhenAGrandchildHoldsThePipes(t *testing.T) {
	conn := startWrapperConn(t, "wait")
	closed := make(chan struct{})
	go func() {
		conn.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(stdioReapGrace + 5*time.Second):
		t.Fatal("Close did not return: the reap waited on a grandchild's pipes")
	}
	if conn.cmd.ProcessState == nil {
		t.Fatal("Close returned before the child was reaped")
	}
	// The read loop ends with it: it must not stay parked on the grandchild's
	// stdout.
	select {
	case <-conn.readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the read loop outlived Close")
	}
}

// TestStdioConn_DeadChildIsReportedWhileAGrandchildHoldsStderr: the read loop
// reaps on stdout EOF, and that reap waits for stderr too. With the child
// gone and only its grandchild holding stderr, pending callers must still
// learn of the death — as the ExitError the app layer builds its 502 and
// serve.log line from — within the reap grace, not at each caller's own
// deadline.
func TestStdioConn_DeadChildIsReportedWhileAGrandchildHoldsStderr(t *testing.T) {
	conn := startWrapperConn(t, "exit-stderr")
	ctx, cancel := context.WithTimeout(context.Background(), stdioReapGrace+5*time.Second)
	defer cancel()
	_, err := conn.Call(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	var exit *ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("call on a dead child: err = %v, want the child's ExitError", err)
	}
	if conn.cmd.ProcessState == nil {
		t.Fatal("the child was reported dead before it was reaped")
	}
}
