package provider

import (
	"net/url"
	"strings"
)

// ClassifyModelProbe lets a static OpenAI-compatible provider use the compass
// probe dialect only when its configured upstream IS compass. Other static
// providers never inherit the 502003 model-denial rule.
func (p *StaticProvider) ClassifyModelProbe(reply UpstreamReply) (Translation, bool) {
	if p == nil || p.cfg == nil {
		return Translation{}, false
	}
	base, err := url.Parse(p.cfg.OpenAIBaseURL)
	if err != nil || !strings.EqualFold(base.Hostname(), "compass.llm.shopee.io") {
		return Translation{}, false
	}
	return (AqpErrorTranslator{}).ClassifyModelProbe(reply)
}
