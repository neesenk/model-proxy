package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
)

// newProviderFixture writes a minimal valid config (one provider, one routed
// model) and returns its path. Tests pass their own HOME via RunCLIWithHome
// so the provider.json store stays hermetic.
func newProviderFixture(t *testing.T) string {
	t.Helper()
	return clitest.WriteTempConfig(t, `listen: 127.0.0.1:15721
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://z.example.com/v4, models: [glm-5.2, glm-5.3]}
routes:
  glm-5.2: [{provider: zhipu, model: glm-5.2}]
`)
}

func storeFor(t *testing.T, home string) map[string]configdomain.Provider {
	t.Helper()
	store, err := configdomain.LoadProviderStore(configdomain.ProviderStorePathUnder(home))
	if err != nil {
		t.Fatalf("load store: %v", err)
	}
	return store
}

func TestProviderAddRmSetLifecycle(t *testing.T) {
	cfgPath := newProviderFixture(t)
	home := t.TempDir()

	// add: custom static endpoint, no credential (non-TTY skips login).
	stdout, _, code := clitest.RunCLIWithHome(t, home, "provider", cfgPath,
		"add", "acme", "--base-url", "https://acme.example.com/v1",
		"--billing", "pay-as-you-go", "--priority", "3", "--model", "acme-1", "--model", "acme-2")
	if code != 0 {
		t.Fatalf("add exit=%d stdout=%s", code, stdout)
	}
	store := storeFor(t, home)
	entry, ok := store["acme"]
	if !ok || entry.Provider != "static" || entry.OpenAIBaseURL != "https://acme.example.com/v1" {
		t.Fatalf("store after add = %+v", store)
	}
	if entry.Billing != "pay-as-you-go" || entry.Priority != 3 || len(entry.Models) != 2 {
		t.Fatalf("entry fields = %+v", entry)
	}
	// The existing zhipu provider stays in provider.json alongside acme.
	if _, ok := storeFor(t, home)["zhipu"]; !ok {
		t.Fatal("existing zhipu provider lost from the store")
	}

	// set: only the given flags change; --model replaces the list.
	_, _, code = clitest.RunCLIWithHome(t, home, "provider", cfgPath,
		"set", "acme", "--base-url", "https://acme2.example.com/v1", "--model", "acme-1", "--model", "acme-3")
	if code != 0 {
		t.Fatalf("set exit=%d", code)
	}
	entry = storeFor(t, home)["acme"]
	if entry.OpenAIBaseURL != "https://acme2.example.com/v1" || len(entry.Models) != 2 || entry.Models[1] != "acme-3" {
		t.Fatalf("entry after set = %+v", entry)
	}
	if entry.Billing != "pay-as-you-go" {
		t.Fatalf("set must not reset untouched fields: %+v", entry)
	}

	// The routed provider cannot be removed while a route references it
	// (checked while acme still exists — removing the LAST provider trips the
	// at-least-one rule instead).
	_, stderr, code := clitest.RunCLIWithHome(t, home, "provider", cfgPath, "rm", "zhipu", "--yes")
	if code == 0 || !strings.Contains(stderr, "not defined under providers:") {
		t.Fatalf("rm routed provider = (%d, %q), want route-referenced validation error", code, stderr)
	}
	// rm: non-interactive needs --yes.
	_, stderr, code = clitest.RunCLIWithHome(t, home, "provider", cfgPath, "rm", "acme")
	if code == 0 || !strings.Contains(stderr, "--yes") {
		t.Fatalf("rm without --yes = (%d, %q), want refusal", code, stderr)
	}
	_, _, code = clitest.RunCLIWithHome(t, home, "provider", cfgPath, "rm", "acme", "--yes")
	if code != 0 {
		t.Fatalf("rm exit=%d", code)
	}
	if _, still := storeFor(t, home)["acme"]; still {
		t.Fatal("provider still in store after rm")
	}
}

func TestProviderAddRefusals(t *testing.T) {
	cfgPath := newProviderFixture(t)
	home := t.TempDir()

	// No endpoint.
	_, stderr, code := clitest.RunCLIWithHome(t, home, "provider", cfgPath, "add", "acme")
	if code == 0 || !strings.Contains(stderr, "--base-url") {
		t.Fatalf("add without base-url = (%d, %q)", code, stderr)
	}
	// Ambiguity gate: glm-5.3 is served by zhipu WITHOUT an explicit route
	// (the fixture only routes glm-5.2), so serving it from a second provider
	// is ambiguous — non-TTY refuses without --yes.
	_, stderr, code = clitest.RunCLIWithHome(t, home, "provider", cfgPath,
		"add", "acme", "--base-url", "https://acme.example.com/v1", "--model", "glm-5.3")
	if code == 0 || !strings.Contains(stderr, "--yes") {
		t.Fatalf("ambiguous add = (%d, %q), want gate refusal", code, stderr)
	}
	// Duplicate name.
	_, _, code = clitest.RunCLIWithHome(t, home, "provider", cfgPath,
		"add", "zhipu", "--base-url", "https://x.example.com/v1")
	if code == 0 {
		t.Fatal("duplicate add must fail")
	}
}

// TestProviderRmKeepsCredentialPool pins the documented semantics: rm is a
// routing removal, the account pool survives (logout owns credentials).
func TestProviderRmKeepsCredentialPool(t *testing.T) {
	cfgPath := newProviderFixture(t)
	home := t.TempDir()
	_, _, code := clitest.RunCLIWithHome(t, home, "provider", cfgPath,
		"add", "acme", "--base-url", "https://acme.example.com/v1", "--no-login")
	if code != 0 {
		t.Fatalf("add exit=%d", code)
	}
	if _, err := os.Stat(filepath.Join(home, ".model-proxy", "provider.json")); err != nil {
		t.Fatalf("store missing: %v", err)
	}
	stdout, _, code := clitest.RunCLIWithHome(t, home, "provider", cfgPath, "rm", "acme", "--yes")
	if code != 0 || !strings.Contains(stdout, "credential pool kept") {
		t.Fatalf("rm = (%d, %q)", code, stdout)
	}
}

// TestProviderSetProxyURL pins the three proxy states and the validation:
// a URL sets it, off forces direct, inherit clears the key, junk is refused
// without touching the store, and the output names the result (userinfo
// redacted).
func TestProviderSetProxyURL(t *testing.T) {
	cfgPath := newProviderFixture(t)
	home := t.TempDir()

	run := func(args ...string) (string, string, int) {
		t.Helper()
		return clitest.RunCLIWithHome(t, home, "provider", cfgPath, args...)
	}
	stdout, stderr, code := run("set", "zhipu", "--proxy-url", "http://user:secret@127.0.0.1:7897")
	if code != 0 {
		t.Fatalf("set url exit=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "proxy_url = http://127.0.0.1:7897") || strings.Contains(stdout, "secret") {
		t.Errorf("stdout = %q, want the redacted proxy_url", stdout)
	}
	if got := storeFor(t, home)["zhipu"].ProxyURL; got != "http://user:secret@127.0.0.1:7897" {
		t.Errorf("store proxy_url = %q", got)
	}

	if stdout, stderr, code = run("set", "zhipu", "--proxy-url", "off"); code != 0 || !strings.Contains(stdout, "proxy_url = off (direct)") {
		t.Fatalf("set off exit=%d stdout=%q stderr=%s", code, stdout, stderr)
	}
	if got := storeFor(t, home)["zhipu"].ProxyURL; got != "off" {
		t.Errorf("store proxy_url = %q, want off", got)
	}

	if stdout, stderr, code = run("set", "zhipu", "--proxy-url", "inherit"); code != 0 || !strings.Contains(stdout, "proxy_url cleared — follows the global proxy setting") {
		t.Fatalf("inherit exit=%d stdout=%q stderr=%s", code, stdout, stderr)
	}
	if got := storeFor(t, home)["zhipu"].ProxyURL; got != "" {
		t.Errorf("store proxy_url = %q, want cleared", got)
	}

	if stdout, stderr, code = run("set", "zhipu", "--proxy-url", "not a url"); code != 1 || !strings.Contains(stderr, "--proxy-url") || stdout != "" || storeFor(t, home)["zhipu"].ProxyURL != "" {
		t.Errorf("junk: exit=%d stderr=%q (store must stay cleared)", code, stderr)
	}

	// add carries the flag too.
	if _, stderr, code = run("add", "acme", "--base-url", "https://acme.example.com/v1", "--proxy-url", "socks5://127.0.0.1:1080", "--no-login"); code != 0 {
		t.Fatalf("add exit=%d stderr=%s", code, stderr)
	}
	if got := storeFor(t, home)["acme"].ProxyURL; got != "socks5://127.0.0.1:1080" {
		t.Errorf("added proxy_url = %q", got)
	}
	if _, stderr, code = run("add", "acme2", "--base-url", "https://acme2.example.com/v1", "--proxy-url", "inherit", "--no-login"); code != 1 || !strings.Contains(stderr, "inherits") {
		t.Errorf("add --proxy-url inherit: exit=%d stderr=%q", code, stderr)
	}
}

func TestProviderAdd_AmbiguousInteractivePrintsWarningBeforePrompt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgPath := newProviderFixture(t)

	var stdout, stderr bytes.Buffer
	args := []string{
		"--config", cfgPath,
		"add", "acme",
		"--base-url", "https://acme.example.com/v1",
		"--model", "glm-5.3",
		"--no-login",
	}
	code := runAddWithInteractive(args, []string{"acme"}, strings.NewReader("n\n"), &stdout, &stderr, func(io.Reader) bool { return true })
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (aborted); stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	out := stdout.String()
	warnIdx := strings.Index(out, "! model(s) glm-5.3")
	promptIdx := strings.Index(out, "Proceed anyway? [y/N]")
	if warnIdx < 0 || promptIdx < 0 || warnIdx >= promptIdx {
		t.Fatalf("expected '! model(s) ...' warning BEFORE prompt in stdout, got %q", out)
	}
}

func TestProviderAdd_SingleDashConfigFlag(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgPath := newProviderFixture(t)

	var stdout, stderr bytes.Buffer
	code := CmdProvider([]string{"-config", cfgPath, "add", "acme", "--base-url", "https://acme.example.com/v1", "--no-login"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("CmdProvider -config exited %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, ok := storeFor(t, home)["acme"]; !ok {
		t.Fatalf("expected acme saved in provider store")
	}

	stdout.Reset()
	stderr.Reset()
	code = CmdProvider([]string{"-config=" + cfgPath, "add", "acme2", "--base-url", "https://acme2.example.com/v1", "--no-login"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("CmdProvider -config= exited %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, ok := storeFor(t, home)["acme2"]; !ok {
		t.Fatalf("expected acme2 saved in provider store")
	}
}

// runInProcess drives CmdProvider with buffer streams (the pure decision
// paths need no subprocess: flag parsing, refusals, and the y/N reader).
func runInProcess(t *testing.T, home, cfgPath, stdin string, args ...string) (string, string, int) {
	t.Helper()
	t.Setenv("HOME", home)
	var in, out, errBuf bytes.Buffer
	in.WriteString(stdin)
	code := CmdProvider(args, &in, &out, &errBuf)
	return out.String(), errBuf.String(), code
}

func unitFixture(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	cfgPath := clitest.WriteTempConfig(t, `listen: 127.0.0.1:15721
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://z.example.com/v4, models: [glm-5.2, glm-5.3]}
routes:
  glm-5.2: [{provider: zhipu, model: glm-5.2}]
`)
	return cfgPath, home
}

func TestCmdProviderUsagePaths(t *testing.T) {
	cfgPath, home := unitFixture(t)
	for _, args := range [][]string{
		{},
		{"bogus", "x"},
		{"add"},
		{"rm"},
		{"set"},
	} {
		call := append([]string{"--config", cfgPath}, args...)
		_, stderr, code := runInProcess(t, home, cfgPath, "", call...)
		if code != 1 || !strings.Contains(stderr, "usage:") {
			t.Errorf("args=%v = (%d, %q), want usage refusal", args, code, stderr)
		}
	}
}

func TestRunAddFlagRefusals(t *testing.T) {
	cfgPath, home := unitFixture(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no endpoint", []string{"add", "acme"}, "--base-url"},
		{"bad billing", []string{"add", "acme", "--base-url", "https://x/v1", "--billing", "monthly"}, "billing"},
		{"bad priority", []string{"add", "acme", "--base-url", "https://x/v1", "--priority", "-1"}, "priority"},
		{"empty env key", []string{"add", "acme", "--base-url", "https://x/v1", "--api-key-env", "MP_EMPTY_FOR_TEST"}, "environment variable"},
	}
	for _, tc := range cases {
		call := append([]string{"--config", cfgPath}, tc.args...)
		_, stderr, code := runInProcess(t, home, cfgPath, "", call...)
		if code != 1 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s = (%d, %q), want refusal mentioning %q", tc.name, code, stderr, tc.want)
		}
	}
}

func TestRunAddAmbiguityYesProceeds(t *testing.T) {
	cfgPath, home := unitFixture(t)
	// glm-5.3 is unrouted and zhipu serves it: ambiguous, but --yes proceeds
	// (the non-interactive gate only refuses WITHOUT --yes).
	stdout, _, code := runInProcess(t, home, cfgPath, "",
		"--config", cfgPath, "add", "acme", "--base-url", "https://acme.example.com/v1",
		"--model", "glm-5.3", "--no-login", "--yes")
	if code != 0 || !strings.Contains(stdout, "✓ added provider acme") {
		t.Fatalf("ambiguous add with --yes = (%d, %q)", code, stdout)
	}
}

func TestRunSetRefusals(t *testing.T) {
	cfgPath, home := unitFixture(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"unknown provider", []string{"set", "ghost", "--billing", "plan"}, "unknown provider"},
		{"nothing to set", []string{"set", "zhipu"}, "nothing to set"},
		{"bad billing", []string{"set", "zhipu", "--billing", "monthly"}, "billing"},
		{"bad priority", []string{"set", "zhipu", "--priority", "x"}, "priority"},
	}
	for _, tc := range cases {
		call := append([]string{"--config", cfgPath}, tc.args...)
		_, stderr, code := runInProcess(t, home, cfgPath, "", call...)
		if code != 1 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s = (%d, %q), want refusal mentioning %q", tc.name, code, stderr, tc.want)
		}
	}
}

func TestRunRemoveRefusals(t *testing.T) {
	cfgPath, home := unitFixture(t)
	// Unknown provider names the available set.
	_, stderr, code := runInProcess(t, home, cfgPath, "", "--config", cfgPath, "rm", "ghost", "--yes")
	if code != 1 || !strings.Contains(stderr, "unknown provider") {
		t.Fatalf("rm unknown = (%d, %q)", code, stderr)
	}
	// Non-interactive without --yes refuses even for a real provider.
	_, stderr, code = runInProcess(t, home, cfgPath, "", "--config", cfgPath, "rm", "zhipu")
	if code != 1 || !strings.Contains(stderr, "--yes") {
		t.Fatalf("rm interactive-only = (%d, %q)", code, stderr)
	}
}

func TestConfigGuardMissingFile(t *testing.T) {
	home := t.TempDir()
	missing := filepath.Join(home, "absent.yaml")
	_, stderr, code := runInProcess(t, home, missing, "", "--config", missing, "add", "acme", "--base-url", "https://x/v1")
	if code != 1 || !strings.Contains(stderr, "config.yaml found") {
		t.Fatalf("missing config = (%d, %q)", code, stderr)
	}
}

// Regression: 96d705c1 removed the mimo provider_id with no tombstone, so a
// provider.json written by the previous release (presets add mimo) made every
// config load fail — serve, reload, and the `provider rm mimo` that would fix
// it. The entry is now ignored with a warning and `provider rm` purges it.
func TestRunRemoveRemovedProviderID(t *testing.T) {
	cfgPath, home := unitFixture(t)
	storePath := configdomain.ProviderStorePathUnder(home)
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"version":1,"providers":{"mimo":{"provider_id":"mimo","openai_base_url":"https://api.mimo.example.invalid/v1","models":["mimo-v2"]}}}`
	if err := os.WriteFile(storePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := configdomain.LoadEffectiveConfigFrom(cfgPath, storePath)
	if err != nil {
		t.Fatalf("config with a removed provider_id must still load: %v", err)
	}
	if _, ok := cfg.Providers["mimo"]; ok || cfg.IgnoredProviders["mimo"] != "mimo" {
		t.Fatalf("providers=%v ignored=%v, want mimo ignored", cfg.Providers, cfg.IgnoredProviders)
	}
	if w := cfg.IgnoredProviderWarnings(); len(w) != 1 || !strings.Contains(w[0], "provider rm mimo") {
		t.Fatalf("warnings = %v", w)
	}
	stdout, stderr, code := runInProcess(t, home, cfgPath, "", "--config", cfgPath, "rm", "mimo", "--yes")
	if code != 0 || !strings.Contains(stdout, "removed provider mimo") {
		t.Fatalf("rm mimo = (%d, %q, %q)", code, stdout, stderr)
	}
	store, err := configdomain.LoadProviderStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store["mimo"]; ok {
		t.Fatalf("mimo still in provider.json: %v", store)
	}
	if _, ok := store["zhipu"]; !ok {
		t.Fatalf("purge lost the yaml provider zhipu (absorbed into the store): %v", store)
	}
}

// Regression: `serve` and `reload` warned about ignored removed provider_ids
// (such as mimo), but `config check` reported "✓ config valid" silently.
func TestConfigCheckWarnsAboutRemovedProviderID(t *testing.T) {
	cfgPath, home := unitFixture(t)
	storePath := configdomain.ProviderStorePathUnder(home)
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"version":1,"providers":{"mimo":{"provider_id":"mimo","openai_base_url":"https://api.mimo.example.invalid/v1","models":["mimo-v2"]}}}`
	if err := os.WriteFile(storePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := configdomain.LoadEffectiveConfigFrom(cfgPath, storePath)
	if err != nil {
		t.Fatalf("load effective config: %v", err)
	}
	stdout := clitest.GrabStdout(t, func() {
		CmdConfig([]string{"check"}, cfg)
	})
	if !strings.Contains(stdout, "provider rm mimo") {
		t.Fatalf("config check output did not warn about ignored mimo provider:\n%s", stdout)
	}
}
