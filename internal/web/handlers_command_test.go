package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/observe/requestlog"
)

// requestCtxKey types the context value these tests attach to HTTP requests to
// prove the transport forwards r.Context() into CommandAPI calls.
type requestCtxKey string

type commandFake struct {
	resetStats     func() error
	refresh        func(string) bool
	quotaKnown     func(string) bool
	resetHealth    func(string) ([]string, int, error)
	freezeHealth   func(string) ([]string, error)
	setPin         func(string, string, time.Duration) (Pin, bool)
	clearPin       func(string) bool
	save           func([]byte) error
	validate       func([]byte) []ValidationIssue
	edit           func(EditRequest) error
	add            func(context.Context, string, AccountInput) (MutationResult, error)
	probe          func(context.Context, string, string) (ProbeResult, error)
	remove         func(string, string) (MutationResult, error)
	rename         func(string, string, string) (MutationResult, error)
	createKey      func(string) (APIKeyCreated, error)
	setKeyLabel    func(string, string) error
	begin          func(context.Context, string) (LoginStart, error)
	refreshMdls    func(context.Context, string, bool) (ModelsRefreshResult, ModelsRefreshJob, error)
	setModelDisabl func(string, string, bool) error
	probeMCP       func(context.Context, string) (MCPProbeResult, error)
	takeoverRun    func(TakeoverRunRequest) (TakeoverRunResult, error)
	takeoverRest   func(string) (TakeoverRestoreResult, error)
	replay         func(context.Context, string, string) (ReplayResult, error)
	routeTest      func(context.Context, string) (RouteTestResult, error)
	catalogPull    func(context.Context) (ModelsCatalogPull, error)
	deleteProv     func(context.Context, string) (ProviderDeleteResult, error)
}

func (fake *commandFake) APIKeys() (KeysResult, error) { return KeysResult{}, nil }
func (fake *commandFake) CreateAPIKey(label string) (APIKeyCreated, error) {
	if fake.createKey != nil {
		return fake.createKey(label)
	}
	return APIKeyCreated{}, nil
}
func (fake *commandFake) RevokeAPIKey(string) error { return nil }
func (fake *commandFake) SetAPIKeyLabel(id, label string) error {
	if fake.setKeyLabel != nil {
		return fake.setKeyLabel(id, label)
	}
	return nil
}
func (fake *commandFake) APIKeyUsage(string, time.Time, time.Time) ([]requestlog.KeyUsageEntry, error) {
	return nil, nil
}

func (fake *commandFake) ResetStats() error {
	if fake.resetStats != nil {
		return fake.resetStats()
	}
	return nil
}

func (fake *commandFake) RefreshQuota(provider string) bool {
	if fake.refresh != nil {
		return fake.refresh(provider)
	}
	return true
}

func (fake *commandFake) QuotaProviderKnown(provider string) bool {
	if fake.quotaKnown != nil {
		return fake.quotaKnown(provider)
	}
	return true
}

func (fake *commandFake) ResetHealth(provider string) ([]string, int, error) {
	if fake.resetHealth != nil {
		return fake.resetHealth(provider)
	}
	return nil, 0, nil
}

func (fake *commandFake) FreezeHealth(provider string) ([]string, error) {
	if fake.freezeHealth != nil {
		return fake.freezeHealth(provider)
	}
	return nil, nil
}

func (fake *commandFake) SetPin(route, provider string, ttl time.Duration) (Pin, bool) {
	if fake.setPin != nil {
		return fake.setPin(route, provider, ttl)
	}
	return Pin{}, true
}

func (fake *commandFake) ClearPin(route string) bool {
	if fake.clearPin != nil {
		return fake.clearPin(route)
	}
	return true
}

func (fake *commandFake) SaveConfig(contents []byte) error {
	if fake.save != nil {
		return fake.save(contents)
	}
	return nil
}

func (fake *commandFake) ValidateConfig(contents []byte) []ValidationIssue {
	if fake.validate != nil {
		return fake.validate(contents)
	}
	return nil
}

func (fake *commandFake) EditConfig(req EditRequest) error {
	if fake.edit != nil {
		return fake.edit(req)
	}
	return nil
}

func (fake *commandFake) AddAccount(ctx context.Context, provider string, input AccountInput) (MutationResult, error) {
	if fake.add != nil {
		return fake.add(ctx, provider, input)
	}
	return MutationResult{}, nil
}

func (fake *commandFake) ProbeAccount(ctx context.Context, provider, id string) (ProbeResult, error) {
	if fake.probe != nil {
		return fake.probe(ctx, provider, id)
	}
	return ProbeResult{}, nil
}

func (fake *commandFake) RemoveAccount(provider, id string) (MutationResult, error) {
	if fake.remove != nil {
		return fake.remove(provider, id)
	}
	return MutationResult{}, nil
}

func (fake *commandFake) RenameAccount(provider, id, label string) (MutationResult, error) {
	if fake.rename != nil {
		return fake.rename(provider, id, label)
	}
	return MutationResult{}, nil
}

func (fake *commandFake) BeginLogin(ctx context.Context, provider, accountID string) (LoginStart, error) {
	if fake.begin != nil {
		return fake.begin(ctx, provider)
	}
	return LoginStart{}, nil
}

func (fake *commandFake) RunTakeover(req TakeoverRunRequest) (TakeoverRunResult, error) {
	if fake.takeoverRun != nil {
		return fake.takeoverRun(req)
	}
	return TakeoverRunResult{}, nil
}

func (fake *commandFake) RestoreTakeover(client string) (TakeoverRestoreResult, error) {
	if fake.takeoverRest != nil {
		return fake.takeoverRest(client)
	}
	return TakeoverRestoreResult{}, nil
}

func (fake *commandFake) Replay(ctx context.Context, id, provider string) (ReplayResult, error) {
	if fake.replay != nil {
		return fake.replay(ctx, id, provider)
	}
	return ReplayResult{}, nil
}

func (fake *commandFake) TestRoute(ctx context.Context, model string) (RouteTestResult, error) {
	if fake.routeTest != nil {
		return fake.routeTest(ctx, model)
	}
	return RouteTestResult{}, nil
}

func (fake *commandFake) PullModelsCatalog(ctx context.Context) (ModelsCatalogPull, error) {
	if fake.catalogPull != nil {
		return fake.catalogPull(ctx)
	}
	return ModelsCatalogPull{}, nil
}

func newCommandTestServer(t *testing.T, commands commandAPI) *Server {
	t.Helper()
	server, err := New(Options{reads: &readAPIStub{}, commands: commands})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	return server
}

func commandRequest(server *Server, method, path, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	// serveAPI is the handler Register installs at /api/; call it directly so
	// malformed paths ("///", "//start") reach serveAPI's own path parsing —
	// a ServeMux would clean-redirect them before dispatch.
	server.serveAPI(recorder, request)
	return recorder
}

func commandJSON(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if got := recorder.Header().Get("content-type"); got != "application/json" {
		t.Fatalf("content-type=%q want application/json", got)
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode JSON %q: %v", recorder.Body.String(), err)
	}
	return body
}

func requireCommandResponse(t *testing.T, recorder *httptest.ResponseRecorder, status int, want map[string]any) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status=%d want %d body=%s", recorder.Code, status, recorder.Body.String())
	}
	got := commandJSON(t, recorder)
	if len(got) != len(want) {
		t.Fatalf("body=%v want exactly %v", got, want)
	}
	for key, value := range want {
		if !reflect.DeepEqual(got[key], value) {
			t.Fatalf("body[%q]=%#v want %#v; body=%v", key, got[key], value, got)
		}
	}
}

func TestCommandTokensResetContract(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		calls := 0
		server := newCommandTestServer(t, &commandFake{resetStats: func() error {
			calls++
			return nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/tokens/reset", ""), http.StatusOK, map[string]any{"status": "reset"})
		if calls != 1 {
			t.Fatalf("ResetStats calls=%d want 1", calls)
		}
	})
	t.Run("error", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{resetStats: func() error { return errors.New("sqlite unavailable") }})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/tokens/reset", ""), http.StatusInternalServerError, map[string]any{"error": "sqlite unavailable"})
	})
}

func TestCommandModelsRefreshContract(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		var gotProvider string
		server := newCommandTestServer(t, &commandFake{refreshMdls: func(_ context.Context, provider string, _ bool) (ModelsRefreshResult, ModelsRefreshJob, error) {
			gotProvider = provider
			return ModelsRefreshResult{
				Provider:      provider,
				Kept:          []string{"glm"},
				Added:         []string{"glm"},
				Removed:       []string{},
				PolicyDropped: []string{},
				ProbeDropped:  []ModelsRefreshDrop{},
				ConfigUpdated: true,
			}, nil, nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/refresh", `{"provider":"zhipu"}`), http.StatusOK, map[string]any{
			"provider":       "zhipu",
			"kept":           []any{"glm"},
			"added":          []any{"glm"},
			"removed":        []any{},
			"policy_dropped": []any{},
			"probe_dropped":  []any{},
			"config_updated": true,
		})
		if gotProvider != "zhipu" {
			t.Fatalf("PrepareModelsRefresh provider=%q want zhipu", gotProvider)
		}
	})
	t.Run("missing provider field", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/refresh", `{}`), http.StatusBadRequest, map[string]any{"error": "provider is required"})
	})
	t.Run("malformed body", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{})
		rec := commandRequest(server, http.MethodPost, "/api/models/refresh", "not-json")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed body status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("command error maps to port status", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{refreshMdls: func(context.Context, string, bool) (ModelsRefreshResult, ModelsRefreshJob, error) {
			return ModelsRefreshResult{}, nil, NewHTTPError(http.StatusNotFound, "unknown provider: ghost")
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/refresh", `{"provider":"ghost"}`), http.StatusNotFound, map[string]any{"error": "unknown provider: ghost"})
	})
}

func TestCommandQuotaRefreshContract(t *testing.T) {
	var providers []string
	server := newCommandTestServer(t, &commandFake{
		quotaKnown: func(provider string) bool { return provider != "missing" },
		refresh: func(provider string) bool {
			providers = append(providers, provider)
			return true
		},
	})
	requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/quota/refresh", ""), http.StatusOK, map[string]any{"status": "refreshed"})
	requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/quota/refresh", `{"provider":"aqp#one"}`), http.StatusOK, map[string]any{"status": "refreshed", "provider": "aqp#one"})
	requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/quota/refresh", `{"provider":"missing"}`), http.StatusNotFound, map[string]any{"error": "unknown provider: missing"})
	// A malformed body is rejected without triggering any refresh — it must not
	// silently degrade into a full-network poll.
	malformed := commandRequest(server, http.MethodPost, "/api/quota/refresh", "not-json")
	if malformed.Code != http.StatusBadRequest {
		t.Fatalf("malformed body status=%d body=%s", malformed.Code, malformed.Body.String())
	}
	if errorText := commandJSON(t, malformed)["error"]; !strings.HasPrefix(errorText.(string), "malformed JSON body: ") {
		t.Fatalf("error=%q missing malformed prefix", errorText)
	}
	if got, want := strings.Join(providers, ","), ",aqp#one"; got != want {
		t.Fatalf("RefreshQuota providers=%q want %q", got, want)
	}
	t.Run("sync failure keeps last-known-good and is a 502", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{
			quotaKnown: func(string) bool { return true },
			refresh:    func(string) bool { return false },
		})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/quota/refresh", `{"provider":"zhipu"}`), http.StatusBadGateway, map[string]any{"error": "quota sync failed for zhipu; kept last-known-good"})
	})
	t.Run("pay-as-you-go provider is not quota-tracked", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{
			quotaKnown: func(provider string) bool { return provider != "shopee" },
		})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/quota/refresh", `{}`), http.StatusOK, map[string]any{"status": "refreshed"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/quota/refresh", `{"provider":"shopee"}`), http.StatusNotFound, map[string]any{"error": "unknown provider: shopee"})
	})
}

func TestCommandHealthResetContract(t *testing.T) {
	t.Run("empty body targets all", func(t *testing.T) {
		var provider string
		server := newCommandTestServer(t, &commandFake{resetHealth: func(got string) ([]string, int, error) {
			provider = got
			return []string{"aqp", "codex"}, 2, nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/health/reset", ""), http.StatusOK, map[string]any{"cleared": []any{"aqp", "codex"}, "model_locks_cleared": float64(2)})
		if provider != "" {
			t.Fatalf("ResetHealth provider=%q want all target empty string", provider)
		}
	})
	t.Run("malformed body", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{})
		recorder := commandRequest(server, http.MethodPost, "/api/health/reset", "{")
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		if errorText := commandJSON(t, recorder)["error"]; !strings.HasPrefix(errorText.(string), "malformed JSON body: ") {
			t.Fatalf("error=%q missing malformed prefix", errorText)
		}
	})
	t.Run("persist error preserves the stable prefix", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{resetHealth: func(string) ([]string, int, error) {
			return nil, 0, errors.New("write state")
		}})
		recorder := commandRequest(server, http.MethodPost, "/api/health/reset", `{"provider":"aqp"}`)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		if got, want := commandJSON(t, recorder)["error"], "state cleared in memory but persist failed: write state"; got != want {
			t.Fatalf("error=%q want %q", got, want)
		}
	})
}

func TestCommandHealthFreezeContract(t *testing.T) {
	t.Run("named provider freezes and reports matches", func(t *testing.T) {
		var provider string
		server := newCommandTestServer(t, &commandFake{freezeHealth: func(got string) ([]string, error) {
			provider = got
			return []string{"aqp", "aqp#one"}, nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/health/freeze", `{"provider":"aqp"}`), http.StatusOK, map[string]any{"frozen": []any{"aqp", "aqp#one"}})
		if provider != "aqp" {
			t.Fatalf("FreezeHealth provider=%q want aqp", provider)
		}
	})
	t.Run("empty provider is rejected — no freeze-all", func(t *testing.T) {
		called := false
		server := newCommandTestServer(t, &commandFake{freezeHealth: func(string) ([]string, error) {
			called = true
			return nil, nil
		}})
		for _, body := range []string{"", `{}`, `{"provider":""}`} {
			recorder := commandRequest(server, http.MethodPost, "/api/health/freeze", body)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("body %q: status=%d body=%s, want 400", body, recorder.Code, recorder.Body.String())
			}
			if got := commandJSON(t, recorder)["error"]; got != "provider is required" {
				t.Errorf("body %q: error=%q, want the provider-required message", body, got)
			}
		}
		if called {
			t.Error("empty provider reached FreezeHealth — freeze-all must be rejected at the transport")
		}
	})
	t.Run("malformed body", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{})
		recorder := commandRequest(server, http.MethodPost, "/api/health/freeze", "{")
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		if errorText := commandJSON(t, recorder)["error"]; !strings.HasPrefix(errorText.(string), "malformed JSON body: ") {
			t.Fatalf("error=%q missing malformed prefix", errorText)
		}
	})
	t.Run("persist error preserves the stable prefix", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{freezeHealth: func(string) ([]string, error) {
			return nil, errors.New("write state")
		}})
		recorder := commandRequest(server, http.MethodPost, "/api/health/freeze", `{"provider":"aqp"}`)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		if got, want := commandJSON(t, recorder)["error"], "state frozen in memory but persist failed: write state"; got != want {
			t.Fatalf("error=%q want %q", got, want)
		}
	})
}

func TestCommandPinContract(t *testing.T) {
	t.Run("set applies TTL and returns normalized expiry", func(t *testing.T) {
		var route, provider string
		var ttl time.Duration
		expires := time.Date(2026, time.July, 29, 3, 4, 5, 0, time.FixedZone("test", -7*60*60))
		server := newCommandTestServer(t, &commandFake{setPin: func(gotRoute, gotProvider string, gotTTL time.Duration) (Pin, bool) {
			route, provider, ttl = gotRoute, gotProvider, gotTTL
			if gotRoute == "permanent" {
				return Pin{}, true
			}
			return Pin{ExpiresAt: expires}, true
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/pin", `{"route":"fast","provider":"aqp","ttl_seconds":90}`), http.StatusOK, map[string]any{"route": "fast", "provider": "aqp", "expires_at": "2026-07-29T10:04:05Z", "status": "pinned"})
		if route != "fast" || provider != "aqp" || ttl != 90*time.Second {
			t.Fatalf("SetPin args=(%q,%q,%s) want (fast,aqp,1m30s)", route, provider, ttl)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/pin", `{"route":"permanent","provider":"aqp"}`), http.StatusOK, map[string]any{"route": "permanent", "provider": "aqp", "expires_at": "", "status": "pinned"})
		if ttl != 0 {
			t.Fatalf("SetPin default TTL=%s want 0", ttl)
		}
	})
	t.Run("validation and unavailable target", func(t *testing.T) {
		calls := 0
		server := newCommandTestServer(t, &commandFake{setPin: func(string, string, time.Duration) (Pin, bool) {
			calls++
			return Pin{}, false
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/pin", "{"), http.StatusBadRequest, map[string]any{"error": "parse pin body: unexpected EOF"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/pin", `{"route":""}`), http.StatusBadRequest, map[string]any{"error": "route and provider are required"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/pin", `{"route":"fast","provider":"missing","ttl_seconds":-1}`), http.StatusBadRequest, map[string]any{"error": "cannot pin \"fast\" to \"missing\": no such route, or the route has no target for that provider"})
		if calls != 1 {
			t.Fatalf("SetPin calls=%d want 1", calls)
		}
	})
	t.Run("clear requires route and returns exact removal result", func(t *testing.T) {
		var routes []string
		server := newCommandTestServer(t, &commandFake{clearPin: func(route string) bool {
			routes = append(routes, route)
			return route == "fast"
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/pin", ""), http.StatusBadRequest, map[string]any{"error": "route query param is required"})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/pin?route=fast", ""), http.StatusOK, map[string]any{"route": "fast", "removed": true})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/pin?route=gone", ""), http.StatusOK, map[string]any{"route": "gone", "removed": false})
		if got, want := strings.Join(routes, ","), "fast,gone"; got != want {
			t.Fatalf("ClearPin routes=%q want %q", got, want)
		}
	})
}

func TestCommandConfigContract(t *testing.T) {
	t.Run("put success parse and application errors", func(t *testing.T) {
		var saved []byte
		server := newCommandTestServer(t, &commandFake{save: func(contents []byte) error {
			saved = append([]byte(nil), contents...)
			if string(contents) == "bad: [" {
				return NewHTTPError(http.StatusUnprocessableEntity, "invalid YAML")
			}
			return nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config", `{"yaml":"routes: []\n"}`), http.StatusOK, map[string]any{"status": "reloaded"})
		if got, want := string(saved), "routes: []\n"; got != want {
			t.Fatalf("SaveConfig body=%q want %q", got, want)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config", "{"), http.StatusBadRequest, map[string]any{"error": "invalid JSON body: unexpected EOF"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config", `{"yaml":"bad: ["}`), http.StatusUnprocessableEntity, map[string]any{"error": "invalid YAML"})
	})
	t.Run("edit validates kind and sends exact structured request", func(t *testing.T) {
		var got EditRequest
		server := newCommandTestServer(t, &commandFake{edit: func(request EditRequest) error {
			got = request
			if request.Name == "broken" {
				return errors.New("reload failed")
			}
			return nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/edit", "{"), http.StatusBadRequest, map[string]any{"error": "unexpected EOF"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/edit", `{"kind":"nope"}`), http.StatusBadRequest, map[string]any{"error": "unknown edit kind: nope"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/edit", `{"kind":"guard"}`), http.StatusBadRequest, map[string]any{"error": "unknown edit kind: guard"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/edit", `{"kind":"route","name":"fast","data":{"model":"gpt"}}`), http.StatusOK, map[string]any{"status": "reloaded"})
		if got.Kind != "route" || got.Name != "fast" || len(got.Data) != 1 || got.Data["model"] != "gpt" {
			t.Fatalf("EditConfig request=%#v", got)
		}
		for _, kind := range []string{"general", "scheduling", "request_log", "stats", "provider", "route"} {
			requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/edit", `{"kind":"`+kind+`"}`), http.StatusOK, map[string]any{"status": "reloaded"})
			if got.Kind != kind {
				t.Fatalf("EditConfig kind=%q want %q", got.Kind, kind)
			}
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/edit", `{"kind":"general","name":"broken"}`), http.StatusBadRequest, map[string]any{"error": "reload failed"})
	})
	t.Run("validate lints without saving", func(t *testing.T) {
		var got []byte
		server := newCommandTestServer(t, &commandFake{
			validate: func(contents []byte) []ValidationIssue {
				got = append([]byte(nil), contents...)
				if strings.Contains(string(contents), "bad") {
					return []ValidationIssue{{Line: 3, Message: "boom"}}
				}
				return nil
			},
			save: func([]byte) error {
				t.Error("validate must not persist")
				return nil
			},
		})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/validate", `{"yaml":"routes: []\n"}`), http.StatusOK, map[string]any{"ok": true, "errors": []any{}})
		if string(got) != "routes: []\n" {
			t.Fatalf("ValidateConfig body=%q", got)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/validate", `{"yaml":"bad: ["}`), http.StatusOK, map[string]any{
			"ok":     false,
			"errors": []any{map[string]any{"line": float64(3), "message": "boom"}},
		})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/config/validate", "{"), http.StatusBadRequest, map[string]any{"error": "invalid JSON body: unexpected EOF"})
	})
}

func TestCommandAccountContract(t *testing.T) {
	t.Run("add routing input context and errors", func(t *testing.T) {
		var provider string
		var input AccountInput
		var contextValue any
		calls := 0
		server := newCommandTestServer(t, &commandFake{add: func(ctx context.Context, gotProvider string, gotInput AccountInput) (MutationResult, error) {
			calls++
			provider, input, contextValue = gotProvider, gotInput, ctx.Value(requestCtxKey("request"))
			if gotProvider == "fail" {
				return MutationResult{}, NewHTTPError(http.StatusConflict, "already exists")
			}
			return MutationResult{ID: "acct-1", Warning: "reload deferred"}, nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/", `{}`), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/extra", `{}`), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/", `{}`), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp///", `{}`), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>"})
		if calls != 0 {
			t.Fatalf("AddAccount calls=%d want no malformed-path mutation", calls)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp", "{"), http.StatusBadRequest, map[string]any{"error": "unexpected EOF"})
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/api/accounts/aqp", strings.NewReader(`{"api_key":"secret","label":"one","replace":true}`)).WithContext(context.WithValue(context.Background(), requestCtxKey("request"), "add-context"))
		serveWebRequest(server, recorder, request)
		requireCommandResponse(t, recorder, http.StatusOK, map[string]any{"id": "acct-1", "status": "added", "warning": "reload deferred"})
		if provider != "aqp" || input.APIKey != "secret" || input.Label != "one" || !input.Replace || contextValue != "add-context" {
			t.Fatalf("AddAccount args provider=%q input=%#v context=%v", provider, input, contextValue)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/fail", `{}`), http.StatusConflict, map[string]any{"error": "already exists"})
	})
	t.Run("test routing presentation context and errors", func(t *testing.T) {
		var provider, id string
		var contextValue any
		server := newCommandTestServer(t, &commandFake{probe: func(ctx context.Context, gotProvider, gotID string) (ProbeResult, error) {
			provider, id, contextValue = gotProvider, gotID, ctx.Value(requestCtxKey("request"))
			if gotID == "missing" {
				return ProbeResult{}, NewHTTPError(http.StatusGone, "deleted")
			}
			if gotID == "failed" {
				return ProbeResult{OK: false, HTTPStatus: 429, Reason: "rate limited", Provider: gotProvider, AccountID: gotID, Model: "m", Latency: 1750 * time.Millisecond}, nil
			}
			return ProbeResult{OK: true, HTTPStatus: 200, Provider: gotProvider, AccountID: gotID, Model: "m", Latency: 3 * time.Millisecond}, nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/test", ""), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>/<id>/test"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/failed/test", ""), http.StatusOK, map[string]any{"status": "failed", "reason": "rate limited", "http_status": float64(429), "latency_ms": float64(1750), "provider": "aqp", "account_id": "failed", "model": "m"})
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/api/accounts/aqp/one/test", nil).WithContext(context.WithValue(context.Background(), requestCtxKey("request"), "probe-context"))
		serveWebRequest(server, recorder, request)
		requireCommandResponse(t, recorder, http.StatusOK, map[string]any{"status": "ok", "http_status": float64(200), "latency_ms": float64(3), "provider": "aqp", "account_id": "one", "model": "m"})
		if provider != "aqp" || id != "one" || contextValue != "probe-context" {
			t.Fatalf("ProbeAccount args=(%q,%q,%v)", provider, id, contextValue)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/missing/test", ""), http.StatusGone, map[string]any{"error": "deleted"})
	})
	t.Run("remove routing and errors", func(t *testing.T) {
		var provider, id string
		calls := 0
		server := newCommandTestServer(t, &commandFake{remove: func(gotProvider, gotID string) (MutationResult, error) {
			calls++
			provider, id = gotProvider, gotID
			if gotID == "fail" {
				return MutationResult{}, errors.New("cannot remove")
			}
			return MutationResult{Warning: "reload deferred"}, nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/accounts/aqp", ""), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>/<id>"})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/accounts/aqp/", ""), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>/<id>"})
		// A slash inside the id segment must not be folded into the id: the id is
		// a single path segment (mirrors handleAccountAdd's strict check).
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/accounts/aqp/a/b", ""), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>/<id>"})
		if calls != 0 {
			t.Fatalf("RemoveAccount calls=%d want no malformed-path mutation", calls)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/accounts/aqp/one", ""), http.StatusOK, map[string]any{"status": "removed", "warning": "reload deferred"})
		if provider != "aqp" || id != "one" {
			t.Fatalf("RemoveAccount args=(%q,%q)", provider, id)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/accounts/aqp/fail", ""), http.StatusBadRequest, map[string]any{"error": "cannot remove"})
	})
	t.Run("provider delete routing and errors", func(t *testing.T) {
		var names []string
		server := newCommandTestServer(t, &commandFake{deleteProv: func(_ context.Context, name string) (ProviderDeleteResult, error) {
			names = append(names, name)
			switch name {
			case "busy":
				return ProviderDeleteResult{}, NewHTTPError(http.StatusConflict, "still has accounts")
			case "unreadable":
				return ProviderDeleteResult{}, NewHTTPError(http.StatusInternalServerError, "account store read failed")
			case "warn":
				return ProviderDeleteResult{Warning: "reload deferred"}, nil
			case "routed":
				return ProviderDeleteResult{RoutesUpdated: []string{"r1"}, RoutesRemoved: []string{"r2"}}, nil
			}
			return ProviderDeleteResult{}, nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/providers/", ""), http.StatusBadRequest, map[string]any{"error": "expected /api/providers/<name>"})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/providers/a/b", ""), http.StatusBadRequest, map[string]any{"error": "expected /api/providers/<name>"})
		if len(names) != 0 {
			t.Fatalf("DeleteProvider calls=%v want no malformed-path mutation", names)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/providers/acme", ""), http.StatusOK, map[string]any{"status": "deleted", "name": "acme", "routes_updated": []any{}, "routes_removed": []any{}})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/providers/warn", ""), http.StatusOK, map[string]any{"status": "deleted", "name": "warn", "routes_updated": []any{}, "routes_removed": []any{}, "warning": "reload deferred"})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/providers/routed", ""), http.StatusOK, map[string]any{"status": "deleted", "name": "routed", "routes_updated": []any{"r1"}, "routes_removed": []any{"r2"}})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/providers/busy", ""), http.StatusConflict, map[string]any{"error": "still has accounts"})
		requireCommandResponse(t, commandRequest(server, http.MethodDelete, "/api/providers/unreadable", ""), http.StatusInternalServerError, map[string]any{"error": "account store read failed"})
		if strings.Join(names, ",") != "acme,warn,routed,busy,unreadable" {
			t.Fatalf("DeleteProvider args=%v", names)
		}
	})
	t.Run("rename routing and errors", func(t *testing.T) {
		var provider, id, label string
		calls := 0
		server := newCommandTestServer(t, &commandFake{rename: func(gotProvider, gotID, gotLabel string) (MutationResult, error) {
			calls++
			provider, id, label = gotProvider, gotID, gotLabel
			if gotID == "fail" {
				return MutationResult{}, errors.New("unknown account")
			}
			return MutationResult{ID: gotID}, nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/label", `{}`), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>/<id>/label"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp//label", `{}`), http.StatusBadRequest, map[string]any{"error": "expected /api/accounts/<provider>/<id>/label"})
		if calls != 0 {
			t.Fatalf("RenameAccount calls=%d want no malformed-path mutation", calls)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/one/label", "{"), http.StatusBadRequest, map[string]any{"error": "unexpected EOF"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/one/label", `{"label":"work"}`), http.StatusOK, map[string]any{"id": "one", "status": "renamed"})
		if provider != "aqp" || id != "one" || label != "work" {
			t.Fatalf("RenameAccount args=(%q,%q,%q)", provider, id, label)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/accounts/aqp/fail/label", `{"label":"x"}`), http.StatusBadRequest, map[string]any{"error": "unknown account"})
	})
}

func TestCommandKeysContract(t *testing.T) {
	t.Run("key label routing and errors", func(t *testing.T) {
		var id, label string
		calls := 0
		server := newCommandTestServer(t, &commandFake{setKeyLabel: func(gotID, gotLabel string) error {
			calls++
			id, label = gotID, gotLabel
			if gotID == "fail" {
				return NewHTTPError(http.StatusNotFound, "no forward key with id fail")
			}
			return nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/keys//label", `{}`), http.StatusBadRequest, map[string]any{"error": "key id is required"})
		if calls != 0 {
			t.Fatalf("SetAPIKeyLabel calls=%d want no id-less mutation", calls)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/keys/one/label", "{"), http.StatusBadRequest, map[string]any{"error": "malformed JSON body: unexpected EOF"})
		// The handler is a thin decode/classify layer: the label reaches the
		// service verbatim (admin owns the trim + clear semantics).
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/keys/one/label", `{"label":"  phone  "}`), http.StatusOK, map[string]any{"id": "one", "status": "renamed"})
		if id != "one" || label != "  phone  " {
			t.Fatalf("SetAPIKeyLabel args=(%q,%q)", id, label)
		}
		// Empty body label (field omitted) routes as the clear path.
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/keys/one/label", `{}`), http.StatusOK, map[string]any{"id": "one", "status": "renamed"})
		if label != "" {
			t.Fatalf("omitted label = %q, want empty", label)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/keys/fail/label", `{"label":"x"}`), http.StatusNotFound, map[string]any{"error": "no forward key with id fail"})
	})
}

type loginJobFunc func(context.Context) LoginUpdate

func (job loginJobFunc) Run(ctx context.Context) LoginUpdate { return job(ctx) }

func TestCommandLoginContract(t *testing.T) {
	t.Run("start session then poll pending and complete", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})
		server := newCommandTestServer(t, &commandFake{begin: func(ctx context.Context, provider string) (LoginStart, error) {
			if provider != "aqp" || ctx == nil {
				t.Fatalf("BeginLogin provider=%q context=%v", provider, ctx)
			}
			return LoginStart{Provider: "aqp", LoginURL: "https://login.example", Job: loginJobFunc(func(context.Context) LoginUpdate {
				close(started)
				<-release
				update := LoginUpdate{State: "done", Detail: "saved", Result: "acct-1", Warning: "reload deferred"}
				close(finished)
				return update
			})}, nil
		}})
		start := commandRequest(server, http.MethodPost, "/api/login/aqp/start", "")
		if start.Code != http.StatusOK {
			t.Fatalf("start status=%d body=%s", start.Code, start.Body.String())
		}
		body := commandJSON(t, start)
		if len(body) != 2 || body["login_url"] != "https://login.example" {
			t.Fatalf("start body=%v", body)
		}
		id, ok := body["session_id"].(string)
		if !ok || id == "" {
			t.Fatalf("session_id=%#v", body["session_id"])
		}
		<-started
		requireCommandResponse(t, commandRequest(server, http.MethodGet, "/api/login/"+id+"/poll", ""), http.StatusOK, map[string]any{"state": "pending", "detail": "https://login.example", "result": "", "warning": ""})
		close(release)
		<-finished
		server.Close()
		requireCommandResponse(t, commandRequest(server, http.MethodGet, "/api/login/"+id+"/poll", ""), http.StatusOK, map[string]any{"state": "done", "detail": "saved", "result": "acct-1", "warning": "reload deferred"})
	})
	t.Run("device flow, rejected start, nil job, unknown poll", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{begin: func(_ context.Context, provider string) (LoginStart, error) {
			switch provider {
			case "codex":
				return LoginStart{Provider: "codex", VerifyURL: "https://verify.example", UserCode: "ABCD", Job: loginJobFunc(func(context.Context) LoginUpdate { return LoginUpdate{State: "done"} })}, nil
			case "bad":
				return LoginStart{}, NewHTTPError(http.StatusUnauthorized, "login unavailable")
			case "nil":
				return LoginStart{Provider: "nil"}, nil
			default:
				t.Fatalf("unexpected provider %q", provider)
				return LoginStart{}, nil
			}
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/login//start", ""), http.StatusBadRequest, map[string]any{"error": "expected /api/login/<provider>/start"})
		start := commandRequest(server, http.MethodPost, "/api/login/codex/start", "")
		if start.Code != http.StatusOK {
			t.Fatalf("device start status=%d body=%s", start.Code, start.Body.String())
		}
		body := commandJSON(t, start)
		if len(body) != 3 || body["verify_url"] != "https://verify.example" || body["user_code"] != "ABCD" || body["session_id"] == "" {
			t.Fatalf("device start body=%v", body)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/login/bad/start", ""), http.StatusUnauthorized, map[string]any{"error": "login unavailable"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/login/nil/start", ""), http.StatusInternalServerError, map[string]any{"error": "login flow returned no job"})
		requireCommandResponse(t, commandRequest(server, http.MethodGet, "/api/login/unknown/poll", ""), http.StatusNotFound, map[string]any{"error": "unknown or expired session"})
	})
	t.Run("panicking job ends the session as an error", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{begin: func(context.Context, string) (LoginStart, error) {
			return LoginStart{Provider: "aqp", LoginURL: "https://login.example", Job: loginJobFunc(func(context.Context) LoginUpdate {
				panic("secret-panic-value")
			})}, nil
		}})
		id, _ := commandJSON(t, commandRequest(server, http.MethodPost, "/api/login/aqp/start", ""))["session_id"].(string)
		server.Close()
		requireCommandResponse(t, commandRequest(server, http.MethodGet, "/api/login/"+id+"/poll", ""), http.StatusOK, map[string]any{"state": "error", "detail": "https://login.example", "result": errTaskPanicked.Error(), "warning": ""})
	})
	t.Run("shutdown rejects a new job and records terminal error", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{begin: func(context.Context, string) (LoginStart, error) {
			return LoginStart{Provider: "aqp", LoginURL: "https://login.example", Job: completedLogin{}}, nil
		}})
		server.Close()
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/login/aqp/start", ""), http.StatusServiceUnavailable, map[string]any{"error": "server is shutting down"})
	})
}

func (*commandFake) AddProvider(context.Context, ProviderAddRequest) (ProviderAddResult, error) {
	return ProviderAddResult{}, nil
}

func (fake *commandFake) DeleteProvider(ctx context.Context, name string) (ProviderDeleteResult, error) {
	if fake.deleteProv != nil {
		return fake.deleteProv(ctx, name)
	}
	return ProviderDeleteResult{}, nil
}

func (*commandFake) PreviewProviderModels(context.Context, ProviderModelsPreviewRequest) ([]string, error) {
	return nil, nil
}

func (fake *commandFake) PrepareModelsRefresh(ctx context.Context, provider string, force bool) (ModelsRefreshResult, ModelsRefreshJob, error) {
	if fake.refreshMdls != nil {
		return fake.refreshMdls(ctx, provider, force)
	}
	return ModelsRefreshResult{Provider: provider}, nil, nil
}

func (fake *commandFake) SetModelDisabled(provider, model string, disabled bool) error {
	if fake.setModelDisabl != nil {
		return fake.setModelDisabl(provider, model, disabled)
	}
	return nil
}

func (fake *commandFake) ProbeMCP(ctx context.Context, name string) (MCPProbeResult, error) {
	if fake.probeMCP != nil {
		return fake.probeMCP(ctx, name)
	}
	return MCPProbeResult{OK: true, ServerName: "fake", Tools: []string{"search"}}, nil
}

func TestModelsRefreshReceivesRequestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	called := false
	server := newCommandTestServer(t, &commandFake{refreshMdls: func(got context.Context, name string, _ bool) (ModelsRefreshResult, ModelsRefreshJob, error) {
		called = true
		if name != "up" || got != ctx {
			t.Error("refresh did not receive exact request context and provider")
		}
		cancel()
		if !errors.Is(got.Err(), context.Canceled) {
			t.Error("request cancellation did not propagate")
		}
		return ModelsRefreshResult{}, nil, got.Err()
	}})
	r := httptest.NewRequest(http.MethodPost, "/api/models/refresh", strings.NewReader(`{"provider":"up"}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	server.handleModelsRefresh(w, r)
	if !called || w.Code != http.StatusBadRequest {
		t.Fatalf("refresh called=%v status=%d", called, w.Code)
	}
}

// TestModelsDisableHandler pins POST /api/models/disable's transport
// contract: the provider/model/disabled triple is required (missing fields,
// non-boolean disabled and malformed JSON are 400s), a plain port error
// (validation) maps to 400 with the backend message, a persist failure after
// the in-memory toggle applied maps to 500 with the stable prefix, and the
// happy path echoes the resulting state.
func TestModelsDisableHandler(t *testing.T) {
	t.Run("validates the request shape", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/disable", `{`),
			http.StatusBadRequest, map[string]any{"error": "malformed JSON body: unexpected EOF"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/disable", `{}`),
			http.StatusBadRequest, map[string]any{"error": "provider and model are required"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/disable", `{"provider":"up"}`),
			http.StatusBadRequest, map[string]any{"error": "provider and model are required"})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/disable", `{"provider":"up","model":"m1"}`),
			http.StatusBadRequest, map[string]any{"error": "disabled (boolean) is required"})
	})
	t.Run("surfaces the port error verbatim", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{setModelDisabl: func(provider, model string, disabled bool) error {
			return errors.New("unknown provider \"up\"")
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/disable", `{"provider":"up","model":"m1","disabled":true}`),
			http.StatusBadRequest, map[string]any{"error": "unknown provider \"up\""})
	})
	// A persist failure AFTER the in-memory toggle applied is a 500 with the
	// stable prefix (the admin service classifies it as an HTTPError; same
	// semantics as /api/health/reset and /api/health/freeze) — the client
	// must not treat it as "nothing happened".
	t.Run("persist failure after the in-memory toggle is a 500 with the stable prefix", func(t *testing.T) {
		server := newCommandTestServer(t, &commandFake{setModelDisabl: func(provider, model string, disabled bool) error {
			return NewHTTPError(
				http.StatusInternalServerError,
				"toggle applied in memory but persisting it failed: write state",
			)
		}})
		recorder := commandRequest(server, http.MethodPost, "/api/models/disable", `{"provider":"zhipu","model":"glm-4.7","disabled":true}`)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		if got, want := commandJSON(t, recorder)["error"], "toggle applied in memory but persisting it failed: write state"; got != want {
			t.Fatalf("error=%q want %q", got, want)
		}
	})
	t.Run("echoes the resulting state", func(t *testing.T) {
		var gotProvider, gotModel string
		var gotDisabled bool
		server := newCommandTestServer(t, &commandFake{setModelDisabl: func(provider, model string, disabled bool) error {
			gotProvider, gotModel, gotDisabled = provider, model, disabled
			return nil
		}})
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/disable", `{"provider":"zhipu","model":"glm-4.7","disabled":true}`),
			http.StatusOK, map[string]any{"provider": "zhipu", "model": "glm-4.7", "disabled": true, "status": "disabled"})
		if gotProvider != "zhipu" || gotModel != "glm-4.7" || !gotDisabled {
			t.Fatalf("port saw provider=%q model=%q disabled=%v", gotProvider, gotModel, gotDisabled)
		}
		requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/models/disable", `{"provider":"zhipu","model":"glm-4.7","disabled":false}`),
			http.StatusOK, map[string]any{"provider": "zhipu", "model": "glm-4.7", "disabled": false, "status": "enabled"})
	})
}

type fakeModelsRefreshJob struct {
	result  ModelsRefreshResult
	started chan struct{}
	release chan struct{}
	done    chan error
	aborted chan error
}

func (job *fakeModelsRefreshJob) Run(ctx context.Context) error {
	close(job.started)
	select {
	case <-job.release:
		job.done <- nil
		return nil
	case <-ctx.Done():
		job.done <- ctx.Err()
		return ctx.Err()
	}
}
func (job *fakeModelsRefreshJob) Result() ModelsRefreshResult { return job.result }
func (job *fakeModelsRefreshJob) Abort(err error) {
	job.aborted <- err
}

func TestHandleModelsRefreshStartsAsyncJobAndReturnsDiff(t *testing.T) {
	immediate := ModelsRefreshResult{
		Provider: "zp", Kept: []string{}, Added: []string{}, Removed: []string{},
		PolicyDropped: []string{}, ProbeDropped: []ModelsRefreshDrop{},
		UpstreamAdded: []string{"new"}, UpstreamDelisted: []string{"old"},
		Probing: true, Total: 2, Force: true,
	}
	job := &fakeModelsRefreshJob{started: make(chan struct{}), release: make(chan struct{}), done: make(chan error, 1), aborted: make(chan error, 1)}
	var released bool
	defer func() {
		if !released {
			close(job.release)
		}
	}()
	var gotForce bool
	server := newCommandTestServer(t, &commandFake{refreshMdls: func(_ context.Context, provider string, force bool) (ModelsRefreshResult, ModelsRefreshJob, error) {
		if provider != "zp" {
			t.Fatalf("provider = %q", provider)
		}
		gotForce = force
		return immediate, job, nil
	}})
	recorder := commandRequest(server, http.MethodPost, "/api/models/refresh", `{"provider":"zp","force":true}`)
	requireCommandResponse(t, recorder, http.StatusOK, map[string]any{
		"provider": "zp", "kept": []any{}, "added": []any{}, "removed": []any{},
		"policy_dropped": []any{}, "probe_dropped": []any{},
		"upstream_added": []any{"new"}, "upstream_delisted": []any{"old"},
		"config_updated": false, "probing": true, "total": float64(2), "force": true,
	})
	if !gotForce {
		t.Fatal("force was not forwarded to PrepareModelsRefresh")
	}
	<-job.started
	released = true
	close(job.release)
	if err := <-job.done; err != nil {
		t.Fatal(err)
	}
}

func TestHandleModelsRefreshAdmissionFailureAbortsJob(t *testing.T) {
	job := &fakeModelsRefreshJob{aborted: make(chan error, 1)}
	server := newCommandTestServer(t, &commandFake{refreshMdls: func(context.Context, string, bool) (ModelsRefreshResult, ModelsRefreshJob, error) {
		return ModelsRefreshResult{Provider: "zp", Probing: true}, job, nil
	}})
	server.tasks.Close()
	recorder := commandRequest(server, http.MethodPost, "/api/models/refresh", `{"provider":"zp"}`)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", recorder.Code, recorder.Body.String())
	}
	if err := <-job.aborted; err == nil {
		t.Fatal("job was not aborted after task admission failed")
	}
}

type panickingRefreshJob struct{ fakeModelsRefreshJob }

func (*panickingRefreshJob) Run(context.Context) error { panic("secret-panic-value") }

func TestHandleModelsRefreshPanicAbortsJob(t *testing.T) {
	job := &panickingRefreshJob{fakeModelsRefreshJob{aborted: make(chan error, 1)}}
	server := newCommandTestServer(t, &commandFake{refreshMdls: func(context.Context, string, bool) (ModelsRefreshResult, ModelsRefreshJob, error) {
		return ModelsRefreshResult{Provider: "zp", Probing: true}, job, nil
	}})
	if recorder := commandRequest(server, http.MethodPost, "/api/models/refresh", `{"provider":"zp"}`); recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	// Close waits for the task, so the abort has already been delivered.
	server.Close()
	select {
	case err := <-job.aborted:
		if !errors.Is(err, errTaskPanicked) {
			t.Fatalf("abort error = %v, want the fixed panic error", err)
		}
	default:
		t.Fatal("panicked job was not aborted before the task finished")
	}
}

// handlers_diag_test.go — transport contract for the diagnostics mutations
// (/api/replay, /api/routes/test, /api/models/catalog/refresh): decode
// discipline and error classification; the semantics live in internal/admin.

func TestReplayHandler(t *testing.T) {
	var gotID, gotProvider string
	commands := &commandFake{
		replay: func(_ context.Context, id, provider string) (ReplayResult, error) {
			gotID, gotProvider = id, provider
			return ReplayResult{Status: 200, Body: `{"ok":true}`, LatencyMs: 12}, nil
		},
	}
	s := newCommandTestServer(t, commands)

	rec := commandRequest(s, http.MethodPost, "/api/replay", `{"id":"r1","provider":"deepseek"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("replay = %d (%s)", rec.Code, rec.Body)
	}
	if gotID != "r1" || gotProvider != "deepseek" {
		t.Errorf("service got id=%q provider=%q", gotID, gotProvider)
	}
	body := commandJSON(t, rec)
	if body["status"] != float64(200) || body["body"] != `{"ok":true}` {
		t.Errorf("body = %v", body)
	}

	// Malformed body → 400, never reaches the service.
	gotID = ""
	if rec := commandRequest(s, http.MethodPost, "/api/replay", `{`); rec.Code != http.StatusBadRequest || gotID != "" {
		t.Errorf("malformed = %d (service called with %q)", rec.Code, gotID)
	}
	// Backend guard (shadow record, unknown provider…) carries the message.
	commands.replay = func(context.Context, string, string) (ReplayResult, error) {
		return ReplayResult{}, NewHTTPError(http.StatusBadRequest, "record r1 is a shadow evaluation record")
	}
	rec = commandRequest(s, http.MethodPost, "/api/replay", `{"id":"r1","provider":"p"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "shadow") {
		t.Errorf("guard = %d %s", rec.Code, rec.Body)
	}
}

func TestRouteTestHandler(t *testing.T) {
	var gotModel string
	commands := &commandFake{
		routeTest: func(_ context.Context, model string) (RouteTestResult, error) {
			gotModel = model
			return RouteTestResult{Model: model, Results: []RouteTestTarget{
				{Provider: "p1", Model: "m1", OK: true, HTTPStatus: 200, LatencyMs: 120},
				{Provider: "p2", Model: "m1", OK: false, HTTPStatus: 429, Reason: "rate limited", LatencyMs: 30},
			}}, nil
		},
	}
	s := newCommandTestServer(t, commands)

	rec := commandRequest(s, http.MethodPost, "/api/routes/test", `{"model":"glm-5.2"}`)
	if rec.Code != http.StatusOK || gotModel != "glm-5.2" {
		t.Fatalf("routes/test = %d (model %q)", rec.Code, gotModel)
	}
	body := commandJSON(t, rec)
	results := body["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["ok"] != true || results[1].(map[string]any)["reason"] != "rate limited" {
		t.Errorf("results = %v", body["results"])
	}

	// Unknown model → 404 with the route list.
	commands.routeTest = func(context.Context, string) (RouteTestResult, error) {
		return RouteTestResult{}, NewHTTPError(http.StatusNotFound, `no route for model "ghost"`)
	}
	rec = commandRequest(s, http.MethodPost, "/api/routes/test", `{"model":"ghost"}`)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "no route") {
		t.Errorf("unknown model = %d %s", rec.Code, rec.Body)
	}
}

func TestModelsCatalogRefreshHandler(t *testing.T) {
	called := false
	commands := &commandFake{
		catalogPull: func(context.Context) (ModelsCatalogPull, error) {
			called = true
			return ModelsCatalogPull{Status: "refreshed", Count: 12345, ETag: "abc"}, nil
		},
	}
	s := newCommandTestServer(t, commands)
	rec := commandRequest(s, http.MethodPost, "/api/models/catalog/refresh", "")
	if rec.Code != http.StatusOK || !called {
		t.Fatalf("catalog refresh = %d (called %v)", rec.Code, called)
	}
	body := commandJSON(t, rec)
	if body["status"] != "refreshed" || body["count"] != float64(12345) {
		t.Errorf("body = %v", body)
	}

	commands.catalogPull = func(context.Context) (ModelsCatalogPull, error) {
		return ModelsCatalogPull{}, errors.New("models.dev unreachable")
	}
	rec = commandRequest(s, http.MethodPost, "/api/models/catalog/refresh", "")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "unreachable") {
		t.Errorf("fetch failure = %d %s, want 502 with message", rec.Code, rec.Body)
	}
}

func TestTakeoverSurfaceHandler(t *testing.T) {
	reads := &readAPIStub{takeover: func() (TakeoverSurface, error) {
		return TakeoverSurface{
			Clients: []TakeoverClient{{
				Name: "claude", Protocol: "anthropic", Format: "json",
				File: "/home/u/.claude/settings.json", Installed: true, TakenOver: true, DriftOK: true, HasMCP: true,
			}},
			BackupDir: "/cfg/.model-proxy",
		}, nil
	}}
	s := newReadServer(t, reads)
	rec := commandRequest(s, http.MethodGet, "/api/takeover", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/takeover = %d (%s)", rec.Code, rec.Body)
	}
	body := commandJSON(t, rec)
	clients, ok := body["clients"].([]any)
	if !ok || len(clients) != 1 {
		t.Fatalf("clients = %v", body["clients"])
	}
	first := clients[0].(map[string]any)
	if first["name"] != "claude" || first["taken_over"] != true || first["drift_ok"] != true {
		t.Errorf("client row = %v", first)
	}
	if body["backup_dir"] == "" {
		t.Errorf("backup_dir missing: %v", body)
	}

	reads2 := &readAPIStub{takeover: func() (TakeoverSurface, error) {
		return TakeoverSurface{}, errors.New("config unavailable")
	}}
	s2 := newReadServer(t, reads2)
	rec2 := commandRequest(s2, http.MethodGet, "/api/takeover", "")
	if rec2.Code != http.StatusInternalServerError || !strings.Contains(rec2.Body.String(), "config unavailable") {
		t.Errorf("error = %d %s, want 500 with message", rec2.Code, rec2.Body)
	}
}

func TestTakeoverRunHandler(t *testing.T) {
	var gotReq TakeoverRunRequest
	commands := &commandFake{
		takeoverRun: func(req TakeoverRunRequest) (TakeoverRunResult, error) {
			gotReq = req
			return TakeoverRunResult{
				Status:   "ok",
				Applied:  []TakeoverApplied{{Name: "pi"}},
				Skipped:  []string{"kimi"},
				Warnings: []string{},
			}, nil
		},
	}
	s := newCommandTestServer(t, commands)

	rec := commandRequest(s, http.MethodPost, "/api/takeover", `{"client":"pi","scope":"model"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/takeover = %d (%s)", rec.Code, rec.Body)
	}
	if gotReq.Client != "pi" || gotReq.Scope != "model" {
		t.Errorf("service got %+v, want pi/model", gotReq)
	}
	body := commandJSON(t, rec)
	if body["status"] != "ok" {
		t.Errorf("status = %v", body["status"])
	}
	applied := body["applied"].([]any)
	if len(applied) != 1 || applied[0].(map[string]any)["name"] != "pi" {
		t.Errorf("applied = %v", body["applied"])
	}

	gotReq = TakeoverRunRequest{}
	rec = commandRequest(s, http.MethodPost, "/api/takeover", `{`)
	if rec.Code != http.StatusBadRequest || gotReq.Client != "" {
		t.Errorf("malformed = %d (service called with %q)", rec.Code, gotReq.Client)
	}

	commands.takeoverRun = func(TakeoverRunRequest) (TakeoverRunResult, error) {
		return TakeoverRunResult{}, errors.New(`unknown takeover client "nope"`)
	}
	rec = commandRequest(s, http.MethodPost, "/api/takeover", `{"client":"nope"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown takeover client") {
		t.Errorf("backend error = %d %s", rec.Code, rec.Body)
	}
}

func TestTakeoverRestoreHandler(t *testing.T) {
	var gotClient string
	var serviceCalls int
	commands := &commandFake{
		takeoverRest: func(client string) (TakeoverRestoreResult, error) {
			serviceCalls++
			gotClient = client
			return TakeoverRestoreResult{Status: "restored", Restored: []string{"pi"}, Skipped: []string{}}, nil
		},
	}
	s := newCommandTestServer(t, commands)
	rec := commandRequest(s, http.MethodPost, "/api/takeover/restore", `{}`)
	if rec.Code != http.StatusOK || gotClient != "" {
		t.Fatalf("restore = %d (client %q)", rec.Code, gotClient)
	}
	body := commandJSON(t, rec)
	if body["status"] != "restored" || body["restored"].([]any)[0] != "pi" {
		t.Errorf("body = %v", body)
	}

	calls := serviceCalls
	rec = commandRequest(s, http.MethodPost, "/api/takeover/restore", `{`)
	if rec.Code != http.StatusBadRequest || serviceCalls != calls {
		t.Errorf("malformed = %d (service calls %d→%d)", rec.Code, calls, serviceCalls)
	}
	commands.takeoverRest = func(string) (TakeoverRestoreResult, error) {
		return TakeoverRestoreResult{}, NewHTTPError(http.StatusBadRequest, "no backup for client \"pi\"")
	}
	rec = commandRequest(s, http.MethodPost, "/api/takeover/restore", `{"client":"pi"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "no backup for client") {
		t.Errorf("backend error = %d %s", rec.Code, rec.Body)
	}
}

func TestTakeoverPreviewHandler(t *testing.T) {
	reads := &readAPIStub{takeoverPreview: func(req TakeoverRunRequest, managedOnly bool) (TakeoverPreview, error) {
		if req.Client == "pi" {
			return TakeoverPreview{
				Client: req.Client,
				Writes: []TakeoverPreviewWrite{{
					Client: "pi", Format: "json", File: "~/.pi/agent/models.json",
					Exists: true, Content: "{}",
				}},
			}, nil
		}
		return TakeoverPreview{}, NewHTTPError(http.StatusBadRequest, "unknown takeover client "+req.Client)
	}}
	s := newReadServer(t, reads)

	rec := commandRequest(s, http.MethodPost, "/api/takeover/preview", `{"client":"pi","scope":"model"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview → %d: %s", rec.Code, rec.Body.String())
	}
	var body TakeoverPreview
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Client != "pi" || len(body.Writes) != 1 || body.Writes[0].Client != "pi" || !body.Writes[0].Exists {
		t.Errorf("preview body = %+v", body)
	}

	rec = commandRequest(s, http.MethodPost, "/api/takeover/preview", `{"client":"nope"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unknown client → %d, want 400", rec.Code)
	}
}

// r6LabelBody encodes the {label} request body (a label may carry line
// breaks, so the JSON is built, not spelled).
func r6LabelBody(t *testing.T, label string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"label": label})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// TestR6KeysSurfaceServiceRejection: when the service refuses a label, both
// endpoints answer 400 with exactly the service's error body.
func TestR6KeysSurfaceServiceRejection(t *testing.T) {
	const (
		controlChars = "label must not contain control characters"
		tooLong      = "label is longer than 64 characters"
	)
	cases := []struct {
		name      string
		path      string
		label     string
		wantLabel string
		wantErr   string
	}{
		{"create control characters", "/api/keys", "phone\nmp-key-0f0f", "phone\nmp-key-0f0f", controlChars},
		{"create too long", "/api/keys", " " + strings.Repeat("a", 65) + " ", strings.Repeat("a", 65), tooLong},
		{"relabel control characters", "/api/keys/one/label", "phone\r\nmp-key-0f0f", "phone\r\nmp-key-0f0f", controlChars},
		{"relabel too long", "/api/keys/one/label", " " + strings.Repeat("a", 65) + " ", " " + strings.Repeat("a", 65) + " ", tooLong},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotID, gotLabel string
			rejected := NewHTTPError(http.StatusBadRequest, tc.wantErr)
			server := newCommandTestServer(t, &commandFake{
				createKey: func(label string) (APIKeyCreated, error) {
					gotLabel = label
					return APIKeyCreated{}, rejected
				},
				setKeyLabel: func(id, label string) error {
					gotID, gotLabel = id, label
					return rejected
				},
			})
			requireCommandResponse(t, commandRequest(server, http.MethodPost, tc.path, r6LabelBody(t, tc.label)),
				http.StatusBadRequest, map[string]any{"error": tc.wantErr})
			// The transport is a thin decode/classify layer: the label reaches
			// the service as-is (create: trimmed), so the service owns the
			// validation and its message.
			if gotLabel != tc.wantLabel || (strings.HasPrefix(tc.path, "/api/keys/") && gotID != "one") {
				t.Errorf("service got id %q, label %q; want label %q", gotID, gotLabel, tc.wantLabel)
			}
		})
	}
}

// TestR6KeysMultilingualLabelPassesThrough: a label with spaces, Chinese and
// emoji crosses the transport untouched on both endpoints.
func TestR6KeysMultilingualLabelPassesThrough(t *testing.T) {
	// Fixed test data standing in for a minted key.
	const minted = "mp-key-0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f"
	var gotLabel string
	server := newCommandTestServer(t, &commandFake{
		createKey: func(label string) (APIKeyCreated, error) {
			gotLabel = label
			// The DTO the real service builds for a minted key.
			return APIKeyCreated{
				APIKey: APIKey{ID: "1a2b3c4d", Label: label, Prefix: "mp-key-0f0f…"},
				Token:  minted,
			}, nil
		},
		setKeyLabel: func(id, label string) error {
			gotLabel = label
			return nil
		},
	})

	requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/keys", r6LabelBody(t, "  手机 📱 平板  ")),
		http.StatusOK, map[string]any{
			"id": "1a2b3c4d", "label": "手机 📱 平板", "prefix": "mp-key-0f0f…",
			"requests_24h": float64(0), "token": minted,
		})
	if gotLabel != "手机 📱 平板" {
		t.Errorf("create reached the service with label %q, want the trimmed multilingual label", gotLabel)
	}
	requireCommandResponse(t, commandRequest(server, http.MethodPost, "/api/keys/one/label", r6LabelBody(t, "  中文 label 😀  ")),
		http.StatusOK, map[string]any{"id": "one", "status": "renamed"})
	if gotLabel != "  中文 label 😀  " {
		t.Errorf("relabel reached the service with label %q, want it verbatim", gotLabel)
	}
}
