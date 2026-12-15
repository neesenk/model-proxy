package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// AqpProvider wraps the AQP auth (key minting from SSO cookie) + SSO login +
// monthly_usage.
type AqpProvider struct {
	baseProbe
	// AqpErrorTranslator renders the compass gateway's error dialect
	// (aqp_errors.go); the forward path reaches it through ErrorTranslator.
	AqpErrorTranslator
	cfg  *Config
	auth authInjector
}

// AuthReady reports whether the SSO-cookie store holds a session (the
// routing-eligibility seam — see provider.AuthReadyProvider). An expired
// cookie still counts as ready: credential EXISTENCE gates routing, token
// VALIDITY surfaces at request time (failover), matching the ApiKeyBase
// semantics. A cfg.Auth test seam counts as ready by definition (fake
// authenticators never read the store).
func (p *AqpProvider) AuthReady() bool {
	if p.cfg.Auth != nil {
		return true
	}
	a, err := p.loadAccount()
	return err == nil && a != nil && a.SSOSessionCookie != ""
}

// loadAccount reads the SSO account through the per-account OAuth blob seam.
func (p *AqpProvider) loadAccount() (*AqpAccountData, error) {
	if p.cfg.OAuthStore == nil {
		return nil, nil
	}
	blob, err := p.cfg.OAuthStore.Load()
	if err != nil {
		return nil, err
	}
	if len(blob) == 0 {
		return nil, nil
	}
	var a AqpAccountData
	if err := json.Unmarshal(blob, &a); err != nil {
		return nil, fmt.Errorf("parse aqp oauth store: %w", err)
	}
	return &a, nil
}

func init() {
	Register("aqp", func(cfg *Config, providerName string) (Provider, error) {
		key := NewAqpKeyProviderWithStore(cfg.AqpMintURL, cfg.OAuthStore)
		key.proxyURL = cfg.ProxyURL
		key.ttl = cfg.AqpKeyTTL
		return &AqpProvider{cfg: cfg, auth: cfg.authOrDefault(key)}, nil
	})
}

func (p *AqpProvider) AuthHeaders(req *http.Request) error {
	return p.auth.Inject(req)
}
func (p *AqpProvider) Refresh() error {
	return p.auth.Refresh()
}

// RefreshKeyIfDue implements KeyRefresher by delegating to the auth injector
// when it mints a key (the real AqpKeyProvider; test fakes have nothing to
// refresh and report no refresh).
func (p *AqpProvider) RefreshKeyIfDue(ctx context.Context) (bool, error) {
	if r, ok := p.auth.(KeyRefresher); ok {
		return r.RefreshKeyIfDue(ctx)
	}
	return false, nil
}

// AdoptKeyFrom implements KeyAdopter: the account's minted key follows it
// across a reload when the rebuilt provider mints at the same endpoint (the
// rule is the key provider's, see adoptKeyFrom). A provider of another kind,
// or one whose auth is not a minted key, has nothing to carry.
func (p *AqpProvider) AdoptKeyFrom(prev Provider) bool {
	old, ok := prev.(*AqpProvider)
	if !ok {
		return false
	}
	next, nextOK := p.auth.(*AqpKeyProvider)
	prior, priorOK := old.auth.(*AqpKeyProvider)
	if !nextOK || !priorOK || next == prior {
		return false
	}
	return next.adoptKeyFrom(prior)
}

// KeyTTL implements KeyRefresher: the effective TTL of the auth injector's
// minted key (zero for injectors that mint nothing).
func (p *AqpProvider) KeyTTL() time.Duration {
	if r, ok := p.auth.(KeyRefresher); ok {
		return r.KeyTTL()
	}
	return 0
}

func (p *AqpProvider) RewriteRequest(targetURL string, body []byte, path string) (string, []byte) {
	if strings.Contains(path, "/messages") && !strings.Contains(targetURL, "beta=") {
		if strings.Contains(targetURL, "?") {
			targetURL += "&beta=true"
		} else {
			targetURL += "?beta=true"
		}
	}
	return targetURL, body
}

func (p *AqpProvider) FetchModels(ctx context.Context) ([]string, error) {
	return fetchModelsBearerContext(ctx, p.cfg, p.AuthHeaders)
}

// aqpBaseURL returns the compass backend base URL for the monthly_usage fetch:
// cfg.AqpBaseURL when set (tests), else the production AqpBase constant.
func (p *AqpProvider) aqpBaseURL() string {
	if p.cfg.AqpBaseURL != "" {
		return p.cfg.AqpBaseURL
	}
	return AqpBase
}

// fetchMonthlyUsage POSTs monthly_usage with the persisted SSO cookie +
// project_id (cookie-authed, not the managed key) and parses the
// {retcode, data:{...MonthlyProjectUsage}} envelope. The endpoint is POST and
// requires project_id input (taken from the store's AqpAccountData.ProjectID).
// Owned by the provider since Stage 2 of the aqp-fetch migration (was a main
// callback AqpMonthlyUsage wired to AqpClient.MonthlyUsage).
func (p *AqpProvider) fetchMonthlyUsage() (*MonthlyProjectUsage, error) {
	a, err := p.loadAccount()
	if err != nil || a == nil || a.SSOSessionCookie == "" {
		return nil, fmt.Errorf("not logged in")
	}
	if a.ProjectID == "" {
		return nil, fmt.Errorf("no project_id in store; run `model-proxy login aqp` (or --import) to populate it")
	}
	endpoint := strings.TrimRight(p.aqpBaseURL(), "/") + aqpMonthlyUsagePath
	payload, _ := json.Marshal(map[string]string{"project_id": a.ProjectID})
	req, _ := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	// The persisted SSO cookie is this endpoint's credential (not the managed
	// key), so it is the request's auth: the POST then runs through the same
	// shared quota client as the usage GETs — 30s budget and the
	// per-provider proxy_url → global → env → system chain.
	body, status, err := usageSend(req, p.cfg.ProxyURL, func(req *http.Request) error {
		req.Header.Set("Cookie", CookieHeader(a.SSOSessionCookie))
		return nil
	}, map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, fmt.Errorf("monthly usage request failed: %w", err)
	}
	// A non-200 (e.g. 401 "Session expired" when the SSO cookie has aged out)
	// returns an envelope with no retcode/data - without this check it falls
	// through to the misleading "missing data" error. Surface the real cause +
	// a re-login hint so both `usage aqp` and the scheduler's Quota() poll
	// report an expired session correctly instead of a confusing "no data".
	if status != 200 {
		// The envelope's message is the precise cause when present, the raw
		// body otherwise; either way it rides along as the shared evidence
		// (one line, bounded) — the message itself is upstream text too.
		evidence := body
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &e) == nil && e.Message != "" {
			evidence = []byte(e.Message)
		}
		msg := quotaBodyEvidence(evidence)
		// The "session" probe reads exactly the text that is shown: a failure
		// is reported as an expired session only when the evidence carries
		// the word, so the operator can always see what triggered the
		// classification (CredentialErrClass keys on this wording).
		if status == 401 || strings.Contains(strings.ToLower(msg), "session") {
			return nil, fmt.Errorf("session expired (HTTP %d): %s - re-login: `model-proxy login aqp`", status, msg)
		}
		return nil, fmt.Errorf("monthly usage HTTP %d: %s", status, msg)
	}
	var wrap struct {
		Retcode int             `json:"retcode"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, fmt.Errorf("monthly usage response parse failed: %w: %s", err, quotaBodyEvidence(body))
	}
	if wrap.Retcode != 0 {
		return nil, fmt.Errorf("monthly usage retcode=%d message=%s", wrap.Retcode, quotaBodyEvidence([]byte(wrap.Message)))
	}
	if len(wrap.Data) == 0 {
		return nil, fmt.Errorf("monthly usage response missing data")
	}
	var mu MonthlyProjectUsage
	if err := json.Unmarshal(wrap.Data, &mu); err != nil {
		return nil, fmt.Errorf("monthly usage data parse failed: %w: %s", err, quotaBodyEvidence(body))
	}
	return &mu, nil
}

// Quota fetches monthly_usage (SSO-cookie POST, project_id-scoped) directly and
// parses it into a single monthly Ultimate window. On any failure returns
// BillingUnknown carrying the error (never a non-nil error) so the scheduler
// treats aqp as unmeasured rather than crashing the poll.
func (p *AqpProvider) Quota() (*QuotaSnapshot, error) {
	mu, err := p.fetchMonthlyUsage()
	if err != nil {
		return &QuotaSnapshot{Billing: BillingUnknown, Err: err.Error()}, nil
	}
	return ParseAqpQuota(mu, ""), nil
}

// ProbeRequest overrides the OpenAI default: aqp speaks the Anthropic messages
// API, so the probe goes to /v1/messages (base does NOT include /v1; the SDK
// appends it) with an anthropic body. Mirrors forward's anthropic path.
func (p *AqpProvider) ProbeRequest(modelID string) ProbeRequest {
	return ProbeRequest{
		Method: http.MethodPost,
		Path:   "/v1/messages",
		Body:   AnthropicProbeBody(modelID),
	}
}

// ExtraHeaders sets aqp's per-request headers: anthropic-version + a fresh
// x-compass-request-id UUID. Applied on EVERY upstream request (forward + probe)
// so the two paths share one implementation - no duplicated aqp branch in main.
func (p *AqpProvider) ExtraHeaders(req *http.Request, _ []byte, _ string, path string) {
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-compass-request-id", newRequestID())
}

// MonthlyProjectUsage mirrors monthly_usage's data payload (7 fields, matching the
// binary's struct MonthlyProjectUsage). Method POST, requires project_id input.
type MonthlyProjectUsage struct {
	ProjectID     string  `json:"project_id"`
	SelectedYear  int     `json:"selected_year"`
	SelectedMonth int     `json:"selected_month"`
	TotalAmount   float64 `json:"total_amount"`
	Usage         float64 `json:"usage"`
	Balance       float64 `json:"balance"`
	Plan          string  `json:"plan"`
}

// aqpMonthlyReset derives the monthly quota reset time (last second of the
// selected month, local time) and the nominal cycle duration from the
// SelectedYear/SelectedMonth the monthly_usage endpoint returns. Falls back to
// the current month when the API omits them (zero values). The reset time is
// required: without it the surplus guard in QuotaSnapshot.Surplus()
// (ult.ResetsAt.IsZero()) short-circuits to 0, so aqp could never be
// prioritized for being under pace - it would only beat over-pace providers.
func aqpMonthlyReset(year, month int) (resetsAt time.Time, duration time.Duration) {
	if year == 0 || month == 0 {
		now := time.Now()
		if year == 0 {
			year = now.Year()
		}
		if month == 0 {
			month = int(now.Month())
		}
	}
	cycleStart := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.Local)
	// Day 0 of next month = last day of this month, at 23:59:59 local.
	resetsAt = time.Date(year, time.Month(month)+1, 0, 23, 59, 59, 0, time.Local)
	return resetsAt, resetsAt.Sub(cycleStart)
}

// ParseAqpQuota converts a MonthlyProjectUsage into a single-window plan snapshot.
// The monthly window is Ultimate (total budget); remaining = balance/total.
func ParseAqpQuota(mu *MonthlyProjectUsage, account string) *QuotaSnapshot {
	s := &QuotaSnapshot{Billing: BillingPlan, Account: account, Plan: mu.Plan, AsOf: time.Now()}
	rem := remainingRatio(mu.Balance, mu.TotalAmount)
	resetsAt, dur := aqpMonthlyReset(mu.SelectedYear, mu.SelectedMonth)
	s.Windows = append(s.Windows, QuotaWindow{
		Label: "Monthly", Kind: "money",
		Used: mu.Usage, Total: mu.TotalAmount, RemainingPct: rem,
		Ultimate: true, Duration: dur, ResetsAt: resetsAt,
	})
	s.RemainingPct = rem
	return s
}

// AqpErrorTranslator renders the compass gateway's error dialect — the
// upstream behind aqp and shopee accounts — into the common faults.
// AqpProvider embeds it; the forward path reaches it through ErrorTranslator
// and never names the vendor.
type AqpErrorTranslator struct{}

// TranslateError maps one compass answer to the common fault it means. Every
// shape is the bytes recorded on the wire (docs/backend-contracts.md, compass
// 网关契约):
//
//   - a project out of budget answers 402 with a retcode envelope that spells
//     none of the quota words — {"retcode":40200,"message":"Project: <id>, no
//     available budget"} (recorded on the wire 2026-12-01 00:03:05) → rate
//     limited (quota);
//   - a model the endpoint does not serve answers 400 with
//     {"retcode":40403,"message":"Model not supported by this endpoint"} →
//     model denied. A plan-tier "not supported" is not about the model;
//   - a model that wants the adaptive thinking spelling rejects budget-based
//     thinking with 400 ("thinking.type.enabled" is not supported for this
//     model. Use "thinking.type.adaptive") → the thinking lesson;
//   - a model frequency rate limit answers 429 with Tencent Cloud / compass
//     code 429005 ("Requests exceed the current model ... rate limit. Please
//     reduce the request frequency...") without Retry-After (recorded on the
//     wire 2026-12-15 11:38–11:43) → rate limited (transient, explicit), so
//     DecideRateLimit cools down instead of inferring a concurrency cap of 1.
//
// The evidence is read from the envelope's own message — the flattened
// retcode form or the nested error object — never as loose text: an error
// page or a request echoing the words says nothing about the account.
func (AqpErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if reply.Status < http.StatusBadRequest {
		return Translation{}, false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return Translation{}, false
	}
	message := strings.ToLower(envelope.Message + " " + envelope.Error.Message)
	switch {
	case budgetDeniedStatus(reply.Status) && strings.Contains(message, "no available budget"):
		return Translation{Fault: FaultRateLimited, Limit: LimitQuota}, true
	case reply.Status == http.StatusTooManyRequests && (strings.Contains(message, "429005") || strings.Contains(message, "reduce the request frequency")):
		return Translation{Fault: FaultRateLimited, Limit: LimitTransient}, true
	case modelDeniedStatus(reply.Status) && strings.Contains(message, "model not supported by this endpoint"):
		return Translation{Fault: FaultModelDenied}, true
	case reply.Status == http.StatusBadRequest && thinkingAdaptiveWanted(message):
		return Translation{Fault: FaultThinkingAdaptive}, true
	}
	return Translation{}, false
}

// ClassifyModelProbe adds compass-only model-routing and protocol-entitlement
// facts to the probe classifier. TranslateError deliberately does NOT claim
// them: the forward path's generic failure policy stays unchanged.
func (translator AqpErrorTranslator) ClassifyModelProbe(reply UpstreamReply) (Translation, bool) {
	if compassModelProbeNoBackend(reply) || compassModelProbeEntitlement(reply) {
		return Translation{Fault: FaultModelDenied}, true
	}
	return translator.TranslateError(reply)
}

func compassModelProbeEntitlement(reply UpstreamReply) bool {
	if !modelDeniedStatus(reply.Status) {
		return false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return false
	}
	message := strings.ToLower(envelope.Message + " " + envelope.Error.Message)
	return strings.Contains(message, "does not have access to responses api") ||
		strings.Contains(message, "not allowed to sample from this model")
}

func compassModelProbeNoBackend(reply UpstreamReply) bool {
	if reply.Status != http.StatusBadGateway {
		return false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return false
	}
	if compassNoBackendEnvelope(envelope) {
		return true
	}
	// The chat/responses form wraps the upstream JSON error in the outer
	// message string; the anthropic form carries it directly.
	var nested errorEnvelope
	if json.Unmarshal([]byte(envelope.Message), &nested) != nil {
		return false
	}
	return compassNoBackendEnvelope(nested)
}

func compassNoBackendEnvelope(envelope errorEnvelope) bool {
	message := strings.ToLower(envelope.Message + " " + envelope.Error.Message)
	return fmt.Sprint(envelope.Error.Code) == "502003" && strings.Contains(message, "no available service")
}

// thinkingAdaptiveWanted reads the 400 message (lowercased) of an anthropic
// dialect upstream that rejects budget-based thinking on a model that wants
// the adaptive spelling. It names the thinking type, a rejection and the
// adaptive spelling; a parameter rejection mentions neither the first nor
// the last.
func thinkingAdaptiveWanted(lower string) bool {
	return strings.Contains(lower, "thinking.type") &&
		(strings.Contains(lower, "not supported") || strings.Contains(lower, "unsupported")) &&
		strings.Contains(lower, "adaptive")
}
