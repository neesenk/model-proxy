// Package probe owns ALL provider probe execution: the single request-build +
// send recipe (Do), the model callability probe (Callable/Exchange) used by
// CLI (`model-proxy test`, `models refresh`) and the Web active-probe port,
// and the three-protocol matrix probe (ProbeModelProtocols) shared by the
// daemon's startup capability probing, `models refresh` and `wire record`.
// Provider construction and credential binding stay in the application. This
// package executes the exchanges and reads each answer's vendor/common
// meaning (classifyProbeReply → targetexec.ClassifyFailure) into the leg's
// Translation; what that means for routing — model-protocol verdicts, causes
// and retry policy — is internal/runtime/wirecap's.
package probe

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// Result is one probe exchange outcome. Status 0 means the request never
// reached an HTTP exchange (build/auth/network error) — Reason explains it.
type Result struct {
	OK      bool
	Status  int
	Reason  string
	Latency time.Duration
}

// Callability is one callability probe's outcome with the raw evidence kept:
// Err is the build/auth/network error when no HTTP exchange completed (Status
// is 0 then), Body the upstream's answer otherwise. Callable flattens this to
// (ok, status, reason); callers that must tell a DEFINITIVE model rejection
// apart from a transient failure (wirecap.ClassifyModelStatus) need Err and
// Body, not just the flattened text.
type Callability struct {
	OK     bool
	Status int
	Reason string
	Err    error
	Body   []byte
}

// Callable sends a minimal request for modelID to the provider's configured
// base_url, using that provider's call rules (protocol/path/auth/rewrite/
// extra-headers via the provider implementation), and returns whether the
// upstream answered 2xx. prov is the provider CONFIG (base urls, headers);
// impl is the provider IMPLEMENTATION (ProbeRequest, RewriteRequest,
// AuthHeaders, ExtraHeaders). A non-2xx that rejects `max_tokens` in favor of
// `max_completion_tokens` (newer OpenAI-shaped models) triggers ONE retry with
// the renamed parameter before the model is judged uncallable. A
// build/auth/network error is reported as ok=false with reason set (status 0).
// How callers read a non-2xx is their policy: wirecap.ClassifyModelStatus
// keeps an inconclusive (transient 429/5xx/auth/network) model rather than
// dropping it on one hiccup.
//
// Legs: the FIRST leg mirrors forward's base selection — the anthropic base
// + /v1/messages when configured (the Claude Code path), else the impl's own
// probe shape on the openai base (pure-decisions providers probe their
// decisions base with the impl's shape). Gateways exist that enforce
// PER-MODEL protocols (OpenCode Go, live 2026-09: a chat-only model
// hard-rejects /v1/messages and a responses-only model hard-rejects
// /chat/completions with 400 ModelProtocolUnsupported), so a leg drawing
// exactly that rejection retries the remaining configured legs — the model
// may be callable over another protocol. Any other failure (auth, rate
// limit, other 4xx, 5xx, network) keeps the single-probe semantics: no
// fallback, the failed leg's outcome is reported.
func Callable(ctx context.Context, client *http.Client, prov configdomain.Provider, impl provider.Provider, modelID string) (ok bool, status int, reason string) {
	res := CallableWithEvidence(ctx, client, prov, impl, modelID)
	return res.OK, res.Status, res.Reason
}

// CallableWithEvidence is Callable with the outcome's evidence intact.
func CallableWithEvidence(ctx context.Context, client *http.Client, prov configdomain.Provider, impl provider.Provider, modelID string) Callability {
	// Ask the provider implementation for its probe request shape (path + body).
	// Each provider owns its probe path/body in its own file.
	pr := impl.ProbeRequest(modelID)

	// Ordered probe legs: primary first (mirrors forward's base selection),
	// then — only reached on a per-model protocol rejection — the remaining
	// configured legs.
	type legReq struct {
		base, path string
		body       []byte
	}
	var legs []legReq
	switch {
	case prov.AnthropicBaseURL != "":
		// The impl's ProbeRequest may be openai-shaped; on the anthropic base
		// the probe must speak anthropic (path + body), otherwise strict bases
		// 404 (deepseek) and lenient ones get tested with the wrong protocol
		// shape (zhipu's gateway accepts /chat/completions on the anthropic
		// base).
		legs = append(legs, legReq{prov.AnthropicBaseURL, "/v1/messages", provider.AnthropicProbeBody(modelID)})
		if prov.OpenAIBaseURL != "" {
			legs = append(legs,
				legReq{prov.OpenAIBaseURL, "/chat/completions", provider.OpenAIProbeBody(modelID)},
				legReq{prov.OpenAIBaseURL, "/responses", provider.ResponsesProbeBody(modelID)})
		}
	case prov.OpenAIBaseURL != "":
		legs = append(legs, legReq{prov.OpenAIBaseURL, pr.Path, pr.Body})
		// Cross-leg fallback for openai-base primaries too: only the canonical
		// chat/responses shapes have a generic sibling body (exotic impl
		// dialects keep their single leg — nothing generic to fall back to).
		switch pr.Path {
		case "/chat/completions":
			legs = append(legs, legReq{prov.OpenAIBaseURL, "/responses", provider.ResponsesProbeBody(modelID)})
		case "/responses":
			legs = append(legs, legReq{prov.OpenAIBaseURL, "/chat/completions", provider.OpenAIProbeBody(modelID)})
		}
	case prov.DecisionsBaseURL != "":
		// A pure-decisions provider (typesafe: no chat bases) is probed on its
		// decisions base with the impl's own ProbeRequest shape (System One),
		// never rewritten.
		legs = append(legs, legReq{prov.DecisionsBaseURL, pr.Path, pr.Body})
	default:
		// No base at all: keep the historic request shape so Do surfaces the
		// build error exactly as before.
		legs = append(legs, legReq{"", pr.Path, pr.Body})
	}

	var rep Reply
	for _, leg := range legs {
		var err error
		rep, err = doCallability(ctx, client, prov, impl, Request{
			BaseURL: leg.base,
			Method:  pr.Method,
			Path:    leg.path,
			Body:    leg.body,
		})
		if err != nil {
			return Callability{Reason: err.Error(), Err: err}
		}
		if rep.Status >= 200 && rep.Status < 300 {
			return Callability{OK: true, Status: rep.Status}
		}
		if rep.Status != http.StatusBadRequest || !modelProtocolUnsupported(rep.Body) {
			break
		}
		// Per-model protocol rejection: the model lives on another leg — try it.
	}
	return Callability{Status: rep.Status, Reason: reasonForBody(rep.Body), Body: rep.Body}
}

// Exchange is the latency-timed form of Callable.
func Exchange(ctx context.Context, client *http.Client, prov configdomain.Provider, impl provider.Provider, modelID string) Result {
	start := time.Now()
	ok, status, r := Callable(ctx, client, prov, impl, modelID)
	return Result{OK: ok, Status: status, Reason: r, Latency: time.Since(start)}
}

// modelProtocolUnsupported reports whether an upstream error body is the
// per-model protocol rejection: a definitive statement that the model is
// served on a DIFFERENT protocol, not a request error. OpenCode Go returns
// {"type":"error","error":{"type":"ModelProtocolUnsupported",...}} (live
// 2026-09); the code field is accepted too for gateways that mirror the
// marker there. Only a 400 carrying this exact marker triggers Callable's
// cross-leg fallback (the status gate lives at the call site) — any other
// status or body keeps single-probe semantics.
func modelProtocolUnsupported(body []byte) bool {
	var ej struct {
		Error *struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &ej) != nil || ej.Error == nil {
		return false
	}
	return ej.Error.Code == "ModelProtocolUnsupported" || ej.Error.Type == "ModelProtocolUnsupported"
}

// errorReason extracts a short "code: message" from an OpenAI-style error
// body; "" when the body is not such an envelope.
func errorReason(body []byte) string {
	var ej struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &ej) == nil && ej.Error != nil {
		code := ej.Error.Code
		if code == "" {
			code = ej.Error.Type
		}
		// The upstream appends a long, useless "Request id: <hex>" to the
		// message - strip it so the drop summary stays readable.
		msg := strings.TrimSpace(StripRequestID(ej.Error.Message))
		switch {
		case code != "" && msg != "":
			return code + ": " + msg
		case code != "":
			return code
		case msg != "":
			return msg
		}
	}
	return ""
}

// Reason extracts a short "code: message" from an OpenAI-style error body,
// falling back to the raw body (truncated) when the shape doesn't parse.
func reasonForBody(body []byte) string {
	if reason := errorReason(body); reason != "" {
		return reason
	}
	s := strings.TrimSpace(StripRequestID(string(body)))
	return truncate(s, 160)
}

// StripRequestID removes a trailing " Request id: <token>" (case-insensitive)
// from an upstream error message. Volcengine appends this to every error body;
// it's noise in the filter summary.
func StripRequestID(s string) string {
	if i := strings.LastIndex(strings.ToLower(s), " request id:"); i >= 0 {
		return strings.TrimRight(s[:i], " ")
	}
	return s
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
