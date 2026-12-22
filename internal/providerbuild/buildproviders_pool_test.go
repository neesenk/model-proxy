package providerbuild

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
)

// buildproviders_pool_test.go covers the credential-pool unrolling and the
// guard known-secret collection at the BuildProviders level (no Proxy): pool
// fixtures go through accounts.Store on a temp HOME, assertions check the
// Build result maps and the credentials each virtual binds. All keys are
// synthetic.

func poolStore(t *testing.T) accounts.Store {
	t.Helper()
	return accounts.NewStore(accounts.HomeDir())
}

func writePool(t *testing.T, name, providerID string, keys ...string) {
	t.Helper()
	p := accounts.Pool{Version: 1}
	for _, k := range keys {
		c := accounts.Credentials{APIKey: k}
		p.Accounts = append(p.Accounts, accounts.Account{
			ID:      accounts.AccountID(providerID, c),
			Label:   k,
			APIKey:  k,
			AddedAt: "2026-07-08",
		})
	}
	if err := poolStore(t).Save(name, providerID, p); err != nil {
		t.Fatal(err)
	}
}

func poolConfig(providers ...string) *configdomain.Config {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{}}
	for _, id := range providers {
		cfg.Providers[id] = configdomain.Provider{OpenAIBaseURL: "http://x", Provider: id}
	}
	return cfg
}

// TestBuildProviders_UnrollsMultiAccountPool: a ≥2-account pool becomes sorted
// virtuals "name#<id>"; the parent is not a runnable key; each virtual binds
// its own key; the pool secrets join the guard sets.
func TestBuildProviders_UnrollsMultiAccountPool(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writePool(t, "zhipu", "zhipu", "KEY-A", "KEY-B", "KEY-C")

	built := BuildProviders(poolConfig("zhipu"), poolStore(t), testBuildOpts())
	if _, ok := built.Providers["zhipu"]; ok {
		t.Fatal("parent zhipu must not be a runnable provider key when pooled")
	}
	vids := built.PoolIndex["zhipu"]
	if len(vids) != 3 {
		t.Fatalf("poolIndex[zhipu] len = %d, want 3 (%v)", len(vids), vids)
	}
	if !sort.StringsAreSorted(vids) {
		t.Fatalf("poolIndex[zhipu] not sorted: %v", vids)
	}
	if len(built.Providers) != 3 {
		t.Fatalf("providers map len = %d, want 3", len(built.Providers))
	}
	if !built.Eligible["zhipu"] {
		t.Error("pooled zhipu must be eligible")
	}
	want := map[string]bool{"Bearer KEY-A": true, "Bearer KEY-B": true, "Bearer KEY-C": true}
	for _, vid := range vids {
		if built.ParentOf[vid] != "zhipu" {
			t.Errorf("parentOf[%s] = %q, want zhipu", vid, built.ParentOf[vid])
		}
		req := httptest.NewRequest(http.MethodGet, "http://x/m", nil)
		if err := built.Providers[vid].AuthHeaders(req); err != nil {
			t.Fatalf("virtual %s AuthHeaders: %v", vid, err)
		}
		tok := req.Header.Get("Authorization")
		if !want[tok] {
			t.Errorf("virtual %s injected %q, want one of Bearer KEY-A/B/C", vid, tok)
		}
		delete(want, tok)
	}
	if len(want) != 0 {
		t.Errorf("virtual keys not distinct, missing: %v", want)
	}
}

// TestBuildProviders_SingleEntryPluralPoolBindsVirtualKey: a 1-entry PLURAL
// pool (what `login` writes) unrolls to the virtual "name#<accountID>" like
// every other pool — the account id is the stable identity, so gaining or
// losing sibling accounts never rewrites this account's runtime key (and with
// it its usage/quota history attribution).
func TestBuildProviders_SingleEntryPluralPoolBindsVirtualKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writePool(t, "zhipu", "zhipu", "ONLY")

	built := BuildProviders(poolConfig("zhipu"), poolStore(t), testBuildOpts())
	if p := built.Providers["zhipu"]; p != nil {
		t.Fatal("parent zhipu must not be a runnable provider key when pooled")
	}
	id := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "ONLY"})
	vid := "zhipu#" + id
	p := built.Providers[vid]
	if p == nil {
		t.Fatalf("1-entry plural pool must bind its account under the virtual key %s", vid)
	}
	if vids := built.PoolIndex["zhipu"]; len(vids) != 1 || vids[0] != vid {
		t.Fatalf("poolIndex[zhipu] = %v, want [%s]", vids, vid)
	}
	if built.ParentOf[vid] != "zhipu" {
		t.Fatalf("parentOf[%s] = %q, want zhipu", vid, built.ParentOf[vid])
	}
	if !built.Eligible["zhipu"] {
		t.Error("1-entry plural pool must be eligible")
	}
	req := httptest.NewRequest(http.MethodGet, "http://x/m", nil)
	if err := p.AuthHeaders(req); err != nil {
		t.Fatalf("AuthHeaders: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer ONLY" {
		t.Errorf("Authorization = %q, want Bearer ONLY (bound in-memory)", got)
	}
}

// TestBuildProviders_EmptyPluralPoolDisablesProvider: an empty plural file is
// an authoritative credential tombstone.
func TestBuildProviders_EmptyPluralPoolDisablesProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writePool(t, "zhipu", "zhipu")

	built := BuildProviders(poolConfig("zhipu"), poolStore(t), testBuildOpts())
	if len(built.Providers) != 0 || len(built.PoolIndex) != 0 || built.Eligible["zhipu"] {
		t.Errorf("empty plural pool must disable the provider: %+v", built)
	}
}

// TestBuildProviders_UnreadablePoolDisablesProvider: a corrupt plural file is
// never downgraded to the legacy singular key.
func TestBuildProviders_UnreadablePoolDisablesProvider(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	credDir := filepath.Join(home, ".model-proxy")
	os.MkdirAll(credDir, 0o700)
	os.WriteFile(filepath.Join(credDir, "zhipu_apikeys.json"), []byte(`{not json`), 0o600)
	os.WriteFile(filepath.Join(credDir, "zhipu_apikey.json"), []byte(`{"api_key":"SOLO"}`), 0o600)

	built := BuildProviders(poolConfig("zhipu"), poolStore(t), testBuildOpts())
	if len(built.Providers) != 0 {
		t.Errorf("unreadable plural pool must disable the provider, got %v", built.Providers)
	}
}

// TestBuildProviders_StaticRequiresPluralPool: static is plural-only — with no
// pool file no unbound instance may exist.
func TestBuildProviders_StaticRequiresPluralPool(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	built := BuildProviders(poolConfig("static"), poolStore(t), testBuildOpts())
	if len(built.Providers) != 0 {
		t.Errorf("static without a plural pool must not be built, got %v", built.Providers)
	}
}

// TestHealthConfigFingerprint: stable per config content, order-independent,
// and changes when the provider set changes.
func TestHealthConfigFingerprint(t *testing.T) {
	a := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"b": {Provider: "zhipu", OpenAIBaseURL: "http://b"},
		"a": {Provider: "codex", OpenAIBaseURL: "http://a"},
	}}
	b := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"a": {Provider: "codex", OpenAIBaseURL: "http://a"},
		"b": {Provider: "zhipu", OpenAIBaseURL: "http://b"},
	}}
	c := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"a": {Provider: "codex", OpenAIBaseURL: "http://a"},
	}}
	fa, fb, fc := HealthConfigFingerprint(a), HealthConfigFingerprint(b), HealthConfigFingerprint(c)
	if fa != fb {
		t.Errorf("fingerprint must be map-order independent: %q vs %q", fa, fb)
	}
	if fa == fc {
		t.Error("fingerprint must change with the provider set")
	}
	if len(fa) != 16 {
		t.Errorf("fingerprint len = %d, want 16", len(fa))
	}
}

// TestBuildOpts wires the production seams against the process environment.
func TestBuildOpts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	opts := BuildOpts()
	if opts.codexCLIVersion == nil || opts.codexCacheVersion == nil || opts.ListArkAgentPlanModelIDs == nil {
		t.Error("BuildOpts must wire all three seams")
	}
}

// TestCodexCacheVersion reads the codex CLI's models cache under CODEX_HOME.
func TestCodexCacheVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if got := codexCacheVersion(); got != "" {
		t.Errorf("missing cache: got %q, want empty", got)
	}
	if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(`not-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := codexCacheVersion(); got != "" {
		t.Errorf("corrupt cache: got %q, want empty", got)
	}
	if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(`{"client_version":"1.2.3"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := codexCacheVersion(); got != "1.2.3" {
		t.Errorf("valid cache: got %q, want 1.2.3", got)
	}
}

// TestListArkAgentPlanModelIDs_Unreachable: with explicit AK/SK and an
// unreachable upstream the signed call errors out (no panic, no fake success).
func TestListArkAgentPlanModelIDs_Unreachable(t *testing.T) {
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := dead.Addr().String()
	_ = dead.Close()
	// Route through an explicit per-provider dead loopback proxy instead of
	// mutating HTTPS_PROXY (whose http.ProxyFromEnvironment sync.Once would
	// either ignore the env var and dial the internet or poison later tests).
	if _, err := ListArkAgentPlanModelIDs(context.Background(), "volcengine", "ak", "sk", "http://"+addr); err == nil {
		t.Error("unreachable upstream: want error, got nil")
	}
}

// fakeListSeam records the (provider|AK|SK|proxy_url) of each signed model-list
// call made through the BuildOptions seam. FetchModels runs synchronously, so no
// locking is needed.
type fakeListSeam struct {
	calls    int
	last     string
	proxyURL string
}

func (f *fakeListSeam) opts() BuildOptions {
	return BuildOptions{
		ListArkAgentPlanModelIDs: func(ctx context.Context, provName, ak, sk, proxyURL string) ([]string, error) {
			f.calls++
			f.last = provName + "|" + ak + "|" + sk
			f.proxyURL = proxyURL
			return []string{"model-a"}, nil
		},
	}
}

// TestBuildOne_Volcengine_FetchModels_PassesProviderProxyURL pins the wiring
// half of providers.<name>.proxy_url for the signed Ark model listing: the
// FetchModelsFn closure must hand the seam the provider's own proxy_url, so the
// real ListArkAgentPlanModelIDs sends the signed call through it like the
// provider's other account-maintenance calls (usage/quota/mint) — on the global
// chain alone, a provider reachable only through its proxy_url could not list
// its models.
func TestBuildOne_Volcengine_FetchModels_PassesProviderProxyURL(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	seam := &fakeListSeam{}
	cfg := poolConfig("volcengine")
	prov := cfg.Providers["volcengine"]
	prov.ProxyURL = "http://127.0.0.1:1"
	cfg.Providers["volcengine"] = prov
	p := BuildOne(seam.opts(), "volcengine", prov,
		accounts.Credentials{APIKey: "ark-1", AccessKey: "AKV", SecretKey: "SKV"})
	if p == nil {
		t.Fatal("BuildOne volcengine returned nil")
	}
	if _, err := p.FetchModels(context.Background()); err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if seam.calls != 1 || seam.proxyURL != prov.ProxyURL {
		t.Fatalf("seam got proxy_url %q (%d calls), want the provider's %q", seam.proxyURL, seam.calls, prov.ProxyURL)
	}
}

// TestBuildOne_Volcengine_FetchModels_UsesVirtualOwnCreds (A12 regression):
// the FetchModelsFn closure must sign with THIS virtual's bound AK/SK, not
// re-read the legacy single-account file (in a pooled setup that file is gone
// or archived as .migrated.bak, so the pre-fix path could never succeed for
// pooled virtuals).
func TestBuildOne_Volcengine_FetchModels_UsesVirtualOwnCreds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	seam := &fakeListSeam{}
	cfg := poolConfig("volcengine")
	p := BuildOne(seam.opts(), "volcengine", cfg.Providers["volcengine"],
		accounts.Credentials{APIKey: "ark-1", AccessKey: "AKV", SecretKey: "SKV"})
	if p == nil {
		t.Fatal("BuildOne volcengine returned nil")
	}
	ids, err := p.FetchModels(context.Background())
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if len(ids) != 1 || ids[0] != "model-a" {
		t.Errorf("ids=%v want the seam's [model-a]", ids)
	}
	if seam.calls != 1 || seam.last != "volcengine|AKV|SKV" {
		t.Errorf("seam calls=%d last=%q, want 1 call with volcengine|AKV|SKV", seam.calls, seam.last)
	}
}

// TestBuildOne_Volcengine_FetchModels_ChatOnlyNeedsAKSK (A12/A06 parity): a
// chat-only virtual (bound Ark key, no AK/SK) must report needs-AK/SK instead
// of signing with a legacy single-account file left on disk by a pre-pool
// login — its keys belong to a DIFFERENT account. The seam must never run.
func TestBuildOne_Volcengine_FetchModels_ChatOnlyNeedsAKSK(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	credDir := filepath.Join(home, ".model-proxy")
	os.MkdirAll(credDir, 0o700)
	os.WriteFile(filepath.Join(credDir, "volcengine_apikey.json"),
		[]byte(`{"api_key":"ark","access_key":"AKLEGACY-MARKER","secret_key":"SKLEGACY-MARKER"}`), 0o600)

	seam := &fakeListSeam{}
	cfg := poolConfig("volcengine")
	p := BuildOne(seam.opts(), "volcengine", cfg.Providers["volcengine"],
		accounts.Credentials{APIKey: "ark-chat-only"})
	if p == nil {
		t.Fatal("BuildOne volcengine returned nil")
	}
	_, err := p.FetchModels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "AK/SK") {
		t.Fatalf("chat-only FetchModels: err=%v, want needs-AK/SK error", err)
	}
	if strings.Contains(err.Error(), "AKLEGACY-MARKER") {
		t.Errorf("error must not carry the legacy file's access key marker: %q", err)
	}
	if seam.calls != 0 {
		t.Errorf("seam calls=%d, want 0 (chat-only virtual must not sign a model list)", seam.calls)
	}
}

// TestBuildOne_Volcengine_FetchModels_NilSeamIsNotConfigured is the regression
// for the unwired-seam nil call: AuthenticatedProvidersForHome builds with
// BuildOptions{} only (no ListArkAgentPlanModelIDs), and the
// FetchModelsFn closure called it unconditionally. A model fetch on such an
// instance must report not-configured, never panic.
func TestBuildOne_Volcengine_FetchModels_NilSeamIsNotConfigured(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := poolConfig("volcengine")
	p := BuildOne(BuildOptions{}, "volcengine", cfg.Providers["volcengine"],
		accounts.Credentials{APIKey: "ark-1", AccessKey: "AKV", SecretKey: "SKV"})
	if p == nil {
		t.Fatal("BuildOne volcengine returned nil")
	}
	_, err := p.FetchModels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("FetchModels with unwired seam: err=%v, want a not-configured error", err)
	}
}

// TestAuthenticatedProvidersForHome_VolcengineInstanceSafe pins the motivating
// path end to end: the auth-projection build (no signed-list seam) produces a
// volcengine instance whose model fetch degrades to an error instead of a
// nil-call panic.
func TestAuthenticatedProvidersForHome_VolcengineInstanceSafe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := poolStore(t).Save("volcengine", "volcengine", accounts.Pool{
		Version: 1,
		Accounts: []accounts.Account{{
			ID:        accounts.AccountID("volcengine", accounts.Credentials{APIKey: "ark-1"}),
			Label:     "v1",
			APIKey:    "ark-1",
			AccessKey: "AKV",
			SecretKey: "SKV",
			AddedAt:   "2026-07-08",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"volcengine": {OpenAIBaseURL: "http://x", Provider: "volcengine"},
	}}
	// The projection itself runs (build + AuthReady) without the seam.
	_ = AuthenticatedProvidersForHome(cfg, home)
	built := BuildProviders(cfg, accounts.NewStore(home), BuildOptions{})
	impl := built.Providers[built.PoolIndex["volcengine"][0]]
	if impl == nil {
		t.Fatal("volcengine was not built")
	}
	if _, err := impl.FetchModels(context.Background()); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("FetchModels: err=%v, want a not-configured error (no panic)", err)
	}
}

// TestListArkAgentPlanModelIDs_NoCreds: without AK/SK the listing is refused
// with the login hint before any request is built.
func TestListArkAgentPlanModelIDs_NoCreds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, err := ListArkAgentPlanModelIDs(context.Background(), "volcengine", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "AK/SK") {
		t.Errorf("no creds: err=%v want AK/SK error", err)
	}
}
