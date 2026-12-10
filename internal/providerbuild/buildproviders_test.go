package providerbuild

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// buildproviders_test.go covers BuildProviders' per-provider switch branches
// by constructing each provider_id and invoking a callback (Logout) that
// exercises the wired closure. Uses temp HOME so cred-file removals are safe.

func TestBuildProviders_AllProviderIDs(t *testing.T) {
	// Temp HOME so clearApiKey/clearCodexAuth/clearAccount target a temp dir.
	t.Setenv("HOME", t.TempDir())

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"aqp":        {OpenAIBaseURL: "http://x", Provider: "aqp", AqpMintURL: "http://x/mint"},
			"codex":      {OpenAIBaseURL: "http://x", Provider: "codex"},
			"zhipu":      {OpenAIBaseURL: "http://x", Provider: "zhipu", UsageURL: "http://x/u"},
			"deepseek":   {OpenAIBaseURL: "http://x", Provider: "deepseek", UsageURL: "http://x/u", Billing: "pay-as-you-go"},
			"volcengine": {OpenAIBaseURL: "http://x", Provider: "volcengine"},
		},
	}
	m := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts()).Providers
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
		if m[name] == nil {
			t.Errorf("BuildProviders: %s is nil", name)
			continue
		}
		if got := fmt.Sprintf("%T", m[name]); got != want {
			t.Errorf("BuildProviders: %s instantiated as %s, want %s", name, got, want)
		}
	}
	// Verify QuotaFn is wired for each (non-nil Quota() returns a snapshot, not error)
	for _, name := range []string{"aqp", "codex", "zhipu", "deepseek", "volcengine"} {
		snap, err := m[name].Quota()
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
	built := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts()).Providers
	want := map[string]time.Duration{"aqp": 3 * time.Hour, "aqp-b": configdomain.DefaultAqpKeyTTL}
	for name, ttl := range want {
		refresher, ok := built[name].(provider.KeyRefresher)
		if !ok {
			t.Fatalf("provider %s (%T) is not a key refresher: the proxy's refresh loop would never replace its key", name, built[name])
		}
		if got := refresher.KeyTTL(); got != ttl {
			t.Errorf("provider %s key TTL = %v, want %v", name, got, ttl)
		}
	}
	if _, ok := built["zhipu"].(provider.KeyRefresher); ok {
		t.Error("zhipu (a static API key) is a key refresher: it must be left out of the refresh loop")
	}
	if configdomain.DefaultAqpKeyTTL != provider.DefaultAqpKeyTTL {
		t.Errorf("config default aqp key TTL = %v, provider default = %v: a provider built without the setting must refresh on the documented value", configdomain.DefaultAqpKeyTTL, provider.DefaultAqpKeyTTL)
	}
}

// TestBuildProviders_LogoutWired exercises each provider's LogoutFn closure
// (covers the switch-case lines that wire them). Logout on each is safe with
// temp HOME (cred files absent → idempotent remove).
func TestBuildProviders_LogoutWired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"aqp":        {OpenAIBaseURL: "http://x", Provider: "aqp", AqpMintURL: "http://x/mint"},
			"codex":      {OpenAIBaseURL: "http://x", Provider: "codex"},
			"zhipu":      {OpenAIBaseURL: "http://x", Provider: "zhipu"},
			"deepseek":   {OpenAIBaseURL: "http://x", Provider: "deepseek"},
			"volcengine": {OpenAIBaseURL: "http://x", Provider: "volcengine"},
		},
	}
	m := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts()).Providers
	for _, name := range []string{"aqp", "codex", "zhipu", "deepseek", "volcengine"} {
		if err := m[name].Logout(); err != nil {
			t.Errorf("%s Logout: %v", name, err)
		}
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
	m := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts()).Providers
	if m["good"] == nil {
		t.Error("good provider should be built")
	}
	if m["bad"] != nil {
		t.Error("bad provider should be skipped (nil)")
	}
}

// TestBuildProviders_QuotaFnWired: each plan provider's QuotaFn closure can be
// invoked. For providers whose Quota needs network/creds, the error path still
// exercises the wiring (covers the QuotaFn = ... lines).
func TestBuildProviders_QuotaFnWired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"aqp":        {OpenAIBaseURL: "http://x", Provider: "aqp", AqpMintURL: "http://x/mint"},
			"codex":      {OpenAIBaseURL: "http://x", Provider: "codex"},
			"zhipu":      {OpenAIBaseURL: "http://x", Provider: "zhipu", UsageURL: "http://127.0.0.1:1/u"},
			"deepseek":   {OpenAIBaseURL: "http://x", Provider: "deepseek", UsageURL: "http://127.0.0.1:1/u"},
			"volcengine": {OpenAIBaseURL: "http://x", Provider: "volcengine"},
		},
	}
	m := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts()).Providers
	// aqp provider Quota (no cred → BillingUnknown, no error).
	// (provider.Quota delegates to cfg.QuotaOrUnknown → QuotaFn.)
	for _, name := range []string{"aqp", "codex", "zhipu", "deepseek", "volcengine"} {
		if _, err := m[name].Quota(); err != nil {
			// Quota returns (snapshot, nil) even on failure (Err set in snapshot).
			t.Errorf("%s Quota: %v", name, err)
		}
	}
}

// TestBuildProviders_FetchModelsWired: volcengine's FetchModelsFn closure
// (ListArkAgentPlanModelIDs) errors cleanly without AK/SK (temp HOME).
func TestBuildProviders_FetchModelsWired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"volcengine": {OpenAIBaseURL: "http://x", Provider: "volcengine"},
		},
	}
	m := BuildProviders(cfg, accounts.NewStore(accounts.HomeDir()), testBuildOpts()).Providers
	if _, err := m["volcengine"].FetchModels(); err == nil {
		t.Error("volcengine FetchModels without AK/SK: want error, got nil")
	}
}

// keep provider import referenced.
var _ = provider.New

// --- codex Logout removes the oauth file (provider-owned since Phase 5) ---

func TestCodexProvider_Logout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cred := accounts.AuthFilePath("codex", "oauth_auth")
	os.MkdirAll(filepath.Dir(cred), 0o700)
	os.WriteFile(cred, []byte(`{}`), 0o600)

	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"codex": {Provider: "codex"}}}
	p := BuildOne(testBuildOpts(), "codex", cfg.Providers["codex"], accounts.Credentials{})
	if p == nil {
		t.Fatal("BuildOne codex returned nil")
	}
	if err := p.Logout(); err != nil {
		t.Fatalf("codex Logout: %v", err)
	}
	if _, err := os.Stat(cred); !os.IsNotExist(err) {
		t.Error("codex Logout did not remove the oauth_auth file")
	}
	// Idempotent: missing file is not an error.
	if err := p.Logout(); err != nil {
		t.Errorf("codex Logout (missing): want nil, got %v", err)
	}
}

// --- apikey Logout removes <name>_apikey.json (provider-owned since Phase 5) ---

func TestApiKeyProvider_Logout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cred := filepath.Join(home, ".model-proxy", "zhipu-work_apikey.json")
	os.MkdirAll(filepath.Dir(cred), 0o700)
	os.WriteFile(cred, []byte(`{}`), 0o600)

	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"zhipu-work": {Provider: "zhipu"},
	}}
	p := BuildOne(testBuildOpts(), "zhipu-work", cfg.Providers["zhipu-work"], accounts.Credentials{})
	if p == nil {
		t.Fatal("BuildOne zhipu-work returned nil")
	}
	if err := p.Logout(); err != nil {
		t.Fatalf("apikey Logout: %v", err)
	}
	if _, err := os.Stat(cred); !os.IsNotExist(err) {
		t.Error("apikey Logout did not remove the file")
	}
	if err := p.Logout(); err != nil {
		t.Errorf("apikey Logout (missing): want nil, got %v", err)
	}
}

// --- aqp Logout removes the oauth_auth file (provider-owned since Phase 5) ---

func TestAqpProvider_Logout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cred := accounts.AuthFilePath("aqp", "oauth_auth")
	os.MkdirAll(filepath.Dir(cred), 0o700)
	os.WriteFile(cred, []byte(`{}`), 0o600)
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"aqp": {Provider: "aqp"}}}
	p := BuildOne(testBuildOpts(), "aqp", cfg.Providers["aqp"], accounts.Credentials{})
	if p == nil {
		t.Fatal("BuildOne aqp returned nil")
	}
	if err := p.Logout(); err != nil {
		t.Fatalf("aqp Logout: %v", err)
	}
	if _, err := os.Stat(cred); !os.IsNotExist(err) {
		t.Error("aqp Logout did not remove the oauth_auth file")
	}
}

// testBuildOpts wires the production environment seams for root tests.
func testBuildOpts() BuildOptions {
	return BuildOptions{
		HomeDir:                  accounts.HomeDir(),
		CodexCLIVersion:          CodexCLIVersion,
		CodexCacheVersion:        CodexCacheVersion,
		ListArkAgentPlanModelIDs: ListArkAgentPlanModelIDs,
	}
}
