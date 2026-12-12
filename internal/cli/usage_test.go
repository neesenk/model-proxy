package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"model-proxy/internal/accounts"
	"model-proxy/internal/cli/clitest"
)

// TestCLI_UsageSingleAccount covers the composition-root branch that dispatches
// Usage per pool account (a one-account plural pool builds one bound
// implementation for that account). Provider-specific fetch, parse, and
// display behavior belongs to provider/*_test.go.
func TestCLI_UsageSingleAccount(t *testing.T) {
	seenAuth := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"success":true,"data":{"level":"GLM Coding Plan","limits":[` +
			`{"type":"TOKENS_LIMIT","unit":6,"percentage":70,"nextResetTime":1750000000000,` +
			`"usage":200000,"currentValue":140000,"remaining":60000}]}}`))
	}))
	defer srv.Close()

	clitest.SetPoolHome(t, t.TempDir())
	clitest.WritePoolFile(t, "zhipu", "zhipu", "SINGLE-KEY")
	cfgPath := clitest.WriteZhipuPoolConfig(t, srv.URL)

	out := clitest.GrabStdout(t, func() {
		RunUsage([]string{"zhipu", "--config", cfgPath})
	})

	select {
	case got := <-seenAuth:
		if got != "Bearer SINGLE-KEY" {
			t.Fatalf("Authorization=%q, want %q", got, "Bearer SINGLE-KEY")
		}
	default:
		t.Fatal("single-account usage did not call the provider")
	}
	for _, want := range []string{"zhipu", "GLM Coding Plan", "Weekly tokens"} {
		if !strings.Contains(out, want) {
			t.Errorf("single-account usage missing %q:\n%s", want, out)
		}
	}
}

func TestCLI_UsageUnknownProvider(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	_, stderr, code := clitest.RunCLI(t, "usage", cfg, "nope")
	if code == 0 {
		t.Error("usage nope: exit=0 want non-zero")
	}
	if !strings.Contains(stderr, "unknown provider") {
		t.Errorf("usage nope stderr missing 'unknown provider':\n%s", stderr)
	}
}

func TestCLI_UsageNotLoggedIn(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	// HOME is isolated by runCLI → no aqp_oauth_auth.json exists.
	stdout, _, code := clitest.RunCLI(t, "usage", cfg, "aqp")
	if code != 0 {
		t.Fatalf("usage aqp (not logged in) exit=%d want 0", code)
	}
	if !strings.Contains(stdout, "Not logged in") {
		t.Errorf("usage aqp stdout missing 'Not logged in':\n%s", stdout)
	}
}

func TestCLI_UsageAllNotLoggedIn(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	stdout, _, code := clitest.RunCLI(t, "usage", cfg)
	if code != 0 {
		t.Fatalf("usage (all, not logged in) exit=%d want 0", code)
	}
	if !strings.Contains(stdout, "Not logged in") {
		t.Errorf("usage (all) stdout missing 'Not logged in':\n%s", stdout)
	}
	// clitest.MinimalConfig has a single provider → NO divider (dividers separate
	// multiple blocks; never before the first/only).
	if strings.Contains(stdout, "────────") {
		t.Errorf("single-provider usage should have no divider:\n%s", stdout)
	}
}

// TestCLI_UsageAllDividersBetweenOnly: `usage` (no arg) with N providers prints
// a divider BETWEEN blocks only — exactly N-1 dividers, none at the very start.
func TestCLI_UsageAllDividersBetweenOnly(t *testing.T) {
	body := "listen: 127.0.0.1:0\nproviders:\n  alpha:\n    provider_id: zhipu\n    openai_base_url: http://x\n  beta:\n    provider_id: deepseek\n    openai_base_url: http://x\n"
	cfg := clitest.WriteTempConfig(t, body)
	stdout, _, code := clitest.RunCLI(t, "usage", cfg)
	if code != 0 {
		t.Fatalf("usage (all) exit=%d", code)
	}
	// Two providers, neither logged in → exactly 1 divider between them.
	if c := strings.Count(stdout, UsageDivider); c != 1 {
		t.Errorf("want exactly 1 divider between 2 providers, got %d:\n%s", c, stdout)
	}
	// Must not start with the divider.
	if strings.HasPrefix(strings.TrimLeft(stdout, "\n"), UsageDivider) {
		t.Errorf("usage output should not start with a divider:\n%s", stdout)
	}
}

// Test: `usage zhipu` with a 2-account pool iterates each account, printing a
// per-account header (label + masked id) and dispatching one usage fetch per
// account with THAT account's API key (captured by the httptest.Server).
func TestCLI_UsagePoolPrintsAllAccounts(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	var mu sync.Mutex
	var seenKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenKeys = append(seenKeys, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(200)
		w.Write([]byte(`{}`)) // parseZhipuQuota returns nil → no quota body
	}))
	defer srv.Close()

	clitest.WritePoolFile(t, "zhipu", "zhipu", "K1", "K2")
	cfgPath := clitest.WriteZhipuPoolConfig(t, srv.URL)

	out := clitest.GrabStdout(t, func() { RunUsage([]string{"zhipu", "--config", cfgPath}) })

	// Each account's key was sent (proves per-account cred dispatch, not a
	// single shared key).
	want := map[string]bool{"Bearer K1": true, "Bearer K2": true}
	seen := map[string]bool{}
	for _, k := range seenKeys {
		if want[k] {
			seen[k] = true
		}
	}
	if len(seen) != 2 {
		t.Errorf("per-account keys not both sent; got %v want %v", seenKeys, want)
	}

	// Per-account headers: each label + masked id appears.
	id1 := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "K1"})
	id2 := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "K2"})
	if !strings.Contains(out, "K1") {
		t.Errorf("output missing K1 label:\n%s", out)
	}
	if !strings.Contains(out, "K2") {
		t.Errorf("output missing K2 label:\n%s", out)
	}
	if m := accounts.Mask(id1); !strings.Contains(out, m) {
		t.Errorf("output missing masked id for K1 (%q):\n%s", m, out)
	}
	if m := accounts.Mask(id2); !strings.Contains(out, m) {
		t.Errorf("output missing masked id for K2 (%q):\n%s", m, out)
	}
	// Two account blocks → at least two divider lines.
	if c := strings.Count(out, "───"); c < 2 {
		t.Errorf("want >=2 divider blocks, got %d:\n%s", c, out)
	}
}

// Test: `usage` (no provider) with a 2-account zhipu pool shows each account
// under the parent provider — the all-providers path must not skip pooled
// parents (regression: buildProviders[ parent ] is nil for pooled providers).
func TestCLI_UsageAllProvidersWithPool(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	clitest.WritePoolFile(t, "zhipu", "zhipu", "K1", "K2")
	cfgPath := clitest.WriteZhipuPoolConfig(t, srv.URL)

	out := clitest.GrabStdout(t, func() { RunUsage([]string{"--config", cfgPath}) })

	if !strings.Contains(out, "K1") || !strings.Contains(out, "K2") {
		t.Errorf("all-providers usage missing pool account labels:\n%s", out)
	}
	if c := strings.Count(out, "───"); c < 2 {
		t.Errorf("want >=2 divider blocks, got %d:\n%s", c, out)
	}
}
