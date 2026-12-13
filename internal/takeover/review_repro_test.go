package takeover

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	configdomain "model-proxy/internal/config"
)

// F22 [P1]: RunTakeoverReportOpts writes <client>.bak and <client>-mcp.created
// BEFORE RewriteOpts validates/renders the target files. If main config has a
// syntax error, takeover fails without modifying anything yet leaves .bak and
// -mcp.created behind -> CheckDrift reports false drift, and a later restore
// deletes a user-created MCP file!
func TestRepro_TakeoverFailureLeavesBackupAndMCPCreatedMarkerDeletesUserMCP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Prepare a malformed ~/.claude/settings.json (invalid JSON) and NO ~/.claude.json.
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{ invalid json /* comment */`), 0o600); err != nil {
		t.Fatal(err)
	}
	mcpPath := filepath.Join(home, ".claude.json")

	bakDir := filepath.Join(home, ".model-proxy", "backups")
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"aqp": {Provider: "aqp", AnthropicBaseURL: "https://up.test", Models: []string{"claude-sonnet-4-6"}},
		},
		MCP: map[string]configdomain.MCPServer{
			"web": {URL: "https://mcp.test"},
		},
	}

	_, err := RunTakeoverReportOpts(cfg, "claude", bakDir, ModelFacts{}, TakeoverOptions{Scope: ScopeAll})
	if err == nil {
		t.Fatalf("expected takeover to fail on invalid JSON settings.json")
	}

	// Bug part 1: CheckDrift falsely reports Taken=true, OK=false even though takeover failed.
	drifts := CheckDrift(cfg, bakDir)
	for _, d := range drifts {
		if d.Client == "claude" && d.Taken {
			t.Errorf("BUG REPRODUCED (1): failed takeover left backup/marker behind; CheckDrift reports claude Taken=true, OK=%v", d.OK)
		}
	}

	// Bug part 2: User later creates their own ~/.claude.json, then runs restore
	// to clear the bogus drift -> RunRestoreReport deletes user's own file!
	userMCP := `{"mcpServers":{"my-private-server":{"command":"my-tool"}}}`
	if err := os.WriteFile(mcpPath, []byte(userMCP), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunRestoreReport("claude", bakDir); err != nil && !errors.Is(err, ErrNoFile) {
		t.Fatalf("RunRestoreReport: unexpected err %v", err)
	}
	if _, statErr := os.Stat(mcpPath); os.IsNotExist(statErr) {
		t.Fatalf("BUG REPRODUCED (2): RunRestoreReport deleted user's self-created %s because failed takeover had left claude-mcp.created behind", mcpPath)
	}
}
