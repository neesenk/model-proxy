package provider

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// StepPlanProvider implements StepFun Step Plan (阶跃星辰 Step Plan): the
// subscription Credit-月池 coding-plan gateway at api.stepfun.com, distinct
// from the pay-as-you-go 开放平台 channel (https://api.stepfun.com/v1 — a
// different base, a different balance; visiting it never consumes plan
// Credits). One Step API key serves BOTH protocols on two per-protocol bases:
//   - openai_base_url (https://api.stepfun.com/step_plan/v1) → /chat/completions,
//     /models — uses Authorization: Bearer.
//   - anthropic_base_url (https://api.stepfun.com/step_plan, no /v1) →
//     /v1/messages — Claude Code reaches it via ANTHROPIC_AUTH_TOKEN (Bearer).
//
// The proxy selects the upstream base by protocol (proxy.forward); requests
// are byte-level passthrough (RewriteRequest no-op). Quota reads the official
// usage endpoint — GET <openai_base_url>/usage
// (https://api.stepfun.com/step_plan/v1/usage, Bearer) — for the Credit 月池
// (monthly pool + 30d booster packs, 1M Credit = ¥1) and the upstream's
// call-eligibility verdict (QuotaSnapshot.Allowed); the query and parser live
// in step_plan_quota.go. /v1/accounts reads the SEPARATE pay-as-you-go
// balance, not the plan 月池. The upstream's 402 "insufficient_credit" and a
// lapsed subscription's 400 "you have no active step plan subscription" remain
// the reactive safeguards for a spend or lapse that outruns the poll: this
// vendor's dialect, rendered into the common faults by
// StepPlanErrorTranslator — the forward path then applies the rate-limit
// cooldown + failover and the account-denial circuit.
type StepPlanProvider struct {
	*ApiKeyBase
	// anthropic_base_url is the primary path for Claude Code — anthropic probe
	// + anthropic-version header (see anthropicMessagesProbe).
	anthropicMessagesProbe
	StepPlanErrorTranslator
	cfg          *Config
	providerName string
}

// stepPlanConsoleURL is the Step Plan account usage/subscription page (Credit
// 月池 + booster packs; account-overview is where the platform surfaces
// per-account usage). A supplemental link beside the official /usage numbers:
// every Step Plan quota snapshot carries it in Notes (QuotaSnapshot.Notes →
// app.js renders snap.Notes; the CLI `usage` output prints Notes).
const stepPlanConsoleURL = "https://platform.stepfun.com/account-overview"

func init() {
	Register("step-plan", func(cfg *Config, providerName string) (Provider, error) {
		return &StepPlanProvider{
			ApiKeyBase:   newApiKeyBaseBound(cfg, providerName),
			cfg:          cfg,
			providerName: providerName,
		}, nil
	})
}

// AuthHeaders injects the key as BOTH Authorization: Bearer (OpenAI endpoint —
// the documented auth for /chat/completions — and the login-time /models
// validation probe) and x-api-key (Anthropic endpoint), so one config serves
// both protocols (deepseek/qwen-plan pattern). The OpenAI endpoint ignores
// x-api-key; the Anthropic gateway is reached by Claude Code via Bearer, so
// dual-writing covers it whether it prefers Bearer or x-api-key.
func (p *StepPlanProvider) AuthHeaders(req *http.Request) error { return p.dualAuthHeaders(req) }

// FetchModels lists models via the OpenAI-compatible /models endpoint. If the
// step_plan channel hides the list, this errors and the caller (models
// refresh / usage display) falls back to the config models: list (qwen-plan
// pattern).
func (p *StepPlanProvider) FetchModels(ctx context.Context) ([]string, error) {
	return fetchModelsBearerContext(ctx, p.cfg, p.AuthHeaders)
}

// StepPlanErrorTranslator renders Step Plan's error dialect into the common
// faults. StepPlanProvider embeds it; the forward path reaches it through
// ErrorTranslator and never names the vendor.
type StepPlanErrorTranslator struct{}

// stepPlanConcurrencyLimitRe reads the simultaneous-request limit Step Plan
// states in a 429 body ("concurrency reached, current: 13, limit: 12"). The
// wording may also carry no number.
var stepPlanConcurrencyLimitRe = regexp.MustCompile(`(?i)concurrency reached\b.{0,60}?\blimit\D{1,6}(\d{1,4})`)

// TranslateError maps one Step Plan answer to the common fault it means.
// Every shape is the bytes recorded on the wire (docs/backend-contracts.md,
// StepFun Step Plan):
//
//   - the spent Credit 月池: 402 `quota_exceeded` ("Step Plan credit
//     exhausted"), and since 2026-12-07 402 `type: insufficient_credit` /
//     "you have no left credit for step plan" → rate limited (quota). Both
//     codes are this vendor's dialect (no other vendor is on record for
//     them), so a body carrying one beside the plan sentence keeps the quota
//     verdict below.
//   - an envelope message saying the account has no active Step Plan
//     subscription → account denied (plan inactive). The statement must sit
//     in the envelope's own message — request content echoed elsewhere in the
//     body says nothing about the account — and a plan that merely excludes a
//     model is a statement about the model.
//   - "concurrency reached" → rate limited (concurrency), with the stated
//     limit when the wording carries one;
//   - 451 `type: censorship_blocked` ("The content you provided or machine
//     outputted is blocked.", recorded on the wire 2026-12-14/15) → content
//     refusal (fails over to a sibling provider without account blame).
//
// The evidence is read on any failed status: what a body means does not
// depend on the status it arrived on. A quota proof outranks the plan
// statement when one body carries both.
func (StepPlanErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if reply.Status < http.StatusBadRequest {
		return Translation{}, false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return Translation{}, false
	}
	message := strings.ToLower(envelope.Error.Message)
	if budgetDeniedStatus(reply.Status) && (envelope.Error.Type == "insufficient_credit" || envelope.Error.Type == "quota_exceeded" ||
		envelope.Error.Code == "quota_exceeded" || strings.Contains(message, "no left credit")) {
		return Translation{Fault: FaultRateLimited, Limit: LimitQuota}, true
	}
	if strings.Contains(message, "no active step plan subscription") {
		return Translation{Fault: FaultAccountDenied, Denial: DenialPlanInactive}, true
	}
	if (reply.Status == http.StatusTooManyRequests || budgetDeniedStatus(reply.Status)) && strings.Contains(message, "concurrency reached") {
		translation := Translation{Fault: FaultRateLimited, Limit: LimitConcurrency}
		if limit := stepPlanConcurrencyLimitRe.FindSubmatch([]byte(message)); limit != nil {
			translation.ConcurrencyLimit, _ = strconv.Atoi(string(limit[1]))
		}
		return translation, true
	}
	if reply.Status == http.StatusUnavailableForLegalReasons && (envelope.Error.Type == "censorship_blocked" || strings.Contains(message, "content you provided or machine outputted is blocked")) {
		return Translation{Fault: FaultContentRefusal}, true
	}
	return Translation{}, false
}
