package app

import (
	"io"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/webauth"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestForward_CfgReadNoRaceWithReload runs the request hot path concurrently
// with reload (which writes p.cfg under mu). schedule/tryTarget/billingClass/
// effectiveRemaining must read the cfg snapshot threaded down from forward, not
// p.cfg directly — otherwise this is a data race (and a snapshot-inconsistency
// bug: forward's targets come from the old cfg while schedule reads the new one).
// The race detector only sees it when a reload overlaps a request, which no other
// test exercises. Run with -race.
func TestForward_CfgReadNoRaceWithReload(t *testing.T) {
	useStaticProviderPools(t, "p")
	// Alternate 200/500 so the test exercises both recordSuccess and
	// recordFailure (both reachable from tryTarget during a request).
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("content-type", "application/json")
		if hits.Add(1)%2 == 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := "listen: 127.0.0.1:0\n" +
		"providers:\n  p:\n    openai_base_url: " + upstream.URL + "\n    provider_id: static\n" +
		"routes:\n  m:\n    - {provider: p, model: m}\n" +
		// Tiny positive dwell (validation rejects non-positive durations):
		// the test only needs requests to re-evaluate immediately, not to
		// assert dwell semantics.
		"scheduling:\n  sticky_dwell: 1ms\n  upstream_timeout: 1s\n  circuit_threshold: 10\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	seedProvidersFromYAML(t, cfgPath)
	cfg, err := configdomain.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	p := newTestProxyAt(t, cfg, filepath.Join(dir, "quota_state.json"))
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	reloadErrs := make(chan error, 50)
	var served, failed, unexpected, transportErrors atomic.Int64
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				resp, err := http.Post(px.URL+"/v1/chat/completions", "application/json", stringReader(`{"model":"m","messages":[]}`))
				if err != nil {
					transportErrors.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				switch resp.StatusCode {
				case http.StatusOK:
					served.Add(1)
				case http.StatusBadGateway:
					failed.Add(1)
				default:
					unexpected.Add(1)
				}
			}
		}()
	}
	reloadDone := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(reloadDone)
		for i := 0; i < 50; i++ {
			if err := p.Reload(cfgPath); err != nil {
				reloadErrs <- err
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	// Wait until reload completes AND workers have observed both 200 and 502
	// (bounded by a generous deadline) rather than stopping after a fixed 200ms.
	<-reloadDone
	deadline := time.Now().Add(5 * time.Second)
	for (served.Load() == 0 || failed.Load() == 0) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	close(reloadErrs)
	for err := range reloadErrs {
		t.Errorf("reload: %v", err)
	}
	if got := transportErrors.Load(); got != 0 {
		t.Errorf("request transport errors = %d, want 0", got)
	}
	if got := unexpected.Load(); got != 0 {
		t.Errorf("unexpected HTTP statuses = %d, want 0", got)
	}
	if served.Load() == 0 || failed.Load() == 0 {
		t.Errorf("completed requests 200=%d 502=%d, want both paths exercised during reload", served.Load(), failed.Load())
	}
	if got := hits.Load(); got == 0 {
		t.Error("upstream received no requests; reload race test exercised no forwarding")
	}
}

// TestResetStatsNoRaceWithReload: POST /api/tokens/reset reads p.cache while
// Reload swaps it under p.mu — every other p.cache reader takes the RLock, so
// resetStats must too (an unsynchronized pointer read is a data race even
// though the outcome is benign). Run with -race.
func TestResetStatsNoRaceWithReload(t *testing.T) {
	useStaticProviderPools(t, "p")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := "listen: 127.0.0.1:0\n" +
		"providers:\n  p:\n    openai_base_url: " + upstream.URL + "\n    provider_id: static\n" +
		"routes:\n  m:\n    - {provider: p, model: m}\n" +
		"scheduling:\n  sticky_dwell: 1ms\n  upstream_timeout: 1s\n  circuit_threshold: 10\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	seedProvidersFromYAML(t, cfgPath)
	cfg, err := configdomain.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	p := newTestProxyAt(t, cfg, filepath.Join(dir, "quota_state.json"))

	var wg sync.WaitGroup
	reloadErrs := make(chan error, 40)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if err := p.Reload(cfgPath); err != nil {
				reloadErrs <- err
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_ = p.resetStats()
		}
	}()
	wg.Wait()
	close(reloadErrs)
	for err := range reloadErrs {
		t.Errorf("reload: %v", err)
	}
}

// TestHandler_ForwardAuthAndListenSameGeneration verifies that forward-surface
// API key auth and forwardListen (for GuardForwardBrowserOrigin) are read from
// the same reload generation under p.mu.RLock. A torn read between Gen A
// (LAN listen + API keys enabled) and Gen B (loopback listen + API keys nil)
// would let an unauthenticated browser request with Host=10.0.0.1:8080 pass
// both API key auth and GuardForwardBrowserOrigin (returning 200 instead of 401/403).
func TestHandler_ForwardAuthAndListenSameGeneration(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "api_keys.json")
	if err := os.WriteFile(keyPath, []byte(`{"tokens":["secret-test-key"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	keysA := webauth.NewSource(keyPath)
	cfgA := &configdomain.Config{Listen: "10.0.0.1:8080"}
	cfgB := &configdomain.Config{Listen: "127.0.0.1:8080"}

	p := newTestProxy(t, cfgA)
	p.mu.Lock()
	p.cfg = cfgA
	p.apiKeys.Store(keysA)
	p.mu.Unlock()

	const writers = 2
	const readers = 4
	const writerIters = 40000
	stop := make(chan struct{})
	torn := make(chan int, 1)
	var wg sync.WaitGroup

	var writerWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			for i := 0; i < writerIters; i++ {
				select {
				case <-stop:
					return
				default:
				}
				p.mu.Lock()
				if (i+id)%2 == 0 {
					p.cfg = cfgA
					p.apiKeys.Store(keysA)
				} else {
					p.cfg = cfgB
					p.apiKeys.Store(nil)
				}
				p.mu.Unlock()
			}
		}(w)
	}

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Host = "10.0.0.1:8080"
			req.Header.Set("Origin", "http://10.0.0.1:8080")
			rw := &statusOnlyResponseWriter{hdr: make(http.Header)}
			for {
				select {
				case <-stop:
					return
				default:
				}
				rw.code = 0
				for k := range rw.hdr {
					delete(rw.hdr, k)
				}
				p.Handler(rw, req)
				if rw.code != http.StatusUnauthorized && rw.code != http.StatusForbidden {
					select {
					case torn <- rw.code:
					default:
					}
					return
				}
			}
		}()
	}

	writersDone := make(chan struct{})
	go func() {
		writerWG.Wait()
		close(writersDone)
	}()

	select {
	case code := <-torn:
		close(stop)
		writerWG.Wait()
		wg.Wait()
		t.Fatalf("torn reload read observed: Handler returned %d for unauthenticated LAN browser request (expected 401 or 403)", code)
	case <-writersDone:
		close(stop)
		wg.Wait()
	}
}

type statusOnlyResponseWriter struct {
	hdr  http.Header
	code int
}

func (w *statusOnlyResponseWriter) Header() http.Header         { return w.hdr }
func (w *statusOnlyResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *statusOnlyResponseWriter) WriteHeader(code int)        { w.code = code }
