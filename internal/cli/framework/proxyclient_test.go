package framework

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/upstreamproxy"
)

// newOrigin is an upstream that answers 200 to everything.
func newOrigin(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newCountingProxy is a minimal forward proxy: it counts the requests relayed
// through it and forwards them to the origin directly.
func newCountingProxy(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	hits := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		out := r.Clone(r.Context())
		out.RequestURI = ""
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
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
	proxy, hits := newCountingProxy(t)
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
	proxy, hits := newCountingProxy(t)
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
