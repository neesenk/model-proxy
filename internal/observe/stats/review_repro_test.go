package stats

import (
	"path/filepath"
	"testing"
)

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
