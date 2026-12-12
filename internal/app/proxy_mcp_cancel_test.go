package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	observeevents "model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/testsyn"
)

// The /mcp/ surface's three faces (pinned HTTP, aggregated route, stdio) end
// an exchange the CALLER's context ended as a caller-gone attribution, not as
// a gateway failure. 2026-12-01 22:35: pi opened four MCP endpoints at once
// and tore them down within the second; the canceled /mcp/vision handshake
// landed in serve.log as `[mcp vision] initialize failed (status 502): …
// stdio: call: context canceled`, with a 502 request-log row and an error
// against the server's stats — for a 502 no client received.

// mcpHangTool names the helper tool the stdio child takes and never answers;
// HANG_CHILD does the same to its initialize.
const mcpHangTool = "hang"

// mcpCancelGate is the one exchange a test ends from under the gateway.
type mcpCancelGate struct {
	// serverCancel is non-nil when the gateway is to see the server's own
	// force-close — an explicit context cause, the serve drain gate's
	// convention — instead of a peer walking away (a bare cancel of the
	// client's request). It hands the test the cause-carrying cancel before
	// the exchange enters the gateway.
	serverCancel chan context.CancelCauseFunc
	exited       chan struct{} // closed once the armed exchange's handler returned
}

// mcpCancelRig is an MCP gateway with a request log and a captured serve.log,
// behind a wrapper that lets a test end exactly one exchange while it is
// parked on its backend, then read every surface of that exchange.
type mcpCancelRig struct {
	p        *Proxy
	srv      *httptest.Server
	marker   string // the stdio child touches it once it has taken the request it never answers
	arm      atomic.Pointer[mcpCancelGate]
	read     func() (string, []requestlog.Record) // call once, after every exchange returned
	children func() int
}

// newMCPCancelRig builds the rig around one zhipu account and whatever
// configure puts under cfg.MCP / cfg.MCPRoutes, logging at level for the
// test's duration.
func newMCPCancelRig(t *testing.T, level string, configure func(cfg *configdomain.Config)) *mcpCancelRig {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	writeMCPKeys(t, "zhipu", "k-A")
	marker := filepath.Join(t.TempDir(), "child-took-the-request")
	t.Setenv("MCP_HELPER_RECEIVED", marker)
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://127.0.0.1:1", Models: []string{"m"}},
		},
	}
	configure(cfg)
	proxy, dir, shutdown := newReqLogProxy(t, cfg)
	rig := &mcpCancelRig{p: proxy, marker: marker}
	rig.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gate := rig.arm.Swap(nil)
		if gate == nil {
			proxy.Handler(w, r)
			return
		}
		if gate.serverCancel != nil {
			ctx, cancel := context.WithCancelCause(r.Context())
			gate.serverCancel <- cancel
			r = r.WithContext(ctx)
		}
		proxy.Handler(w, r)
		close(gate.exited)
	}))
	t.Cleanup(rig.srv.Close)
	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })
	originalLevel := logx.CurrentLevel()
	logx.SetLevel(level)
	t.Cleanup(func() { logx.SetLevel(originalLevel.String()) })
	rig.read = func() (string, []requestlog.Record) {
		log.SetOutput(original)
		shutdown()
		return logs.String(), allRecords(t, dir)
	}
	rig.children = func() int {
		proxy.mcpStdio.mu.Lock()
		defer proxy.mcpStdio.mu.Unlock()
		return len(proxy.mcpStdio.conns)
	}
	return rig
}

// hangStdioServer is the test-binary stdio backend; hangInitialize leaves its
// initialize unanswered, the tool mcpHangTool always is. The child reports
// taking such a request through the rig's marker file.
func hangStdioServer(t *testing.T, hangInitialize bool) configdomain.MCPServer {
	t.Helper()
	srvCfg := stdioServerConfig(t)
	srvCfg.Env["MCP_HELPER_RECEIVED"] = "env:MCP_HELPER_RECEIVED"
	if hangInitialize {
		t.Setenv("HANG_CHILD", "1")
		srvCfg.Env["HANG_CHILD"] = "env:HANG_CHILD"
	}
	return srvCfg
}

// endDuring sends one exchange and ends its request context once parked
// returns — the backend has taken the request and will never answer it, so
// the context is the gateway's only way out. It returns once the handler has
// returned. serverClose non-nil makes that ending the server's own
// force-close: the client stays connected, as it is for the instant between
// the drain gate's cancel and the connection's close.
func (r *mcpCancelRig) endDuring(t *testing.T, method, path, session, body string, serverClose error, parked func()) {
	t.Helper()
	gate := &mcpCancelGate{exited: make(chan struct{})}
	ctx, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	if serverClose != nil {
		gate.serverCancel = make(chan context.CancelCauseFunc, 1)
	}
	r.arm.Store(gate)
	req, err := http.NewRequestWithContext(ctx, method, r.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	clientErr := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		clientErr <- err
	}()
	var serverCancel context.CancelCauseFunc
	if serverClose != nil {
		serverCancel = <-gate.serverCancel
	}
	parked()
	if serverClose != nil {
		serverCancel(serverClose)
	} else {
		cancelClient()
	}
	select {
	case <-gate.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the ended MCP exchange never returned from the gateway")
	}
	if err := <-clientErr; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("client: %v", err)
	}
}

// childTookTheRequest is endDuring's parked barrier for a stdio backend.
func (r *mcpCancelRig) childTookTheRequest(t *testing.T) {
	t.Helper()
	testsyn.WaitUntil(t, "the stdio child took the request it never answers", func() bool {
		_, err := os.Stat(r.marker)
		return err == nil
	})
}

// endEvents returns the live end events of one /mcp/ name.
func (r *mcpCancelRig) endEvents(exposed string) []observeevents.Event {
	var ends []observeevents.Event
	for _, e := range r.p.events.Snapshot() {
		if e.Protocol == "mcp" && e.Type == "end" && e.Exposed == exposed {
			ends = append(ends, e)
		}
	}
	return ends
}

// assertNoFailureSurface checks the places a gateway failure leaves evidence —
// serve.log's `failed (status N)` line, a request-log row with a 5xx status,
// the name's error counter — for the absence of any.
func (r *mcpCancelRig) assertNoFailureSurface(t *testing.T, exposed, logs string, rows []requestlog.Record) {
	t.Helper()
	if line := firstContaining(logs, "failed (status"); line != "" {
		t.Errorf("serve.log names a gateway failure for an exchange the caller ended: %s", line)
	}
	for _, row := range rows {
		if row.Status >= 500 {
			t.Errorf("request log keeps a %d %s row the caller never received", row.Status, row.Method)
		}
	}
	if snap, ok := r.p.mcpStats.Snapshot()[exposed]; ok && snap.Errors != 0 {
		t.Errorf("MCP stats count %d error(s) against %s for an exchange the caller ended", snap.Errors, exposed)
	}
}

// assertEndedAsCallerGone checks that exactly one of the name's live end
// events closed as 499 and none carries a 5xx.
func (r *mcpCancelRig) assertEndedAsCallerGone(t *testing.T, exposed string) {
	t.Helper()
	var gone int
	for _, e := range r.endEvents(exposed) {
		switch {
		case e.Status == 499:
			gone++
		case e.Status >= 500:
			t.Errorf("live end event carries status %d for an exchange the caller ended", e.Status)
		}
	}
	if gone != 1 {
		t.Errorf("%d live end event(s) of %s closed as 499, want exactly the ended exchange", gone, exposed)
	}
}

func firstContaining(s, sub string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, sub) {
			return line
		}
	}
	return ""
}

// rowStatuses lists the request-log rows as method:status, sorted — the query
// returns newest first, and the tests care about the set, not the order.
func rowStatuses(rows []requestlog.Record) string {
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		parts = append(parts, fmt.Sprintf("%s:%d", row.Method, row.Status))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

const mcpInitializeGoneLine = `[mcp vision] initialize abandoned — the client disconnected before the stdio child answered; not an upstream fault`

// TestMCPGateway_StdioInitializeCallerCancelIsNotAFailure: a client that
// disconnects while the stdio child has not answered initialize is not a
// gateway failure — the live shape of 2026-12-01 22:35 above.
func TestMCPGateway_StdioInitializeCallerCancelIsNotAFailure(t *testing.T) {
	rig := newMCPCancelRig(t, "info", func(cfg *configdomain.Config) {
		cfg.MCP = map[string]configdomain.MCPServer{"vision": hangStdioServer(t, true)}
	})

	rig.endDuring(t, http.MethodPost, "/mcp/vision", "", mcpInitBody, nil, func() { rig.childTookTheRequest(t) })

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "vision", logs, rows)
	if !strings.Contains(logs, mcpInitializeGoneLine) {
		t.Errorf("serve.log lacks the caller-gone attribution %q:\n%s", mcpInitializeGoneLine, logs)
	}
	if len(rows) != 0 {
		t.Errorf("an exchange nobody answered left request-log rows: %s", rowStatuses(rows))
	}
	rig.assertEndedAsCallerGone(t, "vision")
	if n := rig.children(); n != 0 {
		t.Errorf("%d child(ren) left registered: the unowned handshake child must be reaped", n)
	}
}

// TestMCPGateway_StdioCallerCancelStaysBelowWarn: a peer walking away is
// routine, as on the LLM surface — at log level warn it leaves no serve.log
// line at all, so an operator filtering for warnings never reads it.
func TestMCPGateway_StdioCallerCancelStaysBelowWarn(t *testing.T) {
	rig := newMCPCancelRig(t, "warn", func(cfg *configdomain.Config) {
		cfg.MCP = map[string]configdomain.MCPServer{"vision": hangStdioServer(t, true)}
	})

	rig.endDuring(t, http.MethodPost, "/mcp/vision", "", mcpInitBody, nil, func() { rig.childTookTheRequest(t) })

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "vision", logs, rows)
	if line := firstContaining(logs, "[mcp vision]"); line != "" {
		t.Errorf("a client cancel is logged at level warn: %s", line)
	}
	if len(rows) != 0 {
		t.Errorf("an exchange nobody answered left request-log rows: %s", rowStatuses(rows))
	}
}

// TestMCPGateway_StdioCallCallerCancelKeepsSession: a tools/call the client
// cancels leaves the session and its child alone. StdioConn.Call drops the
// pending entry itself (a late answer is discarded), so the child is not dead —
// yet the failure path read every Call error as a dead child: it killed a live
// child, dropped the session, and the client's next call on that session was a
// 404 "re-initialize" behind a warn 502 nobody received.
func TestMCPGateway_StdioCallCallerCancelKeepsSession(t *testing.T) {
	rig := newMCPCancelRig(t, "info", func(cfg *configdomain.Config) {
		cfg.MCP = map[string]configdomain.MCPServer{"vision": hangStdioServer(t, false)}
	})

	resp := mcpPost(t, rig.srv.URL+"/mcp/vision", "", mcpInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	mustRead(resp)
	if sid == "" {
		t.Fatal("no session minted for stdio server")
	}
	child, ok := rig.p.mcpStdio.get(sid)
	if !ok {
		t.Fatal("child not registered after initialize")
	}

	rig.endDuring(t, http.MethodPost, "/mcp/vision", sid, routeCallBody(mcpHangTool), nil, func() { rig.childTookTheRequest(t) })

	resp = mcpPost(t, rig.srv.URL+"/mcp/vision", sid, routeCallBody("image_analysis"))
	body := mustRead(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "stdio:image_analysis") {
		t.Fatalf("the call after the canceled one = %d %q, want 200 from the same session", resp.StatusCode, body)
	}

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "vision", logs, rows)
	want := `[mcp vision] tools/call abandoned — the client disconnected before the stdio child answered; not an upstream fault`
	if !strings.Contains(logs, want) {
		t.Errorf("serve.log lacks the caller-gone attribution %q:\n%s", want, logs)
	}
	if got := rowStatuses(rows); got != "initialize:200 tools/call:200" {
		t.Errorf("request-log rows = %q, want only the two answered exchanges", got)
	}
	rig.assertEndedAsCallerGone(t, "vision")
	if snap, ok := rig.p.mcpStats.Snapshot()["vision"]; !ok || snap.Calls != 2 || snap.Errors != 0 {
		t.Errorf("vision stats = %+v (present %t), want 2 calls (initialize + answered call) and no error", snap, ok)
	}
	if after, ok := rig.p.mcpStdio.get(sid); !ok || after != child {
		t.Errorf("the canceled call replaced the session's child (present %t): the caller leaving must leave a live child alone", ok)
	}
}

// TestMCPGateway_StdioCallerGoneByServerCloseNamesTheServer: the server's own
// force-close (shutdown drain) is not a peer walking away. The drain's warn
// counts in-flight handlers and is reconciled against per-request lines, so an
// MCP exchange it cuts gets its own warn naming the server (decision 63) —
// logged at level warn, where the routine client cancel stays silent.
func TestMCPGateway_StdioCallerGoneByServerCloseNamesTheServer(t *testing.T) {
	rig := newMCPCancelRig(t, "warn", func(cfg *configdomain.Config) {
		cfg.MCP = map[string]configdomain.MCPServer{"vision": hangStdioServer(t, true)}
	})
	cause := errors.New("shutdown: HTTP drain deadline exceeded, connection force-closed")

	rig.endDuring(t, http.MethodPost, "/mcp/vision", "", mcpInitBody, cause, func() { rig.childTookTheRequest(t) })

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "vision", logs, rows)
	want := fmt.Sprintf(`[mcp vision] initialize abandoned without a verdict — server closed the client connection before the stdio child answered (%v)`, cause)
	if !strings.Contains(logs, want) {
		t.Errorf("serve.log lacks the server-close attribution %q:\n%s", want, logs)
	}
	if line := firstContaining(logs, "the client disconnected"); line != "" {
		t.Errorf("the server's own close was attributed to the client: %s", line)
	}
	if len(rows) != 0 {
		t.Errorf("an exchange nobody answered left request-log rows: %s", rowStatuses(rows))
	}
	rig.assertEndedAsCallerGone(t, "vision")
	if n := rig.children(); n != 0 {
		t.Errorf("%d child(ren) left registered: the unowned handshake child must be reaped", n)
	}
}

// TestMCPGateway_StdioHandshakeTimeoutStaysAFailure: the boundary of the
// tests above — a handshake the SERVER's timeout ends (the child never
// answered a client that is still waiting) is a gateway failure on every
// surface, exactly as before.
func TestMCPGateway_StdioHandshakeTimeoutStaysAFailure(t *testing.T) {
	rig := newMCPCancelRig(t, "info", func(cfg *configdomain.Config) {
		vision := hangStdioServer(t, true)
		vision.Timeout = "100ms"
		cfg.MCP = map[string]configdomain.MCPServer{"vision": vision}
	})

	resp := mcpPost(t, rig.srv.URL+"/mcp/vision", "", mcpInitBody)
	body := mustRead(resp)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("hung initialize = %d, want 502", resp.StatusCode)
	}
	if want := `mcp "vision": stdio initialize: stdio: call: context deadline exceeded`; !strings.Contains(body, want) {
		t.Fatalf("client answer = %q, want it to name %q", body, want)
	}

	logs, rows := rig.read()
	if want := `initialize failed (status 502): mcp "vision": stdio initialize: stdio: call: context deadline exceeded`; !strings.Contains(logs, want) {
		t.Errorf("serve.log lacks the failure evidence %q:\n%s", want, logs)
	}
	if got := rowStatuses(rows); got != "initialize:502" {
		t.Errorf("request-log rows = %q, want the 502 row", got)
	}
	if snap, ok := rig.p.mcpStats.Snapshot()["vision"]; !ok || snap.Calls != 1 || snap.Errors != 1 {
		t.Errorf("vision stats = %+v (present %t), want 1 call / 1 error", snap, ok)
	}
	if n := rig.children(); n != 0 {
		t.Errorf("%d child(ren) left registered", n)
	}
}

// hangingHTTPBackend is an HTTP MCP backend that parks on every request hang
// says so — never answering, until the caller's context does — and answers the
// rest like a minimal sessionless server (an initialize carrying a protocol
// version, 202 for notifications). taken receives once per request it has
// parked on. The body is drained first — net/http only watches for the peer's
// disconnect once the body is consumed, so an unread body would hide the
// proxy's abort — and the wait is bounded so a regression can never park the
// test's cleanup.
func hangingHTTPBackend(t *testing.T, hang func(rpcMethod string) bool) (srv *configdomain.MCPServer, taken <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{}, 16)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var frame struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &frame)
		if !hang(frame.Method) {
			if frame.Method == "initialize" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"backend","version":"1"}}}`)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		ch <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(up.Close)
	return &configdomain.MCPServer{URL: up.URL + "/mcp", Auth: "none"}, ch
}

// silentUpstream is hangingHTTPBackend parking on every request.
func silentUpstream(t *testing.T) (srv *configdomain.MCPServer, taken <-chan struct{}) {
	t.Helper()
	return hangingHTTPBackend(t, func(string) bool { return true })
}

func upstreamTookTheRequest(t *testing.T, taken <-chan struct{}) func() {
	return func() {
		select {
		case <-taken:
		case <-time.After(10 * time.Second):
			t.Fatal("the upstream never took the request")
		}
	}
}

// TestMCPGateway_PinnedCallerCancelIsNotAFailure: the pinned HTTP face — a
// client that disconnects while the upstream has not answered is not an
// upstream failure (it was logged `mcp "dp": upstream: … context canceled`
// as a warn 502 with a 502 row).
func TestMCPGateway_PinnedCallerCancelIsNotAFailure(t *testing.T) {
	var taken <-chan struct{}
	rig := newMCPCancelRig(t, "info", func(cfg *configdomain.Config) {
		var dp *configdomain.MCPServer
		dp, taken = silentUpstream(t)
		cfg.MCP = map[string]configdomain.MCPServer{"dp": *dp}
	})

	rig.endDuring(t, http.MethodPost, "/mcp/dp", "", mcpCallBody, nil, upstreamTookTheRequest(t, taken))

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "dp", logs, rows)
	want := `[mcp dp] tools/call abandoned — the client disconnected before the upstream answered; not an upstream fault`
	if !strings.Contains(logs, want) {
		t.Errorf("serve.log lacks the caller-gone attribution %q:\n%s", want, logs)
	}
	if len(rows) != 0 {
		t.Errorf("an exchange nobody answered left request-log rows: %s", rowStatuses(rows))
	}
	rig.assertEndedAsCallerGone(t, "dp")
}

// TestMCPRoute_CallerCancelEndsTheFailover: the route face — a client that
// disconnects while one backend has not answered ends the exchange there. The
// failover loop used to carry the dead context through every remaining
// backend ("all 2 backend(s) failed … context canceled" as a warn 502 with a
// 502 row) and, for a stdio backend, killed the route session's live child on
// the way.
func TestMCPRoute_CallerCancelEndsTheFailover(t *testing.T) {
	exa := &fakeRouteBackend{sessionID: "exa-sid", protocol: "2025-03-26"}
	exaSrv := httptest.NewServer(http.HandlerFunc(exa.serve))
	t.Cleanup(exaSrv.Close)
	rig := newMCPCancelRig(t, "info", func(cfg *configdomain.Config) {
		cfg.MCP = map[string]configdomain.MCPServer{
			"vision": hangStdioServer(t, false),
			"exa":    {URL: exaSrv.URL + "/mcp", Auth: "none"},
		}
		cfg.MCPRoutes = map[string]configdomain.MCPRoute{
			"agg": {Targets: []configdomain.MCPRouteTarget{
				{Server: "vision", Tools: map[string]string{"hang": mcpHangTool, "analyze": "image_analysis"}},
				{Server: "exa", Tools: map[string]string{"hang": mcpHangTool, "analyze": "web_search"}},
			}},
		}
	})

	resp := mcpPost(t, rig.srv.URL+"/mcp/agg", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	mustRead(resp)
	if sid == "" {
		t.Fatal("route initialize minted no session")
	}

	rig.endDuring(t, http.MethodPost, "/mcp/agg", sid, routeCallBody("hang"), nil, func() { rig.childTookTheRequest(t) })

	// The route session's stdio child survived the cancel: the next call on
	// the same session is served by the very same child.
	key := mcpRouteStdioKey(sid, "vision")
	child, ok := rig.p.mcpStdio.get(key)
	if !ok {
		t.Fatal("the route session's stdio child is gone after the caller left")
	}
	resp = mcpPost(t, rig.srv.URL+"/mcp/agg", sid, routeCallBody("analyze"))
	body := mustRead(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "stdio:image_analysis") {
		t.Fatalf("the call after the canceled one = %d %q, want 200 from the route's stdio backend", resp.StatusCode, body)
	}

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "agg", logs, rows)
	want := `[mcp agg] tools/call abandoned — the client disconnected before the stdio child answered; not an upstream fault`
	if !strings.Contains(logs, want) {
		t.Errorf("serve.log lacks the caller-gone attribution %q:\n%s", want, logs)
	}
	rig.assertEndedAsCallerGone(t, "agg")
	if after, ok := rig.p.mcpStdio.get(key); !ok || after != child {
		t.Errorf("the canceled call replaced the route session's child (present %t)", ok)
	}
	exa.mu.Lock()
	exaRequests := len(exa.hits)
	exa.mu.Unlock()
	if exaRequests != 0 {
		t.Errorf("the failover carried the dead context on: backend exa saw %d request(s)", exaRequests)
	}
}

// TestMCPGateway_LegacySSECallerCancelIsNotAFailure: the legacy SSE face — a
// client that disconnects while the upstream event stream has not opened is
// not an upstream failure either.
func TestMCPGateway_LegacySSECallerCancelIsNotAFailure(t *testing.T) {
	var taken <-chan struct{}
	rig := newMCPCancelRig(t, "info", func(cfg *configdomain.Config) {
		var sse *configdomain.MCPServer
		sse, taken = silentUpstream(t)
		sse.Transport = "sse"
		cfg.MCP = map[string]configdomain.MCPServer{"dp": *sse}
	})

	rig.endDuring(t, http.MethodGet, "/mcp/dp", "", "", nil, upstreamTookTheRequest(t, taken))

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "dp", logs, rows)
	want := `[mcp dp] GET abandoned — the client disconnected before the upstream answered; not an upstream fault`
	if !strings.Contains(logs, want) {
		t.Errorf("serve.log lacks the caller-gone attribution %q:\n%s", want, logs)
	}
	if len(rows) != 0 {
		t.Errorf("an exchange nobody answered left request-log rows: %s", rowStatuses(rows))
	}
	rig.assertEndedAsCallerGone(t, "dp")
}

// newMCPHTTPRouteCancelRig serves one route "agg" whose only backend is an
// HTTP server parking on the requests hang names; it returns the rig, the
// initialized route session and the backend's taken channel.
func newMCPHTTPRouteCancelRig(t *testing.T, hang func(rpcMethod string) bool) (rig *mcpCancelRig, sid string, taken <-chan struct{}) {
	t.Helper()
	rig = newMCPCancelRig(t, "info", func(cfg *configdomain.Config) {
		var srv *configdomain.MCPServer
		srv, taken = hangingHTTPBackend(t, hang)
		cfg.MCP = map[string]configdomain.MCPServer{"exa": *srv}
		cfg.MCPRoutes = map[string]configdomain.MCPRoute{
			"agg": {Targets: []configdomain.MCPRouteTarget{
				{Server: "exa", Tools: map[string]string{"analyze": "web_search"}},
			}},
		}
	})
	resp := mcpPost(t, rig.srv.URL+"/mcp/agg", "", routeInitBody)
	sid = resp.Header.Get("Mcp-Session-Id")
	mustRead(resp)
	if sid == "" {
		t.Fatal("route initialize minted no session")
	}
	return rig, sid, taken
}

const mcpRouteCallGoneLine = `[mcp agg] tools/call abandoned — the client disconnected before the upstream answered; not an upstream fault`

// TestMCPRoute_CallerCancelDuringHTTPCallEndsTheFailover: the route face with
// an HTTP backend — the caller leaves while the backend holds the call. The
// failover loop used to report "all 1 backend(s) failed … context canceled" as
// a warn 502 with a 502 row.
func TestMCPRoute_CallerCancelDuringHTTPCallEndsTheFailover(t *testing.T) {
	rig, sid, taken := newMCPHTTPRouteCancelRig(t, func(method string) bool { return method == "tools/call" })

	rig.endDuring(t, http.MethodPost, "/mcp/agg", sid, routeCallBody("analyze"), nil, upstreamTookTheRequest(t, taken))

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "agg", logs, rows)
	if !strings.Contains(logs, mcpRouteCallGoneLine) {
		t.Errorf("serve.log lacks the caller-gone attribution %q:\n%s", mcpRouteCallGoneLine, logs)
	}
	rig.assertEndedAsCallerGone(t, "agg")
}

// TestMCPRoute_CallerCancelDuringBackendInitializeEndsTheFailover: the caller
// leaves while the route is still shaking hands with the backend — the first
// call lazily builds the backend sub-session.
func TestMCPRoute_CallerCancelDuringBackendInitializeEndsTheFailover(t *testing.T) {
	rig, sid, taken := newMCPHTTPRouteCancelRig(t, func(string) bool { return true })

	rig.endDuring(t, http.MethodPost, "/mcp/agg", sid, routeCallBody("analyze"), nil, upstreamTookTheRequest(t, taken))

	logs, rows := rig.read()
	rig.assertNoFailureSurface(t, "agg", logs, rows)
	if !strings.Contains(logs, mcpRouteCallGoneLine) {
		t.Errorf("serve.log lacks the caller-gone attribution %q:\n%s", mcpRouteCallGoneLine, logs)
	}
	rig.assertEndedAsCallerGone(t, "agg")
}

// TestHelperProcessStdioDies doubles as a stdio backend that dies while
// answering initialize — bad key, missing runtime — echoing the key it was
// handed on its way out: exactly what the failure diagnostics must mask.
func TestHelperProcessStdioDies(t *testing.T) {
	if os.Getenv("MCP_STDIO_APP_DIES") != "1" {
		t.Skip("not a helper subprocess")
	}
	if !bufio.NewScanner(os.Stdin).Scan() {
		os.Exit(2)
	}
	fmt.Fprintf(os.Stderr, "boot failed: key=%s\n    at boot (server.js:2:3)\n", os.Getenv("CHILD_KEY"))
	os.Exit(2)
}

// newMCPEvidenceProxy wires a request logger behind an MCP gateway test
// server and captures serve.log, so one test reads every surface of an
// exchange. The returned reader hands back both (log text, request-log rows);
// call it once, after the exchange returned.
func newMCPEvidenceProxy(t *testing.T, provider string, keys []string, servers map[string]configdomain.MCPServer, routes map[string]configdomain.MCPRoute) (*httptest.Server, func() (string, []requestlog.Record)) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	writeMCPKeys(t, provider, keys...)
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			provider: {Provider: provider, OpenAIBaseURL: "http://127.0.0.1:1", Models: []string{"m"}},
		},
		MCP:       servers,
		MCPRoutes: routes,
	}
	proxy, dir, shutdown := newReqLogProxy(t, cfg)
	srv := httptest.NewServer(http.HandlerFunc(proxy.Handler))
	t.Cleanup(srv.Close)
	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })
	return srv, func() (string, []requestlog.Record) {
		log.SetOutput(original)
		shutdown()
		return logs.String(), allRecords(t, dir)
	}
}

// TestMCPGateway_FailureLeavesEvidence: an exchange the gateway answers with
// its own 5xx must say why on every surface. Before the fix the reason
// travelled only in the HTTP answer — serve.log stayed silent (no MCP line at
// all) and the request-log row recorded the status with an empty body, so the
// row read "502, 0 bytes" (2026-11-25: three /mcp/vision initialize failures
// whose cause, npx missing from PATH, was recoverable only by reconstructing
// Homebrew symlink mtimes). A dead stdio child additionally reports its wait
// status, and its stderr reaches serve.log redacted: the HTTP answer never
// carries child stderr, and the credential the child was handed is masked
// wherever the tail does appear.
func TestMCPGateway_FailureLeavesEvidence(t *testing.T) {
	const key = "sk-fake-vision-key-0123456789abcdef"
	unreachable := configdomain.MCPServer{Provider: "zhipu", URL: "http://127.0.0.1:1/mcp"}
	dyingChild := func(env map[string]string) configdomain.MCPServer {
		return configdomain.MCPServer{
			Transport: "stdio",
			Provider:  "zhipu",
			Command:   []string{os.Args[0], "-test.run=TestHelperProcessStdioDies"},
			Env:       env,
		}
	}
	t.Setenv("MCP_STDIO_APP_DIES", "1")
	plain := func(path, body string) func(*testing.T, *httptest.Server) (int, string) {
		return func(t *testing.T, srv *httptest.Server) (int, string) {
			resp := mcpPost(t, srv.URL+path, "", body)
			return resp.StatusCode, mustRead(resp)
		}
	}
	// routeCall initializes the aggregated route (the proxy's own answer),
	// then calls a tool only the dead backend declares.
	routeCall := func(t *testing.T, srv *httptest.Server) (int, string) {
		init := mcpPost(t, srv.URL+"/mcp/agg", "", routeInitBody)
		sid := init.Header.Get("Mcp-Session-Id")
		mustRead(init)
		if sid == "" {
			t.Fatal("route initialize minted no session")
		}
		resp := mcpPost(t, srv.URL+"/mcp/agg", sid, routeCallBody("web_search"))
		return resp.StatusCode, mustRead(resp)
	}

	cases := []struct {
		name    string // the /mcp/<name> endpoint
		label   string // the failure class under test
		servers map[string]configdomain.MCPServer
		routes  map[string]configdomain.MCPRoute
		do      func(*testing.T, *httptest.Server) (int, string)
		cause   string // named by the client answer AND serve.log
		method  string // the exchange serve.log names
		stderr  string // child stderr: serve.log only, never the client answer
	}{
		{
			name:  "vision",
			label: "stdio child cannot start",
			servers: map[string]configdomain.MCPServer{"vision": {
				Transport: "stdio", Provider: "zhipu", Command: []string{"model-proxy-no-such-mcp-child"},
			}},
			do:     plain("/mcp/vision", mcpInitBody),
			cause:  `mcp "vision": stdio start:`,
			method: "initialize",
		},
		{
			name:  "vision",
			label: "stdio child dies at initialize",
			servers: map[string]configdomain.MCPServer{"vision": dyingChild(map[string]string{
				"MCP_STDIO_APP_DIES": "env:MCP_STDIO_APP_DIES",
				"CHILD_KEY":          "${account.api_key}",
			})},
			do:     plain("/mcp/vision", mcpInitBody),
			cause:  `mcp "vision": stdio initialize: stdio: child exited (exit status 2)`,
			method: "initialize",
			stderr: "boot failed",
		},
		{
			name:    "dp",
			label:   "pinned upstream unreachable",
			servers: map[string]configdomain.MCPServer{"dp": unreachable},
			do:      plain("/mcp/dp", mcpCallBody),
			cause:   `mcp "dp": upstream:`,
			method:  "tools/call",
		},
		{
			name:    "agg",
			label:   "route: every backend failed",
			servers: map[string]configdomain.MCPServer{"dead": unreachable},
			routes: map[string]configdomain.MCPRoute{"agg": {Targets: []configdomain.MCPRouteTarget{
				{Server: "dead", Tools: map[string]string{"web_search": "web_search"}},
			}}},
			do:     routeCall,
			cause:  `mcp route "agg": all 1 backend(s) failed for tool "web_search"`,
			method: "tools/call",
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			srv, evidence := newMCPEvidenceProxy(t, "zhipu", []string{key}, tc.servers, tc.routes)
			status, client := tc.do(t, srv)
			if status != http.StatusBadGateway {
				t.Fatalf("status = %d (body %q), want 502", status, client)
			}
			if !strings.Contains(client, tc.cause) {
				t.Fatalf("client answer = %q, want it to name the cause %q", client, tc.cause)
			}
			if strings.Contains(client, key) {
				t.Errorf("client answer carries the account key: %q", client)
			}
			if tc.stderr != "" && strings.Contains(client, tc.stderr) {
				t.Errorf("client answer carries child stderr: %q", client)
			}

			logs, records := evidence()
			var lines []string
			for _, line := range strings.Split(logs, "\n") {
				if strings.Contains(line, "[mcp "+tc.name+"]") {
					lines = append(lines, line)
				}
			}
			if len(lines) != 1 {
				t.Fatalf("serve.log lines naming [mcp %s] = %q, want exactly one failure line", tc.name, lines)
			}
			line := lines[0]
			for _, want := range []string{tc.method + " failed (status 502)", tc.cause, strings.TrimSpace(client)} {
				if !strings.Contains(line, want) {
					t.Errorf("serve.log line = %q, want it to carry %q", line, want)
				}
			}
			if strings.Contains(line, key) {
				t.Errorf("serve.log line carries the account key: %q", line)
			}
			if tc.stderr != "" {
				for _, want := range []string{tc.stderr, "<redacted:CHILD_KEY>"} {
					if !strings.Contains(line, want) {
						t.Errorf("serve.log line = %q, want the child's redacted stderr (%q)", line, want)
					}
				}
			}

			var rows []requestlog.Record
			for _, rec := range records {
				if rec.Kind == "mcp" {
					rows = append(rows, rec)
				}
			}
			wantRows := 1
			if tc.name == "agg" {
				wantRows = 2 // the route's own initialize answer, then the failed call
			}
			if len(rows) != wantRows {
				t.Fatalf("mcp request-log rows = %+v, want %d", rows, wantRows)
			}
			// The failed exchange is found by its method, never by position.
			// QueryRecords orders rows by the second-resolution ts (newest
			// first): with the route's initialize answer and the failed call in
			// different seconds the two swap places, and "the last row" was the
			// 200 of the initialize (a one-in-N flake whenever the exchanges
			// straddled a second boundary).
			var failed *requestlog.Record
			for i := range rows {
				if rows[i].Method == tc.method {
					failed = &rows[i]
				}
			}
			if failed == nil {
				t.Fatalf("mcp request-log rows = %+v, want one for the failed %s exchange", rows, tc.method)
			}
			if failed.Status != http.StatusBadGateway {
				t.Errorf("request-log row status = %d, want 502", failed.Status)
			}
			if failed.ResponseBody != client || failed.ResponseSize != int64(len(client)) {
				t.Errorf("request-log row response = %q (%d bytes), want exactly the client bytes %q (%d)", failed.ResponseBody, failed.ResponseSize, client, len(client))
			}
		})
	}
}

// r6_mcp_terminal_log_test.go pins the terminal-exchange logging contract of
// the MCP gateway (R6 B5): every exchange that entered the MCP protocol layer
// — on the pinned, route and stdio faces alike — is recorded by mcpLog
// (request log + MCP stats) with the HTTP status the client got. HTTP-layer
// precheck rejections (405 / 413 / guard 400) and admission failures (503: no
// schedulable account, the stdio per-server child cap) are never recorded.

// r6AnyProvider stands for "whichever pool account served the exchange" in an
// expected record — a virtual id the test does not predict.
const r6AnyProvider = "\x00any"

// r6LogRecord is the request-log projection the tests compare.
type r6LogRecord struct {
	Kind     string `json:"kind"`
	Method   string `json:"method"`
	Status   int    `json:"status"`
	Path     string `json:"path"`
	Provider string `json:"provider"`
	Tool     string `json:"tool"`
}

// r6Term is one expected record of /mcp/<name> (kind "mcp").
type r6Term struct {
	method   string
	status   int
	tool     string
	provider string // "" = no backend account on the record
}

func r6Records(name string, want []r6Term) []r6LogRecord {
	out := make([]r6LogRecord, len(want))
	for i, w := range want {
		out[i] = r6LogRecord{Kind: "mcp", Method: w.method, Status: w.status, Path: "/mcp/" + name, Provider: w.provider, Tool: w.tool}
	}
	return out
}

// r6SingleTargetRoute aggregates the zhipu-backed "zs" backend alone.
func r6SingleTargetRoute() map[string]configdomain.MCPRoute {
	return map[string]configdomain.MCPRoute{"web-search": {Targets: []configdomain.MCPRouteTarget{
		{Server: "zs", Tools: map[string]string{"web_search": "web_search_prime"}},
	}}}
}

// r6Logged builds a test Proxy with the request log enabled into a temp dir,
// so every terminal exchange a test drives can be read back from the JSONL
// stream. tune may set extra config on the way in.
//
// The process log is muted before the proxy is built: enabling the request
// log announces itself, and a reload re-syncs quotas against the fixture's
// unusable upstream. Cleanups run LIFO, so the logger is restored only after
// the proxy's Close — which waits for that re-sync — has logged.
func r6Logged(t *testing.T, keys []string, servers map[string]configdomain.MCPServer, routes map[string]configdomain.MCPRoute, tune func(*configdomain.Config)) (*Proxy, *httptest.Server) {
	t.Helper()
	silenceLog(t)
	t.Setenv("HOME", t.TempDir())
	writeMCPKeys(t, "zhipu", keys...)
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://127.0.0.1:1", Models: []string{"m"}},
		},
		MCP:       servers,
		MCPRoutes: routes,
	}
	if tune != nil {
		tune(cfg)
	}
	p := newTestProxy(t, cfg)
	p.initRequestLog(configdomain.RequestLogConfig{Enabled: true, Dir: t.TempDir()})
	p.reqLogStarted = p.lifecycle.Run(func(<-chan struct{}) { p.reqLog.Run() })
	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(srv.Close)
	return p, srv
}

// r6Send issues one MCP request and consumes the whole response body. A
// response is only complete once its handler returned, and a handler records
// its terminal before returning — so the record exists when r6Send comes back.
func r6Send(t *testing.T, url, method, session, body string) (int, string, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, mustRead(resp), resp.Header.Get("Mcp-Session-Id")
}

// r6DrainLog shuts the request log down — it drains every accepted record and
// takes none afterwards — and returns what was written, in order.
func r6DrainLog(t *testing.T, p *Proxy) []r6LogRecord {
	t.Helper()
	p.reqLog.Shutdown()
	var out []r6LogRecord
	for _, line := range strings.Split(readAllLogFiles(t, p.reqLog.Directory()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec r6LogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("request-log line is not JSON: %v", err)
		}
		out = append(out, rec)
	}
	return out
}

// r6Show renders records as "path method status [tool]" for failure messages.
func r6Show(records []r6LogRecord) string {
	parts := make([]string, len(records))
	for i, r := range records {
		parts[i] = r.Path + " " + r.Method + " " + strconv.Itoa(r.Status)
		if r.Tool != "" {
			parts[i] += " " + r.Tool
		}
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// r6RequireLog fails unless the drained request log holds exactly want, in
// order — every record kind "mcp" — and nothing else.
func r6RequireLog(t *testing.T, p *Proxy, want []r6LogRecord) {
	t.Helper()
	got := r6DrainLog(t, p)
	if len(got) != len(want) {
		t.Fatalf("request log holds %d records %s, want exactly %d %s", len(got), r6Show(got), len(want), r6Show(want))
	}
	for i, w := range want {
		rec := got[i]
		if rec.Kind != "mcp" || rec.Path != w.Path || rec.Method != w.Method || rec.Status != w.Status || rec.Tool != w.Tool {
			t.Fatalf("record %d = kind %q %s %s %d tool %q, want kind \"mcp\" %s %s %d tool %q",
				i, rec.Kind, rec.Path, rec.Method, rec.Status, rec.Tool, w.Path, w.Method, w.Status, w.Tool)
		}
		if providerOK := rec.Provider == w.Provider || (w.Provider == r6AnyProvider && rec.Provider != ""); !providerOK {
			t.Fatalf("record %d (%s %s %d) provider = %q, want %q", i, rec.Path, rec.Method, rec.Status, rec.Provider, w.Provider)
		}
	}
}

// r6RequireStats fails unless the name's MCP stats counters are exactly
// (calls, errors) — errors being the recorded HTTP statuses >= 400.
func r6RequireStats(t *testing.T, p *Proxy, name string, calls, errs uint64) {
	t.Helper()
	got, ok := p.mcpStats.Snapshot()[name]
	if !ok || got.Calls != calls || got.Errors != errs {
		t.Fatalf("MCPStats[%q] = %+v (present %v), want calls=%d errors=%d", name, got, ok, calls, errs)
	}
}

// r6RequireToolCalls fails unless exactly calls tools/call exchanges were
// counted under (name, tool) in the per-tool stats.
func r6RequireToolCalls(t *testing.T, p *Proxy, name, tool string, calls uint64) {
	t.Helper()
	if got := p.mcpStats.RawToolSnapshot()[observeevents.MCPToolKey{Name: name, Tool: tool}]; got.Calls != calls {
		t.Fatalf("MCPStats tool (%q, %q) calls = %d, want %d", name, tool, got.Calls, calls)
	}
}

// TestR6MCPRoute_EveryProtocolTerminalLogged drives one of each terminal the
// route face synthesizes and reads the request log back: every exchange that
// entered the MCP protocol layer is recorded, with the HTTP status the client
// got (a JSON-RPC error sent over 200 is a 200).
func TestR6MCPRoute_EveryProtocolTerminalLogged(t *testing.T) {
	_, _, servers, _ := twoRouteBackends(t)
	p, srv := r6Logged(t, []string{"k-A", "k-B"}, servers, r6SingleTargetRoute(), nil)
	url := srv.URL + "/mcp/web-search"
	post := func(what, session, body string, want int) (int, string, string) {
		t.Helper()
		status, resp, sid := r6Send(t, url, http.MethodPost, session, body)
		if status != want {
			t.Fatalf("%s = %d %q, want %d", what, status, resp, want)
		}
		return status, resp, sid
	}

	post("call without a session", "", routeCallBody("web_search"), http.StatusBadRequest)
	post("call on an unknown session", "bogus-sid", routeCallBody("web_search"), http.StatusNotFound)
	_, _, sid := post("initialize", "", routeInitBody, http.StatusOK)
	if sid == "" {
		t.Fatal("no route session minted")
	}
	post("ping", sid, `{"jsonrpc":"2.0","id":4,"method":"ping"}`, http.StatusOK)
	post("notification", sid, mcpNotifBody, http.StatusAccepted)
	if _, body, _ := post("unknown method", sid, `{"jsonrpc":"2.0","id":5,"method":"resources/list","params":{}}`, http.StatusOK); !strings.Contains(body, "-32601") {
		t.Fatalf("unknown method = %s, want the -32601 JSON-RPC error", body)
	}
	post("call of an unknown tool", sid, routeCallBody("nonexistent"), http.StatusOK)
	post("call without params.name", sid, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{}}`, http.StatusOK)
	post("tools/list", sid, routeListBody, http.StatusOK)
	// The declaring backend has no schedulable account left: the call is
	// answered with the -32000 JSON-RPC error over 200.
	for _, id := range poolVirtuals(t, p) {
		freezeMCPAccount(t, p, id)
	}
	if _, body, _ := post("call with every account frozen", sid, routeCallBody("web_search"), http.StatusOK); !strings.Contains(body, "frozen") {
		t.Fatalf("call with every account frozen = %s, want the -32000 frozen/cooldown answer", body)
	}
	if status, body, _ := r6Send(t, url, http.MethodDelete, sid, ""); status != http.StatusOK {
		t.Fatalf("DELETE = %d %q, want 200", status, body)
	}

	r6RequireLog(t, p, r6Records("web-search", []r6Term{
		{method: "tools/call", status: http.StatusBadRequest, tool: "web_search"},
		{method: "tools/call", status: http.StatusNotFound, tool: "web_search"},
		{method: "initialize", status: http.StatusOK},
		{method: "ping", status: http.StatusOK},
		{method: "notifications/initialized", status: http.StatusAccepted},
		{method: "resources/list", status: http.StatusOK},
		{method: "tools/call", status: http.StatusOK, tool: "nonexistent"},
		{method: "tools/call", status: http.StatusOK},
		{method: "tools/list", status: http.StatusOK},
		{method: "tools/call", status: http.StatusOK, tool: "web_search"},
		{method: http.MethodDelete, status: http.StatusOK},
	}))
	r6RequireStats(t, p, "web-search", 11, 2)
	r6RequireToolCalls(t, p, "web-search", "web_search", 3)
	r6RequireToolCalls(t, p, "web-search", "nonexistent", 1)
}

// TestR6MCPStdio_EveryProtocolTerminalLogged is the stdio twin: the
// session-required 400, unknown-session 404, notification 202 and DELETE 200
// are recorded like the initialize and the relayed calls already were.
func TestR6MCPStdio_EveryProtocolTerminalLogged(t *testing.T) {
	t.Setenv("MCP_STDIO_R6_HELPER", "1")
	p, srv := r6Logged(t, []string{"k-A", "k-B"}, map[string]configdomain.MCPServer{"vision": r6StdioServer()}, nil, nil)
	url := srv.URL + "/mcp/vision"
	post := func(what, method, session, body string, want int) (int, string, string) {
		t.Helper()
		status, resp, sid := r6Send(t, url, method, session, body)
		if status != want {
			t.Fatalf("%s = %d %q, want %d", what, status, resp, want)
		}
		return status, resp, sid
	}

	post("call without a session", http.MethodPost, "", routeCallBody("image_analysis"), http.StatusBadRequest)
	post("call on an unknown session", http.MethodPost, "bogus-sid", routeCallBody("image_analysis"), http.StatusNotFound)
	_, _, sid := post("initialize", http.MethodPost, "", mcpInitBody, http.StatusOK)
	if sid == "" {
		t.Fatal("no session minted")
	}
	if _, body, _ := post("relayed call", http.MethodPost, sid, routeCallBody("image_analysis"), http.StatusOK); !strings.Contains(body, `"result"`) {
		t.Fatalf("relayed call = %s, want the child's result", body)
	}
	post("ping", http.MethodPost, sid, `{"jsonrpc":"2.0","id":4,"method":"ping"}`, http.StatusOK)
	post("notification", http.MethodPost, sid, mcpNotifBody, http.StatusAccepted)
	post("unknown method relayed to the child", http.MethodPost, sid, `{"jsonrpc":"2.0","id":5,"method":"resources/list","params":{}}`, http.StatusOK)
	if _, body, _ := post("call answered with a JSON-RPC error", http.MethodPost, sid, routeCallBody("boom"), http.StatusOK); !strings.Contains(body, "-32602") {
		t.Fatalf("call of \"boom\" = %s, want the child's -32602", body)
	}
	post("DELETE", http.MethodDelete, sid, "", http.StatusOK)
	// No schedulable account is an HTTP-layer precheck: nothing is recorded.
	for _, id := range poolVirtuals(t, p) {
		freezeMCPAccount(t, p, id)
	}
	post("initialize with every account frozen", http.MethodPost, "", mcpInitBody, http.StatusServiceUnavailable)

	r6RequireLog(t, p, r6Records("vision", []r6Term{
		{method: "tools/call", status: http.StatusBadRequest, tool: "image_analysis"},
		{method: "tools/call", status: http.StatusNotFound, tool: "image_analysis"},
		{method: "initialize", status: http.StatusOK, provider: r6AnyProvider},
		{method: "tools/call", status: http.StatusOK, tool: "image_analysis"},
		{method: "ping", status: http.StatusOK},
		{method: "notifications/initialized", status: http.StatusAccepted},
		{method: "resources/list", status: http.StatusOK},
		{method: "tools/call", status: http.StatusOK, tool: "boom"},
		{method: http.MethodDelete, status: http.StatusOK},
	}))
	r6RequireStats(t, p, "vision", 9, 2)
	// Every tools/call record carries the client's tool name — the rejected
	// ones (400 / 404) included.
	r6RequireToolCalls(t, p, "vision", "image_analysis", 3)
	r6RequireToolCalls(t, p, "vision", "boom", 1)
}

// TestR6MCP_PrecheckRejectionsNotLogged: an HTTP-layer precheck rejection —
// method 405, body over the cap 413, outbound guard 400, no schedulable
// account 503 — never reaches the MCP protocol layer and leaves no record in
// the request log or the stats, on the route and the stdio face alike.
func TestR6MCP_PrecheckRejectionsNotLogged(t *testing.T) {
	t.Setenv("MCP_STDIO_R6_HELPER", "1")
	_, _, servers, _ := twoRouteBackends(t)
	stdio := map[string]configdomain.MCPServer{"vision": r6StdioServer()}
	oversized := `{"jsonrpc":"2.0","id":2,"method":"ping","params":{"pad":"` + strings.Repeat("x", 64) + `"}}`
	tinyCap := func(cfg *configdomain.Config) { cfg.MaxRequestBodyBytes = 32 }
	postTo := func(path, body string) func(*testing.T, string) int {
		return func(t *testing.T, base string) int {
			status, _, _ := r6Send(t, base+path, http.MethodPost, "", body)
			return status
		}
	}
	get := func(path string) func(*testing.T, string) int {
		return func(t *testing.T, base string) int {
			status, _, _ := r6Send(t, base+path, http.MethodGet, "", "")
			return status
		}
	}
	put := func(path string) func(*testing.T, string) int {
		return func(t *testing.T, base string) int {
			status, _, _ := r6Send(t, base+path, http.MethodPut, "", "")
			return status
		}
	}
	cases := []struct {
		name    string
		servers map[string]configdomain.MCPServer
		tune    func(*configdomain.Config)
		freeze  bool // no schedulable account before the request
		send    func(*testing.T, string) int
		want    int
	}{
		{"route: method not allowed", servers, nil, false, get("/mcp/web-search"), http.StatusMethodNotAllowed},
		// PUT is outside POST/GET/DELETE: the route face rejects it at the
		// surface method allowlist, before its dispatch — it used to enter the
		// protocol layer as a session-required 400 and be recorded.
		{"route: PUT not allowed", servers, nil, false, put("/mcp/web-search"), http.StatusMethodNotAllowed},
		{"route: body over the cap", servers, tinyCap, false, postTo("/mcp/web-search", oversized), http.StatusRequestEntityTooLarge},
		{"stdio: method not allowed", stdio, nil, false, get("/mcp/vision"), http.StatusMethodNotAllowed},
		{"stdio: body over the cap", stdio, tinyCap, false, postTo("/mcp/vision", oversized), http.StatusRequestEntityTooLarge},
		{"stdio: no schedulable account", stdio, nil, true, postTo("/mcp/vision", mcpInitBody), http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, srv := r6Logged(t, []string{"k-A", "k-B"}, tc.servers, r6SingleTargetRoute(), tc.tune)
			if tc.freeze {
				for _, id := range poolVirtuals(t, p) {
					freezeMCPAccount(t, p, id)
				}
			}
			if got := tc.send(t, srv.URL); got != tc.want {
				t.Fatalf("status = %d, want %d", got, tc.want)
			}
			if got := r6DrainLog(t, p); len(got) != 0 {
				t.Fatalf("a precheck rejection was recorded: %s", r6Show(got))
			}
			if got := p.mcpStats.Snapshot(); len(got) != 0 {
				t.Fatalf("a precheck rejection was counted: %+v", got)
			}
		})
	}
}

// TestR6MCPGateway_PinnedSessionAccount410Logged: the pinned face records its
// protocol-layer 410 — a session whose account an operator froze — and its
// foreign-session 404, like every other terminal.
func TestR6MCPGateway_PinnedSessionAccount410Logged(t *testing.T) {
	up := &fakeMCPUpstream{sessionID: "up-1"}
	upSrv := httptest.NewServer(http.HandlerFunc(up.serve))
	t.Cleanup(upSrv.Close)
	servers := map[string]configdomain.MCPServer{
		"zs":    {Provider: "zhipu", URL: upSrv.URL},
		"other": {Provider: "zhipu", URL: upSrv.URL},
	}
	p, srv := r6Logged(t, []string{"k-A", "k-B"}, servers, nil, nil)
	zsURL, otherURL := srv.URL+"/mcp/zs", srv.URL+"/mcp/other"

	status, body, sid := r6Send(t, zsURL, http.MethodPost, "", mcpInitBody)
	if status != http.StatusOK || sid == "" {
		t.Fatalf("initialize = %d %q", status, body)
	}
	if status, body, _ = r6Send(t, zsURL, http.MethodPost, sid, mcpCallBody); status != http.StatusOK {
		t.Fatalf("call = %d %q", status, body)
	}
	bound := up.auths()[len(up.auths())-1] // Bearer <key> of the session's account
	// zs's session id against another server is an unknown session — a
	// protocol-layer terminal, recorded under the server that answered.
	if status, body, _ = r6Send(t, otherURL, http.MethodPost, sid, mcpCallBody); status != http.StatusNotFound || !strings.Contains(body, "unknown session") {
		t.Fatalf("foreign session = %d %q, want 404 unknown session", status, body)
	}
	freezeAccountForKey(t, p, strings.TrimPrefix(bound, "Bearer "))
	if status, body, _ = r6Send(t, zsURL, http.MethodPost, sid, mcpCallBody); status != http.StatusGone || strings.TrimSpace(body) != mcpSessionAccountFrozenMsg {
		t.Fatalf("call after the freeze = %d %q, want 410 %q", status, body, mcpSessionAccountFrozenMsg)
	}

	var want []r6LogRecord
	want = append(want, r6Records("zs", []r6Term{
		{method: "initialize", status: http.StatusOK, provider: r6AnyProvider},
		{method: "tools/call", status: http.StatusOK, tool: "search", provider: r6AnyProvider},
	})...)
	want = append(want, r6Records("other", []r6Term{{method: "tools/call", status: http.StatusNotFound, tool: "search"}})...)
	want = append(want, r6Records("zs", []r6Term{{method: "tools/call", status: http.StatusGone, tool: "search", provider: r6AnyProvider}})...)
	r6RequireLog(t, p, want)
	r6RequireStats(t, p, "zs", 3, 1)
	r6RequireStats(t, p, "other", 1, 1)
}

// TestR6MCPGateway_PinnedSessionAccountRemoved410Logged: the pinned 410 for a
// session whose account a reload removed is recorded too; the sessionless
// call that follows it is an ordinary 200.
func TestR6MCPGateway_PinnedSessionAccountRemoved410Logged(t *testing.T) {
	up := &fakeMCPUpstream{sessionID: "up-1"}
	upSrv := httptest.NewServer(http.HandlerFunc(up.serve))
	t.Cleanup(upSrv.Close)
	p, srv := r6Logged(t, []string{"k-A", "k-B"}, map[string]configdomain.MCPServer{"zs": {Provider: "zhipu", URL: upSrv.URL}}, nil, nil)
	url := srv.URL + "/mcp/zs"

	status, body, sid := r6Send(t, url, http.MethodPost, "", mcpInitBody)
	if status != http.StatusOK || sid == "" {
		t.Fatalf("initialize = %d %q", status, body)
	}
	if status, body, _ = r6Send(t, url, http.MethodPost, sid, mcpCallBody); status != http.StatusOK {
		t.Fatalf("call = %d %q", status, body)
	}
	r6Reload(t, p, r6ConfigYAML(r6ZSYAML(upSrv.URL), ""), r6OtherKey(t, strings.TrimPrefix(up.auths()[0], "Bearer ")))
	if status, body, _ = r6Send(t, url, http.MethodPost, sid, mcpCallBody); status != http.StatusGone || strings.TrimSpace(body) != mcpSessionAccountGoneMsg {
		t.Fatalf("call after the reload = %d %q, want 410 %q", status, body, mcpSessionAccountGoneMsg)
	}
	if len(up.auths()) != 2 {
		t.Fatalf("upstream received %d calls, want 2 (410 must not leak a removed account to upstream)", len(up.auths()))
	}
	if status, body, _ = r6Send(t, url, http.MethodPost, sid, mcpCallBody); status != http.StatusOK {
		t.Fatalf("sessionless call after the drop = %d %q, want 200", status, body)
	}

	r6RequireLog(t, p, r6Records("zs", []r6Term{
		{method: "initialize", status: http.StatusOK, provider: r6AnyProvider},
		{method: "tools/call", status: http.StatusOK, tool: "search", provider: r6AnyProvider},
		{method: "tools/call", status: http.StatusGone, tool: "search", provider: r6AnyProvider},
		{method: "tools/call", status: http.StatusOK, tool: "search", provider: r6AnyProvider},
	}))
	r6RequireStats(t, p, "zs", 4, 1)
}

// TestR6MCPGateway_StdioSessionAccount410Logged: the stdio 410s F2 added are
// recorded like the pinned ones, whichever way the account stopped being
// usable.
func TestR6MCPGateway_StdioSessionAccount410Logged(t *testing.T) {
	t.Setenv("MCP_STDIO_R6_HELPER", "1")
	t.Run("operator-frozen account", func(t *testing.T) {
		p, srv := r6Logged(t, []string{"k-A", "k-B"}, map[string]configdomain.MCPServer{"vision": r6StdioServer()}, nil, nil)
		sid, first := r6OpenSession(t, srv, r6PidProbe())
		freezeAccountForKey(t, p, first.Key)
		if status, body, _ := r6CallTools(t, srv, sid); status != http.StatusGone {
			t.Fatalf("call after the freeze = %d %q, want 410", status, body)
		}
		r6RequireLog(t, p, r6Records("vision", []r6Term{
			{method: "initialize", status: http.StatusOK, provider: r6AnyProvider},
			{method: "tools/call", status: http.StatusOK, tool: "image_analysis"},
			{method: "tools/call", status: http.StatusGone, tool: "image_analysis", provider: r6AnyProvider},
		}))
		r6RequireStats(t, p, "vision", 3, 1)
	})
	t.Run("account removed by reload", func(t *testing.T) {
		p, srv := r6Logged(t, []string{"k-A", "k-B"}, map[string]configdomain.MCPServer{"vision": r6StdioServer()}, nil, nil)
		sid, first := r6OpenSession(t, srv, r6PidProbe())
		r6Reload(t, p, r6ConfigYAML(r6VisionYAML(), ""), r6OtherKey(t, first.Key))
		if status, body, _ := r6CallTools(t, srv, sid); status != http.StatusGone {
			t.Fatalf("call after the reload = %d %q, want 410", status, body)
		}
		r6RequireLog(t, p, r6Records("vision", []r6Term{
			{method: "initialize", status: http.StatusOK, provider: r6AnyProvider},
			{method: "tools/call", status: http.StatusOK, tool: "image_analysis"},
			{method: "tools/call", status: http.StatusGone, tool: "image_analysis", provider: r6AnyProvider},
		}))
		r6RequireStats(t, p, "vision", 3, 1)
	})
}

// TestR6MCPGateway_StdioForeignSessionDelete404Logged: a DELETE carrying a
// session id minted by another stdio server is the unknown-session 404 — a
// protocol-layer terminal, recorded under the server that answered — and it
// leaves the owning server's session alone.
func TestR6MCPGateway_StdioForeignSessionDelete404Logged(t *testing.T) {
	t.Setenv("MCP_STDIO_R6_HELPER", "1")
	p, srv := r6Logged(t, []string{"k-A", "k-B"}, map[string]configdomain.MCPServer{"vision": r6StdioServer(), "twin": r6StdioServer()}, nil, nil)
	sid, _ := r6OpenSession(t, srv, r6PidProbe())
	if status, body, _ := r6Send(t, srv.URL+"/mcp/twin", http.MethodDelete, sid, ""); status != http.StatusNotFound || !strings.Contains(body, "unknown session") {
		t.Fatalf("DELETE of a foreign session = %d %q, want 404 unknown session", status, body)
	}
	if status, body, _ := r6CallTools(t, srv, sid); status != http.StatusOK {
		t.Fatalf("call on the owning server after the foreign DELETE = %d %q, want 200", status, body)
	}

	var want []r6LogRecord
	want = append(want, r6Records("vision", []r6Term{
		{method: "initialize", status: http.StatusOK, provider: r6AnyProvider},
		{method: "tools/call", status: http.StatusOK, tool: "image_analysis"},
	})...)
	want = append(want, r6Records("twin", []r6Term{{method: http.MethodDelete, status: http.StatusNotFound}})...)
	want = append(want, r6Records("vision", []r6Term{{method: "tools/call", status: http.StatusOK, tool: "image_analysis"}})...)
	r6RequireLog(t, p, want)
	r6RequireStats(t, p, "twin", 1, 1)
}

// TestR6MCPGateway_StdioSessionCap503Logged: running into the per-server
// child cap after the handshake fails through mcpFail (three-sided failure
// evidence), so it is recorded with status 503 and counted as an error in MCP
// stats alongside the admitted initializes before it.
func TestR6MCPGateway_StdioSessionCap503Logged(t *testing.T) {
	t.Setenv("MCP_STDIO_R6_HELPER", "1")
	p, srv := r6Logged(t, []string{"k-A", "k-B"}, map[string]configdomain.MCPServer{"vision": r6StdioServer()}, nil, nil)
	url := srv.URL + "/mcp/vision"
	var want []r6LogRecord
	for i := 0; i < mcpStdioPerServerCap; i++ {
		status, body, _ := r6Send(t, url, http.MethodPost, "", mcpInitBody)
		if status != http.StatusOK {
			t.Fatalf("initialize %d = %d %q, want 200", i+1, status, body)
		}
		want = append(want, r6Records("vision", []r6Term{{method: "initialize", status: http.StatusOK, provider: r6AnyProvider}})...)
	}
	if status, body, _ := r6Send(t, url, http.MethodPost, "", mcpInitBody); status != http.StatusServiceUnavailable || !strings.Contains(body, "too many live stdio sessions") {
		t.Fatalf("initialize %d = %d %q, want 503 naming the session cap", mcpStdioPerServerCap+1, status, body)
	}
	want = append(want, r6Records("vision", []r6Term{{method: "initialize", status: http.StatusServiceUnavailable, provider: r6AnyProvider}})...)
	r6RequireLog(t, p, want)
	r6RequireStats(t, p, "vision", mcpStdioPerServerCap+1, 1)
}
