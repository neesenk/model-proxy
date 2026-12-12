package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newStepPlanForTest(t *testing.T, cfg *Config) *StepPlanProvider {
	t.Helper()
	if cfg == nil {
		cfg = &Config{}
	}
	if cfg.BoundAPIKey == "" {
		cfg.BoundAPIKey = "sk-step-testkey1234567890"
	}
	cfg.ProviderID = "step-plan"
	p, err := New(cfg, "step-plan")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*StepPlanProvider)
}

func TestStepPlan_AuthHeaders_DualWrite(t *testing.T) {
	p := newStepPlanForTest(t, nil)
	req := httptest.NewRequest(http.MethodGet, "https://x/v1/models", nil)
	if err := p.AuthHeaders(req); err != nil {
		t.Fatalf("AuthHeaders: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer sk-step-testkey1234567890" {
		t.Errorf("Authorization = %q, want Bearer <key>", got)
	}
	if got := req.Header.Get("x-api-key"); got != "sk-step-testkey1234567890" {
		t.Errorf("x-api-key = %q, want <key> (dual-write for the Anthropic gateway)", got)
	}
}

func TestStepPlan_FetchModels(t *testing.T) {
	assertFetchModelsList(t, "",
		`{"data":[{"id":"step-5-preview"},{"id":"step-3.7-flash"},{"id":"step-router-v1"}]}`,
		[]string{"step-5-preview", "step-3.7-flash", "step-router-v1"},
		func(url string) Provider { return newStepPlanForTest(t, &Config{OpenAIBaseURL: url}) },
	)
}

func TestStepPlan_FetchModels_ErrorOnNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"code":"invalid_api_key","message":"invalid api key"}`))
	}))
	defer srv.Close()
	p := newStepPlanForTest(t, &Config{OpenAIBaseURL: srv.URL})
	if _, err := p.FetchModels(context.Background()); err == nil {
		t.Error("FetchModels on 401 returned nil error; want error so caller falls back to config models")
	}
}

func TestStepPlan_Quota_FetchesOfficialUsage(t *testing.T) {
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/step_plan/v1/usage" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-step-testkey1234567890" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q", got)
		}
		_, _ = w.Write([]byte(stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"1600000000","remaining":"983000000","resets_at_ms":null,"expires_at_ms":1769875200000}]`)))
	}))
	defer srv.Close()
	p := newStepPlanForTest(t, &Config{OpenAIBaseURL: srv.URL + "/step_plan/v1"})
	s, err := p.Quota()
	if err != nil || s.Err != "" || s.Billing != BillingPlan || s.RemainingPct != 0.614375 {
		t.Fatalf("Quota = %+v, err=%v", s, err)
	}
	// The verdict must survive the real HTTP path: the body says
	// allowed=true, so Allowed is a non-nil pointer to true (never
	// "unreported").
	if s.Allowed == nil {
		t.Fatal("Allowed = nil, want the body's allowed=true carried through the real Quota() HTTP path")
	}
	if !*s.Allowed {
		t.Fatalf("Allowed = false, want true (the body says allowed=true)")
	}
	if !strings.Contains(strings.Join(s.Notes, "\n"), stepPlanConsoleURL) {
		t.Fatalf("console supplement missing: %q", s.Notes)
	}
}

// `usage step-plan` renders the live official measurement (plan, the Credit
// window, the usage notes) instead of a console-only notice; when the live
// fetch fails it falls back to the failure reason, the console link and the
// config models — and never returns an error to the CLI.
func TestStepPlanUsage_SuccessAndFailureFallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"1600000000","remaining":"983000000","resets_at_ms":null,"expires_at_ms":1769875200000}]`)))
	}))
	defer srv.Close()
	p := newStepPlanForTest(t, &Config{UsageURL: srv.URL, Models: []string{"step-5-preview"}})
	out := captureStdoutProvider(func() {
		if err := p.Usage(); err != nil {
			t.Fatalf("Usage: %v", err)
		}
	})
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	for _, want := range []string{"Token-Plus", "Step Plan Credit", "38.6% used", stepPlanConsoleURL} {
		if !strings.Contains(out, want) {
			t.Errorf("usage output missing %q:\n%s", want, out)
		}
	}

	failed := newStepPlanForTest(t, &Config{UsageURL: deadURL, Models: []string{"step-5-preview"}})
	fallback := captureStdoutProvider(func() {
		if err := failed.Usage(); err != nil {
			t.Fatalf("Usage fallback: %v", err)
		}
	})
	for _, want := range []string{"Usage:", stepPlanConsoleURL, "step-5-preview"} {
		if !strings.Contains(fallback, want) {
			t.Errorf("fallback output missing %q:\n%s", want, fallback)
		}
	}
}

// The fallback is the live fetch's own failure, spelled out: `usage` must say
// WHY there is no measurement — the same sync error the poll would record —
// rather than a bare "unavailable", and the reason proves the official
// endpoint was actually asked (exactly one request; Usage never retries).
func TestStepPlanUsage_FallbackShowsFetchFailureReason(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	p := newStepPlanForTest(t, &Config{UsageURL: srv.URL, Models: []string{"step-5-preview"}})
	var usageErr error
	out := captureStdoutProvider(func() { usageErr = p.Usage() })
	if usageErr != nil {
		t.Fatalf("Usage: %v", usageErr)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("usage endpoint hits = %d, want exactly 1 (one live fetch, no retry)", got)
	}
	// The label is padded by hand in Usage() and the Printf adds one separating
	// space: "Usage:" + 7 spaces, then the red "(<reason>)".
	for _, want := range []string{"Usage:" + strings.Repeat(" ", 7) + "(HTTP 503)\n", stepPlanConsoleURL, "step-5-preview"} {
		if !strings.Contains(out, want) {
			t.Errorf("fallback output missing %q:\n%s", want, out)
		}
	}
}

// A measured denial is a successful measurement, not a failure: the CLI shows
// the true Credit budget beside the eligibility note — never the failure
// fallback, and never a budget zeroed or hidden by the denial. With no Credit
// buckets at all the notes are the whole reading and must still render.
func TestStepPlanUsage_DeniedShowsEligibilityBesideTrueBudget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Now()
	cases := map[string]struct {
		buckets string
		want    []string
	}{
		"budget left": {
			buckets: `[{"type":"subscription","total":"1600000000","remaining":"983000000","resets_at_ms":null,"expires_at_ms":1769875200000}]`,
			want: []string{
				"Plan:" + strings.Repeat(" ", 8) + "Token-Plus",
				"Step Plan Credit", "38.6% used",
				"617000000 used / 1600000000 total (983000000 remaining)",
				"Call eligibility: upstream reports calls are not allowed",
				stepPlanConsoleURL,
			},
		},
		"no credit buckets": {
			buckets: `[]`,
			want:    []string{"Plan:" + strings.Repeat(" ", 8) + "Token-Plus", "Call eligibility: upstream reports calls are not allowed", stepPlanConsoleURL},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(stepPlanUsageBody(now.UnixMilli(), false, tc.buckets)))
			}))
			defer srv.Close()
			p := newStepPlanForTest(t, &Config{UsageURL: srv.URL, Models: []string{"step-5-preview"}})
			var usageErr error
			out := captureStdoutProvider(func() { usageErr = p.Usage() })
			if usageErr != nil {
				t.Fatalf("Usage: %v", usageErr)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("usage output missing %q:\n%s", want, out)
				}
			}
			// The config-model list is printed by the failure fallback only.
			if strings.Contains(out, "models (from config)") {
				t.Errorf("a measured denial rendered the failure fallback:\n%s", out)
			}
		})
	}
}

func TestStepPlan_Quota_HTTPFailuresAreSyncErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"message":"rejected"}}`))
			}))
			defer srv.Close()
			p := newStepPlanForTest(t, &Config{UsageURL: srv.URL})
			s, err := p.Quota()
			if err != nil || s.Billing != BillingUnknown || !strings.Contains(s.Err, fmt.Sprintf("HTTP %d", status)) {
				t.Fatalf("Quota = %+v, err=%v", s, err)
			}
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				if !strings.Contains(s.Err, "check API key") {
					t.Fatalf("auth hint missing: %q", s.Err)
				}
			}
		})
	}
}

func TestStepPlan_Quota_BoundKeyIsolation(t *testing.T) {
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remaining := "25"
		if r.Header.Get("Authorization") == "Bearer BOUND-B" {
			remaining = "75"
		}
		body := stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"100","remaining":"`+remaining+`"}]`)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		key  string
		want float64
	}{{"BOUND-A", 0.25}, {"BOUND-B", 0.75}} {
		p := newStepPlanForTest(t, &Config{BoundAPIKey: tc.key, OpenAIBaseURL: srv.URL})
		s, err := p.Quota()
		if err != nil || s.RemainingPct != tc.want {
			t.Fatalf("key %s: snapshot=%+v err=%v", tc.key, s, err)
		}
		// The verdict must survive the real HTTP path for either bound key:
		// the body says allowed=true, so Allowed is a non-nil pointer to true.
		if s.Allowed == nil {
			t.Fatalf("key %s: Allowed = nil, want the body's allowed=true carried through the real Quota() HTTP path", tc.key)
		}
		if !*s.Allowed {
			t.Fatalf("key %s: Allowed = false, want true (the body says allowed=true)", tc.key)
		}
	}
}

// Without usage_url or openai_base_url there is no endpoint to query: the
// result is a BillingUnknown sync error (the Quota() contract — never a
// non-nil error), not a request to a guessed host.
func TestStepPlan_Quota_NoURLIsSyncErrorWithoutRequest(t *testing.T) {
	p := newStepPlanForTest(t, &Config{})
	s, err := p.Quota()
	if err != nil || s == nil || s.Billing != BillingUnknown || s.Err != "openai_base_url not set" {
		t.Fatalf("Quota = %+v, err=%v, want BillingUnknown with Err \"openai_base_url not set\"", s, err)
	}
}

// Auth is resolved before any request leaves: an instance without a key
// reports the exact not-logged-in hint as a sync error and never calls the
// endpoint.
func TestStepPlan_Quota_NotLoggedIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("usage request must not be sent without a key")
	}))
	defer srv.Close()
	p := &StepPlanProvider{ApiKeyBase: &ApiKeyBase{}, cfg: &Config{UsageURL: srv.URL}}
	s, err := p.Quota()
	const wantErr = "not logged in; run `model-proxy login` for this provider"
	if err != nil || s == nil || s.Billing != BillingUnknown || s.Err != wantErr {
		t.Fatalf("Quota = %+v err=%v, want BillingUnknown with Err %q", s, err, wantErr)
	}
}

// A transport failure (dead endpoint) must not break the Quota() contract:
// the failure rides on a BillingUnknown snapshot so the poll stays alive and
// the manager keeps its last-known-good snapshot.
func TestStepPlan_Quota_TransportFailureIsSyncError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := srv.URL
	srv.Close()
	p := newStepPlanForTest(t, &Config{UsageURL: deadURL})
	s, err := p.Quota()
	if err != nil || s == nil || s.Billing != BillingUnknown || s.Err == "" {
		t.Fatalf("Quota = %+v, err=%v, want BillingUnknown with a non-empty sync error", s, err)
	}
}

// A 200 whose body is not a schema-1 measurement becomes a BillingUnknown sync
// error "not step-plan usage format: <reason>: <evidence>" — never a non-nil
// error, never a raw response dump: the evidence is the shared bounded,
// single-line body snippet ("empty body" for a 200 without content). The
// 2026-11-18 lesson: a gateway page in a sync error must not spill as
// unprefixed log lines.
func TestStepPlan_Quota_ParseFailuresAreSyncErrors(t *testing.T) {
	now := time.Now()
	plain := stepPlanUsageBody(now.UnixMilli(), true, `[]`)
	page := strings.Repeat("<html>\r\n<body>gateway maintenance page</body>\r\n", 15)
	cases := map[string]struct {
		body string
		// Err must start with "<prefix><reason>: <evidence>".
		reason   string
		evidence string
	}{
		"empty body":   {body: "", reason: "decode response: EOF", evidence: "empty body"},
		"foreign json": {body: `{"object":"list"}`, reason: "unsupported schema_version 0", evidence: `{"object":"list"}`},
		// The page's \r\n runs reach the error collapsed.
		"gateway html page":   {body: page, reason: "decode response: invalid character '<' looking for beginning of value", evidence: "<html> <body>gateway maintenance pag"},
		"unknown schema":      {body: strings.Replace(plain, `"schema_version":1`, `"schema_version":2`, 1), reason: "unsupported schema_version 2", evidence: `{"schema_version":2,"observed_at_ms":`},
		"unknown quota state": {body: strings.Replace(plain, `"state":"known","allowed"`, `"state":"unknown","allowed"`, 1), reason: `quota.state "unknown" is not a measurement`, evidence: `{"schema_version":1,"observed_at_ms":`},
		"missing allowed":     {body: strings.Replace(plain, `"allowed":true,`, ``, 1), reason: "quota.allowed is required", evidence: `{"schema_version":1,"observed_at_ms":`},
		"invalid credit":      {body: stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"100.5","remaining":"50"}]`), reason: `credit_buckets[0].total: "100.5" is not a decimal integer`, evidence: `{"schema_version":1,"observed_at_ms":`},
	}
	const prefix = "not step-plan usage format: "
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			p := newStepPlanForTest(t, &Config{UsageURL: srv.URL})
			s, err := p.Quota()
			if err != nil || s == nil || s.Billing != BillingUnknown {
				t.Fatalf("Quota = %+v, err=%v, want a BillingUnknown snapshot and nil error", s, err)
			}
			if want := prefix + tc.reason + ": " + tc.evidence; !strings.HasPrefix(s.Err, want) {
				t.Fatalf("Err = %q, want it to start with %q", s.Err, want)
			}
			if strings.ContainsAny(s.Err, "\r\n") {
				t.Errorf("Err must stay single-line: %q", s.Err)
			}
			if len(tc.body) <= 120 {
				// A short body is the whole evidence: nothing else may be appended.
				if want := prefix + tc.reason + ": " + tc.evidence; s.Err != want {
					t.Errorf("Err = %q, want exactly %q", s.Err, want)
				}
			} else if len(s.Err) > 512 {
				t.Errorf("Err must stay bounded (body is %d bytes), got %d bytes: %q", len(tc.body), len(s.Err), s.Err)
			}
		})
	}
}

// stepPlanSeenRequest is what the fake proxy observed of the /usage call.
type stepPlanSeenRequest struct {
	method, absoluteURL, accept, custom, authorization string
}

// The derived endpoint keeps the configured request shape: a trailing slash on
// openai_base_url is normalized, configured headers override the defaults, and
// providers.<name>.proxy_url carries the call (an explicit proxy applies to
// loopback too) with the bound key intact.
func TestStepPlan_Quota_FetchShapeHonorsConfigHeadersAndProviderProxy(t *testing.T) {
	now := time.Now()
	var directHits atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		_, _ = io.WriteString(w, stepPlanUsageBody(now.UnixMilli(), true, `[]`))
	}))
	defer direct.Close()

	seen := make(chan stepPlanSeenRequest, 4)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- stepPlanSeenRequest{
			method:        r.Method,
			absoluteURL:   r.URL.String(),
			accept:        r.Header.Get("Accept"),
			custom:        r.Header.Get("X-Custom"),
			authorization: r.Header.Get("Authorization"),
		}
		_, _ = io.WriteString(w, stepPlanUsageBody(now.UnixMilli(), true, `[{"type":"subscription","total":"100","remaining":"25"}]`))
	}))
	defer proxy.Close()

	p := newStepPlanForTest(t, &Config{
		OpenAIBaseURL: direct.URL + "/step_plan/v1/",
		ProxyURL:      proxy.URL,
		Headers:       map[string]string{"Accept": "application/vnd.step+json", "X-Custom": "cfg"},
	})
	s, err := p.Quota()
	if err != nil || s.Err != "" || s.Billing != BillingPlan || s.RemainingPct != 0.25 {
		t.Fatalf("Quota = %+v, err=%v, want the proxied plan snapshot", s, err)
	}
	if got := directHits.Load(); got != 0 {
		t.Errorf("direct endpoint hits = %d, want 0 (the call must go through providers.<name>.proxy_url)", got)
	}
	// Never block on a regression that lost the proxied request: fail instead
	// of waiting for a record that will not come.
	var got stepPlanSeenRequest
	select {
	case got = <-seen:
	default:
		t.Fatal("the proxy recorded no request")
	}
	want := stepPlanSeenRequest{
		method:        http.MethodGet,
		absoluteURL:   direct.URL + "/step_plan/v1/usage",
		accept:        "application/vnd.step+json",
		custom:        "cfg",
		authorization: "Bearer sk-step-testkey1234567890",
	}
	if got != want {
		t.Errorf("request seen by the proxy = %+v, want %+v", got, want)
	}
}

func TestStepPlan_ProbeRequest_Anthropic(t *testing.T) {
	p := newStepPlanForTest(t, nil)
	pr := p.ProbeRequest("step-5-preview")
	if pr.Path != "/v1/messages" {
		t.Errorf("ProbeRequest.Path = %q, want /v1/messages (anthropic base is the probe base)", pr.Path)
	}
	if pr.Method != http.MethodPost {
		t.Errorf("ProbeRequest.Method = %q, want POST", pr.Method)
	}
	if !strings.Contains(string(pr.Body), "step-5-preview") {
		t.Errorf("ProbeRequest.Body %q missing model id", pr.Body)
	}
}

func TestStepPlan_ExtraHeaders_AnthropicVersion(t *testing.T) {
	p := newStepPlanForTest(t, nil)
	req := httptest.NewRequest(http.MethodPost, "https://x/v1/messages", nil)
	p.ExtraHeaders(req, nil, "", "/v1/messages")
	if got := req.Header.Get("anthropic-version"); got != "2023-06-01" {
		t.Errorf("anthropic-version = %q, want 2023-06-01", got)
	}
}

func TestStepPlan_RewriteRequest_Passthrough(t *testing.T) {
	p := newStepPlanForTest(t, nil)
	url, body := p.RewriteRequest("https://api.stepfun.com/step_plan/v1/messages", []byte(`{"model":"step-5-preview"}`), "/v1/messages")
	if url != "https://api.stepfun.com/step_plan/v1/messages" {
		t.Errorf("RewriteRequest url = %q, want unchanged", url)
	}
	if string(body) != `{"model":"step-5-preview"}` {
		t.Errorf("RewriteRequest body = %q, want unchanged passthrough", body)
	}
}
