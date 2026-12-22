// proxy_lifecycle.go — process-owned runtime services lifecycle (start, shutdown/drain order).
package app

import (
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
	observestats "model-proxy/internal/observe/stats"
)

// startRuntimeServices initializes and starts process-owned optional services.
// Direct NewProxy callers stay lightweight until this method is called.
func (p *Proxy) StartRuntimeServices(cfg *configdomain.Config) {
	p.initAlerts(cfg)
	p.initStats(cfg.Stats)
	p.lifecycle.Run(func(stop <-chan struct{}) {
		p.statsFlushLoop(stop)
	})

	p.initRequestLog(cfg.RequestLog)
	if p.reqLog != nil {
		p.reqLogStarted = p.lifecycle.Run(func(<-chan struct{}) {
			p.reqLog.Run()
		})
	}
	if p.mcpReqLog != nil {
		p.mcpReqLogStarted = p.lifecycle.Run(func(<-chan struct{}) {
			p.mcpReqLog.Run()
		})
	}

	// The catalog serves from its disk cache at once and refreshes in the
	// background; only a process with no cache loads it before this returns
	// (see startCatalog). Pricing has the same shape: the disk cache seeds the
	// snapshot now, and a missing or stale one starts refreshing in the
	// background — the request path never fetches it (see pricingSnapshot).
	// A loop then keeps the catalog fresh: a refresh that failed is retried
	// after a backoff, and a catalog the daemon ages out is refreshed with no
	// reload (catalogRefreshLoop).
	p.startCatalog()
	p.lifecycle.Run(p.catalogRefreshLoop)
	p.initPricing()

	// Providers that mint their credential (aqp's key) replace it off the
	// request path: the first pass runs now, so a provider that just came up
	// holds its key before the first request, and one pass a minute finds the
	// keys that reached their TTL (providers.<name>.aqp_key_ttl).
	p.lifecycle.Run(p.providerKeyRefreshLoop)
}

// closeRuntimeServices establishes one shutdown order:
// reject new Proxy-owned tasks → reap stdio MCP children → drain the security
// audit log → drain request log → wait for periodic loops/refreshes → final
// stats/state flushes.
func (p *Proxy) closeRuntimeServices() {
	p.lifecycle.BeginStop()
	// Reap stdio MCP children first: they write no logs, and killing them
	// early unblocks any in-flight stdio Call so request goroutines can exit
	// before the log drain.
	if p.mcpStdio != nil {
		p.mcpStdio.killAll()
	}
	if p.reqLogStarted {
		p.reqLog.Shutdown()
	}
	if p.mcpReqLogStarted {
		p.mcpReqLog.Shutdown()
	}
	p.lifecycle.Wait()
	if p.reqLogIndex != nil {
		if err := p.reqLogIndex.Close(); err != nil {
			logx.Warnf("[request_log] index close failed: %v", err)
		}
	}
	if p.mcpReqLogIndex != nil {
		if err := p.mcpReqLogIndex.Close(); err != nil {
			logx.Warnf("[request_log] mcp index close failed: %v", err)
		}
	}

	if p.flusher != nil {
		p.flusher.FlushForShutdown(observestats.StatsShutdownFlushTimeout)
	}
	if p.stats != nil {
		if err := p.stats.Close(); err != nil {
			logx.Warnf("[stats] close failed: %v", err)
		}
	}
	if p.responsesState != nil {
		p.responsesState.Close()
	}
	if p.quota != nil {
		p.quota.Stop()
		if p.quota.Path != "" {
			if err := p.quota.Persist(); err != nil {
				logx.Warnf("[quota] final persist on close failed: %v", err)
			}
		}
	}
}
