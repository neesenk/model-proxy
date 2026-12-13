package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	"model-proxy/internal/webauth"
)

type reproDecisionsWebProv struct{ refreshFakeProv }

func (*reproDecisionsWebProv) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{Method: http.MethodPost, Path: "/systemone", Body: []byte(`{"model":"` + modelID + `"}`)}
}

// F23 [P1]: Web async models refresh unconditionally calls 3-leg chat matrix
// probe.ProbeModelsWithCallback even for decisions-protocol providers
// (typesafe), where all 3 chat legs are unprobed -> fold.Keep()==false ->
// marks all models dropped and fails refresh.
func TestRepro_AsyncModelsRefreshFailsAllOnDecisionsProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:8080",
		Providers: map[string]configdomain.Provider{
			"typesafe": {
				Provider:         "typesafe",
				DecisionsBaseURL: srv.URL,
				Models:           []string{"jev-1"},
			},
		},
	}
	cfgFile := writeRefreshConfig(t, srv.URL, "jev-1")
	impl := &reproDecisionsWebProv{refreshFakeProv: refreshFakeProv{fetched: []string{"jev-1", "jev-2"}}}
	h := newRefreshHarness(t, cfg, cfgFile, impl)

	res, job, err := h.service.PrepareModelsRefresh(context.Background(), "typesafe", false)
	if err != nil {
		t.Fatalf("PrepareModelsRefresh: %v", err)
	}
	if !res.Probing || job == nil {
		t.Fatalf("expected async probing job to start")
	}
	runErr := job.Run(context.Background())
	st := h.service.modelsRefreshStatuses()["typesafe"]
	if runErr != nil || st.State == "error" || (st.Result != nil && len(st.Result.ProbeDropped) > 0) {
		t.Fatalf("BUG REPRODUCED: Web async refresh failed on decisions provider: runErr=%v state=%q err=%q result=%+v",
			runErr, st.State, st.Error, st.Result)
	}
}

// F24 [P1]: modelsRefreshJob.applyOutcomes overwrites j.folds[id] wholesale on
// retry rounds instead of merging legs. A new model proven callable in round 1
// (chat=Yes, anthropic=503 transient) that hits transient 429 on chat in round 2
// is rolled back and DELETED from provider.json!
func TestRepro_AsyncModelsRefreshRetryOverwritesPriorCallableFold(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rNum := round.Load()
		if r.URL.Path == "/chat/completions" {
			if rNum == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
				return
			}
			// Round 2: transient 429 on chat leg.
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		// Anthropic leg returns transient 503 in both rounds -> ProbePending()==true.
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"busy"}}`)
	}))
	defer srv.Close()

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:8080",
		Providers: map[string]configdomain.Provider{
			"p1": {
				Provider:         "static",
				OpenAIBaseURL:    srv.URL,
				AnthropicBaseURL: srv.URL,
				Models:           []string{"old-m"},
			},
		},
	}
	cfgFile := writeRefreshConfig(t, srv.URL, "old-m")
	impl := &refreshFakeProv{fetched: []string{"old-m", "new-m"}}
	h := newRefreshHarness(t, cfg, cfgFile, impl)

	_, rawJob, err := h.service.PrepareModelsRefresh(context.Background(), "p1", false)
	if err != nil {
		t.Fatalf("PrepareModelsRefresh: %v", err)
	}
	job := rawJob.(*modelsRefreshJob)

	// Round 1: new-m has chat=Yes, anthropic=503(Unknown) -> committed to provider.json!
	round.Store(1)
	if err := job.probeRound(context.Background(), []string{"new-m"}); err != nil {
		t.Fatalf("round 1 probeRound: %v", err)
	}
	storePath := filepath.Join(h.service.ports.HomeDir(), ".model-proxy", "provider.json")
	afterR1, err := configdomain.LoadProviderStore(storePath)
	if err != nil {
		t.Fatalf("LoadProviderStore after R1: %v", err)
	}
	hasNewR1 := false
	for _, m := range afterR1["p1"].Models {
		if m == "new-m" {
			hasNewR1 = true
		}
	}
	if !hasNewR1 {
		t.Fatalf("expected round 1 to commit callable new-m, got models=%v", afterR1["p1"].Models)
	}

	// Round 2: retry pending legs; chat hits transient 429, anthropic hits 503.
	round.Store(2)
	if err := job.probeRound(context.Background(), []string{"new-m"}); err != nil {
		t.Fatalf("round 2 probeRound: %v", err)
	}
	afterR2, err := configdomain.LoadProviderStore(storePath)
	if err != nil {
		t.Fatalf("LoadProviderStore after R2: %v", err)
	}
	hasNewR2 := false
	for _, m := range afterR2["p1"].Models {
		if m == "new-m" {
			hasNewR2 = true
		}
	}
	if !hasNewR2 {
		t.Fatalf("BUG REPRODUCED: retry round overwrote round 1's proven chat=Yes fold and REMOVED 'new-m' from provider.json (R1=%v -> R2=%v)",
			afterR1["p1"].Models, afterR2["p1"].Models)
	}
}

// F26 [P1]: POST /api/config/edit kind=provider silently clears models/alias/
// catalog_alias when given invalid JSON types (e.g. string instead of []string,
// or non-string element) instead of returning 400.
func TestRepro_EditProviderInvalidModelsTypeSilentlyClears(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("listen: 127.0.0.1:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedProviders(t, home, map[string]configdomain.Provider{
		"p1": {
			Provider:      "static",
			OpenAIBaseURL: "https://example.com/v1",
			Models:        []string{"m1", "m2"},
			Alias:         map[string]string{"m1": "fast"},
		},
	})
	svc := NewAdminService(Ports{
		ConfigFile: func() string { return cfgPath },
		HomeDir:    func() string { return home },
		Reload:     func(string) error { return nil },
	})

	err := svc.editProvider("p1", map[string]any{
		"models": "not-an-array",
		"alias":  map[string]any{"m1": 123},
	})
	if err == nil {
		loaded, _ := configdomain.LoadProviderStore(filepath.Join(home, ".model-proxy", "provider.json"))
		t.Fatalf("BUG REPRODUCED: editProvider accepted invalid types for models/alias with err=nil and silently wiped them (models=%v, alias=%v)",
			loaded["p1"].Models, loaded["p1"].Alias)
	}
}

// F27 [P1]: TestRoute (diag.go:142) and accountProbe (commands.go:431) build a
// bare &http.Client{} with nil Transport, completely ignoring provider.proxy_url.
func TestRepro_TestRouteIgnoresProviderProxyURL(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"via-proxy","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer proxySrv.Close()

	var directHits atomic.Int32
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"direct","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer directSrv.Close()

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:8080",
		Providers: map[string]configdomain.Provider{
			"p1": {
				Provider:      "static",
				OpenAIBaseURL: directSrv.URL,
				ProxyURL:      proxySrv.URL,
				Models:        []string{"m1"},
			},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m1": {{Provider: "p1", Model: "m1"}},
		},
	}
	impl := &refreshFakeProv{}
	svc := NewAdminService(Ports{
		ProbeRuntime: func() (*configdomain.Config, map[string]provider.Provider) {
			return cfg, map[string]provider.Provider{"p1": impl}
		},
	})

	_, err := svc.TestRoute(context.Background(), "m1")
	if err != nil {
		t.Fatalf("TestRoute: %v", err)
	}
	if proxyHits.Load() == 0 && directHits.Load() > 0 {
		t.Fatalf("BUG REPRODUCED: TestRoute bypassed provider proxy_url=%s (proxyHits=%d, directHits=%d)",
			proxySrv.URL, proxyHits.Load(), directHits.Load())
	}
}

// F28 [P1]: TestRoute calls ProbeRuntime() once, discards providers, then calls
// RouteProbeImpl(target) inside the network loop — violating Redline 1 (single
// RuntimeSnapshot per request) and mixing old-generation config with new-gen impl.
func TestRepro_TestRouteReReadsProviderAfterSnapshot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:8080",
		Providers: map[string]configdomain.Provider{
			"p1": {Provider: "static", OpenAIBaseURL: srv.URL, Models: []string{"m1"}},
			"p2": {Provider: "static", OpenAIBaseURL: srv.URL, Models: []string{"m2"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m": {
				{Provider: "p1", Model: "m1", Priority: 1},
				{Provider: "p2", Model: "m2", Priority: 2},
			},
		},
	}

	var gen1ImplCalls, gen2ImplCalls atomic.Int32
	gen1Impl := &countingAuthProv{onAuth: func() { gen1ImplCalls.Add(1) }}
	gen2Impl := &countingAuthProv{onAuth: func() { gen2ImplCalls.Add(1) }}

	var liveImpl atomic.Pointer[countingAuthProv]
	liveImpl.Store(gen1Impl)

	svc := NewAdminService(Ports{
		ProbeRuntime: func() (*configdomain.Config, map[string]provider.Provider) {
			snap := map[string]provider.Provider{"p1": gen1Impl, "p2": gen1Impl}
			liveImpl.Store(gen2Impl)
			return cfg, snap
		},
	})

	if _, err := svc.TestRoute(context.Background(), "m"); err != nil {
		t.Fatalf("TestRoute: %v", err)
	}
	if gen2ImplCalls.Load() > 0 {
		t.Fatalf("BUG REPRODUCED: TestRoute re-read post-reload gen2 impl (%d calls) instead of using the single captured snapshot (gen1=%d)",
			gen2ImplCalls.Load(), gen1ImplCalls.Load())
	}
}

type countingAuthProv struct {
	refreshFakeProv
	onAuth func()
}

func (c *countingAuthProv) AuthHeaders(req *http.Request) error {
	c.onAuth()
	req.Header.Set("Authorization", "Bearer k")
	return nil
}

// F30 [P1]: /api/keys mutations perform unlocked read-modify-write on
// api_keys_file using a fixed path+".tmp", losing concurrent keys or failing
// with rename ENOENT.
func TestRepro_ConcurrentCreateAPIKeyLosesKeysAndReadErrorWipesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api_keys")
	svc := keysService(t, path)

	const workers = 12
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.CreateAPIKey("concurrent"); err != nil {
				errCount.Add(1)
			}
		}()
	}
	wg.Wait()

	entries := webauth.ReadKeyEntries(path)
	if errCount.Load() > 0 || len(entries) != workers {
		t.Fatalf("BUG REPRODUCED: %d concurrent CreateAPIKey calls had %d errors and persisted only %d/%d keys (unlocked RMW + shared .tmp race)",
			workers, errCount.Load(), len(entries), workers)
	}
}
