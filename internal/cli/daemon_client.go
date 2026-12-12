// daemon_client.go owns the CLI-side HTTP client and S2 surface auth used to
// talk to a running model-proxy daemon. Timeouts, transport policy, and
// per-path credential injection (/api,/metrics,/debug → admin token;
// /v1,/mcp → forward key) live here so commands never hand-roll HTTP clients.
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"model-proxy/internal/display"
	"model-proxy/internal/webauth"
)

// DaemonClient is the shared daemon HTTP client. Long-poll endpoints (live events,
// logs tail) are excluded from the timeout by callers that stream.
var DaemonClient = &http.Client{Timeout: 10 * time.Second}

var (
	authMu           sync.Mutex
	adminTokenPath   string
	apiKeyPath       string
	adminTokenCached string
	apiKeyCached     string
)

// SetDaemonAuthFiles registers the token files the daemon's two surfaces accept.
// Empty paths disable automatic auth (loopback deployments). Token values are
// read lazily on first use and cached for the process lifetime — CLI
// processes are short-lived, so mid-run rotation is out of scope by design.
func SetDaemonAuthFiles(adminFile, keysFile string) {
	authMu.Lock()
	defer authMu.Unlock()
	adminTokenPath = adminFile
	apiKeyPath = keysFile
	adminTokenCached = ""
	apiKeyCached = ""
}

func adminToken() string {
	authMu.Lock()
	defer authMu.Unlock()
	if adminTokenCached == "" && adminTokenPath != "" {
		adminTokenCached = webauth.FirstToken(adminTokenPath)
	}
	return adminTokenCached
}

func forwardKey() string {
	authMu.Lock()
	defer authMu.Unlock()
	if apiKeyCached == "" && apiKeyPath != "" {
		apiKeyCached = webauth.FirstToken(apiKeyPath)
	}
	return apiKeyCached
}

// credentialForPath picks the surface credential one path belongs to:
// /api, /metrics and /debug answer to the admin token; /v1 and /mcp answer
// to a forward key; anything else (e.g. /health) attaches nothing.
func credentialForPath(path string) string {
	for _, prefix := range []string{"/api", "/metrics", "/debug"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return adminToken()
		}
	}
	for _, prefix := range []string{"/v1", "/mcp"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return forwardKey()
		}
	}
	return ""
}

// DaemonAuthorize attaches the path's surface credential to a request unless the
// caller already presented one. Exported so manual-request call sites (replay
// builds its own *http.Request) get the same treatment as DaemonDo/DaemonGet.
func DaemonAuthorize(req *http.Request) {
	if req == nil {
		return
	}
	if req.Header.Get("Authorization") != "" || req.Header.Get("x-api-key") != "" {
		return
	}
	if tok := credentialForPath(req.URL.Path); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

// NewDaemonRequest builds a request against base+path with the surface credential
// pre-attached (Content-Type and body stay the caller's business; a
// *bytes.Reader / *strings.Reader body still sets ContentLength —
// http.NewRequest switches on the dynamic type).
func NewDaemonRequest(method, base, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, base+path, body)
	if err != nil {
		return nil, err
	}
	DaemonAuthorize(req)
	return req, nil
}

// NewDaemonGet builds an authenticated GET request for base+path (query strings
// ride inside path) for callers that need the *http.Response stream.
func NewDaemonGet(base, path string) (*http.Request, error) {
	return NewDaemonRequest(http.MethodGet, base, path, nil)
}

// DaemonGet fetches base+path and returns the raw body and status code.
func DaemonGet(base, path string) (body []byte, status int, err error) {
	return DaemonDo(http.MethodGet, base, path)
}

// DaemonPostJSON posts a JSON body to base+path with the path's surface credential
// attached, returning the raw response (caller closes the body).
func DaemonPostJSON(base, path string, body []byte) (*http.Response, error) {
	req, err := NewDaemonRequest(http.MethodPost, base, path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	return DaemonClient.Do(req)
}

// DaemonDoRaw executes a pre-built request whose auth the caller wants handled the
// same way as DaemonDo/DaemonGet (thin wrapper for DELETE/query-string call sites).
func DaemonDoRaw(req *http.Request) (*http.Response, error) {
	DaemonAuthorize(req)
	return DaemonClient.Do(req)
}

// DaemonDo performs one request against base+path and returns the raw body and
// status code. A non-2xx status is NOT an error here — the caller inspects
// it. Callers needing headers or a body use NewDaemonRequest + DaemonClient directly.
func DaemonDo(method, base, path string) (body []byte, status int, err error) {
	req, err := NewDaemonRequest(method, base, path, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := DaemonClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, _ = io.ReadAll(resp.Body)
	return body, resp.StatusCode, nil
}

// daemonGetWebAPI fetches a web.enabled-gated daemon endpoint and maps network,
// 404, and non-200 responses to standard CLI diagnostics.
func daemonGetWebAPI(listen, path, notFoundMsg string) ([]byte, error) {
	body, status, err := DaemonGet("http://"+listen, path)
	if err != nil {
		return nil, fmt.Errorf("cannot reach daemon at %s: %v\nis `model-proxy serve` running?", listen, err)
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("%s", notFoundMsg)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("daemon returned HTTP %d: %s", status, display.Truncate(string(body), 200))
	}
	return body, nil
}

// daemonPostJSONDecode posts payload (JSON-marshaled) to base+endpoint, surfaces
// the daemon's truncated body on non-200, and decodes the 200 payload into out.
func daemonPostJSONDecode(base, endpoint string, payload any, label string, out any) error {
	raw, _ := json.Marshal(payload)
	resp, err := DaemonPostJSON(base, endpoint, raw)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", display.Truncate(strings.TrimSpace(string(rb)), 200))
	}
	if err := json.Unmarshal(rb, out); err != nil {
		return fmt.Errorf("parse %s response: %w", label, err)
	}
	return nil
}

// postProviderOp posts a {"provider": provider} JSON body to the given daemon
// endpoint and decodes the 200 response into out. Shared by freeze/unfreeze.
func postProviderOp(base, endpoint, provider string, out any) error {
	return daemonPostJSONDecode(base, endpoint, map[string]string{"provider": provider}, "daemon", out)
}
