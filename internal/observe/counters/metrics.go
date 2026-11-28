package counters

import (
	"sync"
	"sync/atomic"
	"time"
)

// PMKey is the (provider, model) key shared by metrics and token counters.
// For pooled providers Provider is the virtual id ("name#<accountID>"); Model is
// the rewrite-target upstream model name (not the exposed/client name).
type PMKey struct {
	Provider string
	Model    string
}

// MetricsEvent identifies a counter to bump on the forward hot path.
type MetricsEvent string

const (
	EvRequests       MetricsEvent = "requests"
	EvFailovers      MetricsEvent = "failovers"
	EvRateLimited429 MetricsEvent = "rate_limited_429"
	EvFailures       MetricsEvent = "failures"
	// Guard (DLP-lite) secret-scan hits reuse the same trick: counted under the
	// virtual key ("guard", <pattern type name>) so /api/stats gets a hit time
	// series with zero schema change. The model column holds the pattern TYPE
	// NAME only — matched secret bytes never reach any counter, log, or event.
	EvGuardHits MetricsEvent = "guard_hits"
	// Upstream attempt outcomes, counted under the virtual key ("attempts",
	// <outcome>): ok = committed 2xx, hard = failure-class attempt, rate_limited
	// = 429. attempts.ok − requests ≈ zero and attempts − ok = retry overhead;
	// a per-outcome time series lands in /api/stats with zero schema change
	// (Switchyard's upstream_attempts{outcome} equivalent).
	EvAttemptOK          MetricsEvent = "attempt_ok"
	EvAttemptHard        MetricsEvent = "attempt_hard"
	EvAttemptRateLimited MetricsEvent = "attempt_rate_limited"
	// Routing-decision duration, observed under the virtual key ("routing",
	// "decision") via AddLatency: latency_ms_sum / first_byte_count there (one
	// sample per observation, no first byte) is the mean scheduling+planning
	// time — the proxy's own overhead, separate from upstream TTFT.
	EvRoutingObserved MetricsEvent = "routing_observed"
	// Routing selector observations, counted under the virtual key
	// ("routing", "selector"): one per route-level decisions selector call.
	EvRoutingSelectorObserved MetricsEvent = "routing_selector_observed"
)

// VirtualProviders names the counter namespaces that share the (provider,
// model) key space with upstream usage but are NOT upstream providers: guard
// hits, attempt outcomes and routing-decision latency. The legacy fusion entry
// only keeps historical rows out of token/cost projections. They are meaningful
// in the /api/stats per-minute time series (the
// "virtual key" trick documented above), but must never be projected as token
// usage or billable models by /api/tokens or /api/analytics.
var VirtualProviders = map[string]struct{}{
	"guard":    {},
	"attempts": {},
	"routing":  {},
	"fusion":   {},
}

// IsVirtualProvider reports whether provider is a virtual counter namespace
// (see VirtualProviders) rather than a real upstream provider.
func IsVirtualProvider(provider string) bool {
	_, ok := VirtualProviders[provider]
	return ok
}

type ProviderMetrics struct {
	Requests       atomic.Uint64
	Failovers      atomic.Uint64
	RateLimited429 atomic.Uint64
	Failures       atomic.Uint64
	LastRequestAt  atomic.Int64 // unix seconds
	// LatencySum/TTFTSum are cumulative millisecond sums over recorded latency
	// observations, and FirstByteCount is how many there are: avg =
	// sum/FirstByteCount. On the forward path an observation is a STREAMED
	// answer; a buffered answer (non-stream upstream, a JSON answer expanded
	// to SSE, a stream folded into JSON) writes its first byte only once the
	// whole answer exists — that time is the generation — so it records
	// neither sum. Latency = upstream response-HEADER arrival (send →
	// headers; excludes the streamed body and client slow-read); TTFT = send
	// → first byte written to the client.
	// DurationSum/GenerationSum cover every committed response; avg =
	// sum/requests. Duration = full call wall-clock (send → end of streamed
	// body); Generation = the per-call generation window
	// (stats.GenerationWindowMs — duration minus TTFT, full call when the body
	// arrived in bulk), the analytics tok/s denominator.
	LatencySum     atomic.Uint64
	TTFTSum        atomic.Uint64
	FirstByteCount atomic.Uint64
	DurationSum    atomic.Uint64
	GenerationSum  atomic.Uint64
}

// ProviderMetricsSnapshot is the JSON-friendly, lock-acquired copy.
type ProviderMetricsSnapshot struct {
	Requests       uint64 `json:"requests"`
	Failovers      uint64 `json:"failovers"`
	RateLimited429 uint64 `json:"rate_limited_429"`
	Failures       uint64 `json:"failures"`
	LastRequestAt  int64  `json:"last_request_at"`
	LatencySum     uint64 `json:"latency_ms_sum"`
	TTFTSum        uint64 `json:"ttft_ms_sum"`
	FirstByteCount uint64 `json:"first_byte_count"`
	DurationSum    uint64 `json:"duration_ms_sum"`
	GenerationSum  uint64 `json:"generation_ms_sum"`
}

type MetricsStore struct {
	started time.Time
	// mu guards the map only. Increments acquire mu briefly to get-or-create
	// the per-(provider,model) entry, then do an atomic add; snapshots acquire mu
	// to iterate the map.
	mu sync.Mutex
	m  map[PMKey]*ProviderMetrics
}

func NewMetricsStore() *MetricsStore {
	return &MetricsStore{started: time.Now(), m: map[PMKey]*ProviderMetrics{}}
}

func (s *MetricsStore) StartedAt() time.Time { return s.started }

// entry returns the per-(provider,model) metrics, creating it if absent.
func (s *MetricsStore) Entry(k PMKey) *ProviderMetrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	pm := s.m[k]
	if pm == nil {
		pm = &ProviderMetrics{}
		s.m[k] = pm
	}
	return pm
}

// inc bumps one counter for a (provider, model) (hot path: one atomic add + map
// lookup). Model is the rewrite-target upstream model (t.Model on the forward
// path), so failovers/429/failures are attributed to the same model the request
// was sent to.
func (s *MetricsStore) Inc(provider, model string, ev MetricsEvent) {
	pm := s.Entry(PMKey{Provider: provider, Model: model})
	switch ev {
	case EvRequests:
		pm.Requests.Add(1)
		pm.LastRequestAt.Store(time.Now().Unix())
	case EvFailovers:
		pm.Failovers.Add(1)
	case EvRateLimited429:
		pm.RateLimited429.Add(1)
	case EvFailures:
		pm.Failures.Add(1)
	case EvGuardHits:
		pm.Requests.Add(1)
		pm.LastRequestAt.Store(time.Now().Unix())
	case EvAttemptOK, EvAttemptHard, EvAttemptRateLimited, EvRoutingObserved, EvRoutingSelectorObserved:
		pm.Requests.Add(1)
		pm.LastRequestAt.Store(time.Now().Unix())
	}
}

// AddLatency records one latency observation — the upstream-header latency
// and the first byte (milliseconds) — for a (provider, model) and counts the
// sample both averages divide by. On the forward hot path only a STREAMED
// answer calls it (once per streamed committed target): a buffered answer
// is a request and a duration but brings no first byte. Series without a
// first byte pass ttft 0 (the routing observation, timed by the proxy
// itself).
func (s *MetricsStore) AddLatency(provider, model string, latencyMs, ttftMs uint64) {
	pm := s.Entry(PMKey{Provider: provider, Model: model})
	pm.LatencySum.Add(latencyMs)
	pm.TTFTSum.Add(ttftMs)
	pm.FirstByteCount.Add(1)
}

// addDuration records one served response's FULL call wall-clock (send → end
// of the streamed body, milliseconds) — distinct from AddLatency's
// header-arrival latency, which excludes the generation tail. This is the
// basis of the token-per-second denominator (the analytics block subtracts
// TTFT for the generation window).
func (s *MetricsStore) AddDuration(provider, model string, totalMs uint64) {
	pm := s.Entry(PMKey{Provider: provider, Model: model})
	pm.DurationSum.Add(totalMs)
}

// addGeneration records one served response's generation window (milliseconds)
// — stats.GenerationWindowMs output, classified per call at commit time
// (streamed → duration−TTFT; bulk arrival → full duration). Analytics divides
// output tokens by the summed windows; see generation.go for the definition.
func (s *MetricsStore) AddGeneration(provider, model string, genMs uint64) {
	pm := s.Entry(PMKey{Provider: provider, Model: model})
	pm.GenerationSum.Add(genMs)
}

// snapshot returns a detached per-(provider,model) copy. Callers may read the
// returned map without holding the lock. Entries are read UNDER the lock: a
// concurrent Reset between key collection and a re-creating Entry lookup used
// to resurrect phantom zero-count entries into the snapshot.
func (s *MetricsStore) Snapshot() map[PMKey]ProviderMetricsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[PMKey]ProviderMetricsSnapshot, len(s.m))
	for k, pm := range s.m {
		out[k] = ProviderMetricsSnapshot{
			Requests:       pm.Requests.Load(),
			Failovers:      pm.Failovers.Load(),
			RateLimited429: pm.RateLimited429.Load(),
			Failures:       pm.Failures.Load(),
			LastRequestAt:  pm.LastRequestAt.Load(),
			LatencySum:     pm.LatencySum.Load(),
			TTFTSum:        pm.TTFTSum.Load(),
			FirstByteCount: pm.FirstByteCount.Load(),
			DurationSum:    pm.DurationSum.Load(),
			GenerationSum:  pm.GenerationSum.Load(),
		}
	}
	return out
}

// aggregateByProvider collapses the per-(provider,model) counters to per-provider
// totals (summing across models). Used by /api/status so the existing
// provider-keyed "counters" shape (and the Web UI Providers card) is unchanged
// despite the store now being model-aware.
func (s *MetricsStore) AggregateByProvider() map[string]ProviderMetricsSnapshot {
	per := map[string]ProviderMetricsSnapshot{}
	for k, snap := range s.Snapshot() {
		cur := per[k.Provider]
		cur.Requests += snap.Requests
		cur.Failovers += snap.Failovers
		cur.RateLimited429 += snap.RateLimited429
		cur.Failures += snap.Failures
		cur.LatencySum += snap.LatencySum
		cur.TTFTSum += snap.TTFTSum
		cur.FirstByteCount += snap.FirstByteCount
		cur.DurationSum += snap.DurationSum
		cur.GenerationSum += snap.GenerationSum
		if snap.LastRequestAt > cur.LastRequestAt {
			cur.LastRequestAt = snap.LastRequestAt
		}
		per[k.Provider] = cur
	}
	return per
}

// seed sets a (provider,model) entry's counters to a baseline value (used on
// boot to restore cumulative totals persisted in SQLite). Seeds are rare
// (boot-only), so the per-key Lock/entry overhead is fine.
func (s *MetricsStore) Seed(k PMKey, snap ProviderMetricsSnapshot) {
	pm := s.Entry(k)
	pm.Requests.Store(snap.Requests)
	pm.Failovers.Store(snap.Failovers)
	pm.RateLimited429.Store(snap.RateLimited429)
	pm.Failures.Store(snap.Failures)
	pm.LastRequestAt.Store(snap.LastRequestAt)
	pm.LatencySum.Store(snap.LatencySum)
	pm.TTFTSum.Store(snap.TTFTSum)
	pm.FirstByteCount.Store(snap.FirstByteCount)
	pm.DurationSum.Store(snap.DurationSum)
	pm.GenerationSum.Store(snap.GenerationSum)
}

// reset zeroes every counter (in-memory). The SQLite history is cleared
// separately by internal/observe/stats.Store.Reset; statsFlusher coordinates
// both under one application-level lock.
func (s *MetricsStore) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m = map[PMKey]*ProviderMetrics{}
}

// adoptProviderKey re-keys every (from, model) entry onto the matching
// (to, model) key, ADDING values into any existing target entry — the
// in-memory half of a runtime provider-key rename (legacy bare name → pooled
// virtual key) on a live pipeline. It returns the number of entries moved.
// Callers run it at reload boundaries where from-key writers have stopped
// (the generation swap precedes it); a straggler increment racing the move
// lands on the detached from-entry and is lost — the same degradation the
// durable rename tolerates for in-flight old-generation commits.
func (s *MetricsStore) AdoptProviderKey(from, to string) int {
	if from == "" || to == "" || from == to {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	moved := 0
	for k, src := range s.m {
		if k.Provider != from {
			continue
		}
		delete(s.m, k)
		dstKey := PMKey{Provider: to, Model: k.Model}
		dst := s.m[dstKey]
		if dst == nil {
			dst = &ProviderMetrics{}
			s.m[dstKey] = dst
		}
		dst.Requests.Add(src.Requests.Load())
		dst.Failovers.Add(src.Failovers.Load())
		dst.RateLimited429.Add(src.RateLimited429.Load())
		dst.Failures.Add(src.Failures.Load())
		// LastRequestAt is a unix timestamp, not a sum: keep the max. A plain
		// Store could regress it behind a concurrent hot-path Store of "now",
		// so take it with a CAS loop.
		for {
			old := dst.LastRequestAt.Load()
			if src.LastRequestAt.Load() <= old {
				break
			}
			if dst.LastRequestAt.CompareAndSwap(old, src.LastRequestAt.Load()) {
				break
			}
		}
		dst.LatencySum.Add(src.LatencySum.Load())
		dst.TTFTSum.Add(src.TTFTSum.Load())
		dst.FirstByteCount.Add(src.FirstByteCount.Load())
		dst.DurationSum.Add(src.DurationSum.Load())
		dst.GenerationSum.Add(src.GenerationSum.Load())
		moved++
	}
	return moved
}
