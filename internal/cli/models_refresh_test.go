package cli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

func TestProbeAndWriteModelsProbeErrorKeepsAndWritesCandidates(t *testing.T) {
	probeErr := errors.New("provider unavailable")
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"aqp": {Models: []string{"old-model"}},
	}}
	var written []string
	writeCalls := 0
	reloadCalls := 0
	displayCalls := 0

	ops := probeAndWriteModelsOps{
		filter: func(gotCfg *configdomain.Config, provider string, ids []string) ([]string, []string) {
			if gotCfg != cfg || provider != "aqp" || !reflect.DeepEqual(ids, []string{"old-model", "candidate-b", "candidate-a"}) {
				t.Fatalf("filter args = (%p, %q, %v)", gotCfg, provider, ids)
			}
			return []string{"old-model", "candidate-b", "candidate-a"}, []string{"policy-drop"}
		},
		disabled: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		probe: func(gotCfg *configdomain.Config, provider string, ids, _ []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, map[string]bool, bool, error) {
			if gotCfg != cfg || provider != "aqp" || !reflect.DeepEqual(ids, []string{"old-model", "candidate-b", "candidate-a"}) {
				t.Fatalf("probe args = (%p, %q, %v)", gotCfg, provider, ids)
			}
			return nil, []DropReason{{Model: "must-be-cleared", Status: 401}}, nil, nil, nil, false, probeErr
		},
		display: func(gotCfg *configdomain.Config, provider string, policyDropped []string, dropped []DropReason, protocols map[string]runtimewire.ModelProtocols, upstreamNames map[string]string, perr error, allFailed bool) {
			displayCalls++
			if gotCfg != cfg || provider != "aqp" {
				t.Fatalf("display target = (%p, %q)", gotCfg, provider)
			}
			if !reflect.DeepEqual(gotCfg.Providers[provider].Models, []string{"candidate-a", "candidate-b", "old-model"}) {
				t.Fatalf("display models = %v", gotCfg.Providers[provider].Models)
			}
			if !reflect.DeepEqual(policyDropped, []string{"policy-drop"}) || len(dropped) != 0 {
				t.Fatalf("display drops = policy %v probe %v", policyDropped, dropped)
			}
			if !errors.Is(perr, probeErr) || allFailed {
				t.Fatalf("display state = perr %v allFailed %v", perr, allFailed)
			}
		},
		write: func(path, provider string, names []string) error {
			writeCalls++
			if path != "config.yaml" || provider != "aqp" {
				t.Fatalf("write target = (%q, %q)", path, provider)
			}
			written = append([]string(nil), names...)
			return nil
		},
		reload: func(gotArgs []string, gotCfg *configdomain.Config) {
			reloadCalls++
			if gotCfg != cfg {
				t.Fatalf("reload cfg = %p, want %p", gotCfg, cfg)
			}
		},
	}

	err := probeAndWriteModels(cfg, "aqp", []string{"old-model", "candidate-b", "candidate-a"}, []string{"old-model"}, nil, nil, "config.yaml", ops)
	if err != nil {
		t.Fatalf("probeAndWriteModels: %v", err)
	}
	if got := cfg.Providers["aqp"].Models; !reflect.DeepEqual(got, []string{"candidate-a", "candidate-b", "old-model"}) {
		t.Fatalf("config models = %v, want retained candidates", got)
	}
	if !reflect.DeepEqual(written, []string{"candidate-a", "candidate-b", "old-model"}) {
		t.Fatalf("written models = %v, want retained candidates", written)
	}
	if writeCalls != 1 || reloadCalls != 1 || displayCalls != 1 {
		t.Fatalf("calls = write %d reload %d display %d, want 1 each", writeCalls, reloadCalls, displayCalls)
	}
}

func TestProbeAndWriteModelsAllProbeFailedRetainsOnlyConfigured(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"aqp": {Models: []string{"old-model"}},
	}}
	probeDrops := []DropReason{
		{Model: "old-model", Status: 401, Reason: "unauthorized"},
		{Model: "candidate-b", Status: 401, Reason: "unauthorized"},
		{Model: "candidate-a", Status: 503, Reason: "unavailable"},
	}
	var written []string
	reloadCalls := 0
	probeMatrix := map[string]runtimewire.ModelProtocols{
		"old-model":   {Chat: runtimewire.Unknown, Anthropic: runtimewire.No, Responses: runtimewire.Unknown},
		"candidate-a": {Chat: runtimewire.Unknown, Anthropic: runtimewire.No, Responses: runtimewire.Unknown},
		"candidate-b": {Chat: runtimewire.Unknown, Anthropic: runtimewire.No, Responses: runtimewire.Unknown},
	}

	ops := probeAndWriteModelsOps{
		filter: func(*configdomain.Config, string, []string) ([]string, []string) {
			return []string{"old-model", "candidate-b", "candidate-a"}, nil
		},
		disabled: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		probe: func(_ *configdomain.Config, _ string, ids, _ []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, map[string]bool, bool, error) {
			return nil, probeDrops, probeMatrix, nil, nil, true, nil
		},
		display: func(gotCfg *configdomain.Config, provider string, _ []string, dropped []DropReason, protocols map[string]runtimewire.ModelProtocols, _ map[string]string, perr error, allFailed bool) {
			if perr != nil || !allFailed {
				t.Fatalf("display state = perr %v allFailed %v", perr, allFailed)
			}
			if !reflect.DeepEqual(dropped, probeDrops) {
				t.Fatalf("display drops = %#v, want %#v", dropped, probeDrops)
			}
			// The probe's fresh matrix is handed to the display (refresh shows
			// the PROTOCOLS column without a file round-trip).
			if !reflect.DeepEqual(protocols, probeMatrix) {
				t.Fatalf("display protocols = %#v, want %#v", protocols, probeMatrix)
			}
			if got := gotCfg.Providers[provider].Models; !reflect.DeepEqual(got, []string{"old-model"}) {
				t.Fatalf("display models = %v, want retained candidates", got)
			}
		},
		write: func(_, _ string, names []string) error {
			written = append([]string(nil), names...)
			return nil
		},
		reload: func([]string, *configdomain.Config) { reloadCalls++ },
	}

	err := probeAndWriteModels(cfg, "aqp", []string{"old-model", "candidate-a", "candidate-b"}, []string{"old-model"}, nil, nil, "config.yaml", ops)
	if err != nil {
		t.Fatalf("probeAndWriteModels: %v", err)
	}
	if len(written) != 0 {
		t.Fatalf("config write = %v, want no write (only the pre-existing model survived)", written)
	}
	if reloadCalls != 1 {
		t.Fatalf("reload calls = %d, want 1", reloadCalls)
	}
}

func TestProbeAndWriteModelsWriteFailureDoesNotReload(t *testing.T) {
	writeErr := errors.New("disk full")
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"aqp": {Models: []string{"old-model"}},
	}}
	reloadCalls := 0
	ops := probeAndWriteModelsOps{
		filter: func(*configdomain.Config, string, []string) ([]string, []string) {
			return []string{"new-model"}, nil
		},
		disabled: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		probe: func(_ *configdomain.Config, _ string, ids, _ []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, map[string]bool, bool, error) {
			return []string{"new-model"}, nil, map[string]runtimewire.ModelProtocols{
				"new-model": {Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.No},
			}, map[string]bool{"new-model": true}, nil, true, nil
		},
		display: func(*configdomain.Config, string, []string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]string, error, bool) {
		},
		write:  func(string, string, []string) error { return writeErr },
		reload: func([]string, *configdomain.Config) { reloadCalls++ },
	}

	err := probeAndWriteModels(cfg, "aqp", []string{"new-model"}, []string{"old-model"}, nil, nil, "config.yaml", ops)
	if !errors.Is(err, writeErr) {
		t.Fatalf("probeAndWriteModels error = %v, want %v", err, writeErr)
	}
	if reloadCalls != 0 {
		t.Fatalf("reload calls = %d, want 0 after write failure", reloadCalls)
	}
}

// TestProbeAndWriteModels_ReloadsAfterCapsOnlyPersist: a refresh whose kept
// set is unchanged still persisted fresh verdicts to model_caps.json — the
// daemon must be signalled so its reload re-reads the file (the split-brain
// fix). A probe error (no caps persisted, no config change) must NOT signal.
func assertCapsOnlyReload(t *testing.T, probePersisted bool, probeErr error, wantReloads int, reason string) {
	t.Helper()
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"aqp": {Models: []string{"same-model"}},
	}}
	reloadCalls := 0
	ops := probeAndWriteModelsOps{
		filter:   func(*configdomain.Config, string, []string) ([]string, []string) { return []string{"same-model"}, nil },
		disabled: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		probe: func(_ *configdomain.Config, _ string, ids, _ []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, map[string]bool, bool, error) {
			if probeErr != nil {
				return nil, nil, nil, nil, nil, false, probeErr
			}
			return []string{"same-model"}, nil, map[string]runtimewire.ModelProtocols{
				"same-model": {Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.No},
			}, map[string]bool{"same-model": true}, nil, probePersisted, nil
		},
		display: func(*configdomain.Config, string, []string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]string, error, bool) {
		},
		write:  func(string, string, []string) error { t.Fatal("write must not run: models unchanged"); return nil },
		reload: func([]string, *configdomain.Config) { reloadCalls++ },
	}
	if err := probeAndWriteModels(cfg, "aqp", []string{"same-model"}, []string{"same-model"}, nil, nil, "config.yaml", ops); err != nil {
		t.Fatalf("probeAndWriteModels: %v", err)
	}
	if reloadCalls != wantReloads {
		t.Fatalf("reload calls = %d, want %d (%s)", reloadCalls, wantReloads, reason)
	}
}

func TestProbeAndWriteModels_ReloadsAfterCapsOnlyPersist(t *testing.T) {
	assertCapsOnlyReload(t, true, nil, 1, "caps persisted → daemon must re-read model_caps.json")
}

// TestProbeAndWriteModels_NoReloadOnProbeErrorWithoutChange: when the probe
// infra failed (nothing persisted to model_caps.json) AND the model list is
// unchanged, no daemon signal is needed.
func TestProbeAndWriteModels_NoReloadOnProbeErrorWithoutChange(t *testing.T) {
	assertCapsOnlyReload(t, false, errors.New("provider unavailable"), 0, "nothing persisted, nothing changed")
}

// TestProbeAndWriteModels_NoReloadWhenCapsPersistFails: the probe ran and
// produced a fresh matrix, but persisting it to model_caps.json FAILED — the
// daemon must NOT be signalled: a SIGHUP would make it re-read the OLD file
// (or clobber nothing), i.e. the reload condition is "verdicts landed on
// disk", not merely "the probe succeeded". The persist failure itself is
// already surfaced to the user by persistModelCaps's stderr warning.
func TestProbeAndWriteModels_NoReloadWhenCapsPersistFails(t *testing.T) {
	assertCapsOnlyReload(t, false, nil, 0, "caps persist failed — the daemon must not re-read the stale file")
}

// TestProbeAndWriteModels_DisabledRideAlongUnprobed: disabled ids are
// excluded from the probe input, kept unconditionally (a disable override is
// not a callability verdict), and CANNOT mask the all-probe-failed safety
// net — a total outage on the probed subset still keeps that subset
// unvalidated instead of wiping it from config.
func TestProbeAndWriteModels_DisabledRideAlongUnprobed(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"aqp": {Models: []string{"dead-a", "dead-b", "off-a"}},
	}}
	var probeInput []string
	var written []string
	reloadCalls := 0
	ops := probeAndWriteModelsOps{
		filter: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) {
			return ids, nil
		},
		disabled: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) {
			probeIDs := make([]string, 0, len(ids))
			var disabledIDs []string
			for _, id := range ids {
				if id == "off-a" {
					disabledIDs = append(disabledIDs, id)
				} else {
					probeIDs = append(probeIDs, id)
				}
			}
			return probeIDs, disabledIDs
		},
		probe: func(_ *configdomain.Config, _ string, ids, disabledIDs []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, map[string]bool, bool, error) {
			probeInput = ids
			// The probe seam still RECEIVES the disabled ids (the production
			// impl uses them only to carry frozen verdicts through the
			// persist); the not-probed invariant is CheckProviderModels'
			// contract, covered in models_check_test.go.
			if !reflect.DeepEqual(disabledIDs, []string{"off-a"}) {
				t.Errorf("probe disabled ids = %v, want [off-a]", disabledIDs)
			}
			// Total outage: every probed model fails.
			drops := []DropReason{{Model: ids[0], Status: 401}, {Model: ids[1], Status: 401}}
			matrix := map[string]runtimewire.ModelProtocols{
				ids[0]: {Chat: runtimewire.Unknown},
				ids[1]: {Chat: runtimewire.Unknown},
			}
			return nil, drops, matrix, nil, nil, true, nil
		},
		display: func(gotCfg *configdomain.Config, _ string, _ []string, dropped []DropReason, _ map[string]runtimewire.ModelProtocols, _ map[string]string, perr error, allFailed bool) {
			if perr != nil || !allFailed {
				t.Fatalf("display state = perr %v allFailed %v, want the outage recognized", perr, allFailed)
			}
			if len(dropped) != 2 {
				t.Fatalf("display drops = %v, want both probed failures surfaced", dropped)
			}
			if got := gotCfg.Providers["aqp"].Models; len(got) != 3 {
				t.Fatalf("display models = %v, want all three retained (outage fallback + disabled)", got)
			}
		},
		write: func(_, _ string, names []string) error {
			written = append([]string(nil), names...)
			return nil
		},
		reload: func([]string, *configdomain.Config) { reloadCalls++ },
	}

	if err := probeAndWriteModels(cfg, "aqp", []string{"dead-a", "dead-b", "off-a"}, []string{"dead-a", "dead-b", "off-a"}, nil, nil, "config.yaml", ops); err != nil {
		t.Fatalf("probeAndWriteModels: %v", err)
	}
	if !reflect.DeepEqual(probeInput, []string{"dead-a", "dead-b"}) {
		t.Errorf("probe input = %v, want the disabled id excluded", probeInput)
	}
	// All three were already configured, so the outage fallback makes no
	// config change; the fresh verdicts still trigger a daemon reload.
	if len(written) != 0 {
		t.Errorf("written = %v, want no config write", written)
	}
	if reloadCalls != 1 {
		t.Errorf("reload calls = %d, want 1", reloadCalls)
	}
}

// --- refreshProviderModels: pool must fetch ONCE (not per-account) ---

// TestRefreshProviderModelsOnceForPool verifies that refreshing a pooled parent
// hits the upstream /models exactly once. The model list is per-upstream, not
// per-account, so fanning out across the pool is wasted work. The first virtual
// (id-sorted) is sufficient.
func TestRefreshProviderModelsOnceForPool(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "K1", "K2", "K3")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"object":"list","data":[{"id":"glm-5","object":"model"}]}`))
	}))
	defer srv.Close()
	cfg := &configdomain.Config{Listen: "127.0.0.1:1",
		Providers: map[string]configdomain.Provider{"zhipu": {OpenAIBaseURL: srv.URL + "/v1", Provider: "zhipu"}}}
	entries, err := RefreshProviderModelInfos(cfg, "zhipu")
	if err != nil {
		t.Fatalf("refreshProviderModels: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("/models hit %d times, want 1 (pool must not fan out)", got)
	}
	if len(entries) == 0 || entries[0].ID != "glm-5" {
		t.Fatalf("entries = %v, want [glm-5]", entries)
	}
}

// TestRefreshProviderModels_SingleAccount verifies a 1-account plural pool
// fetches exactly once via its virtual account.
func TestRefreshProviderModels_SingleAccount(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "SOLE-KEY")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"object":"list","data":[{"id":"glm-5.2","object":"model"}]}`))
	}))
	defer srv.Close()
	cfg := &configdomain.Config{Listen: "127.0.0.1:1",
		Providers: map[string]configdomain.Provider{"zhipu": {OpenAIBaseURL: srv.URL + "/v1", Provider: "zhipu"}}}
	entries, err := RefreshProviderModelInfos(cfg, "zhipu")
	if err != nil {
		t.Fatalf("refreshProviderModels: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("/models hit %d times, want 1", got)
	}
	if len(entries) != 1 || entries[0].ID != "glm-5.2" {
		t.Fatalf("entries = %v, want [glm-5.2]", entries)
	}
}

// TestRefreshProviderModels_Unknown asserts the unknown-provider error path.
func TestRefreshProviderModels_Unknown(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"a": {Provider: "static"}}}
	_, err := RefreshProviderModelInfos(cfg, "nope")
	if err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Errorf("unknown provider: err=%v want 'unknown provider'", err)
	}
}

// TestPoolVirtuals verifies poolVirtuals resolves a multi-account parent to its
// sorted virtual ids, and returns false for single-account / unknown providers.
func TestPoolVirtuals(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "KEY-A", "KEY-C", "KEY-B")
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}}

	vids, pooled := PoolVirtuals(cfg, "zhipu")
	if !pooled {
		t.Fatal("pooled=true want true for 3-account pool")
	}
	if len(vids) != 3 {
		t.Fatalf("len(vids)=%d want 3", len(vids))
	}
	// vids must be sorted (id-derived suffixes, not the raw keys).
	for i := 1; i < len(vids); i++ {
		if vids[i-1] >= vids[i] {
			t.Errorf("vids not sorted: %v", vids)
		}
	}
	// Each virtual id carries the parent prefix.
	for _, v := range vids {
		if !strings.HasPrefix(v, "zhipu#") {
			t.Errorf("virtual %q missing zhipu# prefix", v)
		}
	}

	// No pool → not pooled.
	home2 := t.TempDir()
	t.Setenv("HOME", home2)
	if _, pooled := PoolVirtuals(cfg, "zhipu"); pooled {
		t.Error("no pool: pooled=true want false")
	}

	// Unknown provider → not pooled.
	if _, pooled := PoolVirtuals(cfg, "nope"); pooled {
		t.Error("unknown provider: pooled=true want false")
	}
}

func TestFilterKnownDroppedProbeIDs(t *testing.T) {
	ids := []string{"live", "dead", "fresh", "pending", "account", "configured-drop", "accepted"}
	existing := []string{"live", "configured-drop"}
	upstream := map[string]runtimewire.ModelUpstream{
		"live":            {Present: true},
		"dead":            {Present: true, Dropped: true},
		"pending":         {Present: true, Pending: true},
		"account":         {Present: true},
		"configured-drop": {Present: true, Dropped: true},
		"accepted":        {Present: true, Callable: true},
	}
	got := filterKnownDroppedProbeIDs(ids, existing, upstream, false)
	want := []string{"live", "fresh", "pending", "configured-drop", "accepted"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("default probe ids = %v, want %v", got, want)
	}
	if got := filterKnownDroppedProbeIDs(ids, existing, upstream, true); !reflect.DeepEqual(got, ids) {
		t.Fatalf("forced probe ids = %v, want %v", got, ids)
	}
}

func TestSplitCachedCallableIDs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	prov := configdomain.Provider{Provider: "static", OpenAIBaseURL: "http://example.test/v1"}
	tsProv := configdomain.Provider{Provider: "typesafe", DecisionsBaseURL: "http://ts.example.test"}
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"zp": prov, "ts": tsProv}}
	settled := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.No}
	partial := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.Unknown, AnthropicCause: runtimewire.ModelLegTransient, Responses: runtimewire.No}
	allNo := runtimewire.ModelProtocols{Chat: runtimewire.No, Anthropic: runtimewire.No, Responses: runtimewire.No}
	if err := runtimewire.SaveModelCapsFile(modelCapsFilePath(), map[string]runtimewire.ProviderModelCaps{
		"zp": {
			Fingerprint: providerbuild.ProtocolConfigFingerprint(prov),
			ProbedAt:    time.Now(),
			Models: map[string]runtimewire.ModelProtocols{
				"cached":   settled,
				"partial":  partial,
				"unproven": allNo,
				"delisted": settled,
				"fresh":    settled, // not in existing — still probed
			},
		},
		"ts": {
			Fingerprint: providerbuild.ProtocolConfigFingerprint(tsProv),
			ProbedAt:    time.Now(),
			Models:      map[string]runtimewire.ModelProtocols{"jev-ok": allNo, "jev-boot": allNo},
			Upstream: map[string]runtimewire.ModelUpstream{
				"jev-ok": {Present: true, Callable: true},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ids := []string{"cached", "partial", "unproven", "delisted", "fresh"}
	existing := []string{"cached", "partial", "unproven", "delisted"}
	fetched := []string{"cached", "partial", "unproven", "fresh"}

	// Live list default refresh: only configured + non-delisted + settled callable is cached.
	toProbe, cached, cachedCaps := splitCachedCallableIDs(cfg, "zp", ids, existing, fetched, true, false)
	if want := []string{"partial", "unproven", "delisted", "fresh"}; !reflect.DeepEqual(toProbe, want) {
		t.Fatalf("live default toProbe = %v, want %v", toProbe, want)
	}
	if want := []string{"cached"}; !reflect.DeepEqual(cached, want) || cachedCaps["cached"] != settled {
		t.Fatalf("live default cached = %v caps=%+v, want [cached] with %+v", cached, cachedCaps, settled)
	}

	// Previously delisted model already probed and kept (Present=false in ledger)
	// is not newly delisted and reuses its cache on subsequent default refreshes.
	loaded, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil {
		t.Fatal(err)
	}
	zpEntry := loaded["zp"]
	zpEntry.Upstream = map[string]runtimewire.ModelUpstream{
		"cached":   {Present: true, Callable: true},
		"delisted": {Present: false, Callable: true},
	}
	loaded["zp"] = zpEntry
	if err := runtimewire.SaveModelCapsFile(modelCapsFilePath(), loaded); err != nil {
		t.Fatal(err)
	}
	toProbe, cached, _ = splitCachedCallableIDs(cfg, "zp", ids, existing, fetched, true, false)
	if want := []string{"partial", "unproven", "fresh"}; !reflect.DeepEqual(toProbe, want) {
		t.Fatalf("already-unlisted toProbe = %v, want %v", toProbe, want)
	}
	if want := []string{"cached", "delisted"}; !reflect.DeepEqual(cached, want) {
		t.Fatalf("already-unlisted cached = %v, want %v", cached, want)
	}
	// Restore empty upstream ledger for the remaining subcases.
	zpEntry.Upstream = nil
	loaded["zp"] = zpEntry
	if err := runtimewire.SaveModelCapsFile(modelCapsFilePath(), loaded); err != nil {
		t.Fatal(err)
	}

	// --force re-probes everything.
	toProbe, cached, cachedCaps = splitCachedCallableIDs(cfg, "zp", ids, existing, fetched, true, true)
	if !reflect.DeepEqual(toProbe, ids) || len(cached) != 0 || len(cachedCaps) != 0 {
		t.Fatalf("forced = probe %v cached %v caps %v, want all probed", toProbe, cached, cachedCaps)
	}

	// Fallback (!liveList): delisted check does not apply, so delisted is cached too.
	toProbe, cached, _ = splitCachedCallableIDs(cfg, "zp", ids, existing, nil, false, false)
	if want := []string{"partial", "unproven", "fresh"}; !reflect.DeepEqual(toProbe, want) {
		t.Fatalf("non-live toProbe = %v, want %v", toProbe, want)
	}
	if want := []string{"cached", "delisted"}; !reflect.DeepEqual(cached, want) {
		t.Fatalf("non-live cached = %v, want %v", cached, want)
	}

	// Stale fingerprint invalidates cache.
	staleCfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"zp": {Provider: "static", OpenAIBaseURL: "http://changed.example.test/v1"},
	}}
	toProbe, cached, _ = splitCachedCallableIDs(staleCfg, "zp", ids, existing, fetched, true, false)
	if !reflect.DeepEqual(toProbe, ids) || len(cached) != 0 {
		t.Fatalf("stale fingerprint = probe %v cached %v, want all probed", toProbe, cached)
	}

	// Decisions provider: requires Upstream.Callable proof.
	toProbe, cached, _ = splitCachedCallableIDs(cfg, "ts", []string{"jev-ok", "jev-boot"}, []string{"jev-ok", "jev-boot"}, []string{"jev-ok", "jev-boot"}, true, false)
	if want := []string{"jev-boot"}; !reflect.DeepEqual(toProbe, want) {
		t.Fatalf("decisions toProbe = %v, want %v", toProbe, want)
	}
	if want := []string{"jev-ok"}; !reflect.DeepEqual(cached, want) {
		t.Fatalf("decisions cached = %v, want %v", cached, want)
	}
}

func TestProbeAndWriteModelsWithUpstream_ReusesCachedCallableVerdicts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	prov := configdomain.Provider{Provider: "static", OpenAIBaseURL: "http://example.test/v1", Models: []string{"cached", "off"}}
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"zp": prov}}
	settled := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.No}
	if err := runtimewire.SaveModelCapsFile(modelCapsFilePath(), map[string]runtimewire.ProviderModelCaps{
		"zp": {
			Fingerprint: providerbuild.ProtocolConfigFingerprint(prov),
			ProbedAt:    time.Now(),
			Models:      map[string]runtimewire.ModelProtocols{"cached": settled, "off": settled},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var probedIDs, carriedIDs []string
	var displayProtocols map[string]runtimewire.ModelProtocols
	var displayAllFailed bool
	writeCalls := 0
	pendingVerdict := runtimewire.ModelProtocols{
		Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegTransient, Anthropic: runtimewire.No, Responses: runtimewire.No,
	}
	ops := probeAndWriteModelsOps{
		filter: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		disabled: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) {
			return []string{"cached", "new-bad", "new-pending"}, []string{"off"}
		},
		cached: splitCachedCallableIDs,
		probe: func(_ *configdomain.Config, _ string, ids, carry []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, map[string]bool, bool, error) {
			probedIDs = append([]string(nil), ids...)
			carriedIDs = append([]string(nil), carry...)
			// Of the two newly-listed models one fails 404 and the other only
			// answers a transient unknown (still pending); cached + disabled
			// are not probed and must not inherit that pending mark.
			return []string{"new-pending"}, []DropReason{{Model: "new-bad", Status: 404, Reason: "chat HTTP 404"}},
				map[string]runtimewire.ModelProtocols{"new-pending": pendingVerdict}, map[string]bool{}, map[string]bool{"new-pending": true}, true, nil
		},
		display: func(_ *configdomain.Config, _ string, _ []string, _ []DropReason, protocols map[string]runtimewire.ModelProtocols, _ map[string]string, _ error, allFailed bool) {
			displayProtocols = protocols
			displayAllFailed = allFailed
		},
		write:  func(string, string, []string) error { writeCalls++; return nil },
		reload: func([]string, *configdomain.Config) {},
	}

	fetched := []string{"cached", "off", "new-bad", "new-pending"}
	if err := probeAndWriteModelsWithUpstream(cfg, "zp", fetched, []string{"cached", "off"}, nil, nil, "config.yaml", fetched, true, ops); err != nil {
		t.Fatalf("probeAndWriteModelsWithUpstream: %v", err)
	}
	if !reflect.DeepEqual(probedIDs, []string{"new-bad", "new-pending"}) {
		t.Fatalf("probed ids = %v, want only the two new models", probedIDs)
	}
	if !reflect.DeepEqual(carriedIDs, []string{"off", "cached"}) {
		t.Fatalf("carried ids passed to probe = %v, want [off cached]", carriedIDs)
	}
	if displayAllFailed {
		t.Fatal("allProbeFailed tripped despite healthy cached models")
	}
	if displayProtocols["cached"] != settled {
		t.Fatalf("display protocols[cached] = %+v, want %+v", displayProtocols["cached"], settled)
	}
	if !reflect.DeepEqual(cfg.Providers["zp"].Models, []string{"cached", "off"}) || writeCalls != 0 {
		t.Fatalf("final models = %v writeCalls=%d, want [cached off] unchanged", cfg.Providers["zp"].Models, writeCalls)
	}
	loaded, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil {
		t.Fatal(err)
	}
	up := loaded["zp"].Upstream
	if !up["cached"].Callable || up["cached"].Dropped || up["cached"].Pending {
		t.Fatalf("upstream[cached] = %+v, want Callable=true Dropped=false Pending=false", up["cached"])
	}
	if !up["new-bad"].Dropped || up["new-bad"].Pending {
		t.Fatalf("upstream[new-bad] = %+v, want Dropped=true Pending=false", up["new-bad"])
	}
	if up["new-pending"].Dropped || !up["new-pending"].Pending || up["new-pending"].Callable {
		t.Fatalf("upstream[new-pending] = %+v, want Pending=true Dropped=false Callable=false", up["new-pending"])
	}
}

func TestProbeAndWriteModelsNewUnknownStaysOutOfConfig(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"aqp": {Models: []string{"old-model"}},
	}}
	var written []string
	writeCalls := 0
	reloadCalls := 0
	ops := probeAndWriteModelsOps{
		filter:   func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		disabled: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		probe: func(_ *configdomain.Config, _ string, ids, _ []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, map[string]bool, bool, error) {
			return ids, nil, map[string]runtimewire.ModelProtocols{
				"old-model": {Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegTransient, Anthropic: runtimewire.No, Responses: runtimewire.No},
				"new-model": {Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegTransient, Anthropic: runtimewire.No, Responses: runtimewire.No},
			}, map[string]bool{"old-model": false, "new-model": false}, map[string]bool{"old-model": true, "new-model": true}, true, nil
		},
		display: func(*configdomain.Config, string, []string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]string, error, bool) {
		},
		write: func(_ string, _ string, names []string) error {
			writeCalls++
			written = append([]string(nil), names...)
			return nil
		},
		reload: func([]string, *configdomain.Config) { reloadCalls++ },
	}
	if err := probeAndWriteModels(cfg, "aqp", []string{"old-model", "new-model"}, []string{"old-model"}, nil, nil, "config.yaml", ops); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Providers["aqp"].Models; !reflect.DeepEqual(got, []string{"old-model"}) {
		t.Fatalf("config models = %v, want only the configured model", got)
	}
	if writeCalls != 0 || len(written) != 0 {
		t.Fatalf("unknown new model was written: calls=%d models=%v", writeCalls, written)
	}
	if reloadCalls != 1 {
		t.Fatalf("reload calls = %d, want 1 for the persisted verdict/ledger", reloadCalls)
	}
}

// TestPartitionNewUncalledModels: a configured id stays whatever the probe
// said; a new id enters only when the probe PROVED it callable. The proof is
// the probe's own — not a reading of the protocol matrix — so a model with no
// leg in the matrix (a decisions-protocol model) is judged like any other.
func TestPartitionNewUncalledModels(t *testing.T) {
	accepted, pending := partitionNewUncalledModels(
		[]string{"configured-unproven", "new-proven", "new-unproven"},
		map[string]bool{"new-proven": true},
		[]string{"configured-unproven"})
	if want := []string{"configured-unproven", "new-proven"}; !reflect.DeepEqual(accepted, want) {
		t.Errorf("accepted = %v, want %v", accepted, want)
	}
	if want := []string{"new-unproven"}; !reflect.DeepEqual(pending, want) {
		t.Errorf("pending = %v, want %v", pending, want)
	}
}

func TestPersistModelCapsFingerprintChangeDropsUpstreamLedger(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldCfg := configdomain.Provider{Provider: "static", OpenAIBaseURL: "http://old.example/v1"}
	newCfg := configdomain.Provider{Provider: "static", OpenAIBaseURL: "http://new.example/v1"}
	now := time.Now()
	if err := runtimewire.SaveModelCapsFile(modelCapsFilePath(), map[string]runtimewire.ProviderModelCaps{
		"zp": {
			Fingerprint: providerbuild.ProtocolConfigFingerprint(oldCfg), ProbedAt: now,
			Models:   map[string]runtimewire.ModelProtocols{"m": {Chat: runtimewire.Yes}},
			Upstream: map[string]runtimewire.ModelUpstream{"m": {FirstSeen: now, LastSeen: now, Present: true}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if !persistModelCaps("zp", newCfg, map[string]runtimewire.ModelProtocols{"m": {Chat: runtimewire.Yes}}, nil) {
		t.Fatal("persistModelCaps failed")
	}
	loaded, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded["zp"].Upstream; len(got) != 0 {
		t.Fatalf("stale upstream ledger survived fingerprint change: %+v", got)
	}
}

// TestWriteProviderModelsRewritesStoreEntry: the locked load→mutate→write
// replaces only the provider's models in the provider.json store (absorbing
// and stripping the yaml's providers: section in the same mutation),
// preserving every other yaml section and comment.
func TestWriteProviderModelsRewritesModelsSequence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".model-proxy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := configdomain.SaveProviderStore(configdomain.ProviderStorePath(), map[string]configdomain.Provider{
		"aqp":   {Provider: "aqp", OpenAIBaseURL: "https://example.com", Models: []string{"old-a", "old-b"}},
		"other": {Provider: "static", OpenAIBaseURL: "https://other.example.com", Models: []string{"untouched"}},
	}); err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	original := `# top comment
listen: 127.0.0.1:15721
routes:
  glm: [{provider: aqp, model: old-a}]
`
	if err := os.WriteFile(configFile, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := WriteProviderModels(configFile, "aqp", []string{"new-b", "new-a"}); err != nil {
		t.Fatalf("WriteProviderModels: %v", err)
	}

	store, err := configdomain.LoadProviderStore(configdomain.ProviderStorePath())
	if err != nil {
		t.Fatal(err)
	}
	if got := store["aqp"].Models; !reflect.DeepEqual(got, []string{"new-b", "new-a"}) {
		t.Errorf("aqp models = %v, want [new-b new-a] in caller order", got)
	}
	if got := store["aqp"].OpenAIBaseURL; got != "https://example.com" {
		t.Errorf("aqp base url = %q, want preserved", got)
	}
	if got := store["other"].Models; !reflect.DeepEqual(got, []string{"untouched"}) {
		t.Errorf("other provider models = %v, want untouched", got)
	}

	// config.yaml is untouched (providers live solely in provider.json).
	data, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != original {
		t.Errorf("config.yaml unexpectedly modified:\n%s", data)
	}
}

// TestWriteProviderModelsUnknownProvider: rewriting a provider absent from the
// effective set fails without touching the yaml or creating a store.
func TestWriteProviderModelsUnknownProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	original := "listen: 127.0.0.1:15721\nproviders:\n  aqp: {provider_id: aqp, openai_base_url: https://example.com, models: [m1]}\n"
	if err := os.WriteFile(configFile, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	err := WriteProviderModels(configFile, "ghost", []string{"m2"})
	if err == nil || !strings.Contains(err.Error(), `"ghost"`) {
		t.Fatalf("error = %v, want provider-not-found naming the provider", err)
	}
	data, _ := os.ReadFile(configFile)
	if string(data) != original {
		t.Errorf("config modified on failure:\n%s", data)
	}
	if _, statErr := os.Stat(configdomain.ProviderStorePath()); !os.IsNotExist(statErr) {
		t.Errorf("store created on failure: stat err = %v", statErr)
	}
}

// TestWriteProviderModelsMissingConfig: a missing config file surfaces the
// read error instead of creating one from scratch.
func TestWriteProviderModelsMissingConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	err := WriteProviderModels(configFile, "aqp", []string{"m1"})
	if err == nil {
		t.Fatal("expected an error for a missing config file")
	}
	if _, statErr := os.Stat(configFile); !os.IsNotExist(statErr) {
		t.Errorf("config file created from scratch: stat err = %v", statErr)
	}
}

// TestWriteProviderModelsRejectsInvalidResult: a would-be store state that
// violates the provider rules (alias key outside models) is refused and
// nothing hits disk.
func TestWriteProviderModelsRejectsInvalidResult(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	// No providers in the yaml: the store is the authority here, so the
	// seeded alias survives into the mutation (yaml entries would win over
	// the store and drop it).
	if err := os.WriteFile(configFile, []byte("listen: 127.0.0.1:15721\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed an alias whose key the new model list no longer contains.
	storePath := configdomain.ProviderStorePath()
	if err := configdomain.SaveProviderStore(storePath, map[string]configdomain.Provider{
		"aqp": {Provider: "aqp", OpenAIBaseURL: "https://example.com", Models: []string{"m1"}, Alias: map[string]string{"m1": "m1x"}},
	}); err != nil {
		t.Fatal(err)
	}
	yamlBefore, _ := os.ReadFile(configFile)
	if err := WriteProviderModels(configFile, "aqp", []string{"m2"}); err == nil {
		t.Fatal("expected validation error (alias key m1 no longer in models)")
	}
	if after, _ := os.ReadFile(configFile); string(after) != string(yamlBefore) {
		t.Error("rejected write touched the yaml")
	}
	store, err := configdomain.LoadProviderStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := store["aqp"].Models; !reflect.DeepEqual(got, []string{"m1"}) {
		t.Errorf("rejected write changed the store: %v", got)
	}
}

// --- fetchProviderModels: unknown provider ---

func TestFetchProviderModels_Unknown(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"a": {OpenAIBaseURL: "http://x", Provider: "static"}}}
	_, err := FetchProviderModels(cfg, "nope")
	if err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Errorf("unknown provider: err=%v", err)
	}
}

// fetchProviderModels' happy path needs a provider whose FetchModels doesn't
// require a cred file. buildProviders wires real auth (reads cred files), so we
// can't easily inject a mock — covered indirectly by provider-side
// TestZhipuFetchModels_FromEndpoint instead.

// --- listArkAgentPlanModelIDs: no AK/SK → error ---

func TestListArkAgentPlanModelIDs_NoCreds(t *testing.T) {
	// loadVolcengineCreds reads ~/.model-proxy/<provName>_apikey.json. With HOME
	// in a temp dir, the file is absent → error.
	t.Setenv("HOME", t.TempDir())
	_, err := providerbuild.ListArkAgentPlanModelIDs(context.Background(), "volcengine", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "AK/SK") {
		t.Errorf("no creds: err=%v want AK/SK error", err)
	}
}

func TestListArkAgentPlanModelIDs_DeadProxy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	credDir := filepath.Join(home, ".model-proxy")
	os.MkdirAll(credDir, 0o700)
	os.WriteFile(filepath.Join(credDir, "volcengine_apikey.json"),
		[]byte(`{"api_key":"ark","access_key":"AK","secret_key":"SK"}`), 0o600)
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := dead.Listener.Addr().String()
	dead.Close()
	t.Setenv("HTTPS_PROXY", "http://"+addr)
	t.Setenv("HTTP_PROXY", "http://"+addr)
	// Empty AK/SK: the legacy single-account file (on disk, with AK/SK) feeds
	// the signed call, which then dies on the dead proxy.
	_, err := providerbuild.ListArkAgentPlanModelIDs(context.Background(), "volcengine", "", "", "")
	if err == nil {
		t.Error("listArkAgentPlanModelIDs (dead proxy): want error, got nil")
	}
}

type reproDecisionsProv struct{}

func (*reproDecisionsProv) AuthHeaders(*http.Request) error                              { return nil }
func (*reproDecisionsProv) Refresh() error                                               { return nil }
func (*reproDecisionsProv) RewriteRequest(u string, b []byte, _ string) (string, []byte) { return u, b }
func (*reproDecisionsProv) Quota() (*provider.QuotaSnapshot, error)                      { return nil, nil }
func (*reproDecisionsProv) FetchModels(context.Context) ([]string, error)                { return nil, nil }
func (*reproDecisionsProv) ExtraHeaders(*http.Request, []byte, string, string)           {}
func (*reproDecisionsProv) FilterModelIDs(ids []string) ([]string, []string)             { return ids, nil }
func (*reproDecisionsProv) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{Method: http.MethodPost, Path: "/systemone", Body: []byte(`{"model":"` + modelID + `"}`)}
}

// F21 [P1]: CLI models refresh on a decisions provider (typesafe) records
// protocols[id] = {Chat:No, Anthropic:No, Responses:No} even when a new model
// encounters a transient 503. persistUpstreamLedger then computes
// record.Pending = matrix.ProbePending() == false, so filterKnownDroppedProbeIDs
// permanently skips the new model on every future non-force refresh.
func TestRepro_DecisionsNewModelTransientFailureSetsPendingFalse(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Upstream decisions endpoint returns transient 503 for new model "jev-new".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"overloaded"}`))
	}))
	defer srv.Close()

	provCfg := configdomain.Provider{
		Provider:         "typesafe",
		DecisionsBaseURL: srv.URL,
		Models:           []string{"jev-old"},
	}

	// 1. Probe new model "jev-new" via decisions path -> kept with callable=false.
	kept, dropped, protocols, callable, probePending, _, err := checkDecisionsProviderModels(
		"typesafe", provCfg, &reproDecisionsProv{}, srv.Client(), []string{"jev-new"}, nil,
	)
	if err != nil {
		t.Fatalf("checkDecisionsProviderModels: %v", err)
	}
	if len(dropped) != 0 || len(kept) != 1 || callable["jev-new"] {
		t.Fatalf("unexpected probe result: kept=%v dropped=%v callable=%v", kept, dropped, callable)
	}

	// 2. Partition moves uncalled new model "jev-new" into pending.
	_, pending := partitionNewUncalledModels(kept, callable, []string{"jev-old"})
	if len(pending) != 1 || pending[0] != "jev-new" {
		t.Fatalf("partitionNewUncalledModels pending=%v, want [jev-new]", pending)
	}

	// 3. Persist upstream ledger — BUG: reads matrix.ProbePending() == false!
	persistUpstreamLedger("typesafe", provCfg, []string{"jev-old"}, []string{"jev-old", "jev-new"},
		protocols, callable, probePending, dropped, pending, nil)

	// 4. Reload ledger and run next non-force refresh's filterKnownDroppedProbeIDs.
	caps, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil {
		t.Fatalf("LoadModelCaps: %v", err)
	}
	rec := caps["typesafe"].Upstream["jev-new"]
	toProbe := filterKnownDroppedProbeIDs([]string{"jev-old", "jev-new"}, []string{"jev-old"}, caps["typesafe"].Upstream, false)

	foundNew := false
	for _, id := range toProbe {
		if id == "jev-new" {
			foundNew = true
		}
	}
	if !rec.Pending || !foundNew {
		t.Fatalf("BUG REPRODUCED: decisions new model 'jev-new' after transient 503 persisted Pending=%v (want true) and next refresh probe list=%v permanently skips it",
			rec.Pending, toProbe)
	}
}

// Regression: d52cd23b set Pending=true for EVERY model partitioned into
// pending, including ones whose only answers were quota/auth, so each default
// `models refresh` re-probed them against the exhausted account (CLI.md:
// those wait for --force). The ledger now stores the probe's own pending
// verdict.
func TestPersistUpstreamLedgerQuotaOnlyNewModelIsNotPending(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	provCfg := configdomain.Provider{Provider: "zhipu", OpenAIBaseURL: "https://example.invalid/v1", Models: []string{"glm-old"}}
	quota := runtimewire.ModelProtocols{
		Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegQuota,
		Anthropic: runtimewire.No, Responses: runtimewire.No,
	}
	transient := runtimewire.ModelProtocols{
		Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegTransient,
		Anthropic: runtimewire.No, Responses: runtimewire.No,
	}
	protocols := map[string]runtimewire.ModelProtocols{"glm-quota": quota, "glm-flaky": transient}
	callable := map[string]bool{"glm-quota": false, "glm-flaky": false}
	probePending := map[string]bool{"glm-flaky": true}
	if !persistUpstreamLedger("zhipu", provCfg, []string{"glm-old"}, []string{"glm-old", "glm-quota", "glm-flaky"},
		protocols, callable, probePending, nil, []string{"glm-quota", "glm-flaky"}, nil) {
		t.Fatal("persistUpstreamLedger failed")
	}
	caps, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil {
		t.Fatal(err)
	}
	upstream := caps["zhipu"].Upstream
	if upstream["glm-quota"].Pending {
		t.Errorf("quota-only new model persisted Pending=true")
	}
	if !upstream["glm-flaky"].Pending {
		t.Errorf("transient new model persisted Pending=false")
	}
	toProbe := filterKnownDroppedProbeIDs([]string{"glm-old", "glm-quota", "glm-flaky"}, []string{"glm-old"}, upstream, false)
	for _, id := range toProbe {
		if id == "glm-quota" {
			t.Errorf("default refresh re-probes quota-only model: %v", toProbe)
		}
	}
}
