package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// routeTestUpstream is a probe upstream that counts its requests.
func routeTestUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hits.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// TestTestRouteSkipsOperatorDisabledTargets: a route target the operator
// disabled is never probed — it is out of rotation, so the test reports it as
// a skipped data row (no upstream request) and probes the rest in priority
// order. A disable keyed by the pool parent covers a virtual-key target, the
// same pair of keys scheduling consults.
func TestTestRouteSkipsOperatorDisabledTargets(t *testing.T) {
	liveUp, liveHits := routeTestUpstream(t)
	offUp, offHits := routeTestUpstream(t)
	overrides := map[string][]string{"off": {"m"}}
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:1",
		Providers: map[string]configdomain.Provider{
			"off":       {Provider: "static", OpenAIBaseURL: offUp.URL, Models: []string{"m"}, Priority: 1},
			"live":      {Provider: "static", OpenAIBaseURL: liveUp.URL, Models: []string{"m"}, Priority: 2},
			"pool#less": {Provider: "static", OpenAIBaseURL: offUp.URL, Models: []string{"m"}, Priority: 3},
		},
	}
	service := NewAdminService(Ports{
		Config: func() *configdomain.Config { return cfg },
		ProbeRuntime: func() (*configdomain.Config, map[string]provider.Provider) {
			return cfg, map[string]provider.Provider{"off": &refreshFakeProv{}, "live": &refreshFakeProv{}, "pool#less": &refreshFakeProv{}}
		},
		DisabledModels: func() map[string][]string { return overrides },
	})
	run := func(route string) RouteTestResult {
		t.Helper()
		result, err := service.TestRoute(context.Background(), route)
		if err != nil {
			t.Fatalf("TestRoute(%q): %v", route, err)
		}
		return result
	}

	cfg.Routes = map[string][]configdomain.RouteTarget{"m": {
		{Provider: "off", Model: "m", Priority: 1},
		{Provider: "live", Model: "m", Priority: 2},
	}}
	result := run("m")
	if len(result.Results) != 2 {
		t.Fatalf("results = %+v, want one row per target", result.Results)
	}
	if skipped := result.Results[0]; skipped.Provider != "off" || !skipped.Skipped || skipped.OK || skipped.HTTPStatus != 0 ||
		skipped.LatencyMs != 0 || skipped.Reason != "operator disabled — not probed" {
		t.Fatalf("disabled target row = %+v, want a skipped row with no probe", skipped)
	}
	if probed := result.Results[1]; probed.Provider != "live" || probed.Skipped || !probed.OK || probed.HTTPStatus != 200 {
		t.Fatalf("live target row = %+v, want the real probe", probed)
	}
	if got := offHits.Load(); got != 0 {
		t.Fatalf("the disabled target drew %d upstream request(s); disabled targets are never probed", got)
	}
	if got := liveHits.Load(); got != 1 {
		t.Fatalf("live target requests = %d, want 1", got)
	}

	// A parent-keyed disable covers the pool virtual target.
	overrides = map[string][]string{"pool": {"m"}}
	cfg.Routes = map[string][]configdomain.RouteTarget{"virt": {{Provider: "pool#less", Model: "m", Priority: 1}}}
	if row := run("virt").Results[0]; row.Provider != "pool#less" || !row.Skipped {
		t.Fatalf("virtual target under a parent-keyed disable = %+v, want skipped", row)
	}

	// A disable under a sibling account leaves this account's target alone.
	overrides = map[string][]string{"pool#other": {"m"}}
	if row := run("virt").Results[0]; row.Skipped || !row.OK {
		t.Fatalf("virtual target disabled only for a sibling account = %+v, want probed", row)
	}
	if got := offHits.Load(); got != 1 {
		t.Fatalf("upstream requests via the virtual target = %d, want exactly the sibling-case probe", got)
	}
}
