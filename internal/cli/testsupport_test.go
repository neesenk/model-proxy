package cli

import (
	"os"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
)

// TestMain keeps CLI tests offline, color-deterministic, and isolated from any
// live developer daemon: commands that fall through to models.dev or
// OpenRouter pricing on an empty temp HOME fail fast; TMPDIR is isolated so
// MaybeReloadDaemon never signals a real user daemon; ColorEnabled is pinned
// false so CLICOLOR_FORCE=1 in the host environment cannot break assertions.
func TestMain(m *testing.M) {
	display.ColorEnabled = false
	if os.Getenv("MP_MODELSDEV_URL") == "" {
		os.Setenv("MP_MODELSDEV_URL", "http://127.0.0.1:1")
	}
	if os.Getenv("MP_PRICING_URL") == "" {
		os.Setenv("MP_PRICING_URL", "http://127.0.0.1:1")
	}
	var cleanupTmp string
	if os.Getenv("MP_CLI_HELPER") != "1" {
		if tmpDir, err := os.MkdirTemp("", "mp-cli-test-tmp-"); err == nil {
			os.Setenv("TMPDIR", tmpDir)
			cleanupTmp = tmpDir
		}
	}
	code := m.Run()
	if cleanupTmp != "" {
		_ = os.RemoveAll(cleanupTmp)
	}
	os.Exit(code)
}

// Shared CLI fixtures (config/pool/stdout capture) live in internal/cli/clitest;
// this file keeps only doctor-specific helpers.

// mustCfg loads the config at path or fails.
func mustCfg(t *testing.T, path string) *configdomain.Config {
	t.Helper()
	cfg, err := configdomain.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
