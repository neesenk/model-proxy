package forward

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/provider"
)

func TestNewAttemptPreservesFiveTypedGroups(t *testing.T) {
	request := httptest.NewRequest("POST", "/v1/responses", nil)
	writer := httptest.NewRecorder()
	body := []byte(`{"model":"client"}`)
	retry := configdomain.RouteTarget{Provider: "larger", Model: "model"}

	attempt := NewAttempt(
		Runtime{
			Scheduling: configdomain.Scheduling{UpstreamTimeout: "3s"},
			Generation: 17,
		},
		Plan{},
		Exchange{Request: request, Writer: writer, Body: body},
		Scope{
			CalledModel: "client",
			Agent:       "codex",
			Log: requestlog.LogCtx{
				RequestID: "req-1", Attempt: 2, Exposed: "public", OrigBody: body,
			},
			ResponsesHistory: []any{"history"},
			ResponsesSession: "session",
		},
		Policy{
			Force: true, LastTarget: true,
			ContextRetry: func() []configdomain.RouteTarget {
				return []configdomain.RouteTarget{retry}
			},
		},
	)

	if got := attempt.Runtime(); got.Generation != 17 || got.Scheduling.Timeout() != 3*time.Second {
		t.Fatalf("runtime = %+v", got)
	}
	if got := attempt.Exchange(); got.Request != request || got.Writer != writer || string(got.Body) != string(body) {
		t.Fatalf("exchange = %+v", got)
	}
	if got := attempt.Scope(); got.CalledModel != "client" || got.Agent != "codex" ||
		got.Log.RequestID != "req-1" || got.ResponsesSession != "session" {
		t.Fatalf("scope = %+v", got)
	}
	if got := attempt.Policy(); !got.Force || !got.LastTarget ||
		len(got.ContextRetry()) != 1 || got.ContextRetry()[0] != retry {
		t.Fatalf("policy = %+v", got)
	}
	if string(attempt.Exchange().Body) != `{"model":"client"}` {
		t.Fatalf("constructor changed prepared body: %s", attempt.Exchange().Body)
	}
}

// TestDeveloperRoleRejectionDetection covers the common half of the
// developer-role lesson: the JSON-path grammar serde-strict dialects answer
// with, its 422 spelling, and the false positives. Every vendor's own wording
// is pinned by its translator tests (internal/provider).
func TestDeveloperRoleRejectionDetection(t *testing.T) {
	path := `{"message":"messages.role: invalid value 'developer', expected one of [system user assistant tool]"}`
	for _, status := range []int{400, 422} {
		if !provider.IsDeveloperRoleRejection(status, []byte(path)) {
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
		if provider.IsDeveloperRoleRejection(400, []byte(body)) {
			t.Errorf("%s: false positive", name)
		}
	}
	if provider.IsDeveloperRoleRejection(422, []byte("Unsupported parameter: 'max_tokens' is not supported")) {
		t.Error("unrelated 422 body must not trigger")
	}
	if provider.IsDeveloperRoleRejection(500, []byte(path)) {
		t.Error("non-400/422 status must not trigger")
	}
}

// TestRenameDeveloperRole pins the rename: developer→system, everything else
// (other roles, top-level params, string content) preserved byte-for-value.
func TestRenameDeveloperRole(t *testing.T) {
	in := []byte(`{"model":"m","stream":true,"messages":[{"role":"developer","content":"sys"},{"role":"user","content":"hi"}]}`)
	out, changed := provider.RenameDeveloperRole(in)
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

	if _, changed := provider.RenameDeveloperRole([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)); changed {
		t.Error("body without developer role must pass through unchanged")
	}
	if _, changed := provider.RenameDeveloperRole([]byte(`not json`)); changed {
		t.Error("non-JSON body must pass through unchanged")
	}
}

// TestThinkingDialectRejectionAndRewrite pins the adaptive-thinking lesson's
// rewrite half: a FaultThinkingAdaptive answer (the vendor's translator reads
// the wording — TestAqpTranslateError) rewrites budget thinking to adaptive,
// and already-adaptive or thinking-less bodies pass through unchanged.
func TestThinkingDialectRejectionAndRewrite(t *testing.T) {

	in := []byte(`{"model":"m","thinking":{"type":"enabled","budget_tokens":8000},"messages":[{"role":"user","content":"hi"}]}`)
	out, changed := provider.RewriteThinkingAdaptive(in)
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
	if _, changed := provider.RewriteThinkingAdaptive([]byte(`{"thinking":{"type":"adaptive"}}`)); changed {
		t.Error("already-adaptive body must pass unchanged")
	}
	if _, changed := provider.RewriteThinkingAdaptive([]byte(`{"messages":[]}`)); changed {
		t.Error("body without thinking must pass unchanged")
	}
}
