package provider

import (
	"net/http"
	"testing"
)

// TestSpentBudgetTranslateError pins the spent-budget and model-denial
// dialects the common layer used to spell for every provider, one block per
// vendor. A claimed reply carries wording on record for that vendor in this
// repository — a wire fixture, a vendor-named fixture or a documented error
// code — and a vendor leaves every other vendor's recorded reply alone. What
// a spent budget then means (cooldown, failover) is the forward path's policy
// and is not decided here.
func TestSpentBudgetTranslateError(t *testing.T) {
	type named struct {
		name  string
		reply UpstreamReply
	}
	// The recorded replies, named by the vendor on record for the wording.
	deepseekBalance := UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"Insufficient Balance","type":"insufficient_balance","param":null,"code":"invalid_request_error"}}`)}
	mimoBalance := UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"Insufficient account balance"}}`)}
	zhipuBalance := UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"error":{"code":"1113","message":"余额不足或无可用资源包,请充值。"}}`)}
	qwenQuota := UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"code":"ArrearQuotaExceeded","message":"Allocated quota exceeded"}`)}
	typesafeModel := UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`api_usage_error: Unknown model`)}

	spent := Translation{Fault: FaultRateLimited, Limit: LimitQuota}
	vendors := []struct {
		name       string
		translator ErrorTranslator
		want       Translation
		claims     []named
		silent     []named
	}{
		{
			// "Insufficient Balance" is this vendor's 402 fixture in
			// internal/cli/mcpserver; decision 66 records the transient 402
			// 余额不足 (phrase and status on record, not the bytes — the
			// envelope below is this vendor's recorded 402 shape).
			name:       "deepseek",
			translator: DeepSeekErrorTranslator{},
			want:       spent,
			claims: []named{
				{"insufficient balance 402", deepseekBalance},
				{"余额不足 402", UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"余额不足，请充值后重试"}}`)}},
			},
			silent: []named{{"mimo account balance", mimoBalance}, {"qwen-plan quota", qwenQuota}, {"typesafe model", typesafeModel}},
		},
		{
			// The official error codes answer a spent pay-as-you-go balance
			// 402 "Insufficient Balance" ("Insufficient account balance"); the
			// bytes were never captured. The first wording is on record for
			// deepseek too, so both vendors claim it.
			name:       "mimo",
			translator: MiMoErrorTranslator{},
			want:       spent,
			claims: []named{
				{"account balance 402", mimoBalance},
				{"insufficient balance 402", deepseekBalance},
			},
			silent: []named{{"zhipu balance", zhipuBalance}, {"qwen-plan quota", qwenQuota}, {"typesafe model", typesafeModel}},
		},
		{
			// testdata/wire/chat_zhipu.err: 429, code 1113.
			name:       "zhipu",
			translator: ZhipuErrorTranslator{},
			want:       spent,
			claims:     []named{{"balance or resource pack 429", zhipuBalance}},
			silent:     []named{{"deepseek balance", deepseekBalance}, {"mimo balance", mimoBalance}, {"qwen-plan quota", qwenQuota}, {"typesafe model", typesafeModel}},
		},
		{
			// The documented window exhaustion: 429 "Allocated quota exceeded".
			name:       "qwen-plan",
			translator: QwenPlanErrorTranslator{},
			want:       spent,
			claims:     []named{{"allocated quota exceeded 429", qwenQuota}},
			silent:     []named{{"deepseek balance", deepseekBalance}, {"mimo balance", mimoBalance}, {"zhipu balance", zhipuBalance}, {"typesafe model", typesafeModel}},
		},
		{
			// backend-contracts: /systemone refuses a model id it does not
			// serve with "api_usage_error: Unknown model" (the status was not
			// recorded; the denial statuses are 400 and 403).
			name:       "typesafe",
			translator: TypeSafeErrorTranslator{},
			want:       Translation{Fault: FaultModelDenied},
			claims: []named{
				{"unknown model 400", typesafeModel},
				{"unknown model 403", UpstreamReply{Status: http.StatusForbidden, Body: typesafeModel.Body}},
				{"unknown model in an envelope", UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`{"error":{"type":"api_usage_error","message":"Unknown model"}}`)}},
			},
			silent: []named{{"deepseek balance", deepseekBalance}, {"mimo balance", mimoBalance}, {"zhipu balance", zhipuBalance}, {"qwen-plan quota", qwenQuota}},
		},
	}
	for _, vendor := range vendors {
		t.Run(vendor.name, func(t *testing.T) {
			for _, claim := range vendor.claims {
				t.Run(claim.name, func(t *testing.T) {
					if got, ok := vendor.translator.TranslateError(claim.reply); !ok || got != vendor.want {
						t.Fatalf("TranslateError(%d %s) = %+v ok=%v, want %+v", claim.reply.Status, claim.reply.Body, got, ok, vendor.want)
					}
				})
			}
			for _, quiet := range vendor.silent {
				t.Run("leaves "+quiet.name+" alone", func(t *testing.T) {
					if got, ok := vendor.translator.TranslateError(quiet.reply); ok {
						t.Fatalf("TranslateError(%d %s) = %+v: not this vendor's wording", quiet.reply.Status, quiet.reply.Body, got)
					}
				})
			}
			if vendor.want.Fault != FaultRateLimited {
				return
			}
			// Evidence is the envelope's own message on a budget status —
			// nothing else.
			spoken := vendor.claims[0].reply.Body
			for _, test := range []named{
				{"the wording on a 5xx", UpstreamReply{Status: http.StatusInternalServerError, Body: spoken}},
				{"the wording on a 400", UpstreamReply{Status: http.StatusBadRequest, Body: spoken}},
				{"the wording on success", UpstreamReply{Status: http.StatusOK, Body: spoken}},
				{"the wording outside the message", UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"invalid user field"},"debug":{"note":"Insufficient Balance, Insufficient account balance, 余额不足, quota exceeded"}}`)}},
				{"the wording in a msg field", UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"code":429,"msg":"余额不足，请充值"}`)}},
				{"the wording without an envelope", UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`Insufficient Balance`)}},
				{"empty body", UpstreamReply{Status: http.StatusPaymentRequired}},
			} {
				t.Run(test.name, func(t *testing.T) {
					if got, ok := vendor.translator.TranslateError(test.reply); ok {
						t.Errorf("TranslateError(%d %s) = %+v, want not translated", test.reply.Status, test.reply.Body, got)
					}
				})
			}
		})
	}
}

// TestSpentBudgetTranslatorsAreEmbedded pins the wiring: the provider the
// forward path holds implements the translator seam and carries ITS vendor's
// dialect, so it is consulted without the forward path knowing the vendor.
func TestSpentBudgetTranslatorsAreEmbedded(t *testing.T) {
	embedded := map[string]struct {
		impl  Provider
		reply UpstreamReply
		want  Translation
	}{
		"deepseek":  {&DeepSeekProvider{}, UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"Insufficient Balance"}}`)}, Translation{Fault: FaultRateLimited, Limit: LimitQuota}},
		"mimo":      {&MiMoProvider{}, UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"Insufficient account balance"}}`)}, Translation{Fault: FaultRateLimited, Limit: LimitQuota}},
		"zhipu":     {&ZhipuProvider{}, UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"error":{"code":"1113","message":"余额不足或无可用资源包,请充值。"}}`)}, Translation{Fault: FaultRateLimited, Limit: LimitQuota}},
		"qwen-plan": {&QwenPlanProvider{}, UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"code":"ArrearQuotaExceeded","message":"Allocated quota exceeded"}`)}, Translation{Fault: FaultRateLimited, Limit: LimitQuota}},
		"typesafe":  {&TypeSafeProvider{}, UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`api_usage_error: Unknown model`)}, Translation{Fault: FaultModelDenied}},
	}
	for name, vendor := range embedded {
		t.Run(name, func(t *testing.T) {
			translator, ok := vendor.impl.(ErrorTranslator)
			if !ok {
				t.Fatalf("*%sProvider does not implement ErrorTranslator", name)
			}
			if got, ok := translator.TranslateError(vendor.reply); !ok || got != vendor.want {
				t.Errorf("through the Provider interface = %+v ok=%v, want %+v", got, ok, vendor.want)
			}
		})
	}
}
