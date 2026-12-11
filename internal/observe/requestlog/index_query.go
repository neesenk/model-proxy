package requestlog

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// IsIndexQueryError reports whether err happened after the read-only index was
// opened. Offline callers use it to keep query failures distinct from open
// failures in their user-facing diagnostics.
func IsIndexQueryError(err error) bool {
	var target *indexQueryError
	return errors.As(err, &target)
}

type indexQueryError struct{ err error }

func (e *indexQueryError) Error() string { return e.err.Error() }
func (e *indexQueryError) Unwrap() error { return e.err }

func queryIndexError(err error) error {
	return &indexQueryError{err: err}
}

// QueryIndexedMetadata serves an offline, index-only metadata query. It keeps
// the SQLite schema and JSONL seek coordinates inside the requestlog owner;
// callers such as the CLI routing report receive records with diagnostics and
// routing decisions but without request/response bodies or headers. ParsedUsage
// comes from the index projection, including the persisted full-stream tuple
// used when a response body was truncated.
//
// Unlike the web query APIs, this function never falls back to a directory
// scan: a missing or corrupt index is an error for the offline caller to
// report. The database is opened read-only and no background task is started.
func QueryIndexedMetadata(dir string, filter Filter) ([]Record, error) {
	path := filepath.Join(dir, indexFileName)
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("request log index: %w", err)
	}
	db, err := openIndexDBReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	reader := &Indexer{dir: dir, db: db}
	return reader.queryIndexedMetadata(filter)
}

func openIndexDBReadOnly(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open request log index: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping request log index: %w", err)
	}
	return db, nil
}

type indexedMetadataLocation struct {
	file   string
	offset int64
	length int64
	usage  Usage
}

func (x *Indexer) queryIndexedMetadata(filter Filter) ([]Record, error) {
	where, args := filterSQL(filter)
	query := `SELECT file, "offset", length, input, output, cache_read, cache_creation
		FROM records` + where + ` ORDER BY ts_ms ASC, rowid ASC`
	rows, err := x.db.Query(query, args...)
	if err != nil {
		return nil, queryIndexError(err)
	}
	var locations []indexedMetadataLocation
	for rows.Next() {
		var loc indexedMetadataLocation
		if err := rows.Scan(&loc.file, &loc.offset, &loc.length, &loc.usage.Input, &loc.usage.Output, &loc.usage.CacheRead, &loc.usage.CacheCreation); err != nil {
			_ = rows.Close()
			return nil, queryIndexError(err)
		}
		locations = append(locations, loc)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, queryIndexError(err)
	}
	_ = rows.Close()

	records := make([]Record, 0, len(locations))
	for _, loc := range locations {
		record, err := x.readRecordAt(loc.file, loc.offset, loc.length)
		if err != nil {
			return nil, queryIndexError(err)
		}
		record.RequestBody = ""
		record.ResponseBody = ""
		record.ResponseHeaders = ""
		record.ParsedUsage = loc.usage
		records = append(records, record)
	}
	return records, nil
}
