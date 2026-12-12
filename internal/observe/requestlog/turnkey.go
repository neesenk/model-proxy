package requestlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"

	sonic "github.com/bytedance/sonic"
)

const maxTurnKeyBodyBytes = 1500000

type turnKeyMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type turnKeyBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ComputeTurnKey returns a fingerprint identifying one conversational turn
// (real-user-text message count + last real user text, skipping tool_result
// blocks and agent-injected <system-reminder>/<git-context> envelopes).
func ComputeTurnKey(body []byte) string {
	if len(body) == 0 || len(body) > maxTurnKeyBodyBytes {
		return ""
	}
	var doc struct {
		Input    json.RawMessage `json:"input"`
		Messages json.RawMessage `json:"messages"`
	}
	if err := sonic.Unmarshal(body, &doc); err != nil {
		return ""
	}
	return computeTurnKeyFromDoc(doc.Input, doc.Messages)
}

func computeTurnKeyString(body string) string {
	if len(body) == 0 || len(body) > maxTurnKeyBodyBytes {
		return ""
	}
	var doc struct {
		Input    json.RawMessage `json:"input"`
		Messages json.RawMessage `json:"messages"`
	}
	if err := sonic.UnmarshalString(body, &doc); err != nil {
		return ""
	}
	return computeTurnKeyFromDoc(doc.Input, doc.Messages)
}

func computeTurnKeyFromDoc(inputRaw, messagesRaw json.RawMessage) string {
	// Responses string input wins over any messages array (even if empty).
	if len(inputRaw) > 0 && inputRaw[0] == '"' {
		var s string
		if err := sonic.Unmarshal(inputRaw, &s); err != nil {
			return ""
		}
		if text := strings.TrimSpace(s); text != "" {
			return hashTurnKey(0, text)
		}
		return ""
	}
	var msgs []turnKeyMessage
	switch {
	case len(messagesRaw) > 0 && messagesRaw[0] == '[':
		if err := sonic.Unmarshal(messagesRaw, &msgs); err != nil {
			return ""
		}
	case len(inputRaw) > 0 && inputRaw[0] == '[':
		if err := sonic.Unmarshal(inputRaw, &msgs); err != nil {
			return ""
		}
	default:
		return ""
	}
	textCount := 0
	text := ""
	for i := range msgs {
		if msgs[i].Role != "user" {
			continue
		}
		if t := lastUserText(msgs[i].Content); t != "" {
			textCount++
			text = t
		}
	}
	if text == "" {
		return ""
	}
	return hashTurnKey(textCount, text)
}

var (
	textBlockTypeNeedle = []byte(`"text"`)
	unicodeEscapeNeedle = []byte(`\u`)
)

func lastUserText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	if content[0] == '"' {
		var s string
		if err := sonic.Unmarshal(content, &s); err != nil {
			return ""
		}
		return strings.TrimSpace(stripInjectedEnvelopes(s))
	}
	if content[0] != '[' {
		return ""
	}
	// Fast path: tool_result-only user messages cannot carry a {"type":"text"}
	// block unless "text" (or a \u escape) appears in the raw array bytes.
	if !bytes.Contains(content, textBlockTypeNeedle) && !bytes.Contains(content, unicodeEscapeNeedle) {
		return ""
	}
	var blocks []turnKeyBlock
	if err := sonic.Unmarshal(content, &blocks); err != nil {
		// Fall back per-element so one malformed sibling block does not discard
		// valid text blocks in the same array.
		var rawBlocks []json.RawMessage
		if err := sonic.Unmarshal(content, &rawBlocks); err != nil {
			return ""
		}
		blocks = make([]turnKeyBlock, 0, len(rawBlocks))
		for _, raw := range rawBlocks {
			var block turnKeyBlock
			if sonic.Unmarshal(raw, &block) == nil {
				blocks = append(blocks, block)
			}
		}
	}
	var parts []string
	for i := range blocks {
		if blocks[i].Type != "text" {
			continue
		}
		if s := strings.TrimSpace(stripInjectedEnvelopes(blocks[i].Text)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " ")
}

var injectedEnvelopeRE = regexp.MustCompile(`(?s)<(?:system-reminder|git-context)(?:\s[^>]*)?>.*?(?:</(?:system-reminder|git-context)\s*>|$)`)

func stripInjectedEnvelopes(s string) string {
	if !strings.Contains(s, "<system-reminder") && !strings.Contains(s, "<git-context") {
		return s
	}
	return injectedEnvelopeRE.ReplaceAllString(s, " ")
}

func hashTurnKey(count int, text string) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d|%s", count, text)
	return fmt.Sprintf("%016x", h.Sum64())
}
