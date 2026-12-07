package targetexec

import (
	"net/http"

	"model-proxy/internal/provider"
)

// The common layer speaks only in common faults. provider.Fault names what an
// upstream answer MEANS; the policy for each fault is written once in this
// package. How a given vendor spells a fault is that vendor's knowledge and
// lives in its provider implementation (provider.ErrorTranslator) —
// ClassifyFailure asks the provider first and only then reads the answer by
// the rules that name no vendor. executor.go must not import the provider
// package (architecture_target_execution_contract_test.go), so the seam's
// vocabulary is re-exported here.
type (
	Fault         = provider.Fault
	Translation   = provider.Translation
	UpstreamReply = provider.UpstreamReply
)

const (
	FaultNone             = provider.FaultNone
	FaultRateLimited      = provider.FaultRateLimited
	FaultAccountDenied    = provider.FaultAccountDenied
	FaultModelDenied      = provider.FaultModelDenied
	FaultContextOverflow  = provider.FaultContextOverflow
	FaultUnsupportedParam = provider.FaultUnsupportedParam
	FaultDeveloperRole    = provider.FaultDeveloperRole
	FaultThinkingAdaptive = provider.FaultThinkingAdaptive
	FaultContentRefusal   = provider.FaultContentRefusal
	FaultGatewayRefused   = provider.FaultGatewayRefused
)

// ClassifyFailure is the one entry through which the forward path reads a
// failed upstream answer: every path that calls an upstream (the executor,
// BufferedLeg, the decisions selector leg, the guard adjudication seam)
// classifies exactly once, here, and nowhere else. The vendor's own
// translator is asked first; an answer it does not claim is read by the
// common rules.
func ClassifyFailure(impl provider.Provider, reply UpstreamReply) Translation {
	if translator, ok := impl.(provider.ErrorTranslator); ok {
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
		if kind := classify429(body); kind != RateLimitTransient {
			translation.Limit = LimitKind(kind)
		}
		return translation
	case (status == http.StatusForbidden || status == http.StatusPaymentRequired) && len(body) > 0 && classify429(body) != RateLimitTransient:
		return Translation{Fault: FaultRateLimited, Limit: LimitKind(classify429(body))}
	case IsContextOverflow(status, body):
		return Translation{Fault: FaultContextOverflow}
	case status == http.StatusNotFound || IsModelDenied(status, body):
		return Translation{Fault: FaultModelDenied}
	case status == http.StatusForbidden && accountDisabled(body):
		return Translation{Fault: FaultAccountDenied, Denial: DenialAccountDisabled}
	case status == http.StatusForbidden && gatewayRefused(reply.Header, body):
		return Translation{Fault: FaultGatewayRefused}
	case requestShapeStatus(status):
		if param, ok := ParseUnsupportedParam(body); ok {
			return Translation{Fault: FaultUnsupportedParam, Param: param}
		}
		if IsDeveloperRoleRejection(status, body) {
			return Translation{Fault: FaultDeveloperRole}
		}
		if IsThinkingDialectRejection(status, body) {
			return Translation{Fault: FaultThinkingAdaptive}
		}
	case status >= 500 && IsContentRefusal(body):
		return Translation{Fault: FaultContentRefusal}
	}
	return Translation{Fault: FaultNone}
}
