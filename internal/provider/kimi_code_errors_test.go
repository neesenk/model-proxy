package provider

import (
	"net/http"
	"testing"
)

// TestKimiCodeTranslateError pins Kimi Code's error dialect against the
// bodies recorded on the wire. The translator maps each answer to the common
// fault it means; what that fault then does is the forward path's policy and
// is not decided here.
func TestKimiCodeTranslateError(t *testing.T) {
	const (
		windowSpent = `{"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends. To continue now, purchase extra usage or upgrade your plan."}}`
		developer   = `{"error":{"message":"role 'developer' is not a valid role"}}`
	)
	translated := []struct {
		name  string
		reply UpstreamReply
		want  Translation
	}{
		{
			// 2026-09-20: the spent plan window was committed raw — no
			// cooldown, no failover — while the route kept dispatching into
			// the exhausted account.
			name:  "the spent five-hour window is a 403 that means rate limited (quota)",
			reply: UpstreamReply{Status: http.StatusForbidden, Body: []byte(windowSpent)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitQuota},
		},
		{
			name:  "the same sentence on a 402 or a 429 means the same",
			reply: UpstreamReply{Status: http.StatusTooManyRequests, Body: []byte(windowSpent)},
			want:  Translation{Fault: FaultRateLimited, Limit: LimitQuota},
		},
		{
			name:  "the pre-developer-role chat dialect rejects the role",
			reply: UpstreamReply{Status: http.StatusBadRequest, Body: []byte(developer)},
			want:  Translation{Fault: FaultDeveloperRole},
		},
	}
	var translator KimiCodeErrorTranslator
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
		{"an ordinary 403", UpstreamReply{Status: http.StatusForbidden, Body: []byte(`{"error":{"message":"forbidden"}}`)}},
		{
			// The budget words on a 5xx belong to the 5xx.
			name:  "the window sentence on a 5xx",
			reply: UpstreamReply{Status: http.StatusBadGateway, Body: []byte(windowSpent)},
		},
		{
			// The evidence is the envelope's own message, never loose text.
			name:  "a request echoing the window sentence",
			reply: UpstreamReply{Status: http.StatusForbidden, Body: []byte(`{"error":{"message":"forbidden"},"request":{"note":"usage limit"}}`)},
		},
		{"the role rejection on a 500", UpstreamReply{Status: http.StatusInternalServerError, Body: []byte(developer)}},
		{"another dialect's role wording is not claimed", UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`{"message":"Failed to deserialize the JSON body into the target type: messages[0].role: unknown variant ` + "`developer`" + `, expected one of ` + "`system`" + `"}`)}},
		{"a valid role is not a lesson", UpstreamReply{Status: http.StatusBadRequest, Body: []byte(`{"error":{"message":"role 'developer' is a valid role"}}`)}},
		{"non-JSON body", UpstreamReply{Status: http.StatusForbidden, Body: []byte(`usage limit reached`)}},
		{"success", UpstreamReply{Status: http.StatusOK, Body: []byte(windowSpent)}},
	}
	for _, test := range untranslated {
		t.Run(test.name, func(t *testing.T) {
			if got, ok := translator.TranslateError(test.reply); ok {
				t.Errorf("TranslateError(%d %s) = %+v, want not translated", test.reply.Status, test.reply.Body, got)
			}
		})
	}
}

// TestKimiCodeProviderTranslatesErrors pins the wiring: the provider the
// forward path holds implements the translator seam, so its dialect is
// consulted without the forward path knowing the vendor.
func TestKimiCodeProviderTranslatesErrors(t *testing.T) {
	var impl Provider = &KimiCodeProvider{}
	translator, ok := impl.(ErrorTranslator)
	if !ok {
		t.Fatal("*KimiCodeProvider does not implement ErrorTranslator")
	}
	if got, ok := translator.TranslateError(UpstreamReply{Status: http.StatusForbidden, Body: []byte(`{"error":{"message":"You've reached your 5-hour usage limit."}}`)}); !ok || got.Fault != FaultRateLimited {
		t.Errorf("through the Provider interface = %+v ok=%v, want FaultRateLimited", got, ok)
	}
}
