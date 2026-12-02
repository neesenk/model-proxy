package provider

import (
	"errors"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

func TestProxyUnreachableText(t *testing.T) {
	if !ProxyUnreachableText(`codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused`) {
		t.Error("a proxy-dial failure must be recognized even when the URL contains 'auth'")
	}
	if ProxyUnreachableText("HTTP 401: unauthorized") || ProxyUnreachableText(`Get "https://x/": dial tcp 127.0.0.1:443: connect: connection refused`) || ProxyUnreachableText("") {
		t.Error("other failures must not classify as proxy-unreachable")
	}
}

func TestUnreachableProxyHint(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7897}, Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}
	err := &url.Error{Op: "Post", URL: "https://auth.openai.com/oauth/token", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: dial}}
	if got, want := unreachableProxyHint(err, "codex"), "Proxy 127.0.0.1:7897 is unreachable (connection refused) — fix: model-proxy provider set codex --proxy-url <URL|off|inherit>"; got != want {
		t.Errorf("hint = %q, want %q", got, want)
	}
	if unreachableProxyHint(errors.New("HTTP 502"), "codex") != "" {
		t.Error("a non-proxy failure gets no hint")
	}
}
