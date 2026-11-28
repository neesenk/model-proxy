package stats

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	obscounters "model-proxy/internal/observe/counters"
)

// firstByteFixture seeds the three row shapes the first-byte averages have to
// tell apart, on an hour-aligned minute so both "p/m" minutes share one
// analytics bucket:
//   - p/m: two minutes of mixed traffic — 5 requests, 4 of them streamed
//     (latency sums 800 + 1000, ttft sums 860 + 1100), one buffered;
//   - buffered/m: requests with no streamed answer at all.
func seedFirstByteFixture(t *testing.T, store *Store) (minute int64) {
	t.Helper()
	minute = time.Now().Unix() / 3600 * 3600
	if err := store.Flush(minute, map[Key]Counters{
		{Provider: "p", Model: "m"}:        {Requests: 3, LatencySum: 800, TTFTSum: 860, FirstByteCount: 2, DurationSum: 20000},
		{Provider: "buffered", Model: "m"}: {Requests: 5, DurationSum: 9000},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(minute+60, map[Key]Counters{
		{Provider: "p", Model: "m"}: {Requests: 2, LatencySum: 1000, TTFTSum: 1100, FirstByteCount: 2, DurationSum: 9000},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(minute, map[AgentKey]AgentCounters{
		{Agent: "pi", Provider: "p", Model: "m"}: {Requests: 3, LatencySum: 800, TTFTSum: 860, FirstByteCount: 2, DurationSum: 20000},
	}); err != nil {
		t.Fatal(err)
	}
	return minute
}

// TestFirstByteAveragesDivideByStreamedSamples: the latency/ttft averages of
// every stats read divide by the sample count, not requests — a buffered
// answer is a request and a duration but brings no first byte, so it must not
// dilute them (2026-11-27: 118 non-stream calls of 55–100s raised every
// account's mean by 34–55%). A series with no samples at all has no average,
// and the count rides every read (range folds, calendar folds, the boot seed)
// exactly like the sums.
func TestFirstByteAveragesDivideByStreamedSamples(t *testing.T) {
	store := newTestStore(t, 0)
	minute := seedFirstByteFixture(t, store)
	byKey := func(rows []Bucket) map[string]Bucket {
		out := map[string]Bucket{}
		for _, row := range rows {
			out[row.Provider] = row
		}
		return out
	}

	raw, err := store.QueryRange(minute, minute, "", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	rows := byKey(raw)
	if got := rows["p"]; got.FirstByteCount != 2 || got.AvgLatencyMs != 400 || got.AvgTtftMs != 430 {
		t.Errorf("streamed minute = samples %d / lat %.1f / ttft %.1f, want 2 / 400 / 430 (sums over the 2 streamed answers, not the 3 requests)", got.FirstByteCount, got.AvgLatencyMs, got.AvgTtftMs)
	}
	if got := rows["buffered"]; got.FirstByteCount != 0 || got.Requests != 5 || got.AvgLatencyMs != 0 || got.AvgTtftMs != 0 {
		t.Errorf("buffered-only minute = %+v, want 5 requests and no first-byte average", got)
	}

	wide, err := store.QueryRange(minute, minute+60, "p", "m", 600)
	if err != nil {
		t.Fatal(err)
	}
	if len(wide) != 1 {
		t.Fatalf("aggregated rows = %d, want 1", len(wide))
	}
	if got := wide[0]; got.FirstByteCount != 4 || got.Requests != 5 || got.AvgLatencyMs != 450 || got.AvgTtftMs != 490 {
		t.Errorf("aggregated = samples %d / requests %d / lat %.1f / ttft %.1f, want 4 / 5 / 450 / 490", got.FirstByteCount, got.Requests, got.AvgLatencyMs, got.AvgTtftMs)
	}

	cumulative, err := store.LoadCumulative()
	if err != nil {
		t.Fatal(err)
	}
	if got := cumulative[Key{Provider: "p", Model: "m"}]; got.FirstByteCount != 4 {
		t.Errorf("cumulative samples = %d, want 4 (the boot seed of the in-memory store)", got.FirstByteCount)
	}

	analytics, err := store.QueryAnalytics(minute, minute+60, "", "", "hour")
	if err != nil {
		t.Fatal(err)
	}
	var point AnalyticsBucket
	for _, bucket := range analytics {
		if bucket.Provider == "p" {
			point = bucket
		}
	}
	if point.FirstByteCount != 4 || point.Requests != 5 || point.AvgLatencyMs != 450 || point.AvgTtftMs != 490 || point.AvgDurationMs != 5800 {
		t.Errorf("analytics bucket = samples %d / requests %d / lat %.1f / ttft %.1f / dur %.1f, want 4 / 5 / 450 / 490 / 5800", point.FirstByteCount, point.Requests, point.AvgLatencyMs, point.AvgTtftMs, point.AvgDurationMs)
	}

	agentAnalytics, err := store.QueryAnalyticsAgents(minute, minute+60, "", "", "", "hour")
	if err != nil {
		t.Fatal(err)
	}
	if len(agentAnalytics) != 1 || agentAnalytics[0].FirstByteCount != 2 || agentAnalytics[0].AvgLatencyMs != 400 || agentAnalytics[0].AvgTtftMs != 430 {
		t.Errorf("agent analytics = %+v, want 2 samples and 400 / 430", agentAnalytics)
	}
	agents, err := store.QueryAgents(minute, minute, "", "", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].FirstByteCount != 2 || agents[0].LatencySum != 800 || agents[0].TTFTSum != 860 {
		t.Errorf("agent row = %+v, want 2 samples behind 800 / 860", agents)
	}
	agentCumulative, err := store.LoadCumulativeAgents()
	if err != nil {
		t.Fatal(err)
	}
	if got := agentCumulative[AgentKey{Agent: "pi", Provider: "p", Model: "m"}]; got.FirstByteCount != 2 {
		t.Errorf("agent cumulative samples = %d, want 2", got.FirstByteCount)
	}

	// The API field name is part of every consumer's contract.
	for name, encoded := range map[string]string{
		"Bucket":          encodeJSON(t, Bucket{FirstByteCount: 7}),
		"AnalyticsBucket": encodeJSON(t, AnalyticsBucket{FirstByteCount: 7}),
		"AgentBucket":     encodeJSON(t, AgentBucket{FirstByteCount: 7}),
	} {
		if !strings.Contains(encoded, `"first_byte_count":7`) {
			t.Errorf("%s JSON = %s, want a first_byte_count field", name, encoded)
		}
	}
}

func encodeJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestRenameProviderKeyCarriesFirstByteSamples: the durable provider-key
// rename must move the sample count with the sums it divides — a count left
// behind turns every moved row into a "legacy" row whose averages silently
// fall back to the requests denominator.
func TestRenameProviderKeyCarriesFirstByteSamples(t *testing.T) {
	store := newTestStore(t, 0)
	minute := time.Now().Unix() / 600 * 600
	if err := store.Flush(minute, map[Key]Counters{
		{Provider: "old", Model: "m"}: {Requests: 3, LatencySum: 800, TTFTSum: 860, FirstByteCount: 2, DurationSum: 20},
		{Provider: "new", Model: "m"}: {Requests: 3, LatencySum: 1000, TTFTSum: 1100, FirstByteCount: 2, DurationSum: 20},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(minute, map[AgentKey]AgentCounters{
		{Agent: "pi", Provider: "old", Model: "m"}: {Requests: 3, LatencySum: 800, TTFTSum: 860, FirstByteCount: 2},
	}); err != nil {
		t.Fatal(err)
	}
	if moved, err := store.RenameProviderKey("old", "new"); err != nil || moved != 2 {
		t.Fatalf("rename moved %d rows (err %v), want 2", moved, err)
	}
	rows, err := store.QueryRange(minute, minute, "new", "m", 60)
	if err != nil || len(rows) != 1 {
		t.Fatalf("renamed rows = %+v (err %v)", rows, err)
	}
	if got := rows[0]; got.FirstByteCount != 4 || got.AvgLatencyMs != 450 || got.AvgTtftMs != 490 {
		t.Errorf("renamed row = samples %d / lat %.1f / ttft %.1f, want 4 / 450 / 490", got.FirstByteCount, got.AvgLatencyMs, got.AvgTtftMs)
	}
	agents, err := store.QueryAgents(minute, minute, "pi", "new", "m", 60)
	if err != nil || len(agents) != 1 || agents[0].FirstByteCount != 2 {
		t.Errorf("renamed agent rows = %+v (err %v), want 2 samples", agents, err)
	}
}

// TestLiveRenameMovesFirstByteBaselines: the reload-time rename re-keys the
// flusher's in-memory projections too (cumulative counters, diff baselines,
// retained batches) — a baseline left behind makes the next diff re-emit the
// old key's samples under the new key.
func TestLiveRenameMovesFirstByteBaselines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.db")
	ss, err := Open(Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	metrics := obscounters.NewMetricsStore()
	tokens := obscounters.NewTokenCounter()
	agents := obscounters.NewAgentCounter()
	f := NewFlusher(ss, metrics, tokens, agents, nil, nil)
	metrics.Inc("old", "m", obscounters.EvRequests)
	metrics.AddLatency("old", "m", 100, 120)
	agents.IncRequests("pi", "old", "m")
	agents.AddLatency("pi", "old", "m", 100, 120)
	if !f.Flush(time.Now()) {
		t.Fatal("first flush reported no write")
	}
	if err := ss.Close(); err != nil {
		t.Fatal(err)
	}

	// "Reboot": Bootstrap rebuilds the counters and the diff baselines.
	metrics2 := obscounters.NewMetricsStore()
	tokens2 := obscounters.NewTokenCounter()
	agents2 := obscounters.NewAgentCounter()
	result := Bootstrap(path, 0, "", metrics2, tokens2, agents2, nil, "")
	if result.Store == nil || result.Flusher == nil {
		t.Fatal("bootstrap failed")
	}
	defer result.Store.Close()
	if got := metrics2.Snapshot()[obscounters.PMKey{Provider: "old", Model: "m"}].FirstByteCount; got != 1 {
		t.Fatalf("boot-seeded metrics samples = %d, want 1", got)
	}
	if got := agents2.Snapshot()[obscounters.AgentKey{Agent: "pi", Provider: "old", Model: "m"}].FirstByteCount; got != 1 {
		t.Fatalf("boot-seeded agent samples = %d, want 1", got)
	}

	if moved, err := result.Flusher.RenameProviderKeyLive(result.Store, "old", "new"); err != nil || moved != 2 {
		t.Fatalf("live rename moved %d rows (err %v), want 2", moved, err)
	}
	// The idle flush after the rename must write nothing: the baselines moved
	// with the rows, so history is not re-emitted under the new key.
	if result.Flusher.Flush(time.Now().Add(time.Minute)) {
		t.Fatal("idle flush after the live rename wrote a batch (a baseline did not move)")
	}
	metrics2.AddLatency("new", "m", 300, 320)
	agents2.AddLatency("pi", "new", "m", 300, 320)
	if !result.Flusher.Flush(time.Now().Add(time.Minute)) {
		t.Fatal("flush after new traffic reported no write")
	}
	rows, err := result.Store.QueryRange(0, time.Now().Add(time.Hour).Unix(), "new", "m", 600)
	if err != nil {
		t.Fatal(err)
	}
	var samples, latency uint64
	for _, row := range rows {
		samples += row.FirstByteCount
		latency += row.LatencySum
	}
	if samples != 2 || latency != 400 {
		t.Errorf("durable samples/latency under the new key = %d / %d, want 2 / 400 (moved history + new traffic, no re-count)", samples, latency)
	}
	agentRows, err := result.Store.QueryAgents(0, time.Now().Add(time.Hour).Unix(), "pi", "new", "m", 600)
	if err != nil {
		t.Fatal(err)
	}
	var agentSamples uint64
	for _, row := range agentRows {
		agentSamples += row.FirstByteCount
	}
	if agentSamples != 2 {
		t.Errorf("durable agent samples under the new key = %d, want 2", agentSamples)
	}
}
