package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/provider"
)

// diag_test.go — the daemon-twin diagnostics commands: replay (loopback
// re-send with one-shot force-provider), route test (per-target real probe),
// models.dev catalog pull.

// replayRig builds a AdminService with a request-log directory holding one record
// and a cfg whose Listen points at the given upstream-capture server.
func replayRig(t *testing.T, srv *httptest.Server) (*AdminService, string) {
	t.Helper()
	dir := t.TempDir()
	line := `{"ts":"2026-07-29T12:00:00Z","request_id":"r1","called_model":"m","provider":"p","status":200,` +
		`"path":"/v1/messages","request_body":"{\"model\":\"m\",\"messages\":[]}","response_body":"{}"}`
	if err := os.WriteFile(filepath.Join(dir, "requests-20260729.log"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{
		Listen: strings.TrimPrefix(srv.URL, "http://"),
		Providers: map[string]configdomain.Provider{
			"deepseek": {Provider: "deepseek"},
		},
	}
	idx, err := requestlog.OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	service := NewAdminService(Ports{
		Config:              func() *configdomain.Config { return cfg },
		RequestLogDirectory: func() string { return dir },
		RequestLogIndex:     idx,
	})
	return service, dir
}

func TestReplayRoundTrip(t *testing.T) {
	var gotProvider, gotSticky, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProvider = r.Header.Get("x-mp-force-provider")
		gotSticky = r.Header.Get("x-mp-sticky")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	service, _ := replayRig(t, srv)

	res, err := service.Replay(context.Background(), "r1", "deepseek")
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if res.Status != 200 || !strings.Contains(res.Body, `"ok":true`) {
		t.Errorf("result = %+v", res)
	}
	if gotProvider != "deepseek" {
		t.Errorf("force-provider header = %q, want deepseek", gotProvider)
	}
	// The forced replay opts out of sticky so it cannot rebind the route's
	// anonymous sticky key to the replay target.
	if gotSticky != "off" {
		t.Errorf("x-mp-sticky header = %q, want off", gotSticky)
	}
	if !strings.Contains(gotBody, `"model":"m"`) {
		t.Errorf("replayed body = %q", gotBody)
	}
}

// TestReplayAttachesForwardKey: with web.auth.api_keys_file configured the
// loopback POST enters through the authenticated forward surface and must
// carry one of the configured keys — without it the exchange would report a
// 401 instead of the replayed answer. Built directly (not via replayRig)
// because the rig's config closure has no api_keys_file.
func TestReplayAttachesForwardKey(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	line := `{"ts":"2026-07-29T12:00:00Z","request_id":"r1","called_model":"m","provider":"p","status":200,` +
		`"path":"/v1/messages","request_body":"{\"model\":\"m\",\"messages\":[]}","response_body":"{}"}`
	if err := os.WriteFile(filepath.Join(dir, "requests-20260729.log"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(t.TempDir(), "keys.txt")
	if err := os.WriteFile(keys, []byte("# rotated\nreplay-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{
		Listen: strings.TrimPrefix(srv.URL, "http://"),
		Providers: map[string]configdomain.Provider{
			"deepseek": {Provider: "deepseek"},
		},
		Web: configdomain.WebConfig{Auth: configdomain.WebAuthConfig{APIKeysFile: keys}},
	}
	idx, err := requestlog.OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	service := NewAdminService(Ports{
		Config:              func() *configdomain.Config { return cfg },
		RequestLogDirectory: func() string { return dir },
		RequestLogIndex:     idx,
	})

	if _, err := service.Replay(context.Background(), "r1", "deepseek"); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if gotAuth != "Bearer replay-key" {
		t.Errorf("loopback Authorization = %q, want Bearer replay-key", gotAuth)
	}
}

func TestReplayGuards(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	service, _ := replayRig(t, srv)

	// Unknown / empty arguments.
	for _, tc := range [][2]string{{"", "deepseek"}, {"r1", ""}, {"r1", "nope"}} {
		if _, err := service.Replay(context.Background(), tc[0], tc[1]); err == nil {
			t.Errorf("Replay(%q, %q) succeeded, want rejection", tc[0], tc[1])
		}
	}
	// Missing record → 404.
	_, err := service.Replay(context.Background(), "ghost", "deepseek")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != 404 {
		t.Errorf("missing record err = %v, want 404", err)
	}
	// Request log disabled → clear 400.
	noLog := NewAdminService(Ports{Config: func() *configdomain.Config {
		return &configdomain.Config{Providers: map[string]configdomain.Provider{"deepseek": {Provider: "deepseek"}}}
	}})
	if _, err := noLog.Replay(context.Background(), "r1", "deepseek"); err == nil ||
		!strings.Contains(err.Error(), "request_log is disabled") {
		t.Errorf("disabled request log err = %v", err)
	}
}

// TestReplayRejectsTruncatedBody: the fourth CLI-parity guard — a record whose
// request body was truncated by request_log.max_body_bytes must be refused
// BEFORE any loopback call (replaying an incomplete body would send a corrupt
// request upstream). The record is produced by the real requestlog Logger with
// a small capture limit, so the truncation marker is the genuine article, not
// a hand-written suffix.
func TestReplayRejectsTruncatedBody(t *testing.T) {
	var upstreamHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&upstreamHits, 1)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	logger := requestlog.New(requestlog.Options{
		Directory:    dir,
		MaxFileSize:  1 << 20,
		MaxBodyBytes: 16, // any body longer than this is truncated at capture
		Retention:    time.Hour,
	})
	go logger.Run()
	rec := logger.BuildRecord(requestlog.Input{
		RequestID:    "tr1",
		Path:         "/v1/messages",
		CalledModel:  "m",
		Provider:     "p",
		Status:       200,
		RequestBody:  []byte(`{"model":"m","messages":[{"role":"user","content":"a request body far beyond sixteen bytes"}]}`),
		ResponseBody: []byte(`{}`),
	})
	logger.Enqueue(rec)
	logger.Shutdown() // drains and waits: the record is on disk before Replay

	cfg := &configdomain.Config{
		Listen: strings.TrimPrefix(srv.URL, "http://"),
		Providers: map[string]configdomain.Provider{
			"deepseek": {Provider: "deepseek"},
		},
	}
	idx, err := requestlog.OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	service := NewAdminService(Ports{
		Config:              func() *configdomain.Config { return cfg },
		RequestLogDirectory: func() string { return dir },
		RequestLogIndex:     idx,
	})

	_, err = service.Replay(context.Background(), "tr1", "deepseek")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusBadRequest {
		t.Fatalf("truncated replay err = %v, want 400 HTTPError", err)
	}
	if !strings.Contains(err.Error(), "max_body_bytes") {
		t.Errorf("truncated replay err = %v, want the max_body_bytes guidance", err)
	}
	if got := atomic.LoadInt32(&upstreamHits); got != 0 {
		t.Fatalf("upstream hits = %d, want 0 — the guard must fire before the loopback call", got)
	}
}

func TestReplayNilConfig(t *testing.T) {
	dir := t.TempDir()
	line := `{"ts":"2026-07-29T12:00:00Z","request_id":"r1","path":"/v1/messages","request_body":"{}"}`
	if err := os.WriteFile(filepath.Join(dir, "requests-20260729.log"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	idx, err := requestlog.OpenIndex(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	service := NewAdminService(Ports{
		Config:              func() *configdomain.Config { return nil },
		RequestLogDirectory: func() string { return dir },
		RequestLogIndex:     idx,
	})
	_, err = service.Replay(context.Background(), "r1", "deepseek")
	if httpErrorStatus(t, err) != http.StatusServiceUnavailable {
		t.Fatalf("nil config err = %v, want 503", err)
	}
}

func TestTestRoute(t *testing.T) {
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:1",
		Providers: map[string]configdomain.Provider{
			"p1": {Provider: "deepseek", Models: []string{"m1"}, Priority: 2},
			"p2": {Provider: "deepseek", Models: []string{"m1"}, Priority: 1},
		},
	}
	service := NewAdminService(Ports{
		Config: func() *configdomain.Config { return cfg },
		ProbeRuntime: func() (*configdomain.Config, map[string]provider.Provider) {
			return cfg, map[string]provider.Provider{}
		},
	})
	result, err := service.TestRoute(context.Background(), "m1")
	if err != nil {
		t.Fatalf("TestRoute: %v", err)
	}
	if result.Model != "m1" || len(result.Results) != 2 {
		t.Fatalf("result = %+v", result)
	}
	// Priority order: p2 (priority 1) before p1 (priority 2).
	if result.Results[0].Provider != "p2" || result.Results[1].Provider != "p1" {
		t.Errorf("order = %s, %s — want priority order p2, p1", result.Results[0].Provider, result.Results[1].Provider)
	}
	for _, r := range result.Results {
		if r.OK || !strings.Contains(r.Reason, "not available") {
			t.Errorf("target = %+v, want ok:false with the not-available reason", r)
		}
	}

	// Unknown model → 404 with the available routes listed.
	_, err = service.TestRoute(context.Background(), "ghost")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != 404 || !strings.Contains(err.Error(), "m1") {
		t.Errorf("unknown model err = %v, want 404 listing routes", err)
	}
	// Empty model → 400.
	if _, err := service.TestRoute(context.Background(), ""); err == nil {
		t.Error("empty model accepted")
	}
}

// TestTestRouteProbesLiveTargets drives the impl-non-nil branch of TestRoute:
// a target with a real provider impl is probed against the upstream via
// probe.Exchange (priority order preserved) and its data row carries
// ok/status/latency; a route target whose provider is missing from the config
// surfaces the "provider not in config" data row instead of aborting.
func TestTestRouteProbesLiveTargets(t *testing.T) {
	var probeHits int32
	var gotPath, gotAuth, gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&probeHits, 1)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:1",
		Providers: map[string]configdomain.Provider{
			"live": {Provider: "deepseek", OpenAIBaseURL: up.URL, Models: []string{"m-live"}, Priority: 1},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m-live": {
				{Provider: "live", Model: "m-live", Priority: 1},
				{Provider: "ghost", Model: "m-live", Priority: 2}, // provider absent from config: defensive data row
			},
		},
	}
	service := NewAdminService(Ports{
		Config: func() *configdomain.Config { return cfg },
		ProbeRuntime: func() (*configdomain.Config, map[string]provider.Provider) {
			return cfg, map[string]provider.Provider{"live": &refreshFakeProv{}}
		},
	})
	result, err := service.TestRoute(context.Background(), "m-live")
	if err != nil {
		t.Fatalf("TestRoute: %v", err)
	}
	if result.Model != "m-live" || len(result.Results) != 2 {
		t.Fatalf("result = %+v, want two data rows", result)
	}
	// Row 0: the live target probed the upstream through the real exchange.
	live := result.Results[0]
	if !live.OK || live.Provider != "live" || live.HTTPStatus != 200 || live.Reason != "" || live.LatencyMs < 0 {
		t.Errorf("live row = %+v, want ok:true status 200 with no reason", live)
	}
	// The probe used the impl's request shape and credentials.
	if gotPath != "/chat/completions" || gotAuth != "Bearer k" || !strings.Contains(gotBody, `"model":"m-live"`) {
		t.Errorf("probe upstream exchange = path %q auth %q body %q", gotPath, gotAuth, gotBody)
	}
	// Row 1: the missing provider is per-target data, never an abort.
	ghost := result.Results[1]
	if ghost.OK || ghost.Provider != "ghost" || ghost.Reason != "provider not in config" {
		t.Errorf("ghost row = %+v, want ok:false with the not-in-config reason", ghost)
	}
	// A 200 verdict is final: the cross-leg fallback must not re-probe.
	if got := atomic.LoadInt32(&probeHits); got != 1 {
		t.Fatalf("upstream probe hits = %d, want exactly one", got)
	}
}

func TestPullModelsCatalog(t *testing.T) {
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"zhipuai":{"models":{"glm-4.7":{"limit":{"context":128000,"output":8192}}}}}`))
	}))
	defer md.Close()
	t.Setenv("MP_MODELSDEV_URL", md.URL)
	home := t.TempDir()
	service := NewAdminService(Ports{HomeDir: func() string { return home }})
	res, err := service.PullModelsCatalog(context.Background())
	if err != nil {
		t.Fatalf("PullModelsCatalog: %v", err)
	}
	if res.Status != "refreshed" || res.Count == 0 {
		t.Errorf("result = %+v", res)
	}
	// The cache file landed under the injected home — never the real HOME.
	if _, err := os.Stat(filepath.Join(home, ".model-proxy", "models_cache.json")); err != nil {
		t.Errorf("catalog cache not written under fake home: %v", err)
	}
}

// TestPullModelsCatalogWarningsRouteThroughLogx verifies the daemon Web API
// pull path routes stale-cache fallback warnings through logx (timestamped and
// level-filtered) rather than writing raw lines to os.Stderr.
func TestPullModelsCatalogWarningsRouteThroughLogx(t *testing.T) {
	home := t.TempDir()
	cachePath := configdomain.ModelsCatalogPath(home)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatal(err)
	}
	stale := `{"fetched_at":"` + time.Now().Add(-72*time.Hour).UTC().Format(time.RFC3339Nano) + `","etag":"","by_name":{"m":{"ctx":4096,"out":1024}}}`
	if err := os.WriteFile(cachePath, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer md.Close()
	t.Setenv("MP_MODELSDEV_URL", md.URL)

	savedLevel := logx.CurrentLevel()
	savedWriter := log.Writer()
	savedFlags := log.Flags()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	logx.SetLevel("warn")
	t.Cleanup(func() {
		log.SetOutput(savedWriter)
		log.SetFlags(savedFlags)
		logx.SetLevel(savedLevel.String())
	})

	service := NewAdminService(Ports{HomeDir: func() string { return home }})
	if _, err := service.PullModelsCatalog(context.Background()); err != nil {
		t.Fatalf("PullModelsCatalog: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "models.dev returned HTTP 503") || !strings.Contains(out, "using catalog cached") {
		t.Fatalf("PullModelsCatalog fallback warning bypassed logx; captured = %q", out)
	}
	if !regexp.MustCompile(`(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}\.\d{6} `).MatchString(out) {
		t.Fatalf("PullModelsCatalog fallback warning missing timestamp: %q", out)
	}
}

// accountProbeUpstream is a probe upstream that records the model each request
// names and answers 200. probe.Callable is synchronous, so a mutex-guarded
// slice is the whole ledger.
func accountProbeUpstream(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var probed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		probed = append(probed, req.Model)
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), probed...)
	}
}

// accountProbeService wires one account ("up#<accountID>") whose operator
// override projection is overrides (nil = nothing disabled).
func accountProbeService(t *testing.T, cfg *configdomain.Config, accountID string, overrides map[string][]string) *AdminService {
	t.Helper()
	setTestHome(t)
	if err := accounts.NewStore(accounts.HomeDir()).Save("up", "zhipu", accounts.Pool{Accounts: []accounts.Account{
		{ID: accountID, APIKey: "k"},
	}}); err != nil {
		t.Fatal(err)
	}
	ports := probePorts(cfg, map[string]provider.Provider{"up#" + accountID: fakeProbeImpl{}})
	ports.DisabledModels = func() map[string][]string { return overrides }
	return NewAdminService(ports)
}

// TestProbeAccountSkipsOperatorDisabledModel: the account test names the first
// model the operator has NOT disabled — a disabled model is never routed or
// exposed, so probing it says nothing about what the account serves, and it
// spends a real upstream request on a model taken out of rotation (live
// 2026-12-14: the model five providers' account test named was disabled).
// Candidates are the provider's models in RouteModelsForProvider order (its
// sorted model set), then its models: list.
func TestProbeAccountSkipsOperatorDisabledModel(t *testing.T) {
	accountID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	upstream, probed := accountProbeUpstream(t)
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up": {Provider: "zhipu", OpenAIBaseURL: upstream.URL, Models: []string{"a-off", "live"}},
		},
	}
	service := accountProbeService(t, cfg, accountID, map[string][]string{"up": {"a-off"}})

	result, err := service.ProbeAccount(context.Background(), "up", accountID)
	if err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if !result.OK || result.Model != "live" {
		t.Fatalf("probe result = %+v, want the first model that is not disabled (live)", result)
	}
	if got := probed(); !reflect.DeepEqual(got, []string{"live"}) {
		t.Fatalf("upstream probes = %v, want exactly one probe naming live", got)
	}
}

// TestProbeAccountEveryModelDisabled: with nothing left to name, the account
// test answers the existing 400 "no model to probe" class naming the disabled
// models, instead of falling back to one of them.
func TestProbeAccountEveryModelDisabled(t *testing.T) {
	accountID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	upstream, probed := accountProbeUpstream(t)
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up": {Provider: "zhipu", OpenAIBaseURL: upstream.URL, Models: []string{"a-off"}},
		},
	}
	service := accountProbeService(t, cfg, accountID, map[string][]string{"up": {"a-off"}})

	_, err := service.ProbeAccount(context.Background(), "up", accountID)
	if httpErrorStatus(t, err) != http.StatusBadRequest || !strings.Contains(err.Error(), "operator-disabled") {
		t.Fatalf("err = %v (status %d), want 400 naming the disabled models", err, httpErrorStatus(t, err))
	}
	if got := probed(); len(got) != 0 {
		t.Fatalf("upstream probes = %v, want none", got)
	}
}

// TestProbeAccountDisabledKeyScope pins which disable entries apply to ONE
// account's test: the provider's own key (it covers every account) and this
// account's virtual key ("up#<id>") — the pair scheduling's TargetDisabled
// consults. An entry under a sibling account's virtual key does not apply:
// this account still routes the model.
func TestProbeAccountDisabledKeyScope(t *testing.T) {
	accountID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	sibling := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "kb"})
	for _, tc := range []struct {
		name      string
		overrides map[string][]string
		wantModel string
	}{
		{"provider key", map[string][]string{"up": {"a-m"}}, "fallback"},
		{"own virtual key", map[string][]string{"up#" + accountID: {"a-m"}}, "fallback"},
		{"sibling virtual key", map[string][]string{"up#" + sibling: {"a-m"}}, "a-m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, probed := accountProbeUpstream(t)
			cfg := &configdomain.Config{
				Providers: map[string]configdomain.Provider{
					"up": {Provider: "zhipu", OpenAIBaseURL: upstream.URL, Models: []string{"a-m", "fallback"}},
				},
			}
			service := accountProbeService(t, cfg, accountID, tc.overrides)

			result, err := service.ProbeAccount(context.Background(), "up", accountID)
			if err != nil || result.Model != tc.wantModel {
				t.Fatalf("probe = %+v, err %v; want the first model this account may serve (%s)", result, err, tc.wantModel)
			}
			if got := probed(); !reflect.DeepEqual(got, []string{tc.wantModel}) {
				t.Fatalf("upstream probes = %v, want exactly one probe naming %s", got, tc.wantModel)
			}
		})
	}
}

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
