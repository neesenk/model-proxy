package web

import (
	"context"
	"net/http"
	"testing"

	"model-proxy/internal/appapi"
)

type asyncCommandFake struct {
	*commandFake
	prepare func(context.Context, string, bool) (appapi.ModelsRefreshResult, appapi.ModelsRefreshJob, error)
}

func (fake *asyncCommandFake) PrepareModelsRefresh(ctx context.Context, provider string, force bool) (appapi.ModelsRefreshResult, appapi.ModelsRefreshJob, error) {
	return fake.prepare(ctx, provider, force)
}

type fakeModelsRefreshJob struct {
	result  appapi.ModelsRefreshResult
	started chan struct{}
	release chan struct{}
	done    chan error
	aborted chan error
}

func (job *fakeModelsRefreshJob) Run(context.Context) error {
	close(job.started)
	<-job.release
	job.done <- nil
	return nil
}
func (job *fakeModelsRefreshJob) Result() appapi.ModelsRefreshResult { return job.result }
func (job *fakeModelsRefreshJob) Abort(err error) {
	job.aborted <- err
}

func TestHandleModelsRefreshStartsAsyncJobAndReturnsDiff(t *testing.T) {
	immediate := appapi.ModelsRefreshResult{
		Provider: "zp", Kept: []string{}, Added: []string{}, Removed: []string{},
		PolicyDropped: []string{}, ProbeDropped: []appapi.ModelsRefreshDrop{},
		UpstreamAdded: []string{"new"}, UpstreamDelisted: []string{"old"},
		Probing: true, Total: 2, Force: true,
	}
	job := &fakeModelsRefreshJob{started: make(chan struct{}), release: make(chan struct{}), done: make(chan error, 1), aborted: make(chan error, 1)}
	var gotForce bool
	server := newCommandTestServer(t, &asyncCommandFake{commandFake: &commandFake{}, prepare: func(_ context.Context, provider string, force bool) (appapi.ModelsRefreshResult, appapi.ModelsRefreshJob, error) {
		if provider != "zp" {
			t.Fatalf("provider = %q", provider)
		}
		gotForce = force
		return immediate, job, nil
	}})
	recorder := commandRequest(server, http.MethodPost, "/api/models/refresh", `{"provider":"zp","force":true}`)
	requireCommandResponse(t, recorder, http.StatusOK, map[string]any{
		"provider": "zp", "kept": []any{}, "added": []any{}, "removed": []any{},
		"policy_dropped": []any{}, "probe_dropped": []any{},
		"upstream_added": []any{"new"}, "upstream_delisted": []any{"old"},
		"config_updated": false, "probing": true, "total": float64(2), "force": true,
	})
	if !gotForce {
		t.Fatal("force was not forwarded to PrepareModelsRefresh")
	}
	<-job.started
	close(job.release)
	if err := <-job.done; err != nil {
		t.Fatal(err)
	}
}

func TestHandleModelsRefreshAdmissionFailureAbortsJob(t *testing.T) {
	job := &fakeModelsRefreshJob{aborted: make(chan error, 1)}
	server := newCommandTestServer(t, &asyncCommandFake{commandFake: &commandFake{}, prepare: func(context.Context, string, bool) (appapi.ModelsRefreshResult, appapi.ModelsRefreshJob, error) {
		return appapi.ModelsRefreshResult{Provider: "zp", Probing: true}, job, nil
	}})
	server.tasks.Close()
	recorder := commandRequest(server, http.MethodPost, "/api/models/refresh", `{"provider":"zp"}`)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", recorder.Code, recorder.Body.String())
	}
	if err := <-job.aborted; err == nil {
		t.Fatal("job was not aborted after task admission failed")
	}
}
