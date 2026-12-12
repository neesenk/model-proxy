package requestlog

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"
)

// ComputeTurnKey returns a fingerprint identifying one conversational turn
// (real-user-text message count + last real user text, skipping tool_result
// blocks and agent-injected <system-reminder>/<git-context> envelopes).
func ComputeTurnKey(body []byte) string {
	if len(body) == 0 || len(body) > 1500000 {
		return ""
	}
	var doc struct {
		Input    json.RawMessage `json:"input"`
		Messages json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return ""
	}
	// Responses string input wins over any messages array (even if empty).
	if len(doc.Input) > 0 && doc.Input[0] == '"' {
		var s string
		if err := json.Unmarshal(doc.Input, &s); err != nil {
			return ""
		}
		if text := strings.TrimSpace(s); text != "" {
			return hashTurnKey(0, text)
		}
		return ""
	}
	var msgs []json.RawMessage
	switch {
	case len(doc.Messages) > 0 && doc.Messages[0] == '[':
		if err := json.Unmarshal(doc.Messages, &msgs); err != nil {
			return ""
		}
	case len(doc.Input) > 0 && doc.Input[0] == '[':
		if err := json.Unmarshal(doc.Input, &msgs); err != nil {
			return ""
		}
	default:
		return ""
	}
	textCount := 0
	text := ""
	for _, raw := range msgs {
		var m struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &m); err != nil || m.Role != "user" {
			continue
		}
		if t := lastUserText(m.Content); t != "" {
			textCount++
			text = t
		}
	}
	if text == "" {
		return ""
	}
	return hashTurnKey(textCount, text)
}

func lastUserText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	if content[0] == '"' {
		var s string
		if err := json.Unmarshal(content, &s); err != nil {
			return ""
		}
		return strings.TrimSpace(stripInjectedEnvelopes(s))
	}
	if content[0] != '[' {
		return ""
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(content, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, raw := range blocks {
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &block); err != nil || block.Type != "text" {
			continue
		}
		if s := strings.TrimSpace(stripInjectedEnvelopes(block.Text)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " ")
}

var injectedEnvelopeRE = regexp.MustCompile(`(?s)<(?:system-reminder|git-context)(?:\s[^>]*)?>.*?(?:</(?:system-reminder|git-context)\s*>|$)`)

func stripInjectedEnvelopes(s string) string {
	return injectedEnvelopeRE.ReplaceAllString(s, " ")
}

func hashTurnKey(count int, text string) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d|%s", count, text)
	return fmt.Sprintf("%016x", h.Sum64())
}
