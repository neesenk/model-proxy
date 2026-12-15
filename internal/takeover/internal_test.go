package takeover

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
)

func TestRemoveTOMLSectionsWithURL(t *testing.T) {
	in := "\uFEFF" +
		"[mcp_servers.\"exa\"]\n" +
		"fallbacks = [\n" +
		" [\"a\"]\n" +
		"]\n" +
		"url = \"http://127.0.0.1:15721/mcp/exa\"\n\n" +
		"[mcp_servers.\"user\"]\n" +
		"url = \"https://other.invalid/mcp\"\n\n" +
		"[keep]\n" +
		"x = 1\n"
	out := removeTOMLSectionsWithURL(in, "http://127.0.0.1:15721/mcp/", map[string]bool{
		`mcp_servers."exa"`: true,
	})
	if !strings.HasPrefix(out, "\uFEFF") {
		t.Error("must preserve leading BOM")
	}
	if strings.Contains(out, "127.0.0.1:15721") || strings.Contains(out, "fallbacks") {
		t.Errorf("stale proxy MCP section should be removed:\n%s", out)
	}
	if !strings.Contains(out, `[mcp_servers."user"]`) || !strings.Contains(out, "[keep]") {
		t.Errorf("unrelated sections must survive:\n%s", out)
	}
}

func TestTOMLConflictGuards(t *testing.T) {
	// Array table conflict fails closed.
	if _, err := ReplaceOrAppendTOMLSection("[[providers.\"model-proxy\"]]\ntype = \"openai\"\n", `providers."model-proxy"`, "[providers.\"model-proxy\"]\nx = 1\n"); err == nil {
		t.Error("array table conflict must fail closed")
	}
	// Inline table / dotted key conflict fails closed.
	if _, err := ReplaceOrAppendTOMLSection("providers.\"model-proxy\" = { type = \"openai\" }\n", `providers."model-proxy"`, "[providers.\"model-proxy\"]\nx = 1\n"); err == nil {
		t.Error("inline table conflict must fail closed")
	}
	if _, err := ReplaceOrAppendTOMLSection("[providers]\n\"model-proxy\".base_url = \"x\"\n", `providers."model-proxy"`, "[providers.\"model-proxy\"]\nx = 1\n"); err == nil {
		t.Error("dotted key table redefinition must fail closed")
	}
}

func TestParseTOMLKeyPathAndUnquote(t *testing.T) {
	parts, ok := parseTOMLKeyPath(`providers."a\nb\t\u0041"`)
	if !ok || len(parts) != 2 || parts[0] != "providers" || parts[1] != "a\nb\tA" {
		t.Fatalf("parseTOMLKeyPath = %v, %v", parts, ok)
	}
	if _, ok := parseTOMLKeyPath(`providers."unterminated`); ok {
		t.Error("unterminated quote must fail")
	}
	if _, ok := parseTOMLKeyPath(`providers..a`); ok {
		t.Error("empty segment must fail")
	}
}

func TestKimiCapabilitiesAndEfforts(t *testing.T) {
	caps := kimiCapabilities(catalog.Model{
		Reasoning:        true,
		ToolCall:         true,
		ReasoningEfforts: []string{"low", "max"},
		Modalities:       catalog.Modalities{Input: []string{"text", "image", "video"}},
	})
	if strings.Join(caps, ",") != "thinking,always_thinking,image_in,video_in,tool_use,dynamically_loaded_tools" {
		t.Errorf("kimiCapabilities = %v", caps)
	}
	eff := kimiEffortBlock(catalog.Model{ReasoningEfforts: []string{"low", "max"}})
	if !strings.Contains(eff, `support_efforts = ["low", "max"]`) || !strings.Contains(eff, `default_effort = "max"`) {
		t.Errorf("kimiEffortBlock = %q", eff)
	}
	if kimiEffortBlock(catalog.Model{}) != "" {
		t.Error("empty efforts should render empty block")
	}
}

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
