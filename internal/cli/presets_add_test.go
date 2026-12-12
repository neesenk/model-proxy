package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"model-proxy/internal/accounts"
	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
)

// cli-side helper tests (config-level behavior lives in internal/presets).

const minimalConfig = `listen: 127.0.0.1:15721
log_level: info
`

func writeMinimalConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(minimalConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// --- interactive helpers (pure functions over injected streams) ---

func TestAskYesNo(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"y\n", true},
		{"yes\n", true},
		{" yes \n", true},
		{"YES\n", true},
		{"n\n", false},
		{"no\n", false},
		{"\n", false}, // empty line → no
		{"garbage\n", false},
	}
	for _, tc := range cases {
		var out strings.Builder
		if got := askYesNo(strings.NewReader(tc.in), &out, "prompt: "); got != tc.want {
			t.Errorf("askYesNo(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
	// EOF without a newline defaults to no (fail-closed).
	var out strings.Builder
	if askYesNo(strings.NewReader(""), &out, "prompt: ") {
		t.Error("EOF must default to no")
	}
}

func TestBufioReadLine(t *testing.T) {
	r := strings.NewReader("first\nsecond\n")
	got, err := bufioReadLine(r)
	if err != nil || got != "first" {
		t.Fatalf("bufioReadLine = (%q, %v), want first", got, err)
	}
	got2, _ := bufioReadLine(r)
	if got2 != "second" {
		t.Fatalf("second read = %q, want second (must not over-buffer)", got2)
	}
	got3, err := bufioReadLine(strings.NewReader("no-newline"))
	if err == nil || got3 != "no-newline" {
		t.Fatalf("EOF without newline = (%q, %v)", got3, err)
	}
}

func TestPickPresetInteractively(t *testing.T) {
	catalog := []configdomain.Preset{{Name: "zhipu"}, {Name: "deepseek"}}
	if name, err := pickPresetInteractively(strings.NewReader("1\n"), io.Discard, catalog); err != nil || name != "zhipu" {
		t.Fatalf("pick(1) = (%q, %v)", name, err)
	}
	if name, err := pickPresetInteractively(strings.NewReader("2\n"), io.Discard, catalog); err != nil || name != "deepseek" {
		t.Fatalf("pick(2) = (%q, %v)", name, err)
	}
	for _, in := range []string{"0\n", "99\n", "abc\n"} {
		if _, err := pickPresetInteractively(strings.NewReader(in), io.Discard, catalog); err == nil {
			t.Errorf("pick(%q) must fail", in)
		}
	}
	if _, err := pickPresetInteractively(strings.NewReader(""), io.Discard, catalog); err == nil {
		t.Error("EOF selection must fail")
	}
}

func TestFirstPositional(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"zhipu"}, "zhipu"},
		{[]string{"--config", "/tmp/c.yaml", "zhipu"}, "zhipu"},
		{[]string{"--config=/tmp/c.yaml", "zhipu"}, "zhipu"},
		{[]string{"--label", "work", "zhipu"}, "zhipu"},
		{[]string{"--api-key-env=K", "zhipu"}, "zhipu"},
		{[]string{}, ""},
		{[]string{"--replace"}, ""},
	}
	for _, tc := range cases {
		if got := firstPositional(tc.args); got != tc.want {
			t.Errorf("firstPositional(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestStdinIsInteractiveAndCfgOrHint(t *testing.T) {
	if stdinIsInteractive(strings.NewReader("")) {
		t.Error("strings.Reader is not an interactive terminal")
	}
	if got := cfgOrHint(""); got != "./config.yaml" {
		t.Errorf("cfgOrHint(\"\") = %q", got)
	}
	if got := cfgOrHint("/x/y.yaml"); got != "/x/y.yaml" {
		t.Errorf("cfgOrHint passthrough broken: %q", got)
	}
}

// TestRunPresetsListExitCode drives the process entry for `presets list`
// (RunPresets os.Exits, so it runs in a subprocess).
func TestRunPresetsListExitCode(t *testing.T) {
	stdout, _, code := clitest.RunCLI(t, "presets", "", "list")
	if code != 0 {
		t.Fatalf("presets list exit = %d, want 0 (output: %s)", code, stdout)
	}
	if !strings.Contains(stdout, "Available provider presets:") {
		t.Errorf("presets list output missing catalog header:\n%s", stdout)
	}
}

// TestRunAddUsageAndUnknownPreset covers the non-interactive refusal paths
// (subprocess stdin is never a tty): no preset name prints usage, an unknown
// preset name is rejected — both exit 1 on every platform.
func TestRunAddUsageAndUnknownPreset(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "configdomain.yaml")
	writeFile(t, cfg, "listen: 127.0.0.1:17834\nproviders: {}\n")

	_, stderr, code := clitest.RunCLI(t, "add", cfg)
	if code != 1 || !strings.Contains(stderr, "usage: model-proxy add") {
		t.Fatalf("add without preset exit = %d, stderr = %q, want usage refusal", code, stderr)
	}

	_, stderr, code = clitest.RunCLI(t, "add", cfg, "no-such-preset")
	if code != 1 || !strings.Contains(stderr, `unknown preset "no-such-preset"`) {
		t.Fatalf("add unknown preset exit = %d, stderr = %q, want unknown-preset refusal", code, stderr)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCmdAdd_AmbiguousNonInteractiveWithYes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TEST_ADD_KEY", "test-key-yes")

	storePath := configdomain.ProviderStorePathUnder(home)
	if err := configdomain.SaveProviderStore(storePath, map[string]configdomain.Provider{
		"other": {
			Provider:      "static",
			OpenAIBaseURL: srv.URL,
			Models:        []string{"glm-5.2"},
		},
		"zhipu": {
			Provider:      "zhipu",
			OpenAIBaseURL: srv.URL,
			UsageURL:      srv.URL,
			Models:        []string{"glm-5.2"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "configdomain.yaml")
	writeFile(t, cfgPath, "listen: 127.0.0.1:0\n")

	var stdout, stderr bytes.Buffer
	code := CmdAdd([]string{"--config", cfgPath, "zhipu", "--api-key-env", "TEST_ADD_KEY", "--yes"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("CmdAdd --yes under non-interactive stdin exited %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "! model(s) glm-5.2") {
		t.Errorf("stdout missing ambiguity warning note: %q", stdout.String())
	}
	pool, err := accounts.NewStore(home).Load("zhipu", "zhipu")
	if err != nil || len(pool.Accounts) != 1 {
		t.Fatalf("expected key saved to pool, err=%v accounts=%+v", err, pool.Accounts)
	}
}

func TestCmdAdd_AmbiguousInteractivePrintsWarningBeforePrompt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	storePath := configdomain.ProviderStorePathUnder(home)
	if err := configdomain.SaveProviderStore(storePath, map[string]configdomain.Provider{
		"other": {Provider: "static", OpenAIBaseURL: "https://example.invalid/v1", Models: []string{"glm-5.2"}},
	}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "configdomain.yaml")
	writeFile(t, cfgPath, "listen: 127.0.0.1:0\n")

	var stdout, stderr bytes.Buffer
	code := cmdAddWithInteractive(
		[]string{"--config", cfgPath, "zhipu"},
		strings.NewReader("n\n"),
		&stdout,
		&stderr,
		func(io.Reader) bool { return true },
	)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (aborted); stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	out := stdout.String()
	warnIdx := strings.Index(out, "! model(s) glm-5.2")
	promptIdx := strings.Index(out, "Proceed anyway? [y/N]")
	if warnIdx < 0 || promptIdx < 0 || warnIdx >= promptIdx {
		t.Fatalf("expected '! model(s) ...' warning BEFORE prompt in stdout, got %q", out)
	}
}

func TestCmdAdd_SingleDashConfigFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TEST_ADD_KEY", "test-key-single-dash")

	storePath := configdomain.ProviderStorePathUnder(home)
	if err := configdomain.SaveProviderStore(storePath, map[string]configdomain.Provider{
		"zhipu": {
			Provider:      "zhipu",
			OpenAIBaseURL: srv.URL,
			UsageURL:      srv.URL,
			Models:        []string{"glm-5.2"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "configdomain.yaml")
	writeFile(t, cfgPath, "listen: 127.0.0.1:0\n")

	var stdout, stderr bytes.Buffer
	code := CmdAdd([]string{"-config", cfgPath, "zhipu", "--api-key-env", "TEST_ADD_KEY"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("CmdAdd -config exited %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = CmdAdd([]string{"-config=" + cfgPath, "zhipu", "--api-key-env", "TEST_ADD_KEY", "--replace"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("CmdAdd -config= exited %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

// runCmdAdd drives CmdAdd with explicit streams and returns (exit, stdout, stderr).
func runCmdAdd(args []string) (int, string, string) {
	var outBuf, errBuf strings.Builder
	code := CmdAdd(args, os.Stdin, &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

// TestCmdAdd_EndToEnd_LocalValidationServer covers the full happy path with
// zero real network: the preset block is pre-seeded pointing at an httptest
// server that plays the usage_url validation endpoint, so RunProviderLogin's
// key validation hits localhost only. Asserts exit code 0, the credential
// pool landing in the isolated HOME, and a success line on stdout.
func TestCmdAdd_EndToEnd_LocalValidationServer(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	// CmdAdd runs in-process and finishes with MaybeReloadDaemon, whose
	// default pid file is <TMPDIR>/model-proxy.pid — pin TMPDIR so a
	// developer's live serve daemon never gets a real SIGHUP from this test.
	t.Setenv("TMPDIR", t.TempDir())

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "listen: 127.0.0.1:15799\nlog_level: error\n\nproviders:\n" +
		"  zhipu:\n" +
		"    provider_id: zhipu\n" +
		"    openai_base_url: " + srv.URL + "\n" +
		"    usage_url: " + srv.URL + "/models\n" +
		"    models: [glm-local]\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	clitest.SeedProviderStoreFromConfig(t, home, cfgPath)
	t.Setenv("ADD_TEST_KEY", "sk-add-test-key")

	code, stdout, stderr := runCmdAdd([]string{
		"--config", cfgPath,
		"zhipu",
		"--api-key-env", "ADD_TEST_KEY",
	})
	if code != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	// Login's own success lines print via the process-global stdout (existing
	// login flow contract), so assert only on the add-owned next-steps block.
	if !strings.Contains(stdout, "model-proxy test") {
		t.Fatalf("stdout missing next-steps: %q", stdout)
	}
	if _, err := os.ReadFile(filepath.Join(home, ".model-proxy", "zhipu_apikeys.json")); err != nil {
		t.Fatalf("credential pool not written to isolated HOME: %v", err)
	}
	if hits.Load() == 0 {
		t.Fatal("login validation never contacted the local validation endpoint")
	}
}

// TestCmdAdd_AmbiguityRefusesWithoutTTY pins the fail-closed gate: overlapping
// models across configured providers without explicit routes refuse BEFORE any
// login side effects when stdin is not a terminal.
func TestCmdAdd_AmbiguityRefusesWithoutTTY(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	// CmdAdd runs in-process and finishes with MaybeReloadDaemon, whose
	// default pid file is <TMPDIR>/model-proxy.pid — pin TMPDIR so a
	// developer's live serve daemon never gets a real SIGHUP from this test.
	t.Setenv("TMPDIR", t.TempDir())

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "listen: 127.0.0.1:15799\nlog_level: error\n\nproviders:\n" +
		"  zhipu:\n" +
		"    provider_id: zhipu\n" +
		"    openai_base_url: " + srv.URL + "\n" +
		"    models: [shared-model]\n" +
		"  deepseek:\n" +
		"    provider_id: deepseek\n" +
		"    openai_base_url: " + srv.URL + "\n" +
		"    models: [shared-model]\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	clitest.SeedProviderStoreFromConfig(t, home, cfgPath)
	t.Setenv("ADD_TEST_KEY", "sk-x")

	code, _, stderr := runCmdAdd([]string{
		"--config", cfgPath,
		"deepseek",
		"--api-key-env", "ADD_TEST_KEY",
	})
	if code != 1 {
		t.Fatalf("ambiguous add must exit 1 without TTY; got %d", code)
	}
	if !strings.Contains(stderr, "--yes") {
		t.Fatalf("refusal must point at --yes; stderr=%q", stderr)
	}
	if hits.Load() != 0 {
		t.Fatal("ambiguity refusal must happen before login contacts any endpoint")
	}
	if _, err := os.Stat(filepath.Join(home, ".model-proxy", "deepseek_apikeys.json")); !os.IsNotExist(err) {
		t.Fatal("no credentials may be written when the ambiguity gate refuses")
	}
}

// TestCmdAdd_AmbiguityRefusalLeavesConfigUntouched pins the gate-before-write
// ordering: the ambiguity gate runs against the WOULD-BE-MERGED config, so a
// refusal (the non-TTY fail-closed path here) must leave config.yaml
// byte-identical — otherwise the next reload activates a credential-less
// provider block whose models join implicit routing. The added preset's
// template model is deliberately placed on an existing provider to trigger
// the gate; the preset block itself is NOT yet configured.
func TestCmdAdd_AmbiguityRefusalLeavesConfigUntouched(t *testing.T) {
	tplProv, ok := configdomain.LookupPreset("deepseek")
	if !ok || len(tplProv.Models) == 0 {
		t.Fatal("deepseek preset missing from the built-in template")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	// Keep MaybeReloadDaemon's pid file away from any live daemon (not
	// reached on the refusal path, but pin it like the other add tests).
	t.Setenv("TMPDIR", t.TempDir())

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "listen: 127.0.0.1:15799\nlog_level: error\n\nproviders:\n" +
		"  zhipu:\n" +
		"    provider_id: zhipu\n" +
		"    openai_base_url: http://127.0.0.1:9\n" +
		"    models: [" + tplProv.Models[0] + "]\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	clitest.SeedProviderStoreFromConfig(t, home, cfgPath)
	storeBefore, err := os.ReadFile(configdomain.ProviderStorePathUnder(home))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADD_TEST_KEY", "sk-x")

	code, _, stderr := runCmdAdd([]string{
		"--config", cfgPath,
		"deepseek",
		"--api-key-env", "ADD_TEST_KEY",
	})
	if code != 1 {
		t.Fatalf("ambiguous add must exit 1 without TTY; got %d", code)
	}
	if !strings.Contains(stderr, "--yes") {
		t.Fatalf("refusal must point at --yes; stderr=%q", stderr)
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != content {
		t.Fatalf("refused add must leave config.yaml byte-identical;\nbefore:\n%s\nafter:\n%s", content, after)
	}
	storeAfter, err := os.ReadFile(configdomain.ProviderStorePathUnder(home))
	if err != nil || string(storeAfter) != string(storeBefore) {
		t.Fatalf("refused add must leave provider.json untouched (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".model-proxy", "deepseek_apikeys.json")); !os.IsNotExist(err) {
		t.Fatal("no credentials may be written when the ambiguity gate refuses")
	}
}

// TestCmdAdd_MissingConfigHintsInit checks the onboarding error path.
func TestCmdAdd_MissingConfigHintsInit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()

	code, _, stderr := runCmdAdd([]string{"--config", filepath.Join(dir, "absent.yaml"), "zhipu"})
	if code != 1 {
		t.Fatalf("missing config must exit 1; got %d", code)
	}
	if !strings.Contains(stderr, "config init") {
		t.Fatalf("error must hint `config init`; stderr=%q", stderr)
	}
}

// TestCmdAdd_UnknownPresetListsCatalog checks the typo path.
func TestCmdAdd_UnknownPresetListsCatalog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := writeMinimalConfig(t)

	code, _, stderr := runCmdAdd([]string{"--config", path, "not-a-preset"})
	if code != 1 {
		t.Fatalf("unknown preset must exit 1; got %d", code)
	}
	for _, want := range []string{"zhipu", "deepseek"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("catalog listing missing %q: stderr=%q", want, stderr)
		}
	}
}

// TestCmdPresets_ListsAndSuggestsAdd checks the catalog command output shape.
func TestCmdPresets_ListsAndSuggestsAdd(t *testing.T) {
	catalog, err := configdomain.ListPresets()
	if err != nil {
		t.Fatal(err)
	}
	presetName := catalog[0].Name
	var out strings.Builder
	code := CmdPresets(nil, os.Stdin, &out, os.Stderr)
	if code != 0 {
		t.Fatalf("presets list exit = %d", code)
	}
	if !strings.Contains(out.String(), presetName) || !strings.Contains(out.String(), "model-proxy add") {
		t.Fatalf("presets output missing entries/add hint: %q", out.String())
	}
}

// TestCmdAdd_ModelVisibilityWarning pins the S3 cross-check: after login, a
// configured model absent from the account's /models list surfaces as a
// warning (stale preset), while visible models stay silent.
func TestCmdAdd_ModelVisibilityWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if r.URL.Path == "/models" {
			// The account can see glm-live only — glm-gone is configured but stale.
			_, _ = w.Write([]byte(`{"data":[{"id":"glm-live"}]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "listen: 127.0.0.1:15799\nlog_level: error\n\nproviders:\n" +
		"  zhipu:\n" +
		"    provider_id: zhipu\n" +
		"    openai_base_url: " + srv.URL + "\n" +
		"    models: [glm-live, glm-gone]\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	clitest.SeedProviderStoreFromConfig(t, home, cfgPath)
	t.Setenv("ADD_TEST_KEY", "sk-vis-key")

	code, stdout, stderr := runCmdAdd([]string{"--config", cfgPath, "zhipu", "--api-key-env", "ADD_TEST_KEY"})
	if code != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "glm-gone") || !strings.Contains(stdout, "not visible") {
		t.Fatalf("stale model must be named in the warning; stdout=%q", stdout)
	}
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, "not visible") && strings.Contains(line, "glm-live") {
			t.Fatalf("visible model must not be flagged as not visible; line=%q", line)
		}
	}
}
