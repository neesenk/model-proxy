package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"model-proxy/internal/upstreamproxy"
)

// auth.go holds the provider-owned auth injectors (aqp key minting, codex OAuth,
// SSO cookie read, JWT helpers), moved from main's auth.go in Phase 4. Each
// provider struct owns its auth injector (the auth field) and AuthHeaders/Refresh
// delegate to it directly (no cfg.Auth callback).

// refreshFailureTTL is how long a failed auth refresh (codex token refresh,
// aqp key mint) is cached as the immediate answer before another network
// attempt is allowed. codex refreshes while holding its mutex, so without
// this negative cache a down auth endpoint makes EVERY request queue on the
// lock for a fresh 30s network round trip — the whole provider collapses
// while auth is erroring; aqp's waiters are bounded (aqpKeyMintWait) and
// share one mint, but without the cache every request that finds no key
// would still pay that bound for a fresh attempt against a down endpoint.
// The TTL is deliberately short: once the auth endpoint recovers, the
// provider self-heals within seconds, and correctness never depends on the
// cache — forward's failover covers the provider for as long as its auth
// keeps erroring.
const refreshFailureTTL = 15 * time.Second

// HTTPStatusError wraps the HTTP status a provider's auth endpoint actually
// observed (aqp key mint, codex OAuth refresh). Auth-layer failures carry no
// upstream-model response, so without it the failover leg's status collapses
// to the synthetic 502 and hides the real 401/403 from the request log;
// forward extracts it via the HTTPStatus method (behavioral errors.As —
// its architecture contract keeps executor leaves free of provider imports)
// so the leg row records the observed status next to the error text.
// Rendering ("HTTP 401") keeps the wrapped error strings byte-identical to
// the pre-type format.
type HTTPStatusError struct{ Code int }

func (e HTTPStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// HTTPStatus satisfies `interface{ HTTPStatus() int }`, the behavioral
// contract consumers (forward, tests) extract errors.As against.
func (e HTTPStatusError) HTTPStatus() int { return e.Code }

// authInjector is the internal contract a provider's auth field satisfies. The
// concrete types (AqpKeyProvider, CodexOAuthProvider) implement it; tests inject
// fakes (fakeAuth/errAuth). The constructor wires the real injector.
type authInjector interface {
	Inject(req *http.Request) error
	Refresh() error
}

// ---- AQP key provider ----

const (
	// DefaultAqpKeyTTL is how long a minted aqp key is used before a refresh
	// is due when the config says nothing (providers.<name>.aqp_key_ttl; the
	// config domain's default is pinned to this value by a build test). The
	// mint response carries no expiry and the key is long-lived; six hours is
	// the operator's trial value, and a key the upstream rejects is replaced
	// at once through Refresh. It replaces a 50-minute inline constant.
	DefaultAqpKeyTTL = 6 * time.Hour
	// aqpKeyMintWait bounds how long a request waits for a mint when there is
	// no key at all (cold start, or after the upstream rejected the last
	// one); the request that runs the mint gives up at the same bound. A
	// stalled handshake on the mint endpoint then costs those requests five
	// seconds and a failover, instead of parking every aqp request of the
	// account for as long as the mint takes (up to its 30s timeout).
	aqpKeyMintWait = 5 * time.Second
	// aqpKeyMintTimeout bounds the mint itself, which runs detached from the
	// request that started it: the waiting request gives up at
	// aqpKeyMintWait, but the mint keeps going so a slow (5–30s) but healthy
	// mint endpoint still lands a key for the requests after it. Cutting the
	// mint at the waiter's bound negative-cached that self-inflicted deadline
	// and left the account keyless in a loop.
	aqpKeyMintTimeout = 30 * time.Second
)

// ErrAqpKeyMintInProgress is what a request gets when it gave up waiting for
// a mint that is still running: the hop fails and the request fails over.
var ErrAqpKeyMintInProgress = errors.New("aqp key mint did not finish in time")

// AqpKeyProvider mints an AQP API key from the persisted SSO cookie (the
// compass /api_key/get_or_generate endpoint) and caches it in memory. A key,
// whatever its age, is served at once; one older than the TTL is replaced by
// a refresh that runs off the request path (RefreshKeyIfDue, called by the
// proxy's lifecycle loop), and only a request with no key at all mints. The
// minted key exists only in this memory cache — no file ever stores it — so it
// is additionally surfaced through SecretReporter for the in-process guard
// known-secret scanner (memory only; see the interface's contract).
type AqpKeyProvider struct {
	mintURL string
	// store is the per-account OAuth blob seam (pooled virtual's slot).
	store OAuthBlobStore
	// proxyURL routes the mint POST through this provider's own upstream
	// proxy override (set by the Register constructor from Config.ProxyURL);
	// empty = the automatic chain.
	proxyURL string
	// ttl is how long a minted key is used before a refresh is due; zero =
	// DefaultAqpKeyTTL (struct-literal construction stays valid).
	ttl time.Duration
	// mintWait bounds the mint a request waits for; zero = aqpKeyMintWait
	// (tests shorten it).
	mintWait time.Duration

	mu        sync.Mutex
	cached    string
	projectID string
	mintedAt  time.Time

	// mintFlight is non-nil while a mint is in flight and its done channel is
	// closed when that mint finishes: everyone who needs a key meanwhile waits
	// on it, so one mint serves them all and no lock is held across the network.
	// Carrying err on the flight lets RefreshKeyIfDue waiters observe whether
	// THIS flight failed instead of reading a stale cached key as success.
	mintFlight *aqpMintFlight

	// Negative cache for failed mints (refreshFailureTTL): while now is before
	// mintFailedUntil, mintFailedRecentlyLocked returns lastMintErr without
	// touching the network, so a down mint endpoint is retried at most once
	// per window. A successful mint clears both.
	lastMintErr     error
	mintFailedUntil time.Time
	// now is the clock seam (the failure TTL and the key's age; tests inject
	// a fake clock, nil = time.Now). Struct-literal construction stays valid
	// via nowTime.
	now func() time.Time
	// onWaitMint is an optional test seam fired right before a non-owner
	// blocks on <-done so concurrency tests observe entry without sleeping.
	onWaitMint func()
}

// nowTime returns the injected clock, or the wall clock when unset.
func (p *AqpKeyProvider) nowTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// KeyTTL is how long a minted key is used before the next refresh is due:
// the configured TTL (providers.<name>.aqp_key_ttl), or DefaultAqpKeyTTL
// when nothing was configured.
func (p *AqpKeyProvider) KeyTTL() time.Duration {
	if p.ttl > 0 {
		return p.ttl
	}
	return DefaultAqpKeyTTL
}

func (p *AqpKeyProvider) keyMintWait() time.Duration {
	if p.mintWait > 0 {
		return p.mintWait
	}
	return aqpKeyMintWait
}

// NewAqpKeyProviderWithStore builds an AqpKeyProvider whose SSO cookie reads
// go through the per-account OAuth blob seam (pooled virtuals).
func NewAqpKeyProviderWithStore(mintURL string, store OAuthBlobStore) *AqpKeyProvider {
	return &AqpKeyProvider{mintURL: mintURL, store: store}
}

func (p *AqpKeyProvider) Inject(req *http.Request) error {
	key, err := p.key()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Del("x-api-key")
	return nil
}

// key is the request path's lookup: the cached key whatever its age, at once
// — a due refresh is the background's and never delays a request. Only when
// there is no key does the request mint, sharing that mint with every other
// request that needs one.
func (p *AqpKeyProvider) key() (string, error) {
	return p.waitKey(p.keyMintWait())
}

// adoptKeyFrom carries the key the previous generation minted over to this
// provider: a reload rebuilt it, and a rebuilt provider starts without a key.
// A key belongs to the endpoint that minted it — a different mint URL is a
// different deployment — and a rebuilt provider that already holds a key, or
// is minting one, keeps its own. The carried key keeps its age: it is due at
// its own TTL, not at the reload.
func (p *AqpKeyProvider) adoptKeyFrom(prev *AqpKeyProvider) bool {
	prev.mu.Lock()
	cached, projectID, mintedAt, mintURL := prev.cached, prev.projectID, prev.mintedAt, prev.mintURL
	prev.mu.Unlock()
	if cached == "" || mintURL != p.mintURL {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cached != "" || p.mintFlight != nil {
		return false
	}
	p.cached, p.projectID, p.mintedAt = cached, projectID, mintedAt
	return true
}

// Refresh forces a new key: the upstream just rejected the cached one, so it
// is dropped first. The mint is shared and bounded exactly like the request
// path's; a failure leaves no key, and requests fail with its cached error
// until the negative-cache window passes.
func (p *AqpKeyProvider) Refresh() error {
	p.mu.Lock()
	p.cached, p.projectID, p.mintedAt = "", "", time.Time{}
	p.mu.Unlock()
	_, err := p.waitKey(p.keyMintWait())
	return err
}

// RefreshKeyIfDue is the background half: it mints when the cached key has
// reached its TTL, or when there is none yet (a provider that just came up).
// A due key keeps serving until the mint succeeds — a failed refresh costs a
// request nothing — and a failed mint is negative-cached like every failure.
// It reports whether it minted a key, and ends as soon as ctx does (the
// proxy's lifecycle loop cancels it at shutdown).
func (p *AqpKeyProvider) RefreshKeyIfDue(ctx context.Context) (bool, error) {
	p.mu.Lock()
	if p.cached != "" && p.nowTime().Sub(p.mintedAt) < p.KeyTTL() {
		p.mu.Unlock()
		return false, nil
	}
	// With NO key the background pass is the account's way back and runs at
	// most once per beat, so it does not honor the request path's negative
	// cache; a due-but-present key keeps serving, so there it does.
	if p.cached != "" {
		if err := p.mintFailedRecentlyLocked(); err != nil {
			p.mu.Unlock()
			return false, err
		}
	}
	flight, owner := p.startMintLocked()
	p.mu.Unlock()
	if !owner {
		if p.onWaitMint != nil {
			p.onWaitMint()
		}
		select {
		case <-flight.done:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		if flight.err != nil {
			return false, flight.err
		}
		return true, nil
	}
	key, projectID, err := p.mint(ctx)
	p.finishMint(flight, key, projectID, err)
	return err == nil, err
}

// waitKey serves the request path: the cached key at once; with none, the
// outcome of one shared mint, waited for at most wait. The caller that
// starts the mint launches it on a detached goroutine bounded by
// aqpKeyMintTimeout (under no lock), so every caller — including the starter —
// waits up to wait without cancelling a slow-but-healthy mint.
func (p *AqpKeyProvider) waitKey(wait time.Duration) (string, error) {
	p.mu.Lock()
	if p.cached != "" {
		key := p.cached
		p.mu.Unlock()
		return key, nil
	}
	if err := p.mintFailedRecentlyLocked(); err != nil {
		p.mu.Unlock()
		return "", err
	}
	flight, owner := p.startMintLocked()
	p.mu.Unlock()

	if owner {
		// The mint runs on its own bounded goroutine (aqpKeyMintTimeout, its
		// only lifetime bound — it holds no lock and finishMint always ends
		// the flight); this request waits for it like any other waiter.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), aqpKeyMintTimeout)
			defer cancel()
			key, projectID, err := p.mint(ctx)
			p.finishMint(flight, key, projectID, err)
		}()
	} else if p.onWaitMint != nil {
		p.onWaitMint()
	}
	select {
	case <-flight.done:
	case <-time.After(wait):
		return "", ErrAqpKeyMintInProgress
	}
	return p.mintedKey()
}

// mintFailedRecentlyLocked reports the cached failure of a mint inside the
// refreshFailureTTL window (caller holds p.mu).
func (p *AqpKeyProvider) mintFailedRecentlyLocked() error {
	if p.lastMintErr != nil && p.nowTime().Before(p.mintFailedUntil) {
		return p.lastMintErr
	}
	return nil
}

type aqpMintFlight struct {
	done chan struct{}
	err  error
}

// startMintLocked hands back the mint in flight, starting one when there is
// none: owner is true for the caller that has to run the mint and hand its
// outcome to finishMint, which closes flight.done (caller holds p.mu).
func (p *AqpKeyProvider) startMintLocked() (flight *aqpMintFlight, owner bool) {
	if p.mintFlight != nil {
		return p.mintFlight, false
	}
	f := &aqpMintFlight{done: make(chan struct{})}
	p.mintFlight = f
	return f, true
}

// finishMint records the outcome of the mint that ran as the owner of flight,
// ends the flight, and releases everyone waiting on it. Only that owner
// calls it, so p.mintFlight is still flight here.
func (p *AqpKeyProvider) finishMint(flight *aqpMintFlight, key, projectID string, err error) {
	p.mu.Lock()
	p.mintFlight = nil
	flight.err = err
	if err != nil {
		p.lastMintErr, p.mintFailedUntil = err, p.nowTime().Add(refreshFailureTTL)
	} else {
		p.cached, p.projectID, p.mintedAt = key, projectID, p.nowTime()
		p.lastMintErr, p.mintFailedUntil = nil, time.Time{}
	}
	p.mu.Unlock()
	close(flight.done)
}

// mintedKey is what a waiter finds once the mint it waited for is over.
func (p *AqpKeyProvider) mintedKey() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cached != "" {
		return p.cached, nil
	}
	if p.lastMintErr != nil {
		return "", p.lastMintErr
	}
	return "", ErrAqpKeyMintInProgress
}

// mint performs the network mint. It touches no provider state — the caller
// hands the result to finishMint — and ends as soon as ctx does.
func (p *AqpKeyProvider) mint(ctx context.Context) (string, string, error) {
	cookie, err := p.readCookie()
	if err != nil {
		return "", "", fmt.Errorf("read sso cookie: %w", err)
	}
	body := []byte(`{}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.mintURL, bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("content-type", "application/json")
	// sso_session_cookie value already includes the SSO_C= prefix; use it as the whole Cookie header.
	req.Header.Set("Cookie", cookie)
	client := &http.Client{Timeout: 30 * time.Second, Transport: upstreamproxy.ProviderTransport(p.proxyURL)}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("mint aqp key: %w", err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != 200 {
		// The auth response body may echo a credential. Keep the observed
		// status (and structured gateway-refusal classification) extractable
		// for the failover leg, but never put raw body bytes in an error that
		// can reach serve.log (internal/provider/AGENTS.md).
		statusErr := error(HTTPStatusError{resp.StatusCode})
		if GatewayRefused(resp.Header, rb) {
			statusErr = GatewayRefusalError{Err: statusErr}
		}
		return "", "", fmt.Errorf("mint aqp key: %w", statusErr)
	}
	var parsed struct {
		Retcode int `json:"retcode"`
		Data    struct {
			APIKey    string `json:"api_key"`
			ProjectID string `json:"project_id"`
			Email     string `json:"employee_email"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rb, &parsed); err != nil {
		return "", "", fmt.Errorf("parse aqp response: %w", err)
	}
	if parsed.Retcode != 0 || parsed.Data.APIKey == "" {
		// The message is auth-response content too: it may carry a secret.
		return "", "", fmt.Errorf("mint aqp key: retcode=%d", parsed.Retcode)
	}
	return parsed.Data.APIKey, parsed.Data.ProjectID, nil
}

// readCookie resolves the SSO cookie through the per-account OAuth blob seam.
func (p *AqpKeyProvider) readCookie() (string, error) {
	if p.store == nil {
		return "", fmt.Errorf("aqp oauth store not configured")
	}
	blob, err := p.store.Load()
	if err != nil {
		return "", err
	}
	if len(blob) == 0 {
		return "", fmt.Errorf("sso cookie store empty")
	}
	var v struct {
		SSOSessionCookie string `json:"sso_session_cookie"`
	}
	if err := json.Unmarshal(blob, &v); err != nil {
		return "", fmt.Errorf("parse aqp oauth store: %w", err)
	}
	if v.SSOSessionCookie == "" {
		return "", fmt.Errorf("sso_session_cookie empty in aqp oauth store")
	}
	return v.SSOSessionCookie, nil
}

// ---- codex OAuth provider (chatgpt.com backend) ----

const (
	// CodexOAuthTokenURL is the OpenAI token endpoint for codex OAuth refresh.
	CodexOAuthTokenURL = "https://auth.openai.com/oauth/token"
	// CodexOAuthClientID is the codex CLI's OAuth client id.
	CodexOAuthClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
)

// CodexOAuthProvider reads the proxy's OWN codex OAuth tokens (from the
// codex_oauth_auth.json store - obtained via `model-proxy login codex`, NOT
// shared with codex CLI's ~/.codex/auth.json) and injects the access_token as
// Bearer for the chatgpt.com/backend-api/codex backend. On 401 it refreshes via
// refresh_token and writes new tokens back.
type CodexOAuthProvider struct {
	// store is the per-account OAuth blob seam (reads/refresh write-backs go to
	// the account's own pool slot under the pool's cross-process lock).
	store    OAuthBlobStore
	tokenURL string // override for tests; defaults to CodexOAuthTokenURL
	// proxyURL routes the oauth refresh POST through this provider's own
	// upstream proxy override (set by the Register constructor from
	// Config.ProxyURL); empty = the automatic chain.
	proxyURL string

	mu        sync.Mutex
	cached    string    // access_token
	exp       time.Time // access_token expiry (parsed from JWT)
	accountID string    // chatgpt account_id (parsed from id_token JWT)

	// Negative cache for failed refreshes (refreshFailureTTL): while now is
	// before refreshFailedUntil, the refresh path returns lastRefreshErr
	// without touching the network, so a down auth endpoint cannot serialize
	// every request on a fresh 30s timeout under p.mu. A successful refresh
	// clears both.
	lastRefreshErr     error
	refreshFailedUntil time.Time
	// now is the clock seam for the failure TTL (tests inject a fake clock;
	// nil = time.Now). Struct-literal construction stays valid via nowTime.
	now func() time.Time
}

// nowTime returns the injected clock, or the wall clock when unset.
func (p *CodexOAuthProvider) nowTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// NewCodexOAuthProviderWithStore builds a CodexOAuthProvider on the per-account
// OAuth blob seam (pooled virtuals).
func NewCodexOAuthProviderWithStore(store OAuthBlobStore) *CodexOAuthProvider {
	return &CodexOAuthProvider{store: store, tokenURL: CodexOAuthTokenURL}
}

// CodexAuthFile is the on-disk format of codex_oauth_auth.json.
type CodexAuthFile struct {
	AuthMode string `json:"auth_mode"`
	Tokens   struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
	LastRefresh string `json:"last_refresh"`
}

func (p *CodexOAuthProvider) Inject(req *http.Request) error {
	tok, acct, err := p.token()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Del("x-api-key")
	// codex backend requires these headers (matches codex CLI's originator +
	// account scoping). Without originator the backend returns 403.
	req.Header.Set("originator", "codex_cli_rs")
	if acct != "" {
		req.Header.Set("ChatGPT-Account-Id", acct)
	}
	return nil
}

// Token returns a valid access_token and the chatgpt account_id, refreshing if
// cached is missing/expired.
func (p *CodexOAuthProvider) Token() (string, string, error) {
	return p.token()
}

func (p *CodexOAuthProvider) token() (string, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Use cached if present and not near expiry (5 min skew).
	if p.cached != "" && (p.exp.IsZero() || time.Until(p.exp) > 5*time.Minute) {
		return p.cached, p.accountID, nil
	}
	af, err := p.load()
	if err != nil {
		return "", "", fmt.Errorf("read codex auth: %w", err)
	}
	exp := JwtExpiry(af.Tokens.AccessToken)
	acct := AccountIDFromTokens(af.Tokens.IDToken, af.Tokens.AccountID)
	if af.Tokens.AccessToken != "" && (exp.IsZero() || time.Until(exp) > 5*time.Minute) {
		p.cached, p.exp, p.accountID = af.Tokens.AccessToken, exp, acct
		return p.cached, p.accountID, nil
	}
	if af.Tokens.RefreshToken == "" {
		return "", "", fmt.Errorf("codex auth has no refresh_token; run `model-proxy login codex`")
	}
	if err := p.refreshGuardedLocked(af); err != nil {
		return "", "", err
	}
	return p.cached, p.accountID, nil
}

// Refresh forces a token refresh (called on upstream 401).
func (p *CodexOAuthProvider) Refresh() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	af, err := p.load()
	if err != nil {
		return fmt.Errorf("read codex auth: %w", err)
	}
	if af.Tokens.RefreshToken == "" {
		return fmt.Errorf("codex auth has no refresh_token; run `model-proxy login codex`")
	}
	return p.refreshGuardedLocked(af)
}

// refreshGuardedLocked wraps refreshLocked with the failure negative cache
// (caller holds p.mu): inside the refreshFailureTTL window the cached error is
// returned without a network attempt; a success clears the cache so the next
// failure starts a fresh window.
func (p *CodexOAuthProvider) refreshGuardedLocked(af *CodexAuthFile) error {
	if p.lastRefreshErr != nil && p.nowTime().Before(p.refreshFailedUntil) {
		return p.lastRefreshErr
	}
	if err := p.refreshLocked(af); err != nil {
		p.lastRefreshErr, p.refreshFailedUntil = err, p.nowTime().Add(refreshFailureTTL)
		return err
	}
	p.lastRefreshErr, p.refreshFailedUntil = nil, time.Time{}
	return nil
}

// AccountIDFromTokens returns the chatgpt account_id: prefer the stored field,
// else parse it from the id_token JWT's https://api.openai.com/auth.chatgpt_account_id claim.
func AccountIDFromTokens(idToken, stored string) string {
	if stored != "" {
		return stored
	}
	b := decodeJWTPayload(idToken)
	if b == nil {
		return ""
	}
	var c struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return ""
	}
	return c.Auth.AccountID
}

// EmailFromIDToken parses the `email` claim from an id_token JWT (best-effort,
// no validation). The codex device flow requests the `openid profile email`
// scope, so the id_token carries the user's email - used as the account label
// in the Web UI (codex does not persist email at the top level like aqp does).
// Exported for the login layer, which stores it as pool display metadata.
func EmailFromIDToken(idToken string) string {
	b := decodeJWTPayload(idToken)
	if b == nil {
		return ""
	}
	var c struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return ""
	}
	return c.Email
}

func (p *CodexOAuthProvider) load() (*CodexAuthFile, error) {
	if p.store == nil {
		return nil, &fsNotFoundError{path: "codex oauth store"}
	}
	data, err := p.store.Load()
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, &fsNotFoundError{path: "codex oauth store"}
	}
	var af CodexAuthFile
	if err := json.Unmarshal(data, &af); err != nil {
		return nil, fmt.Errorf("parse codex oauth store: %w", err)
	}
	return &af, nil
}

// refreshLocked exchanges refresh_token for a new access_token and writes it
// back to auth.json. Caller holds p.mu.
func (p *CodexOAuthProvider) refreshLocked(af *CodexAuthFile) error {
	body := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {af.Tokens.RefreshToken},
		"client_id":     {CodexOAuthClientID},
		"scope":         {"openid profile email"},
	}.Encode()
	u := p.tokenURL
	if u == "" {
		u = CodexOAuthTokenURL
	}
	req, _ := http.NewRequest(http.MethodPost, u, strings.NewReader(body))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 30 * time.Second, Transport: upstreamproxy.ProviderTransport(p.proxyURL)}).Do(req)
	if err != nil {
		return fmt.Errorf("codex oauth refresh: %w", err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != 200 {
		// Never embed raw auth response bodies in errors that reach serve.log
		// or request logs (AGENTS.md redline 3 / internal/provider/AGENTS.md).
		statusErr := error(HTTPStatusError{resp.StatusCode})
		if GatewayRefused(resp.Header, rb) {
			statusErr = GatewayRefusalError{Err: statusErr}
		}
		return fmt.Errorf("codex oauth refresh: %w", statusErr)
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(rb, &tok); err != nil {
		return fmt.Errorf("parse codex oauth response: %w", err)
	}
	if tok.AccessToken == "" {
		return fmt.Errorf("codex oauth response missing access_token")
	}
	af.Tokens.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		af.Tokens.RefreshToken = tok.RefreshToken
	}
	if tok.IDToken != "" {
		af.Tokens.IDToken = tok.IDToken
	}
	af.LastRefresh = time.Now().UTC().Format(time.RFC3339Nano)
	if err := p.save(af); err != nil {
		return fmt.Errorf("write codex auth: %w", err)
	}
	p.cached, p.exp = tok.AccessToken, JwtExpiry(tok.AccessToken)
	p.accountID = AccountIDFromTokens(af.Tokens.IDToken, af.Tokens.AccountID)
	return nil
}

// fsNotFoundError mimics os.IsNotExist semantics over credstore.ErrNotFound
// for callers that inspect the error with os.IsNotExist.
type fsNotFoundError struct{ path string }

func (e *fsNotFoundError) Error() string {
	return "open " + e.path + ": no such credential store entry"
}

func (e *fsNotFoundError) Is(target error) bool { return target == os.ErrNotExist }

func (p *CodexOAuthProvider) save(af *CodexAuthFile) error {
	if p.store == nil {
		return fmt.Errorf("codex oauth store not configured")
	}
	b, err := json.MarshalIndent(af, "", "  ")
	if err != nil {
		return err
	}
	return p.store.Save(b)
}

// decodeJWTPayload base64-decodes the middle segment of a JWT (no validation).
// Returns nil on any error (malformed, missing segment, bad base64). Shared by
// JwtExpiry, AccountIDFromTokens, and emailFromIDToken so the payload-decode
// logic isn't triplicated.
func decodeJWTPayload(jwt string) []byte {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return nil
	}
	payload := parts[1]
	if pad := len(payload) % 4; pad != 0 {
		payload += strings.Repeat("=", 4-pad)
	}
	b, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		return nil
	}
	return b
}

// JwtExpiry extracts the `exp` claim from a JWT without validating it.
// Returns zero time on any error (treated as "unknown expiry" -> use token).
func JwtExpiry(jwt string) time.Time {
	b := decodeJWTPayload(jwt)
	if b == nil {
		return time.Time{}
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return time.Time{}
	}
	if c.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(c.Exp, 0)
}
