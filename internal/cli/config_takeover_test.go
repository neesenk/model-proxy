package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"model-proxy/internal/accounts"
	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// --- printConfigProviders: reads config, lists providers ---

func TestPrintConfigProviders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	if err := configdomain.SaveProviderStore(configdomain.ProviderStorePathUnder(dir), map[string]configdomain.Provider{
		"zhipu": {OpenAIBaseURL: "https://open.bigmodel.cn/api/paas/v4", Provider: "zhipu", Models: []string{"glm-5.2"}},
	}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgPath, []byte(`listen: 127.0.0.1:15721
providers:
  zhipu:
    openai_base_url: https://open.bigmodel.cn/api/paas/v4
    provider_id: zhipu
    models:
      - glm-5.2
routes:
  glm-5.2:
    - {provider: zhipu, model: glm-5.2}
`), 0o644)

	var buf bytes.Buffer
	PrintConfigProvidersTo(&buf, []string{"--config", cfgPath})
	out := buf.String()
	if !strings.Contains(out, "zhipu") {
		t.Errorf("printConfigProviders missing zhipu:\n%s", out)
	}
	if !strings.Contains(out, "provider=zhipu") {
		t.Errorf("printConfigProviders missing provider_id:\n%s", out)
	}
}

func TestPrintConfigProviders_NoConfig(t *testing.T) {
	// Missing config → LoadConfig errors → early return (no output, no panic).
	var buf bytes.Buffer
	PrintConfigProvidersTo(&buf, []string{"--config", filepath.Join(t.TempDir(), "nope.yaml")})
	if strings.TrimSpace(buf.String()) != "" {
		t.Errorf("PrintConfigProviders(missing config) should print nothing: %q", buf.String())
	}
}

// --- cmdConfig init: writes config.yaml in the CWD ---

// Non-TTY regression: piped/redirected stdin (scripts, subprocesses) must keep
// the original static behavior — the annotated template with the exact "wrote
// config.yaml" stdout line. The subprocess's stdin is /dev/null, which is NOT
// a terminal (the wizard only triggers on a real tty). The template's
// providers: block seeds provider.json and is NOT written into config.yaml:
// an inline copy there would merge over, and silently mask, every later store
// edit (provider rm/set, models refresh, Web edits).
func TestCLI_ConfigInit(t *testing.T) {
	dir := t.TempDir()
	stdout, _, code := clitest.RunCLIInCWD(t, dir, "config", "init")
	if code != 0 {
		t.Fatalf("config init exit=%d want 0", code)
	}
	if stdout != "wrote config.yaml\n" {
		t.Errorf("stdout = %q, want exactly %q", stdout, "wrote config.yaml\n")
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatalf("config init did not write config.yaml: %v", err)
	}
	want, _, err := configdomain.StripProvidersYAML([]byte(configdomain.DefaultConfigYAML))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(want) {
		t.Errorf("non-TTY config init must write the static template minus its providers: block")
	}
	if strings.Contains(string(data), "\nproviders:") {
		t.Errorf("config.yaml still carries a providers: block")
	}
}

// Regression: `config init` used to unconditionally overwrite ./config.yaml,
// silently destroying a live config. An existing file must be refused (exit
// non-zero) and kept byte-identical.
func TestCLI_ConfigInitRefusesExistingFile(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "config.yaml")
	original := []byte("listen: 127.0.0.1:15999\nproviders: {}\n")
	if err := os.WriteFile(existing, original, 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := clitest.RunCLIInCWD(t, dir, "config", "init")
	if code == 0 {
		t.Fatalf("config init over an existing file exited 0, want non-zero\n%s", stdout)
	}
	if !strings.Contains(stderr, "already exists") {
		t.Errorf("stderr missing refusal message:\n%s", stderr)
	}
	got, err := os.ReadFile(existing)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("existing config.yaml was modified:\n got %q\nwant %q", got, original)
	}
}

// --- cmdConfig print: prints listen + providers + routes ---

func TestCLI_ConfigPrint(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	// Run in-process: cmdConfig print resolves the config by scanning the FULL
	// args for --config.
	out := clitest.GrabStdout(t, func() {
		CmdConfigRun([]string{"print", "--config", cfgPath})
	})
	if !strings.Contains(out, "listen:") || !strings.Contains(out, "aqp") {
		t.Errorf("config print missing content:\n%s", out)
	}
}

// Regression: `model-proxy config --config X check` used to drop the leading
// --config (ConfigPath(args[1:]) plus args[0]-based dispatch), so it failed
// with "unknown config subcommand" or loaded the wrong config. The flag must
// be honored wherever it appears, like every other command.
func TestCLI_ConfigCheckFlagBeforeSubcommand(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	out := clitest.GrabStdout(t, func() {
		CmdConfigRun([]string{"--config", cfgPath, "check"})
	})
	if !strings.Contains(out, "config valid") {
		t.Errorf("config check with leading --config missing success line:\n%s", out)
	}
	if !strings.Contains(out, "listen:") {
		t.Errorf("config check with leading --config missing listen line:\n%s", out)
	}
}

// TestCLI_ConfigCheckCredentialsSummary: `config check` reports the active
// credential store mode and source.
func TestCLI_ConfigCheckCredentialsSummary(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, "credentials: keychain\n"+clitest.MinimalConfig)
	// CmdConfigRun applies the config's credentials mode process-wide; restore
	// the file default so later tests in this package are unaffected.
	t.Cleanup(func() { accounts.SetProcessCredentialsMode("file") })

	out := clitest.GrabStdout(t, func() {
		CmdConfigRun([]string{"check", "--config", cfgPath})
	})
	if !strings.Contains(out, "credentials: keychain (config credentials:)") {
		t.Errorf("config check credentials summary missing expected line:\n%s", out)
	}
}

func TestCLI_ConfigCheck(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	stdout, _, code := clitest.RunCLI(t, "config", cfg, "check")
	if code != 0 {
		t.Fatalf("config check exit=%d want 0", code)
	}
	if !strings.Contains(stdout, "aqp") {
		t.Errorf("config check output missing provider aqp:\n%s", stdout)
	}
}

func TestCLI_ConfigNoSubcommand(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	_, _, code := clitest.RunCLI(t, "config", cfg)
	if code == 0 {
		t.Error("config (no subcommand): exit=0 want non-zero")
	}
}

// runWizard drives runConfigInitWizard in-process: CWD pinned to dir (the
// wizard writes ./config.yaml), HOME pinned to home (client detection and
// takeover paths resolve there — never the real HOME), input pre-fed as the
// user's typed answers.
func runWizard(t *testing.T, dir, home, input string) (string, error) {
	t.Helper()
	t.Setenv("HOME", home)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = runConfigInitWizard(strings.NewReader(input), &out)
	return out.String(), err
}

// wizardProviderAnswers builds the y/n answer lines for the provider prompts,
// derived from the same authoritative source the wizard uses (template
// providers with a registered implementation, sorted) so the test doesn't
// hardcode a second provider list.
func wizardProviderAnswers(t *testing.T, want map[string]bool) string {
	t.Helper()
	tpl, err := configdomain.LoadConfigFromBytes("config.yaml", []byte(configdomain.DefaultConfigYAML))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name, p := range tpl.Providers {
		if provider.IsRegistered(p.Provider) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var sb strings.Builder
	for _, n := range names {
		if want[n] {
			sb.WriteString("y\n")
		} else {
			sb.WriteString("n\n")
		}
	}
	return sb.String()
}

// wizardTestHint extracts the model name from the wizard's closing
// `model-proxy test <model>` next-step line.
func wizardTestHint(t *testing.T, out string) string {
	t.Helper()
	const marker = "model-proxy test "
	idx := strings.LastIndex(out, marker)
	if idx < 0 {
		t.Fatalf("output has no %q next-step line:\n%s", marker, out)
	}
	rest := out[idx+len(marker):]
	if end := strings.IndexAny(rest, "\r\n"); end >= 0 {
		rest = rest[:end]
	}
	hint := strings.TrimSpace(rest)
	if hint == "" {
		t.Fatalf("empty model in the test next-step line:\n%s", out)
	}
	return hint
}

// wizardWantTestModel computes the expected `model-proxy test` hint for the
// selected providers straight from the template: the first model of the
// alphabetically-first selected provider, with its alias applied (the rule
// renderInitConfig documents).
func wizardWantTestModel(t *testing.T, selected ...string) string {
	t.Helper()
	tpl, err := configdomain.LoadConfigFromBytes("config.yaml", []byte(configdomain.DefaultConfigYAML))
	if err != nil {
		t.Fatal(err)
	}
	names := append([]string(nil), selected...)
	sort.Strings(names)
	for _, name := range names {
		p, ok := tpl.Providers[name]
		if !ok {
			t.Fatalf("template has no provider %q", name)
		}
		if len(p.Models) > 0 {
			return p.ExposedModelName(p.Models[0])
		}
	}
	t.Fatalf("no selected template provider has models: %v", names)
	return ""
}

func TestConfigInitWizard_SelectProviders(t *testing.T) {
	dir := t.TempDir()
	out, err := runWizard(t, dir, t.TempDir(), wizardProviderAnswers(t, map[string]bool{"deepseek": true, "zhipu": true}))
	if err != nil {
		t.Fatalf("wizard: %v", err)
	}

	cfg, err := configdomain.LoadEffectiveConfig(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatalf("generated config does not load: %v", err)
	}
	if len(cfg.Providers) != 2 || cfg.Providers["deepseek"].Provider != "deepseek" || cfg.Providers["zhipu"].Provider != "zhipu" {
		t.Fatalf("providers = %v, want exactly deepseek+zhipu", cfg.Providers)
	}
	// No explicit routes are written; the table is derived from the selected
	// providers, so unselected providers (codex/gpt-6-astra, codex-only model)
	// contribute nothing.
	if len(cfg.Routes) != 0 {
		t.Errorf("wizard wrote explicit routes %v, want none (routes are derived)", cfg.Routes)
	}
	derived := map[string]bool{}
	for _, prov := range cfg.Providers {
		for _, m := range prov.Models {
			derived[prov.ExposedModelName(m)] = true
		}
	}
	if derived["gpt-6-astra"] {
		t.Errorf("gpt-6-astra derived although codex was not selected")
	}

	for _, want := range []string{"model-proxy login deepseek", "model-proxy login zhipu", "model-proxy serve"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing next-step %q:\n%s", want, out)
		}
	}
	// The closing `model-proxy test <model>` hint must be ACTIONABLE against
	// the config just written (a derived exposed name), and deterministic:
	// renderInitConfig documents it as the first model of the
	// alphabetically-first selected provider, exposed name (alias applied).
	// Derived from the template — the same authoritative source the wizard
	// uses — so this does not hardcode a second model list that goes stale
	// whenever config.yaml's models change.
	hint := wizardTestHint(t, out)
	if !derived[hint] {
		t.Errorf("test hint %q is not a derived exposed name of the written config (derived: %v)", hint, derived)
	}
	if want := wizardWantTestModel(t, "deepseek", "zhipu"); hint != want {
		t.Errorf("test hint = %q, want %q (first model of the alphabetically-first selected provider)", hint, want)
	}
	if strings.Contains(out, "takeover") {
		t.Errorf("no clients detected, yet output mentions takeover:\n%s", out)
	}
}

func TestConfigInitWizard_NoProvidersSelected(t *testing.T) {
	dir := t.TempDir()
	_, err := runWizard(t, dir, t.TempDir(), wizardProviderAnswers(t, map[string]bool{}))
	if err == nil || !strings.Contains(err.Error(), "no providers selected") {
		t.Fatalf("err = %v, want 'no providers selected'", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "config.yaml")); !os.IsNotExist(statErr) {
		t.Fatalf("config.yaml must not be written when nothing is selected")
	}
}

func TestConfigInitWizard_EOFDefaultsToNo(t *testing.T) {
	dir := t.TempDir()
	// Empty input: every prompt reads EOF, which must default to "no".
	_, err := runWizard(t, dir, t.TempDir(), "")
	if err == nil || !strings.Contains(err.Error(), "no providers selected") {
		t.Fatalf("err = %v, want 'no providers selected'", err)
	}
}

func TestConfigInitWizard_TakeoverConfirmed(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	claudeFile := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(claudeFile), 0o755); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{"model":"opus"}`)
	if err := os.WriteFile(claudeFile, original, 0o644); err != nil {
		t.Fatal(err)
	}

	input := wizardProviderAnswers(t, map[string]bool{"codex": true}) + "y\n"
	out, err := runWizard(t, dir, home, input)
	if err != nil {
		t.Fatalf("wizard: %v", err)
	}

	// Idempotent backup landed next to the written config.
	bak, err := os.ReadFile(filepath.Join(dir, ".model-proxy", "claude.bak"))
	if err != nil {
		t.Fatalf("takeover backup missing: %v", err)
	}
	if !bytes.Equal(bak, original) {
		t.Errorf("backup = %q, want verbatim original %q", bak, original)
	}
	// Client config now points at the proxy.
	rewritten, err := os.ReadFile(claudeFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rewritten), "http://127.0.0.1:15721") {
		t.Errorf("claude settings not rewritten to proxy:\n%s", rewritten)
	}
	// Takeover already ran — next steps must not suggest it again.
	if strings.Contains(out, "model-proxy takeover claude") {
		t.Errorf("next steps still suggest takeover after it ran:\n%s", out)
	}
	if !strings.Contains(out, "model-proxy test gpt-5.6-luna") {
		t.Errorf("output missing codex test hint:\n%s", out)
	}
}

func TestConfigInitWizard_TakeoverDeclined(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	claudeFile := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(claudeFile), 0o755); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{"model":"opus"}`)
	if err := os.WriteFile(claudeFile, original, 0o644); err != nil {
		t.Fatal(err)
	}

	input := wizardProviderAnswers(t, map[string]bool{"codex": true}) + "n\n"
	out, err := runWizard(t, dir, home, input)
	if err != nil {
		t.Fatalf("wizard: %v", err)
	}
	got, err := os.ReadFile(claudeFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("declined takeover modified %s", claudeFile)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".model-proxy")); !os.IsNotExist(statErr) {
		t.Errorf("declined takeover created a backup dir")
	}
	if !strings.Contains(out, "model-proxy takeover claude") {
		t.Errorf("next steps missing takeover hint after decline:\n%s", out)
	}
}

func seedCLIClient(t *testing.T, home, rel, content string) string {
	t.Helper()
	p := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeTakeoverTestConfig(t *testing.T, home string) string {
	t.Helper()
	cfgPath := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`listen: 127.0.0.1:15721
providers:
  zhipu:
    provider_id: zhipu
    openai_base_url: https://z/v1
    models: [glm-5.3]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	clitest.SeedProviderStoreFromConfig(t, home, cfgPath)
	// Seed an empty catalog cache so tests stay 100% offline.
	_ = os.WriteFile(filepath.Join(home, ".model-proxy", "models_catalog.json"), []byte(`{}`), 0o600)
	return cfgPath
}

func TestCLI_TakeoverList(t *testing.T) {
	stdout, stderr, code := clitest.RunCLI(t, "takeover", "", "list")
	if code != 0 {
		t.Fatalf("takeover list exit %d: %s", code, stderr)
	}
	for _, name := range []string{"claude", "codex", "kimi", "opencode", "pi"} {
		if !strings.Contains(stdout, name) {
			t.Errorf("takeover list missing %q:\n%s", name, stdout)
		}
	}
	for _, removed := range []string{"zcode", "stepcode", "pi-openai", "opencode-responses"} {
		if strings.Contains(stdout, removed) {
			t.Errorf("takeover list must not include removed client/variant %q:\n%s", removed, stdout)
		}
	}
}

func TestCLI_TakeoverAndRestoreClaude(t *testing.T) {
	home := t.TempDir()
	cfgPath := writeTakeoverTestConfig(t, home)
	claudeFile := seedCLIClient(t, home, ".claude/settings.json", `{"env":{"KEEP":"1"}}`)

	_, stderr, code := clitest.RunCLIWithHome(t, home, "takeover", cfgPath, "claude")
	if code != 0 {
		t.Fatalf("takeover claude exit %d: %s", code, stderr)
	}
	got, err := os.ReadFile(claudeFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "http://127.0.0.1:15721") || !strings.Contains(string(got), `"KEEP": "1"`) {
		t.Errorf("unexpected claude settings.json:\n%s", got)
	}

	_, stderr, code = clitest.RunCLIWithHome(t, home, "restore", cfgPath, "claude")
	if code != 0 {
		t.Fatalf("restore claude exit %d: %s", code, stderr)
	}
	restored, _ := os.ReadFile(claudeFile)
	if string(restored) != `{"env":{"KEEP":"1"}}` {
		t.Errorf("claude not restored verbatim: %s", restored)
	}
}

func TestCLI_TakeoverBatchAndUnknownClient(t *testing.T) {
	home := t.TempDir()
	cfgPath := writeTakeoverTestConfig(t, home)
	claudeFile := seedCLIClient(t, home, ".claude/settings.json", `{}`)
	codexFile := seedCLIClient(t, home, ".codex/config.toml", "model = \"o3\"\n")

	_, stderr, code := clitest.RunCLIWithHome(t, home, "takeover", cfgPath, "all")
	if code != 0 {
		t.Fatalf("takeover all exit %d: %s", code, stderr)
	}
	if b, _ := os.ReadFile(claudeFile); !strings.Contains(string(b), "127.0.0.1:15721") {
		t.Errorf("claude not rewritten: %s", b)
	}
	if b, _ := os.ReadFile(codexFile); !strings.Contains(string(b), `model_provider = "model-proxy"`) {
		t.Errorf("codex not rewritten: %s", b)
	}

	_, stderr, code = clitest.RunCLIWithHome(t, home, "takeover", cfgPath, "bogus")
	if code == 0 || !strings.Contains(stderr, "unknown takeover client") {
		t.Errorf("unknown client: code=%d stderr=%s", code, stderr)
	}
	_, stderr, code = clitest.RunCLIWithHome(t, home, "restore", cfgPath, "bogus")
	if code == 0 || !strings.Contains(stderr, "unknown takeover client") {
		t.Errorf("unknown restore: code=%d stderr=%s", code, stderr)
	}
}

// Regression: the interactive wizard replaced ~/.model-proxy/provider.json with
// only the freshly selected template providers, wiping every provider the
// per-HOME store already held (refreshed model lists, custom static
// providers). It must merge the selection in and keep existing entries.
func TestConfigInitWizard_MergesIntoExistingStore(t *testing.T) {
	home := t.TempDir()
	storePath := configdomain.ProviderStorePathUnder(home)
	existing := map[string]configdomain.Provider{
		"my-static": {Provider: "static", OpenAIBaseURL: "https://gw.example.invalid/v1", Models: []string{"m-custom"}},
		"zhipu":     {Provider: "zhipu", OpenAIBaseURL: "https://open.bigmodel.cn/api/paas/v4", Models: []string{"glm-refreshed"}},
	}
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := configdomain.SaveProviderStore(storePath, existing); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := runWizard(t, dir, home, wizardProviderAnswers(t, map[string]bool{"deepseek": true, "zhipu": true})); err != nil {
		t.Fatalf("wizard: %v", err)
	}
	store, err := configdomain.LoadProviderStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store["my-static"]; !ok {
		t.Errorf("wizard wiped existing provider my-static: %v", store)
	}
	if _, ok := store["deepseek"]; !ok {
		t.Errorf("selected provider deepseek not added: %v", store)
	}
	if got := store["zhipu"].Models; len(got) != 1 || got[0] != "glm-refreshed" {
		t.Errorf("existing zhipu block overwritten by the template: models = %v", got)
	}
}
