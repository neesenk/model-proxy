package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeSampleConfig(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadEffectiveConfigValidatesEffectiveSet: a route referencing a
// provider in provider.json validates cleanly with a provider-less yaml.
func TestLoadEffectiveConfigValidatesEffectiveSet(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSampleConfig(t, dir, `listen: 127.0.0.1:15721
routes:
  glm-5.2:
    - provider: zhipu
      model: glm-5.2
`)
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := SaveProviderStore(filepath.Join(home, ".model-proxy", "provider.json"), map[string]Provider{
		"zhipu": {Provider: "zhipu", OpenAIBaseURL: "https://z.example.com/v1", Models: []string{"glm-5.2"}},
	}); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadEffectiveConfig(cfgPath)
	if err != nil {
		t.Fatalf("effective load must accept a store-only provider: %v", err)
	}
	if _, ok := cfg.Providers["zhipu"]; !ok {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

// TestMutateAppliesEditAndValidates: an edit persists to provider.json after
// whole-effective-config validation.
func TestMutateAppliesEditAndValidates(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSampleConfig(t, dir, "listen: 127.0.0.1:15721\n")
	storePath := filepath.Join(dir, "provider.json")
	if err := SaveProviderStore(storePath, map[string]Provider{
		"zhipu": {Provider: "zhipu", OpenAIBaseURL: "https://z.example.com/v4", Models: []string{"glm-5.2"}},
	}); err != nil {
		t.Fatal(err)
	}

	err := MutateProviders(cfgPath, storePath, func(providers map[string]Provider) error {
		p := providers["zhipu"]
		p.Models = []string{"glm-5.2", "glm-x"}
		providers["zhipu"] = p
		return nil
	})
	if err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	store, err := LoadProviderStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(store["zhipu"].Models, []string{"glm-5.2", "glm-x"}) {
		t.Fatalf("store models = %v", store["zhipu"].Models)
	}
}

// TestMutateNoopSkipsWrite: a fn that changes nothing leaves the store untouched.
func TestMutateNoopSkipsWrite(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSampleConfig(t, dir, "listen: 127.0.0.1:15721\n")
	storePath := filepath.Join(dir, "provider.json")
	if err := SaveProviderStore(storePath, map[string]Provider{"acme": validProvider()}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(storePath)

	err := MutateProviders(cfgPath, storePath, func(providers map[string]Provider) error {
		if _, ok := providers["acme"]; !ok {
			t.Error("fn must see the store's entries")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	after, _ := os.ReadFile(storePath)
	if string(before) != string(after) {
		t.Fatal("no-op mutation rewrote the store")
	}
	if _, err := os.Stat(storePath + ".bak"); !os.IsNotExist(err) {
		t.Fatal("no-op mutation churned a backup")
	}
}

// TestMutateRejectsCrossConfigBreakage: deleting a provider a route still
// references is refused and nothing is written.
func TestMutateRejectsCrossConfigBreakage(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSampleConfig(t, dir, `listen: 127.0.0.1:15721
routes:
  glm-5.2:
    - provider: zhipu
      model: glm-5.2
`)
	storePath := filepath.Join(dir, "provider.json")
	if err := SaveProviderStore(storePath, map[string]Provider{
		"zhipu": {Provider: "zhipu", OpenAIBaseURL: "https://z.example.com/v4", Models: []string{"glm-5.2"}},
		"spare": {Provider: "static", OpenAIBaseURL: "https://s.example.com/v1"},
	}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(storePath)

	err := MutateProviders(cfgPath, storePath, func(providers map[string]Provider) error {
		delete(providers, "zhipu")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "not defined under providers:") {
		t.Fatalf("err = %v, want a route-references-missing-provider validation error", err)
	}
	if after, _ := os.ReadFile(storePath); string(after) != string(before) {
		t.Fatal("rejected mutation modified the store")
	}
}

// TestMutateCancellationBoundary: a cancelled context aborts before fn runs.
func TestMutateCancellationBoundary(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSampleConfig(t, dir, "listen: 127.0.0.1:15721\n")
	storePath := filepath.Join(dir, "provider.json")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := MutateProvidersContext(ctx, cfgPath, storePath, func(providers map[string]Provider) error {
		t.Fatal("fn must not run under a cancelled context")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// TestMutateSaveFailureSurfaces: a store path whose parent cannot be created
// fails the mutation without touching the yaml.
func TestMutateSaveFailureSurfaces(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := writeSampleConfig(t, cfgDir, "listen: 127.0.0.1:15721\n")
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(blocker, "nested", "provider.json")
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	mutateErr := MutateProviders(cfgPath, storePath, func(providers map[string]Provider) error {
		providers["extra"] = validProvider()
		return nil
	})
	if mutateErr == nil {
		t.Fatal("unwritable store path must fail the mutation")
	}
	if after, rerr := os.ReadFile(cfgPath); rerr != nil || string(after) != string(before) {
		t.Fatalf("failed mutation must not touch the yaml (err=%v)", rerr)
	}
}

// TestCloneIsDeep: mutating the clone must not leak into the original (the
// mutation rollback path depends on this).
func TestCloneIsDeep(t *testing.T) {
	original := map[string]Provider{
		"acme": {
			Provider: "static", OpenAIBaseURL: "https://x/v1",
			Models:       []string{"m1"},
			Headers:      map[string]string{"X-Test": "1"},
			Alias:        map[string]string{"m1": "e1"},
			CatalogAlias: map[string]string{"m1": "c1"},
			Capabilities: map[string][]string{"m1": {"image"}},
			PeakHours:    PeakConfig{{Window: "14:00-18:00", Multiplier: 2}},
		},
	}
	cloned := CloneProviders(original)
	cloned["acme"].Models[0] = "mutated"
	cloned["acme"].Headers["X-Test"] = "2"
	cloned["acme"].Alias["m1"] = "mutated"
	cloned["acme"].CatalogAlias["m1"] = "mutated"
	cloned["acme"].Capabilities["m1"][0] = "mutated"
	cloned["acme"].PeakHours[0].Multiplier = 9
	if original["acme"].Models[0] != "m1" || original["acme"].Headers["X-Test"] != "1" ||
		original["acme"].Alias["m1"] != "e1" || original["acme"].CatalogAlias["m1"] != "c1" ||
		original["acme"].Capabilities["m1"][0] != "image" || original["acme"].PeakHours[0].Multiplier != 2 {
		t.Fatalf("Clone is shallow: original = %+v", original["acme"])
	}
}
