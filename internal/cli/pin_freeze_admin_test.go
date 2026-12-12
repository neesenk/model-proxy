package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/cli/clitest"
	"model-proxy/internal/display"
)

// plainText pins the status symbols to their plain form. The commands render
// ✓ / • through display, whose color decision was made at process start
// against the real stdout — an interactive `go test -v` would else wrap them
// in ANSI and break every exact-line assertion here.
func plainText(t *testing.T) {
	t.Helper()
	previous := display.ColorEnabled
	display.SetColorEnabled(false)
	t.Cleanup(func() { display.SetColorEnabled(previous) })
}

// adminCalls are the five admin-surface requests this package's commands
// make, in the order the tests below issue them.
type adminCall struct {
	method, path string
	call         func(base string) (string, error)
}

var adminCalls = []adminCall{
	{"POST", "/api/pin", func(base string) (string, error) { return DoPin(base, "glm", "zhipu", 0) }},
	{"DELETE", "/api/pin", func(base string) (string, error) { return DoUnpin(base, "glm") }},
	{"GET", "/api/pin", DoListPins},
	{"POST", "/api/health/reset", func(base string) (string, error) { return DoUnfreeze(base, "zhipu") }},
	{"POST", "/api/health/freeze", func(base string) (string, error) { return DoFreeze(base, "zhipu") }},
}

// TestAdminRequestsCarryTheConfiguredAdminToken: every admin-surface request
// carries the configured admin token (CLI.md「daemon 鉴权（S2，非回环部署）」),
// and a loopback deployment without a token file attaches nothing. A call
// site that falls back to a bare client loses its credential and answers 401
// on every non-loopback deployment.
func TestAdminRequestsCarryTheConfiguredAdminToken(t *testing.T) {
	const token = "test-admin-token-0123456789"
	tokenFile := filepath.Join(t.TempDir(), "admin_token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plainText(t)
	cases := []struct {
		name      string
		tokenFile string
		wantAuth  string
	}{
		{"admin token configured", tokenFile, "Bearer " + token},
		{"loopback deployment without a token file", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			SetDaemonAuthFiles(tc.tokenFile, "")
			t.Cleanup(func() { SetDaemonAuthFiles("", "") })
			type seen struct{ method, path, auth string }
			var got []seen
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = append(got, seen{r.Method, r.URL.Path, r.Header.Get("Authorization")})
				switch r.URL.Path {
				case "/api/pin":
					if r.Method == http.MethodDelete {
						clitest.WriteJSON(w, http.StatusOK, map[string]any{"removed": true})
					} else if r.Method == http.MethodPost {
						clitest.WriteJSON(w, http.StatusOK, map[string]any{"expires_at": ""})
					} else {
						clitest.WriteJSON(w, http.StatusOK, map[string]any{"pins": []any{}})
					}
				case "/api/health/reset":
					clitest.WriteJSON(w, http.StatusOK, map[string]any{"cleared": []string{"zhipu"}})
				case "/api/health/freeze":
					clitest.WriteJSON(w, http.StatusOK, map[string]any{"frozen": []string{"zhipu"}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			for _, call := range adminCalls {
				if _, err := call.call(srv.URL); err != nil {
					t.Fatalf("%s %s: %v", call.method, call.path, err)
				}
			}
			want := make([]seen, 0, len(adminCalls))
			for _, call := range adminCalls {
				want = append(want, seen{call.method, call.path, tc.wantAuth})
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("requests seen by the daemon:\ngot:  %+v\nwant: %+v", got, want)
			}
		})
	}
}

// TestDoPin_SendsRouteProviderAndTTLSeconds: --ttl reaches the daemon as
// whole seconds and an omitted --ttl as zero — a pin whose ttl never leaves
// the CLI would be written without expiry while the operator asked for 90m.
func TestDoPin_SendsRouteProviderAndTTLSeconds(t *testing.T) {
	plainText(t)
	type pinBody struct {
		Route      string `json:"route"`
		Provider   string `json:"provider"`
		TTLSeconds int64  `json:"ttl_seconds"`
	}
	cases := []struct {
		name string
		ttl  time.Duration
		want pinBody
	}{
		{"--ttl 90m", 90 * time.Minute, pinBody{"glm", "zhipu", 5400}},
		{"no --ttl", 0, pinBody{"glm", "zhipu", 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got pinBody
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewDecoder(r.Body).Decode(&got)
				clitest.WriteJSON(w, http.StatusOK, map[string]any{"expires_at": ""})
			}))
			defer srv.Close()
			out, err := DoPin(srv.URL, "glm", "zhipu", tc.ttl)
			if err != nil {
				t.Fatalf("DoPin: %v", err)
			}
			if out != "✓ pinned glm → zhipu (no expiry (until unpin or restart))\n" {
				t.Errorf("DoPin line = %q", out)
			}
			if got != tc.want {
				t.Fatalf("POST /api/pin body = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestDoCommandsRejectMalformedSuccessBody: a 200 whose body is not the
// expected JSON is an error, never a success line — a proxy in front of the
// daemon answers "200" with an empty or foreign body.
func TestDoCommandsRejectMalformedSuccessBody(t *testing.T) {
	plainText(t)
	cases := []struct {
		adminCall
		wantErr string
	}{
		{adminCall{"POST", "/api/pin", func(base string) (string, error) { return DoPin(base, "glm", "zhipu", 0) }}, "parse pin response"},
		{adminCall{"DELETE", "/api/pin", func(base string) (string, error) { return DoUnpin(base, "glm") }}, "parse unpin response"},
		{adminCall{"GET", "/api/pin", DoListPins}, "parse pins response"},
		{adminCall{"POST", "/api/health/reset", func(base string) (string, error) { return DoUnfreeze(base, "zhipu") }}, "parse daemon response"},
		{adminCall{"POST", "/api/health/freeze", func(base string) (string, error) { return DoFreeze(base, "zhipu") }}, "parse daemon response"},
	}
	for _, tc := range cases {
		for _, body := range []string{"not-json", ""} {
			t.Run(tc.method+" "+tc.path+" body="+fmt.Sprintf("%q", body), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, body)
				}))
				defer srv.Close()
				out, err := tc.call(srv.URL)
				if out != "" || err == nil || !strings.HasPrefix(err.Error(), tc.wantErr+": ") {
					t.Fatalf("%s %s: out=%q err=%v, want no output and a %q error", tc.method, tc.path, out, err, tc.wantErr)
				}
			})
		}
	}
}

// TestDoCommandsSurfaceDaemonNon200: a non-200 is the command's error — the
// daemon's body, single-line and capped at 200 bytes — and never a rendered
// line; at the command level it is stderr ✗ + exit 1 with nothing on stdout.
// The pin family prefixes the status; the health operations surface the body.
func TestDoCommandsSurfaceDaemonNon200(t *testing.T) {
	plainText(t)
	cases := []struct {
		name    string
		status  int
		body    string
		call    adminCall
		wantErr string
	}{
		{"pin", http.StatusBadRequest, `{"error":"cannot pin: no target"}`, adminCalls[0], `{"error":"cannot pin: no target"}`},
		{"unpin", http.StatusInternalServerError, "boom", adminCalls[1], "daemon returned HTTP 500: boom"},
		{"list pins", http.StatusNotFound, "nope", adminCalls[2], "daemon returned HTTP 404: nope"},
		{"freeze", http.StatusBadRequest, `{"error":"provider is required"}`, adminCalls[4], `{"error":"provider is required"}`},
		{"long body is capped at 200 bytes", http.StatusInternalServerError, strings.Repeat("x", 300), adminCalls[3], strings.Repeat("x", 200) + "..."},
		{"multi-line body stays one line", http.StatusBadGateway, "<html>\r\n  <body>blocked</body>\n</html>", adminCalls[3], "<html>   <body>blocked</body> </html>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			out, err := tc.call.call(srv.URL)
			if out != "" || err == nil || err.Error() != tc.wantErr {
				t.Fatalf("out=%q err=%v, want no output and err=%q", out, err, tc.wantErr)
			}
		})
	}

	t.Run("command level", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "provider is required"})
		}))
		defer srv.Close()
		cfg := pinDaemonConfig(t, srv)
		stdout, stderr, code := clitest.RunCLI(t, "freeze", cfg, "zhipu")
		if code != 1 || stdout != "" || stderr != "✗ {\"error\":\"provider is required\"}\n" {
			t.Fatalf("freeze on a daemon 400: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})
}

// TestParsePinTTL: both --ttl DUR and --ttl=DUR forms parse; absent → 0.
func TestParsePinTTL(t *testing.T) {
	if d := ParsePinTTL([]string{"--ttl", "90m"}); d != 90*time.Minute {
		t.Errorf("--ttl 90m = %v want 90m", d)
	}
	if d := ParsePinTTL([]string{"--ttl=2h"}); d != 2*time.Hour {
		t.Errorf("--ttl=2h = %v want 2h", d)
	}
	if d := ParsePinTTL([]string{"glm", "zhipu"}); d != 0 {
		t.Errorf("absent --ttl = %v want 0", d)
	}
}

// TestIsDaemonUnreachable: connection-refused errors match, others don't.
func TestIsDaemonUnreachable(t *testing.T) {
	if !IsDaemonUnreachable(fmt.Errorf("dial tcp 127.0.0.1:8080: connect: connection refused")) {
		t.Error("connection refused should match")
	}
	if IsDaemonUnreachable(fmt.Errorf("some other error")) {
		t.Error("non-refused error should not match")
	}
}

// TestDoPin covers the pin CLI core (POST /api/pin) against an httptest daemon:
// success line, non-200 error, and connection-refused error path.
func TestDoPin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pin" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Route    string `json:"route"`
			Provider string `json:"provider"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.Provider == "bad" {
			http.Error(w, `cannot pin: no target`, http.StatusBadRequest)
			return
		}
		clitest.WriteJSON(w, http.StatusOK, map[string]any{"expires_at": "2030-01-01T00:00:00Z", "status": "pinned"})
	}))
	defer srv.Close()

	out, err := DoPin(srv.URL, "glm", "zhipu", time.Hour)
	if err != nil {
		t.Fatalf("doPin: %v", err)
	}
	if !strings.Contains(out, "pinned glm → zhipu") || !strings.Contains(out, "expires 2030") {
		t.Errorf("doPin out=%q", out)
	}
	// no-expiry suffix when expires_at empty.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJSON(w, http.StatusOK, map[string]any{"expires_at": ""})
	}))
	defer srv2.Close()
	out2, _ := DoPin(srv2.URL, "glm", "z", 0)
	if !strings.Contains(out2, "no expiry") {
		t.Errorf("no-expiry out=%q", out2)
	}
	// 400 surfaces the daemon's message.
	if _, err := DoPin(srv.URL, "glm", "bad", 0); err == nil || !strings.Contains(err.Error(), "cannot pin") {
		t.Errorf("bad-provider err=%v want cannot pin", err)
	}
	// Unreachable daemon → error.
	if _, err := DoPin("http://127.0.0.1:1", "glm", "z", 0); err == nil {
		t.Error("unreachable doPin should error")
	}
}

// TestDoUnpin covers DELETE /api/pin: removed vs not-present lines.
func TestDoUnpin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("route") == "absent" {
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"removed": false})
			return
		}
		clitest.WriteJSON(w, http.StatusOK, map[string]any{"removed": true})
	}))
	defer srv.Close()
	if out, _ := DoUnpin(srv.URL, "glm"); !strings.Contains(out, "unpinned glm") {
		t.Errorf("removed out=%q", out)
	}
	if out, _ := DoUnpin(srv.URL, "absent"); !strings.Contains(out, "no pin on absent") {
		t.Errorf("absent out=%q", out)
	}
}

// TestDoListPins covers GET /api/pin rendering (table + empty).
func TestDoListPins(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("empty") == "1" {
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"pins": []any{}})
			return
		}
		clitest.WriteJSON(w, http.StatusOK, map[string]any{"pins": []map[string]any{
			{"route": "glm", "provider": "zhipu", "expires_at": ""},
			{"route": "codex", "provider": "codex", "expires_at": "2030-01-01T00:00:00Z"},
		}})
	}))
	defer srv.Close()
	out, _ := DoListPins(srv.URL)
	if !strings.Contains(out, "ROUTE") || !strings.Contains(out, "glm") || !strings.Contains(out, "never") || !strings.Contains(out, "2030") {
		t.Errorf("list out=%q", out)
	}
	// empty query param path
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJSON(w, http.StatusOK, map[string]any{"pins": []any{}})
	}))
	defer srv2.Close()
	if out, _ := DoListPins(srv2.URL); !strings.Contains(out, "(no active pins)") {
		t.Errorf("empty list out=%q", out)
	}
}

// TestCmdPin_InProcess: the cmdPin/cmdUnpin success paths against an httptest
// daemon via a temp config whose listen points at it. Covers the os.Exit-free
// command wrappers (arg parse → do* → print).
func TestCmdPin_InProcess(t *testing.T) {
	isolateHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/pin":
			if r.Method == http.MethodPost {
				clitest.WriteJSON(w, 200, map[string]any{"expires_at": "2030-01-01T00:00:00Z"})
			} else if r.Method == http.MethodDelete {
				clitest.WriteJSON(w, 200, map[string]any{"removed": true})
			}
		}
	}))
	defer srv.Close()
	listen := strings.TrimPrefix(srv.URL, "http://")
	cfgPath := clitest.WriteTempConfig(t, "listen: "+listen+"\nproviders:\n  zhipu: {provider_id: zhipu, openai_base_url: http://x}\nroutes:\n  glm: [{provider: zhipu, model: glm-4}]\n")

	out := clitest.GrabStdout(t, func() { RunPin([]string{"--config", cfgPath, "glm", "zhipu", "--ttl", "1h"}) })
	if !strings.Contains(out, "pinned glm → zhipu") {
		t.Errorf("cmdPin out=%q", out)
	}
	out = clitest.GrabStdout(t, func() { RunUnpin([]string{"--config", cfgPath, "glm"}) })
	if !strings.Contains(out, "unpinned glm") {
		t.Errorf("cmdUnpin out=%q", out)
	}
}

func TestEmitPinResult_WritesToProvidedStdout(t *testing.T) {
	var stdout, stderr bytes.Buffer
	EmitPinResult(&stdout, &stderr, "pinned ok\n", nil, "127.0.0.1:1")
	if stdout.String() != "pinned ok\n" {
		t.Fatalf("EmitPinResult stdout = %q, want %q", stdout.String(), "pinned ok\n")
	}
	if stderr.Len() != 0 {
		t.Fatalf("EmitPinResult stderr = %q, want empty", stderr.String())
	}
}

// pinDaemon stands in for the daemon's pin/health endpoints.
func pinDaemon(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/pin" && r.Method == http.MethodGet:
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"pins": []map[string]any{
				{"route": "glm", "provider": "zhipu", "expires_at": "2030-01-01T00:00:00Z"},
			}})
		case r.URL.Path == "/api/pin" && r.Method == http.MethodPost:
			clitest.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "cannot pin: no target"})
		case r.URL.Path == "/api/health/reset" && r.Method == http.MethodPost:
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"cleared": []string{"zhipu"}, "model_locks_cleared": 1})
		case r.URL.Path == "/api/health/freeze" && r.Method == http.MethodPost:
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"frozen": []string{"zhipu"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func pinDaemonConfig(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	listen := strings.TrimPrefix(srv.URL, "http://")
	return clitest.WriteTempConfig(t, "listen: "+listen+"\nproviders:\n  zhipu: {provider_id: zhipu, openai_base_url: http://x}\nroutes:\n  glm: [{provider: zhipu, model: glm-4}]\n")
}

// TestCmdPin_ListInProcess: bare `pin` lists the active pins (no os.Exit on
// the success path).
func TestCmdPin_ListInProcess(t *testing.T) {
	isolateHome(t)
	srv := pinDaemon(t)
	cfg := pinDaemonConfig(t, srv)
	out := clitest.GrabStdout(t, func() { RunPin([]string{"--config", cfg}) })
	if !strings.Contains(out, "glm") || !strings.Contains(out, "zhipu") {
		t.Errorf("pin list out=%q", out)
	}
}

// TestCmdUnfreeze_InProcess: `unfreeze <provider>` posts THAT provider — the
// operator asked for one account's frozen state to clear, and a command that
// dropped the argument would clear every account — then prints the cleared
// line; the no-argument form posts an empty provider (every account).
func TestCmdUnfreeze_InProcess(t *testing.T) {
	isolateHome(t)
	plainText(t)
	var gotProvider string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Provider string `json:"provider"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		gotProvider = body.Provider
		clitest.WriteJSON(w, http.StatusOK, map[string]any{"cleared": []string{"zhipu"}, "model_locks_cleared": 1})
	}))
	t.Cleanup(srv.Close)
	cfg := pinDaemonConfig(t, srv)

	out := clitest.GrabStdout(t, func() { RunUnfreeze([]string{"zhipu", "--config", cfg}) })
	if out != "✓ unfroze zhipu: zhipu (+1 model lock(s))\n" || gotProvider != "zhipu" {
		t.Fatalf("unfreeze zhipu: out=%q, request provider=%q", out, gotProvider)
	}
	out = clitest.GrabStdout(t, func() { RunUnfreeze([]string{"--config", cfg}) })
	if out != "✓ unfroze all providers: zhipu (+1 model lock(s))\n" || gotProvider != "" {
		t.Fatalf("unfreeze (no argument): out=%q, request provider=%q", out, gotProvider)
	}
}

// TestCmdFreeze_InProcess: `freeze <provider>` posts the freeze and prints the
// frozen line (no os.Exit on the success path).
func TestCmdFreeze_InProcess(t *testing.T) {
	isolateHome(t)
	srv := pinDaemon(t)
	cfg := pinDaemonConfig(t, srv)
	out := clitest.GrabStdout(t, func() { RunFreeze([]string{"zhipu", "--config", cfg}) })
	if !strings.Contains(out, "froze zhipu") {
		t.Errorf("freeze out=%q", out)
	}
}

// TestCmdFreeze_RequiresProvider: bare `freeze` is a usage error (exit 1) —
// unlike `unfreeze`, freeze has no no-arg = all form.
func TestCmdFreeze_RequiresProvider(t *testing.T) {
	srv := pinDaemon(t)
	cfg := pinDaemonConfig(t, srv)
	_, stderr, code := clitest.RunCLI(t, "freeze", cfg)
	if code != 1 || !strings.Contains(stderr, "usage: model-proxy freeze <provider>") {
		t.Errorf("freeze (no provider): exit=%d stderr=%q", code, stderr)
	}
}

// TestCmdPin_UsageErrors: one positional (missing provider) and an invalid
// --ttl are exit-1 usage errors; unpin with no route is too.
func TestCmdPin_UsageErrors(t *testing.T) {
	srv := pinDaemon(t)
	cfg := pinDaemonConfig(t, srv)

	_, stderr, code := clitest.RunCLI(t, "pin", cfg, "glm")
	if code != 1 || !strings.Contains(stderr, "usage: model-proxy pin") {
		t.Errorf("pin (missing provider): exit=%d stderr=%q", code, stderr)
	}

	_, stderr, code = clitest.RunCLI(t, "pin", cfg, "glm", "zhipu", "--ttl", "bogus")
	if code != 1 || !strings.Contains(stderr, `invalid --ttl "bogus"`) {
		t.Errorf("pin --ttl bogus: exit=%d stderr=%q", code, stderr)
	}

	_, stderr, code = clitest.RunCLI(t, "unpin", cfg)
	if code != 1 || !strings.Contains(stderr, "usage: model-proxy unpin") {
		t.Errorf("unpin (no route): exit=%d stderr=%q", code, stderr)
	}
}

// TestCmdPin_DaemonErrors: a daemon 400 surfaces its message (exit 1); an
// unreachable daemon prints the "cannot reach daemon" guidance (exit 1).
func TestCmdPin_DaemonErrors(t *testing.T) {
	srv := pinDaemon(t)
	cfg := pinDaemonConfig(t, srv)

	_, stderr, code := clitest.RunCLI(t, "pin", cfg, "glm", "zhipu")
	if code != 1 || !strings.Contains(stderr, "cannot pin") {
		t.Errorf("pin daemon-400: exit=%d stderr=%q", code, stderr)
	}

	dead := clitest.WriteTempConfig(t, "listen: 127.0.0.1:1\nproviders:\n  zhipu: {provider_id: zhipu, openai_base_url: http://x}\nroutes:\n  glm: [{provider: zhipu, model: glm-4}]\n")
	_, stderr, code = clitest.RunCLI(t, "pin", dead, "glm", "zhipu")
	if code != 1 || !strings.Contains(stderr, "cannot reach daemon") {
		t.Errorf("pin unreachable: exit=%d stderr=%q", code, stderr)
	}

	_, stderr, code = clitest.RunCLI(t, "unfreeze", dead, "zhipu")
	if code != 1 || !strings.Contains(stderr, "cannot reach daemon") {
		t.Errorf("unfreeze unreachable: exit=%d stderr=%q", code, stderr)
	}

	_, stderr, code = clitest.RunCLI(t, "freeze", dead, "zhipu")
	if code != 1 || !strings.Contains(stderr, "cannot reach daemon") {
		t.Errorf("freeze unreachable: exit=%d stderr=%q", code, stderr)
	}
}

// TestDoFreeze: the CLI do* function renders the daemon's response (and the
// no-match case).
func TestDoFreeze(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/health/freeze" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Provider string `json:"provider"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.Provider == "missing" {
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"frozen": []string{}})
			return
		}
		clitest.WriteJSON(w, http.StatusOK, map[string]any{"frozen": []string{"zhipu", "zhipu#a1"}})
	}))
	defer srv.Close()

	out, err := DoFreeze(srv.URL, "zhipu")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "froze zhipu") || !strings.Contains(out, "zhipu#a1") {
		t.Errorf("out = %q, want froze line with scope + matched names", out)
	}
	out, err = DoFreeze(srv.URL, "missing")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no matching provider") {
		t.Errorf("out = %q, want the no-match line", out)
	}
}

// TestDoUnfreeze: the unfreeze line reports what the daemon cleared, under
// the scope the operator asked for — the account's cleared names, the model
// locks alone, or that nothing was frozen — and the provider reaches the
// request body (empty = every provider).
func TestDoUnfreeze(t *testing.T) {
	plainText(t)
	cases := []struct {
		name, provider, want string
		reply                map[string]any
	}{
		{
			name: "cleared accounts and model locks", provider: "zhipu",
			want:  "✓ unfroze zhipu: zhipu, zhipu#a1 (+2 model lock(s))\n",
			reply: map[string]any{"cleared": []string{"zhipu", "zhipu#a1"}, "model_locks_cleared": 2},
		},
		{
			name: "only model locks were frozen", provider: "zhipu",
			want:  "✓ unfroze zhipu: (no provider cooldowns) (+1 model lock(s))\n",
			reply: map[string]any{"cleared": []string{}, "model_locks_cleared": 1},
		},
		{
			name: "nothing frozen", provider: "zhipu",
			want:  "• no frozen state on zhipu\n",
			reply: map[string]any{"cleared": []string{}, "model_locks_cleared": 0},
		},
		{
			name: "no provider clears every account", provider: "",
			want:  "✓ unfroze all providers: shopee, zhipu (+3 model lock(s))\n",
			reply: map[string]any{"cleared": []string{"shopee", "zhipu"}, "model_locks_cleared": 3},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotMethod, gotProvider string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotMethod = r.URL.Path, r.Method
				var body struct {
					Provider string `json:"provider"`
				}
				json.NewDecoder(r.Body).Decode(&body)
				gotProvider = body.Provider
				clitest.WriteJSON(w, http.StatusOK, tc.reply)
			}))
			defer srv.Close()

			out, err := DoUnfreeze(srv.URL, tc.provider)
			if err != nil {
				t.Fatalf("DoUnfreeze(%q): %v", tc.provider, err)
			}
			if out != tc.want {
				t.Errorf("DoUnfreeze(%q) line = %q, want %q", tc.provider, out, tc.want)
			}
			if gotPath != "/api/health/reset" || gotMethod != http.MethodPost || gotProvider != tc.provider {
				t.Errorf("request = %s %s provider=%q, want POST /api/health/reset provider=%q", gotMethod, gotPath, gotProvider, tc.provider)
			}
		})
	}
}
