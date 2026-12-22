package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/upstreamproxy"
)

const (
	// maxNotificationContentBytes matches notification-service's UTF-8 body cap
	// (4096 bytes) documented in docs/api.md.
	maxNotificationContentBytes = 4096
	// tokenRefreshLead refreshes cached JWTs 60s before expiry, per docs/api.md.
	tokenRefreshLead   = 60 * time.Second
	defaultTokenTTL    = 3600 * time.Second
	maxErrorBodyBytes  = 4096
	authTokenPath      = "/api/v1/auth/token"
	unifiedSendPath    = "/api/v1/notifications/send"
	defaultContentType = "application/json"
)

// Client calls the notification-service HTTP API (JWT auth + unified send).
// It caches the bearer token in memory, refreshes proactively before expiry,
// and retries once on HTTP 401. Secrets and tokens are never logged or returned
// in error messages.
type Client struct {
	baseURL      string
	clientID     string
	clientSecret string
	subject      string
	httpClient   *http.Client
	now          func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

// NewClient constructs a notification-service client from AlertConfig.
func NewClient(cfg configdomain.AlertConfig) *Client {
	return &Client{
		baseURL:      strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		clientID:     strings.TrimSpace(cfg.ClientID),
		clientSecret: cfg.ResolvedClientSecret(),
		subject:      cfg.ResolvedSubject(),
		httpClient: &http.Client{
			Timeout:   cfg.TimeoutDuration(),
			Transport: upstreamproxy.ProviderTransport(cfg.ProxyURL),
		},
		now: time.Now,
	}
}

// Ready reports whether the minimum credentials required to authenticate with
// notification-service are present.
func (c *Client) Ready() bool {
	return c != nil && c.baseURL != "" && c.clientID != "" && c.clientSecret != ""
}

type authTokenRequest struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Subject      string `json:"subject,omitempty"`
}

type authTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
}

type sendTargetPayload struct {
	Type         string `json:"type"`
	Email        string `json:"email,omitempty"`
	EmployeeCode string `json:"employee_code,omitempty"`
	GroupID      string `json:"group_id,omitempty"`
}

type unifiedSendRequest struct {
	Target              sendTargetPayload `json:"target"`
	Content             string            `json:"content"`
	Format              string            `json:"format"`
	UsableCriticalAlert *bool             `json:"usable_critical_alert,omitempty"`
}

type serviceErrorEnvelope struct {
	Error struct {
		Code         string `json:"code"`
		Message      string `json:"message"`
		UpstreamCode int    `json:"upstream_code"`
	} `json:"error"`
}

var errUnauthorized = errors.New("notification service returned 401 unauthorized")

// Send delivers one markdown notification to target via POST
// /api/v1/notifications/send. On HTTP 401 it invalidates the cached JWT and
// retries once with a fresh token.
func (c *Client) Send(ctx context.Context, target configdomain.AlertTarget, content string, critical bool) error {
	if !c.Ready() {
		return errors.New("notification client is not configured (missing base_url, client_id or client_secret)")
	}
	payload, err := buildSendPayload(target, content, critical)
	if err != nil {
		return err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal notification payload: %w", err)
	}

	token, err := c.getToken(ctx, false)
	if err != nil {
		return err
	}
	err = c.postSend(ctx, token, bodyBytes)
	if errors.Is(err, errUnauthorized) {
		c.invalidateToken(token)
		token, err = c.getToken(ctx, true)
		if err != nil {
			return err
		}
		err = c.postSend(ctx, token, bodyBytes)
	}
	return err
}

func buildSendPayload(target configdomain.AlertTarget, content string, critical bool) (unifiedSendRequest, error) {
	typ := target.EffectiveType()
	req := unifiedSendRequest{
		Content: TruncateUTF8Bytes(content, maxNotificationContentBytes),
		Format:  "markdown",
	}
	switch typ {
	case "single":
		req.Target = sendTargetPayload{
			Type:         "single",
			Email:        strings.TrimSpace(target.Email),
			EmployeeCode: strings.TrimSpace(target.EmployeeCode),
		}
		if req.Target.Email == "" && req.Target.EmployeeCode == "" {
			return unifiedSendRequest{}, errors.New("single alert target requires email or employee_code")
		}
		if critical {
			v := true
			req.UsableCriticalAlert = &v
		}
	case "group":
		gid := strings.TrimSpace(target.GroupID)
		if gid == "" {
			return unifiedSendRequest{}, errors.New("group alert target requires group_id")
		}
		req.Target = sendTargetPayload{
			Type:    "group",
			GroupID: gid,
		}
	default:
		return unifiedSendRequest{}, fmt.Errorf("unsupported alert target type %q", target.Type)
	}
	return req, nil
}

func (c *Client) postSend(ctx context.Context, token string, bodyBytes []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+unifiedSendPath, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build notification request: %w", err)
	}
	req.Header.Set("Content-Type", defaultContentType)
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("send notification: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: %s", errUnauthorized, summarizeServiceError(resp.StatusCode, errBody))
	}
	return fmt.Errorf("notification send failed (%s)", summarizeServiceError(resp.StatusCode, errBody))
}

func (c *Client) getToken(ctx context.Context, forceRefresh bool) (string, error) {
	now := c.nowTime()
	c.mu.Lock()
	if !forceRefresh && c.token != "" && now.Add(tokenRefreshLead).Before(c.expiresAt) {
		tok := c.token
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()

	subject := c.subject
	if subject == "" {
		subject = c.clientID
	}
	reqBytes, err := json.Marshal(authTokenRequest{
		ClientID:     c.clientID,
		ClientSecret: c.clientSecret,
		Subject:      subject,
	})
	if err != nil {
		return "", fmt.Errorf("marshal auth token request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+authTokenPath, bytes.NewReader(reqBytes))
	if err != nil {
		return "", fmt.Errorf("build auth token request: %w", err)
	}
	req.Header.Set("Content-Type", defaultContentType)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch notification token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil {
		return "", fmt.Errorf("read auth token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("notification auth failed (%s)", summarizeServiceError(resp.StatusCode, body))
	}
	var tokResp authTokenResponse
	if err := json.Unmarshal(body, &tokResp); err != nil {
		return "", fmt.Errorf("decode notification token response: %w", err)
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return "", errors.New("notification auth response missing access_token")
	}
	ttl := defaultTokenTTL
	if tokResp.ExpiresIn > 0 {
		ttl = time.Duration(tokResp.ExpiresIn) * time.Second
	}
	fetchedAt := c.nowTime()
	c.mu.Lock()
	c.token = tokResp.AccessToken
	c.expiresAt = fetchedAt.Add(ttl)
	c.mu.Unlock()
	return tokResp.AccessToken, nil
}

func (c *Client) invalidateToken(stale string) {
	c.mu.Lock()
	if c.token == stale {
		c.token = ""
		c.expiresAt = time.Time{}
	}
	c.mu.Unlock()
}

func (c *Client) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func summarizeServiceError(status int, body []byte) string {
	var env serviceErrorEnvelope
	if len(body) > 0 && json.Unmarshal(body, &env) == nil && (env.Error.Code != "" || env.Error.Message != "") {
		if env.Error.UpstreamCode != 0 {
			return fmt.Sprintf("HTTP %d %s (upstream=%d): %s", status, env.Error.Code, env.Error.UpstreamCode, SanitizeDetail(env.Error.Message, 200))
		}
		return fmt.Sprintf("HTTP %d %s: %s", status, env.Error.Code, SanitizeDetail(env.Error.Message, 200))
	}
	if s := SanitizeDetail(string(body), 200); s != "" {
		return fmt.Sprintf("HTTP %d: %s", status, s)
	}
	return fmt.Sprintf("HTTP %d", status)
}
