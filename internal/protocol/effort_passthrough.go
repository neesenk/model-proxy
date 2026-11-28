package protocol

// chatReasoningEffortKey is the chat-completions member whose top-level
// string value MapChatReasoningEffort maps.
const chatReasoningEffortKey = "reasoning_effort"

// MapChatReasoningEffort rewrites the top-level chat-completions
// `reasoning_effort` string through enum (canonical level → vendor value) on a
// body that is otherwise forwarded byte-for-byte.
//
// It serves same-protocol passthrough to a chat endpoint whose
// reasoning_effort field is pass-through but restricted to a narrower vendor
// enum (step-plan low|medium|high). Such an endpoint silently ignores every
// out-of-enum value rather than mapping it: on 2026-11-28, 54 requests that
// asked for "none" reached it verbatim and came back with default-effort
// reasoning (~6.8K reasoning tokens each) while the same profile already
// mapped Responses-origin efforts to the vendor's "low".
//
// Only the value token of the FIRST top-level member is replaced, with the
// splice walk's contract (locateTopLevelStringValue: escaped key spellings
// count as the key, nothing after the member is examined); every other byte
// is preserved. The input slice is returned as-is (mapped=false) when nothing
// is rewritten: absent key, non-string value, a value outside enum, or a
// value that maps to itself. Values enum does not know stay verbatim — a
// chat-native client talking to its own vendor may be sending a
// vendor-specific level on purpose.
func MapChatReasoningEffort(body []byte, enum map[string]string) ([]byte, bool) {
	if len(enum) == 0 || !mayHoldJSONKey(body, `"reasoning_effort"`) {
		return body, false
	}
	start, end, ok := locateTopLevelStringValue(body, chatReasoningEffortKey)
	if !ok {
		return body, false
	}
	raw := string(body[start+1 : end-1])
	mapped, known := enum[raw]
	if !known || mapped == raw {
		return body, false
	}
	out := spliceJSONStringValue(body, start, end, mapped)
	if out == nil {
		return body, false
	}
	return out, true
}
