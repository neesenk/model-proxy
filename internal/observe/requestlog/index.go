package requestlog

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sonic "github.com/bytedance/sonic"
	_ "modernc.org/sqlite"
)

const (
	indexFileName      = "index.db"
	indexSchemaVersion = 2
	syncBatchLines     = 500
	syncBatchMaxBytes  = 64 << 20
	indexDetailLimit   = 50
	sessionRankScanCap = 100000
	// freelistVacuumMinPages triggers a one-time VACUUM / incremental_vacuum on
	// open when an existing DB has accumulated >16 MiB of dead freelist pages
	// accounting for >50% of the file (e.g. legacy auto_vacuum=0 DBs).
	freelistVacuumMinPages = 4096
	incrementalVacuumPages = 2000
)

// Index is the SQLite derived index for one request-log directory (<dir>/index.db).
// Metadata and (file, offset, length) coordinates live in SQLite; bodies stay
// in the JSONL files and are read by seek for Detail/Records queries.
type Index struct {
	dir        string
	filePrefix string
	db         *sql.DB
	closeOnce  sync.Once
	// legacyUsage re-derives token usage from a logged response_body for
	// records written before the writer persisted `usage` on every response
	// (pre-v2 JSONL). Injected by the composition root (SetLegacyUsage) so
	// this package keeps no dependency on the usage parser's owner.
	legacyUsage atomic.Pointer[func(body string) (RecordUsage, bool)]
	// beforeSyncFile is a package-internal test seam (nil in production):
	// called before each file's tail is synced, with the Sync's stop channel.
	beforeSyncFile func(name string, stop <-chan struct{})
}

// SetLegacyUsage installs the response-body usage parser Sync uses for
// re-indexed records that carry no `usage` (written by a release that kept
// usage only in response_body). Call before the first Sync.
func (x *Index) SetLegacyUsage(fn func(body string) (RecordUsage, bool)) {
	if x == nil || fn == nil {
		return
	}
	x.legacyUsage.Store(&fn)
}

type indexEntry struct {
	record Record
	file   string
	offset int64
	length int64
}

// OpenIndex opens (or creates/rebuilds) <dir>/index.db (or
// <dir>/<filePrefix>index.db for non-default prefixes such as mcp-) for files
// matching <filePrefix>*.log and runs one initial Sync to catch up any
// pre-existing logs.
func OpenIndex(dir, filePrefix string) (*Index, error) {
	return openIndex(dir, filePrefix, true)
}

// OpenIndexDeferred opens (or creates/rebuilds) the index database and ensures
// its schema without blocking on Sync; the caller (e.g. Logger.Run) performs
// the initial Sync asynchronously after the HTTP listener is already serving.
func OpenIndexDeferred(dir, filePrefix string) (*Index, error) {
	return openIndex(dir, filePrefix, false)
}

func openIndex(dir, filePrefix string, syncNow bool) (*Index, error) {
	if filePrefix == "" {
		filePrefix = DefaultFilePrefix
	}
	if err := EnsureDir(dir); err != nil {
		return nil, fmt.Errorf("request log index dir: %w", err)
	}
	path := filepath.Join(dir, indexFileNameForPrefix(filePrefix))
	idx, err := openAndInitIndex(path, dir, filePrefix, syncNow)
	if err != nil {
		removeIndexFiles(path)
		idx, err = openAndInitIndex(path, dir, filePrefix, syncNow)
		if err != nil {
			return nil, err
		}
	}
	return idx, nil
}

func indexFileNameForPrefix(filePrefix string) string {
	if filePrefix == "" || filePrefix == DefaultFilePrefix {
		return indexFileName
	}
	return filePrefix + indexFileName
}

func openAndInitIndex(path, dir, filePrefix string, syncNow bool) (*Index, error) {
	db, err := openIndexDB(path)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(path, logFileMode)
	idx := &Index{dir: dir, filePrefix: filePrefix, db: db}
	if err := idx.ensureSchema(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("request log index schema: %w", err)
	}
	if err := idx.reclaimFreelistIfBloated(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("request log index reclaim: %w", err)
	}
	if syncNow {
		if err := idx.Sync(); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("request log index sync: %w", err)
		}
	}
	return idx, nil
}

func removeIndexFiles(path string) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(path + suffix)
	}
}

func openIndexDB(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=auto_vacuum(INCREMENTAL)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)",
		path,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open request log index: %w", err)
	}
	// WAL allows concurrent readers alongside one writer without serializing
	// Web UI / CLI queries behind write-through batches.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping request log index: %w", err)
	}
	return db, nil
}

func (x *Index) ensureSchema() error {
	var ver int
	if err := x.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		return err
	}
	if ver == indexSchemaVersion {
		// Verify core tables exist so OpenIndexDeferred (syncNow=false) still
		// triggers openIndex's delete-and-rebuild self-heal if the DB has a
		// valid user_version header but missing/corrupted schema tables.
		for _, probe := range []string{`SELECT 1 FROM records LIMIT 0`, `SELECT 1 FROM files LIMIT 0`} {
			rows, err := x.db.Query(probe)
			if err != nil {
				return err
			}
			_ = rows.Close()
		}
		return nil
	}
	if _, err := x.db.Exec(`
	PRAGMA auto_vacuum = INCREMENTAL;
	DROP TABLE IF EXISTS records;
	DROP TABLE IF EXISTS files;`); err != nil {
		return err
	}
	// Reclaim pages freed by DROP TABLE and ensure auto_vacuum=INCREMENTAL
	// takes effect even if journal_mode(WAL) already initialized page 1; empty
	// tables make VACUUM near-instant.
	if _, err := x.db.Exec(`VACUUM`); err != nil {
		return err
	}
	_, err := x.db.Exec(`
	CREATE TABLE records (
		request_id     TEXT NOT NULL,
		ts             TEXT NOT NULL,
		ts_ms          INTEGER NOT NULL,
		session_id     TEXT NOT NULL,
		agent          TEXT NOT NULL,
		protocol       TEXT NOT NULL,
		method         TEXT NOT NULL,
		path           TEXT NOT NULL,
		tool           TEXT NOT NULL DEFAULT '',
		called_model   TEXT NOT NULL,
		upstream_model TEXT NOT NULL,
		exposed        TEXT NOT NULL,
		provider       TEXT NOT NULL,
		attempt        INTEGER NOT NULL,
		status         INTEGER NOT NULL,
		latency_ms     INTEGER NOT NULL,
		ttft_ms        INTEGER NOT NULL DEFAULT 0,
		request_size   INTEGER NOT NULL,
		response_size  INTEGER NOT NULL,
		turn_key       TEXT NOT NULL DEFAULT '',
		schedule       TEXT,
		kind           TEXT NOT NULL DEFAULT '',
		attempt_only   INTEGER NOT NULL DEFAULT 0,
		input          INTEGER NOT NULL,
		output         INTEGER NOT NULL,
		cache_read     INTEGER NOT NULL,
		cache_creation INTEGER NOT NULL,
		api_key        TEXT NOT NULL DEFAULT '',
		file           TEXT NOT NULL,
		"offset"       INTEGER NOT NULL,
		length         INTEGER NOT NULL
	);
	CREATE INDEX idx_records_ts ON records(ts);
	CREATE INDEX idx_records_ts_ms ON records(ts_ms);
	CREATE INDEX idx_records_session ON records(session_id);
	CREATE INDEX idx_records_request ON records(request_id);
	CREATE INDEX idx_records_api_key ON records(api_key);
	CREATE INDEX idx_records_file ON records(file);
	CREATE INDEX idx_records_ts_session ON records(ts, session_id) WHERE attempt_only = 0;

	CREATE TABLE files (
		path         TEXT PRIMARY KEY,
		size_indexed INTEGER NOT NULL
	);
	PRAGMA user_version = ` + fmt.Sprintf("%d", indexSchemaVersion) + `;`)
	return err
}

func (x *Index) reclaimFreelistIfBloated() error {
	var pageCount, freelistCount, autoVacuum int
	if err := x.db.QueryRow(`PRAGMA page_count`).Scan(&pageCount); err != nil {
		return err
	}
	if err := x.db.QueryRow(`PRAGMA freelist_count`).Scan(&freelistCount); err != nil {
		return err
	}
	if err := x.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&autoVacuum); err != nil {
		return err
	}
	if freelistCount < freelistVacuumMinPages || freelistCount*2 <= pageCount {
		return nil
	}
	if autoVacuum == 2 {
		_, err := x.db.Exec(`PRAGMA incremental_vacuum`)
		return err
	}
	if _, err := x.db.Exec(`PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
		return err
	}
	_, err := x.db.Exec(`VACUUM`)
	return err
}

// Close closes the underlying SQLite database. Safe to call multiple times.
func (x *Index) Close() error {
	if x == nil {
		return nil
	}
	var err error
	x.closeOnce.Do(func() {
		err = x.db.Close()
	})
	return err
}

// InsertBatch writes one batch of freshly appended JSONL records to SQLite in
// a single transaction and advances each file's size_indexed cursor.
func (x *Index) InsertBatch(entries []indexEntry) error {
	if x == nil || len(entries) == 0 {
		return nil
	}
	cursors := make(map[string]int64, 2)
	for i := range entries {
		end := entries[i].offset + entries[i].length
		if end > cursors[entries[i].file] {
			cursors[entries[i].file] = end
		}
	}
	return x.insertEntries(entries, cursors)
}

func (x *Index) insertEntries(entries []indexEntry, cursors map[string]int64) error {
	tx, err := x.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if len(entries) > 0 {
		stmt, err := tx.Prepare(`INSERT INTO records
			(request_id, ts, ts_ms, session_id, agent, protocol, method, path, tool,
			 called_model, upstream_model, exposed, provider, attempt, status,
			 latency_ms, ttft_ms, request_size, response_size, turn_key, schedule, kind, attempt_only,
			 input, output, cache_read, cache_creation, api_key, file, "offset", length)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := range entries {
			e := &entries[i]
			r := &e.record
			u := r.EffectiveUsage()
			var tsMs int64
			if ts, err := time.Parse(time.RFC3339, r.Ts); err == nil {
				tsMs = ts.UnixMilli()
			}
			attemptOnly := 0
			if r.AttemptOnly {
				attemptOnly = 1
			}
			var scheduleArg any
			if r.Schedule != nil && r.Schedule.Source != "" {
				if b, err := json.Marshal(r.Schedule); err == nil {
					scheduleArg = string(b)
				}
			}
			if _, err := stmt.Exec(
				r.RequestID, r.Ts, tsMs, r.SessionID, r.Agent, r.Protocol, r.Method, r.Path, r.Tool,
				r.CalledModel, r.UpstreamModel, r.Exposed, r.Provider, r.Attempt, r.Status,
				r.LatencyMs, r.TTFTMs, r.RequestSize, r.ResponseSize, r.TurnKey, scheduleArg, r.Kind, attemptOnly,
				u.Input, u.Output, u.CacheRead, u.CacheCreation, r.APIKeyID, e.file, e.offset, e.length,
			); err != nil {
				return err
			}
		}
	}
	for name, cursor := range cursors {
		if _, err := tx.Exec(
			`INSERT INTO files (path, size_indexed) VALUES (?, ?)
			 ON CONFLICT(path) DO UPDATE SET size_indexed = MAX(files.size_indexed, excluded.size_indexed)`,
			name, cursor,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteFile removes all indexed rows and tracking state for one log file.
func (x *Index) DeleteFile(name string) error {
	if x == nil || name == "" {
		return nil
	}
	tx, err := x.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM records WHERE file = ?`, name); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM files WHERE path = ?`, name); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, _ = x.db.Exec(fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, incrementalVacuumPages))
	return nil
}

// PruneMissing drops rows belonging to log files that no longer exist on disk.
func (x *Index) PruneMissing() error {
	if x == nil {
		return nil
	}
	present, err := x.listFiles()
	if err != nil {
		return err
	}
	tracked, err := x.loadCursors()
	if err != nil {
		return err
	}
	for name := range tracked {
		if _, ok := present[name]; !ok {
			if err := x.DeleteFile(name); err != nil {
				return err
			}
		}
	}
	return nil
}

// Sync reconciles index.db with the JSONL files currently in dir: vanished
// files drop their rows, shrunk files re-index from zero, and any unindexed
// tail bytes are appended in bounded batches.
func (x *Index) Sync() error {
	return x.syncStop(nil)
}

// errSyncStopped reports a Sync abandoned because its stop channel closed;
// the cursors already committed stay valid and the next Sync resumes there.
var errSyncStopped = errors.New("request log index sync stopped")

func syncStopped(stop <-chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// syncStop is Sync that abandons the reconcile (errSyncStopped) once stop
// closes, checked between files and between insert batches — so a startup
// re-index of a large hot window never holds up shutdown.
func (x *Index) syncStop(stop <-chan struct{}) error {
	if x == nil {
		return nil
	}
	present, err := x.listFiles()
	if err != nil {
		return err
	}
	tracked, err := x.loadCursors()
	if err != nil {
		return err
	}
	for name := range tracked {
		if _, ok := present[name]; !ok {
			if err := x.DeleteFile(name); err != nil {
				return err
			}
			delete(tracked, name)
		}
	}
	names := make([]string, 0, len(present))
	for name := range present {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if x.beforeSyncFile != nil {
			x.beforeSyncFile(name, stop)
		}
		if syncStopped(stop) {
			return errSyncStopped
		}
		size := present[name]
		cursor := tracked[name]
		if size < cursor {
			if err := x.DeleteFile(name); err != nil {
				return err
			}
			cursor = 0
		}
		if size > cursor {
			if err := x.syncFileTail(name, cursor, stop); err != nil {
				return err
			}
		}
	}
	return nil
}

func (x *Index) listFiles() (map[string]int64, error) {
	entries, err := os.ReadDir(x.dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !isLogFile(entry.Name(), x.filePrefix) {
			continue
		}
		if info, err := entry.Info(); err == nil {
			out[entry.Name()] = info.Size()
		}
	}
	return out, nil
}

func (x *Index) loadCursors() (map[string]int64, error) {
	rows, err := x.db.Query(`SELECT path, size_indexed FROM files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var cursor int64
		if err := rows.Scan(&name, &cursor); err != nil {
			return nil, err
		}
		out[name] = cursor
	}
	return out, rows.Err()
}

// indexMetaRecord mirrors Record's indexed metadata fields without
// request_body/response_body/response_headers so Sync skips allocating multi-MB
// body strings when re-indexing or catching up rotated JSONL files.
type indexMetaRecord struct {
	Ts            string            `json:"ts"`
	AttemptOnly   bool              `json:"attempt_only,omitempty"`
	Kind          string            `json:"kind,omitempty"`
	RequestID     string            `json:"request_id"`
	SessionID     string            `json:"session_id"`
	Protocol      string            `json:"protocol"`
	Method        string            `json:"method"`
	Path          string            `json:"path"`
	Tool          string            `json:"tool,omitempty"`
	CalledModel   string            `json:"called_model"`
	UpstreamModel string            `json:"upstream_model"`
	Exposed       string            `json:"exposed"`
	Provider      string            `json:"provider"`
	Agent         string            `json:"agent"`
	APIKeyID      string            `json:"api_key,omitempty"`
	Attempt       int               `json:"attempt"`
	Status        int               `json:"status"`
	LatencyMs     int64             `json:"latency_ms"`
	TTFTMs        int64             `json:"ttft_ms,omitempty"`
	RequestSize   int               `json:"request_size"`
	ResponseSize  int64             `json:"response_size"`
	TurnKey       string            `json:"turn_key,omitempty"`
	Schedule      *ScheduleDecision `json:"schedule,omitempty"`
	Usage         *RecordUsage      `json:"usage,omitempty"`
}

// deriveLegacyUsage decodes only response_body of one usage-less 2xx line and
// runs the injected parser over it (nil when none is installed or no usage
// is found). Only pre-upgrade lines pay this decode: the current writer
// always persists `usage`.
func (x *Index) deriveLegacyUsage(line []byte) *RecordUsage {
	fn := x.legacyUsage.Load()
	if fn == nil {
		return nil
	}
	var body struct {
		ResponseBody string `json:"response_body"`
	}
	if sonic.Unmarshal(line, &body) != nil || body.ResponseBody == "" {
		return nil
	}
	usage, ok := (*fn)(body.ResponseBody)
	if !ok || usage == (RecordUsage{}) {
		return nil
	}
	return &usage
}

func (m indexMetaRecord) toRecord() Record {
	return Record{
		Ts:            m.Ts,
		AttemptOnly:   m.AttemptOnly,
		Kind:          m.Kind,
		RequestID:     m.RequestID,
		SessionID:     m.SessionID,
		Protocol:      m.Protocol,
		Method:        m.Method,
		Path:          m.Path,
		Tool:          m.Tool,
		CalledModel:   m.CalledModel,
		UpstreamModel: m.UpstreamModel,
		Exposed:       m.Exposed,
		Provider:      m.Provider,
		Agent:         m.Agent,
		APIKeyID:      m.APIKeyID,
		Attempt:       m.Attempt,
		Status:        m.Status,
		LatencyMs:     m.LatencyMs,
		TTFTMs:        m.TTFTMs,
		RequestSize:   m.RequestSize,
		ResponseSize:  m.ResponseSize,
		TurnKey:       m.TurnKey,
		Schedule:      m.Schedule,
		Usage:         m.Usage,
	}
}

func (x *Index) syncFileTail(name string, cursor int64, stop <-chan struct{}) error {
	f, err := os.Open(filepath.Join(x.dir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(cursor, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(f, 256<<10)
	offset := cursor
	for {
		var batch []indexEntry
		batchBytes := 0
		eof := false
		for len(batch) < syncBatchLines && batchBytes < syncBatchMaxBytes && !eof {
			line, readErr := reader.ReadBytes('\n')
			if readErr != nil {
				if readErr != io.EOF {
					return readErr
				}
				eof = true
				continue
			}
			lineOffset := offset
			offset += int64(len(line))
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				var meta indexMetaRecord
				if sonic.Unmarshal(trimmed, &meta) == nil {
					if meta.Usage == nil && meta.Status >= 200 && meta.Status < 300 {
						meta.Usage = x.deriveLegacyUsage(trimmed)
					}
					batch = append(batch, indexEntry{
						record: meta.toRecord(),
						file:   name,
						offset: lineOffset,
						length: int64(len(line)),
					})
					batchBytes += len(line)
				}
			}
		}
		if len(batch) > 0 || (eof && offset != cursor) {
			if err := x.insertEntries(batch, map[string]int64{name: offset}); err != nil {
				return err
			}
			cursor = offset
		}
		if eof {
			return nil
		}
		if syncStopped(stop) {
			return errSyncStopped
		}
	}
}

// ---- Query methods ----

func filterSQL(filter Filter) (string, []any) {
	var clauses []string
	var args []any
	if filter.RequestID != "" {
		clauses = append(clauses, `request_id = ?`)
		args = append(args, filter.RequestID)
	}
	if filter.Session != "" {
		clauses = append(clauses, `session_id = ?`)
		args = append(args, filter.Session)
	}
	if filter.Exposed != "" {
		clauses = append(clauses, `exposed = ?`)
		args = append(args, filter.Exposed)
	}
	if filter.Model != "" {
		clauses = append(clauses, `(instr(lower(called_model), lower(?)) > 0 OR instr(lower(upstream_model), lower(?)) > 0 OR instr(lower(exposed), lower(?)) > 0)`)
		args = append(args, filter.Model, filter.Model, filter.Model)
	}
	if filter.Provider != "" {
		clauses = append(clauses, `instr(lower(provider), lower(?)) > 0`)
		args = append(args, filter.Provider)
	}
	if filter.Agent != "" {
		clauses = append(clauses, `agent = ?`)
		args = append(args, filter.Agent)
	}
	if filter.Status != 0 {
		clauses = append(clauses, `status = ?`)
		args = append(args, filter.Status)
	}
	if filter.ErrorsOnly {
		clauses = append(clauses, `status >= 400`)
	}
	switch filter.Kind {
	case "mcp":
		clauses = append(clauses, `kind = 'mcp'`)
	case "llm":
		clauses = append(clauses, `kind = ''`)
	}
	if !filter.From.IsZero() || !filter.To.IsZero() {
		clauses = append(clauses, `ts_ms > 0`)
		if !filter.From.IsZero() {
			clauses = append(clauses, `ts_ms >= ?`)
			args = append(args, filter.From.UnixMilli())
		}
		if !filter.To.IsZero() {
			clauses = append(clauses, `ts_ms <= ?`)
			args = append(args, filter.To.UnixMilli())
		}
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// SummariesWithFacets returns newest-first list summaries (with failover legs
// folded onto their committed row's FailedHops) plus filter dropdown facets.
func (x *Index) SummariesWithFacets(filter Filter) ([]Summary, Facets, error) {
	where, args := filterSQL(filter)
	const fold = `(attempt_only = 0 OR NOT EXISTS (SELECT 1 FROM records c WHERE c.request_id = r.request_id AND c.attempt_only = 0))`
	if where == "" {
		where = ` WHERE ` + fold
	} else {
		where = ` WHERE ` + fold + ` AND ` + strings.TrimPrefix(where, " WHERE ")
	}
	query := `SELECT ts, request_id, session_id, protocol, method, path, tool, exposed,
		called_model, upstream_model, provider, agent, attempt, status, latency_ms, ttft_ms,
		request_size, response_size, turn_key, kind, input, output, cache_read, cache_creation, attempt_only
		FROM records r` + where + ` ORDER BY ts DESC, rowid DESC`
	if filter.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, filter.Limit)
	}
	rows, err := x.db.Query(query, args...)
	if err != nil {
		return nil, Facets{}, err
	}
	summaries := make([]Summary, 0)
	for rows.Next() {
		var s Summary
		var attemptOnly int
		if err := rows.Scan(
			&s.Ts, &s.RequestID, &s.SessionID, &s.Protocol, &s.Method, &s.Path, &s.Tool, &s.Exposed,
			&s.CalledModel, &s.UpstreamModel, &s.Provider, &s.Agent, &s.Attempt, &s.Status,
			&s.LatencyMs, &s.TTFTMs, &s.RequestSize, &s.ResponseSize, &s.TurnKey, &s.Kind,
			&s.Input, &s.Output, &s.CacheRead, &s.CacheCreation, &attemptOnly,
		); err != nil {
			_ = rows.Close()
			return nil, Facets{}, err
		}
		s.AttemptOnly = attemptOnly != 0
		if !filter.UsageOnly {
			s.Input, s.Output, s.CacheRead, s.CacheCreation = 0, 0, 0, 0
		}
		summaries = append(summaries, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, Facets{}, err
	}
	_ = rows.Close()

	summaries, err = x.attachFailedHops(summaries)
	if err != nil {
		return nil, Facets{}, err
	}
	facets, err := x.queryFacets(filter.Kind)
	if err != nil {
		return nil, Facets{}, err
	}
	return summaries, facets, nil
}

func (x *Index) attachFailedHops(summaries []Summary) ([]Summary, error) {
	committedIdx := make(map[string]int, len(summaries))
	seenLeg := make(map[string]int)
	legHops := make(map[int][]Summary)
	out := summaries[:0]
	for i := range summaries {
		if !summaries[i].AttemptOnly {
			committedIdx[summaries[i].RequestID] = len(out)
			out = append(out, summaries[i])
			continue
		}
		if idx, dup := seenLeg[summaries[i].RequestID]; dup {
			legHops[idx] = append(legHops[idx], summaries[i])
			continue
		}
		seenLeg[summaries[i].RequestID] = len(out)
		out = append(out, summaries[i])
	}
	for idx, older := range legHops {
		out[idx].FailedHops = sortedHops(older)
	}
	ids := make([]string, 0, len(committedIdx))
	for id := range committedIdx {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for start := 0; start < len(ids); start += 500 {
		end := min(start+500, len(ids))
		chunk := ids[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := x.db.Query(`SELECT request_id, provider, status, attempt, latency_ms, ts
			FROM records WHERE attempt_only = 1 AND request_id IN (`+placeholders[:len(placeholders)-1]+`)
			ORDER BY rowid`, args...)
		if err != nil {
			return nil, err
		}
		byID := make(map[string][]Summary, len(chunk))
		for rows.Next() {
			var s Summary
			if err := rows.Scan(&s.RequestID, &s.Provider, &s.Status, &s.Attempt, &s.LatencyMs, &s.Ts); err != nil {
				_ = rows.Close()
				return nil, err
			}
			byID[s.RequestID] = append(byID[s.RequestID], s)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		for id, hops := range byID {
			out[committedIdx[id]].FailedHops = sortedHops(hops)
		}
	}
	return out, nil
}

func sortedHops(legs []Summary) []FailedHop {
	sorted := append([]Summary(nil), legs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Attempt != sorted[j].Attempt {
			return sorted[i].Attempt < sorted[j].Attempt
		}
		return sorted[i].Ts < sorted[j].Ts
	})
	hops := make([]FailedHop, len(sorted))
	for i, leg := range sorted {
		hops[i] = FailedHop{Provider: leg.Provider, Status: leg.Status, Attempt: leg.Attempt, LatencyMs: leg.LatencyMs}
	}
	return hops
}

func (x *Index) queryFacets(kind string) (Facets, error) {
	clauses := []string{`attempt_only = 0`}
	switch kind {
	case "mcp":
		clauses = append(clauses, `kind = 'mcp'`)
	case "llm":
		clauses = append(clauses, `kind = ''`)
	}
	rows, err := x.db.Query(`SELECT DISTINCT provider, exposed, called_model, agent FROM records WHERE ` + strings.Join(clauses, ` AND `))
	if err != nil {
		return Facets{}, err
	}
	defer func() { _ = rows.Close() }()
	providers, models, agents := map[string]bool{}, map[string]bool{}, map[string]bool{}
	byProvider := map[string]map[string]bool{}
	for rows.Next() {
		var provider, exposed, called, agent string
		if err := rows.Scan(&provider, &exposed, &called, &agent); err != nil {
			return Facets{}, err
		}
		model := exposed
		if model == "" {
			model = called
		}
		if provider != "" {
			p := facetProviderName(provider)
			providers[p] = true
			if model != "" {
				if byProvider[p] == nil {
					byProvider[p] = map[string]bool{}
				}
				byProvider[p][model] = true
			}
		}
		if model != "" {
			models[model] = true
		}
		if agent != "" {
			agents[agent] = true
		}
	}
	if err := rows.Err(); err != nil {
		return Facets{}, err
	}
	pm := make(map[string][]string, len(byProvider))
	for p, ms := range byProvider {
		pm[p] = sortedKeys(ms)
	}
	return Facets{
		Providers:      sortedKeys(providers),
		Models:         sortedKeys(models),
		Agents:         sortedKeys(agents),
		ProviderModels: pm,
	}, nil
}

// Detail returns the full records (bodies included) for one request id via
// direct (file, offset, length) seek.
func (x *Index) Detail(requestID string) ([]Record, error) {
	return x.Records(Filter{RequestID: requestID, Limit: indexDetailLimit})
}

// Records returns full records (bodies included) matching filter newest-first.
func (x *Index) Records(filter Filter) ([]Record, error) {
	where, args := filterSQL(filter)
	query := `SELECT file, "offset", length FROM records` + where + ` ORDER BY ts DESC, rowid DESC`
	if filter.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, filter.Limit)
	}
	rows, err := x.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	type loc struct {
		file           string
		offset, length int64
	}
	var locs []loc
	for rows.Next() {
		var l loc
		if err := rows.Scan(&l.file, &l.offset, &l.length); err != nil {
			_ = rows.Close()
			return nil, err
		}
		locs = append(locs, l)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	records := make([]Record, 0, len(locs))
	for _, l := range locs {
		rec, err := x.readRecordAt(l.file, l.offset, l.length)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				_ = x.DeleteFile(l.file)
				continue
			}
			return nil, err
		}
		records = append(records, rec)
	}
	return records, nil
}

func (x *Index) readRecordAt(file string, offset, length int64) (Record, error) {
	handle, err := os.Open(filepath.Join(x.dir, file))
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = handle.Close() }()
	buf := make([]byte, length)
	if _, err := handle.ReadAt(buf, offset); err != nil {
		return Record{}, err
	}
	var rec Record
	if err := json.Unmarshal(bytes.TrimSpace(buf), &rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// ---- Session & API-key aggregations ----

const sessionAggregateGroupsSQL = `SELECT r.session_id, MIN(r.ts), MAX(r.ts), r.provider,
	COALESCE(NULLIF(r.upstream_model, ''), r.called_model) AS model,
	NULLIF(r.agent, '') AS agent,
	COUNT(*), SUM(CASE WHEN r.status >= 400 THEN 1 ELSE 0 END),
	SUM(r.input), SUM(r.output), SUM(r.cache_read), SUM(r.cache_creation),
	MAX(r.ts_ms)
	FROM records r
	WHERE r.session_id != '' AND r.attempt_only = 0 AND r.kind = ''`

type sessionRecency struct {
	ms int64
	ts string
}

func (r sessionRecency) after(o sessionRecency) bool {
	if r.ms != o.ms {
		return r.ms > o.ms
	}
	return r.ts > o.ts
}

func recencyOrder(seen map[string]sessionRecency) []string {
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if seen[out[i]].ms != seen[out[j]].ms {
			return seen[out[i]].ms > seen[out[j]].ms
		}
		if seen[out[i]].ts != seen[out[j]].ts {
			return seen[out[i]].ts > seen[out[j]].ts
		}
		return out[i] < out[j]
	})
	return out
}

type sessionModelKey struct{ provider, model string }

type sessionAggState struct {
	requests, errors int
	usage            Usage
	firstTs, lastTs  string
	byModel          map[sessionModelKey]Usage
	provSeen         map[string]sessionRecency
	agentSeen        map[string]sessionRecency
}

func (s *sessionAggState) render(id string, costOf func(provider, model string, usage Usage) float64) SessionSummary {
	out := SessionSummary{
		SessionID: id,
		FirstTs:   s.firstTs,
		LastTs:    s.lastTs,
		Requests:  s.requests,
		Errors:    s.errors,
		Usage:     s.usage,
		Providers: recencyOrder(s.provSeen),
		Agents:    recencyOrder(s.agentSeen),
	}
	modelSeen := map[string]bool{}
	keys := make([]sessionModelKey, 0, len(s.byModel))
	for mk := range s.byModel {
		keys = append(keys, mk)
		if mk.model != "" && !modelSeen[mk.model] {
			modelSeen[mk.model] = true
			out.Models = append(out.Models, mk.model)
		}
	}
	sort.Strings(out.Models)
	if costOf != nil {
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].provider != keys[j].provider {
				return keys[i].provider < keys[j].provider
			}
			return keys[i].model < keys[j].model
		})
		for _, mk := range keys {
			out.CostUSD += costOf(mk.provider, mk.model, s.byModel[mk])
		}
	}
	return out
}

// SessionSummaries returns exact per-session aggregates ranked by last activity.
func (x *Index) SessionSummaries(limit int, costOf func(provider, model string, usage Usage) float64) ([]SessionSummary, error) {
	if limit <= 0 {
		states, err := x.scanSessionAggStates(x.db.Query(sessionAggregateGroupsSQL + ` GROUP BY r.session_id, r.provider, model, agent`))
		if err != nil {
			return nil, err
		}
		out := make([]SessionSummary, 0, len(states))
		for id, s := range states {
			out = append(out, s.render(id, costOf))
		}
		sort.Slice(out, func(i, j int) bool { return out[i].LastTs > out[j].LastTs })
		return out, nil
	}
	ids, err := x.rankRecentSessions(limit)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []SessionSummary{}, nil
	}
	placeholders := strings.Repeat("?,", len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	states, err := x.scanSessionAggStates(x.db.Query(
		sessionAggregateGroupsSQL+` AND r.session_id IN (`+placeholders[:len(placeholders)-1]+`) GROUP BY r.session_id, r.provider, model, agent`,
		args...,
	))
	if err != nil {
		return nil, err
	}
	out := make([]SessionSummary, 0, len(ids))
	for _, id := range ids {
		if st := states[id]; st != nil {
			out = append(out, st.render(id, costOf))
		}
	}
	return out, nil
}

func (x *Index) rankRecentSessions(limit int) ([]string, error) {
	rows, err := x.db.Query(`SELECT session_id FROM records
		WHERE attempt_only = 0 AND kind = '' AND session_id != ''
		ORDER BY ts DESC LIMIT ?`, sessionRankScanCap)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ids := make([]string, 0, limit)
	seen := make(map[string]bool, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		if len(ids) == limit {
			break
		}
	}
	return ids, rows.Err()
}

func (x *Index) scanSessionAggStates(rows *sql.Rows, err error) (map[string]*sessionAggState, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	bySession := map[string]*sessionAggState{}
	for rows.Next() {
		var (
			sessionID, firstTs, lastTs, provider, model string
			agent                                       sql.NullString
			requests, errs                              int64
			input, output, cacheRead, cacheCreation     int64
			lastMs                                      int64
		)
		if err := rows.Scan(
			&sessionID, &firstTs, &lastTs, &provider, &model, &agent,
			&requests, &errs, &input, &output, &cacheRead, &cacheCreation, &lastMs,
		); err != nil {
			return nil, err
		}
		s := bySession[sessionID]
		if s == nil {
			s = &sessionAggState{
				firstTs:   firstTs,
				lastTs:    lastTs,
				byModel:   map[sessionModelKey]Usage{},
				provSeen:  map[string]sessionRecency{},
				agentSeen: map[string]sessionRecency{},
			}
			bySession[sessionID] = s
		}
		if firstTs < s.firstTs {
			s.firstTs = firstTs
		}
		if lastTs > s.lastTs {
			s.lastTs = lastTs
		}
		s.requests += int(requests)
		s.errors += int(errs)
		s.usage.Input += uint64(input)
		s.usage.Output += uint64(output)
		s.usage.CacheRead += uint64(cacheRead)
		s.usage.CacheCreation += uint64(cacheCreation)
		mk := sessionModelKey{provider: provider, model: model}
		u := s.byModel[mk]
		u.Input += uint64(input)
		u.Output += uint64(output)
		u.CacheRead += uint64(cacheRead)
		u.CacheCreation += uint64(cacheCreation)
		s.byModel[mk] = u
		last := sessionRecency{ms: lastMs, ts: lastTs}
		if provider != "" && last.after(s.provSeen[provider]) {
			s.provSeen[provider] = last
		}
		if agent.Valid && agent.String != "" && last.after(s.agentSeen[agent.String]) {
			s.agentSeen[agent.String] = last
		}
	}
	return bySession, rows.Err()
}

// KeyUsage aggregates per-forward-key usage over LLM records.
func (x *Index) KeyUsage(filter Filter, keyID string) ([]KeyUsageEntry, error) {
	if x == nil {
		return nil, nil
	}
	where := ` WHERE kind = '' AND attempt_only = 0 AND api_key != ''`
	var args []any
	if keyID != "" {
		where += ` AND api_key = ?`
		args = append(args, keyID)
	}
	if !filter.From.IsZero() {
		where += ` AND ts_ms > 0 AND ts_ms >= ?`
		args = append(args, filter.From.UnixMilli())
	}
	if !filter.To.IsZero() {
		where += ` AND ts_ms > 0 AND ts_ms <= ?`
		args = append(args, filter.To.UnixMilli())
	}
	rows, err := x.db.Query(`SELECT api_key, called_model, provider,
		COUNT(*) AS reqs, SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),
		COALESCE(SUM(input), 0), COALESCE(SUM(output), 0), MAX(ts_ms)
		FROM records`+where+` GROUP BY api_key, called_model, provider
		ORDER BY reqs DESC, called_model ASC, provider ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []KeyUsageEntry{}
	for rows.Next() {
		var e KeyUsageEntry
		if err := rows.Scan(&e.APIKeyID, &e.Model, &e.Provider, &e.Requests, &e.Failures, &e.Input, &e.Output, &e.LastUsedMs); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
