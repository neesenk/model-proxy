package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// AqpErrorTranslator renders the compass gateway's error dialect — the
// upstream behind aqp and shopee accounts — into the common faults.
// AqpProvider embeds it; the forward path reaches it through ErrorTranslator
// and never names the vendor.
type AqpErrorTranslator struct{}

// TranslateError maps one compass answer to the common fault it means. Every
// shape is the bytes recorded on the wire (docs/backend-contracts.md, compass
// 网关契约):
//
//   - a project out of budget answers 402 with a retcode envelope that spells
//     none of the quota words — {"retcode":40200,"message":"Project: <id>, no
//     available budget"} (2026-12-01 00:03:05: committed raw to a batch client
//     while the route's other accounts served the model) → rate limited
//     (quota);
//   - a model the endpoint does not serve answers 400 with
//     {"retcode":40403,"message":"Model not supported by this endpoint"} →
//     model denied. A plan-tier "not supported" is not about the model;
//   - a model that wants the adaptive thinking spelling rejects budget-based
//     thinking with 400 ("thinking.type.enabled" is not supported for this
//     model. Use "thinking.type.adaptive") → the thinking lesson.
//
// The evidence is read from the envelope's own message — the flattened
// retcode form or the nested error object — never as loose text: an error
// page or a request echoing the words says nothing about the account.
func (AqpErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if reply.Status < http.StatusBadRequest {
		return Translation{}, false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return Translation{}, false
	}
	message := strings.ToLower(envelope.Message + " " + envelope.Error.Message)
	switch {
	case budgetDeniedStatus(reply.Status) && strings.Contains(message, "no available budget"):
		return Translation{Fault: FaultRateLimited, Limit: LimitQuota}, true
	case modelDeniedStatus(reply.Status) && strings.Contains(message, "model not supported by this endpoint"):
		return Translation{Fault: FaultModelDenied}, true
	case reply.Status == http.StatusBadRequest && thinkingAdaptiveWanted(message):
		return Translation{Fault: FaultThinkingAdaptive}, true
	}
	return Translation{}, false
}

// ClassifyModelProbe adds compass-only model-routing and protocol-entitlement
// facts to the probe classifier. TranslateError deliberately does NOT claim
// them: the forward path's generic failure policy stays unchanged.
func (translator AqpErrorTranslator) ClassifyModelProbe(reply UpstreamReply) (Translation, bool) {
	if compassModelProbeNoBackend(reply) || compassModelProbeEntitlement(reply) {
		return Translation{Fault: FaultModelDenied}, true
	}
	return translator.TranslateError(reply)
}

func compassModelProbeEntitlement(reply UpstreamReply) bool {
	if !modelDeniedStatus(reply.Status) {
		return false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return false
	}
	message := strings.ToLower(envelope.Message + " " + envelope.Error.Message)
	return strings.Contains(message, "does not have access to responses api") ||
		strings.Contains(message, "not allowed to sample from this model")
}

func compassModelProbeNoBackend(reply UpstreamReply) bool {
	if reply.Status != http.StatusBadGateway {
		return false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return false
	}
	if compassNoBackendEnvelope(envelope) {
		return true
	}
	// The chat/responses form wraps the upstream JSON error in the outer
	// message string; the anthropic form carries it directly.
	var nested errorEnvelope
	if json.Unmarshal([]byte(envelope.Message), &nested) != nil {
		return false
	}
	return compassNoBackendEnvelope(nested)
}

func compassNoBackendEnvelope(envelope errorEnvelope) bool {
	message := strings.ToLower(envelope.Message + " " + envelope.Error.Message)
	return fmt.Sprint(envelope.Error.Code) == "502003" && strings.Contains(message, "no available service")
}

// thinkingAdaptiveWanted reads the 400 message (lowercased) of an anthropic
// dialect upstream that rejects budget-based thinking on a model that wants
// the adaptive spelling. It names the thinking type, a rejection and the
// adaptive spelling; a parameter rejection mentions neither the first nor
// the last.
func thinkingAdaptiveWanted(lower string) bool {
	return strings.Contains(lower, "thinking.type") &&
		(strings.Contains(lower, "not supported") || strings.Contains(lower, "unsupported")) &&
		strings.Contains(lower, "adaptive")
}
