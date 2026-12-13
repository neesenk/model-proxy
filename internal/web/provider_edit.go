package web

// provider_edit.go — provider mutations against the provider.json store
// (internal/providerstore), the single provider authority. The structured
// config editor's provider kind and the model-refresh write-back route here;
// routes and every non-provider config section keep their yaml.Node path in
// config_edit.go.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"

	"gopkg.in/yaml.v3"

	configdomain "model-proxy/internal/config"
)

// mutateProvidersAndReload runs the provider-store mutation, hot-reload and
// any rollback under one shared config-lock span. A reload that failed to
// apply rolls the store back before another writer can commit; an
// applied-with-warning reload keeps the new store and returns the warning.
func (s *AdminService) mutateProvidersAndReload(ctx context.Context, fn func(providers map[string]configdomain.Provider) error) error {
	return s.mutateYAMLAndProvidersAndReload(ctx, nil, fn)
}

// mutateYAMLAndProvidersAndReload is mutateProvidersAndReload with an
// optional config.yaml pre-step under the SAME lock span. The store
// mutation validates the effective config against config.yaml on disk, so a
// change that must land in both files (DeleteProvider pruning route targets)
// writes the yaml first: yamlFn edits the parsed root and reports whether it
// changed anything. Every failure after that write — store validation, store
// save, or a reload that did not apply — restores the original yaml bytes
// (and the store, as before), so the two files never commit half a change.
func (s *AdminService) mutateYAMLAndProvidersAndReload(ctx context.Context, yamlFn func(root *yaml.Node) (bool, error), fn func(providers map[string]configdomain.Provider) error) error {
	configFile := s.currentConfigFile()
	if configFile == "" {
		return fmt.Errorf("config file path is unavailable; cannot mutate providers")
	}
	storePath := configdomain.ProviderStorePathUnder(s.homeDir())
	return configdomain.WithConfigLockContext(ctx, configFile, func() error {
		restoreYAML := func() error { return nil }
		if yamlFn != nil {
			original, changed, err := rewriteConfigYAML(configFile, yamlFn)
			if err != nil {
				return err
			}
			if changed {
				restoreYAML = func() error { return configdomain.AtomicWrite(configFile, original) }
			}
		}
		var previous map[string]configdomain.Provider
		err := configdomain.MutateProvidersContextUnderLock(ctx, configFile, storePath, func(providers map[string]configdomain.Provider) error {
			previous = configdomain.CloneProviders(providers)
			return fn(providers)
		})
		if err != nil {
			if restoreErr := restoreYAML(); restoreErr != nil {
				return fmt.Errorf("%w (config.yaml rollback failed: %v)", err, restoreErr)
			}
			return err
		}
		if err := s.ports.Reload(configFile); err != nil {
			var applied *ReloadAppliedWarning
			if errors.As(err, &applied) {
				return err
			}
			if previous != nil {
				if rollbackErr := configdomain.SaveProviderStore(storePath, previous); rollbackErr != nil {
					return fmt.Errorf("%w (provider store rollback failed: %v)", err, rollbackErr)
				}
			}
			if restoreErr := restoreYAML(); restoreErr != nil {
				return fmt.Errorf("%w (config.yaml rollback failed: %v)", err, restoreErr)
			}
			return err
		}
		return nil
	})
}

// rewriteConfigYAML applies fn to config.yaml's parsed root (comments and key
// order preserved, same encoder settings as editConfigNode) and writes the
// result back with a timestamped backup when fn reports a change. It returns
// the ORIGINAL bytes for the caller's rollback. The caller holds the config
// lock.
func rewriteConfigYAML(configFile string, fn func(root *yaml.Node) (bool, error)) ([]byte, bool, error) {
	original, err := os.ReadFile(configFile)
	if err != nil {
		return nil, false, fmt.Errorf("read config %s: %w", configFile, err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(original, &root); err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", configFile, err)
	}
	if configdomain.MapNode(&root) == nil {
		return nil, false, fmt.Errorf("config is not a YAML mapping")
	}
	changed, err := fn(&root)
	if err != nil || !changed {
		return original, false, err
	}
	var buffer bytes.Buffer
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(&root); err != nil {
		return nil, false, err
	}
	if err := encoder.Close(); err != nil {
		return nil, false, err
	}
	configdomain.BackupConfig(configFile, configdomain.BackupPath(configFile))
	if err := configdomain.AtomicWrite(configFile, buffer.Bytes()); err != nil {
		return nil, false, err
	}
	return original, true, nil
}

// editProvider applies the structured editor's provider payload to the store:
// the same field whitelist the yaml path exposed (provider_id, base URLs,
// usage_url, proxy_url, priority, billing, models, alias, catalog_alias).
// Creating a provider
// starts from an empty entry — the effective-config validation inside the
// mutation rejects one without a base URL or provider_id. Deleting is NOT an
// edit: it lives in DeleteProvider alone (DELETE /api/providers/<name>), which
// prunes the routes targeting the provider and refuses while it has accounts.
func (s *AdminService) editProvider(name string, data map[string]any) error {
	if data["delete"] == true {
		// Refused before the config lock: a removal from here would skip the
		// route pruning and the zero-account guard, and an ignored delete would
		// answer "reloaded" for a provider that is still there.
		return NewHTTPError(http.StatusBadRequest,
			"delete is not a provider edit — remove the provider with DELETE /api/providers/"+name)
	}
	return s.mutateProvidersAndReload(context.Background(), func(providers map[string]configdomain.Provider) error {
		entry, ok := providers[name]
		if !ok {
			// New provider: provider_id is an implementation detail the forms
			// no longer ask for — a hand-filled entry is a generic
			// OpenAI-compatible endpoint (static); vendor protocols come from
			// a preset template (AddProvider) or this same default.
			entry = configdomain.Provider{Provider: "static"}
		}
		for _, key := range []string{"provider_id", "openai_base_url", "anthropic_base_url", "usage_url", "billing"} {
			if value, present := data[key]; present {
				// null clears the key — the documented "null = delete" rule;
				// fmt.Sprint(nil) would write "<nil>" into the store, which the
				// whole-config validation then rejects as a URL.
				text := ""
				if value != nil {
					text = fmt.Sprint(value)
				}
				applyProviderScalar(&entry, key, text)
			}
		}
		// proxy_url: a proxy URL or "off" sets it, null clears it so the provider
		// inherits the global chain again. Its syntax is checked with the whole
		// effective config by configdomain.SaveProviderStore, like every other field; a
		// value that is not a string is refused here — a failed type assertion
		// would read as "clear" and answer 200.
		if value, present := data["proxy_url"]; present {
			switch v := value.(type) {
			case nil:
				entry.ProxyURL = ""
			case string:
				entry.ProxyURL = v
			default:
				return fmt.Errorf("proxy_url must be a string: a proxy URL, \"off\", or null to inherit")
			}
		}
		if value, present := data["priority"]; present {
			priority, ok := providerPriority(value)
			if !ok || priority < 0 {
				return fmt.Errorf("priority must be a non-negative integer")
			}
			entry.Priority = priority
		}
		if models, present := data["models"]; present {
			parsed, ok := stringSlice(models)
			if !ok {
				return NewHTTPError(http.StatusBadRequest, "models must be a list of strings")
			}
			entry.Models = parsed
		}
		// alias: full-map replace (upstream real model id → exposed name); an
		// empty map clears the override. Keys must be in the models list and
		// exposed names must stay unique per provider — enforced fail-closed by
		// ValidateProviders inside configdomain.SaveProviderStore.
		if alias, present := data["alias"]; present {
			parsed, ok := stringMap(alias)
			if !ok {
				return NewHTTPError(http.StatusBadRequest, "alias must be an object of string values")
			}
			entry.Alias = parsed
		}
		// catalog_alias: full-map replace; an empty map clears the override.
		if catalogAlias, present := data["catalog_alias"]; present {
			parsed, ok := stringMap(catalogAlias)
			if !ok {
				return NewHTTPError(http.StatusBadRequest, "catalog_alias must be an object of string values")
			}
			entry.CatalogAlias = parsed
		}
		providers[name] = entry
		return nil
	})
}

// providerPriority reads a JSON-decoded priority (numbers arrive as
// float64) or an integer string; ok is false for anything else.
func providerPriority(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		if v == math.Trunc(v) && v >= -float64(math.MaxInt32) && v <= float64(math.MaxInt32) {
			return int(v), true
		}
	case int:
		return v, true
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n, true
		}
	}
	return 0, false
}

// applyProviderScalar maps a whitelist key to its Provider field.
func applyProviderScalar(entry *configdomain.Provider, key, value string) {
	switch key {
	case "provider_id":
		entry.Provider = value
	case "openai_base_url":
		entry.OpenAIBaseURL = value
	case "anthropic_base_url":
		entry.AnthropicBaseURL = value
	case "usage_url":
		entry.UsageURL = value
	case "billing":
		entry.Billing = value
	}
}

// stringSlice coerces a JSON-decoded list ([]any of strings) or nil to []string.
// ok is false for non-list types or lists containing non-string elements.
func stringSlice(value any) ([]string, bool) {
	if value == nil {
		return nil, true
	}
	list, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// stringMap coerces a JSON-decoded object of strings or nil to map[string]string.
// An explicit null or empty object clears the override (nil, true); any other
// non-map type or non-string value reports ok=false.
func stringMap(value any) (map[string]string, bool) {
	if value == nil {
		return nil, true
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	if len(object) == 0 {
		return nil, true
	}
	out := make(map[string]string, len(object))
	for k, v := range object {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		out[k] = s
	}
	return out, true
}
