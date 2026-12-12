package provider

import (
	"fmt"
	"strings"
)

// AqpBase is the compass backend base URL (production). Overridable via
// Config.AqpBaseURL for tests (httptest mock).
const AqpBase = "https://compass.llm.shopee.io"

// aqpMonthlyUsagePath is the monthly_usage quota endpoint (POST, SSO-cookie
// authed, project_id input). Provider-internal: only AqpProvider.fetchMonthlyUsage
// calls it.
const aqpMonthlyUsagePath = "/api/v1/cqp/ccswitch/monthly_usage"

// SsoCookieName is the SSO_C session cookie name (set by auth/info after login).
// Shared by the provider's CookieHeader and login's SSO flow.
const SsoCookieName = "SSO_C"

// AqpAccountData is the persisted OAuth blob for an aqp pool account. The
// managed AQP key is NOT persisted (fetched on demand, cached in memory only).
type AqpAccountData struct {
	AccountID        string `json:"account_id"`
	CreatedAt        int64  `json:"created_at"`
	Email            string `json:"email"`
	LastRefreshAt    int64  `json:"last_refresh_at"`
	ProjectID        string `json:"project_id"`
	SSOSessionCookie string `json:"sso_session_cookie"` // full "SSO_C=<value>" or raw value
}

// CookieHeader builds a Cookie header value from the stored sso_session_cookie.
// The stored value may be the full "SSO_C=<value>" pair or just the raw value.
func CookieHeader(stored string) string {
	if stored == "" {
		return ""
	}
	if strings.Contains(stored, "=") {
		return stored
	}
	return fmt.Sprintf("%s=%s", SsoCookieName, stored)
}

// OAuthBlobStore is the per-account OAuth credential seam: Load returns the
// account's credential blob (the provider's own JSON shape — AqpAccountData /
// CodexAuthFile), Save persists it atomically, Delete removes it. Pooled
// accounts bind a pool-slot implementation (see providerbuild) so a token
// refresh writes back into the account's OWN pool entry under the pool's
// cross-process lock instead of clobbering sibling accounts or racing a
// parallel login.
//
// Load's contract: (nil, nil) means "no account stored" (never logged in /
// removed); every other error is a real store failure.
type OAuthBlobStore interface {
	Load() ([]byte, error)
	Save(blob []byte) error
	Delete() error
}
