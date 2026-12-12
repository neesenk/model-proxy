package wirecap

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// model_caps.json is the persisted form of the model-level capability store,
// kept in a SEPARATE file from quota_state.json (unlike the provider-level
// wire_caps) so model-capability state has its own lifecycle. Path is derived
// from the quota state path so tests isolated via NewProxyWithStatePath get an
// isolated caps file for free.

// ModelCapsFileVersion is the current file format version. Bump history:
// 2 — probe legs attach a function-tool declaration (agent-grade
// callability); v1 verdicts measured bare pings and must be re-probed.
// 3 — model-rejection phrases gained "model not supported" / "not supported
// by this endpoint" (shopee's retcode 40403 wording); v2 verdicts that
// misread such 400s as shape-dispute yes must be re-probed.
// 4 — the bare "not supported for" substring was narrowed to the gateway
// wording regex ("not supported for <model> in <path>"); v3 nos produced by
// the over-broad substring (e.g. plan-tier rejections) must be re-probed.
const ModelCapsFileVersion = 4

// ModelCapsPath derives the model_caps.json path as a sibling of the quota
// state file (mirrors ResponsesStatePath).
func ModelCapsPath(quotaStatePath string) string {
	return filepath.Join(filepath.Dir(quotaStatePath), "model_caps.json")
}

type modelCapsFile struct {
	Version   int                          `json:"version"`
	Providers map[string]ProviderModelCaps `json:"providers"`
}

// LoadModelCapsFile reads the persisted model capabilities. A missing file is
// not an error (nil, nil — first boot); a malformed file IS an error so the
// caller can warn and start empty rather than trust corrupt data.
func LoadModelCapsFile(path string) (map[string]ProviderModelCaps, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var f modelCapsFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("model caps file %s: %w", path, err)
	}
	if f.Version != ModelCapsFileVersion {
		// Verdict semantics changed across versions — treat the file as
		// absent (not corrupt) so everything re-probes under the new rules.
		return nil, nil
	}
	return f.Providers, nil
}

// SaveModelCapsFile persists the model capabilities atomically.
func SaveModelCapsFile(path string, providers map[string]ProviderModelCaps) error {
	data, err := json.Marshal(modelCapsFile{Version: ModelCapsFileVersion, Providers: providers})
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, ".model_caps-*.tmp", data, 0o644)
}

// WriteFileAtomic persists data to path via a unique sibling temp file +
// optional chmod + fsync + rename + best-effort parent-dir fsync. Shared by
// model_caps.json, disabled_models.json, and quota_state.json.
func WriteFileAtomic(path, tmpPattern string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return cleanup(err)
	}
	if mode != 0 {
		if err := tmp.Chmod(mode); err != nil {
			return cleanup(err)
		}
	}
	if err := tmp.Sync(); err != nil {
		return cleanup(err)
	}
	if err := tmp.Close(); err != nil {
		return cleanup(err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	syncParentDir(dir)
	return nil
}

// syncParentDir fsyncs a directory after an atomic rename inside it, so the
// directory entry itself is durable — without it a crash+reboot can
// acknowledge the file's data fsync yet lose the rename. Callers pass the
// directory that holds the renamed file (filepath.Dir(path)); that directory
// is the one opened and synced. Shared by the atomic state-file writers
// (model caps, disabled models, the quota_state.json key migration) —
// best-effort: directory fsync is not meaningful on every platform (Windows
// rejects Sync on a directory handle), and the rename has already landed
// either way, so errors are ignored.
func syncParentDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = d.Sync()
}
