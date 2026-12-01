package app

import (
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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	observeevents "model-proxy/internal/observe/events"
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
	// force-close — an explicit context cause, the cli/serve drain gate's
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
