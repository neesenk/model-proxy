package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"model-proxy/internal/upstreamproxy"
)

const (
	alertStoreVersion = 1

	DefaultAlertTimeout                 = 10 * time.Second
	DefaultAlertCooldown                = 30 * time.Minute
	DefaultAlertRouteExhaustedThreshold = 2
	DefaultAlertRouteExhaustedWindow    = 5 * time.Minute
	DefaultAlertSubject                 = "model-proxy"
)

// AlertConfig is the sole authoritative configuration for background
// operational alerting, stored in ~/.model-proxy/alert.json (mode 0600),
// mirroring ~/.model-proxy/provider.json so neither credentials nor recipient
// identifiers (emails, employee codes, group IDs, internal URLs) enter
// config.yaml.
type AlertConfig struct {
	Version int  `json:"version"`
	Enabled bool `json:"enabled"`
	// Notification-service connection credentials (POST /api/v1/auth/token).
	BaseURL  string `json:"base_url,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	// ClientSecret holds the notification-service client secret (mode-0600
	// alert.json) or an env:VAR indirection resolved at read time.
	ClientSecret string `json:"client_secret,omitempty"`
	Subject      string `json:"subject,omitempty"`
	// ProxyURL overrides the outbound proxy chain for notification-service calls
	// (http/https/socks5 URL, or "off"/"direct"). Empty falls back to the
	// global proxy chain.
	ProxyURL string `json:"proxy_url,omitempty"`
	// Timeout bounds HTTP calls to notification-service (default 10s).
	Timeout string `json:"timeout,omitempty"`
	// Cooldown suppresses repeated notifications for the same active incident
	// (default 30m; "0" alerts once per incident until resolved).
	Cooldown string `json:"cooldown,omitempty"`
	// CriticalAlert sets SeaTalk's usable_critical_alert flag on critical
	// single-chat notifications unless overridden per target.
	CriticalAlert bool `json:"critical_alert,omitempty"`
	// RouteExhaustedThreshold is how many terminal 502s a route must incur
	// within RouteExhaustedWindow before alerting (default 2).
	RouteExhaustedThreshold int `json:"route_exhausted_threshold,omitempty"`
	// RouteExhaustedWindow is the sliding window for RouteExhaustedThreshold
	// (default 5m).
	RouteExhaustedWindow string `json:"route_exhausted_window,omitempty"`
	// Targets lists one or more single-chat or group-chat recipients.
	Targets []AlertTarget `json:"targets,omitempty"`
	// Rules toggles individual alert categories (all default to true).
	Rules AlertRulesConfig `json:"rules,omitempty"`
}

// AlertTarget identifies one SeaTalk recipient routed via
// POST /api/v1/notifications/send.
type AlertTarget struct {
	// Type is "single" or "group" (may be omitted when unambiguous from the
	// recipient fields below).
	Type         string `json:"type,omitempty"`
	Email        string `json:"email,omitempty"`
	EmployeeCode string `json:"employee_code,omitempty"`
	GroupID      string `json:"group_id,omitempty"`
	// UsableCriticalAlert optionally overrides AlertConfig.CriticalAlert for
	// this single-chat recipient.
	UsableCriticalAlert *bool `json:"usable_critical_alert,omitempty"`
}

// EffectiveType returns the normalized target type ("single" or "group"), or ""
// if unset and ambiguous.
func (t AlertTarget) EffectiveType() string {
	typ := strings.ToLower(strings.TrimSpace(t.Type))
	if typ != "" {
		return typ
	}
	hasSingle := strings.TrimSpace(t.Email) != "" || strings.TrimSpace(t.EmployeeCode) != ""
	hasGroup := strings.TrimSpace(t.GroupID) != ""
	switch {
	case hasSingle && !hasGroup:
		return "single"
	case hasGroup && !hasSingle:
		return "group"
	default:
		return ""
	}
}

// AlertRulesConfig toggles alert categories. Omitted fields default to true.
type AlertRulesConfig struct {
	Account   *bool `json:"account,omitempty"`
	Network   *bool `json:"network,omitempty"`
	Quota     *bool `json:"quota,omitempty"`
	DiskGuard *bool `json:"disk_guard,omitempty"`
	Recovery  *bool `json:"recovery,omitempty"`
}

func boolPtrOrDefault(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func (r AlertRulesConfig) AccountEnabled() bool   { return boolPtrOrDefault(r.Account, true) }
func (r AlertRulesConfig) NetworkEnabled() bool   { return boolPtrOrDefault(r.Network, true) }
func (r AlertRulesConfig) QuotaEnabled() bool     { return boolPtrOrDefault(r.Quota, true) }
func (r AlertRulesConfig) DiskGuardEnabled() bool { return boolPtrOrDefault(r.DiskGuard, true) }
func (r AlertRulesConfig) RecoveryEnabled() bool  { return boolPtrOrDefault(r.Recovery, true) }

// AlertStorePathUnder returns the alert.json location under an explicit home.
func AlertStorePathUnder(home string) string {
	return filepath.Join(home, ".model-proxy", "alert.json")
}

// AlertStorePath returns the alert.json location under the user's home dir.
func AlertStorePath() string {
	return AlertStorePathUnder(homeDir())
}

// LoadAlertStore reads and validates alert.json. A missing file yields a zero
// disabled AlertConfig without error (mirroring LoadProviderStore); a
// malformed, newer-version, or invalid file returns an error.
func LoadAlertStore(path string) (AlertConfig, error) {
	if strings.TrimSpace(path) == "" {
		return AlertConfig{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return AlertConfig{}, nil
		}
		return AlertConfig{}, fmt.Errorf("read alert store %s: %w", path, err)
	}
	// An existing alert.json defaults to enabled: true unless explicitly set to
	// false (mirroring web.enabled / pricing.enabled in config.yaml). A missing
	// file returns a disabled zero AlertConfig above.
	doc := AlertConfig{Enabled: true}
	if err := json.Unmarshal(data, &doc); err != nil {
		return AlertConfig{}, fmt.Errorf("parse alert store %s: %w", path, err)
	}
	if doc.Version > alertStoreVersion {
		return AlertConfig{}, fmt.Errorf("alert store %s: version %d is newer than this build supports (%d) — upgrade model-proxy", path, doc.Version, alertStoreVersion)
	}
	doc.normalize()
	if err := doc.Validate(); err != nil {
		return AlertConfig{}, fmt.Errorf("invalid alert store %s: %w", path, err)
	}
	return doc, nil
}

// SaveAlertStore validates cfg and atomically writes alert.json with mode 0600.
func SaveAlertStore(path string, cfg AlertConfig) error {
	cfg.Version = alertStoreVersion
	cfg.normalize()
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("refusing to write invalid alert store: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode alert store: %w", err)
	}
	return AtomicWriteMode(path, append(data, '\n'), 0o600)
}

func (a *AlertConfig) normalize() {
	a.BaseURL = strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
	a.ClientID = strings.TrimSpace(a.ClientID)
	a.ClientSecret = strings.TrimSpace(a.ClientSecret)
	a.Subject = strings.TrimSpace(a.Subject)
	a.ProxyURL = strings.TrimSpace(a.ProxyURL)
	a.Timeout = strings.TrimSpace(a.Timeout)
	a.Cooldown = strings.TrimSpace(a.Cooldown)
	a.RouteExhaustedWindow = strings.TrimSpace(a.RouteExhaustedWindow)
}

// ResolvedClientSecret returns the effective client_secret, expanding env:VAR
// if used.
func (a AlertConfig) ResolvedClientSecret() string {
	v := strings.TrimSpace(a.ClientSecret)
	if strings.HasPrefix(v, "env:") {
		return strings.TrimSpace(os.Getenv(strings.TrimPrefix(v, "env:")))
	}
	return v
}

// ResolvedSubject returns the JWT subject (Subject -> ClientID -> "model-proxy").
func (a AlertConfig) ResolvedSubject() string {
	if v := strings.TrimSpace(a.Subject); v != "" {
		return v
	}
	if v := strings.TrimSpace(a.ClientID); v != "" {
		return v
	}
	return DefaultAlertSubject
}

// TimeoutDuration returns the HTTP timeout for notification calls (default 10s).
func (a AlertConfig) TimeoutDuration() time.Duration {
	if strings.TrimSpace(a.Timeout) == "" {
		return DefaultAlertTimeout
	}
	if d, err := time.ParseDuration(a.Timeout); err == nil && d > 0 {
		return d
	}
	return DefaultAlertTimeout
}

// CooldownDuration returns the repeat-suppression window (default 30m; explicit
// "0" returns 0 = alert once per incident until resolved).
func (a AlertConfig) CooldownDuration() time.Duration {
	if strings.TrimSpace(a.Cooldown) == "" {
		return DefaultAlertCooldown
	}
	if d, err := time.ParseDuration(a.Cooldown); err == nil && d >= 0 {
		return d
	}
	return DefaultAlertCooldown
}

// RouteExhaustedThresholdValue returns the terminal-502 threshold (default 2).
func (a AlertConfig) RouteExhaustedThresholdValue() int {
	if a.RouteExhaustedThreshold > 0 {
		return a.RouteExhaustedThreshold
	}
	return DefaultAlertRouteExhaustedThreshold
}

// RouteExhaustedWindowDuration returns the sliding window for route-exhausted
// alerting (default 5m).
func (a AlertConfig) RouteExhaustedWindowDuration() time.Duration {
	if strings.TrimSpace(a.RouteExhaustedWindow) == "" {
		return DefaultAlertRouteExhaustedWindow
	}
	if d, err := time.ParseDuration(a.RouteExhaustedWindow); err == nil && d > 0 {
		return d
	}
	return DefaultAlertRouteExhaustedWindow
}

// Validate verifies all fields of AlertConfig.
func (a AlertConfig) Validate() error {
	if err := upstreamproxy.ValidateSetting(a.ProxyURL); err != nil {
		return fmt.Errorf("proxy_url: %w", err)
	}
	if baseURL := strings.TrimSpace(a.BaseURL); baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("base_url: %q must be a valid http(s) URL", baseURL)
		}
	}
	if secret := strings.TrimSpace(a.ClientSecret); strings.HasPrefix(secret, "env:") && !envRefValid(secret) {
		return fmt.Errorf("client_secret: invalid env: reference %q", secret)
	}
	if strings.TrimSpace(a.Timeout) != "" {
		d, err := time.ParseDuration(a.Timeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("timeout: invalid positive duration %q", a.Timeout)
		}
	}
	if strings.TrimSpace(a.Cooldown) != "" {
		d, err := time.ParseDuration(a.Cooldown)
		if err != nil || d < 0 {
			return fmt.Errorf("cooldown: invalid non-negative duration %q", a.Cooldown)
		}
	}
	if a.RouteExhaustedThreshold < 0 {
		return fmt.Errorf("route_exhausted_threshold: must be >= 1 (got %d)", a.RouteExhaustedThreshold)
	}
	if strings.TrimSpace(a.RouteExhaustedWindow) != "" {
		d, err := time.ParseDuration(a.RouteExhaustedWindow)
		if err != nil || d <= 0 {
			return fmt.Errorf("route_exhausted_window: invalid positive duration %q", a.RouteExhaustedWindow)
		}
	}
	for i, t := range a.Targets {
		if err := validateAlertTarget(i, t); err != nil {
			return err
		}
	}
	if a.Enabled {
		if strings.TrimSpace(a.BaseURL) == "" {
			return fmt.Errorf("base_url is required when enabled is true")
		}
		if strings.TrimSpace(a.ClientID) == "" {
			return fmt.Errorf("client_id is required when enabled is true")
		}
		if a.ResolvedClientSecret() == "" {
			return fmt.Errorf("client_secret is required when enabled is true")
		}
		if len(a.Targets) == 0 {
			return fmt.Errorf("targets: at least one target is required when enabled is true")
		}
	}
	return nil
}

func validateAlertTarget(index int, t AlertTarget) error {
	typ := t.EffectiveType()
	email := strings.TrimSpace(t.Email)
	emp := strings.TrimSpace(t.EmployeeCode)
	groupID := strings.TrimSpace(t.GroupID)
	switch typ {
	case "single":
		if email == "" && emp == "" {
			return fmt.Errorf("targets[%d]: single target requires email or employee_code", index)
		}
		if groupID != "" {
			return fmt.Errorf("targets[%d]: single target cannot set group_id", index)
		}
	case "group":
		if groupID == "" {
			return fmt.Errorf("targets[%d]: group target requires group_id", index)
		}
		if email != "" || emp != "" {
			return fmt.Errorf("targets[%d]: group target cannot set email or employee_code", index)
		}
	default:
		if strings.TrimSpace(t.Type) != "" {
			return fmt.Errorf("targets[%d]: invalid type %q — use single or group", index, t.Type)
		}
		return fmt.Errorf("targets[%d]: set type (single or group) and a matching recipient (email/employee_code or group_id)", index)
	}
	return nil
}
