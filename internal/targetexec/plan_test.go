package targetexec

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/protocol"
)

func TestPlanOwnsWirePreparation(t *testing.T) {
	plan := NewPlan(PlanInput{
		Target: configdomain.RouteTarget{Model: "claude"},
		ProviderConfig: configdomain.Provider{
			Provider:         "test",
			OpenAIBaseURL:    "https://chat.example/v1",
			AnthropicBaseURL: "https://anthropic.example",
		},
		ClientProtocol:  protocol.OpenAI,
		BackendProtocol: protocol.Anthropic,
		ClientPath:      "/chat/completions",
		ImageOK:         true,
	})
	if plan.BaseURL() != "https://anthropic.example" || plan.UpstreamPath() != "/v1/messages" {
		t.Fatalf("wire endpoint = %q %q", plan.BaseURL(), plan.UpstreamPath())
	}
	body := plan.RewriteModel([]byte(`{"model":"alias","messages":[{"role":"user","content":"hi"}]}`), "alias")
	body, err := plan.ConvertBody(body)
	if err != nil {
		t.Fatal(err)
	}
	var converted map[string]any
	if err := json.Unmarshal(body, &converted); err != nil {
		t.Fatal(err)
	}
	if converted["model"] != "claude" || converted["max_tokens"] == nil {
		t.Fatalf("converted target body = %s", body)
	}
}

func TestPlanAppliesConfiguredHeadersWithoutExposingConfig(t *testing.T) {
	providerConfig := configdomain.Provider{
		Provider: "test",
		Headers:  map[string]string{"x-upstream-feature": "enabled"},
	}
	plan := NewPlan(PlanInput{
		ProviderConfig: providerConfig,
	})
	providerConfig.Headers["x-upstream-feature"] = "mutated"
	header := http.Header{}
	plan.ApplyConfiguredHeaders(header)
	if got := header.Get("x-upstream-feature"); got != "enabled" {
		t.Fatalf("configured header = %q, want enabled", got)
	}
	if plan.ProviderID() != "test" {
		t.Fatalf("provider id = %q, want test", plan.ProviderID())
	}
}

func TestPlanPreservesSameProtocolBytesAndEndpoint(t *testing.T) {
	in := []byte("{  \"model\" : \"same\", \"messages\" : [] }\n")
	plan := NewPlan(PlanInput{
		Target:         configdomain.RouteTarget{Model: "same"},
		ProviderConfig: configdomain.Provider{Provider: "test", OpenAIBaseURL: "https://chat.example/v1"},
		ClientProtocol: protocol.OpenAI, BackendProtocol: protocol.OpenAI,
		ClientPath: "/chat/completions", ImageOK: true,
	})
	rewritten := plan.RewriteModel(in, "same")
	got, err := plan.ConvertBody(rewritten)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, in) {
		t.Fatalf("same-protocol plan changed bytes:\n got: %q\nwant: %q", got, in)
	}
	if plan.BaseURL() != "https://chat.example/v1" || plan.UpstreamPath() != "/chat/completions" {
		t.Fatalf("wire endpoint = %q %q", plan.BaseURL(), plan.UpstreamPath())
	}
}

func TestPlanPreservesBodyWhenTargetModelEmptyOrBodyMalformed(t *testing.T) {
	in := []byte(`{"model":"called","messages":[]}`)
	emptyTarget := NewPlan(PlanInput{ClientProtocol: protocol.OpenAI, BackendProtocol: protocol.OpenAI})
	if got := emptyTarget.RewriteModel(in, "called"); !bytes.Equal(got, in) {
		t.Fatalf("empty target changed body: %s", got)
	}

	malformed := []byte(`not-json`)
	rewriting := NewPlan(PlanInput{
		Target:         configdomain.RouteTarget{Model: "upstream"},
		ClientProtocol: protocol.OpenAI, BackendProtocol: protocol.OpenAI,
	})
	if got := rewriting.RewriteModel(malformed, "called"); !bytes.Equal(got, malformed) {
		t.Fatalf("malformed body changed: %s", got)
	}
}

func TestPlanRewriteModelSplicesFirstKeyWithoutTouchingOtherBytes(t *testing.T) {
	plan := NewPlan(PlanInput{
		Target:         configdomain.RouteTarget{Model: "upstream"},
		ClientProtocol: protocol.OpenAI, BackendProtocol: protocol.OpenAI,
	})
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "compact", in: `{"model":"alias","messages":[{"role":"user","content":"hi"}]}`, want: `{"model":"upstream","messages":[{"role":"user","content":"hi"}]}`},
		{name: "spaced", in: "{  \"model\" : \"alias\" ,\n \"messages\" : [] }\n", want: "{  \"model\" : \"upstream\" ,\n \"messages\" : [] }\n"},
		{name: "escaped value", in: `{"model":"al\"ias","messages":[]}`, want: `{"model":"upstream","messages":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := plan.RewriteModel([]byte(tt.in), "alias"); string(got) != tt.want {
				t.Fatalf("RewriteModel() = %q, want %q", got, tt.want)
			}
		})
	}
	// Byte splice must hold on a body large enough that the old full
	// unmarshal/marshal path dominated forward latency.
	big := []byte(`{"model":"alias","messages":[{"role":"user","content":"` + string(bytes.Repeat([]byte("x"), 64*1024)) + `"}]}`)
	got := plan.RewriteModel(big, "alias")
	if !bytes.HasPrefix(got, []byte(`{"model":"upstream",`)) || len(got) != len(big)+len("upstream")-len("alias") {
		t.Fatalf("big body splice wrong: prefix %.40q len %d (body %d)", got, len(got), len(big))
	}
}

func TestPlanRewriteModelFallsBackWhenModelNotFirstKeyOrNotString(t *testing.T) {
	plan := NewPlan(PlanInput{
		Target:         configdomain.RouteTarget{Model: "upstream"},
		ClientProtocol: protocol.OpenAI, BackendProtocol: protocol.OpenAI,
	})
	tests := []struct {
		name string
		in   string
	}{
		{name: "model not first", in: `{"max_tokens":100,"model":"alias","messages":[]}`},
		{name: "model absent", in: `{"messages":[]}`},
		{name: "model non-string", in: `{"model":42,"messages":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := plan.RewriteModel([]byte(tt.in), "alias")
			var parsed map[string]any
			if err := json.Unmarshal(got, &parsed); err != nil {
				t.Fatalf("fallback produced invalid JSON: %s", got)
			}
			if parsed["model"] != "upstream" {
				t.Fatalf("fallback model = %v, want upstream (%s)", parsed["model"], got)
			}
		})
	}
}

func TestPlanExtractResponseTextByBackendProtocol(t *testing.T) {
	tests := []struct {
		name    string
		backend protocol.Protocol
		body    string
		want    string
	}{
		{name: "anthropic", backend: protocol.Anthropic, body: `{"content":[{"type":"text","text":"alpha"}]}`, want: "alpha"},
		{name: "chat", backend: protocol.OpenAI, body: `{"choices":[{"message":{"content":"beta"}}]}`, want: "beta"},
		{name: "responses", backend: protocol.Responses, body: `{"output":[{"type":"message","content":[{"type":"output_text","text":"gamma"}]}]}`, want: "gamma"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := NewPlan(PlanInput{BackendProtocol: tt.backend})
			if got := plan.ExtractResponseText([]byte(tt.body)); got != tt.want {
				t.Fatalf("ExtractResponseText() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPlanSameProtocolCodexPassthrough(t *testing.T) {
	in := []byte(`{"model":"gpt-x","input":"hi","max_output_tokens":10,"temperature":0.2,"top_p":0.9}`)
	plan := NewPlan(PlanInput{
		ProviderConfig:  configdomain.Provider{Provider: "codex"},
		ClientProtocol:  protocol.Responses,
		BackendProtocol: protocol.Responses,
		ClientPath:      "/v1/responses",
		ImageOK:         true,
	})
	got, err := plan.ConvertBody(in)
	if err != nil || !bytes.Equal(got, in) {
		t.Fatalf("same-protocol body = %s, err = %v", got, err)
	}
}

// ConvertBody threads provider.ChatEffortProfile into the r→chat conversion:
// deepseek gets its effort enum alongside the thinking switch; kimi-k3's
// EnumOnly profile replaces the switch; kimi-k2.6 stays a pure switch.
func TestPlanConvertBodyThreadsEffortProfile(t *testing.T) {
	mkPlan := func(providerID, model string) Plan {
		return NewPlan(PlanInput{
			Target:          configdomain.RouteTarget{Model: model},
			ProviderConfig:  configdomain.Provider{Provider: providerID, OpenAIBaseURL: "https://chat.example/v1"},
			ClientProtocol:  protocol.Responses,
			BackendProtocol: protocol.OpenAI,
			ClientPath:      "/v1/responses",
			ImageOK:         true,
		})
	}
	body := []byte(`{"model":"x","reasoning":{"effort":"medium"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	decode := func(out []byte) map[string]any {
		t.Helper()
		m := map[string]any{}
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	// deepseek: thinking switch enabled + mapped reasoning_effort.
	out, err := mkPlan("deepseek", "deepseek-chat").ConvertBody(body)
	if err != nil {
		t.Fatal(err)
	}
	m := decode(out)
	if got := m["reasoning_effort"]; got != "high" {
		t.Errorf("deepseek reasoning_effort = %v, want \"high\"", got)
	}
	th, _ := m["thinking"].(map[string]any)
	if th["type"] != "enabled" {
		t.Errorf("deepseek thinking = %v, want enabled", m["thinking"])
	}

	// kimi-k3: EnumOnly — reasoning_effort present, no thinking key.
	out, err = mkPlan("kimi-code", "kimi-k3").ConvertBody(body)
	if err != nil {
		t.Fatal(err)
	}
	m = decode(out)
	if got := m["reasoning_effort"]; got != "high" {
		t.Errorf("kimi-k3 reasoning_effort = %v, want \"high\"", got)
	}
	if _, has := m["thinking"]; has {
		t.Errorf("kimi-k3 must not emit thinking (EnumOnly), got %v", m["thinking"])
	}

	// kimi-k2.6: no profile — pure switch, no reasoning_effort.
	out, err = mkPlan("kimi-code", "kimi-k2.6").ConvertBody(body)
	if err != nil {
		t.Fatal(err)
	}
	m = decode(out)
	if _, has := m["reasoning_effort"]; has {
		t.Errorf("kimi-k2.6 must not emit reasoning_effort (no profile), got %v", m["reasoning_effort"])
	}
	th, _ = m["thinking"].(map[string]any)
	if th["type"] != "enabled" {
		t.Errorf("kimi-k2.6 thinking = %v, want enabled", m["thinking"])
	}
}

// TestPlanConvertBodyMapsPassthroughEffortEnum pins the chat→chat passthrough
// half of the step-plan effort profile. The endpoint's reasoning_effort field
// is pass-through but accepts only low|medium|high and silently ignores every
// other value (2026-11-28: 54 "none" requests reached it verbatim and came
// back with default-effort reasoning), so the enum that already maps
// Responses-origin efforts must also map a chat-native client's value before
// the otherwise verbatim same-protocol forward. Only the value bytes change;
// a value that already fits, is unknown to the enum, or belongs to a provider
// without a pass-through enum keeps the body byte-identical.
func TestPlanConvertBodyMapsPassthroughEffortEnum(t *testing.T) {
	mkPlan := func(providerID string, client, backend protocol.Protocol) Plan {
		return NewPlan(PlanInput{
			Target:          configdomain.RouteTarget{Model: "step-5-preview"},
			ProviderConfig:  configdomain.Provider{Provider: providerID, OpenAIBaseURL: "https://chat.example/v1"},
			ClientProtocol:  client,
			BackendProtocol: backend,
			ClientPath:      "/v1/chat/completions",
		})
	}
	const tail = `,"stream":true,"messages":[{"role":"user","content":"\"reasoning_effort\":\"none\" in prose"}]}`
	cases := []struct {
		name     string
		provider string
		in, want string
	}{
		{"none clamps to the vendor's lowest rung", "step-plan",
			`{"model":"step-5-preview","reasoning_effort":"none"` + tail, `{"model":"step-5-preview","reasoning_effort":"low"` + tail},
		{"minimal clamps to low", "step-plan",
			`{"model":"step-5-preview","reasoning_effort":"minimal"` + tail, `{"model":"step-5-preview","reasoning_effort":"low"` + tail},
		{"xhigh clamps to high", "step-plan",
			`{"model":"step-5-preview","reasoning_effort":"xhigh"` + tail, `{"model":"step-5-preview","reasoning_effort":"high"` + tail},
		{"max clamps to high", "step-plan",
			`{"model":"step-5-preview","reasoning_effort":"max"` + tail, `{"model":"step-5-preview","reasoning_effort":"high"` + tail},
		{"in-enum value stays byte-identical", "step-plan",
			`{"model":"step-5-preview","reasoning_effort":"medium"` + tail, `{"model":"step-5-preview","reasoning_effort":"medium"` + tail},
		{"unknown value stays verbatim", "step-plan",
			`{"model":"step-5-preview","reasoning_effort":"banana"` + tail, `{"model":"step-5-preview","reasoning_effort":"banana"` + tail},
		// xhigh IS in deepseek's enum (→ high): only the Passthrough flag keeps
		// the chat-native value verbatim there.
		{"deepseek's enum layers a thinking switch, not a pass-through field", "deepseek",
			`{"model":"deepseek-chat","reasoning_effort":"xhigh"` + tail, `{"model":"deepseek-chat","reasoning_effort":"xhigh"` + tail},
		{"zero-profile provider passes through", "openrouter",
			`{"model":"x","reasoning_effort":"none"` + tail, `{"model":"x","reasoning_effort":"none"` + tail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := mkPlan(tc.provider, protocol.OpenAI, protocol.OpenAI).ConvertBody([]byte(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != tc.want {
				t.Errorf("ConvertBody = %s\nwant              %s", out, tc.want)
			}
		})
	}

	// The mapping is a chat-body rule: other same-protocol pairs never touch
	// the bytes, even for the provider that declares the pass-through enum
	// and a body that carries a top-level member of that name.
	const anthropicBody = `{"model":"step-5-preview","max_tokens":16,"reasoning_effort":"none","output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`
	out, err := mkPlan("step-plan", protocol.Anthropic, protocol.Anthropic).ConvertBody([]byte(anthropicBody))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != anthropicBody {
		t.Errorf("anthropic→anthropic passthrough = %s, want byte-identical", out)
	}
	const responsesBody = `{"model":"step-5-preview","reasoning_effort":"none","reasoning":{"effort":"low"},"input":"hi"}`
	out, err = mkPlan("step-plan", protocol.Responses, protocol.Responses).ConvertBody([]byte(responsesBody))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != responsesBody {
		t.Errorf("responses→responses passthrough = %s, want byte-identical", out)
	}
}
