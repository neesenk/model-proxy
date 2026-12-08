package app

import (
	"testing"
	"time"
)

func TestModelRefreshRuntimeClientCapsProbeTimeout(t *testing.T) {
	cfg := proxyTestConfig("http://127.0.0.1:1")
	cfg.Scheduling.UpstreamTimeout = "1800s"
	p := newTestProxy(t, cfg)
	ports := p.adminPorts(func() string { return "" }, nil, nil, nil)
	if got := ports.ModelRefreshRuntime("up").Client.Timeout; got != 30*time.Second {
		t.Fatalf("refresh probe timeout = %s, want 30s (upstream_timeout is only an upper bound)", got)
	}

	cfg2 := proxyTestConfig("http://127.0.0.1:1")
	cfg2.Scheduling.UpstreamTimeout = "2500ms"
	p = newTestProxy(t, cfg2)
	ports = p.adminPorts(func() string { return "" }, nil, nil, nil)
	if got := ports.ModelRefreshRuntime("up").Client.Timeout; got != 2500*time.Millisecond {
		t.Fatalf("refresh probe timeout = %s, want the shorter configured 2.5s", got)
	}
}
