package targetexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// BufferedLeg runs one non-streaming upstream round-trip against a planned
// target: URL build + provider rewrite + param-block application, POST with
// a JSON body, then the standard one-shot retry policies (401 auth refresh,
// 400 unsupported-parameter learn/strip, fast-fail connection redispatch).
// It is the headless counterpart of Executor for callers that need bytes
// instead of a client stream (decisions selector legs). Effect recording
// (circuit/metrics/rate-limit) stays with the caller.
type BufferedLeg struct {
	Client Doer // required
	Plan   Plan // target plan (provider impl, base URL, path, headers)

	// SessionID is the client session id of the request this leg belongs to,
	// resolved once from the ORIGINAL client request by the forward path. It
	// is handed to the provider's ExtraHeaders so session-affinity headers
	// stay on the client's conversation lane even when this leg's body was
	// protocol-converted; empty for session-less internal calls.
	SessionID string

	// MaxBody caps the response read; <= 0 selects defaultBufferedLegMaxBody.
	MaxBody         int64
	ApplyParamBlock func(body []byte) []byte // nil = identity
	LearnParamBlock func(param string)       // nil = no-op
	OnStripParam    func(param string)       // optional log hook

	// OnRedispatch receives the fast-fail connection error that made the leg
	// redispatch — at most once per Do. The leg itself stays headless (no
	// logger); nil is the default and costs nothing.
	OnRedispatch func(err error) // optional log hook

	// Capture, when non-nil, receives the final exchange (last built request,
	// last upstream response, exact body bytes sent) so the caller can feed
	// its request log without re-deriving provider-rewritten wire facts.
	Capture *BufferedLegExchange
}

// BufferedLegExchange is the final wire exchange of one BufferedLeg run. The
// response Body has already been drained and closed; consumers may only read
// StatusCode and Header.
type BufferedLegExchange struct {
	Request  *http.Request
	Response *http.Response
	SentBody []byte
}

// defaultBufferedLegMaxBody caps the buffered response read when the caller
// does not set MaxBody (decisions legs pass 64<<20 explicitly).
const defaultBufferedLegMaxBody = 64 << 20

// BufferedLegBuildError wraps a Do failure that happened before any byte
// reached the wire (request build or auth header construction), distinguishing
// it from transport/response-read failures: callers record provider failures
// only for the latter.
type BufferedLegBuildError struct{ Err error }

func (e *BufferedLegBuildError) Error() string { return e.Err.Error() }
func (e *BufferedLegBuildError) Unwrap() error { return e.Err }

// Do executes the round-trip. A transport/read error is returned as err — the
// caller classifies caller-side cancellation (ctx.Err()) vs provider failure.
// status is the last received upstream status (0 when no upstream response
// was ever received), so a retry that fails on the wire still reports the
// status that triggered the retry. Request-build/auth failures are returned
// as *BufferedLegBuildError (auth failures wrapped as "auth: %w" inside).
// A fast-fail connection error from the send is redispatched once on the same
// target before it is returned, like Executor: a redispatch that succeeds
// never reaches the caller as a failure.
func (leg BufferedLeg) Do(ctx context.Context, body []byte) (status int, respBody []byte, err error) {
	if leg.Client == nil {
		return 0, nil, errors.New("targetexec.BufferedLeg: nil Client")
	}
	impl := leg.Plan.Provider()
	if impl == nil {
		return 0, nil, fmt.Errorf("targetexec.BufferedLeg: no runtime provider implementation for %s", leg.Plan.Target().Provider)
	}
	maxBody := leg.MaxBody
	if maxBody <= 0 {
		maxBody = defaultBufferedLegMaxBody
	}
	var (
		req           *http.Request
		resp          *http.Response
		refreshedAuth bool
		strippedParam bool
		retriedConn   bool
	)
	// Same one-shot retry policies as the normal target pipeline: apply learned
	// param blocks before every send, refresh auth once on 401, learn/strip one
	// newly reported top-level parameter on 400, redispatch once on a fast-fail
	// connection error. URL build, provider rewrite and param-block application
	// re-run every iteration against the CURRENT body (a strip retry reshapes
	// what the next send rewrites).
	for {
		targetURL := strings.TrimRight(leg.Plan.BaseURL(), "/") + leg.Plan.UpstreamPath()
		targetURL, body = impl.RewriteRequest(targetURL, body, leg.Plan.UpstreamPath())
		if leg.ApplyParamBlock != nil {
			body = leg.ApplyParamBlock(body)
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			return status, nil, &BufferedLegBuildError{Err: err}
		}
		req.Header.Set("content-type", "application/json")
		if err := impl.AuthHeaders(req); err != nil {
			return status, nil, &BufferedLegBuildError{Err: fmt.Errorf("auth: %w", err)}
		}
		if err := leg.Plan.ApplyConfiguredHeaders(req.Header); err != nil {
			return status, nil, &BufferedLegBuildError{Err: fmt.Errorf("headers: %w", err)}
		}
		impl.ExtraHeaders(req, body, leg.SessionID, leg.Plan.UpstreamPath())

		resp, err = leg.Client.Do(req)
		if err != nil {
			// Fast-fail connection error (EOF/reset/refused/GOAWAY — the error
			// kind decides, however long the first byte was awaited): one
			// same-target redispatch on a fresh connection
			// before the caller counts the failure — Executor's rule
			// (IsFastFailConnError). An external-path hiccup is not a dead
			// provider, and no response bytes exist to duplicate. The redispatch
			// is its own one-shot slot, reported through OnRedispatch. A
			// canceled caller abandoned the leg and is never retried; timeouts
			// are not fast-fail; and a body that breaks mid-read below belongs
			// to a request the upstream already took, so it is never
			// redispatched either.
			if !retriedConn && ctx.Err() == nil && IsFastFailConnError(err) {
				retriedConn = true
				if leg.OnRedispatch != nil {
					leg.OnRedispatch(err)
				}
				continue
			}
			return status, nil, err
		}
		status = resp.StatusCode
		respBody, err = io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		if err != nil {
			return status, nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && !refreshedAuth {
			refreshedAuth = true
			if refreshErr := impl.Refresh(); refreshErr == nil {
				continue
			}
		}
		if resp.StatusCode == http.StatusBadRequest && !strippedParam {
			// The same single classification entry as the executor's: the
			// vendor's translator first, then the common rules.
			translation := ClassifyFailure(impl, UpstreamReply{Status: resp.StatusCode, Header: resp.Header, Body: respBody})
			if translation.Fault == FaultUnsupportedParam {
				param := translation.Param
				if leg.LearnParamBlock != nil {
					leg.LearnParamBlock(param)
				}
				if stripped, changed := StripTopLevelParam(body, param); changed {
					body = stripped
					strippedParam = true
					if leg.OnStripParam != nil {
						leg.OnStripParam(param)
					}
					continue
				}
			}
		}
		break
	}
	if leg.Capture != nil {
		*leg.Capture = BufferedLegExchange{Request: req, Response: resp, SentBody: body}
	}
	return status, respBody, nil
}
