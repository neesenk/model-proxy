package provider

import (
	"context"
	"encoding/json"
	"model-proxy/internal/display"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

// DeepSeekProvider implements the DeepSeek API provider. A single API key
// authenticates both protocols; the two endpoints are configured per-protocol:
//   - openai_base_url (OpenAI base, e.g. https://api.deepseek.com) → /chat/completions,
//     /responses, /models, /user/balance — uses Authorization: Bearer.
//   - anthropic_base_url (e.g. https://api.deepseek.com/anthropic) → /v1/messages
//     — uses x-api-key.
//
// The proxy selects the upstream base by protocol (see proxy.forward): anthropic
// requests go to anthropic_base_url, openai requests to openai_base_url. For
// anthropic, the proxy keeps the client's /v1 path (matching the official SDK
// convention: base_url + /v1/messages), so anthropic_base_url should NOT include /v1.
//
// Both auth headers are set on every request so one provider config serves both
// protocols (the OpenAI endpoint ignores x-api-key; the Anthropic endpoint ignores
// anthropic-version/anthropic-beta and reads x-api-key).
type DeepSeekProvider struct {
	*ApiKeyBase
	baseProbe
	cfg *Config
	// DeepSeekErrorTranslator renders this vendor's error dialect (the *_errors.go file next
	// to it); the forward path reaches it through ErrorTranslator.
	DeepSeekErrorTranslator
}

func init() {
	Register("deepseek", func(cfg *Config, providerName string) (Provider, error) {
		return &DeepSeekProvider{
			ApiKeyBase: newApiKeyBaseBound(cfg, providerName),
			cfg:        cfg,
		}, nil
	})
}

// AuthHeaders injects the API key as BOTH Authorization: Bearer (OpenAI endpoint)
// and x-api-key (Anthropic endpoint), so one provider config serves both protocols.
// Overrides ApiKeyBase.AuthHeaders (which only sets Bearer + deletes x-api-key).
func (p *DeepSeekProvider) AuthHeaders(req *http.Request) error { return p.dualAuthHeaders(req) }

func (p *DeepSeekProvider) FetchModels(ctx context.Context) ([]string, error) {
	return fetchModelsBearerContext(ctx, p.cfg, p.AuthHeaders)
}

// Quota GETs /user/balance and parses the per-currency balance windows.
// DeepSeek is pay-as-you-go: no windowed budget (RemainingPct=-1). On any
// failure returns a BillingUnknown snapshot carrying the error.
func (p *DeepSeekProvider) Quota() (*QuotaSnapshot, error) {
	body, fail, ok := usageGet(p.cfg.UsageURL, p.cfg.ProxyURL, p.AuthHeaders, nil, nil)
	if !ok {
		return fail, nil
	}
	return ParseDeepseekQuota(body), nil
}

// ParseDeepseekQuota parses DeepSeek /user/balance into a pay-as-you-go snapshot:
// one unmeasured (RemainingPct=-1) window per currency carrying the remaining
// balance as Total. DeepSeek is pay-as-you-go with no windowed budget, so only
// the remaining balance is surfaced to the Web UI - the granted/topped-up split
// is NOT shown here (it's redundant: total = granted + topped-up, and the user
// only cares about the amount left); the CLI `usage deepseek` still prints it
// compactly via its own struct. BillingPayG (no windowed budget -> -1 binding);
// TotalBalance is the absolute amount left, not a quota ceiling, so the UI
// renders Total directly rather than a used/total percentage.
func ParseDeepseekQuota(body []byte) *QuotaSnapshot {
	var u struct {
		IsAvailable  bool `json:"is_available"`
		BalanceInfos []struct {
			Currency     string `json:"currency"`
			TotalBalance string `json:"total_balance"`
		} `json:"balance_infos"`
	}
	s := &QuotaSnapshot{Billing: BillingPayG, RemainingPct: -1, AsOf: time.Now()}
	if err := json.Unmarshal(body, &u); err != nil {
		// Same contract as every other failure in Quota(): BillingUnknown with
		// the error — a snapshot that claims PayG while carrying an error
		// contradicts the function's own failure contract. The body rides
		// along as evidence (single-line, bounded snippet), like every other
		// quota parse failure.
		return quotaFormatSnapshot("parse user/balance: "+err.Error(), body)
	}
	if !u.IsAvailable {
		s.Notes = append(s.Notes, "insufficient balance")
	}
	for _, b := range u.BalanceInfos {
		total, _ := strconv.ParseFloat(b.TotalBalance, 64)
		s.Windows = append(s.Windows, QuotaWindow{
			Label: display.Or(b.Currency, "Balance"), Kind: "money",
			Total: total, RemainingPct: -1,
		})
	}
	return s
}

// DeepSeekErrorTranslator renders DeepSeek's error dialect into the common faults.
// DeepSeekProvider embeds it; the forward path reaches it through ErrorTranslator
// and never names the vendor.
type DeepSeekErrorTranslator struct{}

// deepseekDeveloperRoleRe reads the body of a chat dialect that predates the OpenAI
// developer role (the bytes recorded on the wire, commit 3588991b).
var deepseekDeveloperRoleRe = regexp.MustCompile(`(?i)unknown variant ?["'` + "`" + `]?developer`)

// TranslateError maps one DeepSeek answer to the common fault it means:
//
//   - a spent balance: 402 "Insufficient Balance", and the transient 402
//     余额不足 recorded by decision 66 → a spent quota.
//   - a chat body carrying the OpenAI developer role is rejected by the serde
//     deserializer: "Failed to deserialize the JSON body into the target type:
//     messages[0].role: unknown variant `developer`, expected one of …" → the
//     developer-role lesson. api.deepseek.com answers it 400 and, on some
//     surfaces, 422 Unprocessable Entity — the lesson fires on both.
func (DeepSeekErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if translation, ok := budgetWording(reply, "insufficient balance", "余额不足"); ok {
		return translation, true
	}
	if !requestShapeStatus(reply.Status) || !deepseekDeveloperRoleRe.Match(reply.Body) {
		return Translation{}, false
	}
	return Translation{Fault: FaultDeveloperRole}, true
}
