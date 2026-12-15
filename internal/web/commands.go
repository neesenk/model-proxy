package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/login"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/probe"
	"model-proxy/internal/routing"
	"model-proxy/internal/upstreamproxy"
)

var (
	_ readAPI    = (*AdminService)(nil)
	_ commandAPI = (*AdminService)(nil)
)

func (s *AdminService) ResetStats() error {
	return s.ports.ResetStats()
}

// RefreshQuota synchronously refreshes one provider when name is non-empty, or
// every provider otherwise. For a named provider it returns false when the key
// is unknown OR when the sync failed and the tracker kept the last-known-good
// snapshot; use QuotaProviderKnown to tell the two apart.
func (s *AdminService) RefreshQuota(provider string) bool {
	if !s.ports.QuotaEnabled() {
		return true
	}
	if provider != "" {
		return s.ports.QuotaPollOne(provider)
	}
	s.ports.QuotaPollAll(time.Now())
	return true
}

// QuotaProviderKnown reports whether provider names a polled quota key. A nil
// port or a disabled tracker answers true so degenerate configs never 404.
func (s *AdminService) QuotaProviderKnown(provider string) bool {
	if !s.ports.QuotaEnabled() || s.ports.QuotaHasProvider == nil {
		return true
	}
	return s.ports.QuotaHasProvider(provider)
}

func (s *AdminService) ResetHealth(provider string) ([]string, int, error) {
	cleared, locks := s.ports.ResetHealth(provider)
	if s.ports.QuotaEnabled() {
		if err := s.ports.QuotaPersist(); err != nil {
			return cleared, locks, err
		}
	}
	return cleared, locks, nil
}

func (s *AdminService) FreezeHealth(provider string) ([]string, error) {
	frozen := s.ports.FreezeHealth(provider, nil)
	if s.ports.QuotaEnabled() {
		if err := s.ports.QuotaPersist(); err != nil {
			return frozen, err
		}
	}
	return frozen, nil
}

// SetModelDisabled toggles the operator disabled-model override (Web
// Status→Models state switch). Fail-closed validation: the provider must
// exist in the current config and the model must be one it serves (provider
// models ∪ explicit route targets — the same set the probe matrix rows come
// from), so a typo cannot install a silently-dead override. The override is
// persisted by the port (disabled_models.json): it survives reloads,
// restarts and model refreshes. A port error means the in-memory toggle is
// live but the file write failed — surfaced so the operator knows a restart
// would lose it, and classified as HTTP 500 (unlike the plain 400
// validation errors: the runtime state DID change, so the client must not
// report a simple failure; same transport semantics as /api/health/reset
// and /api/health/freeze persist failures).
func (s *AdminService) SetModelDisabled(provider, model string, disabled bool) error {
	if provider == "" || model == "" {
		return errors.New("provider and model are required")
	}
	if s.ports.SetModelDisabled == nil {
		return errors.New("model disable is not available")
	}
	if s.ports.Config == nil {
		return errors.New("no config available")
	}
	cfg := s.ports.Config()
	if cfg == nil {
		return errors.New("no config available")
	}
	if _, ok := cfg.Providers[provider]; !ok {
		return fmt.Errorf("unknown provider %q", provider)
	}
	if !providerServesModel(cfg, provider, model) {
		return fmt.Errorf("provider %q does not serve model %q", provider, model)
	}
	if err := s.ports.SetModelDisabled(provider, model, disabled); err != nil {
		return NewHTTPError(
			http.StatusInternalServerError,
			"toggle applied in memory but persisting it failed: "+err.Error(),
		)
	}
	return nil
}

// providerServesModel reports whether (provider, model) is routable in the
// current config: the provider's models: list or one of its explicit route
// targets (derived routes only aggregate provider models, so this covers the
// derived table too).
func providerServesModel(cfg *configdomain.Config, provider, model string) bool {
	for _, m := range cfg.Providers[provider].Models {
		if m == model {
			return true
		}
	}
	for _, targets := range cfg.Routes {
		for _, t := range targets {
			if t.Provider == provider && t.Model == model {
				return true
			}
		}
	}
	return false
}

func (s *AdminService) SetPin(route, provider string, ttl time.Duration) (Pin, bool) {
	expiresAt, ok := s.ports.SetPin(route, provider, ttl)
	if !ok {
		return Pin{}, false
	}
	return Pin{
		Route:     route,
		Provider:  provider,
		ExpiresAt: expiresAt,
	}, true
}

func (s *AdminService) ClearPin(route string) bool {
	return s.ports.ClearPin(route)
}

func (s *AdminService) SaveConfig(data []byte) error {
	return s.saveAndReload(data)
}

// ValidateConfig lints candidate config bytes via the shared
// internal/config pipeline without touching disk or runtime state. Providers
// resolve as the daemon resolves them (provider.json with the draft's own
// providers: merged over it). A store that cannot be read falls back to the
// strict lint (its failure is the more urgent signal).
func (s *AdminService) ValidateConfig(data []byte) []ValidationIssue {
	issues := configdomain.ValidateYAML(data)
	if providers, err := configdomain.ResolveProviders(data, configdomain.ProviderStorePathUnder(s.homeDir())); err == nil {
		issues = configdomain.ValidateYAMLEffective(data, providers)
	}
	out := make([]ValidationIssue, 0, len(issues))
	for _, issue := range issues {
		out = append(out, ValidationIssue{Line: issue.Line, Message: issue.Message})
	}
	return out
}

func (s *AdminService) EditConfig(request EditRequest) error {
	switch request.Kind {
	case "general":
		return s.editGeneral(request.Data)
	case "scheduling":
		return s.editScheduling(request.Data)
	case "request_log":
		return s.editRequestLog(request.Data)
	case "stats":
		return s.editStats(request.Data)
	case "provider", "route":
		return s.editStructured(request.Kind, request.Name, request.Data)
	default:
		return NewHTTPError(
			http.StatusBadRequest,
			"unknown edit kind: "+request.Kind,
		)
	}
}

func (s *AdminService) AddAccount(
	ctx context.Context,
	name string,
	input AccountInput,
) (MutationResult, error) {
	_ = ctx // validation helpers own their request timeouts.
	var config *configdomain.Config
	if s.ports.Config != nil {
		config = s.ports.Config()
	}
	if config == nil {
		return MutationResult{}, NewHTTPError(
			http.StatusNotFound,
			"unknown provider: "+name,
		)
	}
	providerConfig, ok := config.Providers[name]
	if !ok {
		return MutationResult{}, NewHTTPError(
			http.StatusNotFound,
			"unknown provider: "+name,
		)
	}
	switch providerConfig.Provider {
	case "aqp", "codex":
		return MutationResult{}, NewHTTPError(
			http.StatusBadRequest,
			name+" uses the async login flow: POST /api/login/"+name+"/start",
		)
	}
	credential := accounts.Credentials{
		APIKey:    input.APIKey,
		AccessKey: input.AccessKey,
		SecretKey: input.SecretKey,
	}
	var (
		id  string
		err error
	)
	if providerConfig.Provider == "volcengine" {
		id, err = login.AddVolcengineAccount(
			config,
			name,
			providerConfig,
			credential,
			input.Label,
			input.Replace,
		)
	} else {
		id, err = login.AddApikeyAccount(
			config,
			name,
			providerConfig,
			credential,
			input.Label,
			input.Replace,
		)
	}
	if err != nil {
		return MutationResult{}, NewHTTPError(
			http.StatusBadRequest,
			err.Error(),
		)
	}
	return MutationResult{
		ID:      id,
		Warning: s.reloadAfterMutation(),
	}, nil
}

// ProbeMCP delegates the MCP server handshake to the composition-root port
// (404-style error for unknown/route names, both handled by the web layer as
// bad-request rather than transport failure).
func (s *AdminService) ProbeMCP(ctx context.Context, name string) (MCPProbeResult, error) {
	if s.ports.ProbeMCP == nil {
		return MCPProbeResult{}, fmt.Errorf("mcp probe is not available")
	}
	return s.ports.ProbeMCP(ctx, name)
}

func (s *AdminService) ProbeAccount(
	ctx context.Context,
	name string,
	id string,
) (ProbeResult, error) {
	result, err := s.accountProbe(ctx, name, id)
	if err != nil {
		status := http.StatusNotFound
		var probeError *accountProbeError
		if errors.As(err, &probeError) && probeError.kind == accountProbeMissingModel {
			status = http.StatusBadRequest
		}
		return ProbeResult{}, NewHTTPError(status, err.Error())
	}
	return ProbeResult{
		OK:         result.ok,
		HTTPStatus: result.httpStatus,
		Reason:     result.reason,
		Provider:   result.provider,
		AccountID:  result.accountID,
		Model:      result.model,
		Latency:    result.latency,
	}, nil
}

func (s *AdminService) RemoveAccount(name, id string) (MutationResult, error) {
	providerConfig, ok := s.providerConfig(name)
	if !ok {
		return MutationResult{}, NewHTTPError(
			http.StatusNotFound,
			"unknown provider: "+name,
		)
	}
	// All account kinds (API-key and OAuth alike) funnel through the pool
	// store (RemoveAccount also clears any keychain namespace).
	if err := login.RemoveAccount(name, providerConfig.Provider, id); err != nil {
		return MutationResult{}, NewHTTPError(
			http.StatusBadRequest,
			err.Error(),
		)
	}
	return MutationResult{Warning: s.reloadAfterMutation()}, nil
}

// RenameAccount changes an account's display label (API-key and OAuth pool
// accounts alike). The label is metadata only — the account ID, the virtual
// runtime key and all usage-history attribution stay untouched — so no reload
// follows (the Web layer refetches the account list).
func (s *AdminService) RenameAccount(name, id, label string) (MutationResult, error) {
	providerConfig, ok := s.providerConfig(name)
	if !ok {
		return MutationResult{}, NewHTTPError(
			http.StatusNotFound,
			"unknown provider: "+name,
		)
	}
	if err := login.RenameApikeyAccount(name, providerConfig.Provider, id, label); err != nil {
		return MutationResult{}, NewHTTPError(
			http.StatusBadRequest,
			err.Error(),
		)
	}
	return MutationResult{ID: id}, nil
}

// reloadAfterMutation hot-reloads after a credential/config mutation and
// returns the warning to surface ("" on success). Either way the mutation is
// already durable; the warning tells the caller whether the runtime picked it
// up.
func (s *AdminService) reloadAfterMutation() string {
	err := s.ports.Reload(s.currentConfigFile())
	if err == nil {
		return ""
	}
	var applied *ReloadAppliedWarning
	if errors.As(err, &applied) {
		logx.Warnf(
			"[accounts] %v — credentials and runtime config are live, but runtime-state durability is degraded",
			err,
		)
		return err.Error()
	}
	logx.Warnf(
		"[accounts] reload after mutation failed: %v — credentials persisted, but the runtime keeps the old set until config.yaml is fixed and reloaded",
		err,
	)
	return err.Error()
}

type accountProbeErrorKind uint8

const (
	accountProbeUnknownProvider accountProbeErrorKind = iota
	accountProbeUnknownAccount
	accountProbeMissingModel
	accountProbeUnavailableProvider
)

type accountProbeError struct {
	kind accountProbeErrorKind
	msg  string
}

func (e *accountProbeError) Error() string {
	return e.msg
}

type accountProbeResult struct {
	ok         bool
	httpStatus int
	reason     string
	provider   string
	accountID  string
	model      string
	latency    time.Duration
}

// accountProbeModel picks the model the account test names: the first model
// the operator has NOT disabled, in RouteModelsForProvider order (the
// provider's sorted model set) and then the models: list. A disabled model is
// never routed or exposed, so probing it says nothing about what the account
// serves, and it spends a real upstream request on a model taken out of
// rotation. The entries that apply to ONE account are the provider's own key
// and that account's virtual key ("name#id") — the pair scheduling's
// TargetDisabled consults; a sibling account's entry does not apply, since
// this account still routes the model. allDisabled reports that models exist
// but every one is disabled, for the caller's error message.
func accountProbeModel(cfg *configdomain.Config, name, id string, prov configdomain.Provider, disabled map[string][]string) (model string, allDisabled bool) {
	account := name + "#" + id
	for _, candidate := range append(routing.RouteModelsForProvider(cfg, name), prov.Models...) {
		if candidate == "" {
			continue
		}
		if targetOperatorDisabled(disabled, account, candidate) {
			allDisabled = true
			continue
		}
		return candidate, false
	}
	return "", allDisabled
}

// accountProbe runs a one-shot upstream probe using config and implementation
// references captured by exactly one runtime snapshot. Reload may proceed while
// credential files are checked or the network request is in flight, but the
// probe can never pair one config generation with another generation's impl.
func (s *AdminService) accountProbe(ctx context.Context, name, id string) (accountProbeResult, error) {
	cfg, providers := s.ports.ProbeRuntime()
	if cfg == nil {
		return accountProbeResult{}, &accountProbeError{
			kind: accountProbeUnknownProvider,
			msg:  "unknown provider: " + name,
		}
	}
	prov, ok := cfg.Providers[name]
	if !ok {
		return accountProbeResult{}, &accountProbeError{
			kind: accountProbeUnknownProvider,
			msg:  "unknown provider: " + name,
		}
	}

	// Resolve the account id to its virtual runtime key ("name#<accountID>").
	// Every logged-in provider (API-key and OAuth alike) lives in a plural pool.
	snapshot, _ := accounts.NewStore(accounts.HomeDir()).LoadSnapshot(name, prov.Provider)
	found := false
	for _, account := range snapshot.Pool.Accounts {
		if account.ID == id {
			found = true
			break
		}
	}
	if !found {
		return accountProbeResult{}, &accountProbeError{
			kind: accountProbeUnknownAccount,
			msg:  "unknown account: " + id,
		}
	}
	key := name + "#" + id

	model, allDisabled := accountProbeModel(cfg, name, id, prov, s.disabledModelOverrides())
	if model == "" {
		msg := fmt.Sprintf("%s has no model to probe (no route targets it and its models: list is empty)", name)
		if allDisabled {
			msg = fmt.Sprintf("%s has no model to probe (every model is operator-disabled)", name)
		}
		return accountProbeResult{}, &accountProbeError{
			kind: accountProbeMissingModel,
			msg:  msg,
		}
	}
	impl := providers[key]
	if impl == nil {
		return accountProbeResult{}, &accountProbeError{
			kind: accountProbeUnavailableProvider,
			msg:  "provider " + key + " not available (reload pending?)",
		}
	}

	client := &http.Client{Timeout: cfg.Scheduling.Timeout(), Transport: upstreamproxy.ProviderTransport(prov.ProxyURL)}
	start := time.Now()
	probeOK, status, reason := probe.Callable(ctx, client, prov, impl, model)
	return accountProbeResult{
		ok:         probeOK,
		httpStatus: status,
		reason:     reason,
		provider:   name,
		accountID:  id,
		model:      model,
		latency:    time.Since(start),
	}, nil
}
