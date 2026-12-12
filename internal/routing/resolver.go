package routing

import (
	configdomain "model-proxy/internal/config"
)

// Resolver is the single front door for provider IDENTITY: it turns a config
// RouteTarget's provider (possibly a pooled PARENT name like "zhipu") into one
// or more runnable VIRTUAL provider ids ("zhipu#<account>").
type Resolver struct {
	poolIndex map[string][]string // parent name → sorted virtual ids (only multi-account parents)
}

// NewResolver builds a Resolver over one pool index snapshot.
func NewResolver(poolIndex map[string][]string) *Resolver {
	return &Resolver{poolIndex: poolIndex}
}

// virtualsOf returns the runnable virtual ids for a config provider name: the
// parent's sorted pool if it is a multi-account parent, else the name itself
// (non-pooled / single-account providers are their own runnable id).
func (r *Resolver) virtualsOf(provider string) []string {
	if ids, pooled := r.poolIndex[provider]; pooled {
		return ids
	}
	return []string{provider}
}

// Expand returns every runnable virtual for a config target as RouteTargets —
// one if the provider is not pooled, one per account if it is a pooled parent —
// preserving Model/Priority/Protocol. This is the expandTarget semantics,
// centralized; routing (buildExpandedRoutes) uses it to rank by tier/surplus and
// fail over across a parent's accounts. No health filter: routing gates live in
// the forward loop, and expandedRoutes is rebuilt on reload (a baked-in hint
// would be stale).
func (r *Resolver) Expand(t configdomain.RouteTarget) []configdomain.RouteTarget {
	vids := r.virtualsOf(t.Provider)
	out := make([]configdomain.RouteTarget, 0, len(vids))
	for _, vid := range vids {
		rt := t
		rt.Provider = vid
		out = append(out, rt)
	}
	return out
}
