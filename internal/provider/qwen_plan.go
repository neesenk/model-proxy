package provider

import (
	"context"
	"net/http"
	"time"
)

// QwenPlanProvider implements 千问 AI Token Plan 个人版 (personal edition): a
// dual-protocol OpenAI + Anthropic byte-level passthrough on Alibaba Bailian's
// token-plan maas gateway, authenticated with one subscription API key (sk-sp-…).
//
// There is NO public Credits-usage API (personal-edition usage is console-only),
// so Quota() returns BillingUnknown carrying the console subscription URL in
// Notes; the 5h/7d window exhaustion surfaces reactively via the 429
// "Allocated quota exceeded" body, which QwenPlanErrorTranslator
// (qwen_plan_errors.go) translates into a spent quota → quota cooldown +
// failover.
type QwenPlanProvider struct {
	*ApiKeyBase
	// anthropic_base_url is the primary path for Claude Code — anthropic probe
	// + anthropic-version header (see anthropicMessagesProbe).
	anthropicMessagesProbe
	cfg          *Config
	providerName string
	// QwenPlanErrorTranslator renders this vendor's error dialect (the
	// *_errors.go file next to it); the forward path reaches it through
	// ErrorTranslator.
	QwenPlanErrorTranslator
}

// qwenPlanConsoleURL is the personal-edition subscription/usage page. Shown in
// the CLI `usage` output and the Web UI (QuotaSnapshot.Notes → app.js renders
// snap.Notes in the Accounts-tab provider detail) because the Credits numbers
// have no public API.
const qwenPlanConsoleURL = "https://platform.qianwenai.com/home/billing/subscription/token-plan-individual"

func init() {
	Register("qwen-plan", func(cfg *Config, providerName string) (Provider, error) {
		return &QwenPlanProvider{
			ApiKeyBase:   newApiKeyBaseBound(cfg, providerName),
			cfg:          cfg,
			providerName: providerName,
		}, nil
	})
}

// AuthHeaders injects the key as BOTH Authorization: Bearer (OpenAI endpoint)
// and x-api-key (Anthropic endpoint), so one config serves both protocols
// (the DeepSeek pattern). The OpenAI endpoint ignores x-api-key; this covers
// the Anthropic gateway whether it prefers Bearer or x-api-key.
//
// NOTE: login-time validation (validateKeyBearerGET) sends Bearer only — it
// probes the OpenAI /models endpoint, which is Bearer. Only the forward path
// (this method) dual-writes, because it must serve both protocols.
func (p *QwenPlanProvider) AuthHeaders(req *http.Request) error { return p.dualAuthHeaders(req) }

// FetchModels lists models via the OpenAI-compatible /models endpoint. If the
// token-plan gateway hides the list for subscription plans (the Coding-Plan FAQ
// warns model lists may not be queryable), this errors and the caller (models
// refresh / usage display) falls back to the config models: list.
func (p *QwenPlanProvider) FetchModels(ctx context.Context) ([]string, error) {
	return fetchModelsBearerContext(ctx, p.cfg, p.AuthHeaders)
}

// Quota returns an unmeasured snapshot (no public Credits-usage API). The
// console subscription URL rides in Notes so both the CLI `usage` command and
// the Web UI (app.js renders snap.Notes) can link to the real 5h/7d numbers.
// BillingUnknown → the surplus scheduler ranks qwen-plan by priority (neutral);
// window exhaustion is handled reactively via 429 → quota cooldown → failover.
func (p *QwenPlanProvider) Quota() (*QuotaSnapshot, error) {
	return &QuotaSnapshot{
		Billing:      BillingUnknown,
		RemainingPct: -1, // the documented "unknown" sentinel — 0 would read as "exhausted"
		Notes: []string{
			"Credits usage (5h/7d windows) is viewable only in the console",
			"Subscription details: " + qwenPlanConsoleURL,
		},
		AsOf: time.Now(),
	}, nil
}

// QwenPlanErrorTranslator renders Qwen Plan's error dialect into the common
// faults. QwenPlanProvider embeds it; the forward path reaches it through
// ErrorTranslator and never names the vendor.
type QwenPlanErrorTranslator struct{}

// TranslateError maps one Qwen Plan answer to the common fault it means:
//
//   - a spent 5h/7d credit window: 429 with the message "Allocated quota
//     exceeded". The personal edition has no usage API, so the window's
//     exhaustion surfaces only through this answer → a spent quota. The
//     plan's other 429 ("Requests rate limit exceeded") names no budget and
//     keeps the status's own reading.
func (QwenPlanErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	return budgetWording(reply, "quota exceeded")
}
