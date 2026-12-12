package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpstreamTimeoutZeroRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "listen: 127.0.0.1:0\nproviders:\n  z:\n    provider_id: static\n    openai_base_url: https://api.example.com/v1\nscheduling:\n  upstream_timeout: \"0\"\n"
	_, err := LoadConfigFromBytes(path, []byte(yaml))
	if err == nil {
		t.Fatal("upstream_timeout \"0\" accepted, want validation error")
	}
	if !strings.Contains(err.Error(), "upstream_timeout") {
		t.Fatalf("err = %v, want error mentioning upstream_timeout", err)
	}
}
