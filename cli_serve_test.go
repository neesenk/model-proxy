package main

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"model-proxy/internal/cli"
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
