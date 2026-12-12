package requestlog

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestAppendRecordLineMatchesJSONMarshal pins the hand-rolled line encoder to
// the reference encoding/json output: the JSONL bytes must stay identical,
// including HTML escaping, control characters, invalid UTF-8 and U+2028/2029.
func TestAppendRecordLineMatchesJSONMarshal(t *testing.T) {
	tricky := []string{
		"",
		"plain ascii",
		"quote \" backslash \\ slash /",
		"<html>&amp;</html>",
		"line\nbreak\rtab\there",
		"null\x00byte\x1fcontrol",
		"valid unicode: héllo 世界",
		"line\u2028separator\u2029here",
		"invalid utf8: \xff\xfe\x80",
		"del \x7f char",
		strings.Repeat("y", 4096),
	}
	var records []*Record
	for i, s := range tricky {
		records = append(records, &Record{
			Ts:              "2026-08-16T10:00:00Z",
			RequestID:       fmt.Sprintf("rid-%d", i),
			SessionID:       s,
			Protocol:        "anthropic",
			Method:          "POST",
			Path:            "/v1/messages",
			CalledModel:     s,
			UpstreamModel:   "upstream-model",
			Exposed:         "route-model",
			Provider:        "provider-a",
			Attempt:         i,
			Status:          200 + i,
			LatencyMs:       int64(i * 7),
			RequestSize:     len(s),
			ResponseSize:    int64(len(s) * 2),
			RequestBody:     s,
			ResponseBody:    s,
			ResponseHeaders: map[bool]string{true: `{"content-type":"application/json"}`, false: ""}[i%3 == 0],
		})
	}
	// Diagnostics encode through the hand-rolled path too.
	records = append(records, &Record{
		Ts: "2026-08-16T10:00:00Z", RequestID: "rid-diag", SessionID: "s",
		Diagnostics: []ConversionDiagnostic{{Code: "stop_dropped", Detail: "dropping stop"}},
	})
	// Profile encodes through the hand-rolled path: full projection with all
	// role buckets, and a zero-role projection (roles must still appear as an
	// empty object to match encoding/json's struct handling).
	records = append(records, &Record{
		Ts: "2026-08-16T10:00:00Z", RequestID: "rid-profile", SessionID: "s",
		Profile: &RequestProfile{
			EstimatedTokens: 1234, Image: true, Tools: true, FollowUp: true,
			Roles: RoleCounts{System: 1, User: 5, Assistant: 4, Tool: 7},
		},
	})
	records = append(records, &Record{
		Ts: "2026-08-16T10:00:00Z", RequestID: "rid-profile-zero", SessionID: "s",
		Profile: &RequestProfile{EstimatedTokens: 10},
	})
	// response_aggregated is written right after response_body when set.
	records = append(records, &Record{
		Ts: "2026-08-16T10:00:00Z", RequestID: "rid-aggregated", SessionID: "s",
		ResponseBody: `{"object":"chat.completion"}`, ResponseAggregated: true,
		ResponseHeaders: `{"content-type":"text/event-stream"}`,
	})
	// TurnKey is written between response_headers and diagnostics when present.
	records = append(records, &Record{
		Ts: "2026-08-16T10:00:00Z", RequestID: "rid-turn", SessionID: "s", TurnKey: "0123456789abcdef",
	})
	// Tool (MCP tools/call name) is written right after path when present.
	records = append(records, &Record{
		Ts: "2026-08-16T10:00:00Z", RequestID: "rid-tool", SessionID: "s", Kind: "mcp",
		Method: "tools/call", Path: "/mcp/exa", Tool: tricky[2],
	})
	for i, rec := range records {
		want, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal record %d: %v", i, err)
		}
		got := appendRecordLine(nil, rec)
		if string(got) == string(want) {
			continue
		}
		// encoding/json's byte form for invalid UTF-8 is toolchain-dependent
		// (Go 1.26 wrote \ufffd escapes; 1.27 writes raw U+FFFD bytes) while
		// the hand-rolled encoder is fixed. Only allow the semantic fallback
		// when the record actually contains invalid UTF-8; all valid UTF-8
		// records must remain byte-exact.
		if recordIsValidUTF8(rec) {
			t.Errorf("record %d (valid UTF-8) byte mismatch:\n got %q\nwant %q", i, got, want)
			continue
		}
		var gotRec, wantRec Record
		if uerr := json.Unmarshal(got, &gotRec); uerr != nil {
			t.Errorf("record %d: hand-rolled output is not valid JSON: %v\n got %q", i, uerr, got)
			continue
		}
		if uerr := json.Unmarshal(want, &wantRec); uerr != nil {
			t.Fatalf("record %d: reference unmarshal: %v", i, uerr)
		}
		if !reflect.DeepEqual(gotRec, wantRec) {
			t.Errorf("record %d:\n got %q\nwant %q", i, got, want)
		}
	}
}

func recordIsValidUTF8(r *Record) bool {
	for _, s := range []string{
		r.Ts, r.RequestID, r.SessionID, r.Agent, r.Protocol, r.Kind, r.Method,
		r.Path, r.Tool, r.CalledModel, r.UpstreamModel, r.Exposed, r.Provider,
		r.APIKeyID, r.RequestBody, r.ResponseBody, r.ResponseHeaders, r.TurnKey,
	} {
		if !utf8.ValidString(s) {
			return false
		}
	}
	return true
}

// TestAppendRecordLineReusesBuffer verifies encoding onto a retained buffer
// (the fileWriter steady state) leaves no residue from previous rows.
func TestAppendRecordLineReusesBuffer(t *testing.T) {
	buffer := appendRecordLine(nil, &Record{Ts: "t", RequestID: "long-first-record-id", RequestBody: strings.Repeat("x", 1024)})
	small := &Record{Ts: "t2", RequestID: "r"}
	got := appendRecordLine(buffer[:0], small)
	want, err := json.Marshal(small)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("reused buffer row = %q, want %q", got, want)
	}
}
