package cli_test

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cli "model-proxy/internal/cli"
	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
	"model-proxy/internal/takeover"
)

func init() {
	// Keep package cli_test output assertions immune to CLICOLOR_FORCE=1.
	display.ColorEnabled = false
}

// doctorLiveTestServer serves the canned /api/status + /api/requests pair that
// the renderDoctorLive integration tests drive (same httptest pattern as
// TestRenderStatusIntegration).
func doctorLiveTestServer(t *testing.T, statusJSON func(addr string) string, requestsJSON string) (addr string) {
	t.Helper()
	savedColor := display.ColorEnabled
	display.ColorEnabled = false
	t.Cleanup(func() { display.ColorEnabled = savedColor })
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	addr = ts.Listener.Addr().String()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, statusJSON(addr))
	})
	mux.HandleFunc("/api/requests", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, requestsJSON)
	})
	return addr
}

// doctorLiveTestCfg loads a config bound to the test server address (listen
// must point at the httptest listener — renderDoctorLive dials cfg.Listen).
func doctorLiveTestCfg(t *testing.T, addr, extra string) *configdomain.Config {
	t.Helper()
	cfg, err := configdomain.LoadConfigFromBytes("test", []byte("listen: "+addr+"\n"+extra))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

// TestRenderDoctorLiveRouteDown: every target of a route is cooling down
// (429-quota + circuit breaker) → the schedule's ordered list is empty, and
// the verdict must name the target count, the EARLIEST recovery across both
// cooldown kinds, and the unfreeze hint for that provider.
func TestRenderDoctorLiveRouteDown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	aqpUntil := time.Now().Add(20 * time.Minute).UTC().Format(time.RFC3339)
	zhipuUntil := time.Now().Add(45 * time.Minute).UTC().Format(time.RFC3339)
	statusJSON := func(addr string) string {
		return fmt.Sprintf(`{
		  "uptime":"3h12m0s","version":"0.4.2","listen":%q,
		  "health":{
		    "aqp":{"circuit_state":"closed","available":false,"rate_limited_until":%q,"rate_limit_kind":"quota"},
		    "zhipu":{"circuit_state":"open","available":false,"circuit_until":%q}
		  },
		  "quota":{},
		  "schedule":{"models":{"claude":{"first":"","ordered":[]}}},
		  "model_locks":{}
		}`, addr, aqpUntil, zhipuUntil)
	}
	addr := doctorLiveTestServer(t, statusJSON, `{"enabled":false,"records":[]}`)
	cfg := doctorLiveTestCfg(t, addr, `providers:
  aqp: {provider_id: aqp, openai_base_url: https://x}
  zhipu: {provider_id: zhipu, openai_base_url: https://y}
routes:
  claude:
    - {provider: aqp, model: glm-5.2, priority: 1}
    - {provider: zhipu, model: glm-5.2, priority: 2}
`)

	out, err := cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatalf("renderDoctorLive: %v", err)
	}
	aqpLocal, _ := time.Parse(time.RFC3339, aqpUntil)
	for _, want := range []string{
		"model-proxy doctor --live",
		"daemon running (v0.4.2, uptime 3h12m0s)",
		"Diagnosis",
		`✗ route "claude": 2 targets all unavailable`,
		"earliest recovery " + aqpLocal.Local().Format("15:04") + " (aqp, quota cooldown)",
		"[可立即执行] model-proxy unfreeze aqp",
		// Every provider (including aqp) pools via login -> quota fix suggests
		// adding an account.
		"[需要凭据] model-proxy login aqp",
		"request_log disabled",
		"not taken over",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// The zhipu circuit expires later — it must NOT be quoted as the earliest.
	if strings.Contains(out, "circuit breaker)") {
		t.Errorf("earliest recovery should pick the 20m quota cooldown, not the 45m circuit:\n%s", out)
	}
	// A fully-down route has no healthy landing line.
	if strings.Contains(out, `✓ route "claude"`) {
		t.Errorf("down route must not get a ✓ landing line:\n%s", out)
	}
}

// TestRenderDoctorLiveRouteDownModelLock: model locks (the third "target down"
// cause) don't appear in health at all — the verdict must still name the lock,
// and must match locks by the target's MODEL, not just the provider.
func TestRenderDoctorLiveRouteDownModelLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	lockUntil := time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)
	otherUntil := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	statusJSON := func(addr string) string {
		return fmt.Sprintf(`{
		  "uptime":"1m0s","version":"0.4.2","listen":%q,
		  "health":{},
		  "quota":{},
		  "schedule":{"models":{"claude":{"first":"","ordered":[]}}},
		  "model_locks":{
		    "zhipu":[{"model":"other-model","until":%q}],
		    "aqp":[{"model":"glm-5.2","until":%q}]
		  }
		}`, addr, otherUntil, lockUntil)
	}
	addr := doctorLiveTestServer(t, statusJSON, `{"enabled":false,"records":[]}`)
	cfg := doctorLiveTestCfg(t, addr, `providers:
  aqp: {provider_id: aqp, openai_base_url: https://x}
  zhipu: {provider_id: zhipu, openai_base_url: https://y}
routes:
  claude:
    - {provider: aqp, model: glm-5.2, priority: 1}
    - {provider: zhipu, model: glm-5.2, priority: 2}
`)

	out, err := cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatalf("renderDoctorLive: %v", err)
	}
	if !strings.Contains(out, "(aqp, model lock)") {
		t.Errorf("want (aqp, model lock) as the recovery cause:\n%s", out)
	}
	// zhipu's lock is on a DIFFERENT model (not the route's target) and expires
	// earlier — picking it would prove model-matching is broken.
	lockLocal, _ := time.Parse(time.RFC3339, lockUntil)
	if !strings.Contains(out, lockLocal.Local().Format("15:04")) {
		t.Errorf("want the 30m aqp lock time, not the earlier 5m unrelated lock:\n%s", out)
	}
}

// TestRenderDoctorLiveHealthy: all routes have an available target → the
// conclusion is clean, each route shows its current landing + quota, and the
// request_log section lists recent failures as context.
func TestRenderDoctorLiveHealthy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	failTs := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	statusJSON := func(addr string) string {
		return fmt.Sprintf(`{
		  "uptime":"2h15m3s","version":"0.4.2","listen":%q,
		  "health":{"volc":{"circuit_state":"closed","available":true}},
		  "quota":{"volc":{"Account":"work","RemainingPct":0.62,"Windows":[{"Label":"Daily","RemainingPct":0.62,"Ultimate":true}]}},
		  "schedule":{"models":{"pi":{"first":"volc","ordered":[{"provider":"volc","priority":1,"tier":"plan","surplus":1.2,"available":true}]}}},
		  "model_locks":{}
		}`, addr)
	}
	requests := fmt.Sprintf(`{"enabled":true,"records":[
	  {"ts":%q,"request_id":"1","protocol":"anthropic","path":"/v1/messages","exposed":"pi","provider":"volc","status":502,"latency_ms":1234},
	  {"ts":%q,"request_id":"2","protocol":"anthropic","path":"/v1/messages","exposed":"pi","provider":"volc","status":429,"latency_ms":56}
	]}`, failTs, failTs)
	addr := doctorLiveTestServer(t, statusJSON, requests)
	cfg := doctorLiveTestCfg(t, addr, `providers:
  volc: {provider_id: volcengine, openai_base_url: https://x}
routes:
  pi:
    - {provider: volc, model: glm-5.2, priority: 1}
`)

	out, err := cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatalf("renderDoctorLive: %v", err)
	}
	for _, want := range []string{
		"✓ no problems found",
		`✓ route "pi" → volc (62% remaining)`,
		"Recent failures",
		"pi → volc",
		"502",
		"429",
		// Failure follow-ups: 429 -> unfreeze the cooling provider, 5xx ->
		// re-probe the route's links with test.
		"[可立即执行] model-proxy unfreeze volc",
		"[可立即执行] model-proxy test pi",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// TestRenderDoctorLivePinQuotaWarnings: an active pin, a nearly-exhausted
// first-choice quota, and daemon warnings each produce their own ⚠ line.
func TestRenderDoctorLivePinQuotaWarnings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	statusJSON := func(addr string) string {
		return fmt.Sprintf(`{
		  "uptime":"1m0s","version":"0.4.2","listen":%q,
		  "health":{"aqp":{"circuit_state":"closed","available":true}},
		  "quota":{"aqp":{"RemainingPct":0.03}},
		  "schedule":{"models":{"claude":{"first":"aqp","pin":"aqp","pin_expires":"expires in 30m","ordered":[{"provider":"aqp","priority":1,"tier":"plan","surplus":0,"available":true}]}}},
		  "model_locks":{},
		  "warnings":["model \"glm\" served by 2 logged-in providers (a, b); auto-routing to a — add an explicit route to choose"]
		}`, addr)
	}
	addr := doctorLiveTestServer(t, statusJSON, `{"enabled":false,"records":[]}`)
	cfg := doctorLiveTestCfg(t, addr, `providers:
  aqp: {provider_id: aqp, openai_base_url: https://x}
routes:
  claude:
    - {provider: aqp, model: glm-5.2, priority: 1}
`)

	out, err := cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatalf("renderDoctorLive: %v", err)
	}
	for _, want := range []string{
		`⚠ route "claude" pinned to aqp`,
		"no failover while pinned",
		"[可立即执行] model-proxy unpin claude",
		`⚠ route "claude": aqp quota nearly exhausted (3% remaining)`,
		// Every provider (including aqp) pools via login.
		"[需要凭据] model-proxy login aqp",
		"served by 2 logged-in providers",
		// Daemon warnings are config-driven -> tagged config hint.
		"[需要改配置] 按提示修改 config.yaml，然后 model-proxy serve reload 生效",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// Warnings present → the clean-bill line must NOT appear.
	if strings.Contains(out, "no problems found") {
		t.Errorf("warnings must suppress the clean-bill line:\n%s", out)
	}
}

// TestRenderDoctorLiveDaemonDown mirrors TestRenderStatusDaemonDown: a refused
// connection is itself the diagnosis (the daemon isn't running).
func TestRenderDoctorLiveDaemonDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // bind then close → guaranteed connection refused

	cfg := doctorLiveTestCfg(t, addr, "providers:\n  aqp: {provider_id: aqp, openai_base_url: https://x}\n")
	_, err = cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err == nil {
		t.Fatal("want error for unreachable daemon")
	}
	if !strings.Contains(err.Error(), "cannot reach daemon") || !strings.Contains(err.Error(), "model-proxy serve") {
		t.Errorf("want the daemon-down hint, got %v", err)
	}
}

// TestRenderDoctorLiveWebDisabled: a 404 on /api/status means the daemon runs
// without web.enabled — same hint as serve status.
func TestRenderDoctorLiveWebDisabled(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	cfg := doctorLiveTestCfg(t, ts.Listener.Addr().String(), "providers:\n  aqp: {provider_id: aqp, openai_base_url: https://x}\n")
	_, err := cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err == nil || !strings.Contains(err.Error(), "web.enabled") {
		t.Fatalf("want web.enabled error, got %v", err)
	}
}

// TestDoctorLiveFlag: the --live scan follows the parseStatusFlags convention —
// exact match only, --config and its value are ignored (configPath owns them).
func TestDoctorLiveFlag(t *testing.T) {
	if cli.DoctorLive([]string{}) {
		t.Error("no args → false")
	}
	if !cli.DoctorLive([]string{"--live"}) {
		t.Error("--live → true")
	}
	if !cli.DoctorLive([]string{"--config", "x.yaml", "--live"}) {
		t.Error("--config must not swallow --live")
	}
	if cli.DoctorLive([]string{"--lives"}) {
		t.Error("--lives must not match --live")
	}
}

// TestCheckTakeoverDrift: the three takeover states — not taken over (no .bak),
// ok (pointer matches what takeover would write today), drift (mismatch or
// missing file). opencode's expected pointer carries the /v1 suffix; kimi's
// pointer is the base_url inside its [providers."<id>"] TOML section. Client
// files resolve from the preset templates under the isolated $HOME.
func TestCheckTakeoverDrift(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // preset template files + pool files resolve here
	proxyURL := "http://127.0.0.1:8314"
	cfg, err := configdomain.LoadConfigFromBytes("test", []byte(`listen: 127.0.0.1:8314
providers:
  aqp: {provider_id: aqp, openai_base_url: https://x}
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	bakDir := filepath.Join(home, ".model-proxy")

	write := func(rel, content string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// claude: taken over, pointer intact.
	write(".claude/settings.json", `{"env":{"ANTHROPIC_BASE_URL":"`+proxyURL+`","ANTHROPIC_AUTH_TOKEN":"PROXY_MANAGED"}}`)
	// opencode: taken over, but the config now points at a stale port (drift).
	write(".config/opencode/opencode.json", `{"provider":{"model-proxy":{"options":{"baseURL":"http://127.0.0.1:9999/v1"}}}}`)
	// codex: never taken over (no .bak, no file).
	// kimi: taken over, provider base_url matches what the kimi template writes.
	write(".kimi-code/config.toml", `[providers."model-proxy"]
type = "openai"
base_url = "`+proxyURL+`/v1"
api_key = "PROXY_MANAGED"
`)
	// pi: taken over, but the config file vanished (client reinstall).
	for _, name := range []string{"claude", "opencode", "kimi", "pi"} {
		if err := os.MkdirAll(bakDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bakDir, name+".bak"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	drift := cli.CheckTakeoverDrift(cfg, bakDir)
	byClient := map[string]takeover.ClientDrift{}
	for _, d := range drift {
		byClient[d.Client] = d
	}
	if c := byClient["claude"]; !c.Taken || !c.OK {
		t.Errorf("claude = %+v, want taken+ok", c)
	}
	if c := byClient["opencode"]; !c.Taken || c.OK ||
		c.Current != "http://127.0.0.1:9999/v1" || c.Expected != proxyURL+"/v1" {
		t.Errorf("opencode = %+v, want drift 9999/v1 vs %s/v1", c, proxyURL)
	}
	if c := byClient["codex"]; c.Taken {
		t.Errorf("codex = %+v, want not taken over", c)
	}
	if c := byClient["kimi"]; !c.Taken || !c.OK ||
		c.Current != proxyURL+"/v1" || c.Expected != proxyURL+"/v1" {
		t.Errorf("kimi = %+v, want taken+ok with current=expected=%s/v1", c, proxyURL)
	}
	if c := byClient["pi"]; !c.Taken || c.OK || c.Current != "(file missing)" {
		t.Errorf("pi = %+v, want drift (file missing)", c)
	}
}

// TestCheckTakeoverDrift_AfterRestore (M3): a deliberately restored client is
// NOT taken over anymore — Restore removes the .bak marker, so the drift
// check must not report the client as taken (let alone drifted) forever.
func TestCheckTakeoverDrift_AfterRestore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // preset template files + pool files resolve here
	cfg, err := configdomain.LoadConfigFromBytes("test", []byte(`listen: 127.0.0.1:8314
providers:
  aqp: {provider_id: aqp, openai_base_url: https://x}
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	bakDir := filepath.Join(home, ".model-proxy")
	claudeFile := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(claudeFile), 0o755); err != nil {
		t.Fatal(err)
	}

	// Takeover: back up the original, then rewrite the client file at the proxy.
	if err := os.WriteFile(claudeFile, []byte(`{"env":{"ORIGINAL":"1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := takeover.Backup(claudeFile, bakDir, "claude"); err != nil {
		t.Fatal(err)
	}
	cs, err := takeover.ListClients("claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := cs[0].Rewrite(cfg, nil, nil); err != nil {
		t.Fatal(err)
	}
	byClient := map[string]takeover.ClientDrift{}
	for _, d := range cli.CheckTakeoverDrift(cfg, bakDir) {
		byClient[d.Client] = d
	}
	if d := byClient["claude"]; !d.Taken || !d.OK {
		t.Fatalf("after takeover: %+v, want taken+ok", d)
	}

	// Restore: content comes back and the client is no longer "taken over".
	if err := takeover.Restore(claudeFile, bakDir, "claude"); err != nil {
		t.Fatal(err)
	}
	byClient = map[string]takeover.ClientDrift{}
	for _, d := range cli.CheckTakeoverDrift(cfg, bakDir) {
		byClient[d.Client] = d
	}
	if d := byClient["claude"]; d.Taken {
		t.Errorf("after restore: %+v, want not taken over (no drift)", d)
	}
}

// TestRenderDoctorLiveTakeoverDrift: end-to-end — a drifted client shows up
// both as a ⚠ verdict line (current vs expected + fix hint) and in the
// Takeover section's one-line summary.
func TestRenderDoctorLiveTakeoverDrift(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // takeover paths default under $HOME
	statusJSON := func(addr string) string {
		return fmt.Sprintf(`{
		  "uptime":"1m0s","version":"0.4.2","listen":%q,
		  "health":{"aqp":{"circuit_state":"closed","available":true}},
		  "quota":{"aqp":{"RemainingPct":0.9}},
		  "schedule":{"models":{"glm-5.2":{"first":"aqp","ordered":[{"provider":"aqp","priority":1,"tier":"plan","surplus":1,"available":true}]}}},
		  "model_locks":{}
		}`, addr)
	}
	addr := doctorLiveTestServer(t, statusJSON, `{"enabled":false,"records":[]}`)
	cfg := doctorLiveTestCfg(t, addr, `providers:
  aqp: {provider_id: aqp, openai_base_url: https://x}
routes:
  glm-5.2:
    - {provider: aqp, model: glm-5.2, priority: 1}
`)
	proxyURL := "http://" + addr
	write := func(rel, content string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(p, []byte(content), 0o600)
	}
	// claude: taken over, pointer intact → ✓.
	write(".claude/settings.json", `{"env":{"ANTHROPIC_BASE_URL":"`+proxyURL+`"}}`)
	// opencode: taken over, pointer stale → drift.
	write(".config/opencode/opencode.json", `{"provider":{"model-proxy":{"options":{"baseURL":"http://127.0.0.1:9999/v1"}}}}`)
	bakDir := filepath.Join(home, ".model-proxy")
	for _, name := range []string{"claude", "opencode"} {
		if err := os.MkdirAll(bakDir, 0o700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(bakDir, name+".bak"), []byte("{}"), 0o600)
	}

	out, err := cli.RenderDoctorLive(cfg, filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatalf("renderDoctorLive: %v", err)
	}
	for _, want := range []string{
		"takeover drift: opencode",
		"http://127.0.0.1:9999/v1",
		proxyURL + "/v1",
		"[可立即执行] model-proxy takeover opencode",
		"model-proxy restore opencode",
		"claude ✓",
		"opencode ✗ drift",
		"codex not taken over",
		"pi not taken over",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// TestRenderDoctorLiveQuotaHintsPoolProvider: a nearly-exhausted first choice
// on a POOL-capable provider (zhipu) gets the [需要凭据] login hint, and with
// another available target also the [可立即执行] temporary pin hint.
func TestRenderDoctorLiveQuotaHintsPoolProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	statusJSON := func(addr string) string {
		return fmt.Sprintf(`{
		  "uptime":"1m0s","version":"0.4.2","listen":%q,
		  "health":{"zhipu":{"circuit_state":"closed","available":true},"volc":{"circuit_state":"closed","available":true}},
		  "quota":{"zhipu":{"RemainingPct":0.04},"volc":{"RemainingPct":0.9}},
		  "schedule":{"models":{"claude":{"first":"zhipu","ordered":[
		    {"provider":"zhipu","priority":1,"tier":"plan","surplus":0,"available":true},
		    {"provider":"volc","priority":2,"tier":"plan","surplus":0,"available":true}
		  ]}}},
		  "model_locks":{}
		}`, addr)
	}
	addr := doctorLiveTestServer(t, statusJSON, `{"enabled":false,"records":[]}`)
	cfg := doctorLiveTestCfg(t, addr, `providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://x}
  volc: {provider_id: volcengine, openai_base_url: https://y}
routes:
  claude:
    - {provider: zhipu, model: glm-5.2, priority: 1}
    - {provider: volc, model: glm-5.2, priority: 2}
`)

	out, err := cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatalf("renderDoctorLive: %v", err)
	}
	for _, want := range []string{
		`⚠ route "claude": zhipu quota nearly exhausted (4% remaining)`,
		"[可立即执行] model-proxy pin claude volc",
		"[需要凭据] model-proxy login zhipu",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// Pool-capable provider -> no config-key hint for the quota finding.
	if strings.Contains(out, "[需要改配置] config.yaml 的 routes.claude") {
		t.Errorf("pool provider should get the login hint, not a config change:\n%s", out)
	}
}

// pooledRouteDownFixture builds the pooled route-down scene shared by the
// virtual-id tests: a zhipu pool with two accounts under an isolated HOME, one
// config route target on zhipu, and a daemon /api/status whose schedule shows
// the route fully down while health/model recovery horizons are keyed by the
// POOL VIRTUAL ids ("zhipu#<account>") — the keys the daemon's scheduler uses.
// It returns the rendered report and the sorted virtual ids.
func pooledRouteDownFixture(t *testing.T) (out string, vids []string, quotaUntil time.Time) {
	t.Helper()
	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "pool-key-1", "pool-key-2")

	quotaUntil = time.Now().Add(20 * time.Minute).UTC()
	quotaUntilStr := quotaUntil.Format(time.RFC3339)
	circuitUntil := time.Now().Add(45 * time.Minute).UTC().Format(time.RFC3339)

	// The health keys depend on the pool's virtual ids, so the config must load
	// (for PoolVirtuals) before the status JSON can name them. A handler that
	// reads the keys lazily keeps the fixture in one place.
	var cfg *configdomain.Config
	statusJSON := func(addr string) string {
		vids, _ = cli.PoolVirtuals(cfg, "zhipu")
		if len(vids) != 2 {
			t.Fatalf("PoolVirtuals = %v, want 2 virtual ids (pool not resolved — HOME seam broken?)", vids)
		}
		return fmt.Sprintf(`{
		  "uptime":"1m0s","version":"0.4.2","listen":%q,
		  "health":{
		    %q:{"circuit_state":"closed","available":false,"rate_limited_until":%q,"rate_limit_kind":"quota"},
		    %q:{"circuit_state":"open","available":false,"circuit_until":%q}
		  },
		  "quota":{},
		  "schedule":{"models":{"claude":{"first":"","ordered":[]}}},
		  "model_locks":{}
		}`, addr, vids[0], quotaUntilStr, vids[1], circuitUntil)
	}
	addr := doctorLiveTestServer(t, statusJSON, `{"enabled":false,"records":[]}`)
	cfg = doctorLiveTestCfg(t, addr, `providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://x}
routes:
  claude:
    - {provider: zhipu, model: glm-5.2, priority: 1}
`)

	out, err := cli.RenderDoctorLive(cfg, filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatalf("renderDoctorLive: %v", err)
	}
	return out, vids, quotaUntil
}

// TestRenderDoctorLivePooledRouteDownVirtualIDs pins LiveTargets' pool
// expansion (live.go): a route with ONE config target on a pooled provider
// must be diagnosed over the pool's virtual accounts — the target count says
// 2 (not 1), and the earliest-recovery scan must match /api/status entries
// keyed by the virtual ids (a bare "zhipu" key would never match and the
// recovery line would vanish).
func TestRenderDoctorLivePooledRouteDownVirtualIDs(t *testing.T) {
	out, vids, quotaUntil := pooledRouteDownFixture(t)

	if !strings.Contains(out, `✗ route "claude": 2 targets all unavailable`) {
		t.Errorf("pooled route-down must expand 1 config target to 2 pool virtuals:\n%s", out)
	}
	// The earliest horizon is vids[0]'s 20m quota cooldown (vids[1]'s circuit
	// opens later). Matching it proves the health lookup went through the
	// virtual id keys.
	if !strings.Contains(out, "earliest recovery "+quotaUntil.Local().Format("15:04")+" ("+vids[0]+", quota cooldown)") {
		t.Errorf("earliest recovery must resolve through the virtual-id health key %q:\n%s", vids[0], out)
	}
	if strings.Contains(out, "circuit breaker)") {
		t.Errorf("earliest recovery should pick the 20m quota cooldown, not the 45m circuit:\n%s", out)
	}
}

// TestRenderDoctorLiveHintsUsePoolParentName pins poolParent (live.go): the
// action hints must name the config-level POOL PARENT (the identifier
// login/unfreeze take), never the virtual account id — CLI.md §12: "建议里的
// provider 一律用池父名（虚拟 id `parent#<account>` 归一到 `parent`）".
func TestRenderDoctorLiveHintsUsePoolParentName(t *testing.T) {
	out, _, _ := pooledRouteDownFixture(t)

	for _, want := range []string{
		"[可立即执行] model-proxy unfreeze zhipu，或等冷却到期自动恢复",
		// zhipu is pool-capable and the cause is a quota cooldown -> the
		// account-pool login remedy, addressed to the parent name.
		"[需要凭据] model-proxy login zhipu（账号池 provider 可再加一个账号分担配额）",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("hint missing parent-name form %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "unfreeze zhipu#") || strings.Contains(out, "login zhipu#") {
		t.Errorf("hints must address the pool parent, never a virtual account id:\n%s", out)
	}
}

// TestRenderDoctorLiveHTTPError: a non-200 /api/status surfaces the daemon
// error (status + truncated body), mirroring serve status — same failure
// family CLI.md §12 documents as "同 §10 的 4 类".
func TestRenderDoctorLiveHTTPError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer ts.Close()
	cfg := doctorLiveTestCfg(t, ts.Listener.Addr().String(), "providers:\n  aqp: {provider_id: aqp, openai_base_url: https://x}\n")
	_, err := cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err == nil || !strings.Contains(err.Error(), "daemon returned HTTP 500: boom") {
		t.Fatalf("want HTTP 500 error with body, got %v", err)
	}
}

// TestRenderDoctorLiveParseError: a 200 with a non-JSON body fails loudly
// instead of rendering an empty diagnosis.
func TestRenderDoctorLiveParseError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not-json{"))
	}))
	defer ts.Close()
	cfg := doctorLiveTestCfg(t, ts.Listener.Addr().String(), "providers:\n  aqp: {provider_id: aqp, openai_base_url: https://x}\n")
	_, err := cli.RenderDoctorLive(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	if err == nil || !strings.Contains(err.Error(), "parse status response") {
		t.Fatalf("want parse error, got %v", err)
	}
}

func TestQuotaSourceLabel(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want string
	}{
		{"aqp", "monthly_usage"},
		{"codex", "wham/usage"},
		{"zhipu", "quota/limit"},
		{"volcengine", "GetAFPUsage (AK/SK)"},
		{"deepseek", "user/balance"},
		{"kimi-code", "usages"},
		{"openrouter", "api/v1/key"},
		{"step-plan", "usage"},
		{"opencode-go", "usage"},
		{"unknown", "(none → unknown at runtime)"},
	} {
		if got := cli.QuotaSourceLabel(tc.id); got != tc.want {
			t.Errorf("cli.QuotaSourceLabel(%q)=%q want %q", tc.id, got, tc.want)
		}
	}
}

// TestDryRunOrder: offline order is priority asc — and the config `billing:`
// label must NOT act as a tier input. The live scheduler's tier comes from the
// measured quota snapshot (plan < unknown < payg); offline there is no
// measurement, so a pay-as-you-go LABEL cannot demote a priority-1 target
// behind priority-2/3 ones. Real tier/surplus ordering needs `doctor --live`.
func TestDryRunOrder(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"plana": {}, "planb": {}, "payg": {Billing: "pay-as-you-go"},
	}}
	targets := []configdomain.RouteTarget{
		{Provider: "payg", Priority: 1},
		{Provider: "planb", Priority: 3},
		{Provider: "plana", Priority: 2},
	}
	got := cli.DryRunOrder(cfg, targets)
	want := []string{"payg", "plana", "planb"}
	if len(got) != len(want) {
		t.Fatalf("len=%d, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if i >= len(got) || got[i].Provider != w {
			t.Errorf("pos %d: got %+v, want %q", i, got, w)
		}
	}
}

func TestPeakSummary(t *testing.T) {
	if got := cli.PeakSummary(nil); got != "-" {
		t.Errorf("empty peakSummary=%q, want -", got)
	}
	got := cli.PeakSummary(configdomain.PeakConfig{{Window: "09:00-12:00", Multiplier: 2}})
	if !strings.Contains(got, "09:00-12:00") || !strings.Contains(got, "×2") {
		t.Errorf("peakSummary=%q, want window + mult", got)
	}
	if got := cli.PeakSummary(configdomain.PeakConfig{{Window: "09:00-12:00"}}); !strings.Contains(got, "×2") {
		t.Errorf("default multiplier: %q, want ×2", got)
	}
}
