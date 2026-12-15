package provider

import (
	"net/http"
	"testing"
)

// TestAqpTranslateError pins the compass gateway's error dialect against the
// bodies recorded on the wire. The translator maps each answer to the common
// fault it means; what that fault then does (cooldown, failover, model lock,
// the thinking lesson) is the forward path's policy and is not decided here.
func TestAqpTranslateError(t *testing.T) {
	const (
		budget = `{"retcode":40200,"message":"Project: 0123456789abcdef0123456789abcdef, no available budget"}`
		model  = `{"retcode":40403,"message":"Model not supported by this endpoint"}`
		// The wire shape: a JSON error envelope served as text/plain.
		thinking = `{"type":"error","error":{"type":"invalid_request_error","message":"\"thinking.type.enabled\" is not supported for this model. Use \"thinking.type.adaptive\""}}`
	)
	translated := []struct {
		name  string
		reply UpstreamReply
		want  Translation
	}{
		{
			// 2026-12-01 00:03:05: committed raw to a batch client while the
			// route's other accounts served the same model.
			name:  "a project out of budget is a 402 that means rate limited (quota)",
			reply: UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(budget)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitQuota},
		},
		{
			name:  "the budget sentence on a 403 or a 429 means the same",
			reply: UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(budget)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitQuota},
		},
		{
			name:  "a model the endpoint does not serve is model denied",
			reply: UpstreamReply{Status: http.StatusBadRequest, Body: []byte(model)},
			want:  Translation{Fault: FaultModelDenied},
		},
		{
			name:  "the same on a 403",
			reply: UpstreamReply{Status: http.StatusForbidden, Body: []byte(model)},
			want:  Translation{Fault: FaultModelDenied},
		},
		{
			name:  "budget-based thinking on a model that wants the adaptive spelling",
			reply: UpstreamReply{Status: http.StatusBadRequest, Body: []byte(thinking)},
			want:  Translation{Fault: FaultThinkingAdaptive},
		},
		{
			name:  "429005 model frequency rate limit is explicit transient (not concurrency)",
			reply: UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"message":"{\"error\":{\"type\":\"rate_limit_error\",\"code\":\"429005\",\"message\":\"Requests exceed the current model 4000 rate limit. Please reduce the request frequency or contact Tencent Cloud support to request a higher limit.\"}}"}`)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitTransient},
		},
	}
	var translator AqpErrorTranslator
	for _, test := range translated {
		t.Run(test.name, func(t *testing.T) {
			got, ok := translator.TranslateError(test.reply)
			if !ok {
				t.Fatalf("TranslateError(%d %s) = not translated, want %+v", test.reply.Status, test.reply.Body, test.want)
			}
			if got != test.want {
				t.Errorf("TranslateError(%d %s) = %+v, want %+v", test.reply.Status, test.reply.Body, got, test.want)
			}
		})
	}

	// Everything else is not this vendor's evidence: the forward path's
	// common rules apply to the answer unchanged.
	untranslated := []struct {
		name  string
		reply UpstreamReply
	}{
		{"an ordinary 402", UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"retcode":40200,"message":"payment required"}`)}},
		{
			// The budget words on a 5xx belong to the 5xx: a server error
			// quoting the sentence is not a spent budget.
			name:  "the budget words on a 5xx",
			reply: UpstreamReply{Status: http.StatusBadGateway, Body: []byte(`{"retcode":50200,"message":"no available budget service"}`)},
		},
		{"a plan-tier not supported is not about the model", UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`{"error":"Streaming is not supported for this plan tier"}`)}},
		{"an endpoint permission is not a model denial", UpstreamReply{Status: http.StatusForbidden, Body: []byte(`{"error":{"code":"permission_denied","message":"operation not supported by this endpoint"}}`)}},
		{"a parameter rejection is not the thinking lesson", UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`{"error":"Unsupported parameter: 'temperature' is not supported"}`)}},
		{"the thinking wording on a 500", UpstreamReply{Status: http.StatusInternalServerError, Body: []byte(thinking)}},
		{"the thinking wording without the adaptive spelling", UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`{"error":"thinking.type.enabled is not supported"}}`)}},
		{"a model denial on a 5xx", UpstreamReply{Status: http.StatusBadGateway, Body: []byte(model)}},
		{"429005 wording on a 500", UpstreamReply{Status: http.StatusInternalServerError, Body: []byte(`{"message":"code 429005 reduce the request frequency"}`)}},
		{"plain 429 without frequency wording", UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(`{"message":"too many requests"}`)}},
		{
			// The evidence is the envelope's own message, never loose text.
			name:  "an error page carrying the budget words",
			reply: UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`<html>Project: x, no available budget</html>`)},
		},
		{
			name:  "a request echoing the budget words",
			reply: UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`{"error":{"message":"invalid field"},"request":{"note":"Project: x, no available budget"}}`)},
		},
		{"success", UpstreamReply{Status: http.StatusOK, Body: []byte(budget)}},
	}
	for _, test := range untranslated {
		t.Run(test.name, func(t *testing.T) {
			if got, ok := translator.TranslateError(test.reply); ok {
				t.Errorf("TranslateError(%d %s) = %+v, want not translated", test.reply.Status, test.reply.Body, got)
			}
		})
	}
}

// TestAqpProviderTranslatesErrors pins the wiring: the provider the forward
// path holds implements the translator seam, so its dialect is consulted
// without the forward path knowing the vendor.
func TestAqpProviderTranslatesErrors(t *testing.T) {
	var impl Provider = &AqpProvider{}
	translator, ok := impl.(ErrorTranslator)
	if !ok {
		t.Fatal("*AqpProvider does not implement ErrorTranslator")
	}
	if got, ok := translator.TranslateError(UpstreamReply{Status: http.StatusPaymentRequired, Body: []byte(`{"retcode":40200,"message":"Project: 0123456789abcdef0123456789abcdef, no available budget"}`)}); !ok || got.Fault != FaultRateLimited {
		t.Errorf("through the Provider interface = %+v ok=%v, want FaultRateLimited", got, ok)
	}
}
