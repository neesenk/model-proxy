package takeover_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/takeover"
)

func boolPtr(b bool) *bool { return &b }

func baseCfg() *configdomain.Config {
	return &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"zhipu": {OpenAIBaseURL: "https://z/v1", Models: []string{"glm-5.3", "glm-4.7"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"glm-5.3": {{Provider: "zhipu", Model: "glm-5.3", Priority: 1}},
			"glm-4.7": {{Provider: "zhipu", Model: "glm-4.7", Priority: 1}},
		},
		MCP: map[string]configdomain.MCPServer{
			"exa":      {URL: "https://exa.invalid/mcp"},
			"disabled": {URL: "https://off.invalid/mcp", Enabled: boolPtr(false)},
			"member":   {URL: "https://member.invalid/mcp"},
		},
		MCPRoutes: map[string]configdomain.MCPRoute{
			"web-search": {Targets: []configdomain.MCPRouteTarget{{Server: "member"}}},
			"off-route":  {Enabled: boolPtr(false), Targets: []configdomain.MCPRouteTarget{{Server: "exa"}}},
		},
	}
}

func richMeta() map[string]map[string]catalog.Model {
	return map[string]map[string]catalog.Model{
		"zhipu": {
			"glm-5.3": {
				Context:          200000,
				Output:           16384,
				Reasoning:        true,
				ToolCall:         true,
				ReasoningEfforts: []string{"low", "medium", "high"},
				Modalities:       catalog.Modalities{Input: []string{"text", "image", "video", "pdf"}, Output: []string{"text"}},
			},
			"glm-4.7": {
				Context: 64000,
				Output:  4096,
			},
		},
	}
}

func seedFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBuiltInClientsCatalog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	all, err := takeover.ListClients("all")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"claude", "codex", "kimi", "opencode", "pi"}
	if len(all) != len(want) {
		t.Fatalf("got %d clients, want %d", len(all), len(want))
	}
	for i, c := range all {
		if c.Name != want[i] {
			t.Errorf("client[%d] = %q, want %q", i, c.Name, want[i])
		}
		if !c.HasMCP() {
			t.Errorf("client %s should report HasMCP=true", c.Name)
		}
		if filepath.Base(c.File) == "auth.json" || filepath.Base(c.MCPFile) == "auth.json" || filepath.Base(c.CatalogFile) == "auth.json" {
			t.Errorf("client %s must never touch auth.json", c.Name)
		}
		if takeover.ClientInstalled(c) {
			t.Errorf("client %s must not be installed in empty HOME", c.Name)
		}
	}
	if takeover.ClientInstalled(nil) {
		t.Error("ClientInstalled(nil) must be false")
	}
	if _, err := takeover.ListClients("zcode"); err == nil {
		t.Error("removed client zcode must return error")
	}
	if _, err := takeover.ListClients("stepcode"); err == nil {
		t.Error("removed client stepcode must return error")
	}
	if names := takeover.MCPSurfaceNames(baseCfg()); strings.Join(names, ",") != "exa,web-search" {
		t.Errorf("MCPSurfaceNames = %v, want [exa web-search]", names)
	}
}

func TestRewriteAllFiveClientsAndRestore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	cfg := baseCfg()
	meta := richMeta()
	facts := takeover.ModelFacts{
		Routes:         cfg.Routes,
		Meta:           meta,
		Sources:        map[string]map[string]int{"zhipu": {"glm-4.7": 0}},
		SourceDefault:  0,
		DefaultContext: 128000,
		DefaultOutput:  8192,
	}

	// Seed existing files for all 5 clients.
	seedFile(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"KEEP":"1"}}`)
	seedFile(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"user-srv":{"type":"http","url":"https://user.invalid/mcp"},"member":{"type":"http","url":"http://127.0.0.1:15721/mcp/member"}}}`)
	seedFile(t, filepath.Join(home, ".codex", "config.toml"), "model = \"o3\"\n[mcp_servers.\"member\"]\nurl = \"http://127.0.0.1:15721/mcp/member\"\n")
	seedFile(t, filepath.Join(home, ".kimi-code", "config.toml"), "default_model = \"k2\"\n")
	seedFile(t, filepath.Join(home, ".config", "opencode", "opencode.json"), `{"theme":"dark"}`)
	seedFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{"providers":{"user":{"baseUrl":"https://u.invalid"}}}`)

	report, err := takeover.RunTakeoverReportOpts(cfg, "all", bakDir, facts, takeover.TakeoverOptions{})
	if err != nil {
		t.Fatalf("RunTakeoverReportOpts: %v", err)
	}
	if len(report.Applied) != 5 || len(report.Skipped) != 0 {
		t.Fatalf("report applied=%v skipped=%v, want 5 applied", report.Applied, report.Skipped)
	}
	if len(report.Warnings) == 0 || !strings.Contains(report.Warnings[0], "glm-4.7") {
		t.Errorf("expected default-metadata warning for glm-4.7, got %v", report.Warnings)
	}

	// 1. Claude: bare URL + primary (largest context = glm-5.3) + fast (glm-4.7) + separate ~/.claude.json MCP.
	var claudeDoc map[string]any
	mustReadJSON(t, filepath.Join(home, ".claude", "settings.json"), &claudeDoc)
	env := claudeDoc["env"].(map[string]any)
	if env["KEEP"] != "1" || env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:15721" ||
		env["ANTHROPIC_MODEL"] != "glm-5.3" || env["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != "glm-4.7" ||
		env["ANTHROPIC_AUTH_TOKEN"] != "PROXY_MANAGED" {
		t.Errorf("unexpected claude env: %+v", env)
	}
	var claudeMCP map[string]any
	mustReadJSON(t, filepath.Join(home, ".claude.json"), &claudeMCP)
	srvs := claudeMCP["mcpServers"].(map[string]any)
	if _, ok := srvs["user-srv"]; !ok {
		t.Error("claude MCP dropped user-srv")
	}
	if _, ok := srvs["member"]; ok {
		t.Error("claude MCP failed to prune stale routed member")
	}
	if _, ok := srvs["exa"]; !ok {
		t.Error("claude MCP missing exa")
	}
	if _, ok := srvs["web-search"]; !ok {
		t.Error("claude MCP missing web-search route")
	}

	// 2. Codex: model_provider + model_catalog_json + catalog file + MCP without `type` key.
	codexBytes, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	codexText := string(codexBytes)
	for _, wantSub := range []string{
		`model_provider = "model-proxy"`,
		`model_catalog_json =`,
		`[model_providers."model-proxy"]`,
		`base_url = "http://127.0.0.1:15721/v1"`,
		`requires_openai_auth = true`,
		`[mcp_servers."exa"]`,
		`[mcp_servers."web-search"]`,
		`http_headers = { Authorization = "Bearer PROXY_MANAGED" }`,
	} {
		if !strings.Contains(codexText, wantSub) {
			t.Errorf("codex config.toml missing %q:\n%s", wantSub, codexText)
		}
	}
	if strings.Contains(codexText, `[mcp_servers."member"]`) {
		t.Errorf("codex config.toml kept stale routed member:\n%s", codexText)
	}
	for _, line := range strings.Split(codexText, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "type =") {
			t.Errorf("codex config.toml must not emit type key: %s", line)
		}
	}
	catalogPath := filepath.Join(home, ".codex", "model-proxy-models.json")
	var catalogDoc struct {
		Models []map[string]any `json:"models"`
	}
	mustReadJSON(t, catalogPath, &catalogDoc)
	if len(catalogDoc.Models) != 2 {
		t.Fatalf("codex catalog models=%d, want 2", len(catalogDoc.Models))
	}

	// 3. Kimi: openai provider + per-model capabilities & effort dial + ~/.kimi-code/mcp.json.
	kimiBytes, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	kimiText := string(kimiBytes)
	for _, wantSub := range []string{
		`[providers."model-proxy"]`,
		`type = "openai"`,
		`[models."glm-5.3"]`,
		`max_context_size = 200000`,
		`"thinking", "always_thinking", "image_in", "video_in", "tool_use", "dynamically_loaded_tools"`,
		`support_efforts = ["low", "medium", "high"]`,
		`default_effort = "high"`,
	} {
		if !strings.Contains(kimiText, wantSub) {
			t.Errorf("kimi config.toml missing %q:\n%s", wantSub, kimiText)
		}
	}
	var kimiMCP map[string]any
	mustReadJSON(t, filepath.Join(home, ".kimi-code", "mcp.json"), &kimiMCP)
	if exa := kimiMCP["mcpServers"].(map[string]any)["exa"].(map[string]any); exa["type"] != nil || exa["url"] != "http://127.0.0.1:15721/mcp/exa" {
		t.Errorf("unexpected kimi MCP entry: %+v", exa)
	}

	// 4. OpenCode: provider.model-proxy + models + inline mcp.
	var ocDoc map[string]any
	mustReadJSON(t, filepath.Join(home, ".config", "opencode", "opencode.json"), &ocDoc)
	if ocDoc["theme"] != "dark" {
		t.Error("opencode dropped existing theme key")
	}
	ocProv := ocDoc["provider"].(map[string]any)["model-proxy"].(map[string]any)
	if ocProv["npm"] != "@ai-sdk/anthropic" {
		t.Errorf("opencode npm = %v", ocProv["npm"])
	}
	ocModels := ocProv["models"].(map[string]any)
	if m53 := ocModels["glm-5.3"].(map[string]any); m53["reasoning"] != true || m53["tool_call"] != true {
		t.Errorf("opencode glm-5.3 metadata wrong: %+v", m53)
	}
	if ocMCP := ocDoc["mcp"].(map[string]any)["exa"].(map[string]any); ocMCP["type"] != "remote" || ocMCP["enabled"] != true {
		t.Errorf("opencode mcp entry wrong: %+v", ocMCP)
	}

	// 5. Pi: providers.model-proxy + piInputModalities filter (only text/image) + compat affinity + ~/.pi/agent/mcp.json.
	var piDoc map[string]any
	mustReadJSON(t, filepath.Join(home, ".pi", "agent", "models.json"), &piDoc)
	piProv := piDoc["providers"].(map[string]any)["model-proxy"].(map[string]any)
	if piProv["api"] != "anthropic-messages" || piProv["baseUrl"] != "http://127.0.0.1:15721" {
		t.Errorf("unexpected pi provider: %+v", piProv)
	}
	piModels := piProv["models"].([]any)
	if len(piModels) != 2 {
		t.Fatalf("pi models=%d, want 2", len(piModels))
	}
	m53 := piModels[1].(map[string]any)
	if inputs := m53["input"].([]any); len(inputs) != 2 || inputs[0] != "text" || inputs[1] != "image" {
		t.Errorf("pi input modalities must filter out video/pdf: %v", inputs)
	}

	// Drift check right after takeover: all 5 taken & OK.
	drift := takeover.CheckDrift(cfg, bakDir)
	for _, d := range drift {
		if !d.Taken || !d.OK {
			t.Errorf("expected healthy drift after takeover for %s: %+v", d.Client, d)
		}
	}

	// Restore all: restores backups & deletes codex catalog.
	resReport, err := takeover.RunRestoreReport("all", bakDir)
	if err != nil {
		t.Fatalf("RunRestoreReport: %v", err)
	}
	if len(resReport.Restored) != 5 {
		t.Fatalf("restored=%v, want 5", resReport.Restored)
	}
	if _, err := os.Stat(catalogPath); !os.IsNotExist(err) {
		t.Errorf("codex catalog must be removed on restore, err=%v", err)
	}
	restoredClaude, _ := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if string(restoredClaude) != `{"env":{"KEEP":"1"}}` {
		t.Errorf("claude not restored verbatim: %s", restoredClaude)
	}
}

func TestDriftDetectionStatesAndScopeMCPExempt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	cfg := baseCfg()

	claudeFile := filepath.Join(home, ".claude", "settings.json")
	codexFile := filepath.Join(home, ".codex", "config.toml")
	kimiFile := filepath.Join(home, ".kimi-code", "config.toml")
	seedFile(t, claudeFile, `{}`)
	seedFile(t, codexFile, "")
	seedFile(t, kimiFile, "")

	facts := takeover.ModelFacts{Routes: cfg.Routes}
	// Takeover claude with ScopeMCP only → exempt from model pointer drift.
	if _, err := takeover.RunTakeoverReport(cfg, "claude", bakDir, facts, takeover.ScopeMCP); err != nil {
		t.Fatal(err)
	}
	// Full takeover codex and kimi, then drift both.
	if err := takeover.RunTakeover(cfg, "codex", bakDir, facts); err != nil {
		t.Fatal(err)
	}
	if err := takeover.RunTakeover(cfg, "kimi", bakDir, facts); err != nil {
		t.Fatal(err)
	}
	// Switch codex model_provider away, and change kimi base_url.
	codexData, _ := os.ReadFile(codexFile)
	_ = os.WriteFile(codexFile, []byte(strings.Replace(string(codexData), `model_provider = "model-proxy"`, `model_provider = "openai"`, 1)), 0o600)
	kimiData, _ := os.ReadFile(kimiFile)
	_ = os.WriteFile(kimiFile, []byte(strings.Replace(string(kimiData), `http://127.0.0.1:15721/v1`, `http://127.0.0.1:9999/v1`, 1)), 0o600)

	byClient := map[string]takeover.ClientDrift{}
	for _, d := range takeover.CheckDrift(cfg, bakDir) {
		byClient[d.Client] = d
	}
	if !byClient["claude"].Taken || !byClient["claude"].OK {
		t.Errorf("ScopeMCP takeover must be drift-exempt: %+v", byClient["claude"])
	}
	if !byClient["codex"].Taken || byClient["codex"].OK || byClient["codex"].Current != `model_provider = "openai"` {
		t.Errorf("codex drift wrong: %+v", byClient["codex"])
	}
	if !byClient["kimi"].Taken || byClient["kimi"].OK || byClient["kimi"].Current != "http://127.0.0.1:9999/v1" {
		t.Errorf("kimi drift wrong: %+v", byClient["kimi"])
	}
	if byClient["pi"].Taken {
		t.Errorf("untaken pi must have Taken=false: %+v", byClient["pi"])
	}
}

func TestScopeSubsetAndPreviewMasking(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyFile := filepath.Join(t.TempDir(), "api_keys.txt")
	if err := os.WriteFile(keyFile, []byte("mp-secret-1\nmp-secret-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := baseCfg()
	cfg.Web.Auth.APIKeysFile = keyFile

	piMain := filepath.Join(home, ".pi", "agent", "models.json")
	piMCP := filepath.Join(home, ".pi", "agent", "mcp.json")
	seedFile(t, piMain, `{"existing":true}`)
	facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

	// Preview with ScopeModel + subset [glm-5.3]: does NOT write to disk, masks real key, omits MCP file.
	writes, err := takeover.PreviewWritesOpts(cfg, "pi", takeover.TakeoverOptions{
		Scope:  takeover.ScopeModel,
		Models: []string{"glm-5.3"},
	}, facts, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(writes) != 1 || writes[0].File != piMain || !writes[0].Exists {
		t.Fatalf("unexpected ScopeModel preview writes: %+v", writes)
	}
	if strings.Contains(writes[0].Content, "mp-secret-1") || !strings.Contains(writes[0].Content, "PROXY_MANAGED") {
		t.Errorf("preview must mask real forward key:\n%s", writes[0].Content)
	}
	if !strings.Contains(writes[0].Content, "glm-5.3") || strings.Contains(writes[0].Content, "glm-4.7") {
		t.Errorf("model subset not honored:\n%s", writes[0].Content)
	}
	if !strings.Contains(writes[0].Content, `"existing": true`) {
		t.Errorf("merged preview must preserve existing keys:\n%s", writes[0].Content)
	}
	if len(writes[0].Notes) == 0 || !strings.Contains(writes[0].Notes[0], "masked in preview") {
		t.Errorf("expected masking note, got %v", writes[0].Notes)
	}
	// Disk file must remain untouched after preview.
	raw, _ := os.ReadFile(piMain)
	if string(raw) != `{"existing":true}` {
		t.Errorf("preview mutated disk file: %s", raw)
	}

	// ManagedOnly preview with ScopeMCP + explicit routed member [member]: omits main file, includes member.
	mcpWrites, err := takeover.PreviewWritesOpts(cfg, "pi", takeover.TakeoverOptions{
		Scope: takeover.ScopeMCP,
		MCP:   []string{"member"},
	}, facts, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(mcpWrites) != 1 || mcpWrites[0].File != piMCP || mcpWrites[0].Exists {
		t.Fatalf("unexpected ScopeMCP preview writes: %+v", mcpWrites)
	}
	if !strings.Contains(mcpWrites[0].Content, `"member"`) || strings.Contains(mcpWrites[0].Content, `"exa"`) {
		t.Errorf("MCP subset not honored:\n%s", mcpWrites[0].Content)
	}

	// Real write embeds the actual forward API key (never PROXY_MANAGED).
	bakDir := filepath.Join(home, ".bak")
	if err := takeover.RunTakeoverOpts(cfg, "pi", bakDir, facts, takeover.TakeoverOptions{}); err != nil {
		t.Fatal(err)
	}
	written, _ := os.ReadFile(piMain)
	if !strings.Contains(string(written), "mp-secret-1") || strings.Contains(string(written), "PROXY_MANAGED") {
		t.Errorf("real write must embed forward key:\n%s", written)
	}

	// Validation errors.
	if _, err := takeover.PreviewWritesOpts(cfg, "pi", takeover.TakeoverOptions{Scope: "bogus"}, facts, false); err == nil {
		t.Error("invalid scope must fail")
	}
	if _, err := takeover.PreviewWritesOpts(cfg, "pi", takeover.TakeoverOptions{Models: []string{"a", "a"}}, facts, false); err == nil {
		t.Error("duplicate model selection must fail")
	}
	if _, err := takeover.PreviewWritesOpts(cfg, "pi", takeover.TakeoverOptions{MCP: []string{""}}, facts, false); err == nil {
		t.Error("empty MCP selection must fail")
	}
}

func TestBatchSkipsAbsentAndSingleErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	cfg := baseCfg()
	facts := takeover.ModelFacts{Routes: cfg.Routes}

	// Empty HOME: batch skips all 5; single errors.
	rep, err := takeover.RunTakeoverReportOpts(cfg, "all", bakDir, facts, takeover.TakeoverOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Applied) != 0 || len(rep.Skipped) != 5 {
		t.Fatalf("empty HOME batch: applied=%v skipped=%v", rep.Applied, rep.Skipped)
	}
	if err := takeover.RunTakeover(cfg, "claude", bakDir, facts); err == nil {
		t.Error("single absent client must error")
	}

	// Restore empty bakDir: batch skips all 5; single errors.
	rrep, err := takeover.RunRestoreReport("all", bakDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(rrep.Restored) != 0 || len(rrep.Skipped) != 5 {
		t.Fatalf("empty bakDir restore: restored=%v skipped=%v", rrep.Restored, rrep.Skipped)
	}
	if err := takeover.RunRestore("claude", bakDir); err == nil {
		t.Error("single absent backup restore must error")
	}
}

func TestPiEmptyRoutesWritesEmptyArray(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := &configdomain.Config{Listen: "127.0.0.1:15721"}
	writes, err := takeover.PreviewWritesOpts(cfg, "pi", takeover.TakeoverOptions{Scope: takeover.ScopeModel}, takeover.ModelFacts{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(writes[0].Content, "glm-5.2") {
		t.Errorf("pi must not emit hardcoded glm-5.2 fallback:\n%s", writes[0].Content)
	}
}

func mustReadJSON(t *testing.T, path string, dst any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatalf("unmarshal %s: %v\n%s", path, err, b)
	}
}
