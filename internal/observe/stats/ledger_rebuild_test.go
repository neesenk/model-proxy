package stats

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// miniIndexSchema is the ledger tests' stand-in for the request-log index:
// the columns the rebuild reads, with the names, types and defaults of the
// real schema (requestlog.Indexer.migrate; kind arrives through the
// ensureColumns ALTER as TEXT NOT NULL with an empty default). The contract
// against an index the real Indexer built — which this copy cannot prove —
// is pinned by r6_ledger_rebuild_index_contract_test.go.
const miniIndexSchema = `CREATE TABLE records (
	ts TEXT NOT NULL, provider TEXT NOT NULL, upstream_model TEXT NOT NULL, agent TEXT NOT NULL,
	status INTEGER NOT NULL,
	input INTEGER NOT NULL, output INTEGER NOT NULL,
	cache_read INTEGER NOT NULL, cache_creation INTEGER NOT NULL,
	shadow INTEGER NOT NULL,
	attempt_only INTEGER NOT NULL DEFAULT 0,
	kind TEXT NOT NULL DEFAULT '')`

// seedLedgerFixture opens a stats store with one pre-cutoff minute bucket
// carrying the historical double-count ledger (input inclusive of cache_read,
// inflated output) plus a matching request-log index with the correct ledger,
// and returns both handles.
func seedLedgerFixture(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := Open(Options{Path: filepath.Join(dir, "stats.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	minute := int64(1791520380) // epoch minute of 2026-10-09T12:33:0x+08:00 (sqlite strftime conversion), pre-cutoff
	if err := store.Flush(minute, map[Key]Counters{
		{Provider: "deepseek", Model: "m"}: {
			Requests: 3, Input: 500, Output: 90, CacheRead: 200, TokenRequests: 3,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(minute, map[AgentKey]AgentCounters{
		{Agent: "claude-code", Provider: "deepseek", Model: "m"}: {
			Requests: 3, Input: 500, Output: 90, CacheRead: 200,
		},
	}); err != nil {
		t.Fatal(err)
	}

	idxPath := filepath.Join(dir, "index.db")
	idx, err := sql.Open("sqlite", idxPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if _, err := idx.Exec(miniIndexSchema); err != nil {
		t.Fatal(err)
	}
	// The correct ledger: input EXCLUDES the cache hit (300), output without
	// the repetition inflation (30). Three 200s + one 400 (the bad-body storm
	// shape: served but not a successful request) in the same minute.
	for i := 0; i < 3; i++ {
		if _, err := idx.Exec(`INSERT INTO records
			(ts, provider, upstream_model, agent, status, input, output, cache_read, cache_creation, shadow, attempt_only, kind)
			VALUES (?, 'deepseek', 'm', 'claude-code', 200, 100, 10, 66, 5, 0, 0, '')`,
			"2026-10-09T12:33:"+itoa2(i)+"+08:00"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := idx.Exec(`INSERT INTO records
		(ts, provider, upstream_model, agent, status, input, output, cache_read, cache_creation, shadow, attempt_only, kind)
		VALUES ('2026-10-09T12:33:30+08:00', 'deepseek', 'm', 'claude-code', 400, 0, 0, 0, 0, 0, 0, '')`); err != nil {
		t.Fatal(err)
	}
	// The committed bucket carries the legacy double counts AND the 4xx-inclusive
	// request count (4 records counted as 4 requests; token_requests stays 3 —
	// the usage counter only ever counted token-bearing commits).
	if _, err := store.db.Exec(`UPDATE minute_buckets SET requests = 4, token_requests = 3`); err != nil {
		t.Fatal(err)
	}
	return store, idxPath
}

func itoa2(i int) string {
	if i < 10 {
		return "0" + string(rune('0'+i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}

func TestRebuildTokenLedgerRewritesPreCutoffBuckets(t *testing.T) {
	store, idxPath := seedLedgerFixture(t)

	rebuilt, skipped, err := store.RebuildTokenLedger(idxPath)
	if err != nil || rebuilt != 2 || skipped != 0 {
		t.Fatalf("rebuild = (%d, %d, %v), want (2, 0, nil)", rebuilt, skipped, err)
	}
	rows, err := store.QueryRange(0, 1791600000, "deepseek", "m", 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	got := rows[0]
	if got.Input != 300 || got.Output != 30 || got.CacheRead != 198 || got.CacheCreation != 15 {
		t.Fatalf("rebuilt bucket = input=%d output=%d cr=%d cc=%d, want 300/30/198/15",
			got.Input, got.Output, got.CacheRead, got.CacheCreation)
	}
	if got.Requests != 3 {
		t.Fatalf("rebuilt bucket requests = %d, want 3 (2xx-only; the 400 leg no longer counts)", got.Requests)
	}
	agents, err := store.QueryAgents(0, 1791600000, "claude-code", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var aIn, aCR uint64
	for _, a := range agents {
		aIn += a.Input
		aCR += a.CacheRead
	}
	if aIn != 300 || aCR != 198 {
		t.Fatalf("rebuilt agent rows = in=%d cr=%d, want 300/198", aIn, aCR)
	}

	// Idempotent: a second rebuild finds the buckets already equal.
	rebuilt, skipped, err = store.RebuildTokenLedger(idxPath)
	if err != nil || rebuilt != 2 || skipped != 0 {
		t.Fatalf("second rebuild = (%d, %d, %v), want (2, 0, nil)", rebuilt, skipped, err)
	}
}

// TestRebuildTokenLedgerSkipsCountMismatch: a bucket whose request-log record
// count diverges from its committed token_requests (a log gap) is left with
// its committed values — the defensive no-destroy rule.
func TestRebuildTokenLedgerSkipsCountMismatch(t *testing.T) {
	store, idxPath := seedLedgerFixture(t)
	// Halve the committed token_requests so the aggregate count (3) no longer
	// matches within 10%.
	if _, err := store.db.Exec(`UPDATE minute_buckets SET token_requests = 1`); err != nil {
		t.Fatal(err)
	}
	rebuilt, skipped, err := store.RebuildTokenLedger(idxPath)
	if err != nil || rebuilt != 1 || skipped != 1 {
		t.Fatalf("rebuild = (%d, %d, %v), want minute-skips: (1, 1, nil)", rebuilt, skipped, err)
	}
	rows, err := store.QueryRange(0, 1791600000, "deepseek", "m", 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	// The mismatched minute bucket keeps its committed (wrong) values.
	if rows[0].Input != 500 || rows[0].CacheRead != 200 {
		t.Fatalf("mismatched bucket must keep committed values, got %+v", rows[0])
	}
}

// TestRepairImpossibleLedgers pins the physical-bounds sweep: a committed
// ledger beyond per-request physical ceilings is scanner-era corruption with
// no surviving per-request source (the real 2026-10-11 step-plan pocket —
// 16 requests inflated into 116M output / 2.24B input, mirrored in
// agent_buckets), so the token columns are zeroed while requests,
// token_requests, the timing sums and their first-byte sample count stay
// true. Boundary ledgers and sane
// buckets are untouched, and the sweep runs even with no request-log index.
func TestRepairImpossibleLedgers(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(Options{Path: filepath.Join(dir, "stats.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	minute := int64(1791676800) // 2026-10-11T00:00:00Z
	if err := store.Flush(minute, map[Key]Counters{
		// The corrupted pocket, verbatim from the live database.
		{Provider: "step-plan#d151c3f7a315314f", Model: "step-5-preview"}: {
			Requests: 16, Input: 2243199733, Output: 116467934,
			CacheCreation: 1048576, CacheRead: 2097152, TokenRequests: 16,
			LatencySum: 160000, TTFTSum: 80000, FirstByteCount: 16, DurationSum: 320000, GenSum: 240000,
		},
		// Boundary ledger: output exactly requests×128k — impossible is a
		// STRICT bound; this stays untouched.
		{Provider: "p", Model: "boundary"}: {
			Requests: 16, Output: 16 * maxOutputTokensPerRequest, TokenRequests: 16,
		},
		// Sane heavy ledger.
		{Provider: "p", Model: "sane"}: {
			Requests: 1000, Input: 2000000, Output: 2000000, TokenRequests: 1000,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushAgents(minute, map[AgentKey]AgentCounters{
		{Agent: "kimi-code-cli", Provider: "step-plan#d151c3f7a315314f", Model: "step-5-preview"}: {
			Requests: 16, Input: 2243199733, Output: 116467934, LatencySum: 160000, FirstByteCount: 16,
		},
		{Agent: "codex", Provider: "p", Model: "sane"}: {Requests: 5, Output: 9000},
	}); err != nil {
		t.Fatal(err)
	}

	// No request-log index at all: the sweep still repairs.
	reset, skipped, err := store.RebuildTokenLedger("")
	if err != nil || skipped != 0 || reset != 2 {
		t.Fatalf("sweep-only rebuild = (%d, %d, %v), want resets minute+agent: (2, 0, nil)", reset, skipped, err)
	}

	rows, err := store.QueryRange(0, minute+60, "", "", 0)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %d, %v", len(rows), err)
	}
	byModel := map[string]Bucket{}
	for _, r := range rows {
		byModel[r.Model] = r
	}
	corrupt := byModel["step-5-preview"]
	if corrupt.Input != 0 || corrupt.Output != 0 || corrupt.CacheCreation != 0 || corrupt.CacheRead != 0 {
		t.Errorf("corrupt pocket tokens = %+v, want zeroed", corrupt)
	}
	if corrupt.Requests != 16 || corrupt.LatencySum != 160000 || corrupt.TTFTSum != 80000 || corrupt.FirstByteCount != 16 || corrupt.DurationSum != 320000 {
		t.Errorf("corrupt pocket truth columns must survive = %+v", corrupt)
	}
	if b := byModel["boundary"]; b.Output != 16*maxOutputTokensPerRequest || b.Requests != 16 {
		t.Errorf("boundary ledger must stay untouched, got %+v", b)
	}
	if s := byModel["sane"]; s.Output != 2000000 || s.Input != 2000000 {
		t.Errorf("sane ledger must stay untouched, got %+v", s)
	}

	agents, err := store.QueryAgents(0, minute+60, "", "", "", 0)
	if err != nil || len(agents) != 2 {
		t.Fatalf("agent rows = %+v, %v", agents, err)
	}
	for _, a := range agents {
		if a.Agent == "kimi-code-cli" {
			if a.Input != 0 || a.Output != 0 || a.Requests != 16 || a.LatencySum != 160000 || a.FirstByteCount != 16 {
				t.Errorf("corrupt agent pocket = %+v, want tokens zeroed, truth intact", a)
			}
		} else if a.Output != 9000 {
			t.Errorf("sane agent row must stay untouched, got %+v", a)
		}
	}

	// Idempotent: a zeroed ledger no longer exceeds any bound.
	if reset, _, err := store.RebuildTokenLedger(""); err != nil || reset != 0 {
		t.Fatalf("second sweep = (%d, %v), want (0, nil)", reset, err)
	}
}
