package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/accounts"
	logincore "model-proxy/internal/login"
	"model-proxy/internal/provider"
)

// TestLogin_FullFlowWithMockAQP drives the entire real SSO flow shape
// (bootstrap → loopback signal → poll → get_or_generate) against a mock Aqp
// backend that mimics the real /auth/login 401 + /auth/info 200 contract.
func TestLogin_FullFlowWithMockAqp(t *testing.T) {
	cookieVal := "fake-sso-c-cookie-value"

	var infoCalls int
	aqp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/compass-api/v1/auth/login":
			// Bootstrap: 401 + SSO_A cookie + result login URL.
			http.SetCookie(w, &http.Cookie{Name: "SSO_A", Value: "anon-key"})
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"status":401,"result":"http://soup.test/login/google_login?anonymous_sso_key=anon-key&next="}`)
		case "/compass-api/v1/auth/info":
			infoCalls++
			// Reject until SSO_C is set (post-login); after the loopback fires we
			// simulate the authenticated state by setting SSO_C.
			hasC := false
			for _, c := range r.Cookies() {
				if c.Name == "SSO_C" {
					hasC = true
				}
			}
			if !hasC && infoCalls < 2 {
				// First poll: emulate "login done" by setting SSO_C now.
				http.SetCookie(w, &http.Cookie{Name: "SSO_C", Value: cookieVal})
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "SSO_C", Value: cookieVal})
			w.Header().Set("content-type", "application/json")
			fmt.Fprint(w, `{"retcode":0,"message":"ok","data":{"user":{"userid":1,"email":"tester@shopee.io","is_active":true}}}`)
		case "/api/v1/cqp/ccswitch/api_key/get_or_generate":
			// fetchAPIKeyAt must set the SSO cookie explicitly (the jar's cookies
			// are scoped to /compass-api and don't match this path) — deleting
			// that header would 401 in production.
			if got := r.Header.Get("Cookie"); got != "SSO_C="+cookieVal {
				t.Errorf("get_or_generate Cookie=%q, want %q", got, "SSO_C="+cookieVal)
			}
			w.Header().Set("content-type", "application/json")
			fmt.Fprint(w, `{"retcode":0,"data":{"generated":true,"api_key":"managed-aqp-key-xyz","quota_type":"enterprise","project_id":"proj-123","employee_email":"tester@shopee.io","employee_user_id":"1","employee_role":"engineer","business_name":"Shopee"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer aqp.Close()

	jar, _ := cookiejar.New(nil)
	c := &logincore.AqpClient{
		Base: aqp.URL,
		HTTP: &http.Client{Jar: jar},
		Jar:  jar,
	}

	// 1. Bootstrap: get the login URL (401 + result).
	loginURL, err := c.BootstrapAtContext(context.Background(), aqp.URL+"/compass-api/v1/auth/login")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if !strings.Contains(loginURL, "google_login") || !strings.Contains(loginURL, "next=") {
		t.Fatalf("loginURL=%q", loginURL)
	}

	// 2. Loopback: simulate the browser hitting the callback after login.
	ls, err := NewLoopbackServer()
	if err != nil {
		t.Fatal(err)
	}
	if err := ls.Start(); err != nil {
		t.Fatal(err)
	}
	defer ls.Stop()
	cbDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest("GET", ls.CallbackURL(), nil)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			cbDone <- err
			return
		}
		_ = resp.Body.Close()
		cbDone <- nil
	}()
	select {
	case <-ls.CookieCh:
	case err := <-ls.ErrCh:
		t.Fatalf("wait callback: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("wait callback: timed out")
	}
	if err := <-cbDone; err != nil {
		t.Logf("callback request: %v", err)
	}

	// 3. Poll session (jar carries SSO_A; mock upgrades to SSO_C).
	data, err := c.PollAtContext(context.Background(), aqp.URL+"/compass-api/v1/auth/info", 10*time.Second)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if data.EmployeeEmail != "tester@shopee.io" {
		t.Errorf("data=%+v", data)
	}

	// 4. Fetch API key (cookie comes from the client's jar).
	key, err := c.FetchAPIKeyAtContext(context.Background(), aqp.URL+"/api/v1/cqp/ccswitch/api_key/get_or_generate")
	if err != nil {
		t.Fatalf("fetch key: %v", err)
	}
	if key.APIKey != "managed-aqp-key-xyz" {
		t.Errorf("key=%v", key.APIKey)
	}
	if key.ProjectID != "proj-123" {
		t.Errorf("project=%q", key.ProjectID)
	}

	// 5. Persist via the OAuth pool store; managed key is NOT persisted.
	a := &provider.AqpAccountData{
		AccountID:        data.EmployeeEmail,
		Email:            data.EmployeeEmail,
		ProjectID:        key.ProjectID,
		SSOSessionCookie: "SSO_C=" + cookieVal,
	}
	seed, err := logincore.AqpOAuthSeed(a)
	if err != nil {
		t.Fatalf("AqpOAuthSeed: %v", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := logincore.AddOAuthAccount("aqp", "aqp", seed); err != nil {
		t.Fatalf("AddOAuthAccount: %v", err)
	}
	pool, err := accounts.NewStore(home).Load("aqp", "aqp")
	if err != nil || len(pool.Accounts) != 1 {
		t.Fatalf("reload pool: %+v, %v", pool, err)
	}
	var loaded provider.AqpAccountData
	if err := json.Unmarshal(pool.Accounts[0].OAuth, &loaded); err != nil {
		t.Fatalf("unmarshal oauth blob: %v", err)
	}
	if loaded.Email != "tester@shopee.io" || loaded.SSOSessionCookie != "SSO_C="+cookieVal {
		t.Errorf("persisted account fields: %+v", loaded)
	}
}

// TestBootstrap_MissingLoginURL verifies the error when the body has no result.
func TestBootstrap_MissingLoginURL(t *testing.T) {
	aqp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"something":"else"}`)
	}))
	defer aqp.Close()
	jar, _ := cookiejar.New(nil)
	c := &logincore.AqpClient{HTTP: &http.Client{Jar: jar}, Jar: jar}
	_, err := c.BootstrapAtContext(context.Background(), aqp.URL+"/compass-api/v1/auth/login")
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "missing login url") {
		t.Errorf("err=%v", err)
	}
}

// TestExtractLoginURL_Coverage covers field-name variants and nested data.
func TestExtractLoginURL_Coverage(t *testing.T) {
	cases := []struct{ body, want string }{
		{`{"result":"http://x/login"}`, "http://x/login"},
		{`{"login_url":"http://x/u"}`, "http://x/u"},
		{`{"data":{"url":"http://x/d"}}`, "http://x/d"},
		{`{"foo":"bar"}`, ""},
		{`not json`, ""},
	}
	for _, tc := range cases {
		if got := logincore.ExtractLoginURL(tc.body); got != tc.want {
			t.Errorf("ExtractLoginURL(%q)=%q want %q", tc.body, got, tc.want)
		}
	}
}

// TestCookieHeader verifies both the raw-value and prefixed storage forms.
func TestCookieHeader(t *testing.T) {
	if got := provider.CookieHeader("abc"); got != "SSO_C=abc" {
		t.Errorf("bare value: got %q", got)
	}
	if got := provider.CookieHeader("SSO_C=abc"); got != "SSO_C=abc" {
		t.Errorf("prefixed: got %q", got)
	}
	if got := provider.CookieHeader(""); got != "" {
		t.Errorf("empty: got %q", got)
	}
}

// TestLoopbackServer_RejectsForeignHost verifies the callback origin check
// rejects non-loopback hosts with 403 — and, critically, that the rejection
// does NOT abort the login flow: any local process can hit the port with a
// crafted Host header, and writing the error to ErrCh used to fail the whole
// SSO login on that probe. After the hostile request the server must still
// complete a genuine callback.
func TestLoopbackServer_RejectsForeignHost(t *testing.T) {
	ls, err := NewLoopbackServer()
	if err != nil {
		t.Fatal(err)
	}
	if err := ls.Start(); err != nil {
		t.Fatal(err)
	}
	defer ls.Stop()
	// Build a request with a foreign Host directly (bypassing DNS).
	req, _ := http.NewRequest("GET", ls.CallbackURL(), nil)
	req.Host = "evil.example.com"
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatalf("foreign Host request failed before callback validation: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign host status=%d want %d", resp.StatusCode, http.StatusForbidden)
	}
	select {
	case err := <-ls.ErrCh:
		t.Fatalf("origin rejection must not abort the login flow (ErrCh got %v)", err)
	default:
	}
	// The login flow keeps waiting and a genuine callback still completes.
	good, err := http.NewRequest("GET", ls.CallbackURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	gresp, err := http.DefaultTransport.RoundTrip(good)
	if err != nil {
		t.Fatalf("genuine callback request failed: %v", err)
	}
	gresp.Body.Close()
	if gresp.StatusCode != http.StatusOK {
		t.Errorf("genuine callback status=%d want %d", gresp.StatusCode, http.StatusOK)
	}
	select {
	case <-ls.CookieCh:
	case err := <-ls.ErrCh:
		t.Fatalf("login did not complete after hostile probe: %v", err)
	case <-time.After(time.Second):
		t.Fatal("login did not complete after hostile probe: timed out")
	}
}

type fakeLoginEnterSource struct {
	polls   int
	pressed bool
	err     error
}

type notifyingEOFEnterSource struct {
	polled   chan struct{}
	returned chan struct{}
	once     bool
}

func (s *notifyingEOFEnterSource) Poll(time.Duration) (bool, error) {
	if !s.once {
		s.once = true
		close(s.polled)
		defer close(s.returned)
	}
	return false, io.EOF
}

func (s *fakeLoginEnterSource) Poll(time.Duration) (bool, error) {
	s.polls++
	return s.pressed, s.err
}

func TestWaitForLoginSignalCoreCallback(t *testing.T) {
	ls := &LoopbackServer{CookieCh: make(chan string, 1), ErrCh: make(chan error, 1)}
	ls.CookieCh <- "callback-signal"
	enter := &fakeLoginEnterSource{err: errors.New("stdin must not be polled")}

	if err := waitForLoginSignal(context.Background(), ls, enter); err != nil {
		t.Fatalf("waitForLoginSignal: %v", err)
	}
	if enter.polls != 0 {
		t.Fatalf("stdin polls = %d, want 0 after ready callback", enter.polls)
	}
}

func TestWaitForLoginSignalCoreEnter(t *testing.T) {
	ls := &LoopbackServer{CookieCh: make(chan string, 1), ErrCh: make(chan error, 1)}
	enter := &fakeLoginEnterSource{pressed: true}

	if err := waitForLoginSignal(context.Background(), ls, enter); err != nil {
		t.Fatalf("waitForLoginSignal: %v", err)
	}
	if enter.polls != 1 {
		t.Fatalf("stdin polls = %d, want 1", enter.polls)
	}
}

func TestWaitForLoginSignalCoreCallbackError(t *testing.T) {
	callbackErr := errors.New("callback listener failed")
	ls := &LoopbackServer{CookieCh: make(chan string, 1), ErrCh: make(chan error, 1)}
	ls.ErrCh <- callbackErr
	enter := &fakeLoginEnterSource{err: errors.New("stdin must not be polled")}

	err := waitForLoginSignal(context.Background(), ls, enter)
	if !errors.Is(err, callbackErr) {
		t.Fatalf("waitForLoginSignal error = %v, want %v", err, callbackErr)
	}
	if enter.polls != 0 {
		t.Fatalf("stdin polls = %d, want 0 after callback error", enter.polls)
	}
}

func TestWaitForLoginSignalCoreStdinEOFFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		finish func(context.CancelFunc, *LoopbackServer)
		want   error
	}{
		{
			name: "callback",
			finish: func(_ context.CancelFunc, ls *LoopbackServer) {
				ls.CookieCh <- "callback-signal"
			},
		},
		{
			name: "cancel",
			finish: func(cancel context.CancelFunc, _ *LoopbackServer) {
				cancel()
			},
			want: context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ls := &LoopbackServer{CookieCh: make(chan string, 1), ErrCh: make(chan error, 1)}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			enter := &notifyingEOFEnterSource{polled: make(chan struct{}), returned: make(chan struct{})}
			done := make(chan error, 1)
			go func() { done <- waitForLoginSignal(ctx, ls, enter) }()

			select {
			case <-enter.polled:
			case <-time.After(time.Second):
				t.Fatal("stdin source was not polled")
			}
			<-enter.returned
			tc.finish(cancel, ls)
			select {
			case err := <-done:
				if !errors.Is(err, tc.want) {
					t.Fatalf("waitForLoginSignal error = %v, want %v", err, tc.want)
				}
			case <-time.After(time.Second):
				t.Fatal("waitForLoginSignal remained blocked after stdin EOF fallback")
			}
		})
	}
}

func TestWaitForLoginSignalCoreTimeout(t *testing.T) {
	ls := &LoopbackServer{CookieCh: make(chan string, 1), ErrCh: make(chan error, 1)}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	enter := &fakeLoginEnterSource{err: errors.New("stdin must not be polled")}

	err := waitForLoginSignal(ctx, ls, enter)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitForLoginSignal error = %v, want DeadlineExceeded", err)
	}
	if enter.polls != 0 {
		t.Fatalf("stdin polls = %d, want 0 after expired deadline", enter.polls)
	}
}

func TestWaitForLoginSignalCoreCancel(t *testing.T) {
	ls := &LoopbackServer{CookieCh: make(chan string, 1), ErrCh: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	enter := &fakeLoginEnterSource{err: errors.New("stdin must not be polled")}

	err := waitForLoginSignal(ctx, ls, enter)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForLoginSignal error = %v, want Canceled", err)
	}
	if enter.polls != 0 {
		t.Fatalf("stdin polls = %d, want 0 after cancellation", enter.polls)
	}
}

func TestStdinEnterSourcePoll(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	if _, err := w.Write([]byte("\n")); err != nil {
		t.Fatalf("write ENTER: %v", err)
	}

	pressed, err := (&stdinEnterSource{file: r}).Poll(time.Second)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !pressed {
		t.Fatal("Poll reported no ENTER for a ready newline")
	}
}

func TestStdinEnterSourcePollNoDataIsBounded(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	const pollTimeout = 20 * time.Millisecond
	started := time.Now()
	pressed, err := (&stdinEnterSource{file: r}).Poll(pollTimeout)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if pressed {
		t.Fatal("Poll reported ENTER with no pipe data")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Poll took %s for %s timeout", elapsed, pollTimeout)
	}
}

// Regression (TOCTOU): NewLoopbackServer used to bind a port, read the number,
// CLOSE the listener, and Start re-listened the same address — another socket
// could take the port in between and the printed callback URL went dead. The
// construction listener must be kept and served by Start.
func TestLoopbackServer_PortHeldFromConstruction(t *testing.T) {
	ls, err := NewLoopbackServer()
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Stop()

	// The port must still be OWNED (bound, not serving yet) before Start: if
	// another socket can bind it, the old bind-close-rebind race is back.
	if steal, err := net.Listen("tcp", ls.addr); err == nil {
		steal.Close()
		t.Fatal("port was released between construction and Start")
	}

	if err := ls.Start(); err != nil {
		t.Fatal(err)
	}
	// And Start serves on the very port the callback URL was derived from.
	resp, err := http.Get(ls.CallbackURL())
	if err != nil {
		t.Fatalf("callback URL unreachable after Start: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status=%d want %d", resp.StatusCode, http.StatusOK)
	}
	select {
	case <-ls.CookieCh:
	case err := <-ls.ErrCh:
		t.Fatalf("self-callback did not complete the login signal: %v", err)
	case <-time.After(time.Second):
		t.Fatal("self-callback did not complete the login signal: timed out")
	}
}

// --- LoopbackServer.CallbackURL ---

func TestLoopbackServer_CallbackURL(t *testing.T) {
	ls, err := NewLoopbackServer()
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Stop()
	if err := ls.Start(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ls.CallbackURL(), "http://127.0.0.1:") {
		t.Errorf("CallbackURL()=%q want a 127.0.0.1 loopback URL with the bound port", ls.CallbackURL())
	}
	if !strings.HasSuffix(ls.CallbackURL(), logincore.LoginCompletePath) {
		t.Errorf("CallbackURL()=%q want suffix %q", ls.CallbackURL(), logincore.LoginCompletePath)
	}
}

// This file covers waitForLoginSignal + LoopbackServer completion channels:
// timeout when silent, HTTP callback delivering CookieCh, and ErrCh surfacing.

func TestLoopbackSignal_NoSignalStaysSilent(t *testing.T) {
	ls, err := NewLoopbackServer()
	if err != nil {
		t.Fatal(err)
	}
	ls.Start()
	defer ls.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := waitForLoginSignal(ctx, ls, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waitForLoginSignal with no callback = %v, want DeadlineExceeded", err)
	}
}

func TestLoopbackSignal_CookieReceived(t *testing.T) {
	ls, err := NewLoopbackServer()
	if err != nil {
		t.Fatal(err)
	}
	ls.Start()
	defer ls.Stop()

	reqDone := make(chan error, 1)
	go func() {
		resp, err := http.Get(ls.CallbackURL())
		if err != nil {
			reqDone <- err
			return
		}
		_ = resp.Body.Close()
		reqDone <- nil
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := waitForLoginSignal(ctx, ls, nil); err != nil {
		t.Fatalf("waitForLoginSignal on HTTP callback = %v, want nil", err)
	}
	if err := <-reqDone; err != nil {
		t.Fatalf("callback HTTP GET: %v", err)
	}
}

func TestLoopbackSignal_ErrorReceived(t *testing.T) {
	ls, err := NewLoopbackServer()
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Stop()
	go func() {
		ls.ErrCh <- errBoom
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = waitForLoginSignal(ctx, ls, nil)
	if !errors.Is(err, errBoom) {
		t.Errorf("waitForLoginSignal on ErrCh = %v, want wrapped %v", err, errBoom)
	}
}

var errBoom = echoErr("boom")

type echoErr string

func (e echoErr) Error() string { return string(e) }

// WithNextCallback appends the loopback callback as the login URL's next
// parameter; a malformed URL passes through unchanged.
func TestWithNextCallback(t *testing.T) {
	got := WithNextCallback("http://sso.test/login?x=1", "http://127.0.0.1:1/cb")
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if u.Query().Get("next") != "http://127.0.0.1:1/cb" || u.Query().Get("x") != "1" {
		t.Fatalf("next not appended: %q", got)
	}
	if got := WithNextCallback("://bad url", "http://cb"); got != "://bad url" {
		t.Fatalf("malformed URL not passed through: %q", got)
	}
}

// WaitForLoginSignal surfaces the deadline as the user-facing timeout error.
func TestWaitForLoginSignalTimeout(t *testing.T) {
	ls, err := NewLoopbackServer()
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Stop()
	if err := WaitForLoginSignal(ls, 10*time.Millisecond); err == nil ||
		!strings.Contains(err.Error(), "timed out") {
		t.Fatalf("WaitForLoginSignal timeout error = %v", err)
	}
}
