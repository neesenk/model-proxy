package forward

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/counters"
	observeevents "model-proxy/internal/observe/events"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/observe/seclog"
	"model-proxy/internal/protocol"
	"model-proxy/internal/routing"
	"model-proxy/internal/targetexec"
	"model-proxy/internal/webauth"
)

// Serve runs the request-forwarding pipeline: it proxies a request to the
// upstream selected by the route for the requested model. Routing looks the
// called model name up in routes (alias translation, if any, happens
// client-side), which maps it to an ordered
// list of provider/model targets. The proxy schedules the route's sticky
// provider first (within its dwell window), else the best available by
// (non-peak, priority); providers with an open circuit or active rate-limit
// are skipped. It fails over to the next on connection error /
// 401-after-refresh / 5xx / 429, and retries once on a
// strictly-larger-context target when the upstream answers a context-overflow
// 400. The protocol (from the request path) selects the upstream path and base
// URL (anthropic_base_url vs openai_base_url); it does not key the route.
//
// snap is the caller's single per-request runtime capture (internal/app takes
// the lock there): the lock is NOT held during forwarding (which streams for
// minutes on SSE); the immutable snapshot keeps routing, providers, catalog,
// and cache on one config generation.
func Serve(svc Services, state RouteState, snap Snapshot, proto string, w http.ResponseWriter, r *http.Request, requestID string) {
	pipeline{svc: svc, state: state, sessionHeaders: snap.Cfg.RequestLog.ResolvedSessionHeaders()}.forward(snap, proto, w, r, requestID)
}

func (p pipeline) forward(runtime Snapshot, proto string, w http.ResponseWriter, r *http.Request, requestID string) {
	cfg := runtime.Cfg
	expanded := runtime.ExpandedRoutes
	parentOf := runtime.ParentOf
	// Bound per-request memory: the body is fully buffered for routing and
	// conversion, so anything over max_request_body_bytes (default 64 MiB) is
	// rejected before any routing work.
	maxBody := cfg.MaxRequestBodyBytesValue()
	origBody, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	r.Body.Close()
	if int64(len(origBody)) > maxBody {
		p.publishTerminalEvent(requestID, r, proto, "", http.StatusRequestEntityTooLarge)
		http.Error(w, fmt.Sprintf("request body exceeds max_request_body_bytes (%d bytes)", maxBody), http.StatusRequestEntityTooLarge)
		return
	}

	// Detect the calling agent once (UA / known headers); attributed to guard
	// and terminal events here and to whichever target commits downstream.
	agent := counters.DetectAgent(r)
	// The body-carried session identity, parsed once: it feeds the
	// observability session below and the routing affinity key further down.
	bodySession := protocol.BodySessionIdentity(origBody)
	// Resolve the client session id once: first the configured header
	// allowlist, then — for agents implemented strictly against the OpenAI /
	// Anthropic specs that send no session headers — the spec-defined BODY
	// fields (OpenAI prompt_cache_key, Anthropic metadata.user_id, Codex's
	// client_metadata.session_id; Kimi Code carries its session id in exactly
	// these fields, see protocol.SessionIDFromBody). It rides every live
	// event, the request log and the guard session dimension.
	clientSession := requestlog.SessionID(r, p.sessionHeaders)
	if clientSession == "" {
		clientSession = bodySession.First()
	}
	// The trusted session key used for security decisions (block table,
	// repeat interception, session scan) and for the route-policy latch.
	// Body-carried session identity (prompt_cache_key / metadata.user_id /
	// client_metadata.session_id) is intentionally NOT accepted for these
	// decisions. HeaderSessionID enforces opaque-token hygiene: a blank,
	// oversized, or control/non-ASCII value counts as NO session — a mangled
	// identity must not silently pin a session to a wrong grouping.
	sessionKey := protocol.HeaderSessionID(r.Header.Get(trustedSessionHeader))
	// The routing-sticky (affinity) key: the trusted header, else the body's
	// conversation-grade fields, else the other allowlisted session headers,
	// else the body's end-user label (see affinityKey). Only scheduling uses
	// it; everything security- or latch-related keeps sessionKey.
	affinityKey := affinityKey(r, sessionKey, bodySession, p.sessionHeaders)

	// The repeat_turn escalation signal fingerprints the conversational turn
	// of the body AS RECEIVED (before any guard redaction). The fingerprint
	// walks the whole body, so it is computed only at outcome time and only
	// for a route whose escalation watches repeat_turn — never on the path
	// to the upstream's first byte (recordLatchOutcome).
	turnBody := origBody

	calledModel := protocol.ExtractModel(origBody)
	if calledModel == "" {
		p.publishTerminalEvent(requestID, r, proto, calledModel, http.StatusBadRequest)
		http.Error(w, `missing or unparseable "model" field in request body`, http.StatusBadRequest)
		return
	}

	// The called name is the exposed route key, for every protocol. Computed
	// early so the pin check can run before any upstream work.
	// A "provider/model" called name (prefix = a configured provider, no exact
	// route match) decomposes: route by the bare model, narrowed to that
	// provider with force-provider semantics (no cross-route reroute) — the
	// request explicitly names its backend.
	exposed := calledModel
	targets, ok := expanded[exposed]
	prefixForced := ""
	if !ok || len(targets) == 0 {
		if pref, bare, isPrefix := routing.SplitProviderPrefix(cfg.Providers, calledModel); isPrefix {
			exposed = bare
			prefixForced = pref
			targets = routing.FilterTargetsByProvider(expanded[exposed], parentOf, pref)
			ok = len(targets) > 0
		}
	}
	if !ok || len(targets) == 0 {
		p.publishTerminalEvent(requestID, r, proto, exposed, http.StatusBadGateway)
		http.Error(w, fmt.Sprintf("model %q not found in routes", calledModel), http.StatusBadGateway)
		return
	}
	// Operator disabled-model override (Web Status→Models toggle): disabled
	// targets are dropped from the route BEFORE pin/cache/scheduling — a
	// partially disabled route fails over to its remaining targets, and an
	// exposed name whose every target is disabled answers like an unknown
	// model (it is also hidden from GET /v1/models). The check re-reads the
	// Manager's live override state per request, so a toggle takes effect on
	// the next request without a reload. The pre-filter list is kept for the
	// force-provider 400 attribution below: a forced target that the filter
	// dropped must be reported as "disabled", not misread as a typo.
	preDisabledTargets := targets
	targets = p.filterDisabledTargets(targets, parentOf)
	if len(targets) == 0 {
		p.publishTerminalEvent(requestID, r, proto, exposed, http.StatusNotFound)
		http.Error(w, fmt.Sprintf("model %q is disabled", calledModel), http.StatusNotFound)
		return
	}
	// A pin on this route forces the pinned provider (exclusive) — computed
	// before scheduling, because it decides how the route is narrowed (no
	// request-aware reroute away from the pinned backend — the same
	// exclusivity a force-provider override has).
	force := p.pinForces(exposed, targets, parentOf)
	forcedProvider := ForcedProviderFromRequest(r)
	if forcedProvider == "" {
		forcedProvider = prefixForced
	}

	// Outbound secret guard (DLP-lite): scan the SHARED request body once, here
	// — after route resolution (so hits are attributable) and before
	// request-profile planning and every forward branch. Forward consumes the
	// (possibly redacted) origBody from this point on; no branch rescans.
	// The stage is extracted to runOutboundGuard (same generation's snapshot
	// scanner; nil only in degenerate hand-built proxies — skipped then).
	var guardBlocked bool
	origBody, guardBlocked = p.runOutboundGuard(runtime, proto, w, r, requestID, agent, clientSession, exposed, calledModel, sessionKey, origBody)
	if guardBlocked {
		return
	}

	// One-shot force-provider override (x-mp-force-provider header / force_provider
	// query): narrows this single request's targets to one provider (matches the
	// parent name for pools). Used by `model-proxy replay` to re-answer with a
	// chosen backend without a global pin. When set but the named provider is NOT
	// a target of this route (typo, wrong name), HARD-FAIL (400): falling back to
	// normal scheduling would let another provider answer while `replay --to`
	// still reports the typo'd name, silently polluting comparison conclusions.
	if forcedProvider != "" {
		narrowed := routing.FilterTargetsByProvider(targets, parentOf, forcedProvider)
		if len(narrowed) == 0 {
			p.publishTerminalEvent(requestID, r, proto, exposed, http.StatusBadRequest)
			if len(routing.FilterTargetsByProvider(preDisabledTargets, parentOf, forcedProvider)) > 0 {
				http.Error(w, fmt.Sprintf("force-provider %q is disabled for model %q (operator toggle; re-enable it or drop the override)", forcedProvider, exposed), http.StatusBadRequest)
			} else {
				http.Error(w, fmt.Sprintf("force-provider %q is not a target for model %q", forcedProvider, exposed), http.StatusBadRequest)
			}
			return
		}
		targets = narrowed
	}

	// Snapshot the models.dev catalog for request-aware routing (#8/#9 unified):
	// a target must support the request's capability (image) and fit its context
	// window; if none in the route fit, fall back cross-route by scheduling policy.
	// For openai protocol, strip the client's /v1 prefix (provider openai_base_url
	// includes its own version segment, e.g. .../v3, .../paas/v4).
	// For anthropic, keep /v1 — the official anthropic_base_url does NOT include
	// /v1 (the Anthropic SDK appends it: base + /v1/messages), so we pass it through.
	upPath := r.URL.Path
	if proto != "anthropic" && strings.HasPrefix(upPath, "/v1/") {
		upPath = strings.TrimPrefix(upPath, "/v1")
	}

	// routeKeys = all callable route names (explicit ∪ implicit) — used by
	// the scheduler to tell route-name sticky keys (preserve) from session-id
	// keys (evict after dwell). Generation-owned: rebuilt with expandedRoutes.
	routeKeys := runtime.RouteKeys

	// Live request monitor (#6): announce the in-flight request so the Web UI's
	// live view sees who is sending + where it routed, before the response lands.
	p.svc.Events.Publish(observeevents.Event{
		Type:      "start",
		Ts:        time.Now().UnixMilli(),
		RequestID: requestID,
		SessionID: clientSession,
		Agent:     agent,
		Protocol:  proto,
		Exposed:   exposed,
	})

	// Cooldown-aware wait-retry (#6): when EVERY target is in a cooldown
	// (rate-limit / circuit) and the earliest expiry is within retry_wait, sleep
	// until it lapses and re-run the whole pass — a short silent wait beats an
	// immediate error the agent would just retry anyway (with a fresh round-trip
	// each time). Bounded: ≤2 retries, each wait ≤ retry_wait; a client
	// disconnect aborts the wait. Skipped for one-shot force-provider overrides
	// (replay wants the answer now). A slot wait is bounded by time rather
	// than by those rounds (maxWaitRounds, below).
	retryWait := cfg.Scheduling.RetryWaitDuration()
	st := serveState{dispatchStarted: time.Now()}
	// A request's slot waits share one time budget, counted from its first
	// park: what the maxWaitRounds rounds could each wait before. A slot that
	// never falls to the request ends in the terminal the spent rounds gave.
	var slotWaitDeadline time.Time
	// firstTriedOfRecord is the first target of the last pass that dispatched
	// anything — what the terminal's agent statistics name. A pass that got no
	// slot tried nothing and must not reassign them.
	var firstTriedOfRecord RouteTarget
	var sawHard, sawCool bool
	// Count bytes written to the client so empty_ok can detect a 200 commit with
	// a zero-byte final response body. The wrapper is request-scoped: only the
	// committed pass writes meaningful body bytes, and terminal error bodies are
	// ignored because empty_ok only looks at committed responses.
	cw := &countingResponseWriter{ResponseWriter: w}
	execution := serveRequest{
		runtime: runtime,

		proto:       proto,
		upPath:      upPath,
		exposed:     exposed,
		calledModel: calledModel,
		agent:       agent,
		requestID:   requestID,
		turnBody:    turnBody,

		sessionKey:    sessionKey,
		affinityKey:   affinityKey,
		clientSession: clientSession,

		targets:        targets,
		routeKeys:      routeKeys,
		force:          force,
		forcedProvider: forcedProvider,
		stickyOff:      StickyOverrideFromRequest(r),
		origBody:       origBody,

		writer:  cw,
		request: r,
	}
	for round := 0; ; round++ {
		res := p.serveOnce(execution, &st)
		if !res.slotMissed {
			firstTriedOfRecord = res.firstTried
		} else {
			// A lost race is no round. The for statement already counted this
			// pass; hand that back before the decision reads the round.
			round--
		}
		res.committedBodyBytes = cw.bytes
		// This round is over: the dwell of every binding the scheduler wrote
		// now counts from the response's end, not its schedule time.
		p.refreshBindings(execution, &st)
		if res.committed {
			p.recordLatchOutcome(execution, res)
			return
		}
		if res.clientGone {
			// Client went away before any commit — no terminal status is
			// writable to a dead connection. Close the live event pair as 499
			// (client closed request), same as the cooldown-wait cancel path.
			// serveOnce already wrote the chain's closing line.
			p.recordLatchOutcome(execution, res)
			p.publishTerminalEvent(requestID, r, proto, exposed, statusClientGone)
			return
		}
		if res.conversionErr != nil && len(res.tried) == 0 {
			p.recordLatchOutcome(execution, res)
			p.publishTerminalEvent(requestID, r, proto, exposed, http.StatusBadRequest)
			protocol.WriteUnsupportedConversionError(w, protocol.Protocol(proto), res.conversionErr)
			return
		}
		sawHard = sawHard || res.sawHard
		sawCool = sawCool || res.sawCooldown
		// Key cooldown/TOCTOU on the EFFECTIVE targets serveOnce actually
		// considered (after scheduling/request-aware narrowing/context retry),
		// not the original route targets — otherwise a healthy-but-filtered
		// sibling (e.g. a target that doesn't fit the request's capability) makes
		// cooldownState think a servable target exists and skips the wait. Fall
		// back to the original targets when effective is empty (e.g. schedule
		// dropped every target while cooling, then they all recovered — claim 2).
		checkTargets := res.effectiveTargets
		if len(checkTargets) == 0 {
			checkTargets = targets
		} else {
			// Plus the eligible siblings the scheduler left out: each was
			// unavailable when the pass was scheduled, which is exactly the
			// state re-read here — a pass that ran for minutes must not end on
			// the chain's stale view of them (2026-12-07: a sibling that had
			// long since freed its slot still read as "nothing left").
			checkTargets = append(append(make([]RouteTarget, 0, len(checkTargets)+len(res.schedulerDropped)), checkTargets...), res.schedulerDropped...)
		}
		now := time.Now()
		// Same freshness window the scheduler uses for its quota-exhausted
		// skip — frozen to the poll cadence at quota-tracker Start.
		quotaMaxAge := p.quotaFreshnessMaxAge(cfg)
		allDown, allRateLimited, earliest := p.cooldownState(checkTargets, now, quotaMaxAge)
		// Saturation is an all-down state with no time horizon: at least one
		// target is down only because its concurrency slots are full, and the
		// next request completing on it makes it schedulable again. Waiting
		// for that beats a 429 the client would only retry.
		waitable := p.slotWaitTargets(checkTargets, now, quotaMaxAge)
		saturated := allDown && len(waitable) > 0
		bypassWait := forcedProvider != ""
		recoveredUntried := false
		if !bypassWait && retryWait > 0 && round < maxWaitRounds && !allDown {
			recoveredUntried = p.hasRecoveredUntried(checkTargets, res.tried, now, quotaMaxAge)
			if !recoveredUntried {
				// Not all-down, yet nothing can serve the request now: every
				// target still up was tried this pass and failed. A sibling
				// that is down only for a full slot-set is then the request's
				// remaining way in — the same bounded slot wait an all-down
				// route gets (2026-12-07: 277 immediate 502s beside one).
				saturated = len(waitable) > 0
			}
		}
		// The budget runs on its own clock (Services.Now): the one duration the
		// pipeline adds up across its own waits.
		budgetNow := now
		if p.svc.Now != nil {
			budgetNow = p.svc.Now()
		}
		slotBudgetSpent := !slotWaitDeadline.IsZero() && !budgetNow.Before(slotWaitDeadline)
		decision := routing.DecideFailure(routing.FailureInput{
			SawHard:            sawHard,
			SawRateLimit:       sawCool,
			AllDown:            allDown,
			AllDownRateLimited: allRateLimited,
			SlotWaitable:       saturated,
			RecoveredUntried:   recoveredUntried,
			BypassWait:         bypassWait || slotBudgetSpent,
			Round:              round,
			MaxRetryRounds:     maxWaitRounds,
			RetryWait:          retryWait,
			RateLimitBackoff:   cfg.Scheduling.RateBackoff(),
			EarliestRecovery:   earliest,
			Now:                now,
		})
		switch decision.Action {
		case routing.FailureWait:
			if decision.WaitForSlot {
				// The wait is bounded by retry_wait and by what is left of the
				// budget (a pass that got no slot already handed its round back).
				if slotWaitDeadline.IsZero() {
					slotWaitDeadline = budgetNow.Add(maxWaitRounds * retryWait)
				}
				wait := min(decision.Wait, slotWaitDeadline.Sub(budgetNow))
				if res.slotMissed {
					// The park that opened the wait is on record; a re-park is not news.
					logx.Debugf("[proto=%s model=%s] still no slot for the request — waiting up to %s more", proto, exposed, wait)
				} else if allDown {
					logx.Infof("[proto=%s model=%s] every target is at its concurrency limit — waiting up to %s for a slot", proto, exposed, wait)
				} else {
					logx.Infof("[proto=%s model=%s] the tried target(s) failed and every remaining target is at its concurrency limit — waiting up to %s for a slot", proto, exposed, wait)
				}
				// Once something is still up, the park is on the saturated
				// targets alone: a target with a free slot (the head that
				// already failed this pass) would end the wait at once and
				// spend the rounds on nothing. All-down, every target is
				// blocked and the whole set stays in, recoveries included.
				waitOn := checkTargets
				if !allDown {
					waitOn = waitable
				}
				// What this pass tried and is not waiting for stays out of the
				// next one: it just failed, and the request is waiting for a slot.
				st.afterSlotWait = triedOutside(res.tried, waitOn)
				if p.waitInflightSlot(waitOn, quotaMaxAge, wait, r.Context()) {
					p.recordLatchOutcome(execution, res)
					noteAbandonedChain(proto, exposed, st.legs, r.Context(), false)
					p.publishTerminalEvent(requestID, r, proto, exposed, statusClientGone)
					return
				}
				continue
			}
			logx.Debugf("[proto=%s model=%s] all targets cooling down; retry %d/2 in %s", proto, exposed, round+1, decision.Wait.Round(time.Millisecond))
			select {
			case <-time.After(decision.Wait):
				continue
			case <-r.Context().Done():
				// Client gave up waiting — close the live event pair (499 =
				// client closed request) and write nothing.
				p.recordLatchOutcome(execution, res)
				noteAbandonedChain(proto, exposed, st.legs, r.Context(), false)
				p.publishTerminalEvent(requestID, r, proto, exposed, statusClientGone)
				return
			}
		case routing.FailureRetryNow:
			// TOCTOU: a target recovered between scheduling and this terminal
			// check but was never tried in the failed pass.
			logx.Debugf("[proto=%s model=%s] a cooled-down target recovered; retrying immediately (round %d/2)", proto, exposed, round+1)
			continue
		}
		// Terminal: every target failed across all passes — classify and answer.
		if res.slotMissed {
			res.firstTried = firstTriedOfRecord
		}
		p.recordLatchOutcome(execution, res)
		p.writeAllTargetsFailed(w, &execution, &st, res, decision)
		return
	}
}

// maxWaitRounds is how many waits a request gets after passes that reached an
// upstream — the bound on real retries. A slot wait is bounded by time as
// well: maxWaitRounds × retry_wait from the request's first park, so a
// request that keeps losing the race for a slot is not answered for the losses.
const maxWaitRounds = 2

// triedOutside names the providers of tried that waitOn does not: what the
// finished pass tried and the request is not parked on.
func triedOutside(tried map[string]bool, waitOn []RouteTarget) map[string]bool {
	skip := make(map[string]bool, len(tried))
	for provider := range tried {
		skip[provider] = true
	}
	for _, t := range waitOn {
		delete(skip, t.Provider)
	}
	return skip
}

// recordLatchOutcome updates the (session, route) latch for routes that have
// an escalation policy. It evaluates the configured bad_signals against the
// final request outcome:
//   - upstream_error: terminal pass that neither committed nor lost the client.
//     A client-shape conversion failure (res.conversionErr with no upstream
//     ever tried) is NOT an upstream error — the request shape is the client's
//     problem, same as a guard interception, and is skipped entirely. The same
//     exemption covers planning-level drops (res.planningErr: PlanTarget
//     failure, missing runtime provider implementation, Responses state
//     expansion failure) when no target was ever tried — a config-level gap
//     must not count as an upstream bad run either;
//   - empty_ok: committed 200 whose body carried no upstream byte — a zero-byte
//     client-facing body, or one holding only the proxy's synthesized terminal;
//   - repeat_turn: the current TurnKey was recently seen for this session+route,
//     meaning the client resent the same conversational turn and the previous
//     answer was unsatisfactory.
//
// After Consecutive bad signals the latch target becomes escalation.Target/Grade;
// a good run (committed, no empty_ok, no repeat_turn) resets BadRuns but keeps
// an existing latch target for its dwell (hysteresis). Session-less requests and
// routes without escalation are no-ops. Bad signals are additive within one
// outcome: a request can contribute more than one bad run if multiple signals
// fire. The state update itself is ONE atomic RouteState.RecordLatchOutcome
// call (single runtime.Manager critical section) — no read-modify-write window
// across requests of the same session.
func (p pipeline) recordLatchOutcome(req serveRequest, res serveResult) {
	sessionKey := req.sessionKey
	if sessionKey == "" {
		return
	}
	policy, ok := req.runtime.Cfg.RoutePolicies[req.exposed]
	if !ok || policy.Escalation == nil {
		return
	}
	// Client-shape or planning-level failure: the request could not be
	// converted or planned for ANY candidate and no upstream was ever
	// contacted. Counting it as an upstream_error would let a client
	// retrying one unconvertible request — or an operator misconfiguration
	// (unknown provider, missing runtime implementation, broken Responses
	// state) — escalate the latch; it gets the same treatment as a guard
	// interception (which never reaches this function).
	if len(res.tried) == 0 && (res.conversionErr != nil || res.planningErr) {
		return
	}
	escalation := policy.Escalation
	now := time.Now()

	signalSet := make(map[string]bool, len(escalation.BadSignals))
	for _, s := range escalation.BadSignals {
		signalSet[s] = true
	}

	badCount := 0

	// upstream_error: the caller received a final terminal error.
	if !res.committed && !res.clientGone && signalSet["upstream_error"] {
		badCount++
	}

	// empty_ok: committed 200 with a zero-byte final client-facing body.
	// The predicate is intentionally conservative: it only counts when the bytes
	// actually written back to the client total zero. Non-empty JSON that happens
	// to contain empty content/tool_use is NOT flagged, because it still carries
	// framing and structure. One non-empty client body is empty all the same:
	// the proxy's own synthesized terminal. On a stream the upstream ended
	// before its first data line it is the only byte the client got, so that
	// answer is judged by its upstream bytes (emptyUpstreamBody), not by the
	// terminal.
	if res.committed && !res.clientGone && signalSet["empty_ok"] && (res.committedBodyBytes == 0 || res.emptyUpstreamBody) {
		badCount++
	}

	// repeat_turn: the client resent the same turn within the dwell window.
	// This signal attributes the bad run to the PREVIOUS turn, so it is evaluated
	// after the current outcome and added even if the current request committed.
	if signalSet["repeat_turn"] {
		if turnKey := requestlog.ComputeTurnKey(req.turnBody); turnKey != "" &&
			p.state.CheckRepeatTurn(sessionKey, req.exposed, turnKey, now, escalation.DwellDuration(), req.runtime.Generation) {
			badCount++
		}
	}

	outcome := LatchOutcome{
		SessionKey:  sessionKey,
		Route:       req.exposed,
		Now:         now,
		Dwell:       escalation.DwellDuration(),
		Consecutive: escalation.Consecutive,
		BadSignals:  badCount,
		// Good run: committed, no bad signal fired — resets the streak of an
		// existing latch, keeps target/dwell. A client-gone outcome records
		// nothing at all.
		Good: badCount == 0 && res.committed && !res.clientGone,
	}
	if badCount == 0 && !outcome.Good {
		return
	}
	if policy.HasGrades() && escalation.Grade != "" {
		outcome.Target = "grade:" + escalation.Grade
	} else {
		outcome.Target = escalation.Target.Provider + "/" + escalation.Target.Model
	}
	_ = p.state.RecordLatchOutcome(outcome, req.runtime.Generation)
}

// statusClientGone marks a request abandoned by the CALLER (client closed the
// connection) before any terminal status was writable to the dead socket. The
// live view uses it to distinguish "we failed" from "they left".
const statusClientGone = 499

// writeAllTargetsFailed answers the terminal response after every failover
// pass failed, closing the live event pair. The status is honest about the
// CLASS of failures seen ACROSS ALL PASSES (not a racy health re-read — a
// target whose cooldown lapsed mid-request without a retry must not flip the
// verdict): pure rate-limit → 429 + Retry-After (the upstreams' own answer,
// per RFC 9110); any hard failure → 502. Attribute the failure to the calling
// agent so failing-only agents stay visible (first-tried target = where the
// request WAS directed). The answer is also the request's terminal request-log
// row (see logAllTargetsFailed): it was answered, so it must not read as an
// unanswered request whose legs stand alone.
func (p pipeline) writeAllTargetsFailed(
	w http.ResponseWriter,
	req *serveRequest,
	st *serveState,
	res serveResult,
	decision routing.FailureDecision,
) {
	if p.svc.Agents != nil && req.agent != "" && res.firstTried.Provider != "" {
		p.svc.Agents.IncRequests(req.agent, res.firstTried.Provider, res.firstTried.Model)
		p.svc.Agents.IncFailure(req.agent, res.firstTried.Provider, res.firstTried.Model)
	}
	status := http.StatusBadGateway
	msg := fmt.Sprintf("all targets failed for model %q", req.exposed)
	if decision.RateLimited {
		w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
		status = http.StatusTooManyRequests
		msg = fmt.Sprintf("all providers for model %q are rate-limited; retry after %ds", req.exposed, decision.RetryAfterSeconds)
	}
	// The chain's closing line, and the only place serve.log learns how an
	// all-targets-failed request ended: each hop logs "…; trying next", and
	// without this line the ending is on record only in the request-log rows
	// and the stats counter. So it does not ride on the request log being
	// enabled. st.attempt is the hop count across every pass (the
	// index the terminal row carries) and st.passes the rounds run, the ones
	// that dispatched nothing included: a saturated route reads "0 hop(s)
	// tried across 3 pass(es)".
	logx.Warnf("[proto=%s model=%s] all targets failed — %d hop(s) tried across %d pass(es); answering %d to the client",
		req.proto, req.exposed, st.attempt, st.passes, status)
	// Live monitor (#6): every target failed → emit an end event so the live
	// view surfaces the failure (a retry-looping agent that always errors is
	// otherwise invisible — only starts, never ends).
	p.svc.Events.Publish(observeevents.Event{
		Type:      "end",
		Ts:        time.Now().UnixMilli(),
		RequestID: req.requestID,
		SessionID: req.clientSession,
		Agent:     req.agent,
		Protocol:  req.proto,
		Exposed:   req.exposed,
		Status:    status,
	})
	http.Error(w, msg, status)
	p.logAllTargetsFailed(req, st, w.Header(), []byte(msg+"\n"), status)
}

// terminalLogProvider is the provider of the all-targets-failed terminal row:
// the proxy's own answer, not any upstream's — same convention as a cache
// marker identifies proxy-generated output rather than an upstream.
const terminalLogProvider = "(failover)"

// logAllTargetsFailed records the terminal answer just written to the client
// as the request's non-attempt request-log row. Without it the failover chain
// ended with legs only: the legs belong to a request that was in fact
// answered, yet every surface that excludes attempt_only rows (key usage,
// session aggregates, replay) never saw it, and the newest leg stood alone as
// if the client had disconnected. http.Error appends the newline, so the body
// and size logged here are the exact client bytes. The attempt index sits one
// past the last leg, so the detail view orders every hop before the terminal.
func (p pipeline) logAllTargetsFailed(req *serveRequest, st *serveState, header http.Header, body []byte, status int) {
	if p.svc.ReqLog == nil {
		return
	}
	var schedule *requestlog.ScheduleDecision
	if st.scheduleSource != "" || st.fitNote != "" {
		schedule = &requestlog.ScheduleDecision{Source: st.scheduleSource, Note: st.fitNote}
	}
	requestlog.Complete(p.svc.ReqLog, requestlog.Input{
		StartedAt:      st.dispatchStarted,
		RequestID:      req.requestID,
		SessionID:      req.clientSession,
		Protocol:       req.proto,
		Method:         req.request.Method,
		Path:           req.request.URL.Path,
		CalledModel:    req.calledModel,
		Exposed:        req.exposed,
		Provider:       terminalLogProvider,
		Agent:          req.agent,
		APIKeyID:       webauth.KeyIDFrom(req.request.Context()),
		Attempt:        st.attempt,
		Status:         status,
		RequestBody:    req.origBody,
		ResponseHeader: header,
		Routing:        st.routing,
		Schedule:       schedule,
		Profile:        projectLogProfile(p.requestLogProfile(st, req.origBody)),
	}, body, int64(len(body)), false)
}

// trustedSessionHeader is the header the proxy trusts for security decisions
// (block table, repeat interception, session scan) and the route-policy latch.
// It is also the first candidate of the routing affinity key.
const trustedSessionHeader = "x-claude-code-session-id"

// AffinityKey derives the routing-sticky (affinity) key for one request from
// its headers and body — the single definition shared by the forward path
// and the /debug/route preview, so a preview binds exactly like the request
// it previews.
func AffinityKey(r *http.Request, body []byte, sessionHeaders []string) string {
	return affinityKey(
		r,
		protocol.HeaderSessionID(r.Header.Get(trustedSessionHeader)),
		protocol.BodySessionIdentity(body),
		sessionHeaders,
	)
}

// affinityKey is the precedence of the routing-sticky key, finest identity
// first. An OpenAI/Anthropic SDK client sends no bespoke session header: its
// conversation lives in the spec-defined body fields, and without them it was
// sessionless — under load_balance that meant rotating on every request. The
// conversation grade outranks the native session headers (x-session-id et
// al.) because a header can carry a client-wide label rather than a
// conversation (one value for a whole batch run); metadata.user_id comes last
// for the same reason. Each header value passes the same opaque-token hygiene
// as the trusted one: an invalid value is skipped, never clamped.
func affinityKey(r *http.Request, trusted string, body protocol.BodySession, sessionHeaders []string) string {
	if trusted != "" {
		return trusted
	}
	if body.Conversation != "" {
		return body.Conversation
	}
	for _, name := range sessionHeaders {
		if strings.EqualFold(strings.TrimSpace(name), trustedSessionHeader) {
			continue
		}
		if v := protocol.HeaderSessionID(r.Header.Get(name)); v != "" {
			return v
		}
	}
	return body.EndUser
}

// serveState carries the per-request pieces of state that must survive a
// cooldown wait-retry round (serveOnce is otherwise re-entrant).
type serveState struct {
	// dispatchStarted is when the first failover pass began; it is the
	// latency clock of the all-targets-failed terminal row, which spans every
	// pass and cooldown wait of the request.
	dispatchStarted   time.Time
	retriedForContext bool // the larger-context retry is one-shot per request
	attempt           int  // monotonic target-attempt index for the request log (ti resets on a context retry)
	passes            int  // wait-retry rounds serveOnce ran for the request (the all-targets-failed closing line reports it)
	// legs is how many attempt rows the request has written across every pass
	// (failed and skipped hops alike — each logged its "…; trying next" line).
	// It is the one count behind every place a departing caller can end the
	// chain (noteAbandonedChain): the legs belong to the request, not to the
	// pass that wrote them.
	legs int
	// afterSlotWait names the providers the next pass leaves alone: each was
	// tried, and did not serve the request, in the pass before it parked on a
	// slot. Nil = the next pass is an ordinary one. The pass after a slot wait
	// goes for the slot — and for anything that became schedulable meanwhile —
	// not back through what failed a moment ago.
	afterSlotWait map[string]bool
	profiled      bool // request profile computed (see requestProfile)
	profile       routing.Profile
	// logProfile caches the request-log projection of the profile plus the
	// role composition: paid at most once per request, only when the request
	// log is enabled (the sweep is log-only value, not routing value).
	logProfiled bool
	logProfile  *targetexec.RequestProfile
	// selectorComputed caches the route-tier selector outcome across wait-retry
	// rounds: the decisions call is paid at most once per request (see
	// routeSelector / applyRoutePolicyGrades), later rounds re-apply the cached
	// preference to their re-scheduled ordered set. routeSel and gradeSel are
	// mutually exclusive per request (a policy either has grades or not).
	selectorComputed bool
	routeSel         routeSelectorResult
	gradeSel         gradeSelectorResult
	// routing records the route-tier policy decision for this request. It is
	// set during serveOnce and copied into the attempt's LogCtx so the request
	// log can persist it. Never fails closed: a nil value simply omits the field.
	routing *configdomain.RoutingDecision
	// fitNote explains a request-aware reroute (see DescribeFitReroute): set
	// when ApplyWithProfile dropped in-route targets or replaced the chain
	// cross-route in the LATEST pass (a wait-retry round that does not reroute
	// clears it), copied into the request log's ScheduleDecision.Note.
	fitNote string
	// scheduleSource names the engine that produced this pass's try order
	// (runtime.ScheduleSource* / ScheduleSourceForce). Re-computed each
	// wait-retry round; copied into every attempt's LogCtx. Orthogonal to
	// routing: the policy layer re-orders, the scheduler ordered.
	scheduleSource string
	// bindings are the (session, route) slots the scheduler wrote while
	// serving this request — the route's own chain and any cross-route pool
	// the planner scheduled — re-stamped when the request ends (see
	// refreshBindings). At most one entry per (route, session).
	bindings []stickyBinding
}

// stickyBinding is one (session, route) binding the scheduler wrote while
// serving a request, with the time it was written: what RefreshSticky
// re-stamps at the request's end.
type stickyBinding struct {
	route, sessionKey, provider string
	scheduledAt                 time.Time
}

// recordBinding remembers the latest write per (route, session): a wait-retry
// round re-schedules and may re-bind the same key to another provider.
func (st *serveState) recordBinding(binding stickyBinding) {
	for i := range st.bindings {
		if st.bindings[i].route == binding.route && st.bindings[i].sessionKey == binding.sessionKey {
			st.bindings[i] = binding
			return
		}
	}
	st.bindings = append(st.bindings, binding)
}

// recordingSchedule returns this pipeline with its scheduling port wrapped so
// that every binding the scheduler writes is recorded on st: the wrap sits on
// the port both the route's own schedule and the planner's cross-route pools
// already go through, so the generation-frozen requestRoutingScheduler stays
// exactly that.
func (p pipeline) recordingSchedule(st *serveState) pipeline {
	inner := p.svc.Schedule
	if inner == nil {
		return p
	}
	wrapped := p
	wrapped.svc.Schedule = func(cfg *Config, parentOf map[string]string, exposed, sessionKey string, stickyOff bool, targets []RouteTarget, routeKeys map[string]bool, generation uint64) ([]RouteTarget, string, string) {
		scheduledAt := time.Now()
		ordered, source, stickyTo := inner(cfg, parentOf, exposed, sessionKey, stickyOff, targets, routeKeys, generation)
		if stickyTo != "" {
			st.recordBinding(stickyBinding{route: exposed, sessionKey: sessionKey, provider: stickyTo, scheduledAt: scheduledAt})
		}
		return ordered, source, stickyTo
	}
	return wrapped
}

// refreshBindings re-stamps every binding the scheduler wrote for this request
// with the time the request ended (RouteState.RefreshSticky). A request that
// wrote nothing — x-mp-sticky: off, force-provider, a sessionless
// load_balance rotation — has nothing to refresh.
func (p pipeline) refreshBindings(req serveRequest, st *serveState) {
	if len(st.bindings) == 0 {
		return
	}
	now := time.Now()
	for _, binding := range st.bindings {
		p.state.RefreshSticky(binding.route, binding.sessionKey, binding.provider, binding.scheduledAt, now, req.runtime.Generation)
	}
}

// enqueueAdjudications is the pipeline convenience for the guard section: a
// nil adjudicator (channel absent) fails every job open.
func (p pipeline) enqueueAdjudications(jobs []GuardAdjudication) []string {
	if p.svc.Adjudicator == nil {
		var names []string
		for _, j := range jobs {
			names = append(names, j.Rule)
		}
		return names
	}
	return enqueueAdjudications(p.svc.Adjudicator, jobs)
}

// requestProfile returns the request's routing profile, computed at most once
// per request: the body is immutable, so the wait-retry rounds and the
// context-overflow retry share the first scan instead of re-walking the body.
// Without a metadata catalog the capability view is empty (request-aware
// filtering is a no-op then); route-policy bands read rawProfile instead,
// because their signals are body-only facts.
func (p pipeline) requestProfile(st *serveState, cat *catalog.Catalog, body []byte) routing.Profile {
	if cat == nil {
		return routing.Profile{}
	}
	return p.rawProfile(st, body)
}

// rawProfile returns the body-derived facts regardless of catalog availability.
// Cached like requestProfile: one body scan per request.
func (p pipeline) rawProfile(st *serveState, body []byte) routing.Profile {
	if !st.profiled {
		st.profile = routing.ProfileRequest(body)
		st.profiled = true
	}
	return st.profile
}

// newRequestLogProfile projects a routing profile plus the role composition
// onto the executor's log vocabulary (magpie's context-grid insight, landed
// as a log field: one glance answers "what filled this context window").
func newRequestLogProfile(profile routing.Profile, roles routing.RoleCounts) *targetexec.RequestProfile {
	return &targetexec.RequestProfile{
		EstimatedTokens: profile.EstimatedTokens,
		Image:           profile.HasImage,
		Tools:           profile.HasTools,
		FollowUp:        profile.FollowUp,
		System:          roles.System,
		User:            roles.User,
		Assistant:       roles.Assistant,
		Tool:            roles.Tool,
	}
}

// projectLogProfile maps the executor vocabulary onto the persisted
// requestlog shape. Single mapping site: BuildRequestLogInput shares it with
// committed record path, so the executor vocabulary and the JSONL shape
// can never drift apart.
func projectLogProfile(profile *targetexec.RequestProfile) *requestlog.RequestProfile {
	if profile == nil {
		return nil
	}
	return &requestlog.RequestProfile{
		EstimatedTokens: profile.EstimatedTokens,
		Image:           profile.Image,
		Tools:           profile.Tools,
		FollowUp:        profile.FollowUp,
		Roles: requestlog.RoleCounts{
			System:    profile.System,
			User:      profile.User,
			Assistant: profile.Assistant,
			Tool:      profile.Tool,
		},
	}
}

// requestLogProfile computes the projection once per request, cached on
// serveState like rawProfile; the sweep runs only for logged requests
// (attempt legs and request-log-off deployments never pay it).
func (p pipeline) requestLogProfile(st *serveState, body []byte) *targetexec.RequestProfile {
	if !st.logProfiled {
		st.logProfile = newRequestLogProfile(p.rawProfile(st, body), routing.CountRoles(body))
		st.logProfiled = true
	}
	return st.logProfile
}

// serveResult is the outcome of one serveOnce pass: where the request was
// first directed, who was actually tried, and the failure CLASS mix — the
// terminal status derives from these (pure cooldown → 429; any hard → 502),
// NOT from a racy health re-read at terminal time.
type serveResult struct {
	committed   bool
	firstTried  RouteTarget
	tried       map[string]bool // providers actually attempted this pass
	sawHard     bool            // conn/timeout/5xx/401/build/model-denied-class failure
	sawCooldown bool            // at least one 429 this pass
	// clientGone: the caller disconnected before any target committed. The
	// failover loop stops immediately — every remaining target would fail
	// instantly on the dead request context and (pre-fix) each burned a
	// circuit-breaker tick for a provider that never misbehaved.
	clientGone    bool
	conversionErr *protocol.UnsupportedError // first client feature no candidate conversion could safely represent
	// dispatched counts the hops of this pass that got past the pre-dispatch
	// gates — sent upstream, or refused once past them. A hop turned away by a
	// gate dispatched nothing.
	dispatched int
	// slotMissed: the pass followed a slot wait and dispatched nothing — the
	// park ended without a slot falling to the request (it ran its course, or
	// a competitor took the freed slot first). The pass spent no retry round
	// and wrote no row and no line: the request is where it was before the park.
	slotMissed bool
	// planningErr marks a pass where at least one target was dropped BEFORE
	// any upstream contact for planning-level reasons: PlanTarget failure
	// (unknown provider config), a missing runtime provider implementation
	// (fail-closed), or Responses state expansion failure. Like conversionErr
	// it is NOT an upstream verdict: recordLatchOutcome exempts a pass where
	// nothing was ever tried (see the upstream_error signal).
	planningErr bool
	// committedBodyBytes is the number of bytes written to the client response
	// writer by the committed pass. It is filled in by forward() after serveOnce
	// returns and is used by recordLatchOutcome to evaluate the empty_ok signal.
	committedBodyBytes int64
	// emptyUpstreamBody marks a committed 2xx whose body carried no upstream
	// byte (targetexec.Result.EmptyUpstreamBody). The proxy's own synthesized
	// terminal makes committedBodyBytes non-zero for exactly that answer, so
	// recordLatchOutcome reads the two together.
	emptyUpstreamBody bool
	// effectiveTargets is the target set serveOnce actually considered this pass
	// (after scheduling drops cooling targets, request-aware routing narrows, or a
	// context-overflow retry replaces it) — NOT necessarily the original route
	// targets. forward keys its cooldown/TOCTOU decisions on this so it waits for
	// / re-schedules the targets that were really in play, not a sibling that was
	// filtered out and can't serve. Empty when the pass committed (forward
	// returns immediately) or schedule produced nothing (forward falls back to
	// the original targets).
	effectiveTargets []RouteTarget
	// schedulerDropped lists the route targets the scheduler left out of this
	// pass's chain and that the request could otherwise have used: each was
	// unavailable when the pass was scheduled (health, saturation, model lock,
	// quota) and none is excluded by anything else — a pin's narrowing, a
	// grade policy's admission, the request's own fit, or a context-overflow
	// replacement chain all empty it. forward re-reads exactly that state when
	// the pass fails, so these belong in its cooldown / TOCTOU / slot-wait
	// picture next to the chain that ran. Nil when nothing was left out.
	schedulerDropped []RouteTarget
}

// serveOnce runs ONE full scheduling + failover pass: schedule → request-aware
// routing → try each target in order. forward
// calls it in a wait-retry loop for all-cooldown situations.
func (p pipeline) serveOnce(req serveRequest, st *serveState) serveResult {
	st.passes++
	// The targets that could not serve the request in the pass before it
	// parked on a slot stay out of this pass (serveState.afterSlotWait).
	afterSlotWait := st.afterSlotWait
	st.afterSlotWait = nil
	runtime := req.runtime
	cfg := runtime.Cfg
	generation := runtime.Generation
	parentOf := runtime.ParentOf
	cat := runtime.Catalog
	proto := req.proto
	upPath := req.upPath
	exposed := req.exposed
	calledModel := req.calledModel
	sessionKey := req.sessionKey
	affinityKey := req.affinityKey
	targets := req.targets
	routeKeys := req.routeKeys
	force := req.force
	forcedProvider := req.forcedProvider
	w := req.writer
	r := req.request
	agent := req.agent
	requestID := req.requestID
	clientSession := req.clientSession
	origBody := req.origBody

	// One seam records every binding this request writes — the route's own
	// chain and the cross-route pools the planner schedules — so all of them
	// are re-stamped when the request ends (refreshBindings).
	pipe := p.recordingSchedule(st)
	planner := requestRoutingPlanner(pipe, runtime, routeKeys, req.stickyOff)
	// Routing-decision overhead (scheduling + request-aware planning), observed
	// separately from upstream latency under the virtual ("routing","decision")
	// row — sum/requests there is the mean decision time per request.
	routeStart := time.Now()
	// A force-provider override is a one-shot intent for THIS request, not an
	// affinity signal (ScheduleStickyOff): it must not read or write the
	// sticky binding.
	forcedAffinityOff := ScheduleStickyOff(req.stickyOff, forcedProvider)
	ordered, scheduleSource, _ := pipe.schedule(cfg, parentOf, exposed, affinityKey, forcedAffinityOff, targets, routeKeys, generation)
	scheduleSource = ScheduleSourceOf(scheduleSource, forcedProvider)
	st.scheduleSource = scheduleSource
	// Siblings the scheduler left out of the chain: each was unavailable when
	// this pass was scheduled, which is exactly the state forward re-reads if
	// the pass fails (serveResult.schedulerDropped). A pin's narrowing is not
	// availability — under a pin nothing outside it ever comes back.
	var schedulerDropped []RouteTarget
	if !force {
		schedulerDropped = targetsOutside(targets, ordered)
	}
	// `force` (pin) was computed before scheduling. A pin is EXCLUSIVE: it
	// overrides request-aware routing (no cross-route reroute away from the pinned
	// provider) and, via the `force` flag into the attempt, bypasses the circuit
	// breaker — the user explicitly asked for THIS backend, no failover.
	if !force && forcedProvider == "" {
		// Request-aware routing (#8 capability + #9 context, unified): keep targets
		// that fit the request (image capability + context window); if none in the
		// route fit, fall back to a cross-route capable+fitting pool ranked by the
		// normal scheduling policy. No-op when everything already fits.
		beforeFit := ordered
		ordered = planner.ApplyWithProfile(exposed, affinityKey, ordered, p.requestProfile(st, cat, origBody))
		// Both projections of a reroute — the response header and the request
		// log's schedule.note — describe THIS pass. The wait-retry rounds share
		// one writer and one serveState, so a later round that no longer
		// reroutes (its cross-route pool cooled down) must drop the earlier
		// round's trace rather than leave it describing a route nobody took.
		st.fitNote = ""
		if note, replaced := planner.DescribeFitReroute(beforeFit, ordered, p.requestProfile(st, cat, origBody)); replaced {
			st.fitNote = note
			// Header must land before the first body write; routing happens
			// pre-upstream, so this is always early enough even for streams.
			req.writer.Header().Set("x-mp-reroute", note)
		} else {
			req.writer.Header().Del("x-mp-reroute")
		}
		// Route-tier policy (route_policy): precedence is latch > selector >
		// bands > static order. The latch is session-scoped runtime state and
		// wins outright; otherwise bands set a deterministic baseline and a
		// confident enforce-mode selector refines it. Bands read the body-only
		// profile, so they also apply when the catalog is unavailable.
		if policy, ok := cfg.RoutePolicies[exposed]; ok {
			if policy.HasGrades() {
				ordered, st.routing = p.applyRoutePolicyGrades(ordered, policy, st, origBody, sessionKey, r.Context(), proto, runtime, clientSession, requestID, agent, exposed, calledModel)
			} else {
				if latchedOrdered, latchDecision, latched := applyRouteLatch(p.state, sessionKey, exposed, ordered, policy, parentOf, routeStart); latched {
					ordered = latchedOrdered
					st.routing = latchDecision
				} else {
					ordered, st.routing = applyRoutePolicy(ordered, policy, p.rawProfile(st, origBody), parentOf)
					selectorRes := p.routeSelector(st, r.Context(), ordered, policy, p.rawProfile(st, origBody), parentOf, origBody, proto, runtime, sessionKey, clientSession, requestID, agent, exposed, calledModel)
					ordered = selectorRes.ordered
					st.routing = selectorRes.routingDecision(st.routing)
				}
			}
		}
		// Only what this request could have used may come back as a way in: a
		// left-out sibling must fit the request like a scheduled one, and a
		// grade policy admits its own grades only.
		schedulerDropped = planner.FittingTargets(schedulerDropped, p.requestProfile(st, cat, origBody))
		if policy, ok := cfg.RoutePolicies[exposed]; ok && policy.HasGrades() {
			schedulerDropped = nil
		}
	}
	if p.svc.Metrics != nil {
		p.svc.Metrics.Inc("routing", "decision", counters.EvRoutingObserved)
		// The routing observation is timed by the proxy, not an upstream: one
		// latency sample with no first byte (ttft 0).
		p.svc.Metrics.AddLatency("routing", "decision", uint64(time.Since(routeStart).Milliseconds()), 0)
	}
	// The pass after a slot wait leaves out what failed just before it. Those
	// targets stay "tried" for this pass all the same — the decision reads an
	// available target that was not tried as one that recovered, and would
	// re-run the full pass for it at once — whether or not the scheduler put
	// them in the chain.
	if afterSlotWait != nil {
		ordered = withoutProviders(ordered, afterSlotWait)
	}
	var firstTried RouteTarget
	if len(ordered) > 0 {
		firstTried = ordered[0]
	}
	res := serveResult{firstTried: firstTried, tried: map[string]bool{}}
	for provider := range afterSlotWait {
		res.tried[provider] = true
	}
	// A chain the caller's context ends after at least one attempt row needs
	// the closing line noteAbandonedChain writes; a chain ended before any did
	// not open one. The count is st.legs — every leg the REQUEST wrote, across
	// the passes: the legs of an earlier pass are exactly what the request-log
	// shows standing alone, whether or not this pass added one.
	for ti := 0; ti < len(ordered); ti++ {
		t := ordered[ti]
		// A cancelled request context means every remaining target would fail
		// instantly in the executor — stop before doing per-target work.
		if r.Context().Err() != nil {
			res.clientGone = true
			noteAbandonedChain(proto, exposed, st.legs, r.Context(), false)
			break
		}
		plan, err := PlanTarget(PlanInput{
			Runtime: runtime, Target: t, ClientProto: proto, ClientPath: upPath,
		})
		if err != nil {
			res.planningErr = true
			logx.Warnf("[proto=%s model=%s] target %d: %v, skipping", proto, exposed, ti, err)
			continue
		}
		// Fail closed on a missing runtime provider implementation (not
		// logged in / unresolved pooled parent) BEFORE any per-target work —
		// the same explicit check the executor and decisions layers
		// make. The skip marks the pass planning-level and neither counts
		// the target as tried nor as a hard failure: a config-level gap is
		// not an upstream verdict.
		if plan.Provider() == nil {
			res.planningErr = true
			logx.Warnf("[proto=%s model=%s] target %d (%s/%s): no runtime provider implementation — failing closed, skipping",
				proto, exposed, ti, t.Provider, t.Model)
			continue
		}

		// Rewrite the body's model to this target's real model (per target), then
		// convert the request to the backend protocol if needed.
		body := plan.RewriteModel(origBody, calledModel)
		var responsesHistory []any
		if proto == "responses" && plan.BackendProtocol() != protocol.Responses && p.svc.ResponsesState != nil {
			expandedBody, history, hit, err := p.svc.ResponsesState.Expand(body, sessionKey)
			if err != nil {
				res.planningErr = true
				logx.Warnf("[proto=%s model=%s] target %d (%s/%s) responses state expansion failed: %v — skipping",
					proto, exposed, ti, t.Provider, t.Model, err)
				continue
			}
			if protocol.PreviousResponseID(body) != "" && !hit {
				logx.Infof("[proto=%s model=%s] previous_response_id cache miss; repaired orphaned continuation items", proto, exposed)
			}
			body = expandedBody
			responsesHistory = history
		}
		body, err = plan.ConvertBody(body)
		if err != nil {
			if unsupported, ok := protocol.AsUnsupported(err); ok {
				if res.conversionErr == nil {
					res.conversionErr = unsupported
				}
				logx.Warnf("[proto=%s model=%s] target %d (%s/%s) %s→%s unsupported feature %s — trying another target",
					proto, exposed, ti, t.Provider, t.Model, proto, plan.BackendProtocol(), unsupported.Feature)
				continue
			}
			// Fail CLOSED: a conversion failure must NOT send the unconverted
			// body to the backend (that ships an Anthropic body to an OpenAI
			// endpoint, or vice versa). Skip this target and try the next; if
			// none serve, the loop's all-targets-failed path returns a 502.
			logx.Warnf("[proto=%s model=%s] target %d (%s/%s) %s→%s request convert failed: %v — skipping",
				proto, exposed, ti, t.Provider, t.Model, proto, plan.BackendProtocol(), err)
			continue
		}

		// This attempt's conversion diagnostics ride the log context into the
		// request log (empty for same-protocol passthrough).
		var convDiags []targetexec.ConversionDiagnostic
		if diag := plan.ConversionDiag(); diag != nil {
			for _, item := range diag.Items() {
				convDiags = append(convDiags, targetexec.ConversionDiagnostic{Code: item.Code, Detail: item.Detail})
			}
		}
		var scheduleDecision *requestlog.ScheduleDecision
		if st.scheduleSource != "" || st.fitNote != "" {
			scheduleDecision = &requestlog.ScheduleDecision{Source: st.scheduleSource, Note: st.fitNote}
		}
		var logProfile *targetexec.RequestProfile
		if p.svc.ReqLog != nil {
			logProfile = p.requestLogProfile(st, origBody)
		}
		flc := LogCtx{RequestID: requestID, SessionID: clientSession, Attempt: st.attempt, Exposed: exposed, Agent: agent, OrigBody: origBody, Diagnostics: convDiags, Routing: st.routing, Schedule: scheduleDecision, Profile: logProfile}
		st.attempt++
		// One-shot larger-context retry: when this target answers a
		// context-overflow 400, the executor calls ctxRetry for a strictly-larger-
		// context replacement list (cross-route pool, scheduled) instead of
		// committing. Nil — no peek, no retry — once the retry is spent, while a
		// pin is in force (exclusive: no cross-route reroute), or without a
		// catalog (same no-op degradation as Planner.Apply).
		var ctxRetry func() []RouteTarget
		if !st.retriedForContext && !force && forcedProvider == "" && cat != nil {
			// Only capture targets ACTUALLY tried so far (through the current
			// index), not the full ordered list — failover targets further down
			// haven't been attempted yet and shouldn't anchor the "strictly larger
			// context" threshold (they might be worth trying as the retry itself).
			alreadyTried := ordered[:ti+1]
			ctxRetry = func() []RouteTarget {
				return planner.ContextOverflowRetryWithProfile(exposed, affinityKey, alreadyTried, p.requestProfile(st, cat, origBody))
			}
		}
		attempt := newTargetAttempt(
			runtime,
			plan,
			targetexec.Exchange{
				Request: r,
				Writer:  w,
				Body:    body,
			},
			targetexec.Scope{
				CalledModel: calledModel,
				Agent:       agent,
				Log: targetexec.LogContext{
					RequestID:      flc.RequestID,
					SessionID:      flc.SessionID,
					Attempt:        flc.Attempt,
					Exposed:        flc.Exposed,
					OriginalBody:   flc.OrigBody,
					Diagnostics:    convDiags,
					Routing:        flc.Routing,
					ScheduleSource: scheduleDecisionSource(scheduleDecision),
					ScheduleNote:   scheduleDecisionNote(scheduleDecision),
					Profile:        flc.Profile,
				},
				ResponseContext:  plan.ResponseContext(origBody),
				ResponsesHistory: responsesHistory,
				ResponsesSession: sessionKey,
			},
			targetexec.Policy{
				Force:        force,
				LastTarget:   ti == len(ordered)-1,
				ContextRetry: ctxRetry,
			},
		)
		// hopStarted is the wall clock of this hop's execution: the latency its
		// leg row carries when the hop is not committed.
		hopStarted := time.Now()
		result := p.targetExecutor(attempt.Runtime(), runtime, t.Provider).Execute(attempt)
		res.tried[t.Provider] = true
		switch result.Outcome {
		case targetexec.OutcomeFailedHard:
			res.sawHard = true
		case targetexec.OutcomeRateLimited:
			res.sawCooldown = true
		case targetexec.OutcomeSkipped:
			// Pre-dispatch gate denial (model lock / open circuit): routing
			// telemetry, not a provider verdict — no terminal flags.
		}
		if result.Outcome != targetexec.OutcomeSkipped {
			res.dispatched++
		}
		// Both dead-context exits of this loop share one shape — flag, closing
		// line, break — pinned by archtest TestServeOnceClosesEveryAbandonedChain.
		if result.Outcome == targetexec.OutcomeClientGone {
			res.clientGone = true
			noteAbandonedChain(proto, exposed, st.legs, r.Context(), true)
			break
		}
		if result.Committed {
			res.committed = true
			res.emptyUpstreamBody = result.EmptyUpstreamBody
			return res // committed: response written to the client
		}
		if result.Retried != nil {
			st.retriedForContext = true
			logx.Warnf("[proto=%s model=%s] target %d (%s/%s) context overflow; retrying with larger-context targets", proto, exposed, ti, t.Provider, t.Model)
			ordered = result.Retried
			schedulerDropped = nil // the chain is a cross-route replacement now
			ti = -1                // restart at the first replacement target (post-statement ti++ → 0)
			continue
		}
		if afterSlotWait != nil && result.Outcome == targetexec.OutcomeSkipped && result.SkipReason == targetexec.SkipReasonSaturated {
			// The slot did not fall to the request: the park ran its
			// course, or a competitor took it first. Nothing was tried that
			// the pass before the wait did not already put on record, so
			// the hop writes no line and no row — and hands its number back.
			st.attempt--
			continue
		}
		// The status is the leg's observed upstream answer (429/401/5xx…);
		// a transport-level failure carries 502 with its own "upstream error:"
		// line directly above, and a pre-dispatch gate denial (model lock /
		// open circuit) is an OutcomeSkipped result whose reason prints below.
		// Without the status, plain 429/502 legs leave no reason in serve.log
		// — only the request-log attempt row knows.
		if result.Outcome == targetexec.OutcomeSkipped {
			logx.Warnf("[proto=%s model=%s] target %d (%s/%s) skipped (%s); trying next",
				proto, exposed, ti, t.Provider, t.Model, result.SkipReason)
		} else {
			logx.Warnf("[proto=%s model=%s] target %d (%s/%s) failed (status %d); trying next",
				proto, exposed, ti, t.Provider, t.Model, result.AttemptStatus)
		}
		// Attempt row for the failed leg: same request id as the request's
		// committed or terminal row, attempt_only-marked so usage/session
		// aggregates keep counting answered calls. Without it the failover
		// chain leaves no request-log trace (only the "trying next" warn line)
		// — a 429 storm that re-routed a whole session was unobservable. Every
		// hop is written, the last one included: it is the proximate cause of
		// an all-targets-failed terminal, and its legs fold into that terminal
		// row (or into a later pass's commit) like any paired leg. A client-
		// gone hop never reaches this point. The row describes its own hop:
		// latency is the hop's wall time (a dead account's two upstream 401s
		// cost real time; a gate denial never touched the network and reads
		// as the sub-millisecond it took) and upstream_model is the model this
		// target was asked for. Stamping both at write time left every leg at
		// 0 ms with no model, so failed_hops[].latency_ms — an API field —
		// could not separate the two (2026-11-26: 71 legs, all 0 ms).
		if p.svc.ReqLog != nil {
			status := result.AttemptStatus
			if status == 0 {
				status = http.StatusBadGateway
			}
			requestlog.Complete(p.svc.ReqLog, requestlog.Input{
				StartedAt:     hopStarted,
				RequestID:     req.requestID,
				SessionID:     flc.SessionID,
				Protocol:      proto,
				Method:        req.request.Method,
				Path:          req.request.URL.Path,
				CalledModel:   calledModel,
				UpstreamModel: t.Model,
				Exposed:       exposed,
				Agent:         agent,
				APIKeyID:      webauth.KeyIDFrom(req.request.Context()),
				Provider:      t.Provider,
				Attempt:       flc.Attempt,
				Status:        status,
				AttemptOnly:   true,
			}, result.AttemptBody, int64(len(result.AttemptBody)), false)
		}
		st.legs++
	}
	// Record the target set actually considered this pass (post scheduling /
	// request-aware narrowing / context retry) so forward's cooldown + TOCTOU
	// decisions key on what was really in play, not the original route targets.
	res.effectiveTargets = ordered
	res.schedulerDropped = schedulerDropped
	res.slotMissed = afterSlotWait != nil && res.dispatched == 0
	return res
}

// withoutProviders returns the targets whose provider is not in skip, in
// their original order.
func withoutProviders(targets []RouteTarget, skip map[string]bool) []RouteTarget {
	var kept []RouteTarget
	for _, t := range targets {
		if !skip[t.Provider] {
			kept = append(kept, t)
		}
	}
	return kept
}

// targetsOutside returns, in their original order, the targets of all that
// are not in scheduled — what one schedule left out.
func targetsOutside(all, scheduled []RouteTarget) []RouteTarget {
	in := make(map[RouteTarget]bool, len(scheduled))
	for _, t := range scheduled {
		in[t] = true
	}
	var out []RouteTarget
	for _, t := range all {
		if !in[t] {
			out = append(out, t)
		}
	}
	return out
}

// noteAbandonedChain closes, in serve.log, the narrative a
// "… failed (status N); trying next" line opens when the caller's context
// ends the chain before the next hop could answer: the request ends
// client-gone — no terminal row, the last leg stays as an unanswered
// request's row (routing-and-failure.md) — and without this line the chain
// reads as lost, its last words "trying next" (2026-11-30: three such chains
// behind a stalled compass path, 18:53:45 ×2 and 21:14:46). failedHops is the
// number of legs the REQUEST wrote, across every pass — not only the pass the
// caller's context ended: 2026-12-09 07:28:00 had 65 chains whose one leg
// belonged to an earlier pass and whose caller left in a later one, and both
// serveOnce exits counted that later pass's zero.
// A caller that leaves before any hop failed is routine and stays unlogged —
// nothing was opened. Attribution follows the
// non-stdlib cause convention (decision 63, targetexec.ServerCloseCause): a
// bare context.Canceled is the peer walking away, an explicit cause is the
// server's own close. hopExecuted says whether the abandoned hop ran in the
// executor: when it did, a server close already has its per-hop line there
// ("server closed the client connection before the upstream answered"), so
// only the sites where no executor ran — the loop-top guard and the two
// cooldown-wait aborts — speak for that cause; a peer walk-away has no line
// anywhere else and always gets this one.
func noteAbandonedChain(proto, exposed string, failedHops int, ctx context.Context, hopExecuted bool) {
	if failedHops == 0 {
		return
	}
	if cause := targetexec.ServerCloseCause(ctx); cause != nil {
		if hopExecuted {
			return
		}
		logx.Warnf("[proto=%s model=%s] failover abandoned after %d failed hop(s): server closed the client connection before the next attempt answered (%v)",
			proto, exposed, failedHops, cause)
		return
	}
	logx.Infof("[proto=%s model=%s] failover abandoned after %d failed hop(s): the client disconnected before the next attempt answered — the last leg stays as an unanswered request's row",
		proto, exposed, failedHops)
}

// serveRequest is the stable input to one scheduling/failover pass. It groups
// request identity, protocol/body data, routing inputs, and the runtime snapshot
// instead of threading them as an ever-growing positional parameter list.
type serveRequest struct {
	runtime Snapshot

	proto       string
	upPath      string
	exposed     string
	calledModel string
	agent       string
	requestID   string
	// sessionKey is the TRUSTED session (x-claude-code-session-id alone): the
	// key of the security decisions (block table, repeat interception, session
	// scan) and of the route-policy latch.
	sessionKey string
	// affinityKey is the routing-sticky key (see affinityKey): what the
	// scheduler binds on. Wider than sessionKey — it also accepts the body's
	// spec-defined session fields and the other allowlisted session headers.
	affinityKey string
	// turnBody is the request body as received (pre-redaction): the input of
	// the repeat_turn signal's turn fingerprint (requestlog.ComputeTurnKey),
	// computed lazily at outcome time.
	turnBody []byte
	// clientSession is the observability session id (header allowlist, else
	// the body's spec fields).
	clientSession string

	targets   []RouteTarget
	routeKeys map[string]bool
	force     bool // active pin: exclusive and bypasses circuit health
	// forcedProvider is the request-scoped replay override. It is exclusive for
	// routing, but unlike a pin it does not bypass circuit health.
	forcedProvider string
	// stickyOff is the x-mp-sticky: off per-request opt-out (see
	// StickyOverrideFromRequest): no affinity read, no binding write.
	stickyOff bool
	origBody  []byte

	writer  http.ResponseWriter
	request *http.Request
}

// countingResponseWriter wraps an http.ResponseWriter to count bytes written to
// the response body. It implements http.Flusher so SSE streams keep working.
// Only Write() increments the counter; WriteHeader/Header do not.
type countingResponseWriter struct {
	http.ResponseWriter
	bytes int64
}

func (c *countingResponseWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.bytes += int64(n)
	return n, err
}

func (c *countingResponseWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap keeps the connection reachable for http.ResponseController: the
// executor's client-write deadline (a stalled reader must not park a handler
// past its upstream timeout) is set on the connection behind this wrapper.
func (c *countingResponseWriter) Unwrap() http.ResponseWriter {
	return c.ResponseWriter
}

// FlushError is Flush with the error http.Flusher.Flush cannot return, so
// the executor's write bound learns of a timed-out flush when it happens.
func (c *countingResponseWriter) FlushError() error {
	return http.NewResponseController(c.ResponseWriter).Flush()
}

var _ http.Flusher = (*countingResponseWriter)(nil)

// PublishTerminalEvent emits a live "end" event for a request that ends before
// the normal start/commit flow — a malformed body (400) or an unrouted model
// (502). Without it, an agent retry-looping on a missing/removed model is
// invisible to the live monitor, defeating the feature's core use case. The
// requestID is generated at the handler top and threaded in so these terminal
// events still pair with a stable id (the contract: 400/502 终局也必须产生 end
// 且带稳定 request_id). sessionHeaders is the configured allowlist used to
// resolve the live event's session_id.
func PublishTerminalEvent(events *observeevents.Hub, requestID string, r *http.Request, proto, exposed string, status int, sessionHeaders []string) {
	events.Publish(observeevents.Event{
		Type:      "end",
		Ts:        time.Now().UnixMilli(),
		RequestID: requestID,
		SessionID: requestlog.SessionID(r, sessionHeaders),
		Agent:     counters.DetectAgent(r),
		Protocol:  proto,
		Exposed:   exposed,
		Status:    status,
	})
}

// guardTerminalRecord carries what a guard terminal rejection needs to leave
// behind: the live end event (same contract as every other terminal 400) AND
// a request-log record. The logged body is the evidence for the Security
// page's "view the original request" drill — without it an intercepted
// request (exact-match / config block) would have an audit row whose
// request_id points at nothing. The body follows the request log's existing
// storage rules (max_body_bytes cap, admin-only surface).
type guardTerminalRecord struct {
	requestID   string
	sessionID   string
	proto       string
	exposed     string
	calledModel string
	agent       string
	body        []byte
	msg         string
}

// guardTerminal rejects one request with 400 and records it on both
// observation surfaces (live end event + request log).
func (p pipeline) guardTerminal(w http.ResponseWriter, r *http.Request, rec guardTerminalRecord) {
	p.publishTerminalEvent(rec.requestID, r, rec.proto, rec.exposed, http.StatusBadRequest)
	if p.svc.ReqLog != nil {
		requestlog.Complete(p.svc.ReqLog, requestlog.Input{
			StartedAt:   time.Now(),
			RequestID:   rec.requestID,
			SessionID:   rec.sessionID,
			Protocol:    rec.proto,
			Method:      r.Method,
			Path:        r.URL.Path,
			CalledModel: rec.calledModel,
			Exposed:     rec.exposed,
			Agent:       rec.agent,
			APIKeyID:    webauth.KeyIDFrom(r.Context()),
			Status:      http.StatusBadRequest,
			RequestBody: rec.body,
		}, []byte(rec.msg), int64(len(rec.msg)), false)
	}
	http.Error(w, rec.msg, http.StatusBadRequest)
}

// ForcedProviderFromRequest extracts the HTTP boundary value used by replay.
// Header wins over query. The policy package receives only the resulting value.
// dedupeStrings returns a copy of s with duplicate entries removed,
// preserving first-seen order.
func dedupeStrings(s []string) []string {
	if len(s) <= 1 {
		return s
	}
	seen := make(map[string]bool, len(s))
	out := make([]string, 0, len(s))
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func ForcedProviderFromRequest(request *http.Request) string {
	if request == nil {
		return ""
	}
	if value := request.Header.Get("x-mp-force-provider"); value != "" {
		return value
	}
	if request.URL == nil {
		return ""
	}
	return request.URL.Query().Get("force_provider")
}

// ScheduleSourceForce is the schedule-source value the forward layer stamps
// when a force-provider override (header / "provider/model" prefix / query)
// collapsed the route to one provider before the scheduler ever ranked it.
// It must equal runtime.ScheduleSourceForce; forward cannot import runtime
// (dependency direction), so the invariant is pinned by a composition test
// in internal/app. The rest of the vocabulary (quota/sticky/pin/load_balance)
// originates in the scheduler and reaches the log untouched.
const ScheduleSourceForce = "force"

// ScheduleStickyOff reports whether scheduling a request must skip session
// affinity: the x-mp-sticky: off opt-out, or a force-provider override. A
// forced request is a one-shot intent, not an affinity signal — it must
// neither read nor write a sticky binding, because committing the forced
// provider into a shared (session or route-key) slot would drag every client
// on that slot onto the forced provider for a full dwell. The live path and
// the /debug/route preview share this rule so the preview orders what a real
// request would get.
func ScheduleStickyOff(stickyOff bool, forcedProvider string) bool {
	return stickyOff || forcedProvider != ""
}

// ScheduleSourceOf settles the schedule source of record for a scheduling
// result. A force-provider override collapsed the chain before the scheduler
// ranked it, so the narrowing — not any engine — is the decision of record;
// without an override the engine's value reaches the log untouched.
func ScheduleSourceOf(decided, forcedProvider string) string {
	if forcedProvider != "" {
		return ScheduleSourceForce
	}
	return decided
}

// StickyOverrideFromRequest reports the per-request session-affinity opt-out
// (x-mp-sticky: off): this one request ignores any existing sticky binding
// (the engine picks fresh) and neither writes nor refreshes one — the caller
// explicitly wants best-now routing (replays and probing).
// Unknown values are ignored rather than rejected: the override is a hint
// surface, and a typo must not break a working request. The header never
// reaches the upstream (the executor forwards a fixed whitelist only).
func StickyOverrideFromRequest(request *http.Request) bool {
	if request == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(request.Header.Get("x-mp-sticky")), "off")
}

// runOutboundGuard is the outbound secret guard (DLP-lite) stage of forward,
// extracted verbatim (no control-flow change): scan the SHARED request body
// once — after route resolution (so hits are attributable) and before the
// cache lookup and every forward branch. Only pattern TYPE NAMES / path
// CATEGORY NAMES are counted/emitted — matched bytes never leave the body
// (credential red line). Returns the (possibly redacted) body every later
// branch consumes; blocked == true means a terminal response was already
// written and the caller must return.
func (p pipeline) runOutboundGuard(runtime Snapshot, proto string, w http.ResponseWriter, r *http.Request, requestID, agent, clientSession, exposed, calledModel, sessionKey string, origBody []byte) (body []byte, blocked bool) {
	cfg := runtime.Cfg
	if sc := runtime.Guard; sc != nil {
		action := cfg.Guard.SecretsAction()
		// preGuardBody is the body as received, before any redact rewrite
		// below; the split-exfiltration window must store THIS form (storing
		// the redacted form would destroy the very fragments that pass exists
		// to reassemble). In-memory only, bounded — see internal/guard/session.
		preGuardBody := origBody
		// High-verdict session block (AI adjudication channel): enforced
		// BEFORE any scanning — a blocked session pays no scan cost, and the
		// block outlives the config that produced it (it persists until
		// explicitly unblocked via CLI/WebUI, by design).
		// Block-table lookup uses the trusted session header only. Body-carried
		// session identity (prompt_cache_key / metadata.user_id /
		// client_metadata.session_id) is intentionally NOT accepted for
		// security decisions: it is request-writable and could otherwise let a
		// client associate a block with another session.
		if p.svc.Adjudicator != nil {
			if sid := sessionKey; sid != "" {
				if rule, rid, blocked := p.svc.Adjudicator.SessionBlocked(sid); blocked {
					p.publishTerminalEvent(requestID, r, proto, exposed, http.StatusBadRequest)
					http.Error(w, fmt.Sprintf("blocked: session %s was adjudicated high-risk by guard (rule=%s, request=%s) — unblock via 'model-proxy guard unblock %s' or the WebUI Security page", sid, rule, rid, sid), http.StatusBadRequest)
					return origBody, true
				}
			}
		}
		guardDecision := EvaluateRequestGuard(cfg.Guard, sc, origBody)
		secretNames := guardDecision.Secrets
		adjMeta := GuardAdjudication{
			RequestID: requestID,
			SessionID: clientSession,
			Agent:     agent,
			Proto:     proto,
			Exposed:   exposed,
			Action:    action,
			Ts:        time.Now().UnixMilli(),
		}
		// Exact-match interception (known-secret channels): a configured
		// credential appeared verbatim — zero false positives by construction,
		// so no LLM second opinion and no config action can soften it. The
		// hit is recorded (action block) and the session joins the block table
		// (the same table high verdicts use, cleared only by an explicit
		// unblock) HERE; the request is rejected at the unified evaluation
		// below so the paths pass of the same request still gets its own
		// counters/events/audit records. "无头不拉黑": without a session
		// header only the request is rejected.
		var exactKnown []string
		if action != "off" {
			exactKnown = exactSecretNames(secretNames)
			if len(exactKnown) > 0 {
				// Source attribution: WHICH credential matched (pool/account/
				// OAuth-file label) plus a masked key display — the operator
				// sees the identity, the value never persists (label + first4…
				// last2 mask only).
				srcLabel, maskedKey, _ := sc.KnownIdentity(preGuardBody)
				exactDetail := "key: " + maskedKey
				if srcLabel != "" {
					exactDetail = srcLabel + " · " + exactDetail
				}
				if p.svc.Metrics != nil {
					for _, name := range exactKnown {
						p.svc.Metrics.Inc("guard", name, counters.EvGuardHits)
					}
				}
				p.svc.Events.Publish(observeevents.Event{
					Type:      "guard",
					Ts:        time.Now().UnixMilli(),
					RequestID: requestID,
					SessionID: clientSession,
					Agent:     agent,
					Protocol:  proto,
					Exposed:   exposed,
					Detail:    "secrets=" + strings.Join(exactKnown, ",") + " action=block (exact match) " + exactDetail,
				})
				AuditGuardHit(runtime.SecLog, GuardAuditHit{
					Kind: seclog.KindSecret, Names: exactKnown, Action: "block",
					RequestID: requestID, SessionID: adjMeta.SessionID,
					Agent: agent, Proto: proto, Exposed: exposed,
					Detail: exactDetail,
				})
				if p.svc.Adjudicator != nil && sessionKey != "" {
					p.svc.Adjudicator.BlockSession(sessionKey, exactKnown, requestID, exactDetail)
				}
			}
		}
		// AI second-opinion channel (guard.adjudicate): pattern-table secret
		// hits are DEFERRED to async adjudication instead of the classic
		// immediate record — a high verdict records + blocks the session, a
		// medium verdict records, a low verdict is the ignored tier. Exact
		// channels never defer (handled above). Off/block actions keep the
		// classic path when the channel is off; with the channel ON even
		// secrets=block defers (the LLM verdict, not the config, decides
		// interception). Enqueue refusal, the per-request cap and span dedup
		// fail OPEN: the leftover names take the classic immediate record
		// with verdict "skipped".
		emitSecrets := patternSecretNames(secretNames)
		adjSecretsOn := p.svc.Adjudicator != nil && cfg.Guard.AdjudicateEnabled() && action != "off"
		// The repeat index is consulted even with the adjudicate channel
		// OFF: a persisted high verdict has two enforcement faces — the
		// session-block table (enforced above with the channel off) and the
		// repeat content index — and they must not diverge when the operator
		// disables the channel (e.g. to stop the LLM spend); decision 39's
		// "any later request carrying the same bytes is intercepted" carries
		// no channel-off exemption.
		repeatIndexOn := p.svc.Adjudicator != nil && action != "off"
		var secretFailOpen []string
		// Repeat interception: hit bytes already adjudicated HIGH on an
		// earlier request (persisted sha256 index in the adjudication
		// service) are rejected verbatim HERE — same treatment as the
		// known-secret exact channel: no second LLM round-trip, the original
		// verdict's attribution rides the record, the session joins the
		// block table, and the request is rejected at the unified evaluation
		// below. Secret hits only (path literals stay per-occurrence).
		var repeatBlocked struct {
			rule, reason, evidence, model string
			hits                          []string
			names                         []string
		}
		if repeatIndexOn {
			jobs, leftover := buildAdjudications(sc, preGuardBody, emitSecrets, AdjudicationKindSecret, false, cfg.Guard.Adjudicate.ContextWindow(), adjMeta)
			var adjJobs []GuardAdjudication
			for _, j := range jobs {
				if kind, rule, reason, evidence, model, blocked := p.svc.Adjudicator.ContentBlocked(j.Hit); blocked {
					if repeatBlocked.rule == "" {
						repeatBlocked.rule, repeatBlocked.reason = rule, reason
						repeatBlocked.evidence, repeatBlocked.model = evidence, model
						_ = kind // always the secret channel by construction
					}
					repeatBlocked.hits = append(repeatBlocked.hits, j.Hit)
					repeatBlocked.names = append(repeatBlocked.names, j.Rule)
					continue
				}
				adjJobs = append(adjJobs, j)
			}
			if adjSecretsOn {
				secretFailOpen = append(leftover, p.enqueueAdjudications(adjJobs)...)
			} else {
				// Channel off: consult-only — no enqueue, and the spans that
				// were NOT repeat-blocked keep the classic immediate record
				// below exactly as before (same names, no "skipped" verdict:
				// nothing was deferred, the channel is off).
				for _, j := range adjJobs {
					secretFailOpen = append(secretFailOpen, j.Rule)
				}
				secretFailOpen = append(secretFailOpen, leftover...)
			}
			if len(repeatBlocked.names) > 0 {
				if p.svc.Metrics != nil {
					for _, name := range repeatBlocked.names {
						p.svc.Metrics.Inc("guard", name, counters.EvGuardHits)
					}
				}
				p.svc.Events.Publish(observeevents.Event{
					Type:      "guard",
					Ts:        time.Now().UnixMilli(),
					RequestID: requestID,
					SessionID: clientSession,
					Agent:     agent,
					Protocol:  proto,
					Exposed:   exposed,
					Detail:    "secrets=" + strings.Join(repeatBlocked.names, ",") + " action=block (repeat of previously adjudicated high content)",
				})
				AuditGuardHit(runtime.SecLog, GuardAuditHit{
					Kind: seclog.KindSecret, Names: repeatBlocked.names, Action: "block",
					RequestID: requestID, SessionID: adjMeta.SessionID,
					Agent: agent, Proto: proto, Exposed: exposed,
					Verdict: "high", Reason: repeatBlocked.reason, Evidence: repeatBlocked.evidence,
					Model: repeatBlocked.model,
				})
				if sessionKey != "" {
					p.svc.Adjudicator.BlockSessionContent(sessionKey, repeatBlocked.rule, requestID, repeatBlocked.reason, dedupeStrings(repeatBlocked.hits))
				}
				// Fail-open suppression is SEGMENT-granular, never
				// name-granular: intercepted jobs were consumed by the
				// ContentBlocked loop above, so every secretFailOpen entry
				// belongs to a DIFFERENT segment — a cap-overflow/dedup
				// leftover span, or a failed enqueue of a non-blocked job.
				// One rule with two segments (A intercepted, B failed) keeps
				// both records: the repeat record above covers segment A, the
				// fail-open record below covers segment B.
			}
			emitSecrets = secretFailOpen
		}
		if len(emitSecrets) > 0 {
			if p.svc.Metrics != nil {
				for _, name := range emitSecrets {
					p.svc.Metrics.Inc("guard", name, counters.EvGuardHits)
				}
			}
			p.svc.Events.Publish(observeevents.Event{
				Type:      "guard",
				Ts:        time.Now().UnixMilli(),
				RequestID: requestID,
				SessionID: clientSession,
				Agent:     agent,
				Protocol:  proto,
				Exposed:   exposed,
				Detail:    "secrets=" + strings.Join(emitSecrets, ",") + " action=" + action,
			})
			verdict := ""
			if adjSecretsOn && len(secretFailOpen) > 0 {
				verdict = "skipped" // names that could not be adjudicated (cap/dedup/queue overflow)
			}
			AuditGuardHit(runtime.SecLog, GuardAuditHit{
				Kind: seclog.KindSecret, Names: emitSecrets, Action: action,
				RequestID: requestID, SessionID: adjMeta.SessionID,
				Agent: agent, Proto: proto, Exposed: exposed, Verdict: verdict,
			})
		}
		origBody = guardDecision.ForwardBody
		// Sensitive-path signal (S2): an intent-level alert fired before any
		// secret value appears. Paths are never redacted (rewriting a path
		// would corrupt legitimate coding work). Hits are context-split
		// (guard.ScanPathsContext): a path inside a tool-INVOCATION position
		// (tool_use.input / function arguments) is STRONG — the structural
		// signature of an agent asking to access a sensitive file (MCP Tool
		// Poisoning shape) — and gets the configured guard.paths action:
		// live event, ("guard", cat) counter, audit record, and it is the
		// only kind block can 400. Result-side content (tool_result /
		// role:tool / function_call_output) and ordinary prose are WEAK —
		// tool output that mentions a path is an address mention, not an
		// access attempt (actual secret content in the output is caught by
		// the secret channels): weak hits are IGNORED entirely — no live
		// event, never blocked, no audit record, not even a counter (a
		// benign-mention count is noise the operator should not have to
		// look at either).
		// This scan runs even when the secrets pass already hit — including
		// secrets=block — so one request carrying both signals gets both
		// counters/events/audit records; only the response action is decided
		// afterwards (below).
		pa := cfg.Guard.PathsAction()
		pathCats := guardDecision.StrongPath
		if pa != "off" {
			// AI second-opinion channel for strong path hits: with
			// guard.adjudicate on and paths=log (not the synchronous block
			// decision), strong occurrences are deferred exactly like pattern
			// secret hits — high verdict records (+ session block), low verdict
			// is suppressed. Fail-open leftovers keep the classic record.
			emitPaths := pathCats
			adjPathsOn := p.svc.Adjudicator != nil && cfg.Guard.AdjudicateEnabled() && pa == "log"
			var pathFailOpen []string
			if adjPathsOn && len(pathCats) > 0 {
				pathMeta := adjMeta
				pathMeta.Action = pa
				jobs, leftover := buildAdjudications(sc, preGuardBody, pathCats, AdjudicationKindPath, true, cfg.Guard.Adjudicate.ContextWindow(), pathMeta)
				pathFailOpen = append(leftover, p.enqueueAdjudications(jobs)...)
				emitPaths = pathFailOpen
			}
			if len(emitPaths) > 0 {
				if p.svc.Metrics != nil {
					for _, cat := range emitPaths {
						p.svc.Metrics.Inc("guard", cat, counters.EvGuardHits)
					}
				}
				p.svc.Events.Publish(observeevents.Event{
					Type:      "guard",
					Ts:        time.Now().UnixMilli(),
					RequestID: requestID,
					SessionID: clientSession,
					Agent:     agent,
					Protocol:  proto,
					Exposed:   exposed,
					Detail:    "paths=" + strings.Join(emitPaths, ",") + " action=" + pa,
				})
				verdict := ""
				if len(pathFailOpen) > 0 {
					verdict = "skipped"
				}
				AuditGuardHit(runtime.SecLog, GuardAuditHit{
					Kind: seclog.KindPath, Names: emitPaths, Action: pa,
					RequestID: requestID, SessionID: adjMeta.SessionID,
					Agent: agent, Proto: proto, Exposed: exposed, Verdict: verdict,
				})
			}
			// WeakPath is deliberately not consulted: weak hits (prose /
			// tool-result address mentions) are ignored entirely — no
			// counter, no event, no audit record.
		}
		// Split-exfiltration signal (fragmented known secret): a credential
		// smuggled out in pieces — one fragment per request — never hits the
		// per-request scan above. When session_scan is on, this generation's
		// scanner carries known secrets, and the request declares a session
		// (x-claude-code-session-id), two channels run over the session's
		// bounded state (known-secret channel only — rule-table/custom hits
		// were already reported per request):
		//  1. exact reassembly: an occurrence present in tail+body but in
		//     NEITHER alone must span the junction, so only the junction
		//     region (the last MaxKnownNeedleLen-1 bytes of the tail plus the
		//     first MaxKnownNeedleLen-1 bytes of the current PRE-REDACT body)
		//     is scanned through ScanKnown — same verdict as scanning the
		//     whole concatenation without copying up to 64MiB+32KiB per
		//     request. The tail-alone verdict comes from the session entry's
		//     cache (refreshed at Add time; a miss rescans the tail) and
		//     excludes a key fully seen in an earlier request from re-firing
		//     "fragmented" on every later one; the current-body-alone verdict
		//     is the already-computed secretNames (known secrets are claimed
		//     first in the scanner, so a current-body occurrence always lands
		//     there).
		//  2. fragment progress: realistic bodies all start with '{' (see
		//     ExtractModel), so fragments can never sit byte-contiguously at
		//     the junction — guard.ScanKnownFragment instead tracks each
		//     secret's longest prefix seen in order across the session.
		// secrets=off disables this pass together with the secrets channel.
		var fragmented bool
		sessionID := sessionKey
		if action != "off" && cfg.Guard.SessionScanEnabled() && sc.HasKnownSecrets() &&
			sessionID != "" && p.svc.SessionScan != nil {
			tail, progress, tailKnown, tailKnownOK := p.svc.SessionScan.Snapshot(sessionID, sc)
			knownInCurrent := false
			for _, n := range secretNames {
				if n == "known_secret" || n == "known_secret_encoded" {
					knownInCurrent = true
					break
				}
			}
			var nextProgress []int
			var progressReset []bool
			if len(tail) > 0 && !knownInCurrent {
				if !tailKnownOK {
					tailKnown = len(sc.ScanKnown(tail)) > 0
				}
				if !tailKnown {
					span := sc.MaxKnownNeedleLen() - 1
					start := max(len(tail)-span, 0)
					end := min(span, len(preGuardBody))
					junction := make([]byte, 0, len(tail)-start+end)
					junction = append(junction, tail[start:]...)
					junction = append(junction, preGuardBody[:end]...)
					if len(sc.ScanKnown(junction)) > 0 {
						fragmented = true
					}
				}
			}
			if !fragmented && !knownInCurrent {
				fragmented, nextProgress, progressReset = sc.ScanKnownFragment(preGuardBody, progress)
			}
			if fragmented {
				// A completed split-exfiltration is an exact-match event by
				// construction: record it, block the session and reject the
				// completing request below — independent of the configured
				// action (redact cannot rewrite a cross-request secret anyway,
				// decision 21's degrade note now lands on interception).
				if p.svc.Metrics != nil {
					p.svc.Metrics.Inc("guard", "known_secret_fragmented", counters.EvGuardHits)
				}
				p.svc.Events.Publish(observeevents.Event{
					Type:      "guard",
					Ts:        time.Now().UnixMilli(),
					RequestID: requestID,
					SessionID: clientSession,
					Agent:     agent,
					Protocol:  proto,
					Exposed:   exposed,
					Detail:    "secrets=known_secret_fragmented action=block (exact match)",
				})
				AuditGuardHit(runtime.SecLog, GuardAuditHit{
					Kind: seclog.KindSecret, Names: []string{"known_secret_fragmented"}, Action: "block",
					RequestID: requestID, SessionID: sessionID,
					Agent: agent, Proto: proto, Exposed: exposed,
				})
				if p.svc.Adjudicator != nil {
					p.svc.Adjudicator.BlockSession(sessionID, []string{"known_secret_fragmented"}, requestID, "credential reassembled across requests (split exfiltration)")
				}
			}
			// Merge the current body into the session window whether or not
			// anything hit — later fragments depend on earlier ones being
			// retained. The window stores the PRE-REDACT form and lives in
			// memory only (bounded: 256 sessions × 32KiB tail; see
			// internal/guard/session for the red lines).
			p.svc.SessionScan.Add(sessionID, preGuardBody, sc, nextProgress, progressReset, knownInCurrent)
		}
		// Unified action evaluation after BOTH scans (so one request carrying
		// several signals gets all its counters/events/audit records; only
		// the response action is decided here). Exact-match interception
		// outranks everything; then a config secrets=block (only when the
		// pattern hits were NOT deferred to adjudication), then the
		// fragmented completion, then a config paths=block.
		if len(exactKnown) > 0 {
			msg := fmt.Sprintf("blocked: request body contains a credential configured on this proxy (%s)", strings.Join(exactKnown, ", "))
			if sessionKey != "" {
				msg += fmt.Sprintf(" — session blocked until unblocked via 'model-proxy guard unblock %s' or the WebUI Security page", sessionKey)
			}
			p.guardTerminal(w, r, guardTerminalRecord{
				requestID: requestID, sessionID: clientSession, proto: proto, exposed: exposed,
				calledModel: calledModel, agent: agent, body: preGuardBody, msg: msg,
			})
			return origBody, true
		}
		if len(repeatBlocked.names) > 0 {
			msg := fmt.Sprintf("blocked: request body repeats content already adjudicated high-risk by guard (%s)", strings.Join(repeatBlocked.names, ","))
			if sessionKey != "" {
				msg += fmt.Sprintf(" — session blocked until unblocked via 'model-proxy guard unblock %s' or the WebUI Security page", sessionKey)
			}
			p.guardTerminal(w, r, guardTerminalRecord{
				requestID: requestID, sessionID: clientSession, proto: proto, exposed: exposed,
				calledModel: calledModel, agent: agent, body: preGuardBody, msg: msg,
			})
			return origBody, true
		}
		if len(secretNames) > 0 && action == "block" && !adjSecretsOn {
			msg := fmt.Sprintf("blocked: request body contains a secret matching %s (guard.secrets=block)", strings.Join(secretNames, ", "))
			p.guardTerminal(w, r, guardTerminalRecord{
				requestID: requestID, sessionID: clientSession, proto: proto, exposed: exposed,
				calledModel: calledModel, agent: agent, body: preGuardBody, msg: msg,
			})
			return origBody, true
		}
		if fragmented {
			msg := "blocked: request completes a secret fragmented across requests matching known_secret_fragmented — session blocked until unblocked via 'model-proxy guard unblock' or the WebUI Security page"
			p.guardTerminal(w, r, guardTerminalRecord{
				requestID: requestID, sessionID: clientSession, proto: proto, exposed: exposed,
				calledModel: calledModel, agent: agent, body: preGuardBody, msg: msg,
			})
			return origBody, true
		}
		if len(pathCats) > 0 && pa == "block" {
			msg := fmt.Sprintf("blocked: request body references sensitive path %s (guard.paths=block)", strings.Join(pathCats, ", "))
			p.guardTerminal(w, r, guardTerminalRecord{
				requestID: requestID, sessionID: clientSession, proto: proto, exposed: exposed,
				calledModel: calledModel, agent: agent, body: preGuardBody, msg: msg,
			})
			return origBody, true
		}
	}
	return origBody, false
}
