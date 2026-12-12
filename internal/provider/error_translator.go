package provider

import (
	"encoding/json"
	"model-proxy/internal/upstreamproxy"
	"net/http"
	"strings"
	"time"
)

// Error translation is the seam between an upstream's error dialect and the
// forward path's failure policy. The policy — how long a rate-limited account
// cools down, when a circuit opens and releases, which denials fail over and
// which never count against the account — is written once, in the common
// layer (internal/provider + internal/forward), and speaks only in the common faults below.
// HOW a given vendor spells one of those faults is that vendor's knowledge
// and lives in its implementation: a provider whose upstream answers a common
// fault in its own wording embeds an ErrorTranslator and maps the answer
// here. Nothing else moves: the policy never reads vendor wording, and a
// vendor's translator never decides policy.

// UpstreamReply is the evidence of one upstream answer: the status the
// upstream answered, the response headers and a bounded body excerpt. It is
// read-only — the body slice belongs to the forward path.
type UpstreamReply struct {
	Status int
	Header http.Header
	Body   []byte
}

// Fault is what an upstream answer MEANS to the forward path, independent of
// how the vendor spelled it. Every policy in the common layer is keyed by one
// of these; adding a fault means adding its policy there, once.
type Fault uint8

const (
	// FaultNone: the answer carries no recognized meaning; the forward path
	// falls back to the bare status semantics.
	FaultNone Fault = iota
	// FaultRateLimited: an account budget is spent or a limit is hit. Handled
	// as 429: cooldown + failover, released by the cooldown's own horizon.
	FaultRateLimited
	// FaultAccountDenied: the ACCOUNT is refused — a credential that survives
	// its refresh, a disabled account, a lapsed plan. Handled as an exhausted
	// 401: credential-denial accounting + failover on the auth circuit, never
	// passed through, not even on the last candidate.
	FaultAccountDenied
	// FaultModelDenied: the model is unknown on, or not permitted to, this
	// account. Handled as 404: locks (provider, model) and fails over.
	FaultModelDenied
	// FaultContextOverflow: the request exceeds the model's context; retried
	// on larger-context targets.
	FaultContextOverflow
	// FaultDeveloperRole: the chat dialect rejects the developer role;
	// renamed to system, retried once.
	FaultDeveloperRole
	// FaultThinkingAdaptive: the anthropic dialect demands adaptive thinking
	// over budget-based thinking; rewritten, retried once.
	FaultThinkingAdaptive
	// FaultContentRefusal: the upstream refused the CONTENT. Fails over (a
	// sibling with a different policy may serve it) but never counts against
	// the account: no circuit tick, no failure metric, no cooldown.
	FaultContentRefusal
	// FaultGatewayRefused: an edge/WAF refused the network path, not the key
	// and not the account. Fails over and counts on the gateway-refusal
	// streak only.
	FaultGatewayRefused
)

// LimitKind names which budget a rate-limited answer says is spent. The wire
// values are the rate-limit kinds runtime state persists (quota_state.json).
type LimitKind string

const (
	LimitTransient   LimitKind = "transient"
	LimitQuota       LimitKind = "quota"
	LimitDaily       LimitKind = "daily"
	LimitConcurrency LimitKind = "concurrency"
)

// DenialKind names which account-scoped credential failure an account denial
// is. The wire values are the credential classes the status surfaces speak
// (runtime credential_alerts), so adding a kind means teaching the Web UI
// its wording.
type DenialKind string

const (
	DenialAuth            DenialKind = "auth"
	DenialAccountDisabled DenialKind = "account-disabled"
	DenialPlanInactive    DenialKind = "plan-inactive"
)

// Translation is what one upstream answer means, in the common vocabulary.
// Only the fields of its Fault are read.
type Translation struct {
	Fault Fault
	// Limit is the spent budget of a FaultRateLimited answer: an empty value
	// leaves the kind to the common rules (the bare status semantics, the
	// Retry-After header, the generic reset-hint grammar).
	Limit LimitKind
	// ConcurrencyLimit is the simultaneous-request limit the upstream stated
	// on a FaultRateLimited answer with Limit LimitConcurrency; 0 = it stated
	// none and the account's in-flight count infers it.
	ConcurrencyLimit int
	// ResetAt is the recovery moment the upstream stated for a
	// FaultRateLimited answer; zero = none stated.
	ResetAt time.Time
	// Denial is the account-scoped class of a FaultAccountDenied answer; an
	// empty value reads as DenialAuth.
	Denial DenialKind
}

// ErrorTranslator is the optional seam a provider implements when its
// upstream spells a common fault in a vendor-specific way. The implementation
// belongs to the provider: it reads only this vendor's dialect, is pure (no
// I/O, no state) and decides nothing about policy.
type ErrorTranslator interface {
	// TranslateError maps one answer of THIS provider's upstream to the
	// common fault it means. ok=false says the answer carries none of this
	// vendor's evidence — the common rules then apply to it unchanged.
	TranslateError(reply UpstreamReply) (translation Translation, ok bool)
}

// ModelProbeClassifier is the probe-only classification seam for upstream
// evidence that must not change forward failure policy. A provider can use it
// for model-callability facts that are more specific than its ErrorTranslator
// (for example a gateway saying it has no backend for a model). Other answers
// fall through to ClassifyFailure.
type ModelProbeClassifier interface {
	ClassifyModelProbe(reply UpstreamReply) (translation Translation, ok bool)
}

// errorEnvelope is the de-facto error body shape shared by the
// OpenAI-compatible and Anthropic-style API families ({"error":{"code",
// "message","type"}}), plus the flattened retcode/message form gateways
// answer with. Vendor translators read their wording through it instead of
// each keeping its own decode.
type errorEnvelope struct {
	Error struct {
		// Code is spelled as a string by most upstreams and as the HTTP
		// status number by some, so it is read untyped and compared as text.
		Code     any    `json:"code"`
		Message  string `json:"message"`
		Type     string `json:"type"`
		Metadata struct {
			LimitSource string `json:"limit_source"`
		} `json:"metadata"`
	} `json:"error"`
	Retcode *int   `json:"retcode"`
	Message string `json:"message"`
}

// parseErrorEnvelope decodes an error envelope; ok=false for a body that is
// not a JSON object.
func parseErrorEnvelope(body []byte) (errorEnvelope, bool) {
	var envelope errorEnvelope
	if json.Unmarshal(body, &envelope) != nil {
		return errorEnvelope{}, false
	}
	return envelope, true
}

// The three status gates below are the common half of a vendor's translation:
// they say which statuses an answer of a given KIND arrives on, so a vendor
// translator supplies only the wording and the same words on another status
// keep that status's meaning.

// budgetDeniedStatus reports whether status is one an upstream answers when
// it refuses a request because a budget is spent (429, 402, 403) — the
// statuses the rate-limit policy reads. Budget wording on a 5xx belongs to
// the 5xx.
func budgetDeniedStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusPaymentRequired || status == http.StatusForbidden
}

// modelDeniedStatus reports whether status is one an upstream answers when it
// refuses THIS model (400, 403) rather than when the route itself is missing
// (404, which the common rules read by status alone).
func modelDeniedStatus(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusForbidden
}

// requestShapeStatus reports whether status is one an upstream answers when
// it rejects the SHAPE of a request (400; serde-strict dialects answer 422)
// — the statuses the learn-and-retry lessons read.
func requestShapeStatus(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnprocessableEntity
}

// budgetWording is the shared half of a vendor's spent-budget translation: on
// a budget-refused status (budgetDeniedStatus), it reports whether the
// answer's own envelope message carries one of the vendor's wordings and
// names the spent budget a quota. Evidence is the envelope's message alone —
// a nested field, a body of another shape or another status says nothing.
func budgetWording(reply UpstreamReply, wordings ...string) (Translation, bool) {
	if !budgetDeniedStatus(reply.Status) {
		return Translation{}, false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return Translation{}, false
	}
	message := strings.ToLower(envelope.Message + " " + envelope.Error.Message)
	for _, wording := range wordings {
		if strings.Contains(message, wording) {
			return Translation{Fault: FaultRateLimited, Limit: LimitQuota}, true
		}
	}
	return Translation{}, false
}

// ProxyUnreachableText reports whether an error string — the text form,
// which is all quota snapshots keep — failed because its outbound proxy
// could not be dialed. Such a failure says nothing about the credential (the
// request never left the machine), yet its text can contain "auth" in the
// URL it tried to reach (e.g. an auth subdomain), so credential
// classifiers must read this BEFORE their keywords: a stopped local proxy
// otherwise raises the re-login banner for a healthy credential.
func ProxyUnreachableText(errStr string) bool {
	_, ok := upstreamproxy.ParseUnreachable(errStr)
	return ok
}

// unreachableProxyHint is the one-line fix for a fetch that died dialing the
// proxy, "" for any other failure. name is the provider the `provider set`
// command takes.
func unreachableProxyHint(err error, name string) string {
	u, ok := upstreamproxy.AsUnreachable(err)
	if !ok {
		return ""
	}
	return u.Describe() + " — fix: model-proxy provider set " + name + " --proxy-url <URL|off|inherit>"
}
