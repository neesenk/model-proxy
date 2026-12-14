package provider

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"time"
)

// BillingClass tiers providers for scheduling: plan providers are ranked by
// remaining quota, unknown ones by priority, pay-as-you-go is strict last resort.
type BillingClass int

const (
	BillingUnknown BillingClass = iota // can't measure (no AK/SK, not logged in, poll failed, stale)
	BillingPlan                        // Coding/Agent Plan: windowed quotas
	BillingPayG                        // pay-as-you-go: strict last-resort
)

// QuotaDetail is one line of a per-window breakdown (per-model tokens, per-tool time).
type QuotaDetail struct {
	Label string
	Used  float64
}

// QuotaWindow is one normalized quota window (5h / weekly / monthly / spend / balance).
type QuotaWindow struct {
	Label        string // "5h tokens", "Weekly tokens", "Monthly time", "Spend", "Balance"
	Kind         string // "tokens" | "time" | "money"
	Used         float64
	Total        float64
	RemainingPct float64 // 0..1; -1 if unmeasured (e.g. balance-only)
	ResetsAt     time.Time
	Details      []QuotaDetail
	DetailLabel  string // breakdown header for display ("By model", "By MCP tool"); "" omits
	// Scheduling markers, set by the provider parser:
	Ultimate bool          // total-budget window — scheduling base + pace source
	Short    bool          // immediate rate-cap window — peak-burn numerator
	Duration time.Duration // nominal reset cycle (5h / 24h / 7d / 30d) for pace (f_left)
}

// QuotaSnapshot is the normalized, polled quota for one provider. It carries
// enough detail for both scheduling (Billing, RemainingPct) and the `usage`
// display (Account, Plan, Level, Windows, Notes).
type QuotaSnapshot struct {
	Billing      BillingClass
	RemainingPct float64 // ultimate (total-budget) window remaining; -1 if unknown
	// Allowed is the upstream's explicit call-eligibility verdict.
	// nil means not reported; false is a measured denial; true does not
	// override an exhausted window.
	Allowed *bool
	Account string
	Plan    string
	Level   string
	Windows []QuotaWindow
	Notes   []string // provider-specific status lines for display
	AsOf    time.Time
	Err     string
	// ExhaustionEta is the predicted ultimate-window exhaustion time, derived
	// from the burn rate (Δused/Δt) between the previous and this snapshot —
	// see EstimateExhaustionEta. Zero when there is no valid prediction (first
	// snapshot, flat/decreasing usage, or a poll gap > 3×poll_interval).
	// Display-only: scheduling never reads it, and it is not persisted.
	ExhaustionEta time.Time
	// UsageFrom is the current billing period's start (UsageWindow's derived
	// ResetsAt−Duration), set by the admin Dashboard projection at request
	// time so consumers can align usage queries with the quota window without
	// re-deriving the reset cycle. Zero when not resolvable (not a measured
	// plan, poll error, no usable ultimate reset/cycle). Runtime state never
	// sets it; scheduling and persistence never read it.
	UsageFrom time.Time
}

// Surplus is the scheduling pace-score derived from this snapshot:
//
//	remaining = ultimate.remaining − short.remaining × (short.total / ultimate.total) × (peakMult − 1)
//	fLeft     = clamp((ultimate.reset − now) / ultimate.duration, 0, 1)   // window time-left fraction
//	surplus   = remaining − fLeft
//
// surplus > 0: under pace (budget would be wasted at reset → prioritize);
// surplus < 0: over pace (will exhaust before reset → avoid); surplus ≈ 0: on
// pace. Higher surplus sorts first. Returns 0 (neutral) when the snapshot isn't
// a measured plan, or the ultimate window's reset cycle is unknown.
func (s *QuotaSnapshot) Surplus(now time.Time, peakMult float64) float64 {
	if s == nil || s.Billing != BillingPlan || s.RemainingPct < 0 {
		return 0
	}
	var ult *QuotaWindow
	var shorts []QuotaWindow
	for i := range s.Windows {
		if s.Windows[i].Ultimate {
			ult = &s.Windows[i]
		} else if s.Windows[i].Short {
			shorts = append(shorts, s.Windows[i])
		}
	}
	if ult == nil || ult.RemainingPct < 0 || ult.Duration <= 0 || ult.ResetsAt.IsZero() {
		return 0
	}
	remaining := ult.RemainingPct
	if peakMult > 1 && ult.Total > 0 {
		// Peak burns each short rate-cap window's remaining, scaled to the total
		// budget. Multiple shorts sum (independent rate caps); windows that are
		// neither Ultimate nor Short (e.g. volcengine daily/weekly intermediates)
		// are ignored.
		for _, sh := range shorts {
			if sh.RemainingPct >= 0 && sh.Total > 0 {
				remaining -= sh.RemainingPct * (sh.Total / ult.Total) * (peakMult - 1)
			}
		}
	}
	fLeft := ult.ResetsAt.Sub(now).Seconds() / ult.Duration.Seconds()
	if fLeft < 0 {
		fLeft = 0
	} else if fLeft > 1 {
		fLeft = 1
	}
	return remaining - fLeft
}

// remainingRatio normalizes one quota fraction (remaining/limit) with the
// fail-closed semantics every provider parser shares: limit <= 0 is unmeasured
// (-1); absurd upstream magnitudes that overflow the fraction to ±Inf/NaN read
// as unmeasured (-1), never a +Inf scheduling base; a negative remaining clamps
// to 0 (over-quota = exhausted, not a negative that would read "unmeasured").
// Volcengine's fuzz seed (Quota 1e308 / Used -1e308) is the reference case.
func remainingRatio(remaining, limit float64) float64 {
	if limit <= 0 {
		return -1
	}
	rem := remaining / limit
	if math.IsNaN(rem) || math.IsInf(rem, 0) {
		return -1
	}
	if rem < 0 {
		return 0
	}
	return rem
}

// UsageWindow returns the start of the CURRENT billing period: the ultimate
// window's last reset (ResetsAt − Duration). It reads the same ultimate
// window Surplus/fLeft pace against — Duration is the nominal reset cycle
// the provider parsers set (5h/24h/7d/30d), so 7d and 30d plans resolve
// distinctly — giving usage views (Web accounts tab) one authoritative way
// to align their query window with the quota window instead of all-time
// counters. ok is false when the snapshot is not a measured plan account,
// carries a poll error, has no usable ultimate reset/cycle, or the derived
// start is not in the past (broken poll data, e.g. a reset >1 cycle out).
func (s *QuotaSnapshot) UsageWindow(now time.Time) (time.Time, bool) {
	if s == nil || s.Billing != BillingPlan || s.Err != "" {
		return time.Time{}, false
	}
	var ult *QuotaWindow
	for i := range s.Windows {
		if s.Windows[i].Ultimate {
			ult = &s.Windows[i]
			break
		}
	}
	if ult == nil || ult.ResetsAt.IsZero() || ult.Duration <= 0 {
		return time.Time{}, false
	}
	from := ult.ResetsAt.Add(-ult.Duration)
	if !from.Before(now) {
		return time.Time{}, false
	}
	return from, true
}

// Provider encapsulates all behavior for an upstream backend: auth, request
// rewriting, logout, usage queries, and model listing. Each provider
// implementation registers itself via Register() in init().
//
// Login is NOT on this interface: the interactive login flow (SSO / OAuth /
// stdin) is CLI/IO orchestration owned by main's `login` command (cmdLogin ->
// run*), which never goes through a provider instance.
//
// Conventions for UsagePrinter (optional interface, invoked via PrintUsage):
// the display method MUST print "Provider: <name>" as the FIRST line, so
// `usage` (no provider arg) produces consistent output across all providers.
// Other fields (Account, Plan, quota bars, etc.) follow.
type Provider interface {
	AuthHeaders(req *http.Request) error
	Refresh() error
	RewriteRequest(targetURL string, body []byte, path string) (string, []byte)
	FetchModels(ctx context.Context) ([]string, error)
	Quota() (*QuotaSnapshot, error)

	// ProbeRequest returns the minimal request pieces to probe whether `modelID`
	// is callable on this provider's own endpoint - used by `models refresh`'s
	// endpoint probe. The caller selects the base URL by protocol (anthropic vs
	// openai) and appends Path. Embed baseProbe for the default (OpenAI
	// /chat/completions + a minimal body); override for providers whose probe
	// path/body differ (codex /responses, aqp /v1/messages).
	ProbeRequest(modelID string) ProbeRequest

	// ExtraHeaders sets provider-specific headers that EVERY upstream request
	// needs (forward + probe paths) - e.g. aqp's anthropic-version +
	// x-compass-request-id. body is the FINAL upstream request body (after
	// conversion, provider rewrite and learned param blocks) and is READ-ONLY
	// here. sessionID is the client session id the forward path resolved ONCE
	// from the ORIGINAL request (header allowlist, then the spec-defined body
	// fields — see protocol.SessionIDFromBody): providers whose upstream keys
	// session affinity off those body fields (OpenAI prompt_cache_key,
	// Anthropic metadata.user_id, Codex client_metadata.session_id) must
	// prefer sessionID over re-deriving the identity from body, because a
	// cross-protocol conversion may rewrite or drop the original field
	// (a→r even injects a hashed prompt_cache_key). sessionID is empty on
	// paths with no client session (probes, internal legs). Default
	// (baseProbe) is a no-op. Called after AuthHeaders + prov.Headers so
	// providers can layer on top.
	ExtraHeaders(req *http.Request, body []byte, sessionID string, path string)

	// FilterModelIDs applies provider-specific static policy filters (regex
	// rules) to a candidate model-id list, returning (kept, dropped). This is
	// the "policy" pass in `models refresh` (before the endpoint probe). Default
	// (baseProbe) passes through; volcengine overrides to drop *-latest /
	// doubao-seed-1-* / lite / mini.
	FilterModelIDs(ids []string) (kept, dropped []string)
}

// ProbeRequest is the minimal request pieces for probing one model's
// callability on a provider's endpoint. The caller builds base+Path, sets
// Content-Type/Content-Length/Accept, calls AuthHeaders + ExtraHeaders, then Do.
type ProbeRequest struct {
	Method string // http.Method (default POST)
	Path   string // path relative to the selected base URL, e.g. "/chat/completions"
	Body   []byte // minimal request body for this provider's chat shape
}

// AuthReadyProvider is the optional routing-eligibility seam: providers
// whose auth REQUIRES a stored credential implement it to report whether
// the credential exists right now. expandTarget drops a built provider
// whose AuthReady is false from the EFFECTIVE routing table (schedule
// chains, /v1/models, forward) — "无凭据的 provider 不进调度链"（README）；
// adding the account and reloading rebuilds the table. Providers WITHOUT
// the marker (static: credential-free by design) are routable whenever
// built. Consulted at build/reload time only, never on the request hot
// path — AuthReady may do file I/O.
type AuthReadyProvider interface {
	AuthReady() bool
}

// KeyRefresher is the opt-in interface for providers whose minted credential
// has a TTL (aqp): the proxy's lifecycle loop calls RefreshKeyIfDue on every
// beat, so a due key is replaced off the request path. Only a minted
// credential implements it — never a static API key or refresh-token OAuth.
type KeyRefresher interface {
	// RefreshKeyIfDue mints when the cached key has reached its TTL (or when
	// there is none yet) and reports whether a key was minted. A due key
	// keeps serving until the mint succeeds; a failed mint is returned (and
	// negative-cached by the implementer). It ends as soon as ctx does.
	RefreshKeyIfDue(ctx context.Context) (bool, error)
	// KeyTTL is how long a minted key is used before the next refresh is
	// due — the effective value, default included.
	KeyTTL() time.Duration
}

// KeyAdopter is the opt-in interface for providers that mint their credential
// (KeyRefresher): a reload rebuilds every provider, and the rebuilt instance
// would hold no key — the next request minted on the request path (every
// other request of the provider queued behind that mint), or the refresh loop
// re-minted at its next beat, hours before the key's TTL (2026-12-14: the key
// was refreshed at boot 10:24:16 and again 12:24:15, thirteen seconds after a
// provider.json save). AdoptKeyFrom hands the rebuilt provider the one it
// replaces and reports whether a key was carried over — only when nothing
// about the mint changed, by the implementer's own rule.
type KeyAdopter interface {
	AdoptKeyFrom(prev Provider) bool
}

// Config is the provider-level config data passed to constructors.
type Config struct {
	ProviderID    string
	ProviderName  string // the config top-level key (for display "Provider: <name>")
	OpenAIBaseURL string
	// DecisionsBaseURL is the decisions-protocol upstream base (typesafe).
	// Empty = the openai base serves decisions too (OpenRouter fallback).
	DecisionsBaseURL string
	Headers          map[string]string
	UsageURL         string
	// ProxyURL is this provider's own upstream-proxy override
	// (providers.<name>.proxy_url). It governs the provider's
	// ACCOUNT-MAINTENANCE calls here (usage/quota/mint/models fetches) in
	// addition to the forward path (which resolves it separately in
	// internal/app proxy_transport.go) — a provider only reachable via its
	// proxy (codex via mihomo under a global `proxy: off`) must not have its
	// maintenance calls silently forced onto the global chain. Empty = the
	// automatic chain (config global → env → system → direct).
	ProxyURL string

	// ClientVersion is the codex /models client_version query param, resolved
	// by the main package (config > codex CLI > ~/.codex cache > constant) and
	// passed in via buildOne. Unused by other providers.
	ClientVersion string

	// BoundAPIKey binds an in-memory API key for apikey providers (zhipu,
	// deepseek, volcengine) when unrolled from a credential-pool entry. When
	// non-empty, the constructor builds an ApiKeyBase bound to this key (file
	// reads/writes skipped) — this is the FORWARD path binding (AuthHeaders
	// reads the key via the embedded ApiKeyBase, NOT via Auth). Empty = legacy
	// file-backed behavior.
	BoundAPIKey string

	// OAuthStore binds a per-account OAuth credential seam (pooled aqp/codex
	// virtuals): token/cookie reads and refresh write-backs go to the account's
	// OWN pool slot under the pool's cross-process lock.
	OAuthStore OAuthBlobStore
	AqpMintURL string // aqp: the api_key/get_or_generate endpoint
	// AqpKeyTTL is how long aqp uses a minted key before a refresh is due
	// (providers.<name>.aqp_key_ttl). Zero = DefaultAqpKeyTTL.
	AqpKeyTTL time.Duration

	// Volcengine signing keys for GetAFPUsage (the Agent Plan quota endpoint,
	// V4-signed, needs AK/SK not the Bearer chat key). Bound per virtual from
	// the credential pool's cred entry in buildOne. Empty = not configured.
	AccessKey string
	SecretKey string

	// AqpBaseURL overrides the aqp (compass) backend base URL for the
	// monthly_usage quota fetch (AqpProvider.Quota/Usage). Empty -> AqpBase
	// (production). Tests point it at an httptest mock.
	AqpBaseURL string

	// Models is the config model-id list, used by the usage display's fallback
	// (listConfigModels) when a provider can't fetch a structured quota
	// (e.g. volcengine without AK/SK).
	Models []string

	// Callbacks: main wires volcengine's V4-signed FetchModels here. The aqp
	// monthly_usage fetch is provider-owned (AqpProvider.fetchMonthlyUsage reads
	// the SSO-cookie store + POSTs directly, like the other providers). The
	// interactive login flow is NOT a callback - cmdLogin calls the run* flows
	// directly. Logout is provider-owned (file removal) since Phase 5.
	FetchModelsFn func(context.Context) ([]string, error) // for FetchModels (volcengine: V4-signed OpenAPI)

	// Auth is an optional auth-injector override (TEST SEAM): when set, the aqp/
	// codex constructors use it instead of building their real AqpKeyProvider /
	// CodexOAuthProvider. Production (buildOne) leaves it nil so the real
	// provider-owned auth is used; forward-path integration tests set a fake.
	Auth authInjector
}

// authOrDefault returns the cfg.Auth override when set (test seam), else the
// real provider-owned auth injector passed in.
func (c *Config) authOrDefault(real authInjector) authInjector {
	if c.Auth != nil {
		return c.Auth
	}
	return real
}

// Constructor builds a Provider instance from config.
type Constructor func(cfg *Config, providerName string) (Provider, error)

var registry = map[string]Constructor{}

func Register(providerID string, fn Constructor) {
	registry[providerID] = fn
}

// IsRegistered reports whether providerID has a registered implementation.
// Callers offering a choice of built-in providers (e.g. `config init`'s guided
// setup) use this to skip template entries with no real backend.
func IsRegistered(providerID string) bool {
	_, ok := registry[providerID]
	return ok
}

// New constructs a Provider from config. The main package must set cfg.Auth
// and the callback functions before calling New.
func New(cfg *Config, providerName string) (Provider, error) {
	fn, ok := registry[cfg.ProviderID]
	if !ok {
		return nil, fmt.Errorf("unsupported provider_id %q for provider %q", cfg.ProviderID, providerName)
	}
	return fn(cfg, providerName)
}
