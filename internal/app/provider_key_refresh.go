// provider_key_refresh.go — the provider key refresh loop: providers that mint their credential (aqp's key) replace it here, off the request path.
package app

import (
	"context"
	"sort"
	"time"

	"model-proxy/internal/observe/logx"
	"model-proxy/internal/provider"
)

// providerKeyRefreshBeat is how often the loop looks for a due key. It is the
// granularity a key TTL (providers.<name>.aqp_key_ttl) takes effect with —
// which is why config rejects a TTL shorter than it — and it bounds nothing
// else: a mint is attempted only when a key is due.
const providerKeyRefreshBeat = time.Minute

// keyRefreshState is the loop's memory of the refreshes that are failing, by
// provider name (the failure's text): a failure is logged when it starts, not
// on every pass. Owned by the loop's goroutine — its passes run one at a
// time, so it needs no lock.
// keyRefreshFailure records the active failing streak for one provider's key
// refresh loop: lastErr suppresses identical log lines, streak drives alerting
// for sustained non-credential refresh failures.
type keyRefreshFailure struct {
	lastErr string
	streak  int
}

type keyRefreshState map[string]keyRefreshFailure

// providerKeyRefreshLoop replaces providers' minted credentials off the
// request path (provider.KeyRefresher — aqp's key). The first pass runs at
// once, so a provider that just came up holds its key before the first
// request has to mint it; then one pass per beat finds the keys that reached
// their TTL. A due key keeps serving until its mint succeeds, so a failing
// mint endpoint costs requests nothing here. Before this loop the request
// that found the key stale minted it itself, under the provider's mutex, and
// every other request of that provider queued behind it for as long as the
// mint took.
//
// Owner, stop and wait are the Proxy lifecycle: StartRuntimeServices admits
// the loop, Close stops and waits for it, and a mint under way is canceled as
// soon as the process begins stopping, so shutdown never sits out the mint's
// timeout. There is nothing to flush — the loop holds no buffered state.
func (p *Proxy) providerKeyRefreshLoop(stop <-chan struct{}) {
	failing := keyRefreshState{}
	beat := time.NewTicker(p.keyRefreshBeatOrDefault())
	defer beat.Stop()
	for {
		select {
		case <-stop:
			return
		default:
		}
		p.runKeyRefreshPass(stop, failing)
		select {
		case <-beat.C:
		case <-stop:
			return
		}
	}
}

// keyRefreshBeatOrDefault is the loop's beat (the proxy's own when a test set
// one, the constant otherwise).
func (p *Proxy) keyRefreshBeatOrDefault() time.Duration {
	if p.keyRefreshBeat > 0 {
		return p.keyRefreshBeat
	}
	return providerKeyRefreshBeat
}

// runKeyRefreshPass runs one pass under a context that ends with stop.
func (p *Proxy) runKeyRefreshPass(stop <-chan struct{}, failing keyRefreshState) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bindStopToCancel(ctx, cancel, stop)
	p.refreshProviderKeys(ctx, failing)
}

// refreshProviderKeys offers every provider of the current generation that
// mints its credential a refresh. The generation's provider map is taken
// under a brief read lock and is the one snapshot of the pass; the mints run
// outside the lock, one provider at a time, in name order (stable logs). A
// pass its context ends is not logged as a failure: a mint abandoned at
// shutdown says nothing about the mint endpoint.
func (p *Proxy) refreshProviderKeys(ctx context.Context, failing keyRefreshState) {
	providers := p.providerSnapshot()
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		refresher, ok := providers[name].(provider.KeyRefresher)
		if !ok {
			continue // a static key or refresh-token OAuth: nothing comes due here
		}
		started := time.Now()
		refreshed, err := refresher.RefreshKeyIfDue(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			prev := failing[name]
			if prev.lastErr != err.Error() {
				logx.Warnf("[provider=%s] key refresh failed: %v", name, err)
			}
			prev.lastErr = err.Error()
			prev.streak++
			failing[name] = prev
			p.alertKeyRefreshFailed(name, err, prev.streak)
		case refreshed:
			delete(failing, name)
			p.alertKeyRefreshRecovered(name)
			logx.Infof("[provider=%s] key refreshed in %s (TTL %s)", name,
				time.Since(started).Round(time.Millisecond), refresher.KeyTTL())
		case failing[name].streak > 0:
			// Nothing is due and nothing failed after a failing streak — the
			// request path minted, or a reload brought in a fresh key.
			delete(failing, name)
			p.alertKeyRefreshRecovered(name)
			logx.Infof("[provider=%s] key refresh recovered", name)
		}
	}
}
