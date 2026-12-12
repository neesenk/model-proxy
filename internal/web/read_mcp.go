package web

import (
	"sort"

	observestats "model-proxy/internal/observe/stats"
)

// read_mcp.go — the /api/mcp read projection: config mcp:/mcp_routes: plus
// live session gauges, detached via the MCPState port. AdminService never
// touches the session table or reload-owned state directly — the composition
// root injects everything as plain values.

// MCPSurface projects the MCP gateway state into the read API DTO (sorted,
// non-nil slices for a stable JSON shape).
func (s *AdminService) MCPSurface() MCPSurface {
	var state MCPSurface
	if s.ports.MCPState != nil {
		state = s.ports.MCPState()
	}
	out := MCPSurface{
		Servers: make([]MCPServerInfo, len(state.Servers)),
		Routes:  make([]MCPRouteInfo, len(state.Routes)),
	}
	copy(out.Servers, state.Servers)
	sort.Slice(out.Servers, func(i, j int) bool { return out.Servers[i].Name < out.Servers[j].Name })
	for i, route := range state.Routes {
		targets := make([]MCPRouteTargetInfo, len(route.Targets))
		copy(targets, route.Targets)
		route.Targets = targets
		out.Routes[i] = route
	}
	sort.Slice(out.Routes, func(i, j int) bool { return out.Routes[i].Name < out.Routes[j].Name })
	return out
}

// MCPAnalytics projects persisted MCP usage buckets for the
// /api/mcp/analytics endpoint. Name/Tool are optional filters applied at the
// port; the store's QueryMCPBuckets validates granularity.
func (s *AdminService) MCPAnalytics(query MCPAnalyticsQuery) (MCPAnalyticsResult, error) {
	result := MCPAnalyticsResult{
		Granularity: query.Granularity,
		From:        query.From,
		To:          query.To,
		Series:      []MCPAnalyticsSeries{},
		ToolSeries:  []MCPToolAnalyticsSeries{},
	}
	var (
		rows     []observestats.MCPBucketRow
		toolRows []observestats.MCPToolBucketRow
		err      error
	)
	switch {
	case s.ports.MCPAnalytics != nil:
		rows, toolRows, err = s.ports.MCPAnalytics(query.From, query.To, query.Granularity, query.Name, query.Tool)
	case s.ports.Stats != nil:
		rows, toolRows, err = queryMCPAnalytics(s.ports.Stats, query.From, query.To, query.Granularity, query.Name, query.Tool)
	default:
		return result, nil
	}
	if err != nil {
		return result, err
	}
	// Group rows by exposed name, preserving a stable encounter order.
	type key struct{ name string }
	type group struct {
		points []MCPAnalyticsPoint
		calls  uint64
		errors uint64
		// latencyMsSum accumulates the bucket's raw latency sum for a precise
		// calls-weighted series average.
		latencyMsSum uint64
		lastCallAt   int64
	}
	groups := map[key]*group{}
	order := []key{}
	for _, r := range rows {
		k := key{name: r.Name}
		g, ok := groups[k]
		if !ok {
			g = &group{points: []MCPAnalyticsPoint{}}
			groups[k] = g
			order = append(order, k)
		}
		g.points = append(g.points, MCPAnalyticsPoint{
			Ts:           r.Bucket,
			Calls:        r.Calls,
			Errors:       r.Errors,
			AvgLatencyMs: r.AvgLatencyMs,
		})
		g.calls += r.Calls
		g.errors += r.Errors
		g.latencyMsSum += r.LatencyMsSum
		if r.LastCallAt > g.lastCallAt {
			g.lastCallAt = r.LastCallAt
		}
	}
	for _, k := range order {
		g := groups[k]
		avgLatency := 0.0
		if g.calls > 0 {
			avgLatency = float64(g.latencyMsSum) / float64(g.calls)
		}
		result.Series = append(result.Series, MCPAnalyticsSeries{
			Name:   k.name,
			Points: g.points,
			Totals: MCPAnalyticsTotals{
				Calls:        g.calls,
				Errors:       g.errors,
				AvgLatencyMs: avgLatency,
				LastCallAt:   g.lastCallAt,
			},
		})
	}
	// Same projection for the (name, tool) dimension.
	type toolKey struct {
		name string
		tool string
	}
	toolGroups := map[toolKey]*group{}
	toolOrder := []toolKey{}
	for _, r := range toolRows {
		k := toolKey{name: r.Name, tool: r.Tool}
		g, ok := toolGroups[k]
		if !ok {
			g = &group{points: []MCPAnalyticsPoint{}}
			toolGroups[k] = g
			toolOrder = append(toolOrder, k)
		}
		g.points = append(g.points, MCPAnalyticsPoint{
			Ts:           r.Bucket,
			Calls:        r.Calls,
			Errors:       r.Errors,
			AvgLatencyMs: r.AvgLatencyMs,
		})
		g.calls += r.Calls
		g.errors += r.Errors
		g.latencyMsSum += r.LatencyMsSum
		if r.LastCallAt > g.lastCallAt {
			g.lastCallAt = r.LastCallAt
		}
	}
	for _, k := range toolOrder {
		g := toolGroups[k]
		avgLatency := 0.0
		if g.calls > 0 {
			avgLatency = float64(g.latencyMsSum) / float64(g.calls)
		}
		result.ToolSeries = append(result.ToolSeries, MCPToolAnalyticsSeries{
			Name:   k.name,
			Tool:   k.tool,
			Points: g.points,
			Totals: MCPAnalyticsTotals{
				Calls:        g.calls,
				Errors:       g.errors,
				AvgLatencyMs: avgLatency,
				LastCallAt:   g.lastCallAt,
			},
		})
	}
	return result, nil
}

func queryMCPAnalytics(store *observestats.Store, from, to int64, granularity, name, tool string) ([]observestats.MCPBucketRow, []observestats.MCPToolBucketRow, error) {
	rows, err := store.QueryMCPBuckets(from, to, granularity)
	if err != nil {
		return nil, nil, err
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
	toolRows, err := store.QueryMCPToolBuckets(from, to, granularity)
	if err != nil {
		return nil, nil, err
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
}
