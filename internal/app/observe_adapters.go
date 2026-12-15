// observe_adapters.go — adapters from resolved config into the observe leaves: request-log initialization, security audit log reconciliation, and stats store bootstrap plus the per-minute flush loop.
package app

import (
	"context"
	"fmt"
	"io"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/protocol"
	"strings"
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

// legacyResponseUsage re-derives token usage from a logged response body (a
// JSON response or an SSE stream) with the same scanner the live path counts
// tokens with — for request-log lines written by a release that persisted
// `usage` only inside response_body, so the rebuilt index does not read them
// as zero tokens / $0.
func legacyResponseUsage(body string) (requestlog.RecordUsage, bool) {
	var got counters.TokenUsage
	scanner := counters.NewUsageScanner(io.NopCloser(strings.NewReader(body)), counters.TokenKey{}, nil, func(u counters.TokenUsage) { got = u })
	_, _ = io.Copy(io.Discard, scanner)
	_ = scanner.Close()
	if got == (counters.TokenUsage{}) {
		return requestlog.RecordUsage{}, false
	}
	return requestlog.RecordUsage{Input: got.Input, Output: got.Output, CacheRead: got.CacheRead, CacheCreation: got.CacheCreation}, true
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
	// Open the write-through SQLite index before constructing the logger so
	// every written record is indexed immediately without a separate tailer.
	// Use deferred sync so startup binds the listening port immediately while
	// Logger.Run catches up any unindexed tail asynchronously.
	indexer, err := requestlog.OpenIndexDeferred(config.ResolvedDir(), "")
	if err != nil {
		logx.Warnf("[request_log] index unavailable: %v", err)
	} else {
		indexer.SetLegacyUsage(legacyResponseUsage)
		p.reqLogIndex = indexer
	}
	p.reqLog = requestlog.New(requestlog.Options{
		Directory:       config.ResolvedDir(),
		MaxFileSize:     config.MaxFileSizeBytes(),
		MaxBodyBytes:    config.MaxBodyBytesValue(),
		Retention:       config.RetentionDuration(),
		HotRetention:    config.HotRetentionDuration(),
		MinFreeBytes:    guardMinFree,
		MaxUsedPercent:  guardMaxUsed,
		Index:           p.reqLogIndex,
		AggregateStream: aggregateLoggedStream(config.AggregateStreams),
	})
	// The split MCP stream: same policy values, its own directory, mcp- file
	// prefix, and its own write-through SQLite index.
	if config.MCPSplit {
		mcpIdx, err := requestlog.OpenIndexDeferred(config.ResolvedMCPDir(), requestlog.MCPFilePrefix)
		if err != nil {
			logx.Warnf("[request_log] mcp index unavailable: %v", err)
		} else {
			p.mcpReqLogIndex = mcpIdx
		}
		p.mcpReqLog = requestlog.New(requestlog.Options{
			Directory:      config.ResolvedMCPDir(),
			FilePrefix:     requestlog.MCPFilePrefix,
			MaxFileSize:    config.MaxFileSizeBytes(),
			MaxBodyBytes:   config.MaxBodyBytesValue(),
			Retention:      config.RetentionDuration(),
			HotRetention:   config.HotRetentionDuration(),
			MinFreeBytes:   guardMinFree,
			MaxUsedPercent: guardMaxUsed,
			Index:          p.mcpReqLogIndex,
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
// internal/observe/stats.Bootstrap and restores the cumulative baseline into
// the in-memory counters before serving.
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
	result := observestats.Bootstrap(
		config.ResolvedDBPath(),
		config.RetentionDuration(),
		p.metrics,
		p.tokens,
		p.agents,
		observestats.WithMCPStats(p.mcpStats, mcpKind),
	)
	p.stats = result.Store
	p.flusher = result.Flusher
}
