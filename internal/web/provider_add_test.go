package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
)

// newAddProviderHarness builds a service whose config ports resolve through
// the provider store (mirroring the daemon's effective view) plus an
// HTTP-upstream fake for the account-validation and models-preview paths.
func newAddProviderHarness(t *testing.T, upstream *httptest.Server) (*AdminService, *reloadSpy, string) {
	t.Helper()
	return newProviderHarnessWith(t, "listen: 127.0.0.1:8080\n", map[string]configdomain.Provider{
		"zhipu": {Provider: "zhipu", OpenAIBaseURL: upstream.URL, Models: []string{"glm-4.6"}},
	})
}

// newProviderHarnessYAML parses any inline providers: out of configYAML into
// provider.json and writes the remaining sections to config.yaml.
func newProviderHarnessYAML(t *testing.T, configYAML string) (*AdminService, *reloadSpy, string) {
	t.Helper()
	var providers map[string]configdomain.Provider
	if parsed, err := configdomain.LoadConfigFromBytes("fixture.yaml", []byte(configYAML)); err == nil && len(parsed.Providers) > 0 {
		providers = parsed.Providers
	}
	// Strip the inline providers: block from the test fixture YAML so
	// config.yaml matches the post-migration layout (providers live solely in
	// provider.json).
	cleaned, err := stripTestProvidersYAML(configYAML)
	if err != nil {
		t.Fatal(err)
	}
	return newProviderHarnessWith(t, cleaned, providers)
}

func newProviderHarnessWith(t *testing.T, configYAML string, providers map[string]configdomain.Provider) (*AdminService, *reloadSpy, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home) // the account store rides the process HOME seam
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(configYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(providers) > 0 {
		seedProviders(t, home, providers)
	}
	spy := &reloadSpy{}
	service := NewAdminService(Ports{
		ConfigFile: func() string { return cfgPath },
		HomeDir:    func() string { return home },
		Reload:     spy.fn(),
		Config: func() *configdomain.Config {
			cfg, err := configdomain.LoadEffectiveConfigFrom(cfgPath, configdomain.ProviderStorePathUnder(home))
			if err != nil {
				return &configdomain.Config{}
			}
			return cfg
		},
	})
	return service, spy, cfgPath
}

func stripTestProvidersYAML(raw string) (string, error) {
	lines := strings.Split(raw, "\n")
	var out []string
	skipping := false
	for _, line := range lines {
		if strings.HasPrefix(line, "providers:") {
			skipping = true
			continue
		}
		if skipping {
			if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
				continue
			}
			skipping = false
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), nil
}

func addProviderUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /models (account validation + preview) and probe legs all succeed.
		w.Write([]byte(`{"data":[{"id":"acme-m1"},{"id":"acme-m2"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestAddProviderStaticWithToken: a static definition with a token lands in
// the store, the yaml section is absorbed, and the token routes into the
// account store (never provider.json).
func TestAddProviderStaticWithToken(t *testing.T) {
	up := addProviderUpstream(t)
	service, spy, cfgPath := newAddProviderHarness(t, up)

	result, err := service.AddProvider(context.Background(), ProviderAddRequest{
		Name:          "acme",
		OpenAIBaseURL: up.URL + "/v1",
		UsageURL:      up.URL + "/v1/usage",
		Billing:       "pay-as-you-go",
		Token:         "sk-acme-test-key-123456",
		Models:        []string{"acme-m1"},
	})
	if err != nil {
		t.Fatalf("AddProvider: %v", err)
	}
	if result.Status != "added" || result.Name != "acme" {
		t.Fatalf("result = %+v", result)
	}
	if result.AccountID == "" {
		t.Fatalf("token must create an account: %+v", result)
	}
	if result.AccountWarning != "" || result.ReloadWarning != "" {
		t.Fatalf("warnings = %+v", result)
	}

	store := readProviderStore(t, service)
	entry, ok := store["acme"]
	if !ok || entry.Provider != "static" || entry.Billing != "pay-as-you-go" {
		t.Fatalf("store entry = %+v", store["acme"])
	}
	// The requested models ride into the persisted entry (store is re-read
	// from disk above), in the request's order.
	if got := entry.Models; len(got) != 1 || got[0] != "acme-m1" {
		t.Fatalf("store entry models = %v, want [acme-m1]", got)
	}
	if strings.Contains(string(readTestFile(t, storeJSONPath(t, service))), "sk-acme-test-key") {
		t.Fatal("TOKEN LEAKED INTO provider.json — red line 3 violation")
	}
	// The credential lives in the account pool file instead.
	pool := readTestFile(t, filepath.Join(service.homeDir(), ".model-proxy", "acme_apikeys.json"))
	if !strings.Contains(pool, "sk-acme-test-key-123456") {
		t.Fatalf("account pool missing the token:\n%s", maskSecrets(pool))
	}
	// The yaml fixture's zhipu block was absorbed and stripped in the same
	// mutation; the reload chain fired.
	body := readTestFile(t, cfgPath)
	if strings.Contains(body, "providers:") {
		t.Fatalf("yaml providers section must be stripped:\n%s", body)
	}
	if len(spy.calls) < 2 {
		t.Errorf("reload calls = %v, want at least the provider and account reloads", spy.calls)
	}
}

// TestAddProviderPresetBase: preset mode layers explicit fields over the
// template entry; the template's base URL and default models survive.
func TestAddProviderPresetBase(t *testing.T) {
	up := addProviderUpstream(t)
	service, _, _ := newAddProviderHarness(t, up)

	if _, err := service.AddProvider(context.Background(), ProviderAddRequest{
		Name:    "my-zhipu",
		Preset:  "zhipu",
		Billing: "pay-as-you-go",
	}); err != nil {
		t.Fatalf("AddProvider: %v", err)
	}
	store := readProviderStore(t, service)
	entry, ok := store["my-zhipu"]
	if !ok || entry.Provider != "zhipu" || entry.OpenAIBaseURL == "" {
		t.Fatalf("preset-based entry = %+v", entry)
	}
	if entry.Billing != "pay-as-you-go" {
		t.Errorf("explicit billing must override the template: %q", entry.Billing)
	}
	if len(entry.Models) == 0 {
		t.Error("preset default models must carry over")
	}
}

func TestAddProviderDuplicateIsConflict(t *testing.T) {
	up := addProviderUpstream(t)
	service, _, _ := newAddProviderHarness(t, up)
	_, err := service.AddProvider(context.Background(), ProviderAddRequest{Name: "zhipu", Preset: "zhipu"})
	if status := httpErrorStatus(t, err); status != http.StatusConflict {
		t.Fatalf("duplicate add status = %d, want 409 (err=%v)", status, err)
	}
}

func TestAddProviderRejectsInvalidEntry(t *testing.T) {
	up := addProviderUpstream(t)
	service, _, _ := newAddProviderHarness(t, up)
	before := readTestFile(t, storeJSONPath(t, service))
	_, err := service.AddProvider(context.Background(), ProviderAddRequest{Name: "broken"})
	if err == nil || !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("err = %v, want a base-URL validation error", err)
	}
	if after := readTestFile(t, storeJSONPath(t, service)); after != before {
		t.Fatal("rejected add must not modify the store")
	}
	_, err = service.AddProvider(context.Background(), ProviderAddRequest{Name: "x", Preset: "no-such"})
	if status := httpErrorStatus(t, err); status != http.StatusBadRequest {
		t.Fatalf("unknown preset status = %d, want 400", status)
	}
}

// TestPreviewProviderModelsFetchOnly: the preview fetches through the
// transient fields + token and persists NOTHING.
func TestPreviewProviderModelsFetchOnly(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"data":[{"id":"zz-2"},{"id":"zz-1"}]}`))
	}))
	t.Cleanup(srv.Close)
	service, _, _ := newAddProviderHarness(t, srv)
	before := readTestFile(t, storeJSONPath(t, service))

	models, err := service.PreviewProviderModels(context.Background(), ProviderModelsPreviewRequest{
		OpenAIBaseURL: srv.URL + "/v1",
		Token:         "sk-preview-token-123456",
	})
	if err != nil {
		t.Fatalf("PreviewProviderModels: %v", err)
	}
	if len(models) != 2 || models[0] != "zz-1" || models[1] != "zz-2" {
		t.Fatalf("models = %v, want sorted [zz-1 zz-2]", models)
	}
	if gotAuth != "Bearer sk-preview-token-123456" {
		t.Fatalf("preview auth = %q", gotAuth)
	}
	if after := readTestFile(t, storeJSONPath(t, service)); after != before {
		t.Fatal("preview must not modify the store")
	}
}

func TestPreviewProviderModelsRejections(t *testing.T) {
	up := addProviderUpstream(t)
	service, _, _ := newAddProviderHarness(t, up)
	ctx := context.Background()

	_, err := service.PreviewProviderModels(ctx, ProviderModelsPreviewRequest{})
	if status := httpErrorStatus(t, err); status != http.StatusBadRequest {
		t.Fatalf("no base URL status = %d, want 400", status)
	}
	_, err = service.PreviewProviderModels(ctx, ProviderModelsPreviewRequest{ProviderID: "codex", OpenAIBaseURL: "https://x/v1"})
	if err == nil || !strings.Contains(err.Error(), "OAuth") {
		t.Fatalf("codex preview err = %v, want the OAuth hint", err)
	}
	_, err = service.PreviewProviderModels(ctx, ProviderModelsPreviewRequest{ProviderID: "volcengine", OpenAIBaseURL: "https://x/v1"})
	if err == nil || !strings.Contains(err.Error(), "volcengine") {
		t.Fatalf("volcengine preview err = %v, want the AK/SK hint", err)
	}
}

func TestPreviewProviderModelsUpstreamErrorIsBadGateway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	service, _, _ := newAddProviderHarness(t, srv)
	_, err := service.PreviewProviderModels(context.Background(), ProviderModelsPreviewRequest{OpenAIBaseURL: srv.URL + "/v1"})
	if status := httpErrorStatus(t, err); status != http.StatusBadGateway {
		t.Fatalf("upstream 404 status = %d, want 502 (err=%v)", status, err)
	}
}

func storeJSONPath(t *testing.T, service *AdminService) string {
	t.Helper()
	return configdomain.ProviderStorePathUnder(service.homeDir())
}

// maskSecrets keeps credential values out of test FAILURE output (red line 3
// applies to logs and dumps, not to in-memory comparisons).
func maskSecrets(s string) string {
	if len(s) > 40 {
		return s[:20] + "…" + "(masked)"
	}
	return "(masked)"
}

// TestDeleteProviderZeroAccounts: a provider with no accounts leaves the
// store (the yaml-defined fixture is absorbed and stripped in the same
// mutation), the daemon reloads, and the account projection no longer lists
// it — the Accounts sidebar and Status page read that same effective set.
func TestDeleteProviderZeroAccounts(t *testing.T) {
	up := addProviderUpstream(t)
	service, spy, cfgPath := newAddProviderHarness(t, up)
	// Deleting the only provider is refused by the effective-config validation
	// (a daemon needs at least one provider) and leaves everything intact.
	if _, err := service.DeleteProvider(context.Background(), "zhipu"); err == nil || !strings.Contains(err.Error(), "no providers configured") {
		t.Fatalf("last-provider delete err = %v, want the validation refusal", err)
	}
	if _, ok := service.providerConfig("zhipu"); !ok {
		t.Fatal("refused delete must keep the provider")
	}
	if _, err := service.AddProvider(context.Background(), ProviderAddRequest{
		Name: "acme", OpenAIBaseURL: up.URL + "/v1", Models: []string{"acme-m1"},
	}); err != nil {
		t.Fatalf("AddProvider: %v", err)
	}
	reloads := len(spy.calls)

	result, err := service.DeleteProvider(context.Background(), "zhipu")
	if err != nil {
		t.Fatalf("DeleteProvider: %v", err)
	}
	if result.Warning != "" {
		t.Fatalf("warning = %q, want none", result.Warning)
	}
	if _, ok := readProviderStore(t, service)["zhipu"]; ok {
		t.Fatal("deleted provider must leave the store")
	}
	if body := readTestFile(t, cfgPath); strings.Contains(body, "zhipu") {
		t.Fatalf("yaml providers section must be stripped, not left to resurrect the entry:\n%s", body)
	}
	if _, ok := service.providerConfig("zhipu"); ok {
		t.Fatal("effective provider set still resolves the deleted provider")
	}
	if len(spy.calls) != reloads+1 {
		t.Fatalf("reload calls = %v, want exactly one for the delete", spy.calls[reloads:])
	}
}

// TestDeleteProviderRejections: a provider that still owns an account is a
// 409 (the credential must never be orphaned by a stale UI), an unknown name
// is a 404, and neither touches the store or reloads.
func TestDeleteProviderRejections(t *testing.T) {
	up := addProviderUpstream(t)
	service, spy, _ := newAddProviderHarness(t, up)
	if _, err := service.AddProvider(context.Background(), ProviderAddRequest{
		Name:          "acme",
		OpenAIBaseURL: up.URL + "/v1",
		UsageURL:      up.URL + "/v1/usage",
		Token:         "sk-acme-test-key-123456",
		Models:        []string{"acme-m1"},
	}); err != nil {
		t.Fatalf("AddProvider: %v", err)
	}
	reloads := len(spy.calls)

	_, err := service.DeleteProvider(context.Background(), "acme")
	if status := httpErrorStatus(t, err); status != http.StatusConflict {
		t.Fatalf("delete with accounts status = %d, want 409 (err=%v)", status, err)
	}
	if !strings.Contains(err.Error(), "1 account(s)") {
		t.Fatalf("conflict message = %q, want the account count", err.Error())
	}
	if _, ok := readProviderStore(t, service)["acme"]; !ok {
		t.Fatal("rejected delete must keep the provider")
	}

	_, err = service.DeleteProvider(context.Background(), "no-such")
	if status := httpErrorStatus(t, err); status != http.StatusNotFound {
		t.Fatalf("unknown provider status = %d, want 404 (err=%v)", status, err)
	}
	_, err = service.DeleteProvider(context.Background(), "  ")
	if status := httpErrorStatus(t, err); status != http.StatusBadRequest {
		t.Fatalf("blank name status = %d, want 400 (err=%v)", status, err)
	}
	if len(spy.calls) != reloads {
		t.Fatalf("rejected deletes must not reload: calls %v", spy.calls[reloads:])
	}
}

// routedDeleteYAML: provider "gone" is targeted by a list-form route that
// keeps another target, a map-form route (compact + map target forms), and a
// route whose ONLY target it is.
func routedDeleteYAML(url, extra string) string {
	return `listen: 127.0.0.1:8080
providers:
  zhipu: {provider_id: zhipu, openai_base_url: ` + url + `, models: [glm-4.6]}
  gone: {provider_id: static, openai_base_url: ` + url + `/v1, models: [m1]}
routes:
  mixed:
    - zhipu/glm-4.6 # zhipu stays
    - gone/m1
  mapped: {strategy: load_balance, targets: [{provider: gone, model: m1}, zhipu/glm-4.6]}
  only-gone:
    - gone/m1
` + extra
}

// TestDeleteProviderPrunesRoutes is the regression for "route X target N:
// provider not defined": deleting a provider still referenced by explicit
// routes strips those targets (comments on the survivors kept), removes the
// route left empty, and reports both lists.
func TestDeleteProviderPrunesRoutes(t *testing.T) {
	up := addProviderUpstream(t)
	service, spy, cfgPath := newProviderHarnessYAML(t, routedDeleteYAML(up.URL, ""))

	result, err := service.DeleteProvider(context.Background(), "gone")
	if err != nil {
		t.Fatalf("DeleteProvider: %v", err)
	}
	if strings.Join(result.RoutesUpdated, ",") != "mapped,mixed" || strings.Join(result.RoutesRemoved, ",") != "only-gone" {
		t.Fatalf("routes updated=%v removed=%v, want [mapped mixed] / [only-gone]", result.RoutesUpdated, result.RoutesRemoved)
	}
	if _, ok := service.providerConfig("gone"); ok {
		t.Fatal("deleted provider still resolves")
	}
	if len(spy.calls) != 1 {
		t.Fatalf("reload calls = %v, want exactly one", spy.calls)
	}
	body := readTestFile(t, cfgPath)
	if strings.Contains(body, "gone") {
		t.Fatalf("config.yaml still references the deleted provider:\n%s", body)
	}
	if !strings.Contains(body, "# zhipu stays") {
		t.Fatalf("surviving target lost its comment:\n%s", body)
	}
	cfg := service.ports.Config()
	if len(cfg.Routes["mixed"]) != 1 || cfg.Routes["mixed"][0].Provider != "zhipu" {
		t.Fatalf("mixed = %+v, want only zhipu/glm-4.6", cfg.Routes["mixed"])
	}
	if len(cfg.Routes["mapped"]) != 1 || cfg.Routes["mapped"][0].Provider != "zhipu" {
		t.Fatalf("mapped = %+v, want only zhipu/glm-4.6", cfg.Routes["mapped"])
	}
	if cfg.RouteStrategies["mapped"] != configdomain.RouteStrategyLoadBalance {
		t.Fatalf("mapped strategy = %q, the declaration must survive the prune", cfg.RouteStrategies["mapped"])
	}
	if _, ok := cfg.Routes["only-gone"]; ok {
		t.Fatal("a route left without targets must be removed")
	}
}

// TestDeleteProviderRollsBackBothFiles: once the route prune is on disk, a
// later refusal (a route_policy reference the prune does not rewrite) or a
// reload that did not apply restores config.yaml byte-for-byte and keeps the
// provider — never half a delete.
func TestDeleteProviderRollsBackBothFiles(t *testing.T) {
	up := addProviderUpstream(t)
	t.Run("validation refusal", func(t *testing.T) {
		mcpBlock := "mcp:\n  srv:\n    url: https://mcp.example.com/mcp\n    provider: gone\n"
		service, spy, cfgPath := newProviderHarnessYAML(t, routedDeleteYAML(up.URL, mcpBlock))
		original := readTestFile(t, cfgPath)
		if _, ok := service.ports.Config().MCP["srv"]; !ok {
			t.Fatal("fixture must be a valid config carrying the mcp block before the delete")
		}
		_, err := service.DeleteProvider(context.Background(), "gone")
		if err == nil || !strings.Contains(err.Error(), "mcp") {
			t.Fatalf("err = %v, want the mcp refusal", err)
		}
		if got := readTestFile(t, cfgPath); got != original {
			t.Fatalf("config.yaml not restored:\n%s", got)
		}
		if _, ok := service.providerConfig("gone"); !ok {
			t.Fatal("refused delete must keep the provider")
		}
		if len(spy.calls) != 0 {
			t.Fatalf("refused delete must not reload: %v", spy.calls)
		}
	})
	t.Run("reload failure", func(t *testing.T) {
		service, spy, cfgPath := newProviderHarnessYAML(t, routedDeleteYAML(up.URL, ""))
		original := readTestFile(t, cfgPath)
		spy.err = errors.New("reload exploded")
		if _, err := service.DeleteProvider(context.Background(), "gone"); err == nil || !strings.Contains(err.Error(), "reload exploded") {
			t.Fatalf("err = %v, want the reload failure", err)
		}
		if got := readTestFile(t, cfgPath); got != original {
			t.Fatalf("config.yaml not restored after the failed reload:\n%s", got)
		}
		if _, ok := service.providerConfig("gone"); !ok {
			t.Fatal("failed reload must roll the store back to keep the provider")
		}
	})
}

// TestDeleteProviderAccountReadFailure: an unreadable account store must fail
// closed before either file is written. Treating the error as an empty account
// list would delete a provider while its credentials still exist on disk.
func TestDeleteProviderAccountReadFailure(t *testing.T) {
	up := addProviderUpstream(t)
	service, spy, cfgPath := newProviderHarnessYAML(t, routedDeleteYAML(up.URL, ""))
	original := readTestFile(t, cfgPath)
	poolPath := accounts.NewStore(accounts.HomeDir()).PoolPath("gone")
	if err := os.MkdirAll(filepath.Dir(poolPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poolPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := service.DeleteProvider(context.Background(), "gone")
	if status := httpErrorStatus(t, err); status != http.StatusInternalServerError {
		t.Fatalf("account-store read failure status = %d, want 500 (err=%v)", status, err)
	}
	if !strings.Contains(err.Error(), "cannot verify provider") {
		t.Fatalf("error = %q, want the account-verification failure", err)
	}
	if _, ok := service.providerConfig("gone"); !ok {
		t.Fatal("failed account read must keep the provider")
	}
	if got := readTestFile(t, cfgPath); got != original {
		t.Fatalf("failed account read changed config.yaml:\n%s", got)
	}
	if len(spy.calls) != 0 {
		t.Fatalf("refused delete must not reload: %v", spy.calls)
	}
}

// TestDeleteProviderOAuthPoolReadFailure covers a corrupt OAuth pool file:
// DeleteProvider must fail closed rather than treating it as empty.
func TestDeleteProviderOAuthPoolReadFailure(t *testing.T) {
	up := addProviderUpstream(t)
	service, spy, _ := newProviderHarnessYAML(t, `listen: 127.0.0.1:8080
providers:
  zhipu: {provider_id: zhipu, openai_base_url: `+up.URL+`, models: [glm-4.6]}
  oauth: {provider_id: aqp, anthropic_base_url: `+up.URL+`}
`)
	path := accounts.NewStore(accounts.HomeDir()).PoolPath("oauth")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := service.DeleteProvider(context.Background(), "oauth")
	if status := httpErrorStatus(t, err); status != http.StatusInternalServerError {
		t.Fatalf("OAuth pool read failure status = %d, want 500 (err=%v)", status, err)
	}
	if _, ok := service.providerConfig("oauth"); !ok {
		t.Fatal("OAuth pool read failure must keep the provider")
	}
	if len(spy.calls) != 0 {
		t.Fatalf("refused delete must not reload: %v", spy.calls)
	}
}

// deleteStalledPastPrecheck runs DeleteProvider(name) so that it reaches the
// config lock only after rival ran under that lock. The pre-check reads the
// live provider set and account store WITHOUT the lock, so rival is the
// competing writer that changes the world between that read and the locked
// mutation. The handoff is the Ports.ConfigFile port: DeleteProvider consults
// it exactly once, after its pre-check and immediately before acquiring the
// lock. The interleaving is therefore fixed by channels, never by time.
func deleteStalledPastPrecheck(t *testing.T, service *AdminService, cfgPath, name string, rival func() error) (ProviderDeleteResult, error) {
	t.Helper()
	checked := make(chan struct{})
	configFile := service.ports.ConfigFile
	service.ports.ConfigFile = func() string {
		select {
		case <-checked:
		default:
			close(checked)
		}
		return configFile()
	}
	// A hang guard only: the verdict never depends on this budget.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	held := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- configdomain.WithConfigLockContext(ctx, cfgPath, func() error {
			close(held)
			select {
			case <-checked:
			case <-ctx.Done():
				return ctx.Err()
			}
			return rival()
		})
	}()
	select {
	case <-held:
	case err := <-holderDone:
		t.Fatalf("the competing writer could not take the config lock: %v", err)
	case <-ctx.Done():
		t.Fatal("the config lock was never taken")
	}
	type outcome struct {
		result ProviderDeleteResult
		err    error
	}
	deleterDone := make(chan outcome, 1)
	go func() {
		result, err := service.DeleteProvider(ctx, name)
		deleterDone <- outcome{result: result, err: err}
	}()
	if err := <-holderDone; err != nil {
		t.Fatalf("the competing writer failed: %v", err)
	}
	select {
	case got := <-deleterDone:
		return got.result, got.err
	case <-ctx.Done():
		t.Fatal("DeleteProvider never returned")
	}
	return ProviderDeleteResult{}, nil
}

// TestDeleteProviderRechecksUnderTheLock: the pre-check runs without the
// lock, so the provider set and the account store can change before the
// locked mutation. The re-check inside the lock refuses a delete whose
// pre-check is already stale — it must neither report success for a provider
// someone else removed, nor orphan a credential that landed after the
// pre-check.
func TestDeleteProviderRechecksUnderTheLock(t *testing.T) {
	up := addProviderUpstream(t)

	t.Run("provider removed by a competing delete", func(t *testing.T) {
		service, spy, cfgPath := newAddProviderHarness(t, up)
		if _, err := service.AddProvider(context.Background(), ProviderAddRequest{
			Name: "acme", OpenAIBaseURL: up.URL + "/v1", Models: []string{"acme-m1"},
		}); err != nil {
			t.Fatalf("AddProvider: %v", err)
		}
		original := readTestFile(t, cfgPath)
		reloads := len(spy.calls)

		_, err := deleteStalledPastPrecheck(t, service, cfgPath, "acme", func() error {
			// The competing delete owns the lock first. No route names acme,
			// so dropping it from the store is its whole mutation.
			return configdomain.MutateProvidersContextUnderLock(context.Background(), cfgPath, configdomain.ProviderStorePathUnder(service.homeDir()),
				func(providers map[string]configdomain.Provider) error {
					delete(providers, "acme")
					return nil
				})
		})
		if status := httpErrorStatus(t, err); status != http.StatusNotFound {
			t.Fatalf("delete that lost the race: status = %d, want 404 (err=%v)", status, err)
		}
		store := readProviderStore(t, service)
		if _, ok := store["acme"]; ok {
			t.Fatal("acme must stay deleted by the competing writer")
		}
		if _, ok := store["zhipu"]; !ok {
			t.Fatal("the competing delete must leave the other provider alone")
		}
		if got := readTestFile(t, cfgPath); got != original {
			t.Fatalf("a refused delete changed config.yaml:\n%s", got)
		}
		if len(spy.calls) != reloads {
			t.Fatalf("a delete that lost the race must not reload: %v", spy.calls[reloads:])
		}
	})

	t.Run("account landed before the lock", func(t *testing.T) {
		service, spy, cfgPath := newProviderHarnessYAML(t, routedDeleteYAML(up.URL, ""))
		original := readTestFile(t, cfgPath)
		reloads := len(spy.calls)

		_, err := deleteStalledPastPrecheck(t, service, cfgPath, "gone", func() error {
			// AddAccount takes the pool lock, not the config lock: a
			// concurrent credential add lands while the delete waits.
			_, err := service.AddAccount(context.Background(), "gone", AccountInput{APIKey: "sk-gone-race-key-123456"})
			return err
		})
		if status := httpErrorStatus(t, err); status != http.StatusConflict {
			t.Fatalf("stale delete: status = %d, want 409 (err=%v)", status, err)
		}
		if !strings.Contains(err.Error(), "1 account(s)") {
			t.Fatalf("conflict message = %q, want the account count", err.Error())
		}
		// The route prune is written before the store mutation runs, so the
		// refusal must roll config.yaml back byte for byte.
		if got := readTestFile(t, cfgPath); got != original {
			t.Fatalf("route prune not rolled back after the in-lock refusal:\n%s", got)
		}
		// The fixture defines "gone" in config.yaml's providers block, so the
		// effective set (yaml + store) is where "kept" is observable.
		entry, ok := service.providerConfig("gone")
		if !ok {
			t.Fatal("a refused delete must keep the provider — its new account must not be orphaned")
		}
		list, _, err := providerAccountList("gone", entry)
		if err != nil || len(list) != 1 {
			t.Fatalf("accounts after the refused delete = %v (err=%v), want the one that landed", list, err)
		}
		// AddAccount's own reload, and nothing from the refused delete.
		if len(spy.calls) != reloads+1 {
			t.Fatalf("reload calls = %v, want exactly the account add's", spy.calls[reloads:])
		}
		// Witness that the refusal came from UNDER the lock, not from the
		// pre-check: only the locked yaml rewrite takes a backup, and the
		// fixture directory started without one.
		backups, err := filepath.Glob(filepath.Join(filepath.Dir(cfgPath), ".model-proxy", "back", "config.yaml.*.bak"))
		if err != nil || len(backups) != 1 {
			t.Fatalf("config backups = %v (err=%v), want exactly the prune's", backups, err)
		}
	})
}
