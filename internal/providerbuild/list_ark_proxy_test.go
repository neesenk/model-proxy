package providerbuild

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"model-proxy/internal/upstreamproxy"
)

// refusingConnectProxy counts the HTTPS tunnels (CONNECT host:443) clients ask
// it for and refuses each one, so a request routed through it never leaves the
// process — the count says which proxy the caller picked.
func newRefusingConnectProxy(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	hits := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		hits.Add(1)
		http.Error(w, "no tunnel", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

// TestListArkAgentPlanModelIDs_HonorsProviderProxy pins the transport half of
// providers.<name>.proxy_url for the signed Ark model listing: with the
// provider's proxy_url set, the signed call's CONNECT must go to THAT proxy
// even though the global chain names another one; with proxy_url empty it
// follows the global chain like every call that carries no provider override.
func TestListArkAgentPlanModelIDs_HonorsProviderProxy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	providerProxy, providerHits := newRefusingConnectProxy(t)
	globalProxy, globalHits := newRefusingConnectProxy(t)
	upstreamproxy.SetDefaultProxy(globalProxy.URL)
	t.Cleanup(func() { upstreamproxy.SetDefaultProxy("") })

	list := func(proxyURL string) {
		t.Helper()
		// Bound AK/SK: no credential file is read.
		if _, err := ListArkAgentPlanModelIDs(context.Background(), "volcengine", "AK", "SK", proxyURL); err == nil {
			t.Fatal("refusing proxies: want an error, got a model list")
		}
	}

	list(providerProxy.URL)
	if providerHits.Load() != 1 || globalHits.Load() != 0 {
		t.Fatalf("CONNECT hits with providers.volcengine.proxy_url: provider proxy=%d global=%d, want 1/0",
			providerHits.Load(), globalHits.Load())
	}
	list("")
	if providerHits.Load() != 1 || globalHits.Load() != 1 {
		t.Fatalf("CONNECT hits without proxy_url: provider proxy=%d global=%d, want still 1 and 1",
			providerHits.Load(), globalHits.Load())
	}
}
