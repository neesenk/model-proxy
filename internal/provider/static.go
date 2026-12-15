package provider

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// StaticProvider authenticates with a credential-pool API key (the
// <name>_apikeys.json pool written by `login`, bound into cfg.BoundAPIKey at
// build time). It has no login/refresh/usage/quota of its own — no key is ever
// stored in config.yaml.
type StaticProvider struct {
	baseProbe
	cfg *Config
}

func init() {
	Register("static", func(cfg *Config, providerName string) (Provider, error) {
		return &StaticProvider{cfg: cfg}, nil
	})
}

// AuthHeaders injects the pool-bound API key as Bearer. The key comes from the
// credential pool (written by `login`), bound into cfg.BoundAPIKey at build
// time; config.yaml never holds a key.
func (p *StaticProvider) AuthHeaders(req *http.Request) error {
	req.Header.Set("Authorization", "Bearer "+p.cfg.BoundAPIKey)
	req.Header.Del("x-api-key")
	return nil
}
func (p *StaticProvider) Refresh() error {
	return nil
}

// FetchModels lists models from the OpenAI-compatible /models endpoint on the
// configured base with the pool-bound Bearer key — most static endpoints
// (OpenAI-compatible gateways) serve it. A gateway that hides the list
// errors, and the callers (models refresh / the Web add-provider preview)
// fall back to their configured/probed sets.
func (p *StaticProvider) FetchModels(ctx context.Context) ([]string, error) {
	return fetchModelsBearerContext(ctx, p.cfg, p.AuthHeaders)
}

// Quota: static providers have no measurable quota - always BillingUnknown.
// The Note is implementation-owned knowledge (this provider has no usage
// surface at all), so the CLI and Web UI can say so instead of rendering an
// empty unmeasured section. Billing/quota display is driven by what the
// implementation knows, never by the config `billing:` label.
func (p *StaticProvider) Quota() (*QuotaSnapshot, error) {
	return &QuotaSnapshot{
		Billing:      BillingUnknown,
		RemainingPct: -1,
		Notes:        []string{"static provider: no usage/quota surface"},
	}, nil
}

var errNotSupported = &notSupportedErr{}

type notSupportedErr struct{}

func (e *notSupportedErr) Error() string { return "not supported for this provider type" }

// upstreamIsCompass reports whether this static provider's configured
// upstream IS the compass gateway; only then does it speak compass's error
// dialect. Other static providers never inherit compass rules.
func (p *StaticProvider) upstreamIsCompass() bool {
	if p == nil || p.cfg == nil {
		return false
	}
	base, err := url.Parse(p.cfg.OpenAIBaseURL)
	return err == nil && strings.EqualFold(base.Hostname(), "compass.llm.shopee.io")
}

// TranslateError delegates to the compass dialect (thinking.type.adaptive
// rewrite, retcode-40403 model denial, 402 budget quota) only when the
// configured upstream is compass, so forwarding and probes read compass
// answers the same way.
func (p *StaticProvider) TranslateError(reply UpstreamReply) (Translation, bool) {
	if !p.upstreamIsCompass() {
		return Translation{}, false
	}
	return (AqpErrorTranslator{}).TranslateError(reply)
}

// ClassifyModelProbe lets a static OpenAI-compatible provider use the compass
// probe dialect only when its configured upstream IS compass. Other static
// providers never inherit the 502003 model-denial rule.
func (p *StaticProvider) ClassifyModelProbe(reply UpstreamReply) (Translation, bool) {
	if !p.upstreamIsCompass() {
		return Translation{}, false
	}
	return (AqpErrorTranslator{}).ClassifyModelProbe(reply)
}
