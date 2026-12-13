package web

import (
	"math"
	"testing"

	"model-proxy/internal/catalog"
	observestats "model-proxy/internal/observe/stats"
)

func almostEqual(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// orNaN renders a nullable metric for failure messages.
func orNaN(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}

var pricedCatalog = &catalog.PriceCatalog{ByModel: map[string]catalog.PriceEntry{
	"priced": {Prompt: .001, Completion: .002, CacheRead: .003, CacheWrite: .004},
}}

func TestFoldTotalsDerivesUnifiedMetrics(t *testing.T) {
	buckets := []observestats.AnalyticsBucket{
		// 2 requests, 4s call time (3.94s gen window), 10 in / 5 out / 2 read / 1 written.
		{Provider: "p", Model: "priced", Bucket: 100, Requests: 2, Failovers: 1, RateLimited429: 2, Input: 10, Output: 5, CacheRead: 2, CacheCreation: 1, LatencySum: 600, TTFTSum: 60, FirstByteCount: 2, DurationSum: 4000, GenSum: 3940},
		// 1 request, no duration, no tokens, 3 retried failovers.
		{Provider: "p", Model: "unpriced", Bucket: 200, Requests: 1, Failovers: 3, RateLimited429: 1},
	}
	got := foldAnalyticsTotals(buckets, nil, pricedCatalog, nil)
	// Attempt counters fold additively alongside the terminal failures.
	if got.Failovers != 4 || got.RateLimited429 != 3 {
		t.Errorf("attempt counters = %d/%d, want 4/3", got.Failovers, got.RateLimited429)
	}
	// Four-bucket tokens: 10+5+1+2 (priced) + 0 (unpriced).
	if got.Tokens != 18 {
		t.Errorf("Tokens = %d, want 18", got.Tokens)
	}
	// tok/s = 5 output over the 3.94s generation window (4s call time minus
	// the 60ms pre-first-token wait); latency/ttft over the 2 first-byte
	// samples — the request without a first byte contributes no sample
	// (600/2, 60/2); err% 0 with requests.
	if got.TokSec == nil || !almostEqual(*got.TokSec, 5.0/3.94) {
		t.Errorf("TokSec = %v, want 5/3.94", got.TokSec)
	}
	if got.AvgLatencyMs == nil || !almostEqual(*got.AvgLatencyMs, 300) || got.AvgTtftMs == nil || !almostEqual(*got.AvgTtftMs, 30) {
		t.Errorf("averages = %v/%v, want 300/30", got.AvgLatencyMs, got.AvgTtftMs)
	}
	if got.ErrPct == nil || *got.ErrPct != 0 {
		t.Errorf("ErrPct = %v, want non-null 0", got.ErrPct)
	}
	// Cache hit = 2 reads / (10+1+2) prompt tokens.
	if got.CacheHitPct == nil || !almostEqual(*got.CacheHitPct, 200.0/13) {
		t.Errorf("CacheHitPct = %v, want 2/13", got.CacheHitPct)
	}
	// Cost prices only the priced bucket (four-bucket, per-price).
	if got.Cost == nil || !almostEqual(*got.Cost, .03) {
		t.Errorf("Cost = %v, want 0.03", got.Cost)
	}
}

// TestFoldTotalsAveragesDivideByFirstByteSamples: the latency/ttft totals
// divide by the sample count, not requests — a buffered answer is a request
// and a duration but brings no first byte (2026-11-27: 118 non-stream calls
// of 55–100s raised every account's mean by 34–55%). Counts fold like the
// sums; a window with nothing to average yields null, never a fabricated
// zero.
func TestFoldTotalsAveragesDivideByFirstByteSamples(t *testing.T) {
	counted := foldAnalyticsTotals([]observestats.AnalyticsBucket{
		{Provider: "p", Model: "m", Requests: 3, LatencySum: 800, TTFTSum: 860, FirstByteCount: 2, DurationSum: 20000},
		{Provider: "p", Model: "m", Requests: 2, LatencySum: 1000, TTFTSum: 1100, FirstByteCount: 2, DurationSum: 9000},
	}, nil, nil, nil)
	if counted.Requests != 5 || counted.FirstByteCount != 4 || counted.AvgLatencyMs == nil || !almostEqual(*counted.AvgLatencyMs, 450) ||
		counted.AvgTtftMs == nil || !almostEqual(*counted.AvgTtftMs, 490) {
		t.Errorf("counted fold = requests %d samples %d lat %v ttft %v, want 5 / 4 / 450 / 490", counted.Requests, counted.FirstByteCount, orNaN(counted.AvgLatencyMs), orNaN(counted.AvgTtftMs))
	}

	// The upgrade window mixes pre-column rows (backfilled with their request
	// count) and counted ones: sums add, and so do the counts.
	mixed := foldAnalyticsTotals([]observestats.AnalyticsBucket{
		{Requests: 4, LatencySum: 1000, TTFTSum: 2000, FirstByteCount: 4},
		{Requests: 5, LatencySum: 1800, TTFTSum: 1960, FirstByteCount: 4},
	}, nil, nil, nil)
	if mixed.AvgLatencyMs == nil || !almostEqual(*mixed.AvgLatencyMs, 350) || mixed.AvgTtftMs == nil || !almostEqual(*mixed.AvgTtftMs, 495) {
		t.Errorf("mixed fold = lat %v ttft %v, want 350 / 495", orNaN(mixed.AvgLatencyMs), orNaN(mixed.AvgTtftMs))
	}

	// Buffered-only window: requests and gen durations exist, no first byte.
	buffered := foldAnalyticsTotals([]observestats.AnalyticsBucket{{Requests: 5, DurationSum: 9000, GenSum: 9000, Output: 10}}, nil, nil, nil)
	if buffered.Requests != 5 || buffered.AvgLatencyMs != nil || buffered.AvgTtftMs != nil || buffered.TokSec == nil {
		t.Errorf("buffered-only fold = %+v, want requests and tok/s but null first-byte averages", buffered)
	}

	// Per-point: the sample count rides the point alongside the store's
	// bucket averages so client-side folds can weight by it.
	point := newAnalyticsPoint(observestats.AnalyticsBucket{Requests: 3, LatencySum: 800, TTFTSum: 860, FirstByteCount: 2, AvgLatencyMs: 400, AvgTtftMs: 430}, nil, nil, nil)
	if point.FirstByteCount != 2 || point.AvgLatencyMs != 400 || point.AvgTtftMs != 430 {
		t.Errorf("point = samples %d lat %.1f ttft %.1f, want 2 / 400 / 430", point.FirstByteCount, point.AvgLatencyMs, point.AvgTtftMs)
	}
}

func TestFoldTotalsNullsMeanNoData(t *testing.T) {
	empty := foldAnalyticsTotals(nil, nil, pricedCatalog, nil)
	if empty.Tokens != 0 || empty.Requests != 0 {
		t.Fatalf("empty fold = %+v", empty)
	}
	for name, v := range map[string]*float64{"err_pct": empty.ErrPct, "tok_sec": empty.TokSec, "cache_hit_pct": empty.CacheHitPct, "avg_latency": empty.AvgLatencyMs, "avg_ttft": empty.AvgTtftMs, "cost": empty.Cost} {
		if v != nil {
			t.Errorf("%s = %v, want nil (no data is never a fabricated zero)", name, *v)
		}
	}
	// Requests without call time: tok/s null but err%/averages present.
	noDur := foldAnalyticsTotals([]observestats.AnalyticsBucket{{Requests: 2, Failures: 1, LatencySum: 800, TTFTSum: 200, FirstByteCount: 2}}, nil, pricedCatalog, nil)
	if noDur.TokSec != nil {
		t.Errorf("TokSec = %v, want nil without duration", *noDur.TokSec)
	}
	if noDur.ErrPct == nil || !almostEqual(*noDur.ErrPct, 50) || noDur.AvgLatencyMs == nil || !almostEqual(*noDur.AvgLatencyMs, 400) {
		t.Errorf("no-duration fold = %+v", noDur)
	}
	// Prompt workload with no reads: hit rate is 0%, not null (data exists).
	noRead := foldAnalyticsTotals([]observestats.AnalyticsBucket{{Input: 100}}, nil, pricedCatalog, nil)
	if noRead.CacheHitPct == nil || *noRead.CacheHitPct != 0 {
		t.Errorf("CacheHitPct = %v, want non-null 0", noRead.CacheHitPct)
	}
	// Historical or zero-output bucket carrying legacy gen_ms_sum (2026-12-13:
	// 119 minute buckets of dead truncated streams with Output=0, GenSum>0):
	// tok/s must stay null rather than fabricating 0.0 tok/s.
	zeroOutBucket := observestats.AnalyticsBucket{Provider: "aqp", Model: "m", Bucket: 60, Requests: 11, Output: 0, DurationSum: 4005534, GenSum: 3607653}
	if pt := newAnalyticsPoint(zeroOutBucket, nil, pricedCatalog, nil); pt.TokSec != nil {
		t.Errorf("zero-output point TokSec = %v, want nil (never fabricate 0.0 tok/s)", *pt.TokSec)
	}
	if tot := foldAnalyticsTotals([]observestats.AnalyticsBucket{zeroOutBucket}, nil, pricedCatalog, nil); tot.TokSec != nil {
		t.Errorf("zero-output fold TokSec = %v, want nil (never fabricate 0.0 tok/s)", *tot.TokSec)
	}
}

func TestGenerationMsReadsPersistedGenSum(t *testing.T) {
	if got := generationMs(observestats.AnalyticsBucket{DurationSum: 4000, TTFTSum: 1000, GenSum: 3000, Output: 5}); got != 3000 {
		t.Errorf("gen with GenSum = %d, want 3000", got)
	}
	if got := generationMs(observestats.AnalyticsBucket{DurationSum: 4000, TTFTSum: 1000, Output: 5}); got != 0 {
		t.Errorf("zero GenSum = %d, want 0", got)
	}
	mixed := foldAnalyticsTotals([]observestats.AnalyticsBucket{
		{Requests: 1, DurationSum: 3210, TTFTSum: 3209, GenSum: 3210, Output: 112},
		{Requests: 1, DurationSum: 4000, TTFTSum: 1000, GenSum: 3000, Output: 5},
		// Legacy zero-output dead-stream bucket must contribute 0 to genSum so it
		// does not drag folded tok/s down.
		{Requests: 11, DurationSum: 4005534, GenSum: 3607653, Output: 0},
	}, nil, nil, nil)
	if mixed.TokSec == nil || !almostEqual(*mixed.TokSec, 117.0/6.21) {
		t.Errorf("mixed fold tok/s = %v, want 117/6.21", mixed.TokSec)
	}
}

func TestNewPointCarriesDerivedFields(t *testing.T) {
	b := observestats.AnalyticsBucket{Provider: "p", Model: "priced", Bucket: 60, Requests: 2, Input: 10, Output: 5, CacheRead: 2, CacheCreation: 1, LatencySum: 600, TTFTSum: 60, DurationSum: 4000, GenSum: 3940, AvgLatencyMs: 300, AvgTtftMs: 30, AvgDurationMs: 2000}
	p := newAnalyticsPoint(b, nil, pricedCatalog, nil)
	if p.Tokens != 18 || p.TokSec == nil || !almostEqual(*p.TokSec, 5.0/3.94) ||
		p.CacheHitPct == nil || !almostEqual(*p.CacheHitPct, 200.0/13) || p.ErrPct == nil || *p.ErrPct != 0 {
		t.Fatalf("derived point = %+v", p)
	}
	if !p.Priced || p.Cost == nil || !almostEqual(*p.Cost, .03) {
		t.Errorf("point pricing = %+v", p)
	}
	// Unpriced model: cost nil, never fabricated.
	unpriced := newAnalyticsPoint(observestats.AnalyticsBucket{Model: "unknown", Requests: 1}, nil, pricedCatalog, nil)
	if unpriced.Priced || unpriced.Cost != nil {
		t.Errorf("unpriced point = %+v", unpriced)
	}
	// Overrides win over the catalog (config prices: path) — only the
	// input price is overridden here: 10 input tokens × $1/token.
	over := newAnalyticsPoint(b, map[string]catalog.PriceOverride{"priced": {Input: 1e6}}, pricedCatalog, nil)
	if !almostEqual(*over.Cost, 10) {
		t.Errorf("override cost = %v, want 10", *over.Cost)
	}
}

func TestNewPointPricesThroughProviderAlias(t *testing.T) {
	// kimi-code's metered upstream name is "k3"; only the exposed alias
	// "kimi-k3" has a catalog entry. Pricing must follow the provider alias.
	priceCat := catalog.EmptyPricing()
	priceCat.ByModel["kimi-k3"] = catalog.PriceEntry{Prompt: 1e-6, Completion: 1e-6}
	aliases := map[string]string{catalog.PriceAliasKey("kimi-code", "k3"): "kimi-k3"}
	b := observestats.AnalyticsBucket{Provider: "kimi-code", Model: "k3", Requests: 1, Input: 10, Output: 5}
	p := newAnalyticsPoint(b, nil, priceCat, aliases)
	if !p.Priced || p.Cost == nil || !almostEqual(*p.Cost, .000015) {
		t.Fatalf("alias-priced point = %+v", p)
	}
	// Without the alias map the same bucket stays unpriced.
	if un := newAnalyticsPoint(b, nil, priceCat, nil); un.Priced || un.Cost != nil {
		t.Fatalf("alias-less point = %+v, want unpriced", un)
	}
	// analyticsTotals fold the alias-priced cost identically.
	totals := foldAnalyticsTotals([]observestats.AnalyticsBucket{b}, nil, priceCat, aliases)
	if totals.Cost == nil || !almostEqual(*totals.Cost, .000015) {
		t.Fatalf("alias-priced totals = %+v", totals)
	}
}

func TestGroupSeriesKeysAndFoldsOwnBuckets(t *testing.T) {
	buckets := []observestats.AnalyticsBucket{
		{Agent: "", Provider: "p", Model: "m", Bucket: 100, Requests: 2, Output: 4, DurationSum: 2000, GenSum: 2000},
		{Agent: "", Provider: "p", Model: "m", Bucket: 160, Requests: 1, Output: 2, DurationSum: 1000, GenSum: 1000},
		{Agent: "", Provider: "q", Model: "m", Bucket: 100, Requests: 5, Output: 10, DurationSum: 5000, GenSum: 5000},
	}
	byModel := groupAnalytics(buckets, "model", nil, pricedCatalog, nil)
	if len(byModel) != 2 {
		t.Fatalf("by=model series = %d, want 2", len(byModel))
	}
	first := byModel[0]
	if first.Provider != "p" || len(first.Points) != 2 {
		t.Fatalf("first series = %+v", first)
	}
	// The series analyticsTotals fold ONLY its own buckets: p/m = 3 reqs, 6 output
	// over 3s → 2 tok/s.
	if first.Totals.Requests != 3 || first.Totals.TokSec == nil || !almostEqual(*first.Totals.TokSec, 2) {
		t.Errorf("series totals = %+v", first.Totals)
	}
	// by=agent splits the same buckets per agent.
	agentBuckets := []observestats.AnalyticsBucket{
		{Agent: "codex", Provider: "p", Model: "m", Requests: 1},
		{Agent: "pi", Provider: "p", Model: "m", Requests: 2},
	}
	byAgent := groupAnalytics(agentBuckets, "agent", nil, pricedCatalog, nil)
	if len(byAgent) != 2 || byAgent[0].Agent != "codex" || byAgent[0].Totals.Requests != 1 || byAgent[1].Totals.Requests != 2 {
		t.Fatalf("by=agent series = %+v", byAgent)
	}
}

func TestYearCellsFoldsDaysThroughTotals(t *testing.T) {
	// Two models on the same day (fold + per-model pricing) plus a second
	// day; cells come back ascending by day.
	buckets := []observestats.AnalyticsBucket{
		{Provider: "p", Model: "priced", Bucket: 200, Requests: 2, Failovers: 1, RateLimited429: 2, Failures: 1, Input: 10, Output: 5, CacheRead: 5, LatencySum: 1000, DurationSum: 5000, GenSum: 5000},
		{Provider: "p", Model: "unknown", Bucket: 200, Requests: 1, Input: 20},
		{Provider: "p", Model: "priced", Bucket: 100, Requests: 3, Failovers: 2, Output: 30, DurationSum: 3000, GenSum: 3000},
	}
	cells := analyticsYearCells(buckets, nil, pricedCatalog, nil)
	if len(cells) != 2 {
		t.Fatalf("cells = %d, want 2: %+v", len(cells), cells)
	}
	if cells[0].Day != 100 || cells[1].Day != 200 {
		t.Fatalf("days = %d/%d, want ascending 100/200", cells[0].Day, cells[1].Day)
	}
	c := cells[1]
	// Fold across models and the day's buckets: requests 3, tokens =
	// 30 in + 5 out + 5 read = 40, tok/s = 5 output over 5s, err% = 1/3,
	// cost only from the priced model's 10 in + 5 out + 5 read.
	if c.Requests != 3 || c.Input != 30 || c.Output != 5 || c.Tokens != 40 {
		t.Errorf("cell counters = %+v", c.analyticsTotals)
	}
	if c.Failovers != 1 || c.RateLimited429 != 2 {
		t.Errorf("cell attempt counters = %d/%d, want 1/2 (other day stays out)", c.Failovers, c.RateLimited429)
	}
	if c.TokSec == nil || !almostEqual(*c.TokSec, 1) {
		t.Errorf("cell tok/s = %v", c.TokSec)
	}
	if c.ErrPct == nil || !almostEqual(*c.ErrPct, 100.0/3) {
		t.Errorf("cell err%% = %v", c.ErrPct)
	}
	if c.Cost == nil || !almostEqual(*c.Cost, 10*.001+5*.002+5*.003) {
		t.Errorf("cell cost = %v (unpriced model must not contribute)", c.Cost)
	}
}
