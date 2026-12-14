package provider

import (
	"context"
	"testing"
)

// A reload rebuilds every provider, and the rebuilt aqp instance came up with
// no key: whichever of its requests arrived first minted on the request path
// (the others queued behind that mint), or — if none did before the refresh
// loop's next beat — the loop minted hours before the key's TTL. On 2026-12-14
// serve.log shows the key refreshed at 10:24:16 (boot) and again at 12:24:15,
// thirteen seconds after provider.json was saved, then every 361 minutes; the
// same early re-mint followed the provider saves of 12-11 14:07 and 12-12
// 16:01. The minted key follows the account across the reload instead.

// otherKind is a provider of another kind built on the same auth injector:
// the key follows the account's own provider kind, not whichever type wraps
// the injector.
type otherKind struct{ AqpProvider }

// rebuiltAqp is the provider a reload builds from the same account: a fresh
// key provider minting at the same endpoint, on the same clock.
func rebuiltAqp(prior *AqpKeyProvider) *AqpProvider {
	next := NewAqpKeyProviderWithStore(prior.mintURL, prior.store)
	next.ttl, next.now = prior.ttl, prior.now
	return &AqpProvider{auth: next}
}

// TestAqpKeyFollowsTheAccountAcrossReload: the rebuilt provider serves the
// key the previous generation minted — nothing is due, nothing is minted —
// and the key keeps its own age: at its TTL the rebuilt provider refreshes it.
func TestAqpKeyFollowsTheAccountAcrossReload(t *testing.T) {
	rig, prior := newAqpKeyRig(t, "key-1", "key-2")
	ctx := context.Background()
	if minted, err := prior.RefreshKeyIfDue(ctx); err != nil || !minted {
		t.Fatalf("first mint: minted=%v err=%v, want the account's key", minted, err)
	}

	next := rebuiltAqp(prior)
	if !next.AdoptKeyFrom(&AqpProvider{auth: prior}) {
		t.Fatal("the rebuilt provider did not take over the key minted at its own endpoint")
	}
	if key, err := injectedKey(next.auth.(*AqpKeyProvider)); err != nil || key != "Bearer key-1" {
		t.Fatalf("rebuilt provider injects %q, %v; want the carried key", key, err)
	}
	if minted, err := next.RefreshKeyIfDue(ctx); err != nil || minted {
		t.Fatalf("refresh pass after the reload: minted=%v err=%v; want nothing due", minted, err)
	}
	if mints := rig.mints(); mints != 1 {
		t.Fatalf("mints = %d, want 1 (before the reload)", mints)
	}

	// The carried key ages from its own mint.
	rig.advance(prior.KeyTTL())
	if minted, err := next.RefreshKeyIfDue(ctx); err != nil || !minted {
		t.Fatalf("refresh pass at the carried key's TTL: minted=%v err=%v; want a refresh", minted, err)
	}
	if key, _ := injectedKey(next.auth.(*AqpKeyProvider)); key != "Bearer key-2" {
		t.Fatalf("rebuilt provider injects %q after its TTL; want the refreshed key", key)
	}
}

// TestAqpKeyIsNotCarriedIntoAnotherMint: a key belongs to the endpoint that
// minted it. A rebuilt provider minting elsewhere mints its own; one that
// already holds a key (or is minting one) keeps it; a previous provider that
// held no key leaves nothing to carry; and a provider with an explicit auth
// injector has no minted key to carry at all.
func TestAqpKeyIsNotCarriedIntoAnotherMint(t *testing.T) {
	rig, prior := newAqpKeyRig(t, "key-1", "key-2")
	ctx := context.Background()
	if minted, err := prior.RefreshKeyIfDue(ctx); err != nil || !minted {
		t.Fatalf("first mint: minted=%v err=%v, want the account's key", minted, err)
	}

	_, elsewhere := newAqpKeyRig(t, "key-9") // a provider minting at another endpoint
	if (&AqpProvider{auth: elsewhere}).AdoptKeyFrom(&AqpProvider{auth: prior}) {
		t.Fatal("a key minted at another endpoint was carried over")
	}
	if key, err := injectedKey(elsewhere); err != nil || key != "Bearer key-9" {
		t.Fatalf("provider minting elsewhere injects %q, %v; want its own key", key, err)
	}

	own := NewAqpKeyProviderWithStore(prior.mintURL, prior.store)
	own.now = prior.now
	if minted, err := own.RefreshKeyIfDue(ctx); err != nil || !minted {
		t.Fatalf("own mint: minted=%v err=%v", minted, err)
	}
	rig.advance(prior.KeyTTL()) // the previous generation's key is stale; the rebuilt one's is not
	if (&AqpProvider{auth: own}).AdoptKeyFrom(&AqpProvider{auth: prior}) {
		t.Fatal("a rebuilt provider that already holds a key took the stale carried one")
	}
	if key, _ := injectedKey(own); key != "Bearer key-2" {
		t.Fatalf("rebuilt provider injects %q; want the key it minted itself, not the stale carried one", key)
	}

	empty := NewAqpKeyProviderWithStore(prior.mintURL, prior.store)
	if (&AqpProvider{auth: empty}).AdoptKeyFrom(&AqpProvider{auth: NewAqpKeyProviderWithStore(prior.mintURL, prior.store)}) {
		t.Fatal("a previous generation without a key carried one over")
	}
	if (&AqpProvider{auth: empty}).AdoptKeyFrom(&otherKind{AqpProvider: AqpProvider{auth: prior}}) {
		t.Fatal("a previous provider of another kind carried a key over")
	}
	if (&AqpProvider{auth: empty}).AdoptKeyFrom(nil) {
		t.Fatal("a missing previous provider carried a key over")
	}
}
