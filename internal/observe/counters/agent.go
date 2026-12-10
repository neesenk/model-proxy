package counters

import (
	"net/http"
	"strings"
	"sync"
)

// agent.go adds an AGENT dimension to call statistics: which client ("claude-
// code", "codex", "opencode", "pi", …) is making requests. The per-(provider,
// model) stats pipeline can't carry a categorical dimension without re-keying
// everything, so agent stats live in a PARALLEL pipeline — a separate in-memory
// counter keyed (agent, provider, model) flushed to a separate agent_buckets
// table — leaving the hot (provider, model) counters untouched.

// DetectAgent maps a request's User-Agent / known agent headers to a short,
// stable lowercase label (no spaces). Order matters: the most specific signals
// first. "unknown" = no UA and no x-claude-code-session-id header;
// unrecognized UAs fall back to a label
// derived from the UA (uaLabel) so distinct unknown clients remain
// distinguishable; "other" survives only for a UA that is entirely
// whitespace (no signal whatsoever).
func DetectAgent(r *http.Request) string {
	ua := strings.ToLower(r.Header.Get("user-agent"))
	if strings.Contains(ua, "claude-cli") || strings.Contains(ua, "claude-code") {
		return "claude-code"
	}
	if strings.Contains(ua, "codex") { // codex_cli_rs/<ver>
		return "codex"
	}
	if strings.Contains(ua, "opencode") {
		return "opencode"
	}
	// Pi CLI's LLM calls send "pi (<platform> <release>; <arch>)" (pi-ai
	// library, no version), while older/other pi surfaces send "pi/<ver> (...)",
	// possibly after other product tokens. Match the "pi" product token followed
	// by "/" or " (" so substrings like "pinecone/1.0" don't collide.
	if strings.HasPrefix(ua, "pi/") || strings.Contains(ua, " pi/") ||
		strings.HasPrefix(ua, "pi (") || strings.Contains(ua, " pi (") {
		return "pi"
	}
	if ua == "" {
		// Fall back to x-claude-code-session-id only when no User-Agent is
		// present: non-Claude clients may send this header for session
		// stickiness while identifying themselves in User-Agent.
		if r.Header.Get("x-claude-code-session-id") != "" {
			return "claude-code"
		}
		return "unknown"
	}
	return uaLabel(ua)
}

// uaLabel derives a fallback agent label from an unrecognized UA: normally the
// product token — the prefix up to the first '/', whitespace, '(' or ';',
// with anything outside [a-z0-9._-] dropped (versions stripped, truncated), so
// "curl/8.4.0" → "curl", "Go-http-client/2.0" → "go-http-client".
// When no usable token remains (e.g. "()/*"), the raw (lowercased) UA is used
// instead — truncated, with runs of whitespace collapsed to '-' — so the
// label still identifies the client; "other" only when even that is empty
// (whitespace-only UA).
const (
	uaLabelMaxLen    = 24
	uaFallbackMaxLen = 64
)

func uaLabel(ua string) string {
	cut := len(ua)
	for i := 0; i < len(ua); i++ {
		switch ua[i] {
		case '/', ' ', '(', ';':
			cut = i
			goto token
		}
	}
token:
	var b []byte
	for i := 0; i < cut && len(b) < uaLabelMaxLen; i++ {
		c := ua[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
			b = append(b, c)
		}
	}
	if len(b) == 0 {
		return uaFallback(ua)
	}
	return string(b)
}

// uaFallback labels a UA whose product token is unusable with the raw
// (already lowercased) UA itself: runs of whitespace collapsed to '-',
// control bytes dropped, truncated to uaFallbackMaxLen bytes, trimmed of
// trailing '-'. "other" only when nothing remains.
func uaFallback(ua string) string {
	var b []byte
	prevSpace := false
	for i := 0; i < len(ua) && len(b) < uaFallbackMaxLen; i++ {
		c := ua[i]
		switch {
		case c == ' ' || c == '\t':
			if !prevSpace && len(b) > 0 {
				b = append(b, '-')
			}
			prevSpace = true
		case c < 0x20 || c == 0x7f: // control chars carry no label value
			prevSpace = false
		default:
			b = append(b, c)
			prevSpace = false
		}
	}
	for len(b) > 0 && b[len(b)-1] == '-' {
		b = b[:len(b)-1]
	}
	if len(b) == 0 {
		return "other"
	}
	return string(b)
}

// AgentKey is the (agent, provider, model) key for the parallel agent pipeline.
// Provider is the virtual id for pooled providers (same as PMKey); Model is the
// rewrite-target upstream model.
type AgentKey struct {
	Agent    string
	Provider string
	Model    string
}

// AgentCount is one in-memory cumulative counter cell for the agent pipeline:
// request count + observed token usage (input/output plus the cache buckets,
// mirroring TokenUsage). All fields are mutated under AgentCounter.mu
// (get-or-create and read-modify-write are one critical section, mirroring
// TokenCounter so two concurrent scanners can't lose an increment).
type AgentCount struct {
	Requests       uint64
	Input          uint64
	Output         uint64
	CacheCreation  uint64
	CacheRead      uint64
	LatencySum     uint64 // cumulative upstream-header latency ms over STREAMED answers (commit-only)
	TTFTSum        uint64 // cumulative first-byte ms over the same streamed answers (commit-only)
	FirstByteCount uint64 // streamed answers behind LatencySum/TTFTSum — their averages' denominator
	DurationSum    uint64 // cumulative full call wall-clock ms, send → end of body (commit-only)
	GenerationSum  uint64 // cumulative per-call generation window ms (stats.GenerationWindowMs; commit-only)
	Failures       uint64 // all-targets-failed 502 count
}

type AgentCounter struct {
	mu sync.Mutex
	m  map[AgentKey]*AgentCount
}

func NewAgentCounter() *AgentCounter {
	return &AgentCounter{m: map[AgentKey]*AgentCount{}}
}

// Seed sets one (agent, provider, model) entry to a baseline (boot restore
// from SQLite, mirroring TokenCounter.Seed). Only Bootstrap calls it — before
// any request traffic — so it does not need to be a read-modify-write.
func (a *AgentCounter) Seed(k AgentKey, c AgentCount) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := c
	a.m[k] = &v
}

// mutate looks up — creating on first use — the counter cell for one
// (agent, provider, model) and applies fn under the lock. AgentCount fields
// are plain integers (unlike MetricsStore's atomics), so the accumulations
// must stay inside the critical section.
func (a *AgentCounter) mutate(agent, provider, model string, fn func(*AgentCount)) {
	if a == nil || agent == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	k := AgentKey{Agent: agent, Provider: provider, Model: model}
	c := a.m[k]
	if c == nil {
		c = &AgentCount{}
		a.m[k] = c
	}
	fn(c)
}

// incRequests bumps the request count for one (agent, provider, model) — called
// once per committed (served) target on the forward hot path.
func (a *AgentCounter) IncRequests(agent, provider, model string) {
	a.mutate(agent, provider, model, func(c *AgentCount) { c.Requests++ })
}

// addTokens accrues observed usage to (agent, provider, model). Called from the
// SSE usageScanner's commit path (the same bytes that feed the (provider, model)
// token counter), so agent token attribution matches the per-model totals.
func (a *AgentCounter) AddTokens(agent, provider, model string, u TokenUsage) {
	a.mutate(agent, provider, model, func(c *AgentCount) {
		c.Input += u.Input
		c.Output += u.Output
		c.CacheCreation += u.CacheCreation
		c.CacheRead += u.CacheRead
	})
}

// snapshot returns a detached copy of all agent cells. Callers may read it
// without holding the lock (the flusher diffs it once per minute).
func (a *AgentCounter) Snapshot() map[AgentKey]AgentCount {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[AgentKey]AgentCount, len(a.m))
	for k, v := range a.m {
		out[k] = *v
	}
	return out
}

// AddLatency records one latency observation — upstream-header latency (ms)
// and time-to-first-byte (ms) — for one (agent, provider, model) and counts
// the sample both averages divide by; called on commit alongside the metrics
// AddLatency (same commit-only semantics: streamed answers only).
func (a *AgentCounter) AddLatency(agent, provider, model string, ms, ttftMs uint64) {
	a.mutate(agent, provider, model, func(c *AgentCount) {
		c.LatencySum += ms
		c.TTFTSum += ttftMs
		c.FirstByteCount++
	})
}

// addDuration records the FULL call wall-clock (send → end of the streamed
// body) for one (agent, provider, model) — the basis of the tok/s denominator
// (the analytics block subtracts TTFT for the generation window; see
// MetricsStore.AddDuration).
func (a *AgentCounter) AddDuration(agent, provider, model string, totalMs uint64) {
	a.mutate(agent, provider, model, func(c *AgentCount) { c.DurationSum += totalMs })
}

// addGeneration records the per-call generation window (milliseconds) — the
// stats.GenerationWindowMs classification computed once at commit — for one
// (agent, provider, model). Agent-dimension tok/s divides output tokens by
// the summed windows, mirroring MetricsStore.AddGeneration.
func (a *AgentCounter) AddGeneration(agent, provider, model string, genMs uint64) {
	a.mutate(agent, provider, model, func(c *AgentCount) { c.GenerationSum += genMs })
}

// incFailure bumps the failure count (all-targets-failed 502) for an agent.
func (a *AgentCounter) IncFailure(agent, provider, model string) {
	a.mutate(agent, provider, model, func(c *AgentCount) { c.Failures++ })
}

func (a *AgentCounter) Reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.m = map[AgentKey]*AgentCount{}
}

// AdoptProviderKey re-keys every (agent, from, model) entry onto the matching
// (agent, to, model) key, ADDING into any existing target entry — the
// in-memory half of a runtime provider-key rename on a live pipeline (see
// MetricsStore.AdoptProviderKey for the concurrency contract). Returns the
// number of entries moved.
func (a *AgentCounter) AdoptProviderKey(from, to string) int {
	if from == "" || to == "" || from == to {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	moved := 0
	for k, src := range a.m {
		if k.Provider != from {
			continue
		}
		delete(a.m, k)
		dstKey := AgentKey{Agent: k.Agent, Provider: to, Model: k.Model}
		dst := a.m[dstKey]
		if dst == nil {
			dst = &AgentCount{}
			a.m[dstKey] = dst
		}
		dst.Requests += src.Requests
		dst.Input += src.Input
		dst.Output += src.Output
		dst.CacheCreation += src.CacheCreation
		dst.CacheRead += src.CacheRead
		dst.LatencySum += src.LatencySum
		dst.TTFTSum += src.TTFTSum
		dst.FirstByteCount += src.FirstByteCount
		dst.DurationSum += src.DurationSum
		dst.GenerationSum += src.GenerationSum
		dst.Failures += src.Failures
		moved++
	}
	return moved
}

// AgentFromMCPClient maps an MCP initialize frame's clientInfo.name onto the
// agent label set — the MCP-side attribution seam (the gateway stamps it on
// request-log records when the User-Agent signal is absent or generic).
// Known families map onto the same closed set DetectAgent produces so both
// surfaces agree ("codex-mcp-client" and a codex_cli_rs UA are both "codex");
// unknown names keep a sanitized product label via the same uaLabel fallback
// so distinct clients remain distinguishable. "" in, "" out.
func AgentFromMCPClient(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return ""
	}
	switch {
	case strings.Contains(n, "codex"):
		return "codex"
	case strings.Contains(n, "claude-code"), strings.Contains(n, "claude-cli"):
		return "claude-code"
	case strings.Contains(n, "opencode"):
		return "opencode"
	case n == "pi" || strings.HasPrefix(n, "pi-"):
		return "pi"
	}
	return uaLabel(n)
}
