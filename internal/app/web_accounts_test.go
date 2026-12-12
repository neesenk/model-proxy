package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/zalando/go-keyring"
	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/login"
	"model-proxy/internal/provider"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- web_accounts_test.go ----

func TestAccountsListMasked(t *testing.T) {
	setPoolHome(t, t.TempDir())
	if err := accounts.NewStore(accounts.HomeDir()).Save("zhipu", "zhipu", accounts.Pool{
		Version: 1,
		Accounts: []accounts.Account{{
			// ID is derived from the credential (AccountID), like login does.
			ID:        accounts.AccountID("zhipu", accounts.Credentials{APIKey: "sk-secret-key-1234567890"}),
			Label:     "work",
			APIKey:    "sk-secret-key-1234567890",
			AccessKey: "AK-LEAK-12345",
			SecretKey: "SK-LEAK-67890",
			AddedAt:   "2026-01-01T00:00:00Z",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	w, _ := newTestWeb(t)
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("GET", "/api/accounts", nil))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	var decoded any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode accounts response: %v: %s", err, body)
	}
	assertJSONKeysAbsent(t, decoded, map[string]bool{
		"api_key":            true,
		"access_key":         true,
		"secret_key":         true,
		"sso_session_cookie": true,
	})
	// No raw secret may appear anywhere in the response.
	for _, secret := range []string{"sk-secret-key-1234567890", "AK-LEAK-12345", "SK-LEAK-67890"} {
		if strings.Contains(body, secret) {
			t.Errorf("raw secret leaked (%s):\n%s", secret, body)
		}
	}
	// The real account id MUST be present (unmasked) — the UI sends it back on
	// remove, so masking it would break deletion.
	if want := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "sk-secret-key-1234567890"}); !strings.Contains(body, `"id":"`+want+`"`) {
		t.Errorf("real id (for removal) missing:\n%s", body)
	}
	if !strings.Contains(body, `"label":"work"`) {
		t.Errorf("label missing:\n%s", body)
	}
}

// TestAccountsListCodex is the regression test for the bug where the account
// tab showed codex as "No account configured" despite being logged in.
// handleAccountsList used LoadAqpAccount (the wrong on-disk shape) for codex,
// so every field mapped to empty and the AccountID guard dropped the entry.
// Now codex uses LoadCodexAccount (CodexAuthFile shape) and surfaces account_id
// + email parsed from the id_token. Asserts the real account_id + email are
// present AND no token (access/refresh/id) leaks.
func TestAccountsListCodex(t *testing.T) {
	setPoolHome(t, t.TempDir())
	// Build a pooled codex account: a stored account_id, an id_token JWT carrying
	// email + chatgpt_account_id, and secret access/refresh tokens that must
	// never appear in the response.
	idPayload := base64.RawURLEncoding.EncodeToString([]byte(
		`{"email":"coder@openai.com","https://api.openai.com/auth":{"chatgpt_account_id":"acct-codex-42"}}`))
	af := provider.CodexAuthFile{AuthMode: "chatgpt"}
	af.Tokens.AccessToken = "atk-TOPSECRET-codex"
	af.Tokens.RefreshToken = "rtk-TOPSECRET-codex"
	af.Tokens.IDToken = "head." + idPayload + ".sig"
	af.Tokens.AccountID = "acct-codex-42"
	ab, _ := json.Marshal(af)
	codexID := writeOAuthPoolFile(t, "codex", "codex", "acct-codex-42", "coder@openai.com", string(ab))

	w, p := newTestWeb(t)
	p.mu.Lock()
	p.cfg.Providers["codex"] = configdomain.Provider{Provider: "codex", OpenAIBaseURL: "https://x"}
	p.mu.Unlock()

	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("GET", "/api/accounts", nil))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	var decoded any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode codex accounts response: %v: %s", err, body)
	}
	assertJSONKeysAbsent(t, decoded, map[string]bool{
		"access_token":  true,
		"refresh_token": true,
		"id_token":      true,
	})
	// The account_id (used by the UI for removal) + email label must appear.
	if !strings.Contains(body, `"id":"`+codexID+`"`) {
		t.Errorf("account_id missing:\n%s", body)
	}
	if !strings.Contains(body, `"email":"coder@openai.com"`) {
		t.Errorf("email (label) missing:\n%s", body)
	}
	// No token may leak - the acct struct has no field for any of them.
	for _, secret := range []string{"atk-TOPSECRET-codex", "rtk-TOPSECRET-codex", idPayload} {
		if strings.Contains(body, secret) {
			t.Errorf("token leaked (%s):\n%s", secret, body)
		}
	}
	// The codex provider card must carry one account (not the empty state).
	var resp struct {
		Providers []struct {
			Name     string `json:"name"`
			Accounts []struct {
				ID string `json:"id"`
			} `json:"accounts"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse: %v: %s", err, body)
	}
	var n int
	for _, pr := range resp.Providers {
		if pr.Name == "codex" {
			n = len(pr.Accounts)
		}
	}
	if n != 1 {
		t.Errorf("codex accounts=%d want 1 (was 0 before the fix)", n)
	}
}

func assertJSONKeysAbsent(t *testing.T, value any, forbidden map[string]bool) {
	t.Helper()
	var visit func(any)
	visit = func(current any) {
		switch current := current.(type) {
		case map[string]any:
			for key, child := range current {
				if forbidden[key] {
					t.Errorf("forbidden credential field %q present in accounts response", key)
				}
				visit(child)
			}
		case []any:
			for _, child := range current {
				visit(child)
			}
		}
	}
	visit(value)
}

// TestRemoveAccountClearsCredentialAlertBanner is the regression test for a
// removed account staying in /api/status credential_alerts forever: quota sync
// failures live in QuotaTracker.syncErrs, and DELETE /api/accounts/<p>/<id>
// hot-reloads the Proxy. Reload must prune syncErrs to the new live provider
// set (keeping surviving accounts' alerts intact while dropping the deleted
// account's alert immediately).
func TestRemoveAccountClearsCredentialAlertBanner(t *testing.T) {
	setPoolHome(t, t.TempDir())
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
	}))
	defer up.Close()

	idRemove := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "sk-remove-me-123456"})
	idKeep := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "sk-keep-me-654321"})
	if err := accounts.NewStore(accounts.HomeDir()).Save("zhipu", "zhipu", accounts.Pool{
		Version: 1,
		Accounts: []accounts.Account{
			{ID: idRemove, Label: "dead", APIKey: "sk-remove-me-123456"},
			{ID: idKeep, Label: "also-dead", APIKey: "sk-keep-me-654321"},
		},
	}); err != nil {
		t.Fatalf("seed pool: %v", err)
	}

	cfgPath := writeConfigFile(t, fmt.Sprintf(
		"listen: 127.0.0.1:0\nproviders:\n  zhipu: {provider_id: zhipu, openai_base_url: %q, usage_url: %q}\n",
		up.URL, up.URL,
	))
	seedProvidersFromYAML(t, cfgPath)
	p := newTestProxy(t, mustLoadConfigFile(t, cfgPath))
	p.quota.Stop()
	p.quota.SetRetryBackoff(0)
	w := NewWebServer(p, cfgPath)

	keyRemove := "zhipu#" + idRemove
	keyKeep := "zhipu#" + idKeep
	p.quota.PollOne(keyRemove)
	p.quota.PollOne(keyKeep)

	readAlerts := func() map[string]string {
		t.Helper()
		rec := httptest.NewRecorder()
		serveWeb(w, rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/status status=%d body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			CredentialAlerts []struct {
				Key   string `json:"key"`
				Class string `json:"class"`
			} `json:"credential_alerts"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode /api/status: %v", err)
		}
		got := make(map[string]string, len(body.CredentialAlerts))
		for _, a := range body.CredentialAlerts {
			got[a.Key] = a.Class
		}
		return got
	}

	before := readAlerts()
	if before[keyRemove] != "auth" || before[keyKeep] != "auth" {
		t.Fatalf("before remove credential_alerts = %+v, want both %q and %q as auth", before, keyRemove, keyKeep)
	}

	recDel := httptest.NewRecorder()
	serveWeb(w, recDel, httptest.NewRequest(http.MethodDelete, "/api/accounts/zhipu/"+idRemove, nil))
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE account status=%d body=%s", recDel.Code, recDel.Body.String())
	}

	after := readAlerts()
	if _, leaked := after[keyRemove]; leaked {
		t.Fatalf("removed account %q still present in credential_alerts after delete: %+v", keyRemove, after)
	}
	if after[keyKeep] != "auth" {
		t.Fatalf("surviving account %q lost its credential alert across reload: %+v", keyKeep, after)
	}

	// Deleting the last remaining account clears its alert too (provider drops
	// back to an unauthenticated bare entry — not-logged-in never banners).
	recDelLast := httptest.NewRecorder()
	serveWeb(w, recDelLast, httptest.NewRequest(http.MethodDelete, "/api/accounts/zhipu/"+idKeep, nil))
	if recDelLast.Code != http.StatusOK {
		t.Fatalf("DELETE last account status=%d body=%s", recDelLast.Code, recDelLast.Body.String())
	}
	if final := readAlerts(); len(final) != 0 {
		t.Fatalf("credential_alerts after removing last account = %+v, want empty", final)
	}
}

// ---- web_login_test.go ----

func TestCodexLoginFlowKeychainCommitAndDelete(t *testing.T) {
	setPoolHome(t, t.TempDir())
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	accounts.SetProcessCredentialsMode("keychain")
	t.Cleanup(func() { accounts.SetProcessCredentialsMode("file") })
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"acct-keychain"}}`))
	fakeIDToken := "h." + payload + ".s"
	mux := http.NewServeMux()
	mux.HandleFunc("/usercode", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"device_auth_id":"daid","user_code":"CODE","interval":"1"}`)
	})
	mux.HandleFunc("/devtok", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"authorization_code":"ac","code_challenge":"cc","code_verifier":"cv"}`)
	})
	mux.HandleFunc("/tok", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"at","refresh_token":"rt","id_token":"`+fakeIDToken+`"}`)
	})
	up := httptest.NewServer(mux)
	defer up.Close()

	w, p := newTestWeb(t)
	// The OAuth POOL also runs on the keychain backend: blobs live as
	// per-account keychain entries, the pool file stays metadata-only. Set
	// AFTER construction — newTestWeb applies the (pool-less) test config,
	// which resets the process backend to file.
	accounts.SetProcessBackend(accounts.BackendKeychain)
	t.Cleanup(func() { accounts.SetProcessBackend(accounts.BackendFile) })
	p.mu.Lock()
	p.cfg.Providers["codex"] = configdomain.Provider{Provider: "codex", OpenAIBaseURL: "https://x"}
	p.mu.Unlock()
	w.newCodexOptions = func() *login.CodexLoginServerOptions {
		o := &login.CodexLoginServerOptions{}
		o.Defaults()
		o.UsercodeURL = up.URL + "/usercode"
		o.DeviceTokURL = up.URL + "/devtok"
		o.TokenURL = up.URL + "/tok"
		return o
	}

	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest(http.MethodPost, "/api/login/codex/start", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", rec.Code, rec.Body.String())
	}
	var start struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
		t.Fatalf("parse start response: %v", rec.Body.String())
	}
	state := waitForLoginDone(t, w, start.SessionID)
	if state.Result != "acct-keychain" {
		t.Fatalf("poll result=%q want acct-keychain", state.Result)
	}

	// Plaintext never lands on disk: the pool file is metadata-only and the
	// legacy single-account file was never written.
	poolData, err := os.ReadFile(accounts.NewStore(accounts.HomeDir()).PoolPath("codex"))
	if err != nil {
		t.Fatalf("pool file not written: %v", err)
	}
	if bytes.Contains(poolData, []byte(`"access_token":"at"`)) || bytes.Contains(poolData, []byte(`"refresh_token"`)) {
		t.Fatalf("keychain-mode Web login leaked plaintext tokens into the pool file: %s", poolData)
	}
	if _, err := os.Stat(filepath.Join(accounts.HomeDir(), ".model-proxy", "codex_oauth_auth.json")); !os.IsNotExist(err) {
		t.Fatalf("keychain-mode Web login created a plaintext legacy auth file: %v", err)
	}
	// Hydration reads the blob back from the keychain.
	snapshot, err := accounts.NewStore(accounts.HomeDir()).LoadSnapshot("codex", "codex")
	if err != nil || len(snapshot.Pool.Accounts) != 1 || !accounts.IsOAuthAccount(snapshot.Pool.Accounts[0]) {
		t.Fatalf("hydrated pool = %+v, %v", snapshot.Pool, err)
	}
	var af provider.CodexAuthFile
	if err := json.Unmarshal(snapshot.Pool.Accounts[0].OAuth, &af); err != nil {
		t.Fatalf("blob unreadable: %v", err)
	}
	if got := provider.AccountIDFromTokens(af.Tokens.IDToken, af.Tokens.AccountID); got != "acct-keychain" {
		t.Fatalf("keychain blob account id = %q, want acct-keychain", got)
	}

	// Delete by the id /api/accounts reports (the anchored hash): pool empties
	// and the keychain namespace is cleaned.
	list := httptest.NewRecorder()
	serveWeb(w, list, httptest.NewRequest(http.MethodGet, "/api/accounts", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("accounts list status=%d", list.Code)
	}
	var listed struct {
		Providers []struct {
			Name     string `json:"name"`
			Pooled   bool   `json:"pooled"`
			Accounts []struct {
				ID string `json:"id"`
			} `json:"accounts"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil {
		t.Fatalf("parse accounts: %v", err)
	}
	var accountID string
	for _, prov := range listed.Providers {
		if prov.Name == "codex" {
			if !prov.Pooled || len(prov.Accounts) != 1 {
				t.Fatalf("codex accounts = %+v (want pooled with one account)", prov)
			}
			accountID = prov.Accounts[0].ID
		}
	}
	if accountID == "" {
		t.Fatal("codex account missing from /api/accounts")
	}

	deleted := httptest.NewRecorder()
	serveWeb(w, deleted, httptest.NewRequest(http.MethodDelete, "/api/accounts/codex/"+accountID, nil))
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", deleted.Code, deleted.Body.String())
	}
	snapshot, err = accounts.NewStore(accounts.HomeDir()).LoadSnapshot("codex", "codex")
	if err != nil {
		t.Fatalf("reload pool after delete: %v", err)
	}
	if len(snapshot.Pool.Accounts) != 0 {
		t.Fatalf("keychain credential survived Web delete: %+v", snapshot.Pool.Accounts)
	}
}

type loginPollState struct {
	State   string `json:"state"`
	Detail  string `json:"detail"`
	Result  string `json:"result"`
	Warning string `json:"warning"`
}

func waitForLoginDone(t *testing.T, server *WebServer, sessionID string) loginPollState {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		recorder := httptest.NewRecorder()
		serveWeb(server,
			recorder,
			httptest.NewRequest(http.MethodGet, "/api/login/"+sessionID+"/poll", nil),
		)
		if recorder.Code != http.StatusOK {
			t.Fatalf(
				"login poll status=%d want 200 body=%s",
				recorder.Code,
				recorder.Body.String(),
			)
		}
		var state loginPollState
		if err := json.Unmarshal(recorder.Body.Bytes(), &state); err != nil {
			t.Fatalf("decode login poll response: %v: %s", err, recorder.Body.String())
		}
		switch state.State {
		case "done":
			return state
		case "error":
			t.Fatalf("login poll errored: %s", recorder.Body.String())
		case "pending":
		default:
			t.Fatalf("login poll returned invalid state %q: %s", state.State, recorder.Body.String())
		}
		select {
		case <-ctx.Done():
			t.Fatalf("login session %s did not complete: %v", sessionID, ctx.Err())
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// TestLoginStartByProviderID asserts handleLoginStart dispatches on the RESOLVED
// provider_id (prov.Provider), NOT the raw URL name. A config entry named
// "aqp-alt" with provider_id: aqp must reach the aqp flow (200 with a login URL),
// not 400 ("aqp-alt has no async login flow"). Before the fix the switch was on
// the URL name and "aqp-alt" fell through to default → 400.
//
// RED-before evidence: with the old switch-on-URL-name code, this test fails at
// the status check (got 400, want 200). After the fix (switch on prov.Provider),
// "aqp-alt" resolves to provider_id "aqp" and dispatches to startAqpLogin.
func TestLoginStartByProviderID(t *testing.T) {
	setPoolHome(t, t.TempDir())
	// Mock aqp backend: bootstrap returns a login URL (mirrors TestAqpLoginFlow).
	mux := http.NewServeMux()
	mux.HandleFunc("/compass-api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"result":"https://soup.shopee.io/login"}`)
	})
	up := httptest.NewServer(mux)
	defer up.Close()

	w, p := newTestWeb(t)
	// Custom-named provider whose provider_id is aqp. Before the fix this name
	// was switched on directly and fell through to default (400).
	p.mu.Lock()
	p.cfg.Providers["aqp-alt"] = configdomain.Provider{Provider: "aqp", OpenAIBaseURL: "https://x"}
	p.mu.Unlock()
	w.newAqpClientFn = func() *login.AqpClient {
		client := login.NewAqpClient()
		client.Base = up.URL
		return client
	}

	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/login/aqp-alt/start", nil))
	if rec.Code != 200 {
		t.Fatalf("start status=%d want 200 (must dispatch by provider_id, not URL name): %s", rec.Code, rec.Body.String())
	}
	var start struct {
		SessionID string `json:"session_id"`
		LoginURL  string `json:"login_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
		t.Fatalf("parse start response: %v: %s", err, rec.Body.String())
	}
	if start.LoginURL != "https://soup.shopee.io/login" {
		t.Errorf("login_url=%q want https://soup.shopee.io/login", start.LoginURL)
	}
	if start.SessionID == "" {
		t.Error("session_id empty")
	}
}
