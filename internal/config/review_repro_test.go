package config

import (
	"os"
	"path/filepath"
	"testing"
)

// F19 [P1]: 96d705c1 removed all removed-feature tombstones from parseConfigBytes
// (and added none for guard: / route_policy:) while still using non-strict
// yaml.Unmarshal. Legacy configs relying on guard.secrets: block or budgets:
// load with err == nil and silently lose protection.
func TestRepro_RemovedGuardAndBudgetsSilentlyIgnored(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "guard block silently ignored",
			yaml: `
providers:
  a:
    provider_id: static
    openai_base_url: https://example.com/v1
    models: [m1]
guard:
  secrets: block
  known_secrets: true
  audit: true
`,
		},
		{
			name: "budgets tombstone silently ignored (violates pitfalls #31)",
			yaml: `
providers:
  a:
    provider_id: static
    openai_base_url: https://example.com/v1
    models: [m1]
budgets:
  daily: 10
`,
		},
		{
			name: "route_policy silently ignored",
			yaml: `
providers:
  a:
    provider_id: static
    openai_base_url: https://example.com/v1
    models: [m1]
route_policy:
  default: balanced
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadConfigFromBytes("test.yaml", []byte(tc.yaml)); err == nil {
				t.Fatalf("BUG REPRODUCED: config with removed block (%s) loaded with err=nil instead of failing loudly", tc.name)
			}
		})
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
