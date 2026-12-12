package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/provider"
	"model-proxy/internal/webauth"
)

type readAPIStub struct {
	dashboard       Dashboard
	logFile         string
	logDir          string
	queries         RequestLogQueries
	accounts        []ProviderAccounts
	tokens          []TokenUsage
	agentRows       []AgentUsage
	tokensFrom      int64
	agentsFrom      int64
	tokensTo        int64
	agentsTo        int64
	statsSince      int64
	stats           func(StatsQuery) ([]observestats.Bucket, error)
	agents          func(AgentStatsQuery) ([]observestats.AgentBucket, error)
	analytics       func(AnalyticsQuery) ([]observestats.AnalyticsBucket, error)
	analyticsAgents func(AnalyticsQuery) []string
	pricing         PricingSnapshot
	pins            []Pin
	config          func() (ConfigDocument, error)
	presets         []configdomain.Preset
	mcpSurface      MCPSurface
	mcpAnalytics    func(MCPAnalyticsQuery) (MCPAnalyticsResult, error)
	models          ModelsDocument
	takeover        func() (TakeoverSurface, error)
	takeoverPreview func(TakeoverRunRequest, bool) (TakeoverPreview, error)
}

func (r *readAPIStub) Dashboard(time.Time) Dashboard { return r.dashboard }
func (r *readAPIStub) LogFile() string               { return r.logFile }
func (r *readAPIStub) RequestLogDirectory() string   { return r.logDir }
func (r *readAPIStub) RequestLogQueries() RequestLogQueries {
	return r.queries
}

// dirRequestLogQueries adapts a raw request-log directory to the query port
// via requestlog.OpenIndex for handler shape tests.
type dirRequestLogQueries struct{ dir string }

func (dirRequestLogQueries) KeyUsage(requestlog.Filter, string) ([]requestlog.KeyUsageEntry, error) {
	return nil, nil
}

func (d dirRequestLogQueries) SummariesWithFacets(f requestlog.Filter) ([]requestlog.Summary, requestlog.Facets, error) {
	idx, err := requestlog.OpenIndex(d.dir, "")
	if err != nil {
		return nil, requestlog.Facets{}, err
	}
	defer idx.Close()
	return idx.SummariesWithFacets(f)
}
func (d dirRequestLogQueries) Detail(id, stream string) ([]requestlog.Record, error) {
	if stream == "mcp" {
		return nil, nil
	}
	idx, err := requestlog.OpenIndex(d.dir, "")
	if err != nil {
		return nil, err
	}
	defer idx.Close()
	return idx.Detail(id)
}
func (d dirRequestLogQueries) SessionSummaries(limit int, costOf func(string, string, requestlog.Usage) float64) ([]requestlog.SessionSummary, error) {
	idx, err := requestlog.OpenIndex(d.dir, "")
	if err != nil {
		return nil, err
	}
	defer idx.Close()
	return idx.SessionSummaries(limit, costOf)
}
func (r *readAPIStub) Accounts() []ProviderAccounts { return r.accounts }
func (r *readAPIStub) Tokens(from, to int64) ([]TokenUsage, error) {
	r.tokensFrom, r.tokensTo = from, to
	return r.tokens, nil
}
func (r *readAPIStub) Agents(from, to int64) ([]AgentUsage, error) {
	r.agentsFrom, r.agentsTo = from, to
	return r.agentRows, nil
}
func (r *readAPIStub) StatsSince() int64    { return r.statsSince }
func (r *readAPIStub) MCPStatsSince() int64 { return r.statsSince }
func (r *readAPIStub) Stats(q StatsQuery) ([]observestats.Bucket, error) {
	if r.stats == nil {
		return nil, nil
	}
	return r.stats(q)
}
func (r *readAPIStub) AgentStats(q AgentStatsQuery) ([]observestats.AgentBucket, error) {
	if r.agents == nil {
		return nil, nil
	}
	return r.agents(q)
}
func (r *readAPIStub) Analytics(q AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
	if r.analytics == nil {
		return nil, nil
	}
	return r.analytics(q)
}
func (r *readAPIStub) AnalyticsAgentNames(q AnalyticsQuery) []string {
	if r.analyticsAgents == nil {
		return nil
	}
	return r.analyticsAgents(q)
}
func (r *readAPIStub) Pricing() PricingSnapshot { return r.pricing }
func (r *readAPIStub) Pins() []Pin              { return r.pins }
func (r *readAPIStub) ConfigDocument() (ConfigDocument, error) {
	if r.config == nil {
		return ConfigDocument{}, nil
	}
	return r.config()
}

func newReadServerWithCommands(t *testing.T, reads *readAPIStub, commands *commandFake) *Server {
	t.Helper()
	return newReadServer(t, reads, func(o *Options) { o.commands = commands })
}

func newReadServer(t *testing.T, reads *readAPIStub, opts ...func(*Options)) *Server {
	t.Helper()
	options := Options{
		reads:    reads,
		commands: &commandFake{},
		Assets: fstest.MapFS{
			"assets/index.html": {Data: []byte("INDEX")},
			"assets/styles.css": {Data: []byte("CSS")},
		},
	}
	for _, opt := range opts {
		opt(&options)
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// serveWebRequest dispatches one request through the mux routes Register
// installs — the same dispatch production uses.
func serveWebRequest(s *Server, w http.ResponseWriter, r *http.Request) {
	mux := http.NewServeMux()
	s.Register(mux)
	mux.ServeHTTP(w, r)
}

func serveRead(t *testing.T, s *Server, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	serveWebRequest(s, recorder, httptest.NewRequest(method, path, nil))
	return recorder
}

func decodeReadJSON(t *testing.T, recorder *httptest.ResponseRecorder, out any) {
	t.Helper()
	if got := recorder.Header().Get("content-type"); got != "application/json" {
		t.Fatalf("content-type = %q, want application/json", got)
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), out); err != nil {
		t.Fatalf("decode JSON %q: %v", recorder.Body.String(), err)
	}
}

// TestReadModelsEndpoint pins GET /api/models: 200 with the documented
// {providers:{name:{fingerprint,probed_at,models:{id:{chat,anthropic,responses}}}},
// catalog:{count,fetched_at?,etag?}} shape, and an empty store projecting
// {"providers":{},"catalog":{"count":0}} (never null).
func TestReadModelsEndpoint(t *testing.T) {
	probed := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	reads := &readAPIStub{models: ModelsDocument{Providers: map[string]ProviderModelCaps{
		"up": {
			Fingerprint: "0123456789abcdef",
			ProbedAt:    probed,
			Models: map[string]ModelProtocols{
				"m1": {Chat: "yes", Anthropic: "no", Responses: "unknown"},
			},
		},
	}}}
	s := newReadServer(t, reads)

	rec := serveRead(t, s, http.MethodGet, "/api/models")
	var got struct {
		Providers map[string]struct {
			Fingerprint string `json:"fingerprint"`
			ProbedAt    string `json:"probed_at"`
			Models      map[string]struct {
				Chat      string `json:"chat"`
				Anthropic string `json:"anthropic"`
				Responses string `json:"responses"`
			} `json:"models"`
		} `json:"providers"`
	}
	decodeReadJSON(t, rec, &got)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/models = %d, want 200", rec.Code)
	}
	up, ok := got.Providers["up"]
	if !ok || up.Fingerprint != "0123456789abcdef" || up.ProbedAt != "2026-09-01T10:00:00Z" {
		t.Fatalf("providers[up] = %+v", got.Providers["up"])
	}
	if m := up.Models["m1"]; m.Chat != "yes" || m.Anthropic != "no" || m.Responses != "unknown" {
		t.Errorf("models[m1] = %+v, want yes/no/unknown", m)
	}

	// Empty store → {"providers":{},"catalog":{"count":0},"match":[],"disabled":{},"unprobed":{}}
	// (non-null collections; the admin projection always initializes them, the
	// transport normalizes nil Disabled/Unprobed stubs the same way).
	reads.models = ModelsDocument{
		Providers: map[string]ProviderModelCaps{},
		Match:     []ModelMatchEntry{},
	}
	rec = serveRead(t, s, http.MethodGet, "/api/models")
	if rec.Code != http.StatusOK {
		t.Fatalf("empty store: GET /api/models = %d, want 200", rec.Code)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != `{"providers":{},"catalog":{"count":0},"match":[],"disabled":{},"unprobed":{}}` {
		t.Errorf("empty store body = %s, want {\"providers\":{},\"catalog\":{\"count\":0},\"match\":[],\"disabled\":{},\"unprobed\":{}}", body)
	}

	// GET-only route: POST falls through to the JSON 404 like every read endpoint.
	if rec := serveRead(t, s, http.MethodPost, "/api/models"); rec.Code != http.StatusNotFound {
		t.Errorf("POST /api/models = %d, want 404 (no route for this method)", rec.Code)
	}
}

func writeReadLog(t *testing.T, dir string, records ...requestlog.Record) {
	t.Helper()
	path := filepath.Join(dir, "requests-20260729-120000.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if err := json.NewEncoder(file).Encode(record); err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReadUIAndAPIRouter(t *testing.T) {
	s := newReadServer(t, &readAPIStub{})

	index := serveRead(t, s, http.MethodGet, "/ui/")
	if index.Code != http.StatusOK || index.Body.String() != "INDEX" {
		t.Fatalf("index = (%d, %q), want (200, INDEX)", index.Code, index.Body.String())
	}
	if got := index.Header().Get("content-type"); got != "text/html; charset=utf-8" {
		t.Fatalf("index content-type = %q", got)
	}
	css := serveRead(t, s, http.MethodGet, "/ui/styles.css")
	if css.Code != http.StatusOK || css.Header().Get("content-type") != "text/css; charset=utf-8" {
		t.Fatalf("css = (%d, %q)", css.Code, css.Header().Get("content-type"))
	}
	if missing := serveRead(t, s, http.MethodGet, "/ui/missing.js"); missing.Code != http.StatusNotFound {
		t.Fatalf("missing UI status = %d, want 404", missing.Code)
	}
	if root := serveRead(t, s, http.MethodGet, "/elsewhere"); root.Code != http.StatusNotFound {
		t.Fatalf("non-Web route status = %d, want 404", root.Code)
	}

	wrongMethod := serveRead(t, s, http.MethodPost, "/api/status")
	var routeError struct {
		Error string `json:"error"`
	}
	decodeReadJSON(t, wrongMethod, &routeError)
	if wrongMethod.Code != http.StatusNotFound || routeError.Error != "no api route for /api/status" {
		t.Fatalf("wrong method = (%d, %#v)", wrongMethod.Code, routeError)
	}
	viaMux := http.NewServeMux()
	s.Register(viaMux)
	recorder := httptest.NewRecorder()
	viaMux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/ui/", nil))
	if recorder.Code != http.StatusOK || recorder.Body.String() != "INDEX" {
		t.Fatalf("registered UI = (%d, %q)", recorder.Code, recorder.Body.String())
	}

	id := s.sessions.Create("p", "verify")
	if got, ok := s.sessions.Snapshot(id); !ok || got != (LoginUpdate{State: "pending", Detail: "verify"}) {
		t.Fatalf("session snapshot = (%#v, %v)", got, ok)
	}
}

func TestReadStatusAccountsTokensPinsAndConfig(t *testing.T) {
	expires := time.Date(2026, 7, 30, 1, 2, 3, 0, time.FixedZone("test", 8*3600))
	reads := &readAPIStub{
		dashboard: Dashboard{
			Uptime: "1m", Listen: "127.0.0.1:8317", Health: map[string]any{"p": "healthy"},
			ModelLocks: map[string][]map[string]any{"r": {{"provider": "p"}}}, Quota: map[string]any{"p": 99},
			Schedule: json.RawMessage(`{"enabled":true}`), Counters: map[string]Metrics{"p": {Requests: 2}},
			Warnings:         []string{"watch quota"},
			CredentialAlerts: []CredentialAlert{{Key: "aqp#acc1", Class: "session-expired", Err: "session expired (HTTP 401): Session expired", Since: 1762857510}},
		},
		accounts:   []ProviderAccounts{{Name: "upstream", ProviderID: "p", Billing: "metered", Accounts: []Account{{ID: "a", Label: "primary"}}}},
		tokens:     []TokenUsage{{Provider: "p", Model: "m", Input: 3, Output: 4, CacheCreation: 1, CacheRead: 2, Total: 10, Requests: 1}},
		agentRows:  []AgentUsage{{Agent: "pi", Requests: 1, Input: 3, Output: 4, CacheCreation: 1, CacheRead: 2, Total: 10, Models: []AgentModelUsage{{Provider: "p", Model: "m", Requests: 1, Input: 3, Output: 4, CacheCreation: 1, CacheRead: 2, Total: 10}}}},
		statsSince: 1788874500,
		pins:       []Pin{{Route: "chat", Provider: "p", ExpiresAt: expires}, {Route: "all", Provider: "fallback"}},
		config: func() (ConfigDocument, error) {
			threshold := 7
			return ConfigDocument{YAML: "listen: :8317\n", Summary: ConfigSummary{Listen: ":8317", ProviderCount: 1, RouteCount: 2}, ProviderModels: map[string][]string{"p": {"m"}}, Routes: map[string][]ConfigRouteTarget{"chat": {{Provider: "p", Model: "m", Priority: 3}}}, RouteStrategies: map[string]string{"chat": "load_balance"}, Settings: ConfigSettings{LogLevel: "warn", Scheduling: ConfigScheduling{CircuitThreshold: &threshold}}}, nil
		},
	}
	s := newReadServer(t, reads, func(o *Options) { o.Version = "v-test" })

	status := serveRead(t, s, http.MethodGet, "/api/status")
	var gotStatus struct {
		Uptime           string                      `json:"uptime"`
		Version          string                      `json:"version"`
		Listen           string                      `json:"listen"`
		Warnings         []string                    `json:"warnings"`
		Counters         map[string]Metrics          `json:"counters"`
		Schedule         json.RawMessage             `json:"schedule"`
		Health           map[string]any              `json:"health"`
		Quota            map[string]any              `json:"quota"`
		Locks            map[string][]map[string]any `json:"model_locks"`
		CredentialAlerts []CredentialAlert           `json:"credential_alerts"`
	}
	decodeReadJSON(t, status, &gotStatus)
	if status.Code != http.StatusOK || gotStatus.Uptime != "1m" || gotStatus.Version != "v-test" || gotStatus.Listen != "127.0.0.1:8317" || gotStatus.Counters["p"].Requests != 2 || gotStatus.Health["p"] != "healthy" || gotStatus.Quota["p"] != float64(99) || len(gotStatus.Locks["r"]) != 1 || string(gotStatus.Schedule) != `{"enabled":true}` || strings.Join(gotStatus.Warnings, ",") != "watch quota" {
		t.Fatalf("unexpected status projection: %#v", gotStatus)
	}
	if len(gotStatus.CredentialAlerts) != 1 || gotStatus.CredentialAlerts[0].Key != "aqp#acc1" || gotStatus.CredentialAlerts[0].Class != "session-expired" || gotStatus.CredentialAlerts[0].Since != 1762857510 {
		t.Fatalf("credential_alerts = %#v, want the aqp session-expired entry", gotStatus.CredentialAlerts)
	}

	accounts := serveRead(t, s, http.MethodGet, "/api/accounts")
	var gotAccounts struct {
		Providers []ProviderAccounts `json:"providers"`
	}
	decodeReadJSON(t, accounts, &gotAccounts)
	if accounts.Code != http.StatusOK || len(gotAccounts.Providers) != 1 || gotAccounts.Providers[0].Accounts[0].ID != "a" {
		t.Fatalf("accounts = %#v", gotAccounts)
	}
	tokens := serveRead(t, s, http.MethodGet, "/api/tokens")
	var gotTokens struct {
		Usage  []TokenUsage `json:"usage"`
		Agents []AgentUsage `json:"agents"`
		Since  int64        `json:"since"`
	}
	decodeReadJSON(t, tokens, &gotTokens)
	if tokens.Code != http.StatusOK || len(gotTokens.Usage) != 1 ||
		gotTokens.Usage[0] != (TokenUsage{Provider: "p", Model: "m", Input: 3, Output: 4, CacheCreation: 1, CacheRead: 2, Total: 10, Requests: 1}) {
		t.Fatalf("tokens = %#v", gotTokens)
	}
	wantAgent := AgentUsage{Agent: "pi", Requests: 1, Input: 3, Output: 4, CacheCreation: 1, CacheRead: 2, Total: 10,
		Models: []AgentModelUsage{{Provider: "p", Model: "m", Requests: 1, Input: 3, Output: 4, CacheCreation: 1, CacheRead: 2, Total: 10}}}
	if len(gotTokens.Agents) != 1 || !reflect.DeepEqual(gotTokens.Agents[0], wantAgent) {
		t.Fatalf("tokens.agents = %#v", gotTokens.Agents)
	}
	if reads.tokensFrom != 0 || reads.agentsFrom != 0 {
		t.Errorf("default tokens from = %d/%d, want 0", reads.tokensFrom, reads.agentsFrom)
	}

	// from/to selects a persisted-bucket range: unix seconds or RFC3339
	// (same parser as /api/stats), from truncated down to the minute
	// boundary. Unparseable bounds and from > to are 400.
	ranged := serveRead(t, s, http.MethodGet, "/api/tokens?from=1788874517&to=1788878100")
	var rangedBody struct {
		From int64 `json:"from"`
		To   int64 `json:"to"`
	}
	decodeReadJSON(t, ranged, &rangedBody)
	if ranged.Code != http.StatusOK {
		t.Fatalf("from/to tokens = %d", ranged.Code)
	}
	if rangedBody.From != 1788874500 || rangedBody.To != 1788878100 {
		t.Errorf("range echo = (%d, %d), want (1788874500, 1788878100)", rangedBody.From, rangedBody.To)
	}
	if reads.tokensFrom != 1788874500 || reads.agentsFrom != 1788874500 {
		t.Errorf("from=1788874517 truncated to %d/%d, want minute boundary 1788874500",
			reads.tokensFrom, reads.agentsFrom)
	}
	// A to inside a minute selects exactly the buckets of its minute floor
	// (storage is minute-aligned: bucket start <= to), so the query receives
	// the floor — the Status tab's 5s ticks within one minute then ask the
	// stats store for one identical range it can answer from its memo — while
	// the response echoes the requested to. A to whose floor would be 0 (the
	// "unbounded" sentinel) is passed through unchanged.
	insideMinute := serveRead(t, s, http.MethodGet, "/api/tokens?from=1788874517&to=1788878125")
	var insideMinuteBody struct {
		To int64 `json:"to"`
	}
	decodeReadJSON(t, insideMinute, &insideMinuteBody)
	if insideMinute.Code != http.StatusOK || insideMinuteBody.To != 1788878125 {
		t.Errorf("mid-minute to echo = (%d, %d), want (200, 1788878125)", insideMinute.Code, insideMinuteBody.To)
	}
	if reads.tokensTo != 1788878100 || reads.agentsTo != 1788878100 {
		t.Errorf("mid-minute to queried as %d/%d, want the minute floor 1788878100", reads.tokensTo, reads.agentsTo)
	}
	if rec := serveRead(t, s, http.MethodGet, "/api/tokens?to=30"); rec.Code != http.StatusOK ||
		reads.tokensTo != 30 || reads.agentsTo != 30 {
		t.Errorf("to=30 = (%d, %d/%d), want 200 with to kept at 30 (a 0 floor would mean unbounded)",
			rec.Code, reads.tokensTo, reads.agentsTo)
	}
	rfc := serveRead(t, s, http.MethodGet, "/api/tokens?from=2026-09-08T00:00:00Z")
	if rfc.Code != http.StatusOK || reads.tokensFrom != 1788825600 {
		t.Errorf("RFC3339 from = (%d, %d), want (200, 1788825600)", rfc.Code, reads.tokensFrom)
	}
	for _, url := range []string{
		"/api/tokens?from=soon",
		"/api/tokens?to=tomorrow",
		"/api/tokens?from=200&to=100",
	} {
		rec := serveRead(t, s, http.MethodGet, url)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", url, rec.Code)
		}
	}
	if gotTokens.Since != 1788874500 {
		t.Fatalf("tokens.since = %d, want 1788874500", gotTokens.Since)
	}

	pins := serveRead(t, s, http.MethodGet, "/api/pin")
	var gotPins struct {
		Pins []struct {
			Route     string `json:"route"`
			Provider  string `json:"provider"`
			ExpiresAt string `json:"expires_at"`
		} `json:"pins"`
	}
	decodeReadJSON(t, pins, &gotPins)
	if pins.Code != http.StatusOK || len(gotPins.Pins) != 2 || gotPins.Pins[0].ExpiresAt != "2026-07-29T17:02:03Z" || gotPins.Pins[1].ExpiresAt != "" {
		t.Fatalf("pins = %#v", gotPins)
	}

	config := serveRead(t, s, http.MethodGet, "/api/config")
	var gotConfig ConfigDocument
	decodeReadJSON(t, config, &gotConfig)
	if config.Code != http.StatusOK || gotConfig.Summary.RouteCount != 2 || gotConfig.ProviderModels["p"][0] != "m" || gotConfig.Routes["chat"][0].Priority != 3 {
		t.Fatalf("config = %#v", gotConfig)
	}
	// The scalar settings and route_strategies projections must survive
	// GET /api/config intact (docs/web-api.md GET /api/config).
	if gotConfig.Settings.LogLevel != "warn" || gotConfig.Settings.Scheduling.CircuitThreshold == nil || *gotConfig.Settings.Scheduling.CircuitThreshold != 7 {
		t.Fatalf("config settings = %#v", gotConfig.Settings)
	}
	if gotConfig.RouteStrategies["chat"] != "load_balance" {
		t.Fatalf("config route_strategies = %#v, want chat=load_balance", gotConfig.RouteStrategies)
	}

	reads.config = func() (ConfigDocument, error) {
		return ConfigDocument{}, errors.New("config unavailable")
	}
	failed := serveRead(t, s, http.MethodGet, "/api/config")
	var routeError struct {
		Error string `json:"error"`
	}
	decodeReadJSON(t, failed, &routeError)
	if failed.Code != http.StatusInternalServerError || routeError.Error != "config unavailable" {
		t.Fatalf("config failure = (%d, %#v)", failed.Code, routeError)
	}
}

// TestRequestsListFoldsFailoverLegs pins the /api/requests fold at the
// transport layer: paired legs fold into their committed row's failed_hops
// (attempt-ascending, metadata only — no leg evidence text in the list), an
// unanswered request keeps its newest leg as the only row, the errors filter
// sees surviving terminal statuses, and leg-only providers stay out of the
// facets (docs/web-api.md /api/requests).
func TestRequestsListFoldsFailoverLegs(t *testing.T) {
	tmp := t.TempDir()
	writeReadLog(t, tmp,
		requestlog.Record{Ts: "2026-10-27T03:36:29Z", RequestID: "req-a", CalledModel: "m", Provider: "pool-a", Agent: "ssc", Attempt: 0, Status: 502, LatencyMs: 300, AttemptOnly: true, ResponseBody: `read: operation timed out`},
		requestlog.Record{Ts: "2026-10-27T03:36:30Z", RequestID: "req-a", CalledModel: "m", Provider: "pool-b", Agent: "ssc", Attempt: 1, Status: 429, LatencyMs: 120, AttemptOnly: true},
		requestlog.Record{Ts: "2026-10-27T03:36:31Z", RequestID: "req-a", CalledModel: "m", Provider: "pool-c", Agent: "ssc", Attempt: 2, Status: 200, LatencyMs: 4700, RequestBody: "secret-req", ResponseBody: "reply"},
		requestlog.Record{Ts: "2026-10-27T03:36:32Z", RequestID: "req-b", CalledModel: "m", Provider: "pool-a", Agent: "ssc", Attempt: 0, Status: 502, LatencyMs: 240, AttemptOnly: true, ResponseBody: `read: operation timed out`},
	)
	reads := &readAPIStub{logFile: "ignored", queries: dirRequestLogQueries{tmp}}
	s := newReadServer(t, reads)

	list := serveRead(t, s, http.MethodGet, "/api/requests")
	var got struct {
		Enabled bool                 `json:"enabled"`
		Records []requestlog.Summary `json:"records"`
		Facets  requestlog.Facets    `json:"facets"`
	}
	decodeReadJSON(t, list, &got)
	if list.Code != http.StatusOK || !got.Enabled || len(got.Records) != 2 {
		t.Fatalf("folded list = (%d, %#v), want the committed row and the unanswered leg", list.Code, got.Records)
	}
	byID := map[string]requestlog.Summary{}
	for _, r := range got.Records {
		byID[r.RequestID] = r
	}
	a := byID["req-a"]
	if a.AttemptOnly || a.Status != 200 || len(a.FailedHops) != 2 ||
		a.FailedHops[0] != (requestlog.FailedHop{Provider: "pool-a", Status: 502, Attempt: 0, LatencyMs: 300}) ||
		a.FailedHops[1] != (requestlog.FailedHop{Provider: "pool-b", Status: 429, Attempt: 1, LatencyMs: 120}) {
		t.Fatalf("committed row fold = %#v", a)
	}
	b := byID["req-b"]
	if !b.AttemptOnly || b.FailedHops != nil {
		t.Fatalf("unanswered leg row = %#v", b)
	}
	if !strings.Contains(list.Body.String(), `"failed_hops"`) {
		t.Fatalf("wire shape lost the failed_hops key: %s", list.Body.String())
	}
	if strings.Contains(list.Body.String(), "operation timed out") || strings.Contains(list.Body.String(), "secret-req") {
		t.Fatalf("list leaked leg evidence or bodies: %s", list.Body.String())
	}
	if len(got.Facets.Providers) != 1 || got.Facets.Providers[0] != "pool-c" {
		t.Fatalf("facets providers = %#v, want the committed provider only (legs excluded)", got.Facets.Providers)
	}

	errs := serveRead(t, s, http.MethodGet, "/api/requests?errors=1")
	var gotErrs struct {
		Records []requestlog.Summary `json:"records"`
	}
	decodeReadJSON(t, errs, &gotErrs)
	if errs.Code != http.StatusOK || len(gotErrs.Records) != 1 || gotErrs.Records[0].RequestID != "req-b" {
		t.Fatalf("errors-only = (%d, %#v), want the unanswered terminal only", errs.Code, gotErrs.Records)
	}
}

func TestReadLogsAndRequestLogEndpoints(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "daemon.log")
	if err := os.WriteFile(logPath, []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reads := &readAPIStub{logFile: "ignored", queries: dirRequestLogQueries{tmp}}
	s := newReadServer(t, reads, func(o *Options) { o.LogFile = func() string { return logPath } })
	logs := serveRead(t, s, http.MethodGet, "/api/logs?tail=2")
	var gotLogs struct {
		Lines []string `json:"lines"`
	}
	decodeReadJSON(t, logs, &gotLogs)
	if logs.Code != http.StatusOK || strings.Join(gotLogs.Lines, ",") != "two,three" {
		t.Fatalf("logs = %#v", gotLogs)
	}
	var largeLog strings.Builder
	for line := 1; line <= 1002; line++ {
		_, _ = fmt.Fprintf(&largeLog, "line-%d\n", line)
	}
	if err := os.WriteFile(logPath, []byte(largeLog.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	capped := serveRead(t, s, http.MethodGet, "/api/logs?tail=5000")
	var gotCapped struct {
		Lines []string `json:"lines"`
	}
	decodeReadJSON(t, capped, &gotCapped)
	if capped.Code != http.StatusOK || len(gotCapped.Lines) != 1000 {
		t.Fatalf("capped logs status=%d count=%d", capped.Code, len(gotCapped.Lines))
	}
	if gotCapped.Lines[0] != "line-3" || gotCapped.Lines[999] != "line-1002" {
		t.Fatalf("capped logs first=%q last=%q", gotCapped.Lines[0], gotCapped.Lines[999])
	}

	writeReadLog(t, tmp,
		requestlog.Record{Ts: "2026-07-29T12:00:00Z", RequestID: "old", CalledModel: "m", Provider: "p", Status: 200, RequestBody: "secret", ResponseBody: "reply", ResponseHeaders: `{"x-request-id":"x"}`},
		requestlog.Record{Ts: "2026-07-29T12:01:00Z", RequestID: "wanted", Agent: "claude-code", CalledModel: "Model-X", Provider: "Provider-X", Status: 500, RequestBody: "secret", ResponseBody: "reply", ResponseHeaders: `{"x-request-id":"x"}`},
	)
	list := serveRead(t, s, http.MethodGet, "/api/requests?model=model-x&provider=provider-x&errors=1&status=500&limit=5000&from=2026-07-29T12:00:30Z&to=2026-07-29T12:02:00Z")
	var gotList struct {
		Enabled bool                 `json:"enabled"`
		Records []requestlog.Summary `json:"records"`
		Facets  requestlog.Facets    `json:"facets"`
	}
	decodeReadJSON(t, list, &gotList)
	if list.Code != http.StatusOK || !gotList.Enabled || len(gotList.Records) != 1 || gotList.Records[0].RequestID != "wanted" || gotList.Records[0].Status != 500 {
		t.Fatalf("request list = %#v", gotList)
	}
	if gotList.Records[0].Agent != "claude-code" {
		t.Errorf("list summary agent = %q, want claude-code", gotList.Records[0].Agent)
	}
	// Facets are data-driven (distinct log values), NOT the config catalog, and
	// must not be narrowed by the request's own model/provider filter.
	if len(gotList.Facets.Providers) != 2 || len(gotList.Facets.Models) != 2 {
		t.Fatalf("request facets = %#v, want both providers/models despite the filter", gotList.Facets)
	}
	if len(gotList.Facets.ProviderModels["Provider-X"]) != 1 || gotList.Facets.ProviderModels["Provider-X"][0] != "Model-X" {
		t.Fatalf("provider_models facet = %#v", gotList.Facets.ProviderModels)
	}
	if len(gotList.Facets.Agents) != 1 || gotList.Facets.Agents[0] != "claude-code" {
		t.Fatalf("agents facet = %#v, want the one observed label (the agent-less record contributes none)", gotList.Facets.Agents)
	}
	if strings.Contains(list.Body.String(), "secret") || strings.Contains(list.Body.String(), "reply") || strings.Contains(list.Body.String(), "x-request-id") {
		t.Fatalf("request list leaked detail data: %s", list.Body.String())
	}

	// agent= is an exact-match filter wired through to requestlog.Filter.
	byAgent := serveRead(t, s, http.MethodGet, "/api/requests?agent=claude-code")
	var gotAgent struct {
		Records []requestlog.Summary `json:"records"`
	}
	decodeReadJSON(t, byAgent, &gotAgent)
	if byAgent.Code != http.StatusOK || len(gotAgent.Records) != 1 || gotAgent.Records[0].RequestID != "wanted" {
		t.Fatalf("agent filter = (%d, %#v)", byAgent.Code, gotAgent.Records)
	}
	partialAgent := serveRead(t, s, http.MethodGet, "/api/requests?agent=claude")
	decodeReadJSON(t, partialAgent, &gotAgent)
	if partialAgent.Code != http.StatusOK || len(gotAgent.Records) != 0 {
		t.Fatalf("partial agent filter = (%d, %#v), want no rows (exact match)", partialAgent.Code, gotAgent.Records)
	}

	detail := serveRead(t, s, http.MethodGet, "/api/requests/wanted")
	var gotDetail struct {
		Records []requestlog.Record `json:"records"`
	}
	decodeReadJSON(t, detail, &gotDetail)
	if detail.Code != http.StatusOK || len(gotDetail.Records) != 1 || gotDetail.Records[0].RequestBody != "secret" || gotDetail.Records[0].ResponseHeaders != `{"x-request-id":"x"}` {
		t.Fatalf("request detail = %#v", gotDetail)
	}
	if gotDetail.Records[0].Agent != "claude-code" {
		t.Errorf("detail record agent = %q, want claude-code", gotDetail.Records[0].Agent)
	}
	missing := serveRead(t, s, http.MethodGet, "/api/requests/nope")
	var routeError struct {
		Error string `json:"error"`
	}
	decodeReadJSON(t, missing, &routeError)
	if missing.Code != http.StatusNotFound || routeError.Error != "no record for request id nope" {
		t.Fatalf("missing detail = (%d, %#v)", missing.Code, routeError)
	}

	reads.queries = nil
	disabled := serveRead(t, s, http.MethodGet, "/api/requests")
	var gotDisabled struct {
		Enabled bool              `json:"enabled"`
		Records []any             `json:"records"`
		Facets  requestlog.Facets `json:"facets"`
	}
	decodeReadJSON(t, disabled, &gotDisabled)
	// The contract is a NON-NULL empty array: `len(...) != 0` alone would also
	// pass a JSON null (nil slice), so pin the raw bytes too.
	if disabled.Code != http.StatusOK || gotDisabled.Enabled || gotDisabled.Records == nil {
		t.Fatalf("disabled request logging = %#v (records must be a non-null empty array)", gotDisabled)
	}
	if body := disabled.Body.String(); !strings.Contains(body, `"records":[]`) || !strings.Contains(body, `"providers":[]`) || !strings.Contains(body, `"agents":[]`) {
		t.Fatalf("disabled request logging body must serialize records/facets as []: %s", body)
	}
	noDetail := serveRead(t, s, http.MethodGet, "/api/requests/")
	decodeReadJSON(t, noDetail, &routeError)
	if noDetail.Code != http.StatusNotFound || routeError.Error != "request logging is off or no id given" {
		t.Fatalf("disabled detail = (%d, %#v)", noDetail.Code, routeError)
	}
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	reads.queries = dirRequestLogQueries{notADir}
	listFailure := serveRead(t, s, http.MethodGet, "/api/requests")
	decodeReadJSON(t, listFailure, &routeError)
	if listFailure.Code != http.StatusInternalServerError || !strings.HasPrefix(routeError.Error, "request query: ") {
		t.Fatalf("request list error = (%d, %#v)", listFailure.Code, routeError)
	}
	detailFailure := serveRead(t, s, http.MethodGet, "/api/requests/record")
	decodeReadJSON(t, detailFailure, &routeError)
	if detailFailure.Code != http.StatusInternalServerError || !strings.HasPrefix(routeError.Error, "request query: ") {
		t.Fatalf("request detail error = (%d, %#v)", detailFailure.Code, routeError)
	}
}

// TestReadRequestsSessionFilter: the /api/requests?session= param narrows the
// request-log scan to one client session.
func TestReadRequestsSessionFilter(t *testing.T) {
	tmp := t.TempDir()
	writeReadLog(t, tmp,
		requestlog.Record{Ts: "2026-07-29T12:00:00Z", RequestID: "a", SessionID: "sess-a", CalledModel: "m", Provider: "p", Status: 200},
		requestlog.Record{Ts: "2026-07-29T12:01:00Z", RequestID: "b", SessionID: "sess-b", CalledModel: "m", Provider: "p", Status: 200},
	)
	s := newReadServer(t, &readAPIStub{queries: dirRequestLogQueries{tmp}})
	list := serveRead(t, s, http.MethodGet, "/api/requests?session=sess-b")
	var got struct {
		Records []requestlog.Summary `json:"records"`
	}
	decodeReadJSON(t, list, &got)
	if list.Code != http.StatusOK || len(got.Records) != 1 || got.Records[0].RequestID != "b" || got.Records[0].SessionID != "sess-b" {
		t.Fatalf("session-filtered requests = %#v", got)
	}
}

// yearWindowBounds mirrors the handler's heatmap window (the 1st of the
// month 12 months back, local) with one day of slop on each side.
type yearWindow struct{ lo, hi int64 }

func (y yearWindow) contains(v int64) bool { return v >= y.lo && v <= y.hi }

func yearWindowBoundsRange(before, after time.Time) yearWindow {
	lo := time.Date(before.Year(), before.Month(), 1, 0, 0, 0, 0, time.Local).AddDate(0, -12, 0).Add(-24 * time.Hour)
	hi := time.Date(after.Year(), after.Month(), 1, 0, 0, 0, 0, time.Local).AddDate(0, -12, 0).Add(24 * time.Hour)
	return yearWindow{lo: lo.Unix(), hi: hi.Unix()}
}

func TestReadStatsAgentsAndAnalyticsQueries(t *testing.T) {
	var statsQuery StatsQuery
	var agentQuery AgentStatsQuery
	var analyticsQueries []AnalyticsQuery
	reads := &readAPIStub{
		stats: func(q StatsQuery) ([]observestats.Bucket, error) {
			statsQuery = q
			return []observestats.Bucket{{Provider: "p", Model: "m", Minute: 120, Requests: 2}}, nil
		},
		agents: func(q AgentStatsQuery) ([]observestats.AgentBucket, error) {
			agentQuery = q
			return []observestats.AgentBucket{{Agent: "a", Provider: "p", Model: "m", Minute: 120, Requests: 3}}, nil
		},
		analytics: func(q AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
			analyticsQueries = append(analyticsQueries, q)
			return []observestats.AnalyticsBucket{
				// AvgDurationMs is store-derived (duration_sum/requests); the fake
				// fills both fields the way the real projection does.
				{Provider: "p", Model: "priced", Bucket: 100, Requests: 2, Failovers: 1, RateLimited429: 2, Input: 10, Output: 5, CacheRead: 2, CacheCreation: 1, DurationSum: 4000, GenSum: 4000, AvgDurationMs: 2000},
				{Provider: "p", Model: "unknown", Bucket: 200, Requests: 1, Failovers: 3, Input: 7, Output: 3},
			}, nil
		},
		pricing: PricingSnapshot{Catalog: &catalog.PriceCatalog{ByModel: map[string]catalog.PriceEntry{"priced": {Prompt: .001, Completion: .002, CacheRead: .003, CacheWrite: .004}}}},
	}
	s := newReadServer(t, reads)
	stats := serveRead(t, s, http.MethodGet, "/api/stats?from=100&to=1970-01-01T00:03:20Z&provider=p&model=m&bucket=61s")
	var statsResponse struct {
		From    int64                 `json:"from"`
		To      int64                 `json:"to"`
		Bucket  int64                 `json:"bucket"`
		Buckets []observestats.Bucket `json:"buckets"`
	}
	decodeReadJSON(t, stats, &statsResponse)
	if stats.Code != http.StatusOK || statsQuery != (StatsQuery{From: 100, To: 200, Provider: "p", Model: "m", BucketSecs: 120}) || statsResponse.Bucket != 120 || len(statsResponse.Buckets) != 1 || statsResponse.Buckets[0].Requests != 2 {
		t.Fatalf("stats query=%#v response=%#v", statsQuery, statsResponse)
	}

	// real was a Status→Dashboard-only filter and was removed with that view;
	// the endpoint keeps its CLI contract unchanged.
	agents := serveRead(t, s, http.MethodGet, "/api/agents?from=100&to=200&agent=a&provider=p&model=m&bucket=bad")
	var agentsResponse struct {
		Bucket  int64                      `json:"bucket"`
		Buckets []observestats.AgentBucket `json:"buckets"`
	}
	decodeReadJSON(t, agents, &agentsResponse)
	if agents.Code != http.StatusOK || agentQuery != (AgentStatsQuery{From: 100, To: 200, Agent: "a", Provider: "p", Model: "m", BucketSecs: 60}) || agentsResponse.Bucket != 60 || agentsResponse.Buckets[0].Requests != 3 {
		t.Fatalf("agent query=%#v response=%#v", agentQuery, agentsResponse)
	}

	beforeAnalytics := time.Now()
	analytics := serveRead(t, s, http.MethodGet, "/api/analytics?from=100&to=200&provider=p&model=all&granularity=month")
	afterAnalytics := time.Now()
	// The unified derived-metric block (same shape on totals, compare and
	// each series) is the single authority for tokens/tok-s/cache-hit/err%.
	var analyticsResponse struct {
		Granularity string `json:"granularity"`
		By          string `json:"by"`
		Totals      struct {
			Input         uint64   `json:"input"`
			Output        uint64   `json:"output"`
			Tokens        uint64   `json:"tokens"`
			Failovers     uint64   `json:"failovers"`
			RateLimited42 uint64   `json:"rate_limited_429"`
			TokSec        *float64 `json:"tok_sec"`
			CacheHitPct   *float64 `json:"cache_hit_pct"`
			ErrPct        *float64 `json:"err_pct"`
			Cost          *float64 `json:"cost"`
		} `json:"totals"`
		Compare struct {
			From     int64    `json:"from"`
			To       int64    `json:"to"`
			Requests uint64   `json:"requests"`
			Tokens   uint64   `json:"tokens"`
			TokSec   *float64 `json:"tok_sec"`
			Cost     *float64 `json:"cost"`
		} `json:"compare"`
		Coverage struct {
			Priced   []providerModelPair `json:"priced"`
			Unpriced []providerModelPair `json:"unpriced"`
		} `json:"price_coverage"`
		Series []struct {
			Model  string `json:"model"`
			Totals struct {
				Requests uint64   `json:"requests"`
				Tokens   uint64   `json:"tokens"`
				TokSec   *float64 `json:"tok_sec"`
				ErrPct   *float64 `json:"err_pct"`
			} `json:"totals"`
			Points []struct {
				Tokens        uint64   `json:"tokens"`
				AvgDurationMs float64  `json:"avg_duration_ms"`
				TokSec        *float64 `json:"tok_sec"`
				CacheHitPct   *float64 `json:"cache_hit_pct"`
				ErrPct        *float64 `json:"err_pct"`
				Cost          *float64 `json:"cost"`
				Priced        bool     `json:"priced"`
			} `json:"points"`
		} `json:"series"`
	}
	decodeReadJSON(t, analytics, &analyticsResponse)
	// The handler issues THREE port calls: the requested window, the
	// equal-length comparison window immediately before it (one minute
	// earlier so the inclusive minute bounds never overlap), and the FIXED
	// trailing-year heatmap window at day granularity (from ≈ now-365d).
	wantQueries := []AnalyticsQuery{
		{From: 100, To: 200, Provider: "p", Model: "all", Granularity: "month", By: "model"},
		{From: -60, To: 40, Provider: "p", Model: "all", Granularity: "month", By: "model"},
	}
	var yearQuery *AnalyticsQuery
	windowed := []AnalyticsQuery{}
	for _, q := range analyticsQueries {
		if q.Granularity == "day" {
			yearQuery = &q
			continue
		}
		windowed = append(windowed, q)
	}
	if yearQuery == nil {
		t.Fatalf("no trailing-year heatmap read among queries: %#v", analyticsQueries)
	}
	// Window totals fold BOTH buckets: tokens = 17+8+1+2 = 28 (four-bucket),
	// tok/s = 8 output / 4s call time = 2, cache hit = 2/20 reads = 10%,
	// err% = 0 with requests (non-null), cost = $0.03 (priced bucket only).
	if analytics.Code != http.StatusOK || !reflect.DeepEqual(windowed, wantQueries) ||
		yearQuery.Provider != "p" || yearQuery.Model != "all" || yearQuery.By != "model" ||
		!yearWindowBoundsRange(beforeAnalytics, afterAnalytics).contains(yearQuery.From) ||
		analyticsResponse.Granularity != "month" || analyticsResponse.By != "model" ||
		analyticsResponse.Totals.Input != 17 || analyticsResponse.Totals.Output != 8 || analyticsResponse.Totals.Tokens != 28 ||
		analyticsResponse.Totals.TokSec == nil || math.Abs(*analyticsResponse.Totals.TokSec-2) > 1e-9 ||
		analyticsResponse.Totals.CacheHitPct == nil || math.Abs(*analyticsResponse.Totals.CacheHitPct-10) > 1e-9 ||
		analyticsResponse.Totals.Failovers != 4 || analyticsResponse.Totals.RateLimited42 != 2 ||
		analyticsResponse.Totals.ErrPct == nil || *analyticsResponse.Totals.ErrPct != 0 ||
		analyticsResponse.Totals.Cost == nil || math.Abs(*analyticsResponse.Totals.Cost-.03) > 1e-12 ||
		analyticsResponse.Compare.From != -60 || analyticsResponse.Compare.To != 40 || analyticsResponse.Compare.Requests != 3 || analyticsResponse.Compare.Tokens != 28 ||
		analyticsResponse.Compare.TokSec == nil || math.Abs(*analyticsResponse.Compare.TokSec-2) > 1e-9 ||
		!reflect.DeepEqual(analyticsResponse.Coverage.Priced, []providerModelPair{{Provider: "p", Model: "priced"}}) ||
		!reflect.DeepEqual(analyticsResponse.Coverage.Unpriced, []providerModelPair{{Provider: "p", Model: "unknown"}}) ||
		len(analyticsResponse.Series) != 2 || !analyticsResponse.Series[0].Points[0].Priced || analyticsResponse.Series[1].Points[0].Cost != nil {
		t.Fatalf("analytics queries=%#v response=%#v", analyticsQueries, analyticsResponse)
	}
	// Per-series unified block: the priced series folds only its own bucket
	// (requests 2, tokens 18, tok/s = 5 out / 4s = 1.25).
	if analyticsResponse.Series[0].Totals.Requests != 2 || analyticsResponse.Series[0].Totals.Tokens != 18 ||
		analyticsResponse.Series[0].Totals.TokSec == nil || math.Abs(*analyticsResponse.Series[0].Totals.TokSec-1.25) > 1e-9 {
		t.Fatalf("series totals = %#v", analyticsResponse.Series[0].Totals)
	}
	// Per-point derived fields + the full-call duration (the tok/s source)
	// must survive the transport projection: 4000ms over 2 requests → 2000ms
	// avg; tokens 18; tok/s 1.25; err% 0 (non-null with requests).
	pt := analyticsResponse.Series[0].Points[0]
	if pt.AvgDurationMs != 2000 || pt.Tokens != 18 || pt.TokSec == nil || math.Abs(*pt.TokSec-1.25) > 1e-9 || pt.ErrPct == nil || *pt.ErrPct != 0 {
		t.Fatalf("point derived fields = %#v", pt)
	}

	invalid := serveRead(t, s, http.MethodGet, "/api/analytics?granularity=year")
	var routeError struct {
		Error string `json:"error"`
	}
	decodeReadJSON(t, invalid, &routeError)
	if invalid.Code != http.StatusBadRequest || routeError.Error != "granularity must be minute, hour, day, week or month" {
		t.Fatalf("invalid analytics = (%d, %#v)", invalid.Code, routeError)
	}
	invalidBy := serveRead(t, s, http.MethodGet, "/api/analytics?by=route")
	decodeReadJSON(t, invalidBy, &routeError)
	if invalidBy.Code != http.StatusBadRequest || routeError.Error != "by must be model or agent" {
		t.Fatalf("invalid by = (%d, %#v)", invalidBy.Code, routeError)
	}

	reads.stats = func(StatsQuery) ([]observestats.Bucket, error) { return nil, errors.New("store down") }
	statsFailure := serveRead(t, s, http.MethodGet, "/api/stats?from=1&to=2")
	decodeReadJSON(t, statsFailure, &routeError)
	if statsFailure.Code != http.StatusInternalServerError || routeError.Error != "stats query: store down" {
		t.Fatalf("stats failure = (%d, %#v)", statsFailure.Code, routeError)
	}
	reads.agents = func(AgentStatsQuery) ([]observestats.AgentBucket, error) {
		return nil, errors.New("agent store down")
	}
	agentFailure := serveRead(t, s, http.MethodGet, "/api/agents?from=1&to=2")
	decodeReadJSON(t, agentFailure, &routeError)
	if agentFailure.Code != http.StatusInternalServerError || routeError.Error != "agent stats query: agent store down" {
		t.Fatalf("agent failure = (%d, %#v)", agentFailure.Code, routeError)
	}
	reads.analytics = func(AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
		return nil, errors.New("analytics store down")
	}
	analyticsFailure := serveRead(t, s, http.MethodGet, "/api/analytics?from=1&to=2")
	decodeReadJSON(t, analyticsFailure, &routeError)
	if analyticsFailure.Code != http.StatusInternalServerError || routeError.Error != "analytics query: analytics store down" {
		t.Fatalf("analytics failure = (%d, %#v)", analyticsFailure.Code, routeError)
	}
}

// TestReadAnalyticsPriceCoverageByProviderModel pins the (provider, model)
// granularity of price_coverage: pricing resolves through a provider-scoped
// alias fallback, so one upstream model can be priced under one provider and
// unpriced under another — a model-only key would list it in both buckets.
func TestReadAnalyticsPriceCoverageByProviderModel(t *testing.T) {
	reads := &readAPIStub{
		analytics: func(AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
			return []observestats.AnalyticsBucket{
				{Provider: "p", Model: "k3", Bucket: 100, Requests: 1, Input: 10, Output: 5},
				{Provider: "q", Model: "k3", Bucket: 100, Requests: 1, Input: 10, Output: 5},
			}, nil
		},
		pricing: PricingSnapshot{
			Catalog: &catalog.PriceCatalog{ByModel: map[string]catalog.PriceEntry{"kimi-k3": {Prompt: .001, Completion: .002}}},
			Aliases: map[string]string{catalog.PriceAliasKey("p", "k3"): "kimi-k3"},
		},
	}
	s := newReadServer(t, reads)
	resp := serveRead(t, s, http.MethodGet, "/api/analytics?from=100&to=200")
	var out struct {
		Coverage struct {
			Priced   []providerModelPair `json:"priced"`
			Unpriced []providerModelPair `json:"unpriced"`
		} `json:"price_coverage"`
	}
	decodeReadJSON(t, resp, &out)
	if resp.Code != http.StatusOK ||
		!reflect.DeepEqual(out.Coverage.Priced, []providerModelPair{{Provider: "p", Model: "k3"}}) ||
		!reflect.DeepEqual(out.Coverage.Unpriced, []providerModelPair{{Provider: "q", Model: "k3"}}) {
		t.Fatalf("price coverage = (%d, %#v)", resp.Code, out.Coverage)
	}
}

func TestReadHelperBranches(t *testing.T) {
	if _, err := New(Options{}); err == nil || err.Error() != "web AdminService is nil" {
		t.Fatalf("nil service error = %v", err)
	}
	for _, test := range []struct {
		in   string
		want int64
	}{
		{"", 60}, {"0", 60}, {"-1", 60}, {"60", 60}, {"61", 120}, {"90s", 120}, {"2m", 120}, {"bad", 60},
	} {
		if got := observestats.NormalizeBucket(test.in); got != test.want {
			t.Errorf("normalizeBucket(%q) = %d, want %d", test.in, got, test.want)
		}
	}
	if got := sortedProviderModels(nil); len(got) != 0 || got == nil {
		t.Fatalf("sortedProviderModels(nil) = %#v, want non-nil empty", got)
	}
	if got := sortedProviderModels(map[providerModelPair]bool{
		{Provider: "q", Model: "m"}: true, {Provider: "p", Model: "z"}: true, {Provider: "p", Model: "a"}: true,
	}); fmt.Sprintf("%v", got) != "[{p a} {p z} {q m}]" {
		t.Fatalf("sorted provider/model pairs = %v", got)
	}

	file := filepath.Join(t.TempDir(), "tail.log")
	if err := os.WriteFile(file, []byte("a\nb\nc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := tailFile(file, 20); err != nil || strings.Join(got, ",") != "a,b,c" {
		t.Fatalf("full tail = %#v, %v", got, err)
	}
	if got, err := tailFile(file, 1); err != nil || strings.Join(got, ",") != "c" {
		t.Fatalf("limited tail = %#v, %v", got, err)
	}
	if _, err := tailFile(filepath.Join(t.TempDir(), "none"), 1); err == nil {
		t.Fatal("missing tail file unexpectedly succeeded")
	}
	for name, contents := range map[string][]byte{"empty file": nil, "newline only": []byte("\n")} {
		empty := filepath.Join(t.TempDir(), name+".log")
		if err := os.WriteFile(empty, contents, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := tailFile(empty, 20)
		if err != nil {
			t.Fatalf("tailFile(%s): %v", name, err)
		}
		if len(got) != 0 {
			t.Fatalf("tailFile(%s) = %#v, want empty line list", name, got)
		}
	}

	recorder := httptest.NewRecorder()
	writePortErr(recorder, http.StatusInternalServerError, errors.New("plain"))
	if recorder.Code != http.StatusInternalServerError || recorder.Body.String() != `{"error":"plain"}` {
		t.Fatalf("unclassified port error = (%d, %q)", recorder.Code, recorder.Body.String())
	}
	zeroStatus := httptest.NewRecorder()
	writePortErr(zeroStatus, http.StatusTeapot, &HTTPError{Message: "zero"})
	if zeroStatus.Code != http.StatusTeapot || zeroStatus.Body.String() != `{"error":"zero"}` {
		t.Fatalf("zero-status port error = (%d, %q)", zeroStatus.Code, zeroStatus.Body.String())
	}

	unavailable := httptest.NewRecorder()
	writeJSONErr(unavailable, http.StatusServiceUnavailable, "catalog is unavailable")
	if unavailable.Code != http.StatusServiceUnavailable || unavailable.Body.String() != `{"error":"catalog is unavailable"}` {
		t.Fatalf("unavailable response = (%d, %q)", unavailable.Code, unavailable.Body.String())
	}
	// An unmarshalable value (NaN) must degrade to a well-formed 500, NOT a
	// panic: net/http would recover it per-connection, leaving the client an
	// empty/truncated body instead of an explicit error.
	bad := httptest.NewRecorder()
	writeJSON(bad, http.StatusOK, math.NaN())
	if bad.Code != http.StatusInternalServerError || bad.Body.String() == "" {
		t.Fatalf("unmarshalable value = (%d, %q), want 500 with an error body", bad.Code, bad.Body.String())
	}
}

func TestReadLogsUnavailableAndFailure(t *testing.T) {
	reads := &readAPIStub{}
	s := newReadServer(t, reads)
	noLog := serveRead(t, s, http.MethodGet, "/api/logs")
	var routeError struct {
		Error string `json:"error"`
	}
	decodeReadJSON(t, noLog, &routeError)
	if noLog.Code != http.StatusNotFound || routeError.Error != "no log_file configured" {
		t.Fatalf("no log = (%d, %#v)", noLog.Code, routeError)
	}
	reads.logFile = filepath.Join(t.TempDir(), "missing.log")
	missing := serveRead(t, s, http.MethodGet, "/api/logs?tail=-2")
	decodeReadJSON(t, missing, &routeError)
	if missing.Code != http.StatusInternalServerError || !strings.Contains(routeError.Error, "missing.log") {
		t.Fatalf("missing log = (%d, %#v)", missing.Code, routeError)
	}
}

func TestReadServerStartStops(t *testing.T) {
	s := newReadServer(t, &readAPIStub{})
	if !s.Start() {
		t.Fatal("first Start was rejected")
	}
	s.Close()
	if s.Start() {
		t.Fatal("Start admitted a task after Close")
	}
}

var _ commandAPI = &commandFake{}

// --- GET /metrics (Prometheus text exposition, S7) ---

// newMetricsTestServer builds a Server with stubbed reads carrying two
// provider counters (one with traffic, one idle).
func newMetricsTestServer(t *testing.T) *Server {
	t.Helper()
	reads := &readAPIStub{dashboard: Dashboard{
		Counters: map[string]Metrics{
			"zhipu":    {Requests: 5, Failures: 1, LatencySum: 1000, TTFTSum: 400, FirstByteCount: 5},
			"deepseek": {},            // idle: must not emit series
			"batch":    {Requests: 9}, // buffered answers only: requests, no first byte
		},
	}}
	s, err := New(Options{reads: reads, commands: &commandFake{}, Version: "t"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestMetricsEndpointPrometheusExposition(t *testing.T) {
	s := newMetricsTestServer(t)
	rec := httptest.NewRecorder()
	serveWebRequest(s, rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("/metrics status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("content-type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("content-type = %q, want text/plain exposition", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`# TYPE model_proxy_requests_total counter`,
		`model_proxy_requests_total{provider="zhipu"} 5`,
		`model_proxy_failures_total{provider="zhipu"} 1`,
		`model_proxy_latency_milliseconds_sum{provider="zhipu"} 1000`,
		`model_proxy_ttft_milliseconds_sum{provider="zhipu"} 400`,
		`model_proxy_first_byte_samples_total{provider="zhipu"} 5`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("exposition missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `provider="deepseek"`) {
		t.Errorf("idle provider must not emit series:\n%s", body)
	}
	// A provider with requests but no streamed answer has no first-byte
	// evidence: none of the latency/ttft/sample series may appear for it
	// (its request counter still does).
	for _, series := range []string{"model_proxy_latency_milliseconds_sum", "model_proxy_ttft_milliseconds_sum", "model_proxy_first_byte_samples_total"} {
		if strings.Contains(body, series+`{provider="batch"}`) {
			t.Errorf("buffered-only provider emitted %s:\n%s", series, body)
		}
	}
	if !strings.Contains(body, `model_proxy_requests_total{provider="batch"} 9`) {
		t.Errorf("buffered-only provider must still count its requests:\n%s", body)
	}
}

// --- S2 admin-surface auth on the web transport ---

func newAuthedServer(t *testing.T, enabled bool) (*Server, *webauth.Source) {
	t.Helper()
	src := webauth.NewSource()
	if enabled {
		// Enabled-but-empty token file: accepts nothing until a token is added.
		path := filepath.Join(t.TempDir(), "admin.tok")
		if err := os.WriteFile(path, []byte("# admin tokens\nadm-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		src = webauth.NewSource(path)
	}
	reads := &readAPIStub{dashboard: Dashboard{Counters: map[string]Metrics{}}}
	s, err := New(Options{reads: reads, commands: &commandFake{}, Version: "t",
		AdminAuth: func() *webauth.Source { return src }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, src
}

func TestAdminAuthGatesDataButServesUIBootstrap(t *testing.T) {
	s, _ := newAuthedServer(t, true)
	// Embedded UI assets contain no runtime data and must load so a browser can
	// establish its HttpOnly API session. Data and metrics stay fail-closed.
	ui := httptest.NewRecorder()
	serveWebRequest(s, ui, httptest.NewRequest(http.MethodGet, "/ui/", nil))
	if ui.Code != http.StatusOK {
		t.Fatalf("GET /ui/ without token = %d, want bootstrap 200", ui.Code)
	}
	for _, path := range []string{"/api/status", "/metrics"} {
		rec := httptest.NewRecorder()
		serveWebRequest(s, rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without token = %d, want 401", path, rec.Code)
		}
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer adm-secret")
		serveWebRequest(s, rec, req)
		// Exact 200: `!= 401` would also pass a 500 from a broken handler.
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s with valid token = %d, want 200 (body=%s)", path, rec.Code, rec.Body.String())
		}
	}
	// Wrong token rejected.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/status", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token = %d, want 401", rec.Code)
	}
	// x-api-key is accepted symmetrically with Bearer.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/status", nil)
	req.Header.Set("x-api-key", "adm-secret")
	serveWebRequest(s, rec, req)
	// Exact 200: `!= 401` would also pass a 500 from a broken handler.
	if rec.Code != http.StatusOK {
		t.Errorf("GET /api/status with x-api-key = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestAdminBrowserSessionAuthenticatesAPIAndCanBeCleared(t *testing.T) {
	s, _ := newAuthedServer(t, true)

	// Session creation is itself same-origin guarded and requires an explicit
	// bearer token; no ambient cookie can bootstrap a new credential.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
	req.Host = "192.0.2.10:8123"
	req.Header.Set("Origin", "http://192.0.2.10:8123")
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("session without bearer = %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
	req.Host = "192.0.2.10:8123"
	req.Header.Set("Origin", "http://192.0.2.10:8123")
	req.Header.Set("x-api-key", "adm-secret")
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("session with x-api-key = %d, want explicit bearer rejection", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
	req.Host = "192.0.2.10:8123"
	req.Header.Set("Origin", "http://192.0.2.10:8123")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Authorization", "Bearer adm-secret")
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("session create = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("session cookies = %d, want 1", len(cookies))
	}
	session := cookies[0]
	if session.Name != adminSessionCookie || session.Value == "adm-secret" {
		t.Fatalf("session cookie name/value shape = %q/%q", session.Name, session.Value)
	}
	if !session.HttpOnly || session.Path != adminSessionCookiePath || session.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie attributes = %+v", session)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("session Cache-Control = %q, want no-store", got)
	}

	// The browser cookie authorizes ordinary fetch and EventSource requests
	// under /api without exposing the token to JavaScript.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Host = "192.0.2.10:8123"
	req.Header.Set("Origin", "http://192.0.2.10:8123")
	req.AddCookie(session)
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cookie-authenticated status = %d, want 200", rec.Code)
	}

	// The same cookie is deliberately not an authentication mechanism outside
	// /api, even when a non-browser client manually violates Cookie.Path.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.AddCookie(session)
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("session cookie on /metrics = %d, want explicit bearer 401", rec.Code)
	}

	// Explicit credentials take precedence over ambient cookies, so a bad
	// header cannot be hidden by a good session.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	req.AddCookie(session)
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad header plus good cookie = %d, want 401", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/auth/session", nil)
	req.Host = "192.0.2.10:8123"
	req.Header.Set("Origin", "http://192.0.2.10:8123")
	req.AddCookie(session)
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("session clear = %d, want 204", rec.Code)
	}
	cleared := rec.Result().Cookies()
	if len(cleared) != 1 || cleared[0].MaxAge >= 0 || cleared[0].Path != adminSessionCookiePath {
		t.Fatalf("cleared cookie = %+v", cleared)
	}
}

func TestAdminAuthAllowsSameOriginLANIPButRejectsDNSRebindingHost(t *testing.T) {
	s, _ := newAuthedServer(t, true)
	for _, path := range []string{"/ui/", "/api/status"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "192.0.2.10:8123"
		req.Header.Set("Origin", "http://192.0.2.10:8123")
		if path != "/ui/" {
			req.Header.Set("Authorization", "Bearer adm-secret")
		}
		serveWebRequest(s, rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("LAN GET %s = %d, want 200 (body=%s)", path, rec.Code, rec.Body.String())
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Host = "attacker.rebound:8123"
	req.Header.Set("Origin", "http://attacker.rebound:8123")
	req.Header.Set("Authorization", "Bearer adm-secret")
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("authenticated rebinding host = %d, want 403", rec.Code)
	}
}

func TestAdminAuthAllowsConfiguredListenHostnameOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin.tok")
	if err := os.WriteFile(path, []byte("adm-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := webauth.NewSource(path)
	s, err := New(Options{
		reads:         &readAPIStub{dashboard: Dashboard{Counters: map[string]Metrics{}}},
		commands:      &commandFake{},
		AdminAuth:     func() *webauth.Source { return src },
		BrowserListen: "proxy.team.test:8123",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	for _, tc := range []struct {
		host string
		want int
	}{
		{host: "proxy.team.test:8123", want: http.StatusOK},
		{host: "attacker.rebound:8123", want: http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.Host = tc.host
		req.Header.Set("Origin", "http://"+tc.host)
		req.Header.Set("Authorization", "Bearer adm-secret")
		rec := httptest.NewRecorder()
		serveWebRequest(s, rec, req)
		if rec.Code != tc.want {
			t.Errorf("Host %s = %d, want %d", tc.host, rec.Code, tc.want)
		}
	}
}

func TestAdminAuthSourceCapturedOncePerRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin.tok")
	if err := os.WriteFile(path, []byte("adm-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := webauth.NewSource(path)
	calls := 0
	s, err := New(Options{
		reads:    &readAPIStub{dashboard: Dashboard{Counters: map[string]Metrics{}}},
		commands: &commandFake{},
		AdminAuth: func() *webauth.Source {
			calls++
			return src
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("Authorization", "Bearer adm-secret")
	req.Header.Set("Origin", "http://192.0.2.10:8123")
	req.Host = "192.0.2.10:8123"
	rec := httptest.NewRecorder()
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if calls != 1 {
		t.Fatalf("AdminAuth closure calls = %d, want one request snapshot", calls)
	}
}

func TestAdminAuthDisabledKeepsLoopbackTrust(t *testing.T) {
	s, _ := newAuthedServer(t, false)
	rec := httptest.NewRecorder()
	serveWebRequest(s, rec, httptest.NewRequest("GET", "/api/status", nil))
	if rec.Code != 200 {
		t.Fatalf("auth off: /api/status = %d, want 200 (loopback-trust default)", rec.Code)
	}
}

func (r *readAPIStub) Presets() []configdomain.Preset { return r.presets }
func (r *readAPIStub) MCPSurface() MCPSurface         { return r.mcpSurface }
func (r *readAPIStub) MCPAnalytics(q MCPAnalyticsQuery) (MCPAnalyticsResult, error) {
	if r.mcpAnalytics == nil {
		return MCPAnalyticsResult{}, nil
	}
	return r.mcpAnalytics(q)
}

func (r *readAPIStub) ModelsDocument() ModelsDocument {
	if r.models.Providers == nil {
		return ModelsDocument{Providers: map[string]ProviderModelCaps{}}
	}
	return r.models
}

func (r *readAPIStub) TakeoverSurface() (TakeoverSurface, error) {
	if r.takeover != nil {
		return r.takeover()
	}
	return TakeoverSurface{Clients: []TakeoverClient{}}, nil
}

func (r *readAPIStub) PreviewTakeover(req TakeoverRunRequest, managedOnly bool) (TakeoverPreview, error) {
	if r.takeoverPreview != nil {
		return r.takeoverPreview(req, managedOnly)
	}
	return TakeoverPreview{Writes: []TakeoverPreviewWrite{}}, nil
}

// TestReadAnalyticsYearHeatmapAndAgentFacet pins the /api/analytics
// response's fixed trailing-year heatmap + agent-facet projections: the
// heatmap rides the same Analytics port at day granularity (same filters,
// including agent), cells fold through the unified Totals block with
// per-model pricing, and a heatmap read failure fails the whole request.
func TestReadAnalyticsYearHeatmapAndAgentFacet(t *testing.T) {
	const day = int64(1700000000)
	var yearQuery AnalyticsQuery
	reads := &readAPIStub{
		analytics: func(q AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
			if q.Granularity == "day" {
				yearQuery = q
				return []observestats.AnalyticsBucket{
					{Provider: "p", Model: "priced", Bucket: day, Requests: 2, Input: 10, Output: 5, DurationSum: 4000, GenSum: 4000},
					{Provider: "p", Model: "unknown", Bucket: day, Requests: 1, Input: 7},
				}, nil
			}
			return []observestats.AnalyticsBucket{}, nil
		},
		analyticsAgents: func(AnalyticsQuery) []string { return []string{"codex", "pi"} },
		pricing:         PricingSnapshot{Catalog: &catalog.PriceCatalog{ByModel: map[string]catalog.PriceEntry{"priced": {Prompt: .001, Completion: .002}}}},
	}
	s := newReadServer(t, reads)
	before := time.Now()
	resp := serveRead(t, s, http.MethodGet, "/api/analytics?from=100&to=260&agent=codex")
	// The cell JSON is flat (YearCell embeds Totals), so the decode struct
	// embeds its totals block the same way.
	type yearTotals struct {
		Requests uint64   `json:"requests"`
		Tokens   uint64   `json:"tokens"`
		TokSec   *float64 `json:"tok_sec"`
		Cost     *float64 `json:"cost"`
	}
	type yearCell struct {
		Day int64 `json:"day"`
		yearTotals
	}
	var out struct {
		Heatmap struct {
			From  int64      `json:"from"`
			To    int64      `json:"to"`
			Cells []yearCell `json:"cells"`
		} `json:"heatmap"`
		Agents []string `json:"agents"`
	}
	decodeReadJSON(t, resp, &out)
	if resp.Code != http.StatusOK {
		t.Fatalf("code = %d", resp.Code)
	}
	if len(out.Agents) != 2 || out.Agents[0] != "codex" || out.Agents[1] != "pi" {
		t.Fatalf("agents = %v", out.Agents)
	}
	// The heatmap window is the FIXED trailing year (server-local midnight
	// 364 days back through now), independent of the toolbar's from/to.
	after := time.Now()
	if !yearWindowBoundsRange(before, after).contains(out.Heatmap.From) {
		t.Fatalf("heatmap from = %d, want the 1st of the month 12 months back", out.Heatmap.From)
	}
	if out.Heatmap.To < before.Unix() || out.Heatmap.To > after.Unix() {
		t.Fatalf("heatmap to = %d, want ~now", out.Heatmap.To)
	}
	if yearQuery.Agent != "codex" || yearQuery.By != "model" || yearQuery.Granularity != "day" {
		t.Fatalf("year query = %#v, want agent forwarded at day/model", yearQuery)
	}
	if len(out.Heatmap.Cells) != 1 {
		t.Fatalf("cells = %+v, want the two models folded into one day", out.Heatmap.Cells)
	}
	c := out.Heatmap.Cells[0]
	if c.Day != day || c.Requests != 3 || c.Tokens != 22 ||
		c.TokSec == nil || math.Abs(*c.TokSec-1.25) > 1e-9 ||
		c.Cost == nil || math.Abs(*c.Cost-(10*.001+5*.002)) > 1e-12 {
		t.Fatalf("cell = %+v", c)
	}

	reads.analytics = func(q AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
		if q.Granularity == "day" {
			return nil, errors.New("heatmap down")
		}
		return []observestats.AnalyticsBucket{}, nil
	}
	// week granularity keeps the series/compare reads off the failing
	// day-granularity branch (day is also the default granularity).
	failed := serveRead(t, s, http.MethodGet, "/api/analytics?from=1&to=2&granularity=week")
	var routeError struct {
		Error string `json:"error"`
	}
	decodeReadJSON(t, failed, &routeError)
	if failed.Code != http.StatusInternalServerError || routeError.Error != "analytics heatmap: heatmap down" {
		t.Fatalf("heatmap failure = (%d, %#v)", failed.Code, routeError)
	}
}

// TestReadAnalyticsAllTimeClampsToEarliestBucket pins the from=0 all-time
// sentinel: the window (and the echoed from — the client's grid anchor and
// granularity-gating span) starts at the oldest persisted bucket, never at
// the epoch. An empty/disabled store keeps 0 and simply yields no series.
func TestReadAnalyticsAllTimeClampsToEarliestBucket(t *testing.T) {
	const earliest = int64(1788874500)
	var windows []int64
	reads := &readAPIStub{
		statsSince: earliest,
		analytics: func(q AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
			windows = append(windows, q.From)
			return []observestats.AnalyticsBucket{}, nil
		},
	}
	s := newReadServer(t, reads)
	resp := serveRead(t, s, http.MethodGet, "/api/analytics?from=0&granularity=week")
	var out struct {
		From int64 `json:"from"`
	}
	decodeReadJSON(t, resp, &out)
	if resp.Code != http.StatusOK || out.From != earliest {
		t.Fatalf("all-time echo = (%d, from %d), want from=%d", resp.Code, out.From, earliest)
	}
	if len(windows) == 0 || windows[0] != earliest {
		t.Fatalf("series query windows = %v, want clamped from=%d", windows, earliest)
	}

	// Empty store: no anchor, the sentinel passes through unchanged.
	reads.statsSince = 0
	windows = nil
	resp = serveRead(t, s, http.MethodGet, "/api/analytics?from=0&granularity=week")
	decodeReadJSON(t, resp, &out)
	if resp.Code != http.StatusOK || out.From != 0 || len(windows) == 0 || windows[0] != 0 {
		t.Fatalf("empty-store all-time = (%d, from %d, queries %v)", resp.Code, out.From, windows)
	}
}

// TestHandleMCPSurface serves the configured servers/routes projection with
// live gauges; TestHandleMCPTest covers the probe command path.
func TestHandleMCPSurface(t *testing.T) {
	s := newReadServer(t, &readAPIStub{mcpSurface: MCPSurface{
		Servers: []MCPServerInfo{
			{Name: "zhipu-search", Enabled: true, Transport: "streamable", Auth: "provider", Provider: "zhipu", URL: "https://open.bigmodel.cn/api/mcp/web_search_prime/mcp", Accounts: 2, Sessions: 3},
			{Name: "exa", Enabled: true, Transport: "streamable", Auth: "none", URL: "https://mcp.exa.ai/mcp"},
		},
		Routes: []MCPRouteInfo{
			{Name: "web-search", Enabled: true, Sessions: 1, Targets: []MCPRouteTargetInfo{{Server: "zhipu-search", Tools: 1}, {Server: "exa", Tools: 1}}},
		},
	}})
	req := httptest.NewRequest(http.MethodGet, "/api/mcp", nil)
	rec := httptest.NewRecorder()
	s.serveAPI(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var out MCPSurface
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Servers) != 2 || out.Servers[0].Name != "zhipu-search" || out.Servers[0].Sessions != 3 || out.Servers[0].Accounts != 2 {
		t.Fatalf("servers = %+v", out.Servers)
	}
	if len(out.Routes) != 1 || len(out.Routes[0].Targets) != 2 || out.Routes[0].Sessions != 1 {
		t.Fatalf("routes = %+v", out.Routes)
	}
}

func TestHandleMCPTest(t *testing.T) {
	var gotName string
	s := newReadServerWithCommands(t, &readAPIStub{}, &commandFake{
		probeMCP: func(_ context.Context, name string) (MCPProbeResult, error) {
			gotName = name
			return MCPProbeResult{OK: true, ServerName: "fake-mcp", Protocol: "2025-03-26", Tools: []string{"search", "read"},
				ToolDetails: []MCPToolDetail{{Name: "search", Description: "Search the web"}, {Name: "read"}}, LatencyMs: 42}, nil
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/mcp/test", strings.NewReader(`{"name":"zhipu-search"}`))
	rec := httptest.NewRecorder()
	s.serveAPI(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	if gotName != "zhipu-search" {
		t.Fatalf("probe name = %q", gotName)
	}
	var out MCPProbeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || len(out.Tools) != 2 || out.LatencyMs != 42 {
		t.Fatalf("probe result = %+v", out)
	}
	// tool_details is the detail-view projection: same order as tools, name +
	// description pairs, empty descriptions preserved as entries.
	if len(out.ToolDetails) != 2 || out.ToolDetails[0].Name != "search" || out.ToolDetails[0].Description != "Search the web" || out.ToolDetails[1].Description != "" {
		t.Fatalf("tool details = %+v", out.ToolDetails)
	}
	// Missing name → 400.
	req = httptest.NewRequest(http.MethodPost, "/api/mcp/test", strings.NewReader(`{}`))
	rec = httptest.NewRecorder()
	s.serveAPI(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty name = %d, want 400", rec.Code)
	}
	// Error from ProbeMCP maps through writePortErr with the same shape.
	s = newReadServerWithCommands(t, &readAPIStub{}, &commandFake{
		probeMCP: func(_ context.Context, name string) (MCPProbeResult, error) {
			return MCPProbeResult{}, NewHTTPError(http.StatusNotFound, "no such server: "+name)
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/api/mcp/test", strings.NewReader(`{"name":"missing"}`))
	rec = httptest.NewRecorder()
	s.serveAPI(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("error status = %d, want 404", rec.Code)
	}
	var errOut map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &errOut); err != nil {
		t.Fatal(err)
	}
	if errOut["error"] != "no such server: missing" {
		t.Fatalf("error body = %q", rec.Body.String())
	}
}

// TestHandleMCPAnalytics pins GET /api/mcp/analytics: default window/granularity,
// from=0 clamping to the persisted-stats anchor, DTO shape with the per-tool
// dimension, name/tool passthrough, invalid granularity 400s, and store
// errors surfaced as fail-closed 500s.
func TestHandleMCPAnalytics(t *testing.T) {
	var gotQuery MCPAnalyticsQuery
	fixed := time.Date(2026, 9, 20, 0, 0, 0, 0, time.Local).Unix()
	reads := &readAPIStub{
		statsSince: 1700000000,
		mcpAnalytics: func(q MCPAnalyticsQuery) (MCPAnalyticsResult, error) {
			gotQuery = q
			return MCPAnalyticsResult{
				Granularity: q.Granularity,
				From:        q.From,
				To:          q.To,
				Series: []MCPAnalyticsSeries{
					{
						Name: "web-search",
						Points: []MCPAnalyticsPoint{
							{Ts: fixed, Calls: 5, Errors: 1, AvgLatencyMs: 640},
						},
						Totals: MCPAnalyticsTotals{Calls: 9, Errors: 2, AvgLatencyMs: 700, LastCallAt: fixed},
					},
				},
				ToolSeries: []MCPToolAnalyticsSeries{
					{
						Name: "web-search",
						Tool: "search",
						Points: []MCPAnalyticsPoint{
							{Ts: fixed, Calls: 4, Errors: 0, AvgLatencyMs: 500},
						},
						Totals: MCPAnalyticsTotals{Calls: 4, Errors: 0, AvgLatencyMs: 500, LastCallAt: fixed},
					},
				},
			}, nil
		},
	}
	s := newReadServer(t, reads)

	rec := serveRead(t, s, http.MethodGet, "/api/mcp/analytics?from=100&to=200&granularity=day&name=web-search&tool=search")
	var out MCPAnalyticsResult
	decodeReadJSON(t, rec, &out)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if gotQuery != (MCPAnalyticsQuery{From: 100, To: 200, Granularity: "day", Name: "web-search", Tool: "search"}) {
		t.Fatalf("query = %+v, want from=100 to=200 granularity=day name=web-search tool=search", gotQuery)
	}
	if out.Granularity != "day" || out.From != 100 || out.To != 200 {
		t.Fatalf("envelope = %+v", out)
	}
	if len(out.Series) != 1 || out.Series[0].Name != "web-search" {
		t.Fatalf("series = %+v", out.Series)
	}
	if len(out.Series[0].Points) != 1 || out.Series[0].Points[0].Ts != fixed || out.Series[0].Points[0].Calls != 5 || out.Series[0].Points[0].AvgLatencyMs != 640 {
		t.Fatalf("points = %+v", out.Series[0].Points)
	}
	if out.Series[0].Totals.Calls != 9 || out.Series[0].Totals.Errors != 2 || out.Series[0].Totals.AvgLatencyMs != 700 || out.Series[0].Totals.LastCallAt != fixed {
		t.Fatalf("totals = %+v", out.Series[0].Totals)
	}
	if len(out.ToolSeries) != 1 || out.ToolSeries[0].Name != "web-search" || out.ToolSeries[0].Tool != "search" {
		t.Fatalf("tool_series = %+v", out.ToolSeries)
	}
	if out.ToolSeries[0].Totals.Calls != 4 || out.ToolSeries[0].Points[0].AvgLatencyMs != 500 {
		t.Fatalf("tool totals = %+v", out.ToolSeries[0].Totals)
	}

	// from=0 clamps to the persisted-stats anchor.
	anchor := serveRead(t, s, http.MethodGet, "/api/mcp/analytics?from=0&to=200&granularity=day")
	decodeReadJSON(t, anchor, &out)
	if anchor.Code != http.StatusOK {
		t.Fatalf("anchor status = %d, want 200; body=%s", anchor.Code, anchor.Body.String())
	}
	if gotQuery.From != 1700000000 {
		t.Fatalf("from=0 clamped to %d, want 1700000000", gotQuery.From)
	}

	// Defaults: granularity=day, window=[now-30d, now].
	before := time.Now()
	defaultRec := serveRead(t, s, http.MethodGet, "/api/mcp/analytics")
	after := time.Now()
	decodeReadJSON(t, defaultRec, &out)
	if defaultRec.Code != http.StatusOK {
		t.Fatalf("default status = %d, want 200; body=%s", defaultRec.Code, defaultRec.Body.String())
	}
	if gotQuery.Granularity != "day" {
		t.Fatalf("default granularity = %q, want day", gotQuery.Granularity)
	}
	wantFromMin := before.Add(-30*24*time.Hour).Unix() - 1
	wantFromMax := after.Add(-30*24*time.Hour).Unix() + 1
	if gotQuery.From < wantFromMin || gotQuery.From > wantFromMax || gotQuery.To < before.Unix()-1 || gotQuery.To > after.Unix()+1 {
		t.Fatalf("default window = %d..%d, want within [%d..%d]..[%d..%d]", gotQuery.From, gotQuery.To, wantFromMin, wantFromMax, before.Unix()-1, after.Unix()+1)
	}

	var errOut struct {
		Error string `json:"error"`
	}
	invalidGran := serveRead(t, s, http.MethodGet, "/api/mcp/analytics?granularity=year")
	decodeReadJSON(t, invalidGran, &errOut)
	if invalidGran.Code != http.StatusBadRequest || errOut.Error != "granularity must be minute, hour, day, week or month" {
		t.Fatalf("invalid granularity = (%d, %q)", invalidGran.Code, errOut.Error)
	}

	// Fail-closed from/to (same contract as /api/tokens): garbage values and
	// an inverted range are 400s, never a silent fallback to the default
	// window.
	badFrom := serveRead(t, s, http.MethodGet, "/api/mcp/analytics?from=abc")
	decodeReadJSON(t, badFrom, &errOut)
	if badFrom.Code != http.StatusBadRequest || errOut.Error != "from must be unix seconds or RFC3339" {
		t.Fatalf("garbage from = (%d, %q)", badFrom.Code, errOut.Error)
	}
	badTo := serveRead(t, s, http.MethodGet, "/api/mcp/analytics?to=xyz")
	decodeReadJSON(t, badTo, &errOut)
	if badTo.Code != http.StatusBadRequest || errOut.Error != "to must be unix seconds or RFC3339" {
		t.Fatalf("garbage to = (%d, %q)", badTo.Code, errOut.Error)
	}
	inverted := serveRead(t, s, http.MethodGet, "/api/mcp/analytics?from=200&to=100")
	decodeReadJSON(t, inverted, &errOut)
	if inverted.Code != http.StatusBadRequest || errOut.Error != "from must be <= to" {
		t.Fatalf("inverted range = (%d, %q)", inverted.Code, errOut.Error)
	}

	reads.mcpAnalytics = func(MCPAnalyticsQuery) (MCPAnalyticsResult, error) {
		return MCPAnalyticsResult{}, errors.New("store down")
	}
	failed := serveRead(t, s, http.MethodGet, "/api/mcp/analytics?from=1&to=2")
	decodeReadJSON(t, failed, &errOut)
	if failed.Code != http.StatusInternalServerError || errOut.Error != "mcp analytics query: store down" {
		t.Fatalf("store error = (%d, %q)", failed.Code, errOut.Error)
	}
}

// TestReadStatusQuotaExhaustionEta: /api/status serializes quota snapshots
// verbatim (PascalCase), so the tracker-computed QuotaSnapshot.ExhaustionEta
// must reach the Web UI as "ExhaustionEta" — the quota card's burn-rate
// prediction ("exhausts in ~40m at current rate") reads exactly this field.
func TestReadStatusQuotaExhaustionEta(t *testing.T) {
	eta := time.Date(2026, 8, 16, 12, 40, 0, 0, time.UTC)
	reads := &readAPIStub{dashboard: Dashboard{
		Quota: map[string]any{"p": &provider.QuotaSnapshot{
			Billing: provider.BillingPlan, RemainingPct: 0.2,
			Windows: []provider.QuotaWindow{{
				Label: "Weekly tokens", Kind: "tokens", Used: 800, Total: 1000,
				RemainingPct: 0.2, Ultimate: true,
			}},
			ExhaustionEta: eta,
		}},
	}}
	s := newReadServer(t, reads)
	resp := serveRead(t, s, http.MethodGet, "/api/status")
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Code)
	}
	if !strings.Contains(resp.Body.String(), `"ExhaustionEta":"2026-08-16T12:40:00Z"`) {
		t.Errorf("quota snapshot lost ExhaustionEta in /api/status:\n%s", resp.Body.String())
	}
}

// sessionsReadAPI overrides just the request-log query port; everything else
// stays the zero stub.
type sessionsReadAPI struct {
	readAPIStub
	dir string
}

func (a sessionsReadAPI) RequestLogQueries() RequestLogQueries {
	return dirRequestLogQueries{a.dir}
}
func (a sessionsReadAPI) Pricing() PricingSnapshot {
	return PricingSnapshot{
		Overrides: map[string]catalog.PriceOverride{
			// $2/M input, $6/M output — easy mental math.
			"glm-4.7": {Input: 2, Output: 6},
		},
		Catalog: &catalog.PriceCatalog{},
	}
}

// TestHandleSessions serves per-session aggregates off a real (temp) request
// log and prices them through the same Resolve/ComputeCost path as analytics.
func TestHandleSessions(t *testing.T) {
	dir := t.TempDir()
	record := map[string]any{
		"ts":         time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		"request_id": "1", "session_id": "s1", "exposed": "glm",
		"called_model": "glm", "upstream_model": "glm-4.7", "provider": "zhipu",
		"status": 200, "latency_ms": 10,
		"usage":         map[string]any{"input": 1000000, "output": 500000},
		"response_body": `{"usage":{"input_tokens":1000000,"output_tokens":500000}}`,
	}
	line, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "requests-20260824-100000.log"), append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	server, err := New(Options{reads: &sessionsReadAPI{dir: dir}, commands: &commandFake{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	serveWebRequest(server, rec, httptest.NewRequest(http.MethodGet, "/api/sessions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var payload struct {
		Enabled  bool `json:"enabled"`
		Sessions []struct {
			SessionID string  `json:"session_id"`
			Requests  int     `json:"requests"`
			CostUSD   float64 `json:"cost_usd"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Enabled || len(payload.Sessions) != 1 {
		t.Fatalf("payload = %+v", payload)
	}
	s := payload.Sessions[0]
	if s.SessionID != "s1" || s.Requests != 1 {
		t.Fatalf("session = %+v", s)
	}
	// 1M input × $2/M + 0.5M output × $6/M = $5.
	if s.CostUSD != 5 {
		t.Fatalf("cost = %v, want 5", s.CostUSD)
	}

	// Disabled request log → enabled:false, not an error.
	rec2 := httptest.NewRecorder()
	server2, err := New(Options{Service: NewAdminService(Ports{})})
	if err != nil {
		t.Fatal(err)
	}
	serveWebRequest(server2, rec2, httptest.NewRequest(http.MethodGet, "/api/sessions", nil))
	if rec2.Code != http.StatusOK || !bytes.Contains(rec2.Body.Bytes(), []byte(`"enabled":false`)) {
		t.Fatalf("disabled status = %d body = %s", rec2.Code, rec2.Body)
	}
	// Disabled must serialize a NON-NULL empty array — `null` would break the
	// UI's iteration contract the same way as on /api/requests.
	if body := rec2.Body.String(); !strings.Contains(body, `"sessions":[]`) {
		t.Fatalf("disabled sessions body must carry sessions:[] — got %s", body)
	}
}

// TestHandleSessionsErrorNotLeaked points the request-log directory at a
// non-directory: the underlying error (an os PathError embedding the local
// path) must be logged server-side and NOT echoed to the client.
func TestHandleSessionsErrorNotLeaked(t *testing.T) {
	notDir := filepath.Join(t.TempDir(), "requests.log")
	if err := os.WriteFile(notDir, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := New(Options{reads: &sessionsReadAPI{dir: notDir}, commands: &commandFake{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	serveWebRequest(server, rec, httptest.NewRequest(http.MethodGet, "/api/sessions", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Error != "failed to list sessions" {
		t.Fatalf("error message = %q, want generic failed to list sessions", payload.Error)
	}
	if strings.Contains(rec.Body.String(), notDir) {
		t.Fatalf("response leaks local path: %s", rec.Body)
	}
}

const (
	r6BadFrom = "from must be unix seconds or RFC3339"
	r6BadTo   = "to must be unix seconds or RFC3339"
)

// r6WindowProbe records what each time-window endpoint handed to the read
// port, and how many times the port was called.
type r6WindowProbe struct {
	calls     int
	stats     StatsQuery
	agents    AgentStatsQuery
	analytics []AnalyticsQuery
}

// r6WindowServer builds the named endpoint's server over a recording read
// port and returns the stub too, so a test can adjust its other fields.
func r6WindowServer(t *testing.T, name string, probe *r6WindowProbe) (*Server, *readAPIStub) {
	t.Helper()
	reads := &readAPIStub{}
	switch name {
	case "stats":
		reads.stats = func(q StatsQuery) ([]observestats.Bucket, error) {
			probe.calls++
			probe.stats = q
			return nil, nil
		}
	case "agents":
		reads.agents = func(q AgentStatsQuery) ([]observestats.AgentBucket, error) {
			probe.calls++
			probe.agents = q
			return nil, nil
		}
	case "analytics":
		reads.analytics = func(q AnalyticsQuery) ([]observestats.AnalyticsBucket, error) {
			probe.calls++
			probe.analytics = append(probe.analytics, q)
			return nil, nil
		}
	default:
		t.Fatalf("unknown time-window endpoint %q", name)
	}
	return newReadServer(t, reads), reads
}

var r6WindowNames = []string{"stats", "agents", "analytics"}

// TestR6TimeWindowEndpointsRejectUnparseableBounds: each endpoint answers 400
// {"error": …} — the /api/tokens shape — for a bound that is neither unix
// seconds nor RFC3339, and the read port is never called.
func TestR6TimeWindowEndpointsRejectUnparseableBounds(t *testing.T) {
	for _, name := range r6WindowNames {
		for _, bad := range []struct{ name, query, wantErr string }{
			{"from", "from=garbage", r6BadFrom},
			{"to", "to=tomorrow", r6BadTo},
			{"from reported before to", "from=garbage&to=tomorrow", r6BadFrom},
		} {
			t.Run(name+"/"+bad.name, func(t *testing.T) {
				probe := &r6WindowProbe{}
				server, _ := r6WindowServer(t, name, probe)
				recorder := serveRead(t, server, http.MethodGet, "/api/"+name+"?"+bad.query)
				if probe.calls != 0 {
					t.Errorf("unparseable bound still reached the read port %d time(s)", probe.calls)
				}
				requireCommandResponse(t, recorder, http.StatusBadRequest, map[string]any{"error": bad.wantErr})
			})
		}
	}
}

// TestR6TokensRejectUnparseableBounds pins the exact 400 body of /api/tokens —
// the message every time-bound endpoint shares. The five endpoints above and
// /api/mcp/analytics (handlers_read_test.go) are already pinned by exact
// body; this closes the family so one shared message cannot drift unnoticed.
func TestR6TokensRejectUnparseableBounds(t *testing.T) {
	server := newReadServer(t, &readAPIStub{})
	for _, tc := range []struct{ name, query, wantErr string }{
		{"from", "from=soon", r6BadFrom},
		{"to", "to=tomorrow", r6BadTo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := serveRead(t, server, http.MethodGet, "/api/tokens?"+tc.query)
			requireCommandResponse(t, recorder, http.StatusBadRequest, map[string]any{"error": tc.wantErr})
		})
	}
}

// TestR6TimeWindowEndpointsKeepValidBounds: unix seconds and RFC3339 bounds
// still reach each read port as the exact window (sibling filters untouched),
// and each endpoint's default window or sentinel keeps working.
func TestR6TimeWindowEndpointsKeepValidBounds(t *testing.T) {
	from := time.Date(2026, 7, 29, 11, 59, 0, 0, time.UTC)
	to := time.Date(2026, 7, 29, 12, 2, 0, 0, time.UTC)
	unix := func(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }
	forms := []struct{ name, from, to string }{
		{"unix seconds", unix(from), unix(to)},
		{"RFC3339", from.Format(time.RFC3339), to.Format(time.RFC3339)},
	}

	t.Run("stats", func(t *testing.T) {
		for _, form := range forms {
			probe := &r6WindowProbe{}
			server, _ := r6WindowServer(t, "stats", probe)
			recorder := serveRead(t, server, http.MethodGet, "/api/stats?from="+form.from+"&to="+form.to+"&provider=p&model=m&bucket=61s")
			want := StatsQuery{From: from.Unix(), To: to.Unix(), Provider: "p", Model: "m", BucketSecs: 120}
			var got struct {
				From   int64 `json:"from"`
				To     int64 `json:"to"`
				Bucket int64 `json:"bucket"`
			}
			decodeReadJSON(t, recorder, &got)
			if recorder.Code != http.StatusOK || probe.calls != 1 || probe.stats != want {
				t.Errorf("%s: stats = (%d, query %+v), want 200 with %+v", form.name, recorder.Code, probe.stats, want)
			}
			if got.From != from.Unix() || got.To != to.Unix() || got.Bucket != 120 {
				t.Errorf("%s: stats echo = %+v, want the requested window and bucket", form.name, got)
			}
		}
		// No bound: the default window is still the last hour.
		before := time.Now().Add(-time.Hour).Unix()
		probe := &r6WindowProbe{}
		server, _ := r6WindowServer(t, "stats", probe)
		if recorder := serveRead(t, server, http.MethodGet, "/api/stats"); recorder.Code != http.StatusOK {
			t.Fatalf("default stats window = %d, want 200", recorder.Code)
		}
		after := time.Now().Unix()
		if probe.calls != 1 || probe.stats.From < before || probe.stats.To > after+3600 || probe.stats.To-probe.stats.From != 3600 {
			t.Errorf("default stats window = %+v, want the hour ending now", probe.stats)
		}
	})

	t.Run("agents", func(t *testing.T) {
		for _, form := range forms {
			probe := &r6WindowProbe{}
			server, _ := r6WindowServer(t, "agents", probe)
			recorder := serveRead(t, server, http.MethodGet, "/api/agents?from="+form.from+"&to="+form.to+"&agent=a&provider=p&model=m&bucket=2m")
			want := AgentStatsQuery{From: from.Unix(), To: to.Unix(), Agent: "a", Provider: "p", Model: "m", BucketSecs: 120}
			if recorder.Code != http.StatusOK || probe.calls != 1 || probe.agents != want {
				t.Errorf("%s: agents = (%d, query %+v), want 200 with %+v", form.name, recorder.Code, probe.agents, want)
			}
		}
	})

	t.Run("analytics", func(t *testing.T) {
		for _, form := range forms {
			probe := &r6WindowProbe{}
			server, _ := r6WindowServer(t, "analytics", probe)
			recorder := serveRead(t, server, http.MethodGet, "/api/analytics?from="+form.from+"&to="+form.to+"&provider=p&model=m&granularity=week")
			want := AnalyticsQuery{From: from.Unix(), To: to.Unix(), Provider: "p", Model: "m", Granularity: "week", By: "model"}
			var got struct {
				Granularity string `json:"granularity"`
				From        int64  `json:"from"`
				To          int64  `json:"to"`
			}
			decodeReadJSON(t, recorder, &got)
			if recorder.Code != http.StatusOK || len(probe.analytics) == 0 || probe.analytics[0] != want {
				t.Errorf("%s: analytics = (%d, queries %+v), want the main query %+v", form.name, recorder.Code, probe.analytics, want)
			}
			if got.Granularity != "week" || got.From != from.Unix() || got.To != to.Unix() {
				t.Errorf("%s: analytics echo = %+v, want the requested window", form.name, got)
			}
		}
		// from=0 stays the all-time sentinel: clamped to the oldest bucket.
		probe := &r6WindowProbe{}
		server, reads := r6WindowServer(t, "analytics", probe)
		reads.statsSince = 1700000000
		recorder := serveRead(t, server, http.MethodGet, "/api/analytics?from=0&granularity=week")
		if recorder.Code != http.StatusOK || len(probe.analytics) == 0 || probe.analytics[0].From != 1700000000 {
			t.Errorf("all-time analytics = (%d, first query %+v), want from clamped to 1700000000", recorder.Code, probe.analytics)
		}
	})
}

// r6RecordingQueries is the directory-scan query port with the list filter
// recorded, so a test can see both what window reached the scan and how many
// scans ran.
type r6RecordingQueries struct {
	dirRequestLogQueries
	calls []requestlog.Filter
}

func (q *r6RecordingQueries) SummariesWithFacets(f requestlog.Filter) ([]requestlog.Summary, requestlog.Facets, error) {
	q.calls = append(q.calls, f)
	return q.dirRequestLogQueries.SummariesWithFacets(f)
}

// TestR6RequestsListRejectsUnparseableWindow: a from/to that is neither unix
// seconds nor RFC3339 answers 400 and never reaches the query port; valid
// bounds keep narrowing the window exactly as before.
func TestR6RequestsListRejectsUnparseableWindow(t *testing.T) {
	tmp := t.TempDir()
	writeReadLog(t, tmp,
		requestlog.Record{Ts: "2026-07-29T12:00:00Z", RequestID: "old", CalledModel: "m", Provider: "p", Status: 200},
		requestlog.Record{Ts: "2026-07-29T12:01:00Z", RequestID: "wanted", CalledModel: "m", Provider: "p", Status: 200},
	)
	queries := &r6RecordingQueries{dirRequestLogQueries: dirRequestLogQueries{tmp}}
	reads := &readAPIStub{queries: queries}
	s := newReadServer(t, reads)

	for _, tc := range []struct{ name, query, wantErr string }{
		{"from", "from=garbage", "from must be unix seconds or RFC3339"},
		{"to", "to=tomorrow", "to must be unix seconds or RFC3339"},
		{"from is reported before to", "from=garbage&to=tomorrow", "from must be unix seconds or RFC3339"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries.calls = nil
			recorder := serveRead(t, s, http.MethodGet, "/api/requests?"+tc.query)
			if len(queries.calls) != 0 {
				t.Errorf("unparseable window still ran %d list scan(s) with an unbounded From: %v",
					len(queries.calls), queries.calls[0].From.IsZero())
			}
			requireCommandResponse(t, recorder, http.StatusBadRequest, map[string]any{"error": tc.wantErr})
		})
	}

	// Valid bounds narrow the scan window to exactly the requested seconds:
	// unix seconds (what the minute picker sends) and RFC3339 alike, with the
	// other filters riding along unchanged.
	from := time.Date(2026, 7, 29, 12, 0, 30, 0, time.UTC)
	to := time.Date(2026, 7, 29, 12, 2, 0, 0, time.UTC)
	unix := func(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }
	for _, tc := range []struct {
		query    string
		provider string
		limit    int
	}{
		{"from=" + unix(from) + "&to=" + unix(to) + "&provider=p&limit=7", "p", 7},
		{"from=" + from.Format(time.RFC3339) + "&to=" + to.Format(time.RFC3339), "", 100},
	} {
		queries.calls = nil
		recorder := serveRead(t, s, http.MethodGet, "/api/requests?"+tc.query)
		if len(queries.calls) != 1 {
			t.Fatalf("%s: list scans = %d, want 1", tc.query, len(queries.calls))
		}
		if got := queries.calls[0]; !got.From.Equal(from) || !got.To.Equal(to) || got.Provider != tc.provider || got.Limit != tc.limit || !got.UsageOnly {
			t.Errorf("%s: scan filter = %+v, want window [%s, %s]", tc.query, got, from, to)
		}
		var got struct {
			Enabled bool                 `json:"enabled"`
			Records []requestlog.Summary `json:"records"`
		}
		decodeReadJSON(t, recorder, &got)
		if recorder.Code != http.StatusOK || !got.Enabled || len(got.Records) != 1 || got.Records[0].RequestID != "wanted" {
			t.Errorf("%s: list = (%d, %d records), want 200 with only %q", tc.query, recorder.Code, len(got.Records), "wanted")
		}
	}
	// Keyset pagination sends only to=<oldest loaded second>; a lone bound
	// stays valid.
	queries.calls = nil
	recorder := serveRead(t, s, http.MethodGet, "/api/requests?to="+unix(from))
	if len(queries.calls) != 1 || !queries.calls[0].From.IsZero() || !queries.calls[0].To.Equal(from) || recorder.Code != http.StatusOK {
		t.Errorf("to-only window = (%d, filter %+v), want 200 with From unbounded", recorder.Code, queries.calls)
	}

	// No query port (request logging off) keeps its disabled shape: there is
	// no scan to bound, so the selector is not validated.
	reads.queries = nil
	recorder = serveRead(t, s, http.MethodGet, "/api/requests?from=garbage")
	var got struct {
		Enabled bool `json:"enabled"`
	}
	decodeReadJSON(t, recorder, &got)
	if recorder.Code != http.StatusOK || got.Enabled {
		t.Errorf("logging off + unparseable from = (%d, enabled %v), want 200 disabled shape", recorder.Code, got.Enabled)
	}
}
