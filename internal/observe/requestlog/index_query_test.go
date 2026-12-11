package requestlog

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
)

func TestQueryIndexedMetadataFiltersAndStripsBodies(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC)
	records := []Record{
		{
			Ts: base.Add(-time.Minute).Format(time.RFC3339), RequestID: "alpha-old", Exposed: "alpha",
			Status: 200, ResponseBody: `{"usage":{"prompt_tokens":99,"completion_tokens":99}}`,
		},
		{
			Ts: base.Format(time.RFC3339), RequestID: "alpha-1", Exposed: "alpha", Provider: "p",
			Status: 200, ResponseSize: 123, RequestBody: "secret request", ResponseBody: `{"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
			ResponseHeaders: "secret response header",
			Diagnostics:     []ConversionDiagnostic{{Code: "stop_dropped", Detail: "dropped"}},
			Routing:         &configdomain.RoutingDecision{Source: "band", Grade: "cheap"},
		},
		{
			Ts: base.Add(time.Minute).Format(time.RFC3339), RequestID: "beta", Exposed: "beta",
			Status: 200, ResponseBody: `{"usage":{"prompt_tokens":20,"completion_tokens":10}}`,
		},
		{
			Ts: base.Add(2 * time.Minute).Format(time.RFC3339), RequestID: "alpha-2", Exposed: "alpha",
			Status: 200, Usage: &RecordUsage{Input: 30, Output: 15},
		},
	}
	writeRecordFile(t, dir, "requests-20260925.log", records)
	indexer := newTestIndexer(t, dir)
	mustReconcile(t, indexer)

	got, err := QueryIndexedMetadata(dir, Filter{From: base, Exposed: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("QueryIndexedMetadata returned %d records, want 2: %+v", len(got), got)
	}
	if got[0].RequestID != "alpha-1" || got[1].RequestID != "alpha-2" {
		t.Fatalf("record order = [%s %s], want [alpha-1 alpha-2]", got[0].RequestID, got[1].RequestID)
	}
	if got[0].ParsedUsage != (Usage{Input: 10, Output: 5}) {
		t.Fatalf("alpha-1 usage = %+v, want index-parsed 10/5", got[0].ParsedUsage)
	}
	if got[1].ParsedUsage != (Usage{Input: 30, Output: 15}) {
		t.Fatalf("alpha-2 usage = %+v, want persisted 30/15", got[1].ParsedUsage)
	}
	if len(got[0].Diagnostics) != 1 || got[0].Diagnostics[0].Code != "stop_dropped" {
		t.Fatalf("alpha-1 diagnostics = %+v, want stop_dropped", got[0].Diagnostics)
	}
	if got[0].Routing == nil || got[0].Routing.Grade != "cheap" {
		t.Fatalf("alpha-1 routing = %+v, want cheap grade", got[0].Routing)
	}
	for i, record := range got {
		if record.RequestBody != "" || record.ResponseBody != "" || record.ResponseHeaders != "" {
			t.Fatalf("record %d retained body/header data: %+v", i, record)
		}
	}

	// The new exact Exposed filter has identical membership on the scan path;
	// only the ordering differs (scan is newest-first, index query is oldest-first).
	scanned, err := QueryRecords(dir, Filter{From: base, Exposed: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(scanned) != 2 || scanned[0].RequestID != "alpha-2" || scanned[1].RequestID != "alpha-1" {
		t.Fatalf("scan Exposed filter = %+v, want alpha-2/alpha-1 newest-first", scanned)
	}
}

func TestQueryIndexedMetadataFailsClosedWhenRawRecordIsUnreadable(t *testing.T) {
	dir := t.TempDir()
	record := Record{
		Ts: "2026-09-25T00:00:00Z", RequestID: "alpha", Exposed: "alpha", Status: 200,
		Diagnostics: []ConversionDiagnostic{{Code: "upstream_error"}},
	}
	writeRecordFile(t, dir, "requests-20260925.log", []Record{record})
	indexer := newTestIndexer(t, dir)
	mustReconcile(t, indexer)
	if err := os.Remove(filepath.Join(dir, "requests-20260925.log")); err != nil {
		t.Fatal(err)
	}

	_, err := QueryIndexedMetadata(dir, Filter{Exposed: "alpha"})
	if err == nil || !IsIndexQueryError(err) {
		t.Fatalf("QueryIndexedMetadata error = %v, want an index query error for the missing raw record", err)
	}
}
