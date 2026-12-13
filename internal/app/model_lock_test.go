package app

import (
	"context"
	"io"
	configdomain "model-proxy/internal/config"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// postStatus is post() with the status code returned (for asserting committed
// upstream errors).
func postStatus(t *testing.T, url, body string) int {
	t.Helper()
	code, _ := post(t, url, body)
	return code
}

func modelLockCfg(primaryURL, fallbackURL string) *configdomain.Config {
	return &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"primary":  {OpenAIBaseURL: primaryURL, Provider: testProviderID},
			"fallback": {OpenAIBaseURL: fallbackURL, Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"m1": {
				{Provider: "primary", Model: "m1", Priority: 1},
				{Provider: "fallback", Model: "m1", Priority: 2},
			},
			"m2": {
				{Provider: "primary", Model: "m2", Priority: 1},
			},
		},
		Scheduling: configdomain.Scheduling{
			CircuitThreshold: 3, CircuitCooldown: "50ms", RateLimitBackoff: "10s",
			UpstreamTimeout: "5s", StickyDwell: "0s", ModelLockout: "10m",
		},
	}
}

func newModelLockProxy(t *testing.T, cfg *configdomain.Config) (*Proxy, *httptest.Server) {
	t.Helper()
	p := newTestProxy(t, cfg)
	p.providers["primary"] = &testProv{key: "p"}
	p.providers["fallback"] = &testProv{key: "f"}
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(px.Close)
	return p, px
}

func (p *Proxy) modelLockState(provider, model string) (failures int, locked bool) {
	for _, entry := range p.runtimeState.Dashboard(time.Now()).ModelLocks[provider] {
		if entry.Model == model {
			return entry.Failures, true
		}
	}
	return 0, false
}

// TestModelLock_404FailsOverWithoutCircuit: a 404 on the primary's model fails
// over to the fallback (client still gets 200), locks ONLY (primary, m1), and
// never touches the primary's circuit — its other model m2 keeps serving.
func TestModelLock_404FailsOverWithoutCircuit(t *testing.T) {
	primary := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 404, `{"error":"model not found"}`, nil, 0
	}))
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, `{"ok":true}`, nil, 0
	}))
	cfg := modelLockCfg(primary.srv.URL, fallback.srv.URL)
	p, px := newModelLockProxy(t, cfg)

	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`); st != 200 {
		t.Fatalf("m1 request: status = %d, want 200 (failover to fallback)", st)
	}
	if got := primary.hits(); got != 1 {
		t.Errorf("primary hits = %d, want 1", got)
	}
	if got := fallback.hits(); got != 1 {
		t.Errorf("fallback hits = %d, want 1", got)
	}
	failures, locked := p.modelLockState("primary", "m1")
	if !locked || failures != 1 {
		t.Errorf("model lock (primary,m1): failures=%d locked=%v, want 1,true", failures, locked)
	}
	// Circuit must NOT be poisoned.
	if h, ok := p.runtimeState.Dashboard(time.Now()).Providers["primary"]; ok &&
		h.ConsecutiveFailures != 0 {
		t.Errorf("primary circuit poisoned by model failure: %+v", h)
	}

	// Next m1 request skips the locked model entirely.
	postOK(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	if got := primary.hits(); got != 1 {
		t.Errorf("primary hits after lock = %d, want 1 (locked model skipped)", got)
	}
	if got := fallback.hits(); got != 2 {
		t.Errorf("fallback hits = %d, want 2", got)
	}
}

// TestModelLock_OtherModelUnaffected: with (primary, m1) locked, the primary's
// OTHER model m2 is still served by the primary (no account-level damage).
// Uses a primary that 404s only m1 and serves m2.
func TestModelLock_OtherModelUnaffected(t *testing.T) {
	primary := newHitFakeUpstream(t, hitScript(func(c int) (int, string, http.Header, time.Duration) {
		if c == 1 {
			return 404, `{"error":"model not found"}`, nil, 0 // the m1 request
		}
		return 200, `{"ok":true}`, nil, 0
	}))
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, `{"ok":true}`, nil, 0
	}))
	cfg := modelLockCfg(primary.srv.URL, fallback.srv.URL)
	_, px := newModelLockProxy(t, cfg)

	postOK(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`) // 404 → lock (primary,m1)
	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m2","messages":[]}`); st != 200 {
		t.Fatalf("m2 request: status = %d, want 200 (primary still serves m2)", st)
	}
	if got := primary.hits(); got != 2 {
		t.Errorf("primary hits = %d, want 2 (m2 must reach the primary despite the m1 lock)", got)
	}
}

// TestModelLock_LastTargetCommitsUpstreamError: on a single-target route the
// upstream 404 commits unchanged (no opaque 502), while the lock is recorded
// for subsequent requests.
func TestModelLock_LastTargetCommitsUpstreamError(t *testing.T) {
	primary := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 404, `{"error":"model not found"}`, nil, 0
	}))
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, `{"ok":true}`, nil, 0
	}))
	cfg := modelLockCfg(primary.srv.URL, fallback.srv.URL)
	p, px := newModelLockProxy(t, cfg)

	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m2","messages":[]}`); st != 404 {
		t.Errorf("single-target 404: status = %d, want 404 (upstream error committed)", st)
	}
	if got := fallback.hits(); got != 0 {
		t.Errorf("fallback hits = %d, want 0 (m2 routes only to primary)", got)
	}
	if _, locked := p.modelLockState("primary", "m2"); !locked {
		t.Error("(primary,m2) should be locked after the committed 404")
	}
}

// TestModelLock_ModelDenied400: a 400 "no access to model" locks the model and
// fails over; an unrelated 400 (bad request) commits without locking.
func TestModelLock_ModelDenied400(t *testing.T) {
	primary := newHitFakeUpstream(t, hitScript(func(c int) (int, string, http.Header, time.Duration) {
		if c == 1 {
			return 400, `{"error":"You do not have access to model m1"}`, nil, 0
		}
		return 400, `{"error":"max_tokens is too large"}`, nil, 0
	}))
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, `{"ok":true}`, nil, 0
	}))
	cfg := modelLockCfg(primary.srv.URL, fallback.srv.URL)
	p, px := newModelLockProxy(t, cfg)

	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`); st != 200 {
		t.Fatalf("denied 400: status = %d, want 200 (failover)", st)
	}
	if _, locked := p.modelLockState("primary", "m1"); !locked {
		t.Error("(primary,m1) should be locked after model-denied 400")
	}

	// An ordinary 400 on m2 (single target) commits and does NOT lock.
	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m2","messages":[]}`); st != 400 {
		t.Errorf("ordinary 400: status = %d, want 400 (committed unchanged)", st)
	}
	if _, locked := p.modelLockState("primary", "m2"); locked {
		t.Error("(primary,m2) must NOT be locked by an ordinary 400")
	}
}

// TestModelLock_SuccessClears: after the lockout expires, a served response
// from the same (provider, model) clears the lock.
func TestModelLock_SuccessClears(t *testing.T) {
	primary := newHitFakeUpstream(t, hitScript(func(c int) (int, string, http.Header, time.Duration) {
		if c == 1 {
			return 404, `{"error":"model not found"}`, nil, 0
		}
		return 200, `{"ok":true}`, nil, 0 // recovered
	}))
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, `{"ok":true}`, nil, 0
	}))
	cfg := modelLockCfg(primary.srv.URL, fallback.srv.URL)
	cfg.Scheduling.ModelLockout = "50ms"
	p, px := newModelLockProxy(t, cfg)

	postOK(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`) // 404 → lock
	if _, locked := p.modelLockState("primary", "m1"); !locked {
		t.Fatal("expected (primary,m1) locked")
	}
	// Lockout expiry is observable — poll instead of sleeping a fixed 80ms.
	waitUntil(t, "model lockout expiry", func() bool {
		_, locked := p.modelLockState("primary", "m1")
		return !locked
	})
	postOK(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`) // primary serves → clear
	if _, locked := p.modelLockState("primary", "m1"); locked {
		t.Error("model lock should be cleared after a served response")
	}
}

// TestEmpty200_PreflightFailsOver: a 200 with Content-Length: 0 is caught
// BEFORE commit — the client gets the fallback's real answer, the model is
// locked, and the account's circuit stays clean.
func TestEmpty200_PreflightFailsOver(t *testing.T) {
	primary := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, ``, nil, 0 // Go serves this as Content-Length: 0
	}))
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, `{"ok":true}`, nil, 0
	}))
	cfg := modelLockCfg(primary.srv.URL, fallback.srv.URL)
	p, px := newModelLockProxy(t, cfg)

	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`); st != 200 {
		t.Fatalf("status = %d, want 200 (fallback served)", st)
	}
	if got := fallback.hits(); got != 1 {
		t.Errorf("fallback hits = %d, want 1 (empty 200 failed over)", got)
	}
	if _, locked := p.modelLockState("primary", "m1"); !locked {
		t.Error("(primary,m1) should be locked after the empty 200")
	}
	if h, ok := p.runtimeState.Dashboard(time.Now()).Providers["primary"]; ok &&
		h.ConsecutiveFailures != 0 {
		t.Errorf("circuit poisoned by empty 200: %+v", h)
	}

	// Next request skips the locked model.
	postOK(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	if got := primary.hits(); got != 1 {
		t.Errorf("primary hits = %d, want 1 (locked after empty 200)", got)
	}
}

// TestEmpty200_PostCommitLearned: a chunked (no Content-Length) 200 that
// streams zero bytes commits to the client — it can't be recalled — but the
// failure is learned post-commit and the NEXT request fails over.
func TestEmpty200_PostCommitLearned(t *testing.T) {
	var pHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		pHits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		if f, ok := w.(http.Flusher); ok {
			f.Flush() // commits chunked encoding with zero data bytes
		}
	}))
	defer primary.Close()
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, `{"ok":true}`, nil, 0
	}))
	cfg := modelLockCfg(primary.URL, fallback.srv.URL)
	p, px := newModelLockProxy(t, cfg)

	if st := postStatus(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`); st != 200 {
		t.Fatalf("status = %d, want 200 (empty stream committed)", st)
	}
	if got := fallback.hits(); got != 0 {
		t.Errorf("fallback hits = %d, want 0 (first empty stream commits)", got)
	}
	if _, locked := p.modelLockState("primary", "m1"); !locked {
		t.Error("(primary,m1) should be locked by the post-commit zero-byte 200")
	}

	postOK(t, px.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`) // fails over now
	if got := pHits.Load(); got != 1 {
		t.Errorf("primary hits = %d, want 1 (locked after post-commit learning)", got)
	}
	if got := fallback.hits(); got != 1 {
		t.Errorf("fallback hits = %d, want 1", got)
	}
}

// TestEmpty200_ClientCancelNoLock (P1-1c): a client that disconnects before
// the first byte must NOT produce a model lock — zero bytes streamed in that
// case means "client gone", not "empty upstream body".
func TestEmpty200_ClientCancelNoLock(t *testing.T) {
	arrived := make(chan struct{}, 1)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		if f, ok := w.(http.Flusher); ok {
			f.Flush() // headers committed; body streams zero bytes while open
		}
		select {
		case arrived <- struct{}{}:
		default:
		}
		// Hold open until the proxy cancels the upstream request on client disconnect.
		<-r.Context().Done()
	}))
	defer primary.Close()
	fallback := newHitFakeUpstream(t, hitScript(func(int) (int, string, http.Header, time.Duration) {
		return 200, `{"ok":true}`, nil, 0
	}))
	cfg := modelLockCfg(primary.URL, fallback.srv.URL)
	p, px := newModelLockProxy(t, cfg)
	// Seed a single non-tripping failure (threshold=3) so we can observe
	// executor.go's RecordSuccess right before commit() — ensuring cancel()
	// never races ahead of the proxy receiving primary's 200 headers on slow CI.
	p.runtimeState.RecordFailure("primary", 3, time.Minute, 0, p.SnapshotRuntime().Generation)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, px.URL+"/v1/chat/completions", stringReader(`{"model":"m1","messages":[],"stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never received request")
	}
	waitCommit := time.NewTicker(2 * time.Millisecond)
	commitDeadline := time.Now().Add(3 * time.Second)
	committedHeaders := false
	for time.Now().Before(commitDeadline) {
		if h, ok := p.runtimeState.Dashboard(time.Now()).Providers["primary"]; !ok || h.ConsecutiveFailures == 0 {
			committedHeaders = true
			break
		}
		<-waitCommit.C
	}
	waitCommit.Stop()
	if !committedHeaders {
		t.Fatal("proxy never observed primary's 200 headers before cancel")
	}
	cancel()
	<-done
	// Deterministic hand-off, not a fixed sleep: the zero-byte learning
	// decision happens in the executor right before Effects.Committed fires the
	// request's "end" event, so once that event appears the lock decision for
	// this request is final. The upstream handler holds the stream open until
	// r.Context().Done(), so cancel() forces the client-disconnect path.
	committed := func() bool {
		for _, e := range p.events.Snapshot() {
			if e.Type == "end" && e.Provider == "primary" {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !committed() {
		time.Sleep(5 * time.Millisecond)
	}
	if !committed() {
		t.Fatal("committed stream never produced an end event — cancel path did not settle")
	}
	n := 0
	for _, locks := range p.runtimeState.Dashboard(time.Now()).ModelLocks {
		n += len(locks)
	}
	if n != 0 {
		t.Errorf("client disconnect must NOT lock the model, got %d lock(s)", n)
	}
}
