package takeover_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/takeover"
)

func TestR1_5_ScopeIsolationAndCreatedMCPMarker(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	keyFile := filepath.Join(t.TempDir(), "api_keys.txt")
	if err := os.WriteFile(keyFile, []byte("mp-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := baseCfg()
	cfg.Web.Auth.APIKeysFile = keyFile
	facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

	claudeFile := filepath.Join(home, ".claude", "settings.json")
	claudeMCP := filepath.Join(home, ".claude.json")
	seedFile(t, claudeFile, `{"env":{"KEEP":"1"}}`)
	seedFile(t, claudeMCP, `{"mcpServers":{"user":{"type":"http","url":"https://u.invalid/mcp"}}}`)

	// 1. ScopeModel must NOT create claude-mcp.bak or claude-mcp.created.
	if _, err := takeover.RunTakeoverReportOpts(cfg, "claude", bakDir, facts, takeover.TakeoverOptions{Scope: takeover.ScopeModel}); err != nil {
		t.Fatalf("ScopeModel takeover: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "claude.bak")); err != nil {
		t.Fatalf("expected claude.bak: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "claude-mcp.bak")); !os.IsNotExist(err) {
		t.Fatalf("ScopeModel must not create claude-mcp.bak (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "claude-mcp.created")); !os.IsNotExist(err) {
		t.Fatalf("ScopeModel must not create claude-mcp.created (err=%v)", err)
	}
	if _, err := takeover.RunRestoreReport("claude", bakDir); err != nil {
		t.Fatalf("restore after ScopeModel: %v", err)
	}
	gotMCP, _ := os.ReadFile(claudeMCP)
	if string(gotMCP) != `{"mcpServers":{"user":{"type":"http","url":"https://u.invalid/mcp"}}}` {
		t.Fatalf("ScopeModel restore altered claudeMCP: %s", gotMCP)
	}

	// 2. ScopeMCP when claudeMCP is absent beforehand:
	//    - must NOT create claude.bak
	//    - must create claude-mcp.created (0600) and write claudeMCP with forward key
	//    - CheckDrift must report Taken=true, OK=true
	//    - RunRestoreReport must delete claudeMCP (removing forward key) + claude-mcp.created
	if err := os.Remove(claudeMCP); err != nil {
		t.Fatal(err)
	}
	if _, err := takeover.RunTakeoverReportOpts(cfg, "claude", bakDir, facts, takeover.TakeoverOptions{Scope: takeover.ScopeMCP}); err != nil {
		t.Fatalf("ScopeMCP takeover: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "claude.bak")); !os.IsNotExist(err) {
		t.Fatalf("ScopeMCP must not create claude.bak (err=%v)", err)
	}
	createdMarker := filepath.Join(bakDir, "claude-mcp.created")
	info, err := os.Stat(createdMarker)
	if err != nil {
		t.Fatalf("expected claude-mcp.created marker: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("claude-mcp.created perm = %o, want 0600", perm)
	}
	writtenMCP, err := os.ReadFile(claudeMCP)
	if err != nil {
		t.Fatalf("expected claudeMCP created: %v", err)
	}
	if !strings.Contains(string(writtenMCP), "mp-secret-key") {
		t.Fatalf("expected forward key in created claudeMCP:\n%s", writtenMCP)
	}

	var claudeDrift takeover.ClientDrift
	for _, d := range takeover.CheckDrift(cfg, bakDir) {
		if d.Client == "claude" {
			claudeDrift = d
		}
	}
	if !claudeDrift.Taken || !claudeDrift.OK {
		t.Fatalf("ScopeMCP-only drift = %+v, want Taken=true OK=true", claudeDrift)
	}

	res, err := takeover.RunRestoreReport("claude", bakDir)
	if err != nil {
		t.Fatalf("ScopeMCP restore: %v", err)
	}
	if len(res.Restored) != 1 || res.Restored[0] != "claude" {
		t.Fatalf("ScopeMCP restore report = %+v, want claude restored", res)
	}
	if _, err := os.Stat(claudeMCP); !os.IsNotExist(err) {
		t.Fatalf("restore must delete newly-created claudeMCP (err=%v)", err)
	}
	if _, err := os.Stat(createdMarker); !os.IsNotExist(err) {
		t.Fatalf("restore must remove claude-mcp.created (err=%v)", err)
	}
	gotMain, _ := os.ReadFile(claudeFile)
	if string(gotMain) != `{"env":{"KEEP":"1"}}` {
		t.Fatalf("ScopeMCP restore modified claudeFile: %s", gotMain)
	}
	for _, d := range takeover.CheckDrift(cfg, bakDir) {
		if d.Client == "claude" && d.Taken {
			t.Fatalf("post-restore claude still reports Taken=true: %+v", d)
		}
	}
}

func TestR1_5_ScopeMCPBackupWidenedOnRetakeoverUpdatesDrift(t *testing.T) {
	for _, nextScope := range []takeover.RewriteScope{takeover.ScopeModel, takeover.ScopeAll} {
		name := string(nextScope)
		if name == "" {
			name = "all"
		}
		t.Run("followed_by_"+name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			bakDir := filepath.Join(home, ".bak")
			cfg := baseCfg()
			facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

			codexFile := filepath.Join(home, ".codex", "config.toml")
			seedFile(t, codexFile, "model = \"o3\"\n")

			// Initial ScopeMCP takeover on codex (MCPFile == "", so codex.bak.meta has scope="mcp").
			if _, err := takeover.RunTakeoverReportOpts(cfg, "codex", bakDir, facts, takeover.TakeoverOptions{Scope: takeover.ScopeMCP}); err != nil {
				t.Fatalf("initial ScopeMCP: %v", err)
			}
			// Re-takeover with ScopeModel / ScopeAll.
			if _, err := takeover.RunTakeoverReportOpts(cfg, "codex", bakDir, facts, takeover.TakeoverOptions{Scope: nextScope}); err != nil {
				t.Fatalf("re-takeover %s: %v", name, err)
			}
			// Simulate external drift on codex config.
			data, err := os.ReadFile(codexFile)
			if err != nil {
				t.Fatal(err)
			}
			drifted := strings.Replace(string(data), `model_provider = "model-proxy"`, `model_provider = "openai"`, 1)
			if err := os.WriteFile(codexFile, []byte(drifted), 0o600); err != nil {
				t.Fatal(err)
			}
			var codexDrift takeover.ClientDrift
			for _, d := range takeover.CheckDrift(cfg, bakDir) {
				if d.Client == "codex" {
					codexDrift = d
				}
			}
			if !codexDrift.Taken || codexDrift.OK {
				t.Fatalf("after widening scope to %s and drifting, CheckDrift = %+v, want Taken=true OK=false", name, codexDrift)
			}
		})
	}
}

func TestR1_7_CodexPreviewIncludesCatalogFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := baseCfg()
	facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

	writes, err := takeover.PreviewWritesOpts(cfg, "codex", takeover.TakeoverOptions{Scope: takeover.ScopeModel}, facts, true)
	if err != nil {
		t.Fatalf("PreviewWritesOpts: %v", err)
	}
	wantCatalog := filepath.Join(home, ".codex", "model-proxy-models.json")
	var found *takeover.PreviewWrite
	for i := range writes {
		if writes[i].File == wantCatalog {
			found = &writes[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("codex preview missing CatalogFile %s; writes=%+v", wantCatalog, writes)
	}
	if found.Client != "codex (catalog)" || found.Format != "json" {
		t.Errorf("catalog PreviewWrite metadata wrong: %+v", *found)
	}
	if !strings.Contains(found.Content, `"slug": "glm-5.3"`) {
		t.Errorf("catalog preview missing glm-5.3:\n%s", found.Content)
	}
}

func TestR1_7_EmptyModelSliceRejectedAndClaudeOmitsEmptyModelEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	cfg := baseCfg()
	facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

	for _, scope := range []takeover.RewriteScope{takeover.ScopeModel, takeover.ScopeAll} {
		if _, err := takeover.PreviewWritesOpts(cfg, "claude", takeover.TakeoverOptions{Scope: scope, Models: []string{}}, facts, true); err == nil {
			t.Errorf("PreviewWritesOpts(scope=%q, models=[]) must fail validation", scope)
		}
		if _, err := takeover.RunTakeoverReportOpts(cfg, "claude", bakDir, facts, takeover.TakeoverOptions{Scope: scope, Models: []string{}}); err == nil {
			t.Errorf("RunTakeoverReportOpts(scope=%q, models=[]) must fail validation", scope)
		}
	}
	// ScopeMCP with empty Models slice is allowed.
	if _, err := takeover.PreviewWritesOpts(cfg, "claude", takeover.TakeoverOptions{Scope: takeover.ScopeMCP, Models: []string{}}, facts, true); err != nil {
		t.Errorf("ScopeMCP with empty models should succeed, got: %v", err)
	}

	// Claude with empty routes (Models: nil) must NOT write empty ANTHROPIC_*_MODEL="".
	emptyCfg := &configdomain.Config{Listen: "127.0.0.1:15721"}
	writes, err := takeover.PreviewWritesOpts(emptyCfg, "claude", takeover.TakeoverOptions{Scope: takeover.ScopeModel}, takeover.ModelFacts{}, true)
	if err != nil {
		t.Fatalf("empty routes claude preview: %v", err)
	}
	for _, key := range []string{
		"ANTHROPIC_MODEL",
		"ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL",
	} {
		if strings.Contains(writes[0].Content, key) {
			t.Errorf("claude preview with no models must not emit empty %s:\n%s", key, writes[0].Content)
		}
	}
}

func TestR1_8_ScopeAllValidAndNormalized(t *testing.T) {
	if !takeover.RewriteScope("all").Valid() {
		t.Fatal(`RewriteScope("all").Valid() = false, want true`)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := baseCfg()
	facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

	writes, err := takeover.PreviewWritesOpts(cfg, "claude", takeover.TakeoverOptions{Scope: "all"}, facts, true)
	if err != nil {
		t.Fatalf(`PreviewWritesOpts(Scope: "all") failed: %v`, err)
	}
	if len(writes) != 2 {
		t.Fatalf("Scope all writes = %d, want 2 (main + mcp)", len(writes))
	}
}

func TestP2_TOMLDriftReadingBoundariesCommentsQuotes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	cfg := baseCfg()
	facts := takeover.ModelFacts{Routes: cfg.Routes}

	codexFile := filepath.Join(home, ".codex", "config.toml")
	kimiFile := filepath.Join(home, ".kimi-code", "config.toml")
	seedFile(t, codexFile, "")
	seedFile(t, kimiFile, "")
	if err := takeover.RunTakeover(cfg, "codex", bakDir, facts); err != nil {
		t.Fatal(err)
	}
	if err := takeover.RunTakeover(cfg, "kimi", bakDir, facts); err != nil {
		t.Fatal(err)
	}

	// Codex with multi-line top-level string containing "[fake]", single-quoted selector + comment,
	// prefix-colliding base_url_extra, and single-quoted base_url + trailing comment.
	codexTOML := "note = \"\"\"\n[fake]\n\"\"\"\n" +
		"model_provider = 'model-proxy' # proxy selector\n" +
		"[model_providers.\"model-proxy\"]\n" +
		"base_url_extra = \"http://wrong.invalid/v1\"\n" +
		"base_url = 'http://127.0.0.1:15721/v1' # expected\n"
	if err := os.WriteFile(codexFile, []byte(codexTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Kimi with prefix-colliding base_url_extra and drifted base_url + trailing comment.
	kimiTOML := "[providers.\"model-proxy\"]\n" +
		"base_url_extra = \"http://127.0.0.1:15721/v1\"\n" +
		"base_url = \"http://127.0.0.1:9999/v1\" # drifted\n"
	if err := os.WriteFile(kimiFile, []byte(kimiTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	byClient := map[string]takeover.ClientDrift{}
	for _, d := range takeover.CheckDrift(cfg, bakDir) {
		byClient[d.Client] = d
	}
	if !byClient["codex"].OK || byClient["codex"].Current != "http://127.0.0.1:15721/v1" {
		t.Errorf("codex drift wrong: %+v", byClient["codex"])
	}
	if byClient["kimi"].OK || byClient["kimi"].Current != "http://127.0.0.1:9999/v1" {
		t.Errorf("kimi drift wrong: %+v", byClient["kimi"])
	}
}

func TestP2_KimiStaleModelsAndMCPStaleEntriesCleaned(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	cfg := baseCfg()
	facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

	// Seed kimi with a stale model-proxy model, a user model, and stale MCP in kimi-mcp.
	kimiFile := filepath.Join(home, ".kimi-code", "config.toml")
	seedFile(t, kimiFile, "[providers.\"model-proxy\"]\ntype = \"openai\"\nbase_url = \"http://127.0.0.1:15721/v1\"\n\n"+
		"[models.\"stale-proxy-model\"]\nprovider = \"model-proxy\"\nmodel = \"stale-proxy-model\"\n\n"+
		"[models.\"user-custom-model\"]\nprovider = \"openai\"\nmodel = \"gpt-4o\"\n")
	kimiMCP := filepath.Join(home, ".kimi-code", "mcp.json")
	seedFile(t, kimiMCP, `{"mcpServers":{"disabled-old":{"url":"http://127.0.0.1:15721/mcp/disabled-old"},"user-srv":{"url":"https://user.invalid/mcp"}}}`)

	// Seed codex with a disabled/removed proxy MCP entry and a user MCP entry.
	codexFile := filepath.Join(home, ".codex", "config.toml")
	seedFile(t, codexFile, "[mcp_servers.\"removed-proxy-mcp\"]\nurl = \"http://127.0.0.1:15721/mcp/removed-proxy-mcp\"\n\n"+
		"[mcp_servers.\"user-mcp\"]\nurl = \"https://user.invalid/mcp\"\n")

	// Seed claude MCP with a disabled/removed proxy MCP entry and a user MCP entry.
	seedFile(t, filepath.Join(home, ".claude", "settings.json"), `{}`)
	claudeMCP := filepath.Join(home, ".claude.json")
	seedFile(t, claudeMCP, `{"mcpServers":{"removed-proxy-mcp":{"type":"http","url":"http://127.0.0.1:15721/mcp/removed-proxy-mcp"},"user-mcp":{"type":"http","url":"https://user.invalid/mcp"}}}`)

	if _, err := takeover.RunTakeoverReportOpts(cfg, "all", bakDir, facts, takeover.TakeoverOptions{Models: []string{"glm-5.3"}}); err != nil {
		t.Fatalf("takeover: %v", err)
	}

	kimiText, _ := os.ReadFile(kimiFile)
	if strings.Contains(string(kimiText), "stale-proxy-model") {
		t.Errorf("kimi kept stale model-proxy model:\n%s", kimiText)
	}
	if !strings.Contains(string(kimiText), `[models."user-custom-model"]`) {
		t.Errorf("kimi dropped user model:\n%s", kimiText)
	}

	codexText, _ := os.ReadFile(codexFile)
	if strings.Contains(string(codexText), "removed-proxy-mcp") {
		t.Errorf("codex kept removed proxy MCP entry:\n%s", codexText)
	}
	if !strings.Contains(string(codexText), `[mcp_servers."user-mcp"]`) {
		t.Errorf("codex dropped user MCP entry:\n%s", codexText)
	}

	for _, mcpPath := range []string{kimiMCP, claudeMCP} {
		var doc map[string]any
		mustReadJSON(t, mcpPath, &doc)
		srvs := doc["mcpServers"].(map[string]any)
		if _, ok := srvs["disabled-old"]; ok {
			t.Errorf("%s kept stale proxy MCP disabled-old", mcpPath)
		}
		if _, ok := srvs["removed-proxy-mcp"]; ok {
			t.Errorf("%s kept stale proxy MCP removed-proxy-mcp", mcpPath)
		}
	}
}

func TestP2_PreviewMaskingNoteOnlyWhenKeyPresent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyFile := filepath.Join(t.TempDir(), "api_keys.txt")
	if err := os.WriteFile(keyFile, []byte("mp-secret-unused-in-codex-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := baseCfg()
	cfg.Web.Auth.APIKeysFile = keyFile
	facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

	// Codex ScopeModel writes config.toml (no api_key) and catalog JSON (no api_key).
	writes, err := takeover.PreviewWritesOpts(cfg, "codex", takeover.TakeoverOptions{Scope: takeover.ScopeModel}, facts, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range writes {
		if len(w.Notes) > 0 {
			t.Errorf("write %s has unexpected masking note when no key appeared: %v", w.Client, w.Notes)
		}
	}
}

func TestR1_5_CreatedMCPFileSurvivesRetakeoverAndDeletesOnRestore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	keyFile := filepath.Join(t.TempDir(), "api_keys.txt")
	if err := os.WriteFile(keyFile, []byte("mp-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := baseCfg()
	cfg.Web.Auth.APIKeysFile = keyFile
	facts := takeover.ModelFacts{Routes: cfg.Routes, Meta: richMeta()}

	claudeFile := filepath.Join(home, ".claude", "settings.json")
	claudeMCP := filepath.Join(home, ".claude.json")
	seedFile(t, claudeFile, `{"env":{"KEEP":"1"}}`)

	// 1. Initial ScopeMCP when claudeMCP is absent creates claude-mcp.created + claudeMCP.
	if _, err := takeover.RunTakeoverReportOpts(cfg, "claude", bakDir, facts, takeover.TakeoverOptions{Scope: takeover.ScopeMCP}); err != nil {
		t.Fatalf("initial ScopeMCP: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "claude-mcp.created")); err != nil {
		t.Fatalf("expected claude-mcp.created: %v", err)
	}

	// 2. Re-takeover with ScopeAll must NOT back up the proxy-created claudeMCP into claude-mcp.bak.
	if _, err := takeover.RunTakeoverReportOpts(cfg, "claude", bakDir, facts, takeover.TakeoverOptions{Scope: takeover.ScopeAll}); err != nil {
		t.Fatalf("re-takeover ScopeAll: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "claude-mcp.bak")); !os.IsNotExist(err) {
		t.Fatalf("re-takeover created claude-mcp.bak over claude-mcp.created (err=%v)", err)
	}

	// 3. Restore must still delete the proxy-created claudeMCP (removing forward key) and claude-mcp.created.
	if _, err := takeover.RunRestoreReport("claude", bakDir); err != nil {
		t.Fatalf("RunRestoreReport: %v", err)
	}
	if _, err := os.Stat(claudeMCP); !os.IsNotExist(err) {
		t.Fatalf("restore left proxy-created claudeMCP behind (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(bakDir, "claude-mcp.created")); !os.IsNotExist(err) {
		t.Fatalf("restore left claude-mcp.created behind (err=%v)", err)
	}
	for _, d := range takeover.CheckDrift(cfg, bakDir) {
		if d.Client == "claude" && d.Taken {
			t.Fatalf("post-restore claude still reports Taken=true: %+v", d)
		}
	}
}

func TestP2_TOMLTripleQuotedSingleLineScalar(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bakDir := filepath.Join(home, ".bak")
	cfg := baseCfg()
	facts := takeover.ModelFacts{Routes: cfg.Routes}

	codexFile := filepath.Join(home, ".codex", "config.toml")
	seedFile(t, codexFile, "")
	if err := takeover.RunTakeover(cfg, "codex", bakDir, facts); err != nil {
		t.Fatal(err)
	}

	codexTOML := "model_provider = '''model-proxy''' # literal triple-quote\n" +
		"[model_providers.\"model-proxy\"]\n" +
		"base_url = \"\"\"http://127.0.0.1:15721/v1\"\"\" # basic triple-quote\n"
	if err := os.WriteFile(codexFile, []byte(codexTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	var codexDrift takeover.ClientDrift
	for _, d := range takeover.CheckDrift(cfg, bakDir) {
		if d.Client == "codex" {
			codexDrift = d
		}
	}
	if !codexDrift.OK || codexDrift.Current != "http://127.0.0.1:15721/v1" {
		t.Fatalf("codex triple-quoted single-line scalar drift = %+v, want OK=true Current=http://127.0.0.1:15721/v1", codexDrift)
	}
}
