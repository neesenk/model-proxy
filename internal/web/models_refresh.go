package web

// models_refresh.go holds shared helpers for asynchronous model refresh
// (models_refresh_async.go): probe verdict folding, provider.json persistence,
// and set/diff utilities.

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sort"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/probe"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// refreshProbeConcurrency bounds concurrent model probes per refresh. Probes
// are real upstream calls; a small bound avoids bursting a provider (same
// value as the CLI's probeConcurrency).
const refreshProbeConcurrency = 5

// foldRefreshModel classifies one model's raw probe legs through the shared
// keep/verdict owner.
func foldRefreshModel(outcome probe.ModelLegs) runtimewire.ModelLegFold {
	var fold runtimewire.ModelLegFold
	for _, leg := range outcome.Legs {
		fold.Add(string(leg.Leg), leg.Probed, leg.Status, leg.Err, leg.Body, leg)
	}
	return fold
}

// writeProviderModelsAndReload rewrites the provider's models list in the
// provider.json store (the single provider authority) under the shared config
// lock, then hot-reloads. A reload that failed to apply restores the previous
// store; an applied-with-warning reload keeps the new store and reports the
// warning — the saveAndReloadUnderLock contract. The config file path is the
// mutation's own to resolve (mutateProvidersAndReload fails closed without
// one); nothing here reads it since the models moved out of config.yaml.
func (s *AdminService) writeProviderModelsAndReload(ctx context.Context, name string, expected configdomain.Provider, models []string) (reloadWarning string, err error) {
	err = s.mutateProvidersAndReload(ctx, func(providers map[string]configdomain.Provider) error {
		actual, ok := providers[name]
		if !ok || !reflect.DeepEqual(actual, expected) {
			return NewHTTPError(http.StatusConflict, "provider changed during model refresh; retry")
		}
		actual.Models = models
		providers[name] = actual
		return nil
	})
	if err != nil {
		var applied *ReloadAppliedWarning
		if errors.As(err, &applied) {
			return applied.Err.Error(), nil
		}
		return "", err
	}
	return "", nil
}

// mergeIDs returns existing first, then any fetched ids not already present
// (in fetch order), deduped — the candidate set the refresh validates, so
// pre-existing ids get re-validated too.
func mergeIDs(existing, fetched []string) []string {
	seen := make(map[string]bool, len(existing)+len(fetched))
	merged := make([]string, 0, len(existing)+len(fetched))
	for _, s := range existing {
		if !seen[s] {
			seen[s] = true
			merged = append(merged, s)
		}
	}
	for _, s := range fetched {
		if !seen[s] {
			seen[s] = true
			merged = append(merged, s)
		}
	}
	return merged
}

// sameIDs reports whether a and b hold the same set of strings
// (order-independent), so a no-change refresh skips the config rewrite.
func sameIDs(a, b []string) bool {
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

// diffIDs returns (inBnotA, inAnotB) — added/removed relative to a -> b, both
// sorted for stable output.
func diffIDs(a, b []string) (added, removed []string) {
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

func joinWarning(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
