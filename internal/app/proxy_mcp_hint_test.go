package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	configdomain "model-proxy/internal/config"
)

// TestMCPUnschedulableHintNamesRegisteredCommands: the operator hint in the
// no-schedulable-account messages names commands the CLI registers. A hint
// that sends the operator to an unregistered command ("unknown command")
// explains nothing — status lives under serve.
func TestMCPUnschedulableHintNamesRegisteredCommands(t *testing.T) {
	msg := mcpNoSchedulableErr(configdomain.MCPServer{Provider: "zhipu"})
	if !strings.Contains(msg, "`model-proxy serve status`") || !strings.Contains(msg, "`model-proxy unfreeze`") {
		t.Fatalf("pinned-face hint = %q, want `model-proxy serve status` / `model-proxy unfreeze`", msg)
	}
	if strings.Contains(msg, "`model-proxy status`") {
		t.Fatalf("pinned-face hint names the unregistered `model-proxy status`: %q", msg)
	}
}

// TestMCPRoute_UnschedulableHintNamesRegisteredCommands: the route face's
// -32000 answer carries the same operator guidance as the pinned face's 503.
func TestMCPRoute_UnschedulableHintNamesRegisteredCommands(t *testing.T) {
	_, _, servers, routes := twoRouteBackends(t)
	routes["web-search"] = configdomain.MCPRoute{Targets: []configdomain.MCPRouteTarget{
		{Server: "zs", Tools: map[string]string{"web_search": "web_search_prime"}},
	}}
	p, srv := newMCPRouteTestProxyP(t, []string{"k-A", "k-B"}, servers, routes)
	for _, id := range poolVirtuals(t, p) {
		freezeMCPAccount(t, p, id)
	}

	resp := mcpPost(t, srv.URL+"/mcp/web-search", "", routeInitBody)
	sid := resp.Header.Get("Mcp-Session-Id")
	resp.Body.Close()
	resp = mcpPost(t, srv.URL+"/mcp/web-search", sid, routeCallBody("web_search"))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 carrying the JSON-RPC error", resp.StatusCode)
	}
	var rpc struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(mustRead(resp)), &rpc); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(rpc.Error.Message, "`model-proxy serve status`") {
		t.Fatalf("route hint = %q, want it to name `model-proxy serve status`", rpc.Error.Message)
	}
	if strings.Contains(rpc.Error.Message, "`model-proxy status`") {
		t.Fatalf("route hint names the unregistered `model-proxy status`: %q", rpc.Error.Message)
	}
}
