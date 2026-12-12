package forward

import (
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// Type aliases keep the pipeline and executor code readable; the canonical
// definitions live in internal/config and internal/provider.
type Config = configdomain.Config
type Scheduling = configdomain.Scheduling
type Provider = configdomain.Provider
type RouteTarget = configdomain.RouteTarget

type Fault = provider.Fault
type Translation = provider.Translation
type UpstreamReply = provider.UpstreamReply
type RateLimitDecision = provider.RateLimitDecision
type RateLimitKind = provider.RateLimitKind
type CredentialDenialKind = provider.CredentialDenialKind

const (
	FaultNone             = provider.FaultNone
	FaultRateLimited      = provider.FaultRateLimited
	FaultContextOverflow  = provider.FaultContextOverflow
	FaultModelDenied      = provider.FaultModelDenied
	FaultAccountDenied    = provider.FaultAccountDenied
	FaultContentRefusal   = provider.FaultContentRefusal
	FaultDeveloperRole    = provider.FaultDeveloperRole
	FaultThinkingAdaptive = provider.FaultThinkingAdaptive
	FaultGatewayRefused   = provider.FaultGatewayRefused

	RateLimitTransient   = provider.RateLimitTransient
	RateLimitQuota       = provider.RateLimitQuota
	RateLimitConcurrency = provider.RateLimitConcurrency

	DenialAuth            = provider.DenialAuth
	DenialAccountDisabled = provider.DenialAccountDisabled
	DenialPlanInactive    = provider.DenialPlanInactive
)
