package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"model-proxy/internal/cli/clitest"
)

// runStdioChild serves newline-delimited JSON-RPC on stdin/stdout for the
// stdio `mcp test` probe, echoing its CHILD_KEY env in the tool result.
func runStdioChild() int {
	scanner := bufio.NewScanner(os.Stdin)
	writer := bufio.NewWriter(os.Stdout)
	for scanner.Scan() {
		var v struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &v); err != nil {
			continue
		}
		switch v.Method {
		case "initialize":
			if os.Getenv("MCP_STDIO_CHILD") == "dies" {
				// A backend dying on its key prints what it was handed.
				fmt.Fprintf(os.Stderr, "boot failed: key=%s\n", os.Getenv("CHILD_KEY"))
				os.Exit(7)
			}
			if os.Getenv("MCP_STDIO_CHILD") == "no-proto" {
				// A response frame (id + result) whose result lacks
				// protocolVersion: delivered to the caller, rejected by the
				// parser.
				fmt.Fprintf(writer, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", v.ID)
				break
			}
			fmt.Fprintf(writer, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"fake-stdio","version":"3.1"}}}`+"\n", v.ID)
		case "tools/list":
			fmt.Fprintf(writer, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"image_analysis","inputSchema":{"type":"object"}}]}}`+"\n", v.ID)
		}
		writer.Flush()
	}
	return 0
}

func mcpListConfig(zsURL, exaURL string) string {
	return fmt.Sprintf(`
listen: 127.0.0.1:1
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.com/api/v1}
mcp:
  zs:
    provider: zhipu
    url: %s
  exa:
    url: %s
    auth: none
`, zsURL, exaURL)
}

func TestMCPList(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, mcpListConfig("https://open.bigmodel.cn/api/mcp/web_search_prime/mcp", "https://mcp.exa.ai/mcp"))
	out := clitest.GrabStdout(t, func() {
		RunMCP([]string{"list", "--config", cfgPath})
	})
	for _, want := range []string{"zs", "exa", "provider", "zhipu", "none", "web_search_prime"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}
}

func TestMCPListEmpty(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, `
listen: 127.0.0.1:1
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.com/api/v1}
`)
	out := clitest.GrabStdout(t, func() {
		RunMCP([]string{"list", "--config", cfgPath})
	})
	if !strings.Contains(out, "no mcp servers configured") {
		t.Fatalf("stdout=%q", out)
	}
}

// fakeHandshakeServer answers the MCP handshake for `mcp test`, enforcing the
// expected credential.
func fakeHandshakeServer(wantAuth string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wantAuth != "" && r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		body := make([]byte, 0, 4096)
		chunk := make([]byte, 4096)
		for {
			n, err := r.Body.Read(chunk)
			body = append(body, chunk[:n]...)
			if err != nil {
				break
			}
		}
		switch s := string(body); {
		case strings.Contains(s, `"initialize"`):
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"fake-mcp","version":"9.9"}}}`))
		case strings.Contains(s, "notifications/initialized"):
			w.WriteHeader(http.StatusAccepted)
		case strings.Contains(s, "tools/list"):
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"search"},{"name":"read"}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestMCPTestProviderBacked(t *testing.T) {
	up := fakeHandshakeServer("Bearer pool-key-1")
	defer up.Close()
	clitest.SetPoolHome(t, t.TempDir())
	clitest.WritePoolFile(t, "zhipu", "zhipu", "pool-key-1")
	cfgPath := clitest.WriteTempConfig(t, mcpListConfig(up.URL, "https://mcp.exa.ai/mcp"))

	out := clitest.GrabStdout(t, func() {
		RunMCP([]string{"test", "zs", "--config", cfgPath})
	})
	for _, want := range []string{"fake-mcp", "9.9", "2 tools", "search", "read", "via zhipu"} {
		if !strings.Contains(out, want) {
			t.Errorf("test output missing %q:\n%s", want, out)
		}
	}
}

func TestMCPTestAuthNone(t *testing.T) {
	up := fakeHandshakeServer("") // no credential expected
	defer up.Close()
	clitest.SetPoolHome(t, t.TempDir())
	cfgPath := clitest.WriteTempConfig(t, mcpListConfig("https://x.invalid/mcp", up.URL))

	out := clitest.GrabStdout(t, func() {
		RunMCP([]string{"test", "exa", "--config", cfgPath})
	})
	if !strings.Contains(out, "fake-mcp") {
		t.Fatalf("auth:none test failed:\n%s", out)
	}
	if strings.Contains(out, "via ") {
		t.Errorf("auth:none must not name an account:\n%s", out)
	}
}

func TestMCPTestUnknownServer(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, mcpListConfig("https://x.invalid/mcp", "https://x.invalid/mcp"))
	_, stderr, code := clitest.RunCLI(t, "mcp", cfgPath, "test", "ghost")
	if code == 0 || !strings.Contains(stderr, `no mcp server "ghost"`) {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

func TestMCPUnknownSubcommand(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, mcpListConfig("https://x.invalid/mcp", "https://x.invalid/mcp"))
	_, stderr, code := clitest.RunCLI(t, "mcp", cfgPath, "bogus")
	if code == 0 || !strings.Contains(stderr, `unknown mcp subcommand`) {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

// customHeaderConfig adds a volcengine-style custom-auth-header server.
func customHeaderConfig(upURL string) string {
	return fmt.Sprintf(`
listen: 127.0.0.1:1
providers:
  volcengine: {provider_id: volcengine, openai_base_url: https://example.com/api/v3}
mcp:
  dp:
    provider: volcengine
    url: %s
    auth_header: X-Agent-Plan-Key
`, upURL)
}

// fakePlanKeyServer expects the raw key under X-Agent-Plan-Key (no Authorization).
func fakePlanKeyServer(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Agent-Plan-Key") != "plan-key-9" || r.Header.Get("Authorization") != "" {
			http.Error(w, "bad auth", http.StatusUnauthorized)
			return
		}
		body := make([]byte, 0, 4096)
		chunk := make([]byte, 4096)
		for {
			n, err := r.Body.Read(chunk)
			body = append(body, chunk[:n]...)
			if err != nil {
				break
			}
		}
		if strings.Contains(string(body), `"initialize"`) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"datapro","version":"1.0"}}}`))
			return
		}
		if strings.Contains(string(body), "tools/list") {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"dataPro_search"}]}}`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
}

func TestMCPTestCustomAuthHeader(t *testing.T) {
	up := fakePlanKeyServer(t)
	defer up.Close()
	clitest.SetPoolHome(t, t.TempDir())
	clitest.WritePoolFile(t, "volcengine", "volcengine", "plan-key-9")
	cfgPath := clitest.WriteTempConfig(t, customHeaderConfig(up.URL))

	out := clitest.GrabStdout(t, func() {
		RunMCP([]string{"test", "dp", "--config", cfgPath})
	})
	for _, want := range []string{"datapro", "1 tools", "dataPro_search", "via volcengine"} {
		if !strings.Contains(out, want) {
			t.Errorf("custom-header output missing %q:\n%s", want, out)
		}
	}
}

func TestMCPTestDisabledServer(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, `
listen: 127.0.0.1:1
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.com/api/v1}
mcp:
  off: {provider: zhipu, url: https://x.invalid/mcp, enabled: false}
`)
	_, stderr, code := clitest.RunCLI(t, "mcp", cfgPath, "test", "off")
	if code == 0 || !strings.Contains(stderr, "disabled") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

func TestMCPTestNoAccount(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, mcpListConfig("https://x.invalid/mcp", "https://x.invalid/mcp"))
	// Fresh empty HOME (RunCLI pins one): the provider exists but has no
	// credential, so AuthHeaders fails closed at request time.
	_, stderr, code := clitest.RunCLI(t, "mcp", cfgPath, "test", "zs")
	if code == 0 || !strings.Contains(stderr, "not logged in") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

func TestMCPTestUpstreamError(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad key", http.StatusUnauthorized)
	}))
	defer up.Close()
	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "pool-key-1")
	cfgPath := clitest.WriteTempConfig(t, mcpListConfig(up.URL, up.URL))
	_, stderr, code := clitest.RunCLIWithHome(t, home, "mcp", cfgPath, "test", "zs")
	if code == 0 || !strings.Contains(stderr, "401") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

// relayProxy is a minimal forward proxy for the offline `mcp test`: it counts
// the requests relayed through it and forwards them to the origin directly.
func newRelayProxy(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	hits := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		out := r.Clone(r.Context())
		out.RequestURI = ""
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for key, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

// TestMCPTestHonorsProxyURL: the offline `mcp test` sends its handshake through
// the same proxy the daemon forwards this server's traffic through
// (mcpClientFor): the server's own proxy_url, else its provider's proxy_url,
// else the global chain. On the global chain alone it tested a different path
// than the daemon serves.
func TestMCPTestHonorsProxyURL(t *testing.T) {
	up := fakeHandshakeServer("Bearer pool-key-1")
	defer up.Close()
	serverProxy, serverProxyHits := newRelayProxy(t)
	providerProxy, providerProxyHits := newRelayProxy(t)
	clitest.SetPoolHome(t, t.TempDir())
	clitest.WritePoolFile(t, "zhipu", "zhipu", "pool-key-1")

	// test runs `mcp test` on one provider-backed server and reports how many
	// handshake requests each proxy relayed.
	test := func(t *testing.T, providerProxyURL, serverProxyURL string) (viaServer, viaProvider int64) {
		t.Helper()
		cfgPath := clitest.WriteTempConfig(t, fmt.Sprintf(`
listen: 127.0.0.1:1
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.com/api/v1, proxy_url: %q}
mcp:
  srv:
    provider: zhipu
    url: %s
    proxy_url: %q
`, providerProxyURL, up.URL, serverProxyURL))
		before := [2]int64{serverProxyHits.Load(), providerProxyHits.Load()}
		out := clitest.GrabStdout(t, func() {
			RunMCP([]string{"test", "srv", "--config", cfgPath})
		})
		if !strings.Contains(out, "fake-mcp") {
			t.Fatalf("handshake failed:\n%s", out)
		}
		return serverProxyHits.Load() - before[0], providerProxyHits.Load() - before[1]
	}

	t.Run("server proxy_url wins over the provider's", func(t *testing.T) {
		viaServer, viaProvider := test(t, providerProxy.URL, serverProxy.URL)
		if viaServer == 0 || viaProvider != 0 {
			t.Fatalf("handshake requests via server proxy=%d provider proxy=%d, want the server's own proxy_url to carry them all (mcp test ignored mcp.srv.proxy_url)", viaServer, viaProvider)
		}
	})
	t.Run("provider proxy_url when the server has none", func(t *testing.T) {
		viaServer, viaProvider := test(t, providerProxy.URL, "")
		if viaProvider == 0 || viaServer != 0 {
			t.Fatalf("handshake requests via server proxy=%d provider proxy=%d, want the provider's proxy_url to carry them (mcp test ignored providers.zhipu.proxy_url)", viaServer, viaProvider)
		}
	})
	t.Run("global chain when neither is set", func(t *testing.T) {
		viaServer, viaProvider := test(t, "", "")
		if viaServer != 0 || viaProvider != 0 {
			t.Fatalf("handshake requests via server proxy=%d provider proxy=%d, want 0 (no override: the global chain)", viaServer, viaProvider)
		}
	})
}

func TestMCPTestMissingUsageArg(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, mcpListConfig("https://x.invalid/mcp", "https://x.invalid/mcp"))
	_, stderr, code := clitest.RunCLI(t, "mcp", cfgPath, "test")
	if code == 0 || !strings.Contains(stderr, "usage: model-proxy mcp test") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

func TestMCPListShowsRoutes(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, `
listen: 127.0.0.1:1
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.com/api/v1}
mcp:
  zs: {provider: zhipu, url: https://example.com/mcp}
  exa: {url: https://mcp.exa.ai/mcp, auth: none}
mcp_routes:
  web-search:
    targets:
      - {mcp: zs, tools: {web_search: web_search_prime}}
      - {mcp: exa, tools: {web_search: web_search_exa}}
`)
	out := clitest.GrabStdout(t, func() {
		RunMCP([]string{"list", "--config", cfgPath})
	})
	for _, want := range []string{"ROUTE", "web-search", "zs (1 tools)", "exa (1 tools)", "→"} {
		if !strings.Contains(out, want) {
			t.Errorf("route list output missing %q:\n%s", want, out)
		}
	}
}

func TestMCPTestRejectsRoute(t *testing.T) {
	cfgPath := clitest.WriteTempConfig(t, `
listen: 127.0.0.1:1
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.com/api/v1}
mcp:
  zs: {provider: zhipu, url: https://example.com/mcp}
mcp_routes:
  web-search:
    targets:
      - {mcp: zs, tools: {web_search: web_search_prime}}
`)
	_, stderr, code := clitest.RunCLI(t, "mcp", cfgPath, "test", "web-search")
	if code == 0 || !strings.Contains(stderr, "aggregated route") || !strings.Contains(stderr, "zs") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

func TestMCPTestStdio(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	clitest.WritePoolFile(t, "zhipu", "zhipu", "pool-key-1")
	t.Setenv("MCP_STDIO_CHILD", "1") // env: values are indirection-only (literals rejected)
	cfgPath := clitest.WriteTempConfig(t, `
listen: 127.0.0.1:1
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.com/api/v1}
mcp:
  vision:
    transport: stdio
    provider: zhipu
    command: ["`+os.Args[0]+`", "-test.run=TestHelperProcess"]
    env:
      MCP_STDIO_CHILD: env:MCP_STDIO_CHILD
      CHILD_KEY: ${account.api_key}
`)
	out := clitest.GrabStdout(t, func() {
		RunMCP([]string{"test", "vision", "--config", cfgPath})
	})
	for _, want := range []string{"fake-stdio", "3.1", "stdio", "1 tools", "image_analysis", "via zhipu"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdio test output missing %q:\n%s", want, out)
		}
	}
}

// stdioChildConfig builds a provider-backed stdio server config whose command
// is this test binary in fake-child mode (mode selected via the MCP_STDIO_CHILD
// env indirection; env values are indirection-only, literals are rejected).
func stdioChildConfig(provider string) string {
	return `
listen: 127.0.0.1:1
providers:
  ` + provider + `: {provider_id: ` + provider + `, openai_base_url: https://example.com/api/v1}
mcp:
  vision:
    transport: stdio
    provider: ` + provider + `
    command: ["` + os.Args[0] + `", "-test.run=TestHelperProcess"]
    env:
      MCP_STDIO_CHILD: env:MCP_STDIO_CHILD
`
}

// TestMCPTestStdioInitializeRejected: a stdio child that answers initialize
// with a response frame lacking protocolVersion must exit 1 with the
// initialize error naming the server — not panic, not hang (CLI.md §13b).
func TestMCPTestStdioInitializeRejected(t *testing.T) {
	home := t.TempDir()
	// The key indirection (${account.api_key} in sibling tests) is resolved
	// from the pool, so a pool file must exist before the child is spawned.
	clitest.SetPoolHome(t, home)
	clitest.WritePoolFile(t, "zhipu", "zhipu", "pool-key-1")
	t.Setenv("MCP_STDIO_CHILD", "no-proto")
	cfgPath := clitest.WriteTempConfig(t, stdioChildConfig("zhipu"))

	_, stderr, code := clitest.RunCLIWithHome(t, home, "mcp", cfgPath, "test", "vision")
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n--- stderr ---\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "initialize: no protocolVersion in response") {
		t.Errorf("stderr = %q, want the no-protocolVersion initialize error", stderr)
	}
}

// TestMCPTestStdioOAuthProviderCannotSupplyKey: a provider-backed stdio server
// must inject the account key into the child env — OAuth/SSO providers (aqp,
// codex) have no raw API key to hand out, so the probe must exit 1 with the
// apikey-only guidance BEFORE spawning any child.
func TestMCPTestStdioOAuthProviderCannotSupplyKey(t *testing.T) {
	t.Setenv("MCP_STDIO_CHILD", "1")
	cfgPath := clitest.WriteTempConfig(t, `
listen: 127.0.0.1:1
providers:
  aqp:
    openai_base_url: https://example.invalid/compass-api/v1
    provider_id: aqp
    aqp_mint_url: https://example.invalid/api/v1/cqp/ccswitch/api_key/get_or_generate
mcp:
  vision:
    transport: stdio
    provider: aqp
    command: ["true"]
    env:
      MCP_STDIO_CHILD: env:MCP_STDIO_CHILD
`)

	_, stderr, code := clitest.RunCLI(t, "mcp", cfgPath, "test", "vision")
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n--- stderr ---\n%s", code, stderr)
	}
	if !strings.Contains(stderr, `provider "aqp" cannot supply a raw API key (apikey providers only)`) {
		t.Errorf("stderr = %q, want the apikey-only guidance", stderr)
	}
}

// TestMCPTestStdioChildDiesReportsRedactedStderr: when the child dies while
// answering initialize, the probe must say how it died and show the stderr
// that explains it — with the account key the child was handed masked. Before
// the fix it printed only "initialize: stdio: child exited": an operator
// could not tell a missing runtime from a rejected key.
func TestMCPTestStdioChildDiesReportsRedactedStderr(t *testing.T) {
	home := t.TempDir()
	clitest.SetPoolHome(t, home)
	const key = "pool-key-0123456789abcdef"
	clitest.WritePoolFile(t, "zhipu", "zhipu", key)
	t.Setenv("MCP_STDIO_CHILD", "dies")
	cfgPath := clitest.WriteTempConfig(t, `
listen: 127.0.0.1:1
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://example.com/api/v1}
mcp:
  vision:
    transport: stdio
    provider: zhipu
    command: ["`+os.Args[0]+`", "-test.run=TestHelperProcess"]
    env:
      MCP_STDIO_CHILD: env:MCP_STDIO_CHILD
      CHILD_KEY: ${account.api_key}
`)

	_, stderr, code := clitest.RunCLIWithHome(t, home, "mcp", cfgPath, "test", "vision")
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n--- stderr ---\n%s", code, stderr)
	}
	for _, want := range []string{"initialize: stdio: child exited (exit status 7)", "boot failed", "<redacted:CHILD_KEY>"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to carry %q", stderr, want)
		}
	}
	if strings.Contains(stderr, key) {
		t.Errorf("stderr leaks the account key the child was handed: %q", stderr)
	}
}
