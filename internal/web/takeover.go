package web

import (
	"fmt"
	"net/http"
	"sort"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/routing"
	"model-proxy/internal/takeover"
)

// takeover.go — the Web admin surface for client takeover: projection of the
// built-in takeover clients, dry-run preview, takeover execution, and restore.

func (s *AdminService) takeoverDirs() (homeDir, bakDir string) {
	return s.homeDir(), takeover.BackupDir(s.currentConfigFile())
}

// TakeoverSurface projects every built-in takeover client with its install /
// takeover / drift state for GET /api/takeover.
func (s *AdminService) TakeoverSurface() (TakeoverSurface, error) {
	cfg := s.ports.Config()
	if cfg == nil {
		return TakeoverSurface{}, NewHTTPError(http.StatusServiceUnavailable, "no config generation")
	}
	homeDir, bakDir := s.takeoverDirs()
	surface := TakeoverSurface{
		Clients:   []TakeoverClient{},
		BackupDir: bakDir,
		Models:    []string{},
		MCP:       []string{},
	}
	chatRoutes, _ := routing.ChatReachableRoutes(cfg, routing.RouteTable(cfg))
	chatRoutes, _ = takeover.PruneDisabledRoutes(chatRoutes, s.disabledModelOverrides())
	chatRoutes, _ = takeover.PruneUnauthenticatedRoutes(chatRoutes, s.authenticatedProviders(cfg, homeDir))
	for exposed := range chatRoutes {
		surface.Models = append(surface.Models, exposed)
	}
	sort.Strings(surface.Models)
	surface.MCP = takeover.MCPSurfaceNames(cfg)

	clients := takeover.Clients()
	drift := takeover.CheckDrift(cfg, bakDir)
	driftByName := make(map[string]takeover.ClientDrift, len(drift))
	for _, d := range drift {
		driftByName[d.Client] = d
	}
	for _, c := range clients {
		d := driftByName[c.Name]
		entry := TakeoverClient{
			Name:        c.Name,
			Protocol:    c.Protocol,
			Format:      c.Format,
			Description: c.Description,
			File:        c.File,
			Installed:   takeover.ClientInstalled(c),
			TakenOver:   d.Taken,
			DriftOK:     !d.Taken || d.OK,
			HasMCP:      c.HasMCP(),
		}
		if d.Taken && !d.OK {
			entry.Current = d.Current
			entry.Expected = d.Expected
		}
		surface.Clients = append(surface.Clients, entry)
	}
	return surface, nil
}

// RunTakeover executes a takeover run (POST /api/takeover).
func (s *AdminService) RunTakeover(req TakeoverRunRequest) (TakeoverRunResult, error) {
	result := TakeoverRunResult{
		Status:   "ok",
		Applied:  []TakeoverApplied{},
		Skipped:  []string{},
		Warnings: []string{},
	}
	cfg := s.ports.Config()
	if cfg == nil {
		return result, NewHTTPError(http.StatusServiceUnavailable, "no config generation")
	}
	resolvedScope, err := resolveTakeoverScope(req.Scope)
	if err != nil {
		return result, err
	}
	homeDir, bakDir := s.takeoverDirs()
	facts := takeover.ModelFactsForAuthed(cfg, homeDir, s.disabledModelOverrides(), s.authenticatedProviders(cfg, homeDir))
	report, err := takeover.RunTakeoverReportOpts(
		cfg, req.Client, bakDir, facts,
		takeover.TakeoverOptions{Scope: resolvedScope, MCP: req.MCP, Models: req.Models},
	)
	if err != nil {
		return result, err
	}
	for _, a := range report.Applied {
		result.Applied = append(result.Applied, TakeoverApplied{Name: a.Name})
	}
	result.Skipped = append(result.Skipped, report.Skipped...)
	result.Warnings = append(result.Warnings, report.Warnings...)
	return result, nil
}

// PreviewTakeover dry-renders what RunTakeover would write (POST /api/takeover/preview).
func (s *AdminService) PreviewTakeover(req TakeoverRunRequest, managedOnly bool) (TakeoverPreview, error) {
	preview := TakeoverPreview{
		Client: req.Client,
		Writes: []TakeoverPreviewWrite{},
	}
	cfg := s.ports.Config()
	if cfg == nil {
		return preview, NewHTTPError(http.StatusServiceUnavailable, "no config generation")
	}
	resolvedScope, err := resolveTakeoverScope(req.Scope)
	if err != nil {
		return preview, err
	}
	homeDir, _ := s.takeoverDirs()
	facts := takeover.ModelFactsForAuthed(cfg, homeDir, s.disabledModelOverrides(), s.authenticatedProviders(cfg, homeDir))
	writes, err := takeover.PreviewWritesOpts(cfg, req.Client,
		takeover.TakeoverOptions{Scope: resolvedScope, MCP: req.MCP, Models: req.Models},
		facts, managedOnly)
	if err != nil {
		return preview, NewHTTPError(http.StatusBadRequest, err.Error())
	}
	for _, w := range writes {
		preview.Writes = append(preview.Writes, TakeoverPreviewWrite{
			Client:  w.Client,
			Format:  w.Format,
			Notes:   w.Notes,
			File:    w.File,
			Exists:  w.Exists,
			Content: w.Content,
		})
	}
	return preview, nil
}

func (s *AdminService) authenticatedProviders(cfg *configdomain.Config, homeDir string) map[string]bool {
	if s.ports.TakeoverAuthenticatedProviders != nil {
		return s.ports.TakeoverAuthenticatedProviders()
	}
	return takeover.AuthenticatedProviders(cfg, homeDir)
}

func (s *AdminService) disabledModelOverrides() map[string][]string {
	if s.ports.DisabledModels == nil {
		return nil
	}
	return s.ports.DisabledModels()
}

func resolveTakeoverScope(scope string) (takeover.RewriteScope, error) {
	s := takeover.RewriteScope(scope)
	if !s.Valid() {
		return "", NewHTTPError(http.StatusBadRequest,
			fmt.Sprintf("unknown takeover scope %q (want model|mcp|all)", scope))
	}
	if s == "all" {
		return takeover.ScopeAll, nil
	}
	return s, nil
}

// RestoreTakeover restores client configs from their takeover backups.
func (s *AdminService) RestoreTakeover(client string) (TakeoverRestoreResult, error) {
	result := TakeoverRestoreResult{Status: "restored", Restored: []string{}, Skipped: []string{}}
	_, bakDir := s.takeoverDirs()
	report, err := takeover.RunRestoreReport(client, bakDir)
	if err != nil {
		return result, err
	}
	result.Restored = append(result.Restored, report.Restored...)
	result.Skipped = append(result.Skipped, report.Skipped...)
	result.Warnings = append(result.Warnings, report.Warnings...)
	return result, nil
}
