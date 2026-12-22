package requestlog

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"

	"model-proxy/internal/observe/logx"
)

const (
	// DefaultFilePrefix names the default (LLM) request-log stream files.
	DefaultFilePrefix = "requests-"
	// MCPFilePrefix names the split MCP gateway stream's files.
	MCPFilePrefix = "mcp-"

	dayFileLayout  = "20060102"
	dayCheckLayout = "2006-01-02"
	fileExtension  = ".log"
	zstdSuffix     = ".zst"
	zstdTmpSuffix  = ".zst.tmp"
	logFileMode    = 0o600
	dirMode        = 0o700

	DefaultQueueCapacity = 2048
	DefaultMaxBytes      = 16 << 20 // 16 MiB
	SweepInterval        = time.Hour
	writeBatchMax        = 64
)

// Options configures a request-log Logger.
type Options struct {
	Directory      string
	FilePrefix     string
	MaxFileSize    int64
	MaxBodyBytes   int
	Retention      time.Duration
	HotRetention   time.Duration
	MinFreeBytes   int64
	MaxUsedPercent int
	QueueCapacity  int
	// Index, when non-nil, receives write-through metadata rows directly from
	// the writer goroutine and deletion notices from sweep/guard/archive.
	Index *Index
	// AggregateStream, when set (request_log.aggregate_streams), folds a
	// completed 2xx LLM SSE body into its aggregated JSON response.
	AggregateStream func(protocol string, body []byte) ([]byte, error)
	// OnDiskGuard, when set, observes each disk-guard evaluation (both
	// triggered sweeps and healthy non-triggered sweeps for recovery).
	OnDiskGuard func(DiskGuardEvent)
}

// DiskGuardEvent reports the outcome of one disk-space guard check.
type DiskGuardEvent struct {
	Dir           string
	Prefix        string
	Triggered     bool
	RemovedFiles  int
	FreedBytes    int64
	FreeBytes     int64
	TotalBytes    int64
	InFlightCount int
	InFlightBytes int64
}

// defaultShutdownSyncBudget bounds the index catch-up at Shutdown when the
// startup Sync had not finished: enough to index a normal run's records, too
// short to turn a stopped full re-index into a shutdown stall. Sync commits
// its cursors batch by batch, so a cut-off catch-up is safe and the next
// start resumes it.
const defaultShutdownSyncBudget = 2 * time.Second

// Logger owns the non-blocking record queue, single JSONL writer goroutine
// (with non-renaming size/day rotation), write-through SQLite indexing,
// retention + disk-space guard sweeps, and cold zstd archiving.
type Logger struct {
	opts      Options
	encodes   chan *Record
	done      chan struct{}
	closed    chan struct{}
	dropped   atomic.Uint64
	writeErrs atomic.Uint64
	stopOnce  sync.Once
	// stopMu serializes Enqueue's closed-check+send against Run's close+drain.
	stopMu sync.Mutex

	// Test seams (nil/default in production).
	freeSpace func(dir string) (free, total int64, err error)
	archiveFn func(src string) error
	nowFn     func() time.Time
	// shutdownSyncBudget bounds the index catch-up Shutdown runs after it
	// stopped an unfinished startup Sync (0 = defaultShutdownSyncBudget).
	shutdownSyncBudget time.Duration
	// deferSweepIndex is true while the async startup Sync is running on its
	// own goroutine, so periodic sweep/guard skips concurrent Index.DeleteFile
	// calls (the post-startup catch-up Sync reconciles any deleted files).
	deferSweepIndex atomic.Bool

	line          []byte
	maxBodyBytes  int
	activeMu      sync.Mutex
	activeName    atomic.Pointer[string]
	archivingFile string
	archiveWake   chan struct{}
	archiveStop   chan struct{}
	archiveDone   chan struct{}
}

// New returns a Logger. Run must be started once before Shutdown.
func New(opts Options) *Logger {
	if opts.FilePrefix == "" {
		opts.FilePrefix = DefaultFilePrefix
	}
	if opts.QueueCapacity <= 0 {
		opts.QueueCapacity = DefaultQueueCapacity
	}
	if opts.MaxFileSize <= 0 {
		opts.MaxFileSize = DefaultMaxBytes
	}
	return &Logger{
		opts:         opts,
		encodes:      make(chan *Record, opts.QueueCapacity),
		done:         make(chan struct{}),
		closed:       make(chan struct{}),
		freeSpace:    volumeFreeSpace,
		archiveFn:    archiveZstd,
		nowFn:        time.Now,
		maxBodyBytes: opts.MaxBodyBytes,
		archiveWake:  make(chan struct{}, 1),
		archiveStop:  make(chan struct{}),
		archiveDone:  make(chan struct{}),
	}
}

// Enqueue offers one record without blocking the request path.
func (l *Logger) Enqueue(record *Record) {
	if l == nil || record == nil {
		return
	}
	l.stopMu.Lock()
	select {
	case <-l.closed:
		l.stopMu.Unlock()
		l.countDropped("logger stopped")
		return
	case <-l.done:
		l.stopMu.Unlock()
		l.countDropped("logger stopped")
		return
	default:
	}
	select {
	case l.encodes <- record:
		l.stopMu.Unlock()
	default:
		l.stopMu.Unlock()
		l.countDropped("queue full")
	}
}

func (l *Logger) countDropped(cause string) {
	n := l.dropped.Add(1)
	if n == 1 || n%1000 == 0 {
		logx.Warnf("[request_log] %s, dropped %d records total", cause, n)
	}
}

// Dropped returns how many records were dropped (queue full or after stop).
func (l *Logger) Dropped() uint64 {
	if l == nil {
		return 0
	}
	return l.dropped.Load()
}

// WriteErrors returns how many records failed to persist.
func (l *Logger) WriteErrors() uint64 {
	if l == nil {
		return 0
	}
	return l.writeErrs.Load()
}

// Directory returns the JSONL directory.
func (l *Logger) Directory() string {
	if l == nil {
		return ""
	}
	return l.opts.Directory
}

// MaxBodyBytes returns the configured capture limit.
func (l *Logger) MaxBodyBytes() int {
	if l == nil {
		return 0
	}
	return l.maxBodyBytes
}

// HotRetention returns the configured hot window (0 = archiving disabled).
func (l *Logger) HotRetention() time.Duration {
	if l == nil {
		return 0
	}
	return l.opts.HotRetention
}

// Index returns the attached SQLite index, if any.
func (l *Logger) Index() *Index {
	if l == nil {
		return nil
	}
	return l.opts.Index
}

// Shutdown drains queued records, flushes the index, stops the archive worker,
// and waits for Run to exit.
func (l *Logger) Shutdown() {
	if l == nil {
		return
	}
	l.stopOnce.Do(func() { close(l.done) })
	<-l.closed
}

// Run drains queued records until Shutdown asks it to finish.
func (l *Logger) Run() {
	if l == nil {
		return
	}
	defer func() {
		l.stopMu.Lock()
		defer l.stopMu.Unlock()
		close(l.closed)
		for {
			select {
			case <-l.encodes:
				l.countDropped("logger stopped")
			default:
				return
			}
		}
	}()
	if err := EnsureDir(l.opts.Directory); err != nil {
		logx.Warnf("[request_log] mkdir %s: %v - logging disabled", l.opts.Directory, err)
		return
	}
	writer := newWriter(l.opts.Directory, l.opts.FilePrefix, l.opts.MaxFileSize, func(name string) {
		l.setActiveName(name)
	})
	writer.coordMu = &l.activeMu
	writer.skipFile = func(name string) bool {
		return l.archivingFile != "" && name == l.archivingFile
	}
	defer writer.Close()

	// Run initial retention sweep and disk guard BEFORE launching startupSync:
	// expired/over-quota files are deleted up front instead of racing the
	// background re-index (which could otherwise read an unlinked fd and
	// resurrect ghost rows in index.db after DeleteFile).
	l.sweep(l.nowFn(), writer.Path())
	l.guard(writer.Path())
	if l.opts.HotRetention <= 0 {
		l.reapOrphanTmps()
	}

	archiveStarted := false
	if l.opts.HotRetention > 0 {
		archiveStarted = true
		go l.archiveWorker()
	}
	wakeArchive := func() {
		if l.opts.HotRetention > 0 {
			select {
			case l.archiveWake <- struct{}{}:
			default:
			}
		}
	}

	indexSyncNeeded := false
	// The startup Sync (a full re-index after a schema bump can take minutes
	// over a large hot window) runs on its own goroutine so this writer keeps
	// draining `encodes` into the JSONL from the first moment: blocking here
	// overflowed the queue (dropped records) and held Shutdown hostage. While
	// it runs, write-through inserts and cold archiving are deferred — a
	// catch-up Sync from the committed cursors indexes everything written
	// meanwhile, and archiving wakes once startupSync finishes. It observes
	// l.done, and Run waits for it before returning (owner/stop/wait).
	var startupSync chan error
	if l.opts.Index != nil {
		startupSync = make(chan error, 1)
		go func(index *Index) { startupSync <- index.syncStop(l.done) }(l.opts.Index)
	} else {
		wakeArchive()
	}
	startupSyncing := startupSync != nil
	l.deferSweepIndex.Store(startupSyncing)
	finishStartupSync := func(err error) {
		startupSync = nil
		if errors.Is(err, errSyncStopped) {
			// Stopped by Shutdown: keep startupSyncing=true so write-through
			// inserts stay deferred until drainAndStop runs its bounded
			// catch-up Sync.
			return
		}
		startupSyncing = false
		l.deferSweepIndex.Store(false)
		if err != nil {
			logx.Warnf("[request_log] startup index sync failed: %v", err)
		}
		// Catch up on whatever the writer appended while the startup Sync
		// ran (its inserts were deferred), or retry a failed one.
		indexSyncNeeded = true
		wakeArchive()
	}

	ticker := time.NewTicker(SweepInterval)
	defer ticker.Stop()

	batch := make([]indexEntry, 0, writeBatchMax)
	flushBatch := func() {
		if l.opts.Index == nil || startupSyncing {
			batch = batch[:0]
			return
		}
		if indexSyncNeeded {
			batch = batch[:0]
			if err := l.opts.Index.syncStop(l.done); err != nil {
				if !errors.Is(err, errSyncStopped) {
					logx.Warnf("[request_log] index sync recovery failed: %v", err)
				}
				return
			}
			indexSyncNeeded = false
			return
		}
		if len(batch) == 0 {
			return
		}
		if err := l.opts.Index.InsertBatch(batch); err != nil {
			logx.Warnf("[request_log] index insert failed: %v", err)
			indexSyncNeeded = true
		}
		batch = batch[:0]
	}
	writeOne := func(rec *Record) {
		if entry, ok := l.writeRecord(writer, rec, l.nowFn()); ok && l.opts.Index != nil {
			batch = append(batch, entry)
		}
	}

	drainAndStop := func() {
		if startupSync != nil {
			// The startup Sync observes l.done: wait for it to end.
			finishStartupSync(<-startupSync)
		}
		for {
			select {
			case rec := <-l.encodes:
				writeOne(rec)
				if len(batch) >= writeBatchMax {
					flushBatch()
				}
			default:
				if archiveStarted {
					close(l.archiveStop)
					<-l.archiveDone
				}
				if (startupSyncing || indexSyncNeeded) && l.opts.Index != nil {
					// Startup Sync was stopped (or failed) or a prior insert
					// failed: run one bounded catch-up Sync so Shutdown never
					// stalls on a large unindexed backlog. Committed cursors
					// stay valid and the next start resumes if budget expires.
					budget := l.shutdownSyncBudget
					if budget <= 0 {
						budget = defaultShutdownSyncBudget
					}
					expired := make(chan struct{})
					timer := time.AfterFunc(budget, func() { close(expired) })
					if err := l.opts.Index.syncStop(expired); err != nil && !errors.Is(err, errSyncStopped) {
						logx.Warnf("[request_log] shutdown index sync failed: %v", err)
					}
					timer.Stop()
					startupSyncing = false
					l.deferSweepIndex.Store(false)
					indexSyncNeeded = false
					batch = batch[:0]
				}
				flushBatch()
				l.sweep(l.nowFn(), writer.Path())
				return
			}
		}
	}

	for {
		select {
		case rec := <-l.encodes:
			writeOne(rec)
			// Coalesce immediately available records into one SQLite transaction,
			// bounded by iteration count so Index==nil or write failures never
			// starve ticker.C or Shutdown.
			for count := 1; count < writeBatchMax; count++ {
				select {
				case <-l.done:
					drainAndStop()
					return
				default:
				}
				select {
				case next := <-l.encodes:
					writeOne(next)
				default:
					goto drained
				}
			}
		drained:
			flushBatch()
		case err := <-startupSync:
			finishStartupSync(err)
			if err == nil {
				flushBatch()
			}
		case <-ticker.C:
			if indexSyncNeeded {
				flushBatch()
			}
			if startupSyncing {
				// Avoid racing the in-flight startupSync with archiveWorker or
				// concurrent Index.DeleteFile/PruneMissing; sweep/guard still
				// enforce retention and disk space on disk, and the post-startup
				// catch-up Sync reconciles any removed files.
				l.sweep(l.nowFn(), writer.Path())
				l.guard(writer.Path())
			} else {
				l.sweepAndGuard(l.nowFn(), writer.Path())
			}
		case <-l.done:
			drainAndStop()
			return
		}
	}
}

func (l *Logger) setActiveName(name string) {
	cp := name
	l.activeName.Store(&cp)
}

func (l *Logger) currentActiveName() string {
	if p := l.activeName.Load(); p != nil {
		return *p
	}
	return ""
}

func (l *Logger) currentArchivingFile() string {
	l.activeMu.Lock()
	name := l.archivingFile
	l.activeMu.Unlock()
	return name
}

func (l *Logger) writeRecord(writer *fileWriter, rec *Record, now time.Time) (indexEntry, bool) {
	if rec.turnKeyPending && rec.TurnKey == "" {
		rec.TurnKey = computeTurnKeyString(rec.RequestBody)
		rec.turnKeyPending = false
	}
	l.aggregateStream(rec)
	line := appendRecordLine(l.line[:0], rec)
	l.line = line
	fileName, offset, length, err := writer.WriteLine(line, now)
	if err != nil {
		n := l.writeErrs.Add(1)
		if n == 1 || n%1000 == 0 {
			logx.Warnf("[request_log] write failed (lost %d records total): %v", n, err)
		}
		return indexEntry{}, false
	}
	return indexEntry{
		record: stripBodies(*rec),
		file:   fileName,
		offset: offset,
		length: length,
	}, true
}

func stripBodies(rec Record) Record {
	rec.RequestBody = ""
	rec.ResponseBody = ""
	rec.ResponseHeaders = ""
	return rec
}

func (l *Logger) aggregateStream(record *Record) {
	if l.opts.AggregateStream == nil || record.Kind != "" || record.Status < 200 || record.Status >= 300 ||
		record.responseTruncated || !looksLikeSSE(record.ResponseBody) {
		return
	}
	folded, err := l.opts.AggregateStream(record.Protocol, []byte(record.ResponseBody))
	if err != nil || len(folded) == 0 {
		return
	}
	record.ResponseBody = string(folded)
	record.ResponseAggregated = true
}

func looksLikeSSE(body string) bool {
	body = strings.TrimLeft(body, " \t\r\n")
	for _, field := range []string{"data:", "event:", "id:", "retry:", ":"} {
		if strings.HasPrefix(body, field) {
			return true
		}
	}
	return false
}

func (l *Logger) sweepAndGuard(now time.Time, activePath string) {
	l.sweep(now, activePath)
	l.guard(activePath)
	if l.opts.HotRetention > 0 {
		select {
		case l.archiveWake <- struct{}{}:
		default:
		}
	} else {
		l.reapOrphanTmps()
	}
	if l.opts.Index != nil {
		_ = l.opts.Index.PruneMissing()
	}
}

func (l *Logger) sweep(now time.Time, activePath string) {
	if l.opts.Retention <= 0 {
		return
	}
	cutoff := now.Add(-l.opts.Retention)
	entries, err := os.ReadDir(l.opts.Directory)
	if err != nil {
		logx.Warnf("[request_log] sweep readdir %s: %v", l.opts.Directory, err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if archiving := l.currentArchivingFile(); archiving != "" && name == archiving {
			continue
		}
		path := filepath.Join(l.opts.Directory, name)
		if activePath != "" && path == activePath {
			continue
		}
		var expired, plainLog bool
		switch {
		case isLogFile(name, l.opts.FilePrefix):
			info, err := entry.Info()
			if err != nil {
				continue
			}
			expired = info.ModTime().Before(cutoff)
			plainLog = true
		case isZstdFile(name, l.opts.FilePrefix):
			if day, ok := archiveDay(name, l.opts.FilePrefix, now.Location()); ok {
				expired = day.Before(cutoff)
			}
		default:
			continue
		}
		if !expired {
			continue
		}
		if archiving := l.currentArchivingFile(); archiving != "" && name == archiving {
			continue
		}
		if err := os.Remove(path); err != nil {
			logx.Warnf("[request_log] sweep remove %s: %v", name, err)
			continue
		}
		if !l.deferSweepIndex.Load() && plainLog && l.opts.Index != nil {
			_ = l.opts.Index.DeleteFile(name)
		}
	}
}

func (l *Logger) guard(activePath string) {
	if l.opts.MinFreeBytes <= 0 && l.opts.MaxUsedPercent <= 0 {
		return
	}
	free, total, err := l.freeSpace(l.opts.Directory)
	if err != nil {
		logx.Warnf("[request_log] disk guard: volume stats %s: %v", l.opts.Directory, err)
		return
	}
	if !l.guardTriggered(free, total) {
		if l.opts.OnDiskGuard != nil {
			l.opts.OnDiskGuard(DiskGuardEvent{
				Dir:        l.opts.Directory,
				Prefix:     l.opts.FilePrefix,
				Triggered:  false,
				FreeBytes:  free,
				TotalBytes: total,
			})
		}
		return
	}
	activeName := ""
	if activePath != "" {
		activeName = filepath.Base(activePath)
	}
	candidates, inFlightBytes, inFlightCount, err := rotatedFiles(l.opts.Directory, l.opts.FilePrefix, activeName, l.currentArchivingFile())
	if err != nil {
		logx.Warnf("[request_log] disk guard: list %s: %v", l.opts.Directory, err)
		return
	}
	inFlightNote := ""
	if inFlightCount > 0 {
		inFlightNote = fmt.Sprintf("; %d unfinished archive(s) hold %s in .zst.tmp (never deleted)", inFlightCount, formatGiB(inFlightBytes))
	}
	var removed int
	var freed int64
	for _, tgt := range candidates {
		if !l.guardTriggered(free, total) {
			break
		}
		if archiving := l.currentArchivingFile(); archiving != "" && tgt.Name == archiving {
			continue
		}
		if err := os.Remove(filepath.Join(l.opts.Directory, tgt.Name)); err != nil {
			logx.Warnf("[request_log] disk guard: remove %s: %v", tgt.Name, err)
			break
		}
		if !l.deferSweepIndex.Load() && isLogFile(tgt.Name, l.opts.FilePrefix) && l.opts.Index != nil {
			_ = l.opts.Index.DeleteFile(tgt.Name)
		}
		removed++
		freed += tgt.Size
		free += tgt.Size
	}
	if removed == 0 {
		logx.Warnf("[request_log] disk guard: triggered but no rotated file is deletable (the active file and index are never removed)%s", inFlightNote)
		if l.opts.OnDiskGuard != nil {
			l.opts.OnDiskGuard(DiskGuardEvent{
				Dir:           l.opts.Directory,
				Prefix:        l.opts.FilePrefix,
				Triggered:     true,
				FreeBytes:     free,
				TotalBytes:    total,
				InFlightCount: inFlightCount,
				InFlightBytes: inFlightBytes,
			})
		}
		return
	}
	logx.Infof("[request_log] disk guard: deleted %d rotated file(s) (%s), volume free now ~%s%s",
		removed, formatGiB(freed), formatGiB(free), inFlightNote)
	if l.opts.OnDiskGuard != nil {
		l.opts.OnDiskGuard(DiskGuardEvent{
			Dir:           l.opts.Directory,
			Prefix:        l.opts.FilePrefix,
			Triggered:     true,
			RemovedFiles:  removed,
			FreedBytes:    freed,
			FreeBytes:     free,
			TotalBytes:    total,
			InFlightCount: inFlightCount,
			InFlightBytes: inFlightBytes,
		})
	}
}

func (l *Logger) guardTriggered(free, total int64) bool {
	if l.opts.MinFreeBytes > 0 && free < l.opts.MinFreeBytes {
		return true
	}
	if l.opts.MaxUsedPercent > 0 && total > 0 && (total-free)*100 >= total*int64(l.opts.MaxUsedPercent) {
		return true
	}
	return false
}

func rotatedFiles(dir, prefix, activeName, archivingName string) (deletable []PruneTarget, inFlightBytes int64, inFlightCount int, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0, 0, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if isZstdTmpFile(name, prefix) {
			if info, err := entry.Info(); err == nil {
				inFlightBytes += info.Size()
				inFlightCount++
			}
			continue
		}
		if (activeName != "" && name == activeName) || (archivingName != "" && name == archivingName) || !(isLogFile(name, prefix) || isZstdFile(name, prefix)) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		deletable = append(deletable, PruneTarget{Name: name, Size: info.Size()})
	}
	sort.Slice(deletable, func(i, j int) bool { return deletable[i].Name < deletable[j].Name })
	return deletable, inFlightBytes, inFlightCount, nil
}

func formatGiB(n int64) string { return fmt.Sprintf("%.1fGiB", float64(n)/(1<<30)) }

// ---- Cold zstd archiving ----

func (l *Logger) reapOrphanTmps() {
	entries, err := os.ReadDir(l.opts.Directory)
	if err != nil {
		return
	}
	archiving := l.opts.HotRetention > 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !isZstdTmpFile(name, l.opts.FilePrefix) {
			continue
		}
		if archiving {
			srcName := strings.TrimSuffix(strings.TrimSuffix(name, ".tmp"), zstdSuffix)
			if _, statErr := os.Stat(filepath.Join(l.opts.Directory, srcName)); !os.IsNotExist(statErr) {
				continue
			}
		}
		_ = os.Remove(filepath.Join(l.opts.Directory, name))
	}
}

func (l *Logger) archiveWorker() {
	defer close(l.archiveDone)
	for {
		select {
		case <-l.archiveStop:
			return
		case <-l.archiveWake:
			l.reapOrphanTmps()
			l.archivePass()
		}
	}
}

func (l *Logger) archivePass() {
	entries, err := os.ReadDir(l.opts.Directory)
	if err != nil {
		return
	}
	cutoff := l.nowFn().Add(-l.opts.HotRetention)
	active := l.currentActiveName()
	var cold []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !isLogFile(name, l.opts.FilePrefix) || name == active {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		cold = append(cold, name)
	}
	sort.Strings(cold)
	for _, name := range cold {
		select {
		case <-l.archiveStop:
			return
		default:
		}
		l.archiveOne(name)
	}
}

func (l *Logger) archiveOne(name string) {
	l.activeMu.Lock()
	if name == l.currentActiveName() {
		l.activeMu.Unlock()
		return
	}
	l.archivingFile = name
	l.activeMu.Unlock()

	defer func() {
		l.activeMu.Lock()
		l.archivingFile = ""
		l.activeMu.Unlock()
	}()

	src := filepath.Join(l.opts.Directory, name)
	if err := l.archiveFn(src); err != nil {
		if !os.IsNotExist(err) {
			logx.Warnf("[request_log] archive %s failed (kept plain; retried next sweep): %v", name, err)
		}
		return
	}
	if l.opts.Index != nil {
		_ = l.opts.Index.DeleteFile(name)
	}
}

func archiveZstd(src string) error {
	dst := src + zstdSuffix
	if _, err := os.Stat(dst); err == nil {
		return os.Remove(src)
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp := dst + ".tmp"
	if err := compressZstd(src, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Remove(src); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func compressZstd(src, tmp string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, logFileMode)
	if err != nil {
		return err
	}
	enc, err := zstd.NewWriter(out)
	if err != nil {
		_ = out.Close()
		return err
	}
	if _, err := io.Copy(enc, in); err != nil {
		_ = enc.Close()
		_ = out.Close()
		return err
	}
	_ = in.Close()
	if err := enc.Close(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// ---- One-shot Prune (CLI `model-proxy prune`) ----

// Prunable returns rotated .log and .log.zst files in dir older than cutoff,
// oldest first, never including today's active file or non-log entries.
func Prunable(dir, filePrefix string, cutoff, now time.Time) ([]PruneTarget, error) {
	if filePrefix == "" {
		filePrefix = DefaultFilePrefix
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	todayDayPrefix := filePrefix + now.Format(dayFileLayout) + "-"
	legacyTodayName := filePrefix + now.Format(dayFileLayout) + fileExtension
	activeName := ""
	bestSeq := 0
	hasLegacyToday := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !isLogFile(name, filePrefix) {
			continue
		}
		if name == legacyTodayName {
			hasLegacyToday = true
			continue
		}
		if !strings.HasPrefix(name, todayDayPrefix) {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, todayDayPrefix), fileExtension)
		n, err := strconv.Atoi(mid)
		if err != nil || n < 1 {
			continue
		}
		if n > bestSeq {
			bestSeq = n
			activeName = name
		}
	}
	if activeName == "" && hasLegacyToday {
		activeName = legacyTodayName
	}
	var targets []PruneTarget
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == activeName {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		var aged bool
		switch {
		case isLogFile(name, filePrefix):
			aged = info.ModTime().Before(cutoff)
		case isZstdFile(name, filePrefix):
			if day, ok := archiveDay(name, filePrefix, now.Location()); ok {
				aged = day.Before(cutoff)
			}
		default:
			continue
		}
		if aged {
			targets = append(targets, PruneTarget{Name: name, Size: info.Size()})
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	return targets, nil
}

// Prune deletes the files Prunable lists and returns what was removed.
func Prune(dir, filePrefix string, cutoff, now time.Time) ([]PruneTarget, error) {
	targets, err := Prunable(dir, filePrefix, cutoff, now)
	if err != nil {
		return nil, err
	}
	removed := make([]PruneTarget, 0, len(targets))
	for _, tgt := range targets {
		if err := os.Remove(filepath.Join(dir, tgt.Name)); err != nil {
			return removed, err
		}
		removed = append(removed, tgt)
	}
	return removed, nil
}

// EnsureDir creates dir with owner-only permissions (0700).
func EnsureDir(dir string) error {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	return os.Chmod(dir, dirMode)
}

func isLogFile(name, prefix string) bool {
	return strings.HasPrefix(name, prefix) && strings.HasSuffix(name, fileExtension)
}

func isZstdFile(name, prefix string) bool {
	return strings.HasPrefix(name, prefix) && strings.HasSuffix(name, zstdSuffix)
}

func isZstdTmpFile(name, prefix string) bool {
	return strings.HasPrefix(name, prefix) && strings.HasSuffix(name, zstdTmpSuffix)
}

func archiveDay(name, prefix string, loc *time.Location) (time.Time, bool) {
	if !strings.HasPrefix(name, prefix) {
		return time.Time{}, false
	}
	rest := name[len(prefix):]
	if len(rest) < 8 {
		return time.Time{}, false
	}
	if loc == nil {
		loc = time.Local
	}
	day, err := time.ParseInLocation(dayFileLayout, rest[:8], loc)
	if err != nil {
		return time.Time{}, false
	}
	return day, true
}

// ---- Non-renaming daily/size-rotating JSONL fileWriter ----

// fileWriter appends JSONL lines to <prefix>YYYYMMDD-NNNN.log.
// Size rotation opens the next sequence number without renaming existing files,
// so indexed (file, offset, length) coordinates never move.
type fileWriter struct {
	dir      string
	prefix   string
	maxSize  int64
	onOpen   func(name string)
	coordMu  *sync.Mutex
	skipFile func(name string) bool
	file     *os.File
	path     string
	name     string
	day      string
	dayKey   string
	seq      int
	size     int64
}

func newWriter(dir, prefix string, maxSize int64, onOpen func(name string)) *fileWriter {
	if maxSize <= 0 {
		maxSize = DefaultMaxBytes
	}
	return &fileWriter{dir: dir, prefix: prefix, maxSize: maxSize, onOpen: onOpen}
}

func (w *fileWriter) Path() string { return w.path }

func (w *fileWriter) openDay(now time.Time) error {
	if w.coordMu != nil {
		w.coordMu.Lock()
		defer w.coordMu.Unlock()
	}
	w.day = now.Format(dayFileLayout)
	w.dayKey = now.Format(dayCheckLayout)
	// Resume today's highest-numbered segment if still under maxSize and not
	// currently being archived; otherwise start the next sequence number.
	maxSeq := 0
	bestSeq := 0
	bestName := ""
	bestSize := int64(0)
	dayPrefix := w.prefix + w.day + "-"
	if entries, err := os.ReadDir(w.dir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasPrefix(name, dayPrefix) {
				continue
			}
			switch {
			case isLogFile(name, w.prefix):
				mid := strings.TrimSuffix(strings.TrimPrefix(name, dayPrefix), fileExtension)
				n, err := strconv.Atoi(mid)
				if err != nil || n < 1 {
					continue
				}
				if n > maxSeq {
					maxSeq = n
				}
				if w.skipFile != nil && w.skipFile(name) {
					continue
				}
				if n >= bestSeq {
					bestSeq = n
					bestName = name
					if info, err := e.Info(); err == nil {
						bestSize = info.Size()
					}
				}
			case isZstdFile(name, w.prefix):
				mid := strings.TrimSuffix(strings.TrimPrefix(name, dayPrefix), fileExtension+zstdSuffix)
				if n, err := strconv.Atoi(mid); err == nil && n > maxSeq {
					maxSeq = n
				}
			case isZstdTmpFile(name, w.prefix):
				mid := strings.TrimSuffix(strings.TrimPrefix(name, dayPrefix), fileExtension+zstdTmpSuffix)
				if n, err := strconv.Atoi(mid); err == nil && n > maxSeq {
					maxSeq = n
				}
			}
		}
	}
	seq := maxSeq + 1
	if seq < 1 {
		seq = 1
	}
	if bestName != "" && bestSeq == maxSeq && bestSize < w.maxSize {
		seq = bestSeq
	}
	return w.openSeqLocked(seq)
}

func (w *fileWriter) openSeq(seq int) error {
	if w.coordMu != nil {
		w.coordMu.Lock()
		defer w.coordMu.Unlock()
	}
	return w.openSeqLocked(seq)
}

func (w *fileWriter) openSeqLocked(seq int) error {
	for w.skipFile != nil && w.skipFile(fmt.Sprintf("%s%s-%04d%s", w.prefix, w.day, seq, fileExtension)) {
		seq++
	}
	w.seq = seq
	w.name = fmt.Sprintf("%s%s-%04d%s", w.prefix, w.day, seq, fileExtension)
	w.path = filepath.Join(w.dir, w.name)
	file, err := os.OpenFile(w.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, logFileMode)
	if err != nil {
		return fmt.Errorf("requestlog: open %s: %w", w.path, err)
	}
	if err := file.Chmod(logFileMode); err != nil {
		_ = file.Close()
		return fmt.Errorf("requestlog: chmod %s: %w", w.path, err)
	}
	w.file = file
	if info, err := file.Stat(); err == nil {
		w.size = info.Size()
	} else {
		w.size = 0
	}
	if w.onOpen != nil {
		w.onOpen(w.name)
	}
	return nil
}

func (w *fileWriter) WriteLine(line []byte, now time.Time) (fileName string, offset, length int64, err error) {
	if w.file == nil {
		if err := w.openDay(now); err != nil {
			return "", 0, 0, err
		}
	}
	if now.Format(dayCheckLayout) != w.dayKey {
		prevPath := w.path
		prevSize := w.size
		w.Close()
		if prevSize == 0 && prevPath != "" {
			_ = os.Remove(prevPath)
		}
		if err := w.openDay(now); err != nil {
			return "", 0, 0, err
		}
	} else if w.size > 0 && w.size+int64(len(line))+1 > w.maxSize {
		w.Close()
		if err := w.openSeq(w.seq + 1); err != nil {
			return "", 0, 0, err
		}
	}
	offset = w.size
	n, err := w.file.Write(append(line, '\n'))
	w.size += int64(n)
	return w.name, offset, int64(n), err
}

func (w *fileWriter) Close() {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
}
