package requestlog

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
)

func TestBuildRecordPreservesFieldsAndExactHeaderAllowlist(t *testing.T) {
	const originalBody = "{\"model\":\"client-original\"}\n"
	const responseBody = "event: done\ndata: {}\n\n"
	timestamp := time.Date(2026, 7, 28, 9, 8, 7, 0, time.FixedZone("UTC+8", 8*60*60))
	header := make(http.Header)
	header.Set("Content-Type", "text/event-stream")
	header.Set("X-Request-Id", "upstream-rid")
	header.Set("Retry-After", "7")
	header.Set("Authorization", "Bearer must-not-leak")
	header.Set("Set-Cookie", "session=must-not-leak")
	header.Set("X-Api-Key", "must-not-leak")
	header.Set("X-Unlisted", "must-not-leak")

	logger := New(Options{Directory: t.TempDir(), MaxBodyBytes: 1 << 20})
	record := logger.BuildRecord(Input{
		Timestamp:         timestamp,
		StartedAt:         timestamp.Add(-77 * time.Millisecond),
		RequestID:         "shadow-primary-rid",
		SessionID:         "session-1",
		Protocol:          "anthropic",
		Method:            "POST",
		Path:              "/v1/messages",
		CalledModel:       "client-model",
		UpstreamModel:     "upstream-model",
		Exposed:           "route-model",
		Provider:          "provider-a",
		Agent:             "claude-code",
		Attempt:           2,
		Status:            201,
		RequestBody:       []byte(originalBody),
		ResponseBody:      []byte(responseBody),
		ResponseSize:      int64(len(responseBody)),
		ResponseHeader:    header,
		ResponseTruncated: false,
	})

	if record.Ts != "2026-07-28T01:08:07Z" {
		t.Errorf("Ts = %q, want UTC timestamp", record.Ts)
	}
	if !record.Shadow {
		t.Error("shadow- request id did not set Shadow")
	}
	if record.RequestID != "shadow-primary-rid" ||
		record.SessionID != "session-1" ||
		record.Protocol != "anthropic" ||
		record.Method != "POST" ||
		record.Path != "/v1/messages" ||
		record.CalledModel != "client-model" ||
		record.UpstreamModel != "upstream-model" ||
		record.Exposed != "route-model" ||
		record.Provider != "provider-a" ||
		record.Agent != "claude-code" {
		t.Errorf("string fields were not preserved: %+v", record)
	}
	if record.Attempt != 2 || record.Status != 201 || record.LatencyMs != 77 {
		t.Errorf("attempt/status/latency = %d/%d/%d, want 2/201/77",
			record.Attempt, record.Status, record.LatencyMs)
	}
	if record.RequestSize != len(originalBody) || record.RequestBody != originalBody {
		t.Errorf("request size/body = %d/%q, want %d/%q",
			record.RequestSize, record.RequestBody, len(originalBody), originalBody)
	}
	if record.ResponseSize != int64(len(responseBody)) || record.ResponseBody != responseBody {
		t.Errorf("response size/body = %d/%q, want %d/%q",
			record.ResponseSize, record.ResponseBody, len(responseBody), responseBody)
	}
	const wantHeaders = `{"content-type":"text/event-stream","retry-after":"7","x-request-id":"upstream-rid"}`
	if record.ResponseHeaders != wantHeaders {
		t.Errorf("ResponseHeaders = %s, want exact allowlist %s", record.ResponseHeaders, wantHeaders)
	}
	for _, secret := range []string{"authorization", "cookie", "api-key", "unlisted", "must-not-leak"} {
		if strings.Contains(strings.ToLower(record.ResponseHeaders), secret) {
			t.Errorf("ResponseHeaders leaked %q: %s", secret, record.ResponseHeaders)
		}
	}

	line, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(line, []byte{'\n'}) {
		t.Errorf("marshaled record contains a literal newline: %q", line)
	}
	if !bytes.Contains(line, []byte(`"agent":"claude-code"`)) {
		t.Errorf("marshaled record missing agent field: %q", line)
	}
}

func TestBuildRecordTruncationPreservesOriginalSizes(t *testing.T) {
	const maxBody = 8
	requestBody := []byte("0123456789ab")
	capturedResponse := []byte("abcdefgh")
	logger := New(Options{Directory: t.TempDir(), MaxBodyBytes: maxBody})
	record := logger.BuildRecord(Input{
		Timestamp:         time.Date(2026, 7, 28, 1, 2, 3, 0, time.UTC),
		RequestID:         "primary-rid",
		RequestBody:       requestBody,
		ResponseBody:      capturedResponse,
		ResponseSize:      99,
		ResponseTruncated: true,
	})

	if record.Shadow {
		t.Error("non-shadow request id set Shadow")
	}
	if record.RequestSize != len(requestBody) {
		t.Errorf("RequestSize = %d, want original size %d", record.RequestSize, len(requestBody))
	}
	if want := "01234567" + truncationMarker; record.RequestBody != want {
		t.Errorf("RequestBody = %q, want %q", record.RequestBody, want)
	}
	if record.ResponseSize != 99 {
		t.Errorf("ResponseSize = %d, want original total 99", record.ResponseSize)
	}
	if want := string(capturedResponse) + truncationMarker; record.ResponseBody != want {
		t.Errorf("ResponseBody = %q, want %q", record.ResponseBody, want)
	}
	if !record.RequestBodyTruncated() {
		t.Error("RequestBodyTruncated did not recognize the request marker")
	}
	if (Record{RequestBody: "prefix " + truncationMarker + " suffix"}).RequestBodyTruncated() ||
		(Record{RequestBody: "complete body"}).RequestBodyTruncated() {
		t.Error("RequestBodyTruncated accepted a non-suffix or complete body")
	}
}

func TestBuildRecordOmitsResponseHeadersWithoutAllowedFields(t *testing.T) {
	logger := New(Options{Directory: t.TempDir(), MaxBodyBytes: 1024})
	record := logger.BuildRecord(Input{
		Timestamp:      time.Date(2026, 7, 28, 1, 2, 3, 0, time.UTC),
		RequestID:      "rid",
		ResponseHeader: http.Header{"Authorization": {"Bearer secret"}, "Set-Cookie": {"secret=1"}},
	})
	if record.ResponseHeaders != "" {
		t.Errorf("ResponseHeaders = %q, want empty when no allowlisted fields exist", record.ResponseHeaders)
	}
}

// TestRecordTTFTRoundTrip pins the ttft_ms contract: written between
// latency_ms and request_size when set, absent for the pre-field records
// (0), and decoded back — the index and scan projections read the same tag.
func TestRecordTTFTRoundTrip(t *testing.T) {
	with := &Record{Ts: "2026-09-13T00:00:00Z", RequestID: "r1", Status: 200, LatencyMs: 1500, TTFTMs: 320, RequestSize: 10, ResponseSize: 5}
	line := string(appendRecordLine(nil, with))
	if needle := `"latency_ms":1500,"ttft_ms":320,"request_size":10`; !strings.Contains(line, needle) {
		t.Fatalf("ttft_ms must ride between latency_ms and request_size, got line %s", line)
	}
	var back Record
	if err := json.Unmarshal([]byte(line), &back); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if back.TTFTMs != 320 {
		t.Fatalf("ttft round-trip = %d, want 320", back.TTFTMs)
	}
	legacy := &Record{Ts: "2026-09-12T00:00:00Z", RequestID: "r2", Status: 200, LatencyMs: 100}
	line2 := string(appendRecordLine(nil, legacy))
	if strings.Contains(line2, "ttft_ms") {
		t.Fatalf("zero ttft must stay absent for pre-field records, got %s", line2)
	}
	// The list projection carries it through.
	if s := Summarize(*with); s.TTFTMs != 320 {
		t.Fatalf("Summarize ttft = %d, want 320", s.TTFTMs)
	}
}

// TestRecordKindRoundTrip pins the MCP traffic-class field: kind must flow
// from Input through BuildRecord and the hand-rolled JSONL encoder, and must
// stay absent (back-compat) for plain LLM records.
func TestRecordKindRoundTrip(t *testing.T) {
	logger := New(Options{Directory: t.TempDir(), MaxBodyBytes: 1 << 20})
	rec := logger.BuildRecord(Input{
		RequestID: "rid-mcp-1",
		Kind:      "mcp",
		Protocol:  "mcp",
		Method:    "tools/call",
		Path:      "/mcp/exa",
		Status:    200,
	})
	if rec.Kind != "mcp" {
		t.Fatalf("Kind = %q", rec.Kind)
	}
	line := appendRecordLine(nil, rec)
	var decoded Record
	if err := json.Unmarshal(line, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Kind != "mcp" {
		t.Fatalf("decoded Kind = %q (line: %s)", decoded.Kind, line)
	}
	// Back-compat: LLM records carry no kind member at all.
	plain := logger.BuildRecord(Input{RequestID: "rid-1", Protocol: "anthropic"})
	if plain.Kind != "" {
		t.Fatalf("plain Kind = %q", plain.Kind)
	}
	if bytes.Contains(appendRecordLine(nil, plain), []byte(`"kind"`)) {
		t.Fatal("kind leaked into LLM record line")
	}
}

// TestRecordToolRoundTrip pins the MCP tools/call name: tool must flow from
// Input through BuildRecord and the hand-rolled JSONL encoder into the
// Summary projection, and must stay absent (back-compat) for records
// without one.
func TestRecordToolRoundTrip(t *testing.T) {
	logger := New(Options{Directory: t.TempDir(), MaxBodyBytes: 1 << 20})
	rec := logger.BuildRecord(Input{
		RequestID: "rid-mcp-1",
		Kind:      "mcp",
		Protocol:  "mcp",
		Method:    "tools/call",
		Path:      "/mcp/exa",
		Tool:      "search_videos",
		Status:    200,
	})
	if rec.Tool != "search_videos" {
		t.Fatalf("Tool = %q", rec.Tool)
	}
	line := string(appendRecordLine(nil, rec))
	if needle := `"path":"/mcp/exa","tool":"search_videos"`; !strings.Contains(line, needle) {
		t.Fatalf("tool must ride right after path, got line %s", line)
	}
	var decoded Record
	if err := json.Unmarshal([]byte(line), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Tool != "search_videos" {
		t.Fatalf("decoded Tool = %q (line: %s)", decoded.Tool, line)
	}
	if s := Summarize(*rec); s.Tool != "search_videos" {
		t.Fatalf("Summarize Tool = %q, want search_videos", s.Tool)
	}
	// Back-compat: records without a tool (LLM traffic, protocol exchanges,
	// pre-field history) carry no tool member at all.
	plain := logger.BuildRecord(Input{RequestID: "rid-1", Protocol: "anthropic"})
	if bytes.Contains(appendRecordLine(nil, plain), []byte(`"tool"`)) {
		t.Fatal("tool leaked into a record without one")
	}
}

// TestRecordRoutingRoundTrip pins the routing decision field: it flows from
// Input through BuildRecord and the hand-rolled JSONL encoder, keeps the
// documented shape, and decodes back. Records without a policy decision omit
// the field entirely.
func TestRecordRoutingRoundTrip(t *testing.T) {
	logger := New(Options{Directory: t.TempDir(), MaxBodyBytes: 1 << 20})
	rec := logger.BuildRecord(Input{
		RequestID: "rid-routing-1",
		Protocol:  "anthropic",
		Status:    200,
		Routing: &configdomain.RoutingDecision{
			Source: "selector",
			Grade:  "flash",
			Selector: &configdomain.SelectorChoice{
				Choice:     "g0",
				Confidence: 0.62,
				Difficulty: 2,
				Enforced:   false,
				Err:        "timeout",
			},
			Latch: "grade:pro",
		},
	})
	if rec.Routing == nil {
		t.Fatal("Routing was dropped by BuildRecord")
	}
	line := string(appendRecordLine(nil, rec))
	wantOrder := `"source":"selector","grade":"flash","selector":{"choice":"g0","confidence":0.62,"difficulty":2,"enforced":false,"err":"timeout"},"latch":"grade:pro"`
	if !strings.Contains(line, wantOrder) {
		t.Fatalf("routing object ordering/fields mismatch:\n got %s\nwant substring %s", line, wantOrder)
	}
	var decoded Record
	if err := json.Unmarshal([]byte(line), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Routing == nil {
		t.Fatalf("decoded Routing = nil (line: %s)", line)
	}
	if decoded.Routing.Source != "selector" || decoded.Routing.Grade != "flash" || decoded.Routing.Latch != "grade:pro" {
		t.Fatalf("decoded routing metadata = %+v", decoded.Routing)
	}
	if decoded.Routing.Selector == nil || decoded.Routing.Selector.Choice != "g0" || decoded.Routing.Selector.Err != "timeout" {
		t.Fatalf("decoded selector = %+v", decoded.Routing.Selector)
	}
	// Back-compat: records without a routing decision carry no routing member.
	plain := logger.BuildRecord(Input{RequestID: "rid-1", Protocol: "anthropic"})
	if bytes.Contains(appendRecordLine(nil, plain), []byte(`"routing"`)) {
		t.Fatal("routing leaked into a record without one")
	}
}

// TestRecordUsagePersistedOnlyWhenResponseTruncated pins the truncated-response
// usage contract: BuildRecord persists Input.Usage ONLY when ResponseTruncated
// is true and non-zero, appendRecordLine stays byte-identical to json.Marshal,
// and EffectiveUsage prefers the persisted tuple over ExtractUsage on the
// truncated body.
func TestRecordUsagePersistedOnlyWhenResponseTruncated(t *testing.T) {
	logger := New(Options{Directory: t.TempDir(), MaxBodyBytes: 64})
	staleBody := []byte(`data: {"usage":{"prompt_tokens":9459,"completion_tokens":100}}` + "\n\n")
	live := Usage{Input: 243, Output: 32768, CacheRead: 9216, CacheCreation: 12}

	truncRec := logger.BuildRecord(Input{
		Timestamp:         time.Date(2026, 12, 2, 6, 4, 41, 0, time.UTC),
		RequestID:         "rid-trunc",
		Protocol:          "openai",
		Status:            200,
		ResponseBody:      staleBody,
		ResponseSize:      5522504,
		ResponseTruncated: true,
		Usage:             &live,
	})
	if truncRec.Usage == nil {
		t.Fatal("truncated record dropped live Usage")
	}
	gotLine := appendRecordLine(nil, truncRec)
	wantLine, err := json.Marshal(truncRec)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotLine, wantLine) {
		t.Fatalf("appendRecordLine != json.Marshal:\n got %s\nwant %s", gotLine, wantLine)
	}
	var decoded Record
	if err := json.Unmarshal(gotLine, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.EffectiveUsage(); got != live {
		t.Fatalf("decoded.EffectiveUsage() = %+v, want %+v", got, live)
	}

	// Untruncated records must NOT persist Usage even if supplied.
	untruncRec := logger.BuildRecord(Input{
		Timestamp:         time.Date(2026, 12, 2, 6, 4, 41, 0, time.UTC),
		RequestID:         "rid-full",
		Protocol:          "openai",
		Status:            200,
		ResponseBody:      staleBody,
		ResponseSize:      int64(len(staleBody)),
		ResponseTruncated: false,
		Usage:             &live,
	})
	if untruncRec.Usage != nil || bytes.Contains(appendRecordLine(nil, untruncRec), []byte(`"usage":`)) {
		t.Fatalf("untruncated record persisted Usage: %+v", untruncRec.Usage)
	}
	if got, want := untruncRec.EffectiveUsage(), (Usage{Input: 9459, Output: 100}); got != want {
		t.Fatalf("untruncated EffectiveUsage() = %+v, want %+v", got, want)
	}

	// Zero usage on a truncated record is also omitted.
	zero := Usage{}
	zeroRec := logger.BuildRecord(Input{
		RequestID:         "rid-zero",
		ResponseTruncated: true,
		Usage:             &zero,
	})
	if zeroRec.Usage != nil {
		t.Fatalf("zero usage on truncated record should be omitted, got %+v", zeroRec.Usage)
	}
}

// Attempt rows (non-committed failover legs) must round-trip their marker so
// consumers can exclude them from usage/session aggregates.
func TestBuildRecordAttemptOnly(t *testing.T) {
	rec := (&Logger{maxBodyBytes: 1 << 20}).BuildRecord(Input{
		RequestID: "r1", Provider: "aqp", Status: 429, AttemptOnly: true,
		Attempt: 0, APIKeyID: "k1",
	})
	if !rec.AttemptOnly {
		t.Fatal("BuildRecord dropped AttemptOnly")
	}
	var back Record
	if err := json.Unmarshal(appendRecordLine(nil, rec), &back); err != nil {
		t.Fatalf("round-trip: %v", err)
	}
	if !back.AttemptOnly {
		t.Fatal("attempt_only lost through the JSONL line")
	}
}

// The schedule note (request-aware reroute trace) must survive the JSONL line.
func TestBuildRecordScheduleNote(t *testing.T) {
	rec := (&Logger{maxBodyBytes: 1 << 20}).BuildRecord(Input{
		RequestID: "r2", Provider: "step-plan", Status: 200,
		Schedule: &ScheduleDecision{Source: "sticky", Note: "request-aware: dropped zhipu/glm-5.3: model metadata lacks image modality → cross-route step-plan/step-5-preview"},
	})
	var back Record
	if err := json.Unmarshal(appendRecordLine(nil, rec), &back); err != nil {
		t.Fatal(err)
	}
	if back.Schedule == nil || back.Schedule.Note == "" || !strings.Contains(back.Schedule.Note, "cross-route step-plan/step-5-preview") {
		t.Fatalf("schedule note lost: %+v", back.Schedule)
	}
}
