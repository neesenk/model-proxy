package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	configdomain "model-proxy/internal/config"
	mcpkg "model-proxy/internal/mcp"
)

// ---- stdio backend tests ----

// TestHelperProcess doubles as the fake MCP stdio child for app-level tests:
// with MCP_STDIO_APP_HELPER=1 it serves newline-delimited JSON-RPC on
// stdin/stdout, echoing its Z_AI_API_KEY-style env in tool results.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("MCP_STDIO_APP_HELPER") != "1" {
		t.Skip("not a helper subprocess")
	}
	os.Exit(runMCPStdioAppHelper())
}

func runMCPStdioAppHelper() int {
	scanner := bufio.NewScanner(os.Stdin)
	writer := bufio.NewWriter(os.Stdout)
	for scanner.Scan() {
		var v struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params *struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &v); err != nil {
			continue
		}
		respond := func(result string) {
			fmt.Fprintf(writer, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", v.ID, result)
			writer.Flush()
		}
		switch v.Method {
		case "initialize":
			if os.Getenv("HANG_CHILD") == "1" {
				mcpHelperMarkReceived() // hung backend: take the request, never answer
				continue
			}
			respond(`{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"fake-stdio-backend","version":"2.0"}}`)
		case "notifications/initialized":
			// no response
		case "tools/list":
			respond(`{"tools":[{"name":"image_analysis","description":"vision","inputSchema":{"type":"object"}}]}`)
		case "tools/call":
			name := ""
			if v.Params != nil {
				name = v.Params.Name
			}
			if name == mcpHangTool {
				mcpHelperMarkReceived() // slow backend: the same, for one named tool
				continue
			}
			respond(fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, "stdio:"+name+" key:"+os.Getenv("CHILD_KEY")))
		}
	}
	return 0
}

// mcpHelperMarkReceived lets the parent observe the moment the child has taken
// a request it is about to leave unanswered: the marker file's existence is
// the sync point the cancel tests act on (MCP_HELPER_RECEIVED names it).
func mcpHelperMarkReceived() {
	if path := os.Getenv("MCP_HELPER_RECEIVED"); path != "" {
		_ = os.WriteFile(path, []byte("1"), 0o600)
	}
}

// stdioServerConfig builds a transport:stdio server entry running the test
// binary as child with ${account.api_key} templated into CHILD_KEY. The
// helper marker goes through env: indirection to exercise that path too.
func stdioServerConfig(t *testing.T) configdomain.MCPServer {
	t.Helper()
	t.Setenv("MCP_STDIO_APP_HELPER", "1")
	return configdomain.MCPServer{
		Transport: "stdio",
		Provider:  "zhipu",
		Command:   []string{os.Args[0], "-test.run=TestHelperProcess"},
		Env: map[string]string{
			"MCP_STDIO_APP_HELPER": "env:MCP_STDIO_APP_HELPER",
			"CHILD_KEY":            "${account.api_key}",
		},
	}
}

// TestMCPGateway_StdioPinnedFlow: initialize spawns the child and mints a
// session; calls go through the child with the templated credential; DELETE
// kills the child and drops the session.
func TestMCPGateway_StdioPinnedFlow(t *testing.T) {
	srv := newMCPTestProxy(t, "zhipu", []string{"k-A"}, map[string]configdomain.MCPServer{
		"vision": stdioServerConfig(t),
	})

	resp := mcpPost(t, srv.URL+"/mcp/vision", "", mcpInitBody)
	if resp.StatusCode != 200 {
		t.Fatalf("initialize = %d", resp.StatusCode)
	}
	sid := resp.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("no session minted for stdio server")
	}
	if body := mustRead(resp); !strings.Contains(body, "fake-stdio-backend") {
		t.Fatalf("initialize result not relayed: %s", body)
	}

	// tools/call through the child: templated account key in its env.
	resp = mcpPost(t, srv.URL+"/mcp/vision", sid, routeCallBody("image_analysis"))
	if resp.StatusCode != 200 {
		t.Fatalf("call = %d", resp.StatusCode)
	}
	body := mustRead(resp)
	if !strings.Contains(body, "stdio:image_analysis") || !strings.Contains(body, "key:k-A") {
		t.Fatalf("call = %s (account key not templated into child env?)", body)
	}

	// tools/call without a session → 400.
	if r := mcpPost(t, srv.URL+"/mcp/vision", "", routeCallBody("image_analysis")); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("sessionless call = %d, want 400", r.StatusCode)
	}

	// GET → 405.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/mcp/vision", nil)
	gresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if gresp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", gresp.StatusCode)
	}
	gresp.Body.Close()

	// DELETE: child killed, session dropped.
	req, _ = http.NewRequest(http.MethodDelete, srv.URL+"/mcp/vision", nil)
	req.Header.Set("Mcp-Session-Id", sid)
	dresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if dresp.StatusCode != 200 {
		t.Fatalf("DELETE = %d", dresp.StatusCode)
	}
	if r := mcpPost(t, srv.URL+"/mcp/vision", sid, routeCallBody("image_analysis")); r.StatusCode != http.StatusNotFound {
		t.Fatalf("post-DELETE call = %d, want 404", r.StatusCode)
	}
}

// TestMCPGateway_StdioChildDeathFailsClosed: when the child dies mid-session,
// the call errors 502 and the session is dropped (client re-initializes).
func TestMCPGateway_StdioChildDeathFailsClosed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeMCPKeys(t, "zhipu", "k-A")
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://127.0.0.1:1", Models: []string{"m"}},
		},
		MCP: map[string]configdomain.MCPServer{"vision": stdioServerConfig(t)},
	}
	p := newTestProxy(t, cfg)
	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(srv.Close)

	resp := mcpPost(t, srv.URL+"/mcp/vision", "", mcpInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()

	// Kill the child out-of-band (simulating a crash).
	p.mcpStdio.kill(sid)

	resp = mcpPost(t, srv.URL+"/mcp/vision", sid, routeCallBody("image_analysis"))
	if resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dead child call = %d, want 502 or 404", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestMCPRoute_StdioBackend: an aggregated route can target a stdio backend —
// the sub-session is a child process keyed by (route session, server).
func TestMCPRoute_StdioBackend(t *testing.T) {
	servers := map[string]configdomain.MCPServer{
		"vision": stdioServerConfig(t),
		"exa":    {URL: "http://127.0.0.1:1/mcp", Auth: "none"}, // unreachable; stdio is target 1
	}
	routes := map[string]configdomain.MCPRoute{
		"vision-route": {Targets: []configdomain.MCPRouteTarget{
			{Server: "vision", Tools: map[string]string{"analyze": "image_analysis"}},
		}},
	}
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)

	resp := mcpPost(t, srv.URL+"/mcp/vision-route", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()

	resp = mcpPost(t, srv.URL+"/mcp/vision-route", sid, routeListBody)
	if body := mustRead(resp); !strings.Contains(body, `"name":"analyze"`) || strings.Contains(body, "image_analysis") {
		t.Fatalf("tools/list (canonical surface, backend name hidden) = %s", body)
	}

	resp = mcpPost(t, srv.URL+"/mcp/vision-route", sid, routeCallBody("analyze"))
	body := mustRead(resp)
	if !strings.Contains(body, "stdio:image_analysis") || !strings.Contains(body, "key:k-A") {
		t.Fatalf("route stdio call = %s", body)
	}

	// DELETE kills the sub-session child.
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/mcp/vision-route", nil)
	req.Header.Set("Mcp-Session-Id", sid)
	dresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if r := mcpPost(t, srv.URL+"/mcp/vision-route", sid, routeCallBody("analyze")); r.StatusCode != http.StatusNotFound {
		t.Fatalf("post-DELETE = %d, want 404", r.StatusCode)
	}
}

// TestMCPStdioEvictionKillsChild: session-table removal (TTL/LRU/DELETE)
// drives child reaping through the OnEvict wiring — the pinned child's
// registry entry dies with its session, route sub children with theirs.
func TestMCPStdioEvictionKillsChild(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeMCPKeys(t, "zhipu", "k-A")
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://127.0.0.1:1", Models: []string{"m"}},
		},
		MCP: map[string]configdomain.MCPServer{"vision": stdioServerConfig(t)},
	}
	p := newTestProxy(t, cfg)
	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(srv.Close)

	resp := mcpPost(t, srv.URL+"/mcp/vision", "", mcpInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	if _, ok := p.mcpStdio.get(sid); !ok {
		t.Fatal("child not registered after initialize")
	}
	// Session removal via the table (any cause) must reap the child.
	p.mcpSessions.Delete(sid)
	if _, ok := p.mcpStdio.get(sid); ok {
		t.Fatal("child survived session removal")
	}
}

// TestMCPGateway_StdioSessionBoundToServer: sessions are owned by their
// server — A's session id against /mcp/B 404s (never reaches B's child), and
// a cross-server DELETE must not kill A's child. Regression for the pinned
// stdio path skipping the ownership check the HTTP pinned path has.
func TestMCPGateway_StdioSessionBoundToServer(t *testing.T) {
	srv := newMCPTestProxy(t, "zhipu", []string{"k-A"}, map[string]configdomain.MCPServer{
		"vision-a": stdioServerConfig(t),
		"vision-b": stdioServerConfig(t),
	})
	resp := mcpPost(t, srv.URL+"/mcp/vision-a", "", mcpInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	if sid == "" {
		t.Fatal("no session minted")
	}
	if r := mcpPost(t, srv.URL+"/mcp/vision-b", sid, routeCallBody("image_analysis")); r.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-server call = %d, want 404", r.StatusCode)
	} else {
		r.Body.Close()
	}
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/mcp/vision-b", nil)
	req.Header.Set("Mcp-Session-Id", sid)
	dresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-server DELETE = %d, want 404", dresp.StatusCode)
	}
	// A's session and child survived the cross-server DELETE.
	if r := mcpPost(t, srv.URL+"/mcp/vision-a", sid, routeCallBody("image_analysis")); r.StatusCode != http.StatusOK {
		t.Fatalf("own session after cross-server DELETE = %d, want 200", r.StatusCode)
	} else {
		r.Body.Close()
	}
}

// startAppHelperConn spawns the raw helper child (registry-level tests).
func startAppHelperConn(t *testing.T) *mcpkg.StdioConn {
	t.Helper()
	conn, err := mcpkg.StartStdio(
		[]string{os.Args[0], "-test.run=TestHelperProcess"},
		[]string{"MCP_STDIO_APP_HELPER=1", "PATH=" + os.Getenv("PATH")},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// TestMCPStdioRegistry_PutOverwriteClosesOld: a concurrent ensure race puts
// two children under one key — the replaced conn must be Closed (reaped),
// not leaked. Regression for put overwriting without Close.
func TestMCPStdioRegistry_PutOverwriteClosesOld(t *testing.T) {
	reg := newMCPStdioRegistry()
	first := startAppHelperConn(t)
	second := startAppHelperConn(t)
	if err := reg.put("k", "vision", first); err != nil {
		t.Fatal(err)
	}
	if err := reg.put("k", "vision", second); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Call(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("overwritten conn still usable: %v", err)
	}
	got, ok := reg.get("k")
	if !ok || got != second {
		t.Fatal("registry did not keep the replacement conn")
	}
	resp, err := second.Call(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	if err != nil || !strings.Contains(string(resp), "fake-stdio-backend") {
		t.Fatalf("replacement conn broken: %v %s", err, resp)
	}
}

// TestMCPRoute_StdioEnsureConcurrentSingleChild: concurrent first calls race
// the lazy stdio sub-session build — exactly one child survives in the
// registry (the losers are reaped by put-overwrite Close).
func TestMCPRoute_StdioEnsureConcurrentSingleChild(t *testing.T) {
	servers := map[string]configdomain.MCPServer{"vision": stdioServerConfig(t)}
	routes := map[string]configdomain.MCPRoute{
		"vision-route": {Targets: []configdomain.MCPRouteTarget{
			{Server: "vision", Tools: map[string]string{"analyze": "image_analysis"}},
		}},
	}
	p, srv := newMCPRouteTestProxyP(t, []string{"k-A"}, servers, routes)
	resp := mcpPost(t, srv.URL+"/mcp/vision-route", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	if sid == "" {
		t.Fatal("no route session minted")
	}
	const n = 4
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Distinct JSON-RPC ids: concurrent calls share the child conn and
			// in-flight ids are per-conn unique.
			callBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"analyze","arguments":{"q":"x"}}}`, 100+i)
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp/vision-route", strings.NewReader(callBody))
			if err != nil {
				errs <- err.Error()
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Mcp-Session-Id", sid)
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err.Error()
				return
			}
			body := mustRead(r)
			if r.StatusCode != http.StatusOK || !strings.Contains(body, "stdio:image_analysis") {
				errs <- fmt.Sprintf("status=%d body=%s", r.StatusCode, body)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	p.mcpStdio.mu.Lock()
	count := 0
	for k := range p.mcpStdio.conns {
		if strings.HasPrefix(k, sid+"\x00") {
			count++
		}
	}
	p.mcpStdio.mu.Unlock()
	if count != 1 {
		t.Fatalf("stdio children for one route session = %d, want 1 (raced children leaked)", count)
	}
}

// r6_mcp_stdio_freeze_test.go pins the operator-freeze contract on the pinned
// stdio path (R6 F2): a transport:stdio session whose bound account is frozen
// by an operator — or vanishes from a later generation — must fail closed with
// 410 and take its child process with it. The child carries ${account.api_key}
// in its environment, so keeping it alive keeps the credential in use.

// TestR6StdioHelper doubles as the stdio child of the r6 tests: with
// MCP_STDIO_R6_HELPER=1 it serves newline-delimited JSON-RPC on stdin/stdout.
// tools/call reports its pid, call count and the account key it was spawned
// with, except for the tool "boom", which is answered with a JSON-RPC error.
func TestR6StdioHelper(t *testing.T) {
	if os.Getenv("MCP_STDIO_R6_HELPER") != "1" {
		t.Skip("not a helper subprocess")
	}
	os.Exit(r6StdioHelperMain())
}

func r6StdioHelperMain() int {
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	key := os.Getenv("CHILD_KEY")
	calls := 0
	for {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params *struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := dec.Decode(&req); err != nil {
			return 0 // stdin closed: the session is over
		}
		if len(req.ID) == 0 {
			continue // notification: never answered
		}
		msg := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch {
		case req.Method == "tools/call" && req.Params != nil && req.Params.Name == "boom":
			msg["error"] = map[string]any{"code": -32602, "message": "invalid params: boom"}
		case req.Method == "initialize":
			msg["result"] = map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "r6-stdio", "version": "1.0"},
			}
		case req.Method == "tools/call":
			calls++
			msg["result"] = map[string]any{"content": []map[string]string{{"type": "text",
				"text": fmt.Sprintf("r6-stdio key=%s pid=%d calls=%d", key, os.Getpid(), calls)}}}
		default:
			msg["result"] = map[string]any{}
		}
		if err := enc.Encode(msg); err != nil {
			return 1
		}
	}
}

// r6StdioServer builds a provider-backed transport:stdio server running this
// test binary as the child with the picked account's key in CHILD_KEY. Its
// on-disk twin for Reload is r6VisionYAML.
func r6StdioServer() configdomain.MCPServer {
	return configdomain.MCPServer{
		Transport: "stdio",
		Provider:  "zhipu",
		Command:   []string{os.Args[0], "-test.run=^TestR6StdioHelper$"},
		Env: map[string]string{
			"MCP_STDIO_R6_HELPER": "env:MCP_STDIO_R6_HELPER",
			"CHILD_KEY":           "${account.api_key}",
		},
	}
}

// r6ToolResult is what the helper child reports for one tools/call.
type r6ToolResult struct {
	Key   string
	PID   int
	Calls int
}

// r6ChildReport reads the helper child's report out of one tools/call response
// body. false for an error envelope or a plain-text terminal answer.
func r6ChildReport(t *testing.T, body string) (r6ToolResult, bool) {
	t.Helper()
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	var out r6ToolResult
	if err := json.Unmarshal([]byte(body), &rpc); err != nil || rpc.Error != nil || len(rpc.Result.Content) == 0 {
		return out, false
	}
	for _, field := range strings.Fields(rpc.Result.Content[0].Text) {
		k, v, _ := strings.Cut(field, "=")
		switch k {
		case "key":
			out.Key = v
		case "pid", "calls":
			n, err := strconv.Atoi(v)
			if err != nil {
				t.Fatalf("child report %q: %v", rpc.Result.Content[0].Text, err)
			}
			if k == "pid" {
				out.PID = n
			} else {
				out.Calls = n
			}
		}
	}
	if out.Key == "" || out.PID == 0 {
		t.Fatalf("child report lacks key/pid: %q", rpc.Result.Content[0].Text)
	}
	return out, true
}

// r6CallTools posts one tools/call on the pinned /mcp/vision session and
// returns the response status, the raw body and the child's report (zero
// value unless the call was served by a child).
func r6CallTools(t *testing.T, srv *httptest.Server, sid string) (int, string, r6ToolResult) {
	t.Helper()
	resp := mcpPost(t, srv.URL+"/mcp/vision", sid, routeCallBody("image_analysis"))
	body := mustRead(resp)
	out, _ := r6ChildReport(t, body)
	return resp.StatusCode, body, out
}

// r6Initialize establishes a pinned stdio session and returns its local id.
func r6Initialize(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	resp := mcpPost(t, srv.URL+"/mcp/vision", "", mcpInitBody)
	body := mustRead(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize = %d %q", resp.StatusCode, body)
	}
	sid := resp.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("no session minted for stdio server")
	}
	return sid
}

// r6ProcessAlive reports whether the pid still answers Signal(0) (Unix; a
// reaped child no longer does).
func r6ProcessAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// r6OpenSession initializes a pinned stdio session, drives one tools/call and
// returns the local session id with the child's report.
func r6OpenSession(t *testing.T, srv *httptest.Server, pidProbe bool) (string, r6ToolResult) {
	t.Helper()
	sid := r6Initialize(t, srv)
	status, body, first := r6CallTools(t, srv, sid)
	if status != http.StatusOK || first.Calls != 1 {
		t.Fatalf("first call = %d %q %+v, want the child's first answer", status, body, first)
	}
	r6RequireChildAlive(t, first.PID, pidProbe)
	return sid, first
}

// r6RequireSessionGone asserts the "no session" semantics on the old id and
// — where pids can be probed — that the child process was reaped.
func r6RequireSessionGone(t *testing.T, srv *httptest.Server, sid string, child r6ToolResult, pidProbe bool) {
	t.Helper()
	status, body, _ := r6CallTools(t, srv, sid)
	if status != http.StatusNotFound || !strings.Contains(body, "unknown or expired session") {
		t.Fatalf("call on the dropped session = %d %q, want 404 unknown or expired session", status, body)
	}
	r6RequireChildReaped(t, child.PID, "dropped session's child process to be reaped", pidProbe)
}

// r6OtherKey returns the pool key that is not the given one (the freeze
// harness installs exactly k-A and k-B).
func r6OtherKey(t *testing.T, key string) string {
	t.Helper()
	switch key {
	case "k-A":
		return "k-B"
	case "k-B":
		return "k-A"
	}
	t.Fatalf("unexpected bound credential %q", key)
	return ""
}

// TestMCPGateway_StdioFrozenSessionAccountFailsClosed410: a pinned stdio
// session bound to a later-frozen account is dropped with 410 naming the
// freeze and its child is killed — the credential in the child's environment
// stops being used; the client re-initializes onto the healthy sibling.
// Regression for the stdio path dispatching before the pinned HTTP freeze
// check.
func TestMCPGateway_StdioFrozenSessionAccountFailsClosed410(t *testing.T) {
	pidProbe := r6PidProbe()
	t.Setenv("MCP_STDIO_R6_HELPER", "1")
	p, srv := newFreezeTestProxy(t, map[string]configdomain.MCPServer{"vision": r6StdioServer()})
	sid, first := r6OpenSession(t, srv, pidProbe)
	other := r6OtherKey(t, first.Key)

	freezeAccountForKey(t, p, first.Key)
	status, body, _ := r6CallTools(t, srv, sid)
	if status != http.StatusGone || strings.TrimSpace(body) != mcpSessionAccountFrozenMsg {
		t.Fatalf("call after freezing the bound account = %d %q, want 410 %q", status, body, mcpSessionAccountFrozenMsg)
	}
	r6RequireSessionGone(t, srv, sid, first, pidProbe)

	// Recovery: the client re-initializes onto the schedulable sibling.
	resid := r6Initialize(t, srv)
	status, body, rebound := r6CallTools(t, srv, resid)
	if status != http.StatusOK || rebound.Key != other || rebound.PID == first.PID {
		t.Fatalf("re-initialize call = %d %q %+v, want a fresh child on the healthy account", status, body, rebound)
	}
}

// TestMCPGateway_StdioSiblingFreezeKeepsBinding: freezing a DIFFERENT pool
// account must not break the stdio session — only the session's own account
// does (the freeze check is a per-binding verdict, not a pool-wide one).
func TestMCPGateway_StdioSiblingFreezeKeepsBinding(t *testing.T) {
	t.Setenv("MCP_STDIO_R6_HELPER", "1")
	p, srv := newFreezeTestProxy(t, map[string]configdomain.MCPServer{"vision": r6StdioServer()})
	sid, first := r6OpenSession(t, srv, r6PidProbe())
	freezeAccountForKey(t, p, r6OtherKey(t, first.Key))
	status, body, kept := r6CallTools(t, srv, sid)
	if status != http.StatusOK || kept != (r6ToolResult{Key: first.Key, PID: first.PID, Calls: 2}) {
		t.Fatalf("call after freezing a sibling account = %d %q %+v, want the same child and key on its 2nd call", status, body, kept)
	}
}

// TestMCPGateway_StdioSessionAccountRemovedFailsClosed: after a reload drops
// the session's account from the pool, requests on the old stdio session fail
// closed (410) and the child is reaped — the same contract the HTTP pinned
// path already has for a removed account.
func TestMCPGateway_StdioSessionAccountRemovedFailsClosed(t *testing.T) {
	pidProbe := r6PidProbe()
	t.Setenv("MCP_STDIO_R6_HELPER", "1")
	silenceLog(t) // before the proxy is built: the reload's quota re-sync logs on a muted logger (see r6Logged)
	p, srv := newFreezeTestProxy(t, map[string]configdomain.MCPServer{"vision": r6StdioServer()})
	sid, first := r6OpenSession(t, srv, pidProbe)

	r6Reload(t, p, r6ConfigYAML(r6VisionYAML(), ""), r6OtherKey(t, first.Key))
	status, body, _ := r6CallTools(t, srv, sid)
	if status != http.StatusGone || strings.TrimSpace(body) != mcpSessionAccountGoneMsg {
		t.Fatalf("call after the account was removed = %d %q, want 410 %q", status, body, mcpSessionAccountGoneMsg)
	}
	r6RequireSessionGone(t, srv, sid, first, pidProbe)
}
