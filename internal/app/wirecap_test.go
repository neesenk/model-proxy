package app

// wirecap_test.go — application integration for wire capability probing:
// probe execution against mock upstreams, end-to-end protocol selection
// through proxy.Handler, runtime 404 correction, and persistence round-trips.
// Pure verdict, policy, and Store behavior belongs to internal/runtime/wirecap.
// Probing is synchronous in tests (probeAllWireCaps called directly —
// production dispatches it asynchronously via startWireCapProbe, which
// newProxyWithStatePath leaves disabled).

import (
	"context"
	"io"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/providerbuild"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"model-proxy/internal/probe"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// ---------------------------------------------------------------------------
// probe execution
// ---------------------------------------------------------------------------

// TestWireCap_ProbeProviders: eligible providers are probed (chat + responses
// legs on the openai base, model from provider.Models[0]); codex
// (ProtocolHint-covered) is skipped; a fresh verdict is not re-probed.
// Anthropic is NOT probed — it's config-declared via anthropic_base_url.
func TestWireCap_ProbeProviders(t *testing.T) {
	type hit struct{ path, body, auth string }
	var hits []hit
	var hitsMu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hitsMu.Lock()
		hits = append(hits, hit{r.URL.Path, string(b), r.Header.Get("Authorization")})
		hitsMu.Unlock()
		if r.URL.Path == "/responses" {
			w.Header().Set("content-type", "application/json")
			w.Write([]byte(`{"id":"r1","status":"completed","output":[]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound) // /chat/completions does not exist
	}))
	defer up.Close()
	var codexHits int
	codexUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		codexHits++
		w.Write([]byte(`{}`))
	}))
	defer codexUp.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p":   {OpenAIBaseURL: up.URL, Provider: testProviderID, Models: []string{"m-probe"}},
			"cdx": {OpenAIBaseURL: codexUp.URL, Provider: "codex"},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}
	p.providers["cdx"] = &testProv{key: "k"}

	p.probeAllWireCaps(context.Background())

	caps, ok := p.wireVerdict("p")
	if !ok {
		t.Fatal("provider p not probed")
	}
	if caps.Responses != triYes || caps.Chat != triNo {
		t.Errorf("verdict = responses:%s chat:%s, want yes/no", caps.Responses, caps.Chat)
	}
	if caps.BaseURL != up.URL {
		t.Errorf("verdict base_url = %q", caps.BaseURL)
	}
	// Both legs probed with provider.Models[0].
	hitsMu.Lock()
	if len(hits) != 2 {
		hitsMu.Unlock()
		t.Fatalf("upstream hits = %d, want 2: %+v", len(hits), hits)
	}
	hitsMu.Unlock()
	for _, h := range hits {
		if !strings.Contains(h.body, `"m-probe"`) {
			t.Errorf("probe body missing model m-probe: %s", h.body)
		}
		if h.path != "/responses" && h.path != "/chat/completions" {
			t.Errorf("unexpected probe path %q", h.path)
		}
		// Probe requests must carry the provider's credentials (testing.md
		// "认证/header" for the app-layer probe pass): losing the AuthHeaders
		// wiring would only surface as real-upstream 401s.
		if h.auth != "Bearer k" {
			t.Errorf("probe leg %s carried Authorization %q, want Bearer k (provider credential not applied)", h.path, h.auth)
		}
	}
	// codex skipped (hint-covered).
	if codexHits != 0 {
		t.Errorf("codex provider probed (%d hits), want 0", codexHits)
	}
	if _, ok := p.wireVerdict("cdx"); ok {
		t.Error("codex must not get a wire verdict")
	}

	// Fresh verdict → second pass is a no-op.
	p.probeAllWireCaps(context.Background())
	hitsMu.Lock()
	defer hitsMu.Unlock()
	if len(hits) != 2 {
		t.Errorf("re-probe hit upstream %d times, want 2 total (fresh verdict skipped)", len(hits))
	}
}

// TestWireCap_ProbeProvidersHonorsProviderProxy pins the boot/reload provider
// probe pass to providers.<name>.proxy_url: a provider's legs must leave through
// its own proxy resolution (transportFor, like its forwarded traffic). The pass
// shared one AutoTransport client, so a provider reachable only through its
// proxy_url failed both legs on every pass and never concluded.
func TestWireCap_ProbeProvidersHonorsProviderProxy(t *testing.T) {
	newOrigin := func() *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	proxiedUp, plainUp := newOrigin(), newOrigin()
	proxy := newRecordingHTTPProxy(t)

	p := newTestProxy(t, proxiedProbeConfig(proxiedUp.URL, plainUp.URL, proxy.server.URL))
	p.providers["proxied"] = &testProv{key: "k"}
	p.providers["plain"] = &testProv{key: "k"}

	p.probeAllWireCaps(context.Background())

	if _, ok := p.wireVerdict("proxied"); !ok {
		t.Fatal("provider proxied not probed")
	}
	if hits := proxy.hitsFor(proxiedUp.URL); hits == 0 {
		t.Fatalf("proxy relayed %d of the proxied provider's legs, want its chat + responses legs (the probe pass ignored providers.proxied.proxy_url)", hits)
	}
	if hits := proxy.hitsFor(plainUp.URL); hits != 0 {
		t.Fatalf("proxy relayed %d legs of the unproxied provider, want 0 (it stays on the global chain)", hits)
	}
}

// TestWireCap_ProbeNeverFabricatesAnthropicOnOpenAIBase: the anthropic
// protocol is never probed on the openai base — even for a provider WITH
// anthropic_base_url (anthropic support is config-declared; the model-level
// pass probes it on the anthropic base instead). Both openai legs are probed
// and the freshness check skips re-probes.
func TestWireCap_ProbeNeverFabricatesAnthropicOnOpenAIBase(t *testing.T) {
	var paths []string
	var pathsMu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		pathsMu.Lock()
		paths = append(paths, r.URL.Path)
		pathsMu.Unlock()
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"id":"r1","status":"completed","output":[]}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: "http://anthropic-unused", Provider: testProviderID, Models: []string{"m"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	p.probeAllWireCaps(context.Background())

	pathsMu.Lock()
	defer pathsMu.Unlock()
	if len(paths) != 2 {
		t.Fatalf("probe paths = %v, want exactly [/chat/completions /responses]", paths)
	}
	for _, path := range paths {
		if path == "/v1/messages" {
			t.Fatalf("anthropic fabricated on the openai base: %v", paths)
		}
	}
	caps, ok := p.wireVerdict("p")
	if !ok {
		t.Fatal("provider p not probed")
	}
	if caps.Responses != triYes || caps.Chat != triYes {
		t.Errorf("verdict = responses:%s chat:%s, want yes/yes", caps.Responses, caps.Chat)
	}
	// Fresh → second pass is a no-op.
	p.probeAllWireCaps(context.Background())
	if len(paths) != 2 {
		t.Errorf("re-probe hit upstream %d times, want 2 total (fresh verdict skipped)", len(paths))
	}
}

// TestWireCap_StaleNegativeVerdictIsReprobed: a "no" verdict expires after
// wireCapNegativeTTL (a transient 404 must not downgrade a provider forever);
// a fresh "no" is still trusted and skips re-probing.
func TestWireCap_StaleNegativeVerdictIsReprobed(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"id":"r1","status":"completed","output":[]}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, Provider: testProviderID, Models: []string{"m"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	p.setWireCaps("p", wireCaps{BaseURL: up.URL, Responses: triNo, Chat: triNo,
		ProbedAt: time.Now().Add(-2 * wireCapNegativeTTL)})
	p.probeAllWireCaps(context.Background())
	if hits.Load() == 0 {
		t.Fatal("stale negative verdict was not re-probed")
	}
	caps, _ := p.wireVerdict("p")
	if caps.Responses != triYes {
		t.Fatalf("verdict after re-probe = %s, want yes", caps.Responses)
	}

	hits.Store(0)
	p.setWireCaps("p", wireCaps{BaseURL: up.URL, Responses: triNo, Chat: triYes, ProbedAt: time.Now()})
	p.probeAllWireCaps(context.Background())
	if hits.Load() != 0 {
		t.Fatalf("fresh negative verdict re-probed (%d hits), want 0", hits.Load())
	}
}

// TestWireCap_ProbeModelSelection: without provider.Models, the probe model
// comes from the first route target (probe.PickModel, shared with wire record).
func TestWireCap_ProbeModelSelection(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write([]byte(`{}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"p": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"m1": {{Provider: "p", Model: "m1"}}},
	}
	if got := probe.PickModel(cfg, nil, "p"); got != "m1" {
		t.Errorf("PickModel = %q, want m1 (route target)", got)
	}
	cfg.Providers["p"] = configdomain.Provider{OpenAIBaseURL: up.URL, Provider: testProviderID, Models: []string{"m0"}}
	if got := probe.PickModel(cfg, nil, "p"); got != "m0" {
		t.Errorf("PickModel = %q, want m0 (provider.Models[0] wins)", got)
	}
}

// ---------------------------------------------------------------------------
// end-to-end protocol selection
// ---------------------------------------------------------------------------

// TestWireCap_Forward_AnthropicToResponses: an anthropic client behind a route
// with NO protocol: declaration gets converted to responses once the verdict
// says the endpoint supports it (upstream sees an input-list body).
func TestWireCap_Forward_AnthropicToResponses(t *testing.T) {
	var gotBody, gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotPath = string(b), r.URL.Path
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"id":"resp_1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"claude-x": {{Provider: "oai", Model: "gpt-x"}}},
	}
	p := newTestProxy(t, cfg)
	p.providers["oai"] = &testProv{key: "k"}
	p.setWireCaps("oai", wireCaps{BaseURL: up.URL, Responses: triYes, Chat: triNo, ProbedAt: time.Now()})
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	code, body := post(t, px.URL+"/v1/messages", `{"model":"claude-x","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("client status = %d, want 200: %s", code, body)
	}

	if gotPath != "/responses" {
		t.Errorf("upstream path = %q, want /responses", gotPath)
	}
	if !strings.Contains(gotBody, `"input"`) || strings.Contains(gotBody, `"messages"`) {
		t.Errorf("upstream got non-responses body: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"model":"gpt-x"`) {
		t.Errorf("upstream model not rewritten: %s", gotBody)
	}
	if !strings.Contains(body, `"type":"message"`) {
		t.Errorf("client did not get an anthropic response: %s", body)
	}
}

// TestWireCap_Forward_ResponsesToChatWhenNo: a responses client behind a
// provider whose verdict says responses=no gets converted to chat.
func TestWireCap_Forward_ResponsesToChatWhenNo(t *testing.T) {
	var gotBody, gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotPath = string(b), r.URL.Path
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"id":"c1","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"gpt-x": {{Provider: "oai", Model: "gpt-x"}}},
	}
	p := newTestProxy(t, cfg)
	p.providers["oai"] = &testProv{key: "k"}
	p.setWireCaps("oai", wireCaps{BaseURL: up.URL, Responses: triNo, Chat: triYes, ProbedAt: time.Now()})
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	code, body := post(t, px.URL+"/v1/responses", `{"model":"gpt-x","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	if code != http.StatusOK {
		t.Fatalf("client status = %d, want 200: %s", code, body)
	}

	if gotPath != "/chat/completions" {
		t.Errorf("upstream path = %q, want /chat/completions", gotPath)
	}
	if !strings.Contains(gotBody, `"messages"`) {
		t.Errorf("upstream got non-chat body: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"model":"gpt-x"`) {
		t.Errorf("upstream model not rewritten: %s", gotBody)
	}
	// Converted back to a responses-shaped client answer.
	if !strings.Contains(string(body), `"object":"response"`) {
		t.Errorf("client did not get a responses object: %s", body)
	}
}

// TestWireCap_Forward_AnthropicConvertsToChatWithoutAnthropicBase: without an
// anthropic_base_url the anthropic protocol is unsupported BY DEFINITION — the
// proxy converts to chat (responses verdict no) instead of byte-passthrough'ing
// an anthropic body onto the openai base (the old gateway-passthrough branch
// is gone).
func TestWireCap_Forward_AnthropicConvertsToChatWithoutAnthropicBase(t *testing.T) {
	var gotBody, gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotPath = string(b), r.URL.Path
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"id":"c1","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"claude-x": {{Provider: "oai", Model: "claude-x"}}},
	}
	p := newTestProxy(t, cfg)
	p.providers["oai"] = &testProv{key: "k"}
	p.setWireCaps("oai", wireCaps{BaseURL: up.URL, Responses: triNo, Chat: triYes, ProbedAt: time.Now()})
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	code, body := post(t, px.URL+"/v1/messages", `{"model":"claude-x","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("client status = %d, want 200: %s", code, body)
	}
	if gotPath != "/chat/completions" {
		t.Errorf("upstream path = %q, want /chat/completions (converted, not passthrough)", gotPath)
	}
	if !strings.Contains(gotBody, `"messages"`) {
		t.Errorf("upstream got non-chat body: %s", gotBody)
	}
	if !strings.Contains(body, `"type":"message"`) {
		t.Errorf("client did not get an anthropic response: %s", body)
	}
}

// ---------------------------------------------------------------------------
// runtime 404 correction
// ---------------------------------------------------------------------------

// TestWireCap_Forward_404Correction: verdict said responses=yes but /responses
// 404s → the verdict flips to no (no model lock — our protocol miss, not a
// missing model) and the NEXT request goes out as chat.
func TestWireCap_Forward_404Correction(t *testing.T) {
	var bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.URL.Path+" "+string(b))
		if r.URL.Path == "/responses" {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"message":"no such route"}}`))
			return
		}
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"id":"c1","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"oai": {OpenAIBaseURL: up.URL, Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"claude-x": {{Provider: "oai", Model: "gpt-x"}}},
	}
	p := newTestProxy(t, cfg)
	p.providers["oai"] = &testProv{key: "k"}
	p.setWireCaps("oai", wireCaps{BaseURL: up.URL, Responses: triYes, Chat: triUnknown, ProbedAt: time.Now()})
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	// Request 1: verdict-driven → /responses → 404 (committed to the client;
	// only one target).
	if code, _ := post(t, px.URL+"/v1/messages", `{"model":"claude-x","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`); code != http.StatusNotFound {
		t.Fatalf("request 1 client status = %d, want 404 (committed upstream verdict miss)", code)
	}
	if len(bodies) != 1 || !strings.HasPrefix(bodies[0], "/responses ") {
		t.Fatalf("request 1 upstream bodies = %v, want one /responses call", bodies)
	}
	// Verdict flipped; NO model lock recorded.
	caps, _ := p.wireVerdict("oai")
	if caps.Responses != triNo {
		t.Errorf("post-404 verdict responses = %s, want no", caps.Responses)
	}
	locks := 0
	for _, entries := range p.runtimeState.Dashboard(time.Now()).ModelLocks {
		locks += len(entries)
	}
	if locks != 0 {
		t.Errorf("model locked %d time(s), want 0 (verdict miss is not a model failure)", locks)
	}

	// Request 2: verdict now no → converted to chat, upstream answers 200.
	code2, body2 := post(t, px.URL+"/v1/messages", `{"model":"claude-x","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if code2 != http.StatusOK {
		t.Fatalf("request 2 client status = %d, want 200: %s", code2, body2)
	}
	if len(bodies) != 2 || !strings.HasPrefix(bodies[1], "/chat/completions ") {
		t.Fatalf("request 2 upstream bodies = %v, want a /chat/completions call", bodies)
	}
	if !strings.Contains(body2, `"type":"message"`) {
		t.Errorf("client did not get an anthropic response: %s", body2)
	}
}

// TestWireCap_MissVerdictUsesRequestSnapshotParent (A2 regression): the
// wire-verdict 404 correction must resolve the pool parent from the REQUEST
// snapshot's ParentOf projection, not from live p.parentOf. Pre-fix
// noteWireResponsesMiss re-read the reload-owned map, so a pre-reload
// in-flight request whose virtual's parent changed across reload recorded
// the verdict under the NEW generation's parent name (single-snapshot red
// line violation).
func TestWireCap_MissVerdictUsesRequestSnapshotParent(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"parent-old": {OpenAIBaseURL: "http://example.invalid", Provider: testProviderID},
			"parent-new": {OpenAIBaseURL: "http://example.invalid", Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)

	// Generation 1: virtual "v" belongs to parent-old; the request captures
	// its snapshot here.
	p.mu.Lock()
	p.parentOf = map[string]string{"v": "parent-old"}
	p.mu.Unlock()
	snap := p.SnapshotRuntime()

	// Reload swaps the generation-owned map: "v" now belongs to parent-new.
	p.mu.Lock()
	p.parentOf = map[string]string{"v": "parent-new"}
	p.mu.Unlock()

	// The in-flight (generation-1) request's 404 correction resolves the
	// parent through its own snapshot — this is the gate targetExecutor binds
	// at assembly from RuntimeSnapshot.ParentOf.
	// cfg binds the request's own snapshot config (the new fingerprint gate
	// attributes the 404 to this generation).
	gate := proxyHealthGate{proxy: p, snapshot: snap}
	gate.NoteWireResponsesMiss("v", "")

	caps, ok := p.wireVerdict("parent-old")
	if !ok || caps.Responses != triNo {
		t.Errorf("verdict under request-generation parent = %+v (ok=%v), want responses=no", caps, ok)
	}
	if _, ok := p.wireVerdict("parent-new"); ok {
		t.Error("verdict recorded under the NEW generation's parent — request snapshot was bypassed")
	}
}

func TestWireMissUsesCapturedVerdictLevel(t *testing.T) {
	prov := configdomain.Provider{Provider: testProviderID, OpenAIBaseURL: "https://example.invalid"}
	p := newTestProxy(t, &configdomain.Config{Providers: map[string]configdomain.Provider{"p": prov}})
	parentYes := wireCaps{BaseURL: prov.OpenAIBaseURL, Responses: triYes}
	p.setWireCaps("p", parentYes)
	providerOnly := p.SnapshotRuntime()
	p.modelCaps.Put("p", providerbuild.ProtocolConfigFingerprint(prov), "m", runtimewire.ModelProtocols{Responses: triYes}, time.Now())
	modelKnown := p.SnapshotRuntime()
	proxyHealthGate{proxy: p, snapshot: providerOnly}.NoteWireResponsesMiss("p", "m")
	if c, ok := p.wireVerdict("p"); !ok || c.Responses != triNo {
		t.Error("provider-driven 404 missed the provider")
	}
	if m, ok := p.modelCaps.Get("p", "m"); !ok || m.Responses != triYes {
		t.Error("provider-driven 404 rewrote a later model verdict")
	}

	p.setWireCaps("p", parentYes)
	p.modelCaps.PruneModels("p", nil)
	proxyHealthGate{proxy: p, snapshot: modelKnown}.NoteWireResponsesMiss("p", "m")
	if c, ok := p.wireVerdict("p"); !ok || c.Responses != triYes {
		t.Error("model-driven 404 downgraded the whole provider")
	}
	if _, ok := p.modelCaps.Get("p", "m"); ok {
		t.Error("late correction restored a pruned model")
	}
}

// ---------------------------------------------------------------------------
// persistence
// ---------------------------------------------------------------------------

// TestWireCap_PersistRoundTrip: verdicts land in quota_state.json under a
// top-level wire_caps key, restore on boot when base_url matches, drop when
// it doesn't, and survive reload.
func TestWireCap_PersistRoundTrip(t *testing.T) {
	useStaticProviderPools(t, "p")
	dir := t.TempDir()
	statePath := dir + "/quota_state.json"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer up.Close()
	mkCfg := func(baseURL string) *configdomain.Config {
		return &configdomain.Config{
			Providers: map[string]configdomain.Provider{"p": {OpenAIBaseURL: baseURL, Provider: testProviderID}},
			Routes:    map[string][]configdomain.RouteTarget{},
		}
	}

	p1 := newTestProxyAt(t, mkCfg(up.URL), statePath)
	p1.setWireCaps("p", wireCaps{BaseURL: up.URL, Responses: triYes, Chat: triNo, ProbedAt: time.Now(), ProbeVersion: runtimewire.ProbeVersion})
	if err := p1.quota.Persist(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if content := string(raw); !strings.Contains(content, `"wire_caps"`) || !strings.Contains(content, `"responses": "yes"`) {
		t.Errorf("state file missing wire_caps verdict:\n%s", content)
	}

	// Boot a second proxy on the same file: verdict restored.
	p2 := newTestProxyAt(t, mkCfg(up.URL), statePath)
	caps, ok := p2.wireVerdict("p")
	if !ok || caps.Responses != triYes || caps.Chat != triNo {
		t.Errorf("restored verdict = %+v (ok=%v), want yes/no", caps, ok)
	}

	// base_url changed → verdict invalidated.
	p3 := newTestProxyAt(t, mkCfg("http://other-endpoint.invalid"), statePath)
	if _, ok := p3.wireVerdict("p"); ok {
		t.Error("verdict restored despite base_url mismatch — must be invalidated")
	}

	// stale probe semantics (v1 bare-ping entries) → dropped so the next
	// pass re-probes agent-grade; a bare-ping "yes" must not be trusted
	// indefinitely.
	p1.setWireCaps("p", wireCaps{BaseURL: up.URL, Responses: triYes, Chat: triYes, ProbedAt: time.Now(), ProbeVersion: runtimewire.ProbeVersion - 1})
	if err := p1.quota.Persist(); err != nil {
		t.Fatal(err)
	}
	if p4 := newTestProxyAt(t, mkCfg(up.URL), statePath); func() bool { _, ok := p4.wireVerdict("p"); return ok }() {
		t.Error("verdict restored despite stale probe version — must be invalidated")
	}
	// p1's in-memory entry is also stale now; re-stamp for the reload check.
	p1.setWireCaps("p", wireCaps{BaseURL: up.URL, Responses: triYes, Chat: triNo, ProbedAt: time.Now(), ProbeVersion: runtimewire.ProbeVersion})

	// reload keeps the in-memory verdict (wireCaps is not cleared health state).
	cfgFile := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("providers:\n  p: {provider_id: static, openai_base_url: "+up.URL+"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p1.Reload(cfgFile); err != nil {
		t.Fatal(err)
	}
	if _, ok := p1.wireVerdict("p"); !ok {
		t.Error("verdict lost across reload — wireCaps must survive (unlike health)")
	}
}

// wirecap probe timeout → unknown verdict (the timeout branch; 5xx is already
// table-covered in TestWireCap_Classify). wireCapProbeTimeout is a var so the
// test can shrink it instead of sleeping 10s.
func TestWireCap_ProbeTimeoutUnknown(t *testing.T) {
	old := wireCapProbeTimeout
	wireCapProbeTimeout = 50 * time.Millisecond
	defer func() { wireCapProbeTimeout = old }()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond) // slower than the probe timeout
		w.Write([]byte(`{}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"p": {OpenAIBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}}},
		Routes:    map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}
	p.probeAllWireCaps(context.Background())
	caps, ok := p.wireVerdict("p")
	if !ok {
		t.Fatal("provider not probed")
	}
	if caps.Responses != triUnknown || caps.Chat != triUnknown {
		t.Errorf("timeout verdict = responses:%s chat:%s, want unknown/unknown (no negative conclusion cached)", caps.Responses, caps.Chat)
	}
}

// TestWireCap_ProbeAgentGradeRejectionToNo pins the provider-level agent-grade
// rule end to end: a gateway that answers bare pings but rejects the probe's
// function tool with 400 "<feature> not supported for <model> in <path>" must
// get a No verdict — not the generic "shape dispute proves the route" yes
// that produced bare-ping false positives on the provider fallback path.
func TestWireCap_ProbeAgentGradeRejectionToNo(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/chat/completions" && strings.Contains(string(b), `"get_weather"`) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"Function tools with reasoning_effort are not supported for m-probe in /v1/chat/completions — use /v1/responses"}}`))
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"p": {OpenAIBaseURL: up.URL, Provider: testProviderID, Models: []string{"m-probe"}}},
		Routes:    map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}
	p.probeAllWireCaps(context.Background())
	caps, ok := p.wireVerdict("p")
	if !ok {
		t.Fatal("provider p not probed")
	}
	if caps.Chat != triNo {
		t.Errorf("chat verdict = %s, want no (tool rejection 400)", caps.Chat)
	}
	if caps.Responses != triYes {
		t.Errorf("responses verdict = %s, want yes (bare-shaped 200)", caps.Responses)
	}
	if caps.ProbeVersion != runtimewire.ProbeVersion {
		t.Errorf("probe_version = %d, want %d", caps.ProbeVersion, runtimewire.ProbeVersion)
	}
}

// TestWireCap_ProbePassesSerialized: probe passes dispatched back-to-back
// (the reload/SIGHUP storm pattern) must run strictly one at a time —
// overlapping passes would multiply concurrent legs against the same
// rate-limited upstream and stack 429 → unknown flapping. Each pass here
// probes 5 legs (2 provider + 3 model; 5xx keeps every verdict unconcluded so
// nothing is skipped); the second pass must not send a single request until
// the first completes.
func TestWireCap_ProbePassesSerialized(t *testing.T) {
	gate := make(chan struct{})
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		hits.Add(1)
		<-gate // hold this pass open until the test releases it
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); p.runWireProbePass() }()

	// Wait for pass 1's provider legs (chat+responses) to arrive and block.
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("pass 1 sent %d requests, want the 2 provider legs blocked on the gate", got)
	}

	// Dispatch pass 2 while pass 1 is blocked: serialization means it registers
	// as the queued follow-up (pending=true) and cannot send anything until it
	// acquires the lock — observe the registration, not a fixed sleep.
	wg.Add(1)
	go func() { defer wg.Done(); p.runWireProbePass() }()
	deadline2 := time.Now().Add(5 * time.Second)
	for !p.wireProbePending.Load() && time.Now().Before(deadline2) {
		time.Sleep(5 * time.Millisecond)
	}
	if !p.wireProbePending.Load() {
		t.Fatal("pass 2 did not register as the queued follow-up while pass 1 was running")
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("pass 2 sent requests while pass 1 was still running (hits=%d) — passes must serialize", got)
	}

	// Release: both passes complete, each having sent its 5 legs.
	close(gate)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("probe passes did not finish after gate release")
	}
	if got := hits.Load(); got != 10 {
		t.Errorf("total hits = %d, want 10 (2 passes × 5 legs)", got)
	}
}

// TestWireProbePass_StopCancelsInFlightLegs (HIGH regression): a probe pass
// runs on the quota poller WaitGroup, and quota.Stop waits for it BEFORE the
// final persist — with a slow upstream the uncancellable pass used to push
// that wait past the shutdown window (supervisor SIGKILL, final persist
// never ran). The pass's stop-aware context must cancel the in-flight legs
// the moment the tracker stops: Close returns fast and the final quota
// persist lands. The pass budget is raised far above the asserted deadline
// so only the stop path (not the budget) can satisfy it.
func TestWireProbePass_StopCancelsInFlightLegs(t *testing.T) {
	old := wireProbePassBudget
	wireProbePassBudget = 30 * time.Second
	defer func() { wireProbePassBudget = old }()

	started := make(chan struct{}, 64)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		select {
		case <-r.Context().Done(): // slow upstream: answers only when the request is canceled
		case <-time.After(10 * time.Second): // test-failure escape hatch, keeps httptest.Close unblocked
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	statePath := filepath.Join(t.TempDir(), "quota_state.json")
	p := newTestProxyAt(t, cfg, statePath)
	p.providers["p"] = &testProv{key: "k"}

	if !p.quota.Launch(func() { p.runWireProbePass() }) {
		t.Fatal("probe pass dispatch rejected by the tracker")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("probe pass did not reach the upstream")
	}

	closed := make(chan struct{})
	go func() { p.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked behind the in-flight probe pass — stop must cancel the pass's legs")
	}
	// The final flush ran: quota_state.json exists (Close's quota.Persist).
	if _, err := os.Stat(statePath); err != nil {
		t.Errorf("final quota persist did not land %s: %v", statePath, err)
	}
	// The aborted pass stored no verdicts (an aborted leg is no information).
	if _, ok := p.wireVerdict("p"); ok {
		t.Error("aborted pass stored a provider-level verdict")
	}
	if _, ok := p.modelCaps.Get("p", "m1"); ok {
		t.Error("aborted pass stored a model-level matrix")
	}
}

// TestWireProbePass_BudgetAbortsUnconcludedLegs: when the pass budget expires
// (a whole-provider stall), the pass abandons the unconcluded legs — no
// verdicts are stored, so the next pass re-probes them — and returns far
// inside the 30s per-leg timeout.
func TestWireProbePass_BudgetAbortsUnconcludedLegs(t *testing.T) {
	old := wireProbePassBudget
	wireProbePassBudget = 150 * time.Millisecond
	defer func() { wireProbePassBudget = old }()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	start := time.Now()
	p.runWireProbePass()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("pass took %v with a 150ms budget — unconcluded legs must be abandoned", elapsed)
	}
	if _, ok := p.wireVerdict("p"); ok {
		t.Error("budget-cut pass stored a provider-level verdict")
	}
	if _, ok := p.modelCaps.Get("p", "m1"); ok {
		t.Error("budget-cut pass stored a model-level matrix")
	}
}

// TestWireProbePass_CoalescesStormDispatches (single-flight regression): a
// SIGHUP storm dispatches one pass per signal; they must not stack one full
// pass per dispatch onto the quota poller WaitGroup (Close would wait for
// every one). Exactly TWO passes execute here — the in-flight one plus ONE
// coalesced follow-up, which reads the current generation at its own start —
// and every further dispatch returns immediately without probing.
func TestWireProbePass_CoalescesStormDispatches(t *testing.T) {
	gate := make(chan struct{})
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		hits.Add(1)
		select {
		case <-gate:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	// Pass 1 blocks inside the upstream handler (5 legs: 2 provider + 3 model).
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); p.runWireProbePass() }()
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("pass 1 sent %d requests, want the 2 provider legs blocked on the gate", got)
	}

	// Dispatch 2: becomes the ONE coalesced follow-up.
	wg.Add(1)
	go func() { defer wg.Done(); p.runWireProbePass() }()
	deadline = time.Now().Add(5 * time.Second)
	for !p.wireProbePending.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !p.wireProbePending.Load() {
		t.Fatal("second dispatch did not register as the coalesced follow-up")
	}

	// Dispatches 3..6 while a follow-up is already queued: all must return
	// immediately WITHOUT running a pass (pass 1 is still blocked, so their
	// return proves the coalescing, not a completed run).
	var extra sync.WaitGroup
	for i := 0; i < 4; i++ {
		extra.Add(1)
		go func() { defer extra.Done(); p.runWireProbePass() }()
	}
	extraDone := make(chan struct{})
	go func() { extra.Wait(); close(extraDone) }()
	select {
	case <-extraDone:
	case <-time.After(5 * time.Second):
		t.Fatal("storm dispatches did not return while a follow-up was already queued — they must coalesce")
	}

	// Release: pass 1 finishes, the coalesced follow-up runs once — 2 passes
	// total, never 6.
	close(gate)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("probe passes did not finish after gate release")
	}
	if got := hits.Load(); got != 10 {
		t.Errorf("total hits = %d, want 10 (2 passes × 5 legs: in-flight + one coalesced follow-up)", got)
	}
}

// TestReload_DispatchesWireProbePass pins the DISPATCH wiring (proxy_reload's
// startWireCapProbe call): a reload must trigger a real probe pass without any
// test driving probeAllWireCaps directly — observable as probe legs arriving
// at the provider's upstream and a recorded verdict. Deleting the reload-side
// dispatch must fail this test, not just the synchronous probe suites.
func TestReload_DispatchesWireProbePass(t *testing.T) {
	var legs atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		legs.Add(1)
		if r.URL.Path == "/responses" {
			w.Header().Set("content-type", "application/json")
			w.Write([]byte(`{"id":"r1","status":"completed","output":[]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()

	cfgYAML := "listen: 127.0.0.1:0\nproviders:\n  p: {provider_id: deepseek, openai_base_url: " + up.URL + "}\n"
	cfgPath := writeConfigFile(t, cfgYAML)
	cfg, err := configdomain.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// Credential pool fixture: Reload rebuilds providers from the YAML, so the
	// probe pass needs a real runnable impl for provider p (the pool-backed
	// DeepSeekProvider carries the fixture key — no real credentials involved).
	loginAPIKeyFixtures(t, [2]string{"p", "deepseek"})
	p := newTestProxy(t, cfg)
	// Mirror the production constructor (proxy.go): probing on, dispatch via
	// the quota-tracked one-shot. newTestProxy's injectable constructor leaves
	// it off so synchronous suites stay hermetic.
	p.wireProbe = true
	if got := legs.Load(); got != 0 {
		t.Fatalf("pre-reload probe legs = %d, want 0 (constructor path not dispatched here)", got)
	}

	if err := p.Reload(cfgPath); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	// The pass is dispatched asynchronously through the quota tracker — poll
	// for its observable effects (both provider legs + a recorded verdict).
	waitUntil(t, "reload-dispatched probe pass to reach the upstream", func() bool {
		return legs.Load() >= 2
	})
	waitUntil(t, "wire verdict to be recorded after the reload pass", func() bool {
		_, ok := p.wireVerdict("p")
		return ok
	})
	if got := legs.Load(); got != 2 {
		t.Errorf("probe legs = %d, want exactly 2 (chat+responses provider legs)", got)
	}
}
