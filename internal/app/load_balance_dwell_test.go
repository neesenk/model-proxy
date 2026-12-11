// load_balance_dwell_test.go — composition coverage for the per-strategy
// dwell: the app's ScheduleInput resolves each binding's horizon by its
// route's strategy, so a load_balance session idle beyond sticky_dwell still
// keeps its slot, and the schedule projection counts it as live.
package app

import (
	"encoding/json"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	runtimestate "model-proxy/internal/runtime"
)

// loadBalanceDwellProxy builds a load_balance route over three providers with
// quota dwell 1m and load_balance dwell 30m.
func loadBalanceDwellProxy(t *testing.T) (*Proxy, *configdomain.Config) {
	t.Helper()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {Provider: testProviderID, OpenAIBaseURL: "https://a.test"},
			"b": {Provider: testProviderID, OpenAIBaseURL: "https://b.test"},
			"c": {Provider: testProviderID, OpenAIBaseURL: "https://c.test"},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m": {{Provider: "a", Model: "m"}, {Provider: "b", Model: "m"}, {Provider: "c", Model: "m"}},
		},
		RouteStrategies: map[string]string{"m": configdomain.RouteStrategyLoadBalance},
		Scheduling:      configdomain.Scheduling{StickyDwell: "1m", LoadBalanceDwell: "30m"},
	}
	return newTestProxy(t, cfg), cfg
}

// TestScheduleKeepsLoadBalanceSessionWithinOwnDwell: a session idle for 5m —
// past sticky_dwell (1m), inside load_balance_dwell (30m) — still finds its
// parked slot (source sticky). Before the fix one dwell served both
// strategies and the session was re-rotated on its first pause.
func TestScheduleKeepsLoadBalanceSessionWithinOwnDwell(t *testing.T) {
	p, cfg := loadBalanceDwellProxy(t)
	p.mu.RLock()
	parentOf, expanded, routeKeys, generation := p.parentOf, p.expandedRoutes, p.routeKeys, p.runtimeState.Dashboard(time.Now()).Generation
	p.mu.RUnlock()

	_, source, _ := p.schedule(cfg, parentOf, "m", "s1", false, expanded["m"], routeKeys, generation)
	if source != runtimestate.ScheduleSourceLoadBalance {
		t.Fatalf("fresh session source = %q, want a rotation assignment", source)
	}
	key := runtimestate.StickyKey("s1", "m")
	parked, _ := p.runtimeState.Sticky(key)

	// Five idle minutes: the binding's stamp is aged directly (no sleeping).
	p.runtimeState.SetSticky(key, runtimestate.Sticky{Provider: parked.Provider, Since: time.Now().Add(-5 * time.Minute)}, generation)
	ordered, source, stickyTo := p.schedule(cfg, parentOf, "m", "s1", false, expanded["m"], routeKeys, generation)
	if source != runtimestate.ScheduleSourceSticky || len(ordered) == 0 || ordered[0].Provider != parked.Provider || stickyTo != parked.Provider {
		t.Fatalf("session idle 5m: source %q head %+v sticky %q, want the parked slot %q (sticky)", source, ordered, stickyTo, parked.Provider)
	}
}

// TestScheduleStatusCountsLoadBalanceSessionsByOwnDwell: the schedule
// projection's live-session count follows the route's own dwell — the same
// 5m-idle load_balance session counts as live (30m) where a quota session
// would have lapsed (1m).
func TestScheduleStatusCountsLoadBalanceSessionsByOwnDwell(t *testing.T) {
	p, cfg := loadBalanceDwellProxy(t)
	now := time.Now()
	p.mu.RLock()
	parentOf, expanded, poolIndex := p.parentOf, p.expandedRoutes, p.poolIndex
	generation := p.runtimeState.Dashboard(now).Generation
	p.mu.RUnlock()
	p.runtimeState.SetSticky(runtimestate.StickyKey("s1", "m"), runtimestate.Sticky{Provider: "a", Since: now.Add(-5 * time.Minute)}, generation)
	snapshot := p.runtimeState.Dashboard(now)

	var payload struct {
		Models map[string]struct {
			Strategy       string `json:"strategy"`
			StickySessions int    `json:"sticky_sessions"`
		} `json:"models"`
	}
	if err := json.Unmarshal(scheduleStatusFromSnapshot(cfg, expanded, parentOf, poolIndex, snapshot, nil, 3*cfg.Scheduling.PollInterval(), now), &payload); err != nil {
		t.Fatalf("decode schedule: %v", err)
	}
	if got := payload.Models["m"]; got.StickySessions != 1 {
		t.Fatalf("load_balance route with one session idle 5m reports sticky_sessions = %d (strategy %q), want 1", got.StickySessions, got.Strategy)
	}
}
