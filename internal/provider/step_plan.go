package provider

import "net/http"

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
func (p *StepPlanProvider) AuthHeaders(req *http.Request) error {
	key, err := p.LoadKey()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("x-api-key", key)
	return nil
}

// RewriteRequest is a no-op: pure passthrough. The proxy selects the upstream
// base URL by protocol in proxy.forward (openai_base_url for OpenAI paths,
// anthropic_base_url for /v1/messages).
func (p *StepPlanProvider) RewriteRequest(targetURL string, body []byte, path string) (string, []byte) {
	return targetURL, body
}

func (p *StepPlanProvider) Logout() error { return p.DeleteKey() }

// FetchModels lists models via the OpenAI-compatible /models endpoint. If the
// step_plan channel hides the list, this errors and the caller (models
// refresh / usage display) falls back to the config models: list (qwen-plan
// pattern).
func (p *StepPlanProvider) FetchModels() ([]string, error) {
	return fetchModelsBearer(p.cfg, p.AuthHeaders)
}
