package web

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/probe"
	"model-proxy/internal/provider"
	"model-proxy/internal/routing"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

// modelsRefreshRetryDelays bounds retries for transient unknown protocol legs
// after a refresh round. Existing and newly discovered models share the same
// bounded asynchronous recovery; quota/auth outcomes never enter the chain,
// and neither does a drop that repeats the ledger's recorded drop (see
// modelsRefreshJob.recordedDropped).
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
	// cached holds configured models skipped on a default (non-force) refresh
	// because they already carry a complete, proven-callable verdict under the
	// captured provider fingerprint (and remain listed in /models when a live
	// list was fetched). Unlike disabled riders, cached models are healthy
	// positive evidence for the refresh and are re-probed when force=true.
	cached   []string
	liveList bool
	// recordedDropped holds the probe ids whose upstream ledger record was
	// already dropped when the job was prepared. The first drop of a model is
	// no evidence of a deterministic failure — a blip on its only working leg
	// looks the same — so it keeps the retry chain and one recheck by the next
	// default refresh (the drop is recorded pending). A drop that merely
	// repeats the recorded one is final: without this the transient leg such
	// models also answer with (a gateway's 500 instead of 404, a 429 or a
	// timeout) kept them pending, re-probed and retried by every refresh.
	recordedDropped map[string]bool

	mu         sync.RWMutex
	result     ModelsRefreshResult
	status     ModelsRefreshStatus
	folds      map[string]runtimewire.ModelLegFold
	rawLegs    map[string][]probe.LegResult
	matrix     map[string]runtimewire.ModelProtocols
	upstream   map[string]runtimewire.ModelUpstream
	finalDrops map[string]bool
	healthy    bool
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
			logx.Warnf("[models] %s: models endpoint unavailable during refresh: %s", name, loggableFetchError(err))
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
	var delistedSet map[string]bool
	if len(result.UpstreamDelisted) > 0 {
		delistedSet = make(map[string]bool, len(result.UpstreamDelisted))
		for _, id := range result.UpstreamDelisted {
			delistedSet[id] = true
		}
	}
	nonMatrix := isNonMatrixProtocol(provCfg)
	probeIDs := make([]string, 0, len(policyKept))
	riders := []string{}
	cached := []string{}
	for _, id := range policyKept {
		if runtime.Disabled[id] {
			riders = append(riders, id)
			continue
		}
		if force {
			probeIDs = append(probeIDs, id)
			continue
		}
		if existingSet[id] {
			// Reuse a configured model's complete, proven-callable cached
			// verdict under the current fingerprint instead of re-probing it,
			// unless this live /models fetch newly delisted it (probe once to
			// confirm whether it still serves or should be removed from config).
			if !delistedSet[id] && hasCachedCallableVerdict(nonMatrix, runtime, id) {
				cached = append(cached, id)
				continue
			}
			probeIDs = append(probeIDs, id)
			continue
		}
		if !liveList {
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
	if upstream == nil {
		// No ledger recorded yet (Clone keeps nil): the probe rounds write
		// into this map even when /models failed and nothing is merged below.
		upstream = map[string]runtimewire.ModelUpstream{}
	}
	if liveList {
		upstream = runtimewire.MergeUpstreamModels(runtime.Upstream, existing, fetched, time.Now())
		for _, id := range policyDropped {
			record := upstream[id]
			record.Dropped = true
			record.Pending = false
			upstream[id] = record
		}
	}
	recordedDropped := make(map[string]bool, len(probeIDs))
	for _, id := range probeIDs {
		if record, known := runtime.Upstream[id]; known && record.Dropped {
			recordedDropped[id] = true
		}
	}
	job := &modelsRefreshJob{
		service: s, provider: name, runtime: runtime, expected: provCfg,
		existing: existing, probeIDs: probeIDs, riders: riders, cached: cached, liveList: liveList,
		recordedDropped: recordedDropped,
		result:          result, folds: map[string]runtimewire.ModelLegFold{}, rawLegs: map[string][]probe.LegResult{},
		matrix: map[string]runtimewire.ModelProtocols{}, upstream: upstream,
	}
	job.status = ModelsRefreshStatus{State: "running", StartedAt: time.Now(), Total: len(probeIDs), Result: modelsRefreshResultPtr(job.result)}
	if len(probeIDs) == 0 {
		s.ports.refreshJobs.mu.RLock()
		if current := s.ports.refreshJobs.byProvider[name]; current != nil {
			status := current.statusSnapshot()
			if status.State == "running" || status.State == "retrying" {
				s.ports.refreshJobs.mu.RUnlock()
				return current.Result(), nil, nil
			}
		}
		s.ports.refreshJobs.mu.RUnlock()

		kept := make([]string, 0, len(cached)+len(riders))
		matrix := map[string]runtimewire.ModelProtocols{}
		for _, id := range cached {
			kept = append(kept, id)
			if runtime.StoredModelCaps != nil {
				if stored, ok := runtime.StoredModelCaps(id); ok {
					matrix[id] = stored
				}
			}
			if liveList {
				record := upstream[id]
				record.Callable = true
				record.Dropped = false
				record.Pending = false
				upstream[id] = record
			}
		}
		for _, id := range riders {
			kept = append(kept, id)
			if runtime.StoredModelCaps != nil {
				if stored, ok := runtime.StoredModelCaps(id); ok {
					matrix[id] = stored
				}
			}
		}
		sort.Strings(kept)
		result.Probing = false
		result.Kept = dedupeSorted(kept)
		result.Added, result.Removed = diffIDs(existing, result.Kept)
		normalizeModelsRefreshResult(&result)
		if !sameIDs(existing, result.Kept) {
			warning, err := s.writeProviderModelsAndReload(ctx, name, provCfg, result.Kept)
			if err != nil {
				return result, nil, err
			}
			if warning != "" {
				result.Warning = joinWarning(result.Warning, "reload applied with warning: "+warning)
			}
			result.ConfigUpdated = true
			if len(matrix) > 0 && s.ports.ModelCapsReplace != nil {
				if !s.ports.ModelCapsReplace(name, runtime.Fingerprint, matrix) {
					return result, nil, NewHTTPError(http.StatusConflict, "provider changed during model refresh; retry")
				}
			}
		}
		if liveList && s.ports.ModelUpstreamReplace != nil && !s.ports.ModelUpstreamReplace(name, runtime.Fingerprint, upstream) {
			return result, nil, NewHTTPError(http.StatusConflict, "provider changed during model refresh; retry")
		}
		s.ports.refreshJobs.mu.Lock()
		if current := s.ports.refreshJobs.byProvider[name]; current != nil {
			status := current.statusSnapshot()
			if status.State == "running" || status.State == "retrying" {
				s.ports.refreshJobs.mu.Unlock()
				return current.Result(), nil, nil
			}
		}
		now := time.Now()
		job.result = result
		job.status = ModelsRefreshStatus{State: "done", StartedAt: now, FinishedAt: &now, Total: 0, Result: modelsRefreshResultPtr(result)}
		s.ports.refreshJobs.byProvider[name] = job
		s.ports.refreshJobs.mu.Unlock()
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

var fetchErrorStatus = regexp.MustCompile(`HTTP \d{3}`)

// loggableFetchError cuts a FetchModels error after its HTTP status: what
// follows is an excerpt of the upstream response body, which must not reach
// the log (the requesting admin still sees it in the result's warning).
func loggableFetchError(err error) string {
	text := err.Error()
	if loc := fetchErrorStatus.FindStringIndex(text); loc != nil {
		return text[:loc[1]]
	}
	return text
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
	if isNonMatrixProtocol(j.expected) {
		hint := provider.ProtocolHint(j.expected.Provider, "")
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
	finalDrops := map[string]bool{}
	probedKept := 0
	allDropped := len(j.folds) > 0
	for _, id := range j.probeIDs {
		fold, ok := j.folds[id]
		if !ok {
			allDropped = false
			continue
		}
		mp := fold.Matrix()
		keep := fold.Keep()
		if !keep {
			dropped = append(dropped, ModelsRefreshDrop{Model: id, Reason: probe.LegsSummary(j.legResults(id))})
		} else {
			allDropped = false
		}
		// A drop that repeats the ledger's recorded drop is final. The
		// transient leg it may still carry already had the retry chain on the
		// first drop and this recheck; probing it again cannot tell a
		// deterministic failure from a blip, and recording it pending is what
		// put the model back into every default refresh.
		finalDrop := j.recordedDropped[id] && !keep
		if finalDrop {
			finalDrops[id] = true
		}
		switch {
		case existingSet[id] && keep:
			kept = append(kept, id)
			matrix[id] = mp
			probedKept++
		case !existingSet[id] && fold.Callable():
			kept = append(kept, id)
			matrix[id] = mp
			probedKept++
		case !existingSet[id] && keep:
			pending = append(pending, id)
		}
		record := j.upstream[id]
		record.Callable = fold.Callable()
		record.Dropped = !keep
		// fold.Pending covers the decisions probe leg too (not only the matrix).
		record.Pending = fold.Pending() && !finalDrop
		j.upstream[id] = record
	}
	j.finalDrops = finalDrops
	j.healthy = probedKept > 0 || len(j.cached) > 0
	if allDropped && len(j.probeIDs) > 0 && len(j.cached) == 0 {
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
	for _, id := range j.cached {
		kept = append(kept, id)
		if j.runtime.StoredModelCaps != nil {
			if stored, ok := j.runtime.StoredModelCaps(id); ok {
				matrix[id] = stored
			}
		}
		if j.liveList {
			record := j.upstream[id]
			record.Callable = true
			record.Dropped = false
			record.Pending = false
			j.upstream[id] = record
		}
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

// isNonMatrixProtocol reports whether prov uses a protocol hint outside the
// 3-leg chat/anthropic/responses matrix (e.g. typesafe → decisions).
func isNonMatrixProtocol(prov configdomain.Provider) bool {
	hint := provider.ProtocolHint(prov.Provider, "")
	return hint != "" && hint != "openai" && hint != "anthropic" && hint != "responses"
}

// hasCachedCallableVerdict reports whether id carries a complete,
// proven-callable cached verdict under the captured provider fingerprint.
func hasCachedCallableVerdict(nonMatrix bool, runtime ModelRefreshRuntime, id string) bool {
	if runtime.StoredModelCaps == nil {
		return false
	}
	mp, ok := runtime.StoredModelCaps(id)
	if !ok {
		return false
	}
	up, hasUp := runtime.Upstream[id]
	return mp.CachedCallable(nonMatrix, up, hasUp)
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

// retryIDs lists the models a retry round re-probes: those with a leg still
// probe-pending, minus the drops that repeated their recorded drop.
func (j *modelsRefreshJob) retryIDs() []string {
	j.mu.RLock()
	defer j.mu.RUnlock()
	ids := []string{}
	for _, id := range j.probeIDs {
		if j.finalDrops[id] {
			continue
		}
		if fold, ok := j.folds[id]; ok && fold.Pending() {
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
