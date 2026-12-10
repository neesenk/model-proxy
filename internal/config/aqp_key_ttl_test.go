package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// aqp_key_ttl is how long the aqp provider uses a minted key before the
// proxy's background refresh replaces it. It took the place of a 50-minute
// constant on 2026-12-10; the operator's trial value is six hours.

// TestAqpKeyTTLOverridesTheDefault: the yaml key reaches the provider and
// parses; unset is the default; the provider.json store keeps the setting.
func TestAqpKeyTTLOverridesTheDefault(t *testing.T) {
	cfg, err := LoadConfigFromBytes("test", []byte(`listen: 127.0.0.1:1
providers:
  aqp: {provider_id: aqp, openai_base_url: "https://x", aqp_key_ttl: 90m}
  other: {provider_id: static, openai_base_url: "https://y", models: [m]}
`))
	if err != nil {
		t.Fatalf("LoadConfigFromBytes: %v", err)
	}
	if cfg.Providers["aqp"].AqpKeyTTL != "90m" || cfg.Providers["aqp"].AqpKeyTTLDuration() != 90*time.Minute {
		t.Fatalf("aqp_key_ttl = %q → %v, want 90m", cfg.Providers["aqp"].AqpKeyTTL, cfg.Providers["aqp"].AqpKeyTTLDuration())
	}
	if got := cfg.Providers["other"].AqpKeyTTLDuration(); got != DefaultAqpKeyTTL {
		t.Fatalf("a provider without aqp_key_ttl reports %v, want the default %v", got, DefaultAqpKeyTTL)
	}
	if DefaultAqpKeyTTL != 6*time.Hour {
		t.Fatalf("DefaultAqpKeyTTL = %v, want the documented 6h", DefaultAqpKeyTTL)
	}
	// A hand-built Provider with a value validation would reject falls back
	// to the default rather than minting on a zero or negative TTL.
	for _, bad := range []string{"nope", "0", "-1h"} {
		if got := (Provider{AqpKeyTTL: bad}).AqpKeyTTLDuration(); got != DefaultAqpKeyTTL {
			t.Errorf("aqp_key_ttl %q → %v, want the default", bad, got)
		}
	}

	// The provider.json store serializes the same struct: the setting
	// survives a round trip, and an unset one adds no key.
	stored, err := json.Marshal(Provider{Provider: "aqp", AqpKeyTTL: "2h"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored), `"aqp_key_ttl":"2h"`) {
		t.Errorf("stored provider = %s, want aqp_key_ttl kept", stored)
	}
	if bare, _ := json.Marshal(Provider{Provider: "aqp"}); strings.Contains(string(bare), "aqp_key_ttl") {
		t.Errorf("stored provider without the setting = %s, want no aqp_key_ttl key", bare)
	}
}

// TestValidate_AqpKeyTTL: the refresh loop looks once a minute, so a shorter
// TTL could never take effect, and anything that does not parse would
// otherwise silently mean the default.
func TestValidate_AqpKeyTTL(t *testing.T) {
	for _, bad := range []string{"50", "six hours", "30s", "0", "-1h", "6 h"} {
		err := (&Config{
			Listen:    "127.0.0.1:1",
			Providers: map[string]Provider{"aqp": {OpenAIBaseURL: "https://x", Provider: "aqp", AqpKeyTTL: bad}},
		}).validate()
		if err == nil || !strings.Contains(err.Error(), `provider "aqp": aqp_key_ttl `) {
			t.Errorf("aqp_key_ttl %q: err = %v, want a provider-level validation error", bad, err)
		}
	}
	for _, good := range []string{"", "1m", "6h", "24h", "168h"} {
		err := (&Config{
			Listen:    "127.0.0.1:1",
			Providers: map[string]Provider{"aqp": {OpenAIBaseURL: "https://x", Provider: "aqp", AqpKeyTTL: good}},
		}).validate()
		if err != nil {
			t.Errorf("aqp_key_ttl %q: err = %v, want valid", good, err)
		}
	}
}
