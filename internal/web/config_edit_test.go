package web

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
)

func TestSaveConfigWritesAndReloads(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	next := []byte("listen: 127.0.0.1:9090\n")
	if err := service.SaveConfig(next); err != nil {
		t.Fatal(err)
	}
	if len(spy.calls) != 1 || spy.calls[0] != path {
		t.Errorf("reload calls = %v", spy.calls)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != string(next) {
		t.Errorf("saved config = %q, %v", data, err)
	}
}

func TestSaveConfigValidatesRoutesAgainstStore(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	next := []byte(`listen: 127.0.0.1:9090
routes:
  glm: [{provider: zhipu, model: glm}]
`)
	if err := service.SaveConfig(next); err != nil {
		t.Fatalf("draft referencing store provider must save: %v", err)
	}
	if len(spy.calls) != 1 || spy.calls[0] != path {
		t.Errorf("reload calls = %v, want one reload of %s", spy.calls, path)
	}
	if got := readTestFile(t, path); got != string(next) {
		t.Errorf("saved config differs from draft:\n%s", got)
	}
	bad := []byte("listen: 127.0.0.1:9090\nroutes:\n  m: [{provider: undefined, model: m}]\n")
	if err := service.SaveConfig(bad); err == nil {
		t.Fatal("draft referencing undefined provider must fail validation")
	}
}

func TestSaveConfigInvalidSkipsReloadAndWrite(t *testing.T) {
	path := writeTestConfig(t)
	before, _ := os.ReadFile(path)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	if err := service.SaveConfig([]byte("providers: [")); err == nil {
		t.Fatal("invalid config must error")
	}
	if len(spy.calls) != 0 {
		t.Errorf("invalid save reloaded %d time(s)", len(spy.calls))
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Error("invalid save changed the config file")
	}
}

func TestSaveConfigReloadFailureRestoresBackup(t *testing.T) {
	path := writeTestConfig(t)
	before, _ := os.ReadFile(path)
	spy := &reloadSpy{err: errors.New("build failed")}
	service := editService(t, path, spy)
	next := []byte("listen: 127.0.0.1:9090\n")
	if err := service.SaveConfig(next); err == nil || err.Error() != "build failed" {
		t.Fatalf("SaveConfig err = %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Error("failed reload must restore the previous config file")
	}
}

func TestSaveConfigAppliedWarningKeepsNewFile(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{err: &ReloadAppliedWarning{Err: errors.New("quota persist failed")}}
	service := editService(t, path, spy)
	next := []byte("listen: 127.0.0.1:9090\n")
	err := service.SaveConfig(next)
	if err == nil || err.Error() != "reload applied with warning: quota persist failed" {
		t.Fatalf("SaveConfig err = %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(next) {
		t.Error("applied-with-warning reload must keep the new config file")
	}
}

func editService(t *testing.T, path string, spy *reloadSpy) *AdminService {
	t.Helper()
	// HomeDir keeps the provider.json store hermetic — provider edits persist
	// there, never against the real ~/.model-proxy. One stable dir per service:
	// t.TempDir() inside the closure would return a NEW dir on every call.
	home := t.TempDir()
	seedTestProviders(t, home)
	return NewAdminService(Ports{
		ConfigFile: func() string { return path },
		HomeDir:    func() string { return home },
		Reload:     spy.fn(),
	})
}

func TestEditConfigGeneral(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	err := service.EditConfig(EditRequest{
		Kind: "general",
		Data: map[string]any{"listen": "127.0.0.1:18000", "log_level": "debug"},
	})
	if err != nil {
		t.Fatal(err)
	}
	content := readTestFile(t, path)
	if !strings.Contains(content, "listen: 127.0.0.1:18000") || !strings.Contains(content, "log_level: debug") {
		t.Errorf("edited config:\n%s", content)
	}
	if len(spy.calls) != 1 {
		t.Errorf("reload calls = %v", spy.calls)
	}
}

func TestEditConfigScheduling(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	if err := service.EditConfig(EditRequest{
		Kind: "scheduling",
		Data: map[string]any{"circuit_threshold": 5, "sticky_dwell": "2m", "load_balance_dwell": "45m"},
	}); err != nil {
		t.Fatal(err)
	}
	content := readTestFile(t, path)
	if !strings.Contains(content, "circuit_threshold: 5") || !strings.Contains(content, "sticky_dwell: 2m") || !strings.Contains(content, "load_balance_dwell: 45m") {
		t.Errorf("edited config:\n%s", content)
	}
}

func TestEditConfigProvider(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	if err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{
			"billing": "plan",
			"models":  []any{"glm", "glm-air"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Provider edits land in the provider.json store (the yaml fixture's
	// providers: block is absorbed and stripped by the same mutation).
	store := readProviderStore(t, service)
	zhipu, ok := store["zhipu"]
	if !ok || zhipu.Billing != "plan" || len(zhipu.Models) != 2 || zhipu.Models[1] != "glm-air" {
		t.Errorf("store after edit = %+v", store)
	}
	if content := readTestFile(t, path); strings.Contains(content, "providers:") {
		t.Errorf("yaml must have its providers: section stripped after absorption:\n%s", content)
	}
}

// TestEditConfigProviderAddDefaultsToStatic: the structured editor's form no
// longer submits provider_id — a NEW provider defaults to the static
// implementation, and an edit that omits the key keeps the existing one's
// implementation untouched.
func TestEditConfigProviderAddDefaultsToStatic(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	if err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "gateway2",
		Data: map[string]any{"openai_base_url": "https://gw2.example.com/v1", "models": []any{"m1"}},
	}); err != nil {
		t.Fatal(err)
	}
	store := readProviderStore(t, service)
	if got := store["gateway2"].Provider; got != "static" {
		t.Fatalf("new provider provider_id = %q, want the static default", got)
	}
	if err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{"billing": "pay-as-you-go"},
	}); err != nil {
		t.Fatal(err)
	}
	store = readProviderStore(t, service)
	if got := store["zhipu"].Provider; got != "zhipu" {
		t.Fatalf("existing provider implementation = %q, want unchanged zhipu", got)
	}
	if store["zhipu"].Billing != "pay-as-you-go" {
		t.Fatalf("billing edit lost: %+v", store["zhipu"])
	}
}

// TestEditConfigProviderCatalogAlias pins the Model Matching write path: the
// mapping lands in the provider.json store (validate accepts it because the
// key names a configured model), and sending an empty map clears the override
// instead of leaving an empty mapping behind.
func TestEditConfigProviderCatalogAlias(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	if err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{"catalog_alias": map[string]any{"glm": "glm-4.6"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := readProviderStore(t, service)["zhipu"].CatalogAlias; len(got) != 1 || got["glm"] != "glm-4.6" {
		t.Errorf("catalog_alias write missing: %+v", got)
	}
	// A key that is not in the provider's models list is rejected by validate
	// and must not touch the store.
	before := readProviderStore(t, service)
	beforeYAML := readTestFile(t, path)
	err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{"catalog_alias": map[string]any{"typo-model": "glm-4.6"}},
	})
	if err == nil || !strings.Contains(err.Error(), "not in its models: list") {
		t.Errorf("typo key: want validate error, got %v", err)
	}
	if after := readProviderStore(t, service); !reflect.DeepEqual(after, before) {
		t.Error("rejected catalog_alias edit changed the provider store")
	}
	if readTestFile(t, path) != beforeYAML {
		t.Error("rejected catalog_alias edit changed the config file")
	}
	// Empty map deletes the key.
	if err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{"catalog_alias": map[string]any{}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := readProviderStore(t, service)["zhipu"].CatalogAlias; len(got) != 0 {
		t.Errorf("empty catalog_alias map must clear the override: %+v", got)
	}
}

// TestEditConfigProviderAlias pins the Status→Models provider editor's alias
// write path: the rename mapping lands in the provider.json store (validate
// accepts it because the key names a configured model and the exposed name is
// unique), a typo key is rejected without touching the store, an exposed-name
// collision inside one provider is rejected, and an empty map clears the
// override.
func TestEditConfigProviderAlias(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	if err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{
			"models": []any{"glm", "glm-air"},
			"alias":  map[string]any{"glm": "glm-4.6"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := readProviderStore(t, service)["zhipu"].Alias; len(got) != 1 || got["glm"] != "glm-4.6" {
		t.Fatalf("alias write missing: %+v", got)
	}
	// A key that is not in the provider's models list is rejected by validate
	// and must not touch the store.
	before := readProviderStore(t, service)
	beforeYAML := readTestFile(t, path)
	err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{"alias": map[string]any{"typo-model": "glm-4.6"}},
	})
	if err == nil || !strings.Contains(err.Error(), "not in its models: list") {
		t.Errorf("typo key: want validate error, got %v", err)
	}
	if after := readProviderStore(t, service); !reflect.DeepEqual(after, before) {
		t.Error("rejected alias edit changed the provider store")
	}
	if readTestFile(t, path) != beforeYAML {
		t.Error("rejected alias edit changed the config file")
	}
	// An exposed name that collides with a sibling model's native name is
	// rejected: one exposed name must map to one upstream model.
	err = service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{
			"models": []any{"glm", "glm-air"},
			"alias":  map[string]any{"glm": "glm-air"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "one exposed name must map to one upstream model") {
		t.Errorf("exposed collision: want validate error, got %v", err)
	}
	if after := readProviderStore(t, service); !reflect.DeepEqual(after, before) {
		t.Error("rejected collision edit changed the provider store")
	}
	// Empty map deletes the key.
	if err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{"models": []any{"glm", "glm-air"}, "alias": map[string]any{}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := readProviderStore(t, service)["zhipu"].Alias; len(got) != 0 {
		t.Errorf("empty alias map must clear the override: %+v", got)
	}
}

func TestEditConfigRoute(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	if err := service.EditConfig(EditRequest{
		Kind: "route",
		Name: "glm-air",
		Data: map[string]any{"targets": []any{
			map[string]any{"provider": "zhipu", "model": "glm-air", "priority": 1},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	content := readTestFile(t, path)
	if !strings.Contains(content, "glm-air") {
		t.Errorf("edited config:\n%s", content)
	}
}

// Bare `routes:` (null value, only comments below) must be promoted in place;
// appending a second routes key used to fail validation with "mapping key
// already defined".
func TestEditConfigRouteBareNullRoutesKey(t *testing.T) {
	path := writeTestConfig(t)
	if err := os.WriteFile(path, []byte(`listen: 127.0.0.1:8080
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.test, models: [glm]}
routes:
# legacy commented examples stay below the bare key
`), 0o600); err != nil {
		t.Fatal(err)
	}
	service := editService(t, path, &reloadSpy{})
	if err := service.EditConfig(EditRequest{
		Kind: "route",
		Name: "glm-air",
		Data: map[string]any{"targets": []any{
			map[string]any{"provider": "zhipu", "model": "glm-air"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	content := readTestFile(t, path)
	if strings.Count(content, "\nroutes:")+boolToInt(strings.HasPrefix(content, "routes:")) != 1 {
		t.Errorf("edited config must keep exactly one routes key:\n%s", content)
	}
	if !strings.Contains(content, "glm-air") || !strings.Contains(content, "# legacy commented examples") {
		t.Errorf("edited config:\n%s", content)
	}
}

// TestEditConfigRouteStrategy covers the data.strategy edit semantics: set
// (list form → map form), switch back to quota (explicit), quota on an
// undeclared route (list form untouched), strip via null, strategy-only edit
// (targets node kept verbatim), and preservation on targets-only edits.
func TestEditConfigRouteStrategy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		initPath func(*testing.T) string
		strategy string
		wantText string
	}{
		{"set wraps list form into map form", writeTestConfig, configdomain.RouteStrategyLoadBalance, "strategy: load_balance"},
		{"switch back to quota writes explicit quota", writeRouteStrategyConfig, configdomain.RouteStrategyQuota, "strategy: quota"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.initPath(t)
			service := editService(t, path, &reloadSpy{})
			if err := service.EditConfig(EditRequest{
				Kind: "route",
				Name: "glm",
				Data: map[string]any{
					"strategy": tc.strategy,
					"targets":  []any{map[string]any{"provider": "zhipu", "model": "glm"}},
				},
			}); err != nil {
				t.Fatal(err)
			}
			cfg, err := configdomain.LoadEffectiveConfigFrom(path, configdomain.ProviderStorePathUnder(service.homeDir()))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.RouteStrategyFor("glm"); got != tc.strategy {
				t.Fatalf("RouteStrategyFor(glm) = %q, want %s", got, tc.strategy)
			}
			if content := readTestFile(t, path); !strings.Contains(content, tc.wantText) {
				t.Errorf("%q not written:\n%s", tc.wantText, content)
			}
		})
	}

	t.Run("quota on undeclared route keeps list form", func(t *testing.T) {
		path := writeTestConfig(t)
		service := editService(t, path, &reloadSpy{})
		if err := service.EditConfig(EditRequest{
			Kind: "route",
			Name: "glm",
			Data: map[string]any{
				"strategy": configdomain.RouteStrategyQuota,
				"targets":  []any{map[string]any{"provider": "zhipu", "model": "glm"}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		content := readTestFile(t, path)
		if strings.Contains(content, "strategy") {
			t.Errorf("quota on an undeclared route must not add a strategy key:\n%s", content)
		}
	})

	t.Run("null strips the declaration", func(t *testing.T) {
		path := writeRouteStrategyConfig(t)
		service := editService(t, path, &reloadSpy{})
		if err := service.EditConfig(EditRequest{
			Kind: "route",
			Name: "glm",
			Data: map[string]any{
				"strategy": nil,
				"targets":  []any{map[string]any{"provider": "zhipu", "model": "glm"}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		cfg, err := configdomain.LoadEffectiveConfigFrom(path, configdomain.ProviderStorePathUnder(service.homeDir()))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.RouteStrategyFor("glm"); got != configdomain.RouteStrategyQuota {
			t.Fatalf("RouteStrategyFor(glm) = %q, want default quota", got)
		}
		if content := readTestFile(t, path); strings.Contains(content, "strategy") {
			t.Errorf("null strategy must strip the declaration:\n%s", content)
		}
	})

	t.Run("strategy-only edit keeps targets verbatim", func(t *testing.T) {
		path := writeTestConfig(t)
		service := editService(t, path, &reloadSpy{})
		if err := service.EditConfig(EditRequest{
			Kind: "route",
			Name: "glm",
			Data: map[string]any{"strategy": configdomain.RouteStrategyLoadBalance},
		}); err != nil {
			t.Fatal(err)
		}
		content := readTestFile(t, path)
		if !strings.Contains(content, "strategy: load_balance") {
			t.Errorf("strategy-only edit did not declare:\n%s", content)
		}
		// The original targets node (priority comment and all) stays verbatim.
		if !strings.Contains(content, "priority: 1") {
			t.Errorf("targets node was re-encoded:\n%s", content)
		}
		cfg, err := configdomain.LoadEffectiveConfigFrom(path, configdomain.ProviderStorePathUnder(service.homeDir()))
		if err != nil {
			t.Fatal(err)
		}
		if targets := cfg.Routes["glm"]; len(targets) != 1 || targets[0].Priority != 1 {
			t.Errorf("targets after strategy-only edit = %v", targets)
		}
	})

	t.Run("strategy-only edit on missing route errors", func(t *testing.T) {
		path := writeTestConfig(t)
		service := editService(t, path, &reloadSpy{})
		err := service.EditConfig(EditRequest{
			Kind: "route",
			Name: "nope",
			Data: map[string]any{"strategy": configdomain.RouteStrategyLoadBalance},
		})
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("strategy-only edit on missing route err = %v", err)
		}
	})
}

// writeRouteStrategyConfig seeds a config whose glm route already declares
// the load_balance strategy (map form).
func writeRouteStrategyConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`listen: 127.0.0.1:8080
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.test, models: [glm]}
routes:
  glm:
    strategy: load_balance
    targets: [{provider: zhipu, model: glm}]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// A route in the map form ({strategy, targets}) must keep its declared
// strategy when the structured editor rewrites the target list — re-encoding
// a bare list would silently reset the route to the default quota strategy.
func TestEditConfigRoutePreservesStrategy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`listen: 127.0.0.1:8080
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.test, models: [glm]}
routes:
  glm:
    strategy: load_balance
    targets: [{provider: zhipu, model: glm}]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	service := editService(t, path, &reloadSpy{})
	if err := service.EditConfig(EditRequest{
		Kind: "route",
		Name: "glm",
		Data: map[string]any{"targets": []any{
			map[string]any{"provider": "zhipu", "model": "glm", "priority": 2},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	content := readTestFile(t, path)
	if !strings.Contains(content, "strategy: load_balance") {
		t.Errorf("route edit dropped the declared strategy:\n%s", content)
	}
	if !strings.Contains(content, "priority: 2") {
		t.Errorf("route edit did not apply the new targets:\n%s", content)
	}
	cfg, err := configdomain.LoadEffectiveConfigFrom(path, configdomain.ProviderStorePathUnder(service.homeDir()))
	if err != nil {
		t.Fatalf("reload edited config: %v", err)
	}
	if got := cfg.RouteStrategyFor("glm"); got != configdomain.RouteStrategyLoadBalance {
		t.Fatalf("RouteStrategyFor(glm) = %q, want load_balance", got)
	}
}

func TestEditConfigDelete(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	if err := service.EditConfig(EditRequest{
		Kind: "route",
		Name: "glm",
		Data: map[string]any{"delete": true},
	}); err != nil {
		t.Fatal(err)
	}
	if content := readTestFile(t, path); strings.Contains(content, "routes:\n    glm") {
		t.Errorf("route delete did not apply:\n%s", content)
	}
}

// TestEditConfigProviderDeleteKeyIsRejected: removing a provider belongs to
// DELETE /api/providers/<name> alone — that path prunes the explicit routes
// targeting the provider and refuses while it still has accounts. The
// structured editor used to take data {delete:true} as a second way around
// both; it must be refused and leave the store exactly as it was. (The route
// kind's delete above is the editor's own surface and stays.)
func TestEditConfigProviderDeleteKeyIsRejected(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)
	// Land the yaml fixture's provider in the store first, so "unchanged" is
	// a statement about the store and not about an absorption that never ran.
	if err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{"billing": "plan"},
	}); err != nil {
		t.Fatal(err)
	}

	err := service.EditConfig(EditRequest{
		Kind: "provider",
		Name: "zhipu",
		Data: map[string]any{"delete": true},
	})
	if err == nil {
		t.Fatal("delete through the editor succeeded; removing a provider must go through DELETE /api/providers/<name>")
	}
	if httpErrorStatus(t, err) != http.StatusBadRequest || !strings.Contains(err.Error(), "DELETE /api/providers/zhipu") {
		t.Fatalf("err = %v, want 400 naming DELETE /api/providers/zhipu", err)
	}
	if zhipu, ok := readProviderStore(t, service)["zhipu"]; !ok || zhipu.Billing != "plan" {
		t.Errorf("a refused delete must leave the provider in the store: %+v", readProviderStore(t, service))
	}
	if len(spy.calls) != 1 {
		t.Errorf("reload calls = %v, want only the billing edit's reload", spy.calls)
	}
}

func TestEditConfigUnknownKind(t *testing.T) {
	service := NewAdminService(Ports{ConfigFile: func() string { return "config.yaml" }})
	err := service.EditConfig(EditRequest{Kind: "bogus"})
	if httpErrorStatus(t, err) != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "unknown edit kind: bogus") {
		t.Errorf("err = %v", err)
	}
}

func TestEditConfigNonMappingConfig(t *testing.T) {
	path := writeTestConfig(t)
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	service := editService(t, path, &reloadSpy{})
	err := service.EditConfig(EditRequest{Kind: "general", Data: map[string]any{"listen": "x"}})
	if err == nil || !strings.Contains(err.Error(), "not a YAML mapping") {
		t.Errorf("err = %v, want mapping error", err)
	}
}

// TestEditConfigScalarBlocks covers the request_log/stats/general kinds the
// Config tab's settings form drives: each kind mutates only its own block, and
// JSON numbers (float64) land as plain YAML integers, not scientific notation.
func TestEditConfigScalarBlocks(t *testing.T) {
	path := writeTestConfig(t)
	spy := &reloadSpy{}
	service := editService(t, path, spy)

	if err := service.EditConfig(EditRequest{
		Kind: "request_log",
		Data: map[string]any{
			"enabled":       true,
			"dir":           "~/requests",
			"max_file_size": float64(1073741824),
			"retention":     "720h",
			"hot_retention": "120h",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.EditConfig(EditRequest{
		Kind: "stats",
		Data: map[string]any{"retention": "720h"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.EditConfig(EditRequest{
		Kind: "general",
		Data: map[string]any{"log_level": "debug"},
	}); err != nil {
		t.Fatal(err)
	}
	content := readTestFile(t, path)
	for _, want := range []string{
		"request_log:", "enabled: true", "dir: ~/requests",
		"max_file_size: 1073741824", "retention: 720h", "hot_retention: 120h",
		"stats:", "retention: 720h",
		"log_level: debug",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("edited config missing %q:\n%s", want, content)
		}
	}
	if len(spy.calls) != 3 {
		t.Errorf("reload calls = %v", spy.calls)
	}
}

// TestEditConfigNilDeletesKey pins the form's "clear = revert to default"
// contract: a nil data value removes the key so the code default applies again.
func TestEditConfigNilDeletesKey(t *testing.T) {
	path := writeTestConfig(t)
	if err := os.WriteFile(path, []byte("listen: 127.0.0.1:8080\nproviders:\n  zhipu: {provider_id: zhipu, openai_base_url: https://example.test, models: [glm]}\nscheduling:\n  circuit_threshold: 7\n  sticky_dwell: 2m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := editService(t, path, &reloadSpy{})
	if err := service.EditConfig(EditRequest{
		Kind: "scheduling",
		Data: map[string]any{"circuit_threshold": nil, "sticky_dwell": "2m"},
	}); err != nil {
		t.Fatal(err)
	}
	content := readTestFile(t, path)
	if strings.Contains(content, "circuit_threshold") {
		t.Errorf("nil value must delete the key:\n%s", content)
	}
	if !strings.Contains(content, "sticky_dwell: 2m") {
		t.Errorf("unchanged key must survive:\n%s", content)
	}
}

// r6RollbackNote names the consequence in the returned error.
const r6RollbackNote = "the config on disk was not restored and differs from the running generation"

// TestSaveConfigRollbackFailureSurfacesBothErrors: the reload error stays the
// wrapped cause, and the failed restore rides the same error with its own
// cause — whether the backup could not be read or the restore write failed.
func TestSaveConfigRollbackFailureSurfacesBothErrors(t *testing.T) {
	reloadErr := errors.New("build failed")
	next := []byte("listen: 127.0.0.1:9090\n")
	cases := []struct {
		name        string
		sabotage    func(t *testing.T, configFile string)
		assertCause func(t *testing.T, err error)
	}{
		{
			name: "backup unreadable",
			sabotage: func(t *testing.T, configFile string) {
				// The backup vanished between the write and the reload. Every
				// backup of this file goes, so a second boundary crossed
				// between BackupPath and the reload cannot leave one behind.
				backups, err := filepath.Glob(filepath.Join(filepath.Dir(configFile), ".model-proxy", "back", "*.bak"))
				if err != nil {
					t.Fatal(err)
				}
				if len(backups) == 0 {
					t.Fatal("no backup was written before the reload")
				}
				for _, backup := range backups {
					if err := os.Remove(backup); err != nil {
						t.Fatal(err)
					}
				}
			},
			assertCause: func(t *testing.T, err error) {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("error does not unwrap to fs.ErrNotExist (the unreadable backup): %v", err)
				}
			},
		},
		{
			name: "restore write fails",
			sabotage: func(t *testing.T, configFile string) {
				// Root-independent stand-in for a read-only or full disk: a
				// directory squatting on the config path makes the restore's
				// final rename fail.
				if err := os.Remove(configFile); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(configFile, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			assertCause: func(t *testing.T, err error) {
				var renameErr *os.LinkError
				if !errors.As(err, &renameErr) {
					t.Errorf("error does not carry the restore's rename failure: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestConfig(t)
			home := t.TempDir()
			seedTestProviders(t, home)
			service := NewAdminService(Ports{
				ConfigFile: func() string { return path },
				HomeDir:    func() string { return home },
				Reload: func(configFile string) error {
					tc.sabotage(t, configFile)
					return reloadErr
				},
			})

			err := service.SaveConfig(next)
			if !errors.Is(err, reloadErr) {
				t.Fatalf("SaveConfig err = %v, want the reload error kept as the cause", err)
			}
			if got := err.Error(); !strings.HasPrefix(got, "build failed (config rollback failed: ") || !strings.Contains(got, r6RollbackNote) {
				t.Errorf("SaveConfig err = %q, want the reload error plus the failed rollback and %q", got, r6RollbackNote)
			}
			tc.assertCause(t, err)

			// The divergence the message reports is real: nothing put the
			// previous bytes back (the write-failure case left a directory).
			if info, statErr := os.Stat(path); statErr == nil && !info.IsDir() {
				if after, _ := os.ReadFile(path); string(after) != string(next) {
					t.Errorf("config on disk = %q, want the rejected version the error describes", after)
				}
			}
		})
	}
}

func TestEditConfigProviderReloadRetainsConfigLock(t *testing.T) {
	configFile := writeTestConfig(t)
	home := t.TempDir()
	seedTestProviders(t, home)
	reloadStarted := make(chan struct{})
	releaseReload := make(chan struct{})
	service := NewAdminService(Ports{
		ConfigFile: func() string { return configFile },
		HomeDir:    func() string { return home },
		Reload: func(string) error {
			close(reloadStarted)
			<-releaseReload
			return errors.New("reload failed")
		},
	})

	editDone := make(chan error, 1)
	go func() {
		editDone <- service.EditConfig(EditRequest{
			Kind: "provider",
			Name: "zhipu",
			Data: map[string]any{"billing": "pay-as-you-go"},
		})
	}()
	<-reloadStarted

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	lockErr := configdomain.WithConfigLockContext(ctx, configFile, func() error {
		return errors.New("config lock acquired during provider reload")
	})
	cancel()
	close(releaseReload)
	editErr := <-editDone

	if !errors.Is(lockErr, context.DeadlineExceeded) {
		t.Errorf("lock probe during reload = %v, want context deadline while the mutation owns the lock", lockErr)
	}
	if editErr == nil || editErr.Error() != "reload failed" {
		t.Errorf("edit error = %v, want reload failed", editErr)
	}
}

// TestAccountsRedactsProxyURL: /api/accounts carries each provider's
// configured proxy without its userinfo — the Accounts page reads it to say
// whose setting a dead proxy is.
func TestAccountsRedactsProxyURL(t *testing.T) {
	service := NewAdminService(Ports{
		ConfigFile: func() string { return writeTestConfig(t) },
		HomeDir:    func() string { return t.TempDir() },
		Config: func() *configdomain.Config {
			return &configdomain.Config{
				Providers: map[string]configdomain.Provider{
					"zhipu": {Provider: "zhipu", ProxyURL: "http://user:secret@127.0.0.1:7897"},
					"codex": {Provider: "codex"},
				},
			}
		},
	})
	got := map[string]ProviderAccounts{}
	for _, p := range service.Accounts() {
		got[p.Name] = p
	}
	if got["zhipu"].ProxyURL != "http://127.0.0.1:7897" {
		t.Errorf("zhipu proxy_url = %q, want the redacted URL", got["zhipu"].ProxyURL)
	}
	if got["codex"].ProxyURL != "" {
		t.Errorf("codex proxy_url = %q, want empty (inherits)", got["codex"].ProxyURL)
	}
}
