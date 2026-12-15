package takeover

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"model-proxy/internal/observe/logx"
)

// legacyBackup is a takeover backup name a previous release wrote and this
// build no longer takes over: a protocol-variant name of a current client
// (pi-openai, opencode-responses, ...) or a client whose takeover was removed
// (gemini-cli, hermes, stepcode, workbuddy, zcode). They are restore-only, so
// an upgrade never strands a user's original client config behind a backup
// that `restore` cannot see — and a fresh takeover never backs up the
// still-proxied file as the "original" while the real one sits under a
// legacy name.
type legacyBackup struct {
	// Owner is the current client the backup belongs to ("" for a removed
	// client).
	Owner string
	// Name is the backup name: <Name>.bak, <Name>-mcp.bak in the backup dir.
	Name    string
	File    string
	MCPFile string
}

// legacyBackups lists every backup name the previous release could write,
// with the files it backed up (home-relative paths resolved now).
func legacyBackups() []legacyBackup {
	var out []legacyBackup
	add := func(owner, file, mcpFile string, names ...string) {
		for _, name := range names {
			out = append(out, legacyBackup{Owner: owner, Name: name, File: expandHome(file), MCPFile: mcpFile})
		}
	}
	pi := expandHome("~/.pi/agent/mcp.json")
	add("pi", "~/.pi/agent/models.json", pi, "pi-openai", "pi-responses")
	add("opencode", "~/.config/opencode/opencode.json", "", "opencode-openai", "opencode-responses")
	add("", "~/.gemini/.env", "", "gemini-cli")
	add("", "~/.hermes/config.yaml", "", "hermes", "hermes-openai", "hermes-responses")
	add("", "~/.stepcode/models.json", expandHome("~/.stepcode/config.toml"), "stepcode", "stepcode-openai", "stepcode-responses")
	add("", "~/.workbuddy/models.json", expandHome("~/.workbuddy/mcp.json"), "workbuddy")
	add("", "~/.zcode/v2/provider_config.json", expandHome("~/.zcode/cli/config.json"), "zcode", "zcode-openai", "zcode-responses")
	return out
}

// present reports whether this legacy backup has any marker in bakDir.
func (l legacyBackup) present(bakDir string) (bool, error) {
	names := []string{l.Name + ".bak"}
	if l.MCPFile != "" {
		names = append(names, l.Name+"-mcp.bak")
	}
	for _, name := range names {
		ok, err := fileExists(filepath.Join(bakDir, name))
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// presentLegacyFor returns the legacy backups of owner that exist in bakDir.
func presentLegacyFor(owner, bakDir string) ([]legacyBackup, error) {
	var out []legacyBackup
	for _, l := range legacyBackups() {
		if l.Owner != owner {
			continue
		}
		ok, err := l.present(bakDir)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, l)
		}
	}
	return out, nil
}

type legacyPart struct {
	file string
	name string
}

// verifyParts reads and integrity-checks every present backup file belonging
// to l without modifying any target or deleting any marker.
func (l legacyBackup) verifyParts(bakDir string) ([]legacyPart, error) {
	parts := []legacyPart{{l.File, l.Name}}
	if l.MCPFile != "" {
		parts = append(parts, legacyPart{l.MCPFile, l.Name + "-mcp"})
	}
	var todo []legacyPart
	for _, p := range parts {
		bak := filepath.Join(bakDir, p.name+".bak")
		data, err := os.ReadFile(bak)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("%s restore: %w", p.name, err)
		}
		if err := verifyBackupIntegrity(bak, data); err != nil {
			return nil, fmt.Errorf("%s restore: %w", p.name, err)
		}
		todo = append(todo, p)
	}
	return todo, nil
}

// applyParts restores already-verified backup parts (deleting takeover-created
// files when created:true is set in .meta).
func applyLegacyParts(todo []legacyPart, bakDir string) error {
	for _, p := range todo {
		bak := filepath.Join(bakDir, p.name+".bak")
		if legacyBackupCreated(bak) {
			if err := os.Remove(p.file); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("%s restore: could not remove takeover-created file: %w", p.name, err)
			}
			for _, marker := range []string{bak, bak + ".meta"} {
				if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
					logx.Warnf("takeover: restore %s: could not remove backup marker %s: %v", p.name, marker, err)
				}
			}
			continue
		}
		if err := Restore(p.file, bakDir, p.name); err != nil {
			return fmt.Errorf("%s restore: %w", p.name, err)
		}
	}
	return nil
}

// removeMarkers deletes any leftover backup and meta files for l after the
// client's own primary backup has already been restored (e.g. a split-mode
// takeover from the previous release wrote both pi.bak and pi-openai.bak).
func (l legacyBackup) removeMarkers(bakDir string) {
	names := []string{l.Name}
	if l.MCPFile != "" {
		names = append(names, l.Name+"-mcp")
	}
	for _, name := range names {
		bak := filepath.Join(bakDir, name+".bak")
		for _, marker := range []string{bak, bak + ".meta"} {
			if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
				logx.Warnf("takeover: restore %s: could not remove legacy backup marker %s: %v", name, marker, err)
			}
		}
	}
}

// legacyBackupCreated reads the previous release's created:true meta flag
// (MarkCreated: the takeover created the file, so restore deletes it).
func legacyBackupCreated(bak string) bool {
	mb, err := os.ReadFile(bak + ".meta")
	if err != nil {
		return false
	}
	var meta struct {
		Created bool `json:"created"`
	}
	return json.Unmarshal(mb, &meta) == nil && meta.Created
}

// lookupLegacy returns the legacy backup entries matching which: a legacy
// backup name (pi-openai, zcode) or a removed client's base name (zcode
// covers zcode, zcode-openai, zcode-responses).
func lookupLegacy(which string) []legacyBackup {
	var out []legacyBackup
	for _, l := range legacyBackups() {
		if l.Name == which || (l.Owner == "" && legacyBase(l.Name) == which) {
			out = append(out, l)
		}
	}
	return out
}

func legacyBase(name string) string {
	for _, suffix := range []string{"-openai", "-responses"} {
		if len(name) > len(suffix) && name[len(name)-len(suffix):] == suffix {
			return name[:len(name)-len(suffix)]
		}
	}
	return name
}

// restoreLegacyPresent pre-verifies every present entry of list before
// modifying any target file or deleting any backup marker, then restores all
// of them and returns the restored names (sorted).
func restoreLegacyPresent(list []legacyBackup, bakDir string) ([]string, error) {
	type verified struct {
		backup legacyBackup
		parts  []legacyPart
	}
	var ready []verified
	for _, l := range list {
		ok, err := l.present(bakDir)
		if err != nil {
			return nil, fmt.Errorf("%s restore: %w", l.Name, err)
		}
		if !ok {
			continue
		}
		parts, err := l.verifyParts(bakDir)
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			continue
		}
		ready = append(ready, verified{backup: l, parts: parts})
	}
	var restored []string
	for _, item := range ready {
		logx.Infof("restore %s: %s (legacy backup from an earlier version, from %s/)", item.backup.Name, item.backup.File, bakDir)
		if err := applyLegacyParts(item.parts, bakDir); err != nil {
			return restored, err
		}
		logx.Infof("  ✓ %s restored", item.backup.Name)
		restored = append(restored, item.backup.Name)
	}
	sort.Strings(restored)
	return restored, nil
}

// refuseOverLegacyBackup fails a fresh takeover of client while a backup the
// previous release wrote under a variant name still holds its original
// config: backing up now would save the still-proxied file as the original.
func refuseOverLegacyBackup(client, bakDir string) error {
	hasOwn, err := fileExists(filepath.Join(bakDir, client+".bak"))
	if err != nil || hasOwn {
		return err
	}
	legacy, err := presentLegacyFor(client, bakDir)
	if err != nil || len(legacy) == 0 {
		return err
	}
	return fmt.Errorf("%s: a takeover backup from an earlier version (%s.bak) still holds the original config — run `model-proxy restore %s` first", client, legacy[0].Name, client)
}
