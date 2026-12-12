package app

import (
	"fmt"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/forward"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
	runtimewire "model-proxy/internal/runtime/wirecap"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTargetPlanKeepsProtocolAcrossReload(t *testing.T) {
	useStaticProviderPools(t, "p")
	oldUp := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(oldUp.Close)
	newUp := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(newUp.Close)
	prov := configdomain.Provider{Provider: "static", OpenAIBaseURL: oldUp.URL, Models: []string{"m"}}
	next := prov
	next.OpenAIBaseURL = newUp.URL
	dir := t.TempDir()
	state := filepath.Join(dir, "quota_state.json")
	p := newTestProxyAt(t, &configdomain.Config{Proxy: "off",
		Providers: map[string]configdomain.Provider{"p": prov},
		Routes:    map[string][]configdomain.RouteTarget{"route": {{Provider: "p", Model: "m"}}},
	}, state)
	chat := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Responses: runtimewire.No, Anthropic: runtimewire.No}
	responses := runtimewire.ModelProtocols{Chat: runtimewire.No, Responses: runtimewire.Yes, Anthropic: runtimewire.No}
	p.modelCaps.Put("p", providerbuild.ProtocolConfigFingerprint(prov), "m", chat, time.Now())
	old := p.SnapshotRuntime()
	targets := old.ExpandedRoutes["route"]
	if len(targets) != 1 {
		t.Fatalf("expanded route has %d targets, want one", len(targets))
	}
	check := func(snap RuntimeSnapshot, model, base, proto string) {
		t.Helper()
		target := targets[0]
		target.Model = model
		plan, err := forward.PlanTarget(forward.TargetPlanInput{Runtime: snap, Target: target, ClientProto: "anthropic", ClientPath: "/v1/messages"})
		if err != nil {
			t.Fatal(err)
		}
		if plan.BaseURL() != base || string(plan.BackendProtocol()) != proto {
			t.Errorf("generation %d model %q: base %q protocol %q, want %q %q", snap.Generation, model, plan.BaseURL(), plan.BackendProtocol(), base, proto)
		}
	}
	check(old, "m", oldUp.URL, "openai")
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("proxy: off\nproviders:\n  p: {provider_id: static, openai_base_url: %s, models: [m]}\n", newUp.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runtimewire.SaveModelCapsFile(runtimewire.ModelCapsPath(state), map[string]runtimewire.ProviderModelCaps{"p": {
		Fingerprint: providerbuild.ProtocolConfigFingerprint(next), Models: map[string]runtimewire.ModelProtocols{"m": responses},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := reloadWithFixtures(t, p, cfgPath); err != nil {
		t.Fatal(err)
	}
	fresh := p.SnapshotRuntime()
	if fresh.Generation == old.Generation {
		t.Fatal("reload did not advance the generation")
	}
	check(fresh, "m", newUp.URL, "responses")
	check(old, "m", oldUp.URL, "openai")
	// A late 404 at the old endpoint must leave the current generation's verdict intact.
	proxyState{proxy: p, snapshot: old}.NoteWireResponsesMiss(configdomain.RouteTarget{Provider: targets[0].Provider, Model: "m"})
	check(p.SnapshotRuntime(), "m", newUp.URL, "responses")
}

// ---- target_attempt_test.go ----

// TestNewTargetAttemptOnlyGroupsPreparedInputs moved to internal/forward
// (attempt_test.go) with the newTargetAttempt factory it exercises.

// ---- dispatch_context_test.go ----

func TestRuntimeSnapshotKeepsOneReloadGeneration(t *testing.T) {
	p := newTestProxy(t, &configdomain.Config{
		Providers: map[string]configdomain.Provider{"old": {Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"m": {{Provider: "old", Model: "old-model"}}},
	})
	p.catalog = catalog.New(nil)

	snapshot := p.SnapshotRuntime()
	if snapshot.Cfg != p.cfg ||
		snapshot.Generation != p.configGeneration.Load() ||
		snapshot.Providers["old"] == nil ||
		len(snapshot.ExpandedRoutes["m"]) != 1 ||
		snapshot.Catalog != p.catalog {
		t.Fatalf("incomplete runtime snapshot: %+v", snapshot)
	}

	newCfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"new": {Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{"m": {{Provider: "new", Model: "new-model"}}},
	}
	p.mu.Lock()
	p.cfg = newCfg
	p.providers = map[string]provider.Provider{}
	p.expandedRoutes = newCfg.Routes
	p.configGeneration.Add(1)
	p.mu.Unlock()

	if snapshot.Cfg.Providers["old"].Provider != testProviderID ||
		snapshot.ExpandedRoutes["m"][0].Provider != "old" ||
		snapshot.Generation == p.configGeneration.Load() {
		t.Fatalf("captured snapshot changed across reload swap: %+v", snapshot)
	}
}
