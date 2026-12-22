package alert

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
)

const (
	defaultQueueCapacity = 128
	routeKeyPrefix       = "route_exhausted:"
)

type activeIncident struct {
	category Category
	kind     string
	severity Severity
	provider string
	subject  string
	title    string
	openedAt time.Time
	lastSent time.Time
	hitCount int
	sources  map[string]bool
}

type dispatchItem struct {
	content  string
	critical bool
	targets  []configdomain.AlertTarget
	globalCA bool
	sender   senderFunc
}

type senderFunc func(ctx context.Context, target configdomain.AlertTarget, content string, critical bool) error

// Manager owns operational alert deduplication, cooldown suppression, recovery
// tracking, and bounded asynchronous delivery to notification-service.
//
// Thread safety & hot-path discipline:
//   - Fire/Resolve never perform HTTP I/O; they enqueue into a bounded channel.
//   - Resolve/ResolveRoute short-circuit on an atomic counter when no incident
//     is active, costing zero locks or allocations on healthy traffic.
//   - Run(stop) is owned by Proxy.lifecycle; closing stop cancels any in-flight
//     HTTP send so an unreachable notification server can never stall shutdown.
type Manager struct {
	mu           sync.Mutex
	cfg          configdomain.AlertConfig
	instance     string
	client       *Client
	clientSig    string
	customSender senderFunc
	now          func() time.Time

	active      map[string]*activeIncident
	route502s   map[string][]time.Time
	queue       chan dispatchItem
	dropped     atomic.Uint64
	activeCount atomic.Int64
	routeActive atomic.Int64
}

// NewManager constructs an alert Manager with the initial AlertConfig loaded
// from ~/.model-proxy/alert.json. Call Run(stop) under the application
// lifecycle to start async delivery.
func NewManager(cfg configdomain.AlertConfig, instance string) *Manager {
	m := &Manager{
		active:    make(map[string]*activeIncident),
		route502s: make(map[string][]time.Time),
		queue:     make(chan dispatchItem, defaultQueueCapacity),
		now:       time.Now,
	}
	m.Update(cfg, instance)
	return m
}

// Update atomically applies a reloaded AlertConfig.
func (m *Manager) Update(cfg configdomain.AlertConfig, instance string) {
	if m == nil {
		return
	}
	secret := cfg.ResolvedClientSecret()
	sig := fmt.Sprintf("%s|%s|%s|%s|%s|%s",
		cfg.BaseURL, cfg.ClientID, secret, cfg.ResolvedSubject(),
		cfg.ProxyURL, cfg.TimeoutDuration(),
	)

	m.mu.Lock()
	m.cfg = cfg
	if instance != "" {
		m.instance = instance
	}
	if sig != m.clientSig {
		m.clientSig = sig
		if cfg.BaseURL != "" && cfg.ClientID != "" && secret != "" {
			m.client = NewClient(cfg)
		} else {
			m.client = nil
		}
	}
	m.mu.Unlock()
}

// Enabled reports whether alerting is configured and ready to deliver.
func (m *Manager) Enabled() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readyLocked()
}

func (m *Manager) readyLocked() bool {
	if !m.cfg.Enabled || len(m.cfg.Targets) == 0 {
		return false
	}
	return m.customSender != nil || (m.client != nil && m.client.Ready())
}

func (m *Manager) ruleEnabledLocked(cat Category) bool {
	switch cat {
	case CategoryAccount:
		return m.cfg.Rules.AccountEnabled()
	case CategoryNetwork:
		return m.cfg.Rules.NetworkEnabled()
	case CategoryQuota:
		return m.cfg.Rules.QuotaEnabled()
	case CategoryDiskGuard:
		return m.cfg.Rules.DiskGuardEnabled()
	default:
		return true
	}
}

// Run processes queued notifications until stop is closed. An in-flight HTTP
// call is canceled immediately when stop closes so daemon shutdown is bounded.
func (m *Manager) Run(stop <-chan struct{}) {
	if m == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	for {
		select {
		case <-stop:
			return
		case item := <-m.queue:
			m.deliver(ctx, item)
		}
	}
}

func (m *Manager) deliver(ctx context.Context, item dispatchItem) {
	if item.sender == nil {
		return
	}
	for _, target := range item.targets {
		if ctx.Err() != nil {
			return
		}
		useCritical := item.critical && targetCritical(target, item.globalCA)
		if err := item.sender(ctx, target, item.content, useCritical); err != nil {
			if ctx.Err() != nil {
				return
			}
			logx.Warnf("[alerts] notify %s failed: %v", targetLabel(target), err)
		}
	}
}

func targetCritical(t configdomain.AlertTarget, globalDefault bool) bool {
	if t.EffectiveType() != "single" {
		return false
	}
	if t.UsableCriticalAlert != nil {
		return *t.UsableCriticalAlert
	}
	return globalDefault
}

func targetLabel(t configdomain.AlertTarget) string {
	switch t.EffectiveType() {
	case "group":
		return "group:" + t.GroupID
	case "single":
		if t.EmployeeCode != "" {
			return "single:" + t.EmployeeCode
		}
		return "single:" + t.Email
	default:
		return "unknown"
	}
}

// Fire records an operational incident and enqueues a notification when it is
// new, escalated in severity, or past its repeat cooldown window.
func (m *Manager) Fire(ev Event) {
	if m == nil || ev.Key == "" {
		return
	}
	now := m.nowTime()

	m.mu.Lock()
	if !m.readyLocked() || !m.ruleEnabledLocked(ev.Category) {
		m.mu.Unlock()
		return
	}
	source := ev.Source
	if source == "" {
		source = "default"
	}
	inc, exists := m.active[ev.Key]
	shouldSend := false
	if !exists {
		inc = &activeIncident{
			category: ev.Category,
			kind:     ev.Kind,
			severity: ev.Severity,
			provider: ev.Provider,
			subject:  ev.Subject,
			title:    ev.Title,
			openedAt: now,
			lastSent: now,
			hitCount: 1,
			sources:  map[string]bool{source: true},
		}
		m.active[ev.Key] = inc
		m.activeCount.Add(1)
		shouldSend = true
	} else {
		inc.hitCount++
		inc.sources[source] = true
		if ev.Title != "" {
			inc.title = ev.Title
		}
		if ev.Kind != "" {
			inc.kind = ev.Kind
		}
		escalated := ev.Severity > inc.severity
		if escalated {
			inc.severity = ev.Severity
		}
		cooldown := m.cfg.CooldownDuration()
		if escalated || (cooldown > 0 && now.Sub(inc.lastSent) >= cooldown) {
			inc.lastSent = now
			shouldSend = true
		}
	}
	if !shouldSend {
		m.mu.Unlock()
		return
	}
	content := FormatAlert(m.instance, ev, now, inc.hitCount, inc.openedAt)
	item := m.buildDispatchLocked(content, ev.Severity == SeverityCritical)
	m.mu.Unlock()

	m.enqueue(item)
}

// Resolve clears source from the active incident identified by key (empty
// source clears the entire incident unconditionally). When no active sources
// remain, the incident closes and — if recovery notifications are enabled — a
// recovery message is enqueued.
func (m *Manager) Resolve(key, source, detail string) {
	if m == nil || key == "" || m.activeCount.Load() == 0 {
		return
	}
	now := m.nowTime()

	m.mu.Lock()
	inc, exists := m.active[key]
	if !exists {
		m.mu.Unlock()
		return
	}
	if source != "" {
		if !inc.sources[source] {
			m.mu.Unlock()
			return
		}
		delete(inc.sources, source)
		if len(inc.sources) > 0 {
			m.mu.Unlock()
			return
		}
	}
	delete(m.active, key)
	m.activeCount.Add(-1)

	if !m.readyLocked() || !m.cfg.Rules.RecoveryEnabled() {
		m.mu.Unlock()
		return
	}
	content := FormatRecovery(m.instance, inc.title, inc.subject, inc.kind, detail, inc.openedAt, now)
	item := m.buildDispatchLocked(content, false)
	m.mu.Unlock()

	m.enqueue(item)
}

// RecordRouteExhausted tracks terminal 502s on exposed in a sliding window and
// fires a critical network alert once the configured threshold is reached.
func (m *Manager) RecordRouteExhausted(exposed string, hops, passes int, lastErr string) {
	if m == nil || exposed == "" {
		return
	}
	now := m.nowTime()

	m.mu.Lock()
	if !m.readyLocked() || !m.cfg.Rules.NetworkEnabled() {
		m.mu.Unlock()
		return
	}
	window := m.cfg.RouteExhaustedWindowDuration()
	threshold := m.cfg.RouteExhaustedThresholdValue()
	cutoff := now.Add(-window)
	prev := m.route502s[exposed]
	kept := prev[:0]
	for _, ts := range prev {
		if !ts.Before(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	if len(prev) == 0 {
		m.routeActive.Add(1)
	}
	m.route502s[exposed] = kept
	count := len(kept)
	m.mu.Unlock()

	if count < threshold {
		return
	}
	m.Fire(Event{
		Category: CategoryNetwork,
		Kind:     "route_exhausted",
		Severity: SeverityCritical,
		Key:      routeKeyPrefix + exposed,
		Source:   "forward",
		Subject:  exposed,
		Title:    fmt.Sprintf("路由 %s 全部候选不可用（终态 502）", exposed),
		Summary:  fmt.Sprintf("%s 内已发生 %d 次全部目标失败（最近一次尝试 %d 跳 / %d 轮）", window, count, hops, passes),
		Detail:   lastErr,
		Action:   "检查上游网络连通性、代理配置及各 provider 熔断/凭据状态",
	})
}

// ResolveRoute clears any accumulated 502 window for exposed and resolves an
// active route_exhausted incident on the first committed 2xx response.
func (m *Manager) ResolveRoute(exposed string) {
	if m == nil || exposed == "" {
		return
	}
	if m.routeActive.Load() == 0 && m.activeCount.Load() == 0 {
		return
	}
	m.mu.Lock()
	if _, ok := m.route502s[exposed]; ok {
		delete(m.route502s, exposed)
		m.routeActive.Add(-1)
	}
	m.mu.Unlock()

	m.Resolve(routeKeyPrefix+exposed, "", "该路由已恢复正常 2xx 响应")
}

// PruneProviders silently removes active incidents for providers/accounts that
// are no longer in the live generation after a reload (no spurious recovery).
func (m *Manager) PruneProviders(liveKeys map[string]bool) {
	if m == nil || m.activeCount.Load() == 0 {
		return
	}
	m.mu.Lock()
	for key, inc := range m.active {
		if inc.provider != "" && !liveKeys[inc.provider] {
			delete(m.active, key)
			m.activeCount.Add(-1)
		}
	}
	m.mu.Unlock()
}

// Dropped returns the number of alerts dropped because the async queue was full.
func (m *Manager) Dropped() uint64 {
	if m == nil {
		return 0
	}
	return m.dropped.Load()
}

func (m *Manager) buildDispatchLocked(content string, critical bool) dispatchItem {
	targets := append([]configdomain.AlertTarget(nil), m.cfg.Targets...)
	sender := m.customSender
	if sender == nil && m.client != nil {
		client := m.client
		sender = client.Send
	}
	return dispatchItem{
		content:  content,
		critical: critical,
		targets:  targets,
		globalCA: m.cfg.CriticalAlert,
		sender:   sender,
	}
}

func (m *Manager) enqueue(item dispatchItem) {
	select {
	case m.queue <- item:
	default:
		n := m.dropped.Add(1)
		if n == 1 || n%100 == 0 {
			logx.Warnf("[alerts] queue full, dropped %d notification(s)", n)
		}
	}
}

func (m *Manager) nowTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}
