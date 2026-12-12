package provider

import "net/http"

// ClassifyFailure is the one entry through which upstream error replies are
// classified across forwarding and model-protocol probes. The vendor's own
// ErrorTranslator is asked first; an answer it does not claim is read by the
// vendor-agnostic common rules.
func ClassifyFailure(impl Provider, reply UpstreamReply) Translation {
	if translator, ok := impl.(ErrorTranslator); ok {
		if translation, ok := translator.TranslateError(reply); ok {
			return translation
		}
	}
	return commonFailure(reply)
}

// commonFailure reads an answer by the rules that name no vendor — the bare
// status semantics and the conventions of the API families the proxy speaks.
// One answer yields one fault; where several rules match, the order below is
// the precedence (an account fact outranks a model lock, a quota proof
// outranks both).
func commonFailure(reply UpstreamReply) Translation {
	status, body := reply.Status, reply.Body
	switch {
	case status == http.StatusTooManyRequests:
		translation := Translation{Fault: FaultRateLimited}
		if kind := classify429(body); kind != LimitTransient {
			translation.Limit = kind
		}
		return translation
	case (status == http.StatusForbidden || status == http.StatusPaymentRequired) && len(body) > 0 && classify429(body) != LimitTransient:
		return Translation{Fault: FaultRateLimited, Limit: classify429(body)}
	case IsContextOverflow(status, body):
		return Translation{Fault: FaultContextOverflow}
	case status == http.StatusNotFound || IsModelDenied(status, body):
		return Translation{Fault: FaultModelDenied}
	case status == http.StatusForbidden && accountDisabled(body):
		return Translation{Fault: FaultAccountDenied, Denial: DenialAccountDisabled}
	case status == http.StatusForbidden && GatewayRefused(reply.Header, body):
		return Translation{Fault: FaultGatewayRefused}
	case requestShapeStatus(status):
		if IsDeveloperRoleRejection(status, body) {
			return Translation{Fault: FaultDeveloperRole}
		}
	case status >= 500 && IsContentRefusal(body):
		return Translation{Fault: FaultContentRefusal}
	}
	return Translation{Fault: FaultNone}
}
