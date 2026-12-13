package web

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"sync"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/probe"
	"model-proxy/internal/provider"
	"model-proxy/internal/routing"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// modelsRefreshRetryDelays bounds retries for transient unknown protocol legs
// after a refresh round. Existing and newly discovered models share the same
// bounded asynchronous recovery; quota/auth outcomes never enter the chain.
var modelsRefreshRetryDelays = []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second}

type modelsRefreshJobs struct {
	mu         sync.RWMutex
	byProvider map[string]*modelsRefreshJob
}

func newModelsRefreshJobs() *modelsRefreshJobs {
	return &modelsRefreshJobs{byProvider: map[string]*modelsRefreshJob{}}
}

type modelsRefreshJob struct {
	service  *AdminService
	provider string
	runtime  ModelRefreshRuntime
	expected configdomain.Provider
	existing []string
	probeIDs []string
	riders   []string
	liveList bool

	mu       sync.RWMutex
	result   ModelsRefreshResult
	status   ModelsRefreshStatus
	folds    map[string]runtimewire.ModelLegFold
	rawLegs  map[string][]probe.LegResult
	matrix   map[string]runtimewire.ModelProtocols
	upstream map[string]runtimewire.ModelUpstream
	healthy  bool
}

// PrepareModelsRefresh performs only the live-list/diff half synchronously.
// The returned job owns all protocol probes and the final config commit.
func (s *AdminService) PrepareModelsRefresh(ctx context.Context, name string, force bool) (ModelsRefreshResult, ModelsRefreshJob, error) {
	if err := ctx.Err(); err != nil {
		return ModelsRefreshResult{}, nil, err
	}
	s.ports.refreshJobs.mu.RLock()
	running := s.ports.refreshJobs.byProvider[name]
	s.ports.refreshJobs.mu.RUnlock()
	if running != nil {
		status := running.statusSnapshot()
		if status.State == "running" || status.State == "retrying" {
			return running.Result(), nil, nil
		}
	}

	runtime := s.ports.ModelRefreshRuntime(name)
	cfg := runtime.Config
	if cfg == nil {
		return ModelsRefreshResult{}, nil, NewHTTPError(http.StatusServiceUnavailable, "no config loaded")
	}
	provCfg, ok := cfg.Providers[name]
	if !ok {
		return ModelsRefreshResult{}, nil, NewHTTPError(http.StatusNotFound, "unknown provider: "+name)
	}
	existing := append([]string(nil), provCfg.Models...)
	result := ModelsRefreshResult{Provider: name, Force: force}
	var fetched []string
	liveList := false
	impl := runtime.Provider
	var merged []string
	switch {
	case impl == nil:
		merged = mergeIDs(existing, routing.RouteModelsForProvider(cfg, name))
		result.Warning = name + " is not available (not logged in?); model list written unvalidated"
	default:
		var err error
		fetched, err = impl.FetchModels(ctx)
		if ctx.Err() != nil {
			return result, nil, ctx.Err()
		}
		if err != nil {
			merged = mergeIDs(existing, routing.RouteModelsForProvider(cfg, name))
			result.Warning = fmt.Sprintf("models endpoint unavailable (%v); probed route-configured models instead", err)
		} else {
			liveList = true
			merged = mergeIDs(existing, fetched)
			result.UpstreamAdded, result.UpstreamDelisted = runtimewire.DiffUpstreamModels(runtime.Upstream, existing, fetched)
		}
	}
	if len(merged) == 0 {
		return result, nil, NewHTTPError(http.StatusBadRequest,
			"no models to refresh for "+name+" (provider not logged in and no routes target it)")
	}

	// A missing impl retains the legacy fail-closed unvalidated write. There is
	// no probe job to schedule in this case.
	if impl == nil {
		sort.Strings(merged)
		result.Kept = merged
		result.Added, result.Removed = diffIDs(existing, merged)
		normalizeModelsRefreshResult(&result)
		if !sameIDs(existing, merged) {
			warning, err := s.writeProviderModelsAndReload(ctx, name, provCfg, merged)
			if err != nil {
				return result, nil, err
			}
			if warning != "" {
				result.Warning = joinWarning(result.Warning, "reload applied with warning: "+warning)
			}
			result.ConfigUpdated = true
		}
		return result, nil, nil
	}

	policyKept, policyDropped := impl.FilterModelIDs(merged)
	result.PolicyDropped = policyDropped
	existingSet := make(map[string]bool, len(existing))
	for _, id := range existing {
		existingSet[id] = true
	}
	probeIDs := make([]string, 0, len(policyKept))
	riders := []string{}
	for _, id := range policyKept {
		if runtime.Disabled[id] {
			riders = append(riders, id)
			continue
		}
		if force || existingSet[id] || !liveList {
			probeIDs = append(probeIDs, id)
			continue
		}
		record, known := runtime.Upstream[id]
		switch {
		case !known, record.Pending, !record.Present, !record.Dropped && record.Callable:
			probeIDs = append(probeIDs, id)
		case record.Dropped:
			// A definitive not-callable upstream model stays out of the
			// default probe set. Shift+click / --force revalidates it.
		default:
			// Known upstream ids with no transient pending work (including
			// account quota/auth unknowns) wait for an explicit force.
		}
	}
	result.Total = len(probeIDs)
	result.Probing = len(probeIDs) > 0
	normalizeModelsRefreshResult(&result)

	upstream := maps.Clone(runtime.Upstream)
	if liveList {
		upstream = runtimewire.MergeUpstreamModels(runtime.Upstream, existing, fetched, time.Now())
		for _, id := range policyDropped {
			record := upstream[id]
			record.Dropped = true
			record.Pending = false
			upstream[id] = record
		}
	}
	job := &modelsRefreshJob{
		service: s, provider: name, runtime: runtime, expected: provCfg,
		existing: existing, probeIDs: probeIDs, riders: riders, liveList: liveList,
		result: result, folds: map[string]runtimewire.ModelLegFold{}, rawLegs: map[string][]probe.LegResult{},
		matrix: map[string]runtimewire.ModelProtocols{}, upstream: upstream,
	}
	job.status = ModelsRefreshStatus{State: "running", StartedAt: time.Now(), Total: len(probeIDs), Result: modelsRefreshResultPtr(job.result)}
	if len(probeIDs) == 0 {
		result.Probing = false
		result.Kept = append([]string(nil), existing...)
		sort.Strings(result.Kept)
		normalizeModelsRefreshResult(&result)
		if liveList && s.ports.ModelUpstreamReplace != nil && !s.ports.ModelUpstreamReplace(name, runtime.Fingerprint, upstream) {
			return result, nil, NewHTTPError(http.StatusConflict, "provider changed during model refresh; retry")
		}
		return result, nil, nil
	}

	s.ports.refreshJobs.mu.Lock()
	// A second preparer may have won while the live list was being fetched.
	if current := s.ports.refreshJobs.byProvider[name]; current != nil {
		status := current.statusSnapshot()
		if status.State == "running" || status.State == "retrying" {
			s.ports.refreshJobs.mu.Unlock()
			return current.Result(), nil, nil
		}
	}
	s.ports.refreshJobs.byProvider[name] = job
	s.ports.refreshJobs.mu.Unlock()
	return result, job, nil
}

// Run executes the asynchronous probe rounds and config commit.
func (j *modelsRefreshJob) Run(ctx context.Context) error {
	if err := j.probeRound(ctx, j.probeIDs); err != nil {
		j.Abort(err)
		return err
	}
	for _, delay := range modelsRefreshRetryDelays {
		retryIDs := j.retryIDs()
		if len(retryIDs) == 0 {
			break
		}
		j.startRound("retrying", retryIDs)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			j.Abort(ctx.Err())
			return ctx.Err()
		}
		if err := j.probeRound(ctx, retryIDs); err != nil {
			j.Abort(err)
			return err
		}
	}
	j.finish()
	return nil
}

func (j *modelsRefreshJob) probeRound(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// Decisions-protocol providers (e.g. typesafe) have no chat/anthropic/
	// responses legs: probe via probe.CallableWithEvidence instead of the chat
	// 3-leg matrix (mirroring CLI CheckProviderModels).
	if hint := provider.ProtocolHint(j.expected.Provider, ""); hint != "" &&
		hint != "openai" && hint != "anthropic" && hint != "responses" {
		outcomes := make([]probe.ModelLegs, 0, len(ids))
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			res := probe.CallableWithEvidence(ctx, j.runtime.Client, j.expected, j.runtime.Provider, id)
			outcomes = append(outcomes, probe.ModelLegs{
				ID: id,
				Legs: []probe.LegResult{
					{Leg: probe.Leg(hint), Probed: true, Status: res.Status, Err: res.Err, Body: res.Body},
					{Leg: probe.LegChat, Probed: false},
					{Leg: probe.LegAnthropic, Probed: false},
					{Leg: probe.LegResponses, Probed: false},
				},
			})
			j.mu.Lock()
			j.status.Completed++
			j.mu.Unlock()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		j.applyOutcomes(outcomes)
		return j.commit(ctx)
	}
	outcomes := probe.ProbeModelsWithCallback(ctx, j.runtime.Client, j.expected, j.runtime.Provider, ids, refreshProbeConcurrency, func(probe.ModelLegs) {
		j.mu.Lock()
		j.status.Completed++
		j.mu.Unlock()
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	j.applyOutcomes(outcomes)
	return j.commit(ctx)
}

func (j *modelsRefreshJob) applyOutcomes(outcomes []probe.ModelLegs) {
	j.mu.Lock()
	defer j.mu.Unlock()
	existingSet := make(map[string]bool, len(j.existing))
	for _, id := range j.existing {
		existingSet[id] = true
	}
	for _, outcome := range outcomes {
		next := foldRefreshModel(outcome)
		if prev, ok := j.folds[outcome.ID]; ok {
			prev.Merge(next)
			j.folds[outcome.ID] = prev
		} else {
			j.folds[outcome.ID] = next
		}
		j.rawLegs[outcome.ID] = outcome.Legs
	}
	j.recomputeLocked(existingSet)
}

// recomputeLocked folds all completed rounds into the current config proposal,
// matrix and upstream ledger. It runs under j.mu.
func (j *modelsRefreshJob) recomputeLocked(existingSet map[string]bool) {
	kept := []string{}
	matrix := map[string]runtimewire.ModelProtocols{}
	dropped := []ModelsRefreshDrop{}
	pending := []string{}
	probedKept := 0
	allDropped := len(j.folds) > 0
	for _, id := range j.probeIDs {
		fold, ok := j.folds[id]
		if !ok {
			allDropped = false
			continue
		}
		mp := fold.Matrix()
		if !fold.Keep() {
			dropped = append(dropped, ModelsRefreshDrop{Model: id, Reason: probe.LegsSummary(j.legResults(id))})
		} else {
			allDropped = false
		}
		switch {
		case existingSet[id] && fold.Keep():
			kept = append(kept, id)
			matrix[id] = mp
			probedKept++
		case !existingSet[id] && fold.Callable():
			kept = append(kept, id)
			matrix[id] = mp
			probedKept++
		case !existingSet[id] && fold.Keep():
			pending = append(pending, id)
		}
		record := j.upstream[id]
		record.Callable = fold.Callable()
		record.Dropped = !fold.Keep()
		record.Pending = mp.ProbePending()
		j.upstream[id] = record
	}
	j.healthy = probedKept > 0
	if allDropped && len(j.probeIDs) > 0 {
		// A total definitive outage must not wipe configured models. New ids
		// still do not enter unvalidated: they have no positive evidence.
		kept = kept[:0]
		matrix = map[string]runtimewire.ModelProtocols{}
		for _, id := range j.probeIDs {
			if existingSet[id] {
				kept = append(kept, id)
			}
		}
		j.healthy = false
		j.result.Warning = joinWarning(j.result.Warning, "endpoint probe failed for ALL models (likely not logged in / network); configured models written unvalidated")
	}
	for _, id := range j.riders {
		kept = append(kept, id)
		if j.runtime.StoredModelCaps != nil {
			if stored, ok := j.runtime.StoredModelCaps(id); ok {
				matrix[id] = stored
			}
		}
	}
	sort.Strings(kept)
	j.result.Kept = dedupeSorted(kept)
	j.result.Added, j.result.Removed = diffIDs(j.existing, j.result.Kept)
	j.result.ProbeDropped = dropped
	j.result.Pending = pending
	j.matrix = matrix
	normalizeModelsRefreshResult(&j.result)
	j.status.Result = modelsRefreshResultPtr(j.result)
}

func (j *modelsRefreshJob) legResults(id string) []probe.LegResult {
	return j.rawLegs[id]
}

func (j *modelsRefreshJob) commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	j.mu.Lock()
	kept := append([]string(nil), j.result.Kept...)
	healthy := j.healthy
	matrix := maps.Clone(j.matrix)
	upstream := maps.Clone(j.upstream)
	j.mu.Unlock()
	if !sameIDs(j.expected.Models, kept) {
		warning, err := j.service.writeProviderModelsAndReload(ctx, j.provider, j.expected, kept)
		if err != nil {
			return err
		}
		if warning != "" {
			j.mu.Lock()
			j.result.Warning = joinWarning(j.result.Warning, "reload applied with warning: "+warning)
			j.mu.Unlock()
		}
		j.expected.Models = append([]string(nil), kept...)
		j.mu.Lock()
		j.result.ConfigUpdated = true
		j.mu.Unlock()
	}
	if healthy && len(matrix) > 0 && j.service.ports.ModelCapsReplace != nil {
		if !j.service.ports.ModelCapsReplace(j.provider, j.runtime.Fingerprint, matrix) {
			return NewHTTPError(http.StatusConflict, "provider changed during model refresh; retry")
		}
	}
	if j.liveList && j.service.ports.ModelUpstreamReplace != nil {
		if !j.service.ports.ModelUpstreamReplace(j.provider, j.runtime.Fingerprint, upstream) {
			return NewHTTPError(http.StatusConflict, "provider changed during model refresh; retry")
		}
	}
	j.mu.Lock()
	j.status.Result = modelsRefreshResultPtr(j.result)
	j.mu.Unlock()
	return nil
}

func (j *modelsRefreshJob) retryIDs() []string {
	j.mu.RLock()
	defer j.mu.RUnlock()
	ids := []string{}
	for _, id := range j.probeIDs {
		if fold, ok := j.folds[id]; ok && fold.Matrix().ProbePending() {
			ids = append(ids, id)
		}
	}
	return ids
}

// startRound enters a probe round: total/completed count the models of the
// round about to run, so a retry round reports its own progress over the
// pending models instead of holding the previous round's final N/N.
func (j *modelsRefreshJob) startRound(state string, ids []string) {
	j.mu.Lock()
	j.status.State = state
	j.status.Total = len(ids)
	j.status.Completed = 0
	j.mu.Unlock()
}

func (j *modelsRefreshJob) finish() {
	j.mu.Lock()
	now := time.Now()
	j.result.Probing = false
	j.status.State = "done"
	j.status.FinishedAt = &now
	j.status.Result = modelsRefreshResultPtr(j.result)
	j.mu.Unlock()
}

func (j *modelsRefreshJob) Abort(err error) {
	if err == nil {
		err = errors.New("models refresh aborted")
	}
	j.mu.Lock()
	now := time.Now()
	j.result.Probing = false
	j.status.State = "error"
	j.status.Error = err.Error()
	j.status.FinishedAt = &now
	j.status.Result = modelsRefreshResultPtr(j.result)
	j.mu.Unlock()
}

func (j *modelsRefreshJob) Result() ModelsRefreshResult {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return cloneModelsRefreshResult(j.result)
}

func (j *modelsRefreshJob) statusSnapshot() ModelsRefreshStatus {
	j.mu.RLock()
	defer j.mu.RUnlock()
	status := j.status
	if j.status.Result != nil {
		result := cloneModelsRefreshResult(*j.status.Result)
		status.Result = &result
	}
	return status
}

func (s *AdminService) modelsRefreshStatuses() map[string]ModelsRefreshStatus {
	s.ports.refreshJobs.mu.RLock()
	defer s.ports.refreshJobs.mu.RUnlock()
	out := make(map[string]ModelsRefreshStatus, len(s.ports.refreshJobs.byProvider))
	for name, job := range s.ports.refreshJobs.byProvider {
		out[name] = job.statusSnapshot()
	}
	return out
}

func modelsRefreshResultPtr(result ModelsRefreshResult) *ModelsRefreshResult {
	copy := cloneModelsRefreshResult(result)
	return &copy
}

func cloneModelsRefreshResult(result ModelsRefreshResult) ModelsRefreshResult {
	result.Kept = append([]string(nil), result.Kept...)
	result.Added = append([]string(nil), result.Added...)
	result.Removed = append([]string(nil), result.Removed...)
	result.PolicyDropped = append([]string(nil), result.PolicyDropped...)
	result.ProbeDropped = append([]ModelsRefreshDrop(nil), result.ProbeDropped...)
	result.UpstreamAdded = append([]string(nil), result.UpstreamAdded...)
	result.UpstreamDelisted = append([]string(nil), result.UpstreamDelisted...)
	result.Pending = append([]string(nil), result.Pending...)
	return result
}

func normalizeModelsRefreshResult(result *ModelsRefreshResult) {
	if result.Kept == nil {
		result.Kept = []string{}
	}
	if result.Added == nil {
		result.Added = []string{}
	}
	if result.Removed == nil {
		result.Removed = []string{}
	}
	if result.PolicyDropped == nil {
		result.PolicyDropped = []string{}
	}
	if result.ProbeDropped == nil {
		result.ProbeDropped = []ModelsRefreshDrop{}
	}
	if result.UpstreamAdded == nil {
		result.UpstreamAdded = []string{}
	}
	if result.UpstreamDelisted == nil {
		result.UpstreamDelisted = []string{}
	}
	if result.Pending == nil {
		result.Pending = []string{}
	}
}

func dedupeSorted(ids []string) []string {
	if len(ids) == 0 {
		return []string{}
	}
	out := ids[:1]
	for _, id := range ids[1:] {
		if id != out[len(out)-1] {
			out = append(out, id)
		}
	}
	return out
}
