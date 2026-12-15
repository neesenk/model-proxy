package cli

import (
	"context"
	"fmt"
	"model-proxy/internal/display"
	"net/http"
	"os"
	"slices"
	"sort"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/probe"
	"model-proxy/internal/routing"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// CmdTest implements `model-proxy test <model>`: probe each route target once.
// A target the operator disabled is out of rotation and is never probed: it
// prints a skip line and the exit code follows the targets that were probed.
func CmdTest(args []string) {
	cfg := LoadCmdConfig(args)
	model := Positional(args)
	if model == "" {
		fmt.Fprintf(os.Stderr, "%s usage: model-proxy test <model> [--config PATH]\n", display.Red("✗"))
		os.Exit(1)
	}
	targets := testTargetsFor(cfg, model)
	if len(targets) == 0 {
		fmt.Fprintf(os.Stderr, "%s no route for model %q; available routes: %s\n", display.Red("✗"), model, cfg.RouteNames())
		os.Exit(1)
	}
	disabled := operatorDisabledOverrides()
	anyOK, probed := false, 0
	for _, t := range targets {
		if routeTargetOperatorDisabled(disabled, t) {
			fmt.Printf("%s %s → %s (%s) — operator disabled, skipped\n", display.Dim("–"), model, t.Provider, t.Model)
			continue
		}
		probed++
		ok, status, reason, latency := probeRouteTarget(cfg, t)
		lat := latency.Round(time.Millisecond)
		if ok {
			anyOK = true
			fmt.Printf("%s %s → %s (%s) — HTTP %d (%s)\n", display.Green("✓"), model, t.Provider, t.Model, status, lat)
			continue
		}
		// status 0 = build/auth/network error (no upstream answer) — print the
		// reason without a bogus "HTTP 0".
		if status != 0 {
			fmt.Printf("%s %s → %s (%s) — HTTP %d: %s (%s)\n", display.Red("✗"), model, t.Provider, t.Model, status, display.Truncate(reason, 120), lat)
		} else {
			fmt.Printf("%s %s → %s (%s) — %s (%s)\n", display.Red("✗"), model, t.Provider, t.Model, display.Truncate(reason, 120), lat)
		}
	}
	if probed == 0 {
		fmt.Fprintf(os.Stderr, "%s every target of %q is operator-disabled — nothing to test\n", display.Red("✗"), model)
		os.Exit(1)
	}
	if !anyOK {
		os.Exit(1)
	}
}

// operatorDisabledOverrides is the offline view of the operator override for
// `test <model>`: disabled_models.json under the command home — the store the
// daemon seeds its Manager from and `models refresh` reads
// (SplitDisabledModelIDs). An unreadable file degrades to "none disabled".
func operatorDisabledOverrides() map[string][]string {
	entries, err := runtimewire.LoadDisabledModelsFile(runtimewire.DisabledModelsPathForHome(HomeDir()))
	if err != nil {
		return nil
	}
	return entries
}

// routeTargetOperatorDisabled mirrors scheduling's TargetDisabled on the
// detached override: the target's model is listed under the target's own
// provider key or — for a pool virtual key ("name#id") — under the parent's
// config-level key.
func routeTargetOperatorDisabled(entries map[string][]string, t configdomain.RouteTarget) bool {
	if slices.Contains(entries[t.Provider], t.Model) {
		return true
	}
	parent := poolParent(t.Provider)
	return parent != t.Provider && slices.Contains(entries[parent], t.Model)
}

// testTargetsFor resolves the probe target list for an exposed model from the
// complete route table (derived routes aggregated from provider model lists,
// explicit routes overriding), sorted by priority asc (lower = tried first).
// Nil when no route covers the model.
func testTargetsFor(cfg *configdomain.Config, model string) []configdomain.RouteTarget {
	targets, ok := routing.RouteTable(cfg)[model]
	if !ok {
		return nil
	}
	out := append([]configdomain.RouteTarget(nil), targets...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority < out[j].Priority })
	return out
}

// probeRouteTarget probes one route target once and reports
// (ok, httpStatus, reason, latency). The implementation comes from
// providerImplFor — the first pooled virtual for a pooled provider, mirroring
// the forward path's credential binding.
func probeRouteTarget(cfg *configdomain.Config, t configdomain.RouteTarget) (ok bool, status int, reason string, latency time.Duration) {
	provCfg, ok := cfg.Providers[t.Provider]
	if !ok {
		return false, 0, "provider not in config", 0
	}
	impl, err := ProviderImplFor(cfg, t.Provider)
	if err != nil {
		return false, 0, err.Error(), 0
	}
	// Per-provider client: proxy_url must win over the global chain (codex via
	// mihomo under a global `proxy: off`), mirroring the daemon forward path.
	// Wrap a fresh http.Client around the pooled Transport instead of mutating
	// the shared cached ProviderClient's Timeout.
	base := ProviderClient(cfg, &provCfg)
	client := &http.Client{
		Transport: base.Transport,
		Timeout:   cfg.Scheduling.Timeout(),
	}
	r := probe.Exchange(context.Background(), client, provCfg, impl, t.Model)
	return r.OK, r.Status, r.Reason, r.Latency
}
