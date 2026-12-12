package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	"model-proxy/internal/testsyn"
)

// The aqp key lived 50 minutes behind a hard-coded constant and was re-minted
// on the request path, under the provider's mutex. When the mint endpoint
// stalled (2026-12-07 19:03, 12-08 19:07, 12-09 19:08: a TLS handshake
// timeout of 10s, a client timeout of 30s), every aqp request arriving
// meanwhile queued on that mutex for the rest of the stall and then failed —
// 12-09: 106 aqp hops of 48 requests failed, 35 of them after a 5–10s wait;
// 12-08: 32 failed, 15 of them after a 15–30s wait. A key is now replaced by
// a loop the proxy lifecycle owns, off the request path, when it reaches
// providers.<name>.aqp_key_ttl (default 6h).

// keyMintStub is a compass mint endpoint. It numbers each mint's arrival on a
// channel, answers with a key named after that number, and can be told to
// answer 401, or to never answer until the client gives up.
type keyMintStub struct {
	t        *testing.T
	url      string
	mu       sync.Mutex
	calls    int
	fail     bool
	hold     bool
	released chan struct{}
	arrived  chan int
	canceled chan int
}

func newKeyMintStub(t *testing.T) *keyMintStub {
	t.Helper()
	stub := &keyMintStub{
		t:        t,
		released: make(chan struct{}),
		arrived:  make(chan int, 16),
		canceled: make(chan int, 16),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.calls++
		n := stub.calls
		fail, hold := stub.fail, stub.hold
		stub.mu.Unlock()
		stub.arrived <- n
		// A server request's context ends on the client's disconnect only
		// once its body has been consumed — the hold below waits for that.
		_, _ = io.Copy(io.Discard, r.Body)
		if hold {
			select {
			case <-r.Context().Done():
				stub.canceled <- n
			case <-stub.released:
			}
			return
		}
		if fail {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("content-type", "application/json")
		fmt.Fprintf(w, `{"retcode":0,"data":{"api_key":"stub-key-%d","project_id":"p1"}}`, n)
	}))
	t.Cleanup(srv.Close)
	// Runs before the server's cleanup (registered later), so no handler is
	// left parked on the hold when the server closes.
	t.Cleanup(func() { close(stub.released) })
	stub.url = srv.URL
	return stub
}

func (s *keyMintStub) set(fail, hold bool) {
	s.mu.Lock()
	s.fail, s.hold = fail, hold
	s.mu.Unlock()
}

func (s *keyMintStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// awaitMint waits until the n-th mint has reached the endpoint.
func (s *keyMintStub) awaitMint(n int) {
	s.t.Helper()
	for {
		select {
		case got := <-s.arrived:
			if got >= n {
				return
			}
		case <-time.After(5 * time.Second):
			s.t.Fatalf("mint %d never reached the endpoint (%d did)", n, s.count())
		}
	}
}

// writeAqpCookieStore writes a pooled aqp OAuth account with an SSO cookie
// (the cookie is a test literal).
func writeAqpCookieStore(t *testing.T, home string) {
	t.Helper()
	setPoolHome(t, home)
	writeOAuthPoolFile(t, "aqp", "aqp", "aqp-user", "aqp-user", `{"account_id":"aqp-user","sso_session_cookie":"SSO_C=test"}`)
}

// keyRefreshConfig is a config with one REAL aqp provider minting against
// mintURL (ttl = its aqp_key_ttl, empty = unset) beside a provider that mints
// nothing. The aqp provider has no openai_base_url: the wire probe a
// production boot runs would mint through the request path too, and here the
// loop is to be the only mint.
func keyRefreshConfig(mintURL, ttl string) *configdomain.Config {
	aqp := configdomain.Provider{Provider: "aqp", AqpMintURL: mintURL}
	if ttl != "" {
		aqp.AqpKeyTTL = ttl
	}
	return &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"aqp":    aqp,
			"static": {OpenAIBaseURL: "http://upstream.invalid", Provider: "static", Models: []string{"m"}},
		},
	}
}

// newKeyRefreshHome gives the process a fresh HOME holding the aqp cookie
// store, so the provider built from the config mints against the stub, and a
// fresh models.dev cache, so a runtime assembled on it boots offline.
func newKeyRefreshHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeAqpCookieStore(t, home)
	writeFreshApplicationCatalog(t, home)
	return home
}

// aqpVirtualKey returns the pooled virtual key for the test's "aqp" account.
func aqpVirtualKey(t *testing.T, p *Proxy) string {
	t.Helper()
	for k := range p.providerSnapshot() {
		if strings.HasPrefix(k, "aqp#") {
			return k
		}
	}
	t.Fatal("the aqp provider was not built")
	return ""
}

// aqpRefresher is the proxy's aqp provider as the refresh loop sees it.
func aqpRefresher(t *testing.T, p *Proxy) provider.KeyRefresher {
	t.Helper()
	key := aqpVirtualKey(t, p)
	impl := p.providerSnapshot()[key]
	refresher, ok := impl.(provider.KeyRefresher)
	if !ok {
		t.Fatalf("aqp provider %T does not refresh its key", impl)
	}
	return refresher
}

// leakCheckAfterClose fails the test if goroutines outlive its cleanups —
// registered first, so it runs after every owner's Close (testing.md
// §并发测试模式目录「泄漏核算」).
func leakCheckAfterClose(t *testing.T, what string) {
	t.Helper()
	baseline := testsyn.Goroutines()
	t.Cleanup(func() { testsyn.LeakCheck(t, baseline, what) })
}

// TestRuntimeMintsProviderKeysBeforeAnyRequest is the production path end to
// end: assembling the runtime starts the refresh, and its first pass mints
// the key before any request needs it. With the default TTL the key stays
// fresh — further passes mint nothing.
func TestRuntimeMintsProviderKeysBeforeAnyRequest(t *testing.T) {
	leakCheckAfterClose(t, "provider key refresh loop after Close")
	home := newKeyRefreshHome(t)
	stub := newKeyMintStub(t)
	cfg := keyRefreshConfig(stub.url, "")
	cfg.Listen = "127.0.0.1:0"
	cfg.Stats = configdomain.StatsConfig{DBPath: filepath.Join(home, "stats.db")}
	logs := captureLogSink(t)
	runtime := NewRuntime(cfg, "test-config.yaml", "")
	t.Cleanup(runtime.Close)

	stub.awaitMint(1) // no request was made
	// The loop's own pass did it, and said so with the key's TTL once the
	// mint came back.
	aqpKey := aqpVirtualKey(t, runtime.Proxy)
	testsyn.WaitUntil(t, "the boot pass to report the key", func() bool { return len(logs.lines()) == 1 })
	if lines := logs.lines(); !strings.HasPrefix(lines[0], "[provider="+aqpKey+"] key refreshed in ") ||
		!strings.HasSuffix(lines[0], "(TTL 6h0m0s)") {
		t.Fatalf("boot logged %q, want the refresh loop's line for the key it minted", lines)
	}
	failing := keyRefreshState{}
	for pass := 0; pass < 3; pass++ {
		runtime.Proxy.refreshProviderKeys(context.Background(), failing)
	}
	if got := stub.count(); got != 1 {
		t.Fatalf("mints = %d, want 1: a key inside its TTL was minted again", got)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://upstream.invalid/v1/messages", nil)
	if err := runtime.Proxy.providerSnapshot()[aqpKey].AuthHeaders(req); err != nil {
		t.Fatalf("the key the first pass minted does not serve a request: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer stub-key-1" {
		t.Fatalf("Authorization = %q, want the key of the first pass", got)
	}
}

// TestProviderKeysAreRemintedOnceTheirTTLIsReached: the beat keeps looking,
// and a key past its configured TTL is replaced on a later pass — with no
// request involved at all.
func TestProviderKeysAreRemintedOnceTheirTTLIsReached(t *testing.T) {
	leakCheckAfterClose(t, "provider key refresh loop after Close")
	newKeyRefreshHome(t)
	stub := newKeyMintStub(t)
	cfg := keyRefreshConfig(stub.url, "1s")
	p := newTestProxy(t, cfg)
	p.keyRefreshBeat = 10 * time.Millisecond
	p.StartRuntimeServices(cfg)

	aqpKey := aqpVirtualKey(t, p)
	servedKey := func() string {
		req, _ := http.NewRequest(http.MethodPost, "http://upstream.invalid/v1/messages", nil)
		if err := p.providerSnapshot()[aqpKey].AuthHeaders(req); err != nil {
			return "ERR: " + err.Error()
		}
		return req.Header.Get("Authorization")
	}
	// One second after the first key was minted it is due; a later beat
	// replaces it, and a request then gets the new key — no request asked.
	testsyn.WaitUntil(t, "the past-TTL key to be replaced", func() bool {
		return servedKey() == "Bearer stub-key-2"
	})
	// Stop, then Wait: the loop is a lifecycle task, so Wait is a barrier and
	// the count is settled.
	p.Lifecycle().BeginStop()
	p.Lifecycle().Wait()
	if got := stub.count(); got < 2 {
		t.Fatalf("mints = %d, want the past-TTL key reminted", got)
	}
}

// TestProviderKeyRefreshStopsWithTheProcess: boot does not sit out a mint,
// and shutdown neither — stopping the process cancels the mint under way.
// No seam here but the mint endpoint: the abort is production wiring.
func TestProviderKeyRefreshStopsWithTheProcess(t *testing.T) {
	leakCheckAfterClose(t, "provider key refresh loop after Close")
	home := newKeyRefreshHome(t)
	stub := newKeyMintStub(t)
	stub.set(false, true) // the endpoint takes its time
	cfg := keyRefreshConfig(stub.url, "")
	cfg.Listen = "127.0.0.1:0"
	cfg.Stats = configdomain.StatsConfig{DBPath: filepath.Join(home, "stats.db")}

	returned := make(chan struct{})
	var runtime *Runtime
	go func() {
		runtime = NewRuntime(cfg, "test-config.yaml", "")
		close(returned)
	}()
	stub.awaitMint(1)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("boot has not returned while the mint is pending: it is waiting for the key")
	}
	t.Cleanup(runtime.Close)

	runtime.Proxy.Lifecycle().BeginStop()
	stopped := make(chan struct{})
	go func() {
		runtime.Proxy.Lifecycle().Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown is sitting out the mint's timeout")
	}
	select {
	case <-stub.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the mint under way outlived the process: stop did not cancel it")
	}
	if got := stub.count(); got != 1 {
		t.Fatalf("mints = %d, want the one that was canceled", got)
	}
}

// TestProviderKeyRefreshServesTheCurrentGeneration: every pass reads the
// providers of the generation in force. A reload that moves the aqp mint
// endpoint — and sets its own key TTL — is what the next pass refreshes; the
// retired generation's endpoint hears nothing more.
func TestProviderKeyRefreshServesTheCurrentGeneration(t *testing.T) {
	home := newKeyRefreshHome(t)
	first := newKeyMintStub(t)
	p := newTestProxy(t, keyRefreshConfig(first.url, ""))
	failing := keyRefreshState{}
	p.refreshProviderKeys(context.Background(), failing)
	if first.count() != 1 {
		t.Fatalf("mints on the first generation's endpoint = %d, want 1", first.count())
	}

	second := newKeyMintStub(t)
	cfgYAML := "listen: 127.0.0.1:1\nproviders:\n" +
		"  aqp: {provider_id: aqp, openai_base_url: http://x, aqp_mint_url: " + second.url + ", aqp_key_ttl: 2h}\n" +
		"  static: {provider_id: static, openai_base_url: http://x, models: [m]}\n"
	cfgPath := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := reloadWithFixtures(t, p, cfgPath); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := aqpRefresher(t, p).KeyTTL(); got != 2*time.Hour {
		t.Fatalf("key TTL after the reload = %v, want the reloaded config's 2h", got)
	}

	p.refreshProviderKeys(context.Background(), failing)
	if first.count() != 1 {
		t.Fatalf("mints on the retired generation's endpoint = %d, want the 1 from before the reload",
			first.count())
	}
	if second.count() != 1 {
		t.Fatalf("mints on the reloaded generation's endpoint = %d, want 1: the pass must refresh the providers in force",
			second.count())
	}
}

// scriptedKeyRefresher is a provider as the refresh loop sees it: it answers
// from a script, one entry per call, then reports nothing to do. Everything
// else a provider can do is out of the loop's reach (and would panic).
type scriptedKeyRefresher struct {
	provider.Provider
	ttl    time.Duration
	mu     sync.Mutex
	calls  int
	script []keyRefreshAnswer
}

type keyRefreshAnswer struct {
	refreshed bool
	err       error
}

func (s *scriptedKeyRefresher) RefreshKeyIfDue(context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	s.calls++
	if i >= len(s.script) {
		return false, nil
	}
	return s.script[i].refreshed, s.script[i].err
}

func (s *scriptedKeyRefresher) KeyTTL() time.Duration { return s.ttl }

func (s *scriptedKeyRefresher) called() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// logSink is a log sink a loop's goroutine writes to while a test reads: the
// standard log serializes its writes, but not against a reader.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func captureLogSink(t *testing.T) *logSink {
	t.Helper()
	sink := &logSink{}
	original := log.Writer()
	log.SetOutput(sink)
	t.Cleanup(func() { log.SetOutput(original) })
	return sink
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// text returns everything the log holds, in a reader of its own: scanning the
// buffer itself would consume it, and the passes that follow are compared
// against these lines.
func (l *logSink) text() *bytes.Reader {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.NewReader(l.buf.Bytes())
}

// linesWith returns the log lines that hold marker, each cut down to start
// at it.
func (l *logSink) linesWith(marker string) []string {
	var lines []string
	scanner := bufio.NewScanner(l.text())
	for scanner.Scan() {
		line := scanner.Text()
		if at := strings.Index(line, marker); at >= 0 {
			lines = append(lines, line[at:])
		}
	}
	return lines
}

// lines returns the key-refresh lines the log holds, with the mint's cost cut
// down to a placeholder (it is a measurement, not a contract).
func (l *logSink) lines() []string {
	var lines []string
	scanner := bufio.NewScanner(l.text())
	for scanner.Scan() {
		line := scanner.Text()
		at := strings.Index(line, "[provider=")
		if at < 0 || !strings.Contains(line, "] key refresh") {
			continue
		}
		line = line[at:]
		if i := strings.Index(line, "key refreshed in "); i >= 0 {
			if j := strings.Index(line[i:], " (TTL "); j > 0 {
				line = line[:i] + "key refreshed in <cost>" + line[i+j:]
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// TestProviderKeyRefreshLogsOncePerFailure: a failing mint endpoint is
// reported when it starts failing and when the failure changes — not on every
// pass — and the streak's end is logged with the mint's cost or, when the
// request path got there first, as a recovery. Passes run in name order, and
// a provider that mints nothing is never asked.
func TestProviderKeyRefreshLogsOncePerFailure(t *testing.T) {
	handshakeStalled := errors.New("mint aqp key: net/http: TLS handshake timeout")
	endpointDown := errors.New("mint aqp key: HTTP 502")
	b := &scriptedKeyRefresher{ttl: 6 * time.Hour, script: []keyRefreshAnswer{
		{err: handshakeStalled}, {err: handshakeStalled}, {refreshed: true},
	}}
	a := &scriptedKeyRefresher{ttl: 90 * time.Minute, script: []keyRefreshAnswer{
		{err: handshakeStalled}, {err: handshakeStalled}, {err: endpointDown}, {},
	}}
	plain := &struct{ provider.Provider }{}
	p := &Proxy{providers: map[string]provider.Provider{"aqp-b": b, "aqp-a": a, "static": plain}}
	logs := captureLogSink(t)
	failing := keyRefreshState{}
	pass := func() { p.refreshProviderKeys(context.Background(), failing) }

	pass()
	if got := logs.lines(); len(got) != 2 ||
		got[0] != "[provider=aqp-a] key refresh failed: "+handshakeStalled.Error() ||
		got[1] != "[provider=aqp-b] key refresh failed: "+handshakeStalled.Error() {
		t.Fatalf("first pass logged\n%s\nwant one failure line per failing provider, in name order",
			strings.Join(got, "\n"))
	}

	// The same failure on the next pass is no news.
	pass()
	if got := logs.lines(); len(got) != 2 {
		t.Fatalf("the same failure was logged again:\n%s", strings.Join(got, "\n"))
	}

	// A different failure is; a key that came back is logged with its cost
	// and its TTL.
	pass()
	if got := logs.lines(); len(got) != 4 ||
		got[2] != "[provider=aqp-a] key refresh failed: "+endpointDown.Error() ||
		got[3] != "[provider=aqp-b] key refreshed in <cost> (TTL 6h0m0s)" {
		t.Fatalf("third pass logged\n%s\nwant a's new failure and b's refreshed key", strings.Join(got, "\n"))
	}

	// a's next pass has nothing to report: its streak is over.
	pass()
	if got := logs.lines(); len(got) != 5 || got[4] != "[provider=aqp-a] key refresh recovered" {
		t.Fatalf("fourth pass logged\n%s\nwant a's recovery and nothing for b", strings.Join(got, "\n"))
	}
	if a.called() != 4 || b.called() != 4 {
		t.Fatalf("passes offered: a %d, b %d; want 4 each", a.called(), b.called())
	}

	// A quiet pass after that says nothing.
	pass()
	if got := logs.lines(); len(got) != 5 {
		t.Fatalf("a quiet pass logged:\n%s", strings.Join(got[5:], "\n"))
	}
}

// TestProviderKeyRefreshDoesNotLogAuthResponseBodies: the background refresh
// warning is an operator log, not an auth-response sink. A non-200 body or a
// retcode message may echo a credential; only the status/retcode belongs in
// the error (internal/provider/AGENTS.md).
func TestProviderKeyRefreshDoesNotLogAuthResponseBodies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"non-200 body", http.StatusUnauthorized, `{"error":"FAKE-SECRET-DO-NOT-LOG"}`, "HTTP 401"},
		{"retcode message", http.StatusOK, `{"retcode":7,"message":"FAKE-SECRET-DO-NOT-LOG"}`, "retcode=7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newKeyRefreshHome(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			p := newTestProxy(t, keyRefreshConfig(srv.URL, ""))
			logs := captureLogSink(t)

			p.refreshProviderKeys(context.Background(), keyRefreshState{})
			got, err := io.ReadAll(logs.text())
			if err != nil {
				t.Fatal(err)
			}
			text := string(got)
			if !strings.Contains(text, tc.want) {
				t.Fatalf("log = %q, want the safe status/retcode %q", text, tc.want)
			}
			if strings.Contains(text, "FAKE-SECRET-DO-NOT-LOG") {
				t.Fatalf("background key refresh wrote the auth response to the log: %s", text)
			}
		})
	}
}

// TestProviderKeyRefreshLogsNothingForAMintStoppedAtShutdown: the pass that
// is cut short by stop is not a failure of the mint endpoint.
func TestProviderKeyRefreshLogsNothingForAMintStoppedAtShutdown(t *testing.T) {
	newKeyRefreshHome(t)
	stub := newKeyMintStub(t)
	stub.set(false, true)
	p := newTestProxy(t, keyRefreshConfig(stub.url, ""))
	logs := captureLogSink(t)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		p.runKeyRefreshPass(stop, keyRefreshState{})
		close(done)
	}()
	stub.awaitMint(1)
	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pass outlived stop")
	}
	if lines := logs.lines(); len(lines) != 0 {
		t.Fatalf("a mint canceled at shutdown was logged as a failure:\n%s", strings.Join(lines, "\n"))
	}
}
