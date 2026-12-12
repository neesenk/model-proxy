package takeover

import (
	"strings"
	"testing"

	"model-proxy/internal/catalog"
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
