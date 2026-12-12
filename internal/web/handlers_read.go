package web

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"model-proxy/internal/catalog"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
)

// normalizeGranularity defaults empty to "day" and rejects values outside the
// closed set shared by the analytics-style read endpoints.
func normalizeGranularity(g string) (string, bool) {
	if g == "" {
		return "day", true
	}
	switch g {
	case "minute", "hour", "day", "week", "month":
		return g, true
	}
	return "", false
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	v := s.reads.Dashboard(time.Now())
	// credential_alerts: nil renders as null, matching the absent-warnings
	// convention; the UI treats null and [] identically.
	writeJSON(w, http.StatusOK, map[string]any{"uptime": v.Uptime, "version": s.version, "listen": v.Listen, "health": v.Health, "model_locks": v.ModelLocks, "quota": v.Quota, "schedule": v.Schedule, "counters": v.Counters, "warnings": v.Warnings, "credential_alerts": v.CredentialAlerts, "credential_store": v.CredentialStore})
}

// handleSessions serves GET /api/sessions: per-session aggregates (span,
// requests/errors, providers/models, token totals, equivalent USD cost). The
// index path aggregates each kept session over its whole retained history
// (the same rows /api/requests?session= lists); the no-index scan fallback
// keeps a bounded newest-records window. Requires request_log to be enabled.
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	queries := s.reads.RequestLogQueries()
	if queries == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "sessions": []any{}})
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 200 {
		limit = 200
	}
	// Same cost path as analytics: config overrides first, then the cached
	// catalog, then the provider alias; unpriced
	// models contribute nothing.
	snapshot := s.reads.Pricing()
	costOf := func(provider, model string, usage requestlog.Usage) float64 {
		entry, ok := catalog.ResolveAliasedPrice(snapshot.Overrides, snapshot.Catalog, snapshot.Aliases, provider, model)
		if !ok {
			return 0
		}
		return catalog.ComputeCost(usage.Input, usage.Output, usage.CacheRead, usage.CacheCreation, entry)
	}
	sessions, err := queries.SessionSummaries(limit, costOf)
	if err != nil {
		// The underlying error may embed local paths; log it server-side and
		// return only a generic message to the client.
		log.Printf("web: session summary failed: %v", err)
		writeJSONErr(w, http.StatusInternalServerError, "failed to list sessions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "sessions": sessions})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	p := ""
	if s.logFile != nil {
		p = s.logFile()
	}
	if p == "" {
		p = s.reads.LogFile()
	}
	if p == "" {
		writeJSONErr(w, http.StatusNotFound, "no log_file configured")
		return
	}
	n := 200
	if q := r.URL.Query().Get("tail"); q != "" {
		if v, err := strconv.Atoi(q); err == nil && v > 0 {
			n = v
		}
	}
	if n > 1000 {
		n = 1000
	}
	lines, err := tailFile(p, n)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lines": lines})
}

func (s *Server) handleMCPSurface(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.reads.MCPSurface())
}

// handleMCPAnalytics serves GET /api/mcp/analytics: persisted MCP usage
// buckets grouped by exposed name, plus the per-tool dimension in
// tool_series. Defaults match /api/analytics (window = last 30 days,
// granularity = day); from=0 clamps to the oldest persisted bucket so the
// UI's all-time anchor matches the real window. Invalid granularity, an
// unparseable from/to, or from > to is a 400 (same fail-closed selector
// contract as /api/tokens — a malformed selector must not silently widen or
// narrow the reported window); a disabled stats store or store error is
// fail-closed with a clear message.
func (s *Server) handleMCPAnalytics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	now := time.Now()
	from, to := now.Add(-30*24*time.Hour).Unix(), now.Unix()
	if v := q.Get("from"); v != "" {
		n, ok := parseStatsTime(v)
		if !ok {
			writeBadTimeBound(w, errBadFrom)
			return
		}
		from = n
	}
	if v := q.Get("to"); v != "" {
		n, ok := parseStatsTime(v)
		if !ok {
			writeBadTimeBound(w, errBadTo)
			return
		}
		to = n
	}
	if from > to {
		writeJSONErr(w, http.StatusBadRequest, "from must be <= to")
		return
	}
	if from == 0 {
		earliest := s.reads.StatsSince()
		// The all-time anchor for MCP analytics spans ALL persisted bucket
		// tables: MCP usage can predate the first LLM bucket, and clamping
		// to the LLM-only StatsSince would silently drop that older MCP
		// history.
		if v := s.reads.MCPStatsSince(); v > 0 && (earliest == 0 || v < earliest) {
			earliest = v
		}
		if earliest > 0 {
			from = earliest
		}
	}
	g := q.Get("granularity")
	g, ok := normalizeGranularity(g)
	if !ok {
		writeJSONErr(w, http.StatusBadRequest, "granularity must be minute, hour, day, week or month")
		return
	}
	result, err := s.reads.MCPAnalytics(MCPAnalyticsQuery{
		From:        from,
		To:          to,
		Granularity: g,
		Name:        q.Get("name"),
		Tool:        q.Get("tool"),
	})
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "mcp analytics query: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleMCPTest runs the MCP handshake against one server (POST
// /api/mcp/test {"name": "..."}). Unknown names are a client error; a failed
// handshake is a 200 with ok:false (the UI renders the reason inline).
func (s *Server) handleMCPTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
		writeJSONErr(w, http.StatusBadRequest, "mcp test: name is required")
		return
	}
	result, err := s.commands.ProbeMCP(r.Context(), req.Name)
	if err != nil {
		writePortErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleRequestsList(w http.ResponseWriter, r *http.Request) {
	queries := s.reads.RequestLogQueries()
	if queries == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "records": []any{}, "facets": requestlog.Facets{Providers: []string{}, Models: []string{}, Agents: []string{}, ProviderModels: map[string][]string{}}})
		return
	}
	q := r.URL.Query()
	f := requestlog.Filter{Model: q.Get("model"), Provider: q.Get("provider"), Agent: q.Get("agent"), Session: q.Get("session"), ErrorsOnly: q.Get("errors") != "", Limit: 100}
	if v := q.Get("kind"); v == "mcp" || v == "llm" {
		f.Kind = v
	}
	if v := q.Get("status"); v != "" {
		if n, e := strconv.Atoi(v); e == nil {
			f.Status = n
		}
	}
	if v := q.Get("limit"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			f.Limit = n
		}
	}
	if f.Limit > 1000 {
		f.Limit = 1000
	}
	// from/to are fail-closed selectors (the /api/tokens contract): an
	// unparseable bound must not silently widen the window into an unbounded
	// scan of the whole request log.
	if v := q.Get("from"); v != "" {
		n, ok := parseStatsTime(v)
		if !ok {
			writeBadTimeBound(w, errBadFrom)
			return
		}
		f.From = time.Unix(n, 0)
	}
	if v := q.Get("to"); v != "" {
		n, ok := parseStatsTime(v)
		if !ok {
			writeBadTimeBound(w, errBadTo)
			return
		}
		f.To = time.Unix(n, 0)
	}
	f.UsageOnly = true
	records, facets, err := queries.SummariesWithFacets(f)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "request query: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "records": records, "facets": facets})
}

func (s *Server) handleRequestDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/requests/"), "/")
	// kind is the caller's stream hint (mcp rows drill the split stream
	// directly; see RequestLogQueries.Detail).
	detailStream := ""
	if v := r.URL.Query().Get("kind"); v == "mcp" || v == "llm" {
		detailStream = v
	}
	queries := s.reads.RequestLogQueries()
	if queries == nil || id == "" {
		writeJSONErr(w, http.StatusNotFound, "request logging is off or no id given")
		return
	}
	records, err := queries.Detail(id, detailStream)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "request query: "+err.Error())
		return
	}
	if len(records) == 0 {
		writeJSONErr(w, http.StatusNotFound, "no record for request id "+id)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": records})
}

func (s *Server) handleAccountsList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"providers": s.reads.Accounts()})
}

// handleModels serves GET /api/models: the startup protocol probe's
// per-provider model capability matrix (see docs/web-api.md). The read port
// already projects a detached snapshot with verdict strings; the disabled and
// unprobed maps are normalized to non-nil objects so every Reads
// implementation marshals the documented {"disabled":{},"unprobed":{}} shape.
func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	document := s.reads.ModelsDocument()
	if document.Disabled == nil {
		document.Disabled = map[string][]string{}
	}
	if document.Unprobed == nil {
		document.Unprobed = map[string][]string{}
	}
	writeJSON(w, http.StatusOK, document)
}

// handleTokens serves GET /api/tokens. With no params it returns the
// cumulative provider/model token counters plus the agent-dimension breakdown
// over the same in-memory since-daemon-start window (both reset by
// POST /api/tokens/reset). Passing ?from=&to= (unix seconds or RFC3339, same
// parser as /api/stats; either bound may be omitted) switches to aggregating
// persisted minute buckets instead.
//
// Boundary semantics (storage is minute-aligned): from truncates DOWN to the
// minute boundary so the whole boundary minute counts; a to inside a minute
// includes that minute's bucket (bucket start <= to). Windowed views cover
// completed persisted minutes only — sub-minute live counters appear only in
// the cumulative view. Fail-closed validation: an unparseable from/to or
// from > to is a 400.
func (s *Server) handleTokens(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fromStr, toStr := q.Get("from"), q.Get("to")
	var from, to int64
	if fromStr != "" {
		n, ok := parseStatsTime(fromStr)
		if !ok {
			writeBadTimeBound(w, errBadFrom)
			return
		}
		from = n / 60 * 60
	}
	if toStr != "" {
		n, ok := parseStatsTime(toStr)
		if !ok {
			writeBadTimeBound(w, errBadTo)
			return
		}
		to = n
	}
	if from > 0 && to > 0 && from > to {
		writeJSONErr(w, http.StatusBadRequest, "from must be <= to")
		return
	}
	// Storage is minute-aligned, so a to inside a minute selects exactly the
	// buckets of its minute floor. Querying with the floor makes every tick of
	// a sliding "…→now" range within one minute the same range, which the
	// stats store answers from its memo until the next flush; the response
	// still echoes the requested to. A floor of 0 would read as "unbounded",
	// so a to below one minute is passed through as-is.
	queryTo := to
	if floor := to / 60 * 60; floor > 0 {
		queryTo = floor
	}
	usage, err := s.reads.Tokens(from, queryTo)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "token usage query: "+err.Error())
		return
	}
	agents, err := s.reads.Agents(from, queryTo)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "agent usage query: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"usage": usage, "agents": agents, "since": s.reads.StatsSince(),
		"from": from, "to": to,
	})
}

// handleStats serves GET /api/stats. from/to are fail-closed selectors: an
// unparseable bound is a 400, never a silently kept default window.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	from, to, err := statsWindow(r.URL.Query(), time.Hour)
	if err != nil {
		writeBadTimeBound(w, err)
		return
	}
	bucket := observestats.NormalizeBucket(r.URL.Query().Get("bucket"))
	bs, err := s.reads.Stats(StatsQuery{From: from, To: to, Provider: r.URL.Query().Get("provider"), Model: r.URL.Query().Get("model"), BucketSecs: bucket})
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "stats query: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "bucket": bucket, "buckets": bs})
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	from, to, err := statsWindow(r.URL.Query(), time.Hour)
	if err != nil {
		writeBadTimeBound(w, err)
		return
	}
	bucket := observestats.NormalizeBucket(r.URL.Query().Get("bucket"))
	bs, err := s.reads.AgentStats(AgentStatsQuery{From: from, To: to, Agent: r.URL.Query().Get("agent"), Provider: r.URL.Query().Get("provider"), Model: r.URL.Query().Get("model"), BucketSecs: bucket})
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "agent stats query: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "bucket": bucket, "buckets": bs})
}

func (s *Server) handlePinList(w http.ResponseWriter, _ *http.Request) {
	pins := s.reads.Pins()
	out := make([]map[string]any, 0, len(pins))
	for _, p := range pins {
		expires := ""
		if !p.ExpiresAt.IsZero() {
			expires = p.ExpiresAt.UTC().Format(time.RFC3339)
		}
		out = append(out, map[string]any{"route": p.Route, "provider": p.Provider, "expires_at": expires})
	}
	writeJSON(w, http.StatusOK, map[string]any{"pins": out})
}

func (s *Server) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to, err := statsWindow(q, 30*24*time.Hour)
	if err != nil {
		writeBadTimeBound(w, err)
		return
	}
	// from=0 is the "all time" sentinel: clamp the window to the oldest
	// persisted bucket so the echoed from (the chart's grid anchor) covers
	// real history instead of epoch→now — decades of empty past also poison
	// the client's span-based granularity gating. No stats store (or an empty
	// one) keeps 0: the response simply has no series.
	if from == 0 {
		if earliest := s.reads.StatsSince(); earliest > 0 {
			from = earliest
		}
	}
	g := q.Get("granularity")
	g, ok := normalizeGranularity(g)
	if !ok {
		writeJSONErr(w, http.StatusBadRequest, "granularity must be minute, hour, day, week or month")
		return
	}
	by := q.Get("by")
	if by == "" {
		by = "model"
	}
	if by != "model" && by != "agent" {
		writeJSONErr(w, http.StatusBadRequest, "by must be model or agent")
		return
	}
	query := AnalyticsQuery{From: from, To: to, Provider: q.Get("provider"), Model: q.Get("model"), Agent: q.Get("agent"), Granularity: g, By: by}
	bs, err := s.reads.Analytics(query)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "analytics query: "+err.Error())
		return
	}
	// The derived metrics (tokens totals, tok/s, cache hit, err%, weighted
	// averages, equivalent cost) come from analytics_project.go — the
	// single server-side definition, folded identically for the window
	// totals, the compare window and each series.
	prices := s.reads.Pricing()
	seriesOut := groupAnalytics(bs, by, prices.Overrides, prices.Catalog, prices.Aliases)
	totals := foldAnalyticsTotals(bs, prices.Overrides, prices.Catalog, prices.Aliases)
	priced, unpriced := map[providerModelPair]bool{}, map[providerModelPair]bool{}
	for _, b := range bs {
		key := providerModelPair{Provider: b.Provider, Model: b.Model}
		if _, ok := catalog.ResolveAliasedPrice(prices.Overrides, prices.Catalog, prices.Aliases, b.Provider, b.Model); ok {
			priced[key] = true
		} else {
			unpriced[key] = true
		}
	}
	// Comparison window: the equal-length span immediately before `from`
	// (one minute earlier so the inclusive minute bounds never overlap). A
	// degenerate window (to <= from) has no previous span — compare is null
	// and the UI hides the deltas. It carries the same unified derived block
	// (embedded; the UI's Δ% chips read the identical fields) plus the
	// window bounds.
	// Comparison window: the equal-length span immediately before `from`
	// (one minute earlier so the inclusive minute bounds never overlap). A
	// degenerate window (to <= from) has no previous span — compare is null
	// and the UI hides the deltas. It carries the same unified derived block
	// (embedded) plus the window bounds.
	type compareWindow struct {
		From int64 `json:"from"`
		To   int64 `json:"to"`
		analyticsTotals
	}
	var compare *compareWindow
	if span := to - from; span > 0 {
		prevFrom, prevTo := from-span-60, from-60
		prev, err := s.reads.Analytics(AnalyticsQuery{From: prevFrom, To: prevTo, Provider: query.Provider, Model: query.Model, Agent: query.Agent, Granularity: g, By: by})
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, "analytics compare: "+err.Error())
			return
		}
		compare = &compareWindow{From: prevFrom, To: prevTo, analyticsTotals: foldAnalyticsTotals(prev, prices.Overrides, prices.Catalog, prices.Aliases)}
	}
	// Usage heatmap: a FIXED window of the last twelve WHOLE months plus the
	// current month-to-date (the 1st of the month 12 months back through
	// now — independent of the toolbar's from/to; it's the GitHub-style
	// contribution overview), read through the same Analytics port at day
	// granularity so provider/model/agent filtering and virtual-provider
	// exclusion behave identically. The cells fold through the same unified
	// Totals block; the agent facet feeds the toolbar's suggestions.
	now := time.Now()
	yearY, yearM, _ := now.Date()
	yearFrom := time.Date(yearY, yearM, 1, 0, 0, 0, 0, time.Local).AddDate(0, -12, 0).Unix()
	heatBuckets, err := s.reads.Analytics(AnalyticsQuery{From: yearFrom, To: now.Unix(), Provider: query.Provider, Model: query.Model, Agent: query.Agent, Granularity: "day", By: "model"})
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, "analytics heatmap: "+err.Error())
		return
	}
	agents := s.reads.AnalyticsAgentNames(query)
	if agents == nil {
		agents = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"granularity": g, "by": by, "from": from, "to": to, "series": seriesOut, "totals": totals, "compare": compare, "price_coverage": map[string]any{"priced": sortedProviderModels(priced), "unpriced": sortedProviderModels(unpriced)}, "heatmap": map[string]any{"from": yearFrom, "to": now.Unix(), "cells": analyticsYearCells(heatBuckets, prices.Overrides, prices.Catalog, prices.Aliases)}, "agents": agents})
}

func (s *Server) handleConfigGet(w http.ResponseWriter, _ *http.Request) {
	d, err := s.reads.ConfigDocument()
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, d)
}
