package web

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
)

// TestMCPAnalyticsProjection pins the admin-side aggregation and filtering:
// rows group by exposed name (the store kind is not surfaced), tool rows group
// by (name, tool), totals are calls/errors sums with a calls-weighted average
// latency and max last_call_at, and name/tool filters pass to the port.
func TestMCPAnalyticsProjection(t *testing.T) {
	fixed := int64(1726780800)
	service := NewAdminService(Ports{
		MCPAnalytics: func(from, to int64, granularity, name, tool string) ([]observestats.MCPBucketRow, []observestats.MCPToolBucketRow, error) {
			if from != fixed || to != fixed+7200 || granularity != "day" {
				t.Fatalf("unexpected query from=%d to=%d granularity=%q", from, to, granularity)
			}
			rows := []observestats.MCPBucketRow{
				{Name: "web-search", Kind: "server", Bucket: fixed, Calls: 2, Errors: 1, LatencyMsSum: 200, LastCallAt: fixed + 10, AvgLatencyMs: 100},
				{Name: "web-search", Kind: "server", Bucket: fixed + 3600, Calls: 4, Errors: 0, LatencyMsSum: 800, LastCallAt: fixed + 3700, AvgLatencyMs: 200},
				{Name: "search-route", Kind: "route", Bucket: fixed, Calls: 5, Errors: 2, LatencyMsSum: 1000, LastCallAt: fixed + 30, AvgLatencyMs: 200},
			}
			if name != "" {
				filtered := make([]observestats.MCPBucketRow, 0, len(rows))
				for _, r := range rows {
					if r.Name == name {
						filtered = append(filtered, r)
					}
				}
				rows = filtered
			}
			toolRows := []observestats.MCPToolBucketRow{
				{Name: "web-search", Tool: "search", Kind: "server", Bucket: fixed, Calls: 3, Errors: 1, LatencyMsSum: 300, LastCallAt: fixed + 20, AvgLatencyMs: 100},
				{Name: "web-search", Tool: "search", Kind: "server", Bucket: fixed + 3600, Calls: 1, Errors: 0, LatencyMsSum: 500, LastCallAt: fixed + 3600, AvgLatencyMs: 500},
				{Name: "web-search", Tool: "fetch", Kind: "server", Bucket: fixed, Calls: 2, Errors: 0, LatencyMsSum: 200, LastCallAt: fixed + 40, AvgLatencyMs: 100},
				{Name: "search-route", Tool: "lookup", Kind: "route", Bucket: fixed, Calls: 5, Errors: 2, LatencyMsSum: 1000, LastCallAt: fixed + 30, AvgLatencyMs: 200},
			}
			if name != "" || tool != "" {
				filtered := make([]observestats.MCPToolBucketRow, 0, len(toolRows))
				for _, r := range toolRows {
					if name != "" && r.Name != name {
						continue
					}
					if tool != "" && r.Tool != tool {
						continue
					}
					filtered = append(filtered, r)
				}
				toolRows = filtered
			}
			return rows, toolRows, nil
		},
	})

	result, err := service.MCPAnalytics(MCPAnalyticsQuery{From: fixed, To: fixed + 7200, Granularity: "day"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	byName := map[string]MCPAnalyticsSeries{}
	for _, s := range result.Series {
		byName[s.Name] = s
	}
	if len(byName) != 2 {
		t.Fatalf("series = %+v", result.Series)
	}
	ws := byName["web-search"]
	if len(ws.Points) != 2 || ws.Totals.Calls != 6 || ws.Totals.Errors != 1 || ws.Totals.LastCallAt != fixed+3700 {
		t.Errorf("web-search = %+v", ws)
	}
	if ws.Totals.AvgLatencyMs != 1000.0/6.0 {
		t.Errorf("web-search avg latency = %v, want %v", ws.Totals.AvgLatencyMs, 1000.0/6.0)
	}
	rt := byName["search-route"]
	if len(rt.Points) != 1 || rt.Totals.Calls != 5 || rt.Totals.Errors != 2 || rt.Totals.LastCallAt != fixed+30 {
		t.Errorf("search-route = %+v", rt)
	}

	tools := map[[2]string]MCPToolAnalyticsSeries{}
	for _, s := range result.ToolSeries {
		tools[[2]string{s.Name, s.Tool}] = s
	}
	if len(tools) != 3 {
		t.Fatalf("tool_series = %+v", result.ToolSeries)
	}
	search := tools[[2]string{"web-search", "search"}]
	if len(search.Points) != 2 || search.Totals.Calls != 4 || search.Totals.Errors != 1 || search.Totals.LastCallAt != fixed+3600 {
		t.Errorf("web-search/search = %+v", search)
	}
	if search.Totals.AvgLatencyMs != 800.0/4.0 {
		t.Errorf("web-search/search avg latency = %v, want %v", search.Totals.AvgLatencyMs, 800.0/4.0)
	}
	if fetch := tools[[2]string{"web-search", "fetch"}]; fetch.Totals.Calls != 2 || fetch.Totals.LastCallAt != fixed+40 {
		t.Errorf("web-search/fetch = %+v", fetch)
	}
	if lookup := tools[[2]string{"search-route", "lookup"}]; lookup.Totals.Calls != 5 || lookup.Totals.Errors != 2 {
		t.Errorf("search-route/lookup = %+v", lookup)
	}

	// Name and tool filters reach the port.
	filtered, err := service.MCPAnalytics(MCPAnalyticsQuery{From: fixed, To: fixed + 7200, Granularity: "day", Name: "web-search", Tool: "fetch"})
	if err != nil {
		t.Fatalf("filtered query error: %v", err)
	}
	if len(filtered.Series) != 1 || filtered.Series[0].Name != "web-search" {
		t.Fatalf("filtered series = %+v", filtered.Series)
	}
	if len(filtered.ToolSeries) != 1 || filtered.ToolSeries[0].Tool != "fetch" {
		t.Fatalf("filtered tool_series = %+v", filtered.ToolSeries)
	}

	// Missing port behaves like a disabled store.
	disabled := NewAdminService(Ports{})
	empty, err := disabled.MCPAnalytics(MCPAnalyticsQuery{From: fixed, To: fixed + 7200, Granularity: "day"})
	if err != nil {
		t.Fatalf("disabled store error: %v", err)
	}
	if len(empty.Series) != 0 || len(empty.ToolSeries) != 0 {
		t.Errorf("disabled store result = %+v", empty)
	}

	// Port errors pass through.
	errService := NewAdminService(Ports{
		MCPAnalytics: func(int64, int64, string, string, string) ([]observestats.MCPBucketRow, []observestats.MCPToolBucketRow, error) {
			return nil, nil, errors.New("store down")
		},
	})
	_, err = errService.MCPAnalytics(MCPAnalyticsQuery{From: fixed, To: fixed + 7200, Granularity: "day"})
	if err == nil || err.Error() != "store down" {
		t.Fatalf("port error = %v", err)
	}
}

// TestRequestLogQueriesMCPSplitRouting: with the split MCP stream configured
// (request_log.mcp_split on → MCPRequestLogDirectory port set), the query port
// routes kind=mcp listings to the split stream's directory scan, pins every
// other listing to LLM rows (legacy kind=mcp rows still present in old
// requests- files stop polluting the default view and its facets), and detail
// lookups fall through to the split stream for ids that only live there.
func TestRequestLogQueriesMCPSplitRouting(t *testing.T) {
	reqDir, mcpDir := t.TempDir(), t.TempDir()
	llmLine := `{"ts":"2026-09-18T10:00:00Z","request_id":"llm-1","called_model":"glm-5.3","provider":"zhipu","status":200}`
	// A legacy mcp row written before the split was enabled: it stays on disk
	// in the requests- stream but must leave the default listing + facets.
	legacyMcpLine := `{"ts":"2026-09-18T09:00:00Z","request_id":"old-mcp","kind":"mcp","exposed":"zhipu-search","provider":"zhipu#2","status":200}`
	if err := os.WriteFile(filepath.Join(reqDir, "requests-20260918.log"), []byte(llmLine+"\n"+legacyMcpLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mcpLine := `{"ts":"2026-09-18T11:00:00Z","request_id":"mcp-1","kind":"mcp","exposed":"zhipu-search","provider":"zhipu#2","status":200,"request_body":"{}"}`
	if err := os.WriteFile(filepath.Join(mcpDir, "mcp-20260918.log"), []byte(mcpLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	reqIdx, err := requestlog.OpenIndex(reqDir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reqIdx.Close() })
	mcpIdx, err := requestlog.OpenIndex(mcpDir, requestlog.MCPFilePrefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mcpIdx.Close() })

	service := NewAdminService(Ports{
		RequestLogDirectory:    func() string { return reqDir },
		MCPRequestLogDirectory: func() string { return mcpDir },
		RequestLogIndex:        reqIdx,
		MCPRequestLogIndex:     mcpIdx,
	})
	queries := service.RequestLogQueries()
	if queries == nil {
		t.Fatal("RequestLogQueries = nil with the request log enabled")
	}

	// Default listing: LLM row only — the legacy mcp row is hidden.
	summaries, facets, err := queries.SummariesWithFacets(requestlog.Filter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].RequestID != "llm-1" {
		t.Fatalf("default summaries = %+v, want only llm-1", summaries)
	}
	if len(facets.Models) != 1 || facets.Models[0] != "glm-5.3" {
		t.Fatalf("default facets.Models = %v, want [glm-5.3] (no mcp server names)", facets.Models)
	}

	// kind=mcp: the split stream only (the legacy row is not served there).
	summaries, _, err = queries.SummariesWithFacets(requestlog.Filter{Kind: "mcp", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].RequestID != "mcp-1" || summaries[0].Kind != "mcp" {
		t.Fatalf("kind=mcp summaries = %+v, want the split-stream mcp-1 row", summaries)
	}

	// kind=llm: explicit LLM listing behaves like the default.
	summaries, _, err = queries.SummariesWithFacets(requestlog.Filter{Kind: "llm", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].RequestID != "llm-1" {
		t.Fatalf("kind=llm summaries = %+v, want llm-1", summaries)
	}

	// Detail: ids of both streams resolve (kind hints route directly).
	records, err := queries.Detail("llm-1", "")
	if err != nil || len(records) != 1 {
		t.Fatalf("detail llm-1 = (%+v, %v)", records, err)
	}
	records, err = queries.Detail("mcp-1", "")
	if err != nil || len(records) != 1 || records[0].RequestBody != "{}" {
		t.Fatalf("detail mcp-1 = (%+v, %v), want the split-stream record with body", records, err)
	}
	// The mcp hint resolves an MCP id that ALSO exists in the requests
	// stream (the pre-split era wrote mcp rows there): the hint wins —
	// the split stream is authoritative for MCP ids.
	dupMCP := `{"ts":"2026-09-18T08:00:00Z","request_id":"mcp-1","kind":"mcp","exposed":"stale","status":200}`
	if err := os.WriteFile(filepath.Join(reqDir, "requests-20260918.log"), []byte(llmLine+"\n"+legacyMcpLine+"\n"+dupMCP+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reqIdx.Sync(); err != nil {
		t.Fatal(err)
	}
	records, err = queries.Detail("mcp-1", "mcp")
	if err != nil || len(records) != 1 || records[0].RequestBody != "{}" {
		t.Fatalf("detail mcp-1 (hint) = (%+v, %v), want the split-stream record", records, err)
	}
}

// TestRequestLogQueriesWithoutSplitKeepsMixedSemantics: with the split off
// (no MCPRequestLogDirectory), the port keeps the historical semantics — the
// default listing serves every record in the requests- stream, mcp rows
// included (back-compat for deployments that never opt in).
func TestRequestLogQueriesWithoutSplitKeepsMixedSemantics(t *testing.T) {
	dir := t.TempDir()
	llmLine := `{"ts":"2026-09-18T10:00:00Z","request_id":"llm-1","called_model":"glm-5.3","provider":"zhipu","status":200}`
	mcpLine := `{"ts":"2026-09-18T11:00:00Z","request_id":"mcp-1","kind":"mcp","exposed":"zhipu-search","provider":"zhipu#2","status":200}`
	if err := os.WriteFile(filepath.Join(dir, "requests-20260918.log"), []byte(llmLine+"\n"+mcpLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	idx, err := requestlog.OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	service := NewAdminService(Ports{RequestLogDirectory: func() string { return dir }, RequestLogIndex: idx})
	queries := service.RequestLogQueries()
	summaries, facets, err := queries.SummariesWithFacets(requestlog.Filter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 2 {
		t.Fatalf("unsplit default summaries = %+v, want both rows", summaries)
	}
	if len(facets.Models) != 2 {
		t.Fatalf("unsplit facets.Models = %v, want both values", facets.Models)
	}
}
