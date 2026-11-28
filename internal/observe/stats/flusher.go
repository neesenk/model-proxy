// flusher.go owns the runtime stats projection: detached cumulative counter
// snapshots are diffed into per-minute batches and durably flushed into the
// Store, with bounded backlog coalescing and a shutdown retry window.
package stats

import (
	"context"
	"model-proxy/internal/observe/logx"
	"path/filepath"
	"sync"
	"time"

	obscounters "model-proxy/internal/observe/counters"
)

const (
	// A Store outage may retain at most six hours of exact minute batches per
	// pipeline. Beyond that, the two oldest batches are folded together: totals
	// remain lossless while only the oldest minute resolution is degraded.
	MaxPendingStatsBatches = 360
	// Bound SQLite transactions and flusher.mu hold time during recovery.
	MaxStatsBatchesPerFlush    = 30
	StatsShutdownFlushTimeout  = 2 * time.Second
	StatsShutdownRetryInterval = 25 * time.Millisecond
)

// Sink is the durable half of the runtime stats projection. Keeping this
// narrow port at the composition boundary makes retry/reset ordering testable
// without exposing SQLite internals to the root package.
type Sink interface {
	FlushContext(context.Context, int64, map[Key]Counters) error
	FlushAgentsContext(context.Context, int64, map[AgentKey]AgentCounters) error
	FlushMCPBucketsContext(context.Context, int64, []MCPBucketDelta) error
	FlushMCPToolBucketsContext(context.Context, int64, []MCPToolBucketDelta) error
	PruneContext(context.Context, time.Time) error
	Reset() error
}

// Flusher projects detached cumulative snapshots from the three hot-path
// counter owners into minute deltas. It is application orchestration, not part
// of the SQLite Store: reset must coordinate runtime counters and the durable
// baseline under the same lock.
type Flusher struct {
	stats   Sink
	metrics *obscounters.MetricsStore
	tokens  *obscounters.TokenCounter
	agents  *obscounters.AgentCounter

	mcpStats *obscounters.MCPStats
	mcpKind  func(string) (MCPKind, bool)

	mu           sync.Mutex
	prev         map[Key]Counters
	agentPrev    map[AgentKey]AgentCounters
	mcpPrev      map[string]obscounters.MCPStatRaw
	mcpToolPrev  map[obscounters.MCPToolKey]obscounters.MCPStatRaw
	pending      []Batch
	agentQueue   []AgentBatch
	mcpQueue     []MCPBatch
	mcpToolQueue []MCPToolBatch
	lastBucket   int64

	flushFailures        uint64
	agentFlushFailures   uint64
	mcpFlushFailures     uint64
	mcpToolFlushFailures uint64
	pruneFailures        uint64
	coalesced            uint64
	agentCoalesced       uint64
	mcpCoalesced         uint64
	mcpToolCoalesced     uint64
}

type Batch struct {
	minute int64
	deltas map[Key]Counters
}

type AgentBatch struct {
	minute int64
	deltas map[AgentKey]AgentCounters
}

type MCPBatch struct {
	minute int64
	deltas []MCPBucketDelta
}

type MCPToolBatch struct {
	minute int64
	deltas []MCPToolBucketDelta
}

// FlusherOption configures an optional counter input on a Flusher.
type FlusherOption func(*Flusher)

// WithMCPStats wires the MCP gateway call counter into the flusher. kind
// resolves each recorded name to "server" or "route"; names it cannot classify
// are skipped.
func WithMCPStats(
	stats *obscounters.MCPStats,
	kind func(string) (MCPKind, bool),
) FlusherOption {
	return func(f *Flusher) {
		f.mcpStats = stats
		f.mcpKind = kind
	}
}

func NewFlusher(
	stats Sink,
	metrics *obscounters.MetricsStore,
	tokens *obscounters.TokenCounter,
	agents *obscounters.AgentCounter,
	baseline map[Key]Counters,
	agentBaseline map[AgentKey]AgentCounters,
	opts ...FlusherOption,
) *Flusher {
	f := &Flusher{
		stats: stats, metrics: metrics, tokens: tokens, agents: agents, prev: baseline,
		agentPrev: agentBaseline,
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

func (f *Flusher) collect() map[Key]Counters {
	snapshot := map[Key]Counters{}
	if f.metrics != nil {
		for key, metrics := range f.metrics.Snapshot() {
			statsKey := Key{Provider: key.Provider, Model: key.Model}
			counters := snapshot[statsKey]
			counters.Requests = metrics.Requests
			counters.Failovers = metrics.Failovers
			counters.RateLimited429 = metrics.RateLimited429
			counters.Failures = metrics.Failures
			counters.LastRequestAt = metrics.LastRequestAt
			counters.LatencySum = metrics.LatencySum
			counters.TTFTSum = metrics.TTFTSum
			counters.FirstByteCount = metrics.FirstByteCount
			counters.DurationSum = metrics.DurationSum
			counters.GenSum = metrics.GenerationSum
			snapshot[statsKey] = counters
		}
	}
	if f.tokens != nil {
		for key, usage := range f.tokens.Snapshot() {
			statsKey := Key{Provider: key.Provider, Model: key.Model}
			counters := snapshot[statsKey]
			counters.Input = usage.Input
			counters.Output = usage.Output
			counters.CacheCreation = usage.CacheCreation
			counters.CacheRead = usage.CacheRead
			counters.TokenRequests = usage.Requests
			snapshot[statsKey] = counters
		}
	}
	return snapshot
}

func (f *Flusher) collectAgents() map[AgentKey]AgentCounters {
	if f.agents == nil {
		return nil
	}
	source := f.agents.Snapshot()
	snapshot := make(map[AgentKey]AgentCounters, len(source))
	for key, counters := range source {
		snapshot[AgentKey{
			Agent: key.Agent, Provider: key.Provider, Model: key.Model,
		}] = AgentCounters{
			Requests: counters.Requests, Input: counters.Input, Output: counters.Output,
			CacheCreation: counters.CacheCreation, CacheRead: counters.CacheRead,
			LatencySum: counters.LatencySum, TTFTSum: counters.TTFTSum, FirstByteCount: counters.FirstByteCount,
			DurationSum: counters.DurationSum, GenSum: counters.GenerationSum,
			Failures: counters.Failures,
		}
	}
	return snapshot
}

func (f *Flusher) collectMCP() map[string]obscounters.MCPStatRaw {
	if f.mcpStats == nil {
		return nil
	}
	return f.mcpStats.RawSnapshot()
}

func (f *Flusher) collectMCPTools() map[obscounters.MCPToolKey]obscounters.MCPStatRaw {
	if f.mcpStats == nil {
		return nil
	}
	return f.mcpStats.RawToolSnapshot()
}

// DiffCounters returns cur-prev, clamped at zero. LastRequestAt is carried as a
// cumulative maximum because Store merges it with MAX rather than addition.
func DiffCounters(
	current, previous map[Key]Counters,
) map[Key]Counters {
	deltas := map[Key]Counters{}
	for key, currentCounters := range current {
		previousCounters := previous[key]
		delta := Counters{
			Requests:       SubtractCounter(currentCounters.Requests, previousCounters.Requests),
			Failovers:      SubtractCounter(currentCounters.Failovers, previousCounters.Failovers),
			RateLimited429: SubtractCounter(currentCounters.RateLimited429, previousCounters.RateLimited429),
			Failures:       SubtractCounter(currentCounters.Failures, previousCounters.Failures),
			Input:          SubtractCounter(currentCounters.Input, previousCounters.Input),
			Output:         SubtractCounter(currentCounters.Output, previousCounters.Output),
			CacheCreation:  SubtractCounter(currentCounters.CacheCreation, previousCounters.CacheCreation),
			CacheRead:      SubtractCounter(currentCounters.CacheRead, previousCounters.CacheRead),
			TokenRequests:  SubtractCounter(currentCounters.TokenRequests, previousCounters.TokenRequests),
			LastRequestAt:  currentCounters.LastRequestAt,
			LatencySum:     SubtractCounter(currentCounters.LatencySum, previousCounters.LatencySum),
			TTFTSum:        SubtractCounter(currentCounters.TTFTSum, previousCounters.TTFTSum),
			FirstByteCount: SubtractCounter(currentCounters.FirstByteCount, previousCounters.FirstByteCount),
			DurationSum:    SubtractCounter(currentCounters.DurationSum, previousCounters.DurationSum),
			GenSum:         SubtractCounter(currentCounters.GenSum, previousCounters.GenSum),
		}
		if delta.Requests == 0 && delta.Failovers == 0 &&
			delta.RateLimited429 == 0 && delta.Failures == 0 &&
			delta.Input == 0 && delta.Output == 0 &&
			delta.CacheCreation == 0 && delta.CacheRead == 0 &&
			delta.TokenRequests == 0 && delta.LatencySum == 0 &&
			delta.TTFTSum == 0 && delta.FirstByteCount == 0 && delta.DurationSum == 0 &&
			delta.GenSum == 0 {
			continue
		}
		deltas[key] = delta
	}
	return deltas
}

func DiffAgent(
	current, previous map[AgentKey]AgentCounters,
) map[AgentKey]AgentCounters {
	deltas := map[AgentKey]AgentCounters{}
	for key, currentCounters := range current {
		previousCounters := previous[key]
		delta := AgentCounters{
			Requests:       SubtractCounter(currentCounters.Requests, previousCounters.Requests),
			Input:          SubtractCounter(currentCounters.Input, previousCounters.Input),
			Output:         SubtractCounter(currentCounters.Output, previousCounters.Output),
			CacheCreation:  SubtractCounter(currentCounters.CacheCreation, previousCounters.CacheCreation),
			CacheRead:      SubtractCounter(currentCounters.CacheRead, previousCounters.CacheRead),
			LatencySum:     SubtractCounter(currentCounters.LatencySum, previousCounters.LatencySum),
			TTFTSum:        SubtractCounter(currentCounters.TTFTSum, previousCounters.TTFTSum),
			FirstByteCount: SubtractCounter(currentCounters.FirstByteCount, previousCounters.FirstByteCount),
			DurationSum:    SubtractCounter(currentCounters.DurationSum, previousCounters.DurationSum),
			GenSum:         SubtractCounter(currentCounters.GenSum, previousCounters.GenSum),
			Failures:       SubtractCounter(currentCounters.Failures, previousCounters.Failures),
		}
		if delta.Requests == 0 && delta.Input == 0 && delta.Output == 0 &&
			delta.CacheCreation == 0 && delta.CacheRead == 0 &&
			delta.LatencySum == 0 && delta.TTFTSum == 0 && delta.FirstByteCount == 0 &&
			delta.DurationSum == 0 && delta.GenSum == 0 && delta.Failures == 0 {
			continue
		}
		deltas[key] = delta
	}
	return deltas
}

func SubtractCounter(current, previous uint64) uint64 {
	if current <= previous {
		return 0
	}
	return current - previous
}

// flush performs one snapshot/diff/persist/prune cycle. New deltas are first
// assigned to their completed-minute batch, then each pipeline drains its
// oldest pending batches in order. A transient Store failure therefore retains
// both the counters and their original minute instead of shifting accumulated
// data into a later bucket. It reports whether any batch was durably written.
// Flush runs one snapshot/diff/persist/prune cycle with a background context.
func (f *Flusher) Flush(now time.Time) bool {
	return f.FlushContextCycle(context.Background(), now)
}

func (f *Flusher) FlushContextCycle(ctx context.Context, now time.Time) bool {
	if !f.lockContext(ctx) {
		return false
	}
	defer f.mu.Unlock()

	current := f.collect()
	deltas := DiffCounters(current, f.prev)
	agentCurrent := f.collectAgents()
	agentDeltas := DiffAgent(agentCurrent, f.agentPrev)
	mcpCurrent := f.collectMCP()
	mcpDeltas := DiffMCP(mcpCurrent, f.mcpPrev, f.mcpKind)
	mcpToolCurrent := f.collectMCPTools()
	mcpToolDeltas := DiffMCPTools(mcpToolCurrent, f.mcpToolPrev, f.mcpKind)

	if len(deltas) > 0 || len(agentDeltas) > 0 || len(mcpDeltas) > 0 || len(mcpToolDeltas) > 0 {
		minute := now.Unix()/60*60 - 60
		if minute <= f.lastBucket {
			minute = f.lastBucket + 60
		}
		f.lastBucket = minute
		if len(deltas) > 0 {
			f.enqueue(Batch{minute: minute, deltas: deltas})
		}
		if len(agentDeltas) > 0 {
			f.enqueueAgent(AgentBatch{minute: minute, deltas: agentDeltas})
		}
		if len(mcpDeltas) > 0 {
			f.enqueueMCP(MCPBatch{minute: minute, deltas: mcpDeltas})
		}
		if len(mcpToolDeltas) > 0 {
			f.enqueueMCPTool(MCPToolBatch{minute: minute, deltas: mcpToolDeltas})
		}
	}
	// The detached batches now own every observed delta, so baselines can move
	// even if SQLite is temporarily unavailable. Reset clears all queues under
	// this same mutex.
	f.prev = current
	f.agentPrev = agentCurrent
	f.mcpPrev = mcpCurrent
	f.mcpToolPrev = mcpToolCurrent

	wrote := f.flushPending(ctx, MaxStatsBatchesPerFlush)
	wrote = f.flushPendingMCP(ctx, MaxStatsBatchesPerFlush) || wrote
	wrote = f.flushPendingMCPTools(ctx, MaxStatsBatchesPerFlush) || wrote
	f.prune(ctx, now)
	return wrote
}

func (f *Flusher) lockContext(ctx context.Context) bool {
	if ctx == nil || ctx.Done() == nil {
		f.mu.Lock()
		return true
	}
	if f.mu.TryLock() {
		return true
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if f.mu.TryLock() {
				return true
			}
		}
	}
}

func (f *Flusher) enqueue(batch Batch) {
	f.pending = append(f.pending, batch)
	if len(f.pending) <= MaxPendingStatsBatches {
		return
	}
	MergeDeltas(f.pending[1].deltas, f.pending[0].deltas)
	f.pending[1].minute = f.pending[0].minute
	f.pending = f.pending[1:]
	f.coalesced++
	if f.coalesced == 1 || f.coalesced%60 == 0 {
		logx.Warnf(
			"[stats] provider backlog exceeded %d batches; coalesced %d old minute batches",
			MaxPendingStatsBatches,
			f.coalesced,
		)
	}
}

func (f *Flusher) enqueueAgent(batch AgentBatch) {
	f.agentQueue = append(f.agentQueue, batch)
	if len(f.agentQueue) <= MaxPendingStatsBatches {
		return
	}
	MergeAgentDeltas(f.agentQueue[1].deltas, f.agentQueue[0].deltas)
	f.agentQueue[1].minute = f.agentQueue[0].minute
	f.agentQueue = f.agentQueue[1:]
	f.agentCoalesced++
	if f.agentCoalesced == 1 || f.agentCoalesced%60 == 0 {
		logx.Warnf(
			"[stats] agent backlog exceeded %d batches; coalesced %d old minute batches",
			MaxPendingStatsBatches,
			f.agentCoalesced,
		)
	}
}

func MergeDeltas(
	destination, source map[Key]Counters,
) {
	for key, add := range source {
		current := destination[key]
		current.Requests += add.Requests
		current.Failovers += add.Failovers
		current.RateLimited429 += add.RateLimited429
		current.Failures += add.Failures
		current.Input += add.Input
		current.Output += add.Output
		current.CacheCreation += add.CacheCreation
		current.CacheRead += add.CacheRead
		current.TokenRequests += add.TokenRequests
		if add.LastRequestAt > current.LastRequestAt {
			current.LastRequestAt = add.LastRequestAt
		}
		current.LatencySum += add.LatencySum
		current.TTFTSum += add.TTFTSum
		current.FirstByteCount += add.FirstByteCount
		current.DurationSum += add.DurationSum
		current.GenSum += add.GenSum
		destination[key] = current
	}
}

func MergeAgentDeltas(
	destination, source map[AgentKey]AgentCounters,
) {
	for key, add := range source {
		current := destination[key]
		current.Requests += add.Requests
		current.Input += add.Input
		current.Output += add.Output
		current.CacheCreation += add.CacheCreation
		current.CacheRead += add.CacheRead
		current.LatencySum += add.LatencySum
		current.TTFTSum += add.TTFTSum
		current.FirstByteCount += add.FirstByteCount
		current.DurationSum += add.DurationSum
		current.GenSum += add.GenSum
		current.Failures += add.Failures
		destination[key] = current
	}
}

func (f *Flusher) enqueueMCP(batch MCPBatch) {
	f.mcpQueue = append(f.mcpQueue, batch)
	if len(f.mcpQueue) <= MaxPendingStatsBatches {
		return
	}
	merged := map[string]MCPBucketDelta{}
	for _, d := range f.mcpQueue[0].deltas {
		merged[d.Name] = d
	}
	for _, d := range f.mcpQueue[1].deltas {
		cur := merged[d.Name]
		cur.Calls += d.Calls
		cur.Errors += d.Errors
		cur.LatencyMsSum += d.LatencyMsSum
		if d.LastCallAt > cur.LastCallAt {
			cur.LastCallAt = d.LastCallAt
		}
		merged[d.Name] = cur
	}
	f.mcpQueue[1].minute = f.mcpQueue[0].minute
	f.mcpQueue[1].deltas = make([]MCPBucketDelta, 0, len(merged))
	for _, d := range merged {
		f.mcpQueue[1].deltas = append(f.mcpQueue[1].deltas, d)
	}
	f.mcpQueue = f.mcpQueue[1:]
	f.mcpCoalesced++
	if f.mcpCoalesced == 1 || f.mcpCoalesced%60 == 0 {
		logx.Warnf(
			"[stats] MCP backlog exceeded %d batches; coalesced %d old minute batches",
			MaxPendingStatsBatches,
			f.mcpCoalesced,
		)
	}
}

func (f *Flusher) enqueueMCPTool(batch MCPToolBatch) {
	f.mcpToolQueue = append(f.mcpToolQueue, batch)
	if len(f.mcpToolQueue) <= MaxPendingStatsBatches {
		return
	}
	type mergeKey struct {
		name string
		tool string
	}
	merged := map[mergeKey]MCPToolBucketDelta{}
	for _, d := range f.mcpToolQueue[0].deltas {
		merged[mergeKey{d.Name, d.Tool}] = d
	}
	for _, d := range f.mcpToolQueue[1].deltas {
		cur := merged[mergeKey{d.Name, d.Tool}]
		cur.Calls += d.Calls
		cur.Errors += d.Errors
		cur.LatencyMsSum += d.LatencyMsSum
		if d.LastCallAt > cur.LastCallAt {
			cur.LastCallAt = d.LastCallAt
		}
		merged[mergeKey{d.Name, d.Tool}] = cur
	}
	f.mcpToolQueue[1].minute = f.mcpToolQueue[0].minute
	f.mcpToolQueue[1].deltas = make([]MCPToolBucketDelta, 0, len(merged))
	for _, d := range merged {
		f.mcpToolQueue[1].deltas = append(f.mcpToolQueue[1].deltas, d)
	}
	f.mcpToolQueue = f.mcpToolQueue[1:]
	f.mcpToolCoalesced++
	if f.mcpToolCoalesced == 1 || f.mcpToolCoalesced%60 == 0 {
		logx.Warnf(
			"[stats] MCP tool backlog exceeded %d batches; coalesced %d old minute batches",
			MaxPendingStatsBatches,
			f.mcpToolCoalesced,
		)
	}
}

func (f *Flusher) flushPending(ctx context.Context, limit int) bool {
	wrote := false
	for attempts := 0; len(f.pending) > 0 && attempts < limit; attempts++ {
		batch := f.pending[0]
		if err := f.stats.FlushContext(ctx, batch.minute, batch.deltas); err != nil {
			f.flushFailures++
			if f.flushFailures == 1 || f.flushFailures%60 == 0 {
				logx.Warnf(
					"[stats] flush failed: %v (minute %d retained; attempt %d)",
					err,
					batch.minute,
					f.flushFailures,
				)
			}
			break
		}
		f.flushFailures = 0
		f.pending = f.pending[1:]
		wrote = true
	}
	for attempts := 0; len(f.agentQueue) > 0 && attempts < limit; attempts++ {
		batch := f.agentQueue[0]
		if err := f.stats.FlushAgentsContext(ctx, batch.minute, batch.deltas); err != nil {
			f.agentFlushFailures++
			if f.agentFlushFailures == 1 || f.agentFlushFailures%60 == 0 {
				logx.Warnf(
					"[stats] agent flush failed: %v (minute %d retained; attempt %d)",
					err,
					batch.minute,
					f.agentFlushFailures,
				)
			}
			break
		}
		f.agentFlushFailures = 0
		f.agentQueue = f.agentQueue[1:]
		wrote = true
	}
	return wrote
}

func (f *Flusher) flushPendingMCP(ctx context.Context, limit int) bool {
	wrote := false
	for attempts := 0; len(f.mcpQueue) > 0 && attempts < limit; attempts++ {
		batch := f.mcpQueue[0]
		if err := f.stats.FlushMCPBucketsContext(ctx, batch.minute, batch.deltas); err != nil {
			f.mcpFlushFailures++
			if f.mcpFlushFailures == 1 || f.mcpFlushFailures%60 == 0 {
				logx.Warnf(
					"[stats] MCP flush failed: %v (minute %d retained; attempt %d)",
					err,
					batch.minute,
					f.mcpFlushFailures,
				)
			}
			break
		}
		f.mcpFlushFailures = 0
		f.mcpQueue = f.mcpQueue[1:]
		wrote = true
	}
	return wrote
}

func (f *Flusher) flushPendingMCPTools(ctx context.Context, limit int) bool {
	wrote := false
	for attempts := 0; len(f.mcpToolQueue) > 0 && attempts < limit; attempts++ {
		batch := f.mcpToolQueue[0]
		if err := f.stats.FlushMCPToolBucketsContext(ctx, batch.minute, batch.deltas); err != nil {
			f.mcpToolFlushFailures++
			if f.mcpToolFlushFailures == 1 || f.mcpToolFlushFailures%60 == 0 {
				logx.Warnf(
					"[stats] MCP tool flush failed: %v (minute %d retained; attempt %d)",
					err,
					batch.minute,
					f.mcpToolFlushFailures,
				)
			}
			break
		}
		f.mcpToolFlushFailures = 0
		f.mcpToolQueue = f.mcpToolQueue[1:]
		wrote = true
	}
	return wrote
}

func (f *Flusher) PendingCounts() (provider, agent int) {
	provider, agent, _, _, _ = f.pendingAll(context.Background())
	return provider, agent
}

func (f *Flusher) PendingCountsContext(
	ctx context.Context,
) (provider, agent int, locked bool) {
	provider, agent, _, _, locked = f.pendingAll(ctx)
	return provider, agent, locked
}

func (f *Flusher) pendingAll(
	ctx context.Context,
) (provider, agent, mcp, mcpTool int, locked bool) {
	if !f.lockContext(ctx) {
		return 0, 0, 0, 0, false
	}
	defer f.mu.Unlock()
	return len(f.pending), len(f.agentQueue), len(f.mcpQueue), len(f.mcpToolQueue), true
}

// flushForShutdown gives transient Store failures a best-effort retry window.
// Context-aware calls and the Store's short SQLite busy timeout bound normal
// lock contention; an underlying filesystem stall remains outside Go's hard
// cancellation guarantees. Remaining batch counts are logged before close.
func (f *Flusher) FlushForShutdown(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	f.FlushContextCycle(ctx, time.Now())
	for {
		providerPending, agentPending, mcpPending, mcpToolPending, locked := f.pendingAll(ctx)
		if !locked {
			logx.Warnf("[stats] shutdown retry window exhausted while waiting for the flusher lock")
			return
		}
		if providerPending == 0 && agentPending == 0 && mcpPending == 0 && mcpToolPending == 0 {
			return
		}
		if ctx.Err() != nil {
			logx.Warnf(
				"[stats] shutdown retry window exhausted with %d provider, %d agent, %d MCP, and %d MCP tool batches pending",
				providerPending,
				agentPending,
				mcpPending,
				mcpToolPending,
			)
			return
		}
		timer := time.NewTimer(StatsShutdownRetryInterval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			continue
		}
		f.FlushContextCycle(ctx, time.Now())
	}
}

func (f *Flusher) prune(ctx context.Context, now time.Time) {
	if err := f.stats.PruneContext(ctx, now); err != nil {
		f.pruneFailures++
		if f.pruneFailures == 1 || f.pruneFailures%60 == 0 {
			logx.Warnf("[stats] prune failed: %v (attempt %d)", err, f.pruneFailures)
		}
		return
	}
	f.pruneFailures = 0
}

// reset atomically clears durable history, the counter runtime owners, and
// their diff baselines relative to a concurrent flush. Durable reset runs
// first: on failure the live counters remain intact rather than being
// resurrected from an uncleared database at the next process start.
func (f *Flusher) Reset() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.stats.Reset(); err != nil {
		return err
	}
	if f.metrics != nil {
		f.metrics.Reset()
	}
	if f.tokens != nil {
		f.tokens.Reset()
	}
	if f.agents != nil {
		f.agents.Reset()
	}
	if f.mcpStats != nil {
		f.mcpStats.Reset()
	}
	f.prev = f.collect()
	f.agentPrev = f.collectAgents()
	f.mcpPrev = f.collectMCP()
	f.mcpToolPrev = f.collectMCPTools()
	f.pending = nil
	f.agentQueue = nil
	f.mcpQueue = nil
	f.mcpToolQueue = nil
	f.lastBucket = 0
	f.flushFailures = 0
	f.agentFlushFailures = 0
	f.mcpFlushFailures = 0
	f.mcpToolFlushFailures = 0
	f.pruneFailures = 0
	f.coalesced = 0
	f.agentCoalesced = 0
	f.mcpCoalesced = 0
	f.mcpToolCoalesced = 0
	return nil
}

// UntilNextMinute returns the delay until just past the next minute boundary
// (with a small overshoot so the boundary minute is complete).
func UntilNextMinute(now time.Time) time.Duration {
	next := now.Truncate(time.Minute).Add(time.Minute)
	duration := next.Sub(now) + 200*time.Millisecond
	if duration < 50*time.Millisecond {
		return 50 * time.Millisecond
	}
	return duration
}

// LegacyTokensPath resolves the pre-SQLite token counter file imported once at
// boot (migration source; never written).
func LegacyTokensPath(homeDir string) string {
	return filepath.Join(homeDir, ".model-proxy", "token_usage.json")
}
