package cli

import (
	"context"
	"fmt"
	"log"
	"model-proxy/internal/display"
	"os"
	"sort"
	"strings"

	"model-proxy/internal/accounts"
	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
	"model-proxy/internal/routing"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// Model entry as returned by the gateway's /models endpoint (OpenAI-style).
// DisplayName carries the upstream's presentation name when it reports one
// (provider.ModelInfoLister — e.g. Kimi Code's "K2.8 Preview" on the stable id
// `kimi-for-coding`); empty when the upstream only lists ids.
type ModelEntry struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	OwnedBy       string `json:"owned_by"`
	ContextWindow int64  `json:"context_window"`
	DisplayName   string `json:"display_name"`
}

// cmdModels handles:
//
//	models              — list all models from all providers (config + models.dev supplement)
//	models <provider>   — list models for one provider
//	models pull         — force-refresh the models.dev catalog cache
//	models refresh <provider> — fetch live model list from a provider's server
//	models peek <provider> — read-only live /models fetch (the Web Add Provider
//	                        Fetch preview's CLI twin: nothing writes, nothing reloads)
func CmdModels(args []string, cfg *configdomain.Config, configFile string) {
	rest := NonFlagArgs(args)
	if len(rest) > 0 && rest[0] == "peek" {
		// models peek <provider> — read-only upstream /models fetch.
		if len(rest) < 2 {
			fmt.Println("usage: model-proxy models peek <provider>")
			fmt.Println("available providers:")
			for name := range cfg.Providers {
				fmt.Printf("  %s\n", name)
			}
			return
		}
		provName := rest[1]
		if _, ok := cfg.Providers[provName]; !ok {
			log.Fatalf("unknown provider %q; available: %s", provName, cfg.ProviderNames())
		}
		entries, err := FetchProviderModels(cfg, provName)
		if err != nil {
			log.Fatalf("models endpoint unavailable for %s: %v (not logged in? no /models endpoint?)", provName, err)
		}
		fmt.Printf("%d models served upstream by %s (read-only — nothing written):\n", len(entries), provName)
		for _, e := range entries {
			if e.DisplayName != "" && e.DisplayName != e.ID {
				fmt.Printf("  %-34s %s\n", e.ID, e.DisplayName)
			} else {
				fmt.Printf("  %s\n", e.ID)
			}
		}
		fmt.Println("write the callable subset with: model-proxy models refresh " + provName)
		return
	}
	if len(rest) > 0 && rest[0] == "pull" {
		// models pull — force-refresh the global models.dev catalog cache.
		cat, ferr := configdomain.LoadModelsCatalog(HomeDir(), true)
		if ferr != nil {
			log.Fatal(ferr)
		}
		fmt.Printf("models.dev catalog refreshed: %d unique models, etag %s\n", cat.Count(), cat.ETag())
		return
	}
	if len(rest) > 0 && rest[0] == "refresh" {
		// models refresh <provider>
		if len(rest) < 2 {
			fmt.Println("usage: model-proxy models refresh <provider>")
			fmt.Println("available providers:")
			for name := range cfg.Providers {
				fmt.Printf("  %s\n", name)
			}
			return
		}
		provName := rest[1]
		if _, ok := cfg.Providers[provName]; !ok {
			log.Fatalf("unknown provider %q; available: %s", provName, cfg.ProviderNames())
		}
		fmt.Fprintf(os.Stderr, "Refreshing models from %s...\n", provName)
		existing := cfg.Providers[provName].Models
		entries, err := FetchProviderModels(cfg, provName)
		var merged []string
		if err != nil {
			// FetchModels unavailable (the provider has no /models endpoint, is
			// not logged in, or the network is down). Fall back to route-based
			// probing: candidates = route models targeting this provider + the
			// existing config models. The endpoint probe then validates each
			// candidate with the 3-protocol matrix (chat/anthropic/responses),
			// and the callable subset (ANY leg Yes) is written back via the
			// same tail as the FetchModels path. Safety nets (all-probe-failed,
			// probe-infra-unavailable) keep config intact on a total outage,
			// so a down/not-logged-in provider never wipes models:.
			fmt.Fprintf(os.Stderr, "models endpoint unavailable for %s (%v); probing route-configured models instead\n", provName, err)
			merged = MergeStringIDs(existing, routing.RouteModelsForProvider(cfg, provName))
			if len(merged) == 0 {
				fmt.Fprintf(os.Stderr, "no models to probe for %s (no /models endpoint and no routes target it); add routes targeting %s first\n", provName, provName)
			}
		} else {
			// Merge the config's existing model list with the freshly-fetched ids
			// (existing first, then new ids in fetch order, deduped). The endpoint
			// probe below validates the merged set and writes only the callable
			// subset back - so refresh both adds newly-discovered models AND
			// removes ids no protocol leg classifies Yes (e.g. non-chat models
			// the upstream's /models lists but its endpoints reject).
			merged = MergeModelIDs(existing, entries)
			// Upstream display names, printed at fetch time (all paths see them;
			// the kept table's NAME column repeats them). An upstream can swap
			// the model behind a stable id — Kimi Code serves "K2.8 Preview" as
			// `kimi-for-coding` — and the id set alone would never reveal it.
			for _, e := range entries {
				if e.DisplayName != "" && e.DisplayName != e.ID {
					fmt.Fprintf(os.Stderr, "upstream model name: %s -> %s\n", e.ID, e.DisplayName)
				}
			}
		}
		// Upstream names also feed the kept table's NAME column.
		names := map[string]string{}
		for _, e := range entries {
			if e.DisplayName != "" {
				names[e.ID] = e.DisplayName
			}
		}
		fetched := make([]string, len(entries))
		for i, entry := range entries {
			fetched[i] = entry.ID
		}
		liveList := err == nil
		if liveList {
			added, delisted := runtimewire.DiffUpstreamModels(loadUpstreamForRefresh(cfg, provName), existing, fetched)
			if len(added) > 0 {
				fmt.Fprintf(os.Stderr, "upstream: added %d -> %v\n", len(added), added)
			}
			if len(delisted) > 0 {
				fmt.Fprintf(os.Stderr, "upstream: delisted %d -> %v\n", len(delisted), delisted)
			}
		}
		ProbeAndWriteModelsWithUpstream(cfg, provName, merged, existing, names, args, configFile, fetched, liveList)
		return
	}
	// models [provider] — config + models.dev supplement
	provFilter := ""
	if len(rest) > 0 {
		provFilter = rest[0]
		if _, ok := cfg.Providers[provFilter]; !ok {
			log.Fatalf("unknown provider %q; available: %s", provFilter, cfg.ProviderNames())
		}
	}
	cat, _ := configdomain.LoadModelsCatalog(HomeDir(), false)
	meta, sources := routing.HydrateModels(cfg, cat)
	PrintAllModels(cfg, provFilter, meta, sources, loadModelCapsProjection(cfg))
}

// printAllModels prints all models with their hydrated metadata plus a trailing
// PROTOCOLS column (read-only projection of model_caps.json). `meta` maps
// provider→model→metadata (nil in legacy callers → names shown without ctx/out).
// `sources` drives a SRC tag: models.dev / default. `protocols` maps
// provider→model→the 3-protocol verdict matrix (nil/stale entries → "-").
func PrintAllModels(cfg *configdomain.Config, provFilter string, meta map[string]map[string]catalog.Model, sources map[string]map[string]routing.ModelSource, protocols map[string]map[string]runtimewire.ModelProtocols) {
	names := make([]string, 0, len(cfg.Providers))
	for n := range cfg.Providers {
		if provFilter != "" && n != provFilter {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)

	fmt.Printf("%s  %s  %s  %s  %s  %s  %s  %s\n",
		display.Dim(display.Pad("PROVIDER", 12)), display.Dim(display.Pad("MODEL ID", 22)),
		display.Dim(display.Pad("NAME", 20)), display.Dim(display.Pad("CTX", 10)),
		display.Dim(display.Pad("OUTPUT", 8)), display.Dim(display.Pad("MODALITIES", 16)),
		display.Dim(display.Pad("SRC", 10)), display.Dim(display.Pad("PROTOCOLS", 12)))
	for _, pn := range names {
		// Effective model set: hydrated metadata keys ∪ the config name list
		// (config names show even when meta is nil — e.g. legacy callers).
		idSet := map[string]bool{}
		if meta != nil && meta[pn] != nil {
			for mid := range meta[pn] {
				idSet[mid] = true
			}
		}
		for _, mid := range cfg.Providers[pn].Models {
			idSet[mid] = true
		}
		modelIDs := make([]string, 0, len(idSet))
		for mid := range idSet {
			modelIDs = append(modelIDs, mid)
		}
		sort.Strings(modelIDs)
		for _, mid := range modelIDs {
			var m catalog.Model
			if meta != nil && meta[pn] != nil {
				m = meta[pn][mid]
			}
			name := mid
			ctx := "—"
			if m.Context > 0 {
				ctx = fmt.Sprintf("%d", m.Context)
			}
			out := "—"
			if m.Output > 0 {
				out = fmt.Sprintf("%d", m.Output)
			}
			mod := "text"
			if len(m.Modalities.Input) > 0 {
				mod = strings.Join(m.Modalities.Input, "/")
			}
			src := ""
			if sources != nil {
				switch sources[pn][mid] {
				case routing.SrcModelsDev:
					src = "models.dev"
				case routing.SrcDefault:
					src = "default"
				}
			}
			mp, pok := protocols[pn][mid]
			fmt.Printf("%s  %s  %s  %s  %s  %s  %s  %s\n",
				display.Blue(display.Pad(pn, 12)), display.Cyan(display.Pad(mid, 22)),
				display.Green(display.Pad(name, 20)), display.Gray(display.Pad(ctx, 10)),
				display.Gray(display.Pad(out, 8)), display.Gray(display.Pad(mod, 16)),
				display.Gray(display.Pad(src, 10)), display.Gray(display.Pad(protocolsCell(mp, pok), 12)))
		}
	}
}

// fetchProviderModels fetches the live model list from a provider. Delegates to
// the provider's FetchModels() implementation (which lives in the provider/ layer),
// upgrading to FetchModelInfos (display names) when the provider reports them.
func FetchProviderModels(cfg *configdomain.Config, provName string) ([]ModelEntry, error) {
	infos, err := RefreshProviderModelInfos(cfg, provName)
	if err != nil {
		return nil, err
	}
	entries := make([]ModelEntry, 0, len(infos))
	for _, m := range infos {
		entries = append(entries, ModelEntry{ID: m.ID, Object: "model", OwnedBy: provName, DisplayName: m.DisplayName})
	}
	return entries, nil
}

// ProbeAndWriteModelsWithUpstream runs the shared policy-filter + endpoint-probe +
// display + write-back tail used by `models refresh`. `merged` is the candidate
// id list (already deduped with the provider's existing config ids - from
// FetchModels on the normal path, or from routes on the no-/models fallback);
// `existing` is the provider's current config models (for the change-diff +
// skip-write-if-unchanged).
//
// It policy-filters the candidates, probes each with the 3-protocol matrix
// (chat/anthropic/responses, keeping a model when ANY leg classifies Yes —
// or when no PROBED leg classifies No, since an all-inconclusive sweep holds
// no negative information), prints the kept list + a drop summary, and
// overwrites `models:` with the callable subset (hot-reloading a running
// daemon) when it changed.
//
// Safety nets: if the probe infra is unavailable (perr != nil) or EVERY probe
// failed (allProbeFailed - likely not-logged-in / network), the candidate set is
// kept unvalidated rather than wiping `models:`; the latter still surfaces the
// failures as a warning via printFilterSummary.
func ProbeAndWriteModelsWithUpstream(cfg *configdomain.Config, provName string, merged, existing []string, upstreamNames map[string]string, args []string, configFile string, fetched []string, liveList bool) {
	if err := probeAndWriteModelsWithUpstream(cfg, provName, merged, existing, upstreamNames, args, configFile, fetched, liveList, productionProbeAndWriteModelsOps()); err != nil {
		log.Fatal(err)
	}
}

// probeAndWriteModelsOps is deliberately package-private: the refresh state
// machine can be tested with deterministic policy/probe/write collaborators
// without exposing mutable production hooks or reaching a real provider.
type probeAndWriteModelsOps struct {
	filter func(*configdomain.Config, string, []string) ([]string, []string)
	// disabled partitions the policy-kept ids into (probeIDs, disabledIDs):
	// operator-disabled models are not probed but always kept.
	disabled func(*configdomain.Config, string, []string) ([]string, []string)
	// cached partitions probe candidates into (toProbe, cachedIDs,
	// cachedProtocols) on a default (!force) refresh: configured models with a
	// complete, proven-callable verdict under the current fingerprint ride
	// along without re-probing. Nil is a no-op (unit-test seams).
	cached func(cfg *configdomain.Config, provName string, ids, existing, fetched []string, liveList, force bool) ([]string, []string, map[string]runtimewire.ModelProtocols)
	probe  func(*configdomain.Config, string, []string, []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, map[string]bool, bool, error)
	// upstreamNames (may be nil): live display names from the provider's
	// /models (provider.ModelInfoLister), shown in the kept table's NAME
	// column ahead of the id fallback.
	display func(*configdomain.Config, string, []string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]string, error, bool)
	write   func(string, string, []string) error
	reload  func([]string, *configdomain.Config)
}

func productionProbeAndWriteModelsOps() probeAndWriteModelsOps {
	return probeAndWriteModelsOps{
		filter:   ApplyProviderModelFilter,
		disabled: SplitDisabledModelIDs,
		cached:   splitCachedCallableIDs,
		probe:    CheckProviderModels,
		display: func(cfg *configdomain.Config, provName string, policyDropped []string, dropped []DropReason, protocols map[string]runtimewire.ModelProtocols, upstreamNames map[string]string, perr error, allProbeFailed bool) {
			cat, _ := configdomain.LoadModelsCatalog(HomeDir(), false)
			meta, sources := routing.HydrateModels(cfg, cat)
			// Refresh just computed the matrix — pass it directly (no file
			// round-trip; the PROTOCOLS column shows the fresh verdicts).
			byProvider := map[string]map[string]runtimewire.ModelProtocols{provName: protocols}
			PrintKeptModels(provName, cfg.Providers[provName].Models, meta, sources, byProvider, upstreamNames)
			PrintFilterSummary(policyDropped, dropped, perr, allProbeFailed)
		},
		write:  WriteProviderModels,
		reload: MaybeReloadDaemon,
	}
}

func probeAndWriteModels(cfg *configdomain.Config, provName string, merged, existing []string, upstreamNames map[string]string, args []string, configFile string, ops probeAndWriteModelsOps) error {
	return probeAndWriteModelsWithUpstream(cfg, provName, merged, existing, upstreamNames, args, configFile, nil, false, ops)
}

func probeAndWriteModelsWithUpstream(cfg *configdomain.Config, provName string, merged, existing []string, upstreamNames map[string]string, args []string, configFile string, fetched []string, liveList bool, ops probeAndWriteModelsOps) error {
	// Policy filter (provider-specific static rules via the provider impl's
	// FilterModelIDs, applied to BOTH pre-existing config ids and freshly-fetched
	// ones so a stale config is cleaned up too). Currently volcengine drops
	// *-latest / doubao-seed-1-* / lite / mini by policy regardless of
	// callability. The endpoint probe below is the second, general pass
	// (callable on ANY of the provider's protocol legs?).
	policyKept, policyDropped := ops.filter(cfg, provName, merged)
	// Operator-disabled models are excluded from probing but always kept —
	// the disable override is a rotation choice, not a callability verdict,
	// and refresh must not fight it (or burn probe quota on models that are
	// out of rotation).
	probeIDs, disabledIDs := ops.disabled(cfg, provName, policyKept)
	force := HasFlagValue(args, "--force")
	if liveList {
		probeIDs = filterKnownDroppedProbeIDs(probeIDs, existing, loadUpstreamForRefresh(cfg, provName), force)
	}
	var cachedIDs []string
	var cachedProtocols map[string]runtimewire.ModelProtocols
	if ops.cached != nil {
		probeIDs, cachedIDs, cachedProtocols = ops.cached(cfg, provName, probeIDs, existing, fetched, liveList, force)
	}
	carryIDs := disabledIDs
	if len(cachedIDs) > 0 {
		carryIDs = make([]string, 0, len(disabledIDs)+len(cachedIDs))
		carryIDs = append(carryIDs, disabledIDs...)
		carryIDs = append(carryIDs, cachedIDs...)
	}
	kept, dropped, protocols, callable, probePending, capsPersisted, perr := ops.probe(cfg, provName, probeIDs, carryIDs)
	// allProbeFailed is judged on the PROBED + CACHED outcome (ops.probe
	// returns kept WITHOUT disabled or cached ids): disabled ids ride along
	// unconditionally and must not mask a total outage, whereas cached models
	// already carry proven-callable verdicts for this fingerprint so dropping a
	// newly-listed uncallable model is not a provider outage.
	allProbeFailed := perr == nil && len(probeIDs) > 0 && len(kept) == 0 && len(cachedIDs) == 0
	if perr != nil {
		// Probe infra unavailable (e.g. provider not logged in). Fall back to
		// the policy-filtered set unvalidated rather than silently dropping
		// everything.
		kept = policyKept
		dropped = nil
	} else {
		if allProbeFailed {
			// Every probed model failed the probe. Protect only the models
			// already in config; a new id with no positive evidence must not
			// enter through the outage safety net.
			for _, id := range probeIDs {
				if containsString(existing, id) {
					kept = append(kept, id)
				}
			}
		}
		if len(cachedIDs) > 0 {
			if protocols == nil {
				protocols = map[string]runtimewire.ModelProtocols{}
			}
			if callable == nil {
				callable = map[string]bool{}
			}
			// A reused verdict is complete by construction — it has no
			// probePending entry, so the upstream ledger records the model
			// callable and settled.
			for _, id := range cachedIDs {
				if mp, ok := cachedProtocols[id]; ok {
					protocols[id] = mp
				}
				callable[id] = true
			}
			kept = append(kept, cachedIDs...)
		}
		// Disabled ids ride along unvalidated in every non-error outcome.
		kept = append(kept, disabledIDs...)
	}
	pending := []string{}
	if perr == nil {
		kept, pending = partitionNewUncalledModels(kept, callable, existing)
	}
	sort.Strings(kept)

	// Hydrate metadata (context/output/modalities) from models.dev for the
	// kept list, so the refresh table matches `model-proxy models`. Update
	// the in-memory cfg's model list first - hydrateModels keys off it.
	provCfg := cfg.Providers[provName]
	provCfg.Models = kept
	cfg.Providers[provName] = provCfg

	// Output order: final list FIRST, then the filter summary with reasons.
	ops.display(cfg, provName, policyDropped, dropped, protocols, upstreamNames, perr, allProbeFailed)
	if len(pending) > 0 {
		fmt.Fprintf(os.Stderr, "config: pending %d (no callable protocol yet) -> %v\n", len(pending), pending)
	}
	ledgerPersisted := false
	if liveList {
		ledgerPersisted = persistUpstreamLedger(provName, provCfg, existing, fetched, protocols, callable, probePending, dropped, pending, policyDropped)
	}

	// Write the validated list (overwrite, not append-only). writeProviderModels
	// re-encodes the whole models: sequence, so ids absent from `kept` (both
	// pre-existing uncallable ones and freshly-fetched failures) are removed.
	configChanged := false
	if !SameStringSet(kept, existing) {
		if err := ops.write(configFile, provName, kept); err != nil {
			return fmt.Errorf("writing models to config: %w", err)
		}
		configChanged = true
		added, removed := DiffStringSets(existing, kept)
		if len(added) > 0 {
			fmt.Fprintf(os.Stderr, "config: added %d -> %v\n", len(added), added)
		}
		if len(removed) > 0 {
			fmt.Fprintf(os.Stderr, "config: removed %d -> %v\n", len(removed), removed)
		}
	}
	// Hot-reload a running daemon when EITHER the config models changed OR the
	// refresh persisted fresh verdicts (capsPersisted — any successful probe
	// pass whose verdicts LANDED in model_caps.json; a failed persist already
	// printed a stderr warning and must not signal: the daemon's reload would
	// re-read the OLD file). The daemon's reload re-reads that file into its
	// in-memory store — without the signal, a running daemon never sees the
	// CLI's verdicts until restart, and its next async persist clobbers the
	// file with the stale copy (the "? unknown" split-brain). No-op when no
	// daemon runs. Mirrors login/logout.
	if configChanged || (perr == nil && (capsPersisted || ledgerPersisted)) {
		ops.reload(args, cfg)
	}
	return nil
}

// WriteProviderModels rewrites the provider's models list in the provider.json
// store (the single provider authority — configdomain.MutateProviders runs the locked
// RMW with whole-effective-config validation fail-closed). The caller
// (cmdModels refresh) hot-reloads a running daemon via maybeReloadDaemon so
// the new names take effect for implicit routing without a manual
// `serve reload`.
func WriteProviderModels(configFile, provName string, names []string) error {
	return configdomain.MutateProviders(configFile, configdomain.ProviderStorePath(), func(providers map[string]configdomain.Provider) error {
		p, ok := providers[provName]
		if !ok {
			return fmt.Errorf("provider %q not found", provName)
		}
		p.Models = names
		providers[provName] = p
		return nil
	})
}

// refreshProviderModels fetches the live model list for a provider exactly once,
// with presentation names when the upstream reports them. If `provName` is a
// pooled parent (a plural credential pool) it uses the pool's first virtual by
// account-id order; a legacy singular / not-logged-in provider uses the plain
// provider name. The model list is per-upstream, not per-account, so one fetch
// is correct and sufficient — fanning out across the pool would multiply
// upstream calls without changing the result.
//
// Providers implementing provider.ModelInfoLister return display names
// (Kimi Code: "K2.8 Preview"); the rest degrade to plain ids with empty names.
func RefreshProviderModelInfos(cfg *configdomain.Config, provName string) ([]provider.ModelInfo, error) {
	if _, ok := cfg.Providers[provName]; !ok {
		return nil, fmt.Errorf("unknown provider %q", provName)
	}
	vids, pooled := PoolVirtuals(cfg, provName)
	if !pooled {
		return nil, fmt.Errorf("provider %q not available (not logged in?)", provName)
	}
	provMap := providerbuild.BuildProviders(cfg, accountStore(), providerbuild.BuildOpts()).Providers
	impl, ok := provMap[vids[0]]
	if !ok || impl == nil {
		return nil, fmt.Errorf("provider %q not available (not logged in?)", provName)
	}
	if lister, ok := impl.(provider.ModelInfoLister); ok {
		return lister.FetchModelInfos()
	}
	ids, err := impl.FetchModels(context.Background())
	if err != nil {
		return nil, err
	}
	infos := make([]provider.ModelInfo, 0, len(ids))
	for _, id := range ids {
		infos = append(infos, provider.ModelInfo{ID: id})
	}
	return infos, nil
}

// poolVirtuals returns the sorted virtual ids ("name#<accountID>") for a pooled
// parent and true when the provider has a PLURAL credential pool with at least
// one account (pools key by virtual id regardless of size); or (nil, false) for
// a legacy singular / not-logged-in / unknown provider (those keep the plain
// name). It reads the pool file directly via LoadSnapshot (no Proxy required)
// so `models refresh` and `doctor` can resolve the pool without a running
// daemon. The returned ids are sorted so callers can deterministically pick
// the "first" virtual.
func PoolVirtuals(cfg *configdomain.Config, name string) ([]string, bool) {
	prov, ok := cfg.Providers[name]
	if !ok {
		return nil, false
	}
	snapshot, _ := accountStore().LoadSnapshot(name, prov.Provider)
	if snapshot.Source != accounts.SourcePlural || len(snapshot.Pool.Accounts) == 0 {
		return nil, false
	}
	vids := make([]string, 0, len(snapshot.Pool.Accounts))
	for _, a := range snapshot.Pool.Accounts {
		vids = append(vids, name+"#"+a.ID)
	}
	sort.Strings(vids)
	return vids, true
}

// volcengineModelFilterRegexps and isVolcengineModelFiltered moved to
// provider/volcengine.go (FilterModelIDs override) - provider-specific policy
// rules live with the provider implementation, not in the main package.

// nonFlagArgs returns positional args (skipping --config and its value).
func NonFlagArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--config" || a == "-config" {
			i++
			continue
		}
		if strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "-config=") {
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		out = append(out, a)
	}
	return out
}
