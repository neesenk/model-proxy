package cli

import (
	"context"
	"fmt"
	"model-proxy/internal/display"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/probe"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerbuild"
	"model-proxy/internal/routing"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// models_check.go implements the endpoint probe used by `models refresh`: after
// fetching a provider's live model list (and applying any static regex filter),
// each candidate id is probed against the provider's OWN configured bases with
// the three-protocol matrix (chat / anthropic / responses) from
// probe.ProbeModelProtocols; wirecap.ModelLegFold classifies the legs and
// owns the keep rule (shared with the daemon's models refresh): a model is
// kept when ANY leg concludes Yes, or when no PROBED leg concludes No (all
// probed legs inconclusive — a transient 429/5xx/auth sweep holds no negative
// information and must not be written back as a config deletion); otherwise
// it is dropped with a per-leg reason summary (probe.LegsSummary). The fresh matrix is
// also persisted (best-effort) to model_caps.json so the daemon's verdict-based
// routing and the PROTOCOLS display column can reuse it without re-probing.
//
// The probe shares proxy.forward's request build (probe.Do: base+path selection
// by protocol, RewriteRequest, AuthHeaders, prov.Headers, aqp's special
// headers) WITHOUT the streaming/circuit/failover/metrics machinery. This keeps
// it usable from the offline CLI refresh path (no *Proxy, no daemon) and
// per-provider accurate (codex's /responses + store:false, aqp's /v1/messages +
// ?beta=true are all applied via the same code paths the real forward uses).

// probeConcurrency bounds the number of concurrent model probes per refresh.
// Probes are real upstream calls; a small bound avoids bursting a provider.
const probeConcurrency = 5

// DropReason is one model dropped by the endpoint probe.
type DropReason struct {
	Model  string `json:"model"`
	Status int    `json:"status"`
	Reason string `json:"reason"`
}

// checkProviderModels probes each id in `ids` against the provider's endpoints
// with the 3-protocol matrix and returns the callable subset (kept, preserving
// input order) plus the dropped ones with per-leg reasons. DISABLED ids
// (`disabledIDs`) are excluded from probing — the operator's override is not
// a callability signal — and from the returned kept set (the caller appends
// them; they also never reach the returned matrix: the persist carries their
// stored verdicts over instead, so a disable/enable cycle loses nothing).
// It resolves the provider implementation via providerImplFor (so auth/rewrite/
// probe-shape are wired exactly as in the live proxy) and probes concurrently
// (bounded by probeConcurrency). A model is kept when ANY protocol leg
// classifies Yes, or when no probed leg classifies No (all probed legs
// inconclusive — transient 429/5xx/auth holds no negative information).
// `callable` carries one entry per kept model — the fold's own verdict
// (wirecap.ModelLegFold.Callable: a leg that answered Yes; for a
// decisions-protocol provider, its System One probe's Yes) — true only for
// the models the probe PROVED callable; a kept model the probe left
// inconclusive is kept with false. The refresh's new-model rule and its
// upstream ledger read the proof from here, never from the matrix: a
// decisions model has no leg there.
// `probePending` marks the kept models whose probe still awaits a transient
// re-probe (wirecap.ModelLegFold.Pending): a quota/auth-only answer is not
// pending, so a default refresh does not keep re-probing an exhausted account.
// The freshly-probed matrix is persisted (best-effort) to
// model_caps.json, replacing this provider's entry; `capsPersisted` reports
// whether the verdicts actually LANDED on disk (false when there was nothing
// to write or the write failed — the daemon must not be signalled to re-read
// the file in that case). A build failure (e.g.
// not logged in) returns an error - the caller should fall back to keeping
// all ids rather than silently dropping them (nothing is persisted in that
// case).
func CheckProviderModels(cfg *configdomain.Config, provName string, ids, disabledIDs []string) (kept []string, dropped []DropReason, protocols map[string]runtimewire.ModelProtocols, callable, probePending map[string]bool, capsPersisted bool, err error) {
	provCfg, ok := cfg.Providers[provName]
	if !ok {
		return nil, nil, nil, nil, nil, false, fmt.Errorf("unknown provider %q", provName)
	}
	impl, err := ProviderImplFor(cfg, provName)
	if err != nil {
		return nil, nil, nil, nil, nil, false, err
	}
	disabled := disabledSet(disabledIDs)
	probeIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if !disabled[id] {
			probeIDs = append(probeIDs, id)
		}
	}

	// Per-provider client: proxy_url must win over the global chain, matching
	// the daemon forward path (a global `proxy: off` must not force a
	// proxy-scoped provider's refresh probes to direct).
	// Wrap a fresh http.Client around the pooled Transport instead of mutating
	// the shared cached ProviderClient's Timeout.
	base := ProviderClient(cfg, &provCfg)
	client := &http.Client{
		Transport: base.Transport,
		Timeout:   probe.BoundModelProbeTimeout(cfg.Scheduling.Timeout()),
	}

	// Decisions-protocol providers (typesafe): the hinted protocol has no leg
	// in the chat matrix (and no chat bases to probe against) — the matrix
	// would drop every model as "not probed". Probe with the provider's own
	// ProbeRequest instead (probe.Callable mirrors forward's base selection,
	// including the decisions_base_url fallback).
	if hint := provider.ProtocolHint(provCfg.Provider, ""); hint != "" &&
		hint != "openai" && hint != "anthropic" && hint != "responses" {
		return checkDecisionsProviderModels(provName, provCfg, impl, client, probeIDs, disabledIDs)
	}

	probed := probe.ProbeModels(context.Background(), client, provCfg, impl, probeIDs, probeConcurrency)
	protocols = make(map[string]runtimewire.ModelProtocols, len(ids))
	callable = map[string]bool{}
	probePending = map[string]bool{}
	probedKept := map[string]bool{}
	for _, r := range probed {
		// One owner for the verdict fold and the keep/drop policy
		// (wirecap.ModelLegFold): the daemon's probeRefreshModels reads the
		// same one, so the two paths cannot drift apart again.
		var fold runtimewire.ModelLegFold
		for _, leg := range r.Legs {
			fold.Add(string(leg.Leg), leg.Probed, leg.Status, leg.Err, leg.Body, leg)
		}
		// Only kept models enter protocols / model_caps.json: a dropped model
		// is never written to provider.json, so persisting its verdict would
		// surface an unconfigured ghost row in /api/models that cannot be
		// edited or disabled.
		if fold.Keep() {
			probedKept[r.ID] = true
			protocols[r.ID] = fold.Matrix()
			callable[r.ID] = fold.Callable()
			if fold.Pending() {
				probePending[r.ID] = true
			}
		} else {
			dropped = append(dropped, DropReason{Model: r.ID, Status: legStatus(r.Legs), Reason: probe.LegsSummary(r.Legs)})
		}
	}
	// Input order: probed ids keep when any leg concluded Yes. Disabled ids are
	// the CALLER's to re-append (probeAndWriteModels) — keeping this function's
	// return a pure probed-outcome lets the state machine judge allProbeFailed
	// without disabled models masking a total probe outage.
	for _, id := range ids {
		if probedKept[id] {
			kept = append(kept, id)
		}
	}
	capsPersisted = persistModelCaps(provName, provCfg, protocols, disabledSet(disabledIDs))
	return kept, dropped, protocols, callable, probePending, capsPersisted, nil
}

// checkDecisionsProviderModels is CheckProviderModels for decisions-protocol
// providers (typesafe): each candidate is probed with the provider's own
// System One probe (probe.CallableWithEvidence) instead of the chat matrix.
// The keep rule is the chat matrix's (wirecap.ModelLegFold.Keep), applied to
// the single probe through the same classifier: only a DEFINITIVE negative
// (ClassifyModelStatus = No: a 404, a per-model rejection wording) drops the
// model; a transient 429/5xx/auth answer or a network error is inconclusive
// and keeps it — one upstream hiccup must not be written back as a config
// deletion. The returned protocols matrix records explicit No on every chat
// leg for every KEPT model (answered or inconclusive alike): decisions has no
// leg there, and the hint resolves the backend protocol before the matrix is
// ever consulted. That is also why the probe's Yes travels in `callable` and
// nowhere else: it is the one piece of positive evidence a decisions model
// has, and the refresh's new-model rule reads it from there. Disabled ids are
// kept without probing (same rule as the chat matrix) and their stored
// verdicts are preserved by the persist.
func checkDecisionsProviderModels(
	provName string,
	provCfg configdomain.Provider,
	impl provider.Provider,
	client *http.Client,
	ids, disabledIDs []string,
) (kept []string, dropped []DropReason, protocols map[string]runtimewire.ModelProtocols, callable, probePending map[string]bool, capsPersisted bool, err error) {
	disabled := disabledSet(disabledIDs)
	protocols = make(map[string]runtimewire.ModelProtocols, len(ids))
	callable = map[string]bool{}
	probePending = map[string]bool{}
	for _, id := range ids {
		if disabled[id] {
			continue // kept below, unprobed
		}
		res := probe.CallableWithEvidence(context.Background(), client, provCfg, impl, id)
		// Same verdict fold as the chat matrix, one leg: the classifier owns
		// which answers are definitive (wirecap.ClassifyModelStatus), so the
		// decisions path cannot drift into dropping on a transient sweep.
		var fold runtimewire.ModelLegFold
		verdict := fold.Add("decisions", true, res.Status, res.Err, res.Body)
		if verdict == runtimewire.No {
			dropped = append(dropped, DropReason{Model: id, Status: res.Status, Reason: "decisions " + res.Reason})
			continue
		}
		kept = append(kept, id)
		protocols[id] = runtimewire.ModelProtocols{
			Chat: runtimewire.No, Anthropic: runtimewire.No, Responses: runtimewire.No,
		}
		// The fold's Callable, read off the same verdict: only an answer
		// proves the model; an inconclusive probe keeps it without proving it.
		callable[id] = verdict == runtimewire.Yes
		if fold.Pending() {
			probePending[id] = true
		}
	}
	capsPersisted = persistModelCaps(provName, provCfg, protocols, disabled)
	return kept, dropped, protocols, callable, probePending, capsPersisted, nil
}

// disabledSet is the CLI-side twin of the daemon pass's set builder: one
// provider's disabled-model list → a lookup set (nil-safe).
func disabledSet(models []string) map[string]bool {
	if len(models) == 0 {
		return nil
	}
	set := make(map[string]bool, len(models))
	for _, m := range models {
		set[m] = true
	}
	return set
}

// SplitDisabledModelIDs partitions ids into (probeIDs, disabledIDs), input
// order preserved in both. The disabled set comes from the operator override
// file (disabled_models.json under the models-command home) — the same
// store the daemon seeds its Manager from, read offline so the CLI refresh
// matches the daemon pass's "disabled models are not probed" rule. A
// missing/unreadable file degrades to "none disabled" (probe everything).
func SplitDisabledModelIDs(cfg *configdomain.Config, provName string, ids []string) (probeIDs, disabledIDs []string) {
	if _, ok := cfg.Providers[provName]; !ok {
		return ids, nil
	}
	entries, err := runtimewire.LoadDisabledModelsFile(runtimewire.DisabledModelsPathForHome(HomeDir()))
	if err != nil {
		return ids, nil // unreadable → degrade to probing everything
	}
	disabled := disabledSet(entries[provName])
	if vids, pooled := PoolVirtuals(cfg, provName); pooled {
		// Same key expansion as the daemon probe pass (TargetDisabled's
		// parent→virtuals direction): a model disabled for ANY virtual account
		// is out of rotation there, so the refresh must not probe it either.
		for _, vid := range vids {
			for m := range disabledSet(entries[vid]) {
				if disabled == nil {
					disabled = map[string]bool{}
				}
				disabled[m] = true
			}
		}
	}
	if len(disabled) == 0 {
		return ids, nil
	}
	probeIDs = make([]string, 0, len(ids))
	for _, id := range ids {
		if disabled[id] {
			disabledIDs = append(disabledIDs, id)
		} else {
			probeIDs = append(probeIDs, id)
		}
	}
	return probeIDs, disabledIDs
}

// legStatus picks the most relevant HTTP status for a dropped model: the chat
// leg's when it reached HTTP, else the first probed leg's, else 0 when nothing
// reached an HTTP exchange.
func legStatus(legs []probe.LegResult) int {
	for _, leg := range legs {
		if leg.Leg == probe.LegChat && leg.Probed && leg.Status != 0 {
			return leg.Status
		}
	}
	for _, leg := range legs {
		if leg.Probed && leg.Status != 0 {
			return leg.Status
		}
	}
	return 0
}

// modelCapsFilePath is the CLI-side model_caps.json location (sibling of the
// daemon's quota_state.json under ~/.model-proxy).
func modelCapsFilePath() string {
	return runtimewire.ModelCapsPath(filepath.Join(HomeDir(), ".model-proxy", "quota_state.json"))
}

// persistConflictSeam, when non-nil (tests only), fires inside the
// read-modify-write window — right before the pre-write conflict check — so
// a regression test can land an external write at the exact race point the
// guard exists for. Nil in production.
var persistConflictSeam func(path string)

// persistModelCaps best-effort persists one provider's freshly-probed protocol
// matrix to model_caps.json, merging into the provider's existing entry when
// its fingerprint still matches (an Unknown leg — transient 429/timeout —
// retains the previously concluded verdict, mirroring
// wirecap.ModelStore.Put; a refresh burst must not regress known-good legs to
// "? unknown"). Operator-DISABLED models (`disabled`) are absent from the
// fresh matrix by design (not probed): their previously stored entries are
// carried over verbatim — not probed is not dropped — so a disable/enable
// cycle neither burns probe quota nor loses the frozen verdicts. Other
// providers' entries are preserved; a malformed existing file starts fresh.
// The whole-file read-modify-write races the daemon's async persist (two
// uncoordinated writers, pitfalls #33 — deliberately NO cross-process lock):
// the daemon can land new verdicts for OTHER providers between this read and
// this write, and the CLI's older whole-file snapshot would overwrite them.
// Guard with the file mtime (the mirror of the daemon-side baseline guard):
// on a mid-write conflict, re-load and re-merge onto the fresher base before
// writing (bounded retries; the residual stat→rename window is inherent).
// Failures are a stderr warning only - the refresh itself never fails on
// this.
func persistModelCaps(provName string, provCfg configdomain.Provider, protocols map[string]runtimewire.ModelProtocols, disabled map[string]bool) bool {
	if len(protocols) == 0 && len(disabled) == 0 {
		return false
	}
	path := modelCapsFilePath()
	fingerprint := providerbuild.ProtocolConfigFingerprint(provCfg)
	const maxAttempts = 3
	for attempt := 0; ; attempt++ {
		before := int64(-1)
		if fi, err := os.Stat(path); err == nil {
			before = fi.ModTime().UnixNano()
		}
		loaded, err := runtimewire.LoadModelCapsFile(path)
		if err != nil || loaded == nil {
			loaded = map[string]runtimewire.ProviderModelCaps{}
		}
		merged := make(map[string]runtimewire.ModelProtocols, len(protocols))
		for model, mp := range protocols {
			if prev, ok := loaded[provName].Models[model]; ok && loaded[provName].Fingerprint == fingerprint {
				mp = runtimewire.MergeOnUnknown(prev, mp)
			}
			merged[model] = mp
		}
		// Frozen disabled models keep their stored entries verbatim.
		if old, ok := loaded[provName]; ok && old.Fingerprint == fingerprint {
			for model, mp := range old.Models {
				if disabled[model] {
					if _, present := merged[model]; !present {
						merged[model] = mp
					}
				}
			}
		}
		upstream := loaded[provName].Upstream
		if loaded[provName].Fingerprint != fingerprint {
			upstream = nil
		}
		loaded[provName] = runtimewire.ProviderModelCaps{
			Fingerprint: fingerprint,
			ProbedAt:    time.Now(),
			Models:      merged,
			Upstream:    upstream,
		}
		if persistConflictSeam != nil {
			persistConflictSeam(path)
		}
		// Conflict: another writer (the daemon's async persist, a concurrent
		// CLI) changed the file between our read and now — re-merge onto its
		// fresher state instead of overwriting it. "Changed" covers both an
		// mtime bump and a file appearing where there was none.
		conflict := false
		if fi, err := os.Stat(path); err == nil {
			conflict = before < 0 || fi.ModTime().UnixNano() != before
		}
		if conflict && attempt+1 < maxAttempts {
			continue
		}
		if err := runtimewire.SaveModelCapsFile(path, loaded); err != nil {
			fmt.Fprintf(os.Stderr, "warning: persisting model capabilities to %s: %v\n", path, err)
			return false
		}
		return true
	}
}

// loadModelCapsProjection reads model_caps.json and returns the protocol
// matrices (provider -> model -> verdicts) for providers whose stored
// fingerprint matches their CURRENT config; stale entries are dropped. A
// missing or malformed file yields nil (silently - the PROTOCOLS column
// degrades to "-", the loadPersistedQuotaBaseline pattern).
func loadModelCapsProjection(cfg *configdomain.Config) map[string]map[string]runtimewire.ModelProtocols {
	loaded, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil || loaded == nil {
		return nil
	}
	out := map[string]map[string]runtimewire.ModelProtocols{}
	for name, entry := range loaded {
		provCfg, ok := cfg.Providers[name]
		if !ok || entry.Fingerprint != providerbuild.ProtocolConfigFingerprint(provCfg) {
			continue
		}
		out[name] = entry.Models
	}
	return out
}

// protocolsCell renders one model's protocol matrix for the PROTOCOLS column:
// the Yes legs joined by "/" in chat/ant/resp order; "none" when every leg is
// a concluded No; "-" when there's no entry or no leg concluded either way.
func protocolsCell(mp runtimewire.ModelProtocols, ok bool) string {
	if !ok {
		return "-"
	}
	var yes []string
	if mp.Chat == runtimewire.Yes {
		yes = append(yes, "chat")
	}
	if mp.Anthropic == runtimewire.Yes {
		yes = append(yes, "ant")
	}
	if mp.Responses == runtimewire.Yes {
		yes = append(yes, "resp")
	}
	if len(yes) > 0 {
		return strings.Join(yes, "/")
	}
	if mp.Chat == runtimewire.No && mp.Anthropic == runtimewire.No && mp.Responses == runtimewire.No {
		return "none"
	}
	return "-"
}

// providerImplFor resolves the provider implementation for `provName`, picking
// the first pooled virtual (its bound cred) when pooled - mirroring the forward
// path's binding. Shared by applyProviderModelFilter and checkProviderModels so
// the filter and probe use the SAME impl. Returns nil + error when the provider
// is unknown or not built (e.g. not logged in).
func ProviderImplFor(cfg *configdomain.Config, provName string) (provider.Provider, error) {
	if _, ok := cfg.Providers[provName]; !ok {
		return nil, fmt.Errorf("unknown provider %q", provName)
	}
	provMap := providerbuild.BuildProviders(cfg, accountStore(), providerbuild.BuildOpts()).Providers
	target := provName
	if vids, pooled := PoolVirtuals(cfg, provName); pooled {
		target = vids[0]
	}
	impl := provMap[target]
	if impl == nil {
		return nil, fmt.Errorf("provider %q not available (not logged in?)", provName)
	}
	return impl, nil
}

// applyProviderModelFilter applies provider-specific static policy filters via
// the provider implementation's FilterModelIDs (volcengine drops *-latest /
// doubao-seed-1-* / lite / mini; others pass through). This is the "policy"
// pass; the endpoint probe (checkProviderModels) is the separate "callability"
// pass. Applied to the merged config+fetched set so stale config ids are cleaned
// up too. A build failure (not logged in) returns the input unchanged.
func ApplyProviderModelFilter(cfg *configdomain.Config, provName string, ids []string) (kept, dropped []string) {
	impl, err := ProviderImplFor(cfg, provName)
	if err != nil || impl == nil {
		return ids, nil // can't build impl -> skip policy filter (probe will report)
	}
	return impl.FilterModelIDs(ids)
}

// mergeModelIDs returns existing first, then any fetched ids not already
// present (in fetch order), deduped. Used by `models refresh` to build the set
// the endpoint probe validates - so pre-existing ids get re-validated too.
func MergeModelIDs(existing []string, entries []ModelEntry) []string {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	return MergeStringIDs(existing, ids)
}

// mergeStringIDs returns a first, then any ids from b not already present (in b
// order), deduped. Shared by `models refresh` (existing config models + fetched
// ids) and the route-probe fallback (existing config models + route-target
// models) to build the candidate set the endpoint probe validates.
func MergeStringIDs(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	merged := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if !seen[s] {
			seen[s] = true
			merged = append(merged, s)
		}
	}
	for _, s := range b {
		if !seen[s] {
			seen[s] = true
			merged = append(merged, s)
		}
	}
	return merged
}

// printKeptModels prints the final (post-filter) model list to stdout as a
// table with models.dev metadata (context/output/input modalities/source) and a
// trailing PROTOCOLS column (from the probe matrix) - matching the
// `model-proxy models` display. Shown BEFORE the filter summary.
// `meta`/`sources` come from hydrateModels (keyed by provider -> model id);
// `protocols` is provider -> model -> the 3-protocol verdict matrix (nil → "-").
// `upstreamNames` (may be nil) carries live display names from the provider's
// /models (provider.ModelInfoLister): the NAME column prefers them — an
// upstream can swap the model behind a stable id (Kimi Code serves "K2.8
// Preview" as `kimi-for-coding`), and the upstream's own name is the only
// signal that surfaces the swap. Falls back to the id otherwise.
func PrintKeptModels(provName string, kept []string, meta map[string]map[string]catalog.Model, sources map[string]map[string]routing.ModelSource, protocols map[string]map[string]runtimewire.ModelProtocols, upstreamNames map[string]string) {
	if len(kept) == 0 {
		fmt.Println(display.Yellow("(no models)"))
		return
	}
	fmt.Printf("%s  %s  %s  %s  %s  %s  %s\n",
		display.Dim(display.Pad("MODEL ID", 26)), display.Dim(display.Pad("NAME", 20)),
		display.Dim(display.Pad("CTX", 10)), display.Dim(display.Pad("OUTPUT", 8)),
		display.Dim(display.Pad("INPUT MODALITIES", 18)), display.Dim(display.Pad("SRC", 10)),
		display.Dim(display.Pad("PROTOCOLS", 12)))
	for _, id := range kept {
		var m catalog.Model
		if meta != nil && meta[provName] != nil {
			m = meta[provName][id]
		}
		name := id
		if upstreamNames != nil && upstreamNames[id] != "" {
			name = upstreamNames[id]
		}
		ctx := "-"
		if m.Context > 0 {
			ctx = fmt.Sprintf("%d", m.Context)
		}
		out := "-"
		if m.Output > 0 {
			out = fmt.Sprintf("%d", m.Output)
		}
		mod := "text"
		if len(m.Modalities.Input) > 0 {
			mod = strings.Join(m.Modalities.Input, "/")
		}
		src := ""
		if sources != nil {
			switch sources[provName][id] {
			case routing.SrcModelsDev:
				src = "models.dev"
			case routing.SrcDefault:
				src = "default"
			}
		}
		mp, pok := protocols[provName][id]
		fmt.Printf("%s  %s  %s  %s  %s  %s  %s\n",
			display.Cyan(display.Pad(id, 26)), display.Green(display.Pad(name, 20)),
			display.Gray(display.Pad(ctx, 10)), display.Gray(display.Pad(out, 8)),
			display.Gray(display.Pad(mod, 18)), display.Gray(display.Pad(src, 10)),
			display.Gray(display.Pad(protocolsCell(mp, pok), 12)))
	}
	fmt.Printf("\n%s %s: %d models\n", display.Dim("provider:"), provName, len(kept))
}

// printFilterSummary prints the filter summary to stderr AFTER the final list.
// It reports two kinds of drops with a short reason each:
//   - policyDropped: ids removed by the static regex rules (e.g. "*-latest")
//   - probeDropped:  ids removed because no protocol leg classified them Yes
//     (per-leg summary: status + upstream error code/message where available)
//
// allFailed indicates every probed model failed (likely a login/network issue),
// in which case the probe drops are surfaced as a warning rather than a verdict.
func PrintFilterSummary(policyDropped []string, probeDropped []DropReason, perr error, allFailed bool) {
	if perr != nil {
		fmt.Fprintf(os.Stderr, "endpoint probe skipped (%v); list written unvalidated\n", perr)
		return
	}
	if len(policyDropped) == 0 && len(probeDropped) == 0 {
		return
	}
	fmt.Fprintln(os.Stderr) // blank line separating the list from the summary
	if allFailed {
		fmt.Fprintf(os.Stderr, "filtered out %d model(s) - probe failed for ALL (likely not logged in / network):\n", len(probeDropped))
	} else {
		fmt.Fprintf(os.Stderr, "filtered out %d model(s):\n", len(policyDropped)+len(probeDropped))
	}
	for _, id := range policyDropped {
		fmt.Fprintf(os.Stderr, "  %-30s %s\n", id, "excluded by filter rule")
	}
	for _, d := range probeDropped {
		reason := ProbeDropReason(d)
		if allFailed {
			reason = "probe failed (login/network?) - " + reason
		}
		fmt.Fprintf(os.Stderr, "  %-30s %s\n", d.Model, reason)
	}
}

// probeDropReason renders one probe drop as a short, human-readable cause: the
// per-leg protocol summary ("chat HTTP 404 / anthropic not probed (no base) /
// ...") when available, else the HTTP status, else a network/build-error label.
func ProbeDropReason(d DropReason) string {
	if d.Reason != "" {
		return "not callable on any protocol - " + d.Reason
	}
	if d.Status != 0 {
		return fmt.Sprintf("not callable on any protocol - HTTP %d", d.Status)
	}
	return "not callable on any protocol - network/build error"
}

// sameStringSet reports whether a and b contain the same set of strings
// (order-independent). Used to skip a config rewrite when refresh produces no
// net change.
func SameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]int, len(a))
	for _, s := range a {
		set[s]++
	}
	for _, s := range b {
		set[s]--
		if set[s] < 0 {
			return false
		}
	}
	return true
}

// diffStringSets returns (inAnotB, inBnotA) - added/removed relative to a -> b.
// `added` = ids now in b that weren't in a; `removed` = ids that were in a but
// not in b. Both sorted for stable display.
func DiffStringSets(a, b []string) (added, removed []string) {
	as := make(map[string]bool, len(a))
	for _, s := range a {
		as[s] = true
	}
	bs := make(map[string]bool, len(b))
	for _, s := range b {
		bs[s] = true
	}
	for s := range bs {
		if !as[s] {
			added = append(added, s)
		}
	}
	for s := range as {
		if !bs[s] {
			removed = append(removed, s)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}
