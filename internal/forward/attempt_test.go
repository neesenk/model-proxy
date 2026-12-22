package forward

import (
	"net/http/httptest"
	"testing"

	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/protocol"
)

// TestNewTargetAttemptOnlyGroupsPreparedInputs (moved from app): the factory
// must only group already-prepared inputs — no rewriting, conversion or
// expansion.
func TestNewTargetAttemptOnlyGroupsPreparedInputs(t *testing.T) {
	cfg := &Config{}
	runtime := Snapshot{Cfg: cfg, Generation: 41}
	plan := NewPlan(PlanInput{
		Target:          RouteTarget{Provider: "upstream", Model: "target-model"},
		ProviderConfig:  Provider{OpenAIBaseURL: "https://example.invalid", Provider: "test-static"},
		ClientProtocol:  protocol.Responses,
		BackendProtocol: protocol.OpenAI,
		ClientPath:      "/v1/responses",
		ImageOK:         true,
	})
	req := httptest.NewRequest("POST", "/v1/responses", nil)
	writer := httptest.NewRecorder()
	body := []byte(`{"model":"client-model"}`)
	retryTarget := RouteTarget{Provider: "retry", Model: "larger"}

	attempt := newTargetAttempt(
		runtime,
		plan,
		Exchange{Request: req, Writer: writer, Body: body},
		Scope{
			CalledModel:      "client-model",
			Agent:            "test-agent",
			Log:              requestlog.LogCtx{RequestID: "req-1", Exposed: "public-model"},
			ResponsesHistory: []any{"history"},
			ResponsesSession: "session-1",
		},
		Policy{
			Force:      true,
			LastTarget: true,
			ContextRetry: func() []RouteTarget {
				return []RouteTarget{retryTarget}
			},
		},
	)

	attemptRuntime := attempt.Runtime()
	if attemptRuntime.Generation != 41 || attemptRuntime.Scheduling != cfg.Scheduling {
		t.Fatalf("runtime group changed: %+v", attemptRuntime)
	}
	attemptPlan := attempt.Plan()
	if attemptPlan.Target() != plan.Target() ||
		attemptPlan.ClientProtocol() != protocol.Responses ||
		attemptPlan.BackendProtocol() != protocol.OpenAI ||
		attemptPlan.BaseURL() != plan.BaseURL() ||
		attemptPlan.UpstreamPath() != plan.UpstreamPath() {
		t.Fatalf("plan group changed: %+v", attemptPlan)
	}
	exchange := attempt.Exchange()
	if exchange.Request != req || exchange.Writer != writer || string(exchange.Body) != string(body) {
		t.Fatalf("exchange group changed: %+v", exchange)
	}
	scope := attempt.Scope()
	if scope.CalledModel != "client-model" ||
		scope.Agent != "test-agent" ||
		scope.Log.RequestID != "req-1" ||
		scope.ResponsesSession != "session-1" {
		t.Fatalf("scope group changed: %+v", scope)
	}
	policy := attempt.Policy()
	if !policy.Force || !policy.LastTarget {
		t.Fatalf("policy group changed: %+v", policy)
	}
	retried := policy.ContextRetry()
	if len(retried) != 1 || retried[0] != retryTarget {
		t.Fatalf("context retry = %+v, want %+v", retried, retryTarget)
	}
	if string(exchange.Body) != `{"model":"client-model"}` {
		t.Fatalf("factory rewrote body: %s", exchange.Body)
	}
}

// TestNewTargetAttemptNilConfigTolerated: a snapshot without config must not
// nil-deref (Scheduling zero value).
func TestNewTargetAttemptNilConfigTolerated(t *testing.T) {
	attempt := newTargetAttempt(
		Snapshot{Generation: 7},
		Plan{},
		Exchange{},
		Scope{},
		Policy{},
	)
	if attempt.Runtime().Generation != 7 {
		t.Fatalf("generation = %d, want 7", attempt.Runtime().Generation)
	}
}
