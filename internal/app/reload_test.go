package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"model-proxy/internal/providerbuild"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
)

// ---- reload_health_test.go ----

func seedProvidersFromYAML(t *testing.T, yamlPath string) {
	t.Helper()
	raw, err := os.ReadFile(yamlPath)
	if err != nil {
		return
	}
	parsed, err := configdomain.LoadConfigFromBytes(yamlPath, raw)
	if err != nil || len(parsed.Providers) == 0 {
		return
	}
	storePath := configdomain.ProviderStorePath()
	prev, prevErr := os.ReadFile(storePath)
	t.Cleanup(func() {
		if prevErr == nil {
			_ = os.WriteFile(storePath, prev, 0o600)
		} else {
			_ = os.Remove(storePath)
		}
	})
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := configdomain.SaveProviderStore(storePath, parsed.Providers); err != nil {
		t.Fatal(err)
	}
}

func reloadWithFixtures(t *testing.T, p *Proxy, yamlPath string) error {
	t.Helper()
	seedProvidersFromYAML(t, yamlPath)
	return p.Reload(yamlPath)
}

func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustLoadConfigFile(t *testing.T, path string) *configdomain.Config {
	t.Helper()
	cfg, err := configdomain.LoadConfig(path)
	if err != nil {
		t.Fatalf("load config %s: %v", path, err)
	}
	return cfg
}

// TestReloadAppliedWarningMessageContract pins the message/Unwrap shape the
// SIGHUP log path (%v) and the admin port conversion rely on.
func TestReloadAppliedWarningMessageContract(t *testing.T) {
	err := &ReloadAppliedWarning{Err: errors.New("persist failed")}
	if got := err.Error(); got != "reload applied with warning: persist failed" {
		t.Errorf("message = %q", got)
	}
	if !errors.Is(err, err.Err) {
		t.Error("Unwrap must expose the inner error")
	}
}

func TestReload_PersistFailureReturnsAppliedWarning(t *testing.T) {
	cfg1Path := writeConfigFile(t, testConfigYAML())
	cfg2Path := writeConfigFile(t, `listen: 127.0.0.1:0
providers:
  deepseek: {provider_id: deepseek, openai_base_url: https://y}
`)
	cfg1 := mustLoadConfigFile(t, cfg1Path)
	p := newTestProxy(t, cfg1)
	p.quota.Path = t.TempDir() // rename(temp, existing directory) must fail
	err := reloadWithFixtures(t, p, cfg2Path)
	var warning *ReloadAppliedWarning
	if !errors.As(err, &warning) {
		t.Fatalf("reload persist failure = %v, want ReloadAppliedWarning", err)
	}
	if got := p.cfgSnapshot(); got.Providers["deepseek"].Provider != "deepseek" {
		t.Fatal("reload warning must still leave the new config live")
	}
}

// TestReload_PersistsClearedHealth (P1b): reload clears health and must persist
// the empty state + new fingerprint SYNCHRONOUSLY, so the on-disk file reflects
// the new generation the moment reload returns (the documented contract) — not
// left with the stale frozen entry until an async poll happens to fire. Before
// the fix reload only kicked `go pollAll`, so a crash in the window restored the
// old frozen state, and a concurrent persist could pair old health with the new
// fingerprint. (The immediate read below observes the synchronous persist;
// reload's async poll would still be blocked on the new provider's network
// Quota.)
func TestReload_PersistsClearedHealth(t *testing.T) {
	setPoolHome(t, t.TempDir())
	cfg1Path := writeConfigFile(t, testConfigYAML())
	cfg2Path := writeConfigFile(t, `listen: 127.0.0.1:0
providers:
  deepseek: {provider_id: deepseek, openai_base_url: https://y}
`)
	cfg1 := mustLoadConfigFile(t, cfg1Path)
	p := newTestProxy(t, cfg1)

	// Freeze zhipu health, persist → disk carries zhipu + cfg1 fingerprint.
	seedRuntimeRateLimit(t, p, "zhipu", time.Now().Add(time.Hour), rlTransient)
	if err := p.quota.Persist(); err != nil {
		t.Fatal(err)
	}
	statePath := p.quota.Path

	// Reload to cfg2 (different provider/fingerprint) — clears health.
	if err := reloadWithFixtures(t, p, cfg2Path); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var wrap struct {
		Health   map[string]json.RawMessage `json:"health"`
		HealthFP string                     `json:"health_fp"`
	}
	if err := json.Unmarshal(data, &wrap); err != nil {
		t.Fatal(err)
	}
	if _, has := wrap.Health["zhipu"]; has {
		t.Errorf("stale zhipu health still on disk immediately after reload: %s", data)
	}
	cfg2 := mustLoadConfigFile(t, cfg2Path)
	if got, want := wrap.HealthFP, healthConfigFingerprint(cfg2); got != want {
		t.Errorf("health_fp after reload = %q, want cfg2 fingerprint %q", got, want)
	}
}

// TestReload_KeepsQuotaCacheAcrossGeneration pins the backend-sync contract
// at the reload seam: quota snapshots are carried over as the last-known-good
// cache — the scheduler keeps the MEASURED tier through the post-reload poll
// window instead of falling back to declared/unknown defaults and switching
// back after the poll lands (the opencode-go plan-tier flip). Keys the new
// provider set no longer serves are pruned, and the synchronous post-swap
// persist writes the carried cache under the new fingerprint.
func TestReload_KeepsQuotaCacheAcrossGeneration(t *testing.T) {
	useStaticProviderPools(t, "p")
	cfg1Path := writeConfigFile(t, routingConfig("http://127.0.0.1:1"))
	cfg2Path := writeConfigFile(t, routingConfig("http://127.0.0.1:2"))
	p := newTestProxy(t, mustLoadConfigFile(t, cfg1Path))
	// Keep reload's async poll out of the assertion window: the cache
	// carryover is what is under test, not the post-reload refresh.
	p.quota.Stop()
	asOf := time.Now().Add(-time.Minute)
	generation := p.configGeneration.Load()
	// Quota lives under the pool's virtual key — the same key before and after
	// the reload (only the base URL changed, not the account set).
	poolKey := staticPoolVID("p")
	if !p.runtimeState.SetQuota(poolKey, &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, RemainingPct: 0.5, AsOf: asOf,
	}, generation) {
		t.Fatal("seed quota rejected")
	}
	// A key whose provider the new generation no longer serves.
	if !p.runtimeState.SetQuota("ghost", &provider.QuotaSnapshot{Billing: provider.BillingPlan, AsOf: asOf}, generation) {
		t.Fatal("seed ghost quota rejected")
	}

	if err := reloadWithFixtures(t, p, cfg2Path); err != nil {
		t.Fatal(err)
	}

	kept := p.runtimeState.Quota(poolKey)
	if kept == nil || kept.Billing != provider.BillingPlan || kept.RemainingPct != 0.5 || !kept.AsOf.Equal(asOf) {
		t.Fatalf("reload dropped/mutated the quota cache: %+v", kept)
	}
	if leaked := p.runtimeState.Quota("ghost"); leaked != nil {
		t.Fatalf("quota for a provider outside the new set survived the prune: %+v", leaked)
	}
	// The synchronous post-swap persist carries the cache under the NEW
	// fingerprint: a crash right after reload keeps serving the measured tier.
	state := readPersistedRuntimeState(t, p.quota.Path)
	if state.Providers[poolKey].Billing != provider.BillingPlan {
		t.Fatalf("persisted quota cache after reload: %+v", state.Providers)
	}
	if _, still := state.Providers["ghost"]; still {
		t.Fatalf("persisted state still carries the pruned ghost key: %+v", state.Providers)
	}
	if got, want := state.HealthFP, healthConfigFingerprint(mustLoadConfigFile(t, cfg2Path)); got != want {
		t.Fatalf("health_fp = %q, want %q", got, want)
	}
}

type persistedRuntimeState struct {
	Providers map[string]runtimestate.PersistedQuotaSnapshot `json:"providers"`
	Sticky    map[string]runtimestate.Sticky                 `json:"sticky"`
	Health    map[string]runtimestate.PersistedHealth        `json:"health"`
	HealthFP  string                                         `json:"health_fp"`
}

func readPersistedRuntimeState(t *testing.T, path string) persistedRuntimeState {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted state: %v", err)
	}
	var state persistedRuntimeState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("decode persisted state: %v", err)
	}
	return state
}

func seedRuntimeGeneration(p *Proxy, providerName string) {
	generation := p.configGeneration.Load()
	p.runtimeState.RecordRateLimit(
		providerName,
		time.Now().Add(time.Hour),
		rlTransient,
		generation,
	)
	p.runtimeState.SetSticky(
		"m",
		runtimestate.Sticky{Provider: providerName, Since: time.Now()},
		generation,
	)
	p.runtimeState.SetQuota(
		providerName,
		&provider.QuotaSnapshot{
			Billing:      provider.BillingPlan,
			RemainingPct: 0.5,
			AsOf:         time.Now(),
		},
		generation,
	)
}

func assertPersistedGeneration(t *testing.T, p *Proxy, providerName string, empty bool) {
	t.Helper()
	state := readPersistedRuntimeState(t, p.quota.Path)
	wantFP := healthConfigFingerprint(p.cfgSnapshot())
	if state.HealthFP != wantFP {
		t.Fatalf("health_fp = %q, want current generation %q", state.HealthFP, wantFP)
	}
	if empty {
		if len(state.Providers) != 0 || len(state.Health) != 0 || len(state.Sticky) != 0 {
			t.Fatalf("reload did not persist an empty current-generation state: %+v", state)
		}
		return
	}
	if len(state.Providers) != 1 || state.Providers[providerName].Billing != provider.BillingPlan {
		t.Fatalf("persisted quota does not belong to %q: %+v", providerName, state.Providers)
	}
	if len(state.Health) != 1 {
		t.Fatalf("persisted health does not belong to one generation: %+v", state.Health)
	}
	if _, ok := state.Health[providerName]; !ok {
		t.Fatalf("persisted health missing %q: %+v", providerName, state.Health)
	}
	if len(state.Sticky) != 1 || state.Sticky["m"].Provider != providerName {
		t.Fatalf("persisted sticky does not belong to %q: %+v", providerName, state.Sticky)
	}
}

// TestReload_PersistedSnapshotMatchesGeneration deterministically verifies the
// complete persisted tuple. Each reload must first write the new fingerprint
// with empty quota/health/sticky, then a seeded current-generation snapshot must
// contain only that generation's provider keys.
func TestReload_PersistedSnapshotMatchesGeneration(t *testing.T) {
	setPoolHome(t, t.TempDir())
	cfg1Path := writeConfigFile(t, testConfigYAML("routes:\n  m: [{provider: zhipu, model: m}]\n"))
	cfg2Path := writeConfigFile(t, `listen: 127.0.0.1:0
providers:
  deepseek: {provider_id: deepseek, openai_base_url: https://y}
routes:
  m: [{provider: deepseek, model: m}]
`)
	cfg1 := mustLoadConfigFile(t, cfg1Path)
	p := newTestProxy(t, cfg1)
	// Disable background quota dispatch for this persistence-only test so the
	// synchronous empty snapshot observed immediately after reload is stable.
	p.quota.Stop()
	seedRuntimeGeneration(p, "zhipu")
	if err := p.quota.Persist(); err != nil {
		t.Fatal(err)
	}
	assertPersistedGeneration(t, p, "zhipu", false)

	steps := []struct {
		path, provider string
	}{
		{cfg2Path, "deepseek"},
		{cfg1Path, "zhipu"},
		{cfg2Path, "deepseek"},
	}
	for _, step := range steps {
		if err := reloadWithFixtures(t, p, step.path); err != nil {
			t.Fatalf("reload %s: %v", step.provider, err)
		}
		assertPersistedGeneration(t, p, step.provider, true)
		seedRuntimeGeneration(p, step.provider)
		if err := p.quota.Persist(); err != nil {
			t.Fatalf("persist %s generation: %v", step.provider, err)
		}
		assertPersistedGeneration(t, p, step.provider, false)
	}
}

func routingConfig(upstreamURL string) string {
	return fmt.Sprintf(`listen: 127.0.0.1:0
providers:
  p: {provider_id: static, openai_base_url: %s}
routes:
  m: [{provider: p, model: m}]
scheduling:
  circuit_threshold: 1
`, upstreamURL)
}

type proxyRequestResult struct {
	status int
	body   string
	err    error
}

func startProxyRequest(t *testing.T, proxyURL string) <-chan proxyRequestResult {
	t.Helper()
	done := make(chan proxyRequestResult, 1)
	go func() {
		resp, err := http.Post(proxyURL+"/v1/chat/completions", "application/json", stringReader(`{"model":"m","messages":[]}`))
		result := proxyRequestResult{err: err}
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()
			result.status = resp.StatusCode
			result.body = string(body)
			if readErr != nil {
				result.err = readErr
			} else if closeErr != nil {
				result.err = closeErr
			}
		}
		done <- result
	}()
	return done
}

func waitRequestDone(t *testing.T, done <-chan proxyRequestResult) proxyRequestResult {
	t.Helper()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("proxy request: %v", result.err)
		}
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("proxy request did not finish")
		return proxyRequestResult{}
	}
}

// TestReload_RejectsOldRequestFailureMutation exercises the real request path:
// an old-generation upstream failure arriving after reload must not repopulate
// the new generation's provider health, and subsequent traffic uses the new URL.
func TestReload_RejectsOldRequestFailureMutation(t *testing.T) {
	useStaticProviderPools(t, "p")
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseOld := func() { releaseOnce.Do(func() { close(release) }) }
	oldUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		http.Error(w, "old failure", http.StatusInternalServerError)
	}))
	defer oldUpstream.Close()
	defer releaseOld()
	newHit := make(chan struct{}, 1)
	newUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		newHit <- struct{}{}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer newUpstream.Close()

	cfg1Path := writeConfigFile(t, routingConfig(oldUpstream.URL))
	cfg2Path := writeConfigFile(t, routingConfig(newUpstream.URL))
	p := newTestProxy(t, mustLoadConfigFile(t, cfg1Path))
	proxyServer := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer proxyServer.Close()
	done := startProxyRequest(t, proxyServer.URL)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("old-generation request did not reach upstream")
	}
	if err := reloadWithFixtures(t, p, cfg2Path); err != nil {
		t.Fatal(err)
	}
	releaseOld()
	oldResult := waitRequestDone(t, done)
	if oldResult.status != http.StatusBadGateway || !strings.Contains(oldResult.body, `all targets failed for model "m"`) {
		t.Fatalf("old failed request = status %d body %q, want 502 with target-failure diagnostic", oldResult.status, oldResult.body)
	}
	_, polluted := p.runtimeState.Dashboard(time.Now()).Providers["p"]
	if polluted {
		t.Fatal("old-generation failure repopulated new-generation health")
	}
	newResult := waitRequestDone(t, startProxyRequest(t, proxyServer.URL))
	if newResult.status != http.StatusOK || newResult.body != `{"ok":true}` {
		t.Fatalf("post-reload request = status %d body %q, want 200/new body", newResult.status, newResult.body)
	}
	select {
	case <-newHit:
	default:
		t.Fatal("post-reload request did not hit the new upstream")
	}
}

// TestReload_RejectsOldRequestSuccessMutation covers the reverse corruption:
// stale success must not clear a failure recorded by the new generation.
func TestReload_RejectsOldRequestSuccessMutation(t *testing.T) {
	useStaticProviderPools(t, "p")
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseOld := func() { releaseOnce.Do(func() { close(release) }) }
	oldUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer oldUpstream.Close()
	defer releaseOld()
	newUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer newUpstream.Close()

	cfg1Path := writeConfigFile(t, routingConfig(oldUpstream.URL))
	cfg2Path := writeConfigFile(t, routingConfig(newUpstream.URL))
	p := newTestProxy(t, mustLoadConfigFile(t, cfg1Path))
	proxyServer := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer proxyServer.Close()
	done := startProxyRequest(t, proxyServer.URL)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("old-generation request did not reach upstream")
	}
	if err := reloadWithFixtures(t, p, cfg2Path); err != nil {
		t.Fatal(err)
	}
	wantUntil := time.Now().Add(time.Hour)
	p.runtimeState.RestoreHealth(
		map[string]runtimestate.PersistedHealth{"p": {CircuitOpenUntil: wantUntil}},
		time.Now(),
		1,
	)
	releaseOld()
	oldResult := waitRequestDone(t, done)
	if oldResult.status != http.StatusOK || oldResult.body != `{"ok":true}` {
		t.Fatalf("old successful request = status %d body %q, want 200/old body", oldResult.status, oldResult.body)
	}
	h, ok := p.runtimeState.Dashboard(time.Now()).Providers["p"]
	if !ok || h.ConsecutiveFailures != 1 || !h.CircuitOpenUntil.Equal(wantUntil) {
		t.Fatalf("old-generation success cleared new-generation health: %+v", h)
	}
}

// TestReload_RejectsAllDirectOldGenerationMutations complements the end-to-end
// request tests by covering every generation-guarded state family explicitly.
func TestReload_RejectsAllDirectOldGenerationMutations(t *testing.T) {
	useStaticProviderPools(t, "p")
	cfg1Path := writeConfigFile(t, routingConfig("http://127.0.0.1:1"))
	cfg2Path := writeConfigFile(t, routingConfig("http://127.0.0.1:2"))
	p := newTestProxy(t, mustLoadConfigFile(t, cfg1Path))
	oldGeneration := p.configGeneration.Load()
	if err := reloadWithFixtures(t, p, cfg2Path); err != nil {
		t.Fatal(err)
	}

	currentGeneration := p.configGeneration.Load()
	for range 7 {
		p.runtimeState.RecordFailure("p", 1, -time.Second, 0, currentGeneration)
	}
	if !p.runtimeState.TakeHalfOpenSlot("p", currentGeneration) {
		t.Fatal("failed to seed current-generation half-open slot")
	}
	for range 4 {
		p.runtimeState.RecordModelFailure("p", "m", 2*time.Hour, currentGeneration)
	}
	// reload may have admitted its own poll. Drain it before replacing the
	// tracker, so the assertion below observes only a 429-triggered refresh.
	p.quota.Stop()
	refreshCalled := make(chan string, 1)
	p.providers["p"] = &quotaCountProv{name: "p", refreshed: refreshCalled}
	p.quota = runtimestate.NewQuotaTracker(
		t.TempDir()+"/quota_state.json",
		func() *configdomain.Config { return p.cfg },
		func() map[string]provider.Provider { return p.providers },
		&p.runtimeState,
	)
	p.quota.Generation = p.configGeneration.Load

	p.recordFailure("p", configdomain.Scheduling{}, oldGeneration)
	p.recordModelFailure("p", "m", configdomain.Scheduling{}, oldGeneration)
	p.recordRateLimit("p", time.Now().Add(3*time.Hour), rlQuota, oldGeneration)
	p.recordSuccess("p", "m", oldGeneration)
	p.releaseHalfOpenSlot("p", oldGeneration)
	if allowed := p.takeHalfOpenSlot("p", oldGeneration); !allowed {
		t.Fatal("old request should be allowed to finish without mutating the new generation")
	}
	p.quota.Stop()
	select {
	case name := <-refreshCalled:
		t.Fatalf("stale rate limit triggered quota refresh for %q", name)
	default:
	}

	snapshot := p.runtimeState.Dashboard(time.Now())
	h, ok := snapshot.Providers["p"]
	if !ok || h.ConsecutiveFailures != 7 || !h.HalfOpenInFlight || !h.RateLimitedUntil.IsZero() {
		t.Fatalf("old generation changed provider health: %+v", h)
	}
	locks := snapshot.ModelLocks["p"]
	if len(locks) != 1 || locks[0].Model != "m" || locks[0].Failures != 4 {
		t.Fatalf("old generation changed model lock: %+v", locks)
	}
}

// TestReload_CarriesTheMintedKeyToTheRebuiltProvider: a reload rebuilds every
// provider, and the rebuilt aqp provider used to come up keyless — the next
// request minted on the request path, or the refresh loop re-minted at its
// next beat, hours before the key's TTL (2026-12-14: refreshed 10:24:16 at
// boot and again 12:24:15, thirteen seconds after provider.json was saved).
// The key minted before the reload is the one the rebuilt provider serves.
func TestReload_CarriesTheMintedKeyToTheRebuiltProvider(t *testing.T) {
	leakCheckAfterClose(t, "reload carrying the minted key")
	newKeyRefreshHome(t)
	stub := newKeyMintStub(t)
	cfg := keyRefreshConfig(stub.url, "")
	cfg.Listen = "127.0.0.1:0"
	p := newTestProxy(t, cfg)
	beforeImpl := p.providerSnapshot()[aqpVirtualKey(t, p)]
	before, ok := beforeImpl.(provider.KeyRefresher)
	if !ok {
		t.Fatalf("aqp provider %T does not refresh its key", beforeImpl)
	}
	if minted, err := before.RefreshKeyIfDue(context.Background()); err != nil || !minted {
		t.Fatalf("mint before the reload: minted=%v err=%v, want the account's key", minted, err)
	}
	stub.awaitMint(1)

	// Saving provider.json reloads from the same account and mint endpoint.
	cfgPath := writeConfigFile(t, fmt.Sprintf("listen: 127.0.0.1:0\nproviders:\n  aqp: {provider_id: aqp, anthropic_base_url: http://upstream.invalid, aqp_mint_url: %q}\n", stub.url))
	if err := reloadWithFixtures(t, p, cfgPath); err != nil {
		t.Fatalf("reload: %v", err)
	}
	rebuilt := p.providerSnapshot()[aqpVirtualKey(t, p)]
	if rebuilt == beforeImpl {
		t.Fatalf("reload left the aqp provider instance in place (%T); want it rebuilt", rebuilt)
	}
	after, ok := rebuilt.(provider.KeyRefresher)
	if !ok {
		t.Fatalf("rebuilt aqp provider %T does not refresh its key", rebuilt)
	}
	// The rebuilt provider holds the key: a refresh pass finds nothing due and
	// the mint endpoint is not asked again.
	if minted, err := after.RefreshKeyIfDue(context.Background()); err != nil || minted {
		t.Fatalf("refresh pass after the reload: minted=%v err=%v, want nothing due\nserve.log:\n%s", minted, err, captureServeLog(t).text())
	}
	if mints := stub.count(); mints != 1 {
		t.Fatalf("mints = %d, want 1: the key minted before the reload must follow the account across it", mints)
	}
}

// Reload runs on goroutines that recover panics (web tasks, HTTP handlers): a
// panic inside the generation swap must release Proxy.mu, or every later
// request and reload would block on it. The nil config is the injected fault.
func TestReload_PanicInsideSwapReleasesLock(t *testing.T) {
	setPoolHome(t, t.TempDir())
	p := newTestProxy(t, mustLoadConfigFile(t, writeConfigFile(t, testConfigYAML())))
	func() {
		defer func() {
			if recover() == nil {
				t.Error("swap to a nil config did not panic")
			}
		}()
		p.swapGeneration(nil, providerbuild.Build{}, nil, nil, nil, nil)
	}()
	if !p.mu.TryLock() {
		p.mu.Unlock() // release the leaked lock so the cleanup Close can run
		t.Fatal("Proxy.mu still held after the panic")
	}
	p.mu.Unlock()
	if err := reloadWithFixtures(t, p, writeConfigFile(t, `listen: 127.0.0.1:0
providers:
  deepseek: {provider_id: deepseek, openai_base_url: https://y}
`)); err != nil {
		t.Fatalf("reload after the panic: %v", err)
	}
	if got := p.cfgSnapshot().Providers["deepseek"].Provider; got != "deepseek" {
		t.Fatalf("config after recovery = %q, want deepseek live", got)
	}
}
