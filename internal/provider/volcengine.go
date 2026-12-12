package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"model-proxy/internal/display"
	"net/http"
	"regexp"
	"time"

	"model-proxy/internal/upstreamproxy"
)

// VolcengineProvider implements the Volcengine Ark (火山方舟) provider, including
// the "Agent Plan" subscription tier. A single Ark API key authenticates both
// protocols from one config entry:
//   - openai_base_url (e.g. https://ark.cn-beijing.volces.com/api/plan/v3) →
//     /chat/completions, /responses, /models — uses Authorization: Bearer.
//   - anthropic_base_url (e.g. https://ark.cn-beijing.volces.com/api/plan)
//     → /v1/messages (Anthropic-compatible, for Claude Code) — uses x-api-key.
//
// The proxy selects the upstream base by protocol (see proxy.forward). For
// anthropic, the proxy keeps the client's /v1 path (base_url + /v1/messages),
// so anthropic_base_url should NOT include /v1. Both auth headers are set on
// every request so one config serves both protocols (the OpenAI endpoint
// ignores x-api-key; the Anthropic-compatible endpoint reads x-api-key).
type VolcengineProvider struct {
	*ApiKeyBase
	// anthropic_base_url is the primary path for Claude Code — anthropic probe
	// + anthropic-version header (see anthropicMessagesProbe). FilterModelIDs
	// still overrides the embedded passthrough below.
	anthropicMessagesProbe
	cfg *Config
	// VolcengineErrorTranslator renders this vendor's error dialect (the *_errors.go file next
	// to it); the forward path reaches it through ErrorTranslator.
	VolcengineErrorTranslator
}

func init() {
	Register("volcengine", func(cfg *Config, providerName string) (Provider, error) {
		return &VolcengineProvider{
			ApiKeyBase: newApiKeyBaseBound(cfg, providerName),
			cfg:        cfg,
		}, nil
	})
}

// AuthHeaders injects the API key as BOTH Authorization: Bearer (OpenAI endpoint)
// and x-api-key (Anthropic-compatible endpoint), so one provider config serves
// both protocols. Overrides ApiKeyBase.AuthHeaders (Bearer only).
func (p *VolcengineProvider) AuthHeaders(req *http.Request) error { return p.dualAuthHeaders(req) }

func (p *VolcengineProvider) FetchModels(ctx context.Context) ([]string, error) {
	if p.cfg.FetchModelsFn != nil {
		return p.cfg.FetchModelsFn(ctx)
	}
	return nil, fmt.Errorf("FetchModelsFn not configured")
}

// volcengineModelFilterRegexps are the model-id exclusion rules applied to the
// ListArkAgentPlanModel result. Each is a compiled regexp; a model id is dropped
// when ANY rule matches. Rules are case-insensitive. Add a line here to extend
// coverage - this array is the single place to grow the filter.
//
// The Agent Plan endpoint (…/api/plan/v3) speaks family aliases; these ids are
// dropped because they are redundant or uncallable on that endpoint:
//   - *-latest            : rolling aliases redundant with the concrete family name
//   - doubao-seed-1-*     : standard-Ark "1.x + date-version" ids the plan endpoint
//     rejects (it only takes plan-scope aliases like 2.0)
//   - doubao-seed-*-lite  : small / low-latency "lite" tier (suffix or mid-segment)
//   - doubao-seed-*-mini  : small / low-latency "mini" tier
//
// The doubao-seed- rules do not match doubao-seedance-* / doubao-seedream-*
// (the char after "doubao-seed" is "a", not "-"); those are filtered separately
// by the endpoint probe since they are non-chat models.
var volcengineModelFilterRegexps = []*regexp.Regexp{
	regexp.MustCompile(`(?i)-latest$`),
	regexp.MustCompile(`(?i)^doubao-seed-1-`),
	regexp.MustCompile(`(?i)^doubao-seed-.*-lite($|-)`),
	regexp.MustCompile(`(?i)^doubao-seed-.*-mini$`),
}

// FilterModelIDs applies volcengine's static policy rules: drops ids matching
// volcengineModelFilterRegexps (*-latest / doubao-seed-1-* / lite / mini). This
// is the "policy" pass of `models refresh`; the endpoint probe is the separate
// callability pass. Overrides the embedded baseProbe passthrough.
func (p *VolcengineProvider) FilterModelIDs(ids []string) (kept, dropped []string) {
	for _, id := range ids {
		if isVolcengineModelFiltered(id) {
			dropped = append(dropped, id)
		} else {
			kept = append(kept, id)
		}
	}
	return kept, dropped
}

// isVolcengineModelFiltered reports whether a model id should be excluded by the
// static regex rules.
func isVolcengineModelFiltered(id string) bool {
	for _, re := range volcengineModelFilterRegexps {
		if re.MatchString(id) {
			return true
		}
	}
	return false
}

// AfpWindow is one Agent Plan AFP quota window (5h/daily/weekly/monthly).
type AfpWindow struct {
	Quota     float64 `json:"Quota"`
	Used      float64 `json:"Used"`
	ResetTime int64   `json:"ResetTime"` // epoch ms
}

// AfpUsage is the Result payload of Volcengine GetAFPUsage: the 5h/daily/weekly/
// monthly AFP quota windows + the plan type.
type AfpUsage struct {
	PlanType    string    `json:"PlanType"`
	AFPFiveHour AfpWindow `json:"AFPFiveHour"`
	AFPDaily    AfpWindow `json:"AFPDaily"`
	AFPWeekly   AfpWindow `json:"AFPWeekly"`
	AFPMonthly  AfpWindow `json:"AFPMonthly"`
}

// ParseVolcengineQuota converts a GetAFPUsage result into a QuotaSnapshot. The
// monthly window is Ultimate (total budget); the 5h window is Short (rate cap);
// daily/weekly are intermediate display-only windows. Over-quota windows clamp
// to 0 remaining (not a negative that'd read as "unmeasured").
func ParseVolcengineQuota(u *AfpUsage) *QuotaSnapshot {
	s := &QuotaSnapshot{Billing: BillingPlan, Plan: u.PlanType, AsOf: time.Now()}
	add := func(label string, w AfpWindow, ultimate, short bool, dur time.Duration) {
		// remainingRatio fails closed on absurd magnitudes (±Inf/NaN → -1
		// unmeasured) and clamps over-quota to 0 (found by
		// FuzzParseVolcengineQuota).
		rem := remainingRatio(w.Quota-w.Used, w.Quota)
		var reset time.Time
		if w.ResetTime > 0 {
			reset = time.UnixMilli(w.ResetTime)
		}
		s.Windows = append(s.Windows, QuotaWindow{
			Label: label, Kind: "tokens",
			Used: w.Used, Total: w.Quota, RemainingPct: rem, ResetsAt: reset,
			Ultimate: ultimate, Short: short, Duration: dur,
		})
	}
	add("5h", u.AFPFiveHour, false, true, 5*time.Hour)
	add("daily", u.AFPDaily, false, false, 24*time.Hour)
	add("weekly", u.AFPWeekly, false, false, 7*24*time.Hour)
	add("monthly", u.AFPMonthly, true, false, 30*24*time.Hour)
	s.RemainingPct = ultimateRemaining(s.Windows)
	return s
}

// getAFPUsage calls the Volcengine signed OpenAPI GetAFPUsage and returns the
// 5h/daily/weekly/monthly AFP quota windows.
func getAFPUsage(ak, sk, proxyURL string) (*AfpUsage, error) {
	req, err := volcengineGet("GetAFPUsage", "2024-01-01", ak, sk, time.Now(), "")
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second, Transport: upstreamproxy.ProviderTransport(proxyURL)}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("GetAFPUsage: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("GetAFPUsage HTTP %d: %s", resp.StatusCode, display.Truncate(string(body), 300))
	}
	var wrap struct {
		ResponseMetadata struct {
			Error struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error"`
		} `json:"ResponseMetadata"`
		Result AfpUsage `json:"Result"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, fmt.Errorf("parse GetAFPUsage: %w", err)
	}
	// Volcengine OpenAPI reports business errors as HTTP 200 + a non-empty
	// ResponseMetadata.Error (e.g. invalid AK/SK). Only Code/Message from the
	// response body enter the error string — never the signing SecretKey.
	if e := wrap.ResponseMetadata.Error; e.Code != "" || e.Message != "" {
		return nil, fmt.Errorf("GetAFPUsage: %s: %s", e.Code, e.Message)
	}
	return &wrap.Result, nil
}

// ValidateVolcengineAKSK verifies a Volcengine AccessKey/SecretKey pair by calling
// the signed GetAFPUsage control-plane API. nil means the pair signs correctly and
// the control plane accepts them; a non-nil error means they are invalid (or the
// endpoint unreachable). Used by `login volcengine` to validate the AK/SK half of
// the triple before saving (the Ark API Key is validated separately via /models).
func ValidateVolcengineAKSK(ak, sk string) error {
	_, err := getAFPUsage(ak, sk, "")
	return err
}

// resolveAKSK returns the pool-bound AccessKey/SecretKey pair for GetAFPUsage,
// or an error for chat-only accounts without AK/SK.
func (p *VolcengineProvider) resolveAKSK() (ak, sk string, err error) {
	if p.cfg.AccessKey != "" && p.cfg.SecretKey != "" {
		return p.cfg.AccessKey, p.cfg.SecretKey, nil
	}
	return "", "", fmt.Errorf("AK/SK not configured")
}

// Quota calls GetAFPUsage (signed, AK/SK) and parses the AFP windows. When
// bound (pool virtual) the virtual's own AK/SK are used; otherwise the legacy
// file is read. Returns BillingUnknown if AK/SK aren't configured or the call
// fails (never a non-nil error).
func (p *VolcengineProvider) Quota() (*QuotaSnapshot, error) {
	ak, sk, err := p.resolveAKSK()
	if err != nil {
		return &QuotaSnapshot{Billing: BillingUnknown, Err: "AK/SK not configured"}, nil
	}
	u, err := getAFPUsage(ak, sk, p.cfg.ProxyURL)
	if err != nil {
		return &QuotaSnapshot{Billing: BillingUnknown, Err: err.Error()}, nil
	}
	return ParseVolcengineQuota(u), nil
}

// VolcengineErrorTranslator renders Volcengine Ark's error dialect into the common faults.
// VolcengineProvider embeds it; the forward path reaches it through ErrorTranslator
// and never names the vendor.
type VolcengineErrorTranslator struct{}

// volcengineDeveloperRoleRe reads the body of a chat dialect that predates the OpenAI
// developer role (the bytes recorded on the wire, commit 3588991b).
var volcengineDeveloperRoleRe = regexp.MustCompile(`(?i)invalid value: ?["'` + "`" + `]?developer`)

// TranslateError maps one Volcengine Ark answer to the common fault it means:
//
//   - a chat body carrying the OpenAI developer role is rejected 400 with
//     "The parameter `messages.role` specified in the request are not valid:
//     invalid value: `developer`, supported values are [...]" → the
//     developer-role lesson.
func (VolcengineErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if !requestShapeStatus(reply.Status) || !volcengineDeveloperRoleRe.Match(reply.Body) {
		return Translation{}, false
	}
	return Translation{Fault: FaultDeveloperRole}, true
}
