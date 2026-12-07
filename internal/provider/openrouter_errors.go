package provider

import "strings"

// OpenRouterErrorTranslator renders OpenRouter's error dialect into the
// common faults. OpenRouterProvider embeds it; the forward path reaches it
// through ErrorTranslator and never names the vendor.
type OpenRouterErrorTranslator struct{}

// TranslateError maps one OpenRouter answer to the common fault it means.
// OpenRouter answers a spent credit balance with 402 and names the spent
// budget in error.metadata.limit_source (openrouter_credits /
// openrouter_key_limit / openrouter_in_flight_budget), or spells it in the
// classic "Not enough credits" message (docs/backend-contracts.md,
// OpenRouter). Both mean rate limited (quota); the horizon is the forward
// path's to read (a body reset hint such as "Limit resets in 3 hours" is the
// common reset grammar). The evidence is read from the envelope itself, and
// only on the statuses a budget is refused on — the same words on a 5xx
// belong to the 5xx.
func (OpenRouterErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if !budgetDeniedStatus(reply.Status) {
		return Translation{}, false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return Translation{}, false
	}
	if envelope.Error.Metadata.LimitSource != "" ||
		strings.Contains(strings.ToLower(envelope.Error.Message), "not enough credits") {
		return Translation{Fault: FaultRateLimited, Limit: LimitQuota}, true
	}
	return Translation{}, false
}
