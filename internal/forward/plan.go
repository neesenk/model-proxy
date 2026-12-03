// plan.go — request-to-target planning: per-target plan construction, the
// targetexec executor assembly, and the request-routing planner projection.
package forward

import (
	"fmt"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/protocol"
	"model-proxy/internal/provider"
	"model-proxy/internal/routing"
	"model-proxy/internal/runtime/wirecap"
	"model-proxy/internal/targetexec"
)

// PlanInput is the input to one target plan: the frozen runtime snapshot, the
// route target, and the client protocol/path the request arrived with.
type PlanInput struct {
	Runtime     Snapshot
	Target      RouteTarget
	ClientProto string
	ClientPath  string
}

// PlanTarget resolves snapshot-owned provider, protocol, endpoint-capability,
// and runtime implementation facts, then freezes them in targetexec.Plan.
func PlanTarget(input PlanInput) (targetexec.Plan, error) {
	providerCfg, ok := configdomain.ProviderConfig(input.Runtime.Cfg, input.Runtime.ParentOf, input.Target.Provider)
	if !ok {
		return targetexec.Plan{}, fmt.Errorf("unknown provider %q", input.Target.Provider)
	}
	backendProtoName, viaResponsesVerdict := input.backendProtocol(providerCfg)
	clientProto := protocol.Protocol(input.ClientProto)
	backendProto := protocol.Protocol(backendProtoName)
	imageOK := routing.ImageOKForTarget(
		input.Runtime.Cfg,
		input.Runtime.ParentOf,
		input.Runtime.Catalog,
		input.Target,
	)
	return targetexec.NewPlan(targetexec.PlanInput{
		Target:              input.Target,
		ProviderConfig:      providerCfg,
		Provider:            input.Runtime.Providers[input.Target.Provider],
		ClientProtocol:      clientProto,
		BackendProtocol:     backendProto,
		ViaResponsesVerdict: viaResponsesVerdict,
		ClientPath:          input.ClientPath,
		ImageOK:             imageOK,
		// One collector per target attempt: the attempt's conversion
		// diagnostics ride the plan into the request log; strict refuses
		// lossy conversions for this target when configured.
		Diag:        protocol.NewDiagnostics(),
		StrictLossy: input.Runtime.Cfg.Conversion.StrictLossyValue(),
	}), nil
}

func (input PlanInput) backendProtocol(cfg Provider) (string, bool) {
	target := input.Target
	if target.Protocol != "" {
		return target.Protocol, false
	}
	if hint := provider.ProtocolHint(cfg.Provider, target.Model); hint != "" {
		return hint, false
	}
	parent := target.Provider
	if name, ok := input.Runtime.ParentOf[parent]; ok {
		parent = name
	}
	modelCaps, hasModel := input.Runtime.ModelCaps.Get(parent, target.Model)
	caps, hasProvider := input.Runtime.WireCaps.Get(parent)
	return wirecap.ResolveModel(input.ClientProto, cfg.AnthropicBaseURL != "", modelCaps, target.Model != "" && hasModel, caps, hasProvider)
}

// targetExecutor binds protocol feedback, transport and effects to the same request.
func (p pipeline) targetExecutor(runtime targetexec.Runtime, snap Snapshot, provider string) targetexec.Executor {
	executor := targetexec.Executor{
		Client: p.clientFor(snap.Cfg, snap.ParentOf, provider),
		State: targetexec.GateState{
			Gate:       p.svc.NewHealthGate(snap),
			Runtime:    runtime,
			Scheduling: runtime.Scheduling,
		},
		Effects: p.svc.NewEffects(runtime.Generation),
	}
	// A nil store must stay a nil interface: assigning a nil
	// *ResponsesStateStore to the interface field would make the executor's
	// `Responses != nil` guards true with nothing behind them.
	if p.svc.ResponsesState != nil {
		executor.Responses = p.svc.ResponsesState
	}
	return executor
}

// requestRoutingScheduler is the stateful scheduling port used by the
// stateless request-routing planner. Every field belongs to the runtime
// generation captured once at the start of the request; a reload cannot mix
// new config or pool identity into an in-flight cross-route decision.
type requestRoutingScheduler struct {
	pipe       pipeline
	config     *Config
	parentOf   map[string]string
	routeKeys  map[string]bool
	generation uint64
	stickyOff  bool
}

func (scheduler requestRoutingScheduler) Schedule(
	routeName, sessionKey string,
	targets []RouteTarget,
) []RouteTarget {
	// The third return (the binding written) is consumed by the port wrapper
	// pipeline.recordingSchedule installs, not here: this adapter stays a
	// generation-frozen snapshot projection.
	ordered, _, _ := scheduler.pipe.schedule(
		scheduler.config,
		scheduler.parentOf,
		routeName,
		sessionKey,
		scheduler.stickyOff,
		targets,
		scheduler.routeKeys,
		scheduler.generation,
	)
	return ordered
}

// requestRoutingPlanner projects one immutable runtime snapshot into the pure
// policy package and binds only the narrow scheduler port that may mutate
// sticky/round-robin state. stickyOff is the request's x-mp-sticky: off
// override — it applies to cross-route reroutes of the same request too.
func requestRoutingPlanner(
	p pipeline,
	runtime Snapshot,
	routeKeys map[string]bool,
	stickyOff bool,
) routing.Planner {
	return routing.NewPlanner(routing.PlannerInput{
		Config:         runtime.Cfg,
		ParentOf:       runtime.ParentOf,
		Catalog:        runtime.Catalog,
		ExpandedRoutes: runtime.ExpandedRoutes,
		Scheduler: requestRoutingScheduler{
			pipe:       p,
			config:     runtime.Cfg,
			parentOf:   runtime.ParentOf,
			routeKeys:  routeKeys,
			generation: runtime.Generation,
			stickyOff:  stickyOff,
		},
	})
}
