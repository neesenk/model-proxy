package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	"model-proxy/internal/webauth"
)

func TestResetStatsPassThrough(t *testing.T) {
	wantErr := errors.New("reset failed")
	calls := 0
	service := NewAdminService(Ports{ResetStats: func() error { calls++; return nil }})
	if err := service.ResetStats(); err != nil || calls != 1 {
		t.Errorf("ResetStats = %v, calls = %d", err, calls)
	}
	service = NewAdminService(Ports{ResetStats: func() error { return wantErr }})
	if err := service.ResetStats(); !errors.Is(err, wantErr) {
		t.Errorf("ResetStats err = %v, want %v", err, wantErr)
	}
}

func TestRefreshQuota(t *testing.T) {
	// Disabled tracker: always true, no polling.
	service := NewAdminService(Ports{
		QuotaEnabled: func() bool { return false },
		QuotaPollOne: func(string) bool { t.Error("PollOne on disabled tracker"); return false },
		QuotaPollAll: func(time.Time) { t.Error("PollAll on disabled tracker") },
	})
	if !service.RefreshQuota("up") || !service.RefreshQuota("") {
		t.Error("disabled tracker must report true")
	}

	var polled string
	service = NewAdminService(Ports{
		QuotaEnabled: func() bool { return true },
		QuotaPollOne: func(name string) bool {
			polled = name
			return name == "up"
		},
		QuotaPollAll: func(time.Time) { polled = "all" },
	})
	if !service.RefreshQuota("up") || polled != "up" {
		t.Errorf("named refresh = %v", polled)
	}
	if service.RefreshQuota("missing") {
		t.Error("unknown provider must report false")
	}
	if !service.RefreshQuota("") || polled != "all" {
		t.Errorf("empty name must poll all, polled = %q", polled)
	}
}

func TestResetHealth(t *testing.T) {
	persisted := 0
	service := NewAdminService(Ports{
		ResetHealth: func(name string) ([]string, int) {
			if name != "up" {
				t.Errorf("ResetHealth name = %q", name)
			}
			return []string{"up"}, 2
		},
		QuotaEnabled: func() bool { return true },
		QuotaPersist: func() error { persisted++; return nil },
	})
	cleared, locks, err := service.ResetHealth("up")
	if err != nil || len(cleared) != 1 || cleared[0] != "up" || locks != 2 || persisted != 1 {
		t.Errorf("ResetHealth = %v %d %v, persisted = %d", cleared, locks, err, persisted)
	}

	// A persist failure propagates but keeps the cleared projection.
	wantErr := errors.New("persist failed")
	service = NewAdminService(Ports{
		ResetHealth:  func(string) ([]string, int) { return []string{"up"}, 1 },
		QuotaEnabled: func() bool { return true },
		QuotaPersist: func() error { return wantErr },
	})
	cleared, locks, err = service.ResetHealth("up")
	if !errors.Is(err, wantErr) || len(cleared) != 1 || locks != 1 {
		t.Errorf("ResetHealth persist failure = %v %d %v", cleared, locks, err)
	}

	// Disabled tracker: no persist.
	service = NewAdminService(Ports{
		ResetHealth:  func(string) ([]string, int) { return nil, 0 },
		QuotaEnabled: func() bool { return false },
		QuotaPersist: func() error { t.Error("Persist on disabled tracker"); return nil },
	})
	if _, _, err := service.ResetHealth(""); err != nil {
		t.Errorf("ResetHealth disabled tracker err = %v", err)
	}
}

func TestFreezeHealth(t *testing.T) {
	persisted := 0
	service := NewAdminService(Ports{
		FreezeHealth: func(name string, known []string) []string {
			if name != "up" {
				t.Errorf("FreezeHealth name = %q", name)
			}
			if known != nil {
				t.Errorf("FreezeHealth known = %v, want nil (composition root derives it)", known)
			}
			return []string{"up"}
		},
		QuotaEnabled: func() bool { return true },
		QuotaPersist: func() error { persisted++; return nil },
	})
	frozen, err := service.FreezeHealth("up")
	if err != nil || len(frozen) != 1 || frozen[0] != "up" || persisted != 1 {
		t.Errorf("FreezeHealth = %v %v, persisted = %d", frozen, err, persisted)
	}

	// A persist failure propagates but keeps the frozen projection.
	wantErr := errors.New("persist failed")
	service = NewAdminService(Ports{
		FreezeHealth: func(string, []string) []string { return []string{"up"} },
		QuotaEnabled: func() bool { return true },
		QuotaPersist: func() error { return wantErr },
	})
	frozen, err = service.FreezeHealth("up")
	if !errors.Is(err, wantErr) || len(frozen) != 1 {
		t.Errorf("FreezeHealth persist failure = %v %v", frozen, err)
	}

	// Disabled tracker: no persist.
	service = NewAdminService(Ports{
		FreezeHealth: func(string, []string) []string { return nil },
		QuotaEnabled: func() bool { return false },
		QuotaPersist: func() error { t.Error("Persist on disabled tracker"); return nil },
	})
	if _, err := service.FreezeHealth("up"); err != nil {
		t.Errorf("FreezeHealth disabled tracker err = %v", err)
	}
}

func TestSetAndClearPin(t *testing.T) {
	expires := time.Date(2026, 8, 1, 13, 0, 0, 0, time.UTC)
	service := NewAdminService(Ports{
		SetPin: func(route, provider string, ttl time.Duration) (time.Time, bool) {
			if provider != "up" || ttl != time.Minute {
				t.Errorf("SetPin args = %q %q %v", route, provider, ttl)
			}
			return expires, route == "m"
		},
		ClearPin: func(route string) bool { return route == "m" },
	})
	pin, ok := service.SetPin("m", "up", time.Minute)
	if !ok || pin.Route != "m" || pin.Provider != "up" || !pin.ExpiresAt.Equal(expires) {
		t.Errorf("SetPin = %+v %v", pin, ok)
	}
	if _, ok := service.SetPin("other", "up", time.Minute); ok {
		t.Error("unknown route must report false")
	}
	if !service.ClearPin("m") || service.ClearPin("other") {
		t.Error("ClearPin result mismatch")
	}
}

func TestValidateConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := configdomain.SaveProviderStore(configdomain.ProviderStorePathUnder(home), map[string]configdomain.Provider{
		"up": {Provider: "zhipu", OpenAIBaseURL: "https://x"},
	}); err != nil {
		t.Fatal(err)
	}
	service := NewAdminService(Ports{HomeDir: func() string { return home }})
	if issues := service.ValidateConfig([]byte("listen: 127.0.0.1:0\n")); len(issues) != 0 {
		t.Errorf("valid config issues = %v", issues)
	}
	issues := service.ValidateConfig([]byte("providers: ["))
	if len(issues) == 0 || issues[0].Message == "" {
		t.Errorf("invalid config issues = %v", issues)
	}
}

// TestValidateConfigEffectiveLint pins the Raw YAML editor's lint contract
// post-migration: a provider-less yaml lints CLEAN when the provider.json
// store holds the set (the "no providers configured" false alarm the Config
// page used to show), a providers: block in the DRAFT wins per-entry over
// the store (the merge an absorbing reload would apply), and a genuinely
// empty effective set still fails.
func TestValidateConfigEffectiveLint(t *testing.T) {
	home := t.TempDir()
	service := NewAdminService(Ports{HomeDir: func() string { return home }})
	if err := configdomain.SaveProviderStore(configdomain.ProviderStorePathUnder(home), map[string]configdomain.Provider{
		"zhipu": {Provider: "zhipu", OpenAIBaseURL: "https://open.bigmodel.cn/api/paas/v4", Models: []string{"glm-5.2"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Post-migration normal form: no providers: section in the yaml at all.
	if issues := service.ValidateConfig([]byte("listen: 127.0.0.1:8080\nlog_level: info\n")); len(issues) != 0 {
		t.Fatalf("provider-less yaml must lint clean against the store, got %v", issues)
	}

	// Route referencing an undefined provider must surface against the store.
	issues := service.ValidateConfig([]byte("listen: 127.0.0.1:8080\nroutes:\n  m: [{provider: broken, model: m}]\n"))
	if len(issues) == 0 || !strings.Contains(issues[0].Message, `provider "broken" not defined`) {
		t.Fatalf("bad route target must lint, got %v", issues)
	}

	// Empty store still fails fail-closed.
	empty := NewAdminService(Ports{HomeDir: func() string { return t.TempDir() }})
	if issues := empty.ValidateConfig([]byte("listen: 127.0.0.1:8080\n")); len(issues) == 0 || !strings.Contains(issues[0].Message, "no providers configured") {
		t.Fatalf("empty effective set must fail, got %v", issues)
	}
}

func configWithProviders(providers map[string]configdomain.Provider) func() *configdomain.Config {
	return func() *configdomain.Config { return &configdomain.Config{Providers: providers} }
}

func TestAddAccountUnknownProvider(t *testing.T) {
	service := NewAdminService(Ports{})
	_, err := service.AddAccount(context.Background(), "nope", AccountInput{APIKey: "k"})
	if httpErrorStatus(t, err) != http.StatusNotFound {
		t.Errorf("status = %d, want 404", httpErrorStatus(t, err))
	}
}

// TestRenameAccount covers the label-rename contract: metadata-only success
// (no reload follows), OAuth rejection, unknown provider, and fail-closed
// store errors mapped to 400.
func TestRenameAccount(t *testing.T) {
	t.Run("unknown provider", func(t *testing.T) {
		service := NewAdminService(Ports{})
		if _, err := service.RenameAccount("nope", "id", "l"); httpErrorStatus(t, err) != http.StatusNotFound {
			t.Errorf("status = %d, want 404", httpErrorStatus(t, err))
		}
	})
	t.Run("oauth pool account renames too", func(t *testing.T) {
		setTestHome(t)
		id := accounts.OAuthAccountID("someone@x.com")
		blob := []byte(`{"account_id":"someone@x.com","sso_session_cookie":"SSO_C=x"}`)
		if err := accounts.NewStore(accounts.HomeDir()).Save("aqp", "aqp", accounts.Pool{Accounts: []accounts.Account{{
			ID: id, Kind: accounts.AccountKindOAuth, Label: "someone@x.com", Email: "someone@x.com",
			OAuth: blob, AddedAt: "2026-07-15T00:00:00Z",
		}}}); err != nil {
			t.Fatal(err)
		}
		service := NewAdminService(Ports{
			Config: configWithProviders(map[string]configdomain.Provider{"aqp": {Provider: "aqp"}}),
		})
		if _, err := service.RenameAccount("aqp", id, "work horse"); err != nil {
			t.Fatal(err)
		}
		pool, err := accounts.NewStore(accounts.HomeDir()).Load("aqp", "aqp")
		if err != nil || len(pool.Accounts) != 1 {
			t.Fatalf("pool = %+v, %v", pool, err)
		}
		entry := pool.Accounts[0]
		if entry.Label != "work horse" || entry.ID != id || entry.Email != "someone@x.com" {
			t.Errorf("renamed oauth entry = %+v (id/email must be untouched)", entry)
		}
		var stored struct {
			AccountID        string `json:"account_id"`
			SSOSessionCookie string `json:"sso_session_cookie"`
		}
		if err := json.Unmarshal(entry.OAuth, &stored); err != nil ||
			stored.AccountID != "someone@x.com" || stored.SSOSessionCookie != "SSO_C=x" {
			t.Errorf("renamed oauth blob = %s (credential must be untouched)", entry.OAuth)
		}
	})
	t.Run("success persists label without reload", func(t *testing.T) {
		setTestHome(t)
		id := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
		if err := accounts.NewStore(accounts.HomeDir()).Save("zhipu", "zhipu", accounts.Pool{Accounts: []accounts.Account{
			{ID: id, Label: "old", APIKey: "k", AddedAt: "2026-07-15T00:00:00Z"},
		}}); err != nil {
			t.Fatal(err)
		}
		service := NewAdminService(Ports{
			Config: configWithProviders(map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}),
			Reload: func(string) error {
				t.Error("rename is metadata-only and must not reload")
				return nil
			},
		})
		result, err := service.RenameAccount("zhipu", id, "new name")
		if err != nil {
			t.Fatal(err)
		}
		if result.ID != id || result.Warning != "" {
			t.Errorf("result = %+v", result)
		}
		pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
		if err != nil || len(pool.Accounts) != 1 || pool.Accounts[0].Label != "new name" ||
			pool.Accounts[0].ID != id || pool.Accounts[0].APIKey != "k" {
			t.Errorf("persisted pool = %+v, %v (id and credential must be untouched)", pool, err)
		}
	})
	t.Run("store failure maps to 400", func(t *testing.T) {
		setTestHome(t)
		if err := accounts.NewStore(accounts.HomeDir()).Save("zhipu", "zhipu", accounts.Pool{Accounts: []accounts.Account{
			{ID: "real", Label: "l", APIKey: "k", AddedAt: "2026-07-15T00:00:00Z"},
		}}); err != nil {
			t.Fatal(err)
		}
		service := NewAdminService(Ports{
			Config: configWithProviders(map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}),
		})
		_, err := service.RenameAccount("zhipu", "ghost", "l")
		if httpErrorStatus(t, err) != http.StatusBadRequest || !strings.Contains(err.Error(), "unknown account") {
			t.Errorf("err = %v, want unknown-account 400", err)
		}
	})
}

func TestAddAccountOAuthProviderRejected(t *testing.T) {
	service := NewAdminService(Ports{
		Config: configWithProviders(map[string]configdomain.Provider{"aqp": {Provider: "aqp"}}),
	})
	_, err := service.AddAccount(context.Background(), "aqp", AccountInput{APIKey: "k"})
	if httpErrorStatus(t, err) != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "POST /api/login/aqp/start") {
		t.Errorf("err = %v", err)
	}
}

func TestAddAccountApikeySuccess(t *testing.T) {
	setTestHome(t)
	spy := &reloadSpy{}
	service := NewAdminService(Ports{
		Config:     configWithProviders(map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}),
		ConfigFile: func() string { return "config.yaml" },
		Reload:     spy.fn(),
	})
	result, err := service.AddAccount(context.Background(), "zhipu", AccountInput{
		APIKey: "test-key",
		Label:  "first",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ID == "" || result.Warning != "" {
		t.Errorf("result = %+v", result)
	}
	if len(spy.calls) != 1 || spy.calls[0] != "config.yaml" {
		t.Errorf("reload calls = %v", spy.calls)
	}
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil || len(pool.Accounts) != 1 || pool.Accounts[0].ID != result.ID ||
		pool.Accounts[0].Label != "first" {
		t.Errorf("persisted pool = %+v, %v", pool, err)
	}
}

func TestAddAccountValidationFailure(t *testing.T) {
	setTestHome(t)
	service := NewAdminService(Ports{
		Config: configWithProviders(map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}),
		Reload: func(string) error {
			t.Error("failed add must not reload")
			return nil
		},
	})
	_, err := service.AddAccount(context.Background(), "zhipu", AccountInput{})
	if httpErrorStatus(t, err) != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", httpErrorStatus(t, err))
	}
}

func TestAddAccountReloadWarningSurfaces(t *testing.T) {
	setTestHome(t)
	spy := &reloadSpy{err: errors.New("config rejected")}
	service := NewAdminService(Ports{
		Config:     configWithProviders(map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}),
		ConfigFile: func() string { return "config.yaml" },
		Reload:     spy.fn(),
	})
	result, err := service.AddAccount(context.Background(), "zhipu", AccountInput{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Warning != "config rejected" {
		t.Errorf("warning = %q, want the reload error message", result.Warning)
	}
}

func TestRemoveAccount(t *testing.T) {
	setTestHome(t)
	spy := &reloadSpy{}
	service := NewAdminService(Ports{
		Config: configWithProviders(map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu"},
			"aqp":   {Provider: "aqp"},
			"codex": {Provider: "codex"},
		}),
		ConfigFile: func() string { return "config.yaml" },
		Reload:     spy.fn(),
	})

	if _, err := service.RemoveAccount("nope", "x"); httpErrorStatus(t, err) != http.StatusNotFound {
		t.Errorf("unknown provider status = %d", httpErrorStatus(t, err))
	}

	apiKeyID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	if err := accounts.NewStore(accounts.HomeDir()).Save("zhipu", "zhipu", accounts.Pool{Accounts: []accounts.Account{
		{ID: apiKeyID, APIKey: "k"},
	}}); err != nil {
		t.Fatal(err)
	}
	result, err := service.RemoveAccount("zhipu", apiKeyID)
	if err != nil || result.Warning != "" {
		t.Fatalf("RemoveAccount = %+v, %v", result, err)
	}
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if len(pool.Accounts) != 0 {
		t.Errorf("pool after remove = %+v", pool)
	}

	// aqp removal clears its pooled OAuth entry.
	aqpID := accounts.OAuthAccountID("aqp-id")
	if err := accounts.NewStore(accounts.HomeDir()).Save("aqp", "aqp", accounts.Pool{Version: 1, Accounts: []accounts.Account{
		{ID: aqpID, Kind: accounts.AccountKindOAuth, Label: "u@x.com", Email: "u@x.com", OAuth: []byte(`{"account_id":"aqp-id"}`), AddedAt: "2026-07-15T00:00:00Z"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RemoveAccount("aqp", aqpID); err != nil {
		t.Fatalf("RemoveAccount aqp: %v", err)
	}
	aqpPool, err := accounts.NewStore(accounts.HomeDir()).Load("aqp", "aqp")
	if err != nil || len(aqpPool.Accounts) != 0 {
		t.Errorf("aqp pool after remove = %+v, %v", aqpPool, err)
	}

	// codex removal clears its pooled OAuth entry too.
	codexID := accounts.OAuthAccountID("codex-id")
	if err := accounts.NewStore(accounts.HomeDir()).Save("codex", "codex", accounts.Pool{Version: 1, Accounts: []accounts.Account{
		{ID: codexID, Kind: accounts.AccountKindOAuth, Label: "codex-id", OAuth: []byte(`{"tokens":{"account_id":"codex-id"}}`), AddedAt: "2026-07-15T00:00:00Z"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RemoveAccount("codex", codexID); err != nil {
		t.Fatalf("RemoveAccount codex: %v", err)
	}
	codexPool, err := accounts.NewStore(accounts.HomeDir()).Load("codex", "codex")
	if err != nil || len(codexPool.Accounts) != 0 {
		t.Errorf("codex pool after remove = %+v, %v", codexPool, err)
	}

	if len(spy.calls) != 3 {
		t.Errorf("reload calls = %v, want one per successful removal", spy.calls)
	}
}

type fakeProbeImpl struct{}

func (fakeProbeImpl) AuthHeaders(*http.Request) error { return nil }
func (fakeProbeImpl) Refresh() error                  { return nil }
func (fakeProbeImpl) RewriteRequest(targetURL string, body []byte, _ string) (string, []byte) {
	return targetURL, body
}
func (fakeProbeImpl) FetchModels(context.Context) ([]string, error)      { return nil, nil }
func (fakeProbeImpl) Quota() (*provider.QuotaSnapshot, error)            { return nil, nil }
func (fakeProbeImpl) ExtraHeaders(*http.Request, []byte, string, string) {}
func (fakeProbeImpl) FilterModelIDs(ids []string) ([]string, []string) {
	return ids, nil
}
func (fakeProbeImpl) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{Path: "/chat/completions", Body: []byte(`{"model":"` + modelID + `"}`)}
}

func probePorts(cfg *configdomain.Config, providers map[string]provider.Provider) Ports {
	return Ports{ProbeRuntime: func() (*configdomain.Config, map[string]provider.Provider) {
		return cfg, providers
	}}
}

func TestProbeAccountErrorClassification(t *testing.T) {
	setTestHome(t)

	// Nil config: unknown provider.
	service := NewAdminService(probePorts(nil, nil))
	if _, err := service.ProbeAccount(context.Background(), "up", "id"); httpErrorStatus(t, err) != http.StatusNotFound {
		t.Errorf("nil cfg status = %d", httpErrorStatus(t, err))
	}

	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"up":      {Provider: "zhipu", Models: []string{"m"}},
		"nomodel": {Provider: "zhipu"},
	}}
	accountID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	for _, name := range []string{"up", "nomodel"} {
		if err := accounts.NewStore(accounts.HomeDir()).Save(name, "zhipu", accounts.Pool{Accounts: []accounts.Account{
			{ID: accountID, APIKey: "k"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	service = NewAdminService(probePorts(cfg, map[string]provider.Provider{}))

	if _, err := service.ProbeAccount(context.Background(), "missing", accountID); httpErrorStatus(t, err) != http.StatusNotFound {
		t.Errorf("unknown provider status = %d", httpErrorStatus(t, err))
	}
	if _, err := service.ProbeAccount(context.Background(), "up", "unknown-id"); httpErrorStatus(t, err) != http.StatusNotFound {
		t.Errorf("unknown account status = %d", httpErrorStatus(t, err))
	}
	_, err := service.ProbeAccount(context.Background(), "nomodel", accountID)
	if httpErrorStatus(t, err) != http.StatusBadRequest {
		t.Errorf("missing model status = %d, want 400", httpErrorStatus(t, err))
	}
	if _, err := service.ProbeAccount(context.Background(), "up", accountID); httpErrorStatus(t, err) != http.StatusNotFound ||
		!strings.Contains(err.Error(), "not available") {
		t.Errorf("unavailable impl err = %v", err)
	}
}

func TestProbeAccountPoolVirtualKey(t *testing.T) {
	setTestHome(t)
	accountA := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "ka"})
	if err := accounts.NewStore(accounts.HomeDir()).Save("up", "zhipu", accounts.Pool{Accounts: []accounts.Account{
		{ID: accountA, APIKey: "ka"},
		{ID: accounts.AccountID("zhipu", accounts.Credentials{APIKey: "kb"}), APIKey: "kb"},
	}}); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"up": {Provider: "zhipu", Models: []string{"m"}},
	}}
	service := NewAdminService(probePorts(cfg, map[string]provider.Provider{}))
	_, err := service.ProbeAccount(context.Background(), "up", accountA)
	if httpErrorStatus(t, err) != http.StatusNotFound ||
		!strings.Contains(err.Error(), "up#"+accountA+" not available") {
		t.Errorf("multi-account probe must resolve the virtual key: %v", err)
	}
}

func TestProbeAccountOAuthIDMismatch(t *testing.T) {
	setTestHome(t)
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"aqp": {Provider: "aqp"},
	}}
	service := NewAdminService(probePorts(cfg, nil))
	if _, err := service.ProbeAccount(context.Background(), "aqp", "nope"); httpErrorStatus(t, err) != http.StatusNotFound {
		t.Errorf("aqp mismatch status = %d", httpErrorStatus(t, err))
	}
	aqpID := accounts.OAuthAccountID("aqp-id")
	if err := accounts.NewStore(accounts.HomeDir()).Save("aqp", "aqp", accounts.Pool{Version: 1, Accounts: []accounts.Account{
		{ID: aqpID, Kind: accounts.AccountKindOAuth, Label: "aqp-id", OAuth: []byte(`{"account_id":"aqp-id"}`), AddedAt: "2026-07-15T00:00:00Z"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ProbeAccount(context.Background(), "aqp", "other"); httpErrorStatus(t, err) != http.StatusNotFound {
		t.Errorf("aqp stored-id mismatch status = %d", httpErrorStatus(t, err))
	}
}

func TestProbeAccountSuccess(t *testing.T) {
	setTestHome(t)
	accountID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	if err := accounts.NewStore(accounts.HomeDir()).Save("up", "zhipu", accounts.Pool{Accounts: []accounts.Account{
		{ID: accountID, APIKey: "k"},
	}}); err != nil {
		t.Fatal(err)
	}
	var gotModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("probe path = %q", r.URL.Path)
		}
		gotModel = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"up": {Provider: "zhipu", OpenAIBaseURL: upstream.URL, Models: []string{"configured-model"}},
	}}
	// A plural pool keys by virtual id regardless of pool size.
	service := NewAdminService(probePorts(cfg, map[string]provider.Provider{"up#" + accountID: fakeProbeImpl{}}))
	result, err := service.ProbeAccount(context.Background(), "up", accountID)
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.HTTPStatus != http.StatusOK || result.Provider != "up" ||
		result.AccountID != accountID || result.Model != "configured-model" || result.Latency < 0 {
		t.Errorf("probe result = %+v", result)
	}
	if gotModel != "application/json" {
		t.Errorf("upstream content-type = %q", gotModel)
	}
}

func TestReloadAfterMutationWarningShapes(t *testing.T) {
	service := NewAdminService(Ports{
		ConfigFile: func() string { return "config.yaml" },
		Reload:     func(string) error { return nil },
	})
	if warning := service.reloadAfterMutation(); warning != "" {
		t.Errorf("successful reload warning = %q", warning)
	}

	service = NewAdminService(Ports{
		ConfigFile: func() string { return "config.yaml" },
		Reload: func(string) error {
			return &ReloadAppliedWarning{Err: errors.New("quota persist failed")}
		},
	})
	if warning := service.reloadAfterMutation(); warning != "reload applied with warning: quota persist failed" {
		t.Errorf("applied warning = %q", warning)
	}

	service = NewAdminService(Ports{
		ConfigFile: func() string { return "config.yaml" },
		Reload:     func(string) error { return errors.New("config rejected") },
	})
	if warning := service.reloadAfterMutation(); warning != "config rejected" {
		t.Errorf("plain failure warning = %q", warning)
	}
}

func TestReloadAppliedWarningErrorShape(t *testing.T) {
	err := &ReloadAppliedWarning{Err: errors.New("inner")}
	if err.Error() != "reload applied with warning: inner" {
		t.Errorf("message = %q", err.Error())
	}
	if !errors.Is(err, err.Err) {
		t.Error("Unwrap must expose the inner error")
	}
}

// TestSetModelDisabledValidation pins the fail-closed gate: the provider must
// exist in the current config and the model must belong to its served set
// (models: list ∪ explicit route targets — the probe matrix's own universe);
// only then does the port fire with the exact triple.
func TestSetModelDisabledValidation(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zhipu": {Models: []string{"glm-4.6", "glm-4.7"}},
			"kimi":  {},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"routed": {{Provider: "kimi", Model: "k3"}},
		},
	}
	var gotProvider, gotModel string
	var gotDisabled bool
	service := NewAdminService(Ports{
		Config: func() *configdomain.Config { return cfg },
		SetModelDisabled: func(provider, model string, disabled bool) error {
			gotProvider, gotModel, gotDisabled = provider, model, disabled
			return nil
		},
	})

	for _, tc := range []struct {
		provider, model string
		disabled        bool
		wantErr         string
	}{
		{"", "glm-4.6", true, "provider and model are required"},
		{"zhipu", "", true, "provider and model are required"},
		{"missing", "glm-4.6", true, `unknown provider "missing"`},
		{"zhipu", "nope", true, `provider "zhipu" does not serve model "nope"`},
		{"kimi", "nope", false, `provider "kimi" does not serve model "nope"`},
	} {
		err := service.SetModelDisabled(tc.provider, tc.model, tc.disabled)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("SetModelDisabled(%q,%q,%v) err = %v, want %q", tc.provider, tc.model, tc.disabled, err, tc.wantErr)
		}
	}
	if gotProvider != "" {
		t.Fatalf("port fired for an invalid pair (%s/%s)", gotProvider, gotModel)
	}

	// models: member and explicit route target both pass; nil port is refused.
	if err := service.SetModelDisabled("zhipu", "glm-4.7", true); err != nil {
		t.Fatalf("models: member rejected: %v", err)
	}
	if err := service.SetModelDisabled("kimi", "k3", false); err != nil {
		t.Fatalf("route target rejected: %v", err)
	}
	if gotProvider != "kimi" || gotModel != "k3" || gotDisabled {
		t.Fatalf("port saw provider=%q model=%q disabled=%v, want kimi/k3/false", gotProvider, gotModel, gotDisabled)
	}
	if err := (NewAdminService(Ports{Config: func() *configdomain.Config { return cfg }})).SetModelDisabled("zhipu", "glm-4.6", true); err == nil {
		t.Fatal("nil SetModelDisabled port must be refused, not panic")
	}
}

// TestSetModelDisabledPersistError pins the transport classification of the
// "memory applied, persist failed" path: unlike the validation rejections
// (plain errors → 400), the persist failure is an HTTPError with 500
// and the stable "toggle applied in memory but persisting it failed: "
// prefix — the web transport and the Web UI's switch handling both branch
// on that pair.
func TestSetModelDisabledPersistError(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zhipu": {Models: []string{"glm-4.7"}},
		},
	}
	service := NewAdminService(Ports{
		Config: func() *configdomain.Config { return cfg },
		SetModelDisabled: func(provider, model string, disabled bool) error {
			return errors.New("write state")
		},
	})
	err := service.SetModelDisabled("zhipu", "glm-4.7", true)
	if err == nil {
		t.Fatal("persist error must surface, not be swallowed")
	}
	var classified *HTTPError
	if !errors.As(err, &classified) || classified.Status != http.StatusInternalServerError {
		t.Fatalf("persist error must classify as HTTPError 500, got %T %v", err, err)
	}
	if want := "toggle applied in memory but persisting it failed: write state"; err.Error() != want {
		t.Fatalf("error=%q want %q", err.Error(), want)
	}
}

type reproDecisionsWebProv struct{ refreshFakeProv }

func (*reproDecisionsWebProv) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{Method: http.MethodPost, Path: "/systemone", Body: []byte(`{"model":"` + modelID + `"}`)}
}

// F23 [P1]: Web async models refresh unconditionally calls 3-leg chat matrix
// probe.ProbeModelsWithCallback even for decisions-protocol providers
// (typesafe), where all 3 chat legs are unprobed -> fold.Keep()==false ->
// marks all models dropped and fails refresh.
func TestRepro_AsyncModelsRefreshFailsAllOnDecisionsProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:8080",
		Providers: map[string]configdomain.Provider{
			"typesafe": {
				Provider:         "typesafe",
				DecisionsBaseURL: srv.URL,
				Models:           []string{"jev-1"},
			},
		},
	}
	cfgFile := writeRefreshConfig(t, srv.URL, "jev-1")
	impl := &reproDecisionsWebProv{refreshFakeProv: refreshFakeProv{fetched: []string{"jev-1", "jev-2"}}}
	h := newRefreshHarness(t, cfg, cfgFile, impl)

	res, job, err := h.service.PrepareModelsRefresh(context.Background(), "typesafe", false)
	if err != nil {
		t.Fatalf("PrepareModelsRefresh: %v", err)
	}
	if !res.Probing || job == nil {
		t.Fatalf("expected async probing job to start")
	}
	runErr := job.Run(context.Background())
	st := h.service.modelsRefreshStatuses()["typesafe"]
	if runErr != nil || st.State == "error" || (st.Result != nil && len(st.Result.ProbeDropped) > 0) {
		t.Fatalf("BUG REPRODUCED: Web async refresh failed on decisions provider: runErr=%v state=%q err=%q result=%+v",
			runErr, st.State, st.Error, st.Result)
	}
}

// F24 [P1]: modelsRefreshJob.applyOutcomes overwrites j.folds[id] wholesale on
// retry rounds instead of merging legs. A new model proven callable in round 1
// (chat=Yes, anthropic=503 transient) that hits transient 429 on chat in round 2
// is rolled back and DELETED from provider.json!
func TestRepro_AsyncModelsRefreshRetryOverwritesPriorCallableFold(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rNum := round.Load()
		if r.URL.Path == "/chat/completions" {
			if rNum == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
				return
			}
			// Round 2: transient 429 on chat leg.
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		// Anthropic leg returns transient 503 in both rounds -> ProbePending()==true.
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"busy"}}`)
	}))
	defer srv.Close()

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:8080",
		Providers: map[string]configdomain.Provider{
			"p1": {
				Provider:         "static",
				OpenAIBaseURL:    srv.URL,
				AnthropicBaseURL: srv.URL,
				Models:           []string{"old-m"},
			},
		},
	}
	cfgFile := writeRefreshConfig(t, srv.URL, "old-m")
	impl := &refreshFakeProv{fetched: []string{"old-m", "new-m"}}
	h := newRefreshHarness(t, cfg, cfgFile, impl)

	_, rawJob, err := h.service.PrepareModelsRefresh(context.Background(), "p1", false)
	if err != nil {
		t.Fatalf("PrepareModelsRefresh: %v", err)
	}
	job := rawJob.(*modelsRefreshJob)

	// Round 1: new-m has chat=Yes, anthropic=503(Unknown) -> committed to provider.json!
	round.Store(1)
	if err := job.probeRound(context.Background(), []string{"new-m"}); err != nil {
		t.Fatalf("round 1 probeRound: %v", err)
	}
	storePath := filepath.Join(h.service.ports.HomeDir(), ".model-proxy", "provider.json")
	afterR1, err := configdomain.LoadProviderStore(storePath)
	if err != nil {
		t.Fatalf("LoadProviderStore after R1: %v", err)
	}
	hasNewR1 := false
	for _, m := range afterR1["p1"].Models {
		if m == "new-m" {
			hasNewR1 = true
		}
	}
	if !hasNewR1 {
		t.Fatalf("expected round 1 to commit callable new-m, got models=%v", afterR1["p1"].Models)
	}

	// Round 2: retry pending legs; chat hits transient 429, anthropic hits 503.
	round.Store(2)
	if err := job.probeRound(context.Background(), []string{"new-m"}); err != nil {
		t.Fatalf("round 2 probeRound: %v", err)
	}
	afterR2, err := configdomain.LoadProviderStore(storePath)
	if err != nil {
		t.Fatalf("LoadProviderStore after R2: %v", err)
	}
	hasNewR2 := false
	for _, m := range afterR2["p1"].Models {
		if m == "new-m" {
			hasNewR2 = true
		}
	}
	if !hasNewR2 {
		t.Fatalf("BUG REPRODUCED: retry round overwrote round 1's proven chat=Yes fold and REMOVED 'new-m' from provider.json (R1=%v -> R2=%v)",
			afterR1["p1"].Models, afterR2["p1"].Models)
	}
}

// F26 [P1]: POST /api/config/edit kind=provider silently clears models/alias/
// catalog_alias when given invalid JSON types (e.g. string instead of []string,
// or non-string element) instead of returning 400.
func TestRepro_EditProviderInvalidModelsTypeSilentlyClears(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("listen: 127.0.0.1:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedProviders(t, home, map[string]configdomain.Provider{
		"p1": {
			Provider:      "static",
			OpenAIBaseURL: "https://example.com/v1",
			Models:        []string{"m1", "m2"},
			Alias:         map[string]string{"m1": "fast"},
		},
	})
	svc := NewAdminService(Ports{
		ConfigFile: func() string { return cfgPath },
		HomeDir:    func() string { return home },
		Reload:     func(string) error { return nil },
	})

	err := svc.editProvider("p1", map[string]any{
		"models": "not-an-array",
		"alias":  map[string]any{"m1": 123},
	})
	if err == nil {
		loaded, _ := configdomain.LoadProviderStore(filepath.Join(home, ".model-proxy", "provider.json"))
		t.Fatalf("BUG REPRODUCED: editProvider accepted invalid types for models/alias with err=nil and silently wiped them (models=%v, alias=%v)",
			loaded["p1"].Models, loaded["p1"].Alias)
	}
}

// F27 [P1]: TestRoute (diag.go:142) and accountProbe (commands.go:431) build a
// bare &http.Client{} with nil Transport, completely ignoring provider.proxy_url.
func TestRepro_TestRouteIgnoresProviderProxyURL(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"via-proxy","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer proxySrv.Close()

	var directHits atomic.Int32
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"direct","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer directSrv.Close()

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:8080",
		Providers: map[string]configdomain.Provider{
			"p1": {
				Provider:      "static",
				OpenAIBaseURL: directSrv.URL,
				ProxyURL:      proxySrv.URL,
				Models:        []string{"m1"},
			},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m1": {{Provider: "p1", Model: "m1"}},
		},
	}
	impl := &refreshFakeProv{}
	svc := NewAdminService(Ports{
		ProbeRuntime: func() (*configdomain.Config, map[string]provider.Provider) {
			return cfg, map[string]provider.Provider{"p1": impl}
		},
	})

	_, err := svc.TestRoute(context.Background(), "m1")
	if err != nil {
		t.Fatalf("TestRoute: %v", err)
	}
	if proxyHits.Load() == 0 && directHits.Load() > 0 {
		t.Fatalf("BUG REPRODUCED: TestRoute bypassed provider proxy_url=%s (proxyHits=%d, directHits=%d)",
			proxySrv.URL, proxyHits.Load(), directHits.Load())
	}
}

// F28 [P1]: TestRoute calls ProbeRuntime() once, discards providers, then calls
// RouteProbeImpl(target) inside the network loop — violating Redline 1 (single
// RuntimeSnapshot per request) and mixing old-generation config with new-gen impl.
func TestRepro_TestRouteReReadsProviderAfterSnapshot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:8080",
		Providers: map[string]configdomain.Provider{
			"p1": {Provider: "static", OpenAIBaseURL: srv.URL, Models: []string{"m1"}},
			"p2": {Provider: "static", OpenAIBaseURL: srv.URL, Models: []string{"m2"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m": {
				{Provider: "p1", Model: "m1", Priority: 1},
				{Provider: "p2", Model: "m2", Priority: 2},
			},
		},
	}

	var gen1ImplCalls, gen2ImplCalls atomic.Int32
	gen1Impl := &countingAuthProv{onAuth: func() { gen1ImplCalls.Add(1) }}
	gen2Impl := &countingAuthProv{onAuth: func() { gen2ImplCalls.Add(1) }}

	var liveImpl atomic.Pointer[countingAuthProv]
	liveImpl.Store(gen1Impl)

	svc := NewAdminService(Ports{
		ProbeRuntime: func() (*configdomain.Config, map[string]provider.Provider) {
			snap := map[string]provider.Provider{"p1": gen1Impl, "p2": gen1Impl}
			liveImpl.Store(gen2Impl)
			return cfg, snap
		},
	})

	if _, err := svc.TestRoute(context.Background(), "m"); err != nil {
		t.Fatalf("TestRoute: %v", err)
	}
	if gen2ImplCalls.Load() > 0 {
		t.Fatalf("BUG REPRODUCED: TestRoute re-read post-reload gen2 impl (%d calls) instead of using the single captured snapshot (gen1=%d)",
			gen2ImplCalls.Load(), gen1ImplCalls.Load())
	}
}

type countingAuthProv struct {
	refreshFakeProv
	onAuth func()
}

func (c *countingAuthProv) AuthHeaders(req *http.Request) error {
	c.onAuth()
	req.Header.Set("Authorization", "Bearer k")
	return nil
}

// F30 [P1]: /api/keys mutations perform unlocked read-modify-write on
// api_keys_file using a fixed path+".tmp", losing concurrent keys or failing
// with rename ENOENT.
func TestRepro_ConcurrentCreateAPIKeyLosesKeysAndReadErrorWipesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api_keys")
	svc := keysService(t, path)

	const workers = 12
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.CreateAPIKey("concurrent"); err != nil {
				errCount.Add(1)
			}
		}()
	}
	wg.Wait()

	entries := webauth.ReadKeyEntries(path)
	if errCount.Load() > 0 || len(entries) != workers {
		t.Fatalf("BUG REPRODUCED: %d concurrent CreateAPIKey calls had %d errors and persisted only %d/%d keys (unlocked RMW + shared .tmp race)",
			workers, errCount.Load(), len(entries), workers)
	}
}
