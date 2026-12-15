package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// refreshFakeProv is a provider.Provider stub: FetchModels/FilterModelIDs are
// scripted; the probe shape is the OpenAI default (matching baseProbe) so
// probe.ProbeModelProtocols exercises the real request-build path.
type refreshFakeProv struct {
	fetched      []string
	fetchErr     error
	fetchContext func(context.Context) ([]string, error)
}

func (f *refreshFakeProv) AuthHeaders(req *http.Request) error {
	req.Header.Set("Authorization", "Bearer k")
	return nil
}
func (f *refreshFakeProv) Refresh() error { return nil }
func (f *refreshFakeProv) RewriteRequest(url string, body []byte, path string) (string, []byte) {
	return url, body
}
func (f *refreshFakeProv) Quota() (*provider.QuotaSnapshot, error) { return nil, nil }
func (f *refreshFakeProv) FetchModels(ctx context.Context) ([]string, error) {
	if f.fetchContext != nil {
		return f.fetchContext(ctx)
	}
	return f.fetched, f.fetchErr
}
func (f *refreshFakeProv) ExtraHeaders(*http.Request, []byte, string, string) {}
func (f *refreshFakeProv) FilterModelIDs(ids []string) ([]string, []string) {
	return ids, nil
}
func (f *refreshFakeProv) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{
		Method: http.MethodPost,
		Path:   "/chat/completions",
		Body:   []byte(`{"model":"` + modelID + `","messages":[{"role":"user","content":"hi"}],"max_tokens":1}`),
	}
}

// refreshHarness wires a AdminService with scripted ports around one provider and
// records the side effects (config writes land on a real file; reload and
// cache-replace are spies).
type refreshHarness struct {
	service  *AdminService
	reload   *reloadSpy
	mu       sync.Mutex
	replaced map[string]runtimewire.ModelProtocols
	replaceN int
}

func newRefreshHarness(t *testing.T, cfg *configdomain.Config, configFile string, impl provider.Provider) *refreshHarness {
	t.Helper()
	h := &refreshHarness{reload: &reloadSpy{}}
	// One stable store dir: the refresh write path persists providers.<name>.
	// models into the provider.json store (HomeDir-anchored), never the yaml.
	home := t.TempDir()
	seedProviders(t, home, cfg.Providers)
	h.service = NewAdminService(Ports{
		ConfigFile: func() string { return configFile },
		HomeDir:    func() string { return home },
		Config:     func() *configdomain.Config { return cfg },
		ModelRefreshRuntime: func(string) ModelRefreshRuntime {
			return ModelRefreshRuntime{Config: cfg, Provider: impl, Fingerprint: "captured", Client: http.DefaultClient}
		},
		Reload: h.reload.fn(),
		ModelCapsReplace: func(_ string, fingerprint string, models map[string]runtimewire.ModelProtocols) bool {
			if fingerprint != "captured" {
				t.Errorf("refresh lost captured fingerprint: %q", fingerprint)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			h.replaceN++
			h.replaced = models
			return true
		},
	})
	return h
}

func (h *refreshHarness) replacedMatrix() (map[string]runtimewire.ModelProtocols, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.replaced, h.replaceN
}

func writeRefreshConfig(t *testing.T, baseURL, models string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	contents := "listen: 127.0.0.1:8080\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func refreshTestConfig(baseURL string, models []string) *configdomain.Config {
	return &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zp": {Provider: "zhipu", OpenAIBaseURL: baseURL, Models: models},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
}

// configModels reads providers.zp.models back from the harness's provider
// store — the write target of the refresh path (the yaml fixture's providers:
// block is absorbed and stripped by the same mutation).
func (h *refreshHarness) configModels(t *testing.T, name string) []string {
	t.Helper()
	return readProviderStore(t, h.service)[name].Models
}

func TestPrepareModelsRefreshReturnsDiffBeforeProbe(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		if strings.Contains(string(body), "gone") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProbe()
	configFile := writeRefreshConfig(t, srv.URL, "live, gone")
	cfg := refreshTestConfig(srv.URL, []string{"live", "gone"})
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"live", "new"}})

	immediate, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil {
		t.Fatalf("PrepareModelsRefresh: %v", err)
	}
	if job == nil {
		t.Fatal("expected an async probe job")
	}
	if !reflect.DeepEqual(immediate.UpstreamAdded, []string{"new"}) || !reflect.DeepEqual(immediate.UpstreamDelisted, []string{"gone"}) {
		t.Fatalf("immediate diff = added %v delisted %v", immediate.UpstreamAdded, immediate.UpstreamDelisted)
	}
	if !immediate.Probing || immediate.Total != 3 {
		t.Fatalf("immediate = %+v, want probing with 3 candidates", immediate)
	}
	done := make(chan error, 1)
	go func() { done <- job.Run(context.Background()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not start")
	}
	status := h.service.ModelsDocument().Refreshes["zp"]
	if status.State != "running" || status.Total != 3 {
		t.Fatalf("running status = %+v", status)
	}
	releaseProbe()
	if err := <-done; err != nil {
		t.Fatalf("job.Run: %v", err)
	}
	final := job.Result()
	if !reflect.DeepEqual(final.Added, []string{"new"}) || !reflect.DeepEqual(final.Removed, []string{"gone"}) {
		t.Fatalf("final config diff = added %v removed %v", final.Added, final.Removed)
	}
	if got := h.configModels(t, "zp"); !reflect.DeepEqual(got, []string{"live", "new"}) {
		t.Fatalf("config models = %v, want [live new]", got)
	}
	status = h.service.ModelsDocument().Refreshes["zp"]
	if status.State != "done" || status.Result == nil || status.Result.ConfigUpdated != true {
		t.Fatalf("done status = %+v", status)
	}
}

func TestPrepareModelsRefreshSkipsKnownDroppedUnlessForced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	configFile := writeRefreshConfig(t, srv.URL, "live")
	cfg := refreshTestConfig(srv.URL, []string{"live"})
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"live", "dead", "fresh", "accepted"}})
	inner := h.service.ports.ModelRefreshRuntime
	h.service.ports.ModelRefreshRuntime = func(name string) ModelRefreshRuntime {
		runtime := inner(name)
		runtime.Upstream = map[string]runtimewire.ModelUpstream{
			"live":     {Present: true},
			"dead":     {Present: true, Dropped: true},
			"accepted": {Present: true, Callable: true},
		}
		return runtime
	}

	immediate, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil {
		t.Fatal(err)
	}
	if immediate.Total != 3 {
		t.Fatalf("default candidates = %d, want 3 (live + fresh + accepted-but-uncommitted; known dropped skipped)", immediate.Total)
	}
	job.Abort(errors.New("test complete"))
	immediate, forced, err := h.service.PrepareModelsRefresh(context.Background(), "zp", true)
	if err != nil {
		t.Fatal(err)
	}
	forced.Abort(errors.New("test complete"))
	if immediate.Total != 4 {
		t.Fatalf("forced candidates = %d, want all 4", immediate.Total)
	}
}

func TestModelsRefreshNewTransientModelStaysOutOfConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"No available capacity was found for the model"}}`))
	}))
	defer srv.Close()
	configFile := writeRefreshConfig(t, srv.URL, "")
	cfg := refreshTestConfig(srv.URL, nil)
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"mystery"}})
	old := modelsRefreshRetryDelays
	modelsRefreshRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	defer func() { modelsRefreshRetryDelays = old }()

	_, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("job.Run: %v", err)
	}
	final := job.Result()
	if final.ConfigUpdated || len(final.Added) != 0 || !reflect.DeepEqual(final.Pending, []string{"mystery"}) {
		t.Fatalf("final = %+v, want no config change and mystery pending", final)
	}
	if got := h.configModels(t, "zp"); len(got) != 0 {
		t.Fatalf("transient new model entered config: %v", got)
	}
}

// TestModelsRefreshDropsPlanPermissionDeniedModel: a 429 whose body carries a
// plan-permission denial (BigModel's "[1311][当前订阅套餐暂未开放<model>权限]")
// is a definitive negative — the model is dropped, not left pending and
// re-probed. Every 429 reaches the fold with rate-limit evidence; that
// generic reading must not pre-empt the plan-permission rule.
func TestModelsRefreshDropsPlanPermissionDeniedModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"1311","message":"[1311][当前订阅套餐暂未开放glm-5.3-flashx权限]"}}`))
	}))
	defer srv.Close()
	configFile := writeRefreshConfig(t, srv.URL, "")
	cfg := refreshTestConfig(srv.URL, nil)
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"planx"}})
	// A wrong "pending" verdict must not cost the test the real backoff.
	old := modelsRefreshRetryDelays
	modelsRefreshRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	defer func() { modelsRefreshRetryDelays = old }()

	_, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("job.Run: %v", err)
	}
	final := job.Result()
	if len(final.Pending) != 0 || len(final.ProbeDropped) != 1 || final.ProbeDropped[0].Model != "planx" {
		t.Fatalf("final = %+v, want planx probe-dropped and nothing pending", final)
	}
	if got := h.configModels(t, "zp"); len(got) != 0 {
		t.Fatalf("plan-denied model entered config: %v", got)
	}
}

func TestModelsRefreshRetriesConfiguredTransientWithoutConfigChange(t *testing.T) {
	var chatHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/completions" {
			if chatHits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"No available capacity was found for the model"}}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	configFile := writeRefreshConfig(t, srv.URL, "live")
	cfg := refreshTestConfig(srv.URL, []string{"live"})
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"live"}})
	old := modelsRefreshRetryDelays
	modelsRefreshRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	defer func() { modelsRefreshRetryDelays = old }()

	_, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("job.Run: %v", err)
	}
	if got := chatHits.Load(); got != 2 {
		t.Fatalf("configured transient chat hits = %d, want 2", got)
	}
	matrix, _ := h.replacedMatrix()
	if got := matrix["live"].Chat; got != runtimewire.Yes {
		t.Fatalf("final configured chat verdict = %s, want yes", got)
	}
	if job.Result().ConfigUpdated {
		t.Fatal("transient retry unexpectedly rewrote an unchanged config")
	}
}

// TestModelsRefreshRetryRoundReportsItsOwnProgress: total/completed count the
// current probe round. A retry round re-probes only the models whose verdict
// is still pending, so its progress restarts for that subset — a counter left
// at the first round's N/N shows a finished count under a refresh that is
// still spinning.
func TestModelsRefreshRetryRoundReportsItsOwnProgress(t *testing.T) {
	var flakyHits atomic.Int32
	retryArrived := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRetry := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path != "/chat/completions":
			w.WriteHeader(http.StatusNotFound)
		case strings.Contains(string(body), `"model":"steady"`):
			_, _ = w.Write([]byte(`{}`))
		case strings.Contains(string(body), `"model":"flaky"`):
			if flakyHits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"No available capacity was found for the model"}}`))
				return
			}
			// The retry round's probe parks here until the test has read the
			// status, so the counters are observed mid-round, never after it.
			close(retryArrived)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	// Registered AFTER defer srv.Close() so LIFO unblocks the handler before Close waits.
	defer releaseRetry()
	configFile := writeRefreshConfig(t, srv.URL, "steady, flaky")
	cfg := refreshTestConfig(srv.URL, []string{"steady", "flaky"})
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"steady", "flaky"}})
	// One retry round, due immediately: the delay is not what this test measures.
	old := modelsRefreshRetryDelays
	modelsRefreshRetryDelays = []time.Duration{time.Millisecond}
	defer func() { modelsRefreshRetryDelays = old }()

	_, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- job.Run(context.Background()) }()
	select {
	case <-retryArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("retry round never probed the pending model")
	}
	status := h.service.ModelsDocument().Refreshes["zp"]
	if status.State != "retrying" || status.Total != 1 || status.Completed != 0 {
		releaseRetry()
		t.Fatalf("retry-round status = %s %d/%d, want retrying 0/1 (the pending model only, counted from zero)",
			status.State, status.Completed, status.Total)
	}
	releaseRetry()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("job.Run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("job did not finish after the retry probe was released")
	}
	status = h.service.ModelsDocument().Refreshes["zp"]
	// The counters stay on the last round that ran.
	if status.State != "done" || status.Total != 1 || status.Completed != 1 {
		t.Fatalf("final status = %s %d/%d, want done 1/1", status.State, status.Completed, status.Total)
	}
	if final := job.Result(); len(final.Pending) != 0 || !reflect.DeepEqual(final.Kept, []string{"flaky", "steady"}) {
		t.Fatalf("final = %+v, want both models kept and nothing pending", final)
	}
}

// TestModelsRefreshDisabledModelIsNeverProbed locks the operator-disable
// contract on the daemon refresh: a disabled model draws no probe in a default
// OR a forced refresh, stays in the model list unconditionally and carries its
// stored verdict into the replaced matrix (the CLI twin pins the same rule in
// TestCheckProviderModels_DisabledNotProbed). The 2026-12-14 refresh report
// mistook the twelve retried models for disabled rows — they were dropped
// models outside the table; this test is the evidence that disabled rows
// cannot be probed.
func TestModelsRefreshDisabledModelIsNeverProbed(t *testing.T) {
	var offHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"model":"off"`) {
			offHits.Add(1)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	configFile := writeRefreshConfig(t, srv.URL, "live, off")
	cfg := refreshTestConfig(srv.URL, []string{"live", "off"})
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"live", "off"}})
	// A pending transient leg on the disabled model: were it probed, the retry
	// chain would pick it up too.
	stored := runtimewire.ModelProtocols{
		Chat: runtimewire.Yes, Anthropic: runtimewire.No,
		Responses: runtimewire.Unknown, ResponsesCause: runtimewire.ModelLegTransient,
	}
	inner := h.service.ports.ModelRefreshRuntime
	h.service.ports.ModelRefreshRuntime = func(name string) ModelRefreshRuntime {
		runtime := inner(name)
		runtime.Disabled = map[string]bool{"off": true}
		runtime.StoredModelCaps = func(model string) (runtimewire.ModelProtocols, bool) {
			return stored, model == "off"
		}
		return runtime
	}

	for _, force := range []bool{false, true} {
		immediate, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", force)
		if err != nil || job == nil {
			t.Fatalf("PrepareModelsRefresh(force=%v) = job %v, err %v", force, job, err)
		}
		if immediate.Total != 1 {
			t.Fatalf("force=%v candidates = %d, want 1 (the enabled model only)", force, immediate.Total)
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("job.Run(force=%v): %v", force, err)
		}
		if final := job.Result(); !reflect.DeepEqual(final.Kept, []string{"live", "off"}) {
			t.Fatalf("force=%v kept = %v, want the disabled model to ride along", force, final.Kept)
		}
		matrix, _ := h.replacedMatrix()
		if got, ok := matrix["off"]; !ok || got != stored {
			t.Fatalf("force=%v replaced verdict for the disabled model = %+v, %v; want its stored verdict carried as-is %+v", force, got, ok, stored)
		}
	}
	if got := offHits.Load(); got != 0 {
		t.Fatalf("the disabled model was probed %d time(s); disabled models are never probed", got)
	}
}
