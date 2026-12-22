package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// auth_test.go covers the provider-owned auth injectors (codex OAuth, aqp key
// minting, SSO cookie read, JWT helpers), moved from main's auth_codex_test.go
// + auth_gateway_test.go in Phase 4.

// --- codex OAuth ---

func TestCodexOAuth_InjectValidToken(t *testing.T) {
	// One shared timestamp: computing time.Now() twice can straddle a second
	// boundary and flake the exact-match assertion below.
	exp := time.Now().Add(time.Hour)
	p := NewCodexOAuthProviderWithStore(codexMemStore("rt", exp))
	req, _ := http.NewRequest("POST", "http://x", nil)
	if err := p.Inject(req); err != nil {
		t.Fatal(err)
	}
	jwt := "head." + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix()))) + ".sig"
	// P0-1: assert exact values, not just "non-empty" - originator + Account-Id + exact Bearer
	if got := req.Header.Get("Authorization"); got != "Bearer "+jwt {
		t.Errorf("Authorization=%q, want %q", got, "Bearer "+jwt)
	}
	if got := req.Header.Get("originator"); got != "codex_cli_rs" {
		t.Errorf("originator=%q, want codex_cli_rs", got)
	}
	if got := req.Header.Get("ChatGPT-Account-Id"); got != "acct-1" {
		t.Errorf("ChatGPT-Account-Id=%q, want acct-1", got)
	}
	if req.Header.Get("x-api-key") != "" {
		t.Error("x-api-key not cleared")
	}
}

func TestCodexOAuth_RefreshRotatesToken(t *testing.T) {
	// mock oauth/token returns a new access_token + rotates refresh_token
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody = r.FormValue("grant_type") + "|" + r.FormValue("client_id") + "|" + r.FormValue("refresh_token")
		payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, time.Now().Add(72*time.Hour).Unix())))
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "head." + payload + ".sig",
			"refresh_token": "rt-new",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	p := NewCodexOAuthProviderWithStore(codexMemStore("rt-old", time.Now().Add(-time.Minute))) // expired
	p.tokenURL = srv.URL                                                                       // point at the mock

	if err := p.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	want := "refresh_token|" + CodexOAuthClientID + "|rt-old"
	if gotBody != want {
		t.Errorf("oauth request body=%q want %q", gotBody, want)
	}
	// auth.json rotated: new refresh_token written back.
	af, _ := p.load()
	if af.Tokens.RefreshToken != "rt-new" {
		t.Errorf("refresh_token not rotated: %q", af.Tokens.RefreshToken)
	}
	// Cached token is now valid and injectable.
	req, _ := http.NewRequest("POST", "http://x", nil)
	if err := p.Inject(req); err != nil {
		t.Errorf("inject after refresh: %v", err)
	}
}

func TestCodexOAuth_MissingRefreshToken(t *testing.T) {
	// no refresh token, expired access token
	p := NewCodexOAuthProviderWithStore(codexMemStore("", time.Now().Add(-time.Minute)))
	req, _ := http.NewRequest("POST", "http://x", nil)
	err := p.Inject(req)
	if err == nil {
		t.Error("expected error when access expired and no refresh_token")
	}
}

func TestJwtExpiry(t *testing.T) {
	// valid JWT with exp
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1700000000}`))
	exp := JwtExpiry("h." + payload + ".s")
	if exp.Unix() != 1700000000 {
		t.Errorf("got %v", exp)
	}
	// malformed
	if !JwtExpiry("not-a-jwt").IsZero() {
		t.Error("expected zero for malformed")
	}
	if !JwtExpiry("").IsZero() {
		t.Error("expected zero for empty")
	}
}

// idTokenWithEmail builds a fake id_token JWT carrying the `email` claim and the
// chatgpt_account_id claim under https://api.openai.com/auth (the two claims
// LoadCodexAccount + emailFromIDToken read).
func idTokenWithEmail(t *testing.T, email, accountID string) string {
	t.Helper()
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(
		`{"email":%q,"https://api.openai.com/auth":{"chatgpt_account_id":%q}}`,
		email, accountID)))
	return "head." + payload + ".sig"
}

// TestEmailFromIDToken covers the email-claim parser directly: present claim,
// absent claim, and malformed JWT.
func TestEmailFromIDToken(t *testing.T) {
	if got := EmailFromIDToken(idTokenWithEmail(t, "a@b.com", "x")); got != "a@b.com" {
		t.Errorf("got %q want a@b.com", got)
	}
	noEmail := "head." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"s"}`)) + ".sig"
	if got := EmailFromIDToken(noEmail); got != "" {
		t.Errorf("absent email: got %q want empty", got)
	}
	if got := EmailFromIDToken("not-a-jwt"); got != "" {
		t.Errorf("malformed: got %q want empty", got)
	}
	if got := EmailFromIDToken(""); got != "" {
		t.Errorf("empty: got %q want empty", got)
	}
}

// --- aqp key minting ---

func TestAqpKeyProvider_MintAndCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Cookie") != "SSO_C=x" {
			t.Errorf("mint Cookie=%q want SSO_C=x", r.Header.Get("Cookie"))
		}
		json.NewEncoder(w).Encode(map[string]any{
			"retcode": 0,
			"data":    map[string]any{"api_key": "minted-key", "project_id": "p1"},
		})
	}))
	defer srv.Close()
	p := NewAqpKeyProviderWithStore(srv.URL, aqpCookieStore("SSO_C=x"))
	req, _ := http.NewRequest("POST", "http://x", nil)
	if err := p.Inject(req); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer minted-key" {
		t.Errorf("Authorization=%q want Bearer minted-key", got)
	}
	if req.Header.Get("x-api-key") != "" {
		t.Error("x-api-key should be cleared")
	}
	// Second Inject must be served from cache without hitting the mint endpoint again.
	req2, _ := http.NewRequest("POST", "http://x", nil)
	if err := p.Inject(req2); err != nil {
		t.Fatal(err)
	}
	if got := req2.Header.Get("Authorization"); got != "Bearer minted-key" {
		t.Errorf("cached Authorization=%q want Bearer minted-key", got)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("mint endpoint hits = %d, want 1 (second Inject must hit cache)", got)
	}
}

func TestAqpKeyProvider_Non200(t *testing.T) {
	// Regression: the full error body used to be embedded untruncated. Auth
	// response bodies may echo credentials, so the error carries only the
	// observed status (internal/provider/AGENTS.md).
	longBody := strings.Repeat("x", 5000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(longBody))
	}))
	defer srv.Close()
	p := NewAqpKeyProviderWithStore(srv.URL, aqpCookieStore("SSO_C=x"))
	req, _ := http.NewRequest("POST", "http://x", nil)
	err := p.Inject(req)
	if err == nil {
		t.Fatal("expected error on mint HTTP 500")
	}
	if got, want := err.Error(), "mint aqp key: HTTP 500"; got != want {
		t.Errorf("error = %q, want %q (no auth response body)", got, want)
	}
	if got := authStatus(err); got != 500 {
		t.Errorf("AuthHTTPStatus = %d, want 500 (the observed mint status)", got)
	}
}

// TestAqpKeyProvider_Mint401CarriesObservedStatus pins the session-expiry
// contract end of the typed error: the 401 the auth endpoint observed must be
// extractable so the failover leg records 401 (not a synthetic 502) next to
// the "Session expired" evidence.
func TestAqpKeyProvider_Mint401CarriesObservedStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"message":"Session expired"}`))
	}))
	defer srv.Close()
	p := NewAqpKeyProviderWithStore(srv.URL, aqpCookieStore("SSO_C=x"))
	req, _ := http.NewRequest("POST", "http://x", nil)
	err := p.Inject(req)
	if err == nil {
		t.Fatal("expected error on mint HTTP 401")
	}
	if got, want := err.Error(), "mint aqp key: HTTP 401"; got != want {
		t.Errorf("error = %q, want %q (status only; the auth body may carry a secret)", got, want)
	}
	if got := authStatus(err); got != http.StatusUnauthorized {
		t.Errorf("AuthHTTPStatus = %d, want 401", got)
	}
}

// authStatus extracts the observed status the way the executor does
// (targetexec's authErrHTTPStatus: behavioral errors.As against
// interface{ HTTPStatus() int }) — the contract the tests below pin. The
// provider package used to export a twin of it that nothing called.
func authStatus(err error) int {
	var s interface{ HTTPStatus() int }
	if errors.As(err, &s) {
		return s.HTTPStatus()
	}
	return 0
}

// TestAuthHTTPStatusExtraction: 0 on status-less errors, unwrap through %w
// chains.
func TestAuthHTTPStatusExtraction(t *testing.T) {
	if got := authStatus(errors.New("dial tcp: connection refused")); got != 0 {
		t.Errorf("plain error: AuthHTTPStatus = %d, want 0", got)
	}
	if got := authStatus(nil); got != 0 {
		t.Errorf("nil: AuthHTTPStatus = %d, want 0", got)
	}
	wrapped := fmt.Errorf("outer: %w", HTTPStatusError{Code: http.StatusForbidden})
	if got := authStatus(wrapped); got != http.StatusForbidden {
		t.Errorf("wrapped: AuthHTTPStatus = %d, want 403", got)
	}
}

func TestAqpKeyProvider_NoSSOCookie(t *testing.T) {
	p := NewAqpKeyProviderWithStore("https://x", &memOAuthStore{})
	req, _ := http.NewRequest("POST", "http://x", nil)
	if err := p.Inject(req); err == nil {
		t.Error("expected error when no SSO cookie")
	}
}

// TestAqpKeyProvider_MintFailureNegativeCache (A14 regression): the mint runs
// under p.mu with a 30s HTTP timeout, so a down mint endpoint used to make
// every request queue on the lock for a fresh network round trip. Within
// refreshFailureTTL the cached error must be returned with NO network attempt;
// past the TTL a retry must happen; a successful mint must clear the cache.
// Time advances through the injected clock — no Sleep.
func TestAqpKeyProvider_MintFailureNegativeCache(t *testing.T) {
	var up int32 // 0 = endpoint down (503), 1 = up (mint succeeds)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if atomic.LoadInt32(&up) == 0 {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"retcode": 0,
			"data":    map[string]any{"api_key": "minted-key", "project_id": "p1"},
		})
	}))
	defer srv.Close()

	p := NewAqpKeyProviderWithStore(srv.URL, aqpCookieStore("SSO_C=x"))
	now := time.Now()
	p.now = func() time.Time { return now }

	req, _ := http.NewRequest("POST", "http://x", nil)
	err1 := p.Inject(req)
	if err1 == nil {
		t.Fatal("first inject against a down mint endpoint: want error")
	}
	if err2 := p.Inject(req); err2 == nil || err2.Error() != err1.Error() {
		t.Fatalf("second inject within TTL: err=%v, want the SAME cached error %q", err2, err1)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("network attempts = %d, want 1 (second inject served from the negative cache)", got)
	}

	// Advance past the TTL: the next inject retries the network.
	now = now.Add(refreshFailureTTL + time.Second)
	if err3 := p.Inject(req); err3 == nil {
		t.Fatal("post-TTL inject: want retry error (endpoint still down)")
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("network attempts after TTL = %d, want 2 (retry happened)", got)
	}

	// Advance past the TTL again, with the endpoint up: the mint succeeds and
	// clears the negative cache.
	now = now.Add(refreshFailureTTL + time.Second)
	atomic.StoreInt32(&up, 1)
	if err := p.Refresh(); err != nil {
		t.Fatalf("recovered mint: %v", err)
	}
	// ...then goes down again: a fresh network attempt (not the stale cached
	// error) proves the success cleared the cache.
	atomic.StoreInt32(&up, 0)
	if err := p.Refresh(); err == nil || err.Error() != err1.Error() {
		t.Fatalf("post-recovery mint against down endpoint: err=%v, want a fresh %q", err, err1)
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Fatalf("network attempts = %d, want 4 (cache cleared by the success)", got)
	}
}

// TestCodexOAuth_RefreshFailureNegativeCache (A14 regression): same contract
// as the aqp case — the refresh runs under p.mu, so a down auth endpoint used
// to serialize every request on a fresh 30s round trip. Within
// refreshFailureTTL the cached error is returned with NO network attempt; past
// the TTL a retry happens; a successful refresh clears the cache. Clock via
// p.now, no Sleep.
func TestCodexOAuth_RefreshFailureNegativeCache(t *testing.T) {
	var up int32 // 0 = endpoint down (503), 1 = up (valid tokens)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if atomic.LoadInt32(&up) == 0 {
			w.WriteHeader(503)
			return
		}
		payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, time.Now().Add(72*time.Hour).Unix())))
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "head." + payload + ".sig",
			"refresh_token": "rt-new",
		})
	}))
	defer srv.Close()

	p := NewCodexOAuthProviderWithStore(codexMemStore("rt-old", time.Now().Add(-time.Minute))) // expired -> refresh path
	p.tokenURL = srv.URL
	now := time.Now()
	p.now = func() time.Time { return now }

	err1 := p.Refresh()
	if err1 == nil {
		t.Fatal("first refresh against a down endpoint: want error")
	}
	if err2 := p.Refresh(); err2 == nil || err2.Error() != err1.Error() {
		t.Fatalf("second refresh within TTL: err=%v, want the SAME cached error %q", err2, err1)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("network attempts = %d, want 1 (second refresh served from the negative cache)", got)
	}

	// Advance past the TTL: the next refresh retries the network.
	now = now.Add(refreshFailureTTL + time.Second)
	if err3 := p.Refresh(); err3 == nil {
		t.Fatal("post-TTL refresh: want retry error (endpoint still down)")
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("network attempts after TTL = %d, want 2 (retry happened)", got)
	}

	// Advance past the TTL again, with the endpoint up: the refresh succeeds
	// and clears the negative cache.
	now = now.Add(refreshFailureTTL + time.Second)
	atomic.StoreInt32(&up, 1)
	if err := p.Refresh(); err != nil {
		t.Fatalf("recovered refresh: %v", err)
	}
	// Endpoint goes down again: a fresh network attempt (not the stale cached
	// error) proves the success cleared the cache.
	atomic.StoreInt32(&up, 0)
	if err := p.Refresh(); err == nil || err.Error() != err1.Error() {
		t.Fatalf("post-recovery refresh against down endpoint: err=%v, want a fresh %q", err, err1)
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Fatalf("network attempts = %d, want 4 (cache cleared by the success)", got)
	}
}

// TestAqpKeyProviderMintHonorsProviderProxy pins the account-maintenance half
// of providers.<name>.proxy_url: with the override set, the mint POST must
// travel via that proxy (absolute-form request to the proxy host) and the
// direct mint endpoint must see no traffic. Without the override the mint
// still goes direct.
func TestAqpKeyProviderMintHonorsProviderProxy(t *testing.T) {
	var directHits atomic.Int32
	mint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		json.NewEncoder(w).Encode(map[string]any{
			"retcode": 0,
			"data":    map[string]any{"api_key": "direct-key", "project_id": "p1"},
		})
	}))
	defer mint.Close()

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if !strings.HasPrefix(r.URL.String(), mint.URL) {
			t.Errorf("proxy saw request for %q, want the mint endpoint", r.URL.String())
		}
		json.NewEncoder(w).Encode(map[string]any{
			"retcode": 0,
			"data":    map[string]any{"api_key": "proxied-key", "project_id": "p1"},
		})
	}))
	defer proxySrv.Close()

	proxied := NewAqpKeyProviderWithStore(mint.URL, aqpCookieStore("SSO_C=x"))
	proxied.proxyURL = proxySrv.URL
	req, _ := http.NewRequest("POST", "http://x", nil)
	if err := proxied.Inject(req); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer proxied-key" {
		t.Fatalf("proxied mint Authorization=%q", got)
	}
	if proxyHits.Load() != 1 || directHits.Load() != 0 {
		t.Fatalf("hits: proxy=%d direct=%d, want 1/0", proxyHits.Load(), directHits.Load())
	}
}

// F9 [P1]: CodexOAuthProvider.refreshLocked still appends up to 200 bytes of
// the raw non-200 OAuth response body to the returned error (which flows into
// serve.log and request log), violating AGENTS.md Redline 3 / provider AGENTS.md.
func TestRepro_CodexOAuthRefreshLeaksRawAuthBodyInError(t *testing.T) {
	const leakedSecret = "SUPER_SECRET_OAUTH_TOKEN_ECHO_12345"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","echo":"`+leakedSecret+`"}`)
	}))
	defer srv.Close()

	// Expired token blob forces refreshLocked on Refresh.
	expiredBlob := []byte(`{"tokens":{"access_token":"old","refresh_token":"rt-fake"}}`)
	store := &reproBlobStore{blob: expiredBlob}
	p := &CodexOAuthProvider{store: store, tokenURL: srv.URL}

	err := p.Refresh()
	if err == nil {
		t.Fatalf("expected error on 401 refresh")
	}
	if strings.Contains(err.Error(), leakedSecret) {
		t.Fatalf("BUG REPRODUCED: CodexOAuthProvider.refreshLocked leaked raw auth response body into error: %v", err)
	}
}

// F10 [P2/P1]: StepPlanErrorTranslator lacks a status gate on quota/concurrency
// wording, classifying 5xx responses as FaultRateLimited contrary to
// error_translator.go's "Budget wording on a 5xx belongs to the 5xx" rule.
func TestRepro_StepPlanErrorTranslator5xxMisclassifiedAsRateLimited(t *testing.T) {
	var tr StepPlanErrorTranslator
	for _, tc := range []struct {
		name string
		body string
	}{
		{"500 quota", `{"error":{"type":"insufficient_credit","message":"you have no left credit"}}`},
		{"503 concurrency", `{"error":{"type":"rate_limited","message":"concurrency reached, current: 5, limit: 5"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tr.TranslateError(UpstreamReply{Status: http.StatusInternalServerError, Body: []byte(tc.body)})
			if ok && got.Fault == FaultRateLimited {
				t.Fatalf("BUG REPRODUCED: StepPlanErrorTranslator classified HTTP 500 as %+v instead of leaving 5xx to 5xx handling", got)
			}
		})
	}
}

// P2 #12: AqpKeyProvider.RefreshKeyIfDue concurrent waiter waits for an
// in-flight mint; when that mint fails, mintedKey() falls back to the stale
// cached key and RefreshKeyIfDue returns (true, nil), reporting success on failure.
func TestRepro_AqpRefreshKeyIfDueConcurrentWaiterSwallowsFailure(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	store := &reproBlobStore{blob: []byte(`{"sso_session_cookie":"SSO_C=fake"}`)}
	p := NewAqpKeyProviderWithStore(srv.URL, store)
	p.ttl = time.Minute
	// Seed an already-due cached key so mintedKey() sees p.cached != "" after failed refresh.
	p.cached = "stale-key"
	p.mintedAt = time.Now().Add(-2 * time.Minute)

	var wg sync.WaitGroup
	var err0, err1 error
	var ok1 bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err0 = p.RefreshKeyIfDue(context.Background())
	}()
	<-started // leader is now in-flight inside mint

	// Waiter joins the in-flight mint via startMintLocked() returning owner=false.
	joined := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(joined)
		ok1, err1 = p.RefreshKeyIfDue(context.Background())
	}()
	<-joined
	// Spin on lock check until waiter has observed p.mintDone (it doesn't modify
	// state, so release after yielding to let waiter enter <-done; even simpler,
	// test with 16 concurrent waiters so at least one hits the in-flight channel).
	var burstWg sync.WaitGroup
	burstErrs := make([]error, 16)
	burstOKs := make([]bool, 16)
	for i := range burstErrs {
		burstWg.Add(1)
		go func(idx int) {
			defer burstWg.Done()
			burstOKs[idx], burstErrs[idx] = p.RefreshKeyIfDue(context.Background())
		}(i)
	}
	// Release after the HTTP server has been hit and waiters had a turn.
	close(release)
	wg.Wait()
	burstWg.Wait()

	if err0 == nil {
		t.Fatalf("leader unexpectedly succeeded")
	}
	swallowed := 0
	if ok1 && err1 == nil {
		swallowed++
	}
	for i := range burstErrs {
		if burstOKs[i] && burstErrs[i] == nil {
			swallowed++
		}
	}
	if swallowed > 0 {
		t.Fatalf("BUG REPRODUCED: %d concurrent waiter(s) in RefreshKeyIfDue returned (true, nil) despite in-flight mint failing (%v)", swallowed, err0)
	}
}

type reproBlobStore struct{ blob []byte }

func (s *reproBlobStore) Load() ([]byte, error) { return s.blob, nil }
func (s *reproBlobStore) Save(v []byte) error   { s.blob = v; return nil }
func (s *reproBlobStore) Delete() error         { s.blob = nil; return nil }

// TestCookieHeader verifies both the raw-value and prefixed storage forms.
func TestCookieHeader(t *testing.T) {
	if got := CookieHeader("abc"); got != "SSO_C=abc" {
		t.Errorf("bare value: got %q", got)
	}
	if got := CookieHeader("SSO_C=abc"); got != "SSO_C=abc" {
		t.Errorf("prefixed: got %q", got)
	}
	if got := CookieHeader(""); got != "" {
		t.Errorf("empty: got %q", got)
	}
}

// TestAccountIDFromTokens verifies id_token JWT parsing for account_id.
func TestAccountIDFromTokens(t *testing.T) {
	// build a fake id_token JWT with the chatgpt_account_id claim
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"acct-xyz"}}`))
	got := AccountIDFromTokens("h."+payload+".s", "")
	if got != "acct-xyz" {
		t.Errorf("got %q", got)
	}
	// stored field wins
	if got := AccountIDFromTokens("h."+payload+".s", "stored"); got != "stored" {
		t.Errorf("stored should win, got %q", got)
	}
	// empty
	if got := AccountIDFromTokens("", ""); got != "" {
		t.Errorf("empty should give empty, got %q", got)
	}
}
