// catalog_refresh.go — the models.dev catalog refresh: kept fresh by a loop the proxy lifecycle owns, off the request path.
package app

import (
	"context"
	"time"

	"model-proxy/internal/catalog"
	"model-proxy/internal/observe/logx"
)

const (
	// catalogRefreshBeat is how often the loop looks for a catalog that is
	// due: missing, or older than its TTL.
	catalogRefreshBeat = time.Minute

	// catalogRefreshBackoff is how long a refresh that left the catalog
	// stale — or left none — keeps the next one from starting. An
	// unreachable source costs one background attempt per interval, not one
	// per pass.
	catalogRefreshBackoff = time.Minute
)

// catalogRefreshLoop keeps the models.dev catalog fresh: the first pass runs
// at once, then one pass per beat finds a catalog that is missing or past
// its TTL — one whose refresh failed, which is retried after the backoff, or
// one a long-running daemon simply aged out. Before this loop a refresh ran
// once per boot or reload and a failed one was never tried again: on
// 2026-12-09 23:12 and 2026-12-10 18:19 the host's route to models.dev
// stalled for both of them, and the catalog stayed two days old.
//
// Owner, stop and wait are the Proxy lifecycle: StartRuntimeServices admits
// the loop, Close stops and waits for it, and a fetch under way is canceled
// as soon as the process begins stopping. There is nothing to flush — the
// loop holds no buffered state.
func (p *Proxy) catalogRefreshLoop(stop <-chan struct{}) {
	beat := time.NewTicker(p.catalogBeatOrDefault())
	defer beat.Stop()
	for {
		select {
		case <-stop:
			return
		default:
		}
		p.refreshCatalogIfDue()
		select {
		case <-beat.C:
		case <-stop:
			return
		}
	}
}

// catalogBeatOrDefault is the loop's beat (the proxy's own when a test set
// one, the constant otherwise).
func (p *Proxy) catalogBeatOrDefault() time.Duration {
	if p.catalogBeat > 0 {
		return p.catalogBeat
	}
	return catalogRefreshBeat
}

// refreshCatalogIfDue starts a refresh when the catalog is missing or older
// than its TTL — unless one is under way, or the last one failed inside the
// backoff.
func (p *Proxy) refreshCatalogIfDue() {
	options := catalogOptions()
	now := time.Now()
	p.mu.RLock()
	due := p.catalog == nil || now.Sub(p.catalog.FetchedAt()) >= options.TTL
	refreshing, held := p.catalogRefreshing, now.Before(p.catalogRetryAt)
	p.mu.RUnlock()
	if !due || refreshing || held {
		return
	}
	p.refreshCatalogAsync()
}

// refreshCatalogAsync loads the catalog off the request path, one refresh at
// a time: boot, reload and the loop's passes all come through here, and the
// asks that arrive while one is under way add nothing. The lifecycle owns the
// task (stop and wait at shutdown) and the fetch ends as soon as the process
// begins stopping, so shutdown never sits out the fetch's bound. A load that
// comes back with nothing leaves the previous catalog in place. A lifecycle
// that is already stopping admits no task: the last catalog is all a
// draining process needs.
func (p *Proxy) refreshCatalogAsync() {
	if p.catalogLoader == nil {
		return
	}
	options := catalogOptions()
	p.mu.Lock()
	if p.catalogRefreshing {
		p.mu.Unlock()
		return
	}
	var before time.Time
	if p.catalog != nil {
		before = p.catalog.FetchedAt()
	}
	p.catalogRefreshing = true
	p.mu.Unlock()
	started := time.Now()
	if !p.lifecycle.Run(func(stop <-chan struct{}) {
		stopped := options
		stopped.Fetch = catalogFetchUntilStop(stop, p.catalogFetchTimeoutOrDefault())
		p.loadCatalog(stopped)
		p.catalogRefreshSettled(options, before, started)
	}) {
		p.mu.Lock()
		p.catalogRefreshing = false
		p.mu.Unlock()
	}
}

// catalogRefreshSettled records how a refresh ended. One that leaves no
// catalog, or one still past its TTL, is a failed attempt: the stale catalog
// keeps serving and the next attempt waits for the backoff. Any other ends
// the streak, and is logged when it replaced an older catalog — with the
// attempts it took, if the streak had failed ones. The load may have aborted
// at shutdown; it then counts as failed, which nothing is left to act on.
func (p *Proxy) catalogRefreshSettled(options catalog.RefreshOptions, before, started time.Time) {
	now := time.Now()
	p.mu.Lock()
	p.catalogRefreshing = false
	var refreshed bool
	failures := p.catalogFailures
	if p.catalog == nil || now.Sub(p.catalog.FetchedAt()) >= options.TTL {
		p.catalogFailures++
		p.catalogRetryAt = now.Add(p.catalogBackoffOrDefault())
	} else {
		p.catalogFailures, p.catalogRetryAt = 0, time.Time{}
		refreshed = p.catalog.FetchedAt().After(before)
	}
	p.mu.Unlock()
	if !refreshed {
		return
	}
	if failures > 0 {
		logx.Infof("[models] catalog refreshed in %s (after %d failed attempt(s))",
			now.Sub(started).Round(time.Millisecond), failures)
		return
	}
	logx.Infof("[models] catalog refreshed in %s", now.Sub(started).Round(time.Millisecond))
}

// catalogBackoffOrDefault is the backoff after a failed refresh (the proxy's
// own when a test set one, the constant otherwise).
func (p *Proxy) catalogBackoffOrDefault() time.Duration {
	if p.catalogBackoff > 0 {
		return p.catalogBackoff
	}
	return catalogRefreshBackoff
}

// catalogFetchUntilStop is the refresh's fetch: the HTTP fetch as the catalog
// package defines it, under the daemon's background bound and a context that
// is canceled when stop closes.
func catalogFetchUntilStop(stop <-chan struct{}, timeout time.Duration) catalog.FetchFunc {
	return func(endpoint, etag string) (int, []byte, string, error) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		return catalog.FetchHTTPWithin(ctx, timeout, endpoint, etag)
	}
}

// catalogFetchTimeoutOrDefault is the bound on one background fetch: the
// minute the catalog package allows a refresh nothing waits on — not the
// timeout the boot path once waited behind (the proxy's own when a test set
// one).
func (p *Proxy) catalogFetchTimeoutOrDefault() time.Duration {
	if p.catalogFetchTimeout > 0 {
		return p.catalogFetchTimeout
	}
	return catalog.BackgroundFetchTimeout
}
