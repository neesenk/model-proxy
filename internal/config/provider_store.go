package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"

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

// removedProviderIDs are provider_id values a previous release shipped and
// this one no longer implements (tombstones). A stored provider with one of
// them is IGNORED with a loud warning instead of failing the whole config —
// otherwise `serve`, reload and every config-loading CLI command (including
// the `provider rm` that would fix it) refuse to start after an upgrade. The
// next provider mutation drops the entry from provider.json.
var removedProviderIDs = map[string]bool{
	"mimo": true,
}

// dropRemovedProviders returns providers without the entries whose
// provider_id is a removed tombstone, and those entries' names → ids.
func dropRemovedProviders(providers map[string]Provider) (map[string]Provider, map[string]string) {
	var removed map[string]string
	for name, p := range providers {
		if removedProviderIDs[p.Provider] {
			if removed == nil {
				removed = map[string]string{}
			}
			removed[name] = p.Provider
		}
	}
	if len(removed) == 0 {
		return providers, nil
	}
	kept := make(map[string]Provider, len(providers)-len(removed))
	for name, p := range providers {
		if _, gone := removed[name]; !gone {
			kept[name] = p
		}
	}
	return kept, removed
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
//
// Entries whose provider_id was removed from this build are left out (see
// removedProviderIDs); ResolveProvidersReport names them.
func ResolveProviders(configData []byte, storePath string) (map[string]Provider, error) {
	providers, _, err := ResolveProvidersReport(configData, storePath)
	return providers, err
}

// ResolveProvidersReport is ResolveProviders that also reports the ignored
// removed-provider_id entries (name → provider_id).
func ResolveProvidersReport(configData []byte, storePath string) (map[string]Provider, map[string]string, error) {
	providers, err := LoadProviderStore(storePath)
	if err != nil {
		return nil, nil, err
	}
	yamlProviders, err := yamlProvidersOf(configData)
	if err != nil {
		return nil, nil, err
	}
	kept, removed := dropRemovedProviders(mergeProvidersOver(providers, yamlProviders))
	return kept, removed, nil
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
	providers, removed, err := ResolveProvidersReport(data, storePath)
	if err != nil {
		return nil, err
	}
	cfg, err := LoadConfigEffective(configPath, data, providers)
	if err != nil {
		return nil, err
	}
	cfg.IgnoredProviders = removed
	return cfg, nil
}

// IgnoredProviderWarnings renders one line per provider ignored because its
// provider_id was removed from this build (empty when none).
func (c *Config) IgnoredProviderWarnings() []string {
	if c == nil || len(c.IgnoredProviders) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.IgnoredProviders))
	for name := range c.IgnoredProviders {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, fmt.Sprintf("provider %q uses provider_id %q, which this version no longer supports — it is ignored; remove it with `model-proxy provider rm %s` (the next provider change also drops it from provider.json)", name, c.IgnoredProviders[name], name))
	}
	return out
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
	// The baseline keeps removed-provider_id entries and effective does not:
	// any mutation (even a no-op fn) while one is stored is a real change that
	// drops the tombstoned entry from provider.json.
	resolved := mergeProvidersOver(store, yamlProviders)
	baseline := CloneProviders(resolved)
	kept, _ := dropRemovedProviders(resolved)
	effective := CloneProviders(kept)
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

// StripProvidersYAML returns data without its top-level providers: key.
// changed is false — and data is returned as-is — when there is nothing to
// strip. A block-style section is cut as text so every other line (and every
// comment, including the ones a yaml.Node round-trip would re-attach or drop)
// survives byte-for-byte; any other shape falls back to a yaml.Node
// round-trip.
func StripProvidersYAML(data []byte) (out []byte, changed bool, err error) {
	if cut, ok := cutTopLevelBlock(data, "providers"); ok {
		var probe struct {
			Providers *yaml.Node `yaml:"providers"`
		}
		if yaml.Unmarshal(cut, &probe) == nil && probe.Providers == nil {
			return cut, true, nil
		}
	}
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

// cutTopLevelBlock removes a block-style top-level `key:` line and the
// indented/blank lines under it (up to the next column-0 line). ok is false
// when there is no such single block line.
func cutTopLevelBlock(data []byte, key string) ([]byte, bool) {
	lines := bytes.SplitAfter(data, []byte("\n"))
	start := -1
	for i, line := range lines {
		trimmed := bytes.TrimRight(line, "\r\n")
		rest, isKey := bytes.CutPrefix(trimmed, []byte(key+":"))
		if !isKey {
			continue
		}
		rest = bytes.TrimSpace(rest)
		if len(rest) != 0 && rest[0] != '#' {
			return nil, false // flow / inline value: not a block
		}
		if start >= 0 {
			return nil, false // duplicate key: let the parser decide
		}
		start = i
	}
	if start < 0 {
		return nil, false
	}
	// The block runs while lines are blank or indented. A column-0 comment
	// stays inside the block only when the next content line is still
	// indented (a commented-out entry between two providers); otherwise it
	// heads the next section and is kept.
	indented := func(line []byte) bool { return line[0] == ' ' || line[0] == '\t' }
	blank := func(line []byte) bool { return len(bytes.TrimSpace(line)) == 0 }
	end := start + 1
	for end < len(lines) {
		line := lines[end]
		if blank(line) || indented(line) {
			end++
			continue
		}
		if line[0] != '#' {
			break
		}
		next := end + 1
		for next < len(lines) && (blank(lines[next]) || lines[next][0] == '#') {
			next++
		}
		if next < len(lines) && indented(lines[next]) {
			end = next
			continue
		}
		break
	}
	// Trailing blank lines separate the next section: give them back.
	for end > start+1 && blank(lines[end-1]) {
		end--
	}
	out := make([]byte, 0, len(data))
	for _, line := range lines[:start] {
		out = append(out, line...)
	}
	for _, line := range lines[end:] {
		out = append(out, line...)
	}
	return out, true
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
