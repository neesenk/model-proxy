package providerbuild

import (
	"encoding/json"
	"strings"
	"testing"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
)

// authenticated_test.go covers AuthenticatedProviders — the offline,
// booleans-only projection of "which config-level providers can authenticate"
// that takeover prunes its model list by. It must agree with the runtime's
// authNotReady/expandTarget semantics: same BuildProviders pass (unbuilt ⇒
// not authenticated), same AuthReady reads, virtuals folded to parents,
// credential-free providers (static) authenticated whenever built, and the
// set NEVER carries false members (an all-logged-out config yields an EMPTY
// set — takeover's fresh-setup abstain keys off that).

func authConfig() *configdomain.Config {
	return &configdomain.Config{Providers: map[string]configdomain.Provider{
		"zhipu":       {OpenAIBaseURL: "http://x", Provider: "zhipu"},
		"opencode-go": {OpenAIBaseURL: "http://y", Provider: "opencode-go"},
		"codex":       {OpenAIBaseURL: "http://z", Provider: "codex"},
		"st":          {OpenAIBaseURL: "http://s", Provider: "static"},
	}}
}

// TestAuthenticatedProviders_MirrorsAuthReady pins the per-provider verdicts:
// pooled account ⇒ authenticated; missing credentials ⇒ ABSENT from the
// set (never a false member); codex authenticated iff its OAuth pool holds a
// token; static authenticated whenever built (pool present), absent otherwise.
func TestAuthenticatedProviders_MirrorsAuthReady(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := authConfig()

	// Nothing logged in anywhere: the set is EMPTY (the fresh-setup abstain
	// contract — a false-member bug here would silently flip takeover into
	// pruning every model).
	if empty := AuthenticatedProvidersForHome(cfg, home); len(empty) != 0 {
		t.Fatalf("no logins: authed = %v, want empty set", empty)
	}

	// zhipu logs in; codex gets a pooled OAuth account.
	writePool(t, "zhipu", "zhipu", "SOLO")
	blob, _ := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens":    map[string]string{"access_token": "T", "refresh_token": "R", "account_id": "acct-1"},
	})
	if err := poolStore(t).Save("codex", "codex", accounts.Pool{
		Version: 1,
		Accounts: []accounts.Account{{
			ID:      accounts.OAuthAccountID("acct-1"),
			Kind:    accounts.AccountKindOAuth,
			Label:   "acct-1",
			OAuth:   blob,
			AddedAt: "2026-07-15T00:00:00Z",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	got := AuthenticatedProvidersForHome(cfg, home)
	if !got["zhipu"] {
		t.Errorf("zhipu with pooled key must be authenticated: %v", got)
	}
	if !got["codex"] {
		t.Errorf("codex with pooled OAuth tokens must be authenticated: %v", got)
	}
	if _, present := got["opencode-go"]; present {
		t.Errorf("opencode-go without login must be absent, set must carry only TRUE members: %v", got)
	}
	if got["st"] {
		t.Errorf("static without a pool must be absent from the set: %v", got)
	}
}

// TestAuthenticatedProviders_FoldsPoolVirtualsToParent: a multi-account pool
// authenticates the CONFIG-LEVEL parent name (routes target the parent; the
// runtime fans out per account) and no virtual "name#id" ever leaks into the
// set. static WITH a pool is built credential-free ⇒ authenticated.
func TestAuthenticatedProviders_FoldsPoolVirtualsToParent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := authConfig()
	writePool(t, "zhipu", "zhipu", "KEY-A", "KEY-B")
	writePool(t, "st", "static", "STATIC-KEY")

	got := AuthenticatedProvidersForHome(cfg, home)
	if !got["zhipu"] {
		t.Fatalf("pooled zhipu must authenticate its parent name: %v", got)
	}
	if !got["st"] {
		t.Errorf("static with a pool must be authenticated: %v", got)
	}
	for name := range got {
		if strings.Contains(name, "#") {
			t.Errorf("set leaked virtual id %q (want parent names only): %v", name, got)
		}
	}
}
