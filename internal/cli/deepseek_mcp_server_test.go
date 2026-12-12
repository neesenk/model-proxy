package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	mcpkg "model-proxy/internal/mcp"
	"model-proxy/internal/testsyn"
)

// rpcResponse is the assertion-side parse of one JSON-RPC response line.
type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// callText extracts the single text block of a tools/call result.
func callText(t *testing.T, resp rpcResponse) string {
	t.Helper()
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("parse tools/call result: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Type != "text" {
		t.Fatalf("want exactly one text content block, got %+v", res.Content)
	}
	return res.Content[0].Text
}

// newTestServer returns a deepseekServer pointed at a recording fake API.
// The handler asserts Bearer auth and JSON bodies per path; hits counts the
// egressed requests (contract violations must leave it at zero).
func newTestServer(t *testing.T, handler http.HandlerFunc) (*deepseekServer, *httptest.Server, *int32) {
	t.Helper()
	var hits int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		handler(w, r)
	}))
	t.Cleanup(ts.Close)
	return &deepseekServer{client: ts.Client(), base: ts.URL, key: "test-key"}, ts, &hits
}

// dispatchCall sends one JSON-RPC line and parses the answer.
func dispatchCall(t *testing.T, s *deepseekServer, line string) rpcResponse {
	t.Helper()
	raw := s.dispatch([]byte(line))
	if raw == nil {
		t.Fatal("dispatch returned nil (silent) for a request expecting a response")
	}
	var resp rpcResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("parse response %s: %v", raw, err)
	}
	return resp
}

func initializeLine(id, protocol string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"initialize","params":{"protocolVersion":%q,"capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}`, id, protocol)
}

func TestDispatchInitializeEchoesClientProtocol(t *testing.T) {
	s := &deepseekServer{}
	resp := dispatchCall(t, s, initializeLine("7", "2024-11-05"))
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("parse initialize result: %v", err)
	}
	if res.ProtocolVersion != "2024-11-05" {
		t.Errorf("protocolVersion = %q, want echo of client's 2024-11-05", res.ProtocolVersion)
	}
	if res.ServerInfo.Name != "model-proxy-deepseek-search" {
		t.Errorf("serverInfo.name = %q", res.ServerInfo.Name)
	}
	if string(resp.ID) != "7" {
		t.Errorf("id = %s, want 7 (numeric echo)", resp.ID)
	}
	// Empty client version falls back to the current protocol revision.
	resp = dispatchCall(t, s, initializeLine(`"abc"`, ""))
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("parse initialize result: %v", err)
	}
	if res.ProtocolVersion != "2025-03-26" {
		t.Errorf("default protocolVersion = %q, want 2025-03-26", res.ProtocolVersion)
	}
}

func TestToolsListSurface(t *testing.T) {
	s := &deepseekServer{}
	resp := dispatchCall(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	var res struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("parse tools/list: %v", err)
	}
	if len(res.Tools) != 2 {
		t.Fatalf("want 2 tools, got %d (%+v)", len(res.Tools), res.Tools)
	}
	if res.Tools[0].Name != "web_search" || res.Tools[1].Name != "url_fetch" {
		t.Fatalf("tool names = %s, %s; want web_search, url_fetch", res.Tools[0].Name, res.Tools[1].Name)
	}
	for _, tool := range res.Tools {
		var schema map[string]any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Errorf("tool %s inputSchema is not valid JSON: %v", tool.Name, err)
		}
	}
}

func TestDispatchNotificationsAndPing(t *testing.T) {
	s := &deepseekServer{}
	if got := s.dispatch([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); got != nil {
		t.Fatalf("initialized notification answered: %s", got)
	}
	resp := dispatchCall(t, s, `{"jsonrpc":"2.0","id":9,"method":"ping"}`)
	if string(resp.Result) != "{}" {
		t.Errorf("ping result = %s, want {}", resp.Result)
	}
}

func TestDispatchProtocolFaults(t *testing.T) {
	s := &deepseekServer{}
	cases := []struct {
		line string
		code int
	}{
		{`not json`, -32700},
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, -32600},
		{`{"jsonrpc":"2.0","id":3,"method":"resources/list"}`, -32601},
		{`{"jsonrpc":"2.0","id":4,"method":"","params":{}}`, -32600},
		{`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope"}}`, -32602},
	}
	for _, tc := range cases {
		resp := dispatchCall(t, s, tc.line)
		if resp.Error == nil || resp.Error.Code != tc.code {
			t.Errorf("%s: error = %+v, want code %d", tc.line, resp.Error, tc.code)
		}
	}
}

func searchResultsBody() string {
	return `{"results":[
		{"rerank_score":2.4,"title":"DeepSeek V4 released","url":"https://example.com/v4","snippet":"short snippet","summary":"Longer model-friendly summary of the release.","site_name":"Example News","date":"2026-06-01T00:00:00+00:00","authority":3},
		{"rerank_score":1.1,"title":"Second hit","url":"https://other.example/x"}
	]}`
}

func TestCallSearchHappyPath(t *testing.T) {
	var body map[string]any
	s, _, hits := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tools/search" {
			t.Errorf("path = %q, want /v1/tools/search", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		fmt.Fprint(w, searchResultsBody())
	})
	resp := dispatchCall(t, s, `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"deepseek mcp","count":5,"need_content":true}}}`)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if body["query"] != "deepseek mcp" || body["count"] != float64(5) || body["need_content"] != true {
		t.Errorf("upstream body = %v, want query/count/need_content passed through", body)
	}
	text := callText(t, resp)
	for _, want := range []string{
		`2 results for "deepseek mcp" (DeepSeek)`,
		"1. DeepSeek V4 released",
		"https://example.com/v4",
		"Example News · 2026-06-01T00:00:00+00:00 · score 2.4",
		"Longer model-friendly summary of the release.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("result text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "short snippet") {
		t.Errorf("snippet shown although summary exists:\n%s", text)
	}
	if atomic.LoadInt32(hits) != 1 {
		t.Errorf("upstream hits = %d, want 1", *hits)
	}
}

func TestCallSearchOmitsDefaultFields(t *testing.T) {
	var body map[string]any
	s, _, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprint(w, `{"results":[]}`)
	})
	resp := dispatchCall(t, s, `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q"}}}`)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if _, ok := body["count"]; ok {
		t.Errorf("count sent although unset: %v", body)
	}
	if _, ok := body["need_content"]; ok {
		t.Errorf("need_content sent although false: %v", body)
	}
	if text := callText(t, resp); text != "0 results for \"q\" (DeepSeek)\n" {
		t.Errorf("zero-result text = %q", text)
	}
}

func TestCallSearchContractViolationsNeverEgress(t *testing.T) {
	s, _, hits := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("contract violation reached the upstream API")
	})
	cases := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"web_search","arguments":{}}}`,                                 // query missing
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"web_search","arguments":{"query":""}}}`,                       // query empty
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q","count":0}}}`,            // count below 1
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q","count":51}}}`,           // count above 50
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q","need_content":"yes"}}}`, // wrong type
	}
	for _, line := range cases {
		resp := dispatchCall(t, s, line)
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Errorf("%s: error = %+v, want -32602", line, resp.Error)
		}
	}
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Errorf("upstream hits = %d, want 0 (invalid calls must not be billed)", n)
	}
}

func TestCallSearchUpstreamErrorIsToolError(t *testing.T) {
	s, _, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		fmt.Fprint(w, `{"error":{"message":"Insufficient Balance","type":"insufficient_balance","param":null,"code":"invalid_request_error"}}`)
	})
	resp := dispatchCall(t, s, `{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q"}}}`)
	if resp.Error != nil {
		t.Fatalf("upstream failure must be a tool error, not JSON-RPC error: %+v", resp.Error)
	}
	var res struct {
		IsError bool `json:"isError"`
	}
	_ = json.Unmarshal(resp.Result, &res)
	if !res.IsError {
		t.Fatalf("isError not set: %s", resp.Result)
	}
	if text := callText(t, resp); !strings.Contains(text, "HTTP 402") || !strings.Contains(text, "Insufficient Balance") {
		t.Errorf("error text = %q, want HTTP 402 + upstream message", text)
	}
}

func TestMissingKeyFailsClosedAtCallTime(t *testing.T) {
	s := &deepseekServer{client: http.DefaultClient, base: "http://127.0.0.1:1", key: ""} // unroutable base: must not be reached
	resp := dispatchCall(t, s, `{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q"}}}`)
	var res struct {
		IsError bool `json:"isError"`
	}
	_ = json.Unmarshal(resp.Result, &res)
	if !res.IsError {
		t.Fatalf("missing key must surface as tool error: %s", resp.Result)
	}
	if text := callText(t, resp); !strings.Contains(text, "DEEPSEEK_API_KEY") {
		t.Errorf("error text = %q, want the env-var guidance", text)
	}
}

func TestCallFetchHappyPathAndValidation(t *testing.T) {
	var body map[string]any
	s, _, hits := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tools/fetch" {
			t.Errorf("path = %q, want /v1/tools/fetch", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprint(w, `{"title":"Example article","content":"# Example article\n\nBody."}`)
	})
	resp := dispatchCall(t, s, `{"jsonrpc":"2.0","id":41,"method":"tools/call","params":{"name":"url_fetch","arguments":{"url":"https://example.com/a"}}}`)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if body["url"] != "https://example.com/a" {
		t.Errorf("upstream body = %v", body)
	}
	if text := callText(t, resp); text != "# Example article\n\n# Example article\n\nBody." {
		t.Errorf("fetch text = %q", text)
	}
	// Invalid targets are rejected before egress (documented fetch contract).
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"url_fetch","arguments":{"url":"ftp://example.com/a"}}}`,
		`{"jsonrpc":"2.0","id":43,"method":"tools/call","params":{"name":"url_fetch","arguments":{"url":"https://user:pass@example.com/a"}}}`,
		`{"jsonrpc":"2.0","id":44,"method":"tools/call","params":{"name":"url_fetch","arguments":{"url":"/relative"}}}`,
	} {
		resp := dispatchCall(t, s, line)
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Errorf("%s: error = %+v, want -32602", line, resp.Error)
		}
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Errorf("upstream hits = %d, want 1", n)
	}
}

func TestAPIErrorMessage(t *testing.T) {
	if got := apiErrorMessage([]byte(`{"error":{"message":"boom","code":"x"}}`)); got != "boom (code x)" {
		t.Errorf("structured message = %q", got)
	}
	if got := apiErrorMessage([]byte("plain text")); got != "plain text" {
		t.Errorf("raw fallback = %q", got)
	}
	if got := apiErrorMessage(nil); got != "<empty body>" {
		t.Errorf("empty fallback = %q", got)
	}
	long := strings.Repeat("x", 300)
	if got := apiErrorMessage([]byte(long)); len(got) != 200 {
		t.Errorf("raw prefix not trimmed to 200: %d", len(got))
	}
}

// TestRunServerDispatch covers the process entry: argument validation and
// the clean EOF exit for the only bundled server.
func TestRunServerDispatch(t *testing.T) {
	var out, errOut strings.Builder
	if code := RunServer(nil, strings.NewReader(""), &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "usage: mcp-server") {
		t.Errorf("no args: code=%d stderr=%q", code, errOut.String())
	}
	errOut.Reset()
	if code := RunServer([]string{"nope"}, strings.NewReader(""), &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "unknown bundled server") {
		t.Errorf("unknown server: code=%d stderr=%q", code, errOut.String())
	}
	errOut.Reset()
	if code := RunServer([]string{"deepseek-search"}, strings.NewReader(""), &out, &errOut); code != 0 || out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("EOF exit: code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
}

// TestDeepSeekChildProc is the subprocess entry for the end-to-end test
// below: MP_DEEPSEEK_CHILD=1 turns this test into the bundled server itself,
// exactly as the gateway's stdio transport would spawn the deployed binary
// (minimal env + the configured env entries).
func TestDeepSeekChildProc(t *testing.T) {
	if os.Getenv("MP_DEEPSEEK_CHILD") != "1" {
		return
	}
	if err := ServeDeepSeek(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "child server: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// TestDeepSeekChildEndToEnd spawns this test binary as the deepseek-search
// stdio child (like `mcp test` / the gateway would), drives the full
// initialize → notification → tools/call exchange over real pipes, and
// verifies the credential env contract end to end: the key the gateway
// injects via ${account.api_key} is the one that reaches the API.
func TestDeepSeekChildEndToEnd(t *testing.T) {
	var sawAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"results":[{"rerank_score":2.0,"title":"Child hit","url":"https://example.com/c","summary":"via spawned child","site_name":"Ex","date":"2026-01-02T00:00:00+00:00"}]}`)
	}))
	defer ts.Close()

	cmd := exec.Command(os.Args[0], "-test.run=TestDeepSeekChildProc", "--")
	cmd.Env = []string{
		"MP_DEEPSEEK_CHILD=1",
		"DEEPSEEK_API_KEY=pool-injected-key",
		"DEEPSEEK_BASE_URL=" + ts.URL,
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var childErr strings.Builder
	cmd.Stderr = &childErr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = stdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		}
	})
	reader := bufio.NewReader(stdout)

	send := func(line string) {
		if _, err := io.WriteString(stdin, line+"\n"); err != nil {
			t.Fatalf("write %s: %v", line, err)
		}
	}
	read := func() map[string]any {
		raw, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read response line: %v (child stderr: %s)", err, childErr.String())
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatalf("parse response %q: %v", raw, err)
		}
		return v
	}

	send(initializeLine("1", "2025-03-26"))
	init := read()
	if init["error"] != nil {
		t.Fatalf("initialize failed: %v", init)
	}

	// The notification must stay unanswered: the next line on stdout has to
	// be the ping response, proving no stray frame interleaved.
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	ping := read()
	if fmt.Sprint(ping["id"]) != "2" {
		t.Fatalf("expected ping response id 2 first, got %v", ping)
	}

	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"child e2e"}}}`)
	call := read()
	if call["error"] != nil {
		t.Fatalf("tools/call failed: %v", call)
	}
	if sawAuth != "Bearer pool-injected-key" {
		t.Errorf("Authorization seen by API = %q, want the env-injected pool key", sawAuth)
	}
	result, _ := json.Marshal(call["result"])
	if !strings.Contains(string(result), "Child hit") || !strings.Contains(string(result), "via spawned child") {
		t.Errorf("call result missing upstream content: %s", result)
	}

	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	waited = true
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child exit: %v (stderr: %s)", err, childErr.String())
	}
}

// r6_frame_bound_test.go covers the write-side guard itself (R6 F9): fitting
// lines pass untouched, an oversized tool result keeps the longest prefix that
// fits, and a line that cannot be cut degrades to a compact error.

// TestR6BoundFrameLeavesFittingLinesAlone: a line under the budget is
// returned byte-for-byte (no re-render, no marker) — the common path.
func TestR6BoundFrameLeavesFittingLinesAlone(t *testing.T) {
	for _, resp := range [][]byte{
		mcpkg.BuildResultResponse(json.RawMessage(`5`), toolText(strings.Repeat("a", 1000))),
		mcpkg.BuildErrorResponse(json.RawMessage(`5`), -32602, "invalid params: count must be an integer 1-50"),
	} {
		if got := boundFrame(resp); !bytes.Equal(got, resp) {
			t.Fatalf("fitting line rewritten:\n got %s\nwant %s", got, resp)
		}
	}
}

// TestR6TruncateToolResultKeepsMaximalPrefix: the cut keeps the longest
// prefix that fits the limit for every text shape the tools emit.
func TestR6TruncateToolResultKeepsMaximalPrefix(t *testing.T) {
	const limit = 300
	id := json.RawMessage(`5`)
	for _, tc := range []struct {
		name    string
		text    string
		isError bool
	}{
		{"plain ascii", strings.Repeat("a", 1000), false},
		{"escape-heavy (< & \" expand 6x)", strings.Repeat(`<&"`, 200), false},
		{"control characters (\\n expands 2x)", strings.Repeat("line\n", 200), false},
		{"multi-byte runes", strings.Repeat("中文", 300), false},
		{"upstream error result keeps isError", strings.Repeat("z", 1000), true},
	} {
		line := truncateToolResult(id, []textBlock{{Type: "text", Text: tc.text}}, tc.isError, limit)
		if len(line) > limit {
			t.Fatalf("%s: truncated line is %d bytes, over the %d-byte limit", tc.name, len(line), limit)
		}
		if len(line) < limit-64 {
			t.Fatalf("%s: truncated line is %d bytes of a %d-byte budget (cut more than needed)", tc.name, len(line), limit)
		}
		var resp struct {
			ID     json.RawMessage `json:"id"`
			Result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("%s: truncated line is not valid JSON: %v", tc.name, err)
		}
		if string(resp.ID) != "5" || len(resp.Result.Content) != 1 || resp.Result.IsError != tc.isError {
			t.Fatalf("%s: truncated result = id %s, %d blocks, isError %v", tc.name, resp.ID, len(resp.Result.Content), resp.Result.IsError)
		}
		text := resp.Result.Content[0].Text
		at := strings.Index(text, r6MarkerPrefix)
		if at < 0 {
			t.Fatalf("%s: no truncation marker in %q", tc.name, text)
		}
		kept := text[:at]
		var omitted int
		if _, err := fmt.Sscanf(text[at:], r6MarkerPrefix+"%d bytes omitted", &omitted); err != nil {
			t.Fatalf("%s: marker %q: %v", tc.name, text[at:], err)
		}
		if !strings.HasPrefix(tc.text, kept) || len(kept)+omitted != len(tc.text) {
			t.Fatalf("%s: kept %d + omitted %d do not reconstruct the %d-byte text", tc.name, len(kept), omitted, len(tc.text))
		}
		if !utf8.ValidString(kept) || strings.ContainsRune(kept, utf8.RuneError) {
			t.Fatalf("%s: truncation split a multi-byte rune: %q", tc.name, kept[max(0, len(kept)-12):])
		}
	}
}

// TestR6BoundFrameDropsUnshrinkableResponse: a line that cannot be cut (not a
// text tool result, or text blocks that stay over the limit when emptied)
// degrades to a compact JSON-RPC error carrying the request id — still valid
// and bounded, never the oversized line.
func TestR6BoundFrameDropsUnshrinkableResponse(t *testing.T) {
	id := json.RawMessage(`5`)
	dropped := boundFrame(mcpkg.BuildErrorResponse(id, -32602, strings.Repeat("m", mcpkg.MaxFrameBytes+1)))
	if len(dropped)+1 > deepseekMaxLineBytes {
		t.Fatalf("replacement for an oversized line is itself %d bytes", len(dropped))
	}
	var resp rpcResponse
	if err := json.Unmarshal(dropped, &resp); err != nil {
		t.Fatalf("replacement is not valid JSON: %v", err)
	}
	if string(resp.ID) != "5" || resp.Error == nil || resp.Error.Code != -32000 || !strings.Contains(resp.Error.Message, "frame limit") {
		t.Fatalf("replacement = %s, want a -32000 error for id 5 naming the frame limit", dropped)
	}

	// Multi-block result whose earlier blocks alone exceed the limit.
	line := truncateToolResult(id, []textBlock{{Type: "text", Text: strings.Repeat("a", 400)}, {Type: "text", Text: "tail"}}, false, 300)
	if !bytes.Equal(line, dropped) {
		t.Fatalf("unshrinkable multi-block result = %s, want the compact error %s", line, dropped)
	}
	// A block that is not text cannot be cut either.
	withImage := mcpkg.BuildResultResponse(id, json.RawMessage(`{"content":[{"type":"image","data":"`+strings.Repeat("A", mcpkg.MaxFrameBytes+1)+`","mimeType":"image/png"}]}`))
	if got := boundFrame(withImage); !bytes.Equal(got, dropped) {
		t.Fatalf("oversized non-text result = %q, want the compact error", got)
	}
}

// r6_frame_limit_test.go pins the child side of the stdio frame contract
// (R6 F9): every line the bundled server writes stays below the gateway's
// frame bound. An oversized tool result degrades to truncated content with a
// recognizable marker instead of a line the gateway's read loop kills the
// whole session on.

// r6MarkerPrefix is the recognizable start of the truncation notice.
const r6MarkerPrefix = "\n\n[truncated: "

const (
	r6InitLine   = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	r6FetchLine  = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"url_fetch","arguments":{"url":"https://example.com/big"}}}`
	r6SearchLine = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"big","need_content":true}}}`
	r6PingLine   = `{"jsonrpc":"2.0","id":3,"method":"ping"}`
)

// r6FrameAPI is a fake DeepSeek API whose fetch page AND search result carry
// the given content (the credential contract is asserted per request).
func r6FrameAPI(t *testing.T, content string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", got)
		}
		var payload any
		switch r.URL.Path {
		case "/v1/tools/fetch":
			payload = map[string]any{"title": "Big page", "content": content}
		case "/v1/tools/search":
			payload = map[string]any{"results": []map[string]any{{"title": "Big hit", "url": "https://example.com/big", "content": content}}}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// r6ServeInProcess drives ServeDeepSeek over the stdin lines and returns the
// response lines (newline excluded), paired with the requests in order.
func r6ServeInProcess(t *testing.T, api *httptest.Server, lines ...string) [][]byte {
	t.Helper()
	t.Setenv(deepseekAPIKeyEnv, "test-key")
	t.Setenv(deepseekBaseURLEnv, api.URL)
	var out bytes.Buffer
	if err := ServeDeepSeek(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatalf("ServeDeepSeek: %v", err)
	}
	return bytes.Split(bytes.TrimSuffix(out.Bytes(), []byte("\n")), []byte("\n"))
}

// r6RequireTruncated asserts that line is the bounded, valid, truncated form
// of a tools/call result whose complete text would have been full: the kept
// text is a prefix of full and the marker names exactly the rest.
func r6RequireTruncated(t *testing.T, line []byte, full string) {
	t.Helper()
	if len(line)+1 > mcpkg.MaxFrameBytes {
		t.Fatalf("response line is %d bytes (+newline): the gateway drops lines at %d and kills the session", len(line), mcpkg.MaxFrameBytes)
	}
	if len(line)+1 > deepseekMaxLineBytes {
		t.Fatalf("response line is %d bytes (+newline), over the child's own %d-byte line budget", len(line), deepseekMaxLineBytes)
	}
	if len(line) < deepseekMaxLineBytes-1<<10 {
		t.Fatalf("truncated line uses only %d of its %d-byte budget (cut far more than needed)", len(line), deepseekMaxLineBytes)
	}
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("truncated line is not valid JSON: %v", err)
	}
	if string(resp.ID) != "2" || resp.Error != nil {
		t.Fatalf("truncated answer = id %s error %+v, want the result for id 2", resp.ID, resp.Error)
	}
	text := callText(t, resp)
	at := strings.Index(text, r6MarkerPrefix)
	if at < 0 {
		t.Fatalf("truncated result carries no marker; text ends %q", text[max(0, len(text)-80):])
	}
	kept, marker := text[:at], text[at:]
	var omitted int
	if _, err := fmt.Sscanf(marker, r6MarkerPrefix+"%d bytes omitted", &omitted); err != nil {
		t.Fatalf("marker %q does not name the omitted byte count: %v", marker, err)
	}
	if !strings.HasPrefix(full, kept) {
		t.Fatal("kept text is not a prefix of the complete result")
	}
	if len(kept)+omitted != len(full) || omitted == 0 {
		t.Fatalf("marker reports %d omitted bytes with %d kept, want them to add up to the %d-byte result", omitted, len(kept), len(full))
	}
	if !utf8.ValidString(kept) || strings.ContainsRune(kept, utf8.RuneError) {
		t.Fatal("truncation split a multi-byte rune")
	}
}

// TestR6OversizedFetchIsTruncatedToFrame: a url_fetch page larger than the
// gateway frame bound (and under the API read bound) is answered with its
// maximal fitting prefix plus the truncation marker — valid JSON, below the
// bound — through the real render/write path.
func TestR6OversizedFetchIsTruncatedToFrame(t *testing.T) {
	content := strings.Repeat("x", mcpkg.MaxFrameBytes+1<<20)
	lines := r6ServeInProcess(t, r6FrameAPI(t, content), r6InitLine, r6FetchLine)
	if len(lines) != 2 {
		t.Fatalf("%d response lines, want one per request", len(lines))
	}
	r6RequireTruncated(t, lines[1], "# Big page\n\n"+content)
}

// TestR6EscapeHeavyFetchIsTruncatedToFrame: the cut follows the ENCODED size.
// This page is only 3 MiB raw — well under the frame bound — but every byte
// is `<`, which JSON expands sixfold (`\u003c`), so the line is 18 MiB: a
// clamp on raw length would let it through and kill the session.
func TestR6EscapeHeavyFetchIsTruncatedToFrame(t *testing.T) {
	content := strings.Repeat("<", 3<<20)
	if encoded, _ := json.Marshal(content); len(encoded) <= mcpkg.MaxFrameBytes {
		t.Fatalf("fixture encodes to %d bytes: not over the frame bound", len(encoded))
	}
	if len(content) >= mcpkg.MaxFrameBytes {
		t.Fatalf("fixture is %d bytes raw: a raw-length clamp would truncate it anyway", len(content))
	}
	lines := r6ServeInProcess(t, r6FrameAPI(t, content), r6InitLine, r6FetchLine)
	r6RequireTruncated(t, lines[1], "# Big page\n\n"+content)
}

// TestR6OversizedSearchIsTruncatedToFrame: the guard sits at the write
// convergence point, so web_search results (need_content) take the same cut.
func TestR6OversizedSearchIsTruncatedToFrame(t *testing.T) {
	content := strings.Repeat("y", mcpkg.MaxFrameBytes+1<<20)
	lines := r6ServeInProcess(t, r6FrameAPI(t, content), r6InitLine, r6SearchLine)
	full := renderSearchResults("big", []searchResult{{Title: "Big hit", URL: "https://example.com/big", Content: content}})
	r6RequireTruncated(t, lines[1], full)
}

// TestR6DeepSeekChildOversizedFrameKeepsSessionAlive is the finding end to
// end: the bundled server as a real stdio child of the gateway's StdioConn
// answers an oversized url_fetch with a bounded line, so the parent neither
// hits ErrTooLong nor kills the child — the session keeps serving.
func TestR6DeepSeekChildOversizedFrameKeepsSessionAlive(t *testing.T) {
	content := strings.Repeat("x", mcpkg.MaxFrameBytes+1<<20)
	// The conn owns a read-loop goroutine and the API its server goroutines:
	// both must be gone once their Close ran (cleanups fire LIFO — the conn's
	// Close, then the API server's, then this check).
	baseline := testsyn.Goroutines()
	t.Cleanup(func() { testsyn.LeakCheck(t, baseline, "oversized-frame child conn") })
	api := r6FrameAPI(t, content)
	conn, err := mcpkg.StartStdio(
		[]string{os.Args[0], "-test.run=^TestDeepSeekChildProc$"},
		[]string{
			"MP_DEEPSEEK_CHILD=1",
			deepseekAPIKeyEnv + "=test-key",
			deepseekBaseURLEnv + "=" + api.URL,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if init, err := conn.Call(ctx, []byte(initializeLine("1", "2025-03-26"))); err != nil || !strings.Contains(string(init), "model-proxy-deepseek-search") {
		t.Fatalf("initialize through the gateway conn = %q, %v", init, err)
	}
	resp, err := conn.Call(ctx, []byte(r6FetchLine))
	if err != nil {
		t.Fatalf("url_fetch of an oversized page = %v (the gateway killed the child on an oversized frame)", err)
	}
	r6RequireTruncated(t, resp, "# Big page\n\n"+content)
	if ping, err := conn.Call(ctx, []byte(r6PingLine)); err != nil || !strings.Contains(string(ping), `"id":3`) {
		t.Fatalf("session did not survive the oversized page: ping = %q, %v", ping, err)
	}
}
