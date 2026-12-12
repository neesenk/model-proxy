package provider

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// memOAuthStore is an in-memory OAuthBlobStore fake: it records Save traffic
// so tests can assert refresh write-backs land on the SEAM (the pool slot),
// not on a file path.
type memOAuthStore struct {
	mu    sync.Mutex
	blob  []byte
	saves int
}

func (m *memOAuthStore) Load() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.blob, nil
}

func (m *memOAuthStore) Save(b []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blob = b
	m.saves++
	return nil
}

func (m *memOAuthStore) Delete() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blob = nil
	return nil
}

func aqpMemStore(projectID string) *memOAuthStore {
	b, _ := json.Marshal(AqpAccountData{
		Email:            "a@b.com",
		ProjectID:        projectID,
		SSOSessionCookie: "SSO_C=fake",
	})
	return &memOAuthStore{blob: b}
}

func aqpCookieStore(cookie string) *memOAuthStore {
	b, _ := json.Marshal(map[string]string{"sso_session_cookie": cookie})
	return &memOAuthStore{blob: b}
}

func codexMemStore(refresh string, exp time.Time) *memOAuthStore {
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix())))
	af := CodexAuthFile{AuthMode: "chatgpt"}
	af.Tokens.AccessToken = "head." + payload + ".sig"
	af.Tokens.RefreshToken = refresh
	af.Tokens.AccountID = "acct-1"
	b, _ := json.MarshalIndent(af, "", "  ")
	return &memOAuthStore{blob: b}
}

// TestCodexOAuth_RefreshWritesBackThroughSeam is the pooled-account refresh
// regression: a CodexOAuthProvider bound to a blob store rotates its tokens
// through the SEAM — the fresh access/refresh tokens land in the store's blob
// (which the pool-backed seam routes into that account's own pool slot under
// the cross-process lock), never through a file path.
func TestCodexOAuth_RefreshWritesBackThroughSeam(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, time.Now().Add(72*time.Hour).Unix())))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "head." + payload + ".sig",
			"refresh_token": "rt-rotated",
			"id_token":      "id-new",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	seed := &CodexAuthFile{}
	seed.AuthMode = "chatgpt"
	seed.Tokens.AccessToken = "at-expired"
	seed.Tokens.RefreshToken = "rt-old"
	seed.Tokens.AccountID = "acct-1"
	seedBlob, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	store := &memOAuthStore{blob: seedBlob}

	p := NewCodexOAuthProviderWithStore(store)
	p.tokenURL = srv.URL
	if err := p.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if store.saves != 1 {
		t.Fatalf("seam saves = %d, want exactly 1", store.saves)
	}
	var af CodexAuthFile
	if err := json.Unmarshal(store.blob, &af); err != nil {
		t.Fatalf("seam blob unreadable: %v", err)
	}
	if af.Tokens.RefreshToken != "rt-rotated" || af.Tokens.AccessToken == "at-expired" || af.Tokens.IDToken != "id-new" {
		t.Fatalf("rotated tokens = %+v", af.Tokens)
	}
	// The cached token serves the next request without another store write.
	req, _ := http.NewRequest("POST", "http://x", nil)
	if err := p.Inject(req); err != nil {
		t.Fatalf("inject after refresh: %v", err)
	}
	if store.saves != 1 {
		t.Fatalf("inject must not re-save, saves = %d", store.saves)
	}
}

// TestAqpKeyProvider_MintsThroughSeam: the aqp mint reads the SSO cookie from
// the seam-bound blob (the account's own pool slot).
func TestAqpKeyProvider_MintsThroughSeam(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "SSO_C=slot-cookie" {
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"retcode":0,"data":{"api_key":"minted","project_id":"p"}}`)
	}))
	defer srv.Close()

	blob := []byte(`{"account_id":"one@x.com","sso_session_cookie":"SSO_C=slot-cookie"}`)
	key := NewAqpKeyProviderWithStore(srv.URL, &memOAuthStore{blob: blob})
	req, _ := http.NewRequest("POST", "http://x", nil)
	if err := key.Inject(req); err != nil {
		t.Fatalf("inject: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer minted" {
		t.Fatalf("Authorization = %q", got)
	}
}
