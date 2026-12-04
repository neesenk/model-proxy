// stream_terminal_watch.go — same-protocol passthrough terminal watching.
//
// The streaming converters already fail closed on truncated upstream streams:
// each of the six conversion directions synthesizes a protocol-native
// terminal error when the upstream ends before its terminal sequence (see
// convert_stream.go, convert_responses_stream.go, convert_responses_stream_to.go).
// The same-protocol passthrough path used to be a raw byte copy, so an
// upstream that abandoned a generation mid-stream (observed live: zhipu
// dropping an anthropic SSE connection during the thinking phase) reached the
// client as a bare EOF — state-tracking clients (Anthropic SDKs, pi) hard-fail
// on the missing terminal, lenient ones (most OpenAI SDKs) silently accept a
// truncated answer.
//
// TerminalWatcher forwards upstream bytes UNTOUCHED while shadow-scanning SSE
// frame boundaries for the client protocol's terminal sequence:
//
//   - anthropic: message_stop (an upstream error event is also terminal)
//   - openai:    a non-empty finish_reason or a data: [DONE] delimiter
//   - responses: response.completed / response.incomplete / response.failed
//
// When the upstream body ends (EOF or a read error) without any terminal —
// after the stream has begun (at least one data: line), or before it began at
// all, which is the empty 200 — the watcher appends a
// synthesized protocol-native terminal error event BEFORE reporting the end:
// anthropic event: error, an openai error chunk (never a fake finish_reason
// and never [DONE] — the same fail-closed rule as the converters), responses
// response.failed. The messages deliberately use wording that agent clients
// classify as retryable provider errors (pi matches "stream ended before
// message_stop", "ended without", "stream ended before a terminal response
// event").
//
// A bare anthropic message_stop without a stop_reason (observed from a kimi
// upstream) is not a complete success sequence, but IS client-acceptable: the
// bytes are forwarded untouched and nothing is synthesized. (No consumer
// distinguishes the two since the response cache — the one gate that did —
// was removed; nothing here classifies completeness.)
package protocol

import (
	"bytes"
	"io"
	"strings"
	"unicode/utf8"

	sonic "github.com/bytedance/sonic"
)

// Synthesized terminal messages. The wording is a client-facing contract:
// agent clients (pi) retry provider errors by matching error-message
// patterns, so these must keep containing the substrings those patterns list.
const (
	watchAnthropicTruncated = "upstream stream ended before message_stop"
	watchOpenAITruncated    = "upstream stream ended without a terminal finish_reason"
	watchResponsesTruncated = "upstream stream ended before a terminal response event"
)

// Synthesized-event payload types. Structs (not maps): sonic does not sort
// map keys, so map-built events would serialize in a different key order on
// every call — these bytes are a client-facing contract and must be stable.
type watchAnthropicErrorEvent struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type watchOpenAIErrorChunk struct {
	Error struct {
		Code    *string `json:"code"`
		Message string  `json:"message"`
		Param   *string `json:"param"`
		Type    string  `json:"type"`
	} `json:"error"`
}

type watchResponsesFailedEvent struct {
	Type     string `json:"type"`
	Response struct {
		ID     string `json:"id"`
		Object string `json:"object"`
		Status string `json:"status"`
		Error  struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"response"`
}

// WatchStreamTerminal wraps a same-protocol streaming SSE body so a truncated
// upstream stream still reaches the client with a protocol-native terminal
// error instead of a bare EOF. The wrapped body must be the raw upstream
// stream (below any effects/recording wrappers): every byte the upstream sent
// is forwarded unchanged, and the synthesized terminal — appended only when
// the upstream ends without one — becomes part of the client-visible stream.
//
// deliverable reports whether bytes written to the client now can still reach
// it (the executor passes the liveness of the caller-owned request context).
// It only matters for a stream that never started — one the upstream ended
// before its first data: line. That stream is terminated fail-closed like any
// other (a bare empty 200 reads as a zero-chunk success to lenient clients;
// 2026-12-03: 30 of them in one day), but only while it is deliverable: once
// the caller left, nothing can be delivered and the exchange must stay
// exactly as the client saw it — nothing. A stream that did begin is
// terminated regardless of deliverable. deliverable must not be nil.
func WatchStreamTerminal(body io.ReadCloser, proto Protocol, deliverable func() bool) *TerminalWatcher {
	return &TerminalWatcher{body: body, proto: proto, deliverable: deliverable}
}

// ObserveStreamTerminal wraps a stream whose termination another layer owns
// — a protocol-converted one, whose converter already fails closed by
// appending its own terminal — so that layer's owner can still attribute how
// the stream ended. Same shadow scanner as WatchStreamTerminal; it never
// appends anything, only reports which terminal the client-protocol bytes
// carried (TerminalSeen / UpstreamErrorTerminal / UpstreamErrorEvidence).
func ObserveStreamTerminal(body io.ReadCloser, proto Protocol) *TerminalWatcher {
	return &TerminalWatcher{body: body, proto: proto, observe: true}
}

// TerminalWatcher is the passthrough terminal scanner. It is NOT a converter:
// it never rewrites, reorders or drops upstream bytes.
type TerminalWatcher struct {
	body  io.ReadCloser
	proto Protocol

	// Shadow-scanner state (operates on copies; never blocks forwarding).
	// Lines are classified as subslices of pend and copied out at once, so
	// pend, payload and frameEvent are reused buffers: a long stream costs no
	// allocation per line or frame.
	pend       []byte // trailing partial line of the bytes scanned so far
	pendBuf    []byte // pend's backing array from its start (see compactPend)
	dataOpen   bool   // a data: line opened the frame in progress
	payload    []byte // the frame's data lines folded with '\n'
	dataLines  int    // data lines folded into payload
	frameEvent []byte // latest event: line since the frame opened
	sawData    bool   // any data: line reached the scanner (stream began)
	terminal   bool   // client-acceptable terminal sequence seen
	sawError   bool   // protocol-native error terminal seen upstream
	errExcerpt string // bounded single-line excerpt of the upstream error frame payload
	respID     string // responses: response id tracked from the first event
	// upstreamBytes counts the bytes read from the body under the watcher —
	// on a passthrough stream the real upstream bytes. The synthesized
	// terminal is served from synth and never counted here.
	upstreamBytes int64
	// deliverable (WatchStreamTerminal) gates the terminal of a stream that
	// never started; nil only on an observing watcher, which never synthesizes.
	deliverable func() bool
	// gaveUp: the scanner saw a single line exceed sseScanBuf (the shared SSE
	// line cap). Terminal detection is disabled for the rest of the stream —
	// the bytes still forward untouched, but no terminal is synthesized on a
	// later end (the scanner can no longer prove one is missing).
	gaveUp bool
	// observe: report-only (ObserveStreamTerminal) — the stream is terminated
	// fail-closed by the converter below it, so this watcher appends nothing.
	observe bool

	// Delivery state.
	synth   []byte // pending synthesized terminal, served before the end
	synthed bool   // sticky: a terminal was synthesized (survives draining)
	end     error  // underlying end error, served after the synth
	done    bool   // underlying end consumed
}

// Synthesized reports whether a terminal error event was appended because the
// upstream stream ended without its terminal sequence. Sticky: it stays true
// after the synthesized bytes have been read out.
func (w *TerminalWatcher) Synthesized() bool { return w.synthed }

// TerminalSeen reports whether the upstream delivered a terminal — a
// client-acceptable one or its own error terminal. Such a stream is complete
// upstream even when the client-side copy fails afterwards, so nothing was cut
// on the upstream side.
func (w *TerminalWatcher) TerminalSeen() bool { return w.terminal || w.sawError }

// UpstreamErrorTerminal reports that the stream ended with a protocol-native
// error terminal (anthropic `error`, an openai error chunk, responses
// `response.failed`). On a watched passthrough stream the upstream itself sent
// it; those bytes are forwarded untouched and never re-synthesized, so this —
// not Synthesized — is the watcher's failure signal. On an observed converted
// stream it is the converter's own fail-closed terminal, which stands for the
// upstream read failure or error event that made the converter give up.
func (w *TerminalWatcher) UpstreamErrorTerminal() bool { return w.sawError }

// UpstreamErrorEvidence returns a bounded single-line excerpt of the upstream
// error frame's payload ("" when no error terminal was seen). The request log
// keeps such a stream as a plain status 200, so this excerpt is the evidence a
// serve.log line can carry.
func (w *TerminalWatcher) UpstreamErrorEvidence() string { return w.errExcerpt }

// SawData reports whether any data: line reached the scanner — whether the
// stream began. False on a stream the upstream ended before its first data
// line, which is terminated like a truncated one (see finish).
func (w *TerminalWatcher) SawData() bool { return w.sawData }

// UpstreamBytes reports how many bytes were read from the body under the
// watcher. On a passthrough stream that is the real upstream traffic: zero
// means the client-facing body holds nothing but a synthesized terminal, so
// the executor can still tell an empty upstream answer (model lock) from one
// that carried data — the recording chain above the watcher counts the
// synthesized bytes as well.
func (w *TerminalWatcher) UpstreamBytes() int64 { return w.upstreamBytes }

// watchErrorEvidenceCap bounds the upstream error-frame excerpt.
const watchErrorEvidenceCap = 200

// noteUpstreamError records the upstream error terminal together with a
// bounded excerpt of its frame.
func (w *TerminalWatcher) noteUpstreamError(payload []byte) {
	w.sawError = true
	w.errExcerpt = errorExcerpt(payload)
}

// errorExcerpt flattens an upstream error frame's folded data payload into one
// bounded line: SSE data lines are folded with '\n' and a frame may be long, so
// control characters become spaces, the cut backs off to a rune boundary, and
// the result can never break a log line.
func errorExcerpt(payload []byte) string {
	if len(payload) > watchErrorEvidenceCap {
		cut := watchErrorEvidenceCap
		for cut > 0 && !utf8.RuneStart(payload[cut]) {
			cut--
		}
		payload = payload[:cut]
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f:
			return -1
		default:
			return r
		}
	}, string(payload))
}

// Read forwards the upstream bytes untouched. On the upstream end it first
// serves the synthesized terminal (when one was warranted), then the original
// end error.
func (w *TerminalWatcher) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if len(w.synth) > 0 {
			n := copy(p, w.synth)
			w.synth = w.synth[n:]
			return n, nil
		}
		if w.done {
			return 0, w.end
		}
		n, err := w.body.Read(p)
		if n > 0 {
			w.upstreamBytes += int64(n)
			w.scan(p[:n])
		}
		if err != nil {
			w.finish(err)
			if n > 0 {
				// Payload first; the synthesized terminal (if any) and the
				// saved end surface on the following Read calls.
				return n, nil
			}
			continue
		}
		if n > 0 {
			return n, nil
		}
		// n == 0, err == nil: permitted but uninformative — read again.
	}
}

// Close propagates to the upstream body (the watcher adds no resources).
func (w *TerminalWatcher) Close() error { return w.body.Close() }

// finish consumes the upstream end. A terminal is synthesized when no
// client-acceptable terminal and no upstream error terminal arrived and the
// scanner did not give up (a gave-up scanner cannot prove a terminal is
// missing) — whether the stream was cut mid-answer or never started. A
// stream that never started is the empty 200: its bare end reaches a lenient
// client as a successful answer with no chunks, so it is closed with the same
// protocol-native error (2026-12-04; the executor keeps its zero-byte model
// lock by keying on UpstreamBytes instead of on the bytes the client saw).
// Two deliberate exceptions: an observing watcher never synthesizes (the
// converter below it owns termination), and a never-started stream is left as
// it is when it is no longer deliverable — the caller left, so the terminal
// could not be delivered and the exchange must stay what the client saw.
func (w *TerminalWatcher) finish(err error) {
	w.done = true
	w.end = err
	if w.observe || w.terminal || w.sawError || w.gaveUp {
		return
	}
	if !w.sawData && !w.deliverable() {
		return
	}
	w.synth = append(w.synthSeparator(), w.synthesize()...)
	w.synthed = true
}

// synthSeparator returns the line and frame terminators the synthesized
// terminal needs ahead of it so it starts on its own SSE line and forms its
// own event. The upstream may stop anywhere: a partial last line would
// otherwise swallow the terminal's `data:`/`event:` prefix (2026-11-28: a
// relay error written into the stream body without a trailing newline), and
// a frame the upstream opened but never closed with a blank line would fold
// the terminal into the truncated frame's payload. Upstream bytes are never
// touched — the separators only close what the upstream left open.
func (w *TerminalWatcher) synthSeparator() []byte {
	open := w.dataOpen || len(w.frameEvent) > 0
	var sep []byte
	if len(w.pend) > 0 {
		sep = append(sep, '\n')
		// Completing the line runs the same classification the scanner would.
		line := bytes.TrimRight(w.pend, "\r")
		open = open || bytes.HasPrefix(line, []byte("data:")) || bytes.HasPrefix(line, []byte("event:"))
	}
	if open {
		sep = append(sep, '\n')
	}
	return sep
}

// scan feeds forwarded bytes through the shadow scanner. Chunk boundaries are
// irrelevant: only complete lines (up to \n) are classified, and a partial
// trailing line stays buffered until the next chunk. A line growing past the
// shared SSE cap (sseScanBuf) disables the scanner for the stream: the
// converters treat such a line as a protocol violation, and the watcher —
// which must never rewrite bytes — instead stops classifying so a later end
// never synthesizes a terminal it cannot justify.
func (w *TerminalWatcher) scan(chunk []byte) {
	if w.gaveUp {
		return
	}
	// pend always starts at its backing array's start here (compactPend),
	// so after the append pendBuf re-anchors to that array — grown or not.
	w.pend = append(w.pend, chunk...)
	w.pendBuf = w.pend[:0]
	defer w.compactPend()
	for {
		idx := bytes.IndexByte(w.pend, '\n')
		if idx < 0 {
			if len(w.pend) > sseScanBuf {
				w.gaveUp = true
				w.pend = nil
				convertWarn("passthrough terminal watcher: SSE line exceeds 8 MiB — terminal detection disabled for this stream")
			}
			return
		}
		if idx > sseScanBuf {
			// A COMPLETE line beyond the shared cap is the same protocol
			// violation the converters' scanner rejects.
			w.gaveUp = true
			w.pend = nil
			convertWarn("passthrough terminal watcher: SSE line exceeds 8 MiB — terminal detection disabled for this stream")
			return
		}
		line := bytes.TrimRight(w.pend[:idx], "\r")
		w.pend = w.pend[idx+1:]
		w.line(line)
	}
}

// compactPend moves the unconsumed partial line to the front of pend's
// backing array (scan slides pend forward line by line), so the next chunk
// appends into the same array instead of growing a fresh one.
func (w *TerminalWatcher) compactPend() {
	if w.gaveUp {
		w.pend, w.pendBuf = nil, nil
		return
	}
	w.pend = w.pendBuf[:copy(w.pendBuf[:len(w.pend)], w.pend)]
}

// line classifies one complete SSE line. It mirrors the frame semantics of
// the shared pump (sse_pump.go): only a blank line dispatches a frame, data:
// lines fold, and an event: line names the frame in progress. Classification
// drives terminal detection only — the forwarded bytes are never touched.
func (w *TerminalWatcher) line(line []byte) {
	switch {
	case bytes.HasPrefix(line, []byte("data:")):
		w.dataOpen = true
		if w.dataLines > 0 {
			w.payload = append(w.payload, '\n')
		}
		w.payload = append(w.payload, bytes.TrimSpace(line[len("data:"):])...)
		w.dataLines++
		w.sawData = true
	case len(line) == 0:
		if w.dataOpen {
			w.dispatch(w.payload)
			w.dataOpen = false
			w.payload = w.payload[:0]
			w.dataLines = 0
		}
		w.frameEvent = w.frameEvent[:0]
	case bytes.HasPrefix(line, []byte("event:")):
		w.frameEvent = append(w.frameEvent[:0], bytes.TrimSpace(line[len("event:"):])...)
	}
}

// dispatch inspects one complete SSE frame's folded data payload. Detection
// keys off the payload's own "type" first (some upstreams omit event: lines
// entirely) and falls back to the frame's event: name — dialects that name
// the frame only on the event line (OpenRouter-style `event: error` with a
// {message} payload, or a payload missing its type key) are error/terminal
// frames all the same, mirroring the chat converters' dispatch fallback.
// Parse failures are ignored — garbage frames are forwarded untouched and
// merely escape terminal detection.
func (w *TerminalWatcher) dispatch(payload []byte) {
	switch w.proto {
	case Anthropic:
		if !anthropicVerdictCandidate(payload, w.frameEvent) {
			return
		}
		var frame struct {
			Type string `json:"type"`
		}
		frameType := ""
		if sonic.UnmarshalString(string(payload), &frame) == nil {
			frameType = frame.Type
		}
		if frameType == "" {
			frameType = string(w.frameEvent)
		}
		switch frameType {
		case "message_stop":
			w.terminal = true
		case "error":
			w.noteUpstreamError(payload)
		}
	case OpenAI:
		if bytes.Equal(payload, []byte("[DONE]")) {
			w.terminal = true
			return
		}
		if string(w.frameEvent) == "error" {
			w.noteUpstreamError(payload)
			return
		}
		if !openAIVerdictCandidate(payload) {
			return
		}
		var frame struct {
			Error   any `json:"error"`
			Choices []struct {
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if sonic.UnmarshalString(string(payload), &frame) != nil {
			return
		}
		if frame.Error != nil {
			w.noteUpstreamError(payload)
			return
		}
		for _, choice := range frame.Choices {
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				w.terminal = true
			}
		}
	case Responses:
		var frame struct {
			Type     string `json:"type"`
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		_ = sonic.UnmarshalString(string(payload), &frame)
		if frame.Type == "" {
			frame.Type = string(w.frameEvent)
		}
		if frame.Type == "" {
			return
		}
		if frame.Response.ID != "" && w.respID == "" {
			w.respID = frame.Response.ID
		}
		switch frame.Type {
		case "response.completed", "response.incomplete":
			w.terminal = true
		case "response.failed":
			w.noteUpstreamError(payload)
		}
	}
}

// anthropicVerdictCandidate reports whether decoding an anthropic frame could
// change the verdict. The type VALUE must decode to exactly "message_stop" or
// "error" (spelled literally, or through a \u escape), or the frame falls
// back to an event: name that is one of them. A frame with none of these is a
// no-op whatever it decodes to, so skipping its decode is exact.
func anthropicVerdictCandidate(payload, frameEvent []byte) bool {
	if string(frameEvent) == "message_stop" || string(frameEvent) == "error" {
		return true
	}
	return bytes.Contains(payload, []byte("message_stop")) ||
		bytes.Contains(payload, []byte("error")) ||
		bytes.Contains(payload, []byte(`\u`))
}

// openAIVerdictCandidate reports whether decoding an openai chunk could
// change the verdict: it needs an error member, or a finish_reason member
// whose value is not null. The decode matches keys ASCII-case-insensitively
// and decodes \u escapes, so a chunk is skipped only when it holds no \u
// escape (nor 'ſ', in case a decoder folds it to 's'), no quoted token
// folding to "error", and every quoted token folding to "finish_reason" is a
// member whose value is the null literal — the shape of every delta chunk.
func openAIVerdictCandidate(payload []byte) bool {
	if bytes.Contains(payload, []byte(`\u`)) || bytes.Contains(payload, []byte("\u017f")) {
		return true
	}
	for i := 0; ; {
		q := bytes.IndexByte(payload[i:], '"')
		if q < 0 {
			return false
		}
		rest := payload[i+q+1:]
		i += q + 1
		if len(rest) > 5 && rest[5] == '"' && bytes.EqualFold(rest[:5], []byte("error")) {
			return true
		}
		if len(rest) > 13 && rest[13] == '"' && bytes.EqualFold(rest[:13], []byte("finish_reason")) {
			k := skipJSONSpace(rest, 14)
			if k < len(rest) && rest[k] == ':' {
				k = skipJSONSpace(rest, k+1)
				if bytes.HasPrefix(rest[k:], []byte("null")) {
					i += k + len("null")
					continue
				}
			}
			return true
		}
	}
}

// sseEmitJSON appends one SSE event frame (event: line + data: payload) to
// dst. It is sseEmit's any-typed variant for struct payloads, whose field
// order sonic keeps stable (map keys it does not).
func sseEmitJSON(dst *[]byte, event string, payload any) {
	b, _ := sonic.Marshal(payload)
	*dst = append(*dst, []byte("event: "+event+"\n")...)
	*dst = append(*dst, []byte("data: ")...)
	*dst = append(*dst, b...)
	*dst = append(*dst, []byte("\n\n")...)
}

// mustSonicMarshal marshals a struct payload; struct field order (unlike map
// key order) is stable under sonic, and a struct cannot fail to marshal.
func mustSonicMarshal(v any) []byte {
	b, err := sonic.Marshal(v)
	if err != nil {
		panic("protocol: struct marshal failed: " + err.Error())
	}
	return b
}

// synthesize builds the protocol-native terminal error event. The payload
// types are structs so the wire bytes are deterministic (see their comment);
// the frame shape matches the converters' premature-end emissions.
func (w *TerminalWatcher) synthesize() []byte {
	var out []byte
	switch w.proto {
	case Anthropic:
		var event watchAnthropicErrorEvent
		event.Type = "error"
		event.Error.Type = "api_error"
		event.Error.Message = watchAnthropicTruncated
		sseEmitJSON(&out, "error", event)
	case OpenAI:
		var chunk watchOpenAIErrorChunk
		chunk.Error.Message = watchOpenAITruncated
		chunk.Error.Type = "api_error"
		out = append(out, []byte("data: ")...)
		out = append(out, mustSonicMarshal(chunk)...)
		out = append(out, []byte("\n\n")...)
	case Responses:
		var event watchResponsesFailedEvent
		event.Type = "response.failed"
		event.Response.ID = w.respID
		event.Response.Object = "response"
		event.Response.Status = "failed"
		event.Response.Error.Code = "api_error"
		event.Response.Error.Message = watchResponsesTruncated
		sseEmitJSON(&out, "response.failed", event)
	}
	return out
}
