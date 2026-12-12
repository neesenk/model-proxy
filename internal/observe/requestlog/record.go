package requestlog

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Usage is the four-bucket token tuple persisted with a request-log record and
// consumed by session/key usage queries.
type Usage struct {
	Input         uint64
	Output        uint64
	CacheRead     uint64
	CacheCreation uint64
}

// RecordUsage is the snake_case JSON representation of Usage on a JSONL Record.
type RecordUsage struct {
	Input         uint64 `json:"input,omitempty"`
	Output        uint64 `json:"output,omitempty"`
	CacheRead     uint64 `json:"cache_read,omitempty"`
	CacheCreation uint64 `json:"cache_creation,omitempty"`
}

// Record is one line in the JSONL request log.
type Record struct {
	Ts                 string                 `json:"ts"`
	AttemptOnly        bool                   `json:"attempt_only,omitempty"`
	Kind               string                 `json:"kind,omitempty"`
	RequestID          string                 `json:"request_id"`
	SessionID          string                 `json:"session_id"`
	Protocol           string                 `json:"protocol"`
	Method             string                 `json:"method"`
	Path               string                 `json:"path"`
	Tool               string                 `json:"tool,omitempty"`
	CalledModel        string                 `json:"called_model"`
	UpstreamModel      string                 `json:"upstream_model"`
	Exposed            string                 `json:"exposed"`
	Provider           string                 `json:"provider"`
	Agent              string                 `json:"agent"`
	APIKeyID           string                 `json:"api_key,omitempty"`
	Attempt            int                    `json:"attempt"`
	Status             int                    `json:"status"`
	LatencyMs          int64                  `json:"latency_ms"`
	TTFTMs             int64                  `json:"ttft_ms,omitempty"`
	RequestSize        int                    `json:"request_size"`
	ResponseSize       int64                  `json:"response_size"`
	RequestBody        string                 `json:"request_body"`
	ResponseBody       string                 `json:"response_body"`
	ResponseAggregated bool                   `json:"response_aggregated,omitempty"`
	ResponseHeaders    string                 `json:"response_headers,omitempty"`
	TurnKey            string                 `json:"turn_key,omitempty"`
	Diagnostics        []ConversionDiagnostic `json:"diagnostics,omitempty"`
	Schedule           *ScheduleDecision      `json:"schedule,omitempty"`
	Profile            *RequestProfile        `json:"profile,omitempty"`
	Usage              *RecordUsage           `json:"usage,omitempty"`

	// responseTruncated tracks whether capture hit max_body_bytes; never
	// serialized (incomplete streams are not aggregated).
	responseTruncated bool
	// turnKeyPending defers ComputeTurnKey off the HTTP handler goroutine into
	// the logger's background writer when RequestBody was kept untruncated.
	turnKeyPending bool
}

// EffectiveUsage returns the record's persisted token usage (zero when absent).
func (r Record) EffectiveUsage() Usage {
	if r.Usage == nil {
		return Usage{}
	}
	return Usage{
		Input:         r.Usage.Input,
		Output:        r.Usage.Output,
		CacheRead:     r.Usage.CacheRead,
		CacheCreation: r.Usage.CacheCreation,
	}
}

// ConversionDiagnostic is the log projection of one conversion diagnostic.
type ConversionDiagnostic struct {
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// ScheduleDecision captures which scheduling engine produced a pass's try order.
type ScheduleDecision struct {
	Source string `json:"source"`
	Note   string `json:"note,omitempty"`
}

// RoleCounts is the persisted projection of message-role composition.
type RoleCounts struct {
	System    int `json:"system,omitempty"`
	User      int `json:"user,omitempty"`
	Assistant int `json:"assistant,omitempty"`
	Tool      int `json:"tool,omitempty"`
}

// RequestProfile is the request-derived routing profile persisted with the record.
type RequestProfile struct {
	EstimatedTokens int64      `json:"est_tokens"`
	Image           bool       `json:"image,omitempty"`
	Tools           bool       `json:"tools,omitempty"`
	FollowUp        bool       `json:"follow_up,omitempty"`
	Roles           RoleCounts `json:"roles"`
}

// Input contains detached request/response facts used to build a Record.
type Input struct {
	Timestamp         time.Time
	StartedAt         time.Time
	Kind              string
	RequestID         string
	SessionID         string
	Protocol          string
	Method            string
	Path              string
	Tool              string
	CalledModel       string
	UpstreamModel     string
	Exposed           string
	Provider          string
	Agent             string
	APIKeyID          string
	Attempt           int
	Status            int
	TTFTMilliseconds  int64
	AttemptOnly       bool
	RequestBody       []byte
	ResponseBody      []byte
	ResponseSize      int64
	ResponseTruncated bool
	ResponseHeader    http.Header
	Diagnostics       []ConversionDiagnostic
	Schedule          *ScheduleDecision
	Profile           *RequestProfile
	Usage             *Usage
}

const truncationMarker = "\n...[truncated by model-proxy request_log max_body_bytes]"

// RequestBodyTruncated reports whether this record is unsafe to replay.
func (r Record) RequestBodyTruncated() bool {
	return strings.HasSuffix(r.RequestBody, truncationMarker)
}

// BuildRecord creates one JSONL record from detached input.
func (l *Logger) BuildRecord(in Input) *Record {
	return l.buildRecord(in, true)
}

func (l *Logger) buildRecord(in Input, computeTurnKeyNow bool) *Record {
	now := in.Timestamp
	if now.IsZero() {
		now = time.Now()
	}
	latency := int64(0)
	if !in.StartedAt.IsZero() {
		latency = now.Sub(in.StartedAt).Milliseconds()
	}
	rec := &Record{
		Ts:              now.UTC().Format(time.RFC3339),
		Kind:            in.Kind,
		RequestID:       in.RequestID,
		SessionID:       in.SessionID,
		Protocol:        in.Protocol,
		Method:          in.Method,
		Path:            in.Path,
		Tool:            in.Tool,
		CalledModel:     in.CalledModel,
		UpstreamModel:   in.UpstreamModel,
		Exposed:         in.Exposed,
		Provider:        in.Provider,
		Agent:           in.Agent,
		APIKeyID:        in.APIKeyID,
		Attempt:         in.Attempt,
		AttemptOnly:     in.AttemptOnly,
		Status:          in.Status,
		LatencyMs:       latency,
		TTFTMs:          in.TTFTMilliseconds,
		ResponseSize:    in.ResponseSize,
		ResponseHeaders: responseHeaders(in.ResponseHeader),
		Diagnostics:     in.Diagnostics,
		Schedule:        in.Schedule,
		Profile:         in.Profile,
	}

	rec.RequestSize = len(in.RequestBody)
	reqTruncated := l != nil && l.maxBodyBytes > 0 && len(in.RequestBody) > l.maxBodyBytes
	if reqTruncated {
		rec.RequestBody = string(in.RequestBody[:l.maxBodyBytes]) + truncationMarker
	} else {
		rec.RequestBody = string(in.RequestBody)
	}
	rec.ResponseBody = string(in.ResponseBody)
	if in.ResponseTruncated {
		rec.ResponseBody += truncationMarker
		rec.responseTruncated = true
	}
	if in.Usage != nil && *in.Usage != (Usage{}) {
		rec.Usage = &RecordUsage{
			Input:         in.Usage.Input,
			Output:        in.Usage.Output,
			CacheRead:     in.Usage.CacheRead,
			CacheCreation: in.Usage.CacheCreation,
		}
	}
	if len(in.RequestBody) > 0 && len(in.RequestBody) <= maxTurnKeyBodyBytes {
		if computeTurnKeyNow || reqTruncated {
			rec.TurnKey = ComputeTurnKey(in.RequestBody)
		} else {
			rec.turnKeyPending = true
		}
	}
	return rec
}

func responseHeaders(header http.Header) string {
	if len(header) == 0 {
		return ""
	}
	allowed := map[string]string{}
	for _, name := range []string{"content-type", "x-request-id", "retry-after"} {
		if value := header.Get(name); value != "" {
			allowed[name] = value
		}
	}
	if len(allowed) == 0 {
		return ""
	}
	data, err := json.Marshal(allowed)
	if err != nil {
		return ""
	}
	return string(data)
}

// appendRecordLine appends the JSONL encoding of rec to dst without the
// trailing newline — Writer.WriteLine owns that newline.
func appendRecordLine(dst []byte, rec *Record) []byte {
	buf := bytes.NewBuffer(dst)
	if err := json.NewEncoder(buf).Encode(rec); err != nil {
		return dst
	}
	out := buf.Bytes()
	if len(out) > len(dst) && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out
}

// FailedHop is one folded failover leg's metadata.
type FailedHop struct {
	Provider  string `json:"provider"`
	Status    int    `json:"status"`
	Attempt   int    `json:"attempt"`
	LatencyMs int64  `json:"latency_ms"`
}

// Summary is the metadata-only list API projection.
type Summary struct {
	Ts            string      `json:"ts"`
	RequestID     string      `json:"request_id"`
	Kind          string      `json:"kind,omitempty"`
	SessionID     string      `json:"session_id"`
	Protocol      string      `json:"protocol"`
	Method        string      `json:"method"`
	Path          string      `json:"path"`
	Tool          string      `json:"tool,omitempty"`
	Exposed       string      `json:"exposed"`
	CalledModel   string      `json:"called_model"`
	UpstreamModel string      `json:"upstream_model"`
	Provider      string      `json:"provider"`
	Agent         string      `json:"agent"`
	Attempt       int         `json:"attempt"`
	Status        int         `json:"status"`
	LatencyMs     int64       `json:"latency_ms"`
	TTFTMs        int64       `json:"ttft_ms,omitempty"`
	RequestSize   int         `json:"request_size"`
	ResponseSize  int64       `json:"response_size"`
	Input         uint64      `json:"input,omitempty"`
	Output        uint64      `json:"output,omitempty"`
	CacheRead     uint64      `json:"cache_read,omitempty"`
	CacheCreation uint64      `json:"cache_creation,omitempty"`
	AttemptOnly   bool        `json:"attempt_only,omitempty"`
	FailedHops    []FailedHop `json:"failed_hops,omitempty"`
	TurnKey       string      `json:"turn_key,omitempty"`
}

// Summarize projects one full record to list-safe metadata.
func Summarize(record Record) Summary {
	u := record.EffectiveUsage()
	return Summary{
		Ts: record.Ts, RequestID: record.RequestID, Kind: record.Kind, SessionID: record.SessionID,
		Protocol: record.Protocol, Method: record.Method, Path: record.Path, Tool: record.Tool,
		Exposed: record.Exposed, CalledModel: record.CalledModel,
		UpstreamModel: record.UpstreamModel, Provider: record.Provider,
		Agent: record.Agent, Attempt: record.Attempt, Status: record.Status, LatencyMs: record.LatencyMs,
		TTFTMs: record.TTFTMs, RequestSize: record.RequestSize, ResponseSize: record.ResponseSize,
		Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheCreation: u.CacheCreation,
		AttemptOnly: record.AttemptOnly, TurnKey: record.TurnKey,
	}
}

// Filter narrows a request-log index query.
type Filter struct {
	Model      string
	Provider   string
	Agent      string
	Exposed    string
	Status     int
	ErrorsOnly bool
	RequestID  string
	Session    string
	Kind       string // "" = all, "mcp" = MCP only, "llm" = LLM only
	From       time.Time
	To         time.Time
	Limit      int
	UsageOnly  bool
}

// Facets are the distinct providers, models and agents observed in the index.
type Facets struct {
	Providers      []string            `json:"providers"`
	Models         []string            `json:"models"`
	Agents         []string            `json:"agents"`
	ProviderModels map[string][]string `json:"provider_models"`
}

// SessionSummary aggregates one client session's committed requests.
type SessionSummary struct {
	SessionID string   `json:"session_id"`
	FirstTs   string   `json:"first_ts"`
	LastTs    string   `json:"last_ts"`
	Requests  int      `json:"requests"`
	Errors    int      `json:"errors"`
	Providers []string `json:"providers"`
	Models    []string `json:"models"`
	Agents    []string `json:"agents"`
	Usage     Usage    `json:"usage"`
	CostUSD   float64  `json:"cost_usd"`
}

// KeyUsageEntry is one (api_key, model, provider) aggregation cell.
type KeyUsageEntry struct {
	APIKeyID   string `json:"api_key_id"`
	Model      string `json:"model"`
	Provider   string `json:"provider"`
	Requests   int64  `json:"requests"`
	Failures   int64  `json:"failures"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	LastUsedMs int64  `json:"last_used_ms"`
}

// PruneTarget names one rotated log file eligible for cleanup.
type PruneTarget struct {
	Name string
	Size int64
}

func facetProviderName(provider string) string {
	if i := strings.IndexByte(provider, '#'); i >= 0 {
		return provider[:i]
	}
	return provider
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
