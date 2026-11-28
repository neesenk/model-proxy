package stats

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImportLegacyTokensOnce(t *testing.T) {
	store := newTestStore(t, 0)
	path := filepath.Join(t.TempDir(), "token_usage.json")
	legacy := map[string]legacyTokenUsage{
		"zhipu\x00glm-5": {
			Input:         42,
			Output:        8,
			CacheCreation: 2,
			CacheRead:     3,
			Requests:      4,
		},
		"provider-only": {Input: 5},
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(1_700_000_123, 0)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	imported, err := store.ImportLegacyTokens(path)
	if err != nil {
		t.Fatal(err)
	}
	if imported != 2 {
		t.Fatalf("imported = %d, want 2", imported)
	}
	cumulative, err := store.LoadCumulative()
	if err != nil {
		t.Fatal(err)
	}
	got := cumulative[Key{Provider: "zhipu", Model: "glm-5"}]
	if got.Input != 42 || got.Output != 8 || got.CacheCreation != 2 ||
		got.CacheRead != 3 || got.TokenRequests != 4 {
		t.Errorf("legacy counters = %+v", got)
	}
	if cumulative[Key{Provider: "provider-only", Model: ""}].Input != 5 {
		t.Errorf("unsplit legacy key = %+v", cumulative)
	}
	rows, err := store.QueryRange(mtime.Unix()-120, mtime.Unix()+120, "", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Minute != mtime.Unix()/60*60 {
			t.Errorf("legacy minute = %d, want mtime floor %d", row.Minute, mtime.Unix()/60*60)
		}
	}

	again, err := store.ImportLegacyTokens(path)
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 {
		t.Errorf("second import = %d, want 0", again)
	}
}

func TestImportLegacyTokensMissingInvalidAndNonEmpty(t *testing.T) {
	store := newTestStore(t, 0)
	if imported, err := store.ImportLegacyTokens(filepath.Join(t.TempDir(), "missing.json")); err != nil || imported != 0 {
		t.Fatalf("missing import = %d, %v; want 0, nil", imported, err)
	}
	invalid := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalid, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ImportLegacyTokens(invalid); err == nil ||
		!strings.Contains(err.Error(), "parse legacy token_usage.json") {
		t.Fatalf("invalid import error = %v", err)
	}
	if err := store.Flush(60, map[Key]Counters{{Provider: "p", Model: "m"}: {Requests: 1}}); err != nil {
		t.Fatal(err)
	}
	if imported, err := store.ImportLegacyTokens(invalid); err != nil || imported != 0 {
		t.Fatalf("nonempty import = %d, %v; want 0, nil", imported, err)
	}
}

func TestAdditiveMigrationForLegacySchemasIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open(driver, "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE minute_buckets (
		provider TEXT NOT NULL,
		model TEXT NOT NULL,
		minute INTEGER NOT NULL,
		requests INTEGER NOT NULL DEFAULT 0,
		failovers INTEGER NOT NULL DEFAULT 0,
		rate_limited_429 INTEGER NOT NULL DEFAULT 0,
		failures INTEGER NOT NULL DEFAULT 0,
		input INTEGER NOT NULL DEFAULT 0,
		output INTEGER NOT NULL DEFAULT 0,
		cache_creation INTEGER NOT NULL DEFAULT 0,
		cache_read INTEGER NOT NULL DEFAULT 0,
		token_requests INTEGER NOT NULL DEFAULT 0,
		last_request_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (provider, model, minute)
	);
	CREATE TABLE agent_buckets (
		agent TEXT NOT NULL,
		provider TEXT NOT NULL,
		model TEXT NOT NULL,
		minute INTEGER NOT NULL,
		requests INTEGER NOT NULL DEFAULT 0,
		input INTEGER NOT NULL DEFAULT 0,
		output INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (agent, provider, model, minute)
	);
	INSERT INTO minute_buckets
		(provider, model, minute, requests, input, last_request_at)
		VALUES ('legacy-provider', 'legacy-model', 60, 2, 20, 100);
	INSERT INTO agent_buckets
		(agent, provider, model, minute, requests, input, output)
		VALUES ('legacy-agent', 'legacy-provider', 'legacy-model', 60, 3, 30, 10);`)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(Options{Path: path})
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	assertColumns(t, store, "minute_buckets", "latency_ms_sum", "ttft_ms_sum", "first_byte_count")
	assertColumns(t, store, "agent_buckets", "latency_ms_sum", "failures", "cache_creation", "cache_read", "first_byte_count")

	statsRows, err := store.QueryRange(0, 120, "", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(statsRows) != 1 || statsRows[0].Requests != 2 || statsRows[0].Input != 20 ||
		statsRows[0].LatencySum != 0 || statsRows[0].TTFTSum != 0 {
		t.Errorf("migrated minute row = %+v", statsRows)
	}
	agentRows, err := store.QueryAgents(0, 120, "", "", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(agentRows) != 1 || agentRows[0].Requests != 3 || agentRows[0].Input != 30 ||
		agentRows[0].Output != 10 || agentRows[0].CacheCreation != 0 || agentRows[0].CacheRead != 0 ||
		agentRows[0].LatencySum != 0 || agentRows[0].Failures != 0 {
		t.Errorf("migrated agent row = %+v", agentRows)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(Options{Path: path})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	assertColumns(t, reopened, "minute_buckets", "latency_ms_sum", "ttft_ms_sum", "first_byte_count")
	assertColumns(t, reopened, "agent_buckets", "latency_ms_sum", "failures", "cache_creation", "cache_read", "first_byte_count")
	if err := reopened.Flush(60, map[Key]Counters{
		{Provider: "legacy-provider", Model: "legacy-model"}: {
			Requests: 1, Input: 5, LastRequestAt: 200, LatencySum: 400, TTFTSum: 100, FirstByteCount: 1,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.FlushAgents(60, map[AgentKey]AgentCounters{
		{Agent: "legacy-agent", Provider: "legacy-provider", Model: "legacy-model"}: {
			Requests: 2, Input: 5, Output: 6, CacheCreation: 3, CacheRead: 7, LatencySum: 700, FirstByteCount: 2, Failures: 1,
		},
	}); err != nil {
		t.Fatal(err)
	}
	statsRows, _ = reopened.QueryRange(0, 120, "", "", 60)
	if len(statsRows) != 1 || statsRows[0].Requests != 3 || statsRows[0].Input != 25 ||
		statsRows[0].LastRequestAt != 200 || statsRows[0].LatencySum != 400 ||
		statsRows[0].TTFTSum != 100 || statsRows[0].FirstByteCount != 1 {
		t.Errorf("post-reopen minute upsert = %+v", statsRows)
	}
	agentRows, _ = reopened.QueryAgents(0, 120, "", "", "", 60)
	if len(agentRows) != 1 || agentRows[0].Requests != 5 || agentRows[0].Input != 35 ||
		agentRows[0].Output != 16 || agentRows[0].CacheCreation != 3 || agentRows[0].CacheRead != 7 ||
		agentRows[0].LatencySum != 700 || agentRows[0].FirstByteCount != 2 || agentRows[0].Failures != 1 {
		t.Errorf("post-reopen agent upsert = %+v", agentRows)
	}
}

func assertColumns(t *testing.T, store *Store, table string, expected ...string) {
	t.Helper()
	columns, err := store.columnSet(table)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range expected {
		if !columns[name] {
			t.Errorf("%s missing column %s: %+v", table, name, columns)
		}
	}
}

// TestFirstByteCountBackfillsRowsFromBeforeTheColumn: rows written before
// first_byte_count existed carry no count, yet every committed request used
// to record one latency observation — their sample count IS their request
// count. Opening the store adds the column and backfills exactly the rows
// with first-byte sums, so those averages stay what they were and stay
// additively mergeable with counted rows (calendar folds, provider-key
// renames, the boot seed); rows without sums keep no count. The backfill runs
// when the column is added — never again.
func TestFirstByteCountBackfillsRowsFromBeforeTheColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.db")
	seed, err := Open(Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	// Recreate the schema these rows were written under: no sample column.
	db, err := sql.Open(driver, "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		ALTER TABLE minute_buckets DROP COLUMN first_byte_count;
		ALTER TABLE agent_buckets DROP COLUMN first_byte_count;
		INSERT INTO minute_buckets (provider, model, minute, requests, latency_ms_sum, ttft_ms_sum, duration_ms_sum) VALUES
			('legacy', 'm', 60, 4, 1000, 2000, 8000),
			('nosums', 'm', 60, 5, 0, 0, 9000),
			('ttftonly', 'm', 60, 2, 0, 600, 0);
		INSERT INTO agent_buckets (agent, provider, model, minute, requests, latency_ms_sum, ttft_ms_sum) VALUES
			('pi', 'legacy', 'm', 60, 4, 1000, 2000),
			('pi', 'nosums', 'm', 60, 5, 0, 0);`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	want := map[string]struct {
		samples           uint64
		latencyMs, ttftMs float64
	}{
		"legacy":   {4, 250, 500},
		"nosums":   {0, 0, 0},
		"ttftonly": {2, 0, 300},
	}
	rows, err := store.QueryRange(60, 60, "", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		expected, ok := want[row.Provider]
		if !ok {
			continue
		}
		seen[row.Provider] = true
		if row.FirstByteCount != expected.samples || row.AvgLatencyMs != expected.latencyMs || row.AvgTtftMs != expected.ttftMs {
			t.Errorf("%s after migration = samples %d / lat %.1f / ttft %.1f, want %d / %.1f / %.1f", row.Provider, row.FirstByteCount, row.AvgLatencyMs, row.AvgTtftMs, expected.samples, expected.latencyMs, expected.ttftMs)
		}
	}
	if len(seen) != len(want) {
		t.Errorf("migrated rows seen = %v, want all of %v", seen, mapKeys(want))
	}
	agents, err := store.QueryAgents(60, 60, "", "", "", 60)
	if err != nil {
		t.Fatal(err)
	}
	agentSamples := map[string]uint64{}
	for _, row := range agents {
		agentSamples[row.Provider] = row.FirstByteCount
	}
	if agentSamples["legacy"] != 4 || agentSamples["nosums"] != 0 {
		t.Errorf("migrated agent samples = %v, want legacy 4 / nosums 0", agentSamples)
	}
	if got := store.LoadCumulativeMust(t)[Key{Provider: "legacy", Model: "m"}].FirstByteCount; got != 4 {
		t.Errorf("boot-seed samples for legacy = %d, want 4", got)
	}

	// Idempotent: a reopen neither re-runs the backfill nor touches rows
	// written with their own count.
	if err := store.Flush(120, map[Key]Counters{
		{Provider: "legacy", Model: "m"}: {Requests: 3, LatencySum: 900, TTFTSum: 990, FirstByteCount: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	rows, err = reopened.QueryRange(60, 120, "legacy", "m", 60)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows after reopen = %+v (err %v), want two minutes", rows, err)
	}
	for _, row := range rows {
		expected := uint64(4)
		if row.Minute == 120 {
			expected = 3
		}
		if row.FirstByteCount != expected {
			t.Errorf("minute %d samples after reopen = %d, want %d (backfill must not run twice)", row.Minute, row.FirstByteCount, expected)
		}
	}
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

// LoadCumulativeMust is LoadCumulative with a test-fatal error path.
func (s *Store) LoadCumulativeMust(t *testing.T) map[Key]Counters {
	t.Helper()
	cumulative, err := s.LoadCumulative()
	if err != nil {
		t.Fatal(err)
	}
	return cumulative
}
