package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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

// LoadEffectiveConfigFrom loads config.yaml with its providers read from storePath.
// If config.yaml also declares inline providers: entries, they are merged over
// the store set (YAML overrides store on name collision) so standalone
// --config files carrying providers: are never silently discarded.
func LoadEffectiveConfigFrom(configPath, storePath string) (*Config, error) {
	providers, err := LoadProviderStore(storePath)
	if err != nil {
		return nil, err
	}
	data, rerr := os.ReadFile(configPath)
	if rerr != nil {
		return nil, fmt.Errorf("read config %s: %w", configPath, rerr)
	}
	parsed, perr := parseConfigBytes(data)
	if perr != nil {
		return nil, perr
	}
	if len(parsed.Providers) > 0 {
		merged := make(map[string]Provider, len(providers)+len(parsed.Providers))
		for k, v := range providers {
			merged[k] = v
		}
		for k, v := range parsed.Providers {
			merged[k] = v
		}
		providers = merged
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
func MutateProvidersContextUnderLock(ctx context.Context, configPath, storePath string, fn func(providers map[string]Provider) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	effective, err := LoadProviderStore(storePath)
	if err != nil {
		return err
	}
	baseline := CloneProviders(effective)
	if err := fn(effective); err != nil {
		return err
	}
	if reflect.DeepEqual(baseline, effective) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, rerr := os.ReadFile(configPath)
	if rerr != nil {
		return fmt.Errorf("read config %s: %w", configPath, rerr)
	}
	if _, verr := LoadConfigEffective(configPath, data, effective); verr != nil {
		return fmt.Errorf("refusing invalid provider change: %w", verr)
	}
	return SaveProviderStore(storePath, effective)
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
