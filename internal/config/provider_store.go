package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"gopkg.in/yaml.v3"
)

// knownProviderIDs is the closed set of built-in provider_id values shared by
// ValidateProviders and the preset catalog.
var knownProviderIDs = map[string]bool{
	"aqp": true, "codex": true, "zhipu": true, "deepseek": true,
	"volcengine": true, "kimi-code": true, "static": true, "qwen-plan": true,
	"step-plan": true, "typesafe": true, "openrouter": true,
	"opencode-go": true,
}

const providerStoreVersion = 1

type providerStoreDoc struct {
	Version   int                 `json:"version"`
	Providers map[string]Provider `json:"providers"`
}

// ProviderStorePathUnder returns the provider.json location under an explicit home.
func ProviderStorePathUnder(home string) string {
	return filepath.Join(home, ".model-proxy", "provider.json")
}

// ProviderStorePath returns the provider.json location under the user's home dir.
func ProviderStorePath() string {
	h, _ := os.UserHomeDir()
	return ProviderStorePathUnder(h)
}

// LoadProviderStore reads provider.json. A missing file yields an empty map;
// a present-but-malformed or newer-version file is an error.
func LoadProviderStore(path string) (map[string]Provider, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]Provider{}, nil
		}
		return nil, fmt.Errorf("read provider store %s: %w", path, err)
	}
	var doc providerStoreDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse provider store %s: %w", path, err)
	}
	if doc.Version > providerStoreVersion {
		return nil, fmt.Errorf("provider store %s: version %d is newer than this build supports (%d) — upgrade model-proxy", path, doc.Version, providerStoreVersion)
	}
	if doc.Providers == nil {
		doc.Providers = map[string]Provider{}
	}
	return doc.Providers, nil
}

// SaveProviderStore validates the full provider set and atomically replaces
// provider.json (writing a single .bak backup first). Callers must hold the
// config.yaml flock.
func SaveProviderStore(path string, providers map[string]Provider) error {
	if err := ValidateProviders(providers); err != nil {
		return fmt.Errorf("refusing to write invalid provider store: %w", err)
	}
	if providers == nil {
		providers = map[string]Provider{}
	}
	data, err := json.MarshalIndent(providerStoreDoc{Version: providerStoreVersion, Providers: providers}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode provider store: %w", err)
	}
	if previous, rerr := os.ReadFile(path); rerr == nil {
		_ = os.WriteFile(path+".bak", previous, 0o600)
	}
	return AtomicWriteMode(path, data, 0o600)
}

// LoadEffectiveConfig loads config.yaml with its providers read from
// ~/.model-proxy/provider.json.
func LoadEffectiveConfig(configPath string) (*Config, error) {
	return LoadEffectiveConfigFrom(configPath, ProviderStorePath())
}

// ResolveProviders is the one rule for which provider set a config document
// runs with: provider.json, with any inline `providers:` entries of configData
// merged over it (YAML wins on a name collision). Every read, validate and
// mutate path resolves through here so a yaml copy can never silently mask a
// store edit on one path and not another.
func ResolveProviders(configData []byte, storePath string) (map[string]Provider, error) {
	providers, err := LoadProviderStore(storePath)
	if err != nil {
		return nil, err
	}
	yamlProviders, err := yamlProvidersOf(configData)
	if err != nil {
		return nil, err
	}
	return mergeProvidersOver(providers, yamlProviders), nil
}

// yamlProvidersOf extracts only the top-level providers: block of a config
// document (nil when absent).
func yamlProvidersOf(data []byte) (map[string]Provider, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	parsed, err := parseConfigBytes(data)
	if err != nil {
		return nil, err
	}
	return parsed.Providers, nil
}

func mergeProvidersOver(base, overs map[string]Provider) map[string]Provider {
	if len(overs) == 0 {
		return base
	}
	merged := make(map[string]Provider, len(base)+len(overs))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range overs {
		merged[k] = v
	}
	return merged
}

// LoadEffectiveConfigFrom loads config.yaml with its providers resolved by
// ResolveProviders (store, with inline yaml providers: merged over it) so
// standalone --config files carrying providers: are never silently discarded.
func LoadEffectiveConfigFrom(configPath, storePath string) (*Config, error) {
	data, rerr := os.ReadFile(configPath)
	if rerr != nil {
		return nil, fmt.Errorf("read config %s: %w", configPath, rerr)
	}
	providers, err := ResolveProviders(data, storePath)
	if err != nil {
		return nil, err
	}
	return LoadConfigEffective(configPath, data, providers)
}

// MutateProviders runs a locked read-modify-write cycle over provider.json.
func MutateProviders(configPath, storePath string, fn func(providers map[string]Provider) error) error {
	return MutateProvidersContext(context.Background(), configPath, storePath, fn)
}

// MutateProvidersContext is MutateProviders with a cancellation boundary up to commit.
func MutateProvidersContext(ctx context.Context, configPath, storePath string, fn func(providers map[string]Provider) error) error {
	return WithConfigLockContext(ctx, configPath, func() error {
		return MutateProvidersContextUnderLock(ctx, configPath, storePath, fn)
	})
}

// MutateProvidersContextUnderLock is MutateProvidersContext for callers that
// already hold the config.yaml flock.
//
// fn sees the RESOLVED provider set (ResolveProviders: yaml entries over the
// store), the result is validated as a whole config and saved to the store,
// and any config.yaml providers: section is then stripped — absorb-and-strip,
// so provider.json becomes the single authority and a stale yaml copy cannot
// mask the edit on the next reload (provider rm/set, models refresh, Web
// edits). A no-op fn writes nothing.
func MutateProvidersContextUnderLock(ctx context.Context, configPath, storePath string, fn func(providers map[string]Provider) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, rerr := os.ReadFile(configPath)
	if rerr != nil {
		return fmt.Errorf("read config %s: %w", configPath, rerr)
	}
	yamlProviders, err := yamlProvidersOf(data)
	if err != nil {
		return err
	}
	store, err := LoadProviderStore(storePath)
	if err != nil {
		return err
	}
	resolved := mergeProvidersOver(store, yamlProviders)
	baseline := CloneProviders(resolved)
	effective := CloneProviders(resolved)
	if err := fn(effective); err != nil {
		return err
	}
	if reflect.DeepEqual(baseline, effective) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, verr := LoadConfigEffective(configPath, data, effective); verr != nil {
		return fmt.Errorf("refusing invalid provider change: %w", verr)
	}
	if err := SaveProviderStore(storePath, effective); err != nil {
		return err
	}
	if len(yamlProviders) > 0 {
		if err := StripYAMLProviders(configPath); err != nil {
			return fmt.Errorf("provider store updated, but stripping providers: from %s failed (the yaml copy still wins on reload): %w", configPath, err)
		}
	}
	return nil
}

// StripYAMLProviders removes the top-level providers: key from a config file
// via a yaml.Node round-trip so every other section keeps its comments. The
// removal is lossy for that section's own comments, so a timestamped backup
// (BackupPath) lands first. An absent file, an empty or non-mapping document,
// or one without providers: is a no-op; the file mode is preserved.
func StripYAMLProviders(configPath string) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read config %s: %w", configPath, err)
	}
	stripped, changed, err := StripProvidersYAML(data)
	if err != nil {
		return fmt.Errorf("strip providers from %s: %w", configPath, err)
	}
	if !changed {
		return nil
	}
	BackupConfig(configPath, BackupPath(configPath))
	mode := os.FileMode(0o644)
	if st, serr := os.Stat(configPath); serr == nil {
		mode = st.Mode().Perm()
	}
	return AtomicWriteMode(configPath, stripped, mode)
}

// StripProvidersYAML returns data without its top-level providers: key via a
// yaml.Node round-trip so other sections keep their comments. changed is false
// — and data is returned as-is — when there is nothing to strip.
func StripProvidersYAML(data []byte) (out []byte, changed bool, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, false, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return data, false, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return data, false, nil
	}
	found := -1
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Kind == yaml.ScalarNode && root.Content[i].Value == "providers" {
			found = i
			break
		}
	}
	if found < 0 {
		return data, false, nil
	}
	root.Content = append(root.Content[:found:found], root.Content[found+2:]...)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, false, err
	}
	if err := enc.Close(); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

// CloneProviders deep-copies a provider map.
func CloneProviders(providers map[string]Provider) map[string]Provider {
	out := make(map[string]Provider, len(providers))
	for name, p := range providers {
		if p.Models != nil {
			p.Models = append([]string(nil), p.Models...)
		}
		if p.Headers != nil {
			p.Headers = copyStringMap(p.Headers)
		}
		if p.Alias != nil {
			p.Alias = copyStringMap(p.Alias)
		}
		if p.CatalogAlias != nil {
			p.CatalogAlias = copyStringMap(p.CatalogAlias)
		}
		if p.Capabilities != nil {
			caps := p.Capabilities
			p.Capabilities = make(map[string][]string, len(caps))
			for m, list := range caps {
				p.Capabilities[m] = append([]string(nil), list...)
			}
		}
		if p.PeakHours != nil {
			p.PeakHours = append(PeakConfig(nil), p.PeakHours...)
		}
		out[name] = p
	}
	return out
}

func copyStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
