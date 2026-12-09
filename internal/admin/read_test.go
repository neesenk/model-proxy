package admin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/accounts"
	"model-proxy/internal/appapi"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	obscounters "model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/observe/seclog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/pricing"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

func TestDashboardProjection(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	state := DashboardState{
		Listen:        "127.0.0.1:8080",
		RouteWarnings: []string{"warn-one"},
		Runtime: runtimestate.DashboardSnapshot{
			Providers: map[string]runtimestate.ProviderStatus{
				"up": {CircuitState: "closed", Available: true},
				"down": {
					CircuitState:     "open",
					Available:        false,
					CircuitOpenUntil: now.Add(time.Hour),
					RateLimitedUntil: now.Add(30 * time.Minute),
					RateLimitKind:    runtimestate.Quota,
				},
				"iced": {CircuitState: "closed", Available: false, Frozen: true},
				// An account can carry concurrency state with no health
				// entry at all; busy is at a limit the upstream stated.
				"busy": {CircuitState: "closed", Available: true, Inflight: 2, ConcurrencyCap: 2, ConcurrencyStated: true},
			},
			ModelLocks: map[string][]runtimestate.ModelLockStatus{
				"down": {{Provider: "down", Model: "m", LockedUntil: now.Add(2 * time.Hour)}},
			},
			Quotas: map[string]*provider.QuotaSnapshot{
				"up": {Billing: provider.BillingPlan},
			},
		},
		QuotaEnabled: true,
		StartedAt:    now.Add(-90 * time.Second),
		Counters: map[string]obscounters.ProviderMetricsSnapshot{
			"up": {Requests: 7, Failovers: 1, RateLimited429: 2, Failures: 3, LastRequestAt: 99, LatencySum: 11, TTFTSum: 5, FirstByteCount: 3},
		},
		Schedule: []byte(`{"models":{}}`),
	}
	// A measured upstream denial: /api/status must carry the verdict verbatim
	// (PascalCase, like every QuotaSnapshot field — no json tags upstream).
	allowed := false
	state.Runtime.Quotas["up"].Allowed = &allowed
	service := New(Ports{
		DashboardState: func(got time.Time) DashboardState {
			if !got.Equal(now) {
				t.Errorf("DashboardState now = %v, want %v", got, now)
			}
			return state
		},
	})

	dashboard := service.Dashboard(now)

	encodedQuota, err := json.Marshal(dashboard.Quota["up"])
	if err != nil {
		t.Fatal(err)
	}
	var quotaFields map[string]any
	if err := json.Unmarshal(encodedQuota, &quotaFields); err != nil {
		t.Fatal(err)
	}
	if value, present := quotaFields["Allowed"]; !present || value != false {
		t.Fatalf("/api/status quota Allowed = %v, present=%v; JSON=%s", value, present, encodedQuota)
	}

	if dashboard.Listen != "127.0.0.1:8080" {
		t.Errorf("listen = %q", dashboard.Listen)
	}
	if dashboard.Uptime == "" || !strings.HasSuffix(dashboard.Uptime, "s") {
		t.Errorf("uptime = %q, want a duration string", dashboard.Uptime)
	}
	if strings.Contains(dashboard.Uptime, ".") {
		t.Errorf("uptime = %q, want whole-second granularity (no fractional part)", dashboard.Uptime)
	}
	up, ok := dashboard.Health["up"].(map[string]any)
	if !ok || up["circuit_state"] != "closed" || up["available"] != true {
		t.Errorf("health[up] = %v", dashboard.Health["up"])
	}
	if _, present := up["circuit_until"]; present {
		t.Errorf("healthy provider must not carry circuit_until: %v", up)
	}
	if _, present := up["frozen"]; present {
		t.Errorf("non-frozen provider must not carry frozen: %v", up)
	}
	for _, key := range []string{"inflight", "concurrency_cap", "concurrency_cap_stated"} {
		if _, present := up[key]; present {
			t.Errorf("provider without concurrency state must not carry %s: %v", key, up)
		}
	}
	busy, ok := dashboard.Health["busy"].(map[string]any)
	if !ok || busy["inflight"] != 2 || busy["concurrency_cap"] != 2 || busy["concurrency_cap_stated"] != true || busy["available"] != true {
		t.Errorf("health[busy] = %v, want inflight 2 / cap 2 (stated), still available: a busy account is not a down one", dashboard.Health["busy"])
	}
	iced, ok := dashboard.Health["iced"].(map[string]any)
	if !ok || iced["frozen"] != true || iced["available"] != false {
		t.Errorf("health[iced] = %v, want frozen:true + available:false", dashboard.Health["iced"])
	}
	down, ok := dashboard.Health["down"].(map[string]any)
	if !ok || down["available"] != false {
		t.Fatalf("health[down] = %v", dashboard.Health["down"])
	}
	if down["circuit_until"] != now.Add(time.Hour).UTC().Format(time.RFC3339) {
		t.Errorf("circuit_until = %v", down["circuit_until"])
	}
	if down["rate_limited_until"] != now.Add(30*time.Minute).UTC().Format(time.RFC3339) ||
		down["rate_limit_kind"] != "quota" {
		t.Errorf("rate-limit projection = %v", down)
	}
	locks := dashboard.ModelLocks["down"]
	if len(locks) != 1 || locks[0]["model"] != "m" ||
		locks[0]["until"] != now.Add(2*time.Hour).UTC().Format(time.RFC3339) {
		t.Errorf("model locks = %v", locks)
	}
	if len(dashboard.Quota) != 1 {
		t.Errorf("quota = %v, want one entry", dashboard.Quota)
	}
	counter := dashboard.Counters["up"]
	if counter.Requests != 7 || counter.Failovers != 1 || counter.RateLimited429 != 2 ||
		counter.Failures != 3 || counter.LastRequestAt != 99 || counter.LatencySum != 11 || counter.TTFTSum != 5 ||
		counter.FirstByteCount != 3 {
		t.Errorf("counters[up] = %+v", counter)
	}
	// The LAT/TTFT averages divide by the sample count, so the count is part
	// of the /api/status contract every renderer (Web Providers card, CLI
	// serve status) reads.
	if encoded, err := json.Marshal(counter); err != nil || !strings.Contains(string(encoded), `"first_byte_count":3`) {
		t.Errorf("counters[up] JSON = %s (err %v), want a first_byte_count field", encoded, err)
	}
	if string(dashboard.Schedule) != `{"models":{}}` {
		t.Errorf("schedule = %s", dashboard.Schedule)
	}
	if len(dashboard.Warnings) != 1 || dashboard.Warnings[0] != "warn-one" {
		t.Errorf("warnings = %v", dashboard.Warnings)
	}
	if dashboard.CredentialStore == "" {
		t.Error("credential store mode empty")
	}

	// The DTO must be detached from the captured state.
	dashboard.Warnings[0] = "changed"
	dashboard.Schedule[0] = '['
	if state.RouteWarnings[0] != "warn-one" || string(state.Schedule) != `{"models":{}}` {
		t.Error("dashboard DTO aliases the captured state")
	}
}

// TestDashboardQuotaUsageFromProjection pins the quota projection contract:
// every served entry carries the provider-layer UsageWindow-derived current
// billing period start (UsageFrom) on a DETACHED copy — runtime snapshots
// stay untouched, and unresolvable snapshots (non-plan, no ultimate cycle)
// keep the zero UsageFrom.
func TestDashboardQuotaUsageFromProjection(t *testing.T) {
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	weekly := &provider.QuotaSnapshot{
		Billing: provider.BillingPlan,
		Windows: []provider.QuotaWindow{{
			Label: "Weekly tokens", Ultimate: true,
			Duration: 7 * 24 * time.Hour,
			ResetsAt: time.Date(2026, 9, 25, 17, 50, 59, 0, time.UTC), // zhipu-shaped
		}},
	}
	payg := &provider.QuotaSnapshot{Billing: provider.BillingPayG}
	service := New(Ports{
		DashboardState: func(time.Time) DashboardState {
			return DashboardState{
				Runtime:      runtimestate.DashboardSnapshot{Quotas: map[string]*provider.QuotaSnapshot{"zhipu": weekly, "deepseek": payg}},
				QuotaEnabled: true,
				StartedAt:    now,
			}
		},
	})

	dashboard := service.Dashboard(now)

	zq, ok := dashboard.Quota["zhipu"].(provider.QuotaSnapshot)
	if !ok {
		t.Fatalf("quota[zhipu] = %T, want projected provider.QuotaSnapshot value", dashboard.Quota["zhipu"])
	}
	wantFrom := time.Date(2026, 9, 18, 17, 50, 59, 0, time.UTC)
	if !zq.UsageFrom.Equal(wantFrom) {
		t.Errorf("UsageFrom = %v, want %v (reset − 7d cycle)", zq.UsageFrom, wantFrom)
	}
	if !weekly.UsageFrom.IsZero() {
		t.Errorf("runtime snapshot mutated: UsageFrom = %v, want zero (detached copy only)", weekly.UsageFrom)
	}
	dq, ok := dashboard.Quota["deepseek"].(provider.QuotaSnapshot)
	if !ok || !dq.UsageFrom.IsZero() {
		t.Errorf("quota[deepseek] = %v, want zero UsageFrom for a non-plan snapshot", dashboard.Quota["deepseek"])
	}
}

func TestDashboardWithoutQuota(t *testing.T) {
	service := New(Ports{
		DashboardState: func(time.Time) DashboardState {
			return DashboardState{
				Runtime: runtimestate.DashboardSnapshot{
					Quotas: map[string]*provider.QuotaSnapshot{
						"up": {Billing: provider.BillingPlan},
					},
				},
				QuotaEnabled: false,
				StartedAt:    time.Now(),
			}
		},
	})
	dashboard := service.Dashboard(time.Now())
	if dashboard.Quota != nil {
		t.Errorf("quota = %v, want nil when the tracker is disabled", dashboard.Quota)
	}
	if len(dashboard.Counters) != 0 {
		t.Errorf("counters = %v, want empty", dashboard.Counters)
	}
}

func TestLogFileAndRequestLogDirectory(t *testing.T) {
	service := New(Ports{
		LogFile:             func() string { return "/var/log/proxy.log" },
		RequestLogDirectory: func() string { return "" },
	})
	if got := service.LogFile(); got != "/var/log/proxy.log" {
		t.Errorf("LogFile = %q", got)
	}
	if got := service.RequestLogDirectory(); got != "" {
		t.Errorf("RequestLogDirectory = %q, want empty when disabled", got)
	}
	// Request log disabled (or the port unwired) → nil query port, so the web
	// handlers answer their {enabled:false} shape.
	if got := service.RequestLogQueries(); got != nil {
		t.Errorf("RequestLogQueries = %v, want nil when disabled", got)
	}
	if got := New(Ports{}).RequestLogQueries(); got != nil {
		t.Errorf("RequestLogQueries with nil directory port = %v, want nil", got)
	}
}

// TestRequestLogQueriesFallback: with the request log enabled but no index
// (open failure degrades instead of failing startup), the query port answers
// through the directory scan with identical semantics.
func TestRequestLogQueriesFallback(t *testing.T) {
	dir := t.TempDir()
	lines := `{"ts":"2026-07-29T12:00:00Z","request_id":"r1","session_id":"s1","called_model":"m","exposed":"m","provider":"p","status":200,"request_body":"body","response_body":"{\"usage\":{\"input_tokens\":3,\"output_tokens\":4}}"}
` +
		`{"ts":"2026-07-29T12:00:01Z","request_id":"shadow-r1","provider":"sp","status":500,"latency_ms":9,"response_size":7,"shadow":true}
`
	if err := os.WriteFile(filepath.Join(dir, "requests-20260729.log"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	service := New(Ports{RequestLogDirectory: func() string { return dir }})
	queries := service.RequestLogQueries()
	if queries == nil {
		t.Fatal("RequestLogQueries = nil with the request log enabled")
	}
	summaries, facets, err := queries.SummariesWithFacets(requestlog.Filter{Limit: 10, UsageOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	// The shadow row rides the listing too (Shadow: "only"/"exclude" is the
	// caller's filter, not the listing's default).
	if len(summaries) != 2 || summaries[0].RequestID != "shadow-r1" || summaries[0].Provider != "sp" || summaries[1].RequestID != "r1" || summaries[1].Input != 3 || summaries[1].Output != 4 {
		t.Fatalf("fallback summaries = %+v", summaries)
	}
	if len(facets.Providers) != 2 || facets.Providers[0] != "p" || facets.Providers[1] != "sp" {
		t.Fatalf("fallback facets = %+v", facets)
	}
	records, err := queries.Detail("r1", "")
	if err != nil || len(records) != 1 || records[0].RequestBody != "body" {
		t.Fatalf("fallback detail = (%+v, %v)", records, err)
	}
	sessions, err := queries.SessionSummaries(50, nil)
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != "s1" || sessions[0].Usage.Input != 3 {
		t.Fatalf("fallback sessions = (%+v, %v)", sessions, err)
	}
}

// TestRequestLogQueriesIndexDelegation: with a running index wired, the query
// port delegates to it (the reconciled index answers, not the raw directory).
func TestRequestLogQueriesIndexDelegation(t *testing.T) {
	dir := t.TempDir()
	lines := `{"ts":"2026-07-29T12:00:00Z","request_id":"r1","called_model":"m","exposed":"m","provider":"p","status":200,"latency_ms":5,"session_id":"s1"}
` +
		`{"ts":"2026-07-29T12:00:01Z","request_id":"shadow-r1","provider":"sp","status":200,"latency_ms":8,"shadow":true}
`
	if err := os.WriteFile(filepath.Join(dir, "requests-20260729.log"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	indexer, err := requestlog.NewIndexer(dir)
	if err != nil {
		t.Fatal(err)
	}
	go indexer.Run()
	t.Cleanup(indexer.Shutdown)
	service := New(Ports{
		RequestLogDirectory: func() string { return dir },
		RequestLogIndex:     func() *requestlog.Indexer { return indexer },
	})
	queries := service.RequestLogQueries()
	if queries == nil {
		t.Fatal("RequestLogQueries = nil with index wired")
	}
	// The index reconciles on its own tick; wait for each pass until the record appears.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		summaries, _, err := queries.SummariesWithFacets(requestlog.Filter{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(summaries) == 2 && summaries[0].RequestID == "shadow-r1" {
			break
		}
		if err := indexer.WaitReconciled(ctx); err != nil {
			t.Fatal("index-delegated query never saw the record")
		}
	}
	// Session summaries delegate to the same index (the q.index branch of the
	// SessionSummaries port): the s1 session aggregates the one LLM row —
	// the shadow row carries no session id and must not create a session.
	for {
		sessions, err := queries.SessionSummaries(50, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(sessions) == 1 && sessions[0].SessionID == "s1" && sessions[0].Requests == 1 &&
			sessions[0].ShadowRequests == 0 && len(sessions[0].Providers) == 1 && sessions[0].Providers[0] == "p" {
			break
		}
		if err := indexer.WaitReconciled(ctx); err != nil {
			t.Fatal("index-delegated session summary never saw the record")
		}
	}
}

// TestRequestLogQueriesDetailReturnsIndexError: an index failure on a detail
// query must be returned, not silently hidden by falling through to the MCP
// split-stream scan.
func TestRequestLogQueriesDetailReturnsIndexError(t *testing.T) {
	dir := t.TempDir()
	mcpDir := t.TempDir()
	lines := `{"ts":"2026-07-29T12:00:00Z","request_id":"r1","called_model":"m","exposed":"m","provider":"p","status":200}
`
	if err := os.WriteFile(filepath.Join(dir, "requests-20260729.log"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	indexer, err := requestlog.NewIndexer(dir)
	if err != nil {
		t.Fatal(err)
	}
	go indexer.Run()
	indexer.Shutdown()

	service := New(Ports{
		RequestLogDirectory:    func() string { return dir },
		MCPRequestLogDirectory: func() string { return mcpDir },
		RequestLogIndex:        func() *requestlog.Indexer { return indexer },
	})
	queries := service.RequestLogQueries()
	if queries == nil {
		t.Fatal("RequestLogQueries = nil with index wired")
	}
	_, err = queries.Detail("r1", "")
	if err == nil {
		t.Fatal("expected index error, got nil")
	}
}

func TestAccountsProjection(t *testing.T) {
	home := setTestHome(t)
	_ = home
	if err := provider.SaveAqpAccount(accounts.AuthFilePath("aqp", "oauth_auth"), &provider.AqpAccountData{
		AccountID: "aqp-id",
		Email:     "u@x.com",
		CreatedAt: 1700000000,
	}); err != nil {
		t.Fatal(err)
	}
	codexAuth := &provider.CodexAuthFile{}
	codexAuth.Tokens.AccountID = "codex-id"
	if err := provider.WriteCodexAuthFile(accounts.AuthFilePath("codex", "oauth_auth"), codexAuth); err != nil {
		t.Fatal(err)
	}
	apiKeyID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	if err := accounts.NewStore(accounts.HomeDir()).Save("zhipu", "zhipu", accounts.Pool{Accounts: []accounts.Account{
		{ID: apiKeyID, Label: "first", APIKey: "k", AddedAt: "2026-01-01"},
	}}); err != nil {
		t.Fatal(err)
	}

	service := New(Ports{
		ProviderConfigs: func() map[string]configdomain.Provider {
			return map[string]configdomain.Provider{
				"aqp":   {Provider: "aqp"},
				"codex": {Provider: "codex"},
				"zhipu": {Provider: "zhipu", Billing: "plan"},
				"empty": {Provider: "deepseek"},
				// pay-as-you-go WITH a usage endpoint: polled like a plan
				// provider, so the UI must expose Refresh usage for it.
				"deepseek": {Provider: "deepseek", Billing: "pay-as-you-go", UsageURL: "http://x/user/balance"},
			}
		},
	})
	out := service.Accounts()
	byName := map[string]appapi.ProviderAccounts{}
	for _, item := range out {
		byName[item.Name] = item
	}
	if len(byName) != 5 {
		t.Fatalf("accounts = %v", out)
	}
	aqp := byName["aqp"]
	if len(aqp.Accounts) != 1 || aqp.Accounts[0].ID != "aqp-id" ||
		aqp.Accounts[0].Email != "u@x.com" || aqp.Accounts[0].AddedAt == "" {
		t.Errorf("aqp accounts = %+v", aqp.Accounts)
	}
	codex := byName["codex"]
	if len(codex.Accounts) != 1 || codex.Accounts[0].ID != "codex-id" {
		t.Errorf("codex accounts = %+v", codex.Accounts)
	}
	zhipu := byName["zhipu"]
	if zhipu.ProviderID != "zhipu" || zhipu.Billing != "plan" ||
		len(zhipu.Accounts) != 1 || zhipu.Accounts[0].ID != apiKeyID ||
		zhipu.Accounts[0].Label != "first" || zhipu.Accounts[0].AddedAt != "2026-01-01" {
		t.Errorf("zhipu accounts = %+v", zhipu)
	}
	empty := byName["empty"]
	if empty.Accounts == nil || len(empty.Accounts) != 0 {
		t.Errorf("provider without accounts must project an empty (non-nil) list: %+v", empty.Accounts)
	}

}

func TestTokensProjection(t *testing.T) {
	service := New(Ports{
		TokenUsage: func() map[obscounters.TokenKey]obscounters.TokenUsage {
			return map[obscounters.TokenKey]obscounters.TokenUsage{
				{Provider: "up", Model: "m"}: {Input: 1, Output: 2, CacheCreation: 3, CacheRead: 4, Requests: 5},
			}
		},
	})
	out, err := service.Tokens(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("tokens = %v", out)
	}
	got := out[0]
	if got.Provider != "up" || got.Model != "m" || got.Input != 1 || got.Output != 2 ||
		got.CacheCreation != 3 || got.CacheRead != 4 || got.Total != 10 || got.Requests != 5 {
		t.Errorf("token usage = %+v", got)
	}
}

func TestTokensNilSnapshot(t *testing.T) {
	service := New(Ports{
		TokenUsage: func() map[obscounters.TokenKey]obscounters.TokenUsage { return nil },
	})
	if out, _ := service.Tokens(0, 0); len(out) != 0 {
		t.Errorf("tokens = %v, want empty", out)
	}
}

// TestTokensWindowedProjection: from > 0 reads the persisted-bucket port, not
// the hot counters, and maps token_requests into Requests; store errors
// propagate.
func TestTokensWindowedProjection(t *testing.T) {
	wantErr := errors.New("store closed")
	service := New(Ports{
		TokenUsage: func() map[obscounters.TokenKey]obscounters.TokenUsage {
			t.Error("windowed Tokens must not read the hot counters")
			return nil
		},
		TokenUsageRange: func(from, to int64) (map[observestats.Key]observestats.Counters, error) {
			if from <= 0 {
				t.Errorf("TokenUsageRange from = %d, want > 0", from)
			}
			return map[observestats.Key]observestats.Counters{
				{Provider: "up", Model: "m"}: {Input: 10, Output: 4, CacheCreation: 2, CacheRead: 8, TokenRequests: 3},
			}, nil
		},
	})
	out, err := service.Tokens(3600, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := appapi.TokenUsage{Provider: "up", Model: "m", Input: 10, Output: 4, CacheCreation: 2, CacheRead: 8, Total: 24, Requests: 3}
	if len(out) != 1 || out[0] != want {
		t.Errorf("windowed tokens = %+v, want [%+v]", out, want)
	}
	service.ports.TokenUsageRange = func(int64, int64) (map[observestats.Key]observestats.Counters, error) {
		return nil, wantErr
	}
	if _, err := service.Tokens(3600, 0); !errors.Is(err, wantErr) {
		t.Errorf("Tokens error = %v, want %v", err, wantErr)
	}
}

func TestAgentsProjection(t *testing.T) {
	service := New(Ports{
		AgentUsage: func() map[obscounters.AgentKey]obscounters.AgentCount {
			return map[obscounters.AgentKey]obscounters.AgentCount{
				{Agent: "codex", Provider: "z", Model: "glm"}:     {Requests: 2, Input: 10, Output: 4, CacheCreation: 1, CacheRead: 5},
				{Agent: "codex", Provider: "a", Model: "glm-5.2"}: {Requests: 1, Input: 40, Output: 8},
				{Agent: "pi", Provider: "z", Model: "glm"}:        {Requests: 1, Input: 3, Output: 4},
				{Agent: "pi", Provider: "a", Model: "m2"}:         {Requests: 7},
			}
		},
	})
	got, err := service.Agents(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// codex totals 10+4+1+5 + 40+8 = 68 across two models; pi totals 7.
	want := []appapi.AgentUsage{
		{
			Agent: "codex", Requests: 3, Input: 50, Output: 12, CacheCreation: 1, CacheRead: 5, Total: 68,
			Models: []appapi.AgentModelUsage{
				{Provider: "a", Model: "glm-5.2", Requests: 1, Input: 40, Output: 8, Total: 48},
				{Provider: "z", Model: "glm", Requests: 2, Input: 10, Output: 4, CacheCreation: 1, CacheRead: 5, Total: 20},
			},
		},
		{
			Agent: "pi", Requests: 8, Input: 3, Output: 4, Total: 7,
			Models: []appapi.AgentModelUsage{
				{Provider: "z", Model: "glm", Requests: 1, Input: 3, Output: 4, Total: 7},
				{Provider: "a", Model: "m2", Requests: 7},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("agents = %+v, want %+v", got, want)
	}
}

// TestAgentsWindowedProjection: from > 0 reads the persisted-bucket port and
// produces the same nested shape as the cumulative view; store errors
// propagate.
func TestAgentsWindowedProjection(t *testing.T) {
	wantErr := errors.New("store closed")
	service := New(Ports{
		AgentUsage: func() map[obscounters.AgentKey]obscounters.AgentCount {
			t.Error("windowed Agents must not read the hot counters")
			return nil
		},
		AgentUsageRange: func(from, to int64) (map[observestats.AgentKey]observestats.AgentCounters, error) {
			if from <= 0 {
				t.Errorf("AgentUsageRange from = %d, want > 0", from)
			}
			return map[observestats.AgentKey]observestats.AgentCounters{
				{Agent: "codex", Provider: "z", Model: "glm"}: {Requests: 2, Input: 10, Output: 4, CacheRead: 6},
				{Agent: "codex", Provider: "a", Model: "m2"}:  {Requests: 1, Input: 30, Output: 6},
			}, nil
		},
	})
	got, err := service.Agents(3600, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []appapi.AgentUsage{
		{
			Agent: "codex", Requests: 3, Input: 40, Output: 10, CacheRead: 6, Total: 56,
			Models: []appapi.AgentModelUsage{
				{Provider: "a", Model: "m2", Requests: 1, Input: 30, Output: 6, Total: 36},
				{Provider: "z", Model: "glm", Requests: 2, Input: 10, Output: 4, CacheRead: 6, Total: 20},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("windowed agents = %+v, want %+v", got, want)
	}
	service.ports.AgentUsageRange = func(int64, int64) (map[observestats.AgentKey]observestats.AgentCounters, error) {
		return nil, wantErr
	}
	if _, err := service.Agents(3600, 0); !errors.Is(err, wantErr) {
		t.Errorf("Agents error = %v, want %v", err, wantErr)
	}
}

func TestAgentsNilSnapshot(t *testing.T) {
	service := New(Ports{
		AgentUsage: func() map[obscounters.AgentKey]obscounters.AgentCount { return nil },
	})
	if out, _ := service.Agents(0, 0); len(out) != 0 {
		t.Errorf("agents = %v, want empty", out)
	}
}

func TestStatsQueriesPassThrough(t *testing.T) {
	wantErr := errors.New("store closed")
	service := New(Ports{
		StatsRange: func(from, to int64, provider, model string, bucketSecs int64) ([]observestats.Bucket, error) {
			if from != 1 || to != 2 || provider != "p" || model != "m" || bucketSecs != 60 {
				t.Errorf("StatsRange args = %d %d %q %q %d", from, to, provider, model, bucketSecs)
			}
			return []observestats.Bucket{{Minute: 1}}, nil
		},
		AgentStats: func(from, to int64, agent, provider, model string, bucketSecs int64) ([]observestats.AgentBucket, error) {
			if agent != "cli" {
				t.Errorf("AgentStats agent = %q", agent)
			}
			return nil, wantErr
		},
		Analytics: func(from, to int64, provider, model, granularity string) ([]observestats.AnalyticsBucket, error) {
			if granularity != "day" {
				t.Errorf("Analytics granularity = %q", granularity)
			}
			return []observestats.AnalyticsBucket{{Bucket: 1}}, nil
		},
	})
	buckets, err := service.Stats(appapi.StatsQuery{From: 1, To: 2, Provider: "p", Model: "m", BucketSecs: 60})
	if err != nil || len(buckets) != 1 {
		t.Errorf("Stats = %v, %v", buckets, err)
	}
	if _, err := service.AgentStats(appapi.AgentStatsQuery{Agent: "cli"}); !errors.Is(err, wantErr) {
		t.Errorf("AgentStats err = %v, want %v", err, wantErr)
	}
	analytics, err := service.Analytics(appapi.AnalyticsQuery{Granularity: "day"})
	if err != nil || len(analytics) != 1 {
		t.Errorf("Analytics = %v, %v", analytics, err)
	}
}

func TestPricingPassThrough(t *testing.T) {
	catalog := pricing.Empty()
	overrides := map[string]pricing.Override{"m": {Input: 9}}
	service := New(Ports{
		Pricing: func() (*pricing.Catalog, map[string]pricing.Override, map[string]string) {
			return catalog, overrides, nil
		},
	})
	got := service.Pricing()
	if got.Catalog != catalog || got.Overrides["m"].Input != 9 {
		t.Errorf("pricing = %+v", got)
	}
}

func TestPinsProjection(t *testing.T) {
	expires := time.Date(2026, 8, 1, 13, 0, 0, 0, time.UTC)
	service := New(Ports{
		Pins: func() map[string]PinState {
			return map[string]PinState{"m": {Provider: "up", ExpiresAt: expires}}
		},
	})
	out := service.Pins()
	if len(out) != 1 || out[0].Route != "m" || out[0].Provider != "up" || !out[0].ExpiresAt.Equal(expires) {
		t.Errorf("pins = %v", out)
	}
}

func TestModelsDocumentProjection(t *testing.T) {
	probed := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	service := New(Ports{
		ModelCapsSnapshot: func() map[string]runtimewire.ProviderModelCaps {
			return map[string]runtimewire.ProviderModelCaps{
				"up": {
					Fingerprint: "0123456789abcdef",
					ProbedAt:    probed,
					Models: map[string]runtimewire.ModelProtocols{
						"m1": {Chat: runtimewire.Yes, Anthropic: runtimewire.No, Responses: runtimewire.Unknown, ResponsesCause: runtimewire.ModelLegQuota},
					},
				},
				// Provider probed but with no recorded models keeps its
				// fingerprint/probed_at and projects an empty, non-nil map.
				"empty": {Fingerprint: "fedcba9876543210", ProbedAt: probed},
			}
		},
		// Sandboxed: ModelsDocument reads the catalog cache from disk.
		HomeDir: func() string { return t.TempDir() },
	})

	document := service.ModelsDocument()

	up, ok := document.Providers["up"]
	if !ok || up.Fingerprint != "0123456789abcdef" || !up.ProbedAt.Equal(probed) {
		t.Fatalf("providers[up] = %+v", document.Providers["up"])
	}
	m1 := up.Models["m1"]
	if m1.Chat != "yes" || m1.Anthropic != "no" || m1.Responses != "unknown" || m1.ResponsesCause != "quota" {
		t.Errorf("verdict strings = %+v, want yes/no/unknown with quota cause", m1)
	}
	empty, ok := document.Providers["empty"]
	if !ok || empty.Models == nil || len(empty.Models) != 0 {
		t.Errorf("providers[empty] = %+v, want present with an empty non-nil models map", empty)
	}

	// JSON shape: the wire contract keys, never Go field names.
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Providers map[string]struct {
			Fingerprint string `json:"fingerprint"`
			ProbedAt    string `json:"probed_at"`
			Models      map[string]struct {
				Chat           string `json:"chat"`
				Anthropic      string `json:"anthropic"`
				Responses      string `json:"responses"`
				ResponsesCause string `json:"responses_cause"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("document JSON = %s: %v", data, err)
	}
	wire := decoded.Providers["up"]
	if wire.Fingerprint != "0123456789abcdef" || wire.ProbedAt != "2026-09-01T10:00:00Z" ||
		wire.Models["m1"].Chat != "yes" || wire.Models["m1"].Anthropic != "no" || wire.Models["m1"].Responses != "unknown" ||
		wire.Models["m1"].ResponsesCause != "quota" {
		t.Errorf("wire projection = %+v (%s)", wire, data)
	}
}

func TestModelsDocumentEmptyStore(t *testing.T) {
	// Empty snapshot → {"providers":{},"catalog":{"count":0},"match":[]}
	// (non-nil maps/slices, no cache on disk → zero catalog status). HomeDir
	// is sandboxed so the disk-only cache read never touches the real HOME.
	service := New(Ports{
		ModelCapsSnapshot: func() map[string]runtimewire.ProviderModelCaps {
			return map[string]runtimewire.ProviderModelCaps{}
		},
		HomeDir: func() string { return t.TempDir() },
	})
	document := service.ModelsDocument()
	if document.Providers == nil || len(document.Providers) != 0 {
		t.Errorf("empty store document = %+v", document)
	}
	if document.Catalog != (appapi.ModelsCatalogStatus{}) {
		t.Errorf("empty store catalog status = %+v, want zero", document.Catalog)
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"providers":{},"catalog":{"count":0},"match":[],"disabled":{},"unprobed":{}}` {
		t.Errorf("empty store JSON = %s, want {\"providers\":{},\"catalog\":{\"count\":0},\"match\":[],\"disabled\":{},\"unprobed\":{}}", data)
	}

	// A missing ModelCapsSnapshot port degrades to the same empty document.
	// HomeDir is still sandboxed: the disk-only catalog read must never touch
	// the real HOME.
	document = New(Ports{HomeDir: func() string { return t.TempDir() }}).ModelsDocument()
	if document.Providers == nil || len(document.Providers) != 0 {
		t.Errorf("nil port document = %+v", document)
	}
}

func TestModelsDocumentCatalogStatus(t *testing.T) {
	home := t.TempDir()
	cachePath := configdomain.ModelsCatalogPath(home)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatal(err)
	}
	cache := `{"fetched_at":"2026-09-19T10:00:00Z","etag":"e1","by_name":{"m":{"ctx":1024,"out":256,"in":["text"],"out_mod":["text"]}}}`
	if err := os.WriteFile(cachePath, []byte(cache), 0o600); err != nil {
		t.Fatal(err)
	}
	service := New(Ports{
		HomeDir:            func() string { return home },
		ModelsCatalogCache: catalog.NewDiskCache().Load,
	})
	document := service.ModelsDocument()
	if document.Catalog.Count != 1 || document.Catalog.ETag != "e1" ||
		document.Catalog.FetchedAt == nil || !document.Catalog.FetchedAt.Equal(time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("catalog status = %+v", document.Catalog)
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Catalog struct {
			Count     int    `json:"count"`
			FetchedAt string `json:"fetched_at"`
			ETag      string `json:"etag"`
		} `json:"catalog"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("document JSON = %s: %v", data, err)
	}
	if decoded.Catalog.Count != 1 || decoded.Catalog.ETag != "e1" || decoded.Catalog.FetchedAt != "2026-09-19T10:00:00Z" {
		t.Errorf("wire catalog = %+v (%s)", decoded.Catalog, data)
	}

	// A corrupt cache degrades to the zero status instead of failing the read.
	if err := os.WriteFile(cachePath, []byte(`{corrupt`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := service.ModelsDocument().Catalog; got != (appapi.ModelsCatalogStatus{}) {
		t.Errorf("corrupt cache catalog status = %+v, want zero", got)
	}
}

// TestModelsDocumentMatch pins the Model Matching projection: the list mirrors
// HydrateModels' model set and source verdicts against the on-disk catalog
// cache (catalog_alias applied), is sorted by provider then model, and the
// catalog_ids picker list is sorted and omitted when no cache exists.
func TestModelsDocumentMatch(t *testing.T) {
	home := t.TempDir()
	cachePath := configdomain.ModelsCatalogPath(home)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatal(err)
	}
	cache := `{"fetched_at":"2026-09-19T10:00:00Z","etag":"e1","by_name":{` +
		`"kimi-k2-0905-preview":{"ctx":262144,"out":32768,"in":["text"],"out_mod":["text"]},` +
		`"glm-4.6":{"ctx":204800,"out":131072,"in":["text"],"out_mod":["text"]}}}`
	if err := os.WriteFile(cachePath, []byte(cache), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zhipu": {Models: []string{"glm-4.6"}},
			"kimi": {Models: []string{"k2"},
				CatalogAlias: map[string]string{"k2": "kimi-k2-0905-preview"}},
			"codex": {Models: []string{"gpt-5.5"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			// route-only model of a known provider joins the match set
			"extra": {{Provider: "codex", Model: "gpt-5.1"}},
			// unknown provider is skipped by HydrateModels — never listed
			"ghost": {{Provider: "nope", Model: "m"}},
		},
	}
	service := New(Ports{
		HomeDir:            func() string { return home },
		ModelsCatalogCache: catalog.NewDiskCache().Load,
		Config:             func() *configdomain.Config { return cfg },
	})
	document := service.ModelsDocument()

	want := []appapi.ModelMatchEntry{
		{Provider: "codex", Model: "gpt-5.1", CatalogID: "gpt-5.1", Matched: false},
		{Provider: "codex", Model: "gpt-5.5", CatalogID: "gpt-5.5", Matched: false},
		{Provider: "kimi", Model: "k2", CatalogID: "kimi-k2-0905-preview", Matched: true, Aliased: true},
		{Provider: "zhipu", Model: "glm-4.6", CatalogID: "glm-4.6", Matched: true},
	}
	if len(document.Match) != len(want) {
		t.Fatalf("match = %+v", document.Match)
	}
	for i, entry := range want {
		if document.Match[i] != entry {
			t.Errorf("match[%d] = %+v, want %+v", i, document.Match[i], entry)
		}
	}
	if got := document.CatalogIDs; len(got) != 2 || got[0] != "glm-4.6" || got[1] != "kimi-k2-0905-preview" {
		t.Errorf("catalog_ids = %v, want sorted [glm-4.6 kimi-k2-0905-preview]", got)
	}

	// Without a cache the match list still mirrors hydration (all unmatched)
	// and catalog_ids is omitted.
	if err := os.Remove(cachePath); err != nil {
		t.Fatal(err)
	}
	uncached := service.ModelsDocument()
	if len(uncached.Match) != len(want) {
		t.Fatalf("uncached match = %+v", uncached.Match)
	}
	for _, entry := range uncached.Match {
		if entry.Matched {
			t.Errorf("uncached entry %+v must be unmatched", entry)
		}
	}
	if uncached.CatalogIDs != nil {
		t.Errorf("uncached catalog_ids = %v, want nil", uncached.CatalogIDs)
	}

	// Nil config degrades to an empty (never nil) list.
	empty := New(Ports{
		HomeDir:            func() string { return home },
		ModelsCatalogCache: catalog.NewDiskCache().Load,
		Config:             func() *configdomain.Config { return nil },
	}).ModelsDocument()
	if empty.Match == nil || len(empty.Match) != 0 {
		t.Errorf("nil-config match = %+v, want empty slice", empty.Match)
	}
}

// TestModelsDocumentUnprobed pins the unprobed projection: configured models
// (provider models ∪ route targets — the same HydrateModels traversal Match
// uses) that have no probe-store record, per provider, sorted; providers with
// no gap are omitted; no config → empty map. A model disabled before its
// first probe appears here and nowhere in Providers — the reconciliation gap
// the field exists to close.
func TestModelsDocumentUnprobed(t *testing.T) {
	probed := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up":    {Models: []string{"m1", "m2", "m3"}},
			"down":  {Models: []string{"d1"}},
			"quiet": {Models: []string{"q1"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			// route-only target joins the configured set of its provider
			"extra": {{Provider: "up", Model: "m4"}},
		},
	}
	service := New(Ports{
		ModelCapsSnapshot: func() map[string]runtimewire.ProviderModelCaps {
			return map[string]runtimewire.ProviderModelCaps{
				"up": {Fingerprint: "0123456789abcdef", ProbedAt: probed, Models: map[string]runtimewire.ModelProtocols{
					"m1": {Chat: runtimewire.Yes},
					// m2 has a store record even with zero verdicts — key
					// presence is the boundary, not Concluded.
					"m2": {},
				}},
				// quiet is fully probed → omitted from unprobed entirely.
				"quiet": {Fingerprint: "fedcba9876543210", ProbedAt: probed, Models: map[string]runtimewire.ModelProtocols{
					"q1": {Chat: runtimewire.No},
				}},
			}
		},
		Config:  func() *configdomain.Config { return cfg },
		HomeDir: func() string { return t.TempDir() },
	})
	document := service.ModelsDocument()
	if got := document.Unprobed["up"]; len(got) != 2 || got[0] != "m3" || got[1] != "m4" {
		t.Errorf(`unprobed["up"] = %v, want [m3 m4] (m1/m2 stored, m4 route-only)`, got)
	}
	if got := document.Unprobed["down"]; len(got) != 1 || got[0] != "d1" {
		t.Errorf(`unprobed["down"] = %v, want [d1] (provider absent from the store)`, got)
	}
	if _, ok := document.Unprobed["quiet"]; ok {
		t.Errorf(`unprobed["quiet"] present, want omitted (fully probed)`)
	}

	// Nil config → empty (never nil) map.
	bare := New(Ports{HomeDir: func() string { return t.TempDir() }}).ModelsDocument()
	if bare.Unprobed == nil || len(bare.Unprobed) != 0 {
		t.Errorf("nil-config unprobed = %+v, want empty non-nil map", bare.Unprobed)
	}
}

// TestModelsDocumentFiltersUnservedModelsFromCapsSnapshot pins that /api/models
// only exposes models the live config actually serves (provider models ∪
// explicit route targets — the same set SetModelDisabled validates). A stale or
// probe-dropped entry lingering in model_caps.json (or a removed provider) must
// never surface as a ghost row whose toggle fails with "does not serve model".
func TestModelsDocumentFiltersUnservedModelsFromCapsSnapshot(t *testing.T) {
	probed := time.Date(2026, 11, 26, 15, 12, 0, 0, time.UTC)
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zhipu": {Models: []string{"glm-5.4"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"route-only": {{Provider: "zhipu", Model: "glm-5.3-flash"}},
		},
	}
	service := New(Ports{
		ModelCapsSnapshot: func() map[string]runtimewire.ProviderModelCaps {
			return map[string]runtimewire.ProviderModelCaps{
				"zhipu": {
					Fingerprint: "13c2517915db106b",
					ProbedAt:    probed,
					Models: map[string]runtimewire.ModelProtocols{
						"glm-5.4":              {Chat: runtimewire.Yes, Anthropic: runtimewire.Yes, Responses: runtimewire.No},
						"glm-5.3-flash":        {Chat: runtimewire.Yes, Anthropic: runtimewire.Yes, Responses: runtimewire.No},
						"glm-5.3-flashx-legal": {Chat: runtimewire.Unknown, Anthropic: runtimewire.Unknown, Responses: runtimewire.No},
					},
				},
				"removed-provider": {
					Fingerprint: "deadbeefdeadbeef",
					ProbedAt:    probed,
					Models:      map[string]runtimewire.ModelProtocols{"old": {Chat: runtimewire.Yes}},
				},
			}
		},
		Config:  func() *configdomain.Config { return cfg },
		HomeDir: func() string { return t.TempDir() },
	})

	doc := service.ModelsDocument()
	if _, leaked := doc.Providers["removed-provider"]; leaked {
		t.Errorf("removed provider leaked into ModelsDocument: %+v", doc.Providers["removed-provider"])
	}
	zp, ok := doc.Providers["zhipu"]
	if !ok {
		t.Fatalf("zhipu missing from ModelsDocument: %+v", doc.Providers)
	}
	if _, leaked := zp.Models["glm-5.3-flashx-legal"]; leaked {
		t.Errorf("unconfigured model glm-5.3-flashx-legal leaked into ModelsDocument: %+v", zp.Models)
	}
	if _, ok := zp.Models["glm-5.4"]; !ok {
		t.Errorf("configured model glm-5.4 missing: %+v", zp.Models)
	}
	if _, ok := zp.Models["glm-5.3-flash"]; !ok {
		t.Errorf("route-only target model glm-5.3-flash missing: %+v", zp.Models)
	}
}

func TestSecurityAuditDisabled(t *testing.T) {
	service := New(Ports{
		Config: func() *configdomain.Config {
			return &configdomain.Config{Guard: configdomain.GuardConfig{Audit: false}}
		},
	})
	result, err := service.Security(appapi.SecurityQuery{Kind: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Enabled || result.Records == nil || len(result.Records) != 0 {
		t.Errorf("disabled result = %+v", result)
	}
}

func TestSecurityNilConfigDegradesToDisabled(t *testing.T) {
	service := New(Ports{Config: func() *configdomain.Config { return nil }})
	result, err := service.Security(appapi.SecurityQuery{Kind: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Enabled || result.Records == nil || len(result.Records) != 0 {
		t.Errorf("nil config result = %+v", result)
	}
}

func TestSecurityQueryProjectsRecords(t *testing.T) {
	home := setTestHome(t)
	auditPath := filepath.Join(home, "logs", "security.log")
	if err := os.MkdirAll(filepath.Dir(auditPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := seclog.AppendSync(filepath.Dir(auditPath), &seclog.Record{
		Ts:        1000,
		Kind:      "secret",
		RequestID: "req-1",
		Agent:     "cli",
		Protocol:  "anthropic",
		Exposed:   "m",
		Names:     []string{"api-key"},
		Action:    "blocked",
		Detail:    "outbound",
	}); err != nil {
		t.Fatal(err)
	}

	service := New(Ports{
		Config: func() *configdomain.Config {
			return &configdomain.Config{Guard: configdomain.GuardConfig{Audit: true, AuditPath: auditPath}}
		},
	})
	result, err := service.Security(appapi.SecurityQuery{Kind: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Enabled || len(result.Records) != 1 {
		t.Fatalf("result = %+v", result)
	}
	record := result.Records[0]
	if record.Ts != 1000 || record.Kind != "secret" || record.RequestID != "req-1" ||
		record.Agent != "cli" || record.Protocol != "anthropic" || record.Exposed != "m" ||
		len(record.Names) != 1 || record.Names[0] != "api-key" ||
		record.Action != "blocked" || record.Detail != "outbound" {
		t.Errorf("record = %+v", record)
	}
}

func TestSecurityMissingDirectoryDegradesToDisabled(t *testing.T) {
	home := setTestHome(t)
	service := New(Ports{
		Config: func() *configdomain.Config {
			return &configdomain.Config{Guard: configdomain.GuardConfig{
				Audit:     true,
				AuditPath: filepath.Join(home, "missing", "security.log"),
			}}
		},
	})
	result, err := service.Security(appapi.SecurityQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Enabled || len(result.Records) != 0 {
		t.Errorf("missing directory result = %+v, want empty disabled", result)
	}
}

// TestRequestLogQueriesGuardJoin pins the request↔guard correlation: the
// decorated query port joins the security audit trail (and the live
// adjudication ring) onto request summaries by request id — the synchronous
// interception, the async verdicts and the unblock trail all land on the
// request row they belong to, with ring/store duplicates merged onto the
// ring entry (model + cached attribution) and ring-only low verdicts carried
// from the ring.
func TestRequestLogQueriesGuardJoin(t *testing.T) {
	home := setTestHome(t)
	reqDir := t.TempDir()
	writeGuardJoinRequestLog(t, reqDir,
		requestlog.Record{Ts: "2026-09-14T02:09:12Z", RequestID: "r-hit", SessionID: "s1", CalledModel: "m", Provider: "p", Status: 400},
		requestlog.Record{Ts: "2026-09-14T02:10:00Z", RequestID: "r-clean", SessionID: "s1", CalledModel: "m", Provider: "p", Status: 200},
	)
	auditPath := filepath.Join(home, "logs", "security.log")
	if err := os.MkdirAll(filepath.Dir(auditPath), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, rec := range []*seclog.Record{
		{Ts: 1000, Kind: "secret", RequestID: "r-hit", Names: []string{"openai_api_key"}, Action: "log"},
		{Ts: 3000, Kind: "secret", RequestID: "r-hit", Names: []string{"openai_api_key"}, Action: "log", Verdict: "high", Reason: "real key"},
		{Ts: 5000, Kind: "unblock", RequestID: "r-hit", SessionID: "s1", Names: []string{"openai_api_key"}, Action: "unblock", Detail: "session re-admitted"},
	} {
		if err := seclog.AppendSync(filepath.Dir(auditPath), rec); err != nil {
			t.Fatal(err)
		}
	}
	ring := []appapi.SecurityAdjudication{
		{Ts: 3000, Kind: "secret", Rule: "openai_api_key", Verdict: "high", Reason: "real key", Model: "glm-5.3", RequestID: "r-hit", SessionID: "s1", Cached: true},
		{Ts: 2500, Kind: "secret", Rule: "openai_api_key", Verdict: "low", Reason: "fixture", RequestID: "r-clean", SessionID: "s1"},
	}
	service := New(Ports{
		RequestLogDirectory: func() string { return reqDir },
		Config: func() *configdomain.Config {
			return &configdomain.Config{Guard: configdomain.GuardConfig{Audit: true, AuditPath: auditPath}}
		},
		AdjudicationRecent: func() []appapi.SecurityAdjudication { return ring },
	})

	summaries, _, err := service.RequestLogQueries().SummariesWithFacets(requestlog.Filter{Limit: 10, UsageOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]requestlog.Summary{}
	for _, s := range summaries {
		byID[s.RequestID] = s
	}
	hit := byID["r-hit"]
	// The unblock record is EXCLUDED from the request join: it is a
	// session-level operator action, not a property of the request it points
	// back at (it lives on the Security feed and the blocked-sessions card).
	if len(hit.Guard) != 2 {
		t.Fatalf("r-hit guard = %+v, want 2 marks (judge·high merged, classic) — unblock must not join", hit.Guard)
	}
	for _, m := range hit.Guard {
		if m.Kind == "unblock" {
			t.Errorf("unblock mark joined the request row: %+v", m)
		}
	}
	// Newest first; the ring and store agree on the high verdict → ONE mark
	// with the ring's attribution (model + cached + source=judge).
	high := hit.Guard[0]
	if high.Verdict != "high" || high.Source != "judge" || high.Model != "glm-5.3" || !high.Cached {
		t.Errorf("high mark = %+v, want the ring-enriched entry", high)
	}
	if hit.Guard[1].Action != "log" || hit.Guard[1].Source != "audit" || hit.Guard[1].Verdict != "" {
		t.Errorf("classic mark = %+v", hit.Guard[1])
	}
	// The low verdict exists ONLY in the ring — it still reaches the row.
	clean := byID["r-clean"]
	if len(clean.Guard) != 1 || clean.Guard[0].Verdict != "low" || clean.Guard[0].Source != "judge" {
		t.Errorf("r-clean guard = %+v, want the ring-only low verdict", clean.Guard)
	}

	// The detail surface reads the same join (unblock excluded there too).
	direct := service.RequestLogQueries().GuardAnnotations([]string{"r-hit"})
	if len(direct["r-hit"]) != 2 {
		t.Errorf("GuardAnnotations(r-hit) = %+v", direct["r-hit"])
	}
}

// TestRequestLogQueriesWithoutGuardSources: no ring port and audit off → the
// undecorated port, no annotations, summaries unchanged.
func TestRequestLogQueriesWithoutGuardSources(t *testing.T) {
	reqDir := t.TempDir()
	writeGuardJoinRequestLog(t, reqDir,
		requestlog.Record{Ts: "2026-09-14T02:09:12Z", RequestID: "r-hit", CalledModel: "m", Provider: "p", Status: 400},
	)
	home := setTestHome(t)
	service := New(Ports{
		RequestLogDirectory: func() string { return reqDir },
		Config: func() *configdomain.Config {
			return &configdomain.Config{Guard: configdomain.GuardConfig{Audit: false, AuditPath: filepath.Join(home, "logs", "security.log")}}
		},
	})
	queries := service.RequestLogQueries()
	if _, ok := queries.(guardJoinQueries); ok {
		t.Fatal("port decorated without any guard source")
	}
	if got := queries.GuardAnnotations([]string{"r-hit"}); got != nil {
		t.Errorf("GuardAnnotations = %v, want nil on the raw port", got)
	}
	summaries, _, err := queries.SummariesWithFacets(requestlog.Filter{Limit: 5, UsageOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Guard != nil {
		t.Errorf("summaries = %+v, want unannotated rows", summaries)
	}
}

// writeGuardJoinRequestLog seeds one request-log file the directory scan can
// read (same shape as the web-layer read tests).
func writeGuardJoinRequestLog(t *testing.T, dir string, records ...requestlog.Record) {
	t.Helper()
	path := filepath.Join(dir, "requests-20260914-020000.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, record := range records {
		if err := json.NewEncoder(file).Encode(record); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConfigDocument(t *testing.T) {
	path := writeTestConfig(t)
	// HomeDir keeps the effective provider merge hermetic — ConfigDocument
	// resolves providers through the provider.json store, and without the
	// port it would read the machine's real store.
	service := New(Ports{ConfigFile: func() string { return path }, HomeDir: func() string { return t.TempDir() }})

	document, err := service.ConfigDocument()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(document.YAML, "zhipu") {
		t.Errorf("yaml = %q", document.YAML)
	}
	if document.Summary.Listen != "127.0.0.1:8080" || document.Summary.ProviderCount != 1 ||
		document.Summary.RouteCount != 1 {
		t.Errorf("summary = %+v", document.Summary)
	}
	if len(document.ProviderModels["zhipu"]) != 1 || document.ProviderModels["zhipu"][0] != "glm" {
		t.Errorf("provider models = %v", document.ProviderModels)
	}
	targets := document.Routes["glm"]
	if len(targets) != 1 || targets[0].Provider != "zhipu" || targets[0].Model != "glm" || targets[0].Priority != 1 {
		t.Errorf("routes = %v", document.Routes)
	}
	// A config without declared strategies projects an empty (omitted) map.
	if len(document.RouteStrategies) != 0 {
		t.Errorf("route_strategies = %v, want empty", document.RouteStrategies)
	}
	// Settings project the effective log level (loader default) and keep unset
	// scheduling scalars as null pointers so the form can show the code default.
	if document.Settings.LogLevel != "info" {
		t.Errorf("settings log_level = %q, want effective default info", document.Settings.LogLevel)
	}
	if document.Settings.Scheduling.CircuitThreshold != nil {
		t.Errorf("unset circuit_threshold = %v, want nil", *document.Settings.Scheduling.CircuitThreshold)
	}
	if document.Settings.RequestLog.Enabled {
		t.Errorf("settings enabled flags = %+v, want false", document.Settings)
	}
}

// TestConfigDocumentSettings pins the raw scalar projection for the blocks the
// Config tab's settings form edits (empty = key absent, so the form shows the
// code default as a placeholder).
func TestConfigDocumentSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	config := `listen: 127.0.0.1:8080
log_level: debug
log_file: /tmp/mp.log
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.test, models: [glm]}
scheduling:
  circuit_threshold: 5
  circuit_cooldown: 2m
  circuit_persist: 7s
  quality_error_weight: 0
  load_balance_dwell: 45m
request_log:
  enabled: true
  retention: 720h
stats:
  retention: 0
`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	service := New(Ports{ConfigFile: func() string { return path }})
	document, err := service.ConfigDocument()
	if err != nil {
		t.Fatal(err)
	}
	settings := document.Settings
	if settings.LogLevel != "debug" || settings.LogFile != "/tmp/mp.log" {
		t.Errorf("general settings = %+v", settings)
	}
	if settings.Scheduling.CircuitThreshold == nil || *settings.Scheduling.CircuitThreshold != 5 {
		t.Errorf("circuit_threshold = %v", settings.Scheduling.CircuitThreshold)
	}
	if settings.Scheduling.CircuitCooldown != "2m" {
		t.Errorf("circuit_cooldown = %q", settings.Scheduling.CircuitCooldown)
	}
	if settings.Scheduling.CircuitPersist != "7s" {
		t.Errorf("circuit_persist = %q", settings.Scheduling.CircuitPersist)
	}
	if settings.Scheduling.LoadBalanceDwell != "45m" {
		t.Errorf("load_balance_dwell = %q, want \"45m\"", settings.Scheduling.LoadBalanceDwell)
	}
	// An explicit 0 must survive as a non-nil pointer (it disables the signal).
	if settings.Scheduling.QualityErrorWeight == nil || *settings.Scheduling.QualityErrorWeight != 0 {
		t.Errorf("quality_error_weight = %v, want explicit 0", settings.Scheduling.QualityErrorWeight)
	}
	if !settings.RequestLog.Enabled || settings.RequestLog.Retention != "720h" {
		t.Errorf("request_log = %+v", settings.RequestLog)
	}
	if settings.Stats.Retention != "0" {
		t.Errorf("stats retention = %q, want \"0\"", settings.Stats.Retention)
	}
}

func TestConfigDocumentErrors(t *testing.T) {
	service := New(Ports{ConfigFile: func() string { return filepath.Join(t.TempDir(), "missing.yaml") }})
	if _, err := service.ConfigDocument(); err == nil {
		t.Error("missing file must error")
	}

	invalid := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(invalid, []byte("providers: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	service = New(Ports{ConfigFile: func() string { return invalid }})
	if _, err := service.ConfigDocument(); err == nil {
		t.Error("invalid config must error")
	}
}

func TestCurrentConfigFileNilSafety(t *testing.T) {
	var service *Service
	if got := service.currentConfigFile(); got != "" {
		t.Errorf("nil service config file = %q", got)
	}
	if got := New(Ports{}).currentConfigFile(); got != "" {
		t.Errorf("missing ConfigFile port = %q", got)
	}
}

func TestPresetsListsSharedCatalog(t *testing.T) {
	service := New(Ports{})
	catalog := service.Presets()
	if len(catalog) == 0 {
		t.Fatal("preset catalog empty")
	}
	known := false
	for _, preset := range catalog {
		if preset.Name == "zhipu" {
			known = true
		}
	}
	if !known {
		t.Error("preset catalog missing zhipu")
	}
}

// TestTokensExcludesVirtualProviders: guard/attempts/routing and historical fusion rows share the
// (provider, model) key space with upstream usage but are request counters, not
// billable models — they must not appear in /api/tokens (cumulative or windowed).
func TestTokensExcludesVirtualProviders(t *testing.T) {
	service := New(Ports{
		TokenUsage: func() map[obscounters.TokenKey]obscounters.TokenUsage {
			return map[obscounters.TokenKey]obscounters.TokenUsage{
				{Provider: "up", Model: "m"}:             {Input: 1, Requests: 1},
				{Provider: "guard", Model: "ssh"}:        {Requests: 9},
				{Provider: "attempts", Model: "ok"}:      {Requests: 9},
				{Provider: "routing", Model: "decision"}: {Requests: 9},
				{Provider: "fusion", Model: "wf"}:        {Requests: 9},
			}
		},
		TokenUsageRange: func(from, to int64) (map[observestats.Key]observestats.Counters, error) {
			return map[observestats.Key]observestats.Counters{
				{Provider: "up", Model: "m"}:      {Input: 1, TokenRequests: 1},
				{Provider: "guard", Model: "ssh"}: {Requests: 9},
			}, nil
		},
	})
	for _, tc := range []struct {
		name     string
		from, to int64
	}{
		{"cumulative", 0, 0},
		{"windowed", 3600, 0},
	} {
		out, err := service.Tokens(tc.from, tc.to)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 1 || out[0].Provider != "up" {
			t.Errorf("%s tokens = %+v, want only up/m", tc.name, out)
		}
	}
}

// TestAnalyticsExcludesVirtualProviders: the calendar-bucket projection drops
// virtual counter namespaces so they cannot surface as unpriced "models".
func TestAnalyticsExcludesVirtualProviders(t *testing.T) {
	service := New(Ports{
		Analytics: func(from, to int64, provider, model, granularity string) ([]observestats.AnalyticsBucket, error) {
			return []observestats.AnalyticsBucket{
				{Provider: "up", Model: "m", Bucket: 1},
				{Provider: "guard", Model: "ssh", Bucket: 1},
				{Provider: "routing", Model: "decision", Bucket: 1},
			}, nil
		},
	})
	out, err := service.Analytics(appapi.AnalyticsQuery{Granularity: "day"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Provider != "up" {
		t.Errorf("analytics = %+v, want only up/m", out)
	}
}

// writeExplainRequestLog persists one request-log JSONL record for
// SecurityExplain tests (the scan fallback path — index-backed equivalence
// lives in internal/observe/requestlog).
func writeExplainRequestLog(t *testing.T, dir string, record requestlog.Record) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "requests-2026-09-11.log"), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSecurityExplainValidation(t *testing.T) {
	service := New(Ports{LocateGuardHits: func([]byte, string, []string) ([]appapi.SecurityMatch, error) {
		return nil, nil
	}})
	if _, err := service.SecurityExplain("req-1", "drift", []string{"x"}); err == nil {
		t.Error("kind drift: want error")
	}
	if _, err := service.SecurityExplain("", "secret", []string{"x"}); err == nil {
		t.Error("empty request id: want error")
	}
	if _, err := service.SecurityExplain("req-1", "secret", nil); err == nil {
		t.Error("empty names: want error")
	}
}

func TestSecurityExplainUnwiredPortFailsClosed(t *testing.T) {
	if _, err := New(Ports{}).SecurityExplain("req-1", "secret", []string{"openai_api_key"}); err == nil {
		t.Error("nil LocateGuardHits port: want error, not a silently empty analysis")
	}
}

func TestSecurityExplainNoRequestLog(t *testing.T) {
	service := New(Ports{LocateGuardHits: func([]byte, string, []string) ([]appapi.SecurityMatch, error) {
		return nil, nil
	}})
	result, err := service.SecurityExplain("req-1", "secret", []string{"openai_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != appapi.SecurityExplainNoRequestLog {
		t.Errorf("status = %q, want no_request_log", result.Status)
	}
}

func TestSecurityExplainNotFound(t *testing.T) {
	dir := t.TempDir()
	service := New(Ports{
		RequestLogDirectory: func() string { return dir },
		LocateGuardHits: func([]byte, string, []string) ([]appapi.SecurityMatch, error) {
			return nil, nil
		},
	})
	result, err := service.SecurityExplain("req-missing", "secret", []string{"openai_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != appapi.SecurityExplainNotFound {
		t.Errorf("status = %q, want not_found", result.Status)
	}
}

func TestSecurityExplainLocatedMatch(t *testing.T) {
	dir := t.TempDir()
	writeExplainRequestLog(t, dir, requestlog.Record{
		RequestID:   "req-1",
		RequestBody: `{"key":"sk-fixture"}`,
	})
	var gotBody, gotKind string
	var gotNames []string
	service := New(Ports{
		RequestLogDirectory: func() string { return dir },
		LocateGuardHits: func(body []byte, kind string, names []string) ([]appapi.SecurityMatch, error) {
			gotBody, gotKind, gotNames = string(body), kind, names
			return []appapi.SecurityMatch{{Name: "openai_api_key", Located: true, Hit: "sk-…"}}, nil
		},
	})
	result, err := service.SecurityExplain("req-1", "secret", []string{"openai_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != appapi.SecurityExplainOK || len(result.Matches) != 1 || !result.Matches[0].Located {
		t.Errorf("result = %+v, want ok with 1 located match", result)
	}
	if gotBody != `{"key":"sk-fixture"}` || gotKind != "secret" || len(gotNames) != 1 || gotNames[0] != "openai_api_key" {
		t.Errorf("port args = body %q kind %q names %v", gotBody, gotKind, gotNames)
	}
}

func TestSecurityExplainRedactedBody(t *testing.T) {
	dir := t.TempDir()
	writeExplainRequestLog(t, dir, requestlog.Record{
		RequestID:   "req-1",
		RequestBody: `{"key":"[REDACTED]"}`,
	})
	service := New(Ports{
		RequestLogDirectory: func() string { return dir },
		LocateGuardHits: func(body []byte, kind string, names []string) ([]appapi.SecurityMatch, error) {
			return []appapi.SecurityMatch{{Name: "openai_api_key", Located: false}}, nil
		},
	})
	result, err := service.SecurityExplain("req-1", "secret", []string{"openai_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != appapi.SecurityExplainRedacted {
		t.Errorf("status = %q, want redacted", result.Status)
	}
}

func TestSecurityExplainCrossRequest(t *testing.T) {
	dir := t.TempDir()
	writeExplainRequestLog(t, dir, requestlog.Record{
		RequestID:   "req-1",
		RequestBody: `{"text":"nothing here"}`,
	})
	service := New(Ports{
		RequestLogDirectory: func() string { return dir },
		LocateGuardHits: func(body []byte, kind string, names []string) ([]appapi.SecurityMatch, error) {
			return []appapi.SecurityMatch{{Name: "known_secret_fragmented", Located: false}}, nil
		},
	})
	result, err := service.SecurityExplain("req-1", "secret", []string{"known_secret_fragmented"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != appapi.SecurityExplainCrossRequest {
		t.Errorf("status = %q, want cross_request", result.Status)
	}
}

// TestAnalyticsAgentFilterReroutesModelDimension: by=model with a non-empty
// agent must still narrow (through agent_buckets — the only table carrying
// the agent dimension), with Agent cleared so the series keys stay
// provider+model; by=agent keeps the agent label.
func TestAnalyticsAgentFilterReroutesModelDimension(t *testing.T) {
	var agentArg string
	service := New(Ports{
		AnalyticsAgents: func(from, to int64, agent, provider, model, granularity string) ([]observestats.AnalyticsBucket, error) {
			agentArg = agent
			return []observestats.AnalyticsBucket{
				{Agent: agent, Provider: "p", Model: "m", Bucket: 1, Requests: 2},
			}, nil
		},
		Analytics: func(from, to int64, provider, model, granularity string) ([]observestats.AnalyticsBucket, error) {
			t.Error("by=model+agent must not read minute_buckets")
			return nil, nil
		},
	})
	out, err := service.Analytics(appapi.AnalyticsQuery{Granularity: "day", By: "model", Agent: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if agentArg != "codex" {
		t.Errorf("agent forwarded = %q, want codex", agentArg)
	}
	if len(out) != 1 || out[0].Agent != "" || out[0].Requests != 2 {
		t.Fatalf("model-dimension buckets = %+v, want agent cleared", out)
	}

	byAgent, err := service.Analytics(appapi.AnalyticsQuery{Granularity: "day", By: "agent", Agent: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if len(byAgent) != 1 || byAgent[0].Agent != "codex" {
		t.Fatalf("agent-dimension buckets = %+v, want agent kept", byAgent)
	}
}

// TestAnalyticsAgentNamesPassThrough: the facet passes provider/model only
// (the agent filter is deliberately ignored) and a missing port behaves
// like a disabled store (empty, non-nil).
func TestAnalyticsAgentNamesPassThrough(t *testing.T) {
	var nameArgs [4]int64
	service := New(Ports{
		AnalyticsAgentNames: func(from, to int64, provider, model string) []string {
			nameArgs = [4]int64{from, to, int64(len(provider)), int64(len(model))}
			return []string{"codex"}
		},
	})
	names := service.AnalyticsAgentNames(appapi.AnalyticsQuery{From: 1, To: 2, Provider: "p", Model: "m"})
	if len(names) != 1 || names[0] != "codex" || nameArgs != [4]int64{1, 2, 1, 1} {
		t.Fatalf("agent names = %v (args %v)", names, nameArgs)
	}
	bare := New(Ports{})
	if names := bare.AnalyticsAgentNames(appapi.AnalyticsQuery{}); names == nil || len(names) != 0 {
		t.Errorf("nil-port agent names = %v; want empty non-nil", names)
	}
}

// The Security result carries the SERVER-side verdict aggregation (the KPI
// tiles' source): counts follow the query window, cover the whole store (not
// the returned page), and low rides the adjudication stats port because
// lows never enter the queryable store.
func TestSecurityCountsAggregation(t *testing.T) {
	home := setTestHome(t)
	auditPath := filepath.Join(home, "logs", "security.log")
	if err := os.MkdirAll(filepath.Dir(auditPath), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := []seclog.Record{
		{Ts: 1000, Kind: "secret", Names: []string{"api-key"}, Action: "log", Verdict: "high"},
		{Ts: 2000, Kind: "secret", Names: []string{"api-key"}, Action: "log", Verdict: "high"},
		{Ts: 3000, Kind: "path", Names: []string{"ssh"}, Action: "log", Verdict: "medium"},
		{Ts: 4000, Kind: "secret", Names: []string{"api-key"}, Action: "log", Verdict: "error"},
		{Ts: 5000, Kind: "secret", Names: []string{"api-key"}, Action: "log"}, // classic, no verdict
	}
	for i := range seed {
		if err := seclog.AppendSync(filepath.Dir(auditPath), &seed[i]); err != nil {
			t.Fatal(err)
		}
	}

	stats := appapi.SecurityAdjudicationStats{LowVerdicts: 42}
	service := New(Ports{
		Config: func() *configdomain.Config {
			return &configdomain.Config{Guard: configdomain.GuardConfig{Audit: true, AuditPath: auditPath}}
		},
		AdjudicationStats: func() appapi.SecurityAdjudicationStats { return stats },
	})

	// Full window: high=2, medium=1, error=1, skipped=0, low from the port.
	// The page limit (1) must NOT truncate the aggregation.
	result, err := service.Security(appapi.SecurityQuery{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if result.Counts == nil {
		t.Fatal("no counts in result")
	}
	c := result.Counts
	if c.High != 2 || c.Medium != 1 || c.Error != 1 || c.Skipped != 0 || c.Low != 42 {
		t.Errorf("counts = %+v, want high=2 medium=1 error=1 skipped=0 low=42", c)
	}
	if len(result.Records) != 1 {
		t.Errorf("records = %d, want the limited page", len(result.Records))
	}

	// The window narrows server-side: From=3500 drops the two highs.
	narrow, err := service.Security(appapi.SecurityQuery{From: 3500})
	if err != nil {
		t.Fatal(err)
	}
	if nc := narrow.Counts; nc.High != 0 || nc.Error != 1 {
		t.Errorf("narrow counts = %+v, want high=0 error=1", nc)
	}
}

// TestDashboardCredentialAlerts pins the /api/status credential_alerts
// projection: only banner-class credential failures (session-expired / auth)
// surface, sorted by key; not-logged-in (deliberate setup state) and
// non-credential sync failures (network blip) stay off the banner, and a
// tracker with no failures projects an empty slice (recovery self-clears).
// A gateway refusal is a non-credential failure too: the gateway's security
// policy refusing the network path (2026-11-26, after a network switch) used
// to read as "http 403" → auth, and the banner sent the operator to re-login
// to an account whose key was fine. The sync failure itself is still
// recorded; only the credential reading of it is gone.
func TestDashboardCredentialAlerts(t *testing.T) {
	now := time.Date(2026, 11, 11, 10, 38, 30, 0, time.UTC)
	state := DashboardState{
		Listen: "127.0.0.1:8080",
		Runtime: runtimestate.DashboardSnapshot{
			Providers: map[string]runtimestate.ProviderStatus{
				"aqp#acc1": {CircuitState: "closed", Available: true},
			},
		},
		QuotaEnabled: true,
		StartedAt:    now.Add(-time.Minute),
		Schedule:     []byte(`{"models":{}}`),
		QuotaSyncErrs: map[string]runtimestate.QuotaSyncError{
			"aqp#acc1":  {Err: "session expired (HTTP 401): Session expired - re-login: `model-proxy login aqp`", At: now},
			"zkey#acc2": {Err: "auth: mint key rejected: HTTP 401: unauthorized", At: now.Add(-time.Minute)},
			"bkey#acc3": {Err: "not logged in", At: now},
			"ckey":      {Err: "dial tcp: connection refused", At: now},
			// Live shape of the gateway's stock refusal page (serve.log
			// 2026-11-26): flattened, cut inside the server banner.
			"waf#acc4": {Err: "monthly usage HTTP 403: <html> <head><title>403 Forbidden</title></head> <body> <center><h1>403 Forbidden</h1></center> <hr><center>nginx</cente...", At: now},
		},
	}
	service := New(Ports{DashboardState: func(time.Time) DashboardState { return state }})

	dashboard := service.Dashboard(now)
	alerts := dashboard.CredentialAlerts

	if len(alerts) != 2 {
		t.Fatalf("alerts = %+v, want exactly the session-expired and auth entries — a gateway refusal is not a credential problem", alerts)
	}
	if alerts[0].Key != "aqp#acc1" || alerts[0].Class != "session-expired" ||
		!strings.Contains(alerts[0].Err, "Session expired") || alerts[0].Since != now.Unix() {
		t.Errorf("alerts[0] = %+v, want aqp#acc1 session-expired with err+since", alerts[0])
	}
	if alerts[1].Key != "zkey#acc2" || alerts[1].Class != "auth" {
		t.Errorf("alerts[1] = %+v, want zkey#acc2 auth (sorted after aqp)", alerts[1])
	}
	for _, a := range alerts {
		if a.Class == "not-logged-in" {
			t.Errorf("alerts = %+v, not-logged-in must not banner", alerts)
		}
	}

	// Recovery: no recorded sync failures → empty projection, never nil-map
	// undefined behavior.
	state.QuotaSyncErrs = nil
	if got := service.Dashboard(now).CredentialAlerts; len(got) != 0 {
		t.Errorf("recovered alerts = %+v, want empty", got)
	}
}

// TestDashboardForwardCredentialDenials pins the forwarding-path source of
// the credential surfaces. The quota poll never records a lapsed step-plan
// subscription or a revoked console-only key (a console-only Quota() always
// succeeds; a polled one's sync neither raises nor clears a denial), so the
// account attributions the executor proves arrive as runtime
// CredentialDenials: each one raises a banner alert and attaches a `denial`
// to the account's quota entry (what the Accounts pill reads). When the poll
// ALSO reports a banner-class failure for the same account, the poll's record
// wins — it carries the provider's own error text — while a non-banner sync
// failure (network blip) does not hide the denial. The account's next success
// removes the runtime record, so both projections self-clear.
func TestDashboardForwardCredentialDenials(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 34, 49, 0, time.UTC)
	const lapsed = `{"error":{"message":"you have no active step plan subscription","type":"request_params_invalid"}}`
	state := DashboardState{
		Listen:       "127.0.0.1:8080",
		QuotaEnabled: true,
		StartedAt:    now.Add(-time.Minute),
		Schedule:     []byte(`{"models":{}}`),
		Runtime: runtimestate.DashboardSnapshot{
			Quotas: map[string]*provider.QuotaSnapshot{
				"step-plan#blip":   {Billing: provider.BillingUnknown},
				"step-plan#both":   {Billing: provider.BillingUnknown},
				"step-plan#fresh":  {Billing: provider.BillingUnknown},
				"step-plan#lapsed": {Billing: provider.BillingUnknown},
			},
			CredentialDenials: map[string]runtimestate.CredentialDenial{
				"step-plan#blip":   {Class: "auth", Err: "Invalid API key", Since: now.Add(-time.Minute)},
				"step-plan#both":   {Class: "auth", Err: "Invalid API key", Since: now},
				"step-plan#lapsed": {Class: "plan-inactive", Err: lapsed, Since: now},
			},
		},
		QuotaSyncErrs: map[string]runtimestate.QuotaSyncError{
			"step-plan#blip": {Err: "dial tcp: connection refused", At: now},
			"step-plan#both": {Err: "session expired (HTTP 401): Session expired", At: now},
		},
	}
	service := New(Ports{DashboardState: func(time.Time) DashboardState { return state }})

	dashboard := service.Dashboard(now)

	wantAlerts := []appapi.CredentialAlert{
		{Key: "step-plan#blip", Class: "auth", Err: "Invalid API key", Since: now.Add(-time.Minute).Unix()},
		{Key: "step-plan#both", Class: "session-expired", Err: "session expired (HTTP 401): Session expired", Since: now.Unix()},
		{Key: "step-plan#lapsed", Class: "plan-inactive", Err: lapsed, Since: now.Unix()},
	}
	if !reflect.DeepEqual(dashboard.CredentialAlerts, wantAlerts) {
		t.Fatalf("alerts = %+v\nwant  %+v", dashboard.CredentialAlerts, wantAlerts)
	}

	// The Accounts pill reads the per-account projection — asserted on the
	// wire shape, which is what the UI consumes.
	raw, err := json.Marshal(dashboard.Quota)
	if err != nil {
		t.Fatalf("marshal quota: %v", err)
	}
	var quota map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &quota); err != nil {
		t.Fatalf("unmarshal quota: %v", err)
	}
	wantDenials := map[string]appapi.CredentialDenial{
		"step-plan#blip":   {Class: "auth", Err: "Invalid API key", Since: now.Add(-time.Minute).Unix()},
		"step-plan#both":   {Class: "auth", Err: "Invalid API key", Since: now.Unix()},
		"step-plan#lapsed": {Class: "plan-inactive", Err: lapsed, Since: now.Unix()},
	}
	for key, want := range wantDenials {
		entry := quota[key]
		rawDenial, present := entry["denial"]
		if !present {
			t.Errorf("quota[%s] carries no denial, want %+v", key, want)
			continue
		}
		var got appapi.CredentialDenial
		if err := json.Unmarshal(rawDenial, &got); err != nil || got != want {
			t.Errorf("quota[%s].denial = %s, want %+v", key, rawDenial, want)
		}
		// A denial alone must not dress the entry up as a failed sync: the
		// step-plan poll succeeds, and the pill would say "Sync error".
		if _, has := entry["SyncErr"]; has && key != "step-plan#blip" && key != "step-plan#both" {
			t.Errorf("quota[%s] carries SyncErr without a failed sync", key)
		}
	}
	if _, present := quota["step-plan#fresh"]["denial"]; present {
		t.Errorf("quota[step-plan#fresh] carries a denial, want the plain snapshot shape")
	}

	// Recovery: the account's next success drops the runtime record; the
	// poll-only alerts remain exactly as before.
	state.Runtime.CredentialDenials = nil
	recovered := service.Dashboard(now)
	wantAlerts = []appapi.CredentialAlert{
		{Key: "step-plan#both", Class: "session-expired", Err: "session expired (HTTP 401): Session expired", Since: now.Unix()},
	}
	if !reflect.DeepEqual(recovered.CredentialAlerts, wantAlerts) {
		t.Fatalf("recovered alerts = %+v, want %+v", recovered.CredentialAlerts, wantAlerts)
	}
	raw, _ = json.Marshal(recovered.Quota)
	_ = json.Unmarshal(raw, &quota)
	for key := range wantDenials {
		if _, present := quota[key]["denial"]; present {
			t.Errorf("quota[%s] still carries a denial after recovery", key)
		}
	}
}
