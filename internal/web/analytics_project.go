// Package analytics owns the unified derived-metric definitions projected
// over observestats buckets: tokens totals (four-bucket), tok/s decode
// speed, cache-hit rate, error rate, requests-weighted latency averages and
// equivalent payg cost. One authority — the same block is folded identically
// for window totals, the equal-length compare window and each series, and
// consumers (the web transport's /api/analytics, future CLI columns) read
// the fields instead of re-deriving formulas, so a metric can never drift
// per-view.
package web

import (
	"math"
	"sort"

	"model-proxy/internal/catalog"
	observestats "model-proxy/internal/observe/stats"
)

// analyticsTotals is the unified derived-metric block. Nullable fields use pointers:
// null means "no data" (no requests / no call time / nothing read / nothing
// priced), never a fabricated zero. Failovers/RateLimited429 are additive
// attempt counters (minute_buckets carries them; the agent dimension reads
// agent_buckets, which has no such columns — they stay zero there).
type analyticsTotals struct {
	Requests       uint64   `json:"requests"`
	Failovers      uint64   `json:"failovers"`
	RateLimited429 uint64   `json:"rate_limited_429"`
	Failures       uint64   `json:"failures"`
	ErrPct         *float64 `json:"err_pct"` // null when no requests
	Input          uint64   `json:"input"`
	Output         uint64   `json:"output"`
	CacheCreation  uint64   `json:"cache_creation"`
	CacheRead      uint64   `json:"cache_read"`
	Tokens         uint64   `json:"tokens"` // four-bucket total
	// FirstByteCount is the latency observations behind AvgLatencyMs and
	// AvgTtftMs (streamed answers; see observestats.Counters.FirstByteCount).
	FirstByteCount uint64   `json:"first_byte_count"`
	AvgLatencyMs   *float64 `json:"avg_latency_ms"` // sum / first_byte_count; null without a sample
	AvgTtftMs      *float64 `json:"avg_ttft_ms"`    // sum / first_byte_count; null without a sample
	TokSec         *float64 `json:"tok_sec"`        // output / generation-window seconds (streamed: duration−TTFT; bulk arrival: full call); null without call time
	CacheHitPct    *float64 `json:"cache_hit_pct"`  // reads / full prompt workload; null without reads
	Cost           *float64 `json:"cost"`           // nil when nothing in the window is priced
}

// analyticsPoint is one bucket's raw counters plus the same derived metrics, so the
// per-bucket view (trend charts) and the aggregate views share one set of
// definitions. Bucket-average fields keep the store's 0-baseline (the raw
// sums stay reconstructible); the rate fields carry the null semantics.
type analyticsPoint struct {
	Bucket         int64  `json:"bucket"`
	Requests       uint64 `json:"requests"`
	Failovers      uint64 `json:"failovers"`
	RateLimited429 uint64 `json:"rate_limited_429"`
	Failures       uint64 `json:"failures"`
	Input          uint64 `json:"input"`
	Output         uint64 `json:"output"`
	CacheCreation  uint64 `json:"cache_creation"`
	CacheRead      uint64 `json:"cache_read"`
	Tokens         uint64 `json:"tokens"`
	// FirstByteCount is the sample count behind AvgLatencyMs and AvgTtftMs:
	// client-side folds weight the averages by it, and a point with no count
	// has no first-byte average to plot.
	FirstByteCount uint64   `json:"first_byte_count"`
	AvgLatencyMs   float64  `json:"avg_latency_ms"`
	AvgTtftMs      float64  `json:"avg_ttft_ms"`
	AvgDurationMs  float64  `json:"avg_duration_ms"`
	TokSec         *float64 `json:"tok_sec"` // output / generation-window seconds (streamed: duration−TTFT; bulk arrival: full call); null without call time
	CacheHitPct    *float64 `json:"cache_hit_pct"`
	ErrPct         *float64 `json:"err_pct"`
	Cost           *float64 `json:"cost"`
	Priced         bool     `json:"priced"`
}

// analyticsSeries groups one (agent, provider, model) slice — the chart line and the
// leaderboard row — with the same analyticsTotals block folded over its own buckets.
type analyticsSeries struct {
	Agent    string           `json:"agent,omitempty"`
	Provider string           `json:"provider"`
	Model    string           `json:"model"`
	Points   []analyticsPoint `json:"points"`
	Totals   analyticsTotals  `json:"totals"`
}

// generationMs is the tok/s denominator for one bucket: the summed per-call
// generation windows (gen_ms_sum, classified at commit time via
// stats.GenerationWindowMs). A bucket with zero observed output tokens yields
// 0 so legacy persisted dead-stream buckets never fabricate 0.0 tok/s or
// dilute folded tok/s denominators.
func generationMs(b observestats.AnalyticsBucket) uint64 {
	if b.Output == 0 {
		return 0
	}
	return b.GenSum
}

// newAnalyticsPoint projects one store bucket into a analyticsPoint, pricing it with the same
// per-bucket path as foldAnalyticsTotals (unknown price → Cost nil, Priced false —
// never fabricated).
func newAnalyticsPoint(b observestats.AnalyticsBucket, overrides map[string]catalog.PriceOverride, priceCat *catalog.PriceCatalog, aliases map[string]string) analyticsPoint {
	p := analyticsPoint{
		Bucket: b.Bucket, Requests: b.Requests, Failovers: b.Failovers,
		RateLimited429: b.RateLimited429, Failures: b.Failures,
		Input: b.Input, Output: b.Output,
		CacheCreation: b.CacheCreation, CacheRead: b.CacheRead,
		Tokens:         b.Input + b.Output + b.CacheCreation + b.CacheRead,
		FirstByteCount: b.FirstByteCount,
		AvgLatencyMs:   b.AvgLatencyMs, AvgTtftMs: b.AvgTtftMs, AvgDurationMs: b.AvgDurationMs,
	}
	if genSec := float64(generationMs(b)) / 1000; genSec > 0 {
		tokSec := float64(b.Output) / genSec
		p.TokSec = &tokSec
	}
	if denom := b.Input + b.CacheCreation + b.CacheRead; denom > 0 {
		hit := float64(b.CacheRead) / float64(denom) * 100
		p.CacheHitPct = &hit
	}
	if b.Requests > 0 {
		errPct := float64(b.Failures) / float64(b.Requests) * 100
		p.ErrPct = &errPct
	}
	if entry, ok := catalog.ResolveAliasedPrice(overrides, priceCat, aliases, b.Provider, b.Model); ok {
		cost := catalog.ComputeCost(b.Input, b.Output, b.CacheRead, b.CacheCreation, entry)
		p.Cost, p.Priced = &cost, true
	}
	return p
}

// foldAnalyticsTotals folds one window of buckets into the unified derived-metric
// block. The latency/ttft averages divide by the first-byte sample count —
// folded like the sums — and round to one decimal (the same
// averageMilliseconds convention as the store's per-bucket projection).
func foldAnalyticsTotals(buckets []observestats.AnalyticsBucket, overrides map[string]catalog.PriceOverride, priceCat *catalog.PriceCatalog, aliases map[string]string) analyticsTotals {
	var t analyticsTotals
	var latencySum, ttftSum uint64
	var genSum uint64
	for _, b := range buckets {
		t.Requests += b.Requests
		t.Failovers += b.Failovers
		t.RateLimited429 += b.RateLimited429
		t.Failures += b.Failures
		t.Input += b.Input
		t.Output += b.Output
		t.CacheCreation += b.CacheCreation
		t.CacheRead += b.CacheRead
		latencySum += b.LatencySum
		ttftSum += b.TTFTSum
		t.FirstByteCount += b.FirstByteCount
		// Per-bucket windows (never a cross-bucket subtraction): the bulk
		// fallback is not linear, so each bucket classifies on its own sums.
		genSum += generationMs(b)
		if entry, ok := catalog.ResolveAliasedPrice(overrides, priceCat, aliases, b.Provider, b.Model); ok {
			x := catalog.ComputeCost(b.Input, b.Output, b.CacheRead, b.CacheCreation, entry)
			if t.Cost == nil {
				t.Cost = new(float64)
			}
			*t.Cost += x
		}
	}
	t.Tokens = t.Input + t.Output + t.CacheCreation + t.CacheRead
	if t.Requests > 0 {
		errPct := float64(t.Failures) / float64(t.Requests) * 100
		t.ErrPct = &errPct
	}
	// No first-byte sample in the window (buffered answers only) leaves the
	// averages null — no data is never a fabricated zero.
	if t.FirstByteCount > 0 {
		lat := math.Round(float64(latencySum)/float64(t.FirstByteCount)*10) / 10
		ttft := math.Round(float64(ttftSum)/float64(t.FirstByteCount)*10) / 10
		t.AvgLatencyMs, t.AvgTtftMs = &lat, &ttft
	}
	if genSec := float64(genSum) / 1000; genSec > 0 {
		tokSec := float64(t.Output) / genSec
		t.TokSec = &tokSec
	}
	if denom := t.Input + t.CacheCreation + t.CacheRead; denom > 0 {
		hit := float64(t.CacheRead) / float64(denom) * 100
		t.CacheHitPct = &hit
	}
	return t
}

// groupAnalytics folds buckets into per-(agent, provider, model) series (by="agent"
// keys by agent; anything else keys by provider+model), preserving the
// buckets' order of first appearance. Each series carries its own analyticsTotals
// block folded over exactly its buckets.
func groupAnalytics(buckets []observestats.AnalyticsBucket, by string, overrides map[string]catalog.PriceOverride, catalog *catalog.PriceCatalog, aliases map[string]string) []analyticsSeries {
	type key struct {
		agent, provider, model string
	}
	var order []key
	byKey := map[key]*analyticsSeries{}
	slices := map[key][]observestats.AnalyticsBucket{}
	for _, b := range buckets {
		k := key{provider: b.Provider, model: b.Model}
		if by == "agent" {
			k.agent = b.Agent
		}
		v := byKey[k]
		if v == nil {
			v = &analyticsSeries{Agent: b.Agent, Provider: b.Provider, Model: b.Model}
			byKey[k] = v
			order = append(order, k)
		}
		v.Points = append(v.Points, newAnalyticsPoint(b, overrides, catalog, aliases))
		slices[k] = append(slices[k], b)
	}
	out := make([]analyticsSeries, 0, len(order))
	for _, k := range order {
		s := *byKey[k]
		s.Totals = foldAnalyticsTotals(slices[k], overrides, catalog, aliases)
		out = append(out, s)
	}
	return out
}

// analyticsYearCell is one local-calendar day of the usage heatmap: the same unified
// analyticsTotals block folded over that day's buckets, so the day view and the
// series/window views can never disagree on a metric.
type analyticsYearCell struct {
	Day int64 `json:"day"` // unix seconds of the local-calendar midnight
	analyticsTotals
}

// analyticsYearCells folds day-granularity buckets (the store's calendar "day"
// bucketing — Bucket is the local midnight) into per-day cells, ascending,
// only days with buckets. The heatmap's fixed trailing-year window is the
// caller's concern; the fold itself works on any day-granularity set.
func analyticsYearCells(buckets []observestats.AnalyticsBucket, overrides map[string]catalog.PriceOverride, catalog *catalog.PriceCatalog, aliases map[string]string) []analyticsYearCell {
	groups := map[int64][]observestats.AnalyticsBucket{}
	for _, b := range buckets {
		groups[b.Bucket] = append(groups[b.Bucket], b)
	}
	days := make([]int64, 0, len(groups))
	for d := range groups {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })
	out := make([]analyticsYearCell, 0, len(days))
	for _, d := range days {
		out = append(out, analyticsYearCell{Day: d, analyticsTotals: foldAnalyticsTotals(groups[d], overrides, catalog, aliases)})
	}
	return out
}
