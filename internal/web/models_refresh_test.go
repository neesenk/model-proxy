package web

import (
	"context"
	"errors"
	"fmt"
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
	upstream map[string]runtimewire.ModelUpstream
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
		ModelUpstreamReplace: func(_ string, fingerprint string, upstream map[string]runtimewire.ModelUpstream) bool {
			if fingerprint != "captured" {
				t.Errorf("refresh lost captured fingerprint: %q", fingerprint)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			h.upstream = upstream
			return true
		},
	})
	return h
}

// replacedUpstream returns the upstream ledger the last committed refresh
// handed to the store (nil before any commit): what the daemon's next refresh
// would read back.
func (h *refreshHarness) replacedUpstream() map[string]runtimewire.ModelUpstream {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.upstream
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

// staleSameAnswers is the compass shape behind the 2026-12-14 refresh report:
// "stale" draws a definitive 404 on chat and responses plus a 500 on
// anthropic — a leg that reads transient and never changes.
func staleSameAnswers(anthropicHits *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/messages":
			anthropicHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case "/responses":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"model_not_found","message":"The model does not exist"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// staleNoNegative drops the 404s: every leg of "stale" answers transient, so
// a probe holds no negative information about it.
func staleNoNegative(anthropicHits *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" {
			anthropicHits.Add(1)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}
}

// newRepeatDropHarness wires a two-model provider: "live" is configured and
// healthy; "stale" is answered by stale (nil = healthy on every leg). Every
// anthropic probe of "stale" counts one probe round. Refreshes read and write
// one upstream ledger the way the daemon store does — a commit replaces what
// the next prepare captures — and the retry delays shrink to the smallest
// chain.
func newRepeatDropHarness(t *testing.T, anthropicHits *atomic.Int32, initial map[string]runtimewire.ModelUpstream, stale http.HandlerFunc) *refreshHarness {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if stale == nil || !strings.Contains(string(body), `"model":"stale"`) {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		stale(w, r)
	}))
	t.Cleanup(srv.Close)
	configFile := writeRefreshConfig(t, srv.URL, "live")
	cfg := refreshTestConfig(srv.URL, []string{"live"})
	prov := cfg.Providers["zp"]
	prov.AnthropicBaseURL = srv.URL
	cfg.Providers["zp"] = prov
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"live", "stale"}})
	inner := h.service.ports.ModelRefreshRuntime
	h.service.ports.ModelRefreshRuntime = func(name string) ModelRefreshRuntime {
		runtime := inner(name)
		runtime.Upstream = initial
		if committed := h.replacedUpstream(); committed != nil {
			runtime.Upstream = committed
		}
		return runtime
	}
	old := modelsRefreshRetryDelays
	modelsRefreshRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { modelsRefreshRetryDelays = old })
	return h
}

// runRepeatDropRefresh prepares and runs one refresh and reports the immediate
// result, whether a probe job ran, and the final round counters.
func runRepeatDropRefresh(t *testing.T, h *refreshHarness, force bool) (ModelsRefreshResult, ModelsRefreshStatus, bool) {
	t.Helper()
	immediate, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", force)
	if err != nil {
		t.Fatalf("PrepareModelsRefresh(force=%v): %v", force, err)
	}
	if job == nil {
		return immediate, ModelsRefreshStatus{}, false
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("job.Run(force=%v): %v", force, err)
	}
	return immediate, h.service.ModelsDocument().Refreshes["zp"], true
}

// assertStaleProbed checks one finished refresh that probed "stale": how many
// rounds it was probed in so far, whether retry rounds followed the first (the
// counters end on the first round's N/N or on the retry subset's 1/1), its
// drop reason, and the ledger record the commit left behind.
func assertStaleProbed(t *testing.T, h *refreshHarness, anthropicHits *atomic.Int32, step string, candidates int, wantHits int32, wantRetryRounds, wantPending bool) {
	t.Helper()
	status := h.service.ModelsDocument().Refreshes["zp"]
	wantTotal, wantCompleted := candidates, candidates
	if wantRetryRounds {
		wantTotal, wantCompleted = 1, 1
	}
	if status.State != "done" || status.Total != wantTotal || status.Completed != wantCompleted {
		t.Fatalf("%s: final status = %s %d/%d, want done %d/%d", step, status.State, status.Completed, status.Total, wantCompleted, wantTotal)
	}
	if got := anthropicHits.Load(); got != wantHits {
		t.Fatalf("%s: anthropic probe rounds for stale = %d, want %d", step, got, wantHits)
	}
	if status.Result == nil || len(status.Result.ProbeDropped) != 1 || status.Result.ProbeDropped[0].Model != "stale" {
		t.Fatalf("%s: probe_dropped = %+v, want only stale", step, status.Result)
	}
	reason := status.Result.ProbeDropped[0].Reason
	for _, leg := range []string{"chat HTTP 404", "anthropic HTTP 500", "responses HTTP 404"} {
		if !strings.Contains(reason, leg) {
			t.Fatalf("%s: drop reason %q lacks %q", step, reason, leg)
		}
	}
	assertStaleSettled(t, h, anthropicHits, step, wantHits, wantPending)
}

// assertStaleSettled checks the ledger record for "stale" and that no probe
// reached it beyond wantHits rounds.
func assertStaleSettled(t *testing.T, h *refreshHarness, anthropicHits *atomic.Int32, step string, wantHits int32, wantPending bool) {
	t.Helper()
	if got := anthropicHits.Load(); got != wantHits {
		t.Fatalf("%s: anthropic probe rounds for stale = %d, want %d", step, got, wantHits)
	}
	if record := h.replacedUpstream()["stale"]; !record.Dropped || record.Pending != wantPending {
		t.Fatalf("%s: ledger record for stale = %+v, want dropped with pending=%v", step, record, wantPending)
	}
}

// TestModelsRefreshRepeatedDropIsFinal ends the retry loop the 2026-12-14
// shopee refresh showed: twelve models the ledger already recorded as dropped
// were probed again by every default refresh (their drop had left a transient
// leg, recorded as pending), were dropped on the same definitive negatives and
// then re-entered the retry chain for that transient leg — for days. A drop
// that only repeats the recorded one is final: the model leaves the retry
// chain, the ledger settles it (pending=false) and later default refreshes
// skip it; force still revalidates it once.
func TestModelsRefreshRepeatedDropIsFinal(t *testing.T) {
	var anthropicHits atomic.Int32
	h := newRepeatDropHarness(t, &anthropicHits, map[string]runtimewire.ModelUpstream{
		"live":  {Present: true, Callable: true},
		"stale": {Present: true, Dropped: true, Pending: true},
	}, staleSameAnswers(&anthropicHits))

	// The recorded pending flag makes the dropped model a candidate once more.
	immediate, _, ran := runRepeatDropRefresh(t, h, false)
	if !ran || immediate.Total != 2 {
		t.Fatalf("default refresh = ran %v total %d, want a probe job over both models", ran, immediate.Total)
	}
	assertStaleProbed(t, h, &anthropicHits, "repeated drop", 2, 1, false, false)

	// Settled: a default refresh revalidates the configured model only.
	immediate, _, ran = runRepeatDropRefresh(t, h, false)
	if !ran || immediate.Total != 1 || len(immediate.ProbeDropped) != 0 {
		t.Fatalf("default refresh after settling = ran %v immediate %+v, want the recorded drop skipped", ran, immediate)
	}
	assertStaleSettled(t, h, &anthropicHits, "after settling", 1, false)

	// Force revalidates it once more and leaves it settled.
	immediate, _, ran = runRepeatDropRefresh(t, h, true)
	if !ran || immediate.Total != 2 {
		t.Fatalf("forced refresh = ran %v total %d, want all models probed", ran, immediate.Total)
	}
	assertStaleProbed(t, h, &anthropicHits, "forced revalidation", 2, 2, false, false)
}

// TestModelsRefreshFirstDropKeepsRetryChainAndOneRecheck pins the boundary of
// the repeated-drop rule: a model dropped for the FIRST time is not yet known
// to fail deterministically — a blip on a model's only working leg looks the
// same at that point. Its transient leg keeps the bounded retry chain and the
// ledger leaves it pending, so the next default refresh rechecks it once. Only
// when that recheck repeats the drop does it settle.
func TestModelsRefreshFirstDropKeepsRetryChainAndOneRecheck(t *testing.T) {
	var anthropicHits atomic.Int32
	h := newRepeatDropHarness(t, &anthropicHits, map[string]runtimewire.ModelUpstream{
		"live": {Present: true, Callable: true},
	}, staleSameAnswers(&anthropicHits))
	chain := int32(1 + len(modelsRefreshRetryDelays))

	// First sight: probed, dropped, and its transient leg runs the whole chain.
	immediate, _, ran := runRepeatDropRefresh(t, h, false)
	if !ran || immediate.Total != 2 {
		t.Fatalf("first refresh = ran %v total %d, want a probe job over both models", ran, immediate.Total)
	}
	assertStaleProbed(t, h, &anthropicHits, "first drop", 2, chain, true, true)

	// The recheck: one probe round, and the repeated drop settles it.
	immediate, _, ran = runRepeatDropRefresh(t, h, false)
	if !ran || immediate.Total != 2 {
		t.Fatalf("recheck refresh = ran %v total %d, want the pending drop probed once more", ran, immediate.Total)
	}
	assertStaleProbed(t, h, &anthropicHits, "recheck", 2, chain+1, false, false)

	// Settled from here on: skipped by default, revalidated once by force.
	immediate, _, ran = runRepeatDropRefresh(t, h, false)
	if !ran || immediate.Total != 1 || len(immediate.ProbeDropped) != 0 {
		t.Fatalf("default refresh after settling = ran %v immediate %+v, want the recorded drop skipped", ran, immediate)
	}
	assertStaleSettled(t, h, &anthropicHits, "after settling", chain+1, false)
	immediate, _, ran = runRepeatDropRefresh(t, h, true)
	if !ran || immediate.Total != 2 {
		t.Fatalf("forced refresh = ran %v total %d, want all models probed", ran, immediate.Total)
	}
	assertStaleProbed(t, h, &anthropicHits, "forced revalidation", 2, chain+2, false, false)
}

// TestModelsRefreshRecordedDropThatRecoversIsKept keeps the repeated-drop rule
// from outliving its evidence: a model the ledger recorded as dropped that now
// answers Yes is kept and added like any other new model — the recorded drop
// is history, not a verdict.
func TestModelsRefreshRecordedDropThatRecoversIsKept(t *testing.T) {
	var anthropicHits atomic.Int32
	h := newRepeatDropHarness(t, &anthropicHits, map[string]runtimewire.ModelUpstream{
		"live":  {Present: true, Callable: true},
		"stale": {Present: true, Dropped: true, Pending: true},
	}, nil)

	immediate, status, ran := runRepeatDropRefresh(t, h, false)
	if !ran || immediate.Total != 2 {
		t.Fatalf("default refresh = ran %v total %d, want a probe job over both models", ran, immediate.Total)
	}
	if status.State != "done" || status.Total != 2 || status.Completed != 2 {
		t.Fatalf("final status = %s %d/%d, want done 2/2", status.State, status.Completed, status.Total)
	}
	if status.Result == nil || !reflect.DeepEqual(status.Result.Kept, []string{"live", "stale"}) ||
		!reflect.DeepEqual(status.Result.Added, []string{"stale"}) || len(status.Result.ProbeDropped) != 0 {
		t.Fatalf("result = %+v, want stale kept and added", status.Result)
	}
	if got := h.configModels(t, "zp"); !reflect.DeepEqual(got, []string{"live", "stale"}) {
		t.Fatalf("config models = %v, want [live stale]", got)
	}
	if record := h.replacedUpstream()["stale"]; !record.Callable || record.Dropped || record.Pending {
		t.Fatalf("ledger record for stale = %+v, want callable and neither dropped nor pending", record)
	}
}

// TestModelsRefreshRecordedDropWithoutNegativeStaysPending: the recorded drop
// alone is not what settles a model — the repeated drop is. When the 404s are
// gone and every leg answers transient, the probe holds no negative
// information: the model is not dropped, its legs keep the retry chain and the
// ledger leaves it pending for the next refresh.
func TestModelsRefreshRecordedDropWithoutNegativeStaysPending(t *testing.T) {
	var anthropicHits atomic.Int32
	h := newRepeatDropHarness(t, &anthropicHits, map[string]runtimewire.ModelUpstream{
		"live":  {Present: true, Callable: true},
		"stale": {Present: true, Dropped: true, Pending: true},
	}, staleNoNegative(&anthropicHits))

	immediate, status, ran := runRepeatDropRefresh(t, h, false)
	if !ran || immediate.Total != 2 {
		t.Fatalf("default refresh = ran %v total %d, want a probe job over both models", ran, immediate.Total)
	}
	if got := anthropicHits.Load(); got != int32(1+len(modelsRefreshRetryDelays)) {
		t.Fatalf("anthropic probe rounds for stale = %d, want %d (first round + the whole retry chain)", got, 1+len(modelsRefreshRetryDelays))
	}
	// The counters end on the last retry round: only the pending model.
	if status.State != "done" || status.Total != 1 || status.Completed != 1 {
		t.Fatalf("final status = %s %d/%d, want done 1/1", status.State, status.Completed, status.Total)
	}
	if status.Result == nil || !reflect.DeepEqual(status.Result.Pending, []string{"stale"}) ||
		len(status.Result.ProbeDropped) != 0 || len(status.Result.Added) != 0 {
		t.Fatalf("result = %+v, want stale pending: neither dropped nor added", status.Result)
	}
	if got := h.configModels(t, "zp"); !reflect.DeepEqual(got, []string{"live"}) {
		t.Fatalf("config models = %v, want [live]", got)
	}
	if record := h.replacedUpstream()["stale"]; record.Dropped || !record.Pending || record.Callable {
		t.Fatalf("ledger record for stale = %+v, want pending and not dropped", record)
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

// TestModelsRefreshReusesCachedCallableVerdicts: a default refresh reuses a
// configured model's complete, proven-callable cached verdict instead of
// re-probing it, while still probing new models, configured models with a
// pending transient leg, and configured models delisted from /models. Force
// re-probes cached models too.
func TestModelsRefreshReusesCachedCallableVerdicts(t *testing.T) {
	var cachedHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(body), `"model":"cached"`):
			cachedHits.Add(1)
			_, _ = w.Write([]byte(`{}`))
		case strings.Contains(string(body), `"model":"delisted"`):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
		case r.URL.Path == "/chat/completions":
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	configFile := writeRefreshConfig(t, srv.URL, "cached, partial, delisted")
	cfg := refreshTestConfig(srv.URL, []string{"cached", "partial", "delisted"})
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"cached", "partial", "fresh"}})
	cachedVerdict := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.No}
	partialVerdict := runtimewire.ModelProtocols{
		Chat: runtimewire.Yes, Anthropic: runtimewire.No,
		Responses: runtimewire.Unknown, ResponsesCause: runtimewire.ModelLegTransient,
	}
	stored := map[string]runtimewire.ModelProtocols{
		"cached":   cachedVerdict,
		"partial":  partialVerdict,
		"delisted": cachedVerdict,
	}
	inner := h.service.ports.ModelRefreshRuntime
	h.service.ports.ModelRefreshRuntime = func(name string) ModelRefreshRuntime {
		runtime := inner(name)
		runtime.StoredModelCaps = func(model string) (runtimewire.ModelProtocols, bool) {
			mp, ok := stored[model]
			return mp, ok
		}
		return runtime
	}

	immediate, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil || job == nil {
		t.Fatalf("PrepareModelsRefresh(default) = job %v, err %v", job, err)
	}
	if immediate.Total != 3 {
		t.Fatalf("default probe candidates = %d, want 3 (partial + delisted + fresh; cached reused)", immediate.Total)
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("job.Run: %v", err)
	}
	if got := cachedHits.Load(); got != 0 {
		t.Fatalf("cached configured model was probed %d time(s) on default refresh, want 0", got)
	}
	final := job.Result()
	if !reflect.DeepEqual(final.Kept, []string{"cached", "fresh", "partial"}) {
		t.Fatalf("kept = %v, want [cached fresh partial]", final.Kept)
	}
	if !reflect.DeepEqual(final.Added, []string{"fresh"}) || !reflect.DeepEqual(final.Removed, []string{"delisted"}) {
		t.Fatalf("diff = added %v removed %v, want [fresh] / [delisted]", final.Added, final.Removed)
	}
	matrix, _ := h.replacedMatrix()
	if got, ok := matrix["cached"]; !ok || got != cachedVerdict {
		t.Fatalf("cached model matrix = (%+v, %v), want preserved %+v", got, ok, cachedVerdict)
	}
	if _, ok := matrix["delisted"]; ok {
		t.Fatalf("dropped delisted model survived in replaced matrix: %+v", matrix["delisted"])
	}
	if up := h.replacedUpstream()["cached"]; !up.Callable || up.Dropped || up.Pending {
		t.Fatalf("cached model upstream ledger = %+v, want Callable=true Dropped=false Pending=false", up)
	}

	// Shift+click / force re-probes cached models too (sync in-memory cfg with
	// what the first refresh wrote to provider.json, mirroring a live reload).
	provCfg := cfg.Providers["zp"]
	provCfg.Models = h.configModels(t, "zp")
	cfg.Providers["zp"] = provCfg
	forcedImmediate, forcedJob, err := h.service.PrepareModelsRefresh(context.Background(), "zp", true)
	if err != nil || forcedJob == nil {
		t.Fatalf("PrepareModelsRefresh(force) = job %v, err %v", forcedJob, err)
	}
	if forcedImmediate.Total != 3 {
		t.Fatalf("forced probe candidates = %d, want all 3 (cached + partial + fresh)", forcedImmediate.Total)
	}
	if err := forcedJob.Run(context.Background()); err != nil {
		t.Fatalf("forcedJob.Run: %v", err)
	}
	if got := cachedHits.Load(); got == 0 {
		t.Fatal("force refresh did not re-probe the cached model")
	}
}

// TestModelsRefreshAllCachedSkipsProbeJob: when every configured model already
// has a reusable cached verdict and upstream only lists those plus previously
// settled drops, a default refresh finishes synchronously with zero probe
// requests and clears any stale prior job summary. Also checks that dropping
// one newly-listed bad model while cached models stay healthy does not trip the
// all-models outage warning.
func TestModelsRefreshAllCachedSkipsProbeJob(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
	}))
	defer srv.Close()
	configFile := writeRefreshConfig(t, srv.URL, "live-a, live-b")
	cfg := refreshTestConfig(srv.URL, []string{"live-a", "live-b"})
	prov := &refreshFakeProv{fetched: []string{"live-a", "live-b", "dead"}}
	h := newRefreshHarness(t, cfg, configFile, prov)
	cachedVerdict := runtimewire.ModelProtocols{Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.No}
	inner := h.service.ports.ModelRefreshRuntime
	h.service.ports.ModelRefreshRuntime = func(name string) ModelRefreshRuntime {
		runtime := inner(name)
		runtime.StoredModelCaps = func(model string) (runtimewire.ModelProtocols, bool) {
			return cachedVerdict, model == "live-a" || model == "live-b"
		}
		runtime.Upstream = map[string]runtimewire.ModelUpstream{
			"dead": {Present: true, Dropped: true},
		}
		return runtime
	}

	immediate, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil {
		t.Fatalf("PrepareModelsRefresh: %v", err)
	}
	if job != nil || immediate.Probing || immediate.Total != 0 {
		t.Fatalf("all-cached refresh = job %v, result %+v; want synchronous completion with 0 probes", job, immediate)
	}
	if !reflect.DeepEqual(immediate.Kept, []string{"live-a", "live-b"}) || immediate.ConfigUpdated {
		t.Fatalf("all-cached result = %+v, want kept [live-a live-b] and config unchanged", immediate)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("all-cached refresh sent %d upstream probe(s), want 0", got)
	}
	up := h.replacedUpstream()
	if !up["live-a"].Callable || !up["live-b"].Callable || !up["dead"].Dropped {
		t.Fatalf("upstream ledger = %+v, want live-a/live-b callable and dead dropped", up)
	}
	status := h.service.ModelsDocument().Refreshes["zp"]
	if status.State != "done" || status.Total != 0 || status.Result == nil || !reflect.DeepEqual(status.Result.Kept, []string{"live-a", "live-b"}) {
		t.Fatalf("status after synchronous all-cached refresh = %+v", status)
	}

	// Upstream adds one uncallable model while live-a and live-b stay cached:
	// only new-bad is probed and dropped; cached models stay healthy (no
	// "failed for ALL models" outage warning and cached verdicts survive).
	prov.fetched = []string{"live-a", "live-b", "dead", "new-bad"}
	immediate, job, err = h.service.PrepareModelsRefresh(context.Background(), "zp", false)
	if err != nil || job == nil {
		t.Fatalf("PrepareModelsRefresh(new-bad) = job %v, err %v", job, err)
	}
	if immediate.Total != 1 {
		t.Fatalf("candidates with 1 new model = %d, want 1", immediate.Total)
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("job.Run: %v", err)
	}
	final := job.Result()
	if final.Warning != "" {
		t.Fatalf("unexpected outage warning when cached models are healthy: %q", final.Warning)
	}
	if !reflect.DeepEqual(final.Kept, []string{"live-a", "live-b"}) {
		t.Fatalf("kept = %v, want [live-a live-b]", final.Kept)
	}
	if len(final.ProbeDropped) != 1 || final.ProbeDropped[0].Model != "new-bad" {
		t.Fatalf("probe_dropped = %+v, want [new-bad]", final.ProbeDropped)
	}
	matrix, _ := h.replacedMatrix()
	if matrix["live-a"] != cachedVerdict || matrix["live-b"] != cachedVerdict {
		t.Fatalf("replaced matrix lost cached verdicts: %+v", matrix)
	}
}

// TestModelsRefreshDecisionsProviderCacheReuse: a decisions-protocol provider
// (typesafe) stores all-No in the 3-leg matrix and proves callability in the
// upstream ledger. A boot-synthesized entry with no ledger Callable proof is
// still probed on the first refresh; once the refresh records Callable=true,
// the next default refresh reuses the cache without probing.
func TestModelsRefreshDecisionsProviderCacheReuse(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hits.Add(1)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configFile, []byte("listen: 127.0.0.1:0\nproviders:\n  ts: {provider_id: typesafe, decisions_base_url: "+srv.URL+", models: [jev-1]}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"ts": {Provider: "typesafe", DecisionsBaseURL: srv.URL, Models: []string{"jev-1"}},
		},
	}
	h := newRefreshHarness(t, cfg, configFile, &refreshFakeProv{fetched: []string{"jev-1"}})
	allNo := runtimewire.ModelProtocols{Chat: runtimewire.No, Anthropic: runtimewire.No, Responses: runtimewire.No}
	inner := h.service.ports.ModelRefreshRuntime
	h.service.ports.ModelRefreshRuntime = func(name string) ModelRefreshRuntime {
		runtime := inner(name)
		runtime.StoredModelCaps = func(model string) (runtimewire.ModelProtocols, bool) {
			return allNo, model == "jev-1"
		}
		if committed := h.replacedUpstream(); committed != nil {
			runtime.Upstream = committed
		}
		return runtime
	}

	// First refresh: no ledger Callable proof yet → must probe.
	_, job, err := h.service.PrepareModelsRefresh(context.Background(), "ts", false)
	if err != nil || job == nil {
		t.Fatalf("first decisions refresh = job %v, err %v; want probe", job, err)
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatalf("job.Run: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("first decisions refresh hits = %d, want 1", got)
	}
	if !h.replacedUpstream()["jev-1"].Callable {
		t.Fatalf("ledger after first refresh = %+v, want Callable=true", h.replacedUpstream()["jev-1"])
	}

	// Second default refresh: ledger proved Callable=true → cached, 0 probes.
	immediate, job, err := h.service.PrepareModelsRefresh(context.Background(), "ts", false)
	if err != nil {
		t.Fatalf("second decisions refresh: %v", err)
	}
	if job != nil || immediate.Probing || immediate.Total != 0 {
		t.Fatalf("second decisions refresh = job %v result %+v; want cached skip", job, immediate)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("second decisions refresh probed again: hits = %d, want 1", got)
	}
}

// The refresh inputs that vary independently — recorded ledger, /models
// outcome, probe protocol, probe answer, force — crossed, each case run to its
// terminal state. "No ledger" x "/models failed" is the pair no
// single-dimension test hit: it wrote a verdict into a nil map and the panic
// killed the worker (2026-12-22, a typesafe refresh).
func TestModelsRefreshStateMatrixReachesTerminalState(t *testing.T) {
	old := modelsRefreshRetryDelays
	modelsRefreshRetryDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { modelsRefreshRetryDelays = old })
	for _, decisions := range []bool{false, true} {
		for _, ledger := range []bool{false, true} {
			for _, fetchOK := range []bool{false, true} {
				for _, callable := range []bool{false, true} {
					for _, force := range []bool{false, true} {
						name := fmt.Sprintf("decisions=%v/ledger=%v/fetchOK=%v/callable=%v/force=%v", decisions, ledger, fetchOK, callable, force)
						t.Run(name, func(t *testing.T) {
							var hits atomic.Int32
							srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
								_, _ = io.ReadAll(r.Body)
								hits.Add(1)
								if !callable {
									w.WriteHeader(http.StatusNotFound)
									_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
									return
								}
								_, _ = w.Write([]byte(`{"choices":[]}`))
							}))
							defer srv.Close()
							prov := configdomain.Provider{Provider: "zhipu", OpenAIBaseURL: srv.URL, Models: []string{"m1"}}
							if decisions {
								prov = configdomain.Provider{Provider: "typesafe", DecisionsBaseURL: srv.URL, Models: []string{"m1"}}
							}
							impl := &refreshFakeProv{fetched: []string{"m1"}}
							if !fetchOK {
								impl = &refreshFakeProv{fetchErr: errors.New("models down")}
							}
							cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"zp": prov}}
							h := newRefreshHarness(t, cfg, writeRefreshConfig(t, srv.URL, ""), impl)
							if ledger {
								inner := h.service.ports.ModelRefreshRuntime
								h.service.ports.ModelRefreshRuntime = func(name string) ModelRefreshRuntime {
									runtime := inner(name)
									runtime.Upstream = map[string]runtimewire.ModelUpstream{"m1": {Present: true}}
									return runtime
								}
							}

							_, job, err := h.service.PrepareModelsRefresh(context.Background(), "zp", force)
							if err != nil || job == nil {
								t.Fatalf("prepare = job %v, err %v; want a probe job", job, err)
							}
							if err := job.Run(context.Background()); err != nil {
								t.Fatalf("job.Run: %v", err)
							}
							if hits.Load() == 0 {
								t.Fatal("no probe reached the upstream")
							}
							if status := h.service.modelsRefreshStatuses()["zp"]; status.State != "done" || status.FinishedAt == nil {
								t.Fatalf("status = %+v, want a finished done", status)
							}
							got := job.Result()
							// The only configured model is kept either way: proven
							// callable, or by the total-outage guard.
							if !reflect.DeepEqual(got.Kept, []string{"m1"}) || got.ConfigUpdated || got.Probing {
								t.Fatalf("result = %+v; want m1 kept and config untouched", got)
							}
							if dropped := len(got.ProbeDropped) == 1; dropped == callable {
								t.Fatalf("probe_dropped = %+v with callable=%v", got.ProbeDropped, callable)
							}
							if warned := strings.Contains(got.Warning, "models down"); warned == fetchOK {
								t.Fatalf("endpoint warning = %q with fetchOK=%v", got.Warning, fetchOK)
							}
							if warned := strings.Contains(got.Warning, "failed for ALL models"); warned == callable {
								t.Fatalf("outage warning = %q with callable=%v", got.Warning, callable)
							}
							// The ledger commits only from a live list.
							record, committed := h.replacedUpstream()["m1"]
							if committed != fetchOK {
								t.Fatalf("ledger committed = %v, want %v", committed, fetchOK)
							}
							if committed && (record.Callable != callable || record.Dropped == callable) {
								t.Fatalf("ledger record = %+v with callable=%v", record, callable)
							}
						})
					}
				}
			}
		}
	}
}

type panickingAuthProv struct {
	refreshFakeProv
	panicking atomic.Bool
}

func (p *panickingAuthProv) AuthHeaders(req *http.Request) error {
	if p.panicking.Load() {
		panic("secret-panic-value")
	}
	return p.refreshFakeProv.AuthHeaders(req)
}

// A panic on a probe goroutine — two fan-outs below the web task — must reach
// the task owner, end the job as an error and leave the provider refreshable.
func TestModelsRefreshProbeGoroutinePanicEndsJobAsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()
	impl := &panickingAuthProv{refreshFakeProv: refreshFakeProv{fetched: []string{"m1"}}}
	impl.panicking.Store(true)
	h := newRefreshHarness(t, refreshTestConfig(srv.URL, []string{"m1"}), writeRefreshConfig(t, srv.URL, ""), impl)
	run := func() ModelsRefreshStatus {
		t.Helper()
		server, err := New(Options{Service: h.service})
		if err != nil {
			t.Fatal(err)
		}
		if rec := commandRequest(server, http.MethodPost, "/api/models/refresh", `{"provider":"zp"}`); rec.Code != http.StatusOK {
			t.Fatalf("refresh = %d %s", rec.Code, rec.Body.String())
		}
		server.tasks.wg.Wait()
		server.Close()
		return h.service.modelsRefreshStatuses()["zp"]
	}
	if status := run(); status.State != "error" || status.Error != errTaskPanicked.Error() {
		t.Fatalf("status after panic = %+v, want the fixed error", status)
	}
	impl.panicking.Store(false)
	if status := run(); status.State != "done" {
		t.Fatalf("status after retry = %+v, want done", status)
	}
}

func TestLoggableFetchErrorDropsResponseBody(t *testing.T) {
	for in, want := range map[string]string{
		"fetch models: HTTP 401: {\"error\":\"bad key sk-secret\"}": "fetch models: HTTP 401",
		"fetch models: dial tcp: connection refused":                "fetch models: dial tcp: connection refused",
	} {
		if got := loggableFetchError(errors.New(in)); got != want {
			t.Errorf("loggableFetchError(%q) = %q, want %q", in, got, want)
		}
	}
}
