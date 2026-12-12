package app

import (
	"fmt"
	"io"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/protocol"
	"model-proxy/internal/routing"
	"model-proxy/internal/takeover"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- implicit_routes_test.go ----

// implicit_routes_test.go keeps the Proxy-level coverage of derived routes
// (end-to-end forwarding, /v1/models listing, takeover parity). The pure
// config→route-table unit tests live in internal/routing alongside
// DeriveRoutesFrom / RouteTable / BuildExpandedRoutes.

// TestDerivedRoute_ForwardsAliasedModel end-to-end: a model exposed under an
// alias is forwarded under its REAL upstream name.
func TestDerivedRoute_ForwardsAliasedModel(t *testing.T) {
	var gotModel string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotModel = protocol.ExtractModel(b)
		w.Header().Set("content-type", "application/json")
		fmt.Fprint(w, `{"id":"x","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
	}))
	defer up.Close()

	home := t.TempDir()
	setPoolHome(t, home)
	writePoolFile(t, "zhipu", "zhipu", "k")

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: up.URL, Models: []string{"k3"}, Priority: 1, Alias: map[string]string{"k3": "kimi-k3"}},
		},
	}
	p := newTestProxy(t, cfg)
	if _, ok := p.derivedRoutes["kimi-k3"]; !ok {
		t.Fatalf("expected derived route for kimi-k3, got derived=%v", p.derivedRoutes)
	}

	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()
	if code, _ := post(t, px.URL+"/v1/chat/completions", `{"model":"kimi-k3","messages":[{"role":"user","content":"hi"}]}`); code != 200 {
		t.Fatalf("kimi-k3 (derived route) status=%d want 200", code)
	}
	if gotModel != "k3" {
		t.Errorf("upstream received model=%q want real name k3", gotModel)
	}

	if st := string(p.scheduleStatus()); !strings.Contains(st, "kimi-k3") {
		t.Errorf("scheduleStatus should list derived route kimi-k3: %s", st)
	}
}

// TestTakeover_IncludesDerivedRoutes: a model exposed only via a derived route
// must appear in the opencode takeover config (parity with /v1/models).
func TestTakeover_IncludesDerivedRoutes(t *testing.T) {
	dir := t.TempDir()
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://x", Models: []string{"glm-4.6"}},
		},
	}
	file := filepath.Join(dir, "oc.json")
	os.WriteFile(file, []byte(`{}`), 0o644)
	routes := routing.RouteTable(cfg)
	if _, ok := routes["glm-4.6"]; !ok {
		t.Fatalf("route table should include glm-4.6: %v", routes)
	}
	cs, err := takeover.ListClients("opencode")
	if err != nil {
		t.Fatal(err)
	}
	cs[0].File = file
	if err := cs[0].Rewrite(cfg, nil, routes); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(file)
	if !strings.Contains(string(b), "glm-4.6") {
		t.Errorf("opencode config should include derived-route model glm-4.6:\n%s", b)
	}
}

// TestDerivedRoute_ListedInV1Models: derived models appear in GET /v1/models
// so clients can discover them.
func TestDerivedRoute_ListedInV1Models(t *testing.T) {
	home := t.TempDir()
	setPoolHome(t, home)
	writePoolFile(t, "zhipu", "zhipu", "k")

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: "http://x", Models: []string{"glm-5.2", "glm-4.6"}, Alias: map[string]string{"glm-5.2": "glm-main"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"glm-explicit": {{Provider: "zhipu", Model: "glm-5.2"}},
		},
	}
	p := newTestProxy(t, cfg)
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()
	resp, err := http.Get(px.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, id := range []string{"glm-main", "glm-4.6", "glm-explicit"} {
		if !strings.Contains(string(body), fmt.Sprintf("%q", id)) {
			t.Errorf("/v1/models should list %s: %s", id, body)
		}
	}
	if strings.Contains(string(body), `"glm-5.2"`) {
		t.Errorf("/v1/models should not list aliased-away glm-5.2: %s", body)
	}
}

// ---- resolve_proxy_test.go ----

// TestResolver_Expand: the unified provider resolver expands pooled parents
// into virtuals and passes non-pooled providers through unchanged.
func TestResolver_Expand(t *testing.T) {
	dir := t.TempDir()
	setPoolHome(t, dir)
	writePoolFile(t, "zhipu", "zhipu", "KEY-A", "KEY-B")
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:1",
		Providers: map[string]configdomain.Provider{
			"zhipu": {OpenAIBaseURL: "https://z", Provider: "zhipu"},
		},
	}
	p := newTestProxy(t, cfg)
	r := newResolver(p.poolIndex)

	// Expand: pooled parent → both virtuals, Model/Priority/Protocol preserved.
	got := r.Expand(configdomain.RouteTarget{Provider: "zhipu", Model: "glm", Priority: 2, Protocol: "openai"})
	if len(got) != 2 {
		t.Fatalf("Expand pooled = %d targets, want 2", len(got))
	}
	for i, rt := range got {
		if rt.Provider == "zhipu" {
			t.Errorf("Expand[%d] returned the parent name, not a virtual", i)
		}
		if rt.Model != "glm" || rt.Priority != 2 || rt.Protocol != "openai" {
			t.Errorf("Expand[%d] = %+v, want Model/Priority/Protocol preserved", i, rt)
		}
		if p.parentOf[rt.Provider] != "zhipu" {
			t.Errorf("Expand[%d] %q is not a zhipu virtual", i, rt.Provider)
		}
	}

	// Non-pooled provider: Expand passes through.
	p2 := newTestProxy(t, &configdomain.Config{
		Listen:    "127.0.0.1:1",
		Providers: map[string]configdomain.Provider{"single": {OpenAIBaseURL: "https://x", Provider: testProviderID}},
	})
	r2 := newResolver(p2.poolIndex)
	if e := r2.Expand(configdomain.RouteTarget{Provider: "single", Model: "m"}); len(e) != 1 || e[0].Provider != "single" {
		t.Errorf("Expand non-pooled = %+v, want [{single}]", e)
	}
}
