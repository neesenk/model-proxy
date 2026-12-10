package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"model-proxy/internal/display"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"model-proxy/internal/credstore"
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
// targetexec extracts it via the HTTPStatus method (behavioral errors.As —
// its architecture contract keeps executor leaves free of provider imports)
// so the leg row records the observed status next to the error text.
// Rendering ("HTTP 401") keeps the wrapped error strings byte-identical to
// the pre-type format.
type HTTPStatusError struct{ Code int }

func (e HTTPStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// HTTPStatus satisfies `interface{ HTTPStatus() int }`, the behavioral
// contract consumers (targetexec, tests) extract errors.As against.
func (e HTTPStatusError) HTTPStatus() int { return e.Code }

// authInjector is the internal contract a provider's auth field satisfies. The
// concrete types (AqpKeyProvider, CodexOAuthProvider) implement it; tests inject
// fakes (fakeAuth/errAuth). The constructor wires the real injector.
type authInjector interface {
	Inject(req *http.Request) error
	Refresh() error
}

// SecretReporter is the opt-in interface for providers (or their auth
// injectors) that cache credential values in memory which the on-disk guard
// secret collection cannot see: aqp's managed API key is minted at runtime and
// lives only in AqpKeyProvider's cache, and codex's in-memory access_token can
// be fresher than the auth file between refreshes. The returned values feed
// ONLY the in-process guard known-secret scanner (internal/app merges them on
// the refresh beat): they must never be serialized, logged, persisted, or
// exposed through any DTO/Web API. This is the first interface-level exposure
// of provider credential values — the exception rationale is documented in
// docs/decisions/intentional-behaviors.md item 15.
type SecretReporter interface {
	ReportSecrets() []string
}

// removeAuthFile deletes a credential/auth store via credstore (treating
// "absent" as success — idempotent logout). Used by aqp/codex Logout.
func removeAuthFile(path string) error {
	return credstore.NewRef(path).Delete()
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
	mintURL  string
	authFile string
	// store is the per-account OAuth blob seam: non-nil for pooled virtuals
	// (SSO cookie reads go to the account's own pool slot); nil = the legacy
	// file at authFile.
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

	// mintDone is non-nil while a mint is in flight and is closed when that
	// mint finishes: everyone who needs a key meanwhile waits on it, so one
	// mint serves them all and no lock is held across the network.
	mintDone chan struct{}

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

// NewAqpKeyProvider builds an AqpKeyProvider from the mint URL + SSO store path.
func NewAqpKeyProvider(mintURL, authFile string) *AqpKeyProvider {
	return &AqpKeyProvider{mintURL: mintURL, authFile: authFile}
}

// NewAqpKeyProviderWithStore builds an AqpKeyProvider whose SSO cookie reads
// go through the per-account OAuth blob seam (pooled virtuals).
func NewAqpKeyProviderWithStore(mintURL, authFile string, store OAuthBlobStore) *AqpKeyProvider {
	return &AqpKeyProvider{mintURL: mintURL, authFile: authFile, store: store}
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
	if err := p.mintFailedRecentlyLocked(); err != nil {
		p.mu.Unlock()
		return false, err
	}
	done, owner := p.startMintLocked()
	p.mu.Unlock()
	if !owner {
		select {
		case <-done:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		key, err := p.mintedKey()
		return key != "", err
	}
	key, projectID, err := p.mint(ctx)
	p.finishMint(done, key, projectID, err)
	return err == nil, err
}

// ReportSecrets implements SecretReporter: the currently cached minted key, or
// nothing when no key has been minted yet. The minted managed key exists only
// in this in-memory cache (no file ever stores it), so without this hook the
// guard known-secret set could not cover it. Memory only, guard scanning only
// — never serialize or log the returned value.
func (p *AqpKeyProvider) ReportSecrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cached == "" {
		return nil
	}
	return []string{p.cached}
}

// waitKey serves the request path: the cached key at once; with none, the
// outcome of one shared mint, waited for at most wait. The caller that
// starts the mint runs it — under no lock — with the same bound on its own
// context; the others wait on that mint.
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
	done, owner := p.startMintLocked()
	p.mu.Unlock()

	if owner {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		key, projectID, err := p.mint(ctx)
		p.finishMint(done, key, projectID, err)
		if err != nil {
			return "", err
		}
		return key, nil
	}
	select {
	case <-done:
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

// startMintLocked hands back the mint in flight, starting one when there is
// none: owner is true for the caller that has to run the mint and hand its
// outcome to finishMint, which closes done (caller holds p.mu).
func (p *AqpKeyProvider) startMintLocked() (done chan struct{}, owner bool) {
	if p.mintDone != nil {
		return p.mintDone, false
	}
	ch := make(chan struct{})
	p.mintDone = ch
	return ch, true
}

// finishMint records the outcome of the mint that ran as the owner of done,
// ends the flight, and releases everyone waiting on it. Only that owner
// calls it, so p.mintDone is still done here.
func (p *AqpKeyProvider) finishMint(done chan struct{}, key, projectID string, err error) {
	p.mu.Lock()
	p.mintDone = nil
	if err != nil {
		p.lastMintErr, p.mintFailedUntil = err, p.nowTime().Add(refreshFailureTTL)
	} else {
		p.cached, p.projectID, p.mintedAt = key, projectID, p.nowTime()
		p.lastMintErr, p.mintFailedUntil = nil, time.Time{}
	}
	p.mu.Unlock()
	close(done)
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
	rb, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		// Truncated like the codex refresh error: the body may be a large
		// error page and must not flood logs/errors. HTTPStatusError keeps the
		// observed status extractable for the failover leg's status field.
		return "", "", fmt.Errorf("mint aqp key: %w: %s", HTTPStatusError{resp.StatusCode}, display.Truncate(string(rb), 200))
	}
	var parsed struct {
		Retcode int `json:"retcode"`
		Data    struct {
			APIKey    string `json:"api_key"`
			ProjectID string `json:"project_id"`
			Email     string `json:"employee_email"`
		} `json:"data"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rb, &parsed); err != nil {
		return "", "", fmt.Errorf("parse aqp response: %w", err)
	}
	if parsed.Retcode != 0 || parsed.Data.APIKey == "" {
		return "", "", fmt.Errorf("mint aqp key: retcode=%d msg=%s", parsed.Retcode, parsed.Message)
	}
	return parsed.Data.APIKey, parsed.Data.ProjectID, nil
}

// ReadSSOCookie reads sso_session_cookie from the configured store file.
func ReadSSOCookie(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("sso_cookie_file not set")
	}
	data, err := credstore.NewRef(path).Load()
	if err != nil {
		return "", err
	}
	var v struct {
		SSOSessionCookie string `json:"sso_session_cookie"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return "", fmt.Errorf("parse %s: %w", path, err)
	}
	if v.SSOSessionCookie == "" {
		return "", fmt.Errorf("sso_session_cookie empty in %s", path)
	}
	return v.SSOSessionCookie, nil
}

// readCookie resolves the SSO cookie through the seam (pooled virtual) or the
// legacy file path, sharing ReadSSOCookie's parsing and error semantics.
func (p *AqpKeyProvider) readCookie() (string, error) {
	if p.store == nil {
		return ReadSSOCookie(p.authFile)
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
	authFile string
	// store is the per-account OAuth blob seam: non-nil for pooled virtuals
	// (reads/refresh-writebacks go to the account's own pool slot under the
	// pool's cross-process lock); nil = the legacy file at authFile.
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

// NewCodexOAuthProvider builds a CodexOAuthProvider reading the given auth file.
func NewCodexOAuthProvider(authFile string) *CodexOAuthProvider {
	return &CodexOAuthProvider{authFile: authFile, tokenURL: CodexOAuthTokenURL}
}

// NewCodexOAuthProviderWithStore builds a CodexOAuthProvider on the per-account
// OAuth blob seam (pooled virtuals). authFile stays as the diagnostic name for
// error messages.
func NewCodexOAuthProviderWithStore(authFile string, store OAuthBlobStore) *CodexOAuthProvider {
	return &CodexOAuthProvider{authFile: authFile, store: store, tokenURL: CodexOAuthTokenURL}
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

// ReportSecrets implements SecretReporter: the in-memory cached access_token,
// or nothing when no token has been loaded/refreshed yet. The on-disk OAuth
// collection already covers the file's tokens, but this cache is fresher than
// the file in the window between an in-process refresh landing and the next
// file re-collection. Memory only, guard scanning only — never serialize or
// log the returned value.
func (p *CodexOAuthProvider) ReportSecrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cached == "" {
		return nil
	}
	return []string{p.cached}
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
	data, err := oauthStoreOrDefault(p.store, p.authFile).Load()
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		// Preserve the historical os.ReadFile-style sentinel so callers
		// can still distinguish "never logged in" from parse errors.
		return nil, &fsNotFoundError{path: p.authFile}
	}
	var af CodexAuthFile
	if err := json.Unmarshal(data, &af); err != nil {
		return nil, fmt.Errorf("parse %s: %w", p.authFile, err)
	}
	return &af, nil
}

// LoadCodexAuthFile reads and parses one codex OAuth store through
// credstore, without instantiating a provider. Callers that collect
// credential material for the guard known-secret set use this so
// keychain-mode credentials reach them too (the plaintext file is archived
// as .migrated.bak there — a direct os.ReadFile would see nothing).
// credstore.ErrNotFound means "not logged in".
func LoadCodexAuthFile(path string) (*CodexAuthFile, error) {
	data, err := credstore.NewRef(path).Load()
	if err != nil {
		return nil, err
	}
	var af CodexAuthFile
	if err := json.Unmarshal(data, &af); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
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
	rb, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Errorf("codex oauth refresh: %w: %s", HTTPStatusError{resp.StatusCode}, display.Truncate(string(rb), 200))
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

// WriteCodexAuthFile atomically persists the codex OAuth store through
// credstore: the CLI's initial device-flow login and the provider's
// token-rotation refresh both funnel through here so a crash mid-write can
// never truncate the only copy of a rotated refresh token.
func WriteCodexAuthFile(path string, af *CodexAuthFile) error {
	b, err := json.MarshalIndent(af, "", "  ")
	if err != nil {
		return err
	}
	return credstore.NewRef(path).Save(b)
}

// ClearCodexAccount removes the codex OAuth store through credstore. This is
// the shared logout/delete boundary for file and keychain modes; absence is
// success so CLI and Web account deletion remain idempotent.
func ClearCodexAccount(path string) error {
	return removeAuthFile(path)
}

func (p *CodexOAuthProvider) save(af *CodexAuthFile) error {
	if p.store != nil {
		b, err := json.MarshalIndent(af, "", "  ")
		if err != nil {
			return err
		}
		return p.store.Save(b)
	}
	return WriteCodexAuthFile(p.authFile, af)
}

// CodexAccountInfo is the Web-UI display projection of a codex OAuth auth
// file: the chatgpt account_id (the identifier the UI sends back on remove)
// and the email parsed from the id_token JWT (codex's account label). Unlike
// aqp, codex does not persist email or a created_at timestamp at the top
// level - the email lives in the id_token's `email` claim, and there is no
// added-at timestamp (only last_refresh, a different semantic, which is not
// surfaced here). Only these two fields are projected; the access/refresh/id
// tokens never leave the provider package in serializable or loggable form.
// The two explicit exceptions, both memory-only and never logged, persisted,
// or serialized: internal/app reads the raw token values once per generation
// (build) into the guard known-secret scanner, and SecretReporter exposes the
// in-memory cached access_token to the same scanner on the refresh beat.
type CodexAccountInfo struct {
	AccountID string
	Email     string
}

// LoadCodexAccount reads the codex OAuth auth file (<name>_oauth_auth.json) and
// projects it to CodexAccountInfo for the Web UI account list. Returns nil, nil
// if the file is absent. The account_id is tokens.account_id (stored) else
// parsed from the id_token JWT; the email is parsed from the id_token JWT.
func LoadCodexAccount(path string) (*CodexAccountInfo, error) {
	b, err := credstore.NewRef(path).Load()
	if err != nil {
		if errors.Is(err, credstore.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var af CodexAuthFile
	if err := json.Unmarshal(b, &af); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &CodexAccountInfo{
		AccountID: AccountIDFromTokens(af.Tokens.IDToken, af.Tokens.AccountID),
		Email:     EmailFromIDToken(af.Tokens.IDToken),
	}, nil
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
