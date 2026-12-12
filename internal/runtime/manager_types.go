package runtime

import (
	"strings"
	"time"

	"model-proxy/internal/provider"
)

// RateLimitKind classifies what an upstream 429 says is exhausted.
type RateLimitKind int

const (
	Transient RateLimitKind = iota
	Quota
	Daily
)

// Descriptive aliases are useful at call sites that already use quota as a
// noun. The short names above are the canonical persisted categories.
const (
	RateLimitTransient = Transient
	RateLimitQuota     = Quota
	RateLimitDaily     = Daily
)

func (k RateLimitKind) String() string {
	switch k {
	case Quota:
		return "quota"
	case Daily:
		return "daily"
	default:
		return "transient"
	}
}

// ParseRateLimitKind parses the persisted category. Unknown and legacy values
// conservatively retain the historical transient behavior.
func ParseRateLimitKind(s string) RateLimitKind {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "quota":
		return Quota
	case "daily":
		return Daily
	default:
		return Transient
	}
}

// Sticky records where a route or session is parked and when it was selected.
type Sticky struct {
	Provider string    `json:"provider"`
	Since    time.Time `json:"since"`
}

// stickySep joins the session key and route in one sticky-map key. It can
// appear in neither half: session keys pass protocol.HeaderSessionID
// (printable ASCII, ≤256), route keys are config-defined model names.
const stickySep = "\x1f"

// StickyKey derives the sticky-map key for one (session, route) pair. A
// session's binding is recorded PER ROUTE: switching models mid-session
// starts an independent binding instead of dragging the account chosen for
// the previous model (the binding is recorded against the model the caller
// requested — same granularity as latchKey/repeat_turn). Sessionless traffic
// parks on the bare route key.
func StickyKey(sessionKey, exposed string) string {
	if sessionKey == "" {
		return exposed
	}
	return sessionKey + stickySep + exposed
}

// Schedule decision sources (ScheduleResult.Source): which engine made the
// ordering decision, threaded to the request log as `schedule.source` so a
// route's behavior stays explainable after the fact. When several could
// claim it, the dominant one wins: force > pin > sticky > strategy engine.
const (
	// ScheduleSourceQuota: the default tier→priority→surplus ranking picked
	// (fresh binding, dwell expiry, or margin switch).
	ScheduleSourceQuota = "quota"
	// ScheduleSourceSticky: an existing (session, route) binding held (dwell
	// window, or the best's advantage stayed sub-margin).
	ScheduleSourceSticky = "sticky"
	// ScheduleSourcePin: an operator pin narrowed the chain.
	ScheduleSourcePin = "pin"
	// ScheduleSourceLoadBalance: the load_balance rotation assigned a slot.
	ScheduleSourceLoadBalance = "load_balance"
	// ScheduleSourceForce: a force-provider override (header/prefix/query)
	// collapsed the chain to one provider. Set by the forward layer, which
	// owns that narrowing — the scheduler only sees the narrowed targets.
	ScheduleSourceForce = "force"
)

// Pin is an in-memory hard route constraint. A zero ExpiresAt never expires.
type Pin struct {
	Provider  string    `json:"provider"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

func (p Pin) Active(now time.Time) bool {
	return p.ExpiresAt.IsZero() || now.Before(p.ExpiresAt)
}

func (p Pin) ExpiresLabel(now time.Time) string {
	if p.ExpiresAt.IsZero() {
		return ""
	}
	d := p.ExpiresAt.Sub(now)
	if d <= 0 {
		return "expired"
	}
	return "expires in " + d.Round(time.Second).String()
}

// ModelKey scopes model failures and learned parameter incompatibilities to one
// provider/model pair.
type ModelKey struct {
	Provider string
	Model    string
}

// PersistedHealth is the on-disk representation of one provider's frozen
// runtime state. Its JSON shape intentionally matches the legacy root type.
type PersistedHealth struct {
	RateLimitedUntil time.Time            `json:"rate_limited_until,omitempty"`
	RateLimitKind    string               `json:"rate_limit_kind,omitempty"`
	CircuitOpenUntil time.Time            `json:"circuit_open_until,omitempty"`
	Frozen           bool                 `json:"frozen,omitempty"`
	ModelLocks       map[string]time.Time `json:"model_locks,omitempty"`
}

// PersistSnapshot is an atomic, detached view suitable for durable encoding.
type PersistSnapshot struct {
	Generation uint64
	Quotas     map[string]*provider.QuotaSnapshot
	Sticky     map[string]Sticky
	Health     map[string]PersistedHealth
}

// ProviderStatus is the detached dashboard state of one provider.
type ProviderStatus struct {
	ConsecutiveFailures int
	CircuitState        string
	Available           bool
	CircuitOpenUntil    time.Time
	RateLimitedUntil    time.Time
	RateLimitKind       RateLimitKind
	HalfOpenInFlight    bool
	Frozen              bool
	// Inflight is the number of requests the proxy is running against the
	// account; ConcurrencyCap its learned simultaneous-request limit (0 =
	// none learned), Stated when the upstream itself named it (see
	// ConcurrencyStatus). Availability above is HEALTH: an account at its
	// concurrency cap is busy, not down.
	Inflight          int
	ConcurrencyCap    int
	ConcurrencyStated bool
}

// ModelLockStatus is the detached dashboard state of one model lock.
type ModelLockStatus struct {
	Provider    string
	Model       string
	Failures    int
	LockedUntil time.Time
}

// CredentialDenial is one account's credential failure proven on the
// forwarding path (an upstream 401 after refresh, an account-disablement
// code, a lapsed plan subscription). Class uses the credential vocabulary the
// quota-sync errors are classified into ("auth", "account-disabled",
// "plan-inactive"); Err is the bounded upstream evidence; Since is the first
// observation of the current dead episode. See Manager.RecordCredentialDenial.
type CredentialDenial struct {
	Class string
	Err   string
	Since time.Time
}

// DashboardSnapshot is an atomic, detached view for status presentation.
type DashboardSnapshot struct {
	Generation uint64
	Providers  map[string]ProviderStatus
	ModelLocks map[string][]ModelLockStatus
	Sticky     map[string]Sticky
	Pins       map[string]Pin
	Quotas     map[string]*provider.QuotaSnapshot
	// CredentialDenials carries the forwarding-path credential failures (see
	// CredentialDenial) keyed by runtime provider key.
	CredentialDenials map[string]CredentialDenial
	capturedAt        time.Time
	spread            map[string]uint64
	// rr carries the load_balance per-route round-robin counters into the
	// read-only PreviewOrder path (same detachment discipline as spread).
	rr map[string]uint64
	// disabled carries the operator disabled-model override into the
	// read-only PreviewOrder path (same detachment discipline as spread).
	disabled disabledModelSet
}

// Target contains immutable config-derived scheduling inputs. Quota-derived
// billing and surplus deliberately do not cross the Manager boundary: they are
// projected from the Manager-owned quota snapshot in the same critical section
// that reads health, pin, sticky, model locks, and spread.
type Target struct {
	Provider       string
	Parent         string
	Model          string
	Priority       int
	PeakMultiplier float64
	// Billing is the config-DECLARED class (an explicit `billing:` label
	// only; BillingUnknown = undeclared). It never overrides a measured
	// snapshot — it fills the tier gap when no fresh measurement exists, so
	// an unmeasured but declared plan/payg ranks with its real class instead
	// of a middling "unknown" tier. Facts.Billing (the display/measurement
	// view) stays measured-only.
	Billing provider.BillingClass
}

type ScheduleInput struct {
	Exposed    string
	SessionKey string
	Targets    []Target
	RouteKeys  map[string]bool
	Dwell      time.Duration
	// DwellForRoute resolves the idle horizon of one (session, route) binding
	// from the route part of its key — the route's own strategy decides it
	// (load_balance parks longer than quota's soft re-evaluation window). Nil
	// means every binding follows Dwell. Only the idle sweep consults it: the
	// sweep runs over ALL bindings, not just the scheduled route's.
	DwellForRoute func(exposed string) time.Duration
	SwitchMargin  float64
	Now           time.Time
	QuotaMaxAge   time.Duration
	// Strategy selects the ordering policy (the route's inline `strategy:`,
	// threaded by the app scheduling adapter): the empty string and
	// configdomain.RouteStrategyQuota keep the quota ranking (tier →
	// priority → surplus score, session sticky);
	// configdomain.RouteStrategyLoadBalance rotates evenly over the available
	// targets (per-route round-robin — sessions park on their assigned slot
	// with the same sliding-dwell sticky mechanics, sessionless requests
	// rotate per request). Pin narrowing, disabled-model filtering and
	// availability gating apply identically under both strategies.
	Strategy   string
	Commit     bool
	Generation uint64
	// IgnorePins renders the schedule as if no operator pin existed. Only
	// meaningful for read-only previews (Commit=false): the dashboard overlays
	// the pin on the DEFAULT chain instead of showing the pin-narrowed chain,
	// so operators can see what the pin overrides.
	IgnorePins bool
	// IgnoreSticky opts this one request out of session affinity (the
	// x-mp-sticky: off override): an existing binding is read as absent (the
	// engine picks fresh) and no binding is written or refreshed — the old
	// entry is left to the dwell sweep. Pins and availability gating are
	// unaffected.
	IgnoreSticky bool
}

// ScheduleFacts is the quota projection used for one input target. Facts stays
// aligned with ScheduleInput.Targets, allowing a dashboard preview to render
// the exact billing/surplus values used by its ordering decision.
type ScheduleFacts struct {
	Billing provider.BillingClass
	Surplus float64
}

type ScheduleResult struct {
	Order          []int
	StickyProvider string
	Facts          []ScheduleFacts
	// Source names the engine that produced Order[0] (see the
	// ScheduleSource* constants). Empty when no target was schedulable.
	Source string
}
