package provider

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestApiKeyBaseWithKeyInjectsBoundKey(t *testing.T) {
	b := NewApiKeyBaseWithKey("zhipu", "BOUND-TOKEN")
	req := httptest.NewRequest(http.MethodGet, "https://x/v1/m", nil)
	// AuthHeaders injects on the outbound request.
	if err := b.AuthHeaders(req); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer BOUND-TOKEN" {
		t.Fatalf("Authorization = %q, want Bearer BOUND-TOKEN", got)
	}
	if req.Header.Get("x-api-key") != "" {
		t.Fatalf("x-api-key should be deleted, got %q", req.Header.Get("x-api-key"))
	}
}

// TestKeyReporterReportsRawKey pins the KeyReporter seam used by the MCP
// gateway's custom auth headers: the raw credential must equal what
// AuthHeaders injects as Bearer, and a bound base must serve it without
// touching any file.
func TestKeyReporterReportsRawKey(t *testing.T) {
	b := NewApiKeyBaseWithKey("volcengine", "RAW-PLAN-KEY")
	var kr KeyReporter = b
	key, err := kr.ReportKey()
	if err != nil {
		t.Fatal(err)
	}
	if key != "RAW-PLAN-KEY" {
		t.Fatalf("ReportKey = %q, want RAW-PLAN-KEY", key)
	}
	// Providers embedding *ApiKeyBase promote the seam (interface assertion).
	var prov Provider = &ZhipuProvider{ApiKeyBase: NewApiKeyBaseWithKey("zhipu", "ZK")}
	if _, ok := prov.(KeyReporter); !ok {
		t.Fatal("ZhipuProvider does not promote KeyReporter")
	}
}

// TestApiKeyBaseBoundRefreshIsNoOp asserts that Refresh on a bound (in-memory)
// ApiKeyBase is a no-op: the bound key is immutable (there's no file to re-read),
// so Refresh must NOT clear the cache. Without this guard, a 401-refresh-retry
// would leave LoadKey returning "" and AuthHeaders injecting "Bearer " upstream.
func TestApiKeyBaseBoundRefreshIsNoOp(t *testing.T) {
	b := NewApiKeyBaseWithKey("zhipu", "BOUND")
	if err := b.Refresh(); err != nil {
		t.Fatalf("Refresh returned error: %v", err)
	}
	got, err := b.LoadKey()
	if err != nil || got != "BOUND" {
		t.Fatalf("LoadKey after Refresh = %q,%v want BOUND,nil", got, err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://x/v1/m", nil)
	if err := b.AuthHeaders(req); err != nil {
		t.Fatalf("AuthHeaders returned error: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer BOUND" {
		t.Fatalf("Authorization after Refresh = %q, want Bearer BOUND", got)
	}
}

func TestApiKeyBaseWithKeyIgnoresFile(t *testing.T) {
	b := NewApiKeyBaseWithKey("zhipu", "BOUND")
	// LoadKey must return the bound key even though no file exists.
	got, err := b.LoadKey()
	if err != nil || got != "BOUND" {
		t.Fatalf("LoadKey = %q,%v want BOUND,nil", got, err)
	}
}

func (b *ApiKeyBase) SaveKey(key string) error {
	b.key = key
	return nil
}

func TestApiKeyBaseAuthReady(t *testing.T) {
	if NewApiKeyBaseWithKey("ar-test", "").AuthReady() {
		t.Fatal("AuthReady without bound key = true, want false")
	}
	if !NewApiKeyBaseWithKey("ar-test", "BOUND").AuthReady() {
		t.Fatal("AuthReady with a bound key = false, want true")
	}
}
