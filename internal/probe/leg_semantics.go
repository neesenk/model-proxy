package probe

import (
	"model-proxy/internal/provider"
	"model-proxy/internal/targetexec"
)

// classifyProbeReply converts one raw upstream answer into provider-owned
// evidence. Vendor translators run first; the common fallbacks are deliberately
// limited to facts the probe can use without importing forward policy.
func classifyProbeReply(impl provider.Provider, reply provider.UpstreamReply) provider.Translation {
	if classifier, ok := impl.(provider.ModelProbeClassifier); ok {
		if translation, ok := classifier.ClassifyModelProbe(reply); ok {
			return translation
		}
	}
	return targetexec.ClassifyFailure(impl, reply)
}

// ModelFault implements wirecap.ModelLegEvidence without importing wirecap:
// the probe package reports provider facts; the verdict package owns what
// those facts mean for routing and retry.
func (r LegResult) ModelFault() (modelDenied bool, rateLimit string, accountDenied bool) {
	switch r.Translation.Fault {
	case provider.FaultModelDenied:
		return true, "", false
	case provider.FaultRateLimited:
		kind := string(r.Translation.Limit)
		if kind == "" {
			kind = string(provider.LimitTransient)
		}
		return false, kind, false
	case provider.FaultAccountDenied, provider.FaultGatewayRefused:
		return false, "", true
	default:
		return false, "", false
	}
}
