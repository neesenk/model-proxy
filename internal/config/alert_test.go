package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAlertStoreLoadSaveAndDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, want := AlertStorePath(), filepath.Join(home, ".model-proxy", "alert.json"); got != want {
		t.Fatalf("AlertStorePath = %q, want %q", got, want)
	}

	path := filepath.Join(t.TempDir(), "alert.json")

	// Missing file returns zero disabled AlertConfig without error (mirrors LoadProviderStore).
	got, err := LoadAlertStore(path)
	if err != nil {
		t.Fatalf("LoadAlertStore(missing) err = %v", err)
	}
	if got.Enabled || got.BaseURL != "" || len(got.Targets) != 0 {
		t.Fatalf("LoadAlertStore(missing) = %+v, want zero", got)
	}

	want := AlertConfig{
		Enabled:       true,
		BaseURL:       "http://127.0.0.1:18080/",
		ClientID:      " model-proxy ",
		ClientSecret:  " test-secret-value ",
		Subject:       " model-proxy-prod ",
		ProxyURL:      "off",
		CriticalAlert: true,
		Targets: []AlertTarget{
			{Email: "ops@example.com"},
			{GroupID: "group-123"},
		},
	}
	if err := SaveAlertStore(path, want); err != nil {
		t.Fatalf("SaveAlertStore: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat alert.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("alert.json perm = %o, want 0600", perm)
	}

	loaded, err := LoadAlertStore(path)
	if err != nil {
		t.Fatalf("LoadAlertStore: %v", err)
	}
	if loaded.Version != 1 || !loaded.Enabled || loaded.BaseURL != "http://127.0.0.1:18080" ||
		loaded.ClientID != "model-proxy" || loaded.ResolvedClientSecret() != "test-secret-value" ||
		loaded.ResolvedSubject() != "model-proxy-prod" {
		t.Fatalf("loaded = %+v", loaded)
	}
	if loaded.TimeoutDuration() != DefaultAlertTimeout ||
		loaded.CooldownDuration() != DefaultAlertCooldown ||
		loaded.RouteExhaustedThresholdValue() != DefaultAlertRouteExhaustedThreshold ||
		loaded.RouteExhaustedWindowDuration() != DefaultAlertRouteExhaustedWindow {
		t.Fatalf("unexpected defaults: %+v", loaded)
	}
	if !loaded.Rules.AccountEnabled() || !loaded.Rules.NetworkEnabled() ||
		!loaded.Rules.QuotaEnabled() || !loaded.Rules.DiskGuardEnabled() ||
		!loaded.Rules.RecoveryEnabled() {
		t.Fatal("all alert rules should default to enabled")
	}
	if len(loaded.Targets) != 2 || loaded.Targets[0].EffectiveType() != "single" || loaded.Targets[1].EffectiveType() != "group" {
		t.Fatalf("targets = %+v", loaded.Targets)
	}

	// Malformed JSON fails.
	if err := os.WriteFile(path, []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAlertStore(path); err == nil {
		t.Fatal("expected parse error for malformed alert.json")
	}

	// Newer version fails closed.
	if err := os.WriteFile(path, []byte(`{"version":99,"enabled":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAlertStore(path); err == nil || !strings.Contains(err.Error(), "version 99") {
		t.Fatalf("expected newer-version error, got %v", err)
	}
}

func TestAlertConfigEnvSecretSubjectAndExplicitZeroCooldown(t *testing.T) {
	t.Setenv("TEST_ALERT_SECRET_VAR", "env-secret-123")
	path := filepath.Join(t.TempDir(), "alert.json")
	raw := `{
  "version": 1,
  "enabled": true,
  "base_url": "http://127.0.0.1:18080",
  "client_id": "cid",
  "client_secret": "env:TEST_ALERT_SECRET_VAR",
  "timeout": "5s",
  "cooldown": "0",
  "route_exhausted_threshold": 4,
  "route_exhausted_window": "2m",
  "targets": [
    {"type": "single", "employee_code": "24528", "usable_critical_alert": false}
  ],
  "rules": {
    "account": true,
    "network": false,
    "quota": false,
    "disk_guard": false,
    "recovery": false
  }
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAlertStore(path)
	if err != nil {
		t.Fatalf("LoadAlertStore: %v", err)
	}
	if cfg.ResolvedClientSecret() != "env-secret-123" {
		t.Fatalf("ResolvedClientSecret = %q", cfg.ResolvedClientSecret())
	}
	if cfg.ResolvedSubject() != "cid" {
		t.Fatalf("ResolvedSubject = %q, want cid", cfg.ResolvedSubject())
	}
	if (AlertConfig{}).ResolvedSubject() != DefaultAlertSubject {
		t.Fatalf("empty ResolvedSubject = %q, want %q", (AlertConfig{}).ResolvedSubject(), DefaultAlertSubject)
	}
	if cfg.TimeoutDuration() != 5*time.Second || cfg.CooldownDuration() != 0 ||
		cfg.RouteExhaustedThresholdValue() != 4 || cfg.RouteExhaustedWindowDuration() != 2*time.Minute {
		t.Fatalf("unexpected durations/thresholds: %+v", cfg)
	}

	// Omitting "enabled" in an existing alert.json defaults to enabled=true.
	omittedPath := filepath.Join(t.TempDir(), "alert-omitted.json")
	omittedRaw := `{"version":1,"base_url":"http://127.0.0.1:18080","client_id":"cid","client_secret":"sec","targets":[{"type":"single","email":"ops@example.com"}]}`
	if err := os.WriteFile(omittedPath, []byte(omittedRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	omittedCfg, err := LoadAlertStore(omittedPath)
	if err != nil {
		t.Fatalf("LoadAlertStore(omitted enabled): %v", err)
	}
	if !omittedCfg.Enabled {
		t.Fatal("existing alert.json omitting enabled should default to Enabled=true")
	}
	if !cfg.Rules.AccountEnabled() || cfg.Rules.NetworkEnabled() ||
		cfg.Rules.QuotaEnabled() || cfg.Rules.DiskGuardEnabled() ||
		cfg.Rules.RecoveryEnabled() {
		t.Fatalf("unexpected rule states: %+v", cfg.Rules)
	}
}

func TestAlertConfigValidationRejectsBadConfigs(t *testing.T) {
	validBase := AlertConfig{
		Enabled:      true,
		BaseURL:      "http://127.0.0.1:18080",
		ClientID:     "mp",
		ClientSecret: "sec",
		Targets:      []AlertTarget{{Type: "single", Email: "a@b.com"}},
	}
	cases := []struct {
		name    string
		mutate  func(*AlertConfig)
		wantSub string
	}{
		{
			name:    "enabled without base_url",
			mutate:  func(c *AlertConfig) { c.BaseURL = "" },
			wantSub: "base_url is required",
		},
		{
			name:    "enabled without client_id",
			mutate:  func(c *AlertConfig) { c.ClientID = "" },
			wantSub: "client_id is required",
		},
		{
			name:    "enabled without client_secret",
			mutate:  func(c *AlertConfig) { c.ClientSecret = "" },
			wantSub: "client_secret is required",
		},
		{
			name:    "enabled without targets",
			mutate:  func(c *AlertConfig) { c.Targets = nil },
			wantSub: "at least one target",
		},
		{
			name:    "invalid env: client_secret",
			mutate:  func(c *AlertConfig) { c.ClientSecret = "env:bad-name!" },
			wantSub: "invalid env: reference",
		},
		{
			name:    "invalid base_url",
			mutate:  func(c *AlertConfig) { c.BaseURL = "ftp://bad.example" },
			wantSub: "valid http(s) URL",
		},
		{
			name:    "invalid proxy_url",
			mutate:  func(c *AlertConfig) { c.ProxyURL = "bad://proxy" },
			wantSub: "proxy_url:",
		},
		{
			name:    "zero timeout",
			mutate:  func(c *AlertConfig) { c.Timeout = "0s" },
			wantSub: "timeout:",
		},
		{
			name:    "negative cooldown",
			mutate:  func(c *AlertConfig) { c.Cooldown = "-1m" },
			wantSub: "cooldown:",
		},
		{
			name:    "negative route_exhausted_threshold",
			mutate:  func(c *AlertConfig) { c.RouteExhaustedThreshold = -1 },
			wantSub: "route_exhausted_threshold:",
		},
		{
			name:    "zero route_exhausted_window",
			mutate:  func(c *AlertConfig) { c.RouteExhaustedWindow = "0s" },
			wantSub: "route_exhausted_window:",
		},
		{
			name:    "single target missing recipient",
			mutate:  func(c *AlertConfig) { c.Targets = []AlertTarget{{Type: "single"}} },
			wantSub: "requires email or employee_code",
		},
		{
			name:    "single target with group_id",
			mutate:  func(c *AlertConfig) { c.Targets = []AlertTarget{{Type: "single", Email: "a@b.com", GroupID: "g"}} },
			wantSub: "cannot set group_id",
		},
		{
			name:    "group target missing group_id",
			mutate:  func(c *AlertConfig) { c.Targets = []AlertTarget{{Type: "group"}} },
			wantSub: "requires group_id",
		},
		{
			name:    "group target with email",
			mutate:  func(c *AlertConfig) { c.Targets = []AlertTarget{{Type: "group", GroupID: "g", Email: "a@b.com"}} },
			wantSub: "cannot set email or employee_code",
		},
		{
			name:    "unknown target type",
			mutate:  func(c *AlertConfig) { c.Targets = []AlertTarget{{Type: "webhook", GroupID: "g"}} },
			wantSub: "invalid type",
		},
		{
			name:    "ambiguous omitted target type",
			mutate:  func(c *AlertConfig) { c.Targets = []AlertTarget{{Email: "a@b.com", GroupID: "g"}} },
			wantSub: "set type",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validBase
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if err := SaveAlertStore(filepath.Join(t.TempDir(), "alert.json"), cfg); err == nil {
				t.Fatalf("SaveAlertStore should refuse invalid config %q", tc.name)
			}
		})
	}
}
