package takeover

import (
	"fmt"
	"os"
	"strings"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/webauth"
)

// PreviewWrite is one client config file a takeover would write.
type PreviewWrite struct {
	Client  string
	File    string
	Format  string // json | toml
	Exists  bool
	Content string
	Notes   []string
}

// PreviewWritesOpts dry-renders what RunTakeoverReportOpts would write using
// the exact same pure client renderers — no temp directories, no disk writes.
// When managedOnly is true, rendering starts from an empty document (showing
// only the proxy-managed entries); otherwise it merges over the real file.
// Any real forward API key is masked back to PROXY_MANAGED for display.
func PreviewWritesOpts(cfg *configdomain.Config, which string, opts TakeoverOptions, facts ModelFacts, managedOnly bool) ([]PreviewWrite, error) {
	opts, err := opts.validated()
	if err != nil {
		return nil, err
	}
	clients, err := ListClients(which)
	if err != nil {
		return nil, err
	}
	keys := webauth.ReadTokens(cfg.Web.Auth.APIKeysFile)
	mask := func(content string, notes []string) (string, []string) {
		if len(keys) == 0 {
			return content, notes
		}
		masked := false
		for _, k := range keys {
			if k != "" && strings.Contains(content, k) {
				content = strings.ReplaceAll(content, k, managedSentinel)
				masked = true
			}
		}
		if masked {
			notes = append(notes, "real forward key embedded on write (masked in preview — web.auth.api_keys_file)")
		}
		return content, notes
	}

	out := make([]PreviewWrite, 0, len(clients))
	for _, c := range clients {
		ctx := buildRenderContext(cfg, facts.Meta, facts.Routes, opts)
		if opts.Scope != ScopeMCP || c.MCPFile == "" {
			var existing []byte
			if !managedOnly {
				existing, err = readOptionalFile(c.File)
				if err != nil {
					return nil, fmt.Errorf("preview %s: read: %w", c.File, err)
				}
			}
			rendered, err := c.renderMain(existing, ctx, opts.Scope)
			if err != nil {
				return nil, fmt.Errorf("preview %s: render: %w", c.Name, err)
			}
			_, statErr := os.Stat(c.File)
			content, notes := mask(string(rendered), []string{})
			out = append(out, PreviewWrite{
				Client:  c.Name,
				File:    c.File,
				Format:  c.Format,
				Exists:  statErr == nil,
				Content: content,
				Notes:   notes,
			})
			if c.CatalogFile != "" && c.renderSide != nil && opts.Scope != ScopeMCP && len(ctx.models) > 0 {
				sideBytes, err := c.renderSide(ctx)
				if err != nil {
					return nil, fmt.Errorf("preview %s catalog: render: %w", c.Name, err)
				}
				_, statErr := os.Stat(c.CatalogFile)
				content, notes := mask(string(sideBytes), []string{})
				out = append(out, PreviewWrite{
					Client:  c.Name + " (catalog)",
					File:    c.CatalogFile,
					Format:  "json",
					Exists:  statErr == nil,
					Content: content,
					Notes:   notes,
				})
			}
		}
		if c.MCPFile != "" && c.renderMCP != nil && opts.Scope != ScopeModel {
			var existing []byte
			if !managedOnly {
				existing, err = readOptionalFile(c.MCPFile)
				if err != nil {
					return nil, fmt.Errorf("preview %s: read: %w", c.MCPFile, err)
				}
			}
			rendered, err := c.renderMCP(existing, ctx)
			if err != nil {
				return nil, fmt.Errorf("preview %s mcp: render: %w", c.Name, err)
			}
			_, statErr := os.Stat(c.MCPFile)
			content, notes := mask(string(rendered), []string{})
			out = append(out, PreviewWrite{
				Client:  c.Name + " (mcp)",
				File:    c.MCPFile,
				Format:  "json",
				Exists:  statErr == nil,
				Content: content,
				Notes:   notes,
			})
		}
	}
	return out, nil
}
