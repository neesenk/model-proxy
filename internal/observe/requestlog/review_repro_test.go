package requestlog

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// Regression: the startup index Sync ran on Run's single writer goroutine
// before it drained `encodes`, so a long re-index (the v2 schema bump forces a
// full one) stopped JSONL writes — overflowing the queue into dropped records
// — and Shutdown waited for the whole re-index. The Sync now runs beside the
// writer and stops on Shutdown; records reach the JSONL meanwhile.
func TestLoggerStartupSyncDoesNotBlockWritesOrShutdown(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	writeJSONL(t, filepath.Join(dir, "requests-20261213-0001.log"), Record{
		RequestID: "old", Ts: now.Add(-24 * time.Hour).Format(time.RFC3339Nano), Status: 200,
	})
	idx, err := OpenIndexDeferred(dir, DefaultFilePrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	entered := make(chan struct{})
	var once sync.Once
	idx.beforeSyncFile = func(_ string, stop <-chan struct{}) {
		once.Do(func() { close(entered) })
		<-stop // a re-index that only ends when the logger stops
	}
	logger := New(Options{Directory: dir, FilePrefix: DefaultFilePrefix, Index: idx})
	logger.nowFn = func() time.Time { return now }
	logger.shutdownSyncBudget = 10 * time.Millisecond // the hook re-blocks the shutdown catch-up
	done := make(chan struct{})
	go func() {
		defer close(done)
		logger.Run()
	}()
	<-entered
	logger.Enqueue(&Record{RequestID: "during-sync", Ts: now.Format(time.RFC3339Nano), Status: 200})
	// The startup Sync is still blocked (it only ends on Shutdown): the
	// record must reach the JSONL anyway. Before the fix the writer did not
	// drain `encodes` until the Sync returned, so this never happened.
	activeLog := filepath.Join(dir, "requests-20261214-0001.log")
	deadline := time.After(5 * time.Second)
	for {
		if data, err := os.ReadFile(activeLog); err == nil && strings.Contains(string(data), `"during-sync"`) {
			break
		}
		select {
		case <-deadline:
			t.Fatal("record enqueued during the startup Sync never reached the JSONL while the Sync ran")
		case <-time.After(5 * time.Millisecond):
		}
	}
	logger.Shutdown()
	<-done
	if logger.Dropped() != 0 {
		t.Fatalf("dropped = %d", logger.Dropped())
	}
	// The next start's Sync indexes everything from the committed cursors.
	idx.beforeSyncFile = nil
	if err := idx.Sync(); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := idx.SummariesWithFacets(Filter{Limit: 10})
	if err != nil || len(summaries) != 2 {
		t.Fatalf("after resync summaries = %+v err=%v, want old + during-sync", summaries, err)
	}
}

// Regression: Logger.Run launched startupSync concurrently with archiveWorker
// and the initial sweepAndGuard, so an expired/cold log file could be deleted
// (and removed from index.db via DeleteFile) while startupSync was still
// indexing it, resurrecting ghost rows for a vanished file in index.db.
func TestLoggerStartupSyncDoesNotRaceSweepOrArchive(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	expiredName := "requests-20261201-0001.log"
	expiredPath := filepath.Join(dir, expiredName)
	writeJSONL(t, expiredPath, Record{
		RequestID: "expired-old", Ts: now.Add(-72 * time.Hour).Format(time.RFC3339Nano), Status: 200,
	})
	expiredMtime := now.Add(-72 * time.Hour)
	if err := os.Chtimes(expiredPath, expiredMtime, expiredMtime); err != nil {
		t.Fatal(err)
	}
	coldName := "requests-20261212-0001.log"
	coldPath := filepath.Join(dir, coldName)
	writeJSONL(t, coldPath, Record{
		RequestID: "cold-archive", Ts: now.Add(-36 * time.Hour).Format(time.RFC3339Nano), Status: 200,
	})
	coldMtime := now.Add(-36 * time.Hour)
	if err := os.Chtimes(coldPath, coldMtime, coldMtime); err != nil {
		t.Fatal(err)
	}
	hotName := "requests-20261214-0001.log"
	hotPath := filepath.Join(dir, hotName)
	writeJSONL(t, hotPath, Record{
		RequestID: "hot-live", Ts: now.Add(-1 * time.Hour).Format(time.RFC3339Nano), Status: 200,
	})
	hotMtime := now.Add(-1 * time.Hour)
	if err := os.Chtimes(hotPath, hotMtime, hotMtime); err != nil {
		t.Fatal(err)
	}

	idx, err := OpenIndexDeferred(dir, DefaultFilePrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	var mu sync.Mutex
	startupSyncRunning := false
	archivedDuringStartup := false
	syncedExpired := false
	archiveStarted := make(chan struct{})
	var archiveOnce sync.Once
	startupEntered := make(chan struct{})
	releaseStartup := make(chan struct{})
	var enterOnce sync.Once

	idx.beforeSyncFile = func(name string, _ <-chan struct{}) {
		mu.Lock()
		startupSyncRunning = true
		if name == expiredName {
			syncedExpired = true
		}
		mu.Unlock()
		enterOnce.Do(func() { close(startupEntered) })
		<-releaseStartup
		mu.Lock()
		startupSyncRunning = false
		mu.Unlock()
	}

	logger := New(Options{
		Directory:    dir,
		FilePrefix:   DefaultFilePrefix,
		Retention:    48 * time.Hour,
		HotRetention: 24 * time.Hour,
		Index:        idx,
	})
	logger.nowFn = func() time.Time { return now }
	logger.archiveFn = func(src string) error {
		mu.Lock()
		if startupSyncRunning {
			archivedDuringStartup = true
		}
		mu.Unlock()
		archiveOnce.Do(func() { close(archiveStarted) })
		return os.Remove(src)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		logger.Run()
	}()

	<-startupEntered
	// Give archiveWorker/sweep a chance to prove they do NOT run while
	// startupSync is in flight; then release startupSync and verify archive
	// completes afterward.
	close(releaseStartup)
	select {
	case <-archiveStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("archiveWorker never ran after startupSync finished")
	}

	logger.Shutdown()
	<-done

	mu.Lock()
	gotExpired, gotArchived := syncedExpired, archivedDuringStartup
	mu.Unlock()
	if gotExpired {
		t.Errorf("startupSync tried to index already-expired file %s instead of sweeping first", expiredName)
	}
	if gotArchived {
		t.Errorf("archiveWorker ran concurrently with startupSync (can delete/DeleteFile while startupSync inserts)")
	}
	summaries, _, err := idx.SummariesWithFacets(Filter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].RequestID != "hot-live" {
		t.Fatalf("indexed summaries = %+v, want only hot-live (no ghost rows from expired/archived files)", summaries)
	}
}

// Regression: when startupSync failed with a non-stop error (setting
// indexSyncNeeded=true and startupSyncing=false), drainAndStop skipped the
// shutdownSyncBudget block and called flushBatch() -> unbounded Index.Sync()
// (stop == nil), allowing Shutdown to stall indefinitely.
func TestLoggerShutdownCatchUpIsBoundedWhenIndexSyncNeeded(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	writeJSONL(t, filepath.Join(dir, "requests-20261213-0001.log"), Record{
		RequestID: "old", Ts: now.Add(-24 * time.Hour).Format(time.RFC3339Nano), Status: 200,
	})
	idx, err := OpenIndexDeferred(dir, DefaultFilePrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// Make startupSync fail with a non-stop DB error so finishStartupSync
	// clears startupSyncing and sets indexSyncNeeded=true.
	if _, err := idx.db.Exec(`CREATE TRIGGER fail_startup BEFORE INSERT ON records BEGIN SELECT RAISE(ABORT, 'boom'); END;`); err != nil {
		t.Fatal(err)
	}

	var calls int
	var mu sync.Mutex
	startupAttempted := make(chan struct{})
	shutdownStopWasNil := make(chan bool, 1)
	releaseUnbounded := make(chan struct{})
	idx.beforeSyncFile = func(_ string, stop <-chan struct{}) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			// Startup sync: let it hit the failing trigger.
			close(startupAttempted)
			return
		}
		if stop == nil {
			select {
			case shutdownStopWasNil <- true:
			default:
			}
			<-releaseUnbounded
			return
		}
		select {
		case shutdownStopWasNil <- false:
		default:
		}
		<-stop
	}

	logger := New(Options{Directory: dir, FilePrefix: DefaultFilePrefix, Index: idx})
	logger.nowFn = func() time.Time { return now }
	logger.shutdownSyncBudget = 15 * time.Millisecond

	done := make(chan struct{})
	go func() {
		defer close(done)
		logger.Run()
	}()

	<-startupAttempted
	// Drop trigger after startup sync has started; wait for startupSync's
	// failing attempt to deliver its error or enter shutdown catch-up.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		logger.Shutdown()
	}()

	select {
	case nilStop := <-shutdownStopWasNil:
		if nilStop {
			close(releaseUnbounded)
			<-shutdownDone
			<-done
			t.Fatal("shutdown catch-up Sync ran unbounded (stop == nil) when indexSyncNeeded was true")
		}
	case <-shutdownDone:
		// Finished within budget without ever calling unbounded Sync.
	case <-time.After(5 * time.Second):
		close(releaseUnbounded)
		<-shutdownDone
		<-done
		t.Fatal("Shutdown stalled on unbounded catch-up Sync")
	}
	<-shutdownDone
	<-done
}
