package upstreamproxy

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

func TestParseUnreachableTextShapes(t *testing.T) {
	cases := []struct {
		text string
		want Unreachable
		ok   bool
	}{
		{`Get "https://chatgpt.com/backend-api/wham/usage": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused`,
			Unreachable{Proxy: "127.0.0.1:7897", Cause: "connection refused"}, true},
		{`codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp 10.0.0.2:3128: i/o timeout`,
			Unreachable{Proxy: "10.0.0.2:3128", Cause: "i/o timeout"}, true},
		{`Get "https://x/": proxyconnect tcp: dial tcp: lookup proxy.internal: no such host`,
			Unreachable{Proxy: "proxy.internal", Cause: "no such host"}, true},
		{`Get "https://x/": proxyconnect tcp: dial tcp [::1]:7897: connect: connection refused`,
			Unreachable{Proxy: "[::1]:7897", Cause: "connection refused"}, true},
		{`Get "https://x/": dial tcp 93.184.216.34:443: connect: connection refused`, Unreachable{}, false},
		{`HTTP 502: bad gateway`, Unreachable{}, false},
		{``, Unreachable{}, false},
	}
	for _, c := range cases {
		got, ok := ParseUnreachable(c.text)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseUnreachable(%q) = %+v, %v; want %+v, %v", c.text, got, ok, c.want, c.ok)
		}
	}
}

func TestUnreachableTypedAndTextAgreeOnADeadProxy(t *testing.T) {
	// A loopback port with nothing listening: the dial is refused at once.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	proxyURL, _ := url.Parse("http://" + addr)
	client := &http.Client{Transport: &http.Transport{Proxy: staticProxy(proxyURL)}, Timeout: 5 * time.Second}
	_, err = client.Get("http://upstream.invalid/")
	if err == nil {
		t.Fatal("a request through a dead proxy must fail")
	}
	typed, ok := AsUnreachable(err)
	if !ok {
		t.Fatalf("AsUnreachable(%v) = false", err)
	}
	parsed, ok := ParseUnreachable(err.Error())
	if !ok {
		t.Fatalf("ParseUnreachable(%q) = false", err.Error())
	}
	if typed != parsed {
		t.Errorf("typed %+v disagrees with the text twin %+v", typed, parsed)
	}
	if typed.Proxy != addr || typed.Cause != "connection refused" {
		t.Errorf("got %+v, want proxy %s / connection refused", typed, addr)
	}
	if _, ok := AsUnreachable(os.ErrNotExist); ok {
		t.Error("an unrelated error must not classify as a proxy failure")
	}
}

func TestUnreachableOwnerAndRedact(t *testing.T) {
	u := Unreachable{Proxy: "127.0.0.1:7897", Cause: "connection refused"}
	if got, want := u.Describe(), "Proxy 127.0.0.1:7897 is unreachable (connection refused)"; got != want {
		t.Errorf("Describe = %q, want %q", got, want)
	}
	if got, want := (Unreachable{}).Describe(), "The proxy is unreachable"; got != want {
		t.Errorf("Describe(empty) = %q, want %q", got, want)
	}
	own := "http://user:secret@127.0.0.1:7897"
	if !u.SetBy(own) || u.SetBy("off") || u.SetBy("") || u.SetBy("http://127.0.0.1:9999") || u.SetBy("http://127.0.0.1") {
		t.Errorf("SetBy must match only a setting naming the same proxy")
	}
	if got, want := u.Owner(own), "set by this provider's proxy_url"; got != want {
		t.Errorf("Owner(own) = %q, want %q", got, want)
	}
	if got, want := u.Owner(""), "not set on this provider (it inherits the global proxy, environment or system proxy)"; got != want {
		t.Errorf("Owner(none) = %q, want %q", got, want)
	}
	if got, want := Redact(own), "http://127.0.0.1:7897"; got != want {
		t.Errorf("Redact = %q, want %q", got, want)
	}
	if got, want := Redact("socks5://127.0.0.1:1080"), "socks5://127.0.0.1:1080"; got != want {
		t.Errorf("Redact(no userinfo) = %q, want %q", got, want)
	}
	if got, want := Redact("off"), "off"; got != want {
		t.Errorf("Redact(off) = %q, want %q", got, want)
	}
	if !IsOff("off") || !IsOff("DIRECT") || IsOff("http://127.0.0.1:7897") {
		t.Error("IsOff must accept the off/direct keywords only")
	}
}
