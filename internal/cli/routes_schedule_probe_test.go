package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

const routesCmdConfig = `listen: 127.0.0.1:15721
providers:
  kimi-code:
    provider_id: kimi-code
    openai_base_url: https://kc.example/v1
    priority: 1
    alias: {k3: kimi-k3}
    models: [k3, kimi-for-coding]
  aqp:
    provider_id: aqp
    openai_base_url: https://aqp.example/v1
    priority: 2
    models: [kimi-k3]
  deepseek:
    provider_id: deepseek
    openai_base_url: https://ds.example/v1
    priority: 4
    billing: pay-as-you-go
    models: [deepseek-v4-pro]
`

func TestCLI_RoutesList(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, routesCmdConfig)
	stdout, _, code := clitest.RunCLI(t, "routes", cfgPath)
	if code != 0 {
		t.Fatalf("routes exit=%d stderr-missing", code)
	}
	if !strings.Contains(stdout, "kimi-k3") || !strings.Contains(stdout, "kimi-code/k3") || !strings.Contains(stdout, "aqp/kimi-k3") {
		t.Errorf("route list should show the aggregated kimi-k3 row with real upstream names:\n%s", stdout)
	}
	if !strings.Contains(stdout, "kimi-for-coding") {
		t.Errorf("route list should include kimi-for-coding:\n%s", stdout)
	}
	if i, j := strings.Index(stdout, "kimi-code/k3"), strings.Index(stdout, "aqp/kimi-k3"); !(i >= 0 && j > i) {
		t.Errorf("targets must be ordered by priority (kimi-code before aqp):\n%s", stdout)
	}
}

func TestCLI_RoutesDetail(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, routesCmdConfig)
	stdout, _, code := clitest.RunCLI(t, "routes", cfgPath, "kimi-k3")
	if code != 0 {
		t.Fatalf("routes kimi-k3 exit=%d", code)
	}
	for _, want := range []string{"route kimi-k3", "alias of kimi-code/k3", "kimi-code", "model=k3", "priority=1", "aqp", "priority=2"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("detail output missing %q:\n%s", want, stdout)
		}
	}

	stdout, _, _ = clitest.RunCLI(t, "routes", cfgPath, "deepseek-v4-pro")
	if !strings.Contains(stdout, "billing=pay-as-you-go") {
		t.Errorf("detail should show the configured billing method:\n%s", stdout)
	}
}

func TestCLI_RoutesUnknownModel(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, routesCmdConfig)
	_, stderr, code := clitest.RunCLI(t, "routes", cfgPath, "nope")
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(stderr, "no route for model \"nope\"") || !strings.Contains(stderr, "kimi-k3") {
		t.Errorf("stderr should name the model and the available routes:\n%s", stderr)
	}
}

// --- cmdSchedule success path: mock daemon returning valid JSON ---
//
// cmdSchedule does http.Get("http://"+cfg.listen+"/debug/schedule"). We point
// cfg.listen at a local mock server that returns a valid schedule JSON, then
// call cmdSchedule in-process and assert it prints the first-choice provider.

func TestCmdSchedule_ParsesDaemonResponse(t *testing.T) {
	// Stand up a tiny mock daemon.
	mock := newMockScheduleDaemon(t, "glm-5.2", "aqp")
	defer mock.Close()

	// Write a config whose listen matches the mock.
	cfgPath := clitest.WriteTempConfig(t, "listen: "+mock.listen+"\nproviders:\n  aqp:\n    openai_base_url: https://x\n    provider_id: aqp\n    models:\n      - glm-5.2\nroutes:\n  glm-5.2:\n    - {provider: aqp, model: glm-5.2}\n")

	// cmdSchedule reads cliframework.ConfigPath(args) and hits the daemon. In-process.
	out := clitest.GrabStdout(t, func() { RunSchedule([]string{"--config", cfgPath}) })
	if !strings.Contains(out, "glm-5.2") {
		t.Errorf("schedule output missing model glm-5.2:\n%s", out)
	}
	if !strings.Contains(out, "aqp") {
		t.Errorf("schedule output missing provider aqp:\n%s", out)
	}
}

// mockScheduleDaemon is a minimal /debug/schedule server for cmdSchedule tests.
type mockScheduleDaemon struct {
	*httptest.Server
	listen string
}

func newMockScheduleDaemon(t *testing.T, model, first string) *mockScheduleDaemon {
	t.Helper()
	// Capture the address the test server binds to.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/debug/schedule" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("content-type", "application/json")
		// Minimal valid schedule payload matching cmdSchedule's parser.
		body := `{"models":{"` + model + `":{"first":"` + first + `","ordered":[{"provider":"` + first + `","priority":1,"tier":"unknown","surplus":0,"available":true,"peak":false}],"sticky":"` + first + `","sticky_dwell_remaining_sec":300}}}`
		w.Write([]byte(body))
	}))
	// Derive the host:port from srv.URL (http://127.0.0.1:PORT).
	listen := strings.TrimPrefix(srv.URL, "http://")
	return &mockScheduleDaemon{Server: srv, listen: listen}
}

// --- cmdSchedule: no routes → "(no routes)" ---

func TestCmdSchedule_NoRoutes(t *testing.T) {
	// Mock daemon returning an empty models map.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"models":{}}`))
	}))
	defer srv.Close()
	listen := strings.TrimPrefix(srv.URL, "http://")
	cfgPath := clitest.WriteTempConfig(t, "listen: "+listen+"\nproviders:\n  aqp:\n    openai_base_url: https://x\n    provider_id: aqp\n    models:\n      - m\nroutes:\n  m:\n    - {provider: aqp, model: m}\n")
	out := clitest.GrabStdout(t, func() { RunSchedule([]string{"--config", cfgPath}) })
	if !strings.Contains(out, "no routes") {
		t.Errorf("schedule empty models: want '(no routes)':\n%s", out)
	}
}

// --- schedule: live daemon payload rendered with pool grouping ---

// TestCmdSchedule_PoolGrouping stands up a mock /debug/schedule daemon whose
// payload describes a 2-account zhipu pool (virtuals carrying pool_parent), and
// asserts cmdSchedule's text output groups them under a "pool:" header.
func TestCmdSchedule_PoolGrouping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/debug/schedule" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("content-type", "application/json")
		// Payload mirrors what scheduleStatus would emit for a 2-account pool.
		w.Write([]byte(`{"models":{"glm-5.2":{"first":"zhipu#acc-a","ordered":[{"provider":"zhipu#acc-a","pool_parent":"zhipu","priority":1,"tier":"plan","surplus":0.5,"available":true,"peak":false},{"provider":"zhipu#acc-b","pool_parent":"zhipu","priority":1,"tier":"plan","surplus":0.4,"available":true,"peak":false}],"pools":[{"parent":"zhipu","accounts":2,"available":2}]}}}`))
	}))
	defer srv.Close()
	listen := strings.TrimPrefix(srv.URL, "http://")
	cfgPath := clitest.WriteTempConfig(t, "listen: "+listen+"\nproviders:\n  zhipu:\n    openai_base_url: https://x\n    provider_id: zhipu\n    models:\n      - glm-5.2\nroutes:\n  glm-5.2:\n    - {provider: zhipu, model: glm-5.2}\n")

	out := clitest.GrabStdout(t, func() { RunSchedule([]string{"--config", cfgPath}) })
	if !strings.Contains(out, "glm-5.2") {
		t.Errorf("schedule output missing model:\n%s", out)
	}
	// Pool header: "pool: zhipu (2 accounts)" or similar — at minimum the
	// parent name + account count must appear together so a human can see it's
	// a pool.
	if !strings.Contains(out, "pool:") {
		t.Errorf("schedule output missing 'pool:' header:\n%s", out)
	}
	if !strings.Contains(out, "zhipu") {
		t.Errorf("schedule output missing parent name zhipu:\n%s", out)
	}
	if !strings.Contains(out, "2 accounts") {
		t.Errorf("schedule output missing '2 accounts':\n%s", out)
	}
	// Virtual ids are still listed (each carries its own surplus).
	if !strings.Contains(out, "zhipu#acc-a") || !strings.Contains(out, "zhipu#acc-b") {
		t.Errorf("schedule output missing virtual ids:\n%s", out)
	}
}

// TestCmdSchedule_NonPooledUnchanged verifies a non-pooled schedule payload
// (no pool_parent, no pools) renders without a pool header.
func TestCmdSchedule_NonPooledUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"models":{"m":{"first":"aqp","ordered":[{"provider":"aqp","priority":1,"tier":"plan","surplus":0,"available":true,"peak":false}]}}}`))
	}))
	defer srv.Close()
	listen := strings.TrimPrefix(srv.URL, "http://")
	cfgPath := clitest.WriteTempConfig(t, "listen: "+listen+"\nproviders:\n  aqp:\n    openai_base_url: https://x\n    provider_id: aqp\n    models:\n      - m\nroutes:\n  m:\n    - {provider: aqp, model: m}\n")
	out := clitest.GrabStdout(t, func() { RunSchedule([]string{"--config", cfgPath}) })
	if !strings.Contains(out, "aqp") {
		t.Errorf("schedule output missing provider aqp:\n%s", out)
	}
	if strings.Contains(out, "pool:") {
		t.Errorf("non-pooled schedule should not emit pool header:\n%s", out)
	}
}

func TestCLI_ScheduleNoDaemon(t *testing.T) {
	// Use a port nothing is listening on to guarantee "cannot reach daemon".
	cfg := clitest.WriteTempConfig(t, "listen: 127.0.0.1:1\nproviders:\n  aqp:\n    openai_base_url: https://x\n    provider_id: aqp\n    models:\n      - m\nroutes:\n  m:\n    - {provider: aqp, model: m}\n")
	_, stderr, code := clitest.RunCLI(t, "schedule", cfg)
	if code == 0 {
		t.Error("schedule no daemon: exit=0 want non-zero")
	}
	// Assert the specific "cannot reach" message (not a 3-way OR that a panic
	// stack trace would pass).
	if !strings.Contains(stderr, "cannot reach") {
		t.Errorf("schedule no-daemon stderr missing 'cannot reach':\n%s", stderr)
	}
}

// This file covers `model-proxy test <model>`. climodels.CmdTest os.Exits, so
// the end-to-end cases run through the TestHelperProcess subprocess harness
// (subprocess_test_support_test.go) against an httptest fake upstream.

// testCLIConfig renders a one-provider config pointing at the fake upstream.
func testCLIConfig(upstream string) string {
	return `listen: 127.0.0.1:0
providers:
  zhipu: {provider_id: zhipu, openai_base_url: ` + upstream + `, models: [glm-5.2]}
routes:
  glm-test:
    - {provider: zhipu, model: glm-5.2, priority: 1}
`
}

// TestCLI_TestOK: a 200 upstream makes the single target callable → ✓ line, exit 0.
func TestCLI_TestOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "KEY-A")
	cfgPath := clitest.WriteTempConfig(t, testCLIConfig(srv.URL))

	stdout, stderr, code := clitest.RunCLIWithHome(t, home, "test", cfgPath, "glm-test")
	if code != 0 {
		t.Fatalf("test exit=%d want 0; stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "✓ glm-test → zhipu (glm-5.2) — HTTP 200") {
		t.Errorf("stdout missing ✓ probe line:\n%s", stdout)
	}
}

// TestCLI_TestAllFail: a 401 upstream fails every target → ✗ line with the
// upstream error code+message, exit 1.
func TestCLI_TestAllFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":{"code":"InvalidKey","message":"bad key"}}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "KEY-A")
	cfgPath := clitest.WriteTempConfig(t, testCLIConfig(srv.URL))

	stdout, _, code := clitest.RunCLIWithHome(t, home, "test", cfgPath, "glm-test")
	if code != 1 {
		t.Fatalf("test exit=%d want 1", code)
	}
	if !strings.Contains(stdout, "✗ glm-test → zhipu (glm-5.2) — HTTP 401") {
		t.Errorf("stdout missing ✗ probe line:\n%s", stdout)
	}
	if !strings.Contains(stdout, "InvalidKey: bad key") {
		t.Errorf("stdout missing upstream reason:\n%s", stdout)
	}
}

// TestCLI_TestNoRoute: an unrouted model exits 1 and lists the available routes.
func TestCLI_TestNoRoute(t *testing.T) {
	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	cfgPath := clitest.WriteTempConfig(t, testCLIConfig("https://example.invalid"))

	_, stderr, code := clitest.RunCLIWithHome(t, home, "test", cfgPath, "ghost-model")
	if code != 1 {
		t.Fatalf("test exit=%d want 1", code)
	}
	if !strings.Contains(stderr, `no route for model "ghost-model"`) {
		t.Errorf("stderr missing no-route error:\n%s", stderr)
	}
	if !strings.Contains(stderr, "glm-test") {
		t.Errorf("stderr should list available routes:\n%s", stderr)
	}
}

// TestCLI_TestClaudeAliasRoute: a claude-* alias exposed via an explicit route
// resolves and probes that route's targets (the post-claude_mapping way to
// serve claude client aliases).
func TestCLI_TestClaudeAliasRoute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "KEY-A")
	cfgPath := clitest.WriteTempConfig(t, `listen: 127.0.0.1:0
providers:
  zhipu: {provider_id: zhipu, openai_base_url: `+srv.URL+`, models: [glm-5.2]}
routes:
  claude-sonnet-x: [{provider: zhipu, model: glm-5.2}]
`)

	stdout, _, code := clitest.RunCLIWithHome(t, home, "test", cfgPath, "claude-sonnet-x")
	if code != 0 {
		t.Fatalf("test exit=%d want 0", code)
	}
	if !strings.Contains(stdout, "✓ claude-sonnet-x → zhipu (glm-5.2)") {
		t.Errorf("stdout missing ✓ probe line for alias route:\n%s", stdout)
	}
}

// TestCLI_TestPriorityOrder: targets are probed in priority order (lower
// first), not config order; one callable target is enough for exit 0.
func TestCLI_TestPriorityOrder(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`{}`))
	}))
	defer okSrv.Close()
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`boom`))
	}))
	defer badSrv.Close()

	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "KEY-A")
	clitest.WritePoolFile(t, "deepseek", "deepseek", "KEY-B")
	cfgPath := clitest.WriteTempConfig(t, `listen: 127.0.0.1:0
providers:
  zhipu: {provider_id: zhipu, openai_base_url: `+okSrv.URL+`, models: [glm-5.2]}
  deepseek: {provider_id: deepseek, openai_base_url: `+badSrv.URL+`, models: [deepseek-v4-pro]}
routes:
  glm-test:
    - {provider: zhipu, model: glm-5.2, priority: 2}
    - {provider: deepseek, model: deepseek-v4-pro, priority: 1}
`)

	stdout, _, code := clitest.RunCLIWithHome(t, home, "test", cfgPath, "glm-test")
	if code != 0 {
		t.Fatalf("test exit=%d want 0 (zhipu callable)", code)
	}
	// deepseek (priority 1) probed before zhipu (priority 2) despite config order.
	di := strings.Index(stdout, "→ deepseek")
	zi := strings.Index(stdout, "→ zhipu")
	if di < 0 || zi < 0 || di > zi {
		t.Errorf("probe order wrong (deepseek p1 must precede zhipu p2):\n%s", stdout)
	}
	if !strings.Contains(stdout, "✗ glm-test → deepseek") || !strings.Contains(stdout, "✓ glm-test → zhipu") {
		t.Errorf("expected ✗ deepseek + ✓ zhipu lines:\n%s", stdout)
	}
}

func TestProbeRouteTarget_DoesNotMutateSharedClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "KEY-A")

	cfg := &configdomain.Config{
		Scheduling: configdomain.Scheduling{UpstreamTimeout: "9s"},
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", OpenAIBaseURL: srv.URL, Models: []string{"glm-5.2"}},
		},
	}
	provCfg := cfg.Providers["zhipu"]
	shared := ProviderClient(cfg, &provCfg)
	origTimeout := shared.Timeout

	ok, status, reason, _ := probeRouteTarget(cfg, configdomain.RouteTarget{Provider: "zhipu", Model: "glm-5.2"})
	if !ok || status != 200 {
		t.Fatalf("probeRouteTarget = (ok=%v, status=%d, reason=%q), want ok=true, status=200", ok, status, reason)
	}
	if shared.Timeout != origTimeout || origTimeout == 9*time.Second {
		t.Fatalf("shared ProviderClient.Timeout mutated from %v to %v", origTimeout, shared.Timeout)
	}
}

// --- testTargetsFor (in-process): explicit sort, derived fallback, miss ---

func TestTestTargetsFor(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "KEY-A")

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zhipu": {OpenAIBaseURL: "https://z", Provider: "zhipu", Models: []string{"glm-implicit"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"glm-explicit": {
				{Provider: "zhipu", Model: "glm-5.2", Priority: 2},
				{Provider: "zhipu", Model: "glm-5.1", Priority: 1},
			},
		},
	}

	// Explicit route: sorted by priority asc.
	got := testTargetsFor(cfg, "glm-explicit")
	if len(got) != 2 || got[0].Model != "glm-5.1" || got[1].Model != "glm-5.2" {
		t.Errorf("explicit targets=%+v want priority-sorted [glm-5.1 glm-5.2]", got)
	}

	// No explicit route: derived fallback (provider's model list).
	got = testTargetsFor(cfg, "glm-implicit")
	if len(got) != 1 || got[0] != (configdomain.RouteTarget{Provider: "zhipu", Model: "glm-implicit"}) {
		t.Errorf("derived targets=%+v want single zhipu target", got)
	}

	// Neither explicit nor derived: nil.
	if got := testTargetsFor(cfg, "nope"); got != nil {
		t.Errorf("unrouted model targets=%+v want nil", got)
	}
}

// routeTestCountingUpstream is a probe upstream that answers 200 and counts
// its requests.
func routeTestCountingUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hits.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// TestCLI_TestSkipsOperatorDisabledTargets: `test <model>` never probes a
// target the operator disabled (disabled_models.json under the command home):
// the target prints a skip line, draws no upstream request, and the exit code
// follows the targets that were probed. With every target disabled there is
// nothing to test and the command exits 1 without a request. The daemon twin
// (POST /api/routes/test) answers the same targets as skipped rows.
func TestCLI_TestSkipsOperatorDisabledTargets(t *testing.T) {
	offUp, offHits := routeTestCountingUpstream(t)
	liveUp, liveHits := routeTestCountingUpstream(t)
	config := fmt.Sprintf(`listen: 127.0.0.1:0
providers:
  off: {provider_id: zhipu, openai_base_url: %s, models: [m]}
  live: {provider_id: zhipu, openai_base_url: %s, models: [m]}
routes:
  m:
    - {provider: off, model: m, priority: 1}
    - {provider: live, model: m, priority: 2}
`, offUp.URL, liveUp.URL)

	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "off", "zhipu", "KEY-A")
	clitest.WritePoolFile(t, "live", "zhipu", "KEY-B")
	cfgPath := clitest.WriteTempConfig(t, config)
	disabledPath := runtimewire.DisabledModelsPathForHome(home)
	if err := runtimewire.SaveDisabledModelsFile(disabledPath, map[string][]string{"off": {"m"}}); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := clitest.RunCLIWithHome(t, home, "test", cfgPath, "m")
	if code != 0 {
		t.Fatalf("test exit=%d want 0 (the live target answered); stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "– m → off (m) — operator disabled, skipped") || strings.Contains(stdout, "→ off (m) — HTTP") {
		t.Errorf("stdout missing the skip line for the disabled target (or it was probed):\n%s", stdout)
	}
	if !strings.Contains(stdout, "✓ m → live (m) — HTTP 200") {
		t.Errorf("stdout missing the ✓ probe line for the live target:\n%s", stdout)
	}
	if got := offHits.Load(); got != 0 {
		t.Errorf("the disabled target drew %d upstream request(s); disabled targets are never probed", got)
	}
	if got := liveHits.Load(); got != 1 {
		t.Errorf("live target requests = %d, want 1", got)
	}

	// Every target disabled: nothing left to test.
	if err := runtimewire.SaveDisabledModelsFile(disabledPath, map[string][]string{"off": {"m"}, "live": {"m"}}); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = clitest.RunCLIWithHome(t, home, "test", cfgPath, "m")
	if code != 1 {
		t.Fatalf("all-disabled test exit=%d want 1; stdout=%s stderr=%s", code, stdout, stderr)
	}
	if strings.Count(stdout, "operator disabled, skipped") != 2 || (strings.Contains(stdout, "✓") || strings.Contains(stdout, "✗")) {
		t.Errorf("stdout = %q, want two skip lines and no probe verdict", stdout)
	}
	if !strings.Contains(stderr, `every target of "m" is operator-disabled`) {
		t.Errorf("stderr missing the all-disabled explanation:\n%s", stderr)
	}
	if got := liveHits.Load(); got != 1 || offHits.Load() != 0 {
		t.Errorf("upstream requests after the all-disabled run: off=%d live=%d, want 0 and 1", offHits.Load(), got)
	}
}
