package config

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// Preset is one provider catalog entry derived from DefaultConfigYAML.
type Preset struct {
	Name             string   `json:"name"`
	ProviderID       string   `json:"provider_id"`
	BaseURL          string   `json:"base_url"`
	AnthropicBaseURL string   `json:"anthropic_base_url,omitempty"`
	UsageURL         string   `json:"usage_url,omitempty"`
	Billing          string   `json:"billing,omitempty"`
	Priority         int      `json:"priority,omitempty"`
	Models           []string `json:"models"`
}

// excludedPresets are template entries that must not surface in the public catalog.
var excludedPresets = map[string]bool{"aqp": true}

// ListPresets derives the preset catalog from DefaultConfigYAML, sorted by name.
func ListPresets() ([]Preset, error) {
	tpl, err := loadPresetTemplate()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tpl.Providers))
	for name := range tpl.Providers {
		if !excludedPresets[name] && knownProviderIDs[tpl.Providers[name].Provider] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := make([]Preset, 0, len(names))
	for _, name := range names {
		p := tpl.Providers[name]
		models := append([]string(nil), p.Models...)
		sort.Strings(models)
		baseURL := p.OpenAIBaseURL
		if baseURL == "" {
			baseURL = p.DecisionsBaseURL
		}
		out = append(out, Preset{
			Name:             name,
			ProviderID:       p.Provider,
			BaseURL:          baseURL,
			AnthropicBaseURL: p.AnthropicBaseURL,
			UsageURL:         p.UsageURL,
			Billing:          p.Billing,
			Priority:         p.Priority,
			Models:           models,
		})
	}
	return out, nil
}

func loadPresetTemplate() (*Config, error) {
	tpl, err := LoadConfigFromBytes("config.yaml", []byte(DefaultConfigYAML))
	if err != nil {
		return nil, fmt.Errorf("built-in config template is invalid: %w", err)
	}
	return tpl, nil
}

// LookupPreset resolves one preset by name; ok=false when absent or unknown.
func LookupPreset(name string) (Provider, bool) {
	tpl, err := loadPresetTemplate()
	if err != nil {
		return Provider{}, false
	}
	p, ok := tpl.Providers[name]
	if !ok || !knownProviderIDs[p.Provider] {
		return Provider{}, false
	}
	return p, true
}

// MergePresetBlock copies the preset's template provider entry into provider.json.
func MergePresetBlock(cfgPath, storePath, presetName string) (bool, error) {
	var changed bool
	err := MutateProviders(cfgPath, storePath, func(providers map[string]Provider) error {
		if _, exists := providers[presetName]; exists {
			return nil
		}
		tpl, ok := LookupPreset(presetName)
		if !ok {
			return fmt.Errorf("unknown preset %q", presetName)
		}
		providers[presetName] = tpl
		changed = true
		return nil
	})
	return changed, err
}

// PreviewMergePresetBlock is the dry-run form of MergePresetBlock.
func PreviewMergePresetBlock(cfgPath, storePath, presetName string) (changed bool, merged *Config, err error) {
	data, rerr := os.ReadFile(cfgPath)
	if rerr != nil {
		return false, nil, rerr
	}
	effective, err := ResolveProviders(data, storePath)
	if err != nil {
		return false, nil, err
	}
	proposed := effective
	if _, exists := proposed[presetName]; !exists {
		tpl, ok := LookupPreset(presetName)
		if !ok {
			return false, nil, fmt.Errorf("unknown preset %q", presetName)
		}
		proposed = CloneProviders(effective)
		proposed[presetName] = tpl
		changed = true
	}
	cfg, verr := LoadConfigEffective(cfgPath, data, proposed)
	if verr != nil {
		return changed, nil, fmt.Errorf("merged config invalid: %w", verr)
	}
	return changed, cfg, nil
}

// AmbiguousPresetModels returns the preset's models also served by other
// providers without an explicit routes: entry.
func AmbiguousPresetModels(merged *Config, presetName string) []string {
	target, ok := merged.Providers[presetName]
	if !ok {
		return nil
	}
	others := map[string]bool{}
	for name, p := range merged.Providers {
		if name == presetName {
			continue
		}
		for _, m := range p.Models {
			others[m] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range target.Models {
		if others[m] && !seen[m] {
			seen[m] = true
			if _, routed := merged.Routes[m]; !routed {
				out = append(out, m)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PresetNames renders the sorted catalog ids (help/usage strings).
func PresetNames(catalog []Preset) string {
	out := make([]string, len(catalog))
	for i, p := range catalog {
		out[i] = p.Name
	}
	return strings.Join(out, "|")
}
