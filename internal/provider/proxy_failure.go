package provider

import "model-proxy/internal/upstreamproxy"

// ProxyUnreachableText reports whether an error string — the text form,
// which is all quota snapshots keep — failed because its outbound proxy
// could not be dialed. Such a failure says nothing about the credential (the
// request never left the machine), yet its text can contain "auth" in the
// URL it tried to reach (codex: https://auth.openai.com/…), so credential
// classifiers must read this BEFORE their keywords: a stopped local proxy
// otherwise raises the re-login banner for a healthy credential
// (2026-12-01: 40 hours of codex "Auth error").
func ProxyUnreachableText(errStr string) bool {
	_, ok := upstreamproxy.ParseUnreachable(errStr)
	return ok
}
