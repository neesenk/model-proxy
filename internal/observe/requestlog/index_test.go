package requestlog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeJSONL(t *testing.T, path string, recs ...Record) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIndexSummariesFacetsFailoverFoldAndFilters(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, "requests-20260728-0001.log"),
		// Request r1: failed leg on p1#acc1, committed on p2#acc2.
		Record{
			Ts: "2026-07-28T10:00:00Z", RequestID: "r1", SessionID: "s1",
			Exposed: "glm", CalledModel: "glm", UpstreamModel: "glm-5",
			Provider: "p1#acc1", Agent: "claude-code", Attempt: 0, AttemptOnly: true,
			Status: 500, LatencyMs: 40, ResponseBody: "upstream err",
		},
		Record{
			Ts: "2026-07-28T10:00:00Z", RequestID: "r1", SessionID: "s1",
			Exposed: "glm", CalledModel: "glm", UpstreamModel: "glm-5",
			Provider: "p2#acc2", Agent: "claude-code", Attempt: 1,
			Status: 200, LatencyMs: 120, TTFTMs: 30,
			RequestBody: "req-1", ResponseBody: "resp-1",
			Usage: &RecordUsage{Input: 100, Output: 20, CacheRead: 50, CacheCreation: 10},
		},
		// Request r2: unanswered (two legs, no commit) → newest leg survives with earlier leg folded.
		Record{
			Ts: "2026-07-28T10:01:00Z", RequestID: "r2", SessionID: "s2",
			Exposed: "gpt", CalledModel: "gpt", UpstreamModel: "gpt-5",
			Provider: "p1#acc1", Agent: "codex", Attempt: 0, AttemptOnly: true,
			Status: 429, LatencyMs: 10,
		},
		Record{
			Ts: "2026-07-28T10:01:00Z", RequestID: "r2", SessionID: "s2",
			Exposed: "gpt", CalledModel: "gpt", UpstreamModel: "gpt-5",
			Provider: "p3", Agent: "codex", Attempt: 1, AttemptOnly: true,
			Status: 502, LatencyMs: 25,
		},
		// MCP row sharing the directory (unsplit).
		Record{
			Ts: "2026-07-28T10:02:00Z", RequestID: "m1", Kind: "mcp", Tool: "search",
			Exposed: "srv", CalledModel: "srv", Provider: "srv", Status: 200,
		},
	)

	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// All rows (UsageOnly=true): m1, r2 (surviving leg), r1 (committed with failed hop).
	rows, facets, err := idx.SummariesWithFacets(Filter{Limit: 10, UsageOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0].RequestID != "m1" || rows[1].RequestID != "r2" || rows[2].RequestID != "r1" {
		t.Fatalf("summaries = %+v", rows)
	}
	if len(rows[2].FailedHops) != 1 || rows[2].FailedHops[0].Provider != "p1#acc1" || rows[2].FailedHops[0].Status != 500 {
		t.Fatalf("r1 failed_hops = %+v", rows[2].FailedHops)
	}
	if rows[2].Input != 100 || rows[2].Output != 20 || rows[2].CacheRead != 50 || rows[2].CacheCreation != 10 {
		t.Fatalf("r1 usage = %+v", rows[2])
	}
	if !rows[1].AttemptOnly || rows[1].Provider != "p3" || len(rows[1].FailedHops) != 1 || rows[1].FailedHops[0].Status != 429 {
		t.Fatalf("r2 unanswered survivor = %+v", rows[1])
	}
	// Facets strip #accountID and exclude attempt_only rows.
	if len(facets.Providers) != 2 || facets.Providers[0] != "p2" || facets.Providers[1] != "srv" {
		t.Fatalf("facets.Providers = %v, want [p2 srv]", facets.Providers)
	}

	// Filter Kind=llm hides mcp from BOTH rows and facets.
	llmRows, llmFacets, err := idx.SummariesWithFacets(Filter{Kind: "llm", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(llmRows) != 2 || llmRows[1].Input != 0 { // UsageOnly=false zeroes usage
		t.Fatalf("llm rows = %+v", llmRows)
	}
	if len(llmFacets.Providers) != 1 || llmFacets.Providers[0] != "p2" {
		t.Fatalf("llm facets = %+v", llmFacets)
	}

	// Filter ErrorsOnly + Model + Provider + Agent + From/To.
	errRows, _, err := idx.SummariesWithFacets(Filter{
		ErrorsOnly: true,
		Model:      "GPT",
		Provider:   "P3",
		Agent:      "codex",
		From:       time.Date(2026, 7, 28, 10, 0, 30, 0, time.UTC),
		To:         time.Date(2026, 7, 28, 10, 1, 30, 0, time.UTC),
	})
	if err != nil || len(errRows) != 1 || errRows[0].RequestID != "r2" {
		t.Fatalf("filtered rows = (%+v, %v)", errRows, err)
	}

	// Detail seeks full bodies newest-first (committed row first, leg second).
	detail, err := idx.Detail("r1")
	if err != nil || len(detail) != 2 || detail[0].ResponseBody != "resp-1" || detail[1].ResponseBody != "upstream err" {
		t.Fatalf("Detail(r1) = (%+v, %v)", detail, err)
	}
}

func TestIndexSessionsKeyUsageAndMCPSplitPrefix(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, "requests-20260728-0001.log"),
		Record{
			Ts: "2026-07-28T10:00:00Z", RequestID: "r1", SessionID: "s1",
			CalledModel: "glm", UpstreamModel: "glm-5", Provider: "p1", Agent: "a1",
			APIKeyID: "k1", Status: 200, Usage: &RecordUsage{Input: 10, Output: 5, CacheRead: 2},
		},
		Record{
			Ts: "2026-07-28T10:05:00Z", RequestID: "r2", SessionID: "s1",
			CalledModel: "glm", UpstreamModel: "glm-5", Provider: "p2", Agent: "a2",
			APIKeyID: "k1", Status: 500, Usage: &RecordUsage{Input: 4, Output: 1},
		},
		Record{
			Ts: "2026-07-28T10:06:00Z", RequestID: "r3", SessionID: "s2",
			CalledModel: "gpt", UpstreamModel: "gpt-5", Provider: "p1", Agent: "a1",
			APIKeyID: "k2", Status: 200, Usage: &RecordUsage{Input: 20, Output: 10},
		},
		// Attempt-only row must not count toward sessions or key usage.
		Record{
			Ts: "2026-07-28T10:07:00Z", RequestID: "r3", SessionID: "s2",
			CalledModel: "gpt", Provider: "p2", APIKeyID: "k2", Status: 502, AttemptOnly: true,
		},
	)
	// Also put an mcp-*.log in the same dir to verify prefix scoping.
	writeJSONL(t, filepath.Join(dir, "mcp-20260728-0001.log"),
		Record{Ts: "2026-07-28T10:08:00Z", RequestID: "m1", Kind: "mcp", Tool: "fetch", Provider: "srv", Status: 200},
	)

	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	costOf := func(provider, model string, u Usage) float64 {
		return float64(u.Input+u.Output) * 0.01
	}
	// Ranked newest-first: s2 then s1.
	sessions, err := idx.SessionSummaries(10, costOf)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 || sessions[0].SessionID != "s2" || sessions[1].SessionID != "s1" {
		t.Fatalf("sessions = %+v", sessions)
	}
	s1 := sessions[1]
	if s1.Requests != 2 || s1.Errors != 1 || s1.Usage != (Usage{Input: 14, Output: 6, CacheRead: 2}) {
		t.Fatalf("s1 = %+v", s1)
	}
	// Providers ordered newest-first: p2 (10:05) before p1 (10:00).
	if len(s1.Providers) != 2 || s1.Providers[0] != "p2" || s1.Providers[1] != "p1" {
		t.Fatalf("s1.Providers = %v, want [p2 p1]", s1.Providers)
	}
	if s1.CostUSD < 0.199 || s1.CostUSD > 0.201 {
		t.Fatalf("s1.CostUSD = %v, want 0.20", s1.CostUSD)
	}
	// limit <= 0 returns all sessions too.
	allSessions, err := idx.SessionSummaries(0, nil)
	if err != nil || len(allSessions) != 2 {
		t.Fatalf("allSessions = (%+v, %v)", allSessions, err)
	}

	// KeyUsage aggregates LLM rows only, sorted by requests desc.
	ku, err := idx.KeyUsage(Filter{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ku) != 3 {
		t.Fatalf("KeyUsage(all) = %+v", ku)
	}
	k1, err := idx.KeyUsage(Filter{
		From: time.Date(2026, 7, 28, 10, 4, 0, 0, time.UTC),
		To:   time.Date(2026, 7, 28, 10, 6, 0, 0, time.UTC),
	}, "k1")
	if err != nil || len(k1) != 1 || k1[0].Failures != 1 || k1[0].Input != 4 {
		t.Fatalf("KeyUsage(k1 window) = (%+v, %v)", k1, err)
	}

	// Split MCP prefix index sees ONLY mcp-*.log.
	mcpDir := t.TempDir()
	writeJSONL(t, filepath.Join(mcpDir, "mcp-20260728-0001.log"),
		Record{Ts: "2026-07-28T10:08:00Z", RequestID: "m1", Kind: "mcp", Tool: "fetch", Provider: "srv", Status: 200},
	)
	writeJSONL(t, filepath.Join(mcpDir, "requests-20260728-0001.log"),
		Record{Ts: "2026-07-28T10:09:00Z", RequestID: "ignored", Provider: "p", Status: 200},
	)
	mcpIdx, err := OpenIndex(mcpDir, MCPFilePrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer mcpIdx.Close()
	mcpRows, _, err := mcpIdx.SummariesWithFacets(Filter{Kind: "mcp", Limit: 10})
	if err != nil || len(mcpRows) != 1 || mcpRows[0].RequestID != "m1" {
		t.Fatalf("mcpIdx rows = (%+v, %v)", mcpRows, err)
	}
}

func TestIndexSelfHealRebuildSyncAndVanishedFile(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "requests-20260728-0001.log")
	writeJSONL(t, logPath,
		Record{Ts: "2026-07-28T10:00:00Z", RequestID: "r1", Provider: "p", Status: 200, ResponseBody: "hello"},
	)

	// 1. Corrupt index.db self-heals on OpenIndex.
	dbPath := filepath.Join(dir, indexFileName)
	if err := os.WriteFile(dbPath, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatalf("OpenIndex corrupt self-heal: %v", err)
	}
	if recs, err := idx.Detail("r1"); err != nil || len(recs) != 1 || recs[0].ResponseBody != "hello" {
		t.Fatalf("after self-heal Detail(r1) = (%+v, %v)", recs, err)
	}
	_ = idx.Close()

	// 2. Old PRAGMA user_version triggers clean schema rebuild from JSONL.
	rawDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`PRAGMA user_version = 1; DROP TABLE records;`); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	idx, err = OpenIndex(dir, "")
	if err != nil {
		t.Fatalf("OpenIndex version rebuild: %v", err)
	}
	defer idx.Close()
	if recs, err := idx.Detail("r1"); err != nil || len(recs) != 1 {
		t.Fatalf("after version rebuild Detail(r1) = (%+v, %v)", recs, err)
	}

	// 3. Truncated/replaced file re-indexes from zero on Sync().
	writeJSONL(t, logPath,
		Record{Ts: "2026-07-28T10:01:00Z", RequestID: "r2", Provider: "p", Status: 201},
	)
	if err := idx.Sync(); err != nil {
		t.Fatal(err)
	}
	if rows, _, err := idx.SummariesWithFacets(Filter{Limit: 10}); err != nil || len(rows) != 1 || rows[0].RequestID != "r2" {
		t.Fatalf("after truncation Sync = (%+v, %v)", rows, err)
	}

	// 4. Externally deleted file is auto-pruned on Detail ENOENT.
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if recs, err := idx.Detail("r2"); err != nil || len(recs) != 0 {
		t.Fatalf("Detail after external delete = (%+v, %v), want empty", recs, err)
	}
	if rows, _, err := idx.SummariesWithFacets(Filter{Limit: 10}); err != nil || len(rows) != 0 {
		t.Fatalf("index still held vanished file rows: (%+v, %v)", rows, err)
	}
}

// Regression test for R1.4b: OpenIndex must self-heal when openIndexDB succeeds
// (valid SQLite header) but ensureSchema() or Sync() fails on missing/corrupt schema.
func TestOpenIndexSelfHealsWhenSchemaOrSyncFails(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, "requests-20260728-0001.log"),
		Record{Ts: "2026-07-28T10:00:00Z", RequestID: "r1", Provider: "p", Status: 200, ResponseBody: "hello"},
	)

	dbPath := filepath.Join(dir, indexFileName)
	rawDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Pretend schema version matches current version, while files/records tables are absent.
	if _, err := rawDB.Exec(`PRAGMA user_version = 2;`); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatalf("OpenIndex did not self-heal on broken schema/sync: %v", err)
	}
	defer idx.Close()

	recs, err := idx.Detail("r1")
	if err != nil || len(recs) != 1 || recs[0].ResponseBody != "hello" {
		t.Fatalf("after self-heal Detail(r1) = (%+v, %v)", recs, err)
	}
}

// Regression test for R1.4c: mcp_split with mcp_dir == dir must use distinct
// SQLite index files so neither stream deletes the other's rows.
func TestOpenIndexSharedDirectoryMCPSplitUsesDistinctDB(t *testing.T) {
	sharedDir := t.TempDir()
	writeJSONL(t, filepath.Join(sharedDir, "requests-20260728-0001.log"),
		Record{Ts: "2026-07-28T10:00:00Z", RequestID: "llm-1", Provider: "p", CalledModel: "m", Status: 200},
	)
	writeJSONL(t, filepath.Join(sharedDir, "mcp-20260728-0001.log"),
		Record{Ts: "2026-07-28T10:01:00Z", RequestID: "mcp-1", Kind: "mcp", Tool: "search", Provider: "srv", Status: 200},
	)

	llmIdx, err := OpenIndex(sharedDir, DefaultFilePrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer llmIdx.Close()

	mcpIdx, err := OpenIndex(sharedDir, MCPFilePrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer mcpIdx.Close()

	if err := llmIdx.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := mcpIdx.Sync(); err != nil {
		t.Fatal(err)
	}

	if recs, err := llmIdx.Detail("llm-1"); err != nil || len(recs) != 1 {
		t.Fatalf("llmIdx lost llm-1: recs=%+v, err=%v", recs, err)
	}
	if recs, err := llmIdx.Detail("mcp-1"); err != nil || len(recs) != 0 {
		t.Fatalf("llmIdx leaked mcp-1: recs=%+v, err=%v", recs, err)
	}
	if recs, err := mcpIdx.Detail("mcp-1"); err != nil || len(recs) != 1 {
		t.Fatalf("mcpIdx lost mcp-1: recs=%+v, err=%v", recs, err)
	}
	if recs, err := mcpIdx.Detail("llm-1"); err != nil || len(recs) != 0 {
		t.Fatalf("mcpIdx leaked llm-1: recs=%+v, err=%v", recs, err)
	}
	if _, err := os.Stat(filepath.Join(sharedDir, "mcp-index.db")); err != nil {
		t.Fatalf("expected mcp-index.db in shared dir: %v", err)
	}
}

// Regression test for P2: SessionSummaries must filter kind=” in both ranking
// and aggregation queries, and skip empty provider/model names.
func TestSessionSummariesExcludesMCPAndEmptyProviderOrModel(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, "requests-20260728-0001.log"),
		Record{
			Ts: "2026-07-28T10:00:00Z", RequestID: "llm-1", SessionID: "s-llm",
			CalledModel: "glm", UpstreamModel: "glm-5", Provider: "p1", Status: 200,
		},
		// Same session with an MCP record (newer ts): must not count in LLM session summary.
		Record{
			Ts: "2026-07-28T10:02:00Z", RequestID: "mcp-shared", SessionID: "s-llm",
			Kind: "mcp", Provider: "srv", CalledModel: "srv", Status: 200,
		},
		// MCP-only session with newest ts: must not appear in SessionSummaries or steal limit=1 slot.
		Record{
			Ts: "2026-07-28T10:05:00Z", RequestID: "mcp-only", SessionID: "s-mcp-only",
			Kind: "mcp", Provider: "srv", CalledModel: "srv", Status: 200,
		},
		// Unrouted error record with empty provider and empty model.
		Record{
			Ts: "2026-07-28T09:59:00Z", RequestID: "unrouted-1", SessionID: "s-unrouted",
			Provider: "", CalledModel: "", UpstreamModel: "", Status: 400,
		},
	)

	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	top1, err := idx.SessionSummaries(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(top1) != 1 || top1[0].SessionID != "s-llm" {
		t.Fatalf("SessionSummaries(limit=1) = %+v, want [s-llm] (MCP-only session must not rank)", top1)
	}

	all, err := idx.SessionSummaries(10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("SessionSummaries = %+v, want 2 LLM sessions (s-llm, s-unrouted)", all)
	}
	byID := map[string]SessionSummary{}
	for _, s := range all {
		byID[s.SessionID] = s
	}
	llm := byID["s-llm"]
	if llm.Requests != 1 || len(llm.Providers) != 1 || llm.Providers[0] != "p1" || len(llm.Models) != 1 || llm.Models[0] != "glm-5" {
		t.Fatalf("s-llm = %+v, want Requests=1 Providers=[p1] Models=[glm-5]", llm)
	}
	unrouted := byID["s-unrouted"]
	if len(unrouted.Providers) != 0 || len(unrouted.Models) != 0 {
		t.Fatalf("s-unrouted = %+v, want empty Providers and Models (no empty strings)", unrouted)
	}
}

func TestOpenIndexDeferredAndFreelistReclaim(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "requests-20260728-0001.log")
	writeJSONL(t, logPath, Record{
		Ts: "2026-07-28T10:00:00Z", RequestID: "r-def", SessionID: "s1",
		CalledModel: "glm", UpstreamModel: "glm-5", Provider: "p1", Status: 200,
		RequestBody: `{"messages":[{"role":"user","content":"hello"}]}`,
		TurnKey:     "tk-1",
		Schedule:    &ScheduleDecision{Source: "quota", Note: "ok"},
		Usage:       &RecordUsage{Input: 10, Output: 5, CacheRead: 3, CacheCreation: 1},
	})

	// OpenIndexDeferred must NOT run Sync synchronously.
	idx, err := OpenIndexDeferred(dir, "")
	if err != nil {
		t.Fatalf("OpenIndexDeferred: %v", err)
	}
	defer idx.Close()
	summaries, _, err := idx.SummariesWithFacets(Filter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 0 {
		t.Fatalf("expected 0 rows before Sync, got %d", len(summaries))
	}
	// Newly created DB must have auto_vacuum = INCREMENTAL (2).
	var autoVac int
	if err := idx.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&autoVac); err != nil || autoVac != 2 {
		t.Fatalf("auto_vacuum = %d (err=%v), want 2 (INCREMENTAL)", autoVac, err)
	}
	// Sync populates metadata cleanly via indexMetaRecord.
	if err := idx.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	summaries, _, err = idx.SummariesWithFacets(Filter{Limit: 10, UsageOnly: true})
	if err != nil || len(summaries) != 1 {
		t.Fatalf("after Sync summaries=%+v err=%v, want 1 row", summaries, err)
	}
	got := summaries[0]
	if got.RequestID != "r-def" || got.TurnKey != "tk-1" || got.Input != 10 || got.Output != 5 || got.CacheRead != 3 || got.CacheCreation != 1 {
		t.Fatalf("synced summary lost metadata: %+v", got)
	}

	// Simulate a legacy auto_vacuum=0 DB with >50% dead freelist pages (>4096 pages)
	// and confirm OpenIndexDeferred automatically migrates + compacts it.
	legacyDir := t.TempDir()
	dbPath := filepath.Join(legacyDir, indexFileName)
	legacyDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	// Force legacy auto_vacuum=0 schema, create >20 MiB of pages, then drop them.
	if _, err := legacyDB.Exec(`
		PRAGMA auto_vacuum = NONE;
		CREATE TABLE records (request_id TEXT NOT NULL, ts TEXT NOT NULL, ts_ms INTEGER NOT NULL, session_id TEXT NOT NULL, agent TEXT NOT NULL, protocol TEXT NOT NULL, method TEXT NOT NULL, path TEXT NOT NULL, tool TEXT NOT NULL DEFAULT '', called_model TEXT NOT NULL, upstream_model TEXT NOT NULL, exposed TEXT NOT NULL, provider TEXT NOT NULL, attempt INTEGER NOT NULL, status INTEGER NOT NULL, latency_ms INTEGER NOT NULL, ttft_ms INTEGER NOT NULL DEFAULT 0, request_size INTEGER NOT NULL, response_size INTEGER NOT NULL, turn_key TEXT NOT NULL DEFAULT '', schedule TEXT, kind TEXT NOT NULL DEFAULT '', attempt_only INTEGER NOT NULL DEFAULT 0, input INTEGER NOT NULL, output INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_creation INTEGER NOT NULL, api_key TEXT NOT NULL DEFAULT '', file TEXT NOT NULL, "offset" INTEGER NOT NULL, length INTEGER NOT NULL);
		CREATE TABLE files (path TEXT PRIMARY KEY, size_indexed INTEGER NOT NULL);
		CREATE TABLE bloat (pad BLOB);
		PRAGMA user_version = 2;
	`); err != nil {
		t.Fatal(err)
	}
	blob := make([]byte, 64<<10)
	tx, _ := legacyDB.Begin()
	for i := 0; i < 320; i++ {
		if _, err := tx.Exec(`INSERT INTO bloat(pad) VALUES (?)`, blob); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyDB.Exec(`DROP TABLE bloat`); err != nil {
		t.Fatal(err)
	}
	var beforeFree, beforeAV int
	_ = legacyDB.QueryRow(`PRAGMA freelist_count`).Scan(&beforeFree)
	_ = legacyDB.QueryRow(`PRAGMA auto_vacuum`).Scan(&beforeAV)
	if beforeAV != 0 || beforeFree < freelistVacuumMinPages {
		t.Fatalf("legacy fixture setup failed: auto_vacuum=%d freelist=%d", beforeAV, beforeFree)
	}
	_ = legacyDB.Close()

	reclaimed, err := OpenIndexDeferred(legacyDir, "")
	if err != nil {
		t.Fatalf("OpenIndexDeferred on bloated DB: %v", err)
	}
	defer reclaimed.Close()
	var afterPages, afterFree, afterAV int
	_ = reclaimed.db.QueryRow(`PRAGMA page_count`).Scan(&afterPages)
	_ = reclaimed.db.QueryRow(`PRAGMA freelist_count`).Scan(&afterFree)
	_ = reclaimed.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&afterAV)
	if afterAV != 2 || afterFree != 0 || afterPages > 200 {
		t.Fatalf("bloated DB not compacted: pages=%d freelist=%d auto_vacuum=%d", afterPages, afterFree, afterAV)
	}
}

func TestCompleteDefersTurnKeyToWriterAndIndex(t *testing.T) {
	dir := t.TempDir()
	idx, err := OpenIndexDeferred(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	logger := New(Options{Directory: dir, MaxBodyBytes: 1 << 20, Index: idx})
	go logger.Run()
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"ship it"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"big output"}]}]}`)
	Complete(logger, Input{
		RequestID:   "r-turn",
		SessionID:   "s-turn",
		Protocol:    "anthropic",
		Method:      "POST",
		Path:        "/v1/messages",
		CalledModel: "claude",
		Provider:    "p1",
		Status:      200,
		RequestBody: body,
	}, []byte(`{"ok":true}`), 11, false)
	logger.Shutdown()

	summaries, _, err := idx.SummariesWithFacets(Filter{RequestID: "r-turn", Limit: 5})
	if err != nil || len(summaries) != 1 {
		t.Fatalf("summaries=%+v err=%v, want 1 row", summaries, err)
	}
	want := ComputeTurnKey(body)
	if summaries[0].TurnKey != want || want == "" {
		t.Fatalf("persisted TurnKey = %q, want %q", summaries[0].TurnKey, want)
	}
}

// Regression: the v2 schema bump rebuilds index.db from the JSONL, and lines
// written by the previous release carry usage only inside response_body (no
// `usage` field), so every pre-upgrade request re-indexed as zero tokens/$0.
// Sync now re-derives usage through the injected parser for usage-less 2xx
// lines only; a line with `usage` and an error line are left alone.
func TestSyncRederivesUsageForLegacyLines(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "requests-20261201-0001.log")
	writeJSONL(t, logPath,
		Record{Ts: "2026-12-01T10:00:00Z", RequestID: "legacy", Provider: "p", Status: 200,
			ResponseBody: `{"usage":{"input_tokens":40,"output_tokens":7}}`},
		Record{Ts: "2026-12-01T10:00:01Z", RequestID: "current", Provider: "p", Status: 200,
			ResponseBody: `{"usage":{"input_tokens":999}}`, Usage: &RecordUsage{Input: 3, Output: 2}},
		Record{Ts: "2026-12-01T10:00:02Z", RequestID: "failed", Provider: "p", Status: 500,
			ResponseBody: `{"usage":{"input_tokens":555}}`},
	)
	idx, err := OpenIndexDeferred(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	calls := 0
	idx.SetLegacyUsage(func(body string) (RecordUsage, bool) {
		calls++
		if !bytes.Contains([]byte(body), []byte(`"input_tokens":40`)) {
			t.Errorf("parser called for a non-legacy line: %s", body)
		}
		return RecordUsage{Input: 40, Output: 7}, true
	})
	if err := idx.Sync(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("legacy parser calls = %d, want 1 (only the usage-less 2xx line)", calls)
	}
	summaries, _, err := idx.SummariesWithFacets(Filter{Limit: 10, UsageOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Summary{}
	for _, s := range summaries {
		byID[s.RequestID] = s
	}
	if got := byID["legacy"]; got.Input != 40 || got.Output != 7 {
		t.Fatalf("legacy row = %+v, want input 40 output 7", got)
	}
	if got := byID["current"]; got.Input != 3 || got.Output != 2 {
		t.Fatalf("current row = %+v, want its persisted usage", got)
	}
	if got := byID["failed"]; got.Input != 0 {
		t.Fatalf("error row = %+v, want no derived usage", got)
	}
}
