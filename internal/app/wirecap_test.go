package app

import (
	"io"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/providerbuild"
	runtimewire "model-proxy/internal/runtime/wirecap"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWireCap_ProbePassesSerialized pins the single-flight guarantee: a second
// pass dispatched while pass 1 is blocked registers as pending and does not
// send any request until pass 1 finishes.
func TestWireCap_ProbePassesSerialized(t *testing.T) {
	gate := make(chan struct{})
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		hits.Add(1)
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer up.Close()
	var gateOnce sync.Once
	openGate := func() { gateOnce.Do(func() { close(gate) }) }
	defer openGate()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); p.runWireProbePass() }()

	// Wait for pass 1's 3 model legs (chat+anthropic+responses) to arrive and block.
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("pass 1 sent %d requests, want the 3 model legs blocked on the gate", got)
	}

	wg.Add(1)
	go func() { defer wg.Done(); p.runWireProbePass() }()
	deadline2 := time.Now().Add(5 * time.Second)
	for !p.wireProbePending.Load() && time.Now().Before(deadline2) {
		time.Sleep(5 * time.Millisecond)
	}
	if !p.wireProbePending.Load() {
		t.Fatal("pass 2 did not register as the queued follow-up while pass 1 was running")
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("pass 2 sent requests while pass 1 was still running (hits=%d) — passes must serialize", got)
	}

	openGate()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("probe passes did not finish after gate release")
	}
	if got := hits.Load(); got != 6 {
		t.Errorf("total hits = %d, want 6 (2 passes × 3 model legs)", got)
	}
}

// TestWireProbePass_StopCancelsInFlightLegs: shutdown stops the tracker,
// cancelling in-flight probe legs so Close returns promptly and final persist lands.
func TestWireProbePass_StopCancelsInFlightLegs(t *testing.T) {
	old := wireProbePassBudget
	wireProbePassBudget = 30 * time.Second
	defer func() { wireProbePassBudget = old }()

	started := make(chan struct{}, 64)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	statePath := filepath.Join(t.TempDir(), "quota_state.json")
	p := newTestProxyAt(t, cfg, statePath)
	p.providers["p"] = &testProv{key: "k"}

	if !p.quota.Launch(func() { p.runWireProbePass() }) {
		t.Fatal("probe pass dispatch rejected by the tracker")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("probe pass did not reach the upstream")
	}

	closed := make(chan struct{})
	go func() { p.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked behind the in-flight probe pass — stop must cancel the pass's legs")
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Errorf("final quota persist did not land %s: %v", statePath, err)
	}
	if _, ok := p.modelCaps.Get("p", "m1"); ok {
		t.Error("aborted pass stored a model-level matrix")
	}
}

// TestWireProbePass_BudgetAbortsUnconcludedLegs: when the pass budget expires,
// unconcluded legs are abandoned without storing verdicts.
func TestWireProbePass_BudgetAbortsUnconcludedLegs(t *testing.T) {
	old := wireProbePassBudget
	wireProbePassBudget = 150 * time.Millisecond
	defer func() { wireProbePassBudget = old }()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	start := time.Now()
	p.runWireProbePass()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("pass took %v with a 150ms budget — unconcluded legs must be abandoned", elapsed)
	}
	if _, ok := p.modelCaps.Get("p", "m1"); ok {
		t.Error("budget-cut pass stored a model-level matrix")
	}
}

// TestWireProbePass_CoalescesStormDispatches: rapid dispatches coalesce to at
// most one follow-up pass.
func TestWireProbePass_CoalescesStormDispatches(t *testing.T) {
	gate := make(chan struct{})
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		hits.Add(1)
		select {
		case <-gate:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer up.Close()
	var gateOnce sync.Once
	openGate := func() { gateOnce.Do(func() { close(gate) }) }
	defer openGate()
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"p": {OpenAIBaseURL: up.URL, AnthropicBaseURL: up.URL, Provider: testProviderID, Models: []string{"m1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); p.runWireProbePass() }()
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("pass 1 sent %d requests, want the 3 model legs blocked on the gate", got)
	}

	wg.Add(1)
	go func() { defer wg.Done(); p.runWireProbePass() }()
	deadline = time.Now().Add(5 * time.Second)
	for !p.wireProbePending.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !p.wireProbePending.Load() {
		t.Fatal("second dispatch did not register as the coalesced follow-up")
	}

	var extra sync.WaitGroup
	for i := 0; i < 4; i++ {
		extra.Add(1)
		go func() { defer extra.Done(); p.runWireProbePass() }()
	}
	extraDone := make(chan struct{})
	go func() { extra.Wait(); close(extraDone) }()
	select {
	case <-extraDone:
	case <-time.After(5 * time.Second):
		t.Fatal("storm dispatches did not return while a follow-up was already queued — they must coalesce")
	}

	openGate()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("probe passes did not finish after gate release")
	}
	if got := hits.Load(); got != 6 {
		t.Errorf("total hits = %d, want 6 (2 passes × 3 model legs)", got)
	}
}

// TestReload_DispatchesWireProbePass pins the DISPATCH wiring (proxy_reload's
// startWireCapProbe call).
func TestReload_DispatchesWireProbePass(t *testing.T) {
	var legs atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		legs.Add(1)
		if r.URL.Path == "/responses" {
			w.Header().Set("content-type", "application/json")
			w.Write([]byte(`{"id":"r1","status":"completed","output":[]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()

	cfgYAML := "listen: 127.0.0.1:0\nproviders:\n  p: {provider_id: deepseek, openai_base_url: " + up.URL + ", models: [m1]}\n"
	cfgPath := writeConfigFile(t, cfgYAML)
	cfg, err := configdomain.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	loginAPIKeyFixtures(t, [2]string{"p", "deepseek"})
	p := newTestProxy(t, cfg)
	p.wireProbe = true
	if got := legs.Load(); got != 0 {
		t.Fatalf("pre-reload probe legs = %d, want 0", got)
	}

	if err := reloadWithFixtures(t, p, cfgPath); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	waitUntil(t, "reload-dispatched probe pass to reach the upstream", func() bool {
		return legs.Load() >= 2
	})
	waitUntil(t, "model verdict to be recorded after the reload pass", func() bool {
		_, ok := p.modelCaps.Get("p", "m1")
		return ok
	})
	if got := legs.Load(); got != 2 {
		t.Errorf("probe legs = %d, want exactly 2 (chat+responses model legs)", got)
	}
}

func TestWireProbeRetryNeeded_SkipsVirtualAccountDisabledModels(t *testing.T) {
	provCfg := configdomain.Provider{
		OpenAIBaseURL: "http://example.invalid",
		Provider:      testProviderID,
		Models:        []string{"m1", "m2"},
	}
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"p": provCfg},
		Routes:    map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.mu.Lock()
	delete(p.providers, "p")
	p.providers["p#acct1"] = &testProv{key: "k1"}
	p.poolIndex["p"] = []string{"p#acct1"}
	p.mu.Unlock()

	fp := providerbuild.ProtocolConfigFingerprint(provCfg)
	concluded := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.Yes}
	p.modelCaps.Put("p", fp, "m2", concluded, time.Now())
	// Disable m1 on the pooled virtual account p#acct1; m1 has no verdict yet.
	// Because probeAllModelCaps excludes models disabled on any pool virtual,
	// wireProbeRetryNeeded must return false rather than triggering a busy retry loop.
	p.runtimeState.SetModelDisabled("p#acct1", "m1", true)

	if p.wireProbeRetryNeeded() {
		t.Fatal("wireProbeRetryNeeded() = true, want false when missing model is disabled on pooled virtual account")
	}
}

func TestWireProbeRetryNeeded_SkipsOperatorDisabledPendingModel(t *testing.T) {
	provCfg := configdomain.Provider{
		OpenAIBaseURL: "http://example.invalid",
		Provider:      testProviderID,
		Models:        []string{"m1", "m2"},
	}
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"p": provCfg},
		Routes:    map[string][]configdomain.RouteTarget{},
	}
	p := newTestProxy(t, cfg)
	p.providers["p"] = &testProv{key: "k"}

	fp := providerbuild.ProtocolConfigFingerprint(provCfg)
	pending := runtimewire.ModelProtocols{Chat: runtimewire.Unknown, Anthropic: runtimewire.No, Responses: runtimewire.Yes}
	concluded := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.Yes}
	p.modelCaps.Put("p", fp, "m1", pending, time.Now())
	p.modelCaps.Put("p", fp, "m2", concluded, time.Now())
	p.runtimeState.SetModelDisabled("p", "m1", true)

	if p.wireProbeRetryNeeded() {
		t.Fatal("wireProbeRetryNeeded() = true, want false when the only ProbePending model is operator-disabled")
	}

	// Re-enabling m1 makes retry needed again.
	p.runtimeState.SetModelDisabled("p", "m1", false)
	if !p.wireProbeRetryNeeded() {
		t.Fatal("wireProbeRetryNeeded() = false, want true when pending model is enabled")
	}
}
