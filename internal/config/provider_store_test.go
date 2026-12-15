package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func validProvider() Provider {
	return Provider{
		Provider:      "static",
		OpenAIBaseURL: "https://api.example.com/v1",
		Models:        []string{"m1", "m2"},
	}
}

func TestSaveLoadRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	acme := validProvider()
	acme.Alias = map[string]string{"m1": "m1-exposed"}
	acme.CatalogAlias = map[string]string{"m1": "m1-catalog"}
	acme.Capabilities = map[string][]string{"m1": {"image", "tools"}}
	acme.PeakHours = PeakConfig{{Window: "09:00-18:00", Multiplier: 1.5}}
	acme.Headers = map[string]string{"x-trace": "literal"}
	acme.UsageURL = "https://api.example.com/usage"
	acme.Billing = "pay-as-you-go"
	acme.Priority = 3
	acme.ProxyURL = "off"
	in := map[string]Provider{"acme": acme}
	if err := SaveProviderStore(path, in); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := LoadProviderStore(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("roundtrip mismatch:\ngot  %#v\nwant %#v", got, in)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("provider.json mode = %v, want 0600", perm)
	}
}

func TestLoadMissingFileIsEmpty(t *testing.T) {
	got, err := LoadProviderStore(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if len(got) != 0 || got == nil {
		t.Fatalf("Load missing = %#v, want empty non-nil map", got)
	}
}

func TestLoadMalformedIsErrorNotReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProviderStore(path); err == nil {
		t.Fatal("Load malformed succeeded — the authority store must never be silently discarded")
	}
}

func TestLoadFutureVersionIsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	if err := os.WriteFile(path, []byte(`{"version":99,"providers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadProviderStore(path)
	if err == nil || !strings.Contains(err.Error(), "newer than this build supports") {
		t.Fatalf("Load future version err = %v, want version error", err)
	}
}

func TestLoadHandwrittenWithoutVersionAccepted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	if err := os.WriteFile(path, []byte(`{"providers":{"acme":{"provider_id":"static","openai_base_url":"https://api.example.com/v1"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadProviderStore(path)
	if err != nil {
		t.Fatalf("Load versionless: %v", err)
	}
	if p, ok := got["acme"]; !ok || p.Provider != "static" || p.OpenAIBaseURL != "https://api.example.com/v1" {
		t.Fatalf("versionless load = %#v", got)
	}
}

func TestSaveRejectsInvalidProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	bad := validProvider()
	bad.Provider = "not-a-provider-id"
	if err := SaveProviderStore(path, map[string]Provider{"acme": bad}); err == nil {
		t.Fatal("Save accepted unknown provider_id")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected Save must not touch the store file (stat err = %v)", err)
	}
	missingBase := Provider{Provider: "static"}
	if err := SaveProviderStore(path, map[string]Provider{"acme": missingBase}); err == nil {
		t.Fatal("Save accepted provider without any base URL")
	}
}

func TestSaveKeepsBackupOfPreviousStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	first := map[string]Provider{"acme": validProvider()}
	if err := SaveProviderStore(path, first); err != nil {
		t.Fatal(err)
	}
	second := map[string]Provider{"beta": validProvider()}
	if err := SaveProviderStore(path, second); err != nil {
		t.Fatal(err)
	}
	bak, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	var doc providerStoreDoc
	if err := json.Unmarshal(bak, &doc); err != nil {
		t.Fatalf("backup not json: %v", err)
	}
	if _, ok := doc.Providers["acme"]; !ok {
		t.Fatalf("backup = %#v, want previous store content", doc.Providers)
	}
}

func TestSaveNilProvidersWritesEmptyDoc(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.json")
	if err := SaveProviderStore(path, nil); err != nil {
		t.Fatalf("SaveProviderStore(nil): %v", err)
	}
	got, err := LoadProviderStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("nil save roundtrip = %#v, want empty", got)
	}
}

// Regression: removed security-sensitive guard: config blocks must fail loudly
// instead of silently turning into a no-op under non-strict yaml.Unmarshal.
func TestRemovedGuardBlockRejected(t *testing.T) {
	yamlData := `
providers:
  a:
    provider_id: static
    openai_base_url: https://example.com/v1
    models: [m1]
guard:
  secrets: block
  known_secrets: true
  audit: true
`
	if _, err := LoadConfigFromBytes("test.yaml", []byte(yamlData)); err == nil {
		t.Fatal("config with removed guard: block loaded with err=nil instead of failing loudly")
	}
}

// F20 [P1]: LoadEffectiveConfigFrom overwrites cfg.Providers with an empty
// non-nil map from a missing provider.json, silently discarding providers:
// declared in config.yaml without erroring on yaml providers: or merging them.
func TestRepro_LoadEffectiveConfigSilentlyDropsYAMLProviders(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	storePath := filepath.Join(dir, "provider.json") // absent

	// Seed store with an unrelated provider "store-only", while config.yaml
	// declares provider "yaml-only".
	if err := SaveProviderStore(storePath, map[string]Provider{
		"store-only": {Provider: "static", OpenAIBaseURL: "https://store.example/v1", Models: []string{"s1"}},
	}); err != nil {
		t.Fatalf("SaveProviderStore: %v", err)
	}
	yamlData := `
providers:
  yaml-only:
    provider_id: static
    openai_base_url: https://yaml.example/v1
    models: [y1]
`
	if err := os.WriteFile(cfgPath, []byte(yamlData), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := LoadEffectiveConfigFrom(cfgPath, storePath)
	// Either yaml providers: should be absorbed/merged OR fail-closed with a
	// clear migration error — silently succeeding while dropping yaml-only is a bug.
	if err == nil {
		if _, ok := cfg.Providers["yaml-only"]; !ok {
			t.Fatalf("BUG REPRODUCED: LoadEffectiveConfigFrom succeeded (err=nil) while silently discarding providers.yaml-only from config.yaml; loaded=%v",
				keysOf(cfg.Providers))
		}
	}
}

func keysOf(m map[string]Provider) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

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
	if strings.Contains(string(out), "providers:") || !strings.Contains(string(out), "# aligned comment") || !strings.Contains(string(out), "# routes heading") || !strings.Contains(string(out), "routes: {}") {
		t.Fatalf("stripped =\n%q\nwant providers: removed and other sections/comments kept", out)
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
