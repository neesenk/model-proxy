package protocol

import (
	"encoding/json"
	"io"
	"strings"
)

// Protocol identifies one supported wire protocol.
type Protocol string

const (
	Anthropic Protocol = "anthropic"
	OpenAI    Protocol = "openai"
	Responses Protocol = "responses"
	Decisions Protocol = "decisions"
)

// Parse validates a wire protocol name against the closed set.
func Parse(value string) (Protocol, bool) {
	switch p := Protocol(value); p {
	case Anthropic, OpenAI, Responses, Decisions:
		return p, true
	default:
		return "", false
	}
}

// ForPath identifies the protocol implied by an inbound API path.
func ForPath(path string) Protocol {
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		return Anthropic
	case strings.HasPrefix(path, "/v1/chat/completions"):
		return OpenAI
	case strings.HasPrefix(path, "/v1/responses"):
		return Responses
	case strings.HasPrefix(path, "/v1/decisions"):
		return Decisions
	default:
		return ""
	}
}

// NeedsConversion reports whether two known, distinct protocols need a codec.
func NeedsConversion(client, backend Protocol) bool {
	return needsConversion(string(client), string(backend))
}

// BackendPath returns the upstream path for a backend protocol.
func BackendPath(backend Protocol) string {
	return backendPath(string(backend))
}

// ReasoningDialect selects the target Chat API's reasoning-effort shape.
type ReasoningDialect string

const (
	ReasoningEffort         ReasoningDialect = "reasoning_effort"
	ReasoningThinking       ReasoningDialect = "thinking"
	ReasoningEnableThinking ReasoningDialect = "enable_thinking"
	ReasoningOpenRouter     ReasoningDialect = "openrouter"
)

// RequestOptions carries target-specific conversion behavior supplied by the
// transport. The protocol package deliberately has no provider dependency.
type RequestOptions struct {
	ImageOK          bool
	ReasoningDialect ReasoningDialect
	// ReasoningEffortEnum maps canonical effort levels
	// (minimal|low|medium|high|xhigh|max, and "none" where the vendor
	// expresses off as an enum value) to the vendor-accepted string for the
	// target chat endpoint. nil = the endpoint has no level knob beyond the
	// ReasoningDialect switch. Applies to every dialect: as an addition on
	// top of the thinking/enable_thinking switch, or as the mapping table for
	// the pass-through reasoning_effort field when the vendor enum is
	// narrower than the canonical ladder (step-plan). Plain data threaded
	// from provider.ChatEffortProfile — the protocol package has no provider
	// dependency.
	ReasoningEffortEnum map[string]string
	// ReasoningEffortOnly emits ReasoningEffortEnum INSTEAD of the thinking
	// switch (kimi-k3 rejects thinking+reasoning_effort together).
	ReasoningEffortOnly bool
	CodexShaping        bool
	// Diag, when set, collects the conversion's structured diagnostics
	// (lossy-but-degraded mappings with stable codes). See diagnostics.go.
	Diag *Diagnostics
	// StrictLossy refuses the conversion when any lossy diagnostic fires —
	// the target is skipped (capability-scanner semantics) instead of
	// silently degrading request content.
	StrictLossy bool
}

// ConvertRequestWithOptions converts a request using target-specific options.
func ConvertRequestWithOptions(body []byte, client, backend Protocol, opts RequestOptions) ([]byte, error) {
	return convertRequestFor(body, string(client), string(backend), opts)
}

// ResponseContext is opaque request-derived context needed to restore
// Responses namespace and custom-tool shapes in the reverse direction.
type ResponseContext struct {
	value r2cCtx
}

// NewResponseContext derives reverse-conversion context from the original
// client request.
func NewResponseContext(client, backend Protocol, originalBody []byte) ResponseContext {
	return ResponseContext{value: r2cCtxFor(string(client), string(backend), originalBody)}
}

// ConvertResponse converts a non-streaming backend response to the client
// protocol.
func ConvertResponse(body []byte, client, backend Protocol, context ResponseContext) ([]byte, error) {
	return convertResponseNS(body, string(client), string(backend), context.value)
}

// ConvertSSE wraps a backend SSE reader with the selected reverse converter.
func ConvertSSE(reader io.Reader, client, backend Protocol, model string, context ResponseContext) io.Reader {
	return convertSSEReaderNS(reader, string(client), string(backend), model, context.value)
}

// ConvertErrorResponse converts an upstream HTTP error envelope to the client
// protocol.
func ConvertErrorResponse(body []byte, client, backend Protocol, status int) ([]byte, error) {
	return convertErrorResponse(body, string(client), string(backend), status)
}

// AggregateSSE folds a complete captured SSE stream into a JSON response.
func AggregateSSE(raw []byte, proto Protocol) ([]byte, error) {
	return aggregateSSEToResponse(raw, string(proto))
}

// AggregateSSEQuiet is AggregateSSE without emitting process-wide conversion
// warnings, for best-effort offline callers (request_log.aggregate_streams)
// that routinely encounter truncated streams and must neither log spurious
// [convert] WARN lines nor consume the live converter's dedup slots.
func AggregateSSEQuiet(raw []byte, proto Protocol) ([]byte, error) {
	return aggregateSSEToResponseWithWarn(raw, string(proto), false)
}

// ResponseToSSE expands a non-streaming JSON response into its protocol's SSE
// event sequence.
func ResponseToSSE(body []byte, proto Protocol) ([]byte, error) {
	return responseToSSE(body, string(proto))
}

// ExtractResponseText returns assistant-visible text from a non-streaming
// response. Responses
// has its own output-item walk; the other protocols share the legacy
// Anthropic-content-then-Chat-string fallback.
func ExtractResponseText(body []byte, proto Protocol) string {
	if proto == Responses {
		var root map[string]any
		if json.Unmarshal(body, &root) != nil {
			return ""
		}
		var out strings.Builder
		for _, item := range responsesOutputItems(root) {
			if strOpt(item["type"]) != "message" {
				continue
			}
			for _, raw := range anySlice(item["content"]) {
				part := asMap(raw)
				switch strOpt(part["type"]) {
				case "output_text", "text":
					out.WriteString(responsesTextWithCitationLinks(part))
				case "refusal":
					out.WriteString(strOpt(part["refusal"]))
				}
			}
		}
		return out.String()
	}

	var root struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &root) != nil {
		return ""
	}
	var out strings.Builder
	for _, block := range root.Content {
		if block.Type == "text" {
			out.WriteString(block.Text)
		}
	}
	if out.Len() > 0 {
		return out.String()
	}
	if len(root.Choices) > 0 {
		var text string
		if json.Unmarshal(root.Choices[0].Message.Content, &text) == nil {
			return text
		}
	}
	return ""
}

// ResponsesStateCaptureLimit bounds a captured response body before state
// extraction.
const ResponsesStateCaptureLimit = 2 << 20
