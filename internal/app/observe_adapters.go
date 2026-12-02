// observe_adapters.go — adapters from resolved config into the observe leaves: request-log initialization, security audit log reconciliation, and stats store bootstrap plus the per-minute flush loop.
package app

import (
	"context"
	"fmt"
	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/observe/seclog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/protocol"
	"path/filepath"
	"time"
)

// aggregateLoggedStream is the request logger's stream aggregator when
// request_log.aggregate_streams is on (nil keeps raw streams): the protocol
// package's quiet SSE fold — same folding rules as the live stream→JSON
// aggregator without emitting [convert] WARN or consuming the live converter's
// dedup slots when a truncated stream fails to fold. The logger owns when it
// applies (see requestlog.Logger.aggregateStream).
func aggregateLoggedStream(enabled bool) func(string, []byte) ([]byte, error) {
	if !enabled {
		return nil
	}
	return func(clientProtocol string, body []byte) ([]byte, error) {
		return protocol.AggregateSSEQuiet(body, protocol.Protocol(clientProtocol))
	}
}

// initRequestLog adapts resolved configuration values into the process-owned
// logger. The goroutine itself remains owned by proxyLifecycle.
func (p *Proxy) initRequestLog(config configdomain.RequestLogConfig) {
	if !config.Enabled {
		return
	}
	// The disk guard's armed conditions, resolved once and shared by both
	// streams' options and the announcement line (one source of truth).
	var guardMinFree int64
	var guardMaxUsed int
	if config.DiskGuard.GuardArmed() {
		guardMinFree = config.DiskGuard.MinFreeBytes
		guardMaxUsed = config.DiskGuard.MaxUsedPercent
	}
	// The tailing index is a derived view of the same directory: an open
	// failure degrades the web read path to directory scans (warned once
	// here) instead of failing startup. Started/stopped with the logger in
	// StartRuntimeServices/closeRuntimeServices; restart-only like reqLog.
	// Built first so the logger's change hook can wake it: the logger is the
	// directory's only writer, so the index tails on notification and its
	// idle passes stay rare.
	var notifyIndex func()
	indexer, err := requestlog.NewIndexer(config.ResolvedDir())
	if err != nil {
		logx.Warnf("[request_log] index unavailable: %v — /api/requests falls back to directory scans", err)
	} else {
		p.reqLogIndex = indexer
		notifyIndex = indexer.Notify
	}
	p.reqLog = requestlog.New(requestlog.Options{
		Directory:       config.ResolvedDir(),
		MaxFileSize:     config.MaxFileSizeBytes(),
		MaxBodyBytes:    config.MaxBodyBytesValue(),
		Retention:       config.RetentionDuration(),
		HotRetention:    config.HotRetentionDuration(),
		MinFreeBytes:    guardMinFree,
		MaxUsedPercent:  guardMaxUsed,
		OnChange:        notifyIndex,
		AggregateStream: aggregateLoggedStream(config.AggregateStreams),
	})
	// The split MCP stream: same policy values (size/body cap/retention), its
	// own directory and mcp- file prefix. Restart-only like reqLog; no tailing
	// index follows it (web kind=mcp reads fall back to directory scans).
	if config.MCPSplit {
		p.mcpReqLog = requestlog.New(requestlog.Options{
			Directory:      config.ResolvedMCPDir(),
			FilePrefix:     requestlog.MCPFilePrefix,
			MaxFileSize:    config.MaxFileSizeBytes(),
			MaxBodyBytes:   config.MaxBodyBytesValue(),
			Retention:      config.RetentionDuration(),
			HotRetention:   config.HotRetentionDuration(),
			MinFreeBytes:   guardMinFree,
			MaxUsedPercent: guardMaxUsed,
		})
	}
	guardNote := ""
	if guardMinFree > 0 || guardMaxUsed > 0 {
		guardNote = fmt.Sprintf(", disk guard min_free=%d max_used=%d%%", guardMinFree, guardMaxUsed)
	}
	hotNote := ""
	if hot := config.HotRetentionDuration(); hot > 0 {
		hotNote = fmt.Sprintf(", hot window %s (older rotated files zstd-archived, offline-only)", hot)
	}
	logx.Infof(
		"[request_log] enabled -> %s (max_file_size %d bytes, max_body %d bytes, retention %s%s%s)",
		config.ResolvedDir(),
		config.MaxFileSizeBytes(),
		config.MaxBodyBytesValue(),
		config.RetentionDuration(),
		guardNote,
		hotNote,
	)
	if p.mcpReqLog != nil {
		logx.Infof("[request_log] mcp_split on -> mcp records to %s", config.ResolvedMCPDir())
	}
}

// reconcileSecLog makes the security audit logger reload-owned: it brings
// p.secLog in line with the given config generation — audit on → a logger for
// the generation's audit_path, audit off → nil, audit_path changed → a new
// logger for the new directory. Startup (StartRuntimeServices) and every
// successful Reload both funnel through here.
//
// Ordering: building the logger and admitting its Run goroutine happen
// OUTSIDE p.mu (mkdir/file I/O runs inside Run; the lock only swaps pointers).
// The old logger is Shutdown (drained) after the swap, outside the lock. An
// in-flight request holding the previous snapshot may still Enqueue into the
// old logger after its Shutdown — Enqueue is a non-blocking offer on a channel
// nobody drains anymore, so those last few records are silently dropped
// (accepted semantics: the audit log is best-effort, never request-blocking).
//
// Concurrency: the write-lock re-check (p.secLog still == the logger we
// decided against, lifecycle not stopping) keeps two racing reloads from
// double-swapping, and keeps a reload that admitted a goroutine just before
// Close's BeginStop from installing a logger Close would never drain (the
// aborted logger is shut down here instead).
func (p *Proxy) reconcileSecLog(cfg *configdomain.Config) {
	desiredDir := ""
	if cfg.Guard.AuditEnabled() {
		desiredDir = filepath.Dir(cfg.Guard.AuditPathValue(accounts.HomeDir()))
	}

	p.mu.RLock()
	current := p.secLog
	p.mu.RUnlock()
	if current == nil && desiredDir == "" {
		return
	}
	if current != nil && desiredDir != "" && current.Directory() == desiredDir {
		return
	}

	var next *seclog.Logger
	if desiredDir != "" {
		var err error
		next, err = seclog.New(desiredDir, seclog.Options{})
		if err != nil {
			// seclog.New only fails on an empty directory (unreachable via
			// AuditPathValue, defensive). Keep the previous logger state.
			logx.Warnf("[seclog] init failed: %v — security audit logger unchanged", err)
			return
		}
		if !p.lifecycle.Run(func(<-chan struct{}) { next.Run() }) {
			// The lifecycle is stopping: nothing may outlive Close.
			logx.Warnf("[seclog] lifecycle stopping — security audit logger not swapped")
			return
		}
	}

	p.mu.Lock()
	stopping := false
	select {
	case <-p.lifecycle.StopChannel():
		stopping = true
	default:
	}
	if stopping || p.secLog != current {
		p.mu.Unlock()
		if next != nil {
			// Aborted after admission: drain and stop the logger we started so
			// its goroutine cannot outlive the lifecycle wait.
			next.Shutdown()
		}
		return
	}
	p.secLog = next
	p.secLogRunning = next != nil
	p.mu.Unlock()

	if current != nil {
		current.Shutdown()
	}
}

// The guard-hit audit enqueue (auditGuardHit) lives in internal/forward
// (AuditGuardHit) next to the live guard pass that calls it.

func (p *Proxy) statsFlushLoop(stop <-chan struct{}) {
	if p.flusher == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bindStopToCancel(ctx, cancel, stop)
	for {
		timer := time.NewTimer(observestats.UntilNextMinute(time.Now()))
		select {
		case <-timer.C:
			p.flusher.FlushContextCycle(ctx, time.Now())
			if ctx.Err() != nil {
				return
			}
		case <-stop:
			timer.Stop()
			return
		}
	}
}

// initStats binds startup-only config to the long-lived Store via
// internal/observe/stats.Bootstrap. Provider-key renames (legacy bare-name
// history → pooled virtual keys) are derived from the current generation and
// applied inside Bootstrap BEFORE the cumulative baseline restore, so the
// seeded in-memory counters and the persisted buckets agree on the new keys.
// The same pre-baseline slot rewrites the pre-cutoff token columns from the
// request-log index (usage ledger rebuild) — pass its path only when the
// request log is enabled.
func (p *Proxy) initStats(config configdomain.StatsConfig) {
	mcpKind := func(name string) (observestats.MCPKind, bool) {
		cfg := p.cfgSnapshot()
		if cfg == nil {
			return "", false
		}
		if _, ok := cfg.MCP[name]; ok {
			return observestats.MCPKindServer, true
		}
		if _, ok := cfg.MCPRoutes[name]; ok {
			return observestats.MCPKindRoute, true
		}
		return "", false
	}
	p.mu.RLock()
	poolAccounts := p.poolAccounts
	fullCfg := p.cfg
	p.mu.RUnlock()
	ledgerIndex := ""
	if fullCfg != nil && fullCfg.RequestLog.Enabled {
		// The index lives where the logger and the tailing indexer write it
		// (initRequestLog): RequestLog.ResolvedDir — the configured dir with
		// its ~ / env: prefix expanded, or the default directory under the
		// home directory. Joining onto the raw configured dir instead made
		// "index.db" a path relative to the process working directory
		// whenever `dir` was not written.
		ledgerIndex = filepath.Join(fullCfg.RequestLog.ResolvedDir(), "index.db")
	}
	result := observestats.Bootstrap(
		config.ResolvedDBPath(),
		config.RetentionDuration(),
		accounts.HomeDir(),
		p.metrics,
		p.tokens,
		p.agents,
		providerKeyRenames(poolAccounts),
		ledgerIndex,
		observestats.WithMCPStats(p.mcpStats, mcpKind),
	)
	p.stats = result.Store
	p.flusher = result.Flusher
}
