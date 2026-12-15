package takeover

import (
	"encoding/json"
	"os"
	"path/filepath"

	configdomain "model-proxy/internal/config"
)

// ClientDrift is the takeover state of one agent client: taken (a backup
// marker exists) or not; when taken, OK reports whether the client's config
// still points at this proxy.
type ClientDrift struct {
	Client   string
	File     string
	Taken    bool
	OK       bool
	Current  string
	Expected string
}

// CheckDrift compares every taken-over client's proxy pointer against the
// value takeover would write today. Local files only, read-only.
func CheckDrift(cfg *configdomain.Config, bakDir string) []ClientDrift {
	clients := Clients()
	out := make([]ClientDrift, 0, len(clients))
	for _, c := range clients {
		d := ClientDrift{Client: c.Name, File: c.File}
		bakName := c.Name
		if _, err := os.Stat(filepath.Join(bakDir, c.Name+".bak")); err != nil {
			// A backup the previous release wrote under the protocol-variant
			// name (pi-openai, ...) still marks the client as taken over.
			if legacy, lerr := presentLegacyFor(c.Name, bakDir); lerr == nil && len(legacy) > 0 {
				bakName = legacy[0].Name
			}
		}
		_, mainErr := os.Stat(filepath.Join(bakDir, bakName+".bak"))
		hasMain := mainErr == nil
		hasMCP := false
		if c.MCPFile != "" {
			if _, err := os.Stat(filepath.Join(bakDir, bakName+"-mcp.bak")); err == nil {
				hasMCP = true
			} else if _, err := os.Stat(filepath.Join(bakDir, c.Name+"-mcp.created")); err == nil {
				hasMCP = true
			}
		}
		if !hasMain && !hasMCP {
			out = append(out, d)
			continue
		}
		d.Taken = true
		if !hasMain {
			d.OK = true
			out = append(out, d)
			continue
		}
		d.Current, d.Expected = c.Pointer(cfg)
		scope := backupScope(filepath.Join(bakDir, bakName+".bak.meta"))
		d.OK = scope == ScopeMCP || d.Current == d.Expected
		out = append(out, d)
	}
	return out
}

func backupScope(metaPath string) RewriteScope {
	mb, err := os.ReadFile(metaPath)
	if err != nil {
		return ScopeAll
	}
	var meta struct {
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(mb, &meta); err != nil {
		return ScopeAll
	}
	return normalizeScope(RewriteScope(meta.Scope))
}
