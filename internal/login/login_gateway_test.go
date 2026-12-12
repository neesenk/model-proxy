package login

import (
	"net/http"
	"net/url"
	"testing"

	"model-proxy/internal/provider"
)

func TestPublicCookies(t *testing.T) {
	// nil jar -> nil.
	c := &AqpClient{Base: provider.AqpBase}
	if got := c.PublicCookies(); got != nil {
		t.Errorf("PublicCookies(nil jar)=%v want nil", got)
	}
	// Fresh client with empty jar -> empty.
	if got := NewAqpClient().PublicCookies(); len(got) != 0 {
		t.Errorf("PublicCookies(empty jar)=%v want empty", got)
	}
	// With a cookie set on the jar for c.base.
	u, _ := url.Parse(provider.AqpBase)
	c2 := NewAqpClient()
	c2.Jar.SetCookies(u, []*http.Cookie{{Name: provider.SsoCookieName, Value: "v"}})
	got := c2.PublicCookies()
	if len(got) != 1 || got[0].Name != provider.SsoCookieName {
		t.Errorf("PublicCookies=%+v want [%s=v]", got, provider.SsoCookieName)
	}
}
