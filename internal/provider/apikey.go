package provider

import (
	"fmt"
	"net/http"
)

// ApiKeyBase provides bound in-memory API-key Bearer injection for
// API-key-based providers (zhipu, deepseek, volcengine, etc.). Credentials are
// owned by internal/accounts pools and bound into each virtual instance at
// build time via NewApiKeyBaseWithKey.
type ApiKeyBase struct {
	key string
}

// NewApiKeyBaseWithKey binds an in-memory key for a pooled provider instance.
func NewApiKeyBaseWithKey(_ string, key string) *ApiKeyBase {
	return &ApiKeyBase{key: key}
}

// AuthHeaders injects the bound API key as a Bearer token.
func (b *ApiKeyBase) AuthHeaders(req *http.Request) error {
	key, err := b.LoadKey()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Del("x-api-key")
	return nil
}

// dualAuthHeaders injects the bound API key as BOTH Authorization: Bearer
// (OpenAI) and x-api-key (Anthropic), shared by dual-protocol providers.
func (b *ApiKeyBase) dualAuthHeaders(req *http.Request) error {
	key, err := b.LoadKey()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("x-api-key", key)
	return nil
}

// KeyReporter is the opt-in seam for apikey-backed providers to expose the
// raw credential for non-Authorization auth injection — the MCP gateway's
// custom auth headers (e.g. volcengine's X-Agent-Plan-Key). Like
// SecretReporter (docs/decisions/intentional-behaviors.md item 15), the value
// stays in memory: never serialized, logged, persisted, or exposed via any
// DTO/Web API. Providers embedding *ApiKeyBase promote ReportKey; OAuth
// providers (aqp/codex) do not implement it, so custom-header MCP servers
// fail closed on them.
type KeyReporter interface {
	ReportKey() (string, error)
}

// ReportKey implements KeyReporter: the same credential AuthHeaders injects
// as Bearer, returned raw for custom-header injection.
func (b *ApiKeyBase) ReportKey() (string, error) {
	return b.LoadKey()
}

// Refresh is a no-op: pool-bound keys are immutable for the generation.
func (b *ApiKeyBase) Refresh() error { return nil }

// LoadKey returns the bound API key, or a login-required error when empty.
func (b *ApiKeyBase) LoadKey() (string, error) {
	if b.key == "" {
		return "", fmt.Errorf("not logged in; run `model-proxy login` for this provider")
	}
	return b.key, nil
}

// AuthReady reports whether this provider holds a non-empty bound API key.
func (b *ApiKeyBase) AuthReady() bool {
	return b.key != ""
}
