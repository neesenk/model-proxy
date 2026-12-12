package providerbuild

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// buildproviders_test.go covers BuildProviders' per-provider switch branches
// by constructing each provider_id from its plural pool and exercising its
// wired callbacks. Uses temp HOME so credential stores are isolated.

func seedTestPools(t *testing.T, cfg *configdomain.Config) {
	t.Helper()
	for name, prov := range cfg.Providers {
		switch prov.Provider {
		case "aqp", "codex":
			writeOAuthPool(t, name, prov.Provider, provider.AqpAccountData{
				AccountID:        name + "@x.com",
				Email:            name + "@x.com",
				SSOSessionCookie: "SSO_C=test",
			})
		default:
			writePool(t, name, prov.Provider, "KEY-"+name)
		}
	}
}

func TestBuildProviders_AllProviderIDs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer usageSrv.Close()

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"aqp":        {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "aqp", AqpMintURL: "http://127.0.0.1:1/mint"},
			"codex":      {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "codex"},
			"zhipu":      {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "zhipu", UsageURL: usageSrv.URL},
			"deepseek":   {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "deepseek", UsageURL: usageSrv.URL, Billing: "pay-as-you-go"},
			"volcengine": {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "volcengine"},
		},
	}
	seedTestPools(t, cfg)
	built := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts())
	// P1-3: not just nil-check — verify the concrete type matches the expected
	// provider_id (catches a bug where all providers instantiate as zhipu).
	wantType := map[string]string{
		"aqp":        "*provider.AqpProvider",
		"codex":      "*provider.CodexProvider",
		"zhipu":      "*provider.ZhipuProvider",
		"deepseek":   "*provider.DeepSeekProvider",
		"volcengine": "*provider.VolcengineProvider",
	}
	for name, want := range wantType {
		vids := built.PoolIndex[name]
		if len(vids) != 1 {
			t.Errorf("BuildProviders: %s poolIndex = %v, want 1 virtual", name, vids)
			continue
		}
		impl := built.Providers[vids[0]]
		if impl == nil {
			t.Errorf("BuildProviders: %s virtual %s is nil", name, vids[0])
			continue
		}
		if got := fmt.Sprintf("%T", impl); got != want {
			t.Errorf("BuildProviders: %s instantiated as %s, want %s", name, got, want)
		}
		// Verify QuotaFn is wired for each (non-nil Quota() returns a snapshot, not error).
		snap, err := impl.Quota()
		if err != nil {
			t.Errorf("%s Quota() returned error (QuotaFn not wired?): %v", name, err)
		}
		if snap == nil {
			t.Errorf("%s Quota() returned nil snapshot (QuotaFn not wired)", name)
		}
	}
}

// TestBuildProvidersPassesTheAqpKeyTTLToTheProvider:
// providers.<name>.aqp_key_ttl reaches the aqp provider as the TTL of the key
// it mints — the configured value, or the default — and the config domain's
// default is the provider package's. A provider with a static key is no
// refresher at all: the proxy's refresh loop leaves it alone.
func TestBuildProvidersPassesTheAqpKeyTTLToTheProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"aqp":   {OpenAIBaseURL: "http://x", Provider: "aqp", AqpMintURL: "http://x/mint", AqpKeyTTL: "3h"},
			"aqp-b": {OpenAIBaseURL: "http://x", Provider: "aqp", AqpMintURL: "http://x/mint"},
			"zhipu": {OpenAIBaseURL: "http://x", Provider: "zhipu"},
		},
	}
	seedTestPools(t, cfg)
	built := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts())
	want := map[string]time.Duration{"aqp": 3 * time.Hour, "aqp-b": configdomain.DefaultAqpKeyTTL}
	for name, ttl := range want {
		vid := built.PoolIndex[name][0]
		refresher, ok := built.Providers[vid].(provider.KeyRefresher)
		if !ok {
			t.Fatalf("provider %s (%T) is not a key refresher: the proxy's refresh loop would never replace its key", name, built.Providers[vid])
		}
		if got := refresher.KeyTTL(); got != ttl {
			t.Errorf("provider %s key TTL = %v, want %v", name, got, ttl)
		}
	}
	if _, ok := built.Providers[built.PoolIndex["zhipu"][0]].(provider.KeyRefresher); ok {
		t.Error("zhipu (a static API key) is a key refresher: it must be left out of the refresh loop")
	}
	if configdomain.DefaultAqpKeyTTL != provider.DefaultAqpKeyTTL {
		t.Errorf("config default aqp key TTL = %v, provider default = %v: a provider built without the setting must refresh on the documented value", configdomain.DefaultAqpKeyTTL, provider.DefaultAqpKeyTTL)
	}
}

// TestBuildProviders_UnknownProviderSkipped: a provider with an unsupported
// provider_id fails provider.New → logged + skipped (not in the map).
func TestBuildProviders_UnknownProviderSkipped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"good": {OpenAIBaseURL: "http://x", Provider: "zhipu"},
			"bad":  {OpenAIBaseURL: "http://x", Provider: "nope-id"},
		},
	}
	seedTestPools(t, cfg)
	built := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts())
	if len(built.PoolIndex["good"]) != 1 {
		t.Error("good provider should be built")
	}
	if len(built.PoolIndex["bad"]) != 0 {
		t.Error("bad provider should be skipped (no virtuals)")
	}
}

// TestBuildProviders_QuotaFnWired: each plan provider's QuotaFn closure can be
// invoked. For providers whose Quota needs network/creds, the error path still
// exercises the wiring (covers the QuotaFn = ... lines).
func TestBuildProviders_QuotaFnWired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer usageSrv.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"aqp":        {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "aqp", AqpMintURL: "http://127.0.0.1:1/mint"},
			"codex":      {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "codex"},
			"zhipu":      {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "zhipu", UsageURL: usageSrv.URL},
			"deepseek":   {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "deepseek", UsageURL: usageSrv.URL},
			"volcengine": {OpenAIBaseURL: "http://127.0.0.1:1", Provider: "volcengine"},
		},
	}
	seedTestPools(t, cfg)
	built := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts())
	for _, name := range []string{"aqp", "codex", "zhipu", "deepseek", "volcengine"} {
		impl := built.Providers[built.PoolIndex[name][0]]
		snap, err := impl.Quota()
		if err != nil {
			// Quota returns (snapshot, nil) even on failure (Err set in snapshot).
			t.Errorf("%s Quota: %v", name, err)
		}
		if snap == nil {
			t.Errorf("%s Quota returned nil snapshot", name)
		}
	}
}

// TestBuildProviders_FetchModelsWired: volcengine's FetchModelsFn closure
// (ListArkAgentPlanModelIDs) errors cleanly without AK/SK.
func TestBuildProviders_FetchModelsWired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"volcengine": {OpenAIBaseURL: "http://x", Provider: "volcengine"},
		},
	}
	seedTestPools(t, cfg)
	built := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts())
	impl := built.Providers[built.PoolIndex["volcengine"][0]]
	if _, err := impl.FetchModels(context.Background()); err == nil {
		t.Error("volcengine FetchModels without AK/SK: want error, got nil")
	}
}

// keep provider import referenced.
var _ = provider.New

// testBuildOpts wires hermetic environment seams so unit tests never exec the
// host codex binary or read the developer's real $CODEX_HOME.
func testBuildOpts() BuildOptions {
	return BuildOptions{
		codexCLIVersion:          func() string { return "" },
		codexCacheVersion:        func() string { return "" },
		ListArkAgentPlanModelIDs: ListArkAgentPlanModelIDs,
	}
}
