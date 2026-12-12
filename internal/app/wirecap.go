// wirecap.go — single-flight pass scheduler & bounded transient retry chain
// for model-level protocol capability probing (probeAllModelCaps in modelcaps.go).
package app

import (
	"context"
	"time"

	"model-proxy/internal/probe"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
)

const wireCapProbeConcurrency = 4

// wireCapProbeTimeout caps one probe request. A var so tests can shrink it.
var wireCapProbeTimeout = probe.DefaultModelProbeTimeout

// wireProbePassBudget bounds one whole probe pass wall-clock, far below the
// 8s graceful-shutdown drain. A var so tests can shrink it.
var wireProbePassBudget = 4 * time.Second

// wireProbeRetryDelays bounds asynchronous recovery of transient unknown legs.
var wireProbeRetryDelays = []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second}

func (p *Proxy) wireProbePassContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), wireProbePassBudget)
	if p.quota != nil {
		bindStopToCancel(ctx, cancel, p.quota.StopChannel())
	}
	return ctx, cancel
}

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

// runWireProbePass runs one model-level probe pass as a single-flight with at
// most one coalesced follow-up.
func (p *Proxy) runWireProbePass() {
	if !p.wireProbeMu.TryLock() {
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
	p.probeAllModelCaps(ctx)
}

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

// wireProbeRetryNeeded reports unresolved transient work from eligible
// providers' active (non-disabled) models, matching probeAllModelCaps's
// eligibility and disabled-model filtering.
func (p *Proxy) wireProbeRetryNeeded() bool {
	p.mu.RLock()
	cfg := p.cfg
	provs := p.providers
	poolIndex := p.poolIndex
	derived := p.derivedRoutes
	p.mu.RUnlock()
	if cfg == nil {
		return false
	}
	disabledByProvider := p.runtimeState.DisabledModels()
	for name, provCfg := range cfg.Providers {
		if (provCfg.OpenAIBaseURL == "" && provCfg.AnthropicBaseURL == "") ||
			provider.ProtocolHint(provCfg.Provider, "") != "" {
			continue
		}
		if implOrFirstPooled(provs, poolIndex, name) == nil {
			continue
		}
		disabled := disabledSet(disabledByProvider[name])
		for _, vid := range poolIndex[name] {
			for m := range disabledSet(disabledByProvider[vid]) {
				if disabled == nil {
					disabled = map[string]bool{}
				}
				disabled[m] = true
			}
		}
		models := modelCapsModels(cfg, derived, name)
		probeModels := make([]string, 0, len(models))
		for _, m := range models {
			if !disabled[m] {
				probeModels = append(probeModels, m)
			}
		}
		if len(probeModels) == 0 {
			continue
		}
		fp := providerbuild.ProtocolConfigFingerprint(provCfg)
		if storedFP, ok := p.modelCaps.ProviderFingerprint(name); !ok || storedFP != fp {
			return true
		}
		for _, model := range probeModels {
			if mp, ok := p.modelCaps.Get(name, model); !ok || mp.ProbePending() {
				return true
			}
		}
	}
	return false
}
