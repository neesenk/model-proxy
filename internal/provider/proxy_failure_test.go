package provider

import "testing"

func TestProxyUnreachableText(t *testing.T) {
	if !ProxyUnreachableText(`codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused`) {
		t.Error("a proxy-dial failure must be recognized even when the URL contains 'auth'")
	}
	if ProxyUnreachableText("HTTP 401: unauthorized") || ProxyUnreachableText(`Get "https://x/": dial tcp 127.0.0.1:443: connect: connection refused`) || ProxyUnreachableText("") {
		t.Error("other failures must not classify as proxy-unreachable")
	}
}
