package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	obscounters "model-proxy/internal/observe/counters"
	"model-proxy/internal/provider"
)

// ---- aggregated route test harness ----

type routeHit struct {
	method  string
	tool    string // tools/call name as the backend saw it
	proto   string // MCP-Protocol-Version header
	session string
	auth    string
}

// fakeRouteBackend is a per-target MCP server double for route tests.
type fakeRouteBackend struct {
	mu         sync.Mutex
	sessionID  string        // "" = stateless backend
	protocol   string        // protocolVersion to negotiate
	tools      string        // JSON array fragment of tool specs
	callStatus int           // HTTP status for tools/call (default 200)
	callBizErr bool          // answer tools/call with a JSON-RPC error over 200
	down       bool          // refuse everything with 500
	callDelay  time.Duration // artificial latency for tools/call
	hits       []routeHit
	deletes    int
}

func (f *fakeRouteBackend) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if f.down {
		f.mu.Unlock()
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	deletes := f.deletes
	_ = deletes
	f.mu.Unlock()

	if r.Method == http.MethodDelete {
		f.mu.Lock()
		f.deletes++
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	body := readAll(r)
	method := parseRPCMethod(body)
	hit := routeHit{method: method, proto: r.Header.Get("MCP-Protocol-Version"), session: r.Header.Get("Mcp-Session-Id"), auth: r.Header.Get("Authorization")}
	if method == "tools/call" {
		var v struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		json.Unmarshal(body, &v)
		hit.tool = v.Params.Name
	}
	f.mu.Lock()
	f.hits = append(f.hits, hit)
	callStatus := f.callStatus
	callBizErr := f.callBizErr
	f.mu.Unlock()

	switch method {
	case "initialize":
		if f.sessionID != "" {
			w.Header().Set("Mcp-Session-Id", f.sessionID)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":%q,"capabilities":{"tools":{}},"serverInfo":{"name":"backend","version":"1"}}}`, f.protocol)
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":%s}}`, f.tools)
	case "tools/call":
		if f.callDelay > 0 {
			time.Sleep(f.callDelay)
		}
		if callStatus != 0 && callStatus != 200 {
			http.Error(w, "backend fault", callStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if callBizErr {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"search quota exhausted"}}`)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":%q}]}}`, "served:"+hit.tool)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeRouteBackend) lastCall() routeHit {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.hits) - 1; i >= 0; i-- {
		if f.hits[i].method == "tools/call" {
			return f.hits[i]
		}
	}
	return routeHit{}
}

func (f *fakeRouteBackend) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, h := range f.hits {
		if h.method == "tools/call" {
			n++
		}
	}
	return n
}

func (f *fakeRouteBackend) sawDelete() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deletes
}

// newMCPRouteTestProxyP builds a Proxy with one zhipu pool account plus the
// given mcp: servers and mcp_routes:, returning both the Proxy (for direct
// state injection) and the client-facing test server.
func newMCPRouteTestProxyP(t *testing.T, keys []string, servers map[string]configdomain.MCPServer, routes map[string]configdomain.MCPRoute) (*Proxy, *httptest.Server) {
	t.Helper()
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
	p := newTestProxy(t, cfg)
	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(srv.Close)
	return p, srv
}

// newMCPRouteTestProxy builds a Proxy with one zhipu pool account plus the
// given mcp: servers and mcp_routes:.
func newMCPRouteTestProxy(t *testing.T, keys []string, servers map[string]configdomain.MCPServer, routes map[string]configdomain.MCPRoute) *httptest.Server {
	t.Helper()
	_, srv := newMCPRouteTestProxyP(t, keys, servers, routes)
	return srv
}

const routeInitBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
const routeListBody = `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`

func routeCallBody(tool string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":{"q":"x"}}}`, tool)
}

// twoRouteBackends wires zhipu-backed (sessionful, 2024-11-05) and anonymous
// (stateless, 2025-03-26) backends with a shared canonical web_search tool.
func twoRouteBackends(t *testing.T) (zs, exa *fakeRouteBackend, servers map[string]configdomain.MCPServer, routes map[string]configdomain.MCPRoute) {
	zs = &fakeRouteBackend{sessionID: "zs-sid", protocol: "2024-11-05",
		tools: `[{"name":"web_search_prime","description":"zhipu search","inputSchema":{"type":"object"}}]`}
	exa = &fakeRouteBackend{protocol: "2025-03-26",
		tools: `[{"name":"web_search_exa","description":"exa search","inputSchema":{"type":"object","properties":{"q":{}}}}]`}
	zsSrv := httptest.NewServer(http.HandlerFunc(zs.serve))
	exaSrv := httptest.NewServer(http.HandlerFunc(exa.serve))
	t.Cleanup(zsSrv.Close)
	t.Cleanup(exaSrv.Close)
	servers = map[string]configdomain.MCPServer{
		"zs":  {Provider: "zhipu", URL: zsSrv.URL},
		"exa": {URL: exaSrv.URL, Auth: "none"},
	}
	routes = map[string]configdomain.MCPRoute{
		"web-search": {Targets: []configdomain.MCPRouteTarget{
			{Server: "zs", Tools: map[string]string{"web_search": "web_search_prime"}},
			{Server: "exa", Tools: map[string]string{"web_search": "web_search_exa"}},
		}},
	}
	return zs, exa, servers, routes
}

// TestMCPProbeRoute_AggregatesCanonicalTools: /api/mcp/test on a route name
// probes the enabled members and merges their tools through the gateway's own
// canonical merge — canonical names, first target's description, degraded
// members skipped (the same shape the live surface exposes).
func TestMCPProbeRoute_AggregatesCanonicalTools(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	p, _ := newMCPRouteTestProxyP(t, []string{"k-A"}, servers, routes)
	res, err := p.probeMCP(context.Background(), "web-search")
	if err != nil {
		t.Fatalf("probeMCP route: %v", err)
	}
	if !res.OK || !res.Route {
		t.Fatalf("route probe = %+v", res)
	}
	if res.ServerName != "web-search" || res.TargetsProbed != 2 || res.TargetsTotal != 2 {
		t.Fatalf("route identity = %+v", res)
	}
	// One canonical tool (both targets declare web_search); first target wins
	// the description.
	if len(res.Tools) != 1 || res.Tools[0] != "web_search" {
		t.Fatalf("canonical tools = %v", res.Tools)
	}
	if len(res.ToolDetails) != 1 || res.ToolDetails[0].Description != "zhipu search" {
		t.Fatalf("tool details = %+v", res.ToolDetails)
	}
	// Degradation: a down member is skipped, the probe still succeeds.
	zs.down = true
	res, err = p.probeMCP(context.Background(), "web-search")
	if err != nil {
		t.Fatalf("probeMCP degraded: %v", err)
	}
	if !res.OK || res.TargetsProbed != 1 || res.TargetsTotal != 2 {
		t.Fatalf("degraded probe = %+v", res)
	}
	if len(res.ToolDetails) != 1 || res.ToolDetails[0].Description != "exa search" {
		t.Fatalf("degraded tool details = %+v", res.ToolDetails)
	}
	_ = exa
}

// TestMCPProbeRoute_AllTargetsDown: a route whose members all fail reports
// OK=false with the first member error and the probed/total counters.
func TestMCPProbeRoute_AllTargetsDown(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	zs.down = true
	exa.down = true
	p, _ := newMCPRouteTestProxyP(t, []string{"k-A"}, servers, routes)
	res, err := p.probeMCP(context.Background(), "web-search")
	if err != nil {
		t.Fatalf("probeMCP: %v", err)
	}
	if res.OK || !res.Route || res.TargetsProbed != 0 || res.TargetsTotal != 2 || res.Error == "" {
		t.Fatalf("all-down probe = %+v", res)
	}
}

// TestMCPProbeRoute_DisabledRouteFailsClosed: a disabled route is not
// probeable — the probe returns the same disabled report as a disabled
// server instead of dialing the (still-configured) member upstreams,
// mirroring the live gateway's 404 for disabled routes.
func TestMCPProbeRoute_DisabledRouteFailsClosed(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	disabled := false
	offRoute := routes["web-search"]
	offRoute.Enabled = &disabled
	routes["web-search"] = offRoute
	p, _ := newMCPRouteTestProxyP(t, []string{"k-A"}, servers, routes)
	res, err := p.probeMCP(context.Background(), "web-search")
	if err != nil {
		t.Fatalf("probeMCP disabled route: %v", err)
	}
	if res.OK || !res.Route || res.Error == "" {
		t.Fatalf("disabled route probe = %+v, want OK=false Route=true with a disabled report", res)
	}
	if res.TargetsProbed != 0 || res.TargetsTotal != 0 {
		t.Fatalf("disabled route probe probed/total = %d/%d, want 0/0 (no upstream dials)", res.TargetsProbed, res.TargetsTotal)
	}
	if want := `mcp route "web-search" is disabled (enabled: false)`; res.Error != want {
		t.Fatalf("disabled route error = %q, want %q", res.Error, want)
	}
	// No member backend was contacted.
	if zs.calls() != 0 || exa.calls() != 0 {
		t.Fatalf("disabled route dialed backends: zs=%d exa=%d", zs.calls(), exa.calls())
	}
	// Sanity: a disabled SERVER keeps its own report (same contract).
	disabledSrv := false
	offServer := servers["zs"]
	offServer.Enabled = &disabledSrv
	servers["zs"] = offServer
	res, err = p.probeMCP(context.Background(), "zs")
	if err != nil {
		t.Fatalf("probeMCP disabled server: %v", err)
	}
	if res.OK || res.Error != `mcp server "zs" is disabled (enabled: false)` {
		t.Fatalf("disabled server probe = %+v", res)
	}
}

// TestMCPRoute_FullFlow: synthesized initialize → aggregated tools/list →
// routed+sticky tools/call with name rewrite and per-backend protocol →
// DELETE fan-out.
func TestMCPRoute_FullFlow(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)

	// initialize: proxy-synthesized, protocol echoed, session minted.
	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	if resp.StatusCode != 200 {
		t.Fatalf("initialize = %d", resp.StatusCode)
	}
	sid := resp.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("no route session minted")
	}
	initBody := mustRead(resp)
	if !strings.Contains(initBody, `"model-proxy route web-search"`) || !strings.Contains(initBody, `"protocolVersion":"2025-03-26"`) {
		t.Fatalf("initialize body = %s", initBody)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("initialize content-type = %q", ct)
	}

	// tools/list: canonical surface from the first target's schema.
	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeListBody)
	listBody := mustRead(resp)
	if !strings.Contains(listBody, `"name":"web_search"`) || !strings.Contains(listBody, `"zhipu search"`) {
		t.Fatalf("tools/list = %s", listBody)
	}
	if strings.Contains(listBody, "web_search_prime") || strings.Contains(listBody, "web_search_exa") {
		t.Fatalf("backend tool names leaked: %s", listBody)
	}
	// Both backends got lazily initialized + listed.
	if zs.lastCall().tool != "" || exa.lastCall().tool != "" {
		t.Fatal("no calls expected yet")
	}
	zs.mu.Lock()
	zsInits := 0
	for _, h := range zs.hits {
		if h.method == "initialize" {
			zsInits++
		}
	}
	zs.mu.Unlock()
	if zsInits != 1 {
		t.Fatalf("zs initialize count = %d", zsInits)
	}

	// tools/call: canonical → backend name rewrite, first target serves.
	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search"))
	callBody := mustRead(resp)
	if !strings.Contains(callBody, "served:web_search_prime") {
		t.Fatalf("call 1 = %s", callBody)
	}
	zsCall := zs.lastCall()
	if zsCall.tool != "web_search_prime" {
		t.Fatalf("backend saw tool %q", zsCall.tool)
	}
	if zsCall.proto != "2024-11-05" {
		t.Fatalf("backend protocol header = %q (want the negotiated 2024-11-05)", zsCall.proto)
	}
	if zsCall.session != "zs-sid" {
		t.Fatalf("backend session = %q", zsCall.session)
	}
	if zsCall.auth != "Bearer k-A" {
		t.Fatalf("backend auth = %q", zsCall.auth)
	}
	// Sticky: second call also goes to zs even though exa serves the tool too.
	mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search")).Body.Close()
	if zs.calls() != 2 || exa.calls() != 0 {
		t.Fatalf("stickiness broken: zs=%d exa=%d", zs.calls(), exa.calls())
	}

	// DELETE: both sub-sessions terminated, local session gone.
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/mcp/web-search", nil)
	req.Header.Set("Mcp-Session-Id", sid)
	dresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if dresp.StatusCode != 200 {
		t.Fatalf("DELETE = %d", dresp.StatusCode)
	}
	if zs.sawDelete() != 1 || exa.sawDelete() != 1 {
		t.Fatalf("sub DELETE fan-out: zs=%d exa=%d", zs.sawDelete(), exa.sawDelete())
	}
	if r := mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search")); r.StatusCode != http.StatusNotFound {
		t.Fatalf("post-DELETE session = %d, want 404", r.StatusCode)
	}
}

// TestMCPRoute_Failover: a 5xx on the first target moves the call to the next
// one and re-sticks the session; a JSON-RPC business error never fails over.
func TestMCPRoute_Failover(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	zs.callStatus = 500
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)

	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()

	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search"))
	callBody := mustRead(resp)
	if !strings.Contains(callBody, "served:web_search_exa") {
		t.Fatalf("failover call = %s", callBody)
	}
	if zs.calls() != 1 || exa.calls() != 1 {
		t.Fatalf("calls: zs=%d exa=%d", zs.calls(), exa.calls())
	}
	// Sticky moved: next call goes to exa FIRST (zs stays at 1 call).
	mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search")).Body.Close()
	if zs.calls() != 1 || exa.calls() != 2 {
		t.Fatalf("sticky after failover: zs=%d exa=%d", zs.calls(), exa.calls())
	}
}

// TestMCPRoute_BusinessErrorNoFailover: a 200 + JSON-RPC error is the
// backend's answer, not a transport failure — returned as-is, no failover.
func TestMCPRoute_BusinessErrorNoFailover(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	zs.callBizErr = true
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)

	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search"))
	callBody := mustRead(resp)
	if !strings.Contains(callBody, "search quota exhausted") {
		t.Fatalf("business error not passed through: %s", callBody)
	}
	if exa.calls() != 0 {
		t.Fatalf("business error triggered failover: exa=%d", exa.calls())
	}
}

// TestMCPRoute_VerbsOutsidePostGetDeleteAre405: the surface-level method
// allowlist (POST/GET/DELETE) runs before the route dispatch, exactly as on
// the pinned face. A PUT used to reach the route's protocol layer with an
// empty frame — 400 "session required" without a session, 200 -32601 with
// one — and was recorded as an MCP terminal.
func TestMCPRoute_VerbsOutsidePostGetDeleteAre405(t *testing.T) {
	_, _, servers, routes := twoRouteBackends(t)
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)

	// An established route session: before the allowlist moved ahead of the
	// dispatch, a PUT carrying it was answered 200 -32601 "method "" not
	// supported" instead of 405.
	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()

	for _, tc := range []struct {
		name, method, session string
	}{
		{"PUT without a session", http.MethodPut, ""},
		{"PUT with a session", http.MethodPut, sid},
		{"PATCH without a session", http.MethodPatch, ""},
	} {
		req, err := http.NewRequest(tc.method, srv.URL+"/mcp/web-search", nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.session != "" {
			req.Header.Set("Mcp-Session-Id", tc.session)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body := mustRead(res)
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: status = %d, want 405 (body %q)", tc.name, res.StatusCode, body)
		}
		if !strings.Contains(body, "method not allowed") {
			t.Errorf("%s: body = %q, want the surface's method-not-allowed line", tc.name, body)
		}
	}
}

// TestMCPRoute_DiscoverProbeSignalsLegacyEra: clients speaking the 2026-07-28
// revision (Claude Code 2.1.332 on the live gateway, 2026-11-26/27) open every
// connection with a sessionless `server/discover` probe. The proxy-owned
// session faces answer it like any other pre-session request — 400 with a
// plain JSON-RPC error — and that is exactly the era signal the spec
// defines: a dual-era client treats a 4xx whose body is not a recognized
// modern JSON-RPC error (UnsupportedProtocolVersionError,
// MissingRequiredClientCapabilityError, HeaderMismatch) as a legacy server and
// falls back to initialize. A 200, or a modern error code, would tell the
// client the server is modern and it would skip the handshake.
func TestMCPRoute_DiscoverProbeSignalsLegacyEra(t *testing.T) {
	_, _, servers, routes := twoRouteBackends(t)
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)

	const probe = `{"jsonrpc":"2.0","id":"server-discover-probe-1","method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"claude-code","version":"2.1.332"},"io.modelcontextprotocol/clientCapabilities":{}}}}`
	r := mcpPost(t, srv.URL+"/mcp/web-search", "", probe)
	body := mustRead(r)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("discover probe = %d, want 400 (the legacy-era signal); body %s", r.StatusCode, body)
	}
	var frame struct {
		ID    any `json:"id"`
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &frame); err != nil {
		t.Fatalf("discover probe answer does not parse: %v (%s)", err, body)
	}
	if frame.ID != "server-discover-probe-1" || frame.Error.Code != -32600 {
		t.Fatalf("discover probe answer = %s, want the plain -32600 session-required error echoing the probe id", body)
	}

	// The fallback the spec prescribes then completes: initialize mints the session.
	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	if sid == "" {
		t.Fatal("initialize after the probe minted no session")
	}
}

// TestMCPRoute_ToolsListDegradation: a down backend is skipped — the route
// still exposes the surviving target's canonical surface.
func TestMCPRoute_ToolsListDegradation(t *testing.T) {
	zs, _, servers, routes := twoRouteBackends(t)
	zs.down = true
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)

	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeListBody)
	listBody := mustRead(resp)
	if !strings.Contains(listBody, `"name":"web_search"`) || !strings.Contains(listBody, `"exa search"`) {
		t.Fatalf("degraded tools/list = %s", listBody)
	}
	// And calls still work through the surviving backend.
	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search"))
	if body := mustRead(resp); !strings.Contains(body, "served:web_search_exa") {
		t.Fatalf("degraded call = %s", body)
	}
}

// TestMCPRoute_RequestLogProjection: route exchanges land in the request log
// with kind="mcp"; a served tools/call names the chosen backend in provider.
func TestMCPRoute_RequestLogProjection(t *testing.T) {
	_, _, servers, routes := twoRouteBackends(t)
	t.Setenv("HOME", t.TempDir())
	writeMCPKeys(t, "zhipu", "k-A")
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://127.0.0.1:1", Models: []string{"m"}},
		},
		MCP:       servers,
		MCPRoutes: routes,
	}
	p := newTestProxy(t, cfg)
	logDir := t.TempDir()
	p.initRequestLog(configdomain.RequestLogConfig{Enabled: true, Dir: logDir})
	p.reqLogStarted = p.lifecycle.Run(func(<-chan struct{}) { p.reqLog.Run() })
	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(srv.Close)

	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	mcpPost(t, srv.URL+"/mcp/web-search", sid, routeListBody).Body.Close()
	mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search")).Body.Close()

	deadline := time.Now().Add(5 * time.Second)
	var content string
	for {
		entries, _ := os.ReadDir(logDir)
		var b strings.Builder
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".log") {
				data, _ := os.ReadFile(filepath.Join(logDir, e.Name()))
				b.Write(data)
			}
		}
		content = b.String()
		if strings.Count(content, `"kind":"mcp"`) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("route records never landed:\n%s", content)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, want := range []string{`"kind":"mcp"`, `"path":"/mcp/web-search"`, `"method":"initialize"`, `"method":"tools/list"`, `"method":"tools/call"`, `"provider":"zs"`} {
		if !strings.Contains(content, want) {
			t.Errorf("route log missing %s\n%s", want, content)
		}
	}
	// The tools/call record carries the CLIENT-FACING (canonical route) tool
	// name — not the backend-rewritten web_search_prime.
	if !strings.Contains(content, `"tool":"web_search"`) {
		t.Errorf("route log missing the canonical tool name\n%s", content)
	}
	if strings.Contains(content, `"tool":"web_search_prime"`) {
		t.Errorf("route log projected the backend-rewritten tool name\n%s", content)
	}
}

// TestMCPRoute_QuotaExhaustedSkipsBackend: a provider whose shared MCP-tool
// window is exhausted (zhipu TIME_LIMIT) is skipped pre-emptively — the call
// never reaches it and fails over to the next target.
func TestMCPRoute_QuotaExhaustedSkipsBackend(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	p, srv := newMCPRouteTestProxyP(t, []string{"k-A"}, servers, routes)
	// Inject an exhausted MCP-tool window for zhipu (generation 1).
	p.runtimeState.SetQuota("zhipu", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan,
		Windows: []provider.QuotaWindow{
			{Label: "Daily time", Kind: "time", DetailLabel: "By MCP tool", RemainingPct: 0},
		},
	}, 1)

	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search"))
	body := mustRead(resp)
	if !strings.Contains(body, "served:web_search_exa") {
		t.Fatalf("quota-exhausted call = %s", body)
	}
	if zs.calls() != 0 {
		t.Fatalf("exhausted backend received a call: zs=%d", zs.calls())
	}
	if exa.calls() != 1 {
		t.Fatalf("fallback not used: exa=%d", exa.calls())
	}
}

// TestMCPRoute_AllCandidatesQuotaExhausted: when every backend declaring a
// tool is quota-skipped, the answer must say quota-exhausted (-32000), not
// misreport -32602 "unknown tool". An undeclared tool still gets -32602.
func TestMCPRoute_AllCandidatesQuotaExhausted(t *testing.T) {
	zs, _, servers, _ := twoRouteBackends(t)
	// Single-target route: the zhipu backend alone declares web_search.
	routes := map[string]configdomain.MCPRoute{
		"web-search": {Targets: []configdomain.MCPRouteTarget{
			{Server: "zs", Tools: map[string]string{"web_search": "web_search_prime"}},
		}},
	}
	p, srv := newMCPRouteTestProxyP(t, []string{"k-A"}, servers, routes)
	p.runtimeState.SetQuota("zhipu", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan,
		Windows: []provider.QuotaWindow{
			{Label: "Daily time", Kind: "time", DetailLabel: "By MCP tool", RemainingPct: 0},
		},
	}, 1)

	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()

	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search"))
	body := mustRead(resp)
	if !strings.Contains(body, "quota-exhausted") || strings.Contains(body, "unknown tool") {
		t.Fatalf("quota-exhausted call misreported: %s", body)
	}
	if zs.calls() != 0 {
		t.Fatalf("exhausted backend received a call: %d", zs.calls())
	}

	// A tool nobody declares is still unknown (-32602).
	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("nope"))
	body = mustRead(resp)
	if !strings.Contains(body, `-32602`) || !strings.Contains(body, "unknown tool") {
		t.Fatalf("undeclared tool = %s, want -32602 unknown tool", body)
	}
}

// TestMCPRoute_ToolsCallStatsCreditBackend: a successful routed tools/call
// increments the route's own stats entry and ALSO credits the chosen backend
// server, so the in-memory MCP stats reflect both the exposed name and the
// real target.
func TestMCPRoute_ToolsCallStatsCreditBackend(t *testing.T) {
	zs, _, servers, routes := twoRouteBackends(t)
	zs.callDelay = 10 * time.Millisecond
	p, srv := newMCPRouteTestProxyP(t, []string{"k-A"}, servers, routes)

	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	mcpPost(t, srv.URL+"/mcp/web-search", sid, routeListBody).Body.Close()

	// The handler records stats AFTER the client has received the response
	// (mcpLog runs post-stream: latency accounting spans the streamed body),
	// so counter increments are asynchronously observable — an immediate
	// Snapshot races the handler goroutine and flakes on slow/loaded runners
	// (observed on the 2-core CI box under -race). Await the counters with a
	// bounded poll instead of asserting a timing that does not exist.
	//
	// The settle predicate must gate on the LAST writes the assertions below
	// read, evaluated within one Snapshot: mcpLog records the exposed route
	// name first and the chosen backend second (Record(name) before
	// Record(account), and within one Record the calls increment lands before
	// the latency sum). A snapshot that only sees the route-name increment
	// can still catch the backend entry mid-write — its calls (or latency)
	// not yet landed. Requiring both entries' final fields in the SAME
	// snapshot settles the whole exchange (sequentially-consistent atomics:
	// the returned values are exactly the reads the predicate gated on).
	awaitRouteStats := func(settled func(snap map[string]obscounters.MCPStatSnapshot) bool) map[string]obscounters.MCPStatSnapshot {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			snap := p.mcpStats.Snapshot()
			if settled(snap) {
				return snap
			}
			if time.Now().After(deadline) {
				t.Fatalf("post-response stats write did not land: %+v", snap)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	// initialize + tools/list settle the route-name record only (those
	// exchanges log no backend account — mcpLog is called with account "").
	before := awaitRouteStats(func(snap map[string]obscounters.MCPStatSnapshot) bool {
		return snap["web-search"].Calls >= 2
	})
	mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search")).Body.Close()
	// The tools/call credits route name AND backend: wait for the backend's
	// calls AND latency (callDelay guarantees a non-zero latency) so the
	// backend entry is fully written, not just created.
	after := awaitRouteStats(func(snap map[string]obscounters.MCPStatSnapshot) bool {
		zs := snap["zs"]
		return snap["web-search"].Calls >= before["web-search"].Calls+1 &&
			zs.Calls >= 1 && zs.AvgLatencyMs > 0
	})

	routeBefore := before["web-search"]
	routeAfter := after["web-search"]
	if routeAfter.Calls != routeBefore.Calls+1 {
		t.Fatalf("route calls %d -> %d, want +1", routeBefore.Calls, routeAfter.Calls)
	}
	if routeAfter.Errors != routeBefore.Errors {
		t.Fatalf("route errors changed: %d -> %d", routeBefore.Errors, routeAfter.Errors)
	}

	zsStat := after["zs"]
	if zsStat.Calls != 1 {
		t.Fatalf("backend 'zs' calls = %d, want 1", zsStat.Calls)
	}
	if zsStat.Errors != 0 {
		t.Fatalf("backend 'zs' errors = %d, want 0", zsStat.Errors)
	}
	if zsStat.AvgLatencyMs == 0 {
		t.Fatalf("backend 'zs' avg_latency_ms unset")
	}

	if after["exa"].Calls != 0 {
		t.Fatalf("unused backend 'exa' calls = %d, want 0", after["exa"].Calls)
	}
}

// TestMCPRoute_DeleteRejectsForeignSession: a route's DELETE ends only the
// route's own session. Sessions are bound to the /mcp/ name that minted them
// — the pinned HTTP and stdio faces answer another name's id with 404 — but
// the route face deleted whatever id it was handed: a pinned server's session
// id sent to DELETE /mcp/<route> dropped that server's session and killed its
// stdio child, and another route's id terminated that route's sub-sessions.
// A foreign id is 404 and terminates nothing; an unknown id stays the
// idempotent 200.
func TestMCPRoute_DeleteRejectsForeignSession(t *testing.T) {
	target := configdomain.MCPRouteTarget{Server: "vision", Tools: map[string]string{"analyze": "image_analysis"}}
	p, srv := newMCPRouteTestProxyP(t, []string{"k-A"},
		map[string]configdomain.MCPServer{"vision": stdioServerConfig(t)},
		map[string]configdomain.MCPRoute{
			"web":   {Targets: []configdomain.MCPRouteTarget{target}},
			"web-b": {Targets: []configdomain.MCPRouteTarget{target}},
		})

	// A pinned server's session with its child...
	resp := mcpPost(t, srv.URL+"/mcp/vision", "", mcpInitBody)
	pinnedSID := resp.Header.Get("Mcp-Session-Id")
	mustRead(resp)
	if pinnedSID == "" {
		t.Fatal("no pinned session minted")
	}
	if _, ok := p.mcpStdio.get(pinnedSID); !ok {
		t.Fatal("pinned child not registered")
	}
	// ...and another route's session with a live sub-session child.
	resp = mcpPost(t, srv.URL+"/mcp/web-b", "", routeInitBody)
	otherSID := resp.Header.Get("Mcp-Session-Id")
	mustRead(resp)
	if otherSID == "" {
		t.Fatal("no route session minted")
	}
	if r := mcpPost(t, srv.URL+"/mcp/web-b", otherSID, routeCallBody("analyze")); r.StatusCode != http.StatusOK {
		t.Fatalf("route call = %d", r.StatusCode)
	} else {
		mustRead(r)
	}
	if _, ok := p.mcpStdio.get(mcpRouteStdioKey(otherSID, "vision")); !ok {
		t.Fatal("route sub-session child not registered")
	}

	for _, sid := range []string{pinnedSID, otherSID} {
		req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/mcp/web", nil)
		req.Header.Set("Mcp-Session-Id", sid)
		dresp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		dresp.Body.Close()
		if dresp.StatusCode != http.StatusNotFound {
			t.Fatalf("DELETE /mcp/web carrying a foreign session = %d, want 404", dresp.StatusCode)
		}
	}
	// Neither session was terminated: both children still serve.
	if _, ok := p.mcpStdio.get(pinnedSID); !ok {
		t.Fatal("the route's DELETE killed a pinned server's child")
	}
	if r := mcpPost(t, srv.URL+"/mcp/vision", pinnedSID, routeCallBody("image_analysis")); r.StatusCode != http.StatusOK {
		t.Fatalf("pinned session after the foreign DELETE = %d, want 200", r.StatusCode)
	} else {
		mustRead(r)
	}
	if _, ok := p.mcpStdio.get(mcpRouteStdioKey(otherSID, "vision")); !ok {
		t.Fatal("the route's DELETE killed another route's sub-session child")
	}
	if r := mcpPost(t, srv.URL+"/mcp/web-b", otherSID, routeCallBody("analyze")); r.StatusCode != http.StatusOK {
		t.Fatalf("other route's session after the foreign DELETE = %d, want 200", r.StatusCode)
	} else {
		mustRead(r)
	}

	// An unknown id is not a foreign session: DELETE stays idempotent.
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/mcp/web", nil)
	req.Header.Set("Mcp-Session-Id", "not-a-session")
	dresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE with an unknown session = %d, want the idempotent 200", dresp.StatusCode)
	}

	// The other half of "only its own": the route's OWN session still ends —
	// 200, its sub-session child reaped, the id no longer served. Without this
	// half the ownership check is one-sided: answering 404 for every known id
	// passes everything above.
	resp = mcpPost(t, srv.URL+"/mcp/web", "", routeInitBody)
	ownSID := resp.Header.Get("Mcp-Session-Id")
	mustRead(resp)
	if ownSID == "" {
		t.Fatal("no session minted on the route under test")
	}
	if r := mcpPost(t, srv.URL+"/mcp/web", ownSID, routeCallBody("analyze")); r.StatusCode != http.StatusOK {
		t.Fatalf("own route call = %d", r.StatusCode)
	} else {
		mustRead(r)
	}
	if _, ok := p.mcpStdio.get(mcpRouteStdioKey(ownSID, "vision")); !ok {
		t.Fatal("own route sub-session child not registered")
	}
	req, _ = http.NewRequest(http.MethodDelete, srv.URL+"/mcp/web", nil)
	req.Header.Set("Mcp-Session-Id", ownSID)
	dresp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE of the route's own session = %d, want 200", dresp.StatusCode)
	}
	if _, ok := p.mcpSessions.Get(ownSID); ok {
		t.Fatal("the route's own session survived its DELETE")
	}
	if _, ok := p.mcpStdio.get(mcpRouteStdioKey(ownSID, "vision")); ok {
		t.Fatal("the route's own sub-session child survived its DELETE")
	}
	if r := mcpPost(t, srv.URL+"/mcp/web", ownSID, routeCallBody("analyze")); r.StatusCode != http.StatusNotFound {
		t.Fatalf("a call on the deleted session = %d, want 404 re-initialize", r.StatusCode)
	} else {
		mustRead(r)
	}
	// Ending its own session spares the same neighbours the foreign ids had to
	// spare.
	if _, ok := p.mcpStdio.get(pinnedSID); !ok {
		t.Fatal("the route's own DELETE killed a pinned server's child")
	}
	if _, ok := p.mcpStdio.get(mcpRouteStdioKey(otherSID, "vision")); !ok {
		t.Fatal("the route's own DELETE killed another route's sub-session child")
	}
}

// r6_mcp_route_tools_cache_test.go pins the gateway wiring of the route
// tools/list cache (R6 B21): a tools/list answered from the session cache
// costs no backend I/O — for a complete aggregation (cached for the session's
// lifetime) as much as for a degraded one inside its refresh window. The
// time-based refresh itself is pinned where the clock is injectable
// (internal/mcp, RouteToolsLoad).

// r6HitsByMethod summarizes a fake backend's hits by JSON-RPC method.
func r6HitsByMethod(b *fakeRouteBackend) map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]int{}
	for _, h := range b.hits {
		out[h.method]++
	}
	return out
}

// r6OneHandshake is the footprint of one lazily built, listed sub-session:
// initialize + the initialized notification + tools/list.
var r6OneHandshake = map[string]int{"initialize": 1, "notifications/initialized": 1, "tools/list": 1}

// r6OpenRoute initializes a route session and returns its id.
func r6OpenRoute(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	if sid == "" {
		t.Fatal("no route session minted")
	}
	return sid
}

// r6RequireHits fails unless the named backends saw exactly want.
func r6RequireHits(t *testing.T, when string, want map[string]int, backends map[string]*fakeRouteBackend) {
	t.Helper()
	for name, b := range backends {
		if got := r6HitsByMethod(b); !reflect.DeepEqual(got, want) {
			t.Fatalf("backend %s hits %s = %v, want %v", name, when, got, want)
		}
	}
}

// TestR6MCPRoute_CompleteToolsListServedFromCache: once both backends
// contributed, every later tools/list of the session is the cached answer —
// byte-identical, with the backend call count of the first aggregation
// unchanged.
func TestR6MCPRoute_CompleteToolsListServedFromCache(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)
	sid := r6OpenRoute(t, srv)
	backends := map[string]*fakeRouteBackend{"zs": zs, "exa": exa}

	resp := mcpPost(t, srv.URL+"/mcp/web-search", sid, routeListBody)
	first := mustRead(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(first, `"name":"web_search"`) || !strings.Contains(first, "zhipu search") {
		t.Fatalf("first tools/list = %d %s, want the aggregated surface", resp.StatusCode, first)
	}
	r6RequireHits(t, "after the first tools/list", r6OneHandshake, backends)

	for i := 0; i < 3; i++ {
		resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeListBody)
		if body := mustRead(resp); resp.StatusCode != http.StatusOK || body != first {
			t.Fatalf("tools/list %d = %d %s, want the cached first answer %s", i+2, resp.StatusCode, body, first)
		}
	}
	r6RequireHits(t, "after 4 tools/lists (no per-call I/O on a complete cache)", r6OneHandshake, backends)
}

// TestR6MCPRoute_DegradedToolsListServedFromCache: a tools/list that lost a
// down backend is still served from the session cache inside its refresh
// window — repeated lists neither retry the down backend nor re-list the
// healthy one.
func TestR6MCPRoute_DegradedToolsListServedFromCache(t *testing.T) {
	zs, exa, servers, routes := twoRouteBackends(t)
	zs.down = true
	srv := newMCPRouteTestProxy(t, []string{"k-A"}, servers, routes)
	sid := r6OpenRoute(t, srv)

	resp := mcpPost(t, srv.URL+"/mcp/web-search", sid, routeListBody)
	first := mustRead(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(first, `"name":"web_search"`) || !strings.Contains(first, "exa search") || strings.Contains(first, "zhipu search") {
		t.Fatalf("degraded tools/list = %d %s, want the surviving backend's surface", resp.StatusCode, first)
	}
	// The fake records no hit while it is down (it answers 500 before the
	// hit log); once it recovers, any retry would show up here.
	r6RequireHits(t, "after the degraded tools/list", map[string]int{}, map[string]*fakeRouteBackend{"zs (down)": zs})
	r6RequireHits(t, "after the degraded tools/list", r6OneHandshake, map[string]*fakeRouteBackend{"exa": exa})

	// The backend recovers — inside the window the cache still answers, so
	// the recovered backend is not retried yet.
	zs.down = false
	for i := 0; i < 2; i++ {
		resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeListBody)
		if body := mustRead(resp); resp.StatusCode != http.StatusOK || body != first {
			t.Fatalf("tools/list %d = %d %s, want the cached degraded answer inside the refresh window", i+2, resp.StatusCode, body)
		}
	}
	r6RequireHits(t, "inside the refresh window", map[string]int{}, map[string]*fakeRouteBackend{"zs (recovered)": zs})
	r6RequireHits(t, "inside the refresh window", r6OneHandshake, map[string]*fakeRouteBackend{"exa": exa})
}

// TestR6MCPRoute_ToolsListOfDepartedCallerNotCached: a tools/list whose
// client disconnects while its aggregation is in flight ends with every
// backend "failing" only because nobody waited for the answer. That result is
// not cached: the next tools/list aggregates for real instead of being served
// a surface with backends missing for a refresh window.
func TestR6MCPRoute_ToolsListOfDepartedCallerNotCached(t *testing.T) {
	zs, _, servers, routes := twoRouteBackends(t)
	// The first backend parks its initialize until the test lets it go, so
	// the aggregation is deterministically in flight when the client leaves.
	arrived := make(chan struct{})
	release := make(chan struct{})
	var announce, releaseOnce sync.Once
	gated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readAll(r)
		if parseRPCMethod(body) == "initialize" {
			announce.Do(func() { close(arrived) })
			<-release
		}
		r.Body = io.NopCloser(bytes.NewReader(body)) // the backend reads the frame itself
		zs.serve(w, r)
	}))
	t.Cleanup(gated.Close) // cleanups run LIFO: the gate opens before the server waits for its handlers
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	servers["zs"] = configdomain.MCPServer{Provider: "zhipu", URL: gated.URL}
	p, srv := r6Logged(t, []string{"k-A"}, servers, routes, nil)
	url := srv.URL + "/mcp/web-search"
	status, body, sid := r6Send(t, url, http.MethodPost, "", routeInitBody)
	if status != http.StatusOK || sid == "" {
		t.Fatalf("initialize = %d %q", status, body)
	}

	// The departing client's request is served in-process: its cancellation
	// is then an explicit step instead of a transport race.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/mcp/web-search", strings.NewReader(routeListBody)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Session-Id", sid)
	served := make(chan struct{})
	go func() {
		p.Handler(httptest.NewRecorder(), req)
		close(served)
	}()
	<-arrived // the aggregation is parked in the backend's initialize
	cancel()  // the client disconnects: the proxy gives up on every backend
	<-served
	releaseOnce.Do(func() { close(release) })

	if status, body, _ := r6Send(t, url, http.MethodPost, sid, routeListBody); status != http.StatusOK || !strings.Contains(body, "zhipu search") || strings.Contains(body, "exa search") {
		t.Fatalf("tools/list after the departed caller = %d %s, want a fresh aggregation with every backend", status, body)
	}
}
