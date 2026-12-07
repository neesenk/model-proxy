package provider

import (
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
