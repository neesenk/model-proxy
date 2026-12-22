package clitest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
)

func TestGrabStdout(t *testing.T) {
	out := GrabStdout(t, func() { os.Stdout.WriteString("captured") })
	if out != "captured" {
		t.Errorf("GrabStdout = %q, want captured", out)
	}
}

func TestWriteTempConfig(t *testing.T) {
	path := WriteTempConfig(t, "listen: x\n")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "listen: x\n" {
		t.Errorf("config body = %q", data)
	}
}

func TestPoolFixtures(t *testing.T) {
	dir := t.TempDir()
	SetPoolHome(t, dir)
	if os.Getenv("HOME") != dir {
		t.Fatalf("HOME = %q, want %q", os.Getenv("HOME"), dir)
	}
	WritePoolFile(t, "zhipu", "zhipu", "K1", "K2")
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Accounts) != 2 {
		t.Errorf("pool accounts = %d, want 2", len(pool.Accounts))
	}
}

func TestWriteZhipuPoolConfig(t *testing.T) {
	path := WriteZhipuPoolConfig(t, "https://usage.invalid/u")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "usage_url: https://usage.invalid/u") {
		t.Errorf("zhipu pool config missing usage_url:\n%s", data)
	}
}

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, 200, map[string]any{"ok": true})
	if ct := rec.Header().Get("content-type"); ct != "application/json" {
		t.Errorf("content-type = %q", ct)
	}
	var body map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body["ok"] {
		t.Errorf("body = %q: %v", rec.Body.String(), err)
	}
}

func TestMinimalConfigParses(t *testing.T) {
	cfg, err := configdomain.LoadConfigFromBytes("minimal.yaml", []byte(MinimalConfig))
	if err != nil {
		t.Fatalf("MinimalConfig failed to parse: %v", err)
	}
	if got := cfg.Providers["aqp"].Provider; got != "aqp" {
		t.Errorf("MinimalConfig aqp provider_id = %q, want %q", got, "aqp")
	}
	if !strings.Contains(MinimalConfig, "provider_id: aqp") {
		t.Error("MinimalConfig should describe the aqp fixture provider")
	}
}

func TestSeedProviderStoreFromConfig(t *testing.T) {
	home := t.TempDir()
	// Missing file or provider-less YAML is a no-op.
	SeedProviderStoreFromConfig(t, home, filepath.Join(home, "absent.yaml"))
	emptyCfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(emptyCfg, []byte("listen: 127.0.0.1:0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	SeedProviderStoreFromConfig(t, home, emptyCfg)
	if _, err := os.Stat(configdomain.ProviderStorePathUnder(home)); !os.IsNotExist(err) {
		t.Fatalf("empty config should not create store, stat err = %v", err)
	}

	// Valid YAML seeds provider.json; a second call leaves an existing store intact.
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(MinimalConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	SeedProviderStoreFromConfig(t, home, cfgPath)
	store, err := configdomain.LoadProviderStore(configdomain.ProviderStorePathUnder(home))
	if err != nil || store["aqp"].Provider != "aqp" {
		t.Fatalf("seeded store = (%+v, %v)", store, err)
	}
	SeedProviderStoreFromConfig(t, home, emptyCfg)
	if after, err := configdomain.LoadProviderStore(configdomain.ProviderStorePathUnder(home)); err != nil || after["aqp"].Provider != "aqp" {
		t.Fatalf("existing store must not be overwritten: (%+v, %v)", after, err)
	}
}

// TestSeedFreshModelsCatalog: the seeded cache must satisfy the production
// loader without a fetch — the endpoint counts any request that escapes.
func TestSeedFreshModelsCatalog(t *testing.T) {
	var fetches atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer source.Close()
	t.Setenv("MP_MODELSDEV_URL", source.URL)

	home := t.TempDir()
	SeedFreshModelsCatalog(t, home)
	if _, err := configdomain.LoadModelsCatalog(home, false); err != nil {
		t.Fatalf("seeded catalog rejected: %v", err)
	}
	if got := fetches.Load(); got != 0 {
		t.Fatalf("seeded catalog still fetched %d time(s)", got)
	}
}
