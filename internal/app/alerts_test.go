package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/provider"
	"model-proxy/internal/testsyn"
)

type capturedNotification struct {
	Target struct {
		Type         string `json:"type"`
		Email        string `json:"email"`
		EmployeeCode string `json:"employee_code"`
		GroupID      string `json:"group_id"`
	} `json:"target"`
	Content             string `json:"content"`
	Format              string `json:"format"`
	UsableCriticalAlert *bool  `json:"usable_critical_alert"`
}

type mockNotifyService struct {
	srv      *httptest.Server
	received chan capturedNotification
	auths    atomic.Int32
}

func newMockNotifyService(t *testing.T) *mockNotifyService {
	t.Helper()
	m := &mockNotifyService{
		received: make(chan capturedNotification, 64),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/token":
			m.auths.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-jwt-token","token_type":"Bearer","expires_in":3600}`))
		case "/api/v1/notifications/send":
			if r.Header.Get("Authorization") != "Bearer test-jwt-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var msg capturedNotification
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			m.received <- msg
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"sent","channel":"single_chat","target":"ok"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockNotifyService) next(t *testing.T) capturedNotification {
	t.Helper()
	select {
	case msg := <-m.received:
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for notification from mock notification-service")
		return capturedNotification{}
	}
}

func saveTestAlertStore(t *testing.T, path string, alertCfg configdomain.AlertConfig) {
	t.Helper()
	if err := configdomain.SaveAlertStore(path, alertCfg); err != nil {
		t.Fatalf("SaveAlertStore: %v", err)
	}
}

func TestAlerts_ForwardCredentialDenialAndRecoveryE2E(t *testing.T) {
	notify := newMockNotifyService(t)

	var upstreamStatus atomic.Int32
	upstreamStatus.Store(http.StatusUnauthorized)
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if upstreamStatus.Load() == http.StatusUnauthorized {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-ok","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	})

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"p1": {OpenAIBaseURL: up.srv.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m1": {{Provider: "p1", Model: "m1", Priority: 1}},
		},
		Scheduling: configdomain.Scheduling{
			CircuitThreshold: 5,
			CircuitPersist:   "0",
		},
	}
	p := newTestProxy(t, cfg)
	saveTestAlertStore(t, p.resolvedAlertStorePath(), configdomain.AlertConfig{
		Enabled:       true,
		BaseURL:       notify.srv.URL,
		ClientID:      "model-proxy-test",
		ClientSecret:  "test-alert-secret",
		Subject:       "model-proxy-test",
		ProxyURL:      "off",
		CriticalAlert: true,
		Targets:       []configdomain.AlertTarget{{Type: "single", Email: "ops@example.com"}},
	})
	p.initAlerts(cfg)

	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer srv.Close()

	// 1. Upstream 401 -> credential_denied -> critical account alert sent via JWT + /notifications/send.
	status, _ := post(t, srv.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusBadGateway {
		t.Fatalf("status on 401 = %d, want 502", status)
	}
	alertMsg := notify.next(t)
	if alertMsg.Target.Email != "ops@example.com" || alertMsg.Format != "markdown" {
		t.Fatalf("unexpected target/format: %+v", alertMsg)
	}
	if alertMsg.UsableCriticalAlert == nil || !*alertMsg.UsableCriticalAlert {
		t.Fatalf("expected usable_critical_alert=true for critical account alert: %+v", alertMsg)
	}
	if !strings.Contains(alertMsg.Content, "账号 p1 凭据失效") || !strings.Contains(alertMsg.Content, "invalid api key") {
		t.Fatalf("unexpected alert content: %s", alertMsg.Content)
	}

	// 2. Upstream recovers to 200 -> recovery notification sent with critical=nil.
	upstreamStatus.Store(http.StatusOK)
	status, _ = post(t, srv.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status on recovery = %d, want 200", status)
	}
	recov := notify.next(t)
	if recov.UsableCriticalAlert != nil {
		t.Fatalf("recovery must omit usable_critical_alert: %+v", recov)
	}
	if !strings.Contains(recov.Content, "已恢复") || !strings.Contains(recov.Content, "p1") {
		t.Fatalf("unexpected recovery content: %s", recov.Content)
	}
	if notify.auths.Load() != 1 {
		t.Fatalf("auth calls = %d, want 1 (JWT cached across alert + recovery)", notify.auths.Load())
	}
}

func TestAlerts_CircuitOpenRouteExhaustedAndProxyUnreachableE2E(t *testing.T) {
	notify := newMockNotifyService(t)

	var failUpstream atomic.Bool
	failUpstream.Store(true)
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if failUpstream.Load() {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`upstream down`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	})

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"p1": {OpenAIBaseURL: up.srv.URL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m1": {{Provider: "p1", Model: "m1", Priority: 1}},
		},
		Scheduling: configdomain.Scheduling{
			CircuitThreshold: 2,
			CircuitPersist:   "0",
			CircuitCooldown:  "10m",
			RetryWait:        "0",
		},
	}
	p := newTestProxy(t, cfg)
	saveTestAlertStore(t, p.resolvedAlertStorePath(), configdomain.AlertConfig{
		Enabled:                 true,
		BaseURL:                 notify.srv.URL,
		ClientID:                "model-proxy-test",
		ClientSecret:            "test-alert-secret",
		ProxyURL:                "off",
		RouteExhaustedThreshold: 2,
		RouteExhaustedWindow:    "5m",
		Targets:                 []configdomain.AlertTarget{{Type: "group", GroupID: "ops-group"}},
	})
	p.initAlerts(cfg)

	srv := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer srv.Close()

	// Two consecutive 502s trip circuit_threshold=2 AND route_exhausted_threshold=2.
	for i := 0; i < 2; i++ {
		st, _ := post(t, srv.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`)
		if st != http.StatusBadGateway {
			t.Fatalf("req %d status = %d, want 502", i, st)
		}
	}
	m1 := notify.next(t)
	m2 := notify.next(t)
	joined := m1.Content + "\n---\n" + m2.Content
	if !strings.Contains(joined, "Provider p1 熔断开启") || !strings.Contains(joined, "路由 m1 全部候选不可用") {
		t.Fatalf("expected circuit_open and route_exhausted alerts, got:\n%s", joined)
	}
	if m1.Target.Type != "group" || m1.Target.GroupID != "ops-group" {
		t.Fatalf("unexpected group target: %+v", m1.Target)
	}

	// Unfreeze + upstream healthy -> 200 triggers BOTH circuit recovery and route recovery.
	p.resetHealth("p1")
	failUpstream.Store(false)
	st, _ := post(t, srv.URL+"/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"ping"}]}`)
	if st != http.StatusOK {
		t.Fatalf("recovery status = %d, want 200", st)
	}
	r1 := notify.next(t)
	r2 := notify.next(t)
	recJoined := r1.Content + "\n---\n" + r2.Content
	if !strings.Contains(recJoined, "熔断开启") || !strings.Contains(recJoined, "路由 m1 全部候选不可用") {
		t.Fatalf("expected both circuit and route recoveries, got:\n%s", recJoined)
	}

	// Direct transport / auth-layer / gateway-refusal hooks.
	p.alertTransportError("p1", `Post "https://api.example.com/v1/chat/completions": proxyconnect tcp: dial tcp 127.0.0.1:7890: connect: connection refused`)
	proxyMsg := notify.next(t)
	if !strings.Contains(proxyMsg.Content, "出站代理不可达") || !strings.Contains(proxyMsg.Content, "127.0.0.1:7890") {
		t.Fatalf("unexpected proxy unreachable alert: %s", proxyMsg.Content)
	}

	p.alertAuthLayerError("aqp", http.StatusUnauthorized, "session expired: please login again")
	authMsg := notify.next(t)
	if !strings.Contains(authMsg.Content, "会话/Token 已过期") {
		t.Fatalf("unexpected auth-layer alert: %s", authMsg.Content)
	}

	p.alertGatewayRefusalOpen("aqp", 10*time.Minute)
	wafMsg := notify.next(t)
	if !strings.Contains(wafMsg.Content, "网关/WAF 拒绝熔断") {
		t.Fatalf("unexpected gateway refusal alert: %s", wafMsg.Content)
	}
}

func TestAlerts_QuotaSyncKeyRefreshAndDiskGuard(t *testing.T) {
	notify := newMockNotifyService(t)

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"aqp":  {OpenAIBaseURL: "https://api.example.com/v1", Provider: testProviderID},
			"step": {OpenAIBaseURL: "https://api.example.com/v1", Provider: testProviderID},
		},
	}
	p := newTestProxy(t, cfg)
	saveTestAlertStore(t, p.resolvedAlertStorePath(), configdomain.AlertConfig{
		Enabled:      true,
		BaseURL:      notify.srv.URL,
		ClientID:     "model-proxy-test",
		ClientSecret: "test-alert-secret",
		ProxyURL:     "off",
		Targets:      []configdomain.AlertTarget{{Type: "single", Email: "ops@example.com"}},
	})
	p.initAlerts(cfg)

	// 1. Quota sync session expired -> account alert; healthy sync -> recovery.
	p.alertQuotaSyncOutcome("aqp", &provider.QuotaSnapshot{Err: "aqp monthly_usage: session expired"})
	m := notify.next(t)
	if !strings.Contains(m.Content, "账号 aqp 会话/Token 已过期") {
		t.Fatalf("unexpected quota sync auth alert: %s", m.Content)
	}
	p.alertQuotaSyncOutcome("aqp", &provider.QuotaSnapshot{Billing: provider.BillingPlan, AsOf: time.Now()})
	rec := notify.next(t)
	if !strings.Contains(rec.Content, "已恢复") || !strings.Contains(rec.Content, "aqp") {
		t.Fatalf("unexpected quota sync recovery: %s", rec.Content)
	}

	// 2. Plan quota exhausted (allowed=false) -> quota alert; restored -> recovery.
	denied := false
	p.alertQuotaSyncOutcome("step", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan,
		AsOf:    time.Now(),
		Allowed: &denied,
		Notes:   []string{"plan quota reached"},
	})
	qm := notify.next(t)
	if !strings.Contains(qm.Content, "套餐配额已耗尽") || !strings.Contains(qm.Content, "allowed=false") {
		t.Fatalf("unexpected quota exhausted alert: %s", qm.Content)
	}
	allowed := true
	p.alertQuotaSyncOutcome("step", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan,
		AsOf:    time.Now(),
		Allowed: &allowed,
	})
	qrec := notify.next(t)
	if !strings.Contains(qrec.Content, "已恢复") || !strings.Contains(qrec.Content, "step") {
		t.Fatalf("unexpected quota recovery: %s", qrec.Content)
	}

	// 3. Key refresh: transient errors fire at streak=3; recovery resolves.
	netErr := errors.New("dial tcp timeout")
	p.alertKeyRefreshFailed("aqp", netErr, 1)
	p.alertKeyRefreshFailed("aqp", netErr, 2)
	p.alertKeyRefreshFailed("aqp", netErr, 3)
	km := notify.next(t)
	if !strings.Contains(km.Content, "Key 自动换新持续失败") {
		t.Fatalf("unexpected key refresh alert: %s", km.Content)
	}
	p.alertKeyRefreshRecovered("aqp")
	krec := notify.next(t)
	if !strings.Contains(krec.Content, "已恢复") || !strings.Contains(krec.Content, "aqp") {
		t.Fatalf("unexpected key refresh recovery: %s", krec.Content)
	}

	// 4. Disk guard: deleted files (Warning) -> escalated to no deletable files (Critical) -> recovered.
	p.alertDiskGuard(requestlog.DiskGuardEvent{
		Dir: "/tmp/reqlog", Prefix: "requests-", Triggered: true,
		RemovedFiles: 2, FreedBytes: 2 << 30, FreeBytes: 40 << 30, TotalBytes: 100 << 30,
	})
	dg1 := notify.next(t)
	if !strings.Contains(dg1.Content, "磁盘空间护栏清理") {
		t.Fatalf("unexpected disk guard warning: %s", dg1.Content)
	}
	p.alertDiskGuard(requestlog.DiskGuardEvent{
		Dir: "/tmp/reqlog", Prefix: "requests-", Triggered: true,
		RemovedFiles: 0, FreeBytes: 5 << 30, TotalBytes: 100 << 30, InFlightCount: 1, InFlightBytes: 1 << 30,
	})
	dg2 := notify.next(t)
	if !strings.Contains(dg2.Content, "无可清理的轮转日志") || !strings.Contains(dg2.Content, "严重告警") {
		t.Fatalf("unexpected disk guard critical escalation: %s", dg2.Content)
	}
	p.alertDiskGuard(requestlog.DiskGuardEvent{
		Dir: "/tmp/reqlog", Prefix: "requests-", Triggered: false,
		FreeBytes: 60 << 30, TotalBytes: 100 << 30,
	})
	dg3 := notify.next(t)
	if !strings.Contains(dg3.Content, "已恢复") {
		t.Fatalf("unexpected disk guard recovery: %s", dg3.Content)
	}
}

func TestAlerts_ReloadHotEnablesFromAlertJSONAndPrunesRemovedProviders(t *testing.T) {
	baseG := testsyn.Goroutines()
	notify := newMockNotifyService(t)

	useStaticProviderPools(t, "p2")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")

	// Start with no alert.json -> alerts inactive.
	initial := &configdomain.Config{
		Listen: "127.0.0.1:15721",
		Providers: map[string]configdomain.Provider{
			"p1": {OpenAIBaseURL: "https://api.example.com/v1", Provider: testProviderID},
		},
	}
	p := newTestProxy(t, initial)
	p.initAlerts(initial)
	if p.alerts.Enabled() {
		t.Fatal("alerts should start disabled when alert.json is absent")
	}

	// Write alert.json and SIGHUP-reload config.yaml (with NO alerts block in config.yaml) -> hot-enables!
	saveTestAlertStore(t, p.resolvedAlertStorePath(), configdomain.AlertConfig{
		Enabled:      true,
		BaseURL:      notify.srv.URL,
		ClientID:     "model-proxy-test",
		ClientSecret: "test-alert-secret",
		ProxyURL:     "off",
		Targets:      []configdomain.AlertTarget{{Type: "single", Email: "ops@example.com"}},
	})
	yamlDoc := "listen: 127.0.0.1:15721\n" +
		"providers:\n" +
		"  p2:\n" +
		"    provider_id: static\n" +
		"    openai_base_url: https://api.example.com/v1\n" +
		"    models: [m1]\n"
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Reload(cfgPath); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !p.alerts.Enabled() {
		t.Fatal("alerts should be enabled after Reload reads alert.json")
	}

	p.alertCredential("p2", "auth", "forward", "HTTP 401 bad key")
	msg := notify.next(t)
	if !strings.Contains(msg.Content, "p2") {
		t.Fatalf("unexpected alert after reload: %s", msg.Content)
	}

	// Corrupt alert.json on reload keeps previous live alert config intact (fail-safe).
	if err := os.WriteFile(p.resolvedAlertStorePath(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Reload(cfgPath); err != nil {
		t.Fatalf("Reload with corrupt alert.json should not fail proxy reload: %v", err)
	}
	if !p.alerts.Enabled() {
		t.Fatal("previous live alert config should remain active when alert.json fails to reload")
	}

	p.Close()
	notify.srv.Close()
	testsyn.LeakCheck(t, baseG, "alerts reload proxy close")
}
