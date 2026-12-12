package app

import (
	"encoding/json"
	"fmt"
	"math"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	obscounters "model-proxy/internal/observe/counters"
	observestats "model-proxy/internal/observe/stats"
	runtimestate "model-proxy/internal/runtime"
	"model-proxy/internal/testsyn"
	"model-proxy/internal/web"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// ---- stats_http_test.go ----

func TestAPIAnalyticsUsesCatalogThenDetachedOverride(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var catalogRequests atomic.Int32
	priceServer := httptest.NewServer(http.HandlerFunc(func(
		response http.ResponseWriter,
		request *http.Request,
	) {
		catalogRequests.Add(1)
		response.Header().Set("ETag", `"prices-v1"`)
		response.WriteHeader(http.StatusOK)
		_, _ = response.Write([]byte(pricingIntegrationFixture))
	}))
	defer priceServer.Close()

	p := &Proxy{
		generationState: generationState{
			cfg: &configdomain.Config{Pricing: configdomain.PricingConfig{
				Enabled:   true,
				TTL:       "24h",
				SourceURL: priceServer.URL,
			}},
		},
		processServices: processServices{
			metrics:   obscounters.NewMetricsStore(),
			tokens:    obscounters.NewTokenCounter(),
			stats:     newTestStatsStore(t),
			lifecycle: runtimestate.NewLifecycle(),
		},
		// The request path reads the pricing snapshot and never fetches
		// (pricingSnapshot): the catalog arrives through the background
		// refresh, which the lifecycle owns.
		pricingLoader: catalog.EnsureFreshPricing,
	}
	t.Cleanup(p.Close)
	p.initPricing()
	testsyn.WaitUntil(t, "the pricing catalog to load from the stub", func() bool {
		_, ok := p.pricingSnapshot().Lookup("glm-4.6")
		return ok
	})
	minute := time.Now().Unix() / 60 * 60
	if err := p.stats.Flush(minute, map[observestats.Key]observestats.Counters{
		{Provider: "zhipu", Model: "glm-4.6"}: {
			Requests: 1, Input: 1_000_000, Output: 500_000,
			CacheRead: 200_000, CacheCreation: 100_000,
		},
	}); err != nil {
		t.Fatal(err)
	}

	web := NewWebServer(p, "test-config.yaml")
	mux := http.NewServeMux()
	web.Register(mux)
	readCost := func() (pointCost, totalCost float64, priced, covered bool) {
		t.Helper()
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(
			recorder,
			httptest.NewRequest("GET", "/api/analytics?granularity=day", nil),
		)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status=%d want 200; body=%s", recorder.Code, recorder.Body.String())
		}
		var response struct {
			Series []struct {
				Points []struct {
					Cost   *float64 `json:"cost"`
					Priced bool     `json:"priced"`
				} `json:"points"`
			} `json:"series"`
			Totals struct {
				Cost *float64 `json:"cost"`
			} `json:"totals"`
			PriceCoverage struct {
				Priced []struct {
					Provider string `json:"provider"`
					Model    string `json:"model"`
				} `json:"priced"`
			} `json:"price_coverage"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if len(response.Series) != 1 || len(response.Series[0].Points) != 1 {
			t.Fatalf("analytics series = %+v", response.Series)
		}
		point := response.Series[0].Points[0]
		if point.Cost == nil || response.Totals.Cost == nil {
			t.Fatalf("priced response has nil cost: %+v", response)
		}
		for _, pm := range response.PriceCoverage.Priced {
			covered = covered || pm.Model == "glm-4.6"
		}
		return *point.Cost, *response.Totals.Cost, point.Priced, covered
	}

	pointCost, totalCost, priced, covered := readCost()
	if pointCost < 1.839999 || pointCost > 1.840001 ||
		totalCost < 1.839999 || totalCost > 1.840001 || !priced || !covered {
		t.Errorf(
			"catalog pricing = point=%v total=%v priced=%v covered=%v, want 1.84/1.84/true/true",
			pointCost, totalCost, priced, covered,
		)
	}

	p.mu.Lock()
	nextConfig := *p.cfg
	nextConfig.Prices = map[string]configdomain.PriceConfig{
		"glm-4.6": {Input: 2, Output: 4, CacheRead: 0.5, CacheWrite: 1},
	}
	p.cfg = &nextConfig
	p.mu.Unlock()
	pointCost, totalCost, priced, covered = readCost()
	if pointCost < 4.199999 || pointCost > 4.200001 ||
		totalCost < 4.199999 || totalCost > 4.200001 || !priced || !covered {
		t.Errorf(
			"override pricing = point=%v total=%v priced=%v covered=%v, want 4.2/4.2/true/true",
			pointCost, totalCost, priced, covered,
		)
	}
	if got := catalogRequests.Load(); got != 1 {
		t.Errorf("catalog requests = %d, want one cached refresh", got)
	}
}

// TestAPIMCPAnalyticsHandler pins the persisted MCP analytics endpoint:
// bucketed reads, name grouping, calls/errors totals, weighted-average
// latency, last_call_at max, name/tool filters, and the per-tool dimension.
// A disabled stats store fails closed rather than returning empty buckets.
func TestAPIMCPAnalyticsHandler(t *testing.T) {
	p := &Proxy{
		processServices: processServices{
			metrics: obscounters.NewMetricsStore(),
			stats:   newTestStatsStore(t),
		},
	}
	base := time.Date(2026, 9, 20, 0, 0, 0, 0, time.Local).Unix()
	// Seed two servers and one route across two hours so day aggregation folds
	// them into one bucket per (kind, name).
	if err := p.stats.FlushMCPBuckets(base, []observestats.MCPBucketDelta{
		{Name: "web-search", Kind: observestats.MCPKindServer, Calls: 2, Errors: 1, LatencyMsSum: 200, LastCallAt: base + 10},
		{Name: "exa", Kind: observestats.MCPKindServer, Calls: 3, Errors: 0, LatencyMsSum: 900, LastCallAt: base + 20},
		{Name: "search-route", Kind: observestats.MCPKindRoute, Calls: 5, Errors: 2, LatencyMsSum: 1000, LastCallAt: base + 30},
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.stats.FlushMCPBuckets(base+3600, []observestats.MCPBucketDelta{
		{Name: "web-search", Kind: observestats.MCPKindServer, Calls: 4, Errors: 0, LatencyMsSum: 800, LastCallAt: base + 3700},
		{Name: "exa", Kind: observestats.MCPKindServer, Calls: 1, Errors: 1, LatencyMsSum: 100, LastCallAt: base + 3800},
	}); err != nil {
		t.Fatal(err)
	}
	// Per-tool rows across the same window.
	if err := p.stats.FlushMCPToolBuckets(base, []observestats.MCPToolBucketDelta{
		{Name: "web-search", Tool: "search", Kind: observestats.MCPKindServer, Calls: 2, Errors: 1, LatencyMsSum: 200, LastCallAt: base + 10},
		{Name: "web-search", Tool: "fetch", Kind: observestats.MCPKindServer, Calls: 1, Errors: 0, LatencyMsSum: 100, LastCallAt: base + 40},
		{Name: "search-route", Tool: "lookup", Kind: observestats.MCPKindRoute, Calls: 5, Errors: 2, LatencyMsSum: 1000, LastCallAt: base + 30},
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.stats.FlushMCPToolBuckets(base+3600, []observestats.MCPToolBucketDelta{
		{Name: "web-search", Tool: "search", Kind: observestats.MCPKindServer, Calls: 4, Errors: 0, LatencyMsSum: 800, LastCallAt: base + 3700},
	}); err != nil {
		t.Fatal(err)
	}

	w := NewWebServer(p, "test-config.yaml")
	mux := http.NewServeMux()
	w.Register(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/mcp/analytics?from=%d&to=%d&granularity=day", base, base+7200),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", rec.Code, rec.Body.String())
	}
	var got web.MCPAnalyticsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, rec.Body.String())
	}
	if got.Granularity != "day" {
		t.Errorf("granularity = %q, want day", got.Granularity)
	}
	byName := map[string]web.MCPAnalyticsSeries{}
	for _, s := range got.Series {
		byName[s.Name] = s
	}
	if len(byName) != 3 {
		t.Fatalf("series = %+v", got.Series)
	}
	ws := byName["web-search"]
	if len(ws.Points) != 1 || ws.Points[0].Calls != 6 || ws.Points[0].Errors != 1 {
		t.Errorf("web-search point = %+v", ws.Points)
	}
	// weighted avg = (200+800) / (2+4) = 166.666...
	if ws.Totals.Calls != 6 || ws.Totals.Errors != 1 || math.Abs(ws.Totals.AvgLatencyMs-1000.0/6.0) > 1e-9 || ws.Totals.LastCallAt != base+3700 {
		t.Errorf("web-search totals = %+v", ws.Totals)
	}
	exa := byName["exa"]
	if exa.Totals.Calls != 4 || exa.Totals.Errors != 1 || exa.Totals.LastCallAt != base+3800 {
		t.Errorf("exa totals = %+v", exa.Totals)
	}
	rt := byName["search-route"]
	if rt.Totals.Calls != 5 || rt.Totals.Errors != 2 || rt.Totals.LastCallAt != base+30 {
		t.Errorf("search-route totals = %+v", rt.Totals)
	}

	// Per-tool dimension groups by (name, tool).
	tools := map[[2]string]web.MCPToolAnalyticsSeries{}
	for _, s := range got.ToolSeries {
		tools[[2]string{s.Name, s.Tool}] = s
	}
	if len(tools) != 3 {
		t.Fatalf("tool_series = %+v", got.ToolSeries)
	}
	search := tools[[2]string{"web-search", "search"}]
	if len(search.Points) != 1 || search.Points[0].Calls != 6 || search.Points[0].Errors != 1 || search.Totals.Calls != 6 || search.Totals.Errors != 1 || search.Totals.LastCallAt != base+3700 {
		t.Errorf("web-search/search = %+v", search)
	}
	if math.Abs(search.Totals.AvgLatencyMs-1000.0/6.0) > 1e-9 {
		t.Errorf("web-search/search avg = %v", search.Totals.AvgLatencyMs)
	}
	if fetch := tools[[2]string{"web-search", "fetch"}]; fetch.Totals.Calls != 1 || fetch.Totals.LastCallAt != base+40 {
		t.Errorf("web-search/fetch = %+v", fetch)
	}
	if lookup := tools[[2]string{"search-route", "lookup"}]; lookup.Totals.Calls != 5 || lookup.Totals.Errors != 2 {
		t.Errorf("search-route/lookup = %+v", lookup)
	}

	// Tool filter isolates one tool.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/mcp/analytics?from=%d&to=%d&granularity=day&tool=lookup", base, base+7200),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("tool filter status=%d", rec.Code)
	}
	got = web.MCPAnalyticsResult{}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.ToolSeries) != 1 || got.ToolSeries[0].Tool != "lookup" {
		t.Errorf("tool filter tool_series = %+v", got.ToolSeries)
	}

	// Name filter isolates one server.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/mcp/analytics?from=%d&to=%d&granularity=day&name=web-search", base, base+7200),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("name filter status=%d", rec.Code)
	}
	got = web.MCPAnalyticsResult{}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Series) != 1 || got.Series[0].Name != "web-search" {
		t.Errorf("name filter series = %+v", got.Series)
	}

	// Disabled stats store: fail-closed 500.
	p.processServices.stats = nil
	w = NewWebServer(p, "test-config.yaml")
	mux = http.NewServeMux()
	w.Register(mux)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/mcp/analytics?from=1&to=2", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("nil stats store status=%d want 500; body=%s", rec.Code, rec.Body.String())
	}
}

// TestAPIMCPAnalyticsFromZeroIncludesMCPHistoryPredatingLLM: the from=0
// (all-time) anchor for /api/mcp/analytics spans ALL persisted bucket tables.
// When MCP usage predates the first LLM bucket, the LLM-only StatsSince clamp
// silently dropped the older MCP history from the all-time view — the
// earliest MCP bucket fell outside the clamped window. LLM-side anchoring is
// unchanged (EarliestMinute still reports the LLM tables' own oldest minute).
func TestAPIMCPAnalyticsFromZeroIncludesMCPHistoryPredatingLLM(t *testing.T) {
	p := &Proxy{
		processServices: processServices{
			metrics: obscounters.NewMetricsStore(),
			stats:   newTestStatsStore(t),
		},
	}
	base := time.Date(2026, 9, 20, 0, 0, 0, 0, time.Local).Unix()
	early := base - 5*24*3600 // MCP usage five days before the first LLM usage
	if err := p.stats.FlushMCPBuckets(early, []observestats.MCPBucketDelta{
		{Name: "web-search", Kind: observestats.MCPKindServer, Calls: 2, Errors: 1, LatencyMsSum: 200, LastCallAt: early + 10},
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.stats.Flush(base, map[observestats.Key]observestats.Counters{
		{Provider: "zhipu", Model: "glm-5"}: {Requests: 1},
	}); err != nil {
		t.Fatal(err)
	}
	// LLM-side anchor keeps its own semantics: the oldest LLM bucket.
	if got := p.stats.EarliestMinute(); got != base {
		t.Fatalf("EarliestMinute = %d, want %d (LLM tables only)", got, base)
	}

	w := NewWebServer(p, "test-config.yaml")
	mux := http.NewServeMux()
	w.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/mcp/analytics?from=0&to=%d&granularity=minute", base+60),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", rec.Code, rec.Body.String())
	}
	var got web.MCPAnalyticsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, rec.Body.String())
	}
	// The all-time window clamps to the OLDEST persisted bucket — the early
	// MCP minute, not the newer first LLM bucket.
	if got.From != early {
		t.Fatalf("clamped from = %d, want %d (the oldest MCP bucket)", got.From, early)
	}
	if len(got.Series) != 1 || got.Series[0].Name != "web-search" {
		t.Fatalf("series = %+v", got.Series)
	}
	ws := got.Series[0]
	if len(ws.Points) != 1 || ws.Points[0].Ts != early || ws.Points[0].Calls != 2 {
		t.Fatalf("web-search points = %+v, want one point at ts=%d with 2 calls", ws.Points, early)
	}
	if ws.Totals.Calls != 2 || ws.Totals.Errors != 1 {
		t.Fatalf("web-search totals = %+v", ws.Totals)
	}
}

// ---- stats_test_support_test.go ----

// openTestStatsStore is the app package's single stats-store fixture: opens
// with the given retention, fails the test on error, and closes via Cleanup
// (Close is idempotent, so tests that reopen the same path after an explicit
// Close are unaffected). It replaces the former openRuntimeStatsStore twin.
func openTestStatsStore(t *testing.T, path string, retention time.Duration) *observestats.Store {
	t.Helper()
	ss, err := observestats.Open(observestats.Options{Path: path, Retention: retention})
	if err != nil {
		t.Fatalf("open stats store: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	return ss
}

// newTestStatsStore opens a fresh observestats.Store in a temp dir with no retention.
func newTestStatsStore(t *testing.T) *observestats.Store {
	t.Helper()
	return openTestStatsStore(t, filepath.Join(t.TempDir(), "stats.db"), 0)
}
