// plan.go — request-to-target planning, immutable wire plan, executor assembly,
// and the request-routing planner projection.
package forward

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/protocol"
	"model-proxy/internal/provider"
	"model-proxy/internal/routing"
	"model-proxy/internal/runtime/wirecap"
)

// PlanInput contains the already-resolved target facts needed to prepare a
// request for one upstream.
type PlanInput struct {
	Target              configdomain.RouteTarget
	ProviderConfig      configdomain.Provider
	Provider            provider.Provider
	ClientProtocol      protocol.Protocol
	BackendProtocol     protocol.Protocol
	ViaResponsesVerdict bool
	ClientPath          string
	ImageOK             bool
	Diag                *protocol.Diagnostics
	StrictLossy         bool
}

// Plan is an immutable wire plan for one resolved target.
type Plan struct {
	target              configdomain.RouteTarget
	provider            provider.Provider
	providerID          string
	configuredHeaders   map[string]string
	targetModel         string
	clientProtocol      protocol.Protocol
	backendProtocol     protocol.Protocol
	viaResponsesVerdict bool
	baseURL             string
	upstreamPath        string
	imageOK             bool
	// diag collects the request conversion's structured diagnostics; strict
	// refuses lossy conversions (typed error → the forward path skips this
	// target, capability-scanner semantics). Both come from application
	// config via PlanInput.
	diag        *protocol.Diagnostics
	strictLossy bool
}

// NewPlan derives the upstream endpoint and retains the facts needed for
// request/response conversion.
func NewPlan(input PlanInput) Plan {
	baseURL := input.ProviderConfig.OpenAIBaseURL
	switch {
	case input.BackendProtocol == protocol.Anthropic && input.ProviderConfig.AnthropicBaseURL != "":
		baseURL = input.ProviderConfig.AnthropicBaseURL
	case input.BackendProtocol == protocol.Decisions && input.ProviderConfig.DecisionsBaseURL != "":
		baseURL = input.ProviderConfig.DecisionsBaseURL
	}
	upstreamPath := input.ClientPath
	if protocol.NeedsConversion(input.ClientProtocol, input.BackendProtocol) {
		upstreamPath = protocol.BackendPath(input.BackendProtocol)
	}
	// Decisions requests arrive at /v1/decisions and always target upstream
	// /systemone even on same-protocol passthrough (the proxy owns the /v1
	// external path).
	if input.BackendProtocol == protocol.Decisions {
		upstreamPath = protocol.BackendPath(input.BackendProtocol)
	}
	headers := make(map[string]string, len(input.ProviderConfig.Headers))
	for key, value := range input.ProviderConfig.Headers {
		headers[key] = value
	}
	return Plan{
		target:              input.Target,
		provider:            input.Provider,
		providerID:          input.ProviderConfig.Provider,
		configuredHeaders:   headers,
		targetModel:         input.Target.Model,
		clientProtocol:      input.ClientProtocol,
		backendProtocol:     input.BackendProtocol,
		viaResponsesVerdict: input.ViaResponsesVerdict,
		baseURL:             baseURL,
		upstreamPath:        upstreamPath,
		imageOK:             input.ImageOK,
		diag:                input.Diag,
		strictLossy:         input.StrictLossy,
	}
}

func (plan Plan) Target() configdomain.RouteTarget { return plan.target }
func (plan Plan) ProviderID() string               { return plan.providerID }

// ConversionDiag exposes the plan's diagnostics collector (nil when the
// application did not enable diagnostic collection).
func (plan Plan) ConversionDiag() *protocol.Diagnostics { return plan.diag }
func (plan Plan) Provider() provider.Provider           { return plan.provider }
func (plan Plan) BaseURL() string                       { return plan.baseURL }
func (plan Plan) UpstreamPath() string                  { return plan.upstreamPath }
func (plan Plan) ClientProtocol() protocol.Protocol     { return plan.clientProtocol }
func (plan Plan) BackendProtocol() protocol.Protocol    { return plan.backendProtocol }
func (plan Plan) ViaResponsesVerdict() bool             { return plan.viaResponsesVerdict }

// ApplyConfiguredHeaders copies static target headers without exposing the
// generation-owned provider config map for mutation. Values in env:VAR form
// (mandatory for credential-bearing names, see config validate) resolve
// against the process environment at send time; a missing variable is a
// send-time configuration error — fail-closed like the mcp headers path,
// since silently dropping a configured header (typically auth) would surface
// as confusing upstream 401s.
func (plan Plan) ApplyConfiguredHeaders(header http.Header) error {
	for key, value := range plan.configuredHeaders {
		resolved, err := configdomain.ResolveHeaderValue(key, value)
		if err != nil {
			return err
		}
		header.Set(key, resolved)
	}
	return nil
}

// RewriteModel preserves the called model when a target has no replacement
// model.
func (plan Plan) RewriteModel(body []byte, calledModel string) []byte {
	if plan.targetModel == "" || plan.targetModel == calledModel {
		return body
	}
	// Fast path: model is the first top-level key in every known LLM client
	// (same assumption as protocol.ExtractModel), so the value can be spliced
	// in place — no full unmarshal/marshal of a body that is 99% unrelated
	// messages/tools content.
	if out, ok := spliceModelValue(body, plan.targetModel); ok {
		return out
	}
	var value map[string]any
	if err := json.Unmarshal(body, &value); err != nil {
		return body
	}
	value["model"] = plan.targetModel
	out, err := json.Marshal(value)
	if err != nil {
		return body
	}
	return out
}

// spliceModelValue replaces the top-level "model" value in body when it is
// the FIRST key and a string, returning the spliced bytes. It reports
// ok=false for any other layout (model absent, not first, non-string value,
// malformed JSON) so the caller falls back to a full parse.
func spliceModelValue(body []byte, targetModel string) (out []byte, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	keyTok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if key, _ := keyTok.(string); key != "model" {
		return nil, false
	}
	// dec.InputOffset() is now just past the key's closing quote; the value
	// literal starts after the colon and any whitespace.
	valueStart := int(dec.InputOffset())
	for valueStart < len(body) && isJSONSpace(body[valueStart]) {
		valueStart++
	}
	if valueStart >= len(body) || body[valueStart] != ':' {
		return nil, false
	}
	valueStart++
	for valueStart < len(body) && isJSONSpace(body[valueStart]) {
		valueStart++
	}
	if valueStart >= len(body) || body[valueStart] != '"' {
		return nil, false
	}
	valTok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if _, isString := valTok.(string); !isString {
		return nil, false
	}
	valueEnd := int(dec.InputOffset())
	encoded, err := json.Marshal(targetModel)
	if err != nil {
		return nil, false
	}
	out = make([]byte, 0, len(body)-(valueEnd-valueStart)+len(encoded))
	out = append(out, body[:valueStart]...)
	out = append(out, encoded...)
	out = append(out, body[valueEnd:]...)
	return out, true
}

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// ConvertBody converts only cross-protocol traffic. Same-protocol bytes,
// including native Responses traffic to Codex, pass through unchanged — the
// one exception is a chat-native reasoning_effort bound for an endpoint whose
// pass-through field takes a narrower vendor enum (mapPassthroughEffort).
func (plan Plan) ConvertBody(body []byte) ([]byte, error) {
	if !protocol.NeedsConversion(plan.clientProtocol, plan.backendProtocol) {
		return plan.mapPassthroughEffort(body), nil
	}
	providerID := plan.providerID
	effortProfile := provider.ChatEffortProfile(providerID, plan.targetModel)
	return protocol.ConvertRequestWithOptions(body, plan.clientProtocol, plan.backendProtocol, protocol.RequestOptions{
		ImageOK:             plan.imageOK,
		ReasoningDialect:    protocol.ReasoningDialect(provider.ChatReasoningMode(providerID)),
		ReasoningEffortEnum: effortProfile.Enum,
		ReasoningEffortOnly: effortProfile.EnumOnly,
		CodexShaping:        providerID == "codex",
		Diag:                plan.diag,
		StrictLossy:         plan.strictLossy,
	})
}

// mapPassthroughEffort maps a chat-native client's top-level reasoning_effort
// through the vendor enum when the target's chat endpoint restricts the
// pass-through field (provider.EffortProfile.Passthrough). Such an endpoint
// ignores every out-of-enum value, so without the mapping a client asking for
// "none" silently got the endpoint's default reasoning. Only that value
// changes; every other body — and every other protocol pair — comes back
// untouched (same slice).
func (plan Plan) mapPassthroughEffort(body []byte) []byte {
	if plan.clientProtocol != protocol.OpenAI || plan.backendProtocol != protocol.OpenAI {
		return body
	}
	profile := provider.ChatEffortProfile(plan.providerID, plan.targetModel)
	if !profile.Passthrough {
		return body
	}
	out, _ := protocol.MapChatReasoningEffort(body, profile.Enum)
	return out
}

// ResponseContext derives opaque reverse-conversion state from the original
// client request.
func (plan Plan) ResponseContext(origBody []byte) protocol.ResponseContext {
	return protocol.NewResponseContext(plan.clientProtocol, plan.backendProtocol, origBody)
}

// TargetPlanInput is the input to one target plan: the frozen runtime snapshot,
// the route target, and the client protocol/path the request arrived with.
type TargetPlanInput struct {
	Runtime     Snapshot
	Target      RouteTarget
	ClientProto string
	ClientPath  string
}

// PlanTarget resolves snapshot-owned provider, protocol, endpoint-capability,
// and runtime implementation facts, then freezes them in Plan.
func PlanTarget(input TargetPlanInput) (Plan, error) {
	providerCfg, ok := configdomain.ProviderConfig(input.Runtime.Cfg, input.Runtime.ParentOf, input.Target.Provider)
	if !ok {
		return Plan{}, fmt.Errorf("unknown provider %q", input.Target.Provider)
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
	return NewPlan(PlanInput{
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

func (input TargetPlanInput) backendProtocol(cfg Provider) (string, bool) {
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
	return wirecap.ResolveModel(input.ClientProto, cfg.AnthropicBaseURL != "", modelCaps, target.Model != "" && hasModel)
}

// targetExecutor binds protocol feedback, transport and effects to the same request.
func (p pipeline) targetExecutor(runtime Runtime, snap Snapshot, providerName string) Executor {
	executor := Executor{
		Client:  p.clientFor(snap.Cfg, snap.ParentOf, providerName),
		Effects: p.svc.NewEffects(runtime.Generation),
	}
	if p.svc.NewState != nil {
		executor.State = p.svc.NewState(snap, runtime)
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
