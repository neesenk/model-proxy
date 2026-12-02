package upstreamproxy

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// Unreachable describes a call that failed because its outbound proxy could
// not be dialed: nothing was sent, so the upstream and the credential were
// never consulted. Proxy is the proxy's host:port — just the host when only
// its name was known, a lookup failure — and never userinfo; Cause is the
// dial error in plain words ("connection refused", "i/o timeout", "no such
// host").
type Unreachable struct {
	Proxy string
	Cause string
}

// AsUnreachable reports whether err is a proxy-dial failure, reading the
// typed form net/http produces: transport.go wraps every failed dial to an
// http, https or socks5 proxy in a net.OpError{Op: "proxyconnect"} whose Err
// is the dial's own OpError.
func AsUnreachable(err error) (Unreachable, bool) {
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "proxyconnect" || op.Err == nil {
		return Unreachable{}, false
	}
	u := Unreachable{Cause: rootCause(op.Err)}
	var dial *net.OpError
	if errors.As(op.Err, &dial) {
		if dial.Addr != nil {
			u.Proxy = dial.Addr.String()
		}
		var dns *net.DNSError
		if errors.As(dial.Err, &dns) {
			if dns.Name != "" {
				u.Proxy = dns.Name
			}
			if dns.Err != "" {
				u.Cause = dns.Err
			}
		}
	}
	return u, true
}

// ParseUnreachable is AsUnreachable for text: quota snapshots and
// request-log legs keep only the error string. It reads
// "proxyconnect <net>: dial <net> <addr>: <cause>" — or, when the proxy's
// name does not resolve, "proxyconnect <net>: dial <net>: lookup <host>:
// <cause>" — wherever it sits inside the text. The pure.js twin
// (proxyUnreachable) parses the same shapes.
func ParseUnreachable(text string) (Unreachable, bool) {
	const marker = "proxyconnect "
	i := strings.Index(text, marker)
	if i < 0 {
		return Unreachable{}, false
	}
	rest := text[i+len(marker):]
	const dial = ": dial "
	j := strings.Index(rest, dial)
	if j < 0 {
		return Unreachable{}, false
	}
	rest = rest[j+len(dial):]
	// The dial's network ("tcp") runs up to the next space; what follows is
	// either "<addr>: <cause>" or "lookup <host>: <cause>".
	k := strings.Index(rest, " ")
	if k < 0 {
		return Unreachable{}, false
	}
	rest = strings.TrimLeft(rest[k+1:], " ")
	u := Unreachable{}
	if strings.HasPrefix(rest, "lookup ") {
		hostCause := strings.TrimPrefix(rest, "lookup ")
		if k := strings.Index(hostCause, ": "); k >= 0 {
			u.Proxy, u.Cause = hostCause[:k], hostCause[k+2:]
		} else {
			u.Cause = hostCause
		}
	} else if k := strings.Index(rest, ": "); k >= 0 {
		// The address runs to the first ": " — an IPv6 literal is bracketed,
		// so its own colons never precede a space.
		u.Proxy, u.Cause = rest[:k], rest[k+2:]
	} else {
		u.Cause = rest
	}
	u.Proxy = strings.TrimSpace(u.Proxy)
	u.Cause = strings.TrimSpace(strings.TrimPrefix(u.Cause, "connect: "))
	if u.Proxy == "" && u.Cause == "" {
		return Unreachable{}, false
	}
	return u, true
}

// Describe is the what-and-why half of the operator explanation.
func (u Unreachable) Describe() string {
	what := "The proxy is unreachable"
	if u.Proxy != "" {
		what = "Proxy " + u.Proxy + " is unreachable"
	}
	if u.Cause != "" {
		what += " (" + u.Cause + ")"
	}
	return what
}

// SetBy reports whether providerSetting — a provider's own proxy_url — names
// the proxy that could not be dialed.
func (u Unreachable) SetBy(providerSetting string) bool {
	if u.Proxy == "" || providerSetting == "" || IsOff(providerSetting) {
		return false
	}
	parsed, err := url.Parse(strings.TrimSpace(providerSetting))
	if err != nil || parsed.Host == "" {
		return false
	}
	if u.Proxy == parsed.Host {
		return true
	}
	host, _, err := net.SplitHostPort(parsed.Host)
	return err == nil && u.Proxy == host
}

// Owner is the whose-setting half of the operator explanation.
func (u Unreachable) Owner(providerSetting string) string {
	if u.SetBy(providerSetting) {
		return "set by this provider's proxy_url"
	}
	return "not set on this provider (it inherits the global proxy, environment or system proxy)"
}

// rootCause unwraps to the innermost error: "connect: connection refused"
// reads better as "connection refused".
func rootCause(err error) string {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err.Error()
		}
		err = next
	}
}
