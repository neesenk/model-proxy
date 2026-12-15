package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression: with the providerstore absorb/strip gone, inline config.yaml
// providers: merged OVER provider.json on every load while MutateProviders
// edited the store alone — so `provider rm`, models refresh and Web edits
// reported success but the yaml copy won on reload. A mutation now runs on the
// resolved set, saves it to the store and strips the yaml section.
func TestMutateProvidersAbsorbsAndStripsYAMLProviders(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	storePath := filepath.Join(dir, "provider.json")
	yamlDoc := "listen: 127.0.0.1:9999 # keep me\n" +
		"providers:\n" +
		"  alpha:\n    provider_id: static\n    openai_base_url: https://a.example.invalid/v1\n    models: [m-a]\n" +
		"  beta:\n    provider_id: static\n    openai_base_url: https://b.example.invalid/v1\n    models: [m-b]\n"
	if err := os.WriteFile(configPath, []byte(yamlDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveProviderStore(storePath, map[string]Provider{
		"beta": {Provider: "static", OpenAIBaseURL: "https://b.example.invalid/v1", Models: []string{"m-b"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := MutateProviders(configPath, storePath, func(p map[string]Provider) error {
		if _, ok := p["alpha"]; !ok {
			t.Fatalf("mutation did not see the yaml-only provider: %v", p)
		}
		delete(p, "beta")
		return nil
	}); err != nil {
		t.Fatalf("MutateProviders: %v", err)
	}
	cfg, err := LoadEffectiveConfigFrom(configPath, storePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Providers["beta"]; ok {
		t.Fatalf("deleted provider beta came back from the yaml copy: %v", cfg.Providers)
	}
	if _, ok := cfg.Providers["alpha"]; !ok {
		t.Fatalf("yaml-only provider alpha lost instead of absorbed: %v", cfg.Providers)
	}
	data, _ := os.ReadFile(configPath)
	if strings.Contains(string(data), "providers:") || !strings.Contains(string(data), "keep me") {
		t.Fatalf("config.yaml after absorb = %q, want providers: stripped and other content kept", data)
	}
}

// ResolveProviders is the single resolution rule: the store, with inline
// yaml providers merged over it (yaml wins on collision).
func TestResolveProvidersMergesYAMLOverStore(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "provider.json")
	if err := SaveProviderStore(storePath, map[string]Provider{
		"a": {Provider: "static", OpenAIBaseURL: "https://store.example.invalid/v1"},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveProviders([]byte("providers:\n  a:\n    provider_id: static\n    openai_base_url: https://yaml.example.invalid/v1\n"), storePath)
	if err != nil {
		t.Fatal(err)
	}
	if got["a"].OpenAIBaseURL != "https://yaml.example.invalid/v1" {
		t.Fatalf("resolved = %+v, want the yaml entry to win", got["a"])
	}
}

func TestStripProvidersYAMLKeepsOtherSectionsAndComments(t *testing.T) {
	in := "listen: x   # aligned comment\n" +
		"# about providers\n" +
		"providers:\n" +
		"  a:\n    provider_id: static\n" +
		"# - commented-out entry\n" +
		"  b:\n    provider_id: static\n" +
		"\n" +
		"# routes heading\n" +
		"routes: {}\n"
	out, changed, err := StripProvidersYAML([]byte(in))
	if err != nil || !changed {
		t.Fatalf("StripProvidersYAML changed=%v err=%v", changed, err)
	}
	want := "listen: x   # aligned comment\n# about providers\n\n# routes heading\nroutes: {}\n"
	if string(out) != want {
		t.Fatalf("stripped =\n%q\nwant\n%q", out, want)
	}
	if _, changed, _ := StripProvidersYAML([]byte("listen: x\n")); changed {
		t.Fatal("a document without providers: reported changed")
	}
	// Flow style falls back to the node round-trip and still strips.
	out, changed, err = StripProvidersYAML([]byte("listen: x\nproviders: {}\n"))
	if err != nil || !changed || strings.Contains(string(out), "providers") {
		t.Fatalf("flow strip = %q changed=%v err=%v", out, changed, err)
	}
}
