package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// The aqp key used to be re-minted on the request path, under the provider's
// mutex, every 50 minutes. A stalled mint endpoint (2026-12-07 19:03,
// 12-08 19:07, 12-09 19:08) parked every aqp request of the account behind
// the lock for the rest of the stall, then failed it — on 12-09, 106 aqp hops
// failed, 35 of them after a 5–10s wait; on 12-08, 32 failed, 15 of them
// after a 15–30s wait. Now a key, whatever its age, is served at once; a
// refresh that is due runs off the request path (RefreshKeyIfDue, run
// by the proxy's lifecycle loop); and only a request with no key at all
// mints — one mint shared by everyone, waited for no longer than a bound.

// aqpKeyRig is a mint endpoint that answers its mints in order (the last key
// repeats), counts them, and can hold them until the test lets them go.
type aqpKeyRig struct {
	t     *testing.T
	mu    sync.Mutex
	calls int
	keys  []string
	fail  bool
	hold  chan struct{}
	now   time.Time
	// arrived carries the number of each mint as it reaches the endpoint, so
	// a test can wait for the n-th one (awaitMint).
	arrived chan int
}

func newAqpKeyRig(t *testing.T, keys ...string) (*aqpKeyRig, *AqpKeyProvider) {
	t.Helper()
	r := &aqpKeyRig{t: t, keys: keys, arrived: make(chan int, 16), now: time.Unix(1_800_000_000, 0)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.mu.Lock()
		r.calls++
		call := r.calls
		key, fail, hold := r.keys[min(call-1, len(r.keys)-1)], r.fail, r.hold
		r.mu.Unlock()
		r.arrived <- call
		if hold != nil {
			<-hold
		}
		if fail {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"retcode": 0,
			"data":    map[string]any{"api_key": key, "project_id": "p1"},
		})
	}))
	t.Cleanup(srv.Close)
	p := NewAqpKeyProviderWithStore(srv.URL, &memOAuthStore{blob: []byte(`{"sso_session_cookie":"SSO_C=x"}`)})
	p.now = func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.now
	}
	return r, p
}

func (r *aqpKeyRig) advance(d time.Duration) {
	r.mu.Lock()
	r.now = r.now.Add(d)
	r.mu.Unlock()
}

func (r *aqpKeyRig) setFail(fail bool) {
	r.mu.Lock()
	r.fail = fail
	r.mu.Unlock()
}

// holdMints makes every mint from now on wait for releaseMints.
func (r *aqpKeyRig) holdMints() {
	r.mu.Lock()
	r.hold = make(chan struct{})
	r.mu.Unlock()
	// Registered after the server's cleanup, so it runs first: no handler is
	// left parked on the hold when the server closes.
	r.t.Cleanup(r.releaseMints)
}

func (r *aqpKeyRig) releaseMints() {
	r.mu.Lock()
	if r.hold != nil {
		close(r.hold)
		r.hold = nil
	}
	r.mu.Unlock()
}

func (r *aqpKeyRig) mints() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// awaitMint waits until the n-th mint has reached the endpoint — the point
// from which it is, or a mint started after it is, under way and held.
func (r *aqpKeyRig) awaitMint(n int) {
	r.t.Helper()
	// The channel is FIFO and every mint's number is in it, so reading up to
	// n skips the numbers of mints that already completed.
	for {
		select {
		case got := <-r.arrived:
			if got >= n {
				return
			}
		case <-time.After(5 * time.Second):
			r.t.Fatalf("mint %d never reached the endpoint", n)
		}
	}
}

// injectedKey is the Authorization header one request gets, or the error.
func injectedKey(p *AqpKeyProvider) (string, error) {
	req, _ := http.NewRequest(http.MethodPost, "http://x", nil)
	if err := p.Inject(req); err != nil {
		return "", err
	}
	return req.Header.Get("Authorization"), nil
}

func mustInjectKey(t *testing.T, p *AqpKeyProvider) string {
	t.Helper()
	got, err := injectedKey(p)
	if err != nil {
		t.Fatalf("Inject: %v", err)
	}
	return got
}

func TestAqpKeyRequestPathServesAKeyWhateverItsAge(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1", "k2")
	if got := mustInjectKey(t, p); got != "Bearer k1" {
		t.Fatalf("first key = %q, want Bearer k1", got)
	}
	// Long past its TTL — and still the answer: a request never mints and
	// never waits while a key exists. The refresh is the background's.
	rig.advance(DefaultAqpKeyTTL + time.Hour)
	if got := mustInjectKey(t, p); got != "Bearer k1" {
		t.Fatalf("key past its TTL = %q, want the serving key k1 (a due refresh must not run on the request path)",
			got)
	}
	if rig.mints() != 1 {
		t.Fatalf("mints = %d, want 1: the request path minted", rig.mints())
	}
}

func TestAqpKeyRefreshIfDueReplacesTheKeyOffTheRequestPath(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1", "k2")
	mustInjectKey(t, p)
	refreshed, err := p.RefreshKeyIfDue(context.Background())
	if refreshed || err != nil || rig.mints() != 1 {
		t.Fatalf("fresh key: refresh = %v, %v (mints %d), want no refresh", refreshed, err, rig.mints())
	}
	rig.advance(DefaultAqpKeyTTL)
	if refreshed, err = p.RefreshKeyIfDue(context.Background()); !refreshed || err != nil {
		t.Fatalf("due key: refresh = %v, %v, want a refresh", refreshed, err)
	}
	if got := mustInjectKey(t, p); got != "Bearer k2" {
		t.Fatalf("key after the refresh = %q, want Bearer k2", got)
	}
	if rig.mints() != 2 {
		t.Fatalf("mints = %d, want 2", rig.mints())
	}
}

func TestAqpKeyRefreshFailureKeepsTheServingKey(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1", "k2")
	mustInjectKey(t, p)
	rig.advance(DefaultAqpKeyTTL)
	rig.setFail(true)
	refreshed, err := p.RefreshKeyIfDue(context.Background())
	if refreshed || err == nil {
		t.Fatalf("refresh against a failing mint = %v, %v, want a failure", refreshed, err)
	}
	// Nothing failed for the requests: the key they had is the key they get.
	if got := mustInjectKey(t, p); got != "Bearer k1" {
		t.Fatalf("key after a failed refresh = %q, want the serving key k1", got)
	}
	// Inside the failure's negative-cache window no further mint is attempted…
	if _, again := p.RefreshKeyIfDue(context.Background()); again != err {
		t.Fatalf("refresh inside the negative-cache window = %v, want the same cached error %v", again, err)
	}
	if rig.mints() != 2 {
		t.Fatalf("mints = %d, want 2 (no retry inside the window)", rig.mints())
	}
	// …and past it the retry succeeds.
	rig.advance(refreshFailureTTL + time.Second)
	rig.setFail(false)
	if refreshed, err = p.RefreshKeyIfDue(context.Background()); !refreshed || err != nil {
		t.Fatalf("refresh past the window = %v, %v, want a refresh", refreshed, err)
	}
	if got := mustInjectKey(t, p); got != "Bearer k2" {
		t.Fatalf("key after the recovered refresh = %q, want Bearer k2", got)
	}
}

func TestAqpKeyColdStartMintIsSingleFlight(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1")
	rig.holdMints()
	const requests = 5
	waiters := make(chan struct{}, requests)
	p.onWaitMint = func() { waiters <- struct{}{} }
	results := make(chan string, requests)
	for i := 0; i < requests; i++ {
		go func() {
			got, err := injectedKey(p)
			if err != nil {
				got = "ERR: " + err.Error()
			}
			results <- got
		}()
	}
	rig.awaitMint(1) // 1 owner is minting
	// Wait for the other 4 goroutines to actually block on the shared mint
	// before releasing it, proving single-flight contention deterministically.
	for i := 0; i < requests-1; i++ {
		select {
		case <-waiters:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d waiters joined the shared mint", i, requests-1)
		}
	}
	rig.releaseMints()
	for i := 0; i < requests; i++ {
		select {
		case got := <-results:
			if got != "Bearer k1" {
				t.Fatalf("request %d got %q, want the one mint's key", i+1, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of %d requests never got a key", requests-i, requests)
		}
	}
	if rig.mints() != 1 {
		t.Fatalf("mints = %d, want 1: the requests shared one mint", rig.mints())
	}
}

func TestAqpKeyWaitersGiveUpWhenTheMintOutlastsTheBound(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1")
	p.mintWait = 20 * time.Millisecond
	rig.holdMints()
	// The background refresh owns the mint and is in no hurry.
	refreshed := make(chan error, 1)
	go func() {
		_, err := p.RefreshKeyIfDue(context.Background())
		refreshed <- err
	}()
	rig.awaitMint(1)
	// Requests arriving while it is held give up after the bound and fail over…
	for i := 0; i < 3; i++ {
		if _, err := injectedKey(p); !errors.Is(err, ErrAqpKeyMintInProgress) {
			t.Fatalf("request %d waiting for the held mint: err = %v, want ErrAqpKeyMintInProgress", i+1, err)
		}
	}
	if rig.mints() != 1 {
		t.Fatalf("mints = %d, want 1: a giving-up request must not mint of its own", rig.mints())
	}
	// …and once the mint lands, they are served.
	rig.releaseMints()
	select {
	case err := <-refreshed:
		if err != nil {
			t.Fatalf("background refresh: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the background refresh never finished")
	}
	if got := mustInjectKey(t, p); got != "Bearer k1" {
		t.Fatalf("key after the mint landed = %q, want Bearer k1", got)
	}
}

func TestAqpKeyRefreshWaitsForAMintARequestOwns(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1")
	rig.holdMints()
	// Boot: a request got there first and owns the mint.
	first := make(chan string, 1)
	go func() {
		key, err := injectedKey(p)
		if err != nil {
			key = "ERR: " + err.Error()
		}
		first <- key
	}()
	rig.awaitMint(1)

	// The background pass finds no key and that mint in flight: it waits for
	// it — it starts none of its own — and leaves when its context ends.
	waitEntered := make(chan struct{}, 2)
	p.onWaitMint = func() { waitEntered <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		_, err := p.RefreshKeyIfDue(ctx)
		stopped <- err
	}()
	select {
	case <-waitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled background pass never waited on the in-flight mint")
	}
	cancel()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled background pass = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the background pass outlived its context")
	}

	// A pass that stays reports the key once that mint lands.
	refreshed := make(chan bool, 1)
	failed := make(chan error, 1)
	go func() {
		ok, err := p.RefreshKeyIfDue(context.Background())
		refreshed <- ok
		failed <- err
	}()
	select {
	case <-waitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("staying background pass never joined the in-flight mint")
	}
	rig.releaseMints()
	select {
	case got := <-first:
		if got != "Bearer k1" {
			t.Fatalf("the first request got %q, want the one mint's key", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first request never got its key")
	}
	select {
	case ok := <-refreshed:
		err := <-failed
		if !ok || err != nil {
			t.Fatalf("background pass beside a request's mint = refreshed %v, err %v, want the mint's key", ok, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the background pass never came back")
	}
	if rig.mints() != 1 {
		t.Fatalf("mints = %d, want 1: the background pass minted of its own", rig.mints())
	}
}

func TestAqpKeyForcedRefreshIsBoundedAndSharesItsMint(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1", "k2")
	p.mintWait = 20 * time.Millisecond
	mustInjectKey(t, p)
	rig.holdMints()
	// The upstream rejected k1: the forced refresh drops it and mints.
	forced := make(chan error, 1)
	go func() { forced <- p.Refresh() }()
	rig.awaitMint(2)
	// A request arriving meanwhile shares that mint and starts none of its
	// own. The refresh and the request are bounded alike (one bound for
	// everyone), so which of the two ends first is the scheduler's: the
	// request comes back with its own give-up or with the mint's failure.
	beside := make(chan error, 1)
	go func() {
		_, err := injectedKey(p)
		beside <- err
	}()
	// The forced refresh itself gives up at the bound — but only the WAIT
	// is bounded: the mint keeps running (a slow but healthy mint endpoint
	// must still land a key), so the give-up is ErrAqpKeyMintInProgress, not
	// a cached mint failure.
	select {
	case err := <-forced:
		if !errors.Is(err, ErrAqpKeyMintInProgress) {
			t.Fatalf("forced refresh = %v, want ErrAqpKeyMintInProgress (the mint outlives the wait)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the forced refresh outlived its bound")
	}
	select {
	case err := <-beside:
		if !errors.Is(err, ErrAqpKeyMintInProgress) {
			t.Fatalf("request beside the forced refresh = %v, want its own give-up", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request beside the forced refresh never came back")
	}
	if rig.mints() != 2 {
		t.Fatalf("mints = %d, want 2: the first key and the forced refresh's", rig.mints())
	}
	// Regression (the waiter's self-inflicted deadline was negative-cached
	// and the account stayed keyless): once the slow mint lands, the next
	// request is served its key with no further mint.
	rig.releaseMints()
	deadline := time.After(5 * time.Second)
	for {
		key, err := injectedKey(p)
		if err == nil {
			if key != "Bearer k2" {
				t.Fatalf("key after the slow mint landed = %q, want Bearer k2", key)
			}
			break
		}
		if !errors.Is(err, ErrAqpKeyMintInProgress) {
			t.Fatalf("request while the slow mint lands = %v", err)
		}
		select {
		case <-deadline:
			t.Fatal("the detached mint never landed its key")
		default:
		}
	}
	if rig.mints() != 2 {
		t.Fatalf("mints = %d, want 2 (no extra mint after the slow one landed)", rig.mints())
	}
}

func TestAqpKeyRefreshIfDueStopsWithContext(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1", "k2")
	rig.holdMints()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		_, err := p.RefreshKeyIfDue(ctx)
		stopped <- err
	}()
	rig.awaitMint(1)
	cancel()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled refresh = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh outlived its context: shutdown would wait out the mint's timeout")
	}
	// The abandoned mint leaves no flight behind: past the failure's window a
	// fresh one starts and completes.
	rig.releaseMints()
	rig.advance(refreshFailureTTL + time.Second)
	if refreshed, err := p.RefreshKeyIfDue(context.Background()); !refreshed || err != nil {
		t.Fatalf("refresh after the canceled one = %v, %v, want a refresh", refreshed, err)
	}
	if rig.mints() != 2 {
		t.Fatalf("mints = %d, want 2", rig.mints())
	}
}

func TestAqpKeyTTLDefaultsAndTakesTheConfiguredValue(t *testing.T) {
	if got := (&AqpKeyProvider{}).KeyTTL(); got != DefaultAqpKeyTTL {
		t.Fatalf("default TTL = %v, want %v", got, DefaultAqpKeyTTL)
	}
	rig, p := newAqpKeyRig(t, "k1", "k2")
	p.ttl = time.Minute
	mustInjectKey(t, p)
	rig.advance(59 * time.Second)
	if refreshed, _ := p.RefreshKeyIfDue(context.Background()); refreshed || rig.mints() != 1 {
		t.Fatalf("a key younger than its configured TTL: refreshed = %v (mints %d), want no refresh", refreshed, rig.mints())
	}
	// One minute in it is due — nowhere near the default's six hours.
	rig.advance(2 * time.Second)
	if refreshed, err := p.RefreshKeyIfDue(context.Background()); !refreshed || err != nil || rig.mints() != 2 {
		t.Fatalf("a key past its configured TTL: refreshed = %v, %v (mints %d), want a refresh", refreshed, err, rig.mints())
	}
}

// TestAqpProviderTakesTheConfiguredKeyTTL: the registered constructor hands
// the TTL it is given to the key provider, and the provider answers with the
// effective value through KeyRefresher. Compile-time: both are refreshers.
func TestAqpProviderTakesTheConfiguredKeyTTL(t *testing.T) {
	var _ KeyRefresher = (*AqpKeyProvider)(nil)
	var _ KeyRefresher = (*AqpProvider)(nil)
	for _, tc := range []struct {
		ttl  time.Duration
		want time.Duration
	}{
		{0, DefaultAqpKeyTTL},
		{2 * time.Hour, 2 * time.Hour},
	} {
		impl, err := New(&Config{ProviderID: "aqp", ProviderName: "aqp", AqpMintURL: "http://mint.invalid", AqpKeyTTL: tc.ttl}, "aqp")
		if err != nil {
			t.Fatalf("build aqp: %v", err)
		}
		aqp := impl.(*AqpProvider)
		if got := aqp.KeyTTL(); got != tc.want {
			t.Fatalf("configured TTL %v: provider reports %v, want %v", tc.ttl, got, tc.want)
		}
		if got := aqp.auth.(*AqpKeyProvider).KeyTTL(); got != tc.want {
			t.Fatalf("configured TTL %v: key provider holds %v, want %v", tc.ttl, got, tc.want)
		}
	}
}

// TestAqpProviderWithAFakeInjectorHasNothingToRefresh: through the test seam
// the provider delegates to an injector that mints nothing — no refresh, no
// TTL, no error.
func TestAqpProviderWithAFakeInjectorHasNothingToRefresh(t *testing.T) {
	impl, err := New(&Config{ProviderID: "aqp", ProviderName: "aqp", Auth: fakeAuth{key: "k"}}, "aqp")
	if err != nil {
		t.Fatalf("build aqp: %v", err)
	}
	aqp := impl.(*AqpProvider)
	if refreshed, err := aqp.RefreshKeyIfDue(context.Background()); refreshed || err != nil {
		t.Fatalf("refresh through a fake injector = %v, %v, want nothing to do", refreshed, err)
	}
	if got := aqp.KeyTTL(); got != 0 {
		t.Fatalf("TTL through a fake injector = %v, want 0", got)
	}
}

// Regression: with NO key, the background pass returned the request path's
// negative-cached failure instead of minting, so a keyless account (after a
// reload or a 401) depended on a request winning a mint. The background pass
// now mints whenever there is no key; requests keep the negative cache.
func TestAqpKeyBackgroundMintsKeylessAccountInsideNegativeWindow(t *testing.T) {
	rig, p := newAqpKeyRig(t, "k1")
	rig.setFail(true)
	if _, err := injectedKey(p); err == nil {
		t.Fatal("request against a failing mint got a key")
	}
	if rig.mints() != 1 {
		t.Fatalf("mints = %d, want 1", rig.mints())
	}
	// Still inside the window: a request gets the cached failure, no mint…
	if _, err := injectedKey(p); err == nil || rig.mints() != 1 {
		t.Fatalf("request inside the window: err=%v mints=%d, want cached failure and no mint", err, rig.mints())
	}
	// …but the background pass mints the keyless account at once.
	rig.setFail(false)
	if refreshed, err := p.RefreshKeyIfDue(context.Background()); !refreshed || err != nil {
		t.Fatalf("background pass on a keyless account = %v, %v, want a mint", refreshed, err)
	}
	if got := mustInjectKey(t, p); got != "Bearer k1" {
		t.Fatalf("key after the background mint = %q", got)
	}
}
