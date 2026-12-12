package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// shutdown_test.go pins the process HTTP drain contract in-package (the
// subprocess-level CLI tests in internal/cli cannot attribute coverage here):
// handler admission gating, drain order, transport task join, and the SIGHUP
// reload loop.

// --- RunReloadLoop ---

func TestRunReloadLoopStopsWhenStopClosed(t *testing.T) {
	stop := make(chan struct{})
	hup := make(chan os.Signal, 1)
	close(stop)
	done := make(chan struct{})
	go func() { RunReloadLoop(stop, hup, func() { t.Error("reload must not run") }); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunReloadLoop did not return after stop closed")
	}
}

func TestRunReloadLoopReloadsOnHup(t *testing.T) {
	stop := make(chan struct{})
	hup := make(chan os.Signal, 1)
	reloaded := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		RunReloadLoop(stop, hup, func() { reloaded <- struct{}{} })
		close(done)
	}()
	hup <- syscall.SIGHUP
	select {
	case <-reloaded:
	case <-time.After(2 * time.Second):
		t.Fatal("reload was not invoked on SIGHUP")
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunReloadLoop did not return after stop closed")
	}
}

func TestRunReloadLoopStopHasPriorityOverBufferedHup(t *testing.T) {
	stop := make(chan struct{})
	hup := make(chan os.Signal, 1)
	hup <- syscall.SIGHUP // buffered before stop closes
	close(stop)
	RunReloadLoop(stop, hup, func() { t.Error("reload must lose to a closed stop") })
}

// --- TransportHandlerGate ---

func TestTransportHandlerGateServesWhileAccepting(t *testing.T) {
	gate := NewTransportHandlerGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusTeapot {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusTeapot)
	}
	gate.StopAccepting()
	gate.wait()
}

func TestTransportHandlerGateRejectsAfterStopAccepting(t *testing.T) {
	gate := NewTransportHandlerGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler must not run after StopAccepting")
	}))
	gate.StopAccepting()
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	// The answer names itself: a machine-readable code the Web page (and any
	// other client) can tell from an ordinary 503, plus the retry hint.
	if got, want := rec.Body.String(), `{"error":"server is shutting down","code":"shutting_down"}`+"\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want 1", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
}

func TestTransportHandlerGateWaitBlocksForInflightHandler(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	gate := NewTransportHandlerGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
	}))

	reqDone := make(chan struct{})
	go func() {
		gate.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		close(reqDone)
	}()
	<-entered // handler is admitted and blocked

	gate.StopAccepting()
	waitEntered := make(chan struct{})
	waitDone := make(chan struct{})
	go func() {
		close(waitEntered)
		gate.wait()
		close(waitDone)
	}()
	<-waitEntered
	select {
	case <-waitDone:
		t.Fatal("wait returned while a handler is still in flight")
	case <-time.After(15 * time.Millisecond):
	}
	close(release)
	select {
	case <-reqDone:
	case <-time.After(2 * time.Second):
		t.Fatal("admitted handler did not return after release")
	}
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not return after the in-flight handler finished")
	}
}

// --- ServeHTTPUntilShutdown ---

// shutdownFixture starts a real listener on 127.0.0.1:0 and returns the pieces
// ServeHTTPUntilShutdown needs.
func shutdownFixture(t *testing.T, handler http.Handler) (*http.Server, net.Listener, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{Handler: handler}
	return server, listener, "http://" + listener.Addr().String()
}

func TestServeHTTPUntilShutdownDrainsInOrder(t *testing.T) {
	var mu sync.Mutex
	var order []string
	record := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }

	server, listener, base := shutdownFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	taskStopped := make(chan struct{})
	task := func(stop <-chan struct{}) { <-stop; record("task"); close(taskStopped) }
	shutdown := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- ServeHTTPUntilShutdown(server, listener, shutdown, 2*time.Second,
			[]TransportTask{task, nil}, func() { record("closeProxy") })
	}()

	// A live request must succeed before shutdown.
	resp, err := http.Get(base + "/")
	if err != nil {
		t.Fatalf("GET before shutdown: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}

	close(shutdown)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeHTTPUntilShutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeHTTPUntilShutdown did not return")
	}

	select {
	case <-taskStopped:
	default:
		t.Fatal("transport task was not stopped/joined")
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"task", "closeProxy"}
	if len(order) != len(want) {
		t.Fatalf("teardown order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("teardown order = %v, want %v", order, want)
		}
	}

	// After return the server is closed: new requests must fail.
	if _, err := http.Get(base + "/"); err == nil {
		t.Fatal("server still accepting after shutdown returned")
	}
}

func TestServeHTTPUntilShutdownReturnsServeError(t *testing.T) {
	server, listener, _ := shutdownFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	shutdown := make(chan struct{})
	proxyClosed := make(chan struct{})
	err := ServeHTTPUntilShutdown(server, listener, shutdown, time.Second, nil, func() { close(proxyClosed) })
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("err = %v, want the listener's serve error", err)
	}
	select {
	case <-proxyClosed:
	default:
		t.Fatal("closeProxy was not called on the serve-error path")
	}
}

// Regression (serve audit 2026-11-22): the 21:14 restart's 8s drain deadline
// force-closed 37 in-flight streams. The warn said only "forcing active
// connections closed" — the blast radius took a 1 GiB request-log scan to
// establish, and the two per-stream lines the executor did emit read as
// client disconnects. The drain warn must carry the in-flight handler count.
// The per-stream half stayed open until the 2026-11-29 audit (the 02:50
// restart's two cut streams still read "client disconnected"): the gate now
// cancels admitted request contexts with an explicit cause before the
// force-close, so the executor can name the server — the cause tests below.

func captureShutdownLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })
	return &logs
}

func TestServeHTTPUntilShutdownWarnsForcedInflightCount(t *testing.T) {
	logs := captureShutdownLogs(t)
	const inflight = 3
	entered := make(chan struct{}, inflight)
	returned := make(chan struct{}, inflight)
	server, listener, _ := shutdownFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-r.Context().Done()
		returned <- struct{}{}
	}))

	shutdown := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- ServeHTTPUntilShutdown(server, listener, shutdown, 50*time.Millisecond, nil, nil)
	}()

	var clients sync.WaitGroup
	clients.Add(inflight)
	for i := 0; i < inflight; i++ {
		go func() {
			defer clients.Done()
			resp, err := http.Get("http://" + listener.Addr().String() + "/")
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	for i := 0; i < inflight; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight handler was never admitted")
		}
	}

	close(shutdown)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeHTTPUntilShutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("force-close path did not complete")
	}
	for i := 0; i < inflight; i++ {
		select {
		case <-returned:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight handler was not cancelled by the force-close")
		}
	}
	waitClients := make(chan struct{})
	go func() { clients.Wait(); close(waitClients) }()
	select {
	case <-waitClients:
	case <-time.After(2 * time.Second):
		t.Fatal("client connections outlived the force-close")
	}

	logged := logs.String()
	want := "[shutdown] HTTP drain exceeded 50ms (context deadline exceeded); forcing active connections closed (in-flight handlers: 3)"
	if n := strings.Count(logged, want); n != 1 {
		t.Fatalf("drain warn lines %q = %d, want exactly 1:\n%s", want, n, logged)
	}
}

// Regression (serve audit 2026-11-29): the 02:50 restart's drain deadline
// force-closed two in-flight streams, and each surfaced in serve.log as
// "client disconnected mid-stream …; not an upstream fault". The attribution
// line is the executor's, but the evidence it needs is the request context's
// cancellation CAUSE, and net/http cancels a request context with a bare
// context.Canceled both when the peer walks away and when the server itself
// closes the connection. The force-close must therefore announce itself
// first: the gate cancels every admitted request context with an explicit
// cause before the connections die, and context.Cause carries it down.
func TestServeHTTPUntilShutdownForceCloseAnnouncesItsCause(t *testing.T) {
	entered := make(chan struct{})
	causes := make(chan error, 1)
	server, listener, _ := shutdownFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		causes <- context.Cause(r.Context())
	}))

	shutdown := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- ServeHTTPUntilShutdown(server, listener, shutdown, 50*time.Millisecond, nil, nil)
	}()
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		if resp, err := http.Get("http://" + listener.Addr().String() + "/"); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck handler was never admitted")
	}
	close(shutdown)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeHTTPUntilShutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("force-close path did not complete")
	}
	<-reqDone

	select {
	case cause := <-causes:
		// The cause's text is what the executor puts in serve.log, so the
		// contract is observable: not the bare default, and it names the drain.
		if cause == nil || errors.Is(cause, context.Canceled) {
			t.Fatalf("request context cause = %v; the force-close must cancel admitted requests with its own cause (a bare context.Canceled is exactly what a client disconnect looks like)", cause)
		}
		if !strings.Contains(cause.Error(), "drain") {
			t.Fatalf("request context cause = %v; want it to name the drain deadline", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the handler never observed its request context end")
	}
}

// The teardown path closes the server as well: when Serve itself fails (the
// listener is gone) while a handler is still in flight, the deferred
// Server.Close cuts that connection exactly like the drain deadline does, and
// it must announce itself the same way — a cut by the server is not a client
// disconnect on any path.
func TestServeHTTPUntilShutdownTeardownCloseAnnouncesItsCause(t *testing.T) {
	entered := make(chan struct{})
	causes := make(chan error, 1)
	server, listener, _ := shutdownFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		causes <- context.Cause(r.Context())
	}))

	done := make(chan error, 1)
	go func() {
		// The stop signal is never sent: the serve error alone drives teardown.
		done <- ServeHTTPUntilShutdown(server, listener, make(chan struct{}), time.Second, nil, nil)
	}()
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		if resp, err := http.Get("http://" + listener.Addr().String() + "/"); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck handler was never admitted")
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	select {
	case err := <-done:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("ServeHTTPUntilShutdown err = %v, want the listener's serve error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve-error path did not complete")
	}
	<-reqDone

	select {
	case cause := <-causes:
		if cause == nil || errors.Is(cause, context.Canceled) {
			t.Fatalf("request context cause = %v; the teardown's Server.Close must cancel admitted requests with its own cause (a bare context.Canceled is exactly what a client disconnect looks like)", cause)
		}
		if !strings.Contains(cause.Error(), "shutdown") {
			t.Fatalf("request context cause = %v; want it to name the shutdown", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the handler never observed its request context end")
	}
}

// Closing admission is the start of the drain, not its end: admitted
// handlers keep running on a live request context so long generations can
// finish inside the budget. The cancellable child the gate now derives per
// request must not change that, and a returned handler must leave no
// registration behind.
func TestTransportHandlerGateStopAcceptingLeavesInflightContextLive(t *testing.T) {
	entered := make(chan context.Context, 1)
	release := make(chan struct{})
	gate := NewTransportHandlerGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- r.Context()
		<-release
	}))
	done := make(chan struct{})
	go func() {
		gate.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		close(done)
	}()
	ctx := <-entered

	gate.StopAccepting()
	if err := ctx.Err(); err != nil {
		t.Fatalf("in-flight request context ended with %v as soon as admission closed; the drain must let admitted handlers finish", err)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("admitted handler did not return after release")
	}
	if n := len(gate.admitted); n != 0 {
		t.Fatalf("admitted registrations after every handler returned = %d, want 0", n)
	}
}

// CancelInFlight is the gate's own announcement: every admitted request
// context ends with the given cause, and the gate's bookkeeping still drains
// to zero once the woken handlers return.
func TestTransportHandlerGateCancelInFlightCarriesExplicitCause(t *testing.T) {
	cause := errors.New("test: forced close")
	const inflight = 2
	entered := make(chan struct{}, inflight)
	observed := make(chan error, inflight)
	gate := NewTransportHandlerGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-r.Context().Done()
		observed <- context.Cause(r.Context())
	}))
	for i := 0; i < inflight; i++ {
		go gate.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}
	for i := 0; i < inflight; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("handler was never admitted")
		}
	}

	gate.StopAccepting()
	gate.CancelInFlight(cause)
	for i := 0; i < inflight; i++ {
		select {
		case got := <-observed:
			if !errors.Is(got, cause) {
				t.Fatalf("request context cause = %v, want the gate's cause %v", got, cause)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CancelInFlight did not end an admitted request context")
		}
	}
	waitDone := make(chan struct{})
	go func() { gate.wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not return after the cancelled handlers finished")
	}
	if n := gate.inFlightHandlers(); n != 0 {
		t.Fatalf("in-flight handlers after wait = %d, want 0", n)
	}
}

// The premise the executor's attribution rests on: a PEER disconnect must
// reach the handler as the bare default cause, through the gate's derived
// context. targetexec reads ANY explicit cause as "the server closed the
// connection", so if net/http (or this gate) ever started naming client
// disconnects explicitly, every client walk-away would be misattributed to
// the server — this pins the contract on a real connection.
func TestTransportHandlerGatePeerDisconnectKeepsDefaultCause(t *testing.T) {
	entered := make(chan struct{})
	causes := make(chan error, 1)
	gate := NewTransportHandlerGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		causes <- context.Cause(r.Context())
	}))
	srv := httptest.NewServer(gate)
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", srv.Listener.Addr()); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("handler was never admitted")
	}
	// The peer walks away without ever reading a response.
	if err := conn.Close(); err != nil {
		t.Fatalf("close client connection: %v", err)
	}

	select {
	case cause := <-causes:
		if !errors.Is(cause, context.Canceled) {
			t.Fatalf("request context cause = %v; a peer disconnect must reach the handler as the bare context.Canceled", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the peer's disconnect never ended the request context")
	}
}
