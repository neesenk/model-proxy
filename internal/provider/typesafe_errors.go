package provider

import "bytes"

// TypeSafeErrorTranslator renders TypeSafe's error dialect into the common
// faults. TypeSafeProvider embeds it; the forward path reaches it through
// ErrorTranslator and never names the vendor.
type TypeSafeErrorTranslator struct{}

// TranslateError maps one TypeSafe System One answer to the common fault it
// means:
//
//   - an unknown model: /systemone refuses a model id it does not serve with
//     "api_usage_error: Unknown model" (observed 2026-09: the short family id
//     that GET /v1/models lists is refused). The model is refused — not the
//     key, not the request → a model denial, which locks (provider, model)
//     and fails over. A missing route is 404 and needs no translation.
func (TypeSafeErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if !modelDeniedStatus(reply.Status) || !bytes.Contains(bytes.ToLower(reply.Body), []byte("unknown model")) {
		return Translation{}, false
	}
	return Translation{Fault: FaultModelDenied}, true
}
