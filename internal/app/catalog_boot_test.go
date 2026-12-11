package app

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/testsyn"
	"model-proxy/internal/upstreamproxy"
)

// errCatalogSourceUnreachable stands in for a models.dev fetch that failed.
var errCatalogSourceUnreachable = errors.New("models.dev unreachable")

// Boot used to load the models.dev catalog before anything else: a cache
// older than the TTL meant a fetch on the boot path, and a source that did
// not answer held the listener back by its whole timeout (2026-12-10, 10s).
// A cached catalog is now installed from disk whatever its age and a stale
// one is refreshed in the background; only a process with no cache at all
// still loads before serving.

// writeApplicationCatalogFetchedAt writes a one-model models.dev cache into
// home's ~/.model-proxy, fetched at fetchedAt.
func writeApplicationCatalogFetchedAt(t *testing.T, home string, fetchedAt time.Time, model string, window int64) {
	t.Helper()
	dir := filepath.Join(home, ".model-proxy")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"fetched_at":"` + fetchedAt.UTC().Format(time.RFC3339Nano) +
		`","etag":"","by_name":{"` + model + `":{"ctx":` + strconv.FormatInt(window, 10) +
		`,"out":1024,"in":["text"],"out_mod":["text"]}}}`)
	if err := os.WriteFile(configdomain.ModelsCatalogPath(home), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// catalogSourceBody is a models.dev answer carrying one model the cache
// does not have.
const catalogSourceBody = `{"source": {"models": {"fresh-model": ` +
	`{"limit":{"context":8192,"output":1024},"modalities":{"input":["text"],"output":["text"]}}}}}`

// holdingCatalogSource is a models.dev stub that signals each request on
// arrived and answers only once release closes.
func holdingCatalogSource(t *testing.T) (source *httptest.Server, arrived <-chan struct{}, release chan struct{}) {
	t.Helper()
	arrivedCh, releaseCh := make(chan struct{}), make(chan struct{})
	source = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrivedCh)
		select {
		case <-releaseCh:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(catalogSourceBody))
	}))
	t.Cleanup(source.Close)
	return source, arrivedCh, releaseCh
}

// TestApplicationRuntimeServesTheCachedCatalogWhileItRefreshes is the
// production path end to end: assembly returns while the source is still
// holding its answer, the proxy serves with the stale cache from its first
// request, and the refreshed catalog replaces it once the source answers.
func TestApplicationRuntimeServesTheCachedCatalogWhileItRefreshes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "cached-model", 4096)
	source, arrived, release := holdingCatalogSource(t)
	t.Setenv("MP_MODELSDEV_URL", source.URL)
	cfg := &configdomain.Config{
		Listen:    "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{},
		Stats:     configdomain.StatsConfig{DBPath: filepath.Join(home, "stats.db")},
	}

	runtime := NewRuntime(cfg, "test-config.yaml", "")
	t.Cleanup(runtime.Close)

	// The source has not answered a thing: assembly came back on the cache.
	if m, ok := runtime.Proxy.CatalogSnapshot().Lookup("cached-model"); !ok || m.Context != 4096 {
		t.Fatalf("catalog as assembled = %+v (found %v), want the stale cache's cached-model: boot must not wait for the source", m, ok)
	}
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the stale cache was never handed to a background refresh")
	}
	close(release)
	testsyn.WaitUntil(t, "the refreshed catalog to replace the cached one", func() bool {
		_, ok := runtime.Proxy.CatalogSnapshot().Lookup("fresh-model")
		return ok
	})
	if m, ok := runtime.Proxy.CatalogSnapshot().Lookup("cached-model"); ok {
		t.Errorf("the refreshed catalog still carries the cached model: %+v", m)
	}
	onDisk, err := catalog.LoadCached(configdomain.ModelsCatalogPath(home))
	if err != nil || onDisk == nil || time.Since(onDisk.FetchedAt()) >= catalog.DefaultTTL {
		t.Fatalf("disk cache after the refresh = (%v, %v), want the fresh fetch persisted", onDisk, err)
	}
}

// TestStartCatalogServesAStaleCacheWhileItRefreshes: the boot path on the
// loader seam. The cache is what the proxy serves with before the refresh
// has anything; the refresh runs on the config domain's options and installs
// its result.
func TestStartCatalogServesAStaleCacheWhileItRefreshes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "stale-model", 1024)
	p := newTestProxy(t, proxyTestConfig(""))
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) }) // before p.Close: a failed assertion must not leave the refresh parked
	var seen catalog.RefreshOptions
	refreshed := freshApplicationCatalog(t, "refreshed", 8192)
	p.catalogLoader = func(options catalog.RefreshOptions) (*catalog.Catalog, error) {
		seen = options
		<-release // the source takes its time
		return refreshed, nil
	}

	// The loader stays blocked until the test says so: boot returning at all
	// is the proof that it did not wait for the load.
	returned := make(chan struct{})
	go func() {
		p.startCatalog()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("boot has not returned while the load is blocked: it is waiting on the source")
	}
	if m, ok := p.catalogSnapshot().Lookup("stale-model"); !ok || m.Context != 1024 {
		t.Fatalf("catalog right after boot = %+v (found %v), want the stale cache: the proxy must serve before the refresh", m, ok)
	}
	releaseOnce.Do(func() { close(release) })
	testsyn.WaitUntil(t, "the refreshed catalog to be installed", func() bool {
		_, ok := p.catalogSnapshot().Lookup("refreshed")
		return ok
	})
	if m, _ := p.catalogSnapshot().Lookup("refreshed"); m.Context != 8192 {
		t.Fatalf("catalog after the refresh = %+v, want the refreshed one installed", m)
	}
	// Endpoint, cache location and TTL are config policy: the refresh runs
	// on exactly the options the synchronous load would.
	if seen.CacheFile != configdomain.ModelsCatalogPath(home) ||
		seen.Endpoint != configdomain.ModelsCatalogEndpoint() ||
		seen.TTL != catalog.DefaultTTL || seen.Force {
		t.Errorf("refresh options = %+v, want config's models.dev options", seen)
	}
	if seen.Fetch == nil {
		t.Error("refresh options carry no fetch: the background load must be one the process can abort")
	}
}

// TestStartCatalogWithAFreshCacheStartsNoRefresh: inside the TTL the cache is
// the answer — nothing is loaded, in the foreground or the background.
func TestStartCatalogWithAFreshCacheStartsNoRefresh(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFreshApplicationCatalog(t, home)
	p := newTestProxy(t, proxyTestConfig(""))
	calls := 0
	p.catalogLoader = func(catalog.RefreshOptions) (*catalog.Catalog, error) {
		calls++
		return catalog.New(map[string]catalog.Model{"refreshed": {Context: 1}}), nil
	}

	p.startCatalog()
	// Stop, then Wait: every task the proxy runs ends at stop, so Wait is a
	// barrier — a refresh started here runs the stub to completion before it
	// returns, and the count is settled.
	p.Lifecycle().BeginStop()
	p.Lifecycle().Wait()
	if calls != 0 {
		t.Fatalf("loader calls = %d, want 0: a cache inside the TTL needs no refresh", calls)
	}
	if m, ok := p.catalogSnapshot().Lookup("test-model"); !ok || m.Context != 4096 {
		t.Fatalf("catalog after boot = %+v (found %v), want the cached test-model", m, ok)
	}
}

// TestStartCatalogWithoutCacheLoadsBeforeServing: nothing on disk means
// nothing to serve with — the load runs on the boot path, as it always did,
// and finishes before startCatalog returns.
func TestStartCatalogWithoutCacheLoadsBeforeServing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	p := newTestProxy(t, proxyTestConfig(""))
	// A catalog the load fetched now, as a successful one always is: nothing
	// is left for a background refresh to do behind the boot path's load.
	loaded := freshApplicationCatalog(t, "loaded", 2048)
	var seen catalog.RefreshOptions
	p.catalogLoader = func(options catalog.RefreshOptions) (*catalog.Catalog, error) {
		seen = options
		return loaded, nil
	}

	p.startCatalog()
	if m, ok := p.catalogSnapshot().Lookup("loaded"); !ok || m.Context != 2048 {
		t.Fatalf("catalog after boot = %+v (found %v), want the synchronous load's result", m, ok)
	}
	if seen.CacheFile != configdomain.ModelsCatalogPath(home) {
		t.Errorf("load options = %+v, want config's cache file", seen)
	}
}

// TestStartCatalogWithoutCacheAndNoSourceRunsWithoutCatalog: with no cache and
// a source that fails, the proxy comes up without request-aware routing —
// the degraded mode a failed load always left.
func TestStartCatalogWithoutCacheAndNoSourceRunsWithoutCatalog(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	p := newTestProxy(t, proxyTestConfig(""))
	p.catalogLoader = func(catalog.RefreshOptions) (*catalog.Catalog, error) {
		return nil, errCatalogSourceUnreachable
	}

	p.startCatalog()
	if p.catalogSnapshot() != nil {
		t.Fatalf("catalog after a failed load = %v, want none", p.catalogSnapshot())
	}
}

// TestCatalogRefreshStopsWithTheProcess: the refresh is a lifecycle task, so
// shutdown must not sit out the source's timeout. The source never answers;
// stopping the process ends the fetch, and the stale cache stays installed.
// No loader stub here — the abort is production wiring under test.
func TestCatalogRefreshStopsWithTheProcess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeApplicationCatalogFetchedAt(t, home, time.Now().Add(-72*time.Hour), "cached-model", 4096)
	arrived := make(chan struct{})
	source := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-r.Context().Done() // never answers: the client has to give up
	}))
	t.Cleanup(source.Close)
	t.Setenv("MP_MODELSDEV_URL", source.URL)
	p := NewProxyWithStatePath(
		&configdomain.Config{Providers: map[string]configdomain.Provider{}},
		filepath.Join(home, "quota_state.json"),
	)
	t.Cleanup(p.Close)
	t.Cleanup(func() { upstreamproxy.SetDefaultProxy("") })

	p.startCatalog()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the stale cache was never handed to a background refresh")
	}
	p.Lifecycle().BeginStop()
	stopped := make(chan struct{})
	go func() {
		p.Lifecycle().Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown is waiting on the models.dev fetch: the refresh must abort when the process stops")
	}
	if m, ok := p.catalogSnapshot().Lookup("cached-model"); !ok || m.Context != 4096 {
		t.Fatalf("catalog after the aborted refresh = %+v (found %v), want the stale cache left in place", m, ok)
	}
}
