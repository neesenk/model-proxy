package provider

import (
	"encoding/json"
	"net/http"
	"testing"
)

// TestDeveloperRoleTranslateError pins the chat dialects that predate the
// OpenAI developer role, one block per vendor: each vendor's translator claims
// its own recorded spelling on 400 and on 422, and nothing else — not another
// vendor's spelling, not a 5xx, not a parameter rejection. The lesson itself
// (learn `developer_role` per (provider, model), rename the role and retry
// once) is the forward path's policy and is not decided here.
func TestDeveloperRoleTranslateError(t *testing.T) {
	vendors := []struct {
		name       string
		translator ErrorTranslator
		// The bytes recorded on the wire (commit 3588991b).
		rejected string
	}{
		{
			name:       "volcengine",
			translator: VolcengineErrorTranslator{},
			rejected:   "{\"code\":\"InvalidParameter\",\"message\":\"The parameter `messages.role` specified in the request are not valid: invalid value: `developer`, supported values are [system user assistant tool]\"}",
		},
		{
			name:       "deepseek",
			translator: DeepSeekErrorTranslator{},
			rejected:   "{\"error\":{\"message\":\"Failed to deserialize the JSON body into the target type: messages[0].role: unknown variant `developer`, expected one of `system`, `user`\"}}",
		},
		{
			// The wording names no role: the lesson's rewrite decides, and it
			// changes only a body that really carries a developer message.
			name:       "zhipu",
			translator: ZhipuErrorTranslator{},
			rejected:   `{"code":"1214","message":"角色信息不正确"}`,
		},
	}
	for _, vendor := range vendors {
		t.Run(vendor.name, func(t *testing.T) {
			for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
				reply := UpstreamReply{Status: status, Body: []byte(vendor.rejected)}
				if got, ok := vendor.translator.TranslateError(reply); !ok || got != (Translation{Fault: FaultDeveloperRole}) {
					t.Fatalf("TranslateError(%d %s) = %+v ok=%v, want the developer-role lesson", status, vendor.rejected, got, ok)
				}
			}
			for _, other := range vendors {
				if other.name == vendor.name {
					continue
				}
				if got, ok := vendor.translator.TranslateError(UpstreamReply{Status: http.StatusBadRequest, Body: []byte(other.rejected)}); ok {
					t.Errorf("%s claims %s's wording: %+v — a translator reads only its own vendor's dialect", vendor.name, other.name, got)
				}
			}
			untranslated := []struct {
				name   string
				status int
				body   string
			}{
				{"the wording on a 5xx", http.StatusInternalServerError, vendor.rejected},
				{"a parameter rejection", http.StatusBadRequest, "Unsupported parameter: 'max_tokens' is not supported"},
				{"a model denial", http.StatusBadRequest, "Model not found: m1"},
				{"empty body", http.StatusBadRequest, ""},
				{"success", http.StatusOK, vendor.rejected},
			}
			for _, test := range untranslated {
				t.Run(test.name, func(t *testing.T) {
					if got, ok := vendor.translator.TranslateError(UpstreamReply{Status: test.status, Body: []byte(test.body)}); ok {
						t.Errorf("TranslateError(%d %s) = %+v, want not translated", test.status, test.body, got)
					}
				})
			}
		})
	}
}

// TestDeveloperRoleTranslatorsAreEmbedded pins the wiring: the provider the
// forward path holds implements the translator seam and carries ITS vendor's
// dialect, so it is consulted without the forward path knowing the vendor.
func TestDeveloperRoleTranslatorsAreEmbedded(t *testing.T) {
	embedded := map[string]struct {
		impl     Provider
		rejected string
	}{
		"volcengine": {&VolcengineProvider{}, "{\"code\":\"InvalidParameter\",\"message\":\"The parameter `messages.role` specified in the request are not valid: invalid value: `developer`\"}"},
		"deepseek":   {&DeepSeekProvider{}, "{\"error\":{\"message\":\"messages[0].role: unknown variant `developer`\"}}"},
		"zhipu":      {&ZhipuProvider{}, `{"code":"1214","message":"角色信息不正确"}`},
	}
	for name, vendor := range embedded {
		t.Run(name, func(t *testing.T) {
			translator, ok := vendor.impl.(ErrorTranslator)
			if !ok {
				t.Fatalf("*%sProvider does not implement ErrorTranslator", name)
			}
			if got, ok := translator.TranslateError(UpstreamReply{Status: http.StatusBadRequest, Body: []byte(vendor.rejected)}); !ok || got.Fault != FaultDeveloperRole {
				t.Errorf("through the Provider interface = %+v ok=%v, want FaultDeveloperRole", got, ok)
			}
		})
	}
}

// TestDeveloperRoleRejectionDetection covers the common half of the
// developer-role lesson: the JSON-path grammar serde-strict dialects answer
// with, its 422 spelling, and the false positives. Every vendor's own wording
// is pinned by its translator tests (internal/provider).
func TestDeveloperRoleRejectionDetection(t *testing.T) {
	path := `{"message":"messages.role: invalid value 'developer', expected one of [system user assistant tool]"}`
	for _, status := range []int{400, 422} {
		if !IsDeveloperRoleRejection(status, []byte(path)) {
			t.Errorf("status %d: the JSON-path wording not detected", status)
		}
	}
	for name, body := range map[string]string{
		"param not supported":      "Unsupported parameter: 'max_tokens' is not supported",
		"model not found":          "Model not found: m1",
		"empty":                    "",
		"422 unrelated body":       "{\"error\":{\"message\":\"content too long\",\"type\":\"invalid_request_error\"}}",
		"another role on the path": `{"message":"messages.role: invalid value 'sys'}`,
	} {
		if IsDeveloperRoleRejection(400, []byte(body)) {
			t.Errorf("%s: false positive", name)
		}
	}
	if IsDeveloperRoleRejection(422, []byte("Unsupported parameter: 'max_tokens' is not supported")) {
		t.Error("unrelated 422 body must not trigger")
	}
	if IsDeveloperRoleRejection(500, []byte(path)) {
		t.Error("non-400/422 status must not trigger")
	}
}

// TestRenameDeveloperRole pins the rename: developer→system, everything else
// (other roles, top-level params, string content) preserved byte-for-value.
func TestRenameDeveloperRole(t *testing.T) {
	in := []byte(`{"model":"m","stream":true,"messages":[{"role":"developer","content":"sys"},{"role":"user","content":"hi"}]}`)
	out, changed := RenameDeveloperRole(in)
	if !changed {
		t.Fatal("changed=false")
	}
	var v struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("renamed body not valid JSON: %v", err)
	}
	if v.Model != "m" || !v.Stream {
		t.Errorf("top-level fields lost: %s", out)
	}
	if v.Messages[0].Role != "system" || v.Messages[0].Content != "sys" {
		t.Errorf("developer message not renamed in place: %s", out)
	}
	if v.Messages[1].Role != "user" {
		t.Errorf("other roles touched: %s", out)
	}

	if _, changed := RenameDeveloperRole([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)); changed {
		t.Error("body without developer role must pass through unchanged")
	}
	if _, changed := RenameDeveloperRole([]byte(`not json`)); changed {
		t.Error("non-JSON body must pass through unchanged")
	}
}

// TestThinkingDialectRejectionAndRewrite pins the adaptive-thinking lesson's
// rewrite half: a FaultThinkingAdaptive answer (the vendor's translator reads
// the wording — TestAqpTranslateError) rewrites budget thinking to adaptive,
// and already-adaptive or thinking-less bodies pass through unchanged.
func TestThinkingDialectRejectionAndRewrite(t *testing.T) {

	in := []byte(`{"model":"m","thinking":{"type":"enabled","budget_tokens":8000},"messages":[{"role":"user","content":"hi"}]}`)
	out, changed := RewriteThinkingAdaptive(in)
	if !changed {
		t.Fatal("changed=false")
	}
	var v struct {
		Thinking struct {
			Type         string `json:"type"`
			BudgetTokens int    `json:"budget_tokens"`
		} `json:"thinking"`
		Messages []any `json:"messages"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("rewritten body invalid: %v", err)
	}
	if v.Thinking.Type != "adaptive" || v.Thinking.BudgetTokens != 0 {
		t.Errorf("thinking not adaptive: %s", out)
	}
	if len(v.Messages) != 1 {
		t.Errorf("messages lost: %s", out)
	}
	if _, changed := RewriteThinkingAdaptive([]byte(`{"thinking":{"type":"adaptive"}}`)); changed {
		t.Error("already-adaptive body must pass unchanged")
	}
	if _, changed := RewriteThinkingAdaptive([]byte(`{"messages":[]}`)); changed {
		t.Error("body without thinking must pass unchanged")
	}
}
