package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/upstreamproxy"
)

func writeTokenFile(t *testing.T, tokens ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokens.txt")
	if err := os.WriteFile(path, []byte("# comment\n\n"+joinLines(tokens)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func joinLines(lines []string) string {
	out := ""
	for _, l := range lines {
		out += l + "\n"
	}
	return out
}

func TestAuthorizePicksSurfaceCredentialByPath(t *testing.T) {
	admin := writeTokenFile(t, "admin-tok")
	keys := writeTokenFile(t, "key-one", "key-two")
	SetDaemonAuthFiles(admin, keys)
	t.Cleanup(func() { SetDaemonAuthFiles("", "") })

	cases := []struct {
		path string
		want string
	}{
		{"/api/status", "Bearer admin-tok"},
		{"/api/requests/x", "Bearer admin-tok"},
		{"/metrics", "Bearer admin-tok"},
		{"/debug/route", "Bearer admin-tok"},
		{"/v1/messages", "Bearer key-one"},
		{"/v1/models", "Bearer key-one"},
		{"/mcp/web-search", "Bearer key-one"},
		{"/health", ""},
	}
	for _, tc := range cases {
		req, err := NewDaemonRequest(http.MethodGet, "http://127.0.0.1:1", tc.path, nil)
		if err != nil {
			t.Fatalf("NewDaemonRequest %s: %v", tc.path, err)
		}
		if got := req.Header.Get("Authorization"); got != tc.want {
			t.Errorf("path %s: Authorization = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestAuthorizeNeverOverridesCallerHeader(t *testing.T) {
	SetDaemonAuthFiles(writeTokenFile(t, "admin-tok"), writeTokenFile(t, "key"))
	t.Cleanup(func() { SetDaemonAuthFiles("", "") })

	req, _ := NewDaemonRequest(http.MethodGet, "http://127.0.0.1:1", "/api/status", nil)
	req.Header.Set("Authorization", "Bearer caller-own")
	DaemonAuthorize(req) // idempotent path: a second pass must not clobber it either
	if got := req.Header.Get("Authorization"); got != "Bearer caller-own" {
		t.Errorf("Authorization = %q, want the caller's own header", got)
	}

	xkey, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	xkey.Header.Set("x-api-key", "caller-key")
	DaemonAuthorize(xkey)
	if got := xkey.Header.Get("x-api-key"); got != "caller-key" {
		t.Errorf("x-api-key = %q, want the caller's own key", got)
	}
	if got := xkey.Header.Get("Authorization"); got != "" {
		t.Errorf("Authorization = %q, want empty when caller already supplied x-api-key", got)
	}
}

func TestAuthorizeUnconfiguredAttachesNothing(t *testing.T) {
	SetDaemonAuthFiles("", "")
	req, _ := NewDaemonRequest(http.MethodGet, "http://127.0.0.1:1", "/api/status", nil)
	if got := req.Header.Get("Authorization"); got != "" {
		t.Errorf("unconfigured auth attached %q, want none", got)
	}
}

func TestAuthorizeMissingFileAttachesNothing(t *testing.T) {
	// A configured-but-missing file is fail-closed on the serving side; the
	// CLI half must send nothing rather than a guessable placeholder.
	SetDaemonAuthFiles(filepath.Join(t.TempDir(), "missing-admin.txt"), filepath.Join(t.TempDir(), "missing-keys.txt"))
	t.Cleanup(func() { SetDaemonAuthFiles("", "") })
	for _, path := range []string{"/api/status", "/v1/messages"} {
		req, _ := NewDaemonRequest(http.MethodGet, "http://127.0.0.1:1", path, nil)
		if got := req.Header.Get("Authorization"); got != "" {
			t.Errorf("path %s with missing files attached %q, want none (daemon 401s)", path, got)
		}
	}
}

// TestDoAttachesCredentialEndToEnd: the shared DaemonDo path carries the admin
// token to a real server (the wiring LoadCmdConfig → SetDaemonAuthFiles → DaemonDo is
// what keeps `status`/`doctor --live`/… working on a non-loopback daemon).
func TestDoAttachesCredentialEndToEnd(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	SetDaemonAuthFiles(writeTokenFile(t, "admin-tok"), "")
	t.Cleanup(func() { SetDaemonAuthFiles("", "") })

	if _, status, err := DaemonDo(http.MethodGet, srv.URL, "/api/status"); err != nil || status != 200 {
		t.Fatalf("DaemonDo: status=%d err=%v", status, err)
	}
	if gotAuth != "Bearer admin-tok" {
		t.Errorf("daemon saw Authorization %q, want Bearer admin-tok", gotAuth)
	}
}

// TestRequestHelpersCarryCredential: the three manual-request helpers
// (DaemonPostJSON/NewDaemonGet/DaemonDoRaw) are the call-site migration surface for commands
// that need the raw response stream — each must carry the same path-keyed
// credential as DaemonDo/DaemonGet.
func TestRequestHelpersCarryCredential(t *testing.T) {
	var gotPinAuth, gotListAuth, gotDeleteAuth string
	var gotMethod string
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/pin":
			if r.Method == http.MethodDelete {
				gotDeleteAuth = r.Header.Get("Authorization")
				break
			}
			gotMethod = r.Method
			gotBody = r.Header.Get("content-type")
			gotPinAuth = r.Header.Get("Authorization")
		case "/api/pin/list":
			gotListAuth = r.Header.Get("Authorization")
		}
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	SetDaemonAuthFiles(writeTokenFile(t, "admin-tok"), "")
	t.Cleanup(func() { SetDaemonAuthFiles("", "") })

	resp, err := DaemonPostJSON(srv.URL, "/api/pin", []byte(`{"route":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotPinAuth != "Bearer admin-tok" || gotMethod != "POST" || gotBody != "application/json" {
		t.Errorf("DaemonPostJSON: auth=%q method=%q ct=%q", gotPinAuth, gotMethod, gotBody)
	}

	req, err := NewDaemonGet(srv.URL, "/api/pin/list")
	if err != nil {
		t.Fatal(err)
	}
	resp, _ = DaemonClient.Do(req)
	resp.Body.Close()
	if gotListAuth != "Bearer admin-tok" {
		t.Errorf("NewDaemonGet: auth = %q, want Bearer admin-tok", gotListAuth)
	}

	dreq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/pin?route=x", nil)
	dresp, err := DaemonDoRaw(dreq)
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if gotDeleteAuth != "Bearer admin-tok" {
		t.Errorf("DaemonDoRaw: auth = %q, want Bearer admin-tok", gotDeleteAuth)
	}
}

// newOrigin is an upstream that answers 200 to everything.
func newOrigin(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// get fetches origin through client and fails the test unless it answers 200.
func get(t *testing.T, client *http.Client, origin string) {
	t.Helper()
	resp, err := client.Get(origin)
	if err != nil {
		t.Fatalf("GET %s: %v", origin, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, want 200", origin, resp.StatusCode)
	}
}

// ProxyClient is the daemon's resolution order for a call that carries its
// own proxy override: the override when set, the global chain when empty, one
// pooled client per effective proxy.
func TestProxyClientResolvesOverrideChain(t *testing.T) {
	origin := newOrigin(t)
	proxy, hits := newRelayProxy(t)
	cfg := &configdomain.Config{}

	viaOverride := ProxyClient(cfg, proxy.URL)
	get(t, viaOverride, origin.URL)
	if hits.Load() != 1 {
		t.Fatalf("proxy relayed %d requests, want 1 (the override must carry the call)", hits.Load())
	}
	get(t, ProxyClient(cfg, ""), origin.URL)
	if hits.Load() != 1 {
		t.Fatalf("proxy relayed %d requests after an empty override, want still 1 (the global chain)", hits.Load())
	}
	if ProxyClient(cfg, proxy.URL) != viaOverride {
		t.Fatal("the same effective proxy must share one pooled client")
	}
	if ProxyClient(cfg, "") == viaOverride {
		t.Fatal("different effective proxies must not share a client")
	}
}

// An override the resolver rejects (load-time validation keeps it out of real
// configs) keeps the historical default — the automatic chain — instead of
// failing or silently going direct.
func TestProxyClientKeepsAutomaticChainOnUnresolvableOverride(t *testing.T) {
	origin := newOrigin(t)
	client := ProxyClient(&configdomain.Config{}, "http://") // parseable, no host
	if client.Transport != upstreamproxy.AutoTransport() {
		t.Fatalf("unresolvable override transport = %T, want the automatic chain", client.Transport)
	}
	get(t, client, origin.URL)
}

// ProviderClient is ProxyClient with the provider config's proxy_url; a nil
// config or provider means no override at all.
func TestProviderClientUsesTheProvidersProxyURL(t *testing.T) {
	origin := newOrigin(t)
	proxy, hits := newRelayProxy(t)
	cfg := &configdomain.Config{}

	get(t, ProviderClient(cfg, &configdomain.Provider{ProxyURL: proxy.URL}), origin.URL)
	if hits.Load() != 1 {
		t.Fatalf("proxy relayed %d requests, want 1 (providers.<name>.proxy_url must carry the call)", hits.Load())
	}
	get(t, ProviderClient(cfg, nil), origin.URL)
	get(t, ProviderClient(nil, nil), origin.URL)
	if hits.Load() != 1 {
		t.Fatalf("proxy relayed %d requests without a provider, want still 1", hits.Load())
	}
}
