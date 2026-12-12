// Package providerbuild owns constructing provider.Provider instances from
// config + account snapshot: credential-pool unrolling, credential binding,
// the volcengine V4-signed model listing, codex client-version resolution,
// and the guard known-secret collection that rides the same pass. It must
// stay free of Proxy/runtime state.
package providerbuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"model-proxy/internal/display"
	"model-proxy/internal/observe/logx"
	"net/http"
	"sort"
	"strings"
	"time"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	"model-proxy/internal/upstreamproxy"
)

// BuildProviders creates provider.Provider instances from config. Each provider
// owns its auth/usage/quota/logout (Phase 1-5 + aqp-fetch migration); BuildOne
// only wires the remaining callback (FetchModelsFn: volcengine's V4-signed
// ListArkAgentPlanModel) + the per-provider config fields.
//
// A provider whose credential snapshot has accounts is UNROLLED into one
// virtual provider per account, keyed "name#<accountID>", regardless of pool
// size — the account id is the stable identity, so adding or removing sibling
// accounts never rewrites an account's key (usage stats, quota snapshots and
// request-log attribution all keep following the same account). The parent
// name is NOT a key (only the virtuals are). Only the no-plural-file /
// BuildProviders constructs provider instances from config + plural account
// pools (accounts.Store). Every auth-bearing provider runs from its plural
// pool ("name#<accountID>").
//
// It also derives the credential-pool index maps in the SAME pass:
//   - poolIndex[parent] = its sorted virtual ids ("name#<accountID>")
//   - parentOf[vid]     = the parent name
//
// Loading the pool once (rather than separately in buildPoolIndex) closes a
// TOCTOU window across reload and guarantees the index only references virtual
// ids that actually exist in the returned providers map: a virtual whose
// BuildOne returned nil (provider.New error) is skipped in BOTH the providers
// map AND the index.
type Build struct {
	Providers map[string]provider.Provider
	PoolIndex map[string][]string
	ParentOf  map[string]string
	Eligible  map[string]bool
}

// BuildOptions carries the process-environment seams BuildProviders needs:
// codex version probes and the volcengine signed model-list call. Tests
// inject fakes; production wires the real ones.
type BuildOptions struct {
	codexCLIVersion   func() string
	codexCacheVersion func() string
	// ListArkAgentPlanModelIDs runs the signed model listing with the caller's
	// own bound AK/SK pair. proxyURL is the provider's own
	// providers.<name>.proxy_url (empty = the global chain).
	ListArkAgentPlanModelIDs func(ctx context.Context, provName, ak, sk, proxyURL string) ([]string, error)
}

// BuildProviders creates provider.Provider instances from config, unrolling
// multi-account credential pools into virtual providers ("name#<accountID>").
func BuildProviders(cfg *configdomain.Config, store accounts.Store, opts BuildOptions) Build {
	m := map[string]provider.Provider{}
	poolIndex := map[string][]string{}
	parentOf := map[string]string{}
	eligible := map[string]bool{}
	for name, prov := range cfg.Providers {
		// One storage read decides both credentials and authority for every
		// provider kind (API-key AND OAuth pools). An unreadable plural file is
		// never downgraded to the legacy singular key.
		snapshot, poolErr := store.LoadSnapshot(name, prov.Provider)
		if poolErr != nil {
			logx.Warnf("[proxy] pool %s unreadable: %v; disabling provider", name, poolErr)
			continue
		}
		if len(snapshot.ReloginNeeded) > 0 {
			// keychain→file switch with unrestorable entries: labels/ids only —
			// no secret material exists for these accounts anymore.
			labels := make([]string, 0, len(snapshot.ReloginNeeded))
			for _, a := range snapshot.ReloginNeeded {
				labels = append(labels, a.Label)
			}
			logx.Warnf("[proxy] pool %s: %d account(s) kept as metadata only after keychain→file switch (keychain entries missing); login again to re-add: %s",
				name, len(labels), strings.Join(labels, ", "))
		}
		if snapshot.Source != accounts.SourcePlural {
			// Credential-free custom providers (registered without
			// AuthReadyProvider, e.g. test fixtures) may run without a pool;
			// static is explicitly plural-only and all auth-bearing providers
			// require a plural pool.
			if prov.Provider != "static" {
				if p := BuildOne(opts, name, prov, accounts.Credentials{}); p != nil {
					if _, needsAuth := p.(provider.AuthReadyProvider); !needsAuth {
						m[name] = p
						eligible[name] = true
					}
				}
			}
			continue
		}
		if len(snapshot.Pool.Accounts) == 0 {
			logx.Warnf("[proxy] pool %s exists but has 0 accounts; disabling provider", name)
			continue
		}
		if prov.Provider == "aqp" || prov.Provider == "codex" {
			// An OAuth provider's pool must be entirely OAuth entries — a
			// stray API-key-shaped pool (operator mistake) is a corrupt
			// authority: fail-closed rather than building instances bound
			// to meaningless slots.
			oauthShaped := true
			for _, a := range snapshot.Pool.Accounts {
				if !accounts.IsOAuthAccount(a) {
					oauthShaped = false
					break
				}
			}
			if !oauthShaped {
				logx.Warnf("[proxy] pool %s has non-oauth accounts under an oauth provider; disabling provider (remove the pool file or re-login)", name)
				continue
			}
			vids := make([]string, 0, len(snapshot.Pool.Accounts))
			for _, a := range snapshot.Pool.Accounts {
				vid := name + "#" + a.ID
				slot := poolOAuthStore{store: store, name: name, providerID: prov.Provider, id: a.ID}
				p := buildOneWithStore(opts, name, prov, slot)
				if p == nil {
					continue
				}
				m[vid] = p
				vids = append(vids, vid)
				parentOf[vid] = name
			}
			if len(vids) > 0 {
				sort.Strings(vids)
				poolIndex[name] = vids
				eligible[name] = true
			}
			continue
		}
		pool := snapshot.Pool
		vids := make([]string, 0, len(pool.Accounts))
		for _, a := range pool.Accounts {
			vid := name + "#" + a.ID
			p := BuildOne(opts, name, prov, a.Credentials())
			if p == nil {
				continue
			}
			m[vid] = p
			vids = append(vids, vid)
			parentOf[vid] = name
		}
		if len(vids) > 0 {
			sort.Strings(vids)
			poolIndex[name] = vids
			eligible[name] = true
		}
	}
	return Build{
		Providers: m,
		PoolIndex: poolIndex,
		ParentOf:  parentOf,
		Eligible:  eligible,
	}
}

// AuthenticatedProviders reports which CONFIG-LEVEL provider names can
// authenticate right now — the offline twin of the runtime's
// authNotReady/expandTarget projection that keeps not-logged-in providers'
// models out of the effective routing table (/v1/models, forward). Same two
// signals the reload path uses: the BuildProviders pass itself (an unbuilt
// provider — unreadable pool, empty credential tombstone, failed BuildOne —
// authenticates nothing) and each built impl's AuthReady (bound pool key,
// loadable legacy singular file, or codex/aqp OAuth store; disk/keychain
// reads only, never network). Pool virtuals fold back to their parent name
// (config routes target the parent; the runtime fans out per account).
// Credential-free providers (static: no AuthReady marker) count as
// authenticated whenever built, mirroring expandTarget. Only booleans leave
// this function — callers that must not hold credential VALUES (takeover's
// model-list pruning) use it instead of BuildProviders' Secrets.
func AuthenticatedProviders(cfg *configdomain.Config, store accounts.Store, opts BuildOptions) map[string]bool {
	built := BuildProviders(cfg, store, opts)
	out := make(map[string]bool, len(built.Providers))
	for name, impl := range built.Providers {
		if parent, ok := built.ParentOf[name]; ok {
			name = parent
		}
		if _, done := out[name]; done {
			continue
		}
		if ar, ok := impl.(provider.AuthReadyProvider); ok {
			if ar.AuthReady() {
				out[name] = true // only TRUE members: the set is "can authenticate"
			}
			continue
		}
		out[name] = true // credential-free (static): routable whenever built
	}
	return out
}

// AuthenticatedProvidersForHome is AuthenticatedProviders rooted at a home
// directory — the offline consumer's seam (takeover and friends hold a
// homeDir, not a store).
func AuthenticatedProvidersForHome(cfg *configdomain.Config, homeDir string) map[string]bool {
	return AuthenticatedProviders(cfg, accounts.NewStore(homeDir), BuildOptions{})
}

// BuildOne constructs a single provider instance bound to cred.
func BuildOne(opts BuildOptions, name string, prov configdomain.Provider, cred accounts.Credentials) provider.Provider {
	return buildOne(opts, name, prov, cred, nil)
}

// buildOneWithStore is BuildOne for a pooled aqp/codex account: the OAuth
// blob seam binds the instance to that account's pool slot (reads and refresh
// write-backs stay inside the slot).
func buildOneWithStore(opts BuildOptions, name string, prov configdomain.Provider, store provider.OAuthBlobStore) provider.Provider {
	return buildOne(opts, name, prov, accounts.Credentials{}, store)
}

func buildOne(opts BuildOptions, name string, prov configdomain.Provider, cred accounts.Credentials, oauthStore provider.OAuthBlobStore) provider.Provider {
	pcfg := &provider.Config{
		ProviderID:       prov.Provider,
		ProviderName:     name,
		OpenAIBaseURL:    prov.OpenAIBaseURL,
		DecisionsBaseURL: prov.DecisionsBaseURL,
		Headers:          prov.Headers,
		UsageURL:         prov.UsageURL,
		ProxyURL:         prov.ProxyURL,
		AqpMintURL:       prov.AqpMintURL,          // aqp: without this the key mint POSTs to ""
		AqpKeyTTL:        prov.AqpKeyTTLDuration(), // aqp: how long a minted key serves before the proxy's background refresh
		BoundAPIKey:      cred.APIKey,              // binding point #1 (forward path)
		Models:           prov.Models,              // for the usage-display fallback (listConfigModels)
		OAuthStore:       oauthStore,               // pooled aqp/codex binding point
	}
	switch prov.Provider {
	case "codex":
		pcfg.ClientVersion = resolveCodexClientVersion(prov.ClientVersion, opts.codexCLIVersion, opts.codexCacheVersion)
	case "volcengine":
		ak, sk := cred.AccessKey, cred.SecretKey
		pcfg.FetchModelsFn = func(ctx context.Context) ([]string, error) {
			if ak == "" || sk == "" {
				return nil, errVolcengineAKSKNeeded(name)
			}
			if opts.ListArkAgentPlanModelIDs == nil {
				return nil, fmt.Errorf("volcengine signed model listing not configured for %q", name)
			}
			return opts.ListArkAgentPlanModelIDs(ctx, name, ak, sk, pcfg.ProxyURL)
		}
		pcfg.AccessKey = cred.AccessKey
		pcfg.SecretKey = cred.SecretKey
	}
	p, err := provider.New(pcfg, name)
	if err != nil {
		logx.Warnf("[proxy] failed to build provider %s: %v (using auth-only)", name, err)
		return nil
	}
	return p
}

// HealthConfigFingerprint identifies the exact provider config that frozen
// health state belongs to. Persisted cooldowns restore only on an exact match
// — health is keyed by provider NAME, so without this gate a different config
// (or a test binary sharing ~/.model-proxy/quota_state.json) would "restore"
// cooldowns onto unrelated same-named providers.
func HealthConfigFingerprint(cfg *configdomain.Config) string {
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		p := cfg.Providers[name]
		fmt.Fprintf(h, "%s|%s|%s|%s\n", name, p.Provider, p.OpenAIBaseURL, p.AnthropicBaseURL)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ProtocolConfigFingerprint identifies one provider's protocol-relevant
// config: provider_id, both base URLs, and the static headers (sent on every
// upstream request, so a header change can change protocol behavior). The
// persisted model_caps.json entry for a provider restores only on an exact
// match — an unchanged fingerprint means the cached protocol verdicts are
// reused without re-probing (no TTL).
func ProtocolConfigFingerprint(p configdomain.Provider) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s\n", p.Provider, p.OpenAIBaseURL, p.AnthropicBaseURL)
	keys := make([]string, 0, len(p.Headers))
	for k := range p.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\n", k, p.Headers[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// BuildOpts wires the production environment seams (codex version probes,
// volcengine signed model list) for BuildProviders.
func BuildOpts() BuildOptions {
	return BuildOptions{
		codexCLIVersion:          codexCLIVersion,
		codexCacheVersion:        codexCacheVersion,
		ListArkAgentPlanModelIDs: ListArkAgentPlanModelIDs,
	}
}

// errVolcengineAKSKNeeded is the login-required error for volcengine's signed
// model list: returned when a bound chat-only virtual has no AK/SK of its own
// (it must not borrow another account's), and when the legacy single-account
// store has none either (missing/incomplete).
func errVolcengineAKSKNeeded(provName string) error {
	//lint:ignore ST1005 "Agent Plan" is a product noun and the message is a CLI action hint
	return fmt.Errorf("Agent Plan model list needs AK/SK — run `model-proxy login %s`", provName)
}

// ListArkAgentPlanModelIDs calls the Volcengine signed OpenAPI ListArkAgentPlanModel
// and returns the Agent Plan's supported model IDs. ak/sk are the caller's own
// credentials (the pool virtual's bound pair); when empty, the legacy
// single-account file is read via credstore (so keychain mode is covered) and
// a missing/incomplete store yields the login-required error. proxyURL is the
// provider's own providers.<name>.proxy_url: the listing is one of its
// account-maintenance calls and travels through it, empty = the global chain.
func ListArkAgentPlanModelIDs(ctx context.Context, provName, ak, sk, proxyURL string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ak == "" || sk == "" {
		return nil, errVolcengineAKSKNeeded(provName)
	}
	req, err := provider.VolcengineSignedGet("ListArkAgentPlanModel", "2024-01-01", ak, sk, time.Now(), "")
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second, Transport: upstreamproxy.ProviderTransport(proxyURL)}).Do(req.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("ListArkAgentPlanModel: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("ListArkAgentPlanModel HTTP %d: %s", resp.StatusCode, display.Truncate(string(body), 300))
	}
	var wrap struct {
		ResponseMetadata json.RawMessage `json:"ResponseMetadata"`
		Result           struct {
			Datas []struct {
				ModelID string `json:"ModelID"`
			} `json:"Datas"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, fmt.Errorf("parse ListArkAgentPlanModel: %w", err)
	}
	ids := make([]string, 0, len(wrap.Result.Datas))
	for _, d := range wrap.Result.Datas {
		ids = append(ids, d.ModelID)
	}
	return ids, nil
}
