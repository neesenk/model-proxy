package takeover

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
)

// ErrNoFile signals that a takeover client's config file (or backup) is absent.
// Batch runs (`all`/`""`) skip it; single-client runs return an error.
var ErrNoFile = errors.New("takeover: client config file not present")

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// BackupScoped copies file verbatim into bakDir/<name>.bak with metadata in
// bakDir/<name>.bak.meta. Existing backups are preserved (idempotent).
func BackupScoped(file, bakDir, name string, scope RewriteScope) error {
	if _, err := os.Stat(file); err != nil {
		if os.IsNotExist(err) {
			return ErrNoFile
		}
		return fmt.Errorf("config file %s: %w", file, err)
	}
	if err := os.MkdirAll(bakDir, 0o700); err != nil {
		return fmt.Errorf("create backup dir %s: %w", bakDir, err)
	}
	bak := filepath.Join(bakDir, name+".bak")
	if _, err := os.Stat(bak); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("stat backup %s: %w", bak, err)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if err := atomicWriteFile(bak, data, 0o600); err != nil {
			return err
		}
		normalizedScope := normalizeScope(scope)
		meta := map[string]any{
			"backed_up_at": time.Now().Format(time.RFC3339),
			"sha256":       Sha256hex(data),
			"path":         file,
		}
		if normalizedScope != ScopeAll {
			meta["scope"] = string(normalizedScope)
		}
		mb, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			return err
		}
		if err := atomicWriteFile(bak+".meta", mb, 0o600); err != nil {
			return err
		}
	} else {
		if err := widenBackupScope(bak+".meta", scope); err != nil {
			return err
		}
	}
	return nil
}

func normalizeScope(s RewriteScope) RewriteScope {
	if s == "all" {
		return ScopeAll
	}
	return s
}

func mergeScope(stored, next RewriteScope) RewriteScope {
	stored = normalizeScope(stored)
	next = normalizeScope(next)
	if stored == ScopeAll || next == ScopeAll || stored != next {
		return ScopeAll
	}
	return stored
}

func widenBackupScope(metaPath string, newScope RewriteScope) error {
	mb, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var meta map[string]any
	if err := json.Unmarshal(mb, &meta); err != nil || meta == nil {
		return nil
	}
	storedRaw, _ := meta["scope"].(string)
	stored := normalizeScope(RewriteScope(storedRaw))
	merged := mergeScope(stored, newScope)
	if merged == stored && (merged != ScopeAll || storedRaw == "") {
		return nil
	}
	if merged == ScopeAll {
		delete(meta, "scope")
	} else {
		meta["scope"] = string(merged)
	}
	updated, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(metaPath, updated, 0o600)
}

func markMCPCreated(file, bakDir, name string, scope RewriteScope) error {
	if err := os.MkdirAll(bakDir, 0o700); err != nil {
		return fmt.Errorf("create backup dir %s: %w", bakDir, err)
	}
	bak := filepath.Join(bakDir, name+".bak")
	if _, err := os.Stat(bak); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat backup %s: %w", bak, err)
	}
	created := filepath.Join(bakDir, name+".created")
	if _, err := os.Stat(created); err == nil {
		mb, err := os.ReadFile(created)
		if err != nil {
			return err
		}
		var meta map[string]any
		if err := json.Unmarshal(mb, &meta); err != nil || meta == nil {
			return nil
		}
		storedRaw, _ := meta["scope"].(string)
		stored := normalizeScope(RewriteScope(storedRaw))
		merged := mergeScope(stored, scope)
		mergedStr := string(merged)
		if mergedStr == "" {
			mergedStr = "all"
		}
		if storedRaw == mergedStr {
			return nil
		}
		meta["scope"] = mergedStr
		updated, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			return err
		}
		return atomicWriteFile(created, updated, 0o600)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat created marker %s: %w", created, err)
	}
	scopeStr := string(normalizeScope(scope))
	if scopeStr == "" {
		scopeStr = "all"
	}
	meta := map[string]any{
		"path":       file,
		"created_at": time.Now().Format(time.RFC3339),
		"scope":      scopeStr,
	}
	mb, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(created, mb, 0o600)
}

// Backup copies file into bakDir/<name>.bak with ScopeAll.
func Backup(file, bakDir, name string) error {
	return BackupScoped(file, bakDir, name, ScopeAll)
}

// Restore copies bakDir/<name>.bak verbatim back to file after checking its
// recorded sha256 (when present in .bak.meta), then removes the backup markers.
func Restore(file, bakDir, name string) error {
	bak := filepath.Join(bakDir, name+".bak")
	data, err := os.ReadFile(bak)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNoFile
		}
		return fmt.Errorf("no backup for %s in %s: %w", name, bakDir, err)
	}
	if err := verifyBackupIntegrity(bak, data); err != nil {
		return err
	}
	if err := atomicWriteFile(file, data, preserveMode(file)); err != nil {
		return err
	}
	for _, marker := range []string{bak, bak + ".meta"} {
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			logx.Warnf("takeover: restore %s: could not remove backup marker %s: %v", name, marker, err)
		}
	}
	return nil
}

func preserveMode(path string) os.FileMode {
	if info, err := os.Stat(path); err == nil {
		return info.Mode().Perm()
	}
	return 0o600
}

func verifyBackupIntegrity(bak string, data []byte) error {
	mb, err := os.ReadFile(bak + ".meta")
	if err != nil {
		logx.Warnf("takeover: restore %s: no readable meta (%v) — restoring without integrity check", bak, err)
		return nil
	}
	var meta struct {
		Sha256 string `json:"sha256"`
	}
	if err := json.Unmarshal(mb, &meta); err != nil || meta.Sha256 == "" {
		logx.Warnf("takeover: restore %s: meta has no usable sha256 — restoring without integrity check", bak)
		return nil
	}
	if got := Sha256hex(data); got != meta.Sha256 {
		return fmt.Errorf("backup %s integrity check failed: sha256 mismatch (meta=%s content=%s) — refusing to restore a corrupted backup", bak, meta.Sha256, got)
	}
	return nil
}

func Sha256hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// BackupDir returns the backup directory next to configPath: <configDir>/.model-proxy.
func BackupDir(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), ".model-proxy")
}

// ---- takeover/restore orchestration ----

// ModelFacts carries the pruned route table and hydrated models.dev metadata.
type ModelFacts struct {
	Routes               map[string][]configdomain.RouteTarget
	Meta                 map[string]map[string]catalog.Model
	Sources              map[string]map[string]int
	Unreachable          []string
	Disabled             []string
	NotLoggedIn          []string
	DisabledStoreWarning string
	SourceDefault        int
	DefaultContext       int64
	DefaultOutput        int
}

// AppliedClient records one client rewritten by a takeover run.
type AppliedClient struct {
	Name string
}

// TakeoverReport is the structured outcome of RunTakeoverReportOpts.
type TakeoverReport struct {
	Applied  []AppliedClient
	Skipped  []string
	Warnings []string
}

// RestoreReport is the structured outcome of RunRestoreReport.
type RestoreReport struct {
	Restored []string
	Skipped  []string
	Warnings []string
}

// RewriteScope selects what a takeover writes: models, MCP, or both.
type RewriteScope string

const (
	ScopeAll   RewriteScope = ""
	ScopeModel RewriteScope = "model"
	ScopeMCP   RewriteScope = "mcp"
)

func (s RewriteScope) Valid() bool {
	switch s {
	case ScopeAll, "all", ScopeModel, ScopeMCP:
		return true
	}
	return false
}

// TakeoverOptions carries scope and optional subset selections (nil = all).
type TakeoverOptions struct {
	Scope  RewriteScope
	MCP    []string
	Models []string
}

func (o TakeoverOptions) validated() (TakeoverOptions, error) {
	if !o.Scope.Valid() {
		return o, fmt.Errorf("unknown takeover scope %q (want model|mcp|all)", o.Scope)
	}
	o.Scope = normalizeScope(o.Scope)
	if o.Scope != ScopeMCP && o.Models != nil && len(o.Models) == 0 {
		return o, fmt.Errorf("no models selected for model takeover")
	}
	if len(o.MCP) > 0 {
		seen := map[string]bool{}
		for _, n := range o.MCP {
			if n == "" || seen[n] {
				return o, fmt.Errorf("invalid MCP selection entry %q", n)
			}
			seen[n] = true
		}
	}
	if len(o.Models) > 0 {
		seen := map[string]bool{}
		for _, n := range o.Models {
			if n == "" || seen[n] {
				return o, fmt.Errorf("invalid model selection entry %q", n)
			}
			seen[n] = true
		}
	}
	return o, nil
}

// RunTakeover executes a full-scope takeover for which (""/"all" or client name).
func RunTakeover(cfg *configdomain.Config, which, bakDir string, facts ModelFacts) error {
	return RunTakeoverOpts(cfg, which, bakDir, facts, TakeoverOptions{})
}

// RunTakeoverOpts executes a takeover with options.
func RunTakeoverOpts(cfg *configdomain.Config, which, bakDir string, facts ModelFacts, opts TakeoverOptions) error {
	_, err := RunTakeoverReportOpts(cfg, which, bakDir, facts, opts)
	return err
}

// RunTakeoverReport executes a takeover with scope and returns a structured report.
func RunTakeoverReport(cfg *configdomain.Config, which, bakDir string, facts ModelFacts, scope RewriteScope) (TakeoverReport, error) {
	return RunTakeoverReportOpts(cfg, which, bakDir, facts, TakeoverOptions{Scope: scope})
}

// RunTakeoverReportOpts executes a takeover and returns applied/skipped/warnings.
func RunTakeoverReportOpts(cfg *configdomain.Config, which, bakDir string, facts ModelFacts, opts TakeoverOptions) (TakeoverReport, error) {
	var report TakeoverReport
	opts, err := opts.validated()
	if err != nil {
		return report, err
	}
	clients, err := ListClients(which)
	if err != nil {
		return report, err
	}
	if facts.DisabledStoreWarning != "" {
		report.Warnings = append(report.Warnings, facts.DisabledStoreWarning)
	}
	report.Warnings = append(report.Warnings, MetadataWarnings(clients, cfg, facts)...)
	EmitTakeoverWarnings(clients, cfg, facts)
	if len(facts.Unreachable) > 0 {
		logx.Infof("  ~ excluded (no chat-protocol route): %s", strings.Join(facts.Unreachable, ", "))
	}
	if len(facts.Disabled) > 0 {
		logx.Infof("  ~ excluded (operator disabled): %s", strings.Join(facts.Disabled, ", "))
	}
	if len(facts.NotLoggedIn) > 0 {
		logx.Infof("  ~ excluded (provider not logged in): %s", strings.Join(facts.NotLoggedIn, ", "))
	}

	batch := which == "" || which == "all"
	for _, c := range clients {
		logx.Infof("takeover %s: %s (backup -> %s/)", c.Name, c.File, bakDir)
		// Check target file existence first (preserving batch-skip semantics),
		// then pre-render all managed outputs BEFORE creating any backup or
		// -mcp.created marker so a parse/render failure leaves zero stray state.
		if opts.Scope != ScopeMCP || c.MCPFile == "" {
			if _, err := os.Stat(c.File); err != nil {
				if os.IsNotExist(err) {
					if batch {
						logx.Infof("  ~ %s skipped (config not present: %s)", c.Name, c.File)
						report.Skipped = append(report.Skipped, c.Name)
						continue
					}
					return report, fmt.Errorf("%s backup: %w", c.Name, ErrNoFile)
				}
				return report, fmt.Errorf("%s backup: %w", c.Name, err)
			}
		} else {
			if _, err := os.Stat(c.File); err != nil {
				if os.IsNotExist(err) {
					if batch {
						logx.Infof("  ~ %s skipped (config not present: %s)", c.Name, c.File)
						report.Skipped = append(report.Skipped, c.Name)
						continue
					}
					if _, mcpErr := os.Stat(c.MCPFile); mcpErr != nil {
						if os.IsNotExist(mcpErr) {
							return report, fmt.Errorf("%s backup: %w", c.Name, ErrNoFile)
						}
						return report, fmt.Errorf("%s mcp stat: %w", c.Name, mcpErr)
					}
				} else {
					return report, fmt.Errorf("%s config file %s: %w", c.Name, c.File, err)
				}
			}
		}
		if err := refuseOverLegacyBackup(c.Name, bakDir); err != nil {
			return report, err
		}
		plan, err := c.planRewriteOpts(cfg, facts.Meta, facts.Routes, opts)
		if err != nil {
			return report, fmt.Errorf("%s rewrite: %w", c.Name, err)
		}
		if opts.Scope != ScopeMCP || c.MCPFile == "" {
			if err := BackupScoped(c.File, bakDir, c.Name, opts.Scope); err != nil {
				return report, fmt.Errorf("%s backup: %w", c.Name, err)
			}
		}
		if c.MCPFile != "" && opts.Scope != ScopeModel {
			mcpBak := filepath.Join(bakDir, c.Name+"-mcp.bak")
			mcpCreated := filepath.Join(bakDir, c.Name+"-mcp.created")
			hasMCPBak, err := fileExists(mcpBak)
			if err != nil {
				return report, fmt.Errorf("%s mcp backup stat: %w", c.Name, err)
			}
			hasMCPCreated, err := fileExists(mcpCreated)
			if err != nil {
				return report, fmt.Errorf("%s mcp created stat: %w", c.Name, err)
			}
			if hasMCPCreated && !hasMCPBak {
				if err := markMCPCreated(c.MCPFile, bakDir, c.Name+"-mcp", opts.Scope); err != nil {
					return report, fmt.Errorf("%s mcp marker: %w", c.Name, err)
				}
			} else if err := BackupScoped(c.MCPFile, bakDir, c.Name+"-mcp", opts.Scope); err != nil {
				if !errors.Is(err, ErrNoFile) {
					return report, fmt.Errorf("%s mcp backup: %w", c.Name, err)
				}
				if err := markMCPCreated(c.MCPFile, bakDir, c.Name+"-mcp", opts.Scope); err != nil {
					return report, fmt.Errorf("%s mcp marker: %w", c.Name, err)
				}
			}
		}
		if err := plan.apply(); err != nil {
			return report, fmt.Errorf("%s rewrite: %w", c.Name, err)
		}
		logx.Infof("  ✓ %s done", c.Name)
		report.Applied = append(report.Applied, AppliedClient{Name: c.Name})
	}
	return report, nil
}

// MetadataWarnings returns one warning per default-sourced model when any
// metadata-writing client is in the takeover set.
func MetadataWarnings(clients []*Client, cfg *configdomain.Config, facts ModelFacts) []string {
	if !WritesMetadata(clients) || facts.SourceDefault < 0 {
		return nil
	}
	var out []string
	for _, m := range ExposedModels(cfg, facts.Meta, facts.Routes) {
		if facts.Sources[m.Provider] != nil && facts.Sources[m.Provider][m.RealModel] == facts.SourceDefault {
			out = append(out, fmt.Sprintf("model %s at %s: no models.dev metadata — wrote defaults (ctx=%d out=%d text-only)",
				m.RealModel, m.Provider, facts.DefaultContext, facts.DefaultOutput))
		}
	}
	return out
}

// EmitTakeoverWarnings prints the run's warnings to stderr.
func EmitTakeoverWarnings(clients []*Client, cfg *configdomain.Config, facts ModelFacts) {
	if facts.DisabledStoreWarning != "" {
		fmt.Fprintln(os.Stderr, "warning: "+facts.DisabledStoreWarning)
	}
	for _, w := range MetadataWarnings(clients, cfg, facts) {
		fmt.Fprintln(os.Stderr, "warning: "+w)
	}
}

// RunRestore restores client configs from their takeover backups.
func RunRestore(which, bakDir string) error {
	_, err := RunRestoreReport(which, bakDir)
	return err
}

// RunRestoreReport restores client configs and returns a structured report.
func RunRestoreReport(which, bakDir string) (RestoreReport, error) {
	var report RestoreReport
	batch := which == "" || which == "all"
	if !batch {
		// A backup name the previous release wrote (a protocol variant such
		// as pi-openai, or a removed client such as zcode) stays restorable.
		if legacy := lookupLegacy(which); len(legacy) > 0 {
			restored, err := restoreLegacyPresent(legacy, bakDir)
			report.Restored = append(report.Restored, restored...)
			if err != nil {
				return report, err
			}
			if len(restored) == 0 {
				return report, fmt.Errorf("%s restore: %w", which, ErrNoFile)
			}
			return report, nil
		}
	}
	clients, err := ListClients(which)
	if err != nil {
		return report, err
	}
	if batch {
		// Removed clients' backups: restore whatever the earlier version
		// left behind (silently nothing when there is none).
		var removed []legacyBackup
		for _, l := range legacyBackups() {
			if l.Owner == "" {
				removed = append(removed, l)
			}
		}
		restored, err := restoreLegacyPresent(removed, bakDir)
		report.Restored = append(report.Restored, restored...)
		if err != nil {
			return report, err
		}
	}
	for _, c := range clients {
		logx.Infof("restore %s: %s (from %s/)", c.Name, c.File, bakDir)
		mainBak := filepath.Join(bakDir, c.Name+".bak")
		hasMain, err := fileExists(mainBak)
		if err != nil {
			return report, fmt.Errorf("%s restore: %w", c.Name, err)
		}
		var hasMCPBak, hasMCPCreated bool
		mcpCreated := filepath.Join(bakDir, c.Name+"-mcp.created")
		if c.MCPFile != "" {
			hasMCPBak, err = fileExists(filepath.Join(bakDir, c.Name+"-mcp.bak"))
			if err != nil {
				return report, fmt.Errorf("%s mcp restore: %w", c.Name, err)
			}
			hasMCPCreated, err = fileExists(mcpCreated)
			if err != nil {
				return report, fmt.Errorf("%s mcp restore: %w", c.Name, err)
			}
		}
		if !hasMain && !hasMCPBak && !hasMCPCreated {
			// The previous release named this client's backup after the
			// protocol variant it applied (pi-openai, opencode-responses).
			legacy, err := presentLegacyFor(c.Name, bakDir)
			if err != nil {
				return report, fmt.Errorf("%s restore: %w", c.Name, err)
			}
			if len(legacy) > 0 {
				restored, err := restoreLegacyPresent(legacy, bakDir)
				report.Restored = append(report.Restored, restored...)
				if err != nil {
					return report, err
				}
				continue
			}
			if batch {
				logx.Infof("  ~ %s skipped (no backup in %s/)", c.Name, bakDir)
				report.Skipped = append(report.Skipped, c.Name)
				continue
			}
			return report, fmt.Errorf("%s restore: %w", c.Name, ErrNoFile)
		}
		// Pre-verify ALL backup files before modifying any target or deleting
		// any backup marker so a corrupted MCP backup never leaves main restored
		// with its backup deleted (half-restored state).
		if hasMain {
			mainBak := filepath.Join(bakDir, c.Name+".bak")
			data, rerr := os.ReadFile(mainBak)
			if rerr != nil {
				return report, fmt.Errorf("%s restore: %w", c.Name, rerr)
			}
			if err := verifyBackupIntegrity(mainBak, data); err != nil {
				return report, fmt.Errorf("%s restore: %w", c.Name, err)
			}
		}
		if c.MCPFile != "" && hasMCPBak {
			mcpBak := filepath.Join(bakDir, c.Name+"-mcp.bak")
			data, rerr := os.ReadFile(mcpBak)
			if rerr != nil {
				return report, fmt.Errorf("%s mcp restore: %w", c.Name, rerr)
			}
			if err := verifyBackupIntegrity(mcpBak, data); err != nil {
				return report, fmt.Errorf("%s mcp restore: %w", c.Name, err)
			}
		}
		// Also check for legacy protocol-variant backups belonging to this
		// client (the previous release's `--mode split` wrote pi.bak alongside
		// pi-openai.bak / pi-responses.bak): pre-verify any part that only
		// exists under a legacy name, and clean up all sibling legacy markers
		// once restore succeeds so drift and future takeovers stay clean.
		siblingLegacy, err := presentLegacyFor(c.Name, bakDir)
		if err != nil {
			return report, fmt.Errorf("%s restore: %w", c.Name, err)
		}
		var fallbackLegacyParts []legacyPart
		needMainFallback := !hasMain
		needMCPFallback := c.MCPFile != "" && !hasMCPBak && !hasMCPCreated
		if needMainFallback || needMCPFallback {
			for _, l := range siblingLegacy {
				parts, verr := l.verifyParts(bakDir)
				if verr != nil {
					return report, verr
				}
				for _, p := range parts {
					if p.name == l.Name && needMainFallback {
						fallbackLegacyParts = append(fallbackLegacyParts, p)
						needMainFallback = false
					} else if p.name == l.Name+"-mcp" && needMCPFallback {
						fallbackLegacyParts = append(fallbackLegacyParts, p)
						needMCPFallback = false
					}
				}
			}
		}
		if hasMain {
			if err := Restore(c.File, bakDir, c.Name); err != nil {
				return report, fmt.Errorf("%s restore: %w", c.Name, err)
			}
		}
		if c.MCPFile != "" {
			if hasMCPBak {
				if err := Restore(c.MCPFile, bakDir, c.Name+"-mcp"); err != nil {
					return report, fmt.Errorf("%s mcp restore: %w", c.Name, err)
				}
			} else if hasMCPCreated {
				if err := os.Remove(c.MCPFile); err != nil && !os.IsNotExist(err) {
					return report, fmt.Errorf("%s mcp remove created file: %w", c.Name, err)
				}
				if err := os.Remove(mcpCreated); err != nil && !os.IsNotExist(err) {
					logx.Warnf("takeover: restore %s: could not remove created marker %s: %v", c.Name, mcpCreated, err)
				}
			}
		}
		if len(fallbackLegacyParts) > 0 {
			if err := applyLegacyParts(fallbackLegacyParts, bakDir); err != nil {
				return report, err
			}
		}
		for _, l := range siblingLegacy {
			l.removeMarkers(bakDir)
		}
		if c.CatalogFile != "" {
			if err := os.Remove(c.CatalogFile); err != nil && !os.IsNotExist(err) {
				logx.Warnf("takeover: restore %s: could not remove model catalog %s: %v", c.Name, c.CatalogFile, err)
			}
		}
		logx.Infof("  ✓ %s restored", c.Name)
		report.Restored = append(report.Restored, c.Name)
	}
	return report, nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// ReadJSONConfig reads a JSON object file (returns an empty map if absent).
func ReadJSONConfig(file string) (map[string]any, error) {
	data, err := readOptionalFile(file)
	if err != nil {
		return nil, err
	}
	return decodeJSONMap(data)
}

// WriteJSONConfig encodes v as indented JSON and writes it atomically.
func WriteJSONConfig(file string, v map[string]any) error {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicEnsuringDir(file, out)
}
