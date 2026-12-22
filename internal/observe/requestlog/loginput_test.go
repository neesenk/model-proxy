package requestlog

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
)

func TestSessionIDFirstNonEmptyWins(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	r.Header.Set("x-claude-code-session-id", "")
	r.Header.Set("x-session-affinity", "sess-1")
	r.Header.Set("x-session-id", "  sess-2  ")
	if got := SessionID(r, configdomain.DefaultSessionHeaders); got != "sess-1" {
		t.Fatalf("session id = %q, want sess-1 (affinity outranks x-session-id)", got)
	}
	if got := SessionID(httptest.NewRequest(http.MethodPost, "/", nil), configdomain.DefaultSessionHeaders); got != "" {
		t.Fatalf("no header = %q, want empty", got)
	}
	// A custom allowlist overrides the order and trims the value.
	if got := SessionID(r, []string{"x-session-id"}); got != "sess-2" {
		t.Fatalf("custom allowlist = %q, want trimmed sess-2", got)
	}
}

func TestBuildInputCarriesAgent(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	resp := &http.Response{StatusCode: 200, Header: http.Header{}}
	in := BuildInput(
		LogCtx{RequestID: "r1", Agent: "codex"},
		r, "anthropic", "m", configdomain.RouteTarget{}, resp, time.Now(), nil,
	)
	if in.Agent != "codex" {
		t.Errorf("agent = %q, want codex", in.Agent)
	}
}

func TestBuildInputSessionIDPrefersLogCtx(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	r.Header.Set("x-claude-code-session-id", "from-header")
	resp := &http.Response{StatusCode: 200, Header: http.Header{}}
	in := BuildInput(
		LogCtx{RequestID: "r1", SessionID: "from-ctx"},
		r, "anthropic", "m", configdomain.RouteTarget{}, resp, time.Now(), nil,
	)
	if in.SessionID != "from-ctx" {
		t.Errorf("session id = %q, want from-ctx", in.SessionID)
	}
	// Empty LogCtx.SessionID stays empty so BuildInput never bypasses the
	// caller's session_headers allowlist.
	in2 := BuildInput(
		LogCtx{RequestID: "r2"},
		r, "anthropic", "m", configdomain.RouteTarget{}, resp, time.Now(), nil,
	)
	if in2.SessionID != "" {
		t.Errorf("empty LogCtx session id = %q, want empty", in2.SessionID)
	}
}

// TestBuildInputMapsRuntimeValuesAndPrefersOriginalBody:
// the log input prefers the ORIGINAL client body over the rewritten upstream
// body and snapshots the response header.
func TestBuildInputMapsRuntimeValuesAndPrefersOriginalBody(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	response := &http.Response{
		StatusCode: http.StatusCreated,
		Header: http.Header{
			"Content-Type": {"application/json"},
			"X-Request-Id": {"upstream-id"},
		},
	}
	original := []byte(`{"model":"public-model","messages":[]}`)
	rewritten := []byte(`{"model":"backend-model","messages":[]}`)
	startedAt := time.Unix(1_000, 0)

	input := BuildInput(
		LogCtx{
			RequestID: "request-1",
			SessionID: "session-1",
			Attempt:   2,
			Exposed:   "public-route",
			OrigBody:  original,
		},
		request,
		"anthropic",
		"public-model",
		configdomain.RouteTarget{Provider: "provider-a", Model: "backend-model"},
		response,
		startedAt,
		rewritten,
	)

	if input.RequestID != "request-1" || input.SessionID != "session-1" {
		t.Errorf("identity = request:%q session:%q, want request-1/session-1", input.RequestID, input.SessionID)
	}
	if input.Protocol != "anthropic" || input.Method != http.MethodPost || input.Path != "/v1/messages" {
		t.Errorf("transport = protocol:%q method:%q path:%q", input.Protocol, input.Method, input.Path)
	}
	if input.CalledModel != "public-model" || input.UpstreamModel != "backend-model" ||
		input.Exposed != "public-route" || input.Provider != "provider-a" {
		t.Errorf(
			"routing = called:%q upstream:%q exposed:%q provider:%q",
			input.CalledModel,
			input.UpstreamModel,
			input.Exposed,
			input.Provider,
		)
	}
	if input.Attempt != 2 || input.Status != http.StatusCreated || !input.StartedAt.Equal(startedAt) {
		t.Errorf("attempt/status/start = %d/%d/%s", input.Attempt, input.Status, startedAt)
	}
	if got := string(input.RequestBody); got != string(original) {
		t.Errorf("request body = %s, want original client body %s (not rewritten %s)", got, original, rewritten)
	}

	response.Header.Set("Content-Type", "text/plain")
	if got := input.ResponseHeader.Get("Content-Type"); got != "application/json" {
		t.Errorf("response header snapshot changed to %q after source mutation", got)
	}
}

// TestBuildInputFallsBackToUpstreamBodyForInternalLeg:
// an internal leg without an original body logs the actual upstream body.
func TestBuildInputFallsBackToUpstreamBodyForInternalLeg(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
	upstream := []byte(`{"model":"panel-model","input":"prompt"}`)

	input := BuildInput(
		LogCtx{RequestID: "request-1", Exposed: "public-route"},
		request,
		"responses",
		"public-route",
		configdomain.RouteTarget{Provider: "provider-b", Model: "panel-model"},
		response,
		time.Now(),
		upstream,
	)

	if got := string(input.RequestBody); got != string(upstream) {
		t.Errorf("request body = %s, want internal upstream body %s", got, upstream)
	}
}

// TestBuildInputCarriesConversionDiagnostics: per-attempt conversion
// diagnostics ride the log context into the request-log input.
func TestBuildInputCarriesConversionDiagnostics(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}

	input := BuildInput(
		LogCtx{
			RequestID:   "req-diag",
			Exposed:     "route",
			Diagnostics: []ConversionDiagnostic{{Code: "tools_dropped", Detail: "2 server tools"}},
		},
		request,
		"anthropic",
		"m",
		configdomain.RouteTarget{Provider: "p", Model: "m"},
		response,
		time.Now(),
		nil,
	)
	if len(input.Diagnostics) != 1 || input.Diagnostics[0].Code != "tools_dropped" {
		t.Fatalf("diagnostics = %+v, want one tools_dropped entry", input.Diagnostics)
	}
}
