package cli

import (
	"os"
	"strings"
	"testing"

	"model-proxy/internal/accounts"
	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
)

// --- doctor: pool rendered as parent + account count + virtual ids ---

// TestCmdDoctor_PoolGrouping runs cmdDoctor in-process on a config with a
// 3-account zhipu pool and asserts:
//   - the parent name "zhipu" appears (not just opaque virtual ids)
//   - the account count "(3 accounts)" is shown
//   - each virtual id (zhipu#<id>) is listed
//   - the session-sticky round-robin note is present (offline: no live quota)
func TestCmdDoctor_PoolGrouping(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "K1", "K2", "K3")
	cfgPath := clitest.WriteTempConfig(t, `listen: 127.0.0.1:1
providers:
  zhipu:
    openai_base_url: https://zhipu.invalid/api/paas/v4
    provider_id: zhipu
    models:
      - glm-5.2
routes:
  glm-5.2:
    - {provider: zhipu, model: glm-5.2, priority: 1}
`)

	out := clitest.GrabStdout(t, func() { CmdDoctor([]string{"--config", cfgPath}, mustCfg(t, cfgPath), cfgPath) })

	if !strings.Contains(out, "zhipu") {
		t.Errorf("doctor output missing parent name zhipu:\n%s", out)
	}
	if !strings.Contains(out, "3 accounts") {
		t.Errorf("doctor output missing '3 accounts':\n%s", out)
	}
	// Each virtual id from the pool appears (parent is shown expanded).
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	for _, a := range pool.Accounts {
		vid := "zhipu#" + a.ID
		if !strings.Contains(out, vid) {
			t.Errorf("doctor output missing virtual id %q:\n%s", vid, out)
		}
	}
	// Session-sticky round-robin note (offline path).
	if !strings.Contains(out, "round-robin") {
		t.Errorf("doctor output missing 'round-robin' note:\n%s", out)
	}
}

// TestCmdDoctor_SingleProviderNoPool verifies the non-pooled path is unchanged:
// no "(N accounts)" annotation, no virtual ids.
func TestCmdDoctor_SingleProviderNoPool(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(home+"/.model-proxy", 0o700)
	// No pool file → single-account path; provider name appears plainly.
	cfgPath := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	out := clitest.GrabStdout(t, func() { CmdDoctor([]string{"--config", cfgPath}, mustCfg(t, cfgPath), cfgPath) })
	if !strings.Contains(out, "aqp") {
		t.Errorf("doctor output missing provider aqp:\n%s", out)
	}
	if strings.Contains(out, "accounts") {
		t.Errorf("non-pooled doctor output should not mention accounts:\n%s", out)
	}
	if strings.Contains(out, "#") {
		t.Errorf("non-pooled doctor output should not contain virtual ids:\n%s", out)
	}
}

// TestCmdDoctor_PayGoWarningConditional pins the "no plan provider" warning to
// the config billing label: a route whose only target is plan-billed (or leaves
// billing unset, the plan default) must NOT warn, a pay-as-you-go target must.
// Regression: 77826e3 removed the tier column and with it the hasPlan
// assignment, making the warning (and the exit-code warning count) unconditional.
func TestCmdDoctor_PayGoWarningConditional(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(home+"/.model-proxy", 0o700)
	run := func(billing string) string {
		cfgPath := clitest.WriteTempConfig(t, `listen: 127.0.0.1:1
providers:
  zhipu:
    openai_base_url: https://x.invalid
    provider_id: zhipu
    billing: `+billing+`
routes:
  glm:
    - {provider: zhipu, model: glm-5.2, priority: 1}
`)
		out := clitest.GrabStdout(t, func() { CmdDoctor([]string{"--config", cfgPath}, mustCfg(t, cfgPath), cfgPath) })
		return out
	}
	for _, billing := range []string{"plan", `""`} {
		if out := run(billing); strings.Contains(out, "no plan provider") {
			t.Errorf("billing %q: unexpected 'no plan provider' warning:\n%s", billing, out)
		}
	}
	if out := run("pay-as-you-go"); !strings.Contains(out, "no plan provider — only pay-as-you-go") {
		t.Errorf("pay-as-you-go: missing 'no plan provider' warning:\n%s", out)
	}
}

// TestDoctorWithCfg_SwitchMarginIsEffectiveValue: the Scheduling line reports
// the margin the scheduler runs with. An unset quota_switch_margin means the
// default — like every other field on the line, it must print through the
// effective value, never the raw config integer (0 reads as "switch on any
// difference").
func TestDoctorWithCfg_SwitchMarginIsEffectiveValue(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(home+"/.model-proxy", 0o700)
	run := func(margin int) string {
		cfg := &configdomain.Config{Scheduling: configdomain.Scheduling{QuotaSwitchMargin: margin}}
		return clitest.GrabStdout(t, func() { DoctorWithCfg(cfg) })
	}
	for _, tc := range []struct {
		margin int
		want   string
	}{
		{0, "quota_switch_margin=15 pts"},
		{25, "quota_switch_margin=25 pts"},
	} {
		out := run(tc.margin)
		if !strings.Contains(out, tc.want) {
			t.Errorf("quota_switch_margin=%d: Scheduling line lacks %q:\n%s", tc.margin, tc.want, out)
		}
	}
}

// TestCmdDoctor_ConversionReport: a route target declaring a backend protocol is
// surfaced in the doctor report with its protocol + the fixed lossy-items list.
func TestCmdDoctor_ConversionReport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(home+"/.model-proxy", 0o700)
	cfgPath := clitest.WriteTempConfig(t, `listen: 127.0.0.1:1
providers:
  oai:
    openai_base_url: https://x.invalid
    anthropic_base_url: https://x.invalid
    provider_id: static
routes:
  claude-x:
    - {provider: oai, model: gpt-x, priority: 1, protocol: openai}
`)
	out := clitest.GrabStdout(t, func() { CmdDoctor([]string{"--config", cfgPath}, mustCfg(t, cfgPath), cfgPath) })
	// Matrix-driven conversion report: one line per inbound protocol that
	// would convert to the declared backend protocol, with the scanner
	// refusals (fail-closed) and the documented degradations.
	for _, want := range []string{
		"anthropic→openai: refuses mcp, hosted_tool, content_block",
		"responses→openai: refuses logprobs, hosted_tool, input_item, audio",
		"thinking (signed replay rides the reasoning_details extension",
		"multimodal output",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor missing capability line %q:\n%s", want, out)
		}
	}
	// The declared backend protocol stays visible per target.
	if !strings.Contains(out, "protocol openai") && !strings.Contains(out, "→openai") {
		t.Errorf("doctor missing the declared protocol:\n%s", out)
	}
}

// TestDoctorShowsCredentialStoreBackend pins that doctor names the active
// credential storage backend so operators see where credentials live at rest.
func TestDoctorShowsCredentialStoreBackend(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := configdomain.LoadConfigFromBytes("config.yaml", []byte(minimalDoctorConfig))
	if err != nil {
		t.Fatalf("config rejected: %v", err)
	}
	prevBackend := accounts.ProcessBackend()
	accounts.SetProcessCredentialsMode("file")
	t.Cleanup(func() { accounts.SetProcessBackend(prevBackend) })
	out := clitest.GrabStdout(t, func() { DoctorWithCfg(cfg) })
	if !strings.Contains(out, "credentials: file") {
		t.Errorf("doctor output missing credentials backend line:\n%s", out)
	}
	if !strings.Contains(out, "~/.model-proxy") {
		t.Errorf("file-mode backend must name the storage location:\n%s", out)
	}
}

const minimalDoctorConfig = `
listen: 127.0.0.1:15721
log_level: info
providers:
  zhipu:
    provider_id: zhipu
    openai_base_url: https://open.bigmodel.cn/api/paas/v4
    models: [glm-5.2]
`

func TestCLI_DoctorValidConfig(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	stdout, _, code := clitest.RunCLI(t, "doctor", cfg)
	if code != 0 {
		t.Fatalf("doctor exit=%d want 0", code)
	}
	if !strings.Contains(stdout, "config valid") {
		t.Errorf("doctor output missing 'config valid':\n%s", stdout)
	}
}

func TestCLI_DoctorInvalidConfig(t *testing.T) {
	bad := `listen: 127.0.0.1:15721
providers:
  aqp:
    openai_base_url: https://x
    provider_id: aqp
    anthropic_base_url: https://x/v1   # invalid: ends with /v1
    models: []
routes: {}
`
	cfg := clitest.WriteTempConfig(t, bad)
	stdout, _, code := clitest.RunCLI(t, "doctor", cfg)
	if code == 0 {
		t.Error("doctor invalid config: exit=0 want non-zero")
	}
	if !strings.Contains(stdout, "config invalid") {
		t.Errorf("doctor invalid stdout missing 'config invalid':\n%s", stdout)
	}
}
