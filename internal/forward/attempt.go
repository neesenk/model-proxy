package forward

import (
	"net/http"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/protocol"
)

// Runtime contains only the reload-scoped facts consumed by one target
// execution. Scheduling and generation are copied from the request's snapshot.
type Runtime struct {
	Scheduling configdomain.Scheduling
	Generation uint64
}

// Exchange is the prepared HTTP exchange for one target. Body has already
// undergone model rewriting, Responses history expansion, and request
// conversion before the attempt is assembled.
type Exchange struct {
	Request *http.Request
	Writer  http.ResponseWriter
	Body    []byte
}

// Scope contains request identity and protocol state that is neither target
// planning nor scheduling policy. Log carries the canonical requestlog.LogCtx
// directly without intermediate vocabulary copies.
type Scope struct {
	CalledModel      string
	Agent            string
	Log              requestlog.LogCtx
	ResponseContext  protocol.ResponseContext
	ResponsesHistory []any
	ResponsesSession string
}

// Policy contains the few scheduling decisions used during one execution.
// ContextRetry is deliberately typed in terms of the config-domain value,
// rather than a root alias, so the executor can preserve the current rule:
// only abandon the upstream 4xx when a larger compatible target really exists.
type Policy struct {
	Force        bool
	LastTarget   bool
	ContextRetry func() []configdomain.RouteTarget
}

// Attempt is the complete target-execution contract. Its five groups have one
// source each and can only be assembled through NewAttempt.
type Attempt struct {
	runtime  Runtime
	plan     Plan
	exchange Exchange
	scope    Scope
	policy   Policy
}

func NewAttempt(runtime Runtime, plan Plan, exchange Exchange, scope Scope, policy Policy) Attempt {
	return Attempt{
		runtime:  runtime,
		plan:     plan,
		exchange: exchange,
		scope:    scope,
		policy:   policy,
	}
}

// newTargetAttempt is the single target-execution assembly point from a
// captured Snapshot. Request rewriting, state expansion, and protocol
// conversion deliberately remain outside this factory because those operations
// have caller-specific semantics and may fail before an attempt can be executed.
func newTargetAttempt(
	runtime Snapshot,
	plan Plan,
	exchange Exchange,
	scope Scope,
	policy Policy,
) Attempt {
	var scheduling Scheduling
	if runtime.Cfg != nil {
		scheduling = runtime.Cfg.Scheduling
	}
	return NewAttempt(
		Runtime{
			Scheduling: scheduling,
			Generation: runtime.Generation,
		},
		plan,
		exchange,
		scope,
		policy,
	)
}

func (attempt Attempt) Runtime() Runtime   { return attempt.runtime }
func (attempt Attempt) Plan() Plan         { return attempt.plan }
func (attempt Attempt) Exchange() Exchange { return attempt.exchange }
func (attempt Attempt) Scope() Scope       { return attempt.scope }
func (attempt Attempt) Policy() Policy     { return attempt.policy }

// Outcome classifies an uncommitted attempt for the root terminal-status
// decision: pure rate limits end as 429, while any hard failure yields 502.
type Outcome int

const (
	OutcomeNone Outcome = iota
	OutcomeFailedHard
	OutcomeRateLimited
	// OutcomeClientGone: the caller abandoned the request (disconnect or its
	// own deadline) before the upstream answered. It is not a provider verdict
	// — no circuit-breaker tick, no failover effects — and orchestration stops
	// the failover loop instead of burning the remaining targets on a dead
	// request context.
	OutcomeClientGone
	// OutcomeSkipped: a pre-dispatch gate denied the target (model lock from
	// an earlier zero-byte 200, or an open circuit refusing a half-open probe
	// slot). No network contact happened and no provider verdict exists — no
	// circuit tick, no failure count — so this is routing telemetry, not a
	// failure. SkipReason names the gate for serve.log and the request-log
	// leg row; without it the leg surfaces as a bare status 0 that no log
	// line explains (observed live 2026-11-16: 57 such legs).
	OutcomeSkipped
)

// SkipReasonSaturated is the SkipReason of a target the concurrency gate
// refused: every learned slot of the account is taken. The wait-retry loop
// keys on it to tell a lost slot race — the request was woken for a slot and a
// competitor took it first — from a skip that says something new.
const SkipReasonSaturated = "concurrency saturated"

// Result keeps scheduling outside the executor while making the target-level
// outcome explicit.
type Result struct {
	Committed bool
	Retried   []configdomain.RouteTarget
	Outcome   Outcome
	// AttemptStatus/AttemptBody carry the observed status and a bounded body
	// peek of a NON-committed failover leg (429 / >=500 / auth / transport
	// error), so the pipeline can write an attempt_only request-log row for
	// the leg. Zero status = no observation (synthesize upstream-side).
	AttemptStatus int
	AttemptBody   []byte
	// SkipReason names the denying gate for an OutcomeSkipped result ("model
	// locked", "circuit open (no half-open probe slot)"). It rides the leg's
	// serve.log line and request-log evidence body; empty for other outcomes.
	SkipReason string
	// Concurrency marks an OutcomeRateLimited leg whose 429 the account
	// refused for CONCURRENCY: capacity, not a failure of the account — the
	// pipeline spends no retry round on it (serveResult.capacityRefused).
	Concurrency bool
	// AuthLayerErr marks a non-gateway-refusal error from provider.AuthHeaders
	// (e.g. session expired / mint auth failure / proxy unreachable at auth).
	AuthLayerErr bool
	// TransportErr marks an upstream HTTP transport failure from Client.Do
	// (after any fast-fail redispatch).
	TransportErr bool
}
