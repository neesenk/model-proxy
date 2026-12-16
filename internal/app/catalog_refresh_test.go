package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/testsyn"
	"model-proxy/internal/upstreamproxy"
)

// The daemon's models.dev refresh ran once per boot or reload, under the 10s
// bound the boot path once waited behind it, and gave up for good when it
// failed. On 2026-12-09 23:12 and 2026-12-10 18:19 the host's direct route
// stalled and both refreshes hit that bound; nothing tried again, and the
// catalog stayed two days old. A refresh is now kept by a loop the proxy
// lifecycle owns: a catalog that is missing or past its TTL is refreshed, a
// refresh that fails is retried after a backoff, and the daemon's fetch is
// bound by the minute.

// catalogLoads is the proxy's catalog load seam answering from a script, one
// answer per call.
type catalogLoads struct {
	mu     sync.Mutex
	calls  int
	answer func(call int, options catalog.RefreshOptions) (*catalog.Catalog, error)
}

func (l *catalogLoads) load(options catalog.RefreshOptions) (*catalog.Catalog, error) {
	l.mu.Lock()
	l.calls++
	call := l.calls
	l.mu.Unlock()
	return l.answer(call, options)
}

func (l *catalogLoads) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// catalogRefreshingNow reports whether a background refresh is under way.
func catalogRefreshingNow(p *Proxy) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.catalogRefreshing
}

// backoffOver ends the backoff a failed refresh left: the next pass is the
// one a loop would make once the backoff has passed.
func backoffOver(p *Proxy) {
	p.mu.Lock()
	p.catalogRetryAt = time.Time{}
	p.mu.Unlock()
}

// freshApplicationCatalog is a catalog as the proxy loads one from a cache
// fetched now — fresh for a TTL — holding one model.
func freshApplicationCatalog(t *testing.T, model string, window int64) *catalog.Catalog {
	t.Helper()
	home := t.TempDir()
	writeApplicationCatalogFetchedAt(t, home, time.Now(), model, window)
	cat, err := catalog.LoadCached(configdomain.ModelsCatalogPath(home))
	if err != nil || cat == nil {
		t.Fatalf("fresh catalog = (%v, %v)", cat, err)
	}
	return cat
}

// catalogSourceStub is a models.dev that numbers each request's arrival on a
// channel and never answers until the client gives up.
type catalogSourceStub struct {
	url     string
	arrived chan int
}

func newCatalogSourceStub(t *testing.T) *catalogSourceStub {
	t.Helper()
	stub := &catalogSourceStub{arrived: make(chan int, 16)}
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// A server request's context ends on the client's disconnect only
		// once its body has been consumed.
		_, _ = io.Copy(io.Discard, r.Body)
		stub.arrived <- 1
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	stub.url = server.URL
	return stub
}

// awaitRequests waits for n requests to have reached the source.
func (s *catalogSourceStub) awaitRequests(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-s.arrived:
		case <-time.After(5 * time.Second):
			t.Fatalf("request %d never reached the source", i+1)
		}
	}
}

// TestACatalogRefreshThatFailsIsRetriedAfterTheBackoff: a refresh that leaves
// the catalog stale keeps the stale catalog serving, holds the next attempt
// for the backoff, and is retried once the backoff is over — and a source
// that answers then ends the streak, which the log says. A load that finds
// nothing newer is not a refresh, and a later streak counts only its own
// failures.
func TestACatalogRefreshThatFailsIsRetriedAfterTheBackoff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "stale-model", 1024)
	first := freshApplicationCatalog(t, "fresh-model", 8192)
	second := freshApplicationCatalog(t, "newer-model", 4096)
	secondStaleHome := t.TempDir()
	writeApplicationCatalogFetchedAt(t, secondStaleHome, time.Now().Add(-48*time.Hour), "second-stale-model", 512)
	secondStale, err := catalog.LoadCached(configdomain.ModelsCatalogPath(secondStaleHome))
	if err != nil || secondStale == nil {
		t.Fatalf("second stale catalog = (%v, %v)", secondStale, err)
	}
	// A load the source did not answer: EnsureFresh serves the stale cache
	// again, and reports no error for it.
	stale := func(options catalog.RefreshOptions) (*catalog.Catalog, error) {
		cat, _ := catalog.LoadCached(options.CacheFile)
		return cat, nil
	}
	answers := []func(catalog.RefreshOptions) (*catalog.Catalog, error){
		stale, // boot's refresh: the source is unreachable
		func(catalog.RefreshOptions) (*catalog.Catalog, error) { return first, nil }, // the retry
		func(catalog.RefreshOptions) (*catalog.Catalog, error) { return first, nil }, // a reload's load: nothing newer
		stale, // a reload's load: the source is unreachable again
		func(catalog.RefreshOptions) (*catalog.Catalog, error) { return second, nil }, // the retry
	}
	p := newTestProxy(t, proxyTestConfig(""))
	p.catalogBackoff = time.Hour // until the test says the backoff is over
	loads := &catalogLoads{answer: func(call int, options catalog.RefreshOptions) (*catalog.Catalog, error) {
		if call <= len(answers) {
			return answers[call-1](options)
		}
		return second, nil
	}}
	p.catalogLoader = loads.load
	logs := captureLogSink(t)
	settled := func(what string, calls int) {
		t.Helper()
		testsyn.WaitUntil(t, what, func() bool { return loads.count() == calls && !catalogRefreshingNow(p) })
	}
	refreshedLines := func() []string { return logs.linesWith("[models] catalog refreshed") }

	p.startCatalog()
	settled("the failed refresh to settle", 1)
	if m, ok := p.catalogSnapshot().Lookup("stale-model"); !ok || m.Context != 1024 {
		t.Fatalf("catalog after the failed refresh = %+v (found %v), want the stale one still served", m, ok)
	}
	// Inside the backoff the loop's passes start nothing.
	for pass := 0; pass < 5; pass++ {
		p.refreshCatalogIfDue()
	}
	// A pass that starts a refresh marks it before it returns, so the flag is
	// settled by the time the passes are.
	if catalogRefreshingNow(p) {
		t.Fatal("a pass inside the backoff started a refresh")
	}
	if got := loads.count(); got != 1 {
		t.Fatalf("loads inside the backoff = %d, want 1: a failed refresh was retried before the backoff passed", got)
	}

	backoffOver(p)
	p.refreshCatalogIfDue()
	settled("the retried refresh to install what the source answered", 2)
	if m, ok := p.catalogSnapshot().Lookup("fresh-model"); !ok || m.Context != 8192 {
		t.Fatalf("catalog after the retry = %+v (found %v), want the refreshed one", m, ok)
	}
	// Fresh now: nothing is due, and the streak's end was logged with the
	// cost of the refresh that ended it.
	for pass := 0; pass < 5; pass++ {
		p.refreshCatalogIfDue()
	}
	if catalogRefreshingNow(p) || loads.count() != 2 {
		t.Fatalf("a catalog inside its TTL was refreshed again (refreshing %v, loads %d)", catalogRefreshingNow(p), loads.count())
	}
	testsyn.WaitUntil(t, "the first streak's recovery line", func() bool { return len(refreshedLines()) == 1 })
	if got := refreshedLines(); len(got) != 1 ||
		!strings.HasPrefix(got[0], "[models] catalog refreshed in ") || !strings.HasSuffix(got[0], " (after 1 failed attempt(s))") {
		t.Fatalf("log = %q, want one line for the refresh that ended the streak", got)
	}

	// A load that finds nothing newer — a reload while the catalog is fresh —
	// replaced nothing, and says nothing.
	p.refreshCatalogAsync()
	settled("the reload's load to settle", 3)
	if got := refreshedLines(); len(got) != 1 {
		t.Fatalf("a load that found nothing newer logged a refresh:\n%s", strings.Join(got, "\n"))
	}

	// The source goes unreachable again: age the in-memory catalog directly
	// (the production clock is not injectable here), then a second streak is
	// retried the same way and counts only its own failed attempt.
	p.mu.Lock()
	p.catalog = secondStale
	p.mu.Unlock()
	p.refreshCatalogAsync()
	settled("the second failed refresh to settle", 4)
	backoffOver(p)
	p.refreshCatalogIfDue()
	settled("the second retry to install the newer catalog", 5)
	if m, ok := p.catalogSnapshot().Lookup("newer-model"); !ok || m.Context != 4096 {
		t.Fatalf("catalog after the second retry = %+v (found %v), want the newer one", m, ok)
	}
	testsyn.WaitUntil(t, "the second streak's recovery line", func() bool { return len(refreshedLines()) == 2 })
	got := refreshedLines()
	if len(got) != 2 || !strings.HasSuffix(got[1], " (after 1 failed attempt(s))") {
		t.Fatalf("log = %q, want the second streak to end with a line of its own", got)
	}
}

// TestACatalogThatReachesItsTTLIsRefreshedWithoutARestart: the loop keeps
// looking — a daemon that runs past the catalog's TTL gets a fresh one with no
// reload, and the log says what the refresh cost.
func TestACatalogThatReachesItsTTLIsRefreshedWithoutARestart(t *testing.T) {
	leakCheckAfterClose(t, "catalog refresh loop after Close")
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Fresh for a bounded window: boot installs it as-is, and it reaches its
	// TTL while the background loop is running (250ms headroom avoids racing
	// slow startup under -race).
	writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-catalog.DefaultTTL+250*time.Millisecond), "test-model", 4096)
	fresh := freshApplicationCatalog(t, "fresh-model", 8192)
	p := newTestProxy(t, proxyTestConfig(""))
	p.catalogBeat = 5 * time.Millisecond
	loads := &catalogLoads{answer: func(int, catalog.RefreshOptions) (*catalog.Catalog, error) { return fresh, nil }}
	p.catalogLoader = loads.load
	logs := captureLogSink(t)

	p.StartRuntimeServices(proxyTestConfig(""))
	testsyn.WaitUntil(t, "the catalog that reached its TTL to be replaced", func() bool {
		_, ok := p.catalogSnapshot().Lookup("fresh-model")
		return ok
	})
	// Stop, then Wait: the loop and the refresh are lifecycle tasks, so Wait
	// is a barrier and the count is settled.
	p.Lifecycle().BeginStop()
	p.Lifecycle().Wait()
	if got := loads.count(); got != 1 {
		t.Fatalf("loads = %d, want the one refresh of a catalog that reached its TTL", got)
	}
	if got := logs.linesWith("[models] catalog"); len(got) != 1 ||
		!strings.HasPrefix(got[0], "[models] catalog refreshed in ") || strings.Contains(got[0], "failed attempt") {
		t.Fatalf("log = %q, want one line for a refresh with no streak behind it", got)
	}
}

// TestACatalogRefreshRunsOneAtATime: boot, reload and the loop's passes all
// ask for the same refresh; while one is under way none of them starts another.
func TestACatalogRefreshRunsOneAtATime(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "stale-model", 1024)
	p := newTestProxy(t, proxyTestConfig(""))
	fresh := freshApplicationCatalog(t, "fresh-model", 8192)
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) }) // before p.Close: a failed assertion must not leave the refresh parked
	loads := &catalogLoads{answer: func(_ int, _ catalog.RefreshOptions) (*catalog.Catalog, error) {
		// A load the test does not expect must not park this stub forever:
		// its arrival yields to release as well.
		select {
		case arrived <- struct{}{}:
		case <-release:
		}
		<-release
		return fresh, nil
	}}
	p.catalogLoader = loads.load

	p.startCatalog()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("boot never handed the stale cache to a refresh")
	}
	for ask := 0; ask < 3; ask++ {
		p.refreshCatalogAsync()
		p.refreshCatalogIfDue()
	}
	if got := loads.count(); got != 1 {
		t.Fatalf("loads while one is under way = %d, want 1", got)
	}
	releaseOnce.Do(func() { close(release) })
	testsyn.WaitUntil(t, "the refresh to settle", func() bool { return !catalogRefreshingNow(p) })
	if m, ok := p.catalogSnapshot().Lookup("fresh-model"); !ok || m.Context != 8192 {
		t.Fatalf("catalog after the refresh = %+v (found %v), want the refreshed one", m, ok)
	}
	if got := loads.count(); got != 1 {
		t.Fatalf("loads = %d, want 1: an ask made while a refresh was under way ran a second one", got)
	}
}

// TestAnUnreachableCatalogSourceCostsOneRefreshPerBackoff: while the source
// stays unreachable the loop keeps retrying, one load per backoff, and the
// stale catalog is served throughout. The loop is a lifecycle task: it ends
// with the process and leaves no goroutine behind.
func TestAnUnreachableCatalogSourceCostsOneRefreshPerBackoff(t *testing.T) {
	leakCheckAfterClose(t, "catalog refresh loop after Close")
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "stale-model", 1024)
	p := newTestProxy(t, proxyTestConfig(""))
	p.catalogBeat = 5 * time.Millisecond
	p.catalogBackoff = 5 * time.Millisecond
	loads := &catalogLoads{answer: func(_ int, options catalog.RefreshOptions) (*catalog.Catalog, error) {
		stale, _ := catalog.LoadCached(options.CacheFile)
		return stale, nil
	}}
	p.catalogLoader = loads.load
	logs := captureLogSink(t)

	p.StartRuntimeServices(proxyTestConfig(""))
	testsyn.WaitUntil(t, "the loop to keep retrying the unreachable source", func() bool { return loads.count() >= 4 })
	p.Lifecycle().BeginStop()
	p.Lifecycle().Wait()
	if m, ok := p.catalogSnapshot().Lookup("stale-model"); !ok || m.Context != 1024 {
		t.Fatalf("catalog while the source is unreachable = %+v (found %v), want the stale one served", m, ok)
	}
	if got := logs.linesWith("[models] catalog"); len(got) != 0 {
		t.Fatalf("a streak that never ended logged a refresh:\n%s", strings.Join(got, "\n"))
	}
}

// TestAProcessWithoutACatalogKeepsTryingForOne: a first load that fails used
// to leave the proxy without request-aware routing until the next reload. The
// background refresh takes over at once and installs the catalog once the
// source answers.
//
// The refresh starts inside startCatalog on a goroutine of its own, so whether
// it has installed the catalog by the time startCatalog returns is the
// scheduler's call. On a slow CI box it won that race (run 49460850894): the
// "nothing installed yet" check read the catalog the refresh had just
// installed. The refresh's load therefore parks until the test has seen what
// the boot path left.
func TestAProcessWithoutACatalogKeepsTryingForOne(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	p := newTestProxy(t, proxyTestConfig(""))
	fresh := freshApplicationCatalog(t, "fresh-model", 8192)
	refreshParked := make(chan struct{})
	releaseRefresh := make(chan struct{})
	// Registered after newTestProxy's own cleanup, so it runs first: the
	// parked refresh is let go before Close stops and waits for it.
	release := sync.OnceFunc(func() { close(releaseRefresh) })
	t.Cleanup(release)
	loads := &catalogLoads{answer: func(call int, _ catalog.RefreshOptions) (*catalog.Catalog, error) {
		switch call {
		case 1:
			return nil, errCatalogSourceUnreachable // the load on the boot path
		case 2:
			close(refreshParked)
			<-releaseRefresh
		}
		return fresh, nil
	}}
	p.catalogLoader = loads.load

	p.startCatalog()
	if p.catalogSnapshot() != nil {
		t.Fatalf("catalog right after a failed first load = %v, want none: the boot path installs nothing and the background refresh is still loading", p.catalogSnapshot())
	}
	// The background refresh takes over without waiting for a loop beat.
	testsyn.WaitUntil(t, "the background refresh to take over", func() bool {
		select {
		case <-refreshParked:
			return true
		default:
			return false
		}
	})
	if p.catalogSnapshot() != nil || !catalogRefreshingNow(p) {
		t.Fatalf("catalog while its refresh is still loading = %v (refreshing %v), want none under a refresh under way",
			p.catalogSnapshot(), catalogRefreshingNow(p))
	}
	release()
	testsyn.WaitUntil(t, "the background refresh to install the catalog", func() bool {
		_, ok := p.catalogSnapshot().Lookup("fresh-model")
		return ok
	})
	if got := loads.count(); got != 2 {
		t.Fatalf("catalog loads = %d, want 2: the boot path's and the background refresh's", got)
	}
}

// TestTheDaemonsCatalogFetchIsBoundByTheMinute: the daemon's background fetch
// is not bound by the timeout the boot path once waited behind. Production
// wiring, no loader stub — the fetch under test is the one the daemon runs.
func TestTheDaemonsCatalogFetchIsBoundByTheMinute(t *testing.T) {
	t.Run("its bound is the background one", func(t *testing.T) {
		p := newTestProxy(t, proxyTestConfig(""))
		if got := p.catalogFetchTimeoutOrDefault(); got != catalog.BackgroundFetchTimeout {
			t.Fatalf("daemon fetch bound = %v, want the background bound %v", got, catalog.BackgroundFetchTimeout)
		}
		if catalog.BackgroundFetchTimeout <= catalog.FetchTimeout {
			t.Fatalf("background bound %v is not more patient than the command path's %v",
				catalog.BackgroundFetchTimeout, catalog.FetchTimeout)
		}
	})

	t.Run("a refresh that hits its bound gives the next pass a turn", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "stale-model", 1024)
		source := newCatalogSourceStub(t)
		t.Setenv("MP_MODELSDEV_URL", source.url)
		p := NewProxyWithStatePath(
			&configdomain.Config{Providers: map[string]configdomain.Provider{}},
			filepath.Join(home, "quota_state.json"),
		)
		t.Cleanup(p.Close)
		t.Cleanup(func() { upstreamproxy.SetDefaultProxy("") })
		p.catalogFetchTimeout = 150 * time.Millisecond
		p.catalogBackoff = time.Hour // only the test's pass retries

		p.startCatalog()
		source.awaitRequests(t, 1)
		// The source never answers. The fetch ends at the daemon's bound —
		// not at the boot path's 10s — and leaves the stale catalog in place.
		testsyn.WaitUntil(t, "the fetch to give up at its bound", func() bool { return !catalogRefreshingNow(p) })
		if m, ok := p.catalogSnapshot().Lookup("stale-model"); !ok || m.Context != 1024 {
			t.Fatalf("catalog after the fetch gave up = %+v (found %v), want the stale one left in place", m, ok)
		}
		backoffOver(p)
		p.refreshCatalogIfDue()
		source.awaitRequests(t, 1) // the retry reaches the source in its turn
		p.Lifecycle().BeginStop()
		p.Lifecycle().Wait()
	})

	t.Run("its failure says how far the fetch got", func(t *testing.T) {
		source := newCatalogSourceStub(t)
		fetch := catalogFetchUntilStop(make(chan struct{}), 150*time.Millisecond)
		_, _, _, err := fetch(source.url, "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fetch error = %v, want context.DeadlineExceeded", err)
		}
		for _, want := range []string{"first byte none", "connect "} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("fetch error %q does not say %q", err, want)
			}
		}
	})
}

// TestFailedCatalogRefreshDoesNotDowngradeNewerMemory: EnsureFresh falls back
// to the on-disk cache with a nil error. When memory is newer than disk (for
// example the last cache save failed), a failed reload refresh must not replace
// the good in-memory catalog with that older disk copy.
func TestFailedCatalogRefreshDoesNotDowngradeNewerMemory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "stale-model", 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MP_MODELSDEV_URL", srv.URL)

	p := newTestProxy(t, proxyTestConfig(""))
	p.installCatalog(freshApplicationCatalog(t, "fresh-model", 8192))
	p.catalogLoader = catalog.EnsureFresh
	p.refreshCatalogAsync()
	testsyn.WaitUntil(t, "the failed refresh to settle", func() bool { return !catalogRefreshingNow(p) })
	if _, ok := p.catalogSnapshot().Lookup("fresh-model"); !ok {
		t.Fatalf("a failed refresh replaced the newer in-memory catalog with the stale disk cache: %+v", p.catalogSnapshot())
	}
}

// TestDaemonCatalogAndPricingWarningsRouteThroughLogx reproduces the 2026-12-13
// serve.log defect where failed background models.dev (and pricing) refreshes
// wrote raw untimestamped "model-proxy: models.dev unreachable: ..." lines
// straight to os.Stderr, bypassing logx timestamps, level filtering, and the
// foreground log file mirror.
func TestDaemonCatalogAndPricingWarningsRouteThroughLogx(t *testing.T) {
	tsPrefix := regexp.MustCompile(`(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}\.\d{6} `)

	captureLog := func(t *testing.T, level string) *bytes.Buffer {
		t.Helper()
		savedLevel := logx.CurrentLevel()
		savedWriter := log.Writer()
		savedFlags := log.Flags()
		var buf bytes.Buffer
		log.SetOutput(&buf)
		log.SetFlags(log.LstdFlags | log.Lmicroseconds)
		logx.SetLevel(level)
		t.Cleanup(func() {
			log.SetOutput(savedWriter)
			log.SetFlags(savedFlags)
			logx.SetLevel(savedLevel.String())
		})
		return &buf
	}

	t.Run("models.dev fallback warning reaches logx with timestamp and respects error level", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "stale-model", 1024)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)
		t.Setenv("MP_MODELSDEV_URL", srv.URL)

		p := newTestProxy(t, proxyTestConfig(""))
		p.catalogLoader = catalog.EnsureFresh

		buf := captureLog(t, "warn")
		p.refreshCatalogAsync()
		testsyn.WaitUntil(t, "models.dev failed refresh to settle", func() bool { return !catalogRefreshingNow(p) })
		out := buf.String()
		if !strings.Contains(out, "models.dev returned HTTP 503") || !strings.Contains(out, "using catalog cached") {
			t.Fatalf("models.dev fallback warning did not route through logx; captured log = %q", out)
		}
		if !tsPrefix.MatchString(out) {
			t.Fatalf("models.dev fallback warning missing log timestamp: %q", out)
		}

		// At error level, warn-level fallback messages must be suppressed.
		buf.Reset()
		logx.SetLevel("error")
		backoffOver(p)
		p.refreshCatalogAsync()
		testsyn.WaitUntil(t, "error-level models.dev refresh to settle", func() bool { return !catalogRefreshingNow(p) })
		if got := buf.String(); strings.Contains(got, "models.dev") {
			t.Fatalf("error level must suppress models.dev fallback warning, got %q", got)
		}
	})

	t.Run("pricing fallback warning reaches logx with timestamp and respects error level", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		cachePath := catalog.PricingCachePath(home)
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
			t.Fatal(err)
		}
		stalePricing := `{"fetched_at":"` + time.Now().Add(-72*time.Hour).UTC().Format(time.RFC3339Nano) + `","by_model":{"m":{"prompt":0.001,"completion":0.002}}}`
		if err := os.WriteFile(cachePath, []byte(stalePricing), 0o600); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
		srv.Close() // guaranteed connection refused -> unreachable warning

		cfg := proxyTestConfig("")
		cfg.Pricing = configdomain.PricingConfig{SourceURL: srv.URL}
		p := newTestProxy(t, cfg)
		p.pricingLoader = catalog.EnsureFreshPricing

		buf := captureLog(t, "warn")
		p.refreshPricing(pricingRefreshOptions(cfg))
		out := buf.String()
		if !strings.Contains(out, "pricing source unreachable") || !strings.Contains(out, "using catalog cached") {
			t.Fatalf("pricing fallback warning did not route through logx; captured log = %q", out)
		}
		if !tsPrefix.MatchString(out) {
			t.Fatalf("pricing fallback warning missing log timestamp: %q", out)
		}

		buf.Reset()
		logx.SetLevel("error")
		p.refreshPricing(pricingRefreshOptions(cfg))
		if got := buf.String(); strings.Contains(got, "pricing source unreachable") {
			t.Fatalf("error level must suppress pricing fallback warning, got %q", got)
		}
	})
}
