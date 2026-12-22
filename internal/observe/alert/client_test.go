package alert

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	configdomain "model-proxy/internal/config"
)

func TestClientTokenCachingRefreshAndRetryOn401(t *testing.T) {
	var authCalls atomic.Int32
	var sendCalls atomic.Int32
	var mu sync.Mutex
	var gotAuthReqs []authTokenRequest
	var gotSendReqs []unifiedSendRequest
	var gotAuthHeaders []string
	var forceNextSend401 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/token":
			n := authCalls.Add(1)
			var req authTokenRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			gotAuthReqs = append(gotAuthReqs, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(authTokenResponse{
				AccessToken: "tok-" + string(rune('0'+n)),
				TokenType:   "Bearer",
				ExpiresIn:   3600,
			})
		case "/api/v1/notifications/send":
			sendCalls.Add(1)
			mu.Lock()
			gotAuthHeaders = append(gotAuthHeaders, r.Header.Get("Authorization"))
			mu.Unlock()
			if forceNextSend401.Swap(false) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHORIZED","message":"token expired"}}`))
				return
			}
			var req unifiedSendRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			gotSendReqs = append(gotSendReqs, req)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"sent","channel":"single_chat","target":"24528"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := NewClient(configdomain.AlertConfig{
		BaseURL:      srv.URL,
		ClientID:     "mp-client",
		ClientSecret: "super-secret-value",
		Subject:      "model-proxy",
		ProxyURL:     "off",
		Timeout:      "5s",
	})
	c.now = func() time.Time { return now }

	// 1st send fetches tok-1.
	if err := c.Send(context.Background(), configdomain.AlertTarget{Type: "single", Email: "ops@example.com"}, "hello-1", true); err != nil {
		t.Fatalf("1st Send: %v", err)
	}
	// 2nd send 10m later reuses cached tok-1.
	now = now.Add(10 * time.Minute)
	if err := c.Send(context.Background(), configdomain.AlertTarget{Type: "group", GroupID: "grp-1"}, "hello-2", true); err != nil {
		t.Fatalf("2nd Send: %v", err)
	}
	if authCalls.Load() != 1 {
		t.Fatalf("authCalls = %d, want 1 (token should be cached)", authCalls.Load())
	}

	// 3rd send within 60s of expiry proactively refreshes to tok-2.
	now = now.Add(49*time.Minute + 30*time.Second) // 59m30s after fetch (< 60s left)
	if err := c.Send(context.Background(), configdomain.AlertTarget{Type: "single", EmployeeCode: "24528"}, "hello-3", false); err != nil {
		t.Fatalf("3rd Send: %v", err)
	}
	if authCalls.Load() != 2 {
		t.Fatalf("authCalls = %d, want 2 (proactive 60s refresh)", authCalls.Load())
	}

	// 4th send gets 401 -> invalidates tok-2, fetches tok-3, retries once and succeeds.
	forceNextSend401.Store(true)
	if err := c.Send(context.Background(), configdomain.AlertTarget{Type: "single", Email: "ops@example.com"}, "hello-4", false); err != nil {
		t.Fatalf("4th Send after 401 retry: %v", err)
	}
	if authCalls.Load() != 3 {
		t.Fatalf("authCalls = %d, want 3 (re-auth after 401)", authCalls.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotAuthReqs) != 3 || gotAuthReqs[0].ClientID != "mp-client" || gotAuthReqs[0].ClientSecret != "super-secret-value" || gotAuthReqs[0].Subject != "model-proxy" {
		t.Fatalf("unexpected auth requests: %+v", gotAuthReqs)
	}
	if len(gotSendReqs) != 4 {
		t.Fatalf("got %d successful sends, want 4", len(gotSendReqs))
	}
	// Verify single critical sets usable_critical_alert=true, group never sets it, non-critical omits it.
	if gotSendReqs[0].Target.Type != "single" || gotSendReqs[0].Target.Email != "ops@example.com" ||
		gotSendReqs[0].UsableCriticalAlert == nil || !*gotSendReqs[0].UsableCriticalAlert {
		t.Fatalf("send[0] = %+v", gotSendReqs[0])
	}
	if gotSendReqs[1].Target.Type != "group" || gotSendReqs[1].Target.GroupID != "grp-1" ||
		gotSendReqs[1].UsableCriticalAlert != nil {
		t.Fatalf("send[1] (group) must omit usable_critical_alert: %+v", gotSendReqs[1])
	}
	if gotSendReqs[2].Target.EmployeeCode != "24528" || gotSendReqs[2].UsableCriticalAlert != nil {
		t.Fatalf("send[2] (non-critical single) = %+v", gotSendReqs[2])
	}
	if gotAuthHeaders[0] != "Bearer tok-1" || gotAuthHeaders[1] != "Bearer tok-1" ||
		gotAuthHeaders[2] != "Bearer tok-2" || gotAuthHeaders[3] != "Bearer tok-2" ||
		gotAuthHeaders[4] != "Bearer tok-3" {
		t.Fatalf("auth headers sequence = %v", gotAuthHeaders)
	}
}

func TestClientErrorHandlingAndSecretIsolation(t *testing.T) {
	// Unconfigured client fails closed.
	unconfigured := NewClient(configdomain.AlertConfig{ProxyURL: "off", Timeout: "1s"})
	if unconfigured.Ready() {
		t.Fatal("empty client should not be Ready")
	}
	if err := unconfigured.Send(context.Background(), configdomain.AlertTarget{Type: "single", Email: "a@b.com"}, "hi", false); err == nil {
		t.Fatal("expected error from unconfigured client")
	}

	// Upstream error envelope with upstream_code is surfaced cleanly without leaking client_secret.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/token" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_token":"tok-ok","expires_in":3600}`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"code":"UPSTREAM_ERROR","message":"SeaTalk API returned error code 103","upstream_code":103}}`))
	}))
	defer srv.Close()

	c := NewClient(configdomain.AlertConfig{
		BaseURL:      srv.URL,
		ClientID:     "cid",
		ClientSecret: "TOP_SECRET_DO_NOT_LEAK",
		ProxyURL:     "off",
		Timeout:      "5s",
	})

	err := c.Send(context.Background(), configdomain.AlertTarget{Type: "single", Email: "a@b.com"}, "hi", false)
	if err == nil {
		t.Fatal("expected error on 502")
	}
	if !strings.Contains(err.Error(), "UPSTREAM_ERROR") || !strings.Contains(err.Error(), "upstream=103") {
		t.Fatalf("unexpected error summary: %v", err)
	}
	if strings.Contains(err.Error(), "TOP_SECRET_DO_NOT_LEAK") || strings.Contains(err.Error(), "tok-ok") {
		t.Fatalf("error leaked secret/token: %v", err)
	}
}

func TestTruncateUTF8BytesAndSanitizeDetail(t *testing.T) {
	// Multi-byte Chinese characters must never be split across a UTF-8 boundary.
	long := strings.Repeat("告警测试", 1500) // 18000 bytes
	got := TruncateUTF8Bytes(long, maxNotificationContentBytes)
	if len(got) > maxNotificationContentBytes {
		t.Fatalf("len = %d, exceeds %d", len(got), maxNotificationContentBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatal("truncated string is not valid UTF-8")
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected ... suffix, got tail %q", got[len(got)-10:])
	}

	// SanitizeDetail redacts credentials embedded in proxy URLs and collapses lines.
	raw := "proxyconnect tcp: dial tcp http://alice:superpass@127.0.0.1:7890:\nconnection refused"
	sanitized := SanitizeDetail(raw, 200)
	if strings.Contains(sanitized, "superpass") || strings.Contains(sanitized, "alice") {
		t.Fatalf("SanitizeDetail leaked proxy credentials: %q", sanitized)
	}
	if strings.Contains(sanitized, "\n") {
		t.Fatalf("SanitizeDetail left newline: %q", sanitized)
	}
}
