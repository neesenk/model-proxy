package probe

import (
	"net/http"
	"testing"

	"model-proxy/internal/provider"
)

type probeTranslatedImpl struct {
	stubImpl
	provider.ZhipuErrorTranslator
}

type probeAqpImpl struct {
	stubImpl
	provider.AqpErrorTranslator
}

func TestClassifyProbeReplyUsesProviderAndCommonEvidence(t *testing.T) {
	tests := []struct {
		name  string
		impl  provider.Provider
		reply provider.UpstreamReply
		want  provider.Translation
	}{
		{
			name:  "provider quota translation",
			impl:  probeTranslatedImpl{},
			reply: provider.UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"error":{"code":"1113","message":"余额不足或无可用资源包,请充值。"}}`)},
			want:  provider.Translation{Fault: provider.FaultRateLimited, Limit: provider.LimitQuota},
		},
		{
			name:  "compass model protocol entitlement",
			impl:  probeAqpImpl{},
			reply: provider.UpstreamReply{Status: http.StatusForbidden, Body: []byte(`{"error":{"message":"model m does not have access to responses api"}}`)},
			want:  provider.Translation{Fault: provider.FaultModelDenied},
		},
		{
			name:  "common model denial",
			impl:  stubImpl{},
			reply: provider.UpstreamReply{Status: http.StatusForbidden, Body: []byte(`{"error":{"message":"model not found"}}`)},
			want:  provider.Translation{Fault: provider.FaultModelDenied},
		},
		{
			name:  "ordinary 502 has no model denial evidence",
			impl:  stubImpl{},
			reply: provider.UpstreamReply{Status: http.StatusBadGateway, Body: []byte(`{"error":{"message":"upstream connect error"}}`)},
			want:  provider.Translation{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyProbeReply(tc.impl, tc.reply)
			if got != tc.want {
				t.Fatalf("classifyProbeReply = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLegResultModelFault(t *testing.T) {
	leg := LegResult{Translation: provider.Translation{Fault: provider.FaultRateLimited, Limit: provider.LimitQuota}}
	denied, limit, account := leg.ModelFault()
	if denied || limit != "quota" || account {
		t.Fatalf("ModelFault = %v, %q, %v; want false, quota, false", denied, limit, account)
	}
	leg.Translation = provider.Translation{Fault: provider.FaultModelDenied}
	denied, limit, account = leg.ModelFault()
	if !denied || limit != "" || account {
		t.Fatalf("ModelFault = %v, %q, %v; want true, empty, false", denied, limit, account)
	}
}
