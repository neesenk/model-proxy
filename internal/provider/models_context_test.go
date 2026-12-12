package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFetchModelsCancelsUpstream(t *testing.T) {
	started := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/models" {
			t.Errorf("unexpected model request %s %s", r.Method, r.URL.Path)
		}
		close(started)
		<-r.Context().Done()
	}))
	defer up.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p := newQwenPlanForTest(t, &Config{OpenAIBaseURL: up.URL})
	done := make(chan error, 1)
	go func() { _, err := p.FetchModels(ctx); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("fetch did not reach upstream")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("fetch error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("model fetch did not cancel")
	}
}

func TestFetchModels_BearerProvidersRespectContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("fetch path = %q, want /models", r.URL.Path)
		}
		w.Write([]byte(`{"data":[{"id":"new-hot-model"}]}`))
	}))
	defer srv.Close()

	ocg := newTestOpenCodeGo(t, &Config{OpenAIBaseURL: srv.URL})
	orouter := newTestOpenRouter(t, &Config{OpenAIBaseURL: srv.URL})
	for _, p := range []interface{ SaveKey(string) error }{ocg, orouter} {
		if err := p.SaveKey("sk-testkey1234567890"); err != nil {
			t.Fatalf("SaveKey: %v", err)
		}
	}
	provs := []struct {
		name string
		p    Provider
	}{
		{"opencode-go", ocg},
		{"openrouter", orouter},
		{"step-plan", newStepPlanForTest(t, &Config{OpenAIBaseURL: srv.URL})},
	}
	for _, tc := range provs {
		t.Run(tc.name, func(t *testing.T) {
			ids, err := tc.p.FetchModels(context.Background())
			if err != nil {
				t.Fatalf("FetchModels: %v", err)
			}
			if len(ids) != 1 || ids[0] != "new-hot-model" {
				t.Errorf("ids = %v, want [new-hot-model]", ids)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := tc.p.FetchModels(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-canceled fetch = %v, want context.Canceled", err)
			}
		})
	}
}
