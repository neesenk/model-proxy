package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
)

// F14 [P1]: MCP aggregated route POST path calls RouteSessionValid(localSID)
// without checking s.Server == routeName, allowing a session initialized on
// routeA to be used on routeB and polluting/leaking route tools across routes.
func TestRepro_MCPRoutePostAcceptsForeignRouteSession(t *testing.T) {
	upA := &fakeRouteBackend{protocol: "2025-03-26", tools: `[{"name":"tool_a","description":"from A","inputSchema":{"type":"object"}}]`}
	upASrv := httptest.NewServer(http.HandlerFunc(upA.serve))
	t.Cleanup(upASrv.Close)
	upB := &fakeRouteBackend{protocol: "2025-03-26", tools: `[{"name":"tool_b","description":"from B","inputSchema":{"type":"object"}}]`}
	upBSrv := httptest.NewServer(http.HandlerFunc(upB.serve))
	t.Cleanup(upBSrv.Close)

	srv := newMCPRouteTestProxy(t, []string{"k-1"},
		map[string]configdomain.MCPServer{
			"srvA": {Provider: "zhipu", URL: upASrv.URL},
			"srvB": {Provider: "zhipu", URL: upBSrv.URL},
		},
		map[string]configdomain.MCPRoute{
			"routeA": {Targets: []configdomain.MCPRouteTarget{{Server: "srvA", Tools: map[string]string{"a_tool": "tool_a"}}}},
			"routeB": {Targets: []configdomain.MCPRouteTarget{{Server: "srvB", Tools: map[string]string{"b_tool": "tool_b"}}}},
		},
	)

	// 1. Initialize session on routeA and populate routeA's tool cache.
	initResp := mcpPost(t, srv.URL+"/mcp/routeA", "", routeInitBody)
	sidA := initResp.Header.Get("Mcp-Session-Id")
	mustRead(initResp)
	if sidA == "" {
		t.Fatalf("routeA initialize returned empty session id")
	}
	listA := mcpPost(t, srv.URL+"/mcp/routeA", sidA, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	bodyA := mustRead(listA)
	if listA.StatusCode != http.StatusOK || !strings.Contains(bodyA, "a_tool") {
		t.Fatalf("routeA tools/list = %d %s", listA.StatusCode, bodyA)
	}

	// 2. Send POST tools/list to routeB carrying routeA's session id.
	listB := mcpPost(t, srv.URL+"/mcp/routeB", sidA, `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`)
	bodyB := mustRead(listB)
	if listB.StatusCode != http.StatusNotFound {
		t.Fatalf("BUG REPRODUCED: POST /mcp/routeB with routeA session id returned HTTP %d (want 404) and leaked body: %s",
			listB.StatusCode, bodyB)
	}
}

// F15 [P1]: HTTP pinned MCP path checks mcpSchedulableAccounts (503) BEFORE
// checking hasSess (410 Gone on freeze / keep existing session on transient
// cooldown). On a single-account pool, freezing the account returns 503 and
// fails to delete the session instead of returning 410 Gone.
func TestRepro_MCPHTTPPinnedSingleAccountFrozenReturns503InsteadOf410(t *testing.T) {
	up := &fakeMCPUpstream{sessionID: "up-sid-1"}
	upSrv := httptest.NewServer(http.HandlerFunc(up.serve))
	t.Cleanup(upSrv.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	writeMCPKeys(t, "zhipu", "k-only")
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://127.0.0.1:1", Models: []string{"m"}},
		},
		MCP: map[string]configdomain.MCPServer{
			"fc": {Provider: "zhipu", URL: upSrv.URL},
		},
	}
	p := newTestProxy(t, cfg)
	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(srv.Close)

	// Establish session on the single account.
	initResp := mcpPost(t, srv.URL+"/mcp/fc", "", mcpInitBody)
	sid := initResp.Header.Get("Mcp-Session-Id")
	mustRead(initResp)
	if sid == "" {
		t.Fatalf("initialize returned no session id")
	}

	// Freeze the single account.
	snap := p.SnapshotRuntime()
	virtuals := snap.PoolIndex["zhipu"]
	if len(virtuals) != 1 {
		t.Fatalf("expected 1 pool virtual, got %v", virtuals)
	}
	p.runtimeState.FreezeHealth(virtuals[0], map[string]string{virtuals[0]: "zhipu"}, virtuals)

	// Existing session MUST receive 410 Gone and be deleted from the session table.
	callResp := mcpPost(t, srv.URL+"/mcp/fc", sid, mcpCallBody)
	body := mustRead(callResp)
	if callResp.StatusCode != http.StatusGone {
		_, stillInTable := p.mcpSessions.Get(sid)
		t.Fatalf("BUG REPRODUCED: frozen single-account HTTP pinned session returned HTTP %d (want 410 Gone), session stillInTable=%v, body=%q",
			callResp.StatusCode, stillInTable, body)
	}
}

// F16 [P1]: MCP stdio notification writes (proxy_mcp_stdio.go:291 and
// proxy_mcp_route.go:505,616) pass deadline-less HTTP request context to
// StdioConn.Call. When a stdio child stops reading stdin and the pipe fills,
// notification write blocks indefinitely past srv.MCPTimeoutDuration().
func TestRepro_MCPStdioNotificationWriteHasNoDeadline(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for stdio child repro")
	}
	// Child answers initialize and tools/list, then sleeps forever without reading stdin.
	script := `import sys, json, time
for _ in range(3):
    line = sys.stdin.readline()
    if not line:
        break
    msg = json.loads(line)
    m = msg.get("method")
    if m == "initialize":
        sys.stdout.write('{"jsonrpc":"2.0","id":' + json.dumps(msg["id"]) + ',"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"stall","version":"1"}}}\n')
        sys.stdout.flush()
    elif m == "tools/list":
        sys.stdout.write('{"jsonrpc":"2.0","id":' + json.dumps(msg["id"]) + ',"result":{"tools":[{"name":"x","inputSchema":{"type":"object"}}]}}\n')
        sys.stdout.flush()
time.sleep(60)
`
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeMCPKeys(t, "zhipu", "k-1")
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://127.0.0.1:1", Models: []string{"m"}},
		},
		MCP: map[string]configdomain.MCPServer{
			"stall": {
				Transport: "stdio",
				Command:   []string{"python3", "-u", "-c", script},
				Timeout:   "150ms",
			},
		},
		MCPRoutes: map[string]configdomain.MCPRoute{
			"agg": {Targets: []configdomain.MCPRouteTarget{{Server: "stall", Tools: map[string]string{"x": "x"}}}},
		},
	}
	p := newTestProxy(t, cfg)
	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	// LIFO cleanup: close proxy (kills stalled stdio child, unblocking handler)
	// BEFORE httptest.Server.Close waits for active handlers.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { p.Close() })

	// Initialize route session, then trigger sub-session spawn via tools/list (timeout 150ms)
	// or call pinned stdio init, then fan-out a large notification (> pipe buffer ~64-128KB)
	// with a client context that stays open longer than srv.MCPTimeoutDuration (150ms).
	initResp := mcpPost(t, srv.URL+"/mcp/agg", "", routeInitBody)
	sid := initResp.Header.Get("Mcp-Session-Id")
	mustRead(initResp)

	// Spawn stdio sub-session cleanly via tools/list so the child is registered,
	// then after answering tools/list it stops reading stdin.
	rList := mcpPost(t, srv.URL+"/mcp/agg", sid, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	mustRead(rList)

	// Send a large notification (256KB > OS pipe buffer) via route fan-out.
	// Because proxy_mcp_route.go:616 passes inbound.Context() without srv.MCPTimeoutDuration() (150ms),
	// the write hangs past 400ms until our client cancels the HTTP request.
	bigNotif, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/progress",
		"params":  map[string]any{"pad": strings.Repeat("A", 256*1024)},
	})
	reqCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, srv.URL+"/mcp/agg", strings.NewReader(string(bigNotif)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Session-Id", sid)

	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	elapsed := time.Since(start)
	if resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	// If proxy_mcp_route.go:616 respected srv.MCPTimeoutDuration (150ms), the
	// server would have timed out the stdio write around ~150ms and returned 202.
	if err != nil || elapsed > 400*time.Millisecond {
		t.Fatalf("BUG REPRODUCED: route stdio notification blocked for %v (err=%v) ignoring server timeout=150ms because inbound.Context() had no deadline",
			elapsed, err)
	}
}

// F18b [P1]: When caller cancels during MCP route tools/list aggregation,
// mcpRouteToolsList does not check r.Context().Err() / mcpCallerGone; instead
// it writes HTTP 200 {"tools":[]} and records a 200 row & live event.
func TestRepro_MCPRouteToolsListCancelWrites200InsteadOfCallerGone(t *testing.T) {
	rig, sid, taken := newMCPHTTPRouteCancelRig(t, func(method string) bool { return method == "tools/list" })

	rig.endDuring(t, http.MethodPost, "/mcp/agg", sid, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, nil, upstreamTookTheRequest(t, taken))

	logs, rows := rig.read()
	for _, row := range rows {
		if row.Exposed == "agg" && strings.Contains(row.RequestBody, `"tools/list"`) && row.Status == http.StatusOK {
			t.Fatalf("BUG REPRODUCED: canceled /mcp/agg tools/list wrote HTTP 200 request-log row instead of caller-gone (499 live, no row); logs:\n%s", logs)
		}
	}
	if !strings.Contains(logs, `[mcp agg] tools/list abandoned`) {
		t.Fatalf("expected caller-gone attribution log for tools/list; got:\n%s", logs)
	}
	rig.assertEndedAsCallerGone(t, "agg")
}
