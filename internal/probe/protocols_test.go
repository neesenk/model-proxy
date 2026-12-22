package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// matrixImpl answers per-path so tests can steer each protocol leg's verdict.
type matrixImpl struct {
	stubImpl
	mu       sync.Mutex
	statusBy map[string]int
	bodies   map[string][]byte
	seen     map[string][]byte
}

func (m *matrixImpl) handler(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.seen[r.URL.Path] = b
	m.mu.Unlock()
	status := m.statusBy[r.URL.Path]
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if body := m.bodies[r.URL.Path]; body != nil {
		_, _ = w.Write(body)
	}
}

func newMatrixServer(t *testing.T, m *matrixImpl) *httptest.Server {
	t.Helper()
	m.seen = map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(m.handler))
	t.Cleanup(srv.Close)
	return srv
}

func legByName(results []LegResult, leg Leg) LegResult {
	for _, r := range results {
		if r.Leg == leg {
			return r
		}
	}
	return LegResult{Leg: leg}
}

func TestProbeModelProtocolsBasesAndBodies(t *testing.T) {
	m := &matrixImpl{statusBy: map[string]int{}}
	srv := newMatrixServer(t, m)
	prov := configdomain.Provider{OpenAIBaseURL: srv.URL, AnthropicBaseURL: srv.URL}
	results := ProbeModelProtocols(context.Background(), srv.Client(), prov, matrixImpl{}, "m")
	if len(results) != 3 {
		t.Fatalf("got %d leg results, want 3", len(results))
	}
	for _, r := range results {
		if !r.Probed || r.Status != 200 || r.Err != nil {
			t.Errorf("leg %s = %+v, want probed 200", r.Leg, r)
		}
	}
	// Each leg hit its canonical path with its generic body shape.
	for path, key := range map[string]string{
		"/chat/completions": "max_tokens",
		"/v1/messages":      "max_tokens",
		"/responses":        "max_output_tokens",
	} {
		body := string(m.seen[path])
		if !strings.Contains(body, key) {
			t.Errorf("%s body = %s, want %s key", path, body, key)
		}
	}
	// The responses leg must NOT carry anthropic/chat params.
	if strings.Contains(string(m.seen["/responses"]), "messages") {
		t.Errorf("responses body carries messages: %s", m.seen["/responses"])
	}
}

func TestProbeModelProtocolsUnconfiguredBasesNotProbed(t *testing.T) {
	m := &matrixImpl{statusBy: map[string]int{}}
	srv := newMatrixServer(t, m)
	// Only anthropic base configured: chat/responses unprobed, anthropic probed.
	prov := configdomain.Provider{AnthropicBaseURL: srv.URL}
	results := ProbeModelProtocols(context.Background(), srv.Client(), prov, matrixImpl{}, "m")
	if r := legByName(results, LegChat); r.Probed {
		t.Errorf("chat leg probed without openai base: %+v", r)
	}
	if r := legByName(results, LegResponses); r.Probed {
		t.Errorf("responses leg probed without openai base: %+v", r)
	}
	if r := legByName(results, LegAnthropic); !r.Probed || r.Status != 200 {
		t.Errorf("anthropic leg = %+v, want probed 200", r)
	}
	if len(m.seen) != 1 || m.seen["/v1/messages"] == nil {
		t.Errorf("server saw %v, want only /v1/messages", keysOf(m.seen))
	}
}

func TestProbeModelProtocolsPrefersImplDialectBody(t *testing.T) {
	// codex-shaped impl: ProbeRequest path /responses with a dialect body —
	// the responses leg must send THAT body, not the generic one.
	m := &matrixImpl{statusBy: map[string]int{}}
	srv := newMatrixServer(t, m)
	prov := configdomain.Provider{OpenAIBaseURL: srv.URL}
	results := ProbeModelProtocols(context.Background(), srv.Client(), prov, codexShapedImpl{}, "gpt-5.6")
	if r := legByName(results, LegResponses); !r.Probed || r.Status != 200 {
		t.Fatalf("responses leg = %+v", r)
	}
	got := string(m.seen["/responses"])
	if !strings.Contains(got, `"stream":true`) || !strings.Contains(got, `"input":[`) {
		t.Errorf("responses leg body = %s, want codex dialect (input list + stream:true)", got)
	}
}

func TestProbeModelProtocolsRetryPerLeg(t *testing.T) {
	// The anthropic leg rejects max_tokens once, then accepts the renamed
	// max_completion_tokens — the retry applies per leg.
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" {
			calls++
			b, _ := io.ReadAll(r.Body)
			if calls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"Unsupported parameter: 'max_tokens'. Use 'max_completion_tokens' instead."}}`))
				return
			}
			if !strings.Contains(string(b), "max_completion_tokens") {
				t.Errorf("retry body = %s, want max_completion_tokens", b)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	prov := configdomain.Provider{OpenAIBaseURL: srv.URL, AnthropicBaseURL: srv.URL}
	results := ProbeModelProtocols(context.Background(), srv.Client(), prov, matrixImpl{}, "gpt-5.5")
	if r := legByName(results, LegAnthropic); r.Status != 200 {
		t.Errorf("anthropic leg = %+v, want 200 after retry", r)
	}
	if calls != 2 {
		t.Errorf("anthropic calls = %d, want 2 (initial + retry)", calls)
	}
}

// TestProbeModelsBatchOrderAndConcurrency: the batch helper preserves input
// order and bounds MODEL-level concurrency — each model fans its own legs out
// concurrently (chat+responses here, no anthropic base), so HTTP-level
// in-flight can reach concurrency × legs but never more.
func TestProbeModelsBatchOrderAndConcurrency(t *testing.T) {
	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	reachedFull := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(reachedFull) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		atFull := inFlight == 4
		mu.Unlock()
		if atFull {
			release()
		}
		// Hold the first wave until all 4 legs (2 models × 2 legs) are in
		// flight simultaneously, deterministically proving concurrency without sleep.
		select {
		case <-reachedFull:
		case <-r.Context().Done():
		}
		mu.Lock()
		inFlight--
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer release()

	ids := []string{"m1", "m2", "m3", "m4", "m5"}
	prov := configdomain.Provider{OpenAIBaseURL: srv.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out := ProbeModels(ctx, srv.Client(), prov, matrixImpl{}, ids, 2)
	if len(out) != len(ids) {
		t.Fatalf("results = %d, want %d", len(out), len(ids))
	}
	for i, id := range ids {
		if out[i].ID != id {
			t.Errorf("results[%d].ID = %q, want %q (input order preserved)", i, out[i].ID, id)
		}
		if r := legByName(out[i].Legs, LegChat); r.Status != 200 {
			t.Errorf("results[%d] chat leg = %+v, want 200", i, r)
		}
	}
	// 2 models in flight × 2 probed legs each = 4; sequential execution would
	// hit at most 2, and a 3rd concurrent model would push it to 6.
	if maxInFlight != 4 {
		t.Errorf("max in-flight = %d, want exactly 4 (2 models × 2 legs)", maxInFlight)
	}
}

func keysOf(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// codexShapedImpl mimics CodexProvider's /responses dialect probe.
type codexShapedImpl struct{ stubImpl }

func (codexShapedImpl) ProbeRequest(modelID string) provider.ProbeRequest {
	body, _ := json.Marshal(map[string]any{
		"model":  modelID,
		"input":  []map[string]string{{"role": "user", "content": "hi"}},
		"stream": true,
	})
	return provider.ProbeRequest{Method: http.MethodPost, Path: "/responses", Body: body}
}

func TestDoBodyLimitAndAccept(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", got)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat("x", 100)))
	}))
	defer srv.Close()
	rep, err := Do(context.Background(), srv.Client(),
		configdomain.Provider{OpenAIBaseURL: srv.URL}, stubImpl{},
		Request{BaseURL: srv.URL, Path: "/chat/completions", Accept: "text/event-stream", BodyLimit: 10})
	if err != nil || rep.Status != 200 {
		t.Fatalf("Do = %+v, %v", rep, err)
	}
	if len(rep.Body) != 10 {
		t.Errorf("body len = %d, want capped at 10", len(rep.Body))
	}
	if rep.Latency <= 0 {
		t.Errorf("Latency = %v, want measured", rep.Latency)
	}
}

func TestAttachProbeToolShapesPerLeg(t *testing.T) {
	cases := []struct {
		leg     Leg
		body    string
		wantKey string // distinguishing key inside the tool object
	}{
		{LegChat, `{"model":"m","messages":[]}`, "function"},
		{LegAnthropic, `{"model":"m","messages":[],"max_tokens":1}`, "input_schema"},
		{LegResponses, `{"model":"m","input":"hi"}`, "parameters"},
	}
	for _, c := range cases {
		out := attachProbeTool([]byte(c.body), c.leg)
		var doc map[string]any
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("%s: result not JSON: %v", c.leg, err)
		}
		if doc["model"] != "m" {
			t.Errorf("%s: original fields lost: %s", c.leg, out)
		}
		tools, ok := doc["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Fatalf("%s: tools = %v, want exactly one declaration", c.leg, doc["tools"])
		}
		tool := tools[0].(map[string]any)
		if c.leg == LegChat {
			if _, ok := tool["function"].(map[string]any); !ok {
				t.Errorf("chat leg: tool missing function envelope: %v", tool)
			}
		} else if _, ok := tool[c.wantKey]; !ok {
			t.Errorf("%s leg: tool missing %q: %v", c.leg, c.wantKey, tool)
		}
	}
	// Unparseable body passes through unchanged.
	raw := []byte("not-json")
	if got := attachProbeTool(raw, LegChat); string(got) != string(raw) {
		t.Errorf("invalid body must pass through, got %s", got)
	}
}

func TestProbeLegAttachesToolsToDialectBody(t *testing.T) {
	// A provider dialect body (path matches the leg) wins, but the tool
	// declaration must still be merged in — the tools-attached measurement
	// applies to dialect legs too.
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		fmt.Fprint(w, `{"choices":[]}`)
	}))
	defer srv.Close()
	impl := dialectImpl{path: "/chat/completions", body: `{"model":"m","dialect":true}`}
	prov := configdomain.Provider{OpenAIBaseURL: srv.URL}
	res := probeLeg(context.Background(), srv.Client(), prov, impl, impl.ProbeRequest("m"), "m", LegChat)
	if !res.Probed || res.Status != 200 {
		t.Fatalf("probeLeg = %+v, want probed 200", res)
	}
	var doc map[string]any
	if err := json.Unmarshal(gotBody, &doc); err != nil {
		t.Fatalf("upstream got non-JSON: %s", gotBody)
	}
	if doc["dialect"] != true {
		t.Errorf("dialect body lost: %s", gotBody)
	}
	if _, ok := doc["tools"].([]any); !ok {
		t.Errorf("tools not attached to dialect body: %s", gotBody)
	}
}

type dialectImpl struct {
	stubImpl
	path, body string
}

func (d dialectImpl) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{Method: http.MethodPost, Path: d.path, Body: []byte(d.body)}
}

// TestLegsSummary: the drop reason a models refresh reports renders every
// leg of the dropped model — unprobed legs say why, transport errors carry
// their error, HTTP answers their status plus the error body's short
// "code: message" (the upstream's trailing request id stripped).
func TestLegsSummary(t *testing.T) {
	legs := []LegResult{
		{Leg: LegChat, Probed: true, Status: 404, Body: []byte(`{"error":{"code":"model_not_found","message":"The model does not exist. Request id: 7f3a9c"}}`)},
		{Leg: LegAnthropic, Probed: false},
		{Leg: LegResponses, Probed: true, Err: errors.New("dial tcp: i/o timeout")},
		{Leg: Leg("decisions"), Probed: true, Status: 503, Body: []byte(`<html>busy</html>`)},
	}
	want := "chat HTTP 404: model_not_found: The model does not exist. / anthropic not probed (no base) / responses dial tcp: i/o timeout / decisions HTTP 503"
	if got := LegsSummary(legs); got != want {
		t.Fatalf("LegsSummary =\n%s\nwant\n%s", got, want)
	}
	if got := LegsSummary(nil); got != "" {
		t.Fatalf("LegsSummary(nil) = %q, want an empty summary", got)
	}
}

type panicImpl struct{ stubImpl }

func (panicImpl) AuthHeaders(*http.Request) error { panic("boom") }

// Both fan-outs rethrow a probe goroutine's panic on the caller's goroutine,
// after every sibling is done, carrying the origin stack.
func TestProbeFanOutRethrowsPanicOnCaller(t *testing.T) {
	prov := configdomain.Provider{OpenAIBaseURL: "http://127.0.0.1:1", AnthropicBaseURL: "http://127.0.0.1:1"}
	for name, call := range map[string]func(){
		"legs": func() { ProbeModelProtocols(context.Background(), http.DefaultClient, prov, panicImpl{}, "m") },
		"models": func() {
			ProbeModels(context.Background(), http.DefaultClient, prov, panicImpl{}, []string{"a", "b"}, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				relayed, ok := recover().(*relayedPanic)
				if !ok {
					t.Fatal("caller did not receive the relayed panic")
				}
				if relayed.value != "boom" || !strings.Contains(relayed.String(), "panicImpl.AuthHeaders") {
					t.Fatalf("relayed panic lost its origin: %s", relayed)
				}
			}()
			call()
		})
	}
}
