package takeover

import (
	"fmt"
	"sort"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/providerbuild"
	"model-proxy/internal/routing"
	"model-proxy/internal/runtime/wirecap"
)

// DisabledModelsForHome loads the operator disabled-model override persisted
// under <home>/.model-proxy/disabled_models.json.
func DisabledModelsForHome(homeDir string) map[string][]string {
	entries, err := wirecap.LoadDisabledModelsFile(wirecap.DisabledModelsPathForHome(homeDir))
	if err != nil {
		return nil
	}
	return entries
}

// PruneDisabledRoutes drops routes whose every target is operator-disabled.
func PruneDisabledRoutes(routes map[string][]configdomain.RouteTarget, disabled map[string][]string) (map[string][]configdomain.RouteTarget, []string) {
	if len(disabled) == 0 {
		return routes, nil
	}
	set := make(map[string]map[string]bool, len(disabled))
	for provider, models := range disabled {
		m := make(map[string]bool, len(models))
		for _, model := range models {
			m[model] = true
		}
		set[provider] = m
	}
	kept := make(map[string][]configdomain.RouteTarget, len(routes))
	var dropped []string
	for exposed, targets := range routes {
		live := false
		for _, t := range targets {
			if !set[t.Provider][t.Model] {
				live = true
				break
			}
		}
		if live || len(targets) == 0 {
			kept[exposed] = targets
		} else {
			dropped = append(dropped, exposed)
		}
	}
	sort.Strings(dropped)
	return kept, dropped
}

// AuthenticatedProviders projects which config-level providers can authenticate
// right now.
func AuthenticatedProviders(cfg *configdomain.Config, homeDir string) map[string]bool {
	return providerbuild.AuthenticatedProvidersForHome(cfg, homeDir)
}

// PruneUnauthenticatedRoutes drops routes whose every target sits on a
// provider that cannot authenticate. Abstains when authed is empty.
func PruneUnauthenticatedRoutes(routes map[string][]configdomain.RouteTarget, authed map[string]bool) (map[string][]configdomain.RouteTarget, []string) {
	if len(authed) == 0 {
		return routes, nil
	}
	kept := make(map[string][]configdomain.RouteTarget, len(routes))
	var dropped []string
	for exposed, targets := range routes {
		live := false
		for _, t := range targets {
			if authed[t.Provider] {
				live = true
				break
			}
		}
		if live || len(targets) == 0 {
			kept[exposed] = targets
		} else {
			dropped = append(dropped, exposed)
		}
	}
	sort.Strings(dropped)
	return kept, dropped
}

// ModelFactsFor computes the chat-reachable, pruned route table and hydrated
// models.dev metadata for RunTakeover.
func ModelFactsFor(cfg *configdomain.Config, homeDir string, disabled map[string][]string) ModelFacts {
	return ModelFactsForAuthed(cfg, homeDir, disabled, AuthenticatedProviders(cfg, homeDir))
}

// ModelFactsForAuthed is ModelFactsFor with a precomputed authenticated
// provider set (used by the Web admin generation cache).
func ModelFactsForAuthed(cfg *configdomain.Config, homeDir string, disabled map[string][]string, authed map[string]bool) ModelFacts {
	routes, unreachable := routing.ChatReachableRoutes(cfg, routing.RouteTable(cfg))
	routes, disabledDropped := PruneDisabledRoutes(routes, disabled)
	routes, loggedOut := PruneUnauthenticatedRoutes(routes, authed)
	facts := ModelFacts{
		Routes:        routes,
		Unreachable:   unreachable,
		Disabled:      disabledDropped,
		NotLoggedIn:   loggedOut,
		SourceDefault: -1,
	}
	if len(disabled) == 0 {
		if _, err := wirecap.LoadDisabledModelsFile(wirecap.DisabledModelsPathForHome(homeDir)); err != nil {
			facts.DisabledStoreWarning = fmt.Sprintf("disabled models store unreadable: %v; continuing unfiltered (operator-disabled models may be written to client configs)", err)
		}
	}
	cat, _ := configdomain.LoadModelsCatalog(homeDir, false)
	meta, sources := routing.HydrateModels(cfg, cat)
	facts.Meta = meta
	facts.Sources = make(map[string]map[string]int, len(sources))
	for provider, models := range sources {
		facts.Sources[provider] = make(map[string]int, len(models))
		for model, source := range models {
			facts.Sources[provider][model] = int(source)
		}
	}
	facts.SourceDefault = int(routing.SrcDefault)
	facts.DefaultContext = routing.DefaultModelMetadata.Context
	facts.DefaultOutput = routing.DefaultModelMetadata.Output
	return facts
}
