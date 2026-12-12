package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/cli/clitest"
	"model-proxy/internal/observe/requestlog"
)

// TestDoReplay covers the replay core: fetch the stored request, re-send with the
// force-provider header, return the new backend's body. Errors: missing id (404)
// and empty body.
func TestDoReplay(t *testing.T) {
	SetDaemonAuthFiles("", writeTokenFile(t, "k1", "k2"))
	t.Cleanup(func() { SetDaemonAuthFiles("", "") })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/requests/ghost":
			http.Error(w, "no record", http.StatusNotFound)
		case "/api/requests/nobody":
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"records": []map[string]any{{"path": "/v1/responses", "request_body": ""}}})
		case "/api/requests/good":
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"records": []map[string]any{{"path": "/v1/responses", "request_body": `{"model":"glm","input":[]}`}}})
		case "/v1/responses":
			// The replay re-sends with the force-provider header.
			if fp := r.Header.Get("x-mp-force-provider"); fp != "zhipu" {
				t.Errorf("force-provider header=%q want zhipu", fp)
			}
			// ...and opts out of sticky so the forced replay cannot rebind the
			// route's anonymous sticky key to the replay target.
			if st := r.Header.Get("x-mp-sticky"); st != "off" {
				t.Errorf("x-mp-sticky header=%q want off", st)
			}
			// ...and presents the forward key when api_keys_file is configured
			// (the S2 loopback-forward boundary).
			if ak := r.Header.Get("Authorization"); ak != "Bearer k1" {
				t.Errorf("Authorization header=%q want Bearer k1", ak)
			}
			io.WriteString(w, `{"replayed":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	body, err := DoReplay(srv.URL, "good", "zhipu")
	if err != nil {
		t.Fatalf("doReplay good: %v", err)
	}
	if !strings.Contains(string(body), `"replayed":true`) {
		t.Errorf("replay body=%q", string(body))
	}
	if _, err := DoReplay(srv.URL, "ghost", "zhipu"); err == nil || !strings.Contains(err.Error(), "no request log") {
		t.Errorf("ghost err=%v want no request log", err)
	}
	if _, err := DoReplay(srv.URL, "nobody", "zhipu"); err == nil || !strings.Contains(err.Error(), "no captured request body") {
		t.Errorf("nobody err=%v want no captured body", err)
	}
}

// TestDoReplay_TruncatedBody (F6b): a record whose captured request body was
// truncated at max_body_bytes must NOT be replayed verbatim — it would send an
// incomplete request → a misleading upstream 400. doReplay refuses with a clear
// message pointing at max_body_bytes.
func TestDoReplay_TruncatedBody(t *testing.T) {
	logger := requestlog.New(requestlog.Options{MaxBodyBytes: 32})
	record := logger.BuildRecord(requestlog.Input{
		Timestamp:   time.Date(2026, 7, 28, 1, 0, 0, 0, time.UTC),
		RequestID:   "trunc",
		Path:        "/v1/responses",
		RequestBody: []byte(`{"model":"glm","input":"` + strings.Repeat("x", 50) + `"}`),
	})
	if !record.RequestBodyTruncated() {
		t.Fatalf("BuildRecord did not mark an over-limit request body as truncated: %+v", record)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJSON(w, 200, map[string]any{"records": []requestlog.Record{*record}})
	}))
	defer srv.Close()
	_, err := DoReplay(srv.URL, "trunc", "zhipu")
	if err == nil || !strings.Contains(err.Error(), "truncated") || !strings.Contains(err.Error(), "max_body_bytes") {
		t.Errorf("truncated-body replay err=%v, want a truncated/max_body_bytes refusal", err)
	}
}

// TestDoReplay_RejectsNonV1Path: a record whose path is not under /v1/ is not a
// chat-completion path the proxy can forward — doReplay refuses it
// (replay_cmd.go guard) instead of POSTing to a bogus path.
func TestDoReplay_RejectsNonV1Path(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJSON(w, http.StatusOK, map[string]any{"records": []map[string]any{
			{"request_id": "req-1", "path": "/api/status", "request_body": `{"model":"glm","input":[]}`},
		}})
	}))
	defer srv.Close()
	_, err := DoReplay(srv.URL, "req-1", "zhipu")
	if err == nil || !strings.Contains(err.Error(), "/v1/") {
		t.Errorf("non-/v1/ path replay err=%v, want a /v1/ refusal", err)
	}
}

func replayDaemon(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/requests/good":
			clitest.WriteJSON(w, http.StatusOK, map[string]any{"records": []map[string]any{
				{"request_id": "good", "path": "/v1/responses", "request_body": `{"model":"glm","input":[]}`},
			}})
		case "/v1/responses":
			if fp := r.Header.Get("x-mp-force-provider"); fp != "zhipu" {
				t.Errorf("force-provider header=%q want zhipu", fp)
			}
			io.WriteString(w, `{"replayed":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestCmdReplay_Subprocess: the happy path writes the new backend's body to
// stdout (exit 0); a missing --to and an unknown record id are exit-1 errors
// with the message on stderr.
func TestCmdReplay_Subprocess(t *testing.T) {
	srv := replayDaemon(t)
	cfg := pinDaemonConfig(t, srv)

	stdout, _, code := clitest.RunCLI(t, "replay", cfg, "good", "--to", "zhipu")
	if code != 0 {
		t.Fatalf("replay exit=%d want 0", code)
	}
	if !strings.Contains(stdout, `"replayed":true`) {
		t.Errorf("replay stdout missing replayed body:\n%s", stdout)
	}

	_, stderr, code := clitest.RunCLI(t, "replay", cfg, "good")
	if code != 1 || !strings.Contains(stderr, "--to is required") {
		t.Errorf("replay without --to: exit=%d stderr=%q", code, stderr)
	}

	_, stderr, code = clitest.RunCLI(t, "replay", cfg, "ghost", "--to", "zhipu")
	if code != 1 || !strings.Contains(stderr, "no request log") {
		t.Errorf("replay ghost: exit=%d stderr=%q", code, stderr)
	}
}

// TestReplayTarget parses --to in both --to X and --to=X forms.
func TestReplayTarget(t *testing.T) {
	if got := ReplayTarget([]string{"id", "--to", "kimi"}); got != "kimi" {
		t.Errorf("--to X = %q want kimi", got)
	}
	if got := ReplayTarget([]string{"id", "--to=kimi"}); got != "kimi" {
		t.Errorf("--to=X = %q want kimi", got)
	}
	if got := ReplayTarget([]string{"id"}); got != "" {
		t.Errorf("missing --to = %q want empty", got)
	}
}
