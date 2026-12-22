package main

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"testing"

	"model-proxy/internal/cli"
	"model-proxy/internal/cli/clitest"
	"model-proxy/internal/observe/logx"
)

// TestServeLogLevelFiltering (A4 integration): runProxyProcess applies
// cfg.LogLevel via logx.SetLevel at startup; after booting against a config
// with log_level: warn, info lines must be suppressed and warn lines must
// still reach the log output.
func TestServeLogLevelFiltering(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(cli.EnvRole, "worker")

	// Occupy an ephemeral port so runProxyProcess exercises config load +
	// logx.SetLevel(cfg.LogLevel) and then exits cleanly at net.Listen.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	mpDir := filepath.Join(home, ".model-proxy")
	if err := os.MkdirAll(mpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keepServeOffline(t, home)
	provJSON := `{"version":1,"providers":{"p":{"provider_id":"static","openai_base_url":"http://127.0.0.1:1/v1","models":["m"]}}}`
	if err := os.WriteFile(filepath.Join(mpDir, "provider.json"), []byte(provJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, "config.yaml")
	cfgYAML := fmt.Sprintf("listen: %s\nlog_level: warn\n", ln.Addr().String())
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	savedLevel := logx.CurrentLevel()
	savedWriter := log.Writer()
	savedFlags := log.Flags()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(savedWriter)
		log.SetFlags(savedFlags)
		logx.SetLevel(savedLevel.String())
	})

	logx.SetLevel("debug") // ensure runProxyProcess actually changes it to warn
	if err := (serveAssembly{}).runProxyProcess(cli.Args{Config: cfgPath}); err == nil {
		t.Fatal("runProxyProcess succeeded on already-bound port, want bind error")
	}
	if got := logx.CurrentLevel().String(); got != "warn" {
		t.Fatalf("logx.CurrentLevel() = %q after runProxyProcess, want %q", got, "warn")
	}

	buf.Reset()
	logx.Infof("info-token")
	logx.Warnf("warn-token")

	out := buf.String()
	if strings.Contains(out, "info-token") {
		t.Errorf("warn level must suppress info lines, got %q", out)
	}
	if !strings.Contains(out, "warn-token") {
		t.Errorf("warn level must pass warn lines, got %q", out)
	}
}

// TestServeDefaultGoMemLimitLogRespectsLevelFlagsAndLogFile reproduces the
// 2026-12-13 serve.log defect where the startup GOMEMLIMIT info line ran before
// logx.SetLevel, log.SetOutput (foreground log file), and log.SetFlags
// (microseconds) — so it lacked microseconds, ignored log_level: warn, and was
// missing from foreground serve.log.
func TestServeDefaultGoMemLimitLogRespectsLevelFlagsAndLogFile(t *testing.T) {
	setupServeFixture := func(t *testing.T, logLevel, logFile string) string {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("TMPDIR", t.TempDir())
		t.Setenv("GOMEMLIMIT", "")
		prevLimit := debug.SetMemoryLimit(-1)
		t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		mpDir := filepath.Join(home, ".model-proxy")
		if err := os.MkdirAll(mpDir, 0o700); err != nil {
			t.Fatal(err)
		}
		keepServeOffline(t, home)
		provJSON := `{"version":1,"providers":{"p":{"provider_id":"static","openai_base_url":"http://127.0.0.1:1/v1","models":["m"]}}}`
		if err := os.WriteFile(filepath.Join(mpDir, "provider.json"), []byte(provJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(home, "config.yaml")
		cfgYAML := fmt.Sprintf("listen: %s\nlog_level: %s\n", ln.Addr().String(), logLevel)
		if logFile != "" {
			cfgYAML += fmt.Sprintf("log_file: %s\n", logFile)
		}
		if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		return cfgPath
	}

	t.Run("warn level suppresses startup GOMEMLIMIT info line", func(t *testing.T) {
		t.Setenv(cli.EnvRole, "worker")
		cfgPath := setupServeFixture(t, "warn", "")
		savedLevel := logx.CurrentLevel()
		savedWriter := log.Writer()
		savedFlags := log.Flags()
		var buf bytes.Buffer
		log.SetOutput(&buf)
		log.SetFlags(log.LstdFlags)
		t.Cleanup(func() {
			log.SetOutput(savedWriter)
			log.SetFlags(savedFlags)
			logx.SetLevel(savedLevel.String())
		})
		logx.SetLevel("info")
		if err := (serveAssembly{}).runProxyProcess(cli.Args{Config: cfgPath}); err == nil {
			t.Fatal("runProxyProcess succeeded on already-bound port, want bind error")
		}
		if strings.Contains(buf.String(), "GOMEMLIMIT unset") {
			t.Fatalf("log_level: warn must suppress GOMEMLIMIT info line, got %q", buf.String())
		}
	})

	t.Run("info level carries microseconds and lands in foreground log_file", func(t *testing.T) {
		t.Setenv(cli.EnvRole, "")
		logFile := filepath.Join(t.TempDir(), "serve.log")
		cfgPath := setupServeFixture(t, "info", logFile)
		savedLevel := logx.CurrentLevel()
		savedWriter := log.Writer()
		savedFlags := log.Flags()
		var buf bytes.Buffer
		log.SetOutput(&buf)
		log.SetFlags(log.LstdFlags) // intentionally no microseconds to prove runProxyProcess sets Lmicroseconds first
		t.Cleanup(func() {
			log.SetOutput(savedWriter)
			log.SetFlags(savedFlags)
			logx.SetLevel(savedLevel.String())
		})
		if err := (serveAssembly{}).runProxyProcess(cli.Args{Config: cfgPath}); err == nil {
			t.Fatal("runProxyProcess succeeded on already-bound port, want bind error")
		}
		data, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatalf("read foreground log file: %v", err)
		}
		got := string(data)
		if !strings.Contains(got, "GOMEMLIMIT unset") {
			t.Fatalf("foreground log_file missing GOMEMLIMIT line; file = %q", got)
		}
		if !regexp.MustCompile(`(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}\.\d{6} model-proxy: GOMEMLIMIT unset`).MatchString(got) {
			t.Fatalf("GOMEMLIMIT line missing microseconds timestamp: %q", got)
		}
	})
}

// keepServeOffline gives a booting serve a current models.dev cache and points
// its pricing source at a closed loopback port, so boot reaches no real host.
func keepServeOffline(t *testing.T, home string) {
	t.Helper()
	clitest.SeedFreshModelsCatalog(t, home)
	t.Setenv("MP_PRICING_URL", "http://127.0.0.1:1/models")
}
