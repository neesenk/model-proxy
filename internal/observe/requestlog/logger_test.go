package requestlog

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"model-proxy/internal/testsyn"
)

func TestBuildRecordPersistsUsageAndTruncation(t *testing.T) {
	logger := New(Options{Directory: t.TempDir(), MaxBodyBytes: 8})
	now := time.Date(2026, 7, 28, 12, 0, 5, 0, time.UTC)
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")
	hdr.Set("X-Request-Id", "up-1")
	hdr.Set("Authorization", "Bearer secret-must-not-appear")

	rec := logger.BuildRecord(Input{
		Timestamp:         now,
		StartedAt:         now.Add(-25 * time.Millisecond),
		RequestID:         "r1",
		SessionID:         "s1",
		Protocol:          "openai",
		Method:            http.MethodPost,
		Path:              "/v1/chat/completions",
		CalledModel:       "m",
		UpstreamModel:     "m-up",
		Exposed:           "m",
		Provider:          "p",
		Agent:             "claude-code",
		APIKeyID:          "k1",
		Status:            200,
		TTFTMilliseconds:  12,
		RequestBody:       []byte("0123456789abcdef"),
		ResponseBody:      []byte("resp-ok"),
		ResponseSize:      7,
		ResponseTruncated: false,
		ResponseHeader:    hdr,
		Usage:             &Usage{Input: 10, Output: 5, CacheRead: 3, CacheCreation: 2},
	})
	if rec.LatencyMs != 25 || rec.TTFTMs != 12 {
		t.Fatalf("latency/ttft = %d/%d, want 25/12", rec.LatencyMs, rec.TTFTMs)
	}
	if !rec.RequestBodyTruncated() || rec.RequestSize != 16 {
		t.Fatalf("request truncation = %v size = %d", rec.RequestBodyTruncated(), rec.RequestSize)
	}
	if strings.Contains(rec.ResponseHeaders, "secret") || !strings.Contains(rec.ResponseHeaders, "up-1") {
		t.Fatalf("response headers = %q", rec.ResponseHeaders)
	}
	// Usage is always persisted on untruncated records too.
	wantUsage := Usage{Input: 10, Output: 5, CacheRead: 3, CacheCreation: 2}
	if got := rec.EffectiveUsage(); got != wantUsage {
		t.Fatalf("EffectiveUsage = %+v, want %+v", got, wantUsage)
	}
	if s := Summarize(*rec); s.Input != 10 || s.Output != 5 || s.CacheRead != 3 || s.CacheCreation != 2 {
		t.Fatalf("Summarize usage = %+v", s)
	}

	// Truncated response appends marker and keeps usage.
	rec2 := logger.BuildRecord(Input{
		RequestID:         "r2",
		ResponseBody:      []byte("partial"),
		ResponseTruncated: true,
		Usage:             &Usage{Input: 4, Output: 1},
	})
	if !strings.HasSuffix(rec2.ResponseBody, truncationMarker) || !rec2.responseTruncated {
		t.Fatalf("truncated response = %q flag=%v", rec2.ResponseBody, rec2.responseTruncated)
	}
	if got := rec2.EffectiveUsage(); got != (Usage{Input: 4, Output: 1}) {
		t.Fatalf("truncated usage = %+v", got)
	}
}

func TestWriterRotationNoRenameAndSameDayResume(t *testing.T) {
	dir := t.TempDir()
	day1 := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 7, 11, 9, 0, 0, 0, time.UTC)

	w := newWriter(dir, DefaultFilePrefix, 40, nil)
	defer w.Close()
	f1, off1, n1, err := w.WriteLine([]byte(`{"id":"1","msg":"aaaaaaaaaaaa"}`), day1)
	if err != nil {
		t.Fatal(err)
	}
	if f1 != "requests-20260710-0001.log" || off1 != 0 || n1 <= 0 {
		t.Fatalf("first write = (%q, %d, %d)", f1, off1, n1)
	}
	// Second line overflows 40B → opens -0002.log WITHOUT renaming -0001.log.
	f2, off2, _, err := w.WriteLine([]byte(`{"id":"2","msg":"bbbbbbbbbbbb"}`), day1)
	if err != nil {
		t.Fatal(err)
	}
	if f2 != "requests-20260710-0002.log" || off2 != 0 {
		t.Fatalf("rotated write = (%q, %d), want -0002.log at 0", f2, off2)
	}
	if _, err := os.Stat(filepath.Join(dir, "requests-20260710-0001.log")); err != nil {
		t.Fatalf("first segment should remain unrenamed: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, f1))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("file mode = %v (%v), want 0600", info.Mode().Perm(), err)
		}
	}
	w.Close()

	// Same-day restart resumes -0002.log (under maxSize) instead of creating -0003.
	w2 := newWriter(dir, DefaultFilePrefix, 200, nil)
	defer w2.Close()
	f3, off3, _, err := w2.WriteLine([]byte(`{"id":"3"}`), day1.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if f3 != "requests-20260710-0002.log" || off3 == 0 {
		t.Fatalf("same-day resume = (%q, %d), want append to -0002.log", f3, off3)
	}
	// Day change opens 20260711-0001.log.
	f4, off4, _, err := w2.WriteLine([]byte(`{"id":"4"}`), day2)
	if err != nil {
		t.Fatal(err)
	}
	if f4 != "requests-20260711-0001.log" || off4 != 0 {
		t.Fatalf("day roll = (%q, %d)", f4, off4)
	}
}

func TestLoggerLifecycleDropAndAggregateStream(t *testing.T) {
	dir := t.TempDir()
	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	aggCalls := 0
	logger := New(Options{
		Directory:     dir,
		MaxFileSize:   1 << 20,
		MaxBodyBytes:  1 << 20,
		QueueCapacity: 16,
		Index:         idx,
		AggregateStream: func(proto string, body []byte) ([]byte, error) {
			aggCalls++
			if strings.Contains(string(body), "fail-agg") {
				return nil, errors.New("incomplete")
			}
			return []byte(`{"object":"chat.completion","choices":[{"message":{"content":"ok"}}]}`), nil
		},
	})
	go logger.Run()

	// 1. 2xx LLM SSE → aggregated; usage preserved from Input.Usage.
	logger.Enqueue(logger.BuildRecord(Input{
		Timestamp:    time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC),
		RequestID:    "agg-ok",
		Protocol:     "openai",
		Status:       200,
		ResponseBody: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"),
		Usage:        &Usage{Input: 7, Output: 2},
	}))
	// 2. Aggregator failure → raw SSE preserved.
	logger.Enqueue(logger.BuildRecord(Input{
		Timestamp:    time.Date(2026, 7, 28, 10, 0, 1, 0, time.UTC),
		RequestID:    "agg-fail",
		Protocol:     "openai",
		Status:       200,
		ResponseBody: []byte("data: fail-agg\n\n"),
	}))
	// 3. MCP record → never aggregated.
	logger.Enqueue(logger.BuildRecord(Input{
		Timestamp:    time.Date(2026, 7, 28, 10, 0, 2, 0, time.UTC),
		RequestID:    "mcp-raw",
		Kind:         "mcp",
		Status:       200,
		ResponseBody: []byte("data: {\"result\":1}\n\n"),
	}))
	logger.Shutdown()

	// Post-shutdown Enqueue must be counted as dropped, never hang.
	logger.Enqueue(logger.BuildRecord(Input{RequestID: "after-stop"}))
	if logger.Dropped() != 1 {
		t.Fatalf("Dropped after shutdown = %d, want 1", logger.Dropped())
	}
	// Queue-full drop on a bounded queue without a running consumer.
	fullLogger := New(Options{Directory: t.TempDir(), QueueCapacity: 1})
	fullLogger.Enqueue(&Record{RequestID: "q1"})
	fullLogger.Enqueue(&Record{RequestID: "q2"})
	if fullLogger.Dropped() != 1 {
		t.Fatalf("full queue Dropped = %d, want 1", fullLogger.Dropped())
	}
	if aggCalls != 2 {
		t.Fatalf("aggCalls = %d, want 2 (MCP must skip aggregator)", aggCalls)
	}

	okRecs, err := idx.Detail("agg-ok")
	if err != nil || len(okRecs) != 1 || !okRecs[0].ResponseAggregated || okRecs[0].EffectiveUsage().Input != 7 {
		t.Fatalf("agg-ok = (%+v, %v)", okRecs, err)
	}
	failRecs, err := idx.Detail("agg-fail")
	if err != nil || len(failRecs) != 1 || failRecs[0].ResponseAggregated {
		t.Fatalf("agg-fail = (%+v, %v)", failRecs, err)
	}
	mcpRecs, err := idx.Detail("mcp-raw")
	if err != nil || len(mcpRecs) != 1 || mcpRecs[0].ResponseAggregated {
		t.Fatalf("mcp-raw = (%+v, %v)", mcpRecs, err)
	}
}

func TestSweepDiskGuardAndPrune(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)

	writeFile := func(name, content string, mtime time.Time) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	// Seed old .log, old .zst, fresh .log, today's active .log, and an in-flight .zst.tmp.
	writeFile("requests-20260701-0001.log", `{"ts":"2026-07-01T00:00:00Z","request_id":"old-1"}`+"\n", now.AddDate(0, 0, -19))
	writeFile("requests-20260702-0001.log.zst", "compressed-old", now) // mtime=now, name day=18d old
	writeFile("requests-20260718-0001.log", `{"ts":"2026-07-18T00:00:00Z","request_id":"mid-1"}`+"\n", now.AddDate(0, 0, -2))
	writeFile("requests-20260719-0001.log", `{"ts":"2026-07-19T00:00:00Z","request_id":"mid-2"}`+"\n", now.AddDate(0, 0, -1))
	writeFile("requests-20260720-0001.log", `{"ts":"2026-07-20T00:00:00Z","request_id":"active"}`+"\n", now)
	writeFile("requests-20260718-0001.log.zst.tmp", "in-flight", now)

	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// 1. Prunable (cutoff = 7 days ago) lists old .log and old .zst, never active or .tmp.
	targets, err := Prunable(dir, DefaultFilePrefix, now.AddDate(0, 0, -7), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 || targets[0].Name != "requests-20260701-0001.log" || targets[1].Name != "requests-20260702-0001.log.zst" {
		t.Fatalf("Prunable = %+v", targets)
	}

	// 2. Logger.sweep removes expired files and drops their rows from index.db.
	logger := New(Options{
		Directory:      dir,
		Retention:      7 * 24 * time.Hour,
		MinFreeBytes:   100,
		MaxUsedPercent: 95,
		Index:          idx,
	})
	activePath := filepath.Join(dir, "requests-20260720-0001.log")
	logger.sweep(now, activePath)
	for _, gone := range []string{"requests-20260701-0001.log", "requests-20260702-0001.log.zst"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("expired file %s still present", gone)
		}
	}
	if recs, err := idx.Detail("old-1"); err != nil || len(recs) != 0 {
		t.Fatalf("sweep did not drop indexed row for old-1: (%+v, %v)", recs, err)
	}

	// 3. DiskGuard deletes oldest rotated file until projected free >= MinFreeBytes,
	// preserving active file, index.db, and .zst.tmp.
	mid1Info, err := os.Stat(filepath.Join(dir, "requests-20260718-0001.log"))
	if err != nil {
		t.Fatal(err)
	}
	logger.opts.MaxUsedPercent = 0
	logger.freeSpace = func(string) (int64, int64, error) {
		return 100 - mid1Info.Size(), 10000, nil // removing mid-1 clears MinFreeBytes
	}
	logger.guard(activePath)
	if _, err := os.Stat(filepath.Join(dir, "requests-20260718-0001.log")); !os.IsNotExist(err) {
		t.Errorf("disk guard did not remove oldest rotated file mid-1")
	}
	if _, err := os.Stat(filepath.Join(dir, "requests-20260719-0001.log")); err != nil {
		t.Errorf("disk guard over-deleted mid-2: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "requests-20260718-0001.log.zst.tmp")); err != nil {
		t.Errorf("disk guard must never delete .zst.tmp: %v", err)
	}
	if recs, err := idx.Detail("mid-1"); err != nil || len(recs) != 0 {
		t.Fatalf("disk guard did not drop indexed row for mid-1: (%+v, %v)", recs, err)
	}
	// Verify MaxUsedPercent trigger condition directly.
	logger.opts.MinFreeBytes = 0
	logger.opts.MaxUsedPercent = 95
	if !logger.guardTriggered(50, 1000) || logger.guardTriggered(60, 1000) {
		t.Errorf("guardTriggered MaxUsedPercent boundary check failed")
	}

	// 4. Prune removes remaining aged files and returns removed targets.
	removed, err := Prune(dir, DefaultFilePrefix, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0].Name != "requests-20260719-0001.log" {
		t.Fatalf("Prune removed = %+v, want [requests-20260719-0001.log]", removed)
	}
	if _, err := os.Stat(activePath); err != nil {
		t.Fatalf("Prune must never remove today's active file: %v", err)
	}
}

func TestColdArchiveZstdAndOrphanTmpCleanup(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	coldContent := `{"ts":"2026-07-10T00:00:00Z","request_id":"cold-1","provider":"p","status":200}` + "\n"
	coldPath := filepath.Join(dir, "requests-20260710-0001.log")
	if err := os.WriteFile(coldPath, []byte(coldContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(coldPath, now.Add(-10*24*time.Hour), now.Add(-10*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Orphan tmp whose source is already gone must be reaped.
	orphanTmp := filepath.Join(dir, "requests-20260701-0001.log.zst.tmp")
	if err := os.WriteFile(orphanTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	archived := make(chan string, 1)
	var mu sync.Mutex
	logger := New(Options{
		Directory:    dir,
		HotRetention: 7 * 24 * time.Hour,
		Index:        idx,
	})
	logger.nowFn = func() time.Time { return now }
	origArchive := logger.archiveFn
	logger.archiveFn = func(src string) error {
		err := origArchive(src)
		mu.Lock()
		select {
		case archived <- filepath.Base(src):
		default:
		}
		mu.Unlock()
		return err
	}
	go logger.Run()
	defer logger.Shutdown()

	select {
	case name := <-archived:
		if name != "requests-20260710-0001.log" {
			t.Fatalf("archived = %q", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cold archive")
	}
	logger.Shutdown()

	if _, err := os.Stat(orphanTmp); !os.IsNotExist(err) {
		t.Errorf("orphan .zst.tmp was not reaped")
	}
	if _, err := os.Stat(coldPath); !os.IsNotExist(err) {
		t.Errorf("archived plain file %s still exists", coldPath)
	}
	// Decompress .zst and verify byte-exact content.
	f, err := os.Open(coldPath + ".zst")
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer f.Close()
	dec, err := zstd.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	got, err := io.ReadAll(dec)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(coldContent)) {
		t.Fatalf("decompressed archive = %q, want %q", got, coldContent)
	}
	// Archived file rows must be removed from index.db.
	if recs, err := idx.Detail("cold-1"); err != nil || len(recs) != 0 {
		t.Fatalf("archived record still in index: (%+v, %v)", recs, err)
	}
	// Idempotency: if .zst already exists (crash between rename and remove),
	// archiveZstd removes only src without overwriting .zst.
	if err := os.WriteFile(coldPath, []byte(coldContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := archiveZstd(coldPath); err != nil {
		t.Fatalf("idempotent archiveZstd: %v", err)
	}
	if _, err := os.Stat(coldPath); !os.IsNotExist(err) {
		t.Errorf("idempotent archiveZstd did not remove src")
	}
}

func TestLoggerAccessorsNilSafetyCompleteAndVolumeFreeSpace(t *testing.T) {
	// Nil-receiver safety for all accessors and lifecycle methods.
	var nilLog *Logger
	nilLog.Enqueue(&Record{RequestID: "ignored"})
	nilLog.Run()
	nilLog.Shutdown()
	if nilLog.Dropped() != 0 || nilLog.WriteErrors() != 0 || nilLog.Directory() != "" ||
		nilLog.MaxBodyBytes() != 0 || nilLog.HotRetention() != 0 || nilLog.Index() != nil {
		t.Fatalf("nil Logger accessors did not return zero values")
	}
	var nilIdx *Index
	if err := nilIdx.Close(); err != nil {
		t.Fatalf("nil Index.Close = %v", err)
	}
	if rows, err := nilIdx.KeyUsage(Filter{}, ""); err != nil || rows != nil {
		t.Fatalf("nil Index.KeyUsage = (%v, %v)", rows, err)
	}

	dir := t.TempDir()
	free, total, err := volumeFreeSpace(dir)
	if err != nil || free < 0 || total <= 0 {
		t.Fatalf("volumeFreeSpace(%s) = (%d, %d, %v)", dir, free, total, err)
	}

	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	logger := New(Options{
		Directory:    dir,
		MaxBodyBytes: 1024,
		HotRetention: 24 * time.Hour,
		Index:        idx,
	})
	if logger.Directory() != dir || logger.MaxBodyBytes() != 1024 ||
		logger.HotRetention() != 24*time.Hour || logger.Index() != idx || logger.WriteErrors() != 0 {
		t.Fatalf("Logger accessors mismatch")
	}
	go logger.Run()
	Complete(logger, Input{RequestID: "comp-1", Provider: "p", Status: 200}, []byte("ok"), 2, false)
	logger.Shutdown()
	recs, err := idx.Detail("comp-1")
	if err != nil || len(recs) != 1 || recs[0].ResponseBody != "ok" {
		t.Fatalf("Complete record = (%+v, %v)", recs, err)
	}
}

// Regression test for R1.2: archivePass racing fileWriter.openDay on restart
// under hot_retention < 24h when activeName == "" before first write.
func TestArchivePassDoesNotRaceOpenDayOnStartup(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	seg1 := filepath.Join(dir, "requests-20260720-0001.log")
	if err := os.WriteFile(seg1, []byte(`{"ts":"2026-07-20T09:00:00Z","request_id":"old-1","provider":"p","status":200}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(seg1, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	archiveStarted := make(chan struct{})
	releaseArchive := make(chan struct{})
	var hookOnce sync.Once
	logger := New(Options{
		Directory:    dir,
		MaxFileSize:  1 << 20,
		HotRetention: time.Hour,
		Index:        idx,
	})
	logger.nowFn = func() time.Time { return now }
	origArchive := logger.archiveFn
	logger.archiveFn = func(src string) error {
		if filepath.Base(src) == "requests-20260720-0001.log" {
			hookOnce.Do(func() {
				close(archiveStarted)
				<-releaseArchive
			})
		}
		return origArchive(src)
	}

	go logger.Run()
	defer func() {
		select {
		case <-releaseArchive:
		default:
			close(releaseArchive)
		}
		logger.Shutdown()
	}()

	select {
	case <-archiveStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for archivePass to start on 0001.log")
	}

	// Enqueue a new record while archivePass is paused on 0001.log.
	logger.Enqueue(logger.BuildRecord(Input{
		Timestamp:    now,
		RequestID:    "new-1",
		Provider:     "p",
		Status:       200,
		ResponseBody: []byte("ok"),
	}))
	testsyn.WaitUntil(t, "new-1 indexed before archive finishes", func() bool {
		recs, err := idx.Detail("new-1")
		return err == nil && len(recs) == 1
	})

	close(releaseArchive)
	logger.Shutdown()

	recs, err := idx.Detail("new-1")
	if err != nil || len(recs) != 1 {
		t.Fatalf("new-1 vanished after archivePass finished: recs=%+v, err=%v", recs, err)
	}
	if _, err := os.Stat(seg1 + ".zst"); err != nil {
		t.Fatalf("expected 0001.log.zst archive: %v", err)
	}
	seg2 := filepath.Join(dir, "requests-20260720-0002.log")
	if b, err := os.ReadFile(seg2); err != nil || !strings.Contains(string(b), "new-1") {
		t.Fatalf("expected new-1 in %s: err=%v, body=%q", seg2, err, string(b))
	}
}

// Regression test for R1.3: inner batch-coalescing loop must not starve
// Shutdown/ticker when Index == nil or when writeRecord fails.
func TestRunInnerBatchLoopDoesNotStarveShutdownWhenIndexNilOrWriteFails(t *testing.T) {
	t.Run("index nil", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
		rec := &Record{Ts: "2026-07-20T12:00:00Z", RequestID: "r", Provider: "p", Status: 200}
		logger := New(Options{Directory: dir, QueueCapacity: 8})
		var refill atomic.Bool
		refill.Store(true)
		logger.nowFn = func() time.Time {
			if refill.Load() {
				for i := len(logger.encodes); i < cap(logger.encodes); i++ {
					logger.Enqueue(rec)
				}
			}
			return now
		}
		runDone := make(chan struct{})
		go func() {
			logger.Run()
			close(runDone)
		}()

		logger.Enqueue(rec)
		testsyn.WaitUntil(t, "at least one log file written", func() bool {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return false
			}
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".log") {
					return true
				}
			}
			return false
		})

		shutdownDone := make(chan struct{})
		go func() {
			logger.Shutdown()
			close(shutdownDone)
		}()

		select {
		case <-shutdownDone:
		case <-time.After(2 * time.Second):
			refill.Store(false)
			t.Fatal("Shutdown starved by inner batch loop when Index == nil")
		}
		refill.Store(false)
		<-runDone
	})

	t.Run("write failure", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
		// Block opening requests-20260720-0001.log by making it a directory.
		if err := os.Mkdir(filepath.Join(dir, "requests-20260720-0001.log"), 0o700); err != nil {
			t.Fatal(err)
		}
		idx, err := OpenIndex(dir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()

		rec := &Record{Ts: "2026-07-20T12:00:00Z", RequestID: "r", Provider: "p", Status: 200}
		logger := New(Options{Directory: dir, QueueCapacity: 8, Index: idx})
		var refill atomic.Bool
		refill.Store(true)
		logger.nowFn = func() time.Time {
			if refill.Load() {
				for i := len(logger.encodes); i < cap(logger.encodes); i++ {
					logger.Enqueue(rec)
				}
			}
			return now
		}
		runDone := make(chan struct{})
		go func() {
			logger.Run()
			close(runDone)
		}()

		logger.Enqueue(rec)
		testsyn.WaitUntil(t, "write errors observed", func() bool {
			return logger.WriteErrors() > 0
		})

		shutdownDone := make(chan struct{})
		go func() {
			logger.Shutdown()
			close(shutdownDone)
		}()

		select {
		case <-shutdownDone:
		case <-time.After(2 * time.Second):
			refill.Store(false)
			t.Fatal("Shutdown starved by inner batch loop on write failure")
		}
		refill.Store(false)
		<-runDone
	})
}

// Regression test for R1.4a: transient InsertBatch failure must not allow a
// subsequent batch to advance files.size_indexed past the failed range.
func TestInsertBatchFailureRecoversMissingRowsViaSync(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	idx, err := OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	if _, err := idx.db.Exec(`CREATE TRIGGER fail_batch1 BEFORE INSERT ON records
		WHEN NEW.request_id = 'r1-0'
		BEGIN SELECT RAISE(ABORT, 'injected transient error'); END;`); err != nil {
		t.Fatal(err)
	}

	var nowCalls atomic.Int32
	logger := New(Options{Directory: dir, QueueCapacity: 256, Index: idx})
	logger.nowFn = func() time.Time {
		// Call 1: initial sweepAndGuard; Calls 2..65: Batch 1 (64 records);
		// Call 66: Batch 2's first record -> drop trigger strictly between
		// Batch 1's failed InsertBatch and Batch 2's flushBatch.
		if nowCalls.Add(1) == 66 {
			_, _ = idx.db.Exec(`DROP TRIGGER IF EXISTS fail_batch1`)
		}
		return now
	}

	// Pre-fill all 64 records of Batch 1 + 1 record of Batch 2 before Run starts.
	for i := 0; i < writeBatchMax; i++ {
		logger.Enqueue(logger.BuildRecord(Input{
			Timestamp: now,
			RequestID: fmt.Sprintf("r1-%d", i),
			Provider:  "p",
			Status:    200,
		}))
	}
	logger.Enqueue(logger.BuildRecord(Input{
		Timestamp: now,
		RequestID: "r2-0",
		Provider:  "p",
		Status:    200,
	}))

	go logger.Run()
	logger.Shutdown()

	if recs, err := idx.Detail("r2-0"); err != nil || len(recs) != 1 {
		t.Fatalf("r2-0 missing: recs=%+v, err=%v", recs, err)
	}
	for i := 0; i < writeBatchMax; i++ {
		id := fmt.Sprintf("r1-%d", i)
		if recs, err := idx.Detail(id); err != nil || len(recs) != 1 {
			t.Fatalf("transiently failed batch record %s lost permanently: recs=%+v, err=%v", id, recs, err)
		}
	}
}

// Regression test for R1.4d: Prunable must select today's active file by
// numeric segment sequence (strconv.Atoi), not lexicographic comparison.
func TestPrunableSelectsHighestNumericTodaySegmentOverLegacy(t *testing.T) {
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-time.Hour)
	cases := []struct {
		name  string
		files []string
		want  string
	}{
		{
			name:  "legacy dot does not shadow -0001",
			files: []string{"requests-20260720.log", "requests-20260720-0001.log"},
			want:  "requests-20260720.log",
		},
		{
			name:  "10000 beats 9999 numerically",
			files: []string{"requests-20260720-9999.log", "requests-20260720-10000.log"},
			want:  "requests-20260720-9999.log",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tc.files {
				p := filepath.Join(dir, name)
				if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, oldTime, oldTime); err != nil {
					t.Fatal(err)
				}
			}
			targets, err := Prunable(dir, DefaultFilePrefix, now, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(targets) != 1 || targets[0].Name != tc.want {
				t.Fatalf("Prunable = %+v, want only [%s]", targets, tc.want)
			}
		})
	}
}

// Regression test for P2: empty day rollover closes file before removing it.
func TestWriterEmptyDayRolloverRemovesEmptyDayFile(t *testing.T) {
	dir := t.TempDir()
	day1 := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 7, 11, 9, 0, 0, 0, time.UTC)
	w := newWriter(dir, DefaultFilePrefix, 1<<20, nil)
	defer w.Close()

	if err := w.openDay(day1); err != nil {
		t.Fatal(err)
	}
	day1Path := w.Path()
	f2, _, _, err := w.WriteLine([]byte(`{"id":"1"}`), day2)
	if err != nil {
		t.Fatal(err)
	}
	if f2 != "requests-20260711-0001.log" {
		t.Fatalf("rolled file = %q", f2)
	}
	if _, err := os.Stat(day1Path); !os.IsNotExist(err) {
		t.Fatalf("empty day1 file %s was not removed on rollover: %v", day1Path, err)
	}
}

// Regression test for P2: Shutdown stops archiveWorker before final sweep,
// and guard skips empty activePath and in-progress archivingFile.
func TestShutdownStopsArchiveWorkerBeforeFinalSweep(t *testing.T) {
	dir := t.TempDir()
	startNow := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	seg := filepath.Join(dir, "requests-20260720-0001.log")
	if err := os.WriteFile(seg, []byte(`{"ts":"2026-07-20T01:00:00Z","request_id":"r1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(seg, startNow.Add(-2*time.Hour), startNow.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	var curNow atomic.Pointer[time.Time]
	curNow.Store(&startNow)

	started := make(chan struct{})
	release := make(chan struct{})
	var statErrDuringArchive error
	var once sync.Once
	logger := New(Options{
		Directory:    dir,
		Retention:    24 * time.Hour,
		HotRetention: time.Hour,
	})
	logger.nowFn = func() time.Time { return *curNow.Load() }
	origArchive := logger.archiveFn
	logger.archiveFn = func(src string) error {
		once.Do(func() {
			close(started)
			<-release
			_, statErrDuringArchive = os.Stat(src)
		})
		return origArchive(src)
	}

	go logger.Run()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for archiveFn to start")
	}

	// Advance clock past Retention before Shutdown so final sweep would delete seg
	// if it ran before stopping archiveWorker.
	later := startNow.Add(30 * time.Hour)
	curNow.Store(&later)

	shutdownDone := make(chan struct{})
	go func() {
		logger.Shutdown()
		close(shutdownDone)
	}()

	// Wait until Shutdown signals archiveStop before releasing archiveFn.
	// Pre-fix, Shutdown runs final sweep BEFORE closing archiveStop, deleting seg!
	select {
	case <-logger.archiveStop:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for archiveStop")
	}
	close(release)

	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Shutdown")
	}

	if statErrDuringArchive != nil {
		t.Fatalf("sweep deleted %s before archiveWorker stopped: %v", seg, statErrDuringArchive)
	}
}

func TestGuardSkipsArchivingFileAndEmptyActivePath(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	archivingSeg := filepath.Join(dir, "requests-20260710-0001.log")
	otherSeg := filepath.Join(dir, "requests-20260711-0001.log")
	for _, p := range []string{archivingSeg, otherSeg} {
		if err := os.WriteFile(p, []byte(`{"ts":"2026-07-10T00:00:00Z","request_id":"x"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	var lowSpace atomic.Bool
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	logger := New(Options{
		Directory:    dir,
		HotRetention: time.Hour,
		MinFreeBytes: 1000,
	})
	logger.nowFn = func() time.Time { return now }
	logger.freeSpace = func(string) (int64, int64, error) {
		if lowSpace.Load() {
			return 100, 10000, nil
		}
		return 100000, 100000, nil
	}
	origArchive := logger.archiveFn
	logger.archiveFn = func(src string) error {
		if filepath.Base(src) == "requests-20260710-0001.log" {
			once.Do(func() {
				close(started)
				<-release
			})
		}
		return origArchive(src)
	}

	go logger.Run()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		logger.Shutdown()
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for archiveFn to start")
	}

	// Trigger disk guard while 20260710-0001.log is being archived.
	lowSpace.Store(true)
	logger.guard("")
	if _, err := os.Stat(archivingSeg); err != nil {
		t.Fatalf("guard deleted in-progress archiving file %s: %v", archivingSeg, err)
	}
	if _, err := os.Stat(otherSeg); !os.IsNotExist(err) {
		t.Fatalf("guard did not delete non-archiving rotated file %s", otherSeg)
	}
	close(release)
	logger.Shutdown()
	if _, err := os.Stat(archivingSeg + ".zst"); err != nil {
		t.Fatalf("expected archiving file to finish archiving to .zst: %v", err)
	}
}

// Regression test for P2: archiveDay parses YYYYMMDD in now.Location(), not UTC.
func TestArchiveDayAndSweepRespectNowLocation(t *testing.T) {
	loc := time.FixedZone("UTC-7", -7*3600)
	now := time.Date(2026, 7, 20, 20, 0, 0, 0, loc) // 2026-07-21 03:00 UTC
	cutoff := now.Add(-24 * time.Hour)              // 2026-07-19 20:00 -0700 = 2026-07-20 03:00 UTC

	dir := t.TempDir()
	todayArchive := filepath.Join(dir, "requests-20260720-0001.log.zst")
	if err := os.WriteFile(todayArchive, []byte("zst"), 0o600); err != nil {
		t.Fatal(err)
	}

	targets, err := Prunable(dir, DefaultFilePrefix, cutoff, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 0 {
		t.Fatalf("Prunable prematurely expired today's local archive: %+v", targets)
	}

	logger := New(Options{Directory: dir, Retention: 24 * time.Hour})
	logger.sweep(now, "")
	if _, err := os.Stat(todayArchive); err != nil {
		t.Fatalf("sweep prematurely deleted today's local archive %s: %v", todayArchive, err)
	}
}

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

func TestDiskGuardOnDiskGuardCallback(t *testing.T) {
	dir := t.TempDir()
	rotated := filepath.Join(dir, "requests-20261215-0001.log")
	if err := os.WriteFile(rotated, make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	var events []DiskGuardEvent
	var freeBytes int64 = 100
	l := New(Options{
		Directory:    dir,
		MinFreeBytes: 500,
		OnDiskGuard: func(ev DiskGuardEvent) {
			events = append(events, ev)
		},
	})
	l.freeSpace = func(string) (int64, int64, error) { return freeBytes, 10000, nil }

	// 1. Triggered and deletes rotated file.
	l.guard("")
	// 2. Triggered again with no rotated files remaining.
	l.guard("")
	// 3. Space recovered -> non-triggered event.
	freeBytes = 5000
	l.guard("")

	if len(events) != 3 {
		t.Fatalf("got %d disk-guard events, want 3: %+v", len(events), events)
	}
	if !events[0].Triggered || events[0].RemovedFiles != 1 || events[0].FreedBytes != 1024 {
		t.Fatalf("events[0] = %+v", events[0])
	}
	if !events[1].Triggered || events[1].RemovedFiles != 0 {
		t.Fatalf("events[1] = %+v", events[1])
	}
	if events[2].Triggered || events[2].FreeBytes != 5000 {
		t.Fatalf("events[2] = %+v", events[2])
	}
}
