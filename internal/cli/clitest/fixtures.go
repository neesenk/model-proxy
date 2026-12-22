package clitest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
)

// GrabStdout captures everything written to os.Stdout during fn.
func GrabStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		defer r.Close()
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	var out string
	var read bool
	defer func() {
		os.Stdout = orig
		_ = w.Close()
		if !read {
			<-done
		}
	}()
	fn()
	os.Stdout = orig
	_ = w.Close()
	out = <-done
	read = true
	return out
}

// SeedProviderStoreFromConfig seeds <home>/.model-proxy/provider.json from any
// inline providers: block in cfgPath if provider.json does not already exist.
// Test-only bridge so CLI test fixtures can describe listen+providers+routes in
// one YAML string while production reads providers exclusively from provider.json.
func SeedProviderStoreFromConfig(t *testing.T, home, cfgPath string) {
	t.Helper()
	storePath := configdomain.ProviderStorePathUnder(home)
	if _, err := os.Stat(storePath); err == nil {
		return
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return
	}
	cfg, err := configdomain.LoadConfigFromBytes(cfgPath, data)
	if err != nil || len(cfg.Providers) == 0 {
		return
	}
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := configdomain.SaveProviderStore(storePath, cfg.Providers); err != nil {
		t.Fatal(err)
	}
}

// WriteTempConfig writes a YAML config body into a temp dir. When the fixture
// carries an inline providers: block, it also seeds <HOME>/.model-proxy/provider.json
// (isolating HOME into a temp dir first if the test has not already done so) so
// in-process CLI tests see those providers under the provider.json-only contract.
func WriteTempConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := configdomain.LoadConfigFromBytes(path, []byte(body)); err == nil && len(cfg.Providers) > 0 {
		home := os.Getenv("HOME")
		if home == "" || !strings.HasPrefix(filepath.Clean(home), filepath.Clean(os.TempDir())) {
			home = t.TempDir()
			SetPoolHome(t, home)
		}
		storePath := configdomain.ProviderStorePathUnder(home)
		if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := configdomain.SaveProviderStore(storePath, cfg.Providers); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// SetPoolHome isolates account storage for CLI tests.
func SetPoolHome(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".model-proxy"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
}

// WritePoolFile writes a plural credential pool for `name` with the given keys.
func WritePoolFile(t *testing.T, name, providerID string, keys ...string) {
	t.Helper()
	pool := accounts.Pool{Version: 1}
	for _, key := range keys {
		pool.Accounts = append(pool.Accounts, accounts.Account{
			ID:    accounts.AccountID(providerID, accounts.Credentials{APIKey: key}),
			Label: key, APIKey: key, AddedAt: "2026-07-08",
		})
	}
	if err := accounts.NewStore(accounts.HomeDir()).Save(name, providerID, pool); err != nil {
		t.Fatal(err)
	}
}

// WriteZhipuPoolConfig writes a one-provider config with a custom usage_url.
func WriteZhipuPoolConfig(t *testing.T, usageURL string) string {
	t.Helper()
	return WriteTempConfig(t, fmt.Sprintf(`listen: 127.0.0.1:15721
providers:
  zhipu:
    openai_base_url: https://zhipu.invalid/api/paas/v4
    provider_id: zhipu
    usage_url: %s
routes: {}
`, usageURL))
}

// WriteJSON responds with v encoded as JSON at the given status (httptest
// daemon stubs for the Do* command cores).
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// MinimalConfig is the shared one-provider CLI fixture.
const MinimalConfig = `listen: 127.0.0.1:15721
providers:
  aqp:
    openai_base_url: https://example.invalid/compass-api/v1
    anthropic_base_url: https://example.invalid/compass-api
    provider_id: aqp
    aqp_mint_url: https://example.invalid/api/v1/cqp/ccswitch/api_key/get_or_generate
    models:
      - glm-5.2
routes:
  glm-5.2:
    - {provider: aqp, model: glm-5.2, priority: 1}
`

// SeedFreshModelsCatalog writes a models.dev cache under home that production
// accepts as current, so nothing the test starts fetches the catalog. The
// loader refetches when the file is misnamed, older than the TTL or holds no
// model, hence the placeholder entry.
func SeedFreshModelsCatalog(t *testing.T, home string) {
	t.Helper()
	path := configdomain.ModelsCatalogPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"fetched_at":"` + time.Now().Format(time.RFC3339) + `","by_name":{"offline-placeholder":{}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
