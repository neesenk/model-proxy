package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	sonic "github.com/bytedance/sonic"
	"github.com/bytedance/sonic/ast"
)

type wireSSEEvent struct {
	event string
	data  string
}

type rawWireSSEEvent struct {
	event string
	data  []byte
}

// WantsStream reads the single top-level "stream" boolean. It runs on
// EVERY forwarded request, so a full map unmarshal here used to dominate the
// forward path's allocations (~49KB/op on the WithMap benchmark — every
// messages/tools value boxed). SearchByPath locates the one key without
// materializing the rest of the body. Semantics match the old
// `root["stream"] == true`: only a literal boolean true counts.
//
// The search reads the body in place (sonic's []byte entry point converts
// without copying): a string(body) conversion copied the whole — often
// multi-MB — request on every forwarded attempt. ValidateJSON is the
// NewSearcher default, kept explicitly.
func WantsStream(body []byte) bool {
	node, err := sonic.GetWithOptions(body, ast.SearchOptions{ValidateJSON: true}, "stream")
	if err != nil {
		return false
	}
	// node.Bool() coerces ("true", 1 -> true); the old map-unmarshal semantics
	// accepted only a literal boolean true, so compare the node TYPE instead
	// (TypeSafe: Node.Type is deprecated as not concurrent-safe).
	return node.TypeSafe() == ast.V_TRUE
}

func parseWireSSE(raw []byte) ([]wireSSEEvent, error) {
	rawEvents, err := parseRawWireSSEWithWarn(raw, true)
	if err != nil {
		return nil, err
	}
	out := make([]wireSSEEvent, len(rawEvents))
	for i, e := range rawEvents {
		out[i] = wireSSEEvent{event: e.event, data: string(e.data)}
	}
	return out, nil
}

var (
	sseDataPrefix  = []byte("data:")
	sseEventPrefix = []byte("event:")
	sseDoneLiteral = []byte("[DONE]")
	jsonNullBytes  = []byte("null")
)

func parseRawWireSSEWithWarn(raw []byte, warn bool) ([]rawWireSSEEvent, error) {
	var out []rawWireSSEEvent
	event := ""
	var pend []byte
	var pendMulti []byte
	dataLines := 0
	var pendEvents []string // populated only for multi-line frames
	dispatch := func() {
		data := pend
		if dataLines > 1 {
			data = pendMulti
		}
		out = appendRecoveredWireSSEFrames(out, rawWireSSEEvent{event: event, data: data}, dataLines > 1, pendEvents, warn)
		pend = nil
		pendMulti = nil
		dataLines = 0
		pendEvents = pendEvents[:0]
	}
	for rest := raw; len(rest) > 0; {
		line := rest
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			rest = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		switch {
		case bytes.HasPrefix(line, sseDataPrefix):
			content := bytes.TrimSpace(line[len(sseDataPrefix):])
			switch dataLines {
			case 0:
				pend = content
				pendEvents = append(pendEvents[:0], event)
			case 1:
				pendMulti = make([]byte, 0, len(pend)+1+len(content))
				pendMulti = append(pendMulti, pend...)
				pendMulti = append(pendMulti, '\n')
				pendMulti = append(pendMulti, content...)
				pendEvents = append(pendEvents, event)
			default:
				pendMulti = append(pendMulti, '\n')
				pendMulti = append(pendMulti, content...)
				pendEvents = append(pendEvents, event)
			}
			dataLines++
		case len(line) == 0:
			// Blank line dispatches the folded frame (multi-line data joins
			// with "\n" per the SSE spec) and closes its event scope.
			if dataLines > 0 {
				dispatch()
			}
			event = ""
		case bytes.HasPrefix(line, sseEventPrefix):
			event = string(bytes.TrimSpace(line[len(sseEventPrefix):]))
		}
	}
	// A trailing frame without its final blank line still dispatches.
	if dataLines > 0 {
		dispatch()
	}
	return out, nil
}

// appendRecoveredWireSSEFrames gives the aggregation path the same per-data-line
// recovery the streaming readers get from parseFoldedSSEFrames. A
// spec-compliant folded frame validates as one payload and passes through
// untouched (without allocating a map[string]any); a non-compliant gateway that
// omits the blank line between frames folds several JSON payloads into one
// frame, which fails validation — retry each folded data line as its own frame
// (keeping the event: value current when that line was read) and, when warn is
// true (live protocol conversion), log via convertWarn. Offline log compaction
// (AggregateSSEQuiet) passes warn=false so truncated streams do not emit
// spurious [convert] WARN lines or consume the process-wide dedup slot. A
// recovered literal "[DONE]" line is an explicit terminator: later lines of
// the same folded frame are not processed.
func appendRecoveredWireSSEFrames(dst []rawWireSSEEvent, frame rawWireSSEEvent, multiLine bool, dataEvents []string, warn bool) []rawWireSSEEvent {
	if bytes.Equal(frame.data, sseDoneLiteral) {
		return append(dst, frame)
	}
	// Single-line frame with warn=false cannot split and cannot warn; skip the
	// redundant validation pass and let the aggregator unmarshal once.
	if !multiLine && !warn {
		return append(dst, frame)
	}
	if sonic.Valid(frame.data) {
		return append(dst, frame)
	}
	if !multiLine {
		if warn {
			convertWarn("dropping unparseable SSE data payload")
		}
		return append(dst, frame)
	}
	startLen := len(dst)
	lineIndex := 0
	for rest := frame.data; ; lineIndex++ {
		line := rest
		nl := bytes.IndexByte(rest, '\n')
		if nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		}
		event := foldedSSEFrameEvent(frame.event, dataEvents, lineIndex)
		if bytes.Equal(line, sseDoneLiteral) {
			dst = append(dst, rawWireSSEEvent{event: event, data: line})
			break
		}
		if sonic.Valid(line) {
			dst = append(dst, rawWireSSEEvent{event: event, data: line})
		}
		if nl < 0 {
			break
		}
	}
	recovered := len(dst) - startLen
	if recovered == 0 {
		if warn {
			convertWarn("dropping unparseable SSE data payload")
		}
		return append(dst, frame)
	}
	if warn {
		convertWarn(fmt.Sprintf("SSE frames merged by a non-spec gateway (missing blank line between frames); parsed %d frames individually", recovered))
	}
	return dst
}

func aggregateSSEToResponse(raw []byte, proto string) ([]byte, error) {
	return aggregateSSEToResponseWithWarn(raw, proto, true)
}

func aggregateSSEToResponseWithWarn(raw []byte, proto string, warn bool) ([]byte, error) {
	events, err := parseRawWireSSEWithWarn(raw, warn)
	if err != nil {
		return nil, err
	}
	switch proto {
	case "responses":
		return aggregateResponsesSSE(events)
	case "openai":
		return aggregateChatSSE(events)
	case "anthropic":
		return aggregateAnthropicSSE(events)
	default:
		return nil, fmt.Errorf("unsupported client protocol %q", proto)
	}
}

func aggregateResponsesSSE(events []rawWireSSEEvent) ([]byte, error) {
	var response map[string]any
	var items []any
	var text strings.Builder
	terminal := false
	for _, event := range events {
		if bytes.Equal(event.data, sseDoneLiteral) {
			continue
		}
		var payload map[string]any
		if sonic.Unmarshal(event.data, &payload) != nil {
			continue
		}
		typ := firstNonEmpty(strOpt(payload["type"]), event.event)
		switch typ {
		case "response.created":
			if response == nil {
				response = asMap(payload["response"])
			}
		case "response.output_item.done":
			if item := asMap(payload["item"]); item != nil {
				items = append(items, item)
			}
		case "response.output_text.delta":
			text.WriteString(strOpt(payload["delta"]))
		case "response.completed", "response.incomplete":
			response = asMap(payload["response"])
			terminal = true
			// A terminal EVENT can still carry a failure (status failed/
			// cancelled or a non-null error) — fail closed like the streaming
			// converters instead of aggregating a clean response around it.
			if st := strOpt(response["status"]); st == "failed" || st == "cancelled" || asMap(response["error"]) != nil {
				emsg, etype := responsesErrorOf(payload)
				return nil, fmt.Errorf("responses stream terminal event carries a failure (%s: %s)", etype, emsg)
			}
		case "response.failed", "response.cancelled", "error":
			return nil, fmt.Errorf("responses stream terminated with %s", typ)
		}
	}
	if !terminal || response == nil {
		return nil, fmt.Errorf("responses stream ended without a terminal response")
	}
	if len(items) == 0 {
		if existing, ok := response["output"].([]any); ok {
			items = existing
		}
	}
	if len(items) == 0 && text.Len() > 0 {
		items = []any{map[string]any{
			"type": "message", "role": "assistant", "status": "completed",
			"content": []map[string]any{{"type": "output_text", "text": text.String()}},
		}}
	}
	response["object"] = "response"
	response["output"] = items
	return sonic.Marshal(response)
}

type chatSSEChunk struct {
	ID                string          `json:"id"`
	Model             string          `json:"model"`
	Created           json.RawMessage `json:"created"`
	SystemFingerprint string          `json:"system_fingerprint"`
	Usage             json.RawMessage `json:"usage"`
	Error             json.RawMessage `json:"error"`
	Choices           []chatSSEChoice `json:"choices"`
}

type chatSSEChoice struct {
	FinishReason json.RawMessage `json:"finish_reason"`
	Delta        struct {
		Content          string            `json:"content"`
		ReasoningContent string            `json:"reasoning_content"`
		ToolCalls        []chatSSEToolCall `json:"tool_calls"`
	} `json:"delta"`
}

type chatSSEToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatSSEToolAccum struct {
	id   string
	name string
	args strings.Builder
}

func nonNullRaw(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, jsonNullBytes)
}

func aggregateChatSSE(events []rawWireSSEEvent) ([]byte, error) {
	out := map[string]any{"object": "chat.completion"}
	message := map[string]any{"role": "assistant"}
	var content, reasoning strings.Builder
	var tools map[int]*chatSSEToolAccum
	var finish json.RawMessage
	var chunk chatSSEChunk
	for _, event := range events {
		if bytes.Equal(event.data, sseDoneLiteral) {
			continue
		}
		chunk = chatSSEChunk{}
		if sonic.Unmarshal(event.data, &chunk) != nil {
			// One field of an unexpected JSON type must not discard the whole
			// chunk (its finish_reason/usage/tool_calls): fall back to a
			// lenient map decode that skips only the odd field.
			if !chatChunkLenient(event.data, &chunk) {
				continue
			}
		}
		if nonNullRaw(chunk.Error) {
			// Object AND string forms ({"error":"rate limited"}): either way the
			// stream terminated with an upstream error — never aggregate a
			// "successful" response around it.
			return nil, fmt.Errorf("chat stream terminated with an error")
		}
		if chunk.ID != "" {
			out["id"] = chunk.ID
		}
		if chunk.Model != "" {
			out["model"] = chunk.Model
		}
		if nonNullRaw(chunk.Created) {
			out["created"] = chunk.Created
		}
		if chunk.SystemFingerprint != "" {
			out["system_fingerprint"] = chunk.SystemFingerprint
		}
		if nonNullRaw(chunk.Usage) {
			out["usage"] = chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := &chunk.Choices[0]
		if nonNullRaw(choice.FinishReason) {
			finish = choice.FinishReason
		}
		content.WriteString(choice.Delta.Content)
		reasoning.WriteString(choice.Delta.ReasoningContent)
		for i := range choice.Delta.ToolCalls {
			tc := &choice.Delta.ToolCalls[i]
			if tools == nil {
				tools = map[int]*chatSSEToolAccum{}
			}
			current := tools[tc.Index]
			if current == nil {
				current = &chatSSEToolAccum{}
				tools[tc.Index] = current
			}
			if tc.ID != "" {
				current.id = tc.ID
			}
			if tc.Function.Name != "" {
				current.name = tc.Function.Name
			}
			current.args.WriteString(tc.Function.Arguments)
		}
	}
	if content.Len() > 0 {
		message["content"] = content.String()
	} else {
		message["content"] = nil
	}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(tools) > 0 {
		indexes := make([]int, 0, len(tools))
		for index := range tools {
			indexes = append(indexes, index)
		}
		sort.Ints(indexes)
		calls := make([]map[string]any, 0, len(indexes))
		for _, index := range indexes {
			t := tools[index]
			fn := map[string]any{"arguments": t.args.String()}
			if t.name != "" {
				fn["name"] = t.name
			}
			call := map[string]any{"type": "function", "function": fn}
			if t.id != "" {
				call["id"] = t.id
			}
			calls = append(calls, call)
		}
		message["tool_calls"] = calls
	}
	if len(finish) == 0 {
		return nil, fmt.Errorf("chat stream ended without finish_reason")
	}
	out["choices"] = []map[string]any{{"index": 0, "message": message, "finish_reason": finish}}
	return sonic.Marshal(out)
}

// chatChunkLenient fills chunk from a map decode of data, keeping every field
// whose JSON type matches and skipping the rest. false when data is not a
// JSON object at all.
func chatChunkLenient(data []byte, chunk *chatSSEChunk) bool {
	var payload map[string]any
	if sonic.Unmarshal(data, &payload) != nil || payload == nil {
		return false
	}
	*chunk = chatSSEChunk{}
	rawOf := func(v any) json.RawMessage {
		if v == nil {
			return nil
		}
		b, err := sonic.Marshal(v)
		if err != nil {
			return nil
		}
		return b
	}
	chunk.ID = strOpt(payload["id"])
	chunk.Model = strOpt(payload["model"])
	chunk.Created = rawOf(payload["created"])
	chunk.SystemFingerprint = strOpt(payload["system_fingerprint"])
	chunk.Usage = rawOf(payload["usage"])
	chunk.Error = rawOf(payload["error"])
	choices := anySlice(payload["choices"])
	if len(choices) == 0 {
		return true
	}
	choice := asMap(choices[0])
	chunk.Choices = make([]chatSSEChoice, 1)
	c := &chunk.Choices[0]
	c.FinishReason = rawOf(choice["finish_reason"])
	delta := asMap(choice["delta"])
	c.Delta.Content = strOpt(delta["content"])
	c.Delta.ReasoningContent = strOpt(delta["reasoning_content"])
	for _, rawCall := range anySlice(delta["tool_calls"]) {
		call := asMap(rawCall)
		if call == nil {
			continue
		}
		var tc chatSSEToolCall
		tc.Index = intOf(call["index"])
		tc.ID = strOpt(call["id"])
		fn := asMap(call["function"])
		tc.Function.Name = strOpt(fn["name"])
		tc.Function.Arguments = strOpt(fn["arguments"])
		c.Delta.ToolCalls = append(c.Delta.ToolCalls, tc)
	}
	return true
}

type anthropicDeltaEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`
}

// anthropicDeltaLenient fills ev from a map decode, skipping fields of an
// unexpected JSON type instead of dropping the whole delta event.
func anthropicDeltaLenient(data []byte, ev *anthropicDeltaEvent) bool {
	var payload map[string]any
	if sonic.Unmarshal(data, &payload) != nil || payload == nil {
		return false
	}
	*ev = anthropicDeltaEvent{}
	ev.Type = strOpt(payload["type"])
	ev.Index = intOf(payload["index"])
	delta := asMap(payload["delta"])
	ev.Delta.Type = strOpt(delta["type"])
	ev.Delta.Text = strOpt(delta["text"])
	ev.Delta.Thinking = strOpt(delta["thinking"])
	ev.Delta.Signature = strOpt(delta["signature"])
	ev.Delta.PartialJSON = strOpt(delta["partial_json"])
	return true
}

func aggregateAnthropicSSE(events []rawWireSSEEvent) ([]byte, error) {
	var message map[string]any
	blocks := map[int]map[string]any{}
	textBufs := map[int]*strings.Builder{}
	thinkBufs := map[int]*strings.Builder{}
	sigBufs := map[int]*strings.Builder{}
	jsonBufs := map[int]*strings.Builder{}
	builderFor := func(m map[int]*strings.Builder, idx int, seed string) *strings.Builder {
		b := m[idx]
		if b == nil {
			b = &strings.Builder{}
			if seed != "" {
				b.WriteString(seed)
			}
			m[idx] = b
		}
		return b
	}
	blockAt := func(idx int) map[string]any {
		block := blocks[idx]
		if block == nil {
			block = map[string]any{}
			blocks[idx] = block
		}
		return block
	}
	terminal := false
	for _, event := range events {
		// Fast path for the 99% hot event: content_block_delta avoids map[string]any.
		if event.event == "content_block_delta" || bytes.Contains(event.data, []byte(`"content_block_delta"`)) {
			var ev anthropicDeltaEvent
			if sonic.Unmarshal(event.data, &ev) != nil && !anthropicDeltaLenient(event.data, &ev) {
				continue
			}
			if firstNonEmpty(ev.Type, event.event) == "content_block_delta" {
				block := blockAt(ev.Index)
				switch ev.Delta.Type {
				case "text_delta":
					block["type"] = "text"
					builderFor(textBufs, ev.Index, strOpt(block["text"])).WriteString(ev.Delta.Text)
				case "thinking_delta":
					block["type"] = "thinking"
					builderFor(thinkBufs, ev.Index, strOpt(block["thinking"])).WriteString(ev.Delta.Thinking)
				case "signature_delta":
					block["signature"] = strOpt(block["signature"])
					builderFor(sigBufs, ev.Index, strOpt(block["signature"])).WriteString(ev.Delta.Signature)
				case "input_json_delta":
					builderFor(jsonBufs, ev.Index, "").WriteString(ev.Delta.PartialJSON)
				}
				continue
			}
		}
		var payload map[string]any
		if sonic.Unmarshal(event.data, &payload) != nil {
			continue
		}
		typ := firstNonEmpty(strOpt(payload["type"]), event.event)
		switch typ {
		case "message_start":
			message = asMap(payload["message"])
		case "content_block_start":
			// A start with a missing/null content_block must still leave a
			// non-nil block: the delta write-back below assigns into it.
			block := asMap(payload["content_block"])
			if block == nil {
				block = map[string]any{}
			}
			blocks[intOf(payload["index"])] = block
		case "content_block_stop":
			index := intOf(payload["index"])
			if b := jsonBufs[index]; b != nil && b.Len() > 0 {
				blockAt(index)["input"] = parseToolArgs(b.String(), nil)
			}
		case "message_delta":
			if message == nil {
				message = map[string]any{}
			}
			for key, value := range asMap(payload["delta"]) {
				message[key] = value
			}
			if usage := asMap(payload["usage"]); usage != nil {
				base := asMap(message["usage"])
				if base == nil {
					base = map[string]any{}
				}
				for key, value := range usage {
					base[key] = value
				}
				message["usage"] = base
			}
		case "message_stop":
			terminal = true
		case "error":
			return nil, fmt.Errorf("anthropic stream terminated with an error")
		}
	}
	if !terminal || message == nil {
		return nil, fmt.Errorf("anthropic stream ended without message_stop")
	}
	for idx, b := range textBufs {
		blockAt(idx)["text"] = b.String()
	}
	for idx, b := range thinkBufs {
		blockAt(idx)["thinking"] = b.String()
	}
	for idx, b := range sigBufs {
		blockAt(idx)["signature"] = b.String()
	}
	indexes := make([]int, 0, len(blocks))
	for index := range blocks {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	content := make([]map[string]any, 0, len(indexes))
	for _, index := range indexes {
		content = append(content, blocks[index])
	}
	message["type"] = "message"
	message["role"] = "assistant"
	message["content"] = content
	return sonic.Marshal(message)
}

func responseToSSE(body []byte, proto string) ([]byte, error) {
	var root map[string]any
	if err := sonic.Unmarshal(body, &root); err != nil {
		return nil, err
	}
	switch proto {
	case "responses":
		return responsesJSONToSSE(root)
	case "openai":
		return chatJSONToSSE(root)
	case "anthropic":
		return anthropicJSONToSSE(root)
	default:
		return nil, fmt.Errorf("unsupported client protocol %q", proto)
	}
}

func emitWireSSE(out *bytes.Buffer, event string, payload any) {
	data, _ := sonic.Marshal(payload)
	if event != "" {
		fmt.Fprintf(out, "event: %s\n", event)
	}
	fmt.Fprintf(out, "data: %s\n\n", data)
}

func responsesJSONToSSE(root map[string]any) ([]byte, error) {
	var out bytes.Buffer
	// Real Responses upstreams stamp every frame with an incrementing
	// sequence_number from 0; strict SDK parsing requires it.
	seq := 0
	emit := func(event string, payload map[string]any) {
		payload["sequence_number"] = seq
		seq++
		emitWireSSE(&out, event, payload)
	}
	status := strOpt(root["status"])
	event := "response.completed"
	if status == "incomplete" {
		event = "response.incomplete"
	} else if status == "failed" || status == "cancelled" {
		return nil, fmt.Errorf("cannot synthesize success SSE from response status %s", status)
	}
	if _, ok := root["created_at"]; !ok {
		// Responses wire contract: Unix seconds as a number (strongly-typed
		// SDKs parse int64; an RFC3339 string would fail the whole frame).
		// Backfill BEFORE building response.created so both terminal and
		// created snapshots carry it.
		root["created_at"] = time.Now().Unix()
	}
	created := cloneMap(root)
	created["status"] = "in_progress"
	delete(created, "output")
	emit("response.created", map[string]any{"type": "response.created", "response": created})
	for index, raw := range anySlice(root["output"]) {
		item := asMap(raw)
		added := cloneMap(item)
		added["status"] = "in_progress"
		switch strOpt(item["type"]) {
		case "message":
			added["content"] = []any{}
		case "function_call":
			added["arguments"] = ""
		case "reasoning":
			added["summary"] = []any{}
		}
		emit("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": index, "item": added,
		})
		switch strOpt(item["type"]) {
		case "message":
			for contentIndex, rawPart := range anySlice(item["content"]) {
				part := asMap(rawPart)
				if strOpt(part["type"]) != "output_text" {
					continue
				}
				emit("response.content_part.added", map[string]any{
					"type": "response.content_part.added", "output_index": index, "content_index": contentIndex,
					"item_id": item["id"],
					"part":    map[string]any{"type": "output_text", "text": ""},
				})
				emit("response.output_text.delta", map[string]any{
					"type": "response.output_text.delta", "output_index": index, "content_index": contentIndex,
					"item_id": item["id"], "delta": strOpt(part["text"]),
				})
				emit("response.output_text.done", map[string]any{
					"type": "response.output_text.done", "output_index": index, "content_index": contentIndex,
					"item_id": item["id"], "text": strOpt(part["text"]),
				})
				emit("response.content_part.done", map[string]any{
					"type": "response.content_part.done", "output_index": index, "content_index": contentIndex,
					"item_id": item["id"], "part": part,
				})
			}
		case "function_call":
			args := firstNonEmpty(strOpt(item["arguments"]), "{}")
			emit("response.function_call_arguments.delta", map[string]any{
				"type": "response.function_call_arguments.delta", "output_index": index,
				"item_id": item["id"], "delta": args,
			})
			emit("response.function_call_arguments.done", map[string]any{
				"type": "response.function_call_arguments.done", "output_index": index,
				"item_id": item["id"], "arguments": args,
			})
		case "reasoning":
			for summaryIndex, rawSummary := range anySlice(item["summary"]) {
				summary := asMap(rawSummary)
				text := strOpt(summary["text"])
				emit("response.reasoning_summary_part.added", map[string]any{
					"type": "response.reasoning_summary_part.added", "output_index": index,
					"item_id": item["id"], "summary_index": summaryIndex,
					"part": map[string]any{"type": "summary_text", "text": ""},
				})
				emit("response.reasoning_summary_text.delta", map[string]any{
					"type": "response.reasoning_summary_text.delta", "output_index": index,
					"item_id": item["id"], "summary_index": summaryIndex, "delta": text,
				})
				emit("response.reasoning_summary_text.done", map[string]any{
					"type": "response.reasoning_summary_text.done", "output_index": index,
					"item_id": item["id"], "summary_index": summaryIndex, "text": text,
				})
				emit("response.reasoning_summary_part.done", map[string]any{
					"type": "response.reasoning_summary_part.done", "output_index": index,
					"item_id": item["id"], "summary_index": summaryIndex,
					"part": map[string]any{"type": "summary_text", "text": text},
				})
			}
		}
		emit("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": index, "item": item,
		})
	}
	emit(event, map[string]any{"type": event, "response": root})
	return out.Bytes(), nil
}

func chatJSONToSSE(root map[string]any) ([]byte, error) {
	choices := anySlice(root["choices"])
	if len(choices) == 0 {
		return nil, fmt.Errorf("chat response has no choices")
	}
	choice := asMap(choices[0])
	message := asMap(choice["message"])
	// created is a required field of chat.completion.chunk (strict SDKs such
	// as openai-python validate it on every chunk): prefer the non-stream
	// response's own value and fall back to now, like the streaming
	// converters' stream-start constant.
	created := intOf(root["created"])
	if created == 0 {
		created = int(time.Now().Unix())
	}
	base := map[string]any{"id": root["id"], "object": "chat.completion.chunk", "model": root["model"], "created": created}
	delta := cloneMap(message)
	delete(delta, "role")
	emitWireSSEBuffer := func(payload map[string]any) []byte {
		data, _ := sonic.Marshal(payload)
		return append([]byte("data: "), append(data, []byte("\n\n")...)...)
	}
	var out bytes.Buffer
	first := cloneMap(base)
	first["choices"] = []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}}
	out.Write(emitWireSSEBuffer(first))
	if len(delta) > 0 {
		chunk := cloneMap(base)
		chunk["choices"] = []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}}
		out.Write(emitWireSSEBuffer(chunk))
	}
	last := cloneMap(base)
	last["choices"] = []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": choice["finish_reason"]}}
	out.Write(emitWireSSEBuffer(last))
	// The spec-shaped terminal usage chunk (include_usage): an extra chunk
	// before [DONE] whose choices is an empty array — the same shape the
	// streaming converters emit; the finish chunk carries only finish_reason.
	if root["usage"] != nil {
		usage := cloneMap(base)
		usage["choices"] = []any{}
		usage["usage"] = root["usage"]
		out.Write(emitWireSSEBuffer(usage))
	}
	out.WriteString("data: [DONE]\n\n")
	return out.Bytes(), nil
}

func anthropicJSONToSSE(root map[string]any) ([]byte, error) {
	var out bytes.Buffer
	start := cloneMap(root)
	start["content"] = []any{}
	start["stop_reason"] = nil
	emitWireSSE(&out, "message_start", map[string]any{"type": "message_start", "message": start})
	for index, raw := range anySlice(root["content"]) {
		block := asMap(raw)
		startBlock := cloneMap(block)
		var delta map[string]any
		switch strOpt(block["type"]) {
		case "text":
			startBlock["text"] = ""
			delta = map[string]any{"type": "text_delta", "text": strOpt(block["text"])}
		case "thinking":
			startBlock["thinking"] = ""
			delete(startBlock, "signature")
			delta = map[string]any{"type": "thinking_delta", "thinking": strOpt(block["thinking"])}
		case "tool_use":
			startBlock["input"] = map[string]any{}
			encoded, _ := sonic.Marshal(block["input"])
			delta = map[string]any{"type": "input_json_delta", "partial_json": string(encoded)}
		}
		emitWireSSE(&out, "content_block_start", map[string]any{
			"type": "content_block_start", "index": index, "content_block": startBlock,
		})
		if delta != nil {
			emitWireSSE(&out, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": index, "delta": delta,
			})
		}
		if signature := strOpt(block["signature"]); signature != "" {
			emitWireSSE(&out, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "signature_delta", "signature": signature},
			})
		}
		emitWireSSE(&out, "content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
	}
	messageDelta := map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": root["stop_reason"], "stop_sequence": root["stop_sequence"]},
	}
	if root["usage"] != nil {
		// Anthropic's streaming contract carries usage (with output_tokens) on
		// message_delta; when the source JSON lacks it, omit the key entirely
		// rather than emitting a null.
		messageDelta["usage"] = root["usage"]
	}
	emitWireSSE(&out, "message_delta", messageDelta)
	emitWireSSE(&out, "message_stop", map[string]any{"type": "message_stop"})
	return out.Bytes(), nil
}

func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for key, value := range src {
		out[key] = value
	}
	return out
}
