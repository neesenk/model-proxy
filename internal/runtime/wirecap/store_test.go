package wirecap

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestVerdictStringJSONAndParse(t *testing.T) {
	cases := []struct {
		verdict Verdict
		text    string
	}{
		{Unknown, "unknown"},
		{Yes, "yes"},
		{No, "no"},
	}
	for _, testCase := range cases {
		if got := testCase.verdict.String(); got != testCase.text {
			t.Errorf("%d String = %q, want %q", testCase.verdict, got, testCase.text)
		}
		if got := parseVerdict(testCase.text); got != testCase.verdict {
			t.Errorf("parseVerdict(%q) = %d, want %d", testCase.text, got, testCase.verdict)
		}
		data, err := json.Marshal(testCase.verdict)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Verdict
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded != testCase.verdict {
			t.Errorf("JSON round trip = %d, want %d", decoded, testCase.verdict)
		}
	}
	if got := parseVerdict("invalid"); got != Unknown {
		t.Errorf("invalid verdict = %d, want Unknown", got)
	}
}

func TestClassifyModelStatus(t *testing.T) {
	cases := []struct {
		name   string
		probed bool
		status int
		err    error
		body   string
		want   Verdict
	}{
		{"unprobed leg is definitionally no", false, 0, nil, "", No},
		{"transport error", true, 0, errors.New("dial"), "", Unknown},
		{"2xx", true, 200, nil, "", Yes},
		{"404", true, 404, nil, "", No},
		{"400 shape dispute", true, 400, nil, `{"error":{"message":"Unsupported parameter: 'stream'"}}`, Yes},
		{"400 model not found", true, 400, nil, `{"error":{"message":"model not found: m1"}}`, No},
		{"400 does not exist", true, 400, nil, `The model 'm1' does not exist`, No},
		{"400 unsupported model", true, 400, nil, `unsupported model`, No},
		{"400 invalid model", true, 400, nil, `invalid model`, No},
		{"400 not supported with this model", true, 400, nil, `Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead.`, No},
		{"400 case insensitive", true, 400, nil, `MODEL NOT FOUND`, No},
		{"400 retcode model not supported", true, 400, nil, `{"retcode":40403,"message":"Model not supported by this endpoint"}`, No},
		{"400 model not supported without is", true, 400, nil, `Model not supported on this plan`, No},
		{"400 streaming not supported is not model denial", true, 400, nil, `Streaming is not supported for this plan tier`, Yes},
		{"400 parameter not supported is shape dispute", true, 400, nil, `Unsupported parameter: 'temperature' is not supported`, Yes},
		{"400 tools not supported for model on leg", true, 400, nil, `Function tools with reasoning_effort are not supported for gpt-5.6-luna in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to 'none'.`, No},
		{"400 model protocol unsupported (type marker)", true, 400, nil, `{"type":"error","error":{"type":"ModelProtocolUnsupported","message":"Model does not support this protocol."}}`, No},
		{"400 model protocol unsupported (code marker)", true, 400, nil, `{"error":{"code":"ModelProtocolUnsupported","message":"Model does not support this protocol."}}`, No},
		{"401 auth", true, 401, nil, "", Unknown},
		{"429 quota", true, 429, nil, "", Unknown},
		{"429 rate wording stays unknown", true, 429, nil, `{"error":{"code":"1302","message":"Concurrency limit reached / 当前API调用次数超出限额"}}`, Unknown},
		{"429 generic does-not-exist wording stays unknown", true, 429, nil, `{"error":{"message":"The model 'm1' does not exist"}}`, Unknown},
		{"429 gateway error page stays unknown", true, 429, nil, `<html><head><title>429 Too Many Requests</title></head><body>The requested resource does not exist or is temporarily rate limited.</body></html>`, Unknown},
		{"429 invalid-model wording stays unknown", true, 429, nil, `invalid model`, Unknown},
		{"429 plan-permission model denial", true, 429, nil, `{"type":"error","error":{"type":"api_error","code":"1311","message":"[1311][当前订阅套餐暂未开放GLM-5.3-FlashX权限][202609280119215eeff65006bf40a9]"}}`, No},
		{"500", true, 500, nil, "", Unknown},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := ClassifyModelStatus(testCase.probed, testCase.status, testCase.err, []byte(testCase.body))
			if got != testCase.want {
				t.Errorf("ClassifyModelStatus = %s, want %s", got, testCase.want)
			}
		})
	}
}

func TestResolveModel(t *testing.T) {
	mp := func(chat, anthropic, responses Verdict) ModelProtocols {
		return ModelProtocols{Chat: chat, Anthropic: anthropic, Responses: responses}
	}
	cases := []struct {
		name             string
		clientProtocol   string
		hasAnthropicBase bool
		modelCaps        ModelProtocols
		mok              bool
		wantProtocol     string
		wantVia          bool
	}{
		{"miss with anthropic base stays passthrough", "anthropic", true, ModelProtocols{}, false, "anthropic", false},
		// Regression: with the provider-level verdict gone, a miss (empty-model
		// passthrough target, new model) on an openai-only provider passed the
		// raw anthropic body to {openai_base}/v1/messages, 404'd and locked
		// the model. No anthropic base means convert to chat.
		{"miss without anthropic base converts to chat", "anthropic", false, ModelProtocols{}, false, "openai", false},
		// anthropic client.
		{"anthropic yes with base", "anthropic", true, mp(Yes, Yes, No), true, "anthropic", false},
		{"anthropic no with base falls to chat when responses unknown", "anthropic", true, mp(Yes, No, Unknown), true, "openai", false},
		{"model absent from anthropic base, responses yes", "anthropic", true, mp(Yes, No, Yes), true, "responses", true},
		{"no anthropic base, responses yes", "anthropic", false, mp(Yes, No, Yes), true, "responses", true},
		{"no anthropic base, responses no, chat yes", "anthropic", false, mp(Yes, No, No), true, "openai", false},
		{"all no falls to chat", "anthropic", false, mp(No, No, No), true, "openai", false},
		{"unknown legs stay passthrough while probing (anthropic base)", "anthropic", true, mp(Unknown, Unknown, Unknown), true, "anthropic", false},
		{"unknown legs without anthropic base convert to chat", "anthropic", false, mp(Unknown, Unknown, Unknown), true, "openai", false},
		{"anthropic yes but no base must not passthrough", "anthropic", false, mp(Yes, Yes, No), true, "openai", false},
		// responses client.
		{"responses client yes", "responses", false, mp(Yes, No, Yes), true, "responses", false},
		{"responses client no", "responses", false, mp(Yes, No, No), true, "openai", false},
		{"responses client unknown stays passthrough", "responses", false, mp(Unknown, No, Unknown), true, "responses", false},
		// unknown alternative beats a known-dead leg
		{"responses dead tries unknown anthropic", "responses", false, mp(No, Unknown, No), true, "anthropic", false},
		{"responses dead all-no stays chat", "responses", false, mp(No, No, No), true, "openai", false},
		{"chat dead tries unknown responses", "openai", false, mp(No, Unknown, Unknown), true, "responses", true},
		{"chat dead all-no stays passthrough", "openai", false, mp(No, No, No), true, "openai", false},
		// chat client.
		{"chat client converts off dead chat leg", "openai", false, mp(No, No, Yes), true, "responses", true},
		{"chat client converts to anthropic when only leg", "openai", true, mp(No, Yes, No), true, "anthropic", false},
		{"chat client unconcluded stays passthrough", "openai", false, mp(Unknown, No, Unknown), true, "openai", false},
		{"chat client all-no stays passthrough", "openai", false, mp(No, No, No), true, "openai", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			protocol, via := ResolveModel(
				testCase.clientProtocol,
				testCase.hasAnthropicBase,
				testCase.modelCaps,
				testCase.mok,
			)
			if protocol != testCase.wantProtocol || via != testCase.wantVia {
				t.Errorf("ResolveModel = (%q, %v), want (%q, %v)", protocol, via, testCase.wantProtocol, testCase.wantVia)
			}
		})
	}
}

func TestResolveModelAnthropicNoNeverPassthroughs(t *testing.T) {
	for _, hasBase := range []bool{true, false} {
		proto, via := ResolveModel("anthropic", hasBase,
			ModelProtocols{Chat: Unknown, Anthropic: No, Responses: Unknown}, true)
		if proto == "anthropic" {
			t.Fatalf("hasBase=%v: ResolveModel passthroughs dead anthropic leg (%q, via=%v)", hasBase, proto, via)
		}
	}
}
