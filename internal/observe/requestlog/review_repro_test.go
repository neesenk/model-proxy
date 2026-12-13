package requestlog

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// F12 [P1]: OpenIndexDeferred returns nil without rebuilding when index.db has
// PRAGMA user_version == indexSchemaVersion but its records/files tables are
// missing/dropped, leaving subsequent Sync and Query permanently broken.
func TestRepro_OpenIndexDeferredSkipsSelfHealWhenTablesMissing(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, indexFileName)

	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 2`); err != nil {
		db.Close()
		t.Fatalf("set user_version: %v", err)
	}
	db.Close()

	idx, err := OpenIndexDeferred(dir, DefaultFilePrefix)
	if err != nil {
		t.Fatalf("OpenIndexDeferred returned error: %v", err)
	}
	defer idx.Close()

	if err := idx.Sync(); err != nil {
		t.Fatalf("BUG REPRODUCED: OpenIndexDeferred bypassed self-heal rebuild when user_version==2 with missing tables; Sync() fails with: %v", err)
	}
}

// F13 [P1]: Logger.Run does not set indexSyncNeeded=true when startup
// Index.Sync() fails. When a subsequent batch appends to the same day's
// existing segment, InsertBatch advances files.size_indexed past the unindexed
// prefix, permanently losing earlier records even after a later Sync().
func TestRepro_LoggerRunStartupSyncFailureSkipsUnindexedRange(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	segName := "requests-20261212-0001.log"
	segPath := filepath.Join(dir, segName)

	writeJSONL(t, segPath, Record{
		RequestID: "pre-existing-lost",
		Ts:        now.Add(-time.Minute).Format(time.RFC3339Nano),
		Provider:  "aqp",
		Exposed:   "m1",
		Status:    200,
	})

	idx, err := OpenIndexDeferred(dir, DefaultFilePrefix)
	if err != nil {
		t.Fatalf("OpenIndexDeferred: %v", err)
	}
	defer idx.Close()

	// Inject a transient DB error during startup Sync() only.
	if _, err := idx.db.Exec(`CREATE TRIGGER fail_once BEFORE INSERT ON records BEGIN SELECT RAISE(ABORT, 'simulated startup sync failure'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	passedStartupSync := make(chan struct{})
	var signalled bool
	logger := New(Options{
		Directory:  dir,
		FilePrefix: DefaultFilePrefix,
		Index:      idx,
	})
	logger.nowFn = func() time.Time {
		if !signalled {
			signalled = true
			close(passedStartupSync)
		}
		return now
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		logger.Run()
	}()
	// First call to nowFn happens at logger.go:249 right after startup Index.Sync().
	<-passedStartupSync

	// Startup Sync just failed! Clear the transient fault.
	if _, err := idx.db.Exec(`DROP TRIGGER fail_once`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// Enqueue a new record appended to the same day's segment, then shut down.
	logger.Enqueue(&Record{
		RequestID: "after-startup",
		Ts:        now.Format(time.RFC3339Nano),
		Provider:  "aqp",
		Exposed:   "m1",
		Status:    200,
	})
	logger.Shutdown()
	<-done

	// Even an explicit Sync() now cannot recover pre-existing-lost because
	// InsertBatch advanced files.size_indexed past it!
	if err := idx.Sync(); err != nil {
		t.Fatalf("post Sync: %v", err)
	}
	summaries, _, err := idx.SummariesWithFacets(Filter{Limit: 10})
	if err != nil {
		t.Fatalf("SummariesWithFacets: %v", err)
	}
	foundPre := false
	for _, r := range summaries {
		if r.RequestID == "pre-existing-lost" {
			foundPre = true
		}
	}
	if !foundPre {
		fi, _ := os.Stat(segPath)
		t.Fatalf("BUG REPRODUCED: pre-existing record permanently skipped after startup Sync failure (indexed=%d, fileSize=%d); files.size_indexed jumped past unindexed prefix because indexSyncNeeded stayed false",
			len(summaries), fi.Size())
	}
}
