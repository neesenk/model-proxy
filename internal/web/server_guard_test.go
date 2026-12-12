package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"model-proxy/internal/webauth"
)

func guardRequest(t *testing.T, method, path, origin, host string) *httptest.ResponseRecorder {
	t.Helper()
	server := newCommandTestServer(t, &commandFake{})
	request := httptest.NewRequest(method, path, strings.NewReader("{}"))
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if host != "" {
		request.Host = host
	}
	recorder := httptest.NewRecorder()
	serveWebRequest(server, recorder, request)
	return recorder
}

// Regression: the admin API is unauthenticated by design, so it must not be
// reachable from BROWSER context other than the UI's own origin. A page on
// evil.com can fire a CORS simple request (text/plain body, no preflight) at
// every mutation endpoint, and DNS rebinding can read GET /api/config — which
// answers with the verbatim YAML including static provider keys.
func TestGuardBlocksCrossOriginBrowserRequests(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		if got := guardRequest(t, method, "/api/config", "http://evil.example", "127.0.0.1:8123").Code; got != http.StatusForbidden {
			t.Errorf("%s cross-origin: status=%d, want 403", method, got)
		}
	}
	// "null" Origin (sandboxed frames) is cross-origin too.
	if got := guardRequest(t, http.MethodPost, "/api/pin", "null", "127.0.0.1:8123").Code; got != http.StatusForbidden {
		t.Errorf("null origin: status=%d, want 403", got)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	request.Host = "127.0.0.1:8123"
	recorder := httptest.NewRecorder()
	serveWebRequest(newCommandTestServer(t, &commandFake{}), recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Errorf("Sec-Fetch-Site cross-site without Origin: status=%d, want 403", recorder.Code)
	}
}

func TestGuardBlocksDNSRebinding(t *testing.T) {
	// Rebinding makes the page same-origin from the browser's view (Origin ==
	// Host), so ONLY the loopback Host check stops it.
	if got := guardRequest(t, http.MethodGet, "/api/config", "http://attacker.rebound:8123", "attacker.rebound:8123").Code; got != http.StatusForbidden {
		t.Errorf("rebinding: status=%d, want 403", got)
	}
}

func TestGuardAllowsSameOriginBrowserAndPlainClients(t *testing.T) {
	// Same-origin browser fetch: Origin matches the loopback Host. Assert the
	// exact 200 — `!= 403` would also pass a 500 from a broken handler.
	if got := guardRequest(t, http.MethodGet, "/api/config", "http://127.0.0.1:8123", "127.0.0.1:8123").Code; got != http.StatusOK {
		t.Errorf("same-origin browser request = %d, want 200", got)
	}
	if got := guardRequest(t, http.MethodGet, "/api/config", "http://localhost:8123", "localhost:8123").Code; got != http.StatusOK {
		t.Errorf("localhost same-origin request = %d, want 200", got)
	}
	if got := guardRequest(t, http.MethodGet, "/api/config", "http://[::1]:8123", "[::1]:8123").Code; got != http.StatusOK {
		t.Errorf("ipv6 loopback same-origin request = %d, want 200", got)
	}
	// CLI/curl (no Origin, no Sec-Fetch-Site) with an arbitrary Host: the
	// daemonctl client and scripts address the port directly.
	if got := guardRequest(t, http.MethodGet, "/api/config", "", "").Code; got != http.StatusOK {
		t.Errorf("plain client request = %d, want 200", got)
	}
}

func TestGuardServesUIDenyListing(t *testing.T) {
	// The static UI must not be reachable through a rebound domain either.
	request := httptest.NewRequest(http.MethodGet, "/ui/", nil)
	request.Header.Set("Origin", "http://attacker.rebound:8123")
	request.Host = "attacker.rebound:8123"
	recorder := httptest.NewRecorder()
	serveWebRequest(newCommandTestServer(t, &commandFake{}), recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Errorf("ui via rebinding: status=%d, want 403", recorder.Code)
	}
}

// GuardForwardBrowserOrigin: the quota-spending forward surface (/v1/*, /mcp/*)
// carries no credential on the default loopback deployment, so a cross-site
// page's CORS simple request must not spend subscription quota, and DNS
// rebinding must not ride a non-loopback Host.
func TestGuardForwardBrowserOrigin(t *testing.T) {
	pass := func(name string, request *http.Request, keyAuthEnabled bool, trusted string) {
		t.Helper()
		recorder := httptest.NewRecorder()
		if !GuardForwardBrowserOrigin(recorder, request, keyAuthEnabled, trusted) {
			t.Errorf("%s: rejected, want pass (status=%d)", name, recorder.Code)
		} else if recorder.Code != 200 {
			t.Errorf("%s: pass but status written = %d", name, recorder.Code)
		}
	}
	reject := func(name string, request *http.Request, keyAuthEnabled bool, trusted string) {
		t.Helper()
		recorder := httptest.NewRecorder()
		if GuardForwardBrowserOrigin(recorder, request, keyAuthEnabled, trusted) || recorder.Code != http.StatusForbidden {
			t.Errorf("%s: status=%d allowed=%v, want 403 reject", name, recorder.Code, recorder.Code == 200)
		}
	}
	forwardRequest := func(origin, site, host string) *http.Request {
		request := httptest.NewRequest(http.MethodPost, "http://proxy.invalid/v1/messages", strings.NewReader(`{}`))
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		if site != "" {
			request.Header.Set("Sec-Fetch-Site", site)
		}
		if host != "" {
			request.Host = host
		}
		return request
	}

	// Non-browser clients never see this check, whatever their Host.
	pass("cli client", forwardRequest("", "", "example.com:443"), false, "")
	// Same-machine browser tool: loopback origin, different port than the proxy.
	pass("loopback browser tool", forwardRequest("http://localhost:3000", "", "127.0.0.1:8425"), false, "")
	pass("ipv6 loopback origin", forwardRequest("http://[::1]:3000", "", "[::1]:8425"), false, "")
	// Same-origin browser (UI-style) fetch.
	pass("same-origin browser", forwardRequest("http://127.0.0.1:8425", "", "127.0.0.1:8425"), false, "")
	// LAN deployment on the configured listen: browser from the same address.
	pass("configured listen origin", forwardRequest("http://100.81.1.4:8425", "", "100.81.1.4:8425"), false, "100.81.1.4:8425")

	// Cross-site page on the attacker's own site: the LLM-CSRF shape.
	reject("cross-site page", forwardRequest("http://evil.example", "cross-site", "127.0.0.1:8425"), false, "")
	reject("cross-site without origin", forwardRequest("", "cross-site", "127.0.0.1:8425"), false, "")
	// A browser page served from another machine on the LAN.
	reject("lan origin", forwardRequest("http://192.168.1.5:8080", "", "127.0.0.1:8425"), false, "")
	// DNS rebinding: page origin equals the attacker hostname that now resolves
	// here; only the Host check sees through it.
	reject("dns rebinding", forwardRequest("http://attacker.rebound:8425", "", "attacker.rebound:8425"), false, "")
	// "null" origin (sandboxed frame) is not a loopback identity either.
	reject("null origin", forwardRequest("null", "", "127.0.0.1:8425"), false, "")

	// Authenticated callers presented a key: they pass the origin/Host shape
	// checks (a LAN-served browser tool holding a key is legitimate). The
	// cross-site rejection above stays unconditional — no legitimate browser
	// client of this proxy is ever cross-site, key or no key (a cross-site
	// page cannot attach the key header without a preflight this proxy never
	// grants).
	pass("key-authed browser", forwardRequest("http://192.168.1.5:8080", "", "attacker.rebound:8425"), true, "")
	reject("key-authed cross-site still rejected", forwardRequest("http://evil.example", "cross-site", "127.0.0.1:8425"), true, "")
}

// TestServeAPIWrongMethodMatrix pins the transport's method discipline for the
// UI's mutation endpoints: serveAPI routes on (path, method) pairs, so a wrong
// method must fall through to the JSON 404 — never reach the handler, never
// mutate. GET/DELETE-only endpoints are covered symmetrically.
func TestServeAPIWrongMethodMatrix(t *testing.T) {
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/tokens/reset"},
		{http.MethodPut, "/api/tokens/reset"},
		{http.MethodGet, "/api/config/edit"},
		{http.MethodPut, "/api/config"},
		{http.MethodPut, "/api/pin"},
		{http.MethodGet, "/api/accounts/zhipu"},
		{http.MethodPatch, "/api/login/aqp/start"},
		{http.MethodPost, "/api/status"},
		{http.MethodPut, "/api/requests"},
		{http.MethodPost, "/api/presets"},
		{http.MethodPut, "/api/quota/refresh"},
		{http.MethodGet, "/api/health/reset"},
		{http.MethodGet, "/api/health/freeze"},
		{http.MethodGet, "/api/models/refresh"},
		{http.MethodPut, "/api/models/refresh"},
		{http.MethodPut, "/api/takeover"},
		{http.MethodGet, "/api/takeover/restore"},
		{http.MethodGet, "/api/takeover/preview"},
		{http.MethodDelete, "/api/takeover"},
		{http.MethodGet, "/api/replay"},
		{http.MethodGet, "/api/routes/test"},
		{http.MethodGet, "/api/models/catalog/refresh"},
	}
	for _, tc := range cases {
		rec := guardRequest(t, tc.method, tc.path, "", "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404 (no route for this method)", tc.method, tc.path, rec.Code)
			continue
		}
		if body := rec.Body.String(); !strings.Contains(body, "no api route") {
			t.Errorf("%s %s body = %s, want the JSON no-route error", tc.method, tc.path, body)
		}
	}
	// /metrics is not under serveAPI and answers 405 for non-GET.
	if got := guardRequest(t, http.MethodPost, "/metrics", "", "").Code; got != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics = %d, want 405", got)
	}
}

// TestAdminAuthGatesMutationEndpoints: the admin bearer check guards the
// whole /api/ subtree BEFORE method dispatch, so mutations (not just the GET
// surface) are 401 without a token and reachable with the valid one.
func TestAdminAuthGatesMutationEndpoints(t *testing.T) {
	s, _ := newAuthedServer(t, true)
	mutations := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/tokens/reset", ""},
		{http.MethodPost, "/api/quota/refresh", ""},
		{http.MethodPost, "/api/health/reset", ""},
		{http.MethodPost, "/api/health/freeze", ""},
		{http.MethodPost, "/api/pin", `{"route":"glm","provider":"zhipu"}`},
		{http.MethodDelete, "/api/pin?route=glm", ""},
		{http.MethodPost, "/api/config/validate", "listen: 127.0.0.1:0\nproviders: {}\n"},
		{http.MethodPost, "/api/takeover", `{"client":"all"}`},
		{http.MethodPost, "/api/takeover/restore", `{}`},
		{http.MethodPost, "/api/takeover/preview", `{}`},
		{http.MethodPost, "/api/replay", `{"id":"r1","provider":"p"}`},
		{http.MethodPost, "/api/routes/test", `{"model":"m"}`},
		{http.MethodPost, "/api/models/catalog/refresh", ""},
	}
	for _, m := range mutations {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(m.method, m.path, strings.NewReader(m.body))
		serveWebRequest(s, rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without token = %d, want 401 (auth precedes dispatch)", m.method, m.path, rec.Code)
		}
	}
	// Cross-origin browser requests are rejected even with a valid token:
	// auth and origin guards stack on the mutation surface too.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/pin", strings.NewReader(`{"route":"glm","provider":"zhipu"}`))
	req.Header.Set("Authorization", "Bearer adm-secret")
	req.Header.Set("Origin", "http://evil.example")
	req.Host = "127.0.0.1:8123"
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("valid-token cross-origin mutation = %d, want 403", rec.Code)
	}
	// Valid token + same-origin: reaches the handler (200 from the stub).
	for _, m := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/quota/refresh", ""},
		{http.MethodPost, "/api/tokens/reset", ""},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(m.method, m.path, strings.NewReader(m.body))
		req.Header.Set("Authorization", "Bearer adm-secret")
		serveWebRequest(s, rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s %s with valid token = %d body=%s, want 200 (stub command)", m.method, m.path, rec.Code, rec.Body.String())
		}
	}
}

// TestEventsRouteThroughTransportGuards exercises the composition root's real
// wiring for the UI live view: the hub handler injected via Options.Events is
// served on GET /api/events THROUGH serveAPI — i.e. behind the admin bearer
// check and the browser-origin guard, in that order.
func TestEventsRouteThroughTransportGuards(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "admin.tok")
	if err := os.WriteFile(tokenPath, []byte("adm-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := webauth.NewSource(tokenPath)
	sse := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte("event: end\ndata: {}\n\n"))
	})
	s, err := New(Options{
		reads:     &readAPIStub{dashboard: Dashboard{Counters: map[string]Metrics{}}},
		commands:  &commandFake{},
		Version:   "t",
		Events:    sse,
		AdminAuth: func() *webauth.Source { return src },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	// No token → 401 before the SSE handler runs.
	rec := httptest.NewRecorder()
	serveWebRequest(s, rec, httptest.NewRequest(http.MethodGet, "/api/events", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/events without token = %d, want 401", rec.Code)
	}
	// Valid token but browser cross-origin → 403 (guard order: auth, origin).
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	req.Header.Set("Authorization", "Bearer adm-secret")
	req.Header.Set("Origin", "http://evil.example")
	req.Host = "127.0.0.1:8123"
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET /api/events cross-origin = %d, want 403", rec.Code)
	}
	// Plain client with the token → the injected handler answers SSE.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/events", nil)
	req.Header.Set("Authorization", "Bearer adm-secret")
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/events with token = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("content-type"); ct != "text/event-stream" {
		t.Errorf("content-type = %q, want text/event-stream", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, "event: end") {
		t.Errorf("SSE body missing the injected event: %q", body)
	}

	// Browser EventSource cannot set Authorization headers. Establish the
	// HttpOnly /api session, then prove the SSE route accepts its cookie.
	sessionRec := httptest.NewRecorder()
	sessionReq := httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
	sessionReq.Header.Set("Authorization", "Bearer adm-secret")
	serveWebRequest(s, sessionRec, sessionReq)
	if sessionRec.Code != http.StatusNoContent || len(sessionRec.Result().Cookies()) != 1 {
		t.Fatalf("create browser session = %d cookies=%d", sessionRec.Code, len(sessionRec.Result().Cookies()))
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/events", nil)
	req.AddCookie(sessionRec.Result().Cookies()[0])
	serveWebRequest(s, rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("content-type") != "text/event-stream" {
		t.Fatalf("GET /api/events with session = %d content-type=%q, want SSE", rec.Code, rec.Header().Get("content-type"))
	}
}

// TestMetricsEmptyDashboard: with zero counters the exposition still renders
// the full HELP/TYPE scaffolding and not a single series line — an empty
// scrape must be well-formed, not blank.
func TestMetricsEmptyDashboard(t *testing.T) {
	s, err := New(Options{
		reads:    &readAPIStub{dashboard: Dashboard{Counters: map[string]Metrics{}}},
		commands: &commandFake{},
		Version:  "t",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	rec := httptest.NewRecorder()
	serveWebRequest(s, rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("content-type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("content-type = %q, want Prometheus 0.0.4", ct)
	}
	body := rec.Body.String()
	if strings.Count(body, "# HELP ") != 7 || strings.Count(body, "# TYPE ") != 7 {
		t.Errorf("empty dashboard rendered %d/%d HELP/TYPE blocks, want 7/7:\n%s",
			strings.Count(body, "# HELP "), strings.Count(body, "# TYPE "), body)
	}
	for _, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		if !strings.HasPrefix(line, "#") {
			t.Errorf("empty dashboard must have zero series lines, got %q", line)
		}
	}
}
