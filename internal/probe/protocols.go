package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// Leg identifies one wire protocol probed by ProbeModelProtocols.
type Leg string

const (
	LegChat      Leg = "chat"
	LegAnthropic Leg = "anthropic"
	LegResponses Leg = "responses"
)

// legPath returns the canonical upstream path of a protocol leg.
func legPath(leg Leg) string {
	switch leg {
	case LegChat:
		return "/chat/completions"
	case LegAnthropic:
		return "/v1/messages"
	case LegResponses:
		return "/responses"
	}
	return ""
}

// Legs is every protocol leg in stable display/probe order.
var Legs = []Leg{LegChat, LegAnthropic, LegResponses}

// LegResult is one protocol leg's probe outcome. Probed=false means the leg
// was NOT probed because its base URL isn't configured (chat/responses need
// openai_base_url, anthropic needs anthropic_base_url) — classification treats
// it as definitionally unsupported. Status 0 with Err set means the request
// never reached an HTTP exchange (build/auth/network).
// Translation is the answer's meaning per targetexec.ClassifyFailure (vendor
// ModelProbeClassifier wording first); the wirecap fold reads it as the
// leg's evidence.
type LegResult struct {
	Leg         Leg
	Probed      bool
	Status      int
	Body        []byte
	Err         error
	Latency     time.Duration
	Translation provider.Translation
}

// ProbeModelProtocols probes the chat / anthropic / responses callability of
// ONE model on the provider's configured bases, concurrently, and returns one
// LegResult per leg (Legs order). Base/body rules:
//   - chat + responses legs target OpenAIBaseURL (unprobed when unset);
//     the anthropic leg targets AnthropicBaseURL (unprobed when unset) — a
//     provider declares anthropic support by configuring the base, so the
//     protocol is never fabricated on the openai base.
//   - when the impl's own ProbeRequest path matches the leg's canonical path
//     (e.g. codex's /responses dialect: input list + stream:true), the impl's
//     body wins over the generic minimal body — provider wire knowledge stays
//     in the provider package.
//
// Each leg goes through doCallability (so the max_completion_tokens retry
// applies per leg). Classification of the outcomes into yes/no/unknown
// verdicts is the caller's business (internal/runtime/wirecap).
func ProbeModelProtocols(ctx context.Context, client *http.Client, prov configdomain.Provider, impl provider.Provider, model string) []LegResult {
	pr := impl.ProbeRequest(model)
	results := make([]LegResult, len(Legs))
	var wg sync.WaitGroup
	for i, leg := range Legs {
		wg.Add(1)
		go func(i int, leg Leg) {
			defer wg.Done()
			results[i] = probeLeg(ctx, client, prov, impl, pr, model, leg)
		}(i, leg)
	}
	wg.Wait()
	return results
}

func probeLeg(ctx context.Context, client *http.Client, prov configdomain.Provider, impl provider.Provider, pr provider.ProbeRequest, model string, leg Leg) LegResult {
	res := LegResult{Leg: leg}
	base := prov.OpenAIBaseURL
	if leg == LegAnthropic {
		base = prov.AnthropicBaseURL
	}
	if base == "" {
		return res // Probed=false: base not configured → definitionally unsupported
	}
	res.Probed = true

	path := legPath(leg)
	body := legBody(leg, model)
	if pr.Path == path && len(pr.Body) > 0 {
		body = pr.Body // provider-owned dialect wins (codex /responses)
	}
	body = attachProbeTool(body, leg)
	rep, err := doCallability(ctx, client, prov, impl, Request{
		BaseURL: base,
		Method:  pr.Method,
		Path:    path,
		Body:    body,
	})
	res.Status, res.Body, res.Err, res.Latency = rep.Status, rep.Body, err, rep.Latency
	res.Translation = classifyProbeReply(impl, provider.UpstreamReply{Status: res.Status, Body: res.Body})
	return res
}

// ProbeProviderOpenAILegs probes the provider-level callability of the two
// openai-base legs (chat, responses) — the provider-level subset of
// ProbeModelProtocols: anthropic support stays config-declared
// (anthropic_base_url), never fabricated on the openai base. The legs go
// through the SAME agent-grade pipeline as model-level probes (impl dialect
// merge, function-tool attachment, max_completion_tokens retry), so a
// provider-level yes means the leg is callable WITH tools — the false
// positive where a gateway answers a bare ping but rejects function tools
// (aqp's gpt-5.6 series) cannot recur on the provider fallback path.
// `model` is the probe body's model id (PickModel's choice).
func ProbeProviderOpenAILegs(ctx context.Context, client *http.Client, prov configdomain.Provider, impl provider.Provider, model string) (chat, responses LegResult) {
	pr := impl.ProbeRequest(model)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		chat = probeLeg(ctx, client, prov, impl, pr, model, LegChat)
	}()
	go func() {
		defer wg.Done()
		responses = probeLeg(ctx, client, prov, impl, pr, model, LegResponses)
	}()
	wg.Wait()
	return chat, responses
}

// legBody returns the generic minimal probe body for a protocol leg.
// attachProbeTool adds one trivial function-tool declaration to a leg's
// probe body, making the verdict AGENT-GRADE: coding agents always send
// tools, and real gateways exist whose endpoint answers a bare ping but
// rejects tools for the same model (aqp's gpt-5.6 series: chat/anthropic
// accept a ping, yet the backend only serves tools on /v1/responses). The
// declaration is leg-shaped (chat/anthropic/responses tool envelopes differ)
// and is merged into whatever body won — including provider dialect bodies —
// so dialect-required legs are measured with tools too. Unparseable bodies
// are sent unchanged rather than dropped.
func attachProbeTool(body []byte, leg Leg) []byte {
	var tool any
	params := map[string]any{
		"type":       "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}},
		"required":   []string{"city"},
	}
	switch leg {
	case LegChat:
		tool = map[string]any{"type": "function", "function": map[string]any{
			"name": "get_weather", "description": "Get the weather for a city", "parameters": params}}
	case LegAnthropic:
		tool = map[string]any{
			"name": "get_weather", "description": "Get the weather for a city", "input_schema": params}
	case LegResponses:
		tool = map[string]any{"type": "function",
			"name": "get_weather", "description": "Get the weather for a city", "parameters": params}
	default:
		return body
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body
	}
	doc["tools"] = []any{tool}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

func legBody(leg Leg, model string) []byte {
	switch leg {
	case LegChat:
		return provider.OpenAIProbeBody(model)
	case LegAnthropic:
		return provider.AnthropicProbeBody(model)
	case LegResponses:
		return provider.ResponsesProbeBody(model)
	}
	return nil
}

// ModelLegs is one model's full leg set from ProbeModels (input order
// preserved).
type ModelLegs struct {
	ID   string
	Legs []LegResult
}

// ProbeModels probes a batch of models with ProbeModelProtocols under a
// bounded concurrency (values < 1 degrade to sequential), preserving input
// order. Shared by `models refresh` (CLI) and the daemon's
// POST /api/models/refresh so the fan-out discipline lives in exactly one
// place; verdict classification of the legs stays with each caller.
func ProbeModels(ctx context.Context, client *http.Client, prov configdomain.Provider, impl provider.Provider, ids []string, concurrency int) []ModelLegs {
	return ProbeModelsWithCallback(ctx, client, prov, impl, ids, concurrency, nil)
}

// ProbeModelsWithCallback is ProbeModels with a per-model completion hook for
// asynchronous progress reporting. The callback runs on probe goroutines and
// must be concurrency-safe; results retain input order.
func ProbeModelsWithCallback(ctx context.Context, client *http.Client, prov configdomain.Provider, impl provider.Provider, ids []string, concurrency int, onResult func(ModelLegs)) []ModelLegs {
	if concurrency < 1 {
		concurrency = 1
	}
	out := make([]ModelLegs, len(ids))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, id := range ids {
		out[i].ID = id
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			out[i] = ModelLegs{ID: id, Legs: ProbeModelProtocols(ctx, client, prov, impl, id)}
			if onResult != nil {
				onResult(out[i])
			}
		}(i, id)
	}
	wg.Wait()
	return out
}

// PickModel picks the model id used in probe bodies: the provider's first
// configured model, else the first explicit route target pointing at it, else
// a derived route target for it. Shared by the daemon's capability probing and
// `wire record`.
func PickModel(cfg *configdomain.Config, derived map[string][]configdomain.RouteTarget, provName string) string {
	if ms := cfg.Providers[provName].Models; len(ms) > 0 {
		return ms[0]
	}
	for _, targets := range cfg.Routes {
		for _, t := range targets {
			if t.Provider == provName {
				return t.Model
			}
		}
	}
	for _, targets := range derived {
		for _, t := range targets {
			if t.Provider == provName {
				return t.Model
			}
		}
	}
	return ""
}

// LegsSummary renders a model's per-leg probe outcomes joined by " / ", e.g.
// "chat HTTP 404 / anthropic not probed (no base) / responses HTTP 400:
// invalid model". It is the drop reason of a models refresh on both the
// daemon and the CLI path; an error body's "code: message" comes from the
// same extractor Callable's own reason uses.
func LegsSummary(legs []LegResult) string {
	parts := make([]string, 0, len(legs))
	for _, leg := range legs {
		switch {
		case !leg.Probed:
			parts = append(parts, string(leg.Leg)+" not probed (no base)")
		case leg.Err != nil:
			parts = append(parts, fmt.Sprintf("%s %v", leg.Leg, leg.Err))
		default:
			if reason := errorReason(leg.Body); reason != "" {
				parts = append(parts, fmt.Sprintf("%s HTTP %d: %s", leg.Leg, leg.Status, reason))
			} else {
				parts = append(parts, fmt.Sprintf("%s HTTP %d", leg.Leg, leg.Status))
			}
		}
	}
	return strings.Join(parts, " / ")
}
