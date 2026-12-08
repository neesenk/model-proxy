package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

type quotaProbeProv struct {
	testProv
	provider.ZhipuErrorTranslator
}

func wireRetryTestProxy(t *testing.T, upstream string) *Proxy {
	t.Helper()
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"p": {OpenAIBaseURL: upstream, Provider: "static", Models: []string{"m"}},
	}}
	p := newTestProxy(t, cfg)
	p.setWireCaps("p", wireCaps{BaseURL: upstream, Chat: runtimewire.Yes, Responses: runtimewire.Yes, ProbedAt: time.Now(), ProbeVersion: runtimewire.ProbeVersion})
	old := wireProbeRetryDelays
	wireProbeRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { wireProbeRetryDelays = old })
	return p
}

func TestWireProbeRetryNeededSkipsUnavailableProvider(t *testing.T) {
	p := wireRetryTestProxy(t, "http://127.0.0.1:1")
	p.providers["p"] = nil
	p.wireCaps = runtimewire.Store{}
	if p.wireProbeRetryNeeded() {
		t.Fatal("a provider with no runnable impl must not schedule empty retry passes")
	}
}

func TestWireProbeRetryChainResolvesTransientUnknown(t *testing.T) {
	var chatHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/chat/completions" {
			if chatHits.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"No available capacity was found for the model"}}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()
	p := wireRetryTestProxy(t, up.URL)
	p.providers["p"] = &testProv{key: "k"}

	p.runWireProbeRetryChain()

	if got := chatHits.Load(); got != 3 {
		t.Fatalf("chat probe hits = %d, want 3 (initial + two retries)", got)
	}
	matrix, ok := p.modelCaps.Get("p", "m")
	if !ok || matrix.Chat != runtimewire.Yes {
		t.Fatalf("final chat verdict = %+v, %v; want yes", matrix, ok)
	}
	if p.wireProbeRetryNeeded() {
		t.Fatal("a concluded matrix must not schedule more retries")
	}
}

func TestWireProbeRetryChainDoesNotRetryQuota(t *testing.T) {
	var chatHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/chat/completions" {
			chatHits.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":"1113","message":"余额不足或无可用资源包,请充值。"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()
	p := wireRetryTestProxy(t, up.URL)
	p.providers["p"] = &quotaProbeProv{testProv: testProv{key: "k"}}

	p.runWireProbeRetryChain()

	if got := chatHits.Load(); got != 1 {
		t.Fatalf("quota chat probe hits = %d, want exactly 1", got)
	}
	matrix, ok := p.modelCaps.Get("p", "m")
	if !ok || matrix.Chat != runtimewire.Unknown || matrix.ChatCause != runtimewire.ModelLegQuota {
		t.Fatalf("quota leg = %+v, %v; want unknown/quota", matrix, ok)
	}
	if p.wireProbeRetryNeeded() {
		t.Fatal("quota unknown must not schedule a transient retry")
	}
}
