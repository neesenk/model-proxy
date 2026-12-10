package wirecap

import "testing"

type modelLegEvidenceFunc func() (modelDenied bool, rateLimit string, accountDenied bool)

func (fn modelLegEvidenceFunc) ModelFault() (bool, string, bool) { return fn() }

func TestModelLegFoldRecordsExplicitCauseAndRetryScope(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		evidence  ModelLegEvidence
		want      Verdict
		wantCause ModelLegCause
		pending   bool
	}{
		{name: "ordinary 502 is transient not model denial", status: 502, want: Unknown, wantCause: ModelLegTransient, pending: true},
		{name: "timeout is transient", status: 0, want: Unknown, wantCause: ModelLegTransient, pending: true},
		{name: "quota evidence is not retryable", status: 429, evidence: modelLegEvidenceFunc(func() (bool, string, bool) { return false, "quota", false }), want: Unknown, wantCause: ModelLegQuota},
		// A 429 always arrives with rate-limit evidence (every 429 translates
		// to rate limited). The plan-permission wording is the one 429 that
		// concludes no, so that generic reading must not pre-empt it; the
		// control row is the same evidence without the wording.
		{name: "429 plan-permission wording is model denial even with rate-limit evidence", status: 429, body: `{"error":{"code":"1311","message":"[1311][当前订阅套餐暂未开放GLM-5.3-FlashX权限]"}}`, evidence: modelLegEvidenceFunc(func() (bool, string, bool) { return false, "transient", false }), want: No, wantCause: ModelLegDenied},
		{name: "429 transient evidence without the plan-permission wording stays transient", status: 429, body: `too many requests`, evidence: modelLegEvidenceFunc(func() (bool, string, bool) { return false, "transient", false }), want: Unknown, wantCause: ModelLegTransient, pending: true},
		{name: "account denial evidence is not retryable", status: 401, evidence: modelLegEvidenceFunc(func() (bool, string, bool) { return false, "", true }), want: Unknown, wantCause: ModelLegAuth},
		{name: "provider model denial on 502 is definitive", status: 502, evidence: modelLegEvidenceFunc(func() (bool, string, bool) { return true, "", false }), want: No, wantCause: ModelLegDenied},
		{name: "generic 403 is auth not model denial", status: 403, want: Unknown, wantCause: ModelLegAuth},
		{name: "403 model protocol entitlement is model denial", status: 403, body: `{"error":{"code":"AccessDenied","message":"model m does not have access to responses api"}}`, evidence: modelLegEvidenceFunc(func() (bool, string, bool) { return true, "", false }), want: No, wantCause: ModelLegDenied},
		{name: "403 sampling denial is model denial", status: 403, body: `{"error":{"message":"You are not allowed to sample from this model"}}`, evidence: modelLegEvidenceFunc(func() (bool, string, bool) { return true, "", false }), want: No, wantCause: ModelLegDenied},
		{name: "400 model_not_found is model denial", status: 400, body: `{"error":{"code":"model_not_found","message":"not supported with the Responses API"}}`, want: No, wantCause: ModelLegDenied},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var fold ModelLegFold
			// ProbeModelProtocols always records all three legs. These two
			// unconfigured bases are definitional No and do not count as
			// retryable unknowns.
			fold.Add("anthropic", false, 0, nil, nil)
			fold.Add("responses", false, 0, nil, nil)
			var got Verdict
			if tc.evidence != nil {
				got = fold.Add("chat", true, tc.status, nil, []byte(tc.body), tc.evidence)
			} else {
				got = fold.Add("chat", true, tc.status, nil, []byte(tc.body))
			}
			if got != tc.want {
				t.Fatalf("verdict = %s, want %s", got, tc.want)
			}
			matrix := fold.Matrix()
			if matrix.ChatCause != tc.wantCause {
				t.Errorf("cause = %q, want %q", matrix.ChatCause, tc.wantCause)
			}
			if pending := matrix.ProbePending(); pending != tc.pending {
				t.Errorf("ProbePending = %v, want %v", pending, tc.pending)
			}
		})
	}
}

func TestModelProtocolsProbePendingSkipsQuotaAndAuth(t *testing.T) {
	legacy := ModelProtocols{Chat: Unknown, Anthropic: No, Responses: No}
	if !legacy.ProbePending() {
		t.Fatal("a legacy unknown with no recorded cause remains retryable")
	}
	matrix := ModelProtocols{Chat: Unknown, ChatCause: ModelLegQuota, Anthropic: Unknown, AnthropicCause: ModelLegAuth, Responses: No}
	if matrix.ProbePending() {
		t.Fatal("quota/auth unknown legs must not be re-probed automatically")
	}
	matrix.Responses = Unknown
	matrix.ResponsesCause = ModelLegTransient
	if !matrix.ProbePending() {
		t.Fatal("a transient unknown leg must remain eligible for probing")
	}
}

func TestMergeOnUnknownMergesCauseWithVerdict(t *testing.T) {
	old := ModelProtocols{Chat: Unknown, ChatCause: ModelLegTransient, Anthropic: Yes, Responses: Unknown, ResponsesCause: ModelLegQuota}
	next := ModelProtocols{Chat: Unknown, ChatCause: ModelLegQuota, Anthropic: Unknown, AnthropicCause: ModelLegAuth, Responses: Unknown, ResponsesCause: ModelLegTransient}
	got := MergeOnUnknown(old, next)
	want := ModelProtocols{Chat: Unknown, ChatCause: ModelLegQuota, Anthropic: Yes, Responses: Unknown, ResponsesCause: ModelLegTransient}
	if got != want {
		t.Fatalf("MergeOnUnknown = %+v, want %+v", got, want)
	}
}
