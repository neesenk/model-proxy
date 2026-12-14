package app

import (
	"context"
	"fmt"
	"testing"

	"model-proxy/internal/provider"
)

// TestReload_CarriesTheMintedKeyToTheRebuiltProvider: a reload rebuilds every
// provider, and the rebuilt aqp provider used to come up keyless — the next
// request minted on the request path, or the refresh loop re-minted at its
// next beat, hours before the key's TTL (2026-12-14: refreshed 10:24:16 at
// boot and again 12:24:15, thirteen seconds after provider.json was saved).
// The key minted before the reload is the one the rebuilt provider serves.
func TestReload_CarriesTheMintedKeyToTheRebuiltProvider(t *testing.T) {
	leakCheckAfterClose(t, "reload carrying the minted key")
	newKeyRefreshHome(t)
	stub := newKeyMintStub(t)
	cfg := keyRefreshConfig(stub.url, "")
	cfg.Listen = "127.0.0.1:0"
	p := newTestProxy(t, cfg)
	beforeImpl := p.providerSnapshot()[aqpVirtualKey(t, p)]
	before, ok := beforeImpl.(provider.KeyRefresher)
	if !ok {
		t.Fatalf("aqp provider %T does not refresh its key", beforeImpl)
	}
	if minted, err := before.RefreshKeyIfDue(context.Background()); err != nil || !minted {
		t.Fatalf("mint before the reload: minted=%v err=%v, want the account's key", minted, err)
	}
	stub.awaitMint(1)

	// Saving provider.json reloads from the same account and mint endpoint.
	cfgPath := writeConfigFile(t, fmt.Sprintf("listen: 127.0.0.1:0\nproviders:\n  aqp: {provider_id: aqp, anthropic_base_url: http://upstream.invalid, aqp_mint_url: %q}\n", stub.url))
	if err := reloadWithFixtures(t, p, cfgPath); err != nil {
		t.Fatalf("reload: %v", err)
	}
	rebuilt := p.providerSnapshot()[aqpVirtualKey(t, p)]
	if rebuilt == beforeImpl {
		t.Fatalf("reload left the aqp provider instance in place (%T); want it rebuilt", rebuilt)
	}
	after, ok := rebuilt.(provider.KeyRefresher)
	if !ok {
		t.Fatalf("rebuilt aqp provider %T does not refresh its key", rebuilt)
	}
	// The rebuilt provider holds the key: a refresh pass finds nothing due and
	// the mint endpoint is not asked again.
	if minted, err := after.RefreshKeyIfDue(context.Background()); err != nil || minted {
		t.Fatalf("refresh pass after the reload: minted=%v err=%v, want nothing due\nserve.log:\n%s", minted, err, captureServeLog(t).text())
	}
	if mints := stub.count(); mints != 1 {
		t.Fatalf("mints = %d, want 1: the key minted before the reload must follow the account across it", mints)
	}
}
