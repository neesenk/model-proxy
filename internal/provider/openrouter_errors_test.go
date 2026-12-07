package provider

import (
	"net/http"
	"testing"
)

// TestOpenRouterTranslateError pins OpenRouter's error dialect against the
// bodies recorded in docs/backend-contracts.md (OpenRouter 契约): every 402
// shape that proves a spent budget is rate limited (quota); what that then
// does is the forward path's policy and is not decided here.
func TestOpenRouterTranslateError(t *testing.T) {
	translated := []struct {
		name string
		body string
	}{
		{
			name: "in-flight budget named in metadata",
			body: `{"error":{"message":"This request would exceed your available credits given your current in-flight requests. Please try again after your in-flight requests have completed, or reduce your prompt size.","code":402,"metadata":{"limit_source":"openrouter_in_flight_budget"}}}`,
		},
		{
			name: "credits named in metadata",
			body: `{"error":{"message":"Not enough credits: 0.05 required, but only 0.02 remaining on your key. Please add more credits and try again.","code":402,"metadata":{"limit_source":"openrouter_credits"}}}`,
		},
		{
			name: "key spending limit named in metadata",
			body: `{"error":{"message":"Key spending limit reached: 1.0 USD. Limit resets in 3 hours.","code":402,"metadata":{"limit_source":"openrouter_key_limit"}}}`,
		},
		{
			// The credits message also exists without metadata on some
			// surfaces.
			name: "the classic credits message without metadata",
			body: `{"error":{"message":"Not enough credits: 10 required, but only 1 remaining."}}`,
		},
	}
	var translator OpenRouterErrorTranslator
	for _, status := range []int{http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests} {
		for _, test := range translated {
			t.Run(http.StatusText(status)+" "+test.name, func(t *testing.T) {
				reply := UpstreamReply{Status: status, Body: []byte(test.body)}
				got, ok := translator.TranslateError(reply)
				if !ok || got != (Translation{Fault: FaultRateLimited, Limit: LimitQuota}) {
					t.Fatalf("TranslateError(%d %s) = %+v ok=%v, want rate limited (quota)", status, test.body, got, ok)
				}
			})
		}
	}

	// Everything else is not this vendor's evidence: the forward path's
	// common rules apply to the answer unchanged.
	untranslated := []struct {
		name   string
		status int
		body   string
	}{
		{"an ordinary 402", http.StatusPaymentRequired, `{"error":{"message":"payment required","code":402}}`},
		{"a numeric error code alone", http.StatusPaymentRequired, `{"error":{"message":"forbidden","code":402,"metadata":{"rate_limit":true}}}`},
		{
			// The budget words on a 5xx belong to the 5xx.
			name:   "the credits words on a 5xx",
			status: http.StatusBadGateway,
			body:   `{"error":{"message":"Not enough credits could be fetched","code":502,"metadata":{"limit_source":"openrouter_credits"}}}`,
		},
		{"a request echoing the metadata", http.StatusPaymentRequired, `{"error":{"message":"invalid field"},"request":{"metadata":{"limit_source":"openrouter_credits"}}}`},
		{"non-JSON body", http.StatusPaymentRequired, `Not enough credits`},
		{"success", http.StatusOK, `{"error":{"message":"Not enough credits","code":402,"metadata":{"limit_source":"openrouter_credits"}}}`},
	}
	for _, test := range untranslated {
		t.Run(test.name, func(t *testing.T) {
			if got, ok := translator.TranslateError(UpstreamReply{Status: test.status, Body: []byte(test.body)}); ok {
				t.Errorf("TranslateError(%d %s) = %+v, want not translated", test.status, test.body, got)
			}
		})
	}
}

// TestOpenRouterProviderTranslatesErrors pins the wiring: the provider the
// forward path holds implements the translator seam, so its dialect is
// consulted without the forward path knowing the vendor.
func TestOpenRouterProviderTranslatesErrors(t *testing.T) {
	var impl Provider = &OpenRouterProvider{}
	translator, ok := impl.(ErrorTranslator)
	if !ok {
		t.Fatal("*OpenRouterProvider does not implement ErrorTranslator")
	}
	if got, ok := translator.TranslateError(UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"error":{"message":"Not enough credits: 10 required, but only 1 remaining."}}`)}); !ok || got.Fault != FaultRateLimited {
		t.Errorf("through the Provider interface = %+v ok=%v, want FaultRateLimited", got, ok)
	}
}
