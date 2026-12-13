package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// F9 [P1]: CodexOAuthProvider.refreshLocked still appends up to 200 bytes of
// the raw non-200 OAuth response body to the returned error (which flows into
// serve.log and request log), violating AGENTS.md Redline 3 / provider AGENTS.md.
func TestRepro_CodexOAuthRefreshLeaksRawAuthBodyInError(t *testing.T) {
	const leakedSecret = "SUPER_SECRET_OAUTH_TOKEN_ECHO_12345"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","echo":"`+leakedSecret+`"}`)
	}))
	defer srv.Close()

	// Expired token blob forces refreshLocked on Refresh.
	expiredBlob := []byte(`{"tokens":{"access_token":"old","refresh_token":"rt-fake"}}`)
	store := &reproBlobStore{blob: expiredBlob}
	p := &CodexOAuthProvider{store: store, tokenURL: srv.URL}

	err := p.Refresh()
	if err == nil {
		t.Fatalf("expected error on 401 refresh")
	}
	if strings.Contains(err.Error(), leakedSecret) {
		t.Fatalf("BUG REPRODUCED: CodexOAuthProvider.refreshLocked leaked raw auth response body into error: %v", err)
	}
}

// F10 [P2/P1]: StepPlanErrorTranslator lacks a status gate on quota/concurrency
// wording, classifying 5xx responses as FaultRateLimited contrary to
// error_translator.go's "Budget wording on a 5xx belongs to the 5xx" rule.
func TestRepro_StepPlanErrorTranslator5xxMisclassifiedAsRateLimited(t *testing.T) {
	var tr StepPlanErrorTranslator
	for _, tc := range []struct {
		name string
		body string
	}{
		{"500 quota", `{"error":{"type":"insufficient_credit","message":"you have no left credit"}}`},
		{"503 concurrency", `{"error":{"type":"rate_limited","message":"concurrency reached, current: 5, limit: 5"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tr.TranslateError(UpstreamReply{Status: http.StatusInternalServerError, Body: []byte(tc.body)})
			if ok && got.Fault == FaultRateLimited {
				t.Fatalf("BUG REPRODUCED: StepPlanErrorTranslator classified HTTP 500 as %+v instead of leaving 5xx to 5xx handling", got)
			}
		})
	}
}

// P2 #12: AqpKeyProvider.RefreshKeyIfDue concurrent waiter waits for an
// in-flight mint; when that mint fails, mintedKey() falls back to the stale
// cached key and RefreshKeyIfDue returns (true, nil), reporting success on failure.
func TestRepro_AqpRefreshKeyIfDueConcurrentWaiterSwallowsFailure(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	store := &reproBlobStore{blob: []byte(`{"sso_session_cookie":"SSO_C=fake"}`)}
	p := NewAqpKeyProviderWithStore(srv.URL, store)
	p.ttl = time.Minute
	// Seed an already-due cached key so mintedKey() sees p.cached != "" after failed refresh.
	p.cached = "stale-key"
	p.mintedAt = time.Now().Add(-2 * time.Minute)

	var wg sync.WaitGroup
	var err0, err1 error
	var ok1 bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err0 = p.RefreshKeyIfDue(context.Background())
	}()
	<-started // leader is now in-flight inside mint

	// Waiter joins the in-flight mint via startMintLocked() returning owner=false.
	joined := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(joined)
		ok1, err1 = p.RefreshKeyIfDue(context.Background())
	}()
	<-joined
	// Spin on lock check until waiter has observed p.mintDone (it doesn't modify
	// state, so release after yielding to let waiter enter <-done; even simpler,
	// test with 16 concurrent waiters so at least one hits the in-flight channel).
	var burstWg sync.WaitGroup
	burstErrs := make([]error, 16)
	burstOKs := make([]bool, 16)
	for i := range burstErrs {
		burstWg.Add(1)
		go func(idx int) {
			defer burstWg.Done()
			burstOKs[idx], burstErrs[idx] = p.RefreshKeyIfDue(context.Background())
		}(i)
	}
	// Release after the HTTP server has been hit and waiters had a turn.
	close(release)
	wg.Wait()
	burstWg.Wait()

	if err0 == nil {
		t.Fatalf("leader unexpectedly succeeded")
	}
	swallowed := 0
	if ok1 && err1 == nil {
		swallowed++
	}
	for i := range burstErrs {
		if burstOKs[i] && burstErrs[i] == nil {
			swallowed++
		}
	}
	if swallowed > 0 {
		t.Fatalf("BUG REPRODUCED: %d concurrent waiter(s) in RefreshKeyIfDue returned (true, nil) despite in-flight mint failing (%v)", swallowed, err0)
	}
}

type reproBlobStore struct{ blob []byte }

func (s *reproBlobStore) Load() ([]byte, error) { return s.blob, nil }
func (s *reproBlobStore) Save(v []byte) error   { s.blob = v; return nil }
func (s *reproBlobStore) Delete() error         { s.blob = nil; return nil }
