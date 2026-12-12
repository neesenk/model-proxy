package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
)

// TestConfigPath_LookupOrder verifies the lookup order:
// --config flag > ~/.model-proxy/config.yaml > ./config.yaml.
func TestConfigPath_LookupOrder(t *testing.T) {
	// 1. explicit flag wins over everything.
	got := ConfigPath([]string{"--config", "/explicit.yaml"})
	if got != "/explicit.yaml" {
		t.Errorf("flag: got %q", got)
	}
	got = ConfigPath([]string{"--config=/explicit2.yaml"})
	if got != "/explicit2.yaml" {
		t.Errorf("flag=: got %q", got)
	}

	// 2. user-level file wins over ./config.yaml. Point HOME at a temp dir with
	// the user config present (under .model-proxy/), and a different CWD config —
	// the user one wins.
	dir := t.TempDir()
	aisDir := filepath.Join(dir, ".model-proxy")
	if err := os.MkdirAll(aisDir, 0o755); err != nil {
		t.Fatal(err)
	}
	homeCfg := filepath.Join(aisDir, "config.yaml")
	if err := os.WriteFile(homeCfg, []byte("listen: 127.0.0.1:0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	// Without a flag and with a user-level file present, configPath returns it.
	got = ConfigPath(nil)
	if got != homeCfg {
		t.Errorf("user-level: got %q want %q", got, homeCfg)
	}

	// 3. CWD fallback: no flag and no user-level file → ./config.yaml relative
	// path. Without this branch pinned, deleting it would go unnoticed.
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	if got := ConfigPath(nil); got != "config.yaml" {
		t.Errorf("CWD fallback: got %q, want relative config.yaml", got)
	}
}

// TestFlagStringValue pins both flag forms and the absent/trailing-flag
// fallbacks ("" so callers can distinguish "flag missing" cleanly).
func TestFlagStringValue(t *testing.T) {
	args := []string{"cmd", "--name", "value", "--other=x"}
	if got := FlagStringValue(args, "--name"); got != "value" {
		t.Errorf("space form: got %q, want value", got)
	}
	if got := FlagStringValue(args, "--other"); got != "x" {
		t.Errorf("= form: got %q, want x", got)
	}
	if got := FlagStringValue(args, "--missing"); got != "" {
		t.Errorf("absent: got %q, want empty", got)
	}
	if got := FlagStringValue([]string{"--name"}, "--name"); got != "" {
		t.Errorf("trailing flag without value: got %q, want empty", got)
	}
}

// TestHasFlagValue pins exact and =-form matching, including that a longer
// flag sharing the prefix does NOT match.
func TestHasFlagValue(t *testing.T) {
	args := []string{"cmd", "--force", "--ttl=60"}
	if !HasFlagValue(args, "--force") {
		t.Error("exact flag: want true")
	}
	if !HasFlagValue(args, "--ttl") {
		t.Error("= form: want true")
	}
	if HasFlagValue(args, "--tt") {
		t.Error("prefix of a longer flag must not match")
	}
	if HasFlagValue(args, "--missing") {
		t.Error("absent: want false")
	}
}

func TestPlural(t *testing.T) {
	if got := Plural(1, "account", "accounts"); got != "account" {
		t.Errorf("n=1: got %q, want singular", got)
	}
	for _, n := range []int{0, 2, -1} {
		if got := Plural(n, "account", "accounts"); got != "accounts" {
			t.Errorf("n=%d: got %q, want plural", n, got)
		}
	}
}

// TestHomeDir pins that HOME is read per call (tests isolate it via Setenv).
func TestHomeDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	if got := HomeDir(); got != dir {
		t.Errorf("HomeDir()=%q, want %q", got, dir)
	}
}

// TestPositionalArgs: --flag value pairs are skipped; bare positionals are kept
// in order (used by pin/unpin/replay to pull <route> [<provider>] / <id>).
func TestPositionalArgs(t *testing.T) {
	got := PositionalArgs([]string{"glm", "--config", "x.yaml", "zhipu", "--ttl", "1h"})
	if len(got) != 2 || got[0] != "glm" || got[1] != "zhipu" {
		t.Errorf("positionalArgs=%v want [glm zhipu]", got)
	}
	// --flag=value form doesn't consume a following bare token.
	got = PositionalArgs([]string{"--config=x.yaml", "glm"})
	if len(got) != 1 || got[0] != "glm" {
		t.Errorf("positionalArgs=%v want [glm]", got)
	}
}

func TestSingleDashConfigFlags(t *testing.T) {
	if got := ConfigPath([]string{"-config=/explicit-single.yaml"}); got != "/explicit-single.yaml" {
		t.Errorf("ConfigPath(-config=...) = %q, want /explicit-single.yaml", got)
	}
	if got := Positional([]string{"-config=x.yaml", "glm"}); got != "glm" {
		t.Errorf("Positional(-config=...) = %q, want glm", got)
	}
	got := PositionalArgs([]string{"glm", "-config", "x.yaml", "zhipu"})
	if !reflect.DeepEqual(got, []string{"glm", "zhipu"}) {
		t.Errorf("PositionalArgs(-config x.yaml) = %v, want [glm zhipu]", got)
	}
	got = PositionalArgs([]string{"-config=x.yaml", "glm"})
	if !reflect.DeepEqual(got, []string{"glm"}) {
		t.Errorf("PositionalArgs(-config=x.yaml) = %v, want [glm]", got)
	}
}

func TestPositional(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"simple", []string{"login", "codex"}, "login"},
		{"after --config value", []string{"--config", "x.yaml", "login"}, "login"},
		{"--config= form", []string{"--config=x.yaml", "login"}, "login"},
		{"-config single dash", []string{"-config", "x.yaml", "usage"}, "usage"},
		{"flag only", []string{"--foo", "--bar"}, ""},
		{"empty", []string{}, ""},
		{"positional after flag", []string{"--verbose", "models", "zhipu"}, "models"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Positional(tc.args); got != tc.want {
				t.Errorf("Positional(%v)=%q want %q", tc.args, got, tc.want)
			}
		})
	}
}

func TestNonFlagArgs(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"simple", []string{"models", "zhipu"}, []string{"models", "zhipu"}},
		{"--config value skipped", []string{"--config", "x.yaml", "models"}, []string{"models"}},
		{"--config= skipped", []string{"--config=x.yaml", "models"}, []string{"models"}},
		{"flags skipped", []string{"--verbose", "models", "--refresh"}, []string{"models"}},
		{"empty", []string{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NonFlagArgs(tc.args)
			if len(got) != len(tc.want) {
				t.Fatalf("NonFlagArgs(%v)=%v want %v", tc.args, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("NonFlagArgs(%v)[%d]=%q want %q", tc.args, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestCompactNum(t *testing.T) {
	cases := []struct {
		in   uint64
		want string
	}{
		{0, "0"},
		{5, "5"},
		{567, "567"},
		{1000, "1k"},
		{1234, "1.2k"},
		{450000, "450k"},
		{1000000, "1M"},
		{1200000, "1.2M"},
		{1000000000, "1B"},
		{5600000000, "5.6B"},
		{999, "999"},
		{950000, "950k"},
		{999949, "999.9k"},
		{999999, "1M"},
		{999999999, "1B"},
	}
	for _, c := range cases {
		if got := CompactNum(c.in); got != c.want {
			t.Errorf("CompactNum(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLoadCmdConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	if err := configdomain.SaveProviderStore(configdomain.ProviderStorePathUnder(dir), map[string]configdomain.Provider{
		"aqp": {OpenAIBaseURL: "https://example.invalid/compass-api/v1", Provider: "aqp", Models: []string{"glm-5.2"}},
	}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := `listen: 127.0.0.1:15721
providers:
  aqp:
    openai_base_url: https://example.invalid/compass-api/v1
    provider_id: aqp
    models: [glm-5.2]
routes: {}
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// LoadCmdConfig applies the credentials mode process-wide; restore the
	// file default so later tests in this package are unaffected.
	t.Cleanup(func() { accounts.SetProcessCredentialsMode("file") })
	cfg := LoadCmdConfig([]string{"--config", cfgPath})
	if cfg.Listen != "127.0.0.1:15721" {
		t.Errorf("Listen = %q, want 127.0.0.1:15721", cfg.Listen)
	}
}

// --- util.go ---

// --- color.go: root CLI color wrapper via the color-disabled path ---

func TestColorHelpers_NoColorPassthrough(t *testing.T) {
	saved := display.ColorEnabled
	display.ColorEnabled = false
	t.Cleanup(func() { display.ColorEnabled = saved })
	// With color disabled, color helpers return the input verbatim. Assert the
	// exact string rather than Contains, which would also pass with ANSI codes.
	for _, s := range []string{"x", "hello", "test-123"} {
		if got := display.Yellow(s); got != s {
			t.Errorf("display.Yellow(%q)=%q, want exact %q (no ANSI in test env)", s, got, s)
		}
	}
}

// --- env.go: LazyAccountStore home-keyed caching ---

// TestLazyAccountStoreCachesByHome pins the cache contract: same HOME reuses
// the store, a HOME change rebuilds it. Reuse-vs-rebuild is made observable
// via the process backend seam: a cached store must NOT pick up a backend
// flipped after the first Get, a rebuilt one must.
func TestLazyAccountStoreCachesByHome(t *testing.T) {
	homeA := t.TempDir()
	homeB := t.TempDir()
	t.Setenv("HOME", homeA)

	var s LazyAccountStore
	a1 := s.Get()
	if want := filepath.Join(homeA, ".model-proxy") + string(filepath.Separator); !strings.HasPrefix(a1.PoolPath("p"), want) {
		t.Errorf("PoolPath = %q, want under %q", a1.PoolPath("p"), want)
	}

	// Same HOME: reuse the cached store even though the process backend
	// changed since the first Get (a rebuild would observe the new backend,
	// making the Store value differ).
	accounts.SetProcessBackend(accounts.BackendKeychain)
	t.Cleanup(func() { accounts.SetProcessBackend(accounts.BackendFile) })
	if got := s.Get(); got != a1 {
		t.Error("same HOME rebuilt the store; want the cached one reused")
	}

	// HOME change: rebuild — the new store must be rooted at the new home AND
	// reflect the current process backend (identical to a fresh NewStore).
	t.Setenv("HOME", homeB)
	b1 := s.Get()
	if b1 == a1 {
		t.Error("HOME change returned the stale cached store")
	}
	if want := accounts.NewStore(homeB); b1 != want {
		t.Error("rebuilt store does not match a fresh NewStore for the new HOME")
	}
	if got := s.Get(); got != b1 {
		t.Error("second Get under the new HOME did not reuse the rebuilt store")
	}
}

// TestApplyDefaultMemoryLimit pins the default's two contracts: an unset
// GOMEMLIMIT gets the 1GiB soft ceiling, and an operator-provided GOMEMLIMIT
// is never overridden.
func TestApplyDefaultMemoryLimit(t *testing.T) {
	if !applyDefaultMemoryLimit(func(string) string { return "" }, func(limit int64) int64 {
		if limit != DefaultMemoryLimitBytes {
			t.Errorf("applied limit = %d, want %d", limit, DefaultMemoryLimitBytes)
		}
		return 0
	}) {
		t.Error("unset GOMEMLIMIT must apply the default limit")
	}

	if applyDefaultMemoryLimit(func(string) string { return "512MiB" }, func(int64) int64 {
		t.Error("operator GOMEMLIMIT must not be overridden")
		return 0
	}) {
		t.Error("set GOMEMLIMIT must report no default applied")
	}
}
