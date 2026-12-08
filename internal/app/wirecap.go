// wirecap.go — wire capability probing: the proxy actively probes each
// provider's openai_base_url for /chat/completions and /responses support and
// uses the verdict as the DEFAULT backend protocol when a route target
// declares no explicit `protocol:` and no ProtocolHint applies (explicit
// protocol: remains the top-priority escape hatch). Anthropic support is NOT
// probed: a provider declares it by configuring anthropic_base_url.
// See docs/architecture/routing-and-failure.md.
//
// Probes are agent-grade: every provider-level leg carries a function-tool
// declaration and goes through the same pipeline as model-level probes
// (probe.ProbeProviderOpenAILegs), so a "yes" means callable WITH tools — a
// gateway that answers a bare ping but rejects function tools cannot produce
// a false positive here either. Verdict entries carry a probe-semantics
// version (runtimewire.ProbeVersion); entries persisted under older probe
// semantics are discarded on restore and re-probed.
//
// Rationale: openai_base_url contractually serves BOTH /chat/completions and
// /responses (internal/config), but many third-party endpoints implement only
// chat. Without a verdict, an anthropic client defaults to byte-level
// passthrough of an anthropic body to an openai base — usually wrong. A probe
// verdict lets the proxy convert instead (responses first — the
// responses-direction converters preserve reasoning/usage details — then
// chat), with zero user configuration.
//
// Lifecycle: probed once asynchronously at boot (production NewProxy only —
// the injectable constructor used by tests leaves probing off so mock
// upstreams don't see surprise probe hits; tests call probeAllWireCaps
// synchronously) and after each reload for providers whose verdict is missing
// or whose base_url changed. A "yes" verdict is trusted indefinitely (a wrong
// yes is corrected at runtime by the 404 path — tryTarget →
// NoteWireResponsesMiss); a "no" verdict expires after wireCapNegativeTTL so
// one transient 404 (endpoint mid-deploy, gateway route gap) cannot downgrade
// a provider forever — the next boot/reload pass re-probes it.
package app

import (
	"context"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
	"net/http"
	"sync"
	"time"

	"model-proxy/internal/probe"
	"model-proxy/internal/provider"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// Compatibility aliases keep the application adapter readable while the
// verdict, JSON contract, policy, and concurrent Store live in the runtime
// wire-capability package.
type triState = runtimewire.Verdict

const (
	triUnknown = runtimewire.Unknown
	triYes     = runtimewire.Yes
	triNo      = runtimewire.No
)

type wireCaps = runtimewire.Capabilities

const (
	// wireCapProbeConcurrency bounds concurrent probe requests across
	// providers — probes are real upstream calls; don't burst at boot.
	wireCapProbeConcurrency = 4
	// wireCapNegativeTTL bounds how long a "no" verdict is trusted before the
	// next probe pass re-checks it. Endpoint capabilities rarely change, but a
	// negative conclusion can be wrong (transient 404) and has no runtime
	// correction path, unlike a wrong "yes" (404 → NoteWireResponsesMiss).
	wireCapNegativeTTL = 24 * time.Hour
)

// wireLegFresh reports whether a concluded verdict is still trusted: a "yes"
// indefinitely, a "no" only within wireCapNegativeTTL.
func wireLegFresh(v triState, probedAt time.Time) bool {
	return runtimewire.LegFresh(v, probedAt, time.Now(), wireCapNegativeTTL)
}

// wireCapProbeTimeout caps one probe request. A var (not const) so tests can
// shrink it for the timeout branch. 30s: BigModel's thinking models can
// exceed 10s to first byte on a cold/queued request (observed on
// glm-5.3-flash), and a pass is async — the longer cap trades a slower pass
// for fewer timeout-unknown legs that need re-probing.
var wireCapProbeTimeout = probe.DefaultModelProbeTimeout

// wireProbePassBudget bounds one whole probe pass (provider + model level)
// wall-clock, far below the 8s graceful-shutdown drain: the pass runs on the
// quota poller WaitGroup, and quota.Stop waits for it before the final
// persist — a pass that outlived the shutdown window used to push that wait
// past the supervisor's hard-kill, losing the persist. When the budget (or a
// stop) cuts a pass short, the unconcluded legs simply stay unconcluded and
// are re-probed on the next pass. A var so tests can shrink it.
var wireProbePassBudget = 4 * time.Second

// wireProbeRetryDelays bounds the asynchronous recovery of transient unknown
// legs after a probe pass. Quota/auth outcomes are not transient and never
// enter this chain. Tests replace the delays with millisecond values.
var wireProbeRetryDelays = []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second}

// wireProbePassContext returns the context of one probe pass: bounded by
// wireProbePassBudget and canceled EARLY when the quota tracker stops
// (shutdown). Probe HTTP requests bind it, so a SIGINT mid-pass cancels the
// in-flight legs instead of letting poller.Wait() outlive the shutdown
// window (the final quota persist runs only after that wait). The stop
// watcher exits with the context (the caller always cancels), never past
// the pass.
func (p *Proxy) wireProbePassContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), wireProbePassBudget)
	if p.quota != nil {
		bindStopToCancel(ctx, cancel, p.quota.StopChannel())
	}
	return ctx, cancel
}

// classifyProviderWireStatus maps a probe outcome to a verdict with the
// agent-grade 400 rule: provider legs are probed with a function tool
// attached, and a 400
// carrying a model/tool rejection wording ("Function tools ... are not
// supported for <model> in <path>") means the leg is not callable for
// agentic traffic — No, not the generic "shape dispute proves the route"
// yes. See runtimewire.ClassifyProviderStatus.
func classifyProviderWireStatus(status int, err error, body []byte) triState {
	return runtimewire.ClassifyProviderStatus(status, err, body)
}

// probeAllWireCaps probes every eligible provider once (skipping providers
// with a fresh verdict) and persists the results. Eligible: has an
// openai_base_url AND no ProtocolHint (codex is already hint-covered — its
// protocol is known without probing). Runs synchronously; callers dispatch it
// on a tracked goroutine with a stop/budget-bound ctx (boot/reload via
// runWireProbePass) or invoke it directly (tests). A canceled ctx aborts the
// pass: in-flight legs are dropped WITHOUT storing a verdict (an aborted leg
// is no information, not an unknown verdict) and remaining providers are
// skipped — the next pass re-probes them.
func (p *Proxy) probeAllWireCaps(ctx context.Context) {
	p.mu.RLock()
	cfg := p.cfg
	provs := p.providers
	poolIndex := p.poolIndex
	derived := p.derivedRoutes
	parentOf := p.parentOf
	p.mu.RUnlock()

	sem := make(chan struct{}, wireCapProbeConcurrency)
	var wg sync.WaitGroup
	probed := false
	for name, provCfg := range cfg.Providers {
		if ctx.Err() != nil {
			break // pass budget/stop: leave the rest to the next pass
		}
		if provCfg.OpenAIBaseURL == "" {
			continue
		}
		if provider.ProtocolHint(provCfg.Provider, "") != "" {
			continue // protocol already known via hint (codex → responses)
		}
		// Skip providers with a fresh verdict: same base_url and both PROBED
		// legs concluded and still trusted (unknown or expired negative legs
		// are re-probed — no negative conclusion is final).
		if cur, ok := p.wireVerdict(name); ok && cur.BaseURL == provCfg.OpenAIBaseURL &&
			wireLegFresh(cur.Chat, cur.ProbedAt) &&
			wireLegFresh(cur.Responses, cur.ProbedAt) {
			continue
		}
		// Resolve the implementation like providerImplFor, but from the live
		// maps (pooled parent → first virtual's impl).
		impl := implOrFirstPooled(provs, poolIndex, name)
		if impl == nil {
			continue // not logged in / not built — nothing to probe with
		}
		model := probe.PickModel(cfg, derived, name)
		// The legs leave through this provider's own proxy resolution
		// (proxy_url → global chain), like its forwarded traffic — never a
		// client shared across providers on the global chain alone.
		client := &http.Client{Timeout: wireCapProbeTimeout, Transport: p.transportFor(cfg, parentOf, name)}
		probed = true
		wg.Add(1)
		go func(name string, provCfg configdomain.Provider, impl provider.Provider, client *http.Client) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			chatLeg, responsesLeg := probe.ProbeProviderOpenAILegs(ctx, client, provCfg, impl, model)
			if ctx.Err() != nil {
				return // aborted mid-probe: store nothing; the next pass re-probes
			}
			caps := wireCaps{
				BaseURL:      provCfg.OpenAIBaseURL,
				Chat:         classifyProviderWireStatus(chatLeg.Status, chatLeg.Err, chatLeg.Body),
				Responses:    classifyProviderWireStatus(responsesLeg.Status, responsesLeg.Err, responsesLeg.Body),
				ProbedAt:     time.Now(),
				ProbeVersion: runtimewire.ProbeVersion,
			}
			p.setWireCaps(name, caps)
			logx.Debugf("[wirecap] provider %s probed: chat=%s responses=%s", name, caps.Chat, caps.Responses)
		}(name, provCfg, impl, client)
	}
	wg.Wait()
	if probed {
		p.persistWireCaps()
	}
}

func providerBaseURLs(cfg *configdomain.Config) map[string]string {
	bases := make(map[string]string, len(cfg.Providers))
	for name, prov := range cfg.Providers {
		bases[name] = prov.OpenAIBaseURL
	}
	return bases
}

// wireVerdict returns the stored verdict for a provider (parent name).
func (p *Proxy) wireVerdict(name string) (wireCaps, bool) {
	return p.wireCaps.Get(name)
}

// setWireCaps stores a verdict (parent name).
func (p *Proxy) setWireCaps(name string, caps wireCaps) {
	p.wireCaps.Put(name, caps)
}

// wireCapsSnapshot returns a copy of the verdict map for persistence.
func (p *Proxy) wireCapsSnapshot() map[string]wireCaps {
	return p.wireCaps.Snapshot()
}

// persistWireCaps triggers an ASYNC persist (never synchronous from the
// request path: persist takes p.mu.RLock via fullSnapshot, and a handler
// already holds it — a synchronous call could deadlock behind a pending
// reload writer). The goroutine is quota-tracked so Close drains it.
func (p *Proxy) persistWireCaps() {
	if p.quota == nil {
		return
	}
	p.quota.Launch(func() {
		if p.quota.Stopped() {
			return
		}
		if err := p.quota.Persist(); err != nil {
			logx.Warnf("[wirecap] persist failed: %v", err)
		}
	})
}

// startWireCapProbe dispatches a one-shot probe pass on a quota-tracked,
// stop-aware goroutine. No-op unless production probing is enabled
// (p.wireProbe — set by NewProxy; the injectable test constructor leaves it
// off so mock upstreams see no surprise probe traffic).
func (p *Proxy) startWireCapProbe() {
	if p.quota == nil || !p.wireProbe {
		return
	}
	p.quota.Launch(func() {
		if p.quota.Stopped() {
			return
		}
		p.runWireProbeRetryChain()
	})
}

// runWireProbePass runs one provider- + model-level probe pass as a
// SINGLE-FLIGHT with at most ONE coalesced follow-up: rapid reloads (SIGHUP
// storms — login/logout, models refresh, config edits all signal) each
// dispatch one, and overlapping passes multiply the concurrent legs against
// the same rate-limited upstreams (the observed 429 → "? unknown" flapping),
// while an unbounded queue would stack one full pass per signal onto the
// quota poller WaitGroup and stall shutdown behind them. A dispatcher that
// finds a pass running marks one follow-up and waits for it; further
// dispatches while a follow-up is already marked return immediately — the
// follow-up reads the CURRENT generation at its own start, so coalescing
// never probes stale config. The pass itself runs on a stop-aware,
// budget-bound context (wireProbePassContext).
func (p *Proxy) runWireProbePass() {
	if !p.wireProbeMu.TryLock() {
		// A pass is running: become its ONE queued follow-up, or return when
		// that slot is taken (the queued pass covers this generation too).
		if !p.wireProbePending.CompareAndSwap(false, true) {
			return
		}
		p.wireProbeMu.Lock()
		p.wireProbePending.Store(false)
	}
	defer p.wireProbeMu.Unlock()
	if p.quota != nil && p.quota.Stopped() {
		return
	}
	ctx, cancel := p.wireProbePassContext()
	defer cancel()
	p.probeAllWireCaps(ctx)
	p.probeAllModelCaps(ctx)
}

// runWireProbeRetryChain runs one normal pass, then re-checks only while a
// transient unknown remains. Each inner pass keeps its own 4s budget and
// single-flight coalescing; the outer chain is also single-flight so reload
// storms cannot stack timers or goroutines. Shutdown cancels the backoff wait.
func (p *Proxy) runWireProbeRetryChain() {
	if !p.wireProbeRetryMu.TryLock() {
		if !p.wireProbeRetryPending.CompareAndSwap(false, true) {
			return
		}
		p.wireProbeRetryMu.Lock()
		p.wireProbeRetryPending.Store(false)
	}
	defer p.wireProbeRetryMu.Unlock()
	p.runWireProbePass()
	for _, delay := range wireProbeRetryDelays {
		if !p.wireProbeRetryNeeded() {
			return
		}
		timer := time.NewTimer(delay)
		if p.quota != nil {
			select {
			case <-timer.C:
			case <-p.quota.StopChannel():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			}
		} else {
			<-timer.C
		}
		p.runWireProbePass()
	}
}

// wireProbeRetryNeeded reports unresolved transient work from the latest
// stored verdicts. A provider with no verdict at all also counts: its first
// pass may have exhausted the 4s budget before publishing one.
func (p *Proxy) wireProbeRetryNeeded() bool {
	for _, caps := range p.wireCaps.Snapshot() {
		if caps.Chat == triUnknown || caps.Responses == triUnknown {
			return true
		}
	}
	for _, entry := range p.modelCaps.Snapshot() {
		for _, matrix := range entry.Models {
			if matrix.ProbePending() {
				return true
			}
		}
	}
	p.mu.RLock()
	cfg := p.cfg
	provs := p.providers
	poolIndex := p.poolIndex
	p.mu.RUnlock()
	if cfg == nil {
		return false
	}
	for name, provCfg := range cfg.Providers {
		if provCfg.OpenAIBaseURL == "" || provider.ProtocolHint(provCfg.Provider, "") != "" {
			continue
		}
		if implOrFirstPooled(provs, poolIndex, name) == nil {
			continue // not logged in / not built — no probe to retry
		}
		if _, ok := p.wireVerdict(name); !ok {
			return true
		}
	}
	return false
}
