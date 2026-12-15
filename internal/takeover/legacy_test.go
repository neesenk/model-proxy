package takeover

import (
	"errors"
	configdomain "model-proxy/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeLegacyBackup lays down a backup the previous release wrote: <name>.bak
// holding the original bytes and its sha256 meta.
func writeLegacyBackup(t *testing.T, bakDir, name string, original []byte) {
	t.Helper()
	if err := os.MkdirAll(bakDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bakDir, name+".bak"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	meta := `{"sha256":"` + Sha256hex(original) + `"}`
	if err := os.WriteFile(filepath.Join(bakDir, name+".bak.meta"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeClientFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Regression: the previous release named pi's backup after the variant it
// applied (pi-openai.bak); after the upgrade `restore pi` found no pi.bak and
// failed, leaving pi pointed at the proxy with its original stranded.
func TestRestoreFindsLegacyVariantBackup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(t.TempDir(), ".model-proxy")
	models := filepath.Join(home, ".pi/agent/models.json")
	writeClientFile(t, models, `{"providers":{"model-proxy":{"baseUrl":"http://127.0.0.1:9999"}}}`)
	original := []byte(`{"providers":{"mine":{}}}`)
	writeLegacyBackup(t, bakDir, "pi-openai", original)

	drift := CheckDrift(&configdomain.Config{Listen: "127.0.0.1:9999"}, bakDir)
	for _, d := range drift {
		if d.Client == "pi" && !d.Taken {
			t.Fatalf("pi with a legacy pi-openai.bak reported not taken over: %+v", d)
		}
	}
	report, err := RunRestoreReport("pi", bakDir)
	if err != nil {
		t.Fatalf("restore pi: %v", err)
	}
	if len(report.Restored) != 1 || report.Restored[0] != "pi-openai" {
		t.Fatalf("report = %+v", report)
	}
	if got, _ := os.ReadFile(models); string(got) != string(original) {
		t.Fatalf("models.json = %s, want the original", got)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "pi-openai.bak")); !os.IsNotExist(err) {
		t.Fatalf("legacy backup marker left behind: %v", err)
	}
}

// Regression: a removed client's backup (zcode) was invisible to `restore`
// and `restore all`; both now restore it.
func TestRestoreRemovedClientBackup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(t.TempDir(), ".model-proxy")
	zcode := filepath.Join(home, ".zcode/v2/provider_config.json")
	writeClientFile(t, zcode, `{"proxied":true}`)
	original := []byte(`{"mine":true}`)
	writeLegacyBackup(t, bakDir, "zcode-responses", original)

	report, err := RunRestoreReport("all", bakDir)
	if err != nil {
		t.Fatalf("restore all: %v", err)
	}
	found := false
	for _, name := range report.Restored {
		found = found || name == "zcode-responses"
	}
	if !found {
		t.Fatalf("restore all did not restore zcode: %+v", report)
	}
	if got, _ := os.ReadFile(zcode); string(got) != string(original) {
		t.Fatalf("zcode config = %s, want the original", got)
	}
	if _, err := RunRestoreReport("zcode", bakDir); !errors.Is(err, ErrNoFile) {
		t.Fatalf("restore zcode with nothing left = %v, want ErrNoFile", err)
	}
}

// Regression: re-taking a client over while its original sat under a legacy
// variant backup saved the still-proxied file as the new "original".
func TestTakeoverRefusesOverLegacyBackup(t *testing.T) {
	bakDir := t.TempDir()
	writeLegacyBackup(t, bakDir, "opencode-openai", []byte(`{}`))
	err := refuseOverLegacyBackup("opencode", bakDir)
	if err == nil || !strings.Contains(err.Error(), "restore opencode") {
		t.Fatalf("refuseOverLegacyBackup = %v, want a restore-first refusal", err)
	}
	// With the client's own backup present the legacy one does not block.
	writeLegacyBackup(t, bakDir, "opencode", []byte(`{}`))
	if err := refuseOverLegacyBackup("opencode", bakDir); err != nil {
		t.Fatalf("own backup present: %v", err)
	}
}

// Regression: the previous release's `--mode split` created BOTH the main
// backup (pi.bak) and protocol-variant backups (pi-openai.bak, pi-responses.bak)
// for the same client. `restore pi` only checked legacy variants when pi.bak
// was absent, leaving pi-openai.bak behind — so CheckDrift still reported pi
// as taken over and a fresh `takeover pi` refused with "run restore pi first".
func TestRestoreCleansLegacyVariantBackupsAlongsideOwn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(t.TempDir(), ".model-proxy")
	models := filepath.Join(home, ".pi/agent/models.json")
	mcp := filepath.Join(home, ".pi/agent/mcp.json")
	writeClientFile(t, models, `{"providers":{"model-proxy":{"baseUrl":"http://127.0.0.1:9999"}}}`)
	writeClientFile(t, mcp, `{"mcpServers":{"proxy":{}}}`)
	origModels := []byte(`{"providers":{"mine":{}}}`)
	origMCP := []byte(`{"mcpServers":{"mine":{}}}`)
	for _, name := range []string{"pi", "pi-openai", "pi-responses"} {
		writeLegacyBackup(t, bakDir, name, origModels)
		writeLegacyBackup(t, bakDir, name+"-mcp", origMCP)
	}

	report, err := RunRestoreReport("pi", bakDir)
	if err != nil {
		t.Fatalf("restore pi: %v", err)
	}
	if len(report.Restored) == 0 {
		t.Fatalf("report.Restored empty: %+v", report)
	}
	if got, _ := os.ReadFile(models); string(got) != string(origModels) {
		t.Fatalf("models.json = %s, want %s", got, origModels)
	}
	if got, _ := os.ReadFile(mcp); string(got) != string(origMCP) {
		t.Fatalf("mcp.json = %s, want %s", got, origMCP)
	}
	for _, stale := range []string{
		"pi.bak", "pi-openai.bak", "pi-responses.bak",
		"pi-mcp.bak", "pi-openai-mcp.bak", "pi-responses-mcp.bak",
	} {
		if _, err := os.Stat(filepath.Join(bakDir, stale)); !os.IsNotExist(err) {
			t.Errorf("backup marker %s left behind after restore pi: %v", stale, err)
		}
	}
	for _, d := range CheckDrift(&configdomain.Config{Listen: "127.0.0.1:9999"}, bakDir) {
		if d.Client == "pi" && d.Taken {
			t.Errorf("pi still reported taken over after restore: %+v", d)
		}
	}
	if err := refuseOverLegacyBackup("pi", bakDir); err != nil {
		t.Errorf("fresh takeover still blocked after restore pi: %v", err)
	}
}

// Regression: when multiple legacy variant backups exist for the same client
// and a later one fails integrity verification, restoreLegacyPresent must fail
// closed before modifying the target file or removing earlier backup markers.
func TestRestoreLegacyPreVerifiesAllVariantsBeforeWrite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(t.TempDir(), ".model-proxy")
	models := filepath.Join(home, ".pi/agent/models.json")
	proxied := `{"providers":{"model-proxy":{"baseUrl":"http://127.0.0.1:9999"}}}`
	writeClientFile(t, models, proxied)
	writeLegacyBackup(t, bakDir, "pi-openai", []byte(`{"providers":{"mine":{}}}`))
	writeLegacyBackup(t, bakDir, "pi-responses", []byte(`{"providers":{"mine":{}}}`))
	// Tamper with the second variant backup so its sha256 fails.
	if err := os.WriteFile(filepath.Join(bakDir, "pi-responses.bak"), []byte(`corrupted`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := RunRestoreReport("pi", bakDir); err == nil {
		t.Fatal("restore pi succeeded despite corrupted pi-responses.bak")
	}
	if got, _ := os.ReadFile(models); string(got) != proxied {
		t.Errorf("models.json modified despite failed integrity check: %s", got)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "pi-openai.bak")); err != nil {
		t.Errorf("pi-openai.bak removed despite failed integrity check: %v", err)
	}
}
