package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
)

// parsePidFileContents is the shared pid-file parser: leading digits only,
// invalid (and over-long/overflowing) numbers yield 0 so they can never name a
// wrapped-around foreign pid.
func TestParsePidFileContents(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"plain pid", "4242\n", 4242},
		{"no newline", "4242", 4242},
		{"stops at non-digit", "123abc\n", 123},
		{"non-numeric", "not-a-pid\n", 0},
		{"empty", "", 0},
		{"zero", "0\n", 0},
		{"negative sign stops parse", "-5\n", 0},
		// 20 nines overflows int64 on 64-bit (max ~9.22e18): must be 0, not a
		// wrapped value that could point at a live process.
		{"overflow", strings.Repeat("9", 20) + "\n", 0},
		{"overflow no newline", strings.Repeat("9", 25), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parsePidFileContents([]byte(tc.raw)); got != tc.want {
				t.Fatalf("parsePidFileContents(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

// Regression: MaybeReloadDaemon derived its pid path from Args{} (no flags), so
// a daemon started with `--log-file` was never found — reload silently no-opped
// after every login/logout. It must resolve the pid file from the FULL args.
func TestMaybeReloadDaemon_ResolvesPidFileFromArgs(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "daemon.log")
	pidPath := PidFilePath(logFile)

	// A definitely-dead pid (spawned and reaped): MaybeReloadDaemon must find
	// the pid file at the --log-file-derived path and clean the stale entry.
	// With the old Args{} default the path resolved to the temp-dir default
	// and this stale file survived untouched.
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", dead.ProcessState.Pid())), 0o644); err != nil {
		t.Fatal(err)
	}

	MaybeReloadDaemon([]string{"--log-file", logFile}, &configdomain.Config{})

	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatalf("stale pid file at --log-file path survived: stat err=%v", err)
	}
}

// A live daemon whose SIGHUP fails (signal delivery refused) must surface a
// stderr warning: without it the fresh config/credential write silently waits
// for the next reload, and the user has no idea the daemon is running stale.
func TestMaybeReloadDaemon_WarnsWhenSIGHUPFails(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "daemon.log")
	pidPath := PidFilePath(logFile)
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	signalErr := errors.New("operation not permitted")
	var sighupSent bool
	signalFn := func(_ *os.Process, sig syscall.Signal) error {
		if sig == syscall.SIGHUP {
			sighupSent = true
			return signalErr
		}
		return nil // liveness probe: process exists
	}

	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		defer r.Close()
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() {
		os.Stderr = orig
		_ = w.Close()
	}()
	maybeReloadDaemon([]string{"--log-file", logFile}, &configdomain.Config{}, signalFn)
	_ = w.Close()
	os.Stderr = orig
	out := <-done

	if !sighupSent {
		t.Fatal("SIGHUP was never attempted on a live daemon")
	}
	if !strings.Contains(out, fmt.Sprintf("%d", os.Getpid())) || !strings.Contains(out, signalErr.Error()) {
		t.Errorf("stderr = %q, want a warning naming the pid and the signal error", out)
	}
	// A failed SIGHUP must not be misread as a stale pid file.
	if _, err := os.Stat(pidPath); err != nil {
		t.Errorf("pid file removed after a mere SIGHUP failure: %v", err)
	}
}

func TestParseServeArgs(t *testing.T) {
	// All cases use an explicit --config so the result doesn't depend on whether
	// ~/.model-proxy/config.yaml exists on the test host.
	cases := []struct {
		name string
		args []string
		want Args
	}{
		{"bare config", []string{"--config", "c.yaml"}, Args{Config: "c.yaml"}},
		{"config=", []string{"--config=/x.yaml"}, Args{Config: "/x.yaml"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseArgs(tc.args)
			if got != tc.want {
				t.Errorf("got %+v want %+v", got, tc.want)
			}
		})
	}
}

func TestParseServeArgs_Extra(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		name    string
		args    []string
		wantCfg string
		wantLog string
	}{
		{"empty", []string{}, "config.yaml", ""},
		{"config only", []string{"--config", "x.yaml"}, "x.yaml", ""},
		{"log-file value", []string{"--log-file", "/tmp/x.log"}, "config.yaml", "/tmp/x.log"},
		{"log-file= form", []string{"--log-file=/tmp/x.log"}, "config.yaml", "/tmp/x.log"},
		{"both", []string{"--config", "x.yaml", "--log-file", "/tmp/x.log"}, "x.yaml", "/tmp/x.log"},
		{"log-file at end without value", []string{"--log-file"}, "config.yaml", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sa := ParseArgs(tc.args)
			if sa.Config != tc.wantCfg {
				t.Errorf("config=%q want %q", sa.Config, tc.wantCfg)
			}
			if sa.LogFile != tc.wantLog {
				t.Errorf("logFile=%q want %q", sa.LogFile, tc.wantLog)
			}
		})
	}
}

func TestParseArgs_ResolvesHomeConfigWhenFlagOmitted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".model-proxy")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	homeCfg := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(homeCfg, []byte("listen: 127.0.0.1:0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := ParseArgs(nil); got.Config != homeCfg {
		t.Errorf("ParseArgs(nil).Config = %q, want %q", got.Config, homeCfg)
	}
	if got := ParseArgs([]string{"--log-file", "/tmp/x.log"}); got.Config != homeCfg {
		t.Errorf("ParseArgs(--log-file).Config = %q, want %q", got.Config, homeCfg)
	}
	if got := ParseArgs([]string{"--config", "/explicit.yaml"}); got.Config != "/explicit.yaml" {
		t.Errorf("ParseArgs(--config).Config = %q, want /explicit.yaml", got.Config)
	}
	if got := ParseArgs([]string{"-config=/explicit2.yaml"}); got.Config != "/explicit2.yaml" {
		t.Errorf("ParseArgs(-config=).Config = %q, want /explicit2.yaml", got.Config)
	}
}

// Regression: a foreground `serve` used to overwrite (and on exit DELETE) the
// pid file unconditionally — if a daemon was already running, its pid file was
// destroyed and `serve stop`/`reload` could never reach it again. Claiming
// must respect a live owner, and release must only delete a file that still
// names this process.

func pidFileFor(t *testing.T, dir string) string {
	t.Helper()
	return filepath.Join(dir, "proxy.log")
}

func writePid(t *testing.T, path, pid string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(pid+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readPid(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func TestClaimForegroundPidFile_FreeFileIsClaimedAndReleased(t *testing.T) {
	logFile := pidFileFor(t, t.TempDir())

	path := ClaimForegroundPidFile(logFile)
	if path == "" {
		t.Fatal("claim of a free pid file returned \"\"")
	}
	if got := readPid(t, path); got != strconv.Itoa(os.Getpid()) {
		t.Fatalf("pid file = %q, want our pid %d", got, os.Getpid())
	}

	ReleasePidFileIfOwned(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("owned pid file not removed: %v", err)
	}
}

func TestClaimForegroundPidFile_LiveOwnerIsNotClobbered(t *testing.T) {
	logFile := pidFileFor(t, t.TempDir())
	pidPath := PidFilePath(logFile)
	// pid 1 is always alive and never this process.
	writePid(t, pidPath, "1")

	if path := ClaimForegroundPidFile(logFile); path != "" {
		t.Fatalf("claim returned %q for a live-owned pid file, want \"\"", path)
	}
	if got := readPid(t, pidPath); got != "1" {
		t.Fatalf("live owner's pid file was overwritten: %q", got)
	}
	// The foreground serve never owned it — release must leave it alone.
	ReleasePidFileIfOwned("")
	ReleasePidFileIfOwned(pidPath)
	if got := readPid(t, pidPath); got != "1" {
		t.Fatalf("foreign pid file must survive release: %q", got)
	}
}

func TestClaimForegroundPidFile_StaleOwnerIsReplaced(t *testing.T) {
	logFile := pidFileFor(t, t.TempDir())
	// Spawn and reap a child so its pid is definitively dead.
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	writePid(t, PidFilePath(logFile), strconv.Itoa(dead.ProcessState.Pid()))

	path := ClaimForegroundPidFile(logFile)
	if path == "" {
		t.Fatal("claim must take over a stale pid file")
	}
	if got := readPid(t, path); got != strconv.Itoa(os.Getpid()) {
		t.Fatalf("pid file = %q, want our pid", got)
	}
}

func TestReleasePidFileIfOwned_ReplacedFileSurvives(t *testing.T) {
	logFile := pidFileFor(t, t.TempDir())
	path := ClaimForegroundPidFile(logFile)
	if path == "" {
		t.Fatal("claim failed")
	}
	// A daemon restarted while the foreground serve ran and took the file over.
	writePid(t, path, "1")

	ReleasePidFileIfOwned(path)
	if got := readPid(t, path); got != "1" {
		t.Fatalf("replaced pid file must survive release: %q", got)
	}
}

// -- T10: `stop` with no pid file prints "No daemon running" (exit 0) ---

func TestCLI_StopNoDaemon(t *testing.T) {
	cfgPath := writeDaemonConfig(t)
	stdout, _, code := clitest.RunCLI(t, "stop", cfgPath)
	if code != 0 {
		t.Fatalf("stop (no daemon) exit=%d want 0\n--- stdout ---\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "No daemon running") {
		t.Errorf("stop stdout missing 'No daemon running':\n%s", stdout)
	}
}

// -- T11: `reload` with no pid file prints "No daemon running" (exit 0) ---

func TestCLI_ReloadNoDaemon(t *testing.T) {
	cfgPath := writeDaemonConfig(t)
	stdout, _, code := clitest.RunCLI(t, "reload", cfgPath)
	if code != 0 {
		t.Fatalf("reload (no daemon) exit=%d want 0\n--- stdout ---\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "No daemon running") {
		t.Errorf("reload stdout missing 'No daemon running':\n%s", stdout)
	}
}

// writeDaemonConfig writes a valid config whose log_file (and thus pid file)
// lives in a temp dir with no pre-existing .pid, so stop/reload hit the
// "pid file not found" branch.
func writeDaemonConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf(`listen: 127.0.0.1:15721
log_file: %s/mp.log
providers:
  aqp:
    openai_base_url: https://example.invalid/compass-api/v1
    provider_id: aqp
    models:
      - glm-5.2
`, dir)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func deadChildPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatalf("spawn dead child: %v", err)
	}
	return cmd.Process.Pid
}

// This file covers stop / reload's stale-pid and invalid-pid branches via the
// subprocess CLI harness. The happy path (signaling a real daemon) is not
// tested end-to-end (needs a long-running worker).

// --- stop: stale pid file (process gone) → removed + "Daemon not running." ---

func assertStalePidRemoved(t *testing.T, cmd string) {
	t.Helper()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "mp.log")
	pidPath := filepath.Join(dir, "mp.pid")
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", deadChildPID(t))), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgBody := fmt.Sprintf("listen: 127.0.0.1:15721\nlog_file: %s\nproviders:\n  zhipu:\n    openai_base_url: https://x\n    provider_id: zhipu\n    models:\n      - m\nroutes:\n  m:\n    - {provider: zhipu, model: m}\n", logFile)
	cfgPath := clitest.WriteTempConfig(t, cfgBody)
	stdout, _, code := clitest.RunCLI(t, cmd, cfgPath)
	if code != 0 {
		t.Fatalf("%s stale pid exit=%d want 0\n%s", cmd, code, stdout)
	}
	if !strings.Contains(stdout, "Daemon not running.") || !strings.Contains(stdout, "removed stale pid file") {
		t.Errorf("%s stale pid: stdout missing exact stale-process result:\n%s", cmd, stdout)
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Errorf("stale pid file should have been removed, stat err=%v", err)
	}
}

func TestCLI_StopStalePidFile(t *testing.T) {
	assertStalePidRemoved(t, "stop")
}

// --- stop: invalid pid (0 / non-numeric) → non-zero ---

func TestCLI_StopInvalidPid(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "mp.log")
	pidPath := filepath.Join(dir, "mp.pid")
	if err := os.WriteFile(pidPath, []byte("not-a-pid\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgBody := fmt.Sprintf("listen: 127.0.0.1:15721\nlog_file: %s\nproviders:\n  zhipu:\n    openai_base_url: https://x\n    provider_id: zhipu\n    models:\n      - m\nroutes:\n  m:\n    - {provider: zhipu, model: m}\n", logFile)
	cfgPath := clitest.WriteTempConfig(t, cfgBody)
	_, stderr, code := clitest.RunCLI(t, "stop", cfgPath)
	if code != 1 {
		t.Errorf("stop invalid pid: exit=%d want 1", code)
	}
	if !strings.Contains(stderr, "invalid pid") {
		t.Errorf("stop invalid pid stderr missing 'invalid pid':\n%s", stderr)
	}
}

// --- reload: stale pid file → "not running" message ---

func TestCLI_ReloadStalePidFile(t *testing.T) {
	assertStalePidRemoved(t, "reload")
}
