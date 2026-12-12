package providerbuild

import (
	"encoding/json"
	"testing"

	"model-proxy/internal/accounts"
	"model-proxy/internal/provider"
)

// writeOAuthPool writes a plural OAuth pool for an aqp/codex provider: each
// seed becomes one OAuth-kind account whose blob is the marshaled AqpAccountData.
func writeOAuthPool(t *testing.T, name, providerID string, seeds ...provider.AqpAccountData) {
	t.Helper()
	p := accounts.Pool{Version: 1}
	for _, seed := range seeds {
		blob, err := json.Marshal(seed)
		if err != nil {
			t.Fatal(err)
		}
		id := seed.AccountID
		if id == "" {
			t.Fatal("seed needs AccountID (the id anchor source)")
		}
		p.Accounts = append(p.Accounts, accounts.Account{
			ID:      accounts.OAuthAccountID(id),
			Kind:    accounts.AccountKindOAuth,
			Label:   seed.Email,
			Email:   seed.Email,
			OAuth:   blob,
			AddedAt: "2026-07-15T00:00:00Z",
		})
	}
	if err := poolStore(t).Save(name, providerID, p); err != nil {
		t.Fatal(err)
	}
}

// TestBuildProviders_UnrollsOAuthPool pins the OAuth pool contract: an aqp
// pool with N accounts unrolls to N virtuals keyed "name#<accountID>", the
// parent is not runnable, and every account's secret joins the OAuth subset
// under a per-account label.
func TestBuildProviders_UnrollsOAuthPool(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeOAuthPool(t, "aqp", "aqp",
		provider.AqpAccountData{AccountID: "one@x.com", Email: "one@x.com", SSOSessionCookie: "SSO_C=one"},
		provider.AqpAccountData{AccountID: "two@x.com", Email: "two@x.com", SSOSessionCookie: "SSO_C=two"},
	)

	cfg := poolConfig("aqp")
	built := BuildProviders(cfg, poolStore(t), testBuildOpts())
	if p := built.Providers["aqp"]; p != nil {
		t.Fatal("parent aqp must not be a runnable key when pooled")
	}
	vidA := "aqp#" + accounts.OAuthAccountID("one@x.com")
	vidB := "aqp#" + accounts.OAuthAccountID("two@x.com")
	if built.Providers[vidA] == nil || built.Providers[vidB] == nil {
		t.Fatalf("virtuals missing: %v", built.Providers)
	}
	if vids := built.PoolIndex["aqp"]; len(vids) != 2 || built.ParentOf[vidA] != "aqp" || built.ParentOf[vidB] != "aqp" {
		t.Fatalf("poolIndex/parentOf wrong: %v / %v", built.PoolIndex, built.ParentOf)
	}
}

// TestPoolOAuthStore_SaveReplacesOnlyOwnAccount is the rotating-refresh_token
// regression: two accounts share one pool; concurrent Save traffic on slot A
// must never drop or clobber slot B's blob (the write runs inside the pool's
// cross-process lock).
func TestPoolOAuthStore_SaveReplacesOnlyOwnAccount(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := poolStore(t)
	writeOAuthPool(t, "codex", "codex",
		provider.AqpAccountData{AccountID: "a@x.com", SSOSessionCookie: "SSO_C=a"},
	)
	// (aqp-shaped blobs are fine as opaque payloads here; the store is
	// shape-agnostic.)
	idA := accounts.OAuthAccountID("a@x.com")
	idB := "bbbbbbbbbbbbbbbb"
	// Add the second account directly.
	err := store.WithLock("codex", func() error {
		pool, err := store.Load("codex", "codex")
		if err != nil {
			return err
		}
		pool.Accounts = append(pool.Accounts, accounts.Account{
			ID: idB, Kind: accounts.AccountKindOAuth, Label: "b", OAuth: []byte(`{"b":1}`), AddedAt: "2026-07-15T00:00:00Z",
		})
		return store.Save("codex", "codex", pool)
	})
	if err != nil {
		t.Fatal(err)
	}

	slotA := poolOAuthStore{store: store, name: "codex", providerID: "codex", id: idA}
	// A rotation-shaped write: brand-new blob for A.
	if err := slotA.Save([]byte(`{"rotated":"refresh-v2"}`)); err != nil {
		t.Fatal(err)
	}
	pool, err := store.Load("codex", "codex")
	if err != nil || len(pool.Accounts) != 2 {
		t.Fatalf("pool after save = %+v, %v", pool, err)
	}
	// The pool save re-indents RawMessage blobs; compare semantic JSON.
	blobJSON := func(raw []byte) string {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("blob not JSON: %v (%s)", err, raw)
		}
		out, _ := json.Marshal(v)
		return string(out)
	}
	for _, a := range pool.Accounts {
		switch a.ID {
		case idA:
			if got := blobJSON(a.OAuth); got != `{"rotated":"refresh-v2"}` {
				t.Fatalf("slot A blob = %s", got)
			}
		case idB:
			if got := blobJSON(a.OAuth); got != `{"b":1}` {
				t.Fatalf("slot B blob must be untouched, got %s", got)
			}
		}
	}
	// Load reads the account's own slot; a removed account reads as absent.
	blob, err := slotA.Load()
	if err != nil || blobJSON(blob) != `{"rotated":"refresh-v2"}` {
		t.Fatalf("slot A load = %s, %v", blob, err)
	}
	if err := slotA.Delete(); err != nil {
		t.Fatal(err)
	}
	pool, err = store.Load("codex", "codex")
	if err != nil || len(pool.Accounts) != 1 || pool.Accounts[0].ID != idB {
		t.Fatalf("pool after delete = %+v, %v", pool, err)
	}
	if blob, err := slotA.Load(); err != nil || blob != nil {
		t.Fatalf("removed account must read as absent, got %s, %v", blob, err)
	}
}
