package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	runtimewire "model-proxy/internal/runtime/wirecap"
)

func TestPrepareModelsRefreshReturnsDiffBeforeProbe(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		once.Do(func() { close(started) })
		<-release
		if strings.Contains(string(body), "gone") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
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
	close(release)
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
	defer releaseRetry()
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
			<-release
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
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
