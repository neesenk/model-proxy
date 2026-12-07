package provider

import (
	"net/http"
	"testing"
)

// TestDeepSeekTranslateError pins DeepSeek's recorded error dialect. The
// translator maps the answer to the common fault it means; the lesson itself —
// learn `developer_role` per (provider, model), rename the role and retry
// once — is the forward path's policy and is not decided here.
func TestDeepSeekTranslateError(t *testing.T) {
	const rejected = "{\"error\":{\"message\":\"Failed to deserialize the JSON body into the target type: messages[0].role: unknown variant `developer`, expected one of `system`, `user`\"}}"
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			reply := UpstreamReply{Status: status, Body: []byte(rejected)}
			got, ok := (DeepSeekErrorTranslator{}).TranslateError(reply)
			if !ok || got != (Translation{Fault: FaultDeveloperRole}) {
				t.Fatalf("TranslateError(%d %s) = %+v ok=%v, want the developer-role lesson", status, rejected, got, ok)
			}
		})
	}

	// Everything else is not this vendor's evidence: the forward path's
	// common rules apply to the answer unchanged.
	untranslated := []struct {
		name   string
		status int
		body   string
	}{
		{"the wording on a 5xx", http.StatusInternalServerError, rejected},
		{"a parameter rejection", http.StatusBadRequest, "Unsupported parameter: 'max_tokens' is not supported"},
		{"a model denial", http.StatusBadRequest, "Model not found: m1"},
		{"empty body", http.StatusBadRequest, ""},
		{"success", http.StatusOK, rejected},
		{"another dialect's role wording is not claimed (volcengine)", http.StatusBadRequest, "{\"code\":\"InvalidParameter\",\"message\":\"The parameter `messages.role` specified in the request are not valid: invalid value: `developer`, supported values are [system user assistant tool]\"}"},
		{"another dialect's role wording is not claimed (zhipu)", http.StatusBadRequest, `{"code":"1214","message":"角色信息不正确"}`},
	}
	for _, test := range untranslated {
		t.Run(test.name, func(t *testing.T) {
			if got, ok := (DeepSeekErrorTranslator{}).TranslateError(UpstreamReply{Status: test.status, Body: []byte(test.body)}); ok {
				t.Errorf("TranslateError(%d %s) = %+v, want not translated", test.status, test.body, got)
			}
		})
	}
}

// TestDeepSeekProviderTranslatesErrors pins the wiring: the provider the forward
// path holds implements the translator seam, so its dialect is consulted
// without the forward path knowing the vendor.
func TestDeepSeekProviderTranslatesErrors(t *testing.T) {
	var impl Provider = &DeepSeekProvider{}
	translator, ok := impl.(ErrorTranslator)
	if !ok {
		t.Fatal("*DeepSeekProvider does not implement ErrorTranslator")
	}
	if got, ok := translator.TranslateError(UpstreamReply{Status: http.StatusBadRequest, Body: []byte("{\"error\":{\"message\":\"Failed to deserialize the JSON body into the target type: messages[0].role: unknown variant `developer`, expected one of `system`, `user`\"}}")}); !ok || got.Fault != FaultDeveloperRole {
		t.Errorf("through the Provider interface = %+v ok=%v, want FaultDeveloperRole", got, ok)
	}
}
