package takeover

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/routing"
	"model-proxy/internal/webauth"
)

const (
	defaultProviderID  = "model-proxy"
	defaultDisplayName = "model-proxy"
	managedSentinel    = "PROXY_MANAGED"
)

// Client describes one built-in coding-agent takeover target. Each client owns
// pure rendering functions (existing bytes -> rewritten bytes) so live writes
// and Web dry-run previews share the exact same code path with zero temp files.
type Client struct {
	Name           string // claude | codex | kimi | opencode | pi
	Description    string
	File           string // main config path (~ expanded)
	Format         string // json | toml
	Protocol       string // anthropic | responses | openai
	MCPFile        string // optional separate JSON MCP file (~ expanded); empty = same as File
	CatalogFile    string // optional side catalog JSON (codex); removed on restore
	WritesMetadata bool

	renderMain  func(existing []byte, ctx renderContext, scope RewriteScope) ([]byte, error)
	renderMCP   func(existing []byte, ctx renderContext) ([]byte, error)
	renderSide  func(ctx renderContext) ([]byte, error)
	readPointer func(cfg *configdomain.Config, mainData []byte) (current, expected string)
}

// HasMCP reports whether this client manages an MCP config surface.
func (c *Client) HasMCP() bool {
	return c != nil && (c.renderMCP != nil || c.Name == "codex" || c.Name == "opencode")
}

// Clients returns the 5 built-in coding-agent takeover clients sorted by name,
// with home-relative paths resolved against the current user home directory.
func Clients() []*Client {
	codexCatalog := expandHome("~/.codex/model-proxy-models.json")
	return []*Client{
		{
			Name:        "claude",
			Description: "Claude Code — settings.json env + ~/.claude.json mcpServers",
			File:        expandHome("~/.claude/settings.json"),
			Format:      "json",
			Protocol:    "anthropic",
			MCPFile:     expandHome("~/.claude.json"),
			renderMain:  renderClaudeMain,
			renderMCP:   renderHTTPMCPJSON("mcpServers", true),
			readPointer: readJSONPointer(bareProxyURL, "env", "ANTHROPIC_BASE_URL"),
		},
		{
			Name:           "codex",
			Description:    "Codex CLI — config.toml [model_providers] + model catalog + [mcp_servers]",
			File:           expandHome("~/.codex/config.toml"),
			Format:         "toml",
			Protocol:       "responses",
			CatalogFile:    codexCatalog,
			WritesMetadata: true,
			renderMain:     renderCodexMain(codexCatalog),
			renderSide:     renderCodexCatalog,
			readPointer:    readCodexPointer,
		},
		{
			Name:           "kimi",
			Description:    "Kimi Code CLI — config.toml openai provider + per-model blocks + ~/.kimi-code/mcp.json",
			File:           expandHome("~/.kimi-code/config.toml"),
			Format:         "toml",
			Protocol:       "openai",
			MCPFile:        expandHome("~/.kimi-code/mcp.json"),
			WritesMetadata: true,
			renderMain:     renderKimiMain,
			renderMCP:      renderHTTPMCPJSON("mcpServers", false),
			readPointer:    readKimiPointer,
		},
		{
			Name:           "opencode",
			Description:    "OpenCode — opencode.json provider + exposed models + mcp",
			File:           expandHome("~/.config/opencode/opencode.json"),
			Format:         "json",
			Protocol:       "anthropic",
			WritesMetadata: true,
			renderMain:     renderOpenCodeMain,
			readPointer:    readJSONPointer(v1ProxyURL, "provider", defaultProviderID, "options", "baseURL"),
		},
		{
			Name:           "pi",
			Description:    "pi — models.json provider + exposed models + ~/.pi/agent/mcp.json",
			File:           expandHome("~/.pi/agent/models.json"),
			Format:         "json",
			Protocol:       "anthropic",
			MCPFile:        expandHome("~/.pi/agent/mcp.json"),
			WritesMetadata: true,
			renderMain:     renderPiMain,
			renderMCP:      renderHTTPMCPJSON("mcpServers", true),
			readPointer:    readJSONPointer(bareProxyURL, "providers", defaultProviderID, "baseUrl"),
		},
	}
}

// ListClients resolves which ("" / "all" = every built-in client; otherwise
// the single named client). An unknown name returns an error listing valid names.
func ListClients(which string) ([]*Client, error) {
	all := Clients()
	if which == "" || which == "all" {
		return all, nil
	}
	for _, c := range all {
		if c.Name == which {
			return []*Client{c}, nil
		}
	}
	names := make([]string, 0, len(all))
	for _, c := range all {
		names = append(names, c.Name)
	}
	return nil, fmt.Errorf("unknown takeover client %q — available clients: %s", which, strings.Join(names, ", "))
}

// ClientInstalled reports whether the agent's main config file exists.
func ClientInstalled(c *Client) bool {
	if c == nil {
		return false
	}
	_, err := os.Stat(c.File)
	return err == nil
}

// WritesMetadata reports whether any client in the set writes per-model
// metadata.
func WritesMetadata(clients []*Client) bool {
	for _, c := range clients {
		if c != nil && c.WritesMetadata {
			return true
		}
	}
	return false
}

// Pointer reads the client's current proxy pointer from disk and returns
// (current, expected) for drift detection.
func (c *Client) Pointer(cfg *configdomain.Config) (current, expected string) {
	if c == nil || c.readPointer == nil {
		return "(no drift probe)", ""
	}
	data, err := os.ReadFile(c.File)
	if err != nil {
		_, exp := c.readPointer(cfg, nil)
		return "(file missing)", exp
	}
	return c.readPointer(cfg, data)
}

// Rewrite applies a full-scope takeover for c.
func (c *Client) Rewrite(cfg *configdomain.Config, meta map[string]map[string]catalog.Model, routes map[string][]configdomain.RouteTarget) error {
	return c.RewriteOpts(cfg, meta, routes, TakeoverOptions{})
}

type plannedClientWrite struct {
	mainPath   string
	mainBytes  []byte
	writeMain  bool
	sidePath   string
	sideBytes  []byte
	writeSide  bool
	mcpPath    string
	mcpBytes   []byte
	writeMCP   bool
	clientName string
}

func (p *plannedClientWrite) apply() error {
	if p.writeMain {
		if err := writeAtomicEnsuringDir(p.mainPath, p.mainBytes); err != nil {
			return err
		}
		if p.writeSide {
			if err := writeAtomicEnsuringDir(p.sidePath, p.sideBytes); err != nil {
				return fmt.Errorf("%s model catalog: %w", p.clientName, err)
			}
		}
	}
	if p.writeMCP {
		if err := writeAtomicEnsuringDir(p.mcpPath, p.mcpBytes); err != nil {
			return err
		}
	}
	return nil
}

// planRewriteOpts reads existing files and runs every pure render pass without
// writing anything to disk, so callers can fail closed before creating backups
// or -mcp.created markers.
func (c *Client) planRewriteOpts(cfg *configdomain.Config, meta map[string]map[string]catalog.Model, routes map[string][]configdomain.RouteTarget, opts TakeoverOptions) (*plannedClientWrite, error) {
	opts, err := opts.validated()
	if err != nil {
		return nil, err
	}
	ctx := buildRenderContext(cfg, meta, routes, opts)
	plan := &plannedClientWrite{clientName: c.Name}
	if opts.Scope != ScopeMCP || c.MCPFile == "" {
		existing, err := readOptionalFile(c.File)
		if err != nil {
			return nil, err
		}
		rendered, err := c.renderMain(existing, ctx, opts.Scope)
		if err != nil {
			return nil, err
		}
		plan.mainPath = c.File
		plan.mainBytes = rendered
		plan.writeMain = true
		if c.CatalogFile != "" && c.renderSide != nil && opts.Scope != ScopeMCP && len(ctx.models) > 0 {
			sideBytes, err := c.renderSide(ctx)
			if err != nil {
				return nil, err
			}
			plan.sidePath = c.CatalogFile
			plan.sideBytes = sideBytes
			plan.writeSide = true
		}
	}
	if c.MCPFile != "" && c.renderMCP != nil && opts.Scope != ScopeModel {
		existing, err := readOptionalFile(c.MCPFile)
		if err != nil {
			return nil, err
		}
		rendered, err := c.renderMCP(existing, ctx)
		if err != nil {
			return nil, err
		}
		plan.mcpPath = c.MCPFile
		plan.mcpBytes = rendered
		plan.writeMCP = true
	}
	return plan, nil
}

// RewriteOpts renders and atomically writes c's managed config files.
func (c *Client) RewriteOpts(cfg *configdomain.Config, meta map[string]map[string]catalog.Model, routes map[string][]configdomain.RouteTarget, opts TakeoverOptions) error {
	plan, err := c.planRewriteOpts(cfg, meta, routes, opts)
	if err != nil {
		return err
	}
	return plan.apply()
}

// ---- render context & model/MCP projection ----

type mcpEntry struct {
	Name string
	URL  string
}

type renderContext struct {
	proxyURL string
	v1URL    string
	primary  string
	fast     string
	models   []ExposedModel
	mcp      []mcpEntry // entries to write
	mcpAll   []mcpEntry // full gateway namespace (for stale cleanup + explicit subset)
	apiKey   string
}

func (c renderContext) managedToken() string {
	if c.apiKey != "" {
		return c.apiKey
	}
	return managedSentinel
}

func bareProxyURL(cfg *configdomain.Config) string {
	return strings.TrimRight("http://"+cfg.Listen, "/")
}

func v1ProxyURL(cfg *configdomain.Config) string {
	return bareProxyURL(cfg) + "/v1"
}

func buildRenderContext(cfg *configdomain.Config, meta map[string]map[string]catalog.Model, routes map[string][]configdomain.RouteTarget, opts TakeoverOptions) renderContext {
	proxyURL := bareProxyURL(cfg)
	mcpEntries := mcpSurfaceEntries(cfg, proxyURL, false)
	mcpAll := mcpSurfaceEntries(cfg, proxyURL, true)
	if opts.MCP != nil {
		want := make(map[string]bool, len(opts.MCP))
		for _, n := range opts.MCP {
			want[n] = true
		}
		filtered := make([]mcpEntry, 0, len(opts.MCP))
		for _, e := range mcpAll {
			if want[e.Name] {
				filtered = append(filtered, e)
			}
		}
		mcpEntries = filtered
	}
	models := ExposedModels(cfg, meta, routes)
	if opts.Models != nil {
		want := make(map[string]bool, len(opts.Models))
		for _, m := range opts.Models {
			want[m] = true
		}
		filtered := make([]ExposedModel, 0, len(opts.Models))
		for _, m := range models {
			if want[m.Exposed] {
				filtered = append(filtered, m)
			}
		}
		models = filtered
	}
	primary, fast := primaryAndFastModel(models)
	return renderContext{
		proxyURL: proxyURL,
		v1URL:    proxyURL + "/v1",
		primary:  primary,
		fast:     fast,
		models:   models,
		mcp:      mcpEntries,
		mcpAll:   mcpAll,
		apiKey:   webauth.FirstToken(cfg.Web.Auth.APIKeysFile),
	}
}

// mcpSurfaceEntries projects the gateway's MCP surface (config mcp: +
// mcp_routes:) as client-config entries. Disabled entries are skipped. With
// includeRouted false, servers aggregated into any enabled mcp_route are
// pruned so the client sees the canonical route instead of duplicate tools.
func mcpSurfaceEntries(cfg *configdomain.Config, proxyURL string, includeRouted bool) []mcpEntry {
	routed := map[string]bool{}
	for _, route := range cfg.MCPRoutes {
		if !route.MCPRouteEffectiveEnabled() {
			continue
		}
		for _, target := range route.Targets {
			if target.Server != "" {
				routed[target.Server] = true
			}
		}
	}
	entries := make([]mcpEntry, 0, len(cfg.MCP)+len(cfg.MCPRoutes))
	for name, srv := range cfg.MCP {
		if !srv.MCPEffectiveEnabled() {
			continue
		}
		if routed[name] && !includeRouted {
			continue
		}
		entries = append(entries, mcpEntry{Name: name, URL: proxyURL + "/mcp/" + name})
	}
	for name, route := range cfg.MCPRoutes {
		if !route.MCPRouteEffectiveEnabled() {
			continue
		}
		entries = append(entries, mcpEntry{Name: name, URL: proxyURL + "/mcp/" + name})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries
}

// MCPSurfaceNames lists the MCP entries a takeover renders by default.
func MCPSurfaceNames(cfg *configdomain.Config) []string {
	entries := mcpSurfaceEntries(cfg, "", false)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	return names
}

// ExposedModel is one exposed route entry with its primary target's metadata.
type ExposedModel struct {
	Exposed   string
	Provider  string
	RealModel string
	PM        catalog.Model
}

// ExposedModels returns all exposed models sorted by name with primary target
// metadata hydrated from meta.
func ExposedModels(cfg *configdomain.Config, meta map[string]map[string]catalog.Model, routes map[string][]configdomain.RouteTarget) []ExposedModel {
	var out []ExposedModel
	for exposed, targets := range routes {
		if len(targets) == 0 {
			continue
		}
		t := primaryTarget(targets)
		if _, ok := cfg.Providers[t.Provider]; !ok {
			continue
		}
		var pm catalog.Model
		if meta[t.Provider] != nil {
			pm = meta[t.Provider][t.Model]
		}
		out = append(out, ExposedModel{
			Exposed:   exposed,
			Provider:  t.Provider,
			RealModel: t.Model,
			PM:        pm,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Exposed < out[j].Exposed })
	return out
}

func primaryTarget(targets []configdomain.RouteTarget) configdomain.RouteTarget {
	best := targets[0]
	for _, t := range targets[1:] {
		if t.Priority < best.Priority {
			best = t
		}
	}
	return best
}

// primaryAndFastModel picks the largest-context exposed model as primary and
// the smallest-context exposed model as fast (ties break alphabetically).
func primaryAndFastModel(models []ExposedModel) (primary, fast string) {
	if len(models) == 0 {
		return "", ""
	}
	p, f := 0, 0
	for i := 1; i < len(models); i++ {
		if models[i].PM.Context > models[p].PM.Context ||
			(models[i].PM.Context == models[p].PM.Context && models[i].Exposed < models[p].Exposed) {
			p = i
		}
		if models[i].PM.Context < models[f].PM.Context ||
			(models[i].PM.Context == models[f].PM.Context && models[i].Exposed < models[f].Exposed) {
			f = i
		}
	}
	return models[p].Exposed, models[f].Exposed
}

// ---- per-client pure renderers ----

func renderClaudeMain(existing []byte, ctx renderContext, scope RewriteScope) ([]byte, error) {
	v, err := decodeJSONMap(existing)
	if err != nil {
		return nil, err
	}
	if scope != ScopeMCP {
		env := dottedMap(v, []string{"env"})
		env["ANTHROPIC_BASE_URL"] = ctx.proxyURL
		env["ANTHROPIC_AUTH_TOKEN"] = ctx.managedToken()
		if ctx.primary != "" {
			env["ANTHROPIC_MODEL"] = ctx.primary
			env["ANTHROPIC_DEFAULT_SONNET_MODEL"] = ctx.primary
			env["ANTHROPIC_DEFAULT_OPUS_MODEL"] = ctx.primary
		}
		if ctx.fast != "" {
			env["ANTHROPIC_DEFAULT_HAIKU_MODEL"] = ctx.fast
		}
	}
	return json.MarshalIndent(v, "", "  ")
}

func renderOpenCodeMain(existing []byte, ctx renderContext, scope RewriteScope) ([]byte, error) {
	v, err := decodeJSONMap(existing)
	if err != nil {
		return nil, err
	}
	if scope != ScopeMCP {
		setDotted(v, []string{"provider", defaultProviderID}, map[string]any{
			"name": defaultDisplayName,
			"npm":  "@ai-sdk/anthropic",
			"options": map[string]any{
				"apiKey":  ctx.managedToken(),
				"baseURL": ctx.v1URL,
			},
			"models": opencodeModelsCollection(ctx.models),
		})
	}
	if scope != ScopeModel {
		mergeMCPIntoJSON(v, "mcp", ctx, func(e mcpEntry) map[string]any {
			return map[string]any{
				"type":    "remote",
				"url":     e.URL,
				"enabled": true,
				"headers": map[string]any{
					"Authorization": "Bearer " + ctx.managedToken(),
				},
			}
		})
	}
	return json.MarshalIndent(v, "", "  ")
}

func renderPiMain(existing []byte, ctx renderContext, scope RewriteScope) ([]byte, error) {
	v, err := decodeJSONMap(existing)
	if err != nil {
		return nil, err
	}
	if scope != ScopeMCP {
		setDotted(v, []string{"providers", defaultProviderID}, map[string]any{
			"baseUrl": ctx.proxyURL,
			"api":     "anthropic-messages",
			"apiKey":  ctx.managedToken(),
			"models":  piModelsCollection(ctx.models),
		})
	}
	return json.MarshalIndent(v, "", "  ")
}

func renderHTTPMCPJSON(key string, includeHTTPType bool) func([]byte, renderContext) ([]byte, error) {
	return func(existing []byte, ctx renderContext) ([]byte, error) {
		v, err := decodeJSONMap(existing)
		if err != nil {
			return nil, err
		}
		mergeMCPIntoJSON(v, key, ctx, func(e mcpEntry) map[string]any {
			entry := map[string]any{
				"url": e.URL,
				"headers": map[string]any{
					"Authorization": "Bearer " + ctx.managedToken(),
				},
			}
			if includeHTTPType {
				entry["type"] = "http"
			}
			return entry
		})
		return json.MarshalIndent(v, "", "  ")
	}
}

func renderCodexMain(catalogPath string) func([]byte, renderContext, RewriteScope) ([]byte, error) {
	return func(existing []byte, ctx renderContext, scope RewriteScope) ([]byte, error) {
		text := string(existing)
		var err error
		if scope != ScopeMCP {
			text = SetTOMLTopKey(text, "model_provider", strconv.Quote(defaultProviderID))
			if len(ctx.models) > 0 {
				text = SetTOMLTopKey(text, "model_catalog_json", strconv.Quote(catalogPath))
			}
			sectionName := fmt.Sprintf("model_providers.%q", defaultProviderID)
			body := fmt.Sprintf("\n[%s]\nname = %q\nbase_url = %q\nwire_api = \"responses\"\nrequires_openai_auth = true\n",
				sectionName, defaultDisplayName, ctx.v1URL)
			text, err = ReplaceOrAppendTOMLSection(text, sectionName, body)
			if err != nil {
				return nil, err
			}
		}
		if scope != ScopeModel {
			text = removeTOMLSectionsWithURL(text, ctx.proxyURL+"/mcp/", nil)
			for _, e := range ctx.mcp {
				sectionName := fmt.Sprintf("mcp_servers.%q", e.Name)
				body := fmt.Sprintf("\n[%s]\nurl = %q\nhttp_headers = { Authorization = %q }\n",
					sectionName, e.URL, "Bearer "+ctx.managedToken())
				text, err = ReplaceOrAppendTOMLSection(text, sectionName, body)
				if err != nil {
					return nil, err
				}
			}
		}
		return []byte(text), nil
	}
}

func renderCodexCatalog(ctx renderContext) ([]byte, error) {
	b, err := json.MarshalIndent(map[string]any{"models": codexModelCatalog(ctx.models)}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func renderKimiMain(existing []byte, ctx renderContext, scope RewriteScope) ([]byte, error) {
	text := string(existing)
	var err error
	if scope != ScopeMCP {
		provSection := fmt.Sprintf("providers.%q", defaultProviderID)
		provBody := fmt.Sprintf("\n[%s]\ntype = \"openai\"\nbase_url = %q\napi_key = %q\n",
			provSection, ctx.v1URL, ctx.managedToken())
		text, err = ReplaceOrAppendTOMLSection(text, provSection, provBody)
		if err != nil {
			return nil, err
		}
		wantedModels := make(map[string]bool, len(ctx.models))
		for _, m := range ctx.models {
			wantedModels[m.Exposed] = true
		}
		text = removeStaleKimiModelSections(text, wantedModels)
		for _, m := range ctx.models {
			contextN := m.PM.Context
			if contextN <= 0 {
				contextN = routing.DefaultModelMetadata.Context
			}
			name := fmt.Sprintf("models.%q", m.Exposed)
			var b strings.Builder
			fmt.Fprintf(&b, "\n[%s]\nprovider = %q\nmodel = %q\nmax_context_size = %d\ncapabilities = %s\n",
				name, defaultProviderID, m.Exposed, contextN, tomlStringArray(kimiCapabilities(m.PM)))
			if eff := kimiEffortBlock(m.PM); eff != "" {
				b.WriteString(eff)
				b.WriteByte('\n')
			}
			text, err = ReplaceOrAppendTOMLSection(text, name, b.String())
			if err != nil {
				return nil, err
			}
		}
	}
	return []byte(text), nil
}

// ---- per-client model collections ----

func opencodeModelsCollection(models []ExposedModel) map[string]any {
	out := make(map[string]any, len(models))
	for _, m := range models {
		limit := map[string]any{}
		if m.PM.Context > 0 {
			limit["context"] = m.PM.Context
		}
		if m.PM.Output > 0 {
			limit["output"] = m.PM.Output
		}
		input := m.PM.Modalities.Input
		if len(input) == 0 {
			input = []string{"text"}
		}
		output := m.PM.Modalities.Output
		if len(output) == 0 {
			output = []string{"text"}
		}
		entry := map[string]any{
			"name":  m.Exposed,
			"limit": limit,
			"modalities": map[string]any{
				"input":  input,
				"output": output,
			},
		}
		if m.PM.Reasoning {
			entry["reasoning"] = true
		}
		if m.PM.ToolCall {
			entry["tool_call"] = true
		}
		out[m.Exposed] = entry
	}
	return out
}

func piInputModalities(in []string) []string {
	out := make([]string, 0, len(in))
	for _, m := range in {
		if m == "text" || m == "image" {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return []string{"text"}
	}
	return out
}

func piModelsCollection(models []ExposedModel) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		maxTokens := m.PM.Output
		if maxTokens == 0 {
			maxTokens = 4096
		}
		entry := map[string]any{
			"name":      m.Exposed,
			"id":        m.Exposed,
			"input":     piInputModalities(m.PM.Modalities.Input),
			"maxTokens": maxTokens,
			"compat":    map[string]any{"sendSessionAffinityHeaders": true},
		}
		if m.PM.Reasoning {
			entry["reasoning"] = true
		}
		if m.PM.Context > 0 {
			entry["contextWindow"] = m.PM.Context
		}
		out = append(out, entry)
	}
	return out
}

func codexModelCatalog(models []ExposedModel) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		entry := map[string]any{
			"slug":                         m.Exposed,
			"display_name":                 m.Exposed,
			"description":                  "Routed through model-proxy",
			"supported_reasoning_levels":   []map[string]any{},
			"shell_type":                   "unified_exec",
			"visibility":                   "list",
			"supported_in_api":             true,
			"priority":                     50,
			"availability_nux":             nil,
			"upgrade":                      nil,
			"support_verbosity":            false,
			"default_verbosity":            nil,
			"apply_patch_tool_type":        "freeform",
			"truncation_policy":            map[string]any{"mode": "tokens", "limit": 10000},
			"experimental_supported_tools": []string{},
			"used_fallback_model_metadata": false,
			"model_messages": map[string]any{
				"instructions_template":  codexInstructionsTemplate,
				"instructions_variables": nil,
			},
		}
		if m.PM.Context > 0 {
			entry["context_window"] = m.PM.Context
			entry["max_context_window"] = m.PM.Context
		}
		if input := piInputModalities(m.PM.Modalities.Input); len(input) > 0 {
			entry["input_modalities"] = input
		}
		if len(m.PM.ReasoningEfforts) > 0 {
			levels := make([]map[string]any, 0, len(m.PM.ReasoningEfforts))
			for _, e := range m.PM.ReasoningEfforts {
				levels = append(levels, map[string]any{
					"effort":      e,
					"description": e + " reasoning effort",
				})
			}
			entry["supported_reasoning_levels"] = levels
			entry["default_reasoning_level"] = m.PM.ReasoningEfforts[len(m.PM.ReasoningEfforts)-1]
		}
		out = append(out, entry)
	}
	return out
}

func tomlStringArray(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, it := range items {
		quoted = append(quoted, strconv.Quote(it))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func kimiCapabilities(pm catalog.Model) []string {
	var caps []string
	if pm.Reasoning {
		caps = append(caps, "thinking", "always_thinking")
	}
	for _, in := range pm.Modalities.Input {
		switch in {
		case "image":
			caps = append(caps, "image_in")
		case "video":
			caps = append(caps, "video_in")
		}
	}
	if pm.ToolCall {
		caps = append(caps, "tool_use")
		if len(pm.ReasoningEfforts) > 0 {
			caps = append(caps, "dynamically_loaded_tools")
		}
	}
	return caps
}

func kimiEffortBlock(pm catalog.Model) string {
	if len(pm.ReasoningEfforts) == 0 {
		return ""
	}
	return "support_efforts = " + tomlStringArray(pm.ReasoningEfforts) +
		"\ndefault_effort = " + strconv.Quote(pm.ReasoningEfforts[len(pm.ReasoningEfforts)-1])
}

// ---- per-client drift pointers ----

func readJSONPointer(expectedFn func(*configdomain.Config) string, path ...string) func(*configdomain.Config, []byte) (string, string) {
	return func(cfg *configdomain.Config, data []byte) (string, string) {
		expected := expectedFn(cfg)
		if data == nil {
			return "(file missing)", expected
		}
		var v map[string]any
		if err := json.Unmarshal(data, &v); err != nil {
			return "(unreadable: " + err.Error() + ")", expected
		}
		cur := any(v)
		for i, k := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return "(missing)", expected
			}
			if i == len(path)-1 {
				s, ok := m[k].(string)
				if !ok {
					return "(missing)", expected
				}
				return s, expected
			}
			cur = m[k]
		}
		return "(missing)", expected
	}
}

func readCodexPointer(cfg *configdomain.Config, data []byte) (string, string) {
	expected := v1ProxyURL(cfg)
	if data == nil {
		return "(file missing)", expected
	}
	text := string(data)
	selector, found := tomlTopKeyValue(text, "model_provider")
	if !found {
		return "model_provider (missing)", expected
	}
	if selector != defaultProviderID {
		return "model_provider = " + strconv.Quote(selector), expected
	}
	baseURL := tomlSectionScalar(text, fmt.Sprintf("model_providers.%q", defaultProviderID), "base_url")
	if baseURL == "" {
		return "(missing)", expected
	}
	return baseURL, expected
}

func readKimiPointer(cfg *configdomain.Config, data []byte) (string, string) {
	expected := v1ProxyURL(cfg)
	if data == nil {
		return "(file missing)", expected
	}
	baseURL := tomlSectionScalar(string(data), fmt.Sprintf("providers.%q", defaultProviderID), "base_url")
	if baseURL == "" {
		return "(missing)", expected
	}
	return baseURL, expected
}

// ---- JSON & filesystem helpers ----

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func readOptionalFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return data, nil
}

func writeAtomicEnsuringDir(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicWriteFile(path, data, preserveMode(path))
}

func decodeJSONMap(data []byte) (map[string]any, error) {
	if len(data) == 0 {
		return map[string]any{}, nil
	}
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	if v == nil {
		return map[string]any{}, nil
	}
	return v, nil
}

func dottedMap(v map[string]any, path []string) map[string]any {
	for _, k := range path {
		next, _ := v[k].(map[string]any)
		if next == nil {
			next = map[string]any{}
			v[k] = next
		}
		v = next
	}
	return v
}

func setDotted(v map[string]any, path []string, value any) {
	parent := dottedMap(v, path[:len(path)-1])
	parent[path[len(path)-1]] = value
}

func mergeMCPIntoJSON(v map[string]any, key string, ctx renderContext, build func(mcpEntry) map[string]any) {
	existing := dottedMap(v, []string{key})
	proxyPrefix := ctx.proxyURL + "/mcp/"
	for k, e := range existing {
		if m, ok := e.(map[string]any); ok {
			if u, ok := m["url"].(string); ok && strings.HasPrefix(u, proxyPrefix) {
				delete(existing, k)
			}
		}
	}
	for _, e := range ctx.mcp {
		existing[e.Name] = build(e)
	}
}

// ---- TOML editing & scanning helpers ----

func stripTOMBOM(text string) (string, bool) {
	if strings.HasPrefix(text, "\uFEFF") {
		return text[len("\uFEFF"):], true
	}
	return text, false
}

func restoreTOMBOM(text string, hadBOM bool) string {
	if hadBOM && text != "" {
		return "\uFEFF" + text
	}
	return text
}

// SetTOMLTopKey sets a top-level key (placed before any [section]), matching
// semantically so quoting/whitespace differences replace in place.
func SetTOMLTopKey(text, key, val string) (result string) {
	text, hadBOM := stripTOMBOM(text)
	defer func() { result = restoreTOMBOM(result, hadBOM) }()

	target, ok := parseTOMLKeyPath(key)
	if !ok {
		target = []string{key}
	}
	lines := strings.Split(text, "\n")
	structural := tomlStructuralLines(lines)
	firstSection := -1
	for i, l := range lines {
		if structural[i] && strings.HasPrefix(strings.TrimSpace(l), "[") {
			firstSection = i
			break
		}
	}
	prefix := key + " = "
	replaced := false
	out := make([]string, 0, len(lines)+1)
	for i, l := range lines {
		if firstSection >= 0 && i >= firstSection {
			out = append(out, lines[i:]...)
			break
		}
		if !structural[i] {
			out = append(out, l)
			continue
		}
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			out = append(out, l)
			continue
		}
		eq := strings.IndexByte(t, '=')
		if eq < 0 {
			out = append(out, l)
			continue
		}
		parts, ok := parseTOMLKeyPath(strings.TrimSpace(t[:eq]))
		if ok && equalTOMLKeyPath(parts, target) {
			if !replaced {
				out = append(out, prefix+val)
				replaced = true
			}
			continue
		}
		out = append(out, l)
	}
	if replaced {
		return strings.Join(out, "\n")
	}
	newLine := prefix + val
	if firstSection >= 0 {
		out = append(out[:firstSection], append([]string{newLine}, out[firstSection:]...)...)
	} else {
		out = append(out, newLine)
	}
	return strings.Join(out, "\n")
}

// ReplaceOrAppendTOMLSection replaces an existing [section] block (matching
// semantically by TOML key path), or appends a new one. Fails closed if the
// table is already declared as an [[array]] or via a colliding key/inline-table
// line.
func ReplaceOrAppendTOMLSection(text, sectionHeader, section string) (result string, err error) {
	text, hadBOM := stripTOMBOM(text)
	defer func() { result = restoreTOMBOM(result, hadBOM) }()

	target, ok := parseTOMLKeyPath(sectionHeader)
	if !ok {
		target = []string{sectionHeader}
	}
	lines := strings.Split(text, "\n")
	structural := tomlStructuralLines(lines)
	if i := arrayTableConflictLine(lines, structural, target); i >= 0 {
		return "", fmt.Errorf("toml section [%s]: conflicts with existing array table %s (line %d) — refusing to rewrite", sectionHeader, strings.TrimSpace(lines[i]), i+1)
	}
	if i := keyLineTableConflictLine(lines, structural, target); i >= 0 {
		return "", fmt.Errorf("toml section [%s]: conflicts with existing key %s (line %d) — refusing to rewrite", sectionHeader, strings.TrimSpace(lines[i]), i+1)
	}
	matches := sectionMatchIndices(lines, structural, target)
	if len(matches) > 0 {
		body := strings.Split(strings.TrimSpace(section), "\n")
		out := make([]string, 0, len(lines))
		replaced := false
		for i := 0; i < len(lines); {
			if matches[i] {
				end := sectionEnd(lines, structural, i)
				if !replaced {
					out = append(out, body...)
					replaced = true
				}
				i = end
				continue
			}
			out = append(out, lines[i])
			i++
		}
		return strings.Join(out, "\n"), nil
	}
	if len(text) > 0 && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	text += strings.TrimSpace(section) + "\n"
	return text, nil
}

func arrayTableConflictLine(lines []string, structural []bool, target []string) int {
	for i, l := range lines {
		if !structural[i] {
			continue
		}
		parts, isArray, ok := tomlHeaderPath(strings.TrimSpace(l))
		if ok && isArray && equalTOMLKeyPath(parts, target) {
			return i
		}
	}
	return -1
}

func keyLineTableConflictLine(lines []string, structural []bool, target []string) int {
	section := []string{}
	for i, l := range lines {
		if !structural[i] {
			continue
		}
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "[") {
			parts, isArray, ok := tomlHeaderPath(trimmed)
			if !ok {
				continue
			}
			if isArray {
				section = nil
			} else {
				section = parts
			}
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || section == nil {
			continue
		}
		eq := strings.IndexByte(trimmed, '=')
		if eq < 0 {
			continue
		}
		parts, ok := parseTOMLKeyPath(strings.TrimSpace(trimmed[:eq]))
		if !ok || len(parts) == 0 {
			continue
		}
		full := parts
		if len(section) > 0 {
			full = append(append([]string{}, section...), parts...)
		}
		switch classifyKeyPath(full, target) {
		case keyPathEqual, keyPathContained:
			return i
		case keyPathExtends:
			if len(section) < len(target) {
				return i
			}
		}
	}
	return -1
}

type keyPathRelation int

const (
	keyPathDisjoint keyPathRelation = iota
	keyPathEqual
	keyPathExtends
	keyPathContained
)

func classifyKeyPath(full, target []string) keyPathRelation {
	n := len(full)
	if len(target) < n {
		n = len(target)
	}
	for i := 0; i < n; i++ {
		if full[i] != target[i] {
			return keyPathDisjoint
		}
	}
	switch {
	case len(full) == len(target):
		return keyPathEqual
	case len(full) > len(target):
		return keyPathExtends
	default:
		return keyPathContained
	}
}

func sectionMatchIndices(lines []string, structural []bool, target []string) map[int]bool {
	matches := map[int]bool{}
	for i, l := range lines {
		if !structural[i] {
			continue
		}
		parts, isArray, ok := tomlHeaderPath(strings.TrimSpace(l))
		if ok && !isArray && equalTOMLKeyPath(parts, target) {
			matches[i] = true
		}
	}
	return matches
}

func sectionEnd(lines []string, structural []bool, start int) int {
	for i := start + 1; i < len(lines); i++ {
		if structural[i] && strings.HasPrefix(strings.TrimSpace(lines[i]), "[") {
			return i
		}
	}
	return len(lines)
}

func removeStaleKimiModelSections(text string, keep map[string]bool) (result string) {
	text, hadBOM := stripTOMBOM(text)
	defer func() { result = restoreTOMBOM(result, hadBOM) }()

	lines := strings.Split(text, "\n")
	structural := tomlStructuralLines(lines)
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		if structural[i] {
			trimmed := strings.TrimSpace(lines[i])
			if parts, isArray, ok := tomlHeaderPath(trimmed); ok && !isArray && len(parts) == 2 && parts[0] == "models" {
				end := sectionEnd(lines, structural, i)
				if !keep[parts[1]] && sectionHasScalar(lines, structural, i+1, end, "provider", defaultProviderID) {
					i = end
					continue
				}
			}
		}
		out = append(out, lines[i])
		i++
	}
	return strings.Join(out, "\n")
}

func sectionHasScalar(lines []string, structural []bool, start, end int, key, want string) bool {
	targetKey, ok := parseTOMLKeyPath(key)
	if !ok {
		targetKey = []string{key}
	}
	for i := start; i < end; i++ {
		if !structural[i] {
			continue
		}
		l := strings.TrimSpace(lines[i])
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		eq := strings.IndexByte(l, '=')
		if eq < 0 {
			continue
		}
		parts, ok := parseTOMLKeyPath(strings.TrimSpace(l[:eq]))
		if !ok || !equalTOMLKeyPath(parts, targetKey) {
			continue
		}
		if v, ok := parseTOMLScalarValue(l[eq+1:]); ok && v == want {
			return true
		}
	}
	return false
}

func removeTOMLSectionsWithURL(text, needle string, generatedSections map[string]bool) (result string) {
	text, hadBOM := stripTOMBOM(text)
	defer func() { result = restoreTOMBOM(result, hadBOM) }()

	targets := make([][]string, 0, len(generatedSections))
	for name := range generatedSections {
		if parts, ok := parseTOMLKeyPath(name); ok && len(parts) > 0 {
			targets = append(targets, parts)
		}
	}
	urlKey := []string{"url"}
	lines := strings.Split(text, "\n")
	structural := tomlStructuralLines(lines)
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		trimmed := strings.TrimSpace(lines[i])
		if structural[i] {
			if parts, isArray, ok := tomlHeaderPath(trimmed); ok && !isArray {
				matched := false
				if len(targets) > 0 {
					for _, t := range targets {
						if equalTOMLKeyPath(parts, t) {
							matched = true
							break
						}
					}
				} else {
					matched = len(parts) == 2 && parts[0] == "mcp_servers"
				}
				if matched {
					end := sectionEnd(lines, structural, i)
					contains := false
					for j := i + 1; j < end; j++ {
						if !structural[j] {
							continue
						}
						l := strings.TrimSpace(lines[j])
						if l == "" || strings.HasPrefix(l, "#") {
							continue
						}
						eq := strings.IndexByte(l, '=')
						if eq < 0 {
							continue
						}
						kparts, kok := parseTOMLKeyPath(strings.TrimSpace(l[:eq]))
						if kok && equalTOMLKeyPath(kparts, urlKey) {
							if val, vok := parseTOMLScalarValue(l[eq+1:]); vok && strings.HasPrefix(val, needle) {
								contains = true
								break
							}
						}
					}
					if contains {
						i = end
						continue
					}
				}
			}
		}
		out = append(out, lines[i])
		i++
	}
	return strings.Join(out, "\n")
}

func parseTOMLScalarValue(raw string) (string, bool) {
	trimmed := strings.TrimLeft(raw, " \t")
	if strings.HasPrefix(trimmed, `"""`) {
		close := indexTripleQuote(trimmed, 3, '"')
		if close < 0 {
			return "", false
		}
		rest := strings.TrimSpace(trimmed[close+3:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", false
		}
		return unquoteTOMLKeyPart(`"` + trimmed[3:close] + `"`), true
	}
	if strings.HasPrefix(trimmed, "'''") {
		close := strings.Index(trimmed[3:], "'''")
		if close < 0 {
			return "", false
		}
		rest := strings.TrimSpace(trimmed[3+close+3:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", false
		}
		return trimmed[3 : 3+close], true
	}
	val := strings.TrimSpace(stripTOMLLineComment(raw))
	if val == "" {
		return "", false
	}
	if val[0] == '"' {
		if len(val) < 2 || val[len(val)-1] != '"' {
			return "", false
		}
		return unquoteTOMLKeyPart(val), true
	}
	if val[0] == '\'' {
		if len(val) < 2 || val[len(val)-1] != '\'' {
			return "", false
		}
		return val[1 : len(val)-1], true
	}
	return val, true
}

func tomlTopKeyValue(text, key string) (string, bool) {
	text, _ = stripTOMBOM(text)
	target, ok := parseTOMLKeyPath(key)
	if !ok {
		target = []string{key}
	}
	lines := strings.Split(text, "\n")
	structural := tomlStructuralLines(lines)
	for i, line := range lines {
		if !structural[i] {
			continue
		}
		l := strings.TrimSpace(line)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "[") {
			break
		}
		eq := strings.IndexByte(l, '=')
		if eq < 0 {
			continue
		}
		parts, ok := parseTOMLKeyPath(strings.TrimSpace(l[:eq]))
		if !ok || !equalTOMLKeyPath(parts, target) {
			continue
		}
		if v, ok := parseTOMLScalarValue(l[eq+1:]); ok {
			return v, true
		}
		return "", false
	}
	return "", false
}

func tomlSectionScalar(text, section, key string) string {
	text, _ = stripTOMBOM(text)
	targetSection, ok := parseTOMLKeyPath(section)
	if !ok {
		return ""
	}
	targetKey, ok := parseTOMLKeyPath(key)
	if !ok {
		targetKey = []string{key}
	}
	lines := strings.Split(text, "\n")
	structural := tomlStructuralLines(lines)
	inSection := false
	for i, line := range lines {
		if !structural[i] {
			continue
		}
		l := strings.TrimSpace(line)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "[") {
			if parts, isArray, ok := tomlHeaderPath(l); ok && !isArray {
				inSection = equalTOMLKeyPath(parts, targetSection)
			} else {
				inSection = false
			}
			continue
		}
		if !inSection {
			continue
		}
		eq := strings.IndexByte(l, '=')
		if eq < 0 {
			continue
		}
		parts, ok := parseTOMLKeyPath(strings.TrimSpace(l[:eq]))
		if !ok || !equalTOMLKeyPath(parts, targetKey) {
			continue
		}
		v, _ := parseTOMLScalarValue(l[eq+1:])
		return v
	}
	return ""
}
