package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"model-proxy/internal/cli/clitest"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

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
