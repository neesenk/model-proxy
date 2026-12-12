package wirecap

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// disabled_file.go — the persisted form of the operator disabled-model
// override: disabled_models.json, kept in a SEPARATE file from
// quota_state.json (like model_caps.json above) so the override has its own
// lifecycle. The file is the restart/refresh survival mechanism for the Web
// Status→Models toggle: the runtime Manager keeps the live set in memory
// across hot reloads, the composition root seeds the Manager from this file
// at construction and rewrites it after every toggle — so a `models refresh`
// (which hot-reloads in the daemon, or re-adds models on a later pass)
// leaves the override effective for every pair that exists again. It lives
// in wirecap (not internal/runtime, whose Manager owns the live set) so
// offline consumers below the runtime layer — takeover, which must offer the
// same model list the proxy serves — can load it without importing the
// scheduling layer.
//
// Entries are (provider, model) pairs the toggle API validated against the
// config of their time; a pair absent from the current config stays on disk
// INERT and resurfaces when the pair returns. Deliberately NOT
// fingerprint-gated like the sticky/health restores: those are keyed by
// provider/route names that collide across configs, while a disable entry
// with no matching pair does nothing — and a whole-config fingerprint gate
// would wipe the operator's set on any provider edit.

// disabledModelsFileVersion is the current file format version.
const disabledModelsFileVersion = 1

// DisabledModelsPath derives the disabled_models.json path as a sibling of
// the quota state file (mirrors ModelCapsPath).
func DisabledModelsPath(quotaStatePath string) string {
	return filepath.Join(filepath.Dir(quotaStatePath), "disabled_models.json")
}

// DisabledModelsPathForHome derives the disabled_models.json path from a
// home directory (the canonical state dir is <home>/.model-proxy, the same
// root as quota_state.json — see NewProxy). Offline consumers that only hold
// a home seam (CLI takeover) use this form.
func DisabledModelsPathForHome(homeDir string) string {
	return DisabledModelsPath(filepath.Join(homeDir, ".model-proxy", "quota_state.json"))
}

type disabledModelsFile struct {
	Version  int                 `json:"version"`
	Disabled map[string][]string `json:"disabled"`
}

// LoadDisabledModelsFile reads the persisted override. A missing file is not
// an error (nil, nil — first boot); a malformed file IS an error so the
// caller can warn and start empty rather than trust corrupt data (the next
// successful toggle rewrites the file whole, self-healing it).
func LoadDisabledModelsFile(path string) (map[string][]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var f disabledModelsFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("disabled models file %s: %w", path, err)
	}
	if f.Version != disabledModelsFileVersion {
		// Format semantics changed across versions — treat the file as
		// absent (not corrupt), same policy as model_caps version bumps.
		return nil, nil
	}
	return f.Disabled, nil
}

// SaveDisabledModelsFile persists the override atomically. Models are sorted
// within each provider for stable files.
func SaveDisabledModelsFile(path string, disabled map[string][]string) error {
	sorted := make(map[string][]string, len(disabled))
	for provider, models := range disabled {
		ids := append([]string(nil), models...)
		sort.Strings(ids)
		sorted[provider] = ids
	}
	data, err := json.MarshalIndent(disabledModelsFile{Version: disabledModelsFileVersion, Disabled: sorted}, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, ".disabled_models-*.tmp", data, 0o644)
}
