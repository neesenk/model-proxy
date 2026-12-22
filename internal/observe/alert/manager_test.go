package alert

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/testsyn"
)

type sentRecord struct {
	target   configdomain.AlertTarget
	content  string
	critical bool
}

func startTestManager(t *testing.T, cfg configdomain.AlertConfig) (*Manager, *time.Time, chan sentRecord) {
	t.Helper()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	sent := make(chan sentRecord, 64)
	m := NewManager(cfg, "test-host (127.0.0.1:15721)")
	m.now = func() time.Time { return now }
	m.mu.Lock()
	m.customSender = func(_ context.Context, target configdomain.AlertTarget, content string, critical bool) error {
		sent <- sentRecord{target: target, content: content, critical: critical}
		return nil
	}
	m.mu.Unlock()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(stop)
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	return m, &now, sent
}

func recvSent(t *testing.T, ch <-chan sentRecord) sentRecord {
	t.Helper()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for alert notification")
		return sentRecord{}
	}
}

func boolPtr(v bool) *bool { return &v }

func TestManagerDedupCooldownEscalationAndRecovery(t *testing.T) {
	cfg := configdomain.AlertConfig{
		Enabled:       true,
		Cooldown:      "30m",
		CriticalAlert: true,
		Targets: []configdomain.AlertTarget{
			{Type: "single", Email: "ops@example.com"},
			{Type: "group", GroupID: "ops-group"},
		},
	}
	m, now, sent := startTestManager(t, cfg)

	ev := Event{
		Category: CategoryAccount,
		Kind:     "auth",
		Severity: SeverityWarning,
		Key:      "account:aqp",
		Source:   "sync",
		Provider: "aqp",
		Subject:  "aqp",
		Title:    "账号 aqp 凭据失效",
		Detail:   "HTTP 401 unauthorized",
	}

	// 1. Initial fire delivers to both targets (non-critical -> critical=false).
	m.Fire(ev)
	r1 := recvSent(t, sent)
	r2 := recvSent(t, sent)
	if r1.target.Email != "ops@example.com" || r1.critical {
		t.Fatalf("r1 = %+v, want single non-critical", r1)
	}
	if r2.target.GroupID != "ops-group" || r2.critical {
		t.Fatalf("r2 = %+v, want group non-critical", r2)
	}
	if !strings.Contains(r1.content, "账号 aqp 凭据失效") {
		t.Fatalf("unexpected content: %s", r1.content)
	}

	// 2. Second source within cooldown does NOT duplicate, but adds source "forward".
	*now = now.Add(5 * time.Minute)
	ev2 := ev
	ev2.Source = "forward"
	m.Fire(ev2)

	// 3. Severity escalation (Warning -> Critical) fires immediately bypassing cooldown,
	// setting critical=true on single target only (never on group).
	*now = now.Add(1 * time.Minute)
	ev3 := ev2
	ev3.Severity = SeverityCritical
	m.Fire(ev3)
	e1 := recvSent(t, sent)
	e2 := recvSent(t, sent)
	if !e1.critical || e2.critical {
		t.Fatalf("escalation critical flags = (%v, %v), want (true, false)", e1.critical, e2.critical)
	}
	if !strings.Contains(e1.content, "严重告警") || !strings.Contains(e1.content, "累计触发 3 次") {
		t.Fatalf("escalation content = %s", e1.content)
	}

	// 4. Cooldown reminder fires once 30m pass.
	*now = now.Add(31 * time.Minute)
	m.Fire(ev3)
	rem1 := recvSent(t, sent)
	_ = recvSent(t, sent)
	if !strings.Contains(rem1.content, "累计触发 4 次") {
		t.Fatalf("reminder content = %s", rem1.content)
	}

	// 5. Resolving only "sync" does NOT resolve because "forward" is still active.
	*now = now.Add(2 * time.Minute)
	m.Resolve("account:aqp", "sync", "sync ok")
	// Resolving "forward" closes the incident and sends recovery with outage duration.
	*now = now.Add(1 * time.Minute)
	m.Resolve("account:aqp", "forward", "2xx ok")
	rec1 := recvSent(t, sent)
	rec2 := recvSent(t, sent)
	if rec1.critical || rec2.critical {
		t.Fatal("recovery notification must never set critical=true")
	}
	if !strings.Contains(rec1.content, "已恢复") || !strings.Contains(rec1.content, "持续时长：40m0s") {
		t.Fatalf("recovery content = %s", rec1.content)
	}
}

func TestManagerRuleTogglesAndPruneProviders(t *testing.T) {
	cfg := configdomain.AlertConfig{
		Enabled: true,
		Targets: []configdomain.AlertTarget{{Type: "single", Email: "ops@example.com"}},
		Rules: configdomain.AlertRulesConfig{
			Quota:    boolPtr(false),
			Recovery: boolPtr(false),
		},
	}
	m, _, sent := startTestManager(t, cfg)

	// Quota rule disabled -> dropped silently.
	m.Fire(Event{Category: CategoryQuota, Kind: "quota_exhausted", Severity: SeverityWarning, Key: "quota:p1", Provider: "p1", Title: "quota"})
	// Account rule enabled -> fires.
	m.Fire(Event{Category: CategoryAccount, Kind: "auth", Severity: SeverityCritical, Key: "account:p1", Provider: "p1", Title: "p1 dead"})
	r := recvSent(t, sent)
	if !strings.Contains(r.content, "p1 dead") {
		t.Fatalf("unexpected alert: %s", r.content)
	}

	// PruneProviders removes p1 silently when p1 leaves config; subsequent Resolve is a no-op.
	m.PruneProviders(map[string]bool{"p2": true})
	if m.activeCount.Load() != 0 {
		t.Fatalf("activeCount = %d after prune, want 0", m.activeCount.Load())
	}

	// Fire p2 and resolve with Recovery=false -> closes active state without sending recovery,
	// so re-firing p2 immediately sends a fresh alert.
	m.Fire(Event{Category: CategoryAccount, Kind: "auth", Severity: SeverityCritical, Key: "account:p2", Provider: "p2", Title: "p2 dead 1"})
	_ = recvSent(t, sent)
	m.Resolve("account:p2", "", "recovered")
	m.Fire(Event{Category: CategoryAccount, Kind: "auth", Severity: SeverityCritical, Key: "account:p2", Provider: "p2", Title: "p2 dead 2"})
	r2 := recvSent(t, sent)
	if !strings.Contains(r2.content, "p2 dead 2") {
		t.Fatalf("expected fresh alert p2 dead 2 (not recovery), got: %s", r2.content)
	}
}

func TestManagerRouteExhaustedSlidingWindowAndRecovery(t *testing.T) {
	cfg := configdomain.AlertConfig{
		Enabled:                 true,
		RouteExhaustedThreshold: 2,
		RouteExhaustedWindow:    "5m",
		Targets:                 []configdomain.AlertTarget{{Type: "single", Email: "ops@example.com"}},
	}
	m, now, sent := startTestManager(t, cfg)

	// 1st 502 alone does not cross threshold=2.
	m.RecordRouteExhausted("claude-sonnet", 3, 1, "dial tcp timeout")
	// 6m later (outside 5m window) another 502 still only has count=1.
	*now = now.Add(6 * time.Minute)
	m.RecordRouteExhausted("claude-sonnet", 3, 1, "dial tcp timeout")
	// 1m later (inside 5m window) count reaches 2 -> alerts!
	*now = now.Add(1 * time.Minute)
	m.RecordRouteExhausted("claude-sonnet", 3, 2, "upstream 503")
	rec := recvSent(t, sent)
	if !strings.Contains(rec.content, "路由 claude-sonnet 全部候选不可用") || !strings.Contains(rec.content, "upstream 503") {
		t.Fatalf("unexpected route_exhausted alert: %s", rec.content)
	}

	// Committed 2xx resolves the route alert.
	*now = now.Add(2 * time.Minute)
	m.ResolveRoute("claude-sonnet")
	recov := recvSent(t, sent)
	if !strings.Contains(recov.content, "已恢复") || !strings.Contains(recov.content, "claude-sonnet") {
		t.Fatalf("unexpected route recovery: %s", recov.content)
	}
}

func TestManagerStopCancelsInFlightAndLeavesNoGoroutines(t *testing.T) {
	baseG := testsyn.Goroutines()

	started := make(chan struct{})
	canceled := make(chan struct{})
	var once sync.Once

	cfg := configdomain.AlertConfig{
		Enabled: true,
		Targets: []configdomain.AlertTarget{{Type: "single", Email: "ops@example.com"}},
	}
	m := NewManager(cfg, "inst")
	m.mu.Lock()
	m.customSender = func(ctx context.Context, _ configdomain.AlertTarget, _ string, _ bool) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		close(canceled)
		return ctx.Err()
	}
	m.mu.Unlock()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(stop)
	}()

	m.Fire(Event{Category: CategoryNetwork, Kind: "circuit_open", Severity: SeverityCritical, Key: "circuit:p1", Title: "open"})
	<-started
	close(stop)
	<-canceled
	<-done

	testsyn.LeakCheck(t, baseG, "alert manager stop")
}

func TestManagerQueueFullDropsWithoutBlocking(t *testing.T) {
	cfg := configdomain.AlertConfig{
		Enabled: true,
		Targets: []configdomain.AlertTarget{{Type: "single", Email: "ops@example.com"}},
	}
	// Do NOT start Run() so queue fills deterministically.
	m := NewManager(cfg, "inst")
	m.mu.Lock()
	m.customSender = func(context.Context, configdomain.AlertTarget, string, bool) error { return nil }
	m.mu.Unlock()

	for i := 0; i < defaultQueueCapacity+10; i++ {
		m.Fire(Event{
			Category: CategoryNetwork,
			Kind:     "test",
			Severity: SeverityWarning,
			Key:      "k-" + string(rune(i+1)),
			Title:    "t",
		})
	}
	if m.Dropped() != 10 {
		t.Fatalf("Dropped = %d, want 10", m.Dropped())
	}
}

func TestManagerHelpersAndNilSafety(t *testing.T) {
	var nilMgr *Manager
	if nilMgr.Enabled() || nilMgr.Dropped() != 0 {
		t.Fatal("nil manager should report disabled and 0 dropped")
	}
	nilMgr.Update(configdomain.AlertConfig{}, "")
	nilMgr.Fire(Event{Key: "k"})
	nilMgr.Resolve("k", "", "")
	nilMgr.RecordRouteExhausted("m1", 1, 1, "")
	nilMgr.ResolveRoute("m1")
	nilMgr.PruneProviders(nil)
	nilMgr.Run(nil)

	if SeverityWarning.String() != "warning" || SeverityCritical.String() != "critical" {
		t.Fatalf("Severity strings = (%q, %q)", SeverityWarning.String(), SeverityCritical.String())
	}
	if !targetCritical(configdomain.AlertTarget{Type: "single", Email: "a@b.com", UsableCriticalAlert: boolPtr(true)}, false) {
		t.Fatal("per-target override true should win over global false")
	}
	if targetCritical(configdomain.AlertTarget{Type: "single", Email: "a@b.com", UsableCriticalAlert: boolPtr(false)}, true) {
		t.Fatal("per-target override false should win over global true")
	}
	if targetLabel(configdomain.AlertTarget{Type: "single", EmployeeCode: "123"}) != "single:123" ||
		targetLabel(configdomain.AlertTarget{Type: "group", GroupID: "g1"}) != "group:g1" ||
		targetLabel(configdomain.AlertTarget{}) != "unknown" {
		t.Fatal("unexpected targetLabel output")
	}
	if got := formatDurationBrief(-time.Second); got != "<1s" {
		t.Fatalf("formatDurationBrief(-1s) = %q", got)
	}
	if got := TruncateUTF8Bytes("abcdef", 2); got != ".." {
		t.Fatalf("TruncateUTF8Bytes(tiny) = %q", got)
	}
	if got := summarizeServiceError(500, []byte("plain gateway error")); !strings.Contains(got, "plain gateway error") {
		t.Fatalf("summarizeServiceError(plain) = %q", got)
	}
	if got := summarizeServiceError(503, nil); got != "HTTP 503" {
		t.Fatalf("summarizeServiceError(empty) = %q", got)
	}
}
