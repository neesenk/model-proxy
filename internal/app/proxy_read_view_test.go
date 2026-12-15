package app

import (
	"encoding/json"
	"fmt"
	configdomain "model-proxy/internal/config"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
	runtimestate "model-proxy/internal/runtime"
	runtimewire "model-proxy/internal/runtime/wirecap"
	"model-proxy/internal/web"
)

func TestAdminServiceReturnsDetachedSnapshots(t *testing.T) {
	p := newTestProxy(t, &configdomain.Config{
		Listen: "127.0.0.1:1234",
		Providers: map[string]configdomain.Provider{
			"up": {Provider: testProviderID, OpenAIBaseURL: "https://example.test"},
		},
	})
	p.routeWarnings = []string{"warning-one"}
	p.recordModelFailure("up", "m", configdomain.Scheduling{ModelLockout: "1h"}, 0)

	ports := p.adminPorts(func() string { return "" }, nil, nil)
	service := web.NewAdminService(ports)
	dashboard := service.Dashboard(time.Now())
	dashboard.Warnings[0] = "changed"

	p.mu.RLock()
	warning := p.routeWarnings[0]
	p.mu.RUnlock()
	if warning != "warning-one" {
		t.Fatalf("admin service leaked mutable runtime references: warning=%q", warning)
	}
	if dashboard.Listen != "127.0.0.1:1234" ||
		len(dashboard.ModelLocks["up"]) != 1 {
		t.Fatalf("incomplete dashboard projection: %+v", dashboard)
	}
}

func TestAdminDashboardScheduleUsesCapturedRuntimeSnapshot(t *testing.T) {
	now := time.Date(2026, 7, 29, 18, 0, 0, 0, time.UTC)
	p := newTestProxy(t, &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {Provider: testProviderID},
			"b": {Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{"m": {
			{Provider: "a", Model: "m", Priority: 1},
			{Provider: "b", Model: "m", Priority: 1},
		}},
	})
	p.runtimeState.SetQuota("a", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan,
		AsOf:    now,
	}, 1)
	p.runtimeState.SetQuota("b", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan,
		AsOf:    now,
	}, 1)
	p.runtimeState.SetPin("m", runtimestate.Pin{Provider: "a"})

	p.mu.RLock()
	cfg := p.cfg
	expanded := p.expandedRoutes
	parentOf := p.parentOf
	poolIndex := p.poolIndex
	captured := p.runtimeState.Dashboard(now)
	p.mu.RUnlock()

	// Change the live Manager after capture. A schedule derived from captured
	// must retain pin a; a fresh dashboard must observe pin b.
	p.runtimeState.ClearPin("m")
	p.runtimeState.SetPin("m", runtimestate.Pin{Provider: "b"})

	type schedulePayload struct {
		Models map[string]struct {
			First string `json:"first"`
			Pin   string `json:"pin"`
		} `json:"models"`
	}
	decode := func(data []byte) schedulePayload {
		t.Helper()
		var payload schedulePayload
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("decode schedule: %v: %s", err, data)
		}
		return payload
	}

	old := decode(scheduleStatusFromSnapshot(
		cfg,
		expanded,
		parentOf,
		poolIndex,
		captured,
		nil,
		3*cfg.Scheduling.PollInterval(),
		now,
	))
	if got := old.Models["m"]; got.First != "a" || got.Pin != "a" {
		t.Fatalf("captured schedule mixed live state: %+v", got)
	}

	service := web.NewAdminService(p.adminPorts(func() string { return "" }, nil, nil))
	fresh := decode(service.Dashboard(now).Schedule)
	if got := fresh.Models["m"]; got.First != "b" || got.Pin != "b" {
		t.Fatalf("fresh schedule did not observe current state: %+v", got)
	}
}

// TestScheduleStatusAnnotatesRouteStrategy: the schedule projection surfaces
// a route's declared scheduling strategy, and the production app scheduling
// seam (config → scheduleInput → DecideOrder) actually rotates load_balance
// routes across committed schedules.
func TestScheduleStatusAnnotatesRouteStrategy(t *testing.T) {
	now := time.Date(2026, 7, 29, 18, 0, 0, 0, time.UTC)
	p := newTestProxy(t, &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"a": {Provider: testProviderID, OpenAIBaseURL: "https://a.test"},
			"b": {Provider: testProviderID, OpenAIBaseURL: "https://b.test"},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m": {{Provider: "a", Model: "m"}, {Provider: "b", Model: "m"}},
		},
		RouteStrategies: map[string]string{"m": configdomain.RouteStrategyLoadBalance},
	})

	p.mu.RLock()
	cfg := p.cfg
	expanded := p.expandedRoutes
	parentOf := p.parentOf
	poolIndex := p.poolIndex
	snapshot := p.runtimeState.Dashboard(now)
	p.mu.RUnlock()

	type schedulePayload struct {
		Models map[string]struct {
			First    string `json:"first"`
			Strategy string `json:"strategy"`
		} `json:"models"`
	}
	var payload schedulePayload
	if err := json.Unmarshal(
		scheduleStatusFromSnapshot(cfg, expanded, parentOf, poolIndex, snapshot, nil, 3*cfg.Scheduling.PollInterval(), now),
		&payload,
	); err != nil {
		t.Fatalf("decode schedule: %v", err)
	}
	if got := payload.Models["m"]; got.Strategy != configdomain.RouteStrategyLoadBalance {
		t.Fatalf("strategy annotation = %q, want %q", got.Strategy, configdomain.RouteStrategyLoadBalance)
	}

	targets := expanded["m"]
	first, _, _ := p.decideOrder(cfg, parentOf, "m", "", targets, now, true, false, p.routeKeys, snapshot.Generation)
	second, _, _ := p.decideOrder(cfg, parentOf, "m", "", targets, now, true, false, p.routeKeys, snapshot.Generation)
	if len(first) == 0 || len(second) == 0 {
		t.Fatalf("empty schedule: first=%v second=%v", first, second)
	}
	if first[0].Provider == second[0].Provider {
		t.Fatalf("load_balance route did not rotate across commits: %s twice", first[0].Provider)
	}

	// Session affinity through the production schedule path: the first
	// request assigns + commits sticky; the second request of the SAME
	// session keeps the parked provider (prompt cache), while the counter
	// keeps advancing for other sessions.
	sessionFirst, _, _ := p.schedule(cfg, parentOf, "m", "s1", false, targets, p.routeKeys, snapshot.Generation)
	if len(sessionFirst) == 0 || sessionFirst[0].Provider != first[0].Provider {
		t.Fatalf("session first schedule = %v, want head %q (rotation continues)", sessionFirst, first[0].Provider)
	}
	if parked, ok := p.runtimeState.Sticky(runtimestate.StickyKey("s1", "m")); !ok || parked.Provider != sessionFirst[0].Provider {
		t.Fatalf("sticky after session schedule = %+v (ok=%v), want %q", parked, ok, sessionFirst[0].Provider)
	}
	sessionSecond, _, _ := p.schedule(cfg, parentOf, "m", "s1", false, targets, p.routeKeys, snapshot.Generation)
	if len(sessionSecond) == 0 || sessionSecond[0].Provider != sessionFirst[0].Provider {
		t.Fatalf("session second schedule = %v, want parked %q (affinity)", sessionSecond, sessionFirst[0].Provider)
	}
	other, _, _ := p.schedule(cfg, parentOf, "m", "s2", false, targets, p.routeKeys, snapshot.Generation)
	if len(other) == 0 || other[0].Provider == sessionFirst[0].Provider {
		t.Fatalf("new session schedule = %v, want a different slot than %q", other, sessionFirst[0].Provider)
	}
}

// TestAdminModelCapsPortProjectsDetachedSnapshot: the ModelCapsSnapshot port
// reads the process-lifetime ModelStore (its own leaf lock, no p.mu) and
// returns a detached deep copy the admin projection can map freely.
func TestAdminModelCapsPortProjectsDetachedSnapshot(t *testing.T) {
	probed := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	p := newTestProxy(t, &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up": {Provider: testProviderID, OpenAIBaseURL: "https://example.test", Models: []string{"m1"}},
		},
	})

	// Empty store → empty, non-nil map (JSON {"providers":{}} downstream).
	ports := p.adminPorts(func() string { return "" }, nil, nil)
	if snapshot := ports.ModelCapsSnapshot(); snapshot == nil || len(snapshot) != 0 {
		t.Fatalf("empty store snapshot = %+v", snapshot)
	}

	p.modelCaps.Put("up", "0123456789abcdef", "m1",
		runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.Unknown}, probed)

	snapshot := ports.ModelCapsSnapshot()
	caps, ok := snapshot["up"]
	if !ok || caps.Fingerprint != "0123456789abcdef" || !caps.ProbedAt.Equal(probed) {
		t.Fatalf("snapshot[up] = %+v", caps)
	}
	if mp := caps.Models["m1"]; mp.Chat != runtimewire.Yes || mp.Anthropic != runtimewire.No || mp.Responses != runtimewire.Unknown {
		t.Errorf("snapshot matrix = %+v, want yes/no/unknown", mp)
	}

	// The projection must be detached: mutating it cannot touch the store.
	caps.Models["m1"] = runtimewire.ModelProtocols{Chat: runtimewire.No, Anthropic: runtimewire.No, Responses: runtimewire.No}
	snapshot["up"] = caps
	delete(snapshot, "up")
	mp, ok := p.modelCaps.Get("up", "m1")
	if !ok || mp.Chat != runtimewire.Yes || mp.Anthropic != runtimewire.No {
		t.Fatalf("port snapshot aliased the store: %+v ok=%v", mp, ok)
	}

	// The admin read method maps the same port to verdict strings.
	document := web.NewAdminService(ports).ModelsDocument()
	if got := document.Providers["up"].Models["m1"]; got.Chat != "yes" || got.Anthropic != "no" || got.Responses != "unknown" {
		t.Errorf("ModelsDocument = %+v, want yes/no/unknown strings", got)
	}
}

// ModelCapsReplace accepts the captured fingerprint while it still matches,
// replaces the matrix wholesale and preserves the fingerprint for boot restore.
func TestAdminModelCapsReplacePortStampsCurrentFingerprint(t *testing.T) {
	p := newTestProxy(t, &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up": {Provider: testProviderID, OpenAIBaseURL: "https://example.test", Models: []string{"m1"}},
		},
	})
	p.modelCaps.Put("up", "stale", "old-m",
		runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.No}, time.Now())

	ports := p.adminPorts(func() string { return "" }, nil, nil)
	ports.ModelCapsReplace("up", ports.ModelRefreshRuntime("up").Fingerprint, map[string]runtimewire.ModelProtocols{
		"m1": {Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.Yes},
	})

	if _, ok := p.modelCaps.Get("up", "old-m"); ok {
		t.Error("replaced entry kept a model absent from the fresh matrix")
	}
	if mp, ok := p.modelCaps.Get("up", "m1"); !ok || mp.Responses != runtimewire.Yes {
		t.Errorf("replaced matrix m1 = %+v ok=%v", mp, ok)
	}
	wantFP := providerbuild.ProtocolConfigFingerprint(p.cfg.Providers["up"])
	if fp, _ := p.modelCaps.ProviderFingerprint("up"); fp != wantFP {
		t.Errorf("fingerprint = %q, want the current generation's %q", fp, wantFP)
	}
	// Unknown providers are dropped, not created.
	ports.ModelCapsReplace("ghost", "unused", map[string]runtimewire.ModelProtocols{"m": {Chat: runtimewire.Yes}})
	if _, ok := p.modelCaps.Get("ghost", "m"); ok {
		t.Error("ModelCapsReplace created an entry for an unconfigured provider")
	}
}

// ModelRefreshRuntime captures the named provider's impl, falling back to the
// credential pool's first virtual for pooled parents.
func TestAdminProviderImplPortResolvesPoolFallback(t *testing.T) {
	p := newTestProxy(t, &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up": {Provider: testProviderID, OpenAIBaseURL: "https://example.test", Models: []string{"m1"}},
		},
	})
	direct := &testProv{key: "direct"}
	virtual := &testProv{key: "pool"}
	p.providers["solo"] = direct
	// A pooled parent has NO direct impl — only virtuals (production shape).
	p.providers["pooled#a1"] = virtual
	p.poolIndex["pooled"] = []string{"pooled#a1"}

	ports := p.adminPorts(func() string { return "" }, nil, nil)
	if got := ports.ModelRefreshRuntime("solo").Provider; got != direct {
		t.Errorf("ProviderImpl(solo) = %v, want the direct impl", got)
	}
	if got := ports.ModelRefreshRuntime("pooled").Provider; got != virtual {
		t.Errorf("ProviderImpl(pooled) = %v, want the pool's first virtual", got)
	}
	if got := ports.ModelRefreshRuntime("ghost").Provider; got != nil {
		t.Errorf("ProviderImpl(ghost) = %v, want nil", got)
	}
}

func TestAdminModelRefreshRejectsPreReloadFingerprint(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) }))
	defer up.Close()
	t.Setenv("MP_MODELSDEV_URL", up.URL)
	file := filepath.Join(t.TempDir(), "config.yaml")
	write := func(base string) *configdomain.Config {
		t.Helper()
		text := fmt.Sprintf("listen: 127.0.0.1:0\nproviders:\n  up: {provider_id: zhipu, openai_base_url: %s, models: [m]}\n", base)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := configdomain.LoadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	p := newTestProxy(t, write(up.URL+"/old"))
	ports := p.adminPorts(func() string { return file }, nil, nil)
	captured := ports.ModelRefreshRuntime("up")
	write(up.URL + "/new")
	if err := reloadWithFixtures(t, p, file); err != nil {
		t.Fatal(err)
	}
	if captured.Config.Providers["up"].OpenAIBaseURL != up.URL+"/old" {
		t.Fatal("captured config mutated on reload")
	}
	matrix := map[string]runtimewire.ModelProtocols{"m": {Chat: runtimewire.Yes, Responses: runtimewire.No}}
	if ports.ModelCapsReplace("up", captured.Fingerprint, matrix) {
		t.Fatal("accepted old endpoint verdicts")
	}
	if _, ok := p.modelCaps.Get("up", "m"); ok {
		t.Fatal("old matrix reached current store")
	}
	fresh := ports.ModelRefreshRuntime("up")
	if fresh.Fingerprint == captured.Fingerprint || !ports.ModelCapsReplace("up", fresh.Fingerprint, matrix) {
		t.Fatal("fresh endpoint verdicts rejected")
	}
	got, ok := p.modelCaps.Get("up", "m")
	if !ok || got != matrix["m"] {
		t.Fatalf("fresh matrix = %+v, present=%v", got, ok)
	}
}

// TestAdminModelRefreshStoredModelCapsFingerprint: ModelRefreshRuntime captures
// StoredModelCaps and Upstream as a single fingerprint-scoped snapshot — a
// matching fingerprint serves the cached verdicts, a later store mutation does
// not bleed into the captured snapshot, and a base-URL reload (new fingerprint)
// invalidates the cached verdicts immediately.
func TestAdminModelRefreshStoredModelCapsFingerprint(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) }))
	defer up.Close()
	t.Setenv("MP_MODELSDEV_URL", up.URL)
	file := filepath.Join(t.TempDir(), "config.yaml")
	write := func(base string) *configdomain.Config {
		t.Helper()
		text := fmt.Sprintf("listen: 127.0.0.1:0\nproviders:\n  up: {provider_id: zhipu, openai_base_url: %s, models: [m]}\n", base)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := configdomain.LoadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	p := newTestProxy(t, write(up.URL+"/v1"))
	ports := p.adminPorts(func() string { return file }, nil, nil)
	fp := ports.ModelRefreshRuntime("up").Fingerprint
	wantMP := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.No}
	p.modelCaps.Put("up", fp, "m", wantMP, time.Now())
	p.modelCaps.ReplaceUpstream("up", fp, map[string]runtimewire.ModelUpstream{
		"m": {Present: true, Callable: true},
	})

	snap := ports.ModelRefreshRuntime("up")
	if got, ok := snap.StoredModelCaps("m"); !ok || got != wantMP {
		t.Fatalf("captured StoredModelCaps(m) = (%+v, %v), want (%+v, true)", got, ok, wantMP)
	}
	if !snap.Upstream["m"].Callable {
		t.Fatalf("captured Upstream[m] = %+v, want Callable=true", snap.Upstream["m"])
	}

	// Mutating the live store after capture must not bleed into the snapshot.
	p.modelCaps.Put("up", fp, "m", runtimewire.ModelProtocols{Chat: runtimewire.No, Anthropic: runtimewire.No, Responses: runtimewire.No}, time.Now())
	if got, ok := snap.StoredModelCaps("m"); !ok || got != wantMP {
		t.Fatalf("live store mutation bled into captured snapshot: (%+v, %v), want (%+v, true)", got, ok, wantMP)
	}

	// Changing the endpoint base URL changes the fingerprint and invalidates
	// both StoredModelCaps and Upstream for the next refresh capture.
	write(up.URL + "/v2")
	if err := reloadWithFixtures(t, p, file); err != nil {
		t.Fatal(err)
	}
	after := ports.ModelRefreshRuntime("up")
	if after.Fingerprint == fp {
		t.Fatal("expected a new fingerprint after base URL change")
	}
	if got, ok := after.StoredModelCaps("m"); ok {
		t.Fatalf("stale-fingerprint StoredModelCaps(m) = (%+v, true), want miss", got)
	}
	if len(after.Upstream) != 0 {
		t.Fatalf("stale-fingerprint Upstream = %+v, want empty", after.Upstream)
	}
}
