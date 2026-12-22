// target_pipeline.go — app-side forward adapters: the generation-frozen
// health/circuit/concurrency state and the observability effects, plus the pool
// resolver aliases.
package app

import (
	"io"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
	"model-proxy/internal/forward"
	"model-proxy/internal/observe/counters"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	observestats "model-proxy/internal/observe/stats"
	"model-proxy/internal/providerbuild"
	"model-proxy/internal/routing"
	runtimestate "model-proxy/internal/runtime"
	"strconv"
	"time"
)

// proxyState adapts the root Proxy to forward.State, freezing one request
// snapshot's scheduling config, runtime generation, and pool-virtual→parent
// projection. A 404 correction uses the same provider identity and verdict
// level as the request that observed it.
type proxyState struct {
	proxy      *Proxy
	snapshot   RuntimeSnapshot
	scheduling configdomain.Scheduling
	generation uint64
}

var _ forward.State = proxyState{}

func (g proxyState) ModelLocked(target configdomain.RouteTarget, now time.Time) bool {
	return g.proxy.runtimeState.ModelLocked(target.Provider, target.Model, now)
}
func (g proxyState) TakeHalfOpenSlot(provider string) bool {
	return g.proxy.runtimeState.TakeHalfOpenSlot(provider, g.generation)
}
func (g proxyState) ReleaseHalfOpenSlot(provider string) {
	g.proxy.runtimeState.ReleaseHalfOpenSlot(provider, g.generation)
}
func (g proxyState) RecordSuccess(target configdomain.RouteTarget) {
	g.proxy.runtimeState.RecordSuccess(target.Provider, target.Model, g.generation)
	g.proxy.alertProviderSucceeded(target.Provider)
}
func (g proxyState) RecordFailure(provider string) {
	g.proxy.recordFailure(provider, g.scheduling, g.generation)
}
func (g proxyState) RecordGatewayRefusal(provider string) {
	if g.proxy.runtimeState.RecordGatewayRefusal(provider, g.scheduling.Cooldown(), g.scheduling.Persist(), g.generation) {
		g.proxy.alertGatewayRefusalOpen(provider, g.scheduling.Cooldown())
	}
}
func (g proxyState) RecordModelFailure(target configdomain.RouteTarget) {
	g.proxy.recordModelFailure(target.Provider, target.Model, g.scheduling, g.generation)
}
func (g proxyState) RecordRateLimit(provider string, decision forward.RateLimitDecision) {
	g.proxy.recordRateLimit(provider, decision.Until, runtimestate.ParseRateLimitKind(string(decision.Kind)), g.generation)
}
func (g proxyState) TakeInflight(provider string) (forward.InflightSlot, bool) {
	slot, free := g.proxy.runtimeState.TakeInflightSlot(provider)
	return forward.InflightSlot{Provider: slot.Provider, Level: slot.Level}, free
}
func (g proxyState) ReleaseInflight(slot forward.InflightSlot, outcome forward.InflightOutcome) (int, bool) {
	return g.proxy.runtimeState.ReleaseInflightSlot(runtimestate.InflightSlot{Provider: slot.Provider, Level: slot.Level}, inflightOutcome(outcome))
}

// inflightOutcome maps the executor port's outcome onto the ledger's.
func inflightOutcome(outcome forward.InflightOutcome) runtimestate.InflightOutcome {
	switch outcome {
	case forward.InflightSucceeded:
		return runtimestate.InflightSucceeded
	case forward.InflightFailed:
		return runtimestate.InflightFailed
	default:
		return runtimestate.InflightNoVerdict
	}
}
func (g proxyState) RecordConcurrencyLimit(provider string, decision forward.RateLimitDecision) (int, bool) {
	return g.proxy.runtimeState.NoteConcurrencyLimit(provider, decision.ConcurrencyLimit, decision.ConcurrencyInflight, g.generation)
}
func (g proxyState) NoteConcurrencyRefusal(provider string, inflight int, retryWait time.Duration) time.Duration {
	return g.proxy.runtimeState.NoteConcurrencyRefusal(provider, inflight, retryWait, g.generation)
}
func (g proxyState) RecordCredentialDenied(provider string, kind forward.CredentialDenialKind, evidence []byte) {
	g.proxy.runtimeState.RecordCredentialDenial(provider, string(kind), string(evidence), g.generation)
	g.proxy.alertCredential(provider, string(kind), "forward", string(evidence))
}
func (g proxyState) NoteWireResponsesMiss(target configdomain.RouteTarget) {
	providerName, model := target.Provider, target.Model
	// Resolve the pool parent from the REQUEST SNAPSHOT projection (nil-safe),
	// not from live p.parentOf: a pre-reload in-flight request must record the
	// verdict under its own generation's parent name.
	parent := providerName
	if par, ok := g.snapshot.ParentOf[providerName]; ok {
		parent = par
	}
	// The protocol fingerprint comes from the same request snapshot: a 404
	// observed against generation N's base_url must not flip the verdict of a
	// generation N+1 entry (model-level "no" has no TTL — a stale flip would
	// pin the new generation to chat until its fingerprint changes again).
	// Only attribute corrections with a known provider in this snapshot.
	if g.snapshot.Cfg == nil {
		return
	}
	provCfg, ok := g.snapshot.Cfg.Providers[parent]
	if !ok {
		return
	}
	if _, hasModel := g.snapshot.ModelCaps.Get(parent, model); model != "" && hasModel {
		g.proxy.modelCaps.MarkResponsesUnsupported(parent, model, providerbuild.ProtocolConfigFingerprint(provCfg), time.Now())
		g.proxy.persistModelCaps()
	}
}

// targetExecutionEffects maps semantic target-execution observations to the
// application-owned metrics, logging, token, agent, request-log and live-event
// stores. The internal package sees only the forward.Effects port.
type targetExecutionEffects struct {
	proxy *Proxy
}

var _ forward.Effects = targetExecutionEffects{}

func (effects targetExecutionEffects) Failover(target configdomain.RouteTarget) {
	if effects.proxy.metrics != nil {
		effects.proxy.metrics.Inc(target.Provider, target.Model, counters.EvFailovers)
	}
}

func (effects targetExecutionEffects) Failure(target configdomain.RouteTarget) {
	if effects.proxy.metrics != nil {
		effects.proxy.metrics.Inc(target.Provider, target.Model, counters.EvFailures)
		effects.proxy.metrics.Inc("attempts", "hard", counters.EvAttemptHard)
	}
}

func (effects targetExecutionEffects) RateLimited(target configdomain.RouteTarget) {
	if effects.proxy.metrics != nil {
		effects.proxy.metrics.Inc(target.Provider, target.Model, counters.EvRateLimited429)
		effects.proxy.metrics.Inc("attempts", "rate_limited", counters.EvAttemptRateLimited)
	}
}

func (effects targetExecutionEffects) LogAttempt(attempt forward.AttemptDTO) {
	logx.Infof(
		"[proto=%s provider=%s] %s %s model=%s→%s status=%s %dms bytes=%d",
		attempt.Protocol,
		attempt.Target.Provider,
		attempt.Request.Method,
		attempt.Request.URL.Path,
		attempt.Scope.CalledModel,
		attempt.Target.Model,
		display.StatusColor(attempt.Response.StatusCode, strconv.Itoa(attempt.Response.StatusCode)),
		time.Since(attempt.Started).Milliseconds(),
		len(attempt.Body),
	)
}

func (effects targetExecutionEffects) CaptureResponse(
	body io.ReadCloser,
	attempt forward.AttemptDTO,
) io.ReadCloser {
	logger := effects.proxy.reqLog
	if logger != nil {
		logCtx := attempt.Scope.Log
		if logCtx.Agent == "" {
			logCtx.Agent = attempt.Scope.Agent
		}
		input := requestlog.BuildInput(
			logCtx,
			attempt.Request,
			string(attempt.Protocol),
			attempt.Scope.CalledModel,
			attempt.Target,
			attempt.Response,
			attempt.Started,
			attempt.Body,
		)
		// TTFT for the log = the pipeline's first read of the committed
		// body (stamped before the capture callback fires inside Close, so
		// the record built there already carries it). Same goroutine reads
		// then completes — no synchronization needed. That first read counts
		// only when an upstream byte stands behind it: the terminal the
		// executor synthesizes for an upstream that ended before its first
		// data line is the proxy's own error, not a first token, so the row
		// keeps ttft_ms = 0 like the empty answer it records.
		firstReadMs := int64(0)
		body = &ttftReadCloser{ReadCloser: body, started: attempt.Started, onFirst: func(t int64) {
			if attempt.UpstreamBodyStarted != nil && !attempt.UpstreamBodyStarted() {
				return
			}
			firstReadMs = t
		}}
		body = forward.NewBodyCaptureReader(body, logger.MaxBodyBytes(), func(captured []byte, total int64, truncated bool) {
			in := input
			in.TTFTMilliseconds = firstReadMs
			if attempt.ObservedUsage != nil {
				if u := attempt.ObservedUsage(); u != (forward.Usage{}) {
					in.Usage = &requestlog.Usage{
						Input:         u.Input,
						Output:        u.Output,
						CacheRead:     u.CacheRead,
						CacheCreation: u.CacheCreation,
					}
				}
			}
			requestlog.Complete(logger, in, captured, total, truncated)
		})
	}

	// Live response preview: bounded, throttled tap on the committed response
	// body when someone is watching the Live monitor. The tap is zero-cost when
	// no subscribers exist (HasSubscribers is an atomic snapshot read).
	if effects.proxy.events != nil && effects.proxy.events.HasSubscribers() {
		body = counters.NewProgressReader(body, func(text string, receivedBytes int64) {
			effects.proxy.events.Publish(counters.Event{
				Type:          "progress",
				Ts:            time.Now().UnixMilli(),
				RequestID:     attempt.Scope.Log.RequestID,
				SessionID:     attempt.Scope.Log.SessionID,
				Agent:         attempt.Scope.Agent,
				Protocol:      string(attempt.Protocol),
				Exposed:       attempt.Scope.Log.Exposed,
				Provider:      attempt.Target.Provider,
				UpstreamModel: attempt.Target.Model,
				ReceivedBytes: receivedBytes,
				Text:          text,
			})
		})
	}

	return body
}

// ttftReadCloser stamps the elapsed-since-start time of the first Read on
// its delegate — the request-log TTFT source (see CaptureResponse).
type ttftReadCloser struct {
	io.ReadCloser
	started time.Time
	onFirst func(ms int64)
	seen    bool
}

func (t *ttftReadCloser) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if !t.seen && n > 0 {
		t.seen = true
		t.onFirst(time.Since(t.started).Milliseconds())
	}
	return n, err
}

func (effects targetExecutionEffects) CaptureUsage(
	body io.ReadCloser,
	attempt forward.AttemptDTO,
	observe func(forward.Usage),
) io.ReadCloser {
	if effects.proxy.tokens == nil && effects.proxy.reqLog == nil {
		return body
	}
	target := attempt.Target
	agent := attempt.Scope.Agent
	return counters.NewUsageScanner(
		body,
		counters.TokenKey{Provider: target.Provider, Model: target.Model},
		effects.proxy.tokens,
		func(usage counters.TokenUsage) {
			if effects.proxy.agents != nil && agent != "" && (usage.Input > 0 || usage.Output > 0) {
				effects.proxy.agents.AddTokens(agent, target.Provider, target.Model, usage)
			}
			observe(forward.Usage{Input: usage.Input, Output: usage.Output, CacheRead: usage.CacheRead, CacheCreation: usage.CacheCreation})
		},
	)
}

func (effects targetExecutionEffects) Committed(attempt forward.AttemptDTO) {
	target := attempt.Target
	// Success-counted commit (2xx only): the request/latency counters mirror
	// the provider consoles' request semantics (successful billed calls), and
	// a committed TERMINAL 4xx — the upstream answered and the proxy relayed
	// the error body — is a served response but not a successful request.
	// Counting it here inflated the request totals 4x during a client-side
	// bad-body storm (10,753 zero-token 400s on one day vs 3,484 real calls)
	// and dragged the average latency toward the fast-fail floor; the 4xx
	// evidence stays queryable in the request log. attempts.ok keeps its
	// documented "committed 2xx" meaning, and failures/attempts.hard already
	// carry the failure side.
	success := attempt.Response.StatusCode < 300
	// Generation window (duration minus the pre-first-token wait; the FULL
	// call when the body arrived in bulk — see stats.GenerationWindowMs) — the
	// single per-call classification that survives bucket aggregation; the
	// metrics and agent sinks below both accumulate it, and analytics divides
	// output tokens by the summed windows for tok/s.
	genMs := observestats.GenerationWindowMs(
		uint64(attempt.TotalMilliseconds),
		uint64(attempt.TTFTMilliseconds),
		attempt.BodyReads,
		attempt.Usage.Output,
	)
	// firstTokenObserved: the answer streamed end to end, so its upstream
	// headers and first client byte ARE the wait for the first token. A
	// buffered answer (non-stream upstream, JSON expanded to SSE, a stream
	// folded into JSON) writes its first byte only once the whole answer
	// exists — that time is the generation, and it is evidence of nothing
	// about how fast the account answers (2026-11-27: 118 non-stream calls
	// of 55–100s each sampled the quality EWMA's 10s reference cap and
	// raised every account's LAT/TTFT mean by 34–55%). It gates every
	// first-byte consumer below; requests and durations still count it.
	firstTokenObserved := success && attempt.Streamed
	if effects.proxy.metrics != nil && success {
		effects.proxy.metrics.Inc("attempts", "ok", counters.EvAttemptOK)
		if firstTokenObserved {
			// LAT (upstream response-HEADER arrival) and TTFT (first byte to
			// the client), counted as one first-byte sample: the averages
			// divide by the samples, never by requests.
			effects.proxy.metrics.AddLatency(
				target.Provider,
				target.Model,
				uint64(attempt.UpstreamMilliseconds),
				uint64(attempt.TTFTMilliseconds),
			)
		}
		// Full call wall-clock (send → end of streamed body) — recorded for
		// every committed answer; generation window is recorded only when
		// output tokens were observed (genMs > 0).
		effects.proxy.metrics.AddDuration(
			target.Provider,
			target.Model,
			uint64(attempt.TotalMilliseconds),
		)
		if genMs > 0 {
			effects.proxy.metrics.AddGeneration(target.Provider, target.Model, genMs)
		}
	}
	if effects.proxy.agents != nil && success && attempt.Scope.Agent != "" {
		if firstTokenObserved {
			effects.proxy.agents.AddLatency(
				attempt.Scope.Agent,
				target.Provider,
				target.Model,
				uint64(attempt.UpstreamMilliseconds),
				uint64(attempt.TTFTMilliseconds),
			)
		}
		effects.proxy.agents.AddDuration(
			attempt.Scope.Agent,
			target.Provider,
			target.Model,
			uint64(attempt.TotalMilliseconds),
		)
		if genMs > 0 {
			effects.proxy.agents.AddGeneration(attempt.Scope.Agent, target.Provider, target.Model, genMs)
		}
	}
	// The request counts are published last, after every sample of this commit
	// is written in both sinks. The counters are individually atomic, not
	// jointly, and a Content-Length answer reaches its client before this
	// effect runs: with the count first, a reader scheduled between it and
	// AddDuration saw a request with no duration. A reader that finds the
	// request (awaitCommitMetrics, a stats flush snapshot) now finds its
	// samples too; the target's Requests is the final write, so that one flag
	// covers both sinks (pitfalls #34; archtest
	// TestCommittedPublishesRequestCountLast pins the order).
	if effects.proxy.agents != nil && success && attempt.Scope.Agent != "" {
		effects.proxy.agents.IncRequests(attempt.Scope.Agent, target.Provider, target.Model)
	}
	if effects.proxy.metrics != nil && success {
		effects.proxy.metrics.Inc(target.Provider, target.Model, counters.EvRequests)
	}
	if effects.proxy.events != nil {
		effects.proxy.events.Publish(counters.Event{
			Type:          "end",
			Ts:            time.Now().UnixMilli(),
			RequestID:     attempt.Scope.Log.RequestID,
			SessionID:     attempt.Scope.Log.SessionID,
			Agent:         attempt.Scope.Agent,
			Protocol:      string(attempt.Protocol),
			Exposed:       attempt.Scope.Log.Exposed,
			Provider:      target.Provider,
			UpstreamModel: target.Model,
			Status:        attempt.Response.StatusCode,
			LatencyMs:     attempt.TotalMilliseconds,
			Input:         attempt.Usage.Input,
			Output:        attempt.Usage.Output,
			CacheRead:     attempt.Usage.CacheRead,
			CacheCreation: attempt.Usage.CacheCreation,
		})
	}
	if success {
		effects.proxy.alertRouteRecovered(attempt.Scope.Log.Exposed)
	}
}

// resolver is the root alias for routing.Resolver; identity expansion lives in
// internal/routing.
type resolver = routing.Resolver

func newResolver(poolIndex map[string][]string) *resolver {
	return routing.NewResolver(poolIndex)
}

// filterDisabledTargets drops operator-disabled targets from a route's
// candidate list (forward's route-lookup leg of the Web Status→Models
// toggle). parentOf resolves pooled virtual ids to their config parent so a
// parent-keyed disable covers every account. Zero-allocation fast path when
// nothing is disabled.
func (p *Proxy) filterDisabledTargets(targets []configdomain.RouteTarget, parentOf map[string]string) []configdomain.RouteTarget {
	disabled := false
	for _, t := range targets {
		if p.runtimeState.TargetDisabled(runtimestate.Target{Provider: t.Provider, Parent: parentOf[t.Provider], Model: t.Model}) {
			disabled = true
			break
		}
	}
	if !disabled {
		return targets
	}
	kept := make([]configdomain.RouteTarget, 0, len(targets))
	for _, t := range targets {
		if p.runtimeState.TargetDisabled(runtimestate.Target{Provider: t.Provider, Parent: parentOf[t.Provider], Model: t.Model}) {
			continue
		}
		kept = append(kept, t)
	}
	return kept
}
