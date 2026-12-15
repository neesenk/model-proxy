package app

import (
	"crypto/tls"
	"io"
	configdomain "model-proxy/internal/config"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

// recordingHTTPProxy is a minimal forward proxy: it counts absolute-form
// requests (in total and per target host) and relays them to the origin with a
// direct transport.
type recordingHTTPProxy struct {
	server *httptest.Server
	hits   atomic.Int64

	mu     sync.Mutex
	byHost map[string]int64
}

func newRecordingHTTPProxy(t *testing.T) *recordingHTTPProxy {
	t.Helper()
	proxy := &recordingHTTPProxy{byHost: map[string]int64{}}
	proxy.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.hits.Add(1)
		if !r.URL.IsAbs() {
			http.Error(w, "proxy received origin-form request", http.StatusBadRequest)
			return
		}
		proxy.mu.Lock()
		proxy.byHost[r.URL.Host]++
		proxy.mu.Unlock()
		out := r.Clone(r.Context())
		out.RequestURI = ""
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for key, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(proxy.server.Close)
	return proxy
}

// hitsFor counts the requests the proxy relayed to the given origin.
func (proxy *recordingHTTPProxy) hitsFor(origin string) int64 {
	u, err := url.Parse(origin)
	if err != nil {
		return 0
	}
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return proxy.byHost[u.Host]
}

// proxiedProbeConfig builds two probe-able providers, each serving one model
// on its own origin: "proxied" leaves through proxyURL
// (providers.proxied.proxy_url), "plain" carries no proxy_url.
func proxiedProbeConfig(proxiedURL, plainURL, proxyURL string) *configdomain.Config {
	return &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"proxied": {OpenAIBaseURL: proxiedURL, Provider: testProviderID, Models: []string{"m-probe"}, ProxyURL: proxyURL},
			"plain":   {OpenAIBaseURL: plainURL, Provider: testProviderID, Models: []string{"m-probe"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
}

func proxyTestConfig(upstreamURL string) *configdomain.Config {
	return &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"proxied": {Provider: "static", OpenAIBaseURL: upstreamURL, Models: []string{"m"}},
			"plain":   {Provider: "static", OpenAIBaseURL: upstreamURL, Models: []string{"m"}},
		},
	}
}

func TestClientForPerProviderProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	proxy := newRecordingHTTPProxy(t)

	cfg := proxyTestConfig(upstream.URL)
	cfg.Providers["proxied"] = configdomain.Provider{
		Provider: "static", OpenAIBaseURL: upstream.URL, Models: []string{"m"},
		ProxyURL: proxy.server.URL,
	}
	p := newTestProxy(t, cfg)

	post := func(provider string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, upstream.URL+"/v1/chat/completions", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := p.clientFor(cfg, nil, provider).Do(req)
		if err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}

	if body := post("proxied"); body != "ok" {
		t.Fatalf("proxied request body = %q", body)
	}
	if proxy.hits.Load() != 1 {
		t.Fatalf("proxy hits after proxied provider = %d, want 1", proxy.hits.Load())
	}
	if body := post("plain"); body != "ok" {
		t.Fatalf("plain request body = %q", body)
	}
	if proxy.hits.Load() != 1 {
		t.Fatalf("proxy hits after unproxied provider = %d, want still 1", proxy.hits.Load())
	}
}

func TestClientForGlobalProxyAndOffOverride(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	proxy := newRecordingHTTPProxy(t)

	cfg := proxyTestConfig(upstream.URL)
	cfg.Proxy = proxy.server.URL
	cfg.Providers["plain"] = configdomain.Provider{
		Provider: "static", OpenAIBaseURL: upstream.URL, Models: []string{"m"},
		ProxyURL: "off",
	}
	p := newTestProxy(t, cfg)

	post := func(provider string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, upstream.URL+"/v1/chat/completions", nil)
		resp, err := p.clientFor(cfg, nil, provider).Do(req)
		if err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		resp.Body.Close()
	}

	post("proxied") // inherits the global proxy
	if proxy.hits.Load() != 1 {
		t.Fatalf("proxy hits after global-proxy provider = %d, want 1", proxy.hits.Load())
	}
	post("plain") // proxy_url: off forces direct
	if proxy.hits.Load() != 1 {
		t.Fatalf("proxy hits after off provider = %d, want still 1", proxy.hits.Load())
	}
}

// TestModelRefreshRuntimeClientHonorsProviderProxy pins the probe half of the
// daemon-side models refresh (POST /api/models/refresh) to
// providers.<name>.proxy_url. The admin port hands RefreshModels one client per
// provider; built on the process-global AutoTransport it ignored the provider's
// own proxy while the fetch leg of the same refresh and the CLI twin both honor
// it — a provider reachable only through its proxy_url had every probe leg fail
// and its list written unvalidated. The client must resolve like the forward
// path (clientFor): proxy_url → global chain.
func TestModelRefreshRuntimeClientHonorsProviderProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	proxy := newRecordingHTTPProxy(t)

	cfg := proxyTestConfig(upstream.URL)
	cfg.Providers["proxied"] = configdomain.Provider{
		Provider: "static", OpenAIBaseURL: upstream.URL, Models: []string{"m"},
		ProxyURL: proxy.server.URL,
	}
	p := newTestProxy(t, cfg)
	ports := p.adminPorts(func() string { return "" }, nil, nil)

	get := func(provider string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/v1/models", nil)
		resp, err := ports.ModelRefreshRuntime(provider).Client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		resp.Body.Close()
	}

	get("proxied")
	if proxy.hits.Load() != 1 {
		t.Fatalf("proxy hits after proxied provider = %d, want 1 (the refresh probe client ignored providers.proxied.proxy_url)", proxy.hits.Load())
	}
	get("plain") // no proxy_url: stays on the global chain (direct here)
	if proxy.hits.Load() != 1 {
		t.Fatalf("proxy hits after unproxied provider = %d, want still 1", proxy.hits.Load())
	}
}

func TestPooledTransportReuse(t *testing.T) {
	cfg := proxyTestConfig("http://127.0.0.1:1")
	cfg.Proxy = "http://proxy.example:8080"
	p := newTestProxy(t, cfg)

	first := p.clientFor(cfg, nil, "proxied").(*http.Client).Transport
	second := p.clientFor(cfg, nil, "plain").(*http.Client).Transport
	if first != second {
		t.Fatal("same effective proxy must share one pooled transport")
	}
	direct := p.clientFor(proxyTestConfig("http://127.0.0.1:1"), nil, "proxied").(*http.Client).Transport
	if direct == first {
		t.Fatal("different effective proxies must not share a transport")
	}
	for name, rt := range map[string]http.RoundTripper{
		"pooled":  first,
		"direct":  direct,
		"default": p.client.Transport,
	} {
		tr, ok := rt.(*http.Transport)
		if !ok {
			t.Fatalf("%s transport is %T, want *http.Transport", name, rt)
		}
		if tr.IdleConnTimeout != upstreamIdleConnTimeout || tr.TLSHandshakeTimeout != upstreamTLSHandshakeTimeout {
			t.Errorf("%s timeouts = idle:%v tls:%v, want idle:%v tls:%v", name, tr.IdleConnTimeout, tr.TLSHandshakeTimeout, upstreamIdleConnTimeout, upstreamTLSHandshakeTimeout)
		}
		if tr.ForceAttemptHTTP2 || tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() {
			t.Errorf("%s HTTP/2 not disabled: ForceAttemptHTTP2=%v Protocols=%v", name, tr.ForceAttemptHTTP2, tr.Protocols)
		}
	}
}

// TestNewUpstreamTransportNegotiatesHTTP1AgainstHTTP2Server pins the 2026-12-16
// 00:48 deploy. That build emptied TLSNextProto on a clone of
// http.DefaultTransport and still offered "h2" in ALPN: the stdlib's HTTP/2
// setup rewrites DefaultTransport's own TLSClientConfig to
// NextProtos ["h2","http/1.1"] the first time it is cloned (upstreamproxy's
// package-level transport does so at init), Clone hands that list to the
// copy, and the dial offers it verbatim. Both vendors then answered in HTTP/2
// frames to an HTTP/1.x reader — `malformed HTTP response "\x00\x00\x12\x04…"`
// — three chains burned every account and the circuits they opened refused
// three more requests. The list the construction decides on is the behavior;
// a test that overwrites it proves nothing (the first version of this test
// did, and passed against the broken build).
func TestNewUpstreamTransportNegotiatesHTTP1AgainstHTTP2Server(t *testing.T) {
	var seenProto atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenProto.Store(r.Proto)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	// The production trigger: http.DefaultTransport already carries the h2
	// ALPN list that a clone of it inherits.
	defaults := http.DefaultTransport.(*http.Transport)
	_ = defaults.Clone()
	if defaults.TLSClientConfig == nil || !slices.Contains(defaults.TLSClientConfig.NextProtos, "h2") {
		t.Fatalf("precondition lost: http.DefaultTransport TLSClientConfig = %+v, want an h2 ALPN offer for the clone to inherit", defaults.TLSClientConfig)
	}

	tr := newUpstreamTransport(nil)
	// Trust the test server's CA without touching the ALPN list the
	// construction decided on (no config stays a bare one; an inherited list
	// keeps its NextProtos).
	roots := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{RootCAs: roots}
	} else {
		tr.TLSClientConfig.RootCAs = roots
	}

	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err != nil {
		t.Fatalf("GET over the upstream transport against an HTTP/2-capable TLS server failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("status=%d body=%q, want 200 ok", resp.StatusCode, body)
	}
	if got, _ := seenProto.Load().(string); got != "HTTP/1.1" {
		t.Fatalf("negotiated protocol = %q, want HTTP/1.1", got)
	}
}
