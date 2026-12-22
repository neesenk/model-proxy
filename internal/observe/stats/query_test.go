package stats

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"
)

func TestQueryRangeAggregationFiltersAndLosslessStorage(t *testing.T) {
	store := newTestStore(t, 0)
	base := time.Now().Unix() / 600 * 600
	key := Key{Provider: "zhipu", Model: "glm-5"}
	rows := []struct {
		minute int64
		value  Counters
	}{
		{base, Counters{Requests: 1, Failovers: 1, RateLimited429: 2, Failures: 3, Input: 10, Output: 20, CacheCreation: 1, CacheRead: 2, TokenRequests: 1, LastRequestAt: 1000, LatencySum: 100, TTFTSum: 10, FirstByteCount: 1}},
		{base + 60, Counters{Requests: 2, Failovers: 2, RateLimited429: 3, Failures: 4, Input: 20, Output: 30, CacheCreation: 2, CacheRead: 3, TokenRequests: 2, LastRequestAt: 3000, LatencySum: 250, TTFTSum: 35, FirstByteCount: 2}},
		{base + 120, Counters{Requests: 3, Failovers: 3, RateLimited429: 4, Failures: 5, Input: 30, Output: 40, CacheCreation: 3, CacheRead: 4, TokenRequests: 3, LastRequestAt: 2000, LatencySum: 550, TTFTSum: 75, FirstByteCount: 3}},
		{base + 600, Counters{Requests: 7, Input: 70, LastRequestAt: 7000}},
	}
	for _, row := range rows {
		if err := store.Flush(row.minute, map[Key]Counters{key: row.value}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Flush(base, map[Key]Counters{
		{Provider: "other", Model: "glm-5"}: {Requests: 11},
		{Provider: "zhipu", Model: "other"}: {Requests: 13},
	}); err != nil {
		t.Fatal(err)
	}

	wide, err := store.QueryRange(base-60, base+700, "zhipu", "glm-5", 600)
	if err != nil {
		t.Fatal(err)
	}
	if len(wide) != 2 {
		t.Fatalf("wide rows = %d, want 2: %+v", len(wide), wide)
	}
	first := wide[0]
	if first.Minute != base {
		t.Errorf("bucket start = %d, want %d", first.Minute, base)
	}
	if first.Requests != 6 || first.Failovers != 6 || first.RateLimited429 != 9 ||
		first.Failures != 12 || first.Input != 60 || first.Output != 90 ||
		first.CacheCreation != 6 || first.CacheRead != 9 || first.TokenRequests != 6 ||
		first.LastRequestAt != 3000 || first.LatencySum != 900 || first.TTFTSum != 120 {
		t.Errorf("aggregated counters = %+v", first)
	}
	if first.AvgLatencyMs != 150 || first.AvgTtftMs != 20 {
		t.Errorf("aggregated averages = %.1f/%.1f, want 150/20", first.AvgLatencyMs, first.AvgTtftMs)
	}
	if wide[1].Minute != base+600 || wide[1].Requests != 7 || wide[1].LastRequestAt != 7000 {
		t.Errorf("second bucket = %+v", wide[1])
	}

	raw, err := store.QueryRange(base-60, base+700, "zhipu", "glm-5", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 4 {
		t.Errorf("raw rows = %d, want 4", len(raw))
	}
	providerOnly, err := store.QueryRange(base-60, base+60, "other", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(providerOnly) != 1 || providerOnly[0].Requests != 11 {
		t.Errorf("provider filter = %+v", providerOnly)
	}
	modelOnly, err := store.QueryRange(base-60, base+60, "", "other", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(modelOnly) != 1 || modelOnly[0].Requests != 13 {
		t.Errorf("model filter = %+v", modelOnly)
	}
}

func TestQueryAnalyticsDayMonthAndFilters(t *testing.T) {
	store := newTestStore(t, 0)
	now := time.Now().In(time.Local)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local)
	dayStart := monthStart.AddDate(0, 0, 2)
	first := dayStart.Add(time.Hour).Unix() / 60 * 60
	second := dayStart.Add(2*time.Hour).Unix() / 60 * 60
	nextDay := dayStart.AddDate(0, 0, 1).Add(time.Hour).Unix() / 60 * 60
	key := Key{Provider: "p", Model: "m"}
	for minute, counters := range map[int64]Counters{
		first:   {Requests: 1, Input: 10, Output: 20, CacheCreation: 2, CacheRead: 3, LastRequestAt: 100},
		second:  {Requests: 2, Input: 30, Output: 40, CacheCreation: 4, CacheRead: 5, LastRequestAt: 300},
		nextDay: {Requests: 4, Input: 50, Output: 60, CacheCreation: 6, CacheRead: 7, LastRequestAt: 200},
	} {
		if err := store.Flush(minute, map[Key]Counters{key: counters}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Flush(first, map[Key]Counters{
		{Provider: "other", Model: "m"}: {Requests: 8},
	}); err != nil {
		t.Fatal(err)
	}

	days, err := store.QueryAnalytics(first-60, nextDay+60, "p", "m", "day")
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 2 {
		t.Fatalf("days = %d, want 2: %+v", len(days), days)
	}
	if days[0].Bucket != dayStart.Unix() || days[0].Requests != 3 ||
		days[0].Input != 40 || days[0].Output != 60 ||
		days[0].CacheCreation != 6 || days[0].CacheRead != 8 ||
		days[0].LastRequestAt != 300 {
		t.Errorf("first day = %+v", days[0])
	}

	months, err := store.QueryAnalytics(first-60, nextDay+60, "p", "", "month")
	if err != nil {
		t.Fatal(err)
	}
	if len(months) != 1 || months[0].Bucket != monthStart.Unix() ||
		months[0].Requests != 7 || months[0].Input != 90 {
		t.Errorf("month = %+v", months)
	}
	if _, err := store.QueryAnalytics(0, 1, "", "", "year"); err == nil ||
		!strings.Contains(err.Error(), "minute, hour, day, week or month") {
		t.Fatalf("invalid granularity error = %v", err)
	}
}

func TestQueryAnalyticsHourBucketsAndWidenedCounters(t *testing.T) {
	store := newTestStore(t, 0)
	// Anchor to a fixed non-DST local whole hour (not time.Now().Truncate, which
	// truncates in UTC and breaks in half-hour-offset timezones or DST hours).
	hourStart := time.Date(2026, time.January, 15, 10, 0, 0, 0, time.Local)
	first := hourStart.Add(10*time.Minute).Unix() / 60 * 60
	second := hourStart.Add(20*time.Minute).Unix() / 60 * 60
	nextHour := hourStart.Add(time.Hour).Add(5*time.Minute).Unix() / 60 * 60
	key := Key{Provider: "p", Model: "m"}
	for minute, counters := range map[int64]Counters{
		first:    {Requests: 2, Failovers: 1, RateLimited429: 1, Failures: 1, Input: 10, Output: 20, LatencySum: 300, TTFTSum: 30, FirstByteCount: 2, DurationSum: 1000, LastRequestAt: 100},
		second:   {Requests: 2, Failovers: 2, RateLimited429: 0, Failures: 0, Input: 30, Output: 40, LatencySum: 500, TTFTSum: 50, FirstByteCount: 2, DurationSum: 1400, LastRequestAt: 300},
		nextHour: {Requests: 1, Input: 50, Output: 60, LatencySum: 800, TTFTSum: 80, FirstByteCount: 1, LastRequestAt: 200},
	} {
		if err := store.Flush(minute, map[Key]Counters{key: counters}); err != nil {
			t.Fatal(err)
		}
	}

	buckets, err := store.QueryAnalytics(first-60, nextHour+60, "p", "m", "hour")
	if err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 2 {
		t.Fatalf("hour buckets = %d, want 2: %+v", len(buckets), buckets)
	}
	if buckets[0].Bucket != hourStart.Unix() {
		t.Errorf("first hour bucket = %d, want %d (local hour start)", buckets[0].Bucket, hourStart.Unix())
	}
	if buckets[0].Requests != 4 || buckets[0].Failovers != 3 || buckets[0].RateLimited429 != 1 ||
		buckets[0].Failures != 1 || buckets[0].Input != 40 || buckets[0].Output != 60 ||
		buckets[0].LastRequestAt != 300 {
		t.Errorf("first hour counters = %+v", buckets[0])
	}
	// Averages are requests-weighted over the whole bucket: (300+500)/4 = 200
	// latency, (1000+1400)/4 = 600 full-call duration (the tok/s
	// generation-window basis).
	if buckets[0].AvgLatencyMs != 200 || buckets[0].AvgTtftMs != 20 || buckets[0].AvgDurationMs != 600 {
		t.Errorf("hour averages = %.1f/%.1f/%.1f, want 200/20/600", buckets[0].AvgLatencyMs, buckets[0].AvgTtftMs, buckets[0].AvgDurationMs)
	}
	if buckets[1].Bucket != hourStart.Add(time.Hour).Unix() || buckets[1].Requests != 1 {
		t.Errorf("second hour bucket = %+v", buckets[1])
	}
}

func TestQueryAnalyticsMinuteAndWeekBuckets(t *testing.T) {
	store := newTestStore(t, 0)
	now := time.Now().In(time.Local)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	// Anchor on THIS week's Monday (local weeks start Monday): Wednesday
	// 12:34 and the same week's Friday 01:00 must fold into one bucket; the
	// previous Wednesday belongs to the week before.
	monday := dayStart.AddDate(0, 0, -((int(dayStart.Weekday()) + 6) % 7))
	wed := monday.AddDate(0, 0, 2).Add(12*time.Hour + 34*time.Minute)
	fri := monday.AddDate(0, 0, 4).Add(time.Hour)
	prevWed := wed.AddDate(0, 0, -7)
	min := func(ts time.Time) int64 { return ts.Unix() / 60 * 60 }
	key := Key{Provider: "p", Model: "m"}
	for minute, counters := range map[int64]Counters{
		min(wed):     {Requests: 1, Input: 10, LatencySum: 100, FirstByteCount: 1},
		min(fri):     {Requests: 2, Input: 20, LatencySum: 200, FirstByteCount: 2},
		min(prevWed): {Requests: 4, Input: 40, LatencySum: 400, FirstByteCount: 4},
	} {
		if err := store.Flush(minute, map[Key]Counters{key: counters}); err != nil {
			t.Fatal(err)
		}
	}

	weeks, err := store.QueryAnalytics(min(prevWed)-60, min(fri)+3600, "p", "m", "week")
	if err != nil {
		t.Fatal(err)
	}
	if len(weeks) != 2 {
		t.Fatalf("week buckets = %d, want 2: %+v", len(weeks), weeks)
	}
	// Local weeks start Monday.
	wantMonday := func(ts time.Time) time.Time {
		off := (int(ts.Weekday()) + 6) % 7 // Sunday→6
		return time.Date(ts.Year(), ts.Month(), ts.Day()-off, 0, 0, 0, 0, time.Local)
	}
	if weeks[0].Bucket != wantMonday(prevWed).Unix() || weeks[0].Requests != 4 {
		t.Errorf("prev week = %+v, want Monday %d with 4 reqs", weeks[0], wantMonday(prevWed).Unix())
	}
	if weeks[1].Bucket != wantMonday(wed).Unix() || weeks[1].Requests != 3 || weeks[1].Input != 30 || weeks[1].AvgLatencyMs != 100 {
		t.Errorf("this week = %+v", weeks[1])
	}

	minutes, err := store.QueryAnalytics(min(wed), min(wed)+60, "p", "m", "minute")
	if err != nil {
		t.Fatal(err)
	}
	if len(minutes) != 1 || minutes[0].Bucket != min(wed) || minutes[0].Requests != 1 {
		t.Errorf("minute buckets = %+v", minutes)
	}
	if _, err := store.QueryAnalytics(0, 1, "", "", "year"); err == nil ||
		!strings.Contains(err.Error(), "minute, hour, day, week or month") {
		t.Fatalf("invalid granularity error = %v", err)
	}
}

func TestQueryAnalyticsAgents(t *testing.T) {
	store := newTestStore(t, 0)
	now := time.Now().In(time.Local)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	minute := dayStart.Add(3*time.Hour).Unix() / 60 * 60
	if err := store.FlushAgents(minute, map[AgentKey]AgentCounters{
		{Agent: "codex", Provider: "zhipu", Model: "glm-5"}:       {Requests: 3, Input: 100, Output: 200, CacheCreation: 5, CacheRead: 40, LatencySum: 1500, TTFTSum: 150, FirstByteCount: 3, Failures: 1},
		{Agent: "claude-code", Provider: "zhipu", Model: "glm-5"}: {Requests: 7, Input: 10, Output: 20},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(minute+60, map[AgentKey]AgentCounters{
		{Agent: "codex", Provider: "zhipu", Model: "glm-5"}: {Requests: 1, Input: 50, Output: 60, LatencySum: 500, TTFTSum: 50, FirstByteCount: 1},
	}); err != nil {
		t.Fatal(err)
	}

	buckets, err := store.QueryAnalyticsAgents(minute-60, minute+120, "", "zhipu", "", "day")
	if err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 2 {
		t.Fatalf("agent day buckets = %d, want 2: %+v", len(buckets), buckets)
	}
	codex, claude := buckets[0], buckets[1]
	if codex.Agent != "claude-code" || claude.Agent != "codex" {
		t.Fatalf("agent order = %s/%s, want claude-code first", codex.Agent, claude.Agent)
	}
	if codex.Requests != 7 || codex.Input != 10 || codex.Output != 20 || codex.Failures != 0 {
		t.Errorf("claude-code day = %+v", codex)
	}
	if claude.Requests != 4 || claude.Input != 150 || claude.Output != 260 || claude.CacheRead != 40 ||
		claude.Failures != 1 || claude.LatencySum != 2000 || claude.AvgLatencyMs != 500 ||
		claude.TTFTSum != 200 || claude.AvgTtftMs != 50 {
		t.Errorf("codex day = %+v", claude)
	}
	// agent_buckets has no failover/429 columns — those stay zero (ttft is
	// now recorded; asserted above).
	if claude.Failovers != 0 || claude.RateLimited429 != 0 {
		t.Errorf("agent dimension must not fabricate failover/429: %+v", claude)
	}
	if claude.Bucket != dayStart.Unix() {
		t.Errorf("agent day bucket = %d, want %d", claude.Bucket, dayStart.Unix())
	}

	filtered, err := store.QueryAnalyticsAgents(minute-60, minute+120, "codex", "zhipu", "", "day")
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 1 || filtered[0].Agent != "codex" {
		t.Fatalf("agent filter = %+v", filtered)
	}
	if _, err := store.QueryAnalyticsAgents(0, 1, "", "", "", "year"); err == nil ||
		!strings.Contains(err.Error(), "minute, hour, day, week or month") {
		t.Fatalf("invalid granularity error = %v", err)
	}
}

// TestFlushAgentsAccumulatesDurationOnConflict pins the agent_buckets upsert:
// a second flush into the SAME minute must add duration_ms_sum (the tok/s
// denominator), ttft_ms_sum and gen_ms_sum (the per-call generation windows).
// Keeping only the first insert's values silently skews the agent-dimension
// decode rate.
func TestFlushAgentsAccumulatesDurationOnConflict(t *testing.T) {
	store := newTestStore(t, 0)
	key := AgentKey{Agent: "a", Provider: "p", Model: "m"}
	if err := store.FlushAgents(60, map[AgentKey]AgentCounters{
		key: {Requests: 1, Output: 10, LatencySum: 100, TTFTSum: 50, FirstByteCount: 1, DurationSum: 900, GenSum: 800},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(60, map[AgentKey]AgentCounters{
		key: {Requests: 2, Output: 30, LatencySum: 200, TTFTSum: 70, FirstByteCount: 2, DurationSum: 1100, GenSum: 900},
	}); err != nil {
		t.Fatal(err)
	}
	buckets, err := store.QueryAnalyticsAgents(0, 600, "", "", "", "minute")
	if err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 1 {
		t.Fatalf("buckets = %d, want 1: %+v", len(buckets), buckets)
	}
	if b := buckets[0]; b.Requests != 3 || b.Output != 40 || b.LatencySum != 300 || b.TTFTSum != 120 || b.DurationSum != 2000 || b.GenSum != 1700 {
		t.Errorf("same-minute fold = %+v, want reqs=3 out=40 lat=300 ttft=120 dur=2000 gen=1700", b)
	}
}

// TestFlushPersistsGenWindows pins the gen_ms_sum pipeline end to end on the
// provider dimension: same-minute flushes accumulate, QueryAnalytics and
// LoadCumulative both project the column, and the rename migration carries it
// onto the new key.
func TestFlushPersistsGenWindows(t *testing.T) {
	store := newTestStore(t, 0)
	key := Key{Provider: "p", Model: "m"}
	flush := func(minute int64, c Counters) {
		t.Helper()
		if err := store.Flush(minute, map[Key]Counters{key: c}); err != nil {
			t.Fatal(err)
		}
	}
	flush(60, Counters{Requests: 1, Output: 5, DurationSum: 4000, TTFTSum: 1000, GenSum: 3000})
	flush(60, Counters{Requests: 1, Output: 5, DurationSum: 4000, TTFTSum: 1000, GenSum: 3000})
	flush(120, Counters{Requests: 2, Output: 8, DurationSum: 6000, TTFTSum: 0, GenSum: 6000})

	buckets, err := store.QueryAnalytics(0, 600, "", "", "minute")
	if err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 2 {
		t.Fatalf("buckets = %d, want 2: %+v", len(buckets), buckets)
	}
	if buckets[0].GenSum != 6000 || buckets[1].GenSum != 6000 {
		t.Errorf("per-minute gen sums = %d/%d, want 6000/6000", buckets[0].GenSum, buckets[1].GenSum)
	}

	cumulative, err := store.LoadCumulative()
	if err != nil {
		t.Fatal(err)
	}
	if c := cumulative[key]; c.GenSum != 12000 || c.DurationSum != 14000 {
		t.Errorf("cumulative gen/duration = %d/%d, want 12000/14000", c.GenSum, c.DurationSum)
	}

	agentCumulative, err := store.LoadCumulativeAgents()
	if err != nil {
		t.Fatal(err)
	}
	if len(agentCumulative) != 0 {
		t.Errorf("agent cumulative = %+v, want empty", agentCumulative)
	}
}

func TestFlushAndQueryAgentsRawWideAndFilters(t *testing.T) {
	store := newTestStore(t, 0)
	key := AgentKey{Agent: "codex", Provider: "zhipu", Model: "glm-5"}
	if err := store.FlushAgents(0, map[AgentKey]AgentCounters{
		key: {Requests: 3, Input: 100, Output: 200, CacheCreation: 5, CacheRead: 40, LatencySum: 1500, TTFTSum: 150, FirstByteCount: 3, Failures: 0},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(60, map[AgentKey]AgentCounters{
		key: {Requests: 5, Input: 400, Output: 800, CacheCreation: 10, CacheRead: 60, LatencySum: 6000, TTFTSum: 600, FirstByteCount: 5, Failures: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(60, map[AgentKey]AgentCounters{
		key: {Requests: 2, Input: 10, Output: 20, CacheRead: 4, LatencySum: 500, TTFTSum: 50, FirstByteCount: 2, Failures: 2},
		{Agent: "claude-code", Provider: "zhipu", Model: "glm-5"}: {Requests: 7},
		{Agent: "codex", Provider: "other", Model: "other"}:       {Requests: 11},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(120, nil); err != nil {
		t.Fatalf("empty FlushAgents: %v", err)
	}

	raw, err := store.QueryAgents(0, 60, "codex", "zhipu", "glm-5", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 2 {
		t.Fatalf("raw agent rows = %d, want 2: %+v", len(raw), raw)
	}
	if raw[0].Minute != 0 || raw[0].Requests != 3 || raw[0].CacheCreation != 5 || raw[0].CacheRead != 40 {
		t.Errorf("minute 0 = %+v", raw[0])
	}
	if raw[1].Minute != 60 || raw[1].Requests != 7 || raw[1].Input != 410 ||
		raw[1].Output != 820 || raw[1].CacheCreation != 10 || raw[1].CacheRead != 64 ||
		raw[1].LatencySum != 6500 || raw[1].TTFTSum != 650 || raw[1].Failures != 3 {
		t.Errorf("minute 60 upsert = %+v", raw[1])
	}

	wide, err := store.QueryAgents(0, 60, "codex", "zhipu", "glm-5", 120)
	if err != nil {
		t.Fatal(err)
	}
	if len(wide) != 1 {
		t.Fatalf("wide agent rows = %d, want 1: %+v", len(wide), wide)
	}
	if got := wide[0]; got.Minute != 0 || got.Requests != 10 || got.Input != 510 ||
		got.Output != 1020 || got.CacheCreation != 15 || got.CacheRead != 104 ||
		got.LatencySum != 8000 || got.TTFTSum != 800 || got.Failures != 3 {
		t.Errorf("wide agent bucket = %+v", got)
	}

	agentOnly, err := store.QueryAgents(0, 60, "claude-code", "", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(agentOnly) != 1 || agentOnly[0].Requests != 7 {
		t.Errorf("agent filter = %+v", agentOnly)
	}
	providerModel, err := store.QueryAgents(0, 60, "", "other", "other", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(providerModel) != 1 || providerModel[0].Requests != 11 {
		t.Errorf("provider/model filter = %+v", providerModel)
	}
}

// TestLoadCumulativeRangeWindowBoundaries pins the range aggregation behind
// the /api/tokens time selector: the from bound is inclusive (a bucket whose
// minute equals from counts), a to inside a minute includes that minute's
// bucket, either bound <= 0 is unbounded (both zero = all-time), a range
// beyond all data is empty, and an inverted range aggregates to empty.
func TestLoadCumulativeRangeWindowBoundaries(t *testing.T) {
	store := newTestStore(t, 0)
	key := Key{Provider: "zhipu", Model: "glm-5"}
	agentKey := AgentKey{Agent: "codex", Provider: "zhipu", Model: "glm-5"}
	if err := store.Flush(60, map[Key]Counters{
		key: {Requests: 1, Input: 10, Output: 1, CacheRead: 2, TokenRequests: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(120, map[Key]Counters{
		key: {Requests: 1, Input: 20, Output: 2, CacheCreation: 3, CacheRead: 4, TokenRequests: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(60, map[AgentKey]AgentCounters{
		agentKey: {Requests: 1, Input: 5, Output: 1, CacheRead: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(120, map[AgentKey]AgentCounters{
		agentKey: {Requests: 1, Input: 7, Output: 2, CacheCreation: 1, CacheRead: 2},
	}); err != nil {
		t.Fatal(err)
	}

	// from exactly on a bucket boundary includes that bucket; a from inside
	// the previous minute resolves to the same set (storage is
	// minute-aligned).
	for _, from := range []int64{120, 61} {
		got, err := store.LoadCumulativeRange(from, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[key].Input != 20 || got[key].Output != 2 ||
			got[key].CacheCreation != 3 || got[key].CacheRead != 4 || got[key].TokenRequests != 1 {
			t.Errorf("LoadCumulativeRange(%d, 0) = %+v, want only the minute-120 bucket", from, got)
		}
		agents, err := store.LoadCumulativeAgentsRange(from, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(agents) != 1 || agents[agentKey].Input != 7 || agents[agentKey].CacheCreation != 1 ||
			agents[agentKey].CacheRead != 2 {
			t.Errorf("LoadCumulativeAgentsRange(%d, 0) = %+v, want only the minute-120 bucket", from, agents)
		}
	}

	// from <= 0 is all-time — identical to the cumulative loaders.
	all, err := store.LoadCumulativeRange(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if all[key].Input != 30 || all[key].CacheRead != 6 || all[key].TokenRequests != 2 {
		t.Errorf("LoadCumulativeRange(0, 0) = %+v, want all-time totals", all)
	}
	base, err := store.LoadCumulative()
	if err != nil {
		t.Fatal(err)
	}
	if base[key] != all[key] {
		t.Errorf("LoadCumulative() = %+v differs from LoadCumulativeRange(0, 0) = %+v", base[key], all[key])
	}
	allAgents, err := store.LoadCumulativeAgentsRange(-5, 0)
	if err != nil {
		t.Fatal(err)
	}
	if allAgents[agentKey].Input != 12 || allAgents[agentKey].CacheRead != 3 {
		t.Errorf("LoadCumulativeAgentsRange(-5, 0) = %+v, want all-time totals", allAgents)
	}

	// A window beyond all data aggregates to empty maps (no zero rows).
	empty, err := store.LoadCumulativeRange(1<<40, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Errorf("LoadCumulativeRange(future) = %+v, want empty", empty)
	}
	emptyAgents, err := store.LoadCumulativeAgentsRange(1<<40, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyAgents) != 0 {
		t.Errorf("LoadCumulativeAgentsRange(future) = %+v, want empty", emptyAgents)
	}

	// to bound: a to inside a minute includes that minute's bucket (bucket
	// start <= to); a to before it excludes it. Closed ranges work on both
	// sides, and an inverted range (from > to) aggregates to empty.
	closed, err := store.LoadCumulativeRange(0, 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(closed) != 1 || closed[key].Input != 10 || closed[key].CacheRead != 2 {
		t.Errorf("LoadCumulativeRange(0, 60) = %+v, want only the minute-60 bucket", closed)
	}
	closedInside, err := store.LoadCumulativeRange(0, 119)
	if err != nil {
		t.Fatal(err)
	}
	if len(closedInside) != 1 || closedInside[key].Input != 10 {
		t.Errorf("LoadCumulativeRange(0, 119) = %+v, want minute-60 only (120 not started by 119)", closedInside)
	}
	closedAgents, err := store.LoadCumulativeAgentsRange(120, 120)
	if err != nil {
		t.Fatal(err)
	}
	if len(closedAgents) != 1 || closedAgents[agentKey].Input != 7 {
		t.Errorf("LoadCumulativeAgentsRange(120, 120) = %+v, want only the minute-120 bucket", closedAgents)
	}
	inverted, err := store.LoadCumulativeRange(120, 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(inverted) != 0 {
		t.Errorf("LoadCumulativeRange(120, 60) = %+v, want empty for inverted range", inverted)
	}
	invertedAgents, err := store.LoadCumulativeAgentsRange(120, 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(invertedAgents) != 0 {
		t.Errorf("LoadCumulativeAgentsRange(120, 60) = %+v, want empty for inverted range", invertedAgents)
	}
}

func TestQueryPlansAvoidHeapScan(t *testing.T) {
	store := newTestStore(t, 0)
	now := time.Now().Unix() / 60 * 60
	if err := store.Flush(now, map[Key]Counters{{Provider: "z", Model: "m"}: {Requests: 1}}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		sql  string
		args []any
	}{
		{"range only", `SELECT minute FROM minute_buckets WHERE minute >= ? AND minute <= ?`, []any{now - 60, now + 60}},
		{"range provider", `SELECT minute FROM minute_buckets WHERE minute >= ? AND minute <= ? AND provider = ?`, []any{now - 60, now + 60, "z"}},
		{"key range", `SELECT minute FROM minute_buckets WHERE provider = ? AND model = ? AND minute >= ?`, []any{"z", "m", now - 60}},
		{"cumulative", `SELECT provider, model, SUM(requests), MAX(last_request_at) FROM minute_buckets GROUP BY provider, model`, nil},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			rows, err := store.db.Query(`EXPLAIN QUERY PLAN `+testCase.sql, testCase.args...)
			if err != nil {
				t.Fatal(err)
			}
			var plan strings.Builder
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					_ = rows.Close()
					t.Fatal(err)
				}
				fmt.Fprintf(&plan, "%d|%d|%s\n", id, parent, detail)
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(plan.String(), "\n") {
				if strings.Contains(line, "SCAN minute_buckets") && !strings.Contains(line, "USING") {
					t.Errorf("heap scan in plan:\n%s", plan.String())
				}
			}
		})
	}
}

func TestJSONFieldContract(t *testing.T) {
	bucketJSON, err := json.Marshal(Bucket{})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{
		`"provider"`, `"model"`, `"minute"`, `"requests"`, `"failovers"`,
		`"rate_limited_429"`, `"failures"`, `"input"`, `"output"`,
		`"cache_creation"`, `"cache_read"`, `"token_requests"`,
		`"last_request_at"`, `"latency_ms_sum"`, `"ttft_ms_sum"`,
		`"avg_latency_ms"`, `"avg_ttft_ms"`,
	} {
		if !strings.Contains(string(bucketJSON), field) {
			t.Errorf("Bucket JSON missing %s: %s", field, bucketJSON)
		}
	}
	analyticsJSON, _ := json.Marshal(AnalyticsBucket{})
	for _, field := range []string{`"provider"`, `"model"`, `"bucket"`, `"requests"`, `"failovers"`, `"rate_limited_429"`, `"failures"`, `"input"`, `"output"`, `"cache_creation"`, `"cache_read"`, `"latency_ms_sum"`, `"ttft_ms_sum"`, `"last_request_at"`, `"avg_latency_ms"`, `"avg_ttft_ms"`} {
		if !strings.Contains(string(analyticsJSON), field) {
			t.Errorf("AnalyticsBucket JSON missing %s: %s", field, analyticsJSON)
		}
	}
	// The agent dimension rides the same struct: the field is omitempty, so
	// assert it on a bucket that actually carries an agent.
	if agentAnalytics, _ := json.Marshal(AnalyticsBucket{Agent: "codex"}); !strings.Contains(string(agentAnalytics), `"agent":"codex"`) {
		t.Errorf("AnalyticsBucket JSON missing agent: %s", agentAnalytics)
	}
	agentJSON, _ := json.Marshal(AgentBucket{})
	for _, field := range []string{`"agent"`, `"provider"`, `"model"`, `"minute"`, `"requests"`, `"input"`, `"output"`, `"cache_creation"`, `"cache_read"`, `"latency_ms_sum"`, `"failures"`} {
		if !strings.Contains(string(agentJSON), field) {
			t.Errorf("AgentBucket JSON missing %s: %s", field, agentJSON)
		}
	}
}

func TestAverageMillisecondsAndLocalCalendarStartFailures(t *testing.T) {
	if got := averageMilliseconds(100, 0); got != 0 {
		t.Errorf("zero-request average = %v", got)
	}
	if got := averageMilliseconds(2, 3); got != 0.7 {
		t.Errorf("rounded average = %v, want 0.7", got)
	}
	if got := localCalendarStart("invalid-date", "2006-01-02", "day"); got != 0 {
		t.Errorf("invalid day = %d, want 0", got)
	}
	if got := localCalendarStart("x", "2006-01", "month"); got != 0 {
		t.Errorf("short invalid month = %d, want 0", got)
	}
}

// TestAnalyticsBucketLabelCalendarSemantics pins the Go-side labeler's
// equivalence with the SQLite strftime/date(...,'localtime') bucketing it
// replaced: the DST spring-forward hour has no label, the fall-back hour
// labels twice (two UTC hours, one local bucket), half-hour-offset zones
// bucket on local walls, weeks fold to Monday, and months to the first.
func TestAnalyticsBucketLabelCalendarSemantics(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	hour := func(label string) string {
		return analyticsBucketLabel(mustUnix(t, label, ny), "hour", ny)
	}

	// Spring forward 2026-03-08: local 02:00 does not exist — 01:59 EST is
	// followed by 03:00 EDT, so no "02:00" bucket label can occur.
	if got := hour("2026-03-08T01:59:00"); got != "2026-03-08 01:00" {
		t.Errorf("spring-forward before = %q, want 2026-03-08 01:00", got)
	}
	if got := hour("2026-03-08T03:00:00"); got != "2026-03-08 03:00" {
		t.Errorf("spring-forward after = %q, want 2026-03-08 03:00", got)
	}

	// Fall back 2026-11-01: local 01:00 happens twice (01:xx EDT, then 01:xx
	// EST an hour later in UTC) — identical labels, so one merged bucket.
	first01 := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC)  // 01:00 EDT
	second01 := time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC) // 01:00 EST
	if got := analyticsBucketLabel(first01.Unix(), "hour", ny); got != "2026-11-01 01:00" {
		t.Errorf("fall-back first pass = %q, want 2026-11-01 01:00", got)
	}
	if got := analyticsBucketLabel(second01.Unix(), "hour", ny); got != "2026-11-01 01:00" {
		t.Errorf("fall-back second pass = %q, want the same 2026-11-01 01:00 label", got)
	}

	// Half-hour offset (UTC+5:30): local hour walls sit on :30 — UTC hour
	// boundaries land in consecutive local buckets.
	kolkata := time.FixedZone("IST", 5*3600+1800)
	if got := analyticsBucketLabel(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), "hour", kolkata); got != "2026-01-01 05:00" {
		t.Errorf("half-hour zone hour = %q, want 2026-01-01 05:00", got)
	}
	if got := analyticsBucketLabel(time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC).Unix(), "hour", kolkata); got != "2026-01-01 06:00" {
		t.Errorf("half-hour zone next hour = %q, want 2026-01-01 06:00", got)
	}

	// Weeks fold to the local Monday (Wednesday 2026-07-01 and that week's
	// Sunday 2026-07-05 share 2026-06-29); months label as the first.
	if got := analyticsBucketLabel(mustUnix(t, "2026-07-01T10:00:00", ny), "week", ny); got != "2026-06-29" {
		t.Errorf("week label = %q, want 2026-06-29", got)
	}
	if got := analyticsBucketLabel(mustUnix(t, "2026-07-05T10:00:00", ny), "week", ny); got != "2026-06-29" {
		t.Errorf("sunday week label = %q, want the same 2026-06-29", got)
	}
	if got := analyticsBucketLabel(mustUnix(t, "2026-07-15T10:00:00", ny), "month", ny); got != "2026-07-01" {
		t.Errorf("month label = %q, want 2026-07-01", got)
	}
	if got := analyticsBucketLabel(mustUnix(t, "2026-07-01T10:05:00", ny), "minute", ny); got != "2026-07-01 10:05" {
		t.Errorf("minute label = %q, want 2026-07-01 10:05", got)
	}
}

func mustUnix(t *testing.T, label string, loc *time.Location) int64 {
	t.Helper()
	parsed, err := time.ParseInLocation("2006-01-02T15:04:05", label, loc)
	if err != nil {
		t.Fatalf("parse %s: %v", label, err)
	}
	return parsed.Unix() / 60 * 60
}

// TestQueryAnalyticsFoldsDSTFallBackHour pins the Go-side calendar fold (the
// GROUP BY label merge): the two UTC hours that share one fall-back local
// label aggregate into a single bucket, and across spring-forward the skipped
// hour simply never appears.
func TestQueryAnalyticsFoldsDSTFallBackHour(t *testing.T) {
	store := newTestStore(t, 0)
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	first01 := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC).Unix() / 60 * 60  // 01:00 EDT
	second01 := time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC).Unix() / 60 * 60 // 01:00 EST
	key := Key{Provider: "p", Model: "m"}
	if err := store.Flush(first01, map[Key]Counters{key: {Requests: 2, Input: 10, LastRequestAt: 100}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(second01, map[Key]Counters{key: {Requests: 3, Input: 15, LastRequestAt: 200}}); err != nil {
		t.Fatal(err)
	}

	buckets, err := store.queryAnalyticsIn(first01-60, second01+60, "p", "m", "hour", ny)
	if err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 1 {
		t.Fatalf("fall-back hour buckets = %d, want 1 (both passes fold): %+v", len(buckets), buckets)
	}
	if buckets[0].Requests != 5 || buckets[0].Input != 25 || buckets[0].LastRequestAt != 200 {
		t.Errorf("folded fall-back bucket = %+v, want requests 5/input 25/last 200", buckets[0])
	}
	if want := localCalendarStart("2026-11-01 01:00", "2006-01-02 15:04", "hour"); buckets[0].Bucket != want {
		t.Errorf("folded bucket start = %d, want %d", buckets[0].Bucket, want)
	}

	// Spring forward 2026-03-08: 01:59 EST then 03:00 EDT — two buckets, no
	// 02:00 anywhere.
	springBefore := time.Date(2026, 3, 8, 6, 59, 0, 0, time.UTC).Unix() / 60 * 60 // 01:59 EST
	springAfter := time.Date(2026, 3, 8, 7, 0, 0, 0, time.UTC).Unix() / 60 * 60   // 03:00 EDT
	springStore := newTestStore(t, 0)
	if err := springStore.Flush(springBefore, map[Key]Counters{key: {Requests: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := springStore.Flush(springAfter, map[Key]Counters{key: {Requests: 4}}); err != nil {
		t.Fatal(err)
	}
	spring, err := springStore.queryAnalyticsIn(springBefore-60, springAfter+60, "p", "m", "hour", ny)
	if err != nil {
		t.Fatal(err)
	}
	if len(spring) != 2 || spring[0].Requests != 1 || spring[1].Requests != 4 {
		t.Fatalf("spring-forward buckets = %+v, want two (1 req then 4 reqs)", spring)
	}
	wantBefore := localCalendarStart("2026-03-08 01:00", "2006-01-02 15:04", "hour")
	wantAfter := localCalendarStart("2026-03-08 03:00", "2006-01-02 15:04", "hour")
	if spring[0].Bucket != wantBefore || spring[1].Bucket != wantAfter {
		t.Errorf("spring-forward bucket starts = [%d, %d], want [%d (01:00), %d (03:00)]",
			spring[0].Bucket, spring[1].Bucket, wantBefore, wantAfter)
	}
}

func TestQueryAgentNamesWindowAndFilters(t *testing.T) {
	store := newTestStore(t, 0)
	mon := time.Date(2026, 1, 5, 9, 30, 0, 0, time.Local)
	min := func(ts time.Time) int64 { return ts.Unix() / 60 * 60 }
	if err := store.FlushAgents(min(mon), map[AgentKey]AgentCounters{
		{Agent: "codex", Provider: "p", Model: "m"}:  {Requests: 2, Input: 10, Output: 5},
		{Agent: "pi", Provider: "other", Model: "m"}: {Requests: 3, Input: 7},
	}); err != nil {
		t.Fatal(err)
	}

	names, err := store.QueryAgentNames(min(mon)-60, min(mon)+60, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 || names[0] != "codex" || names[1] != "pi" {
		t.Fatalf("agent names = %+v, want [codex pi]", names)
	}
	filtered, err := store.QueryAgentNames(min(mon)-60, min(mon)+60, "p", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 1 || filtered[0] != "codex" {
		t.Fatalf("provider-filtered names = %+v", filtered)
	}
	outOfRange, err := store.QueryAgentNames(min(mon)+120, min(mon)+180, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(outOfRange) != 0 {
		t.Fatalf("out-of-range names = %+v", outOfRange)
	}
}

// TestEarliestMinuteAllCoversMCPTables pins the all-tables all-time anchor:
// EarliestMinute stays LLM-only (minute_buckets/agent_buckets — the /api/tokens
// "Since" label and the LLM analytics clamp must not shift when MCP usage
// predates the first LLM bucket), while EarliestMinuteAll additionally spans
// the MCP pair (mcp_buckets AND mcp_tool_buckets) so from=0 windows on MCP
// surfaces keep MCP history that predates the first LLM bucket.
func TestEarliestMinuteAllCoversMCPTables(t *testing.T) {
	store := newTestStore(t, 0)
	if got := store.EarliestMinute(); got != 0 {
		t.Fatalf("empty store EarliestMinute = %d, want 0", got)
	}
	if got := store.EarliestMinuteAll(); got != 0 {
		t.Fatalf("empty store EarliestMinuteAll = %d, want 0", got)
	}

	// Oldest persisted bucket is a per-tool MCP row; the per-name MCP row and
	// the first LLM usage come later.
	const (
		toolMinute = int64(60)
		nameMinute = int64(120)
		llmMinute  = int64(3600)
	)
	if err := store.FlushMCPToolBuckets(toolMinute, []MCPToolBucketDelta{
		{Name: "web-search", Tool: "search", Kind: MCPKindServer, Calls: 1, LatencyMsSum: 10, LastCallAt: toolMinute},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushMCPBuckets(nameMinute, []MCPBucketDelta{
		{Name: "web-search", Kind: MCPKindServer, Calls: 1, LatencyMsSum: 10, LastCallAt: nameMinute},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(llmMinute, map[Key]Counters{
		{Provider: "z", Model: "m"}: {Requests: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(llmMinute, map[AgentKey]AgentCounters{
		{Agent: "codex"}: {Requests: 1},
	}); err != nil {
		t.Fatal(err)
	}

	if got := store.EarliestMinute(); got != llmMinute {
		t.Fatalf("EarliestMinute = %d, want %d (LLM tables only)", got, llmMinute)
	}
	if got := store.EarliestMinuteAll(); got != toolMinute {
		t.Fatalf("EarliestMinuteAll = %d, want %d (the MCP tool bucket is the oldest persisted bucket)", got, toolMinute)
	}
}

// Regression test for P2: QueryAgentNames must match pooled provider#accountID rows.
func TestQueryAgentNamesMatchesPooledProviders(t *testing.T) {
	store := newTestStore(t, 0)
	if err := store.FlushAgents(60, map[AgentKey]AgentCounters{
		{Agent: "claude-code", Provider: "anthropic#acct1", Model: "sonnet"}: {Requests: 2},
		{Agent: "codex", Provider: "openai", Model: "gpt-5"}:                 {Requests: 1},
	}); err != nil {
		t.Fatal(err)
	}

	names, err := store.QueryAgentNames(0, 120, "anthropic", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "claude-code" {
		t.Fatalf("QueryAgentNames(anthropic) = %+v, want [claude-code]", names)
	}
}

// Regression test for P2: minuteLabeler must compute label when the first row
// has minute == 0.
func TestQueryAnalyticsMinuteZeroBoundary(t *testing.T) {
	loc := time.FixedZone("UTC+5", 5*3600)
	labeler := minuteLabeler{granularity: "hour", loc: loc}
	if got := labeler.bucketLabel(0); got != "1970-01-01 05:00" {
		t.Fatalf("minuteLabeler.bucketLabel(0) = %q, want 1970-01-01 05:00", got)
	}

	store := newTestStore(t, 0)
	if err := store.Flush(0, map[Key]Counters{
		{Provider: "p", Model: "m"}: {Requests: 3},
	}); err != nil {
		t.Fatal(err)
	}
	buckets, err := store.queryAnalyticsIn(0, 60, "p", "m", "hour", loc)
	if err != nil {
		t.Fatal(err)
	}
	wantBucket := localCalendarStart("1970-01-01 05:00", "2006-01-02 15:04", "hour")
	if len(buckets) != 1 || buckets[0].Bucket != wantBucket || buckets[0].Requests != 3 {
		t.Fatalf("queryAnalyticsIn(0) = %+v, want bucket=%d requests=3", buckets, wantBucket)
	}
}

// F11 [P1]: QueryRange(bucketSecs <= 60) and QueryAgents filter with exact
// "AND provider = ?" instead of matching pooled "parent#<accountID>" keys,
// unlike QueryRange(bucketSecs > 60), QueryAnalytics, and QueryAgentNames.
func TestRepro_QueryRangeMinuteBucketMissesPooledProvider(t *testing.T) {
	store, err := Open(Options{Path: filepath.Join(t.TempDir(), "stats.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	minute := int64(1700000100)
	if err := store.Flush(minute, map[Key]Counters{
		{Provider: "aqp#acct1", Model: "glm-5"}: {Requests: 3, Input: 100},
	}); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	wide, err := store.QueryRange(minute-60, minute+60, "aqp", "", 300)
	if err != nil {
		t.Fatalf("QueryRange(300): %v", err)
	}
	if len(wide) != 1 {
		t.Fatalf("QueryRange(300) returned %d rows, want 1", len(wide))
	}

	raw, err := store.QueryRange(minute-60, minute+60, "aqp", "", 60)
	if err != nil {
		t.Fatalf("QueryRange(60): %v", err)
	}
	if len(raw) != 1 {
		t.Fatalf("BUG REPRODUCED: QueryRange(bucketSecs=60, provider=\"aqp\") returned %d rows (want 1 matching aqp#acct1), while bucketSecs=300 returned %d",
			len(raw), len(wide))
	}
}

func TestRepro_QueryAgentsMissesPooledProvider(t *testing.T) {
	store, err := Open(Options{Path: filepath.Join(t.TempDir(), "stats.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	minute := int64(1700000100)
	if err := store.FlushAgents(minute, map[AgentKey]AgentCounters{
		{Agent: "claude-code", Provider: "aqp#acct1", Model: "glm-5"}: {Requests: 4},
	}); err != nil {
		t.Fatalf("FlushAgents: %v", err)
	}

	rows, err := store.QueryAgents(minute-60, minute+60, "", "aqp", "", 60)
	if err != nil {
		t.Fatalf("QueryAgents: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("BUG REPRODUCED: QueryAgents(provider=\"aqp\") returned %d rows, want 1 matching aqp#acct1", len(rows))
	}
}

// TestNormalizeBucket covers the granularity-spec parser: durations, bare
// seconds, defaults, clamping, and round-up-to-60-multiple.
func TestNormalizeBucket(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"", 60},       // default -> raw 1m
		{"0", 60},      // explicit zero -> raw 1m
		{"1m", 60},     // 1 minute
		{"10m", 600},   // 10 minutes
		{"1h", 3600},   // 1 hour
		{"24h", 86400}, // 1 day (as 24h; "d" is not a Go duration unit)
		{"30", 60},     // 30s < 60 -> clamp to 60
		{"90", 120},    // 90s not a 60-multiple -> round up to 120
		{"120", 120},   // exact multiple
		{"garbage", 60},
	}
	for _, c := range cases {
		if got := NormalizeBucket(c.in); got != c.want {
			t.Errorf("NormalizeBucket(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}
