package web

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	configdomain "model-proxy/internal/config"
)

type takeoverTestRig struct {
	service    *AdminService
	home       string
	configFile string
	claudeFile string
}

func newTakeoverTestRig(t *testing.T) *takeoverTestRig {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := t.TempDir()
	rig := &takeoverTestRig{
		home:       home,
		configFile: filepath.Join(cfgDir, "config.yaml"),
		claudeFile: filepath.Join(home, ".claude", "settings.json"),
	}
	if err := os.WriteFile(rig.configFile, []byte("listen: 127.0.0.1:15721\nproviders: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{Listen: "127.0.0.1:15721", Providers: map[string]configdomain.Provider{}}
	rig.service = NewAdminService(Ports{
		Config:     func() *configdomain.Config { return cfg },
		ConfigFile: func() string { return rig.configFile },
		HomeDir:    func() string { return rig.home },
	})
	return rig
}

func (rig *takeoverTestRig) clientRow(t *testing.T, name string) TakeoverClient {
	t.Helper()
	surface, err := rig.service.TakeoverSurface()
	if err != nil {
		t.Fatalf("TakeoverSurface: %v", err)
	}
	for _, c := range surface.Clients {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("client %q missing from surface (have %d clients)", name, len(surface.Clients))
	return TakeoverClient{}
}

func TestTakeoverSurfaceNilConfig(t *testing.T) {
	service := NewAdminService(Ports{Config: func() *configdomain.Config { return nil }})
	_, err := service.TakeoverSurface()
	if httpErrorStatus(t, err) != http.StatusServiceUnavailable {
		t.Fatalf("nil config err = %v, want 503", err)
	}
}

func TestTakeoverSurfaceRunAndRestoreRoundTrip(t *testing.T) {
	rig := newTakeoverTestRig(t)

	row := rig.clientRow(t, "claude")
	if row.Installed || row.TakenOver || row.Format != "json" {
		t.Fatalf("initial row = %+v, want not installed / not taken over / json", row)
	}

	if err := os.MkdirAll(filepath.Dir(rig.claudeFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rig.claudeFile, []byte(`{"other": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := rig.service.RunTakeover(TakeoverRunRequest{Client: "claude"})
	if err != nil {
		t.Fatalf("RunTakeover: %v", err)
	}
	if result.Status != "ok" || len(result.Applied) != 1 || result.Applied[0].Name != "claude" {
		t.Fatalf("result = %+v, want one applied claude", result)
	}
	data, err := os.ReadFile(rig.claudeFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "http://127.0.0.1:15721") || !strings.Contains(string(data), `"other": true`) {
		t.Errorf("unexpected claude settings.json:\n%s", data)
	}

	row = rig.clientRow(t, "claude")
	if !row.Installed || !row.TakenOver || !row.DriftOK {
		t.Errorf("post-takeover row = %+v, want installed+taken+drift-free", row)
	}

	// Simulate external drift and verify Current/Expected populate.
	if err := os.WriteFile(rig.claudeFile, []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:9999"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	row = rig.clientRow(t, "claude")
	if !row.TakenOver || row.DriftOK || row.Current != "http://127.0.0.1:9999" || row.Expected != "http://127.0.0.1:15721" {
		t.Errorf("drifted row = %+v", row)
	}

	restored, err := rig.service.RestoreTakeover("claude")
	if err != nil {
		t.Fatalf("RestoreTakeover: %v", err)
	}
	if len(restored.Restored) != 1 || restored.Restored[0] != "claude" {
		t.Fatalf("restored = %+v, want claude", restored)
	}
	if got, _ := os.ReadFile(rig.claudeFile); string(got) != `{"other": true}` {
		t.Errorf("restored client file = %q, want original", got)
	}
	if row := rig.clientRow(t, "claude"); row.TakenOver {
		t.Errorf("post-restore row still taken over: %+v", row)
	}
}

func TestTakeoverSurfaceAndPreview_ExcludeDisabledModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := t.TempDir()
	configFile := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(configFile, []byte("listen: 127.0.0.1:15721\nproviders: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"zhipu":  {OpenAIBaseURL: "https://z/v1", Models: []string{"glm-5.3", "glm-4.7", "glm-4.6"}},
			"resell": {OpenAIBaseURL: "https://r/v1", Models: []string{"glm-4.7"}},
		},
	}
	service := NewAdminService(Ports{
		Config:     func() *configdomain.Config { return cfg },
		ConfigFile: func() string { return configFile },
		HomeDir:    func() string { return home },
		DisabledModels: func() map[string][]string {
			return map[string][]string{"zhipu": {"glm-4.6", "glm-4.7"}}
		},
	})

	surface, err := service.TakeoverSurface()
	if err != nil {
		t.Fatalf("TakeoverSurface: %v", err)
	}
	has := map[string]bool{}
	for _, m := range surface.Models {
		has[m] = true
	}
	if has["glm-4.6"] || !has["glm-5.3"] || !has["glm-4.7"] {
		t.Errorf("surface.Models = %v", surface.Models)
	}

	preview, err := service.PreviewTakeover(TakeoverRunRequest{Client: "pi"}, false)
	if err != nil {
		t.Fatalf("PreviewTakeover: %v", err)
	}
	var modelsWrite *TakeoverPreviewWrite
	for i := range preview.Writes {
		if strings.HasSuffix(preview.Writes[i].File, "models.json") {
			modelsWrite = &preview.Writes[i]
		}
	}
	if modelsWrite == nil {
		t.Fatalf("preview missing models.json: %+v", preview.Writes)
	}
	if strings.Contains(modelsWrite.Content, "glm-4.6") || !strings.Contains(modelsWrite.Content, "glm-5.3") {
		t.Errorf("models.json preview mismatch:\n%s", modelsWrite.Content)
	}
}

func TestTakeoverSurface_ExcludesNotLoggedInProviders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := t.TempDir()
	configFile := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(configFile, []byte("listen: 127.0.0.1:15721\nproviders: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"zhipu": {OpenAIBaseURL: "https://z/v1", Provider: "zhipu", Models: []string{"glm-5.3", "shared"}},
			"ghost": {OpenAIBaseURL: "https://g/v1", Provider: "opencode-go", Models: []string{"grok-only", "shared"}},
		},
	}
	service := NewAdminService(Ports{
		Config:     func() *configdomain.Config { return cfg },
		ConfigFile: func() string { return configFile },
		HomeDir:    func() string { return home },
	})

	surface, err := service.TakeoverSurface()
	if err != nil {
		t.Fatalf("TakeoverSurface: %v", err)
	}
	has := func(list []string, name string) bool {
		for _, m := range list {
			if m == name {
				return true
			}
		}
		return false
	}
	for _, m := range []string{"glm-5.3", "grok-only", "shared"} {
		if !has(surface.Models, m) {
			t.Errorf("pre-login surface must keep %q: %v", m, surface.Models)
		}
	}

	if err := os.MkdirAll(filepath.Join(home, ".model-proxy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".model-proxy", "zhipu_apikeys.json"),
		[]byte(`{"version":1,"accounts":[{"id":"1111111111111111","label":"solo","api_key":"SOLO","added_at":"2026-07-08"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	surface, err = service.TakeoverSurface()
	if err != nil {
		t.Fatalf("TakeoverSurface after login: %v", err)
	}
	if has(surface.Models, "grok-only") || !has(surface.Models, "glm-5.3") || !has(surface.Models, "shared") {
		t.Errorf("post-login surface.Models = %v", surface.Models)
	}
}

func TestPreviewTakeover(t *testing.T) {
	rig := newTakeoverTestRig(t)
	if err := os.MkdirAll(filepath.Dir(rig.claudeFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rig.claudeFile, []byte(`{"keep":"me"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	preview, err := rig.service.PreviewTakeover(TakeoverRunRequest{Client: "claude", Scope: "model"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Client != "claude" || len(preview.Writes) != 1 {
		t.Fatalf("preview = %+v, want 1 write", preview)
	}
	w := preview.Writes[0]
	if !w.Exists || w.File != rig.claudeFile || w.Client != "claude" || w.Format != "json" {
		t.Fatalf("write = %+v", w)
	}
	if !strings.Contains(w.Content, "ANTHROPIC_BASE_URL") || !strings.Contains(w.Content, "keep") {
		t.Errorf("preview content wrong:\n%s", w.Content)
	}
	if after, _ := os.ReadFile(rig.claudeFile); string(after) != `{"keep":"me"}` {
		t.Errorf("preview mutated real file: %s", after)
	}

	var httpErr *HTTPError
	if _, err := rig.service.PreviewTakeover(TakeoverRunRequest{Client: "nope"}, false); !errors.As(err, &httpErr) || httpErr.Status != 400 {
		t.Errorf("unknown client err = %v, want 400", err)
	}
	if _, err := rig.service.PreviewTakeover(TakeoverRunRequest{Client: "claude", Scope: "bogus"}, false); !errors.As(err, &httpErr) || httpErr.Status != 400 {
		t.Errorf("bad scope err = %v, want 400", err)
	}
}

func TestTakeoverBatchAndRejections(t *testing.T) {
	rig := newTakeoverTestRig(t)
	result, err := rig.service.RunTakeover(TakeoverRunRequest{Client: "all"})
	if err != nil {
		t.Fatalf("RunTakeover(all): %v", err)
	}
	if len(result.Applied) != 0 || len(result.Skipped) != 5 {
		t.Errorf("applied=%v skipped=%v, want 0 applied / 5 skipped", result.Applied, result.Skipped)
	}
	if _, err := rig.service.RunTakeover(TakeoverRunRequest{Client: "nope"}); err == nil || !strings.Contains(err.Error(), "unknown takeover client") {
		t.Errorf("unknown client err = %v", err)
	}
	if _, err := rig.service.RestoreTakeover("nope"); err == nil || !strings.Contains(err.Error(), "unknown takeover client") {
		t.Errorf("restore unknown err = %v", err)
	}
	var httpErr *HTTPError
	if _, err := rig.service.RunTakeover(TakeoverRunRequest{Client: "claude", Scope: "bogus"}); !errors.As(err, &httpErr) || httpErr.Status != 400 {
		t.Errorf("bad scope err = %v, want 400", err)
	}
}

func TestTakeoverSurface_ExcludesDecisionsOnlyModelsAndUsesWiredPort(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := t.TempDir()
	configFile := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(configFile, []byte("listen: 127.0.0.1:15721\nproviders: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"zhipu":    {OpenAIBaseURL: "https://z/v1", Provider: "zhipu", Models: []string{"glm-5.3", "shared"}},
			"ghost":    {OpenAIBaseURL: "https://g/v1", Provider: "opencode-go", Models: []string{"grok-only", "shared"}},
			"typesafe": {Provider: "typesafe", DecisionsBaseURL: "https://ts/v1", Models: []string{"jev-1.13.0"}},
		},
	}
	calls := 0
	service := NewAdminService(Ports{
		Config:     func() *configdomain.Config { return cfg },
		ConfigFile: func() string { return configFile },
		HomeDir:    func() string { return home },
		TakeoverAuthenticatedProviders: func() map[string]bool {
			calls++
			return map[string]bool{"zhipu": true}
		},
	})
	surface, err := service.TakeoverSurface()
	if err != nil {
		t.Fatalf("TakeoverSurface: %v", err)
	}
	if strings.Join(surface.Models, ",") != "glm-5.3,shared" {
		t.Errorf("surface.Models = %v, want [glm-5.3 shared]", surface.Models)
	}
	if calls == 0 {
		t.Fatal("TakeoverSurface did not consult TakeoverAuthenticatedProviders")
	}
	if _, err := service.PreviewTakeover(TakeoverRunRequest{Client: "pi"}, false); err != nil {
		t.Fatal(err)
	}
}

func TestTakeoverRunAndPreviewNilConfigReturn503(t *testing.T) {
	service := NewAdminService(Ports{Config: func() *configdomain.Config { return nil }})
	if _, err := service.RunTakeover(TakeoverRunRequest{Client: "claude"}); httpErrorStatus(t, err) != http.StatusServiceUnavailable {
		t.Fatalf("RunTakeover nil config err = %v, want 503", err)
	}
	if _, err := service.PreviewTakeover(TakeoverRunRequest{Client: "claude"}, false); httpErrorStatus(t, err) != http.StatusServiceUnavailable {
		t.Fatalf("PreviewTakeover nil config err = %v, want 503", err)
	}
}

func TestTakeoverScopeAllAndEmptyModelsRejected(t *testing.T) {
	rig := newTakeoverTestRig(t)
	if err := os.MkdirAll(filepath.Dir(rig.claudeFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rig.claudeFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.service.PreviewTakeover(TakeoverRunRequest{Client: "claude", Scope: "all"}, false); err != nil {
		t.Fatalf(`PreviewTakeover(scope="all") failed: %v`, err)
	}
	if _, err := rig.service.RunTakeover(TakeoverRunRequest{Client: "claude", Scope: "all"}); err != nil {
		t.Fatalf(`RunTakeover(scope="all") failed: %v`, err)
	}
	var httpErr *HTTPError
	if _, err := rig.service.PreviewTakeover(TakeoverRunRequest{Client: "claude", Scope: "model", Models: []string{}}, false); !errors.As(err, &httpErr) || httpErr.Status != 400 {
		t.Fatalf("PreviewTakeover empty models err = %v, want 400", err)
	}
	if _, err := rig.service.RunTakeover(TakeoverRunRequest{Client: "claude", Scope: "model", Models: []string{}}); err == nil || !strings.Contains(err.Error(), "no models selected") {
		t.Fatalf("RunTakeover empty models err = %v, want validation error", err)
	}
}

func TestMetricsHelpOmitsGuard(t *testing.T) {
	body := renderPrometheus(Dashboard{
		Counters: map[string]Metrics{
			"zhipu": {Requests: 1},
		},
	})
	if strings.Contains(body, "virtual keys: guard") || strings.Contains(body, "(virtual keys: guard,") {
		t.Fatalf("Prometheus help text still mentions guard:\n%s", body)
	}
	if !strings.Contains(body, "virtual keys: attempts, routing") {
		t.Fatalf("Prometheus help text missing expected virtual keys:\n%s", body)
	}
}
