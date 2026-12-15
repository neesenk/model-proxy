package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"model-proxy/internal/catalog"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/probe"
	"model-proxy/internal/provider"
	"model-proxy/internal/routing"
	"model-proxy/internal/upstreamproxy"
	"model-proxy/internal/webauth"
)

// diag.go — the Web admin diagnostics commands: the daemon twins of
// `model-proxy replay <id> --to <provider>`, `model-proxy test <model>` and
// `model-proxy models pull`. CLI parity is deliberate: the replay guard rules
// (shadow record, non-/v1/ path, missing/truncated body) mirror
// internal/cli/diag/replay.go's DoReplay.

// replayBodyCap bounds the response body returned to the UI (the CLI streams
// unbounded to stdout; a browser page must not). SSE responses count too.
const replayBodyCap = 4 << 20

// Replay re-sends one logged request to the proxy's own forward endpoint with
// a one-shot x-mp-force-provider pin. The loopback HTTP call mirrors the CLI
// exactly (including its behavior under web.auth.api_keys_file: the forward
// surface may then answer 401, which is reported as the exchange status, not
// hidden).
func (s *AdminService) Replay(ctx context.Context, id, providerName string) (ReplayResult, error) {
	if id == "" {
		return ReplayResult{}, NewHTTPError(http.StatusBadRequest, "request id is required")
	}
	if providerName == "" {
		return ReplayResult{}, NewHTTPError(http.StatusBadRequest, "provider is required")
	}
	queries := s.RequestLogQueries()
	if queries == nil {
		return ReplayResult{}, NewHTTPError(http.StatusBadRequest,
			"request_log is disabled — nothing to replay")
	}
	records, err := queries.Detail(id, "")
	if err != nil {
		return ReplayResult{}, err
	}
	if len(records) == 0 {
		return ReplayResult{}, NewHTTPError(http.StatusNotFound,
			"no request log record for id "+id)
	}
	rec := records[0]
	for _, r := range records {
		if !r.AttemptOnly {
			rec = r
			break
		}
	}
	// The guards below mirror the CLI's DoReplay one-to-one.
	if !strings.HasPrefix(rec.Path, "/v1/") {
		return ReplayResult{}, NewHTTPError(http.StatusBadRequest,
			fmt.Sprintf("record %s path %q is not under /v1/ — cannot replay", id, rec.Path))
	}
	if rec.RequestBody == "" {
		return ReplayResult{}, NewHTTPError(http.StatusBadRequest,
			"record "+id+" has no captured request body")
	}
	if rec.RequestBodyTruncated() {
		return ReplayResult{}, NewHTTPError(http.StatusBadRequest,
			"record "+id+" request body was truncated at request_log.max_body_bytes — replay would send an incomplete request; raise max_body_bytes and recapture")
	}
	cfg := s.ports.Config()
	if cfg == nil {
		return ReplayResult{}, NewHTTPError(http.StatusServiceUnavailable, "no config generation")
	}
	if _, ok := cfg.Providers[providerName]; !ok {
		return ReplayResult{}, NewHTTPError(http.StatusBadRequest,
			fmt.Sprintf("unknown provider %q — available: %s", providerName, cfg.ProviderNames()))
	}
	path := rec.Path
	if path == "" {
		path = "/v1/responses"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+cfg.Listen+path, bytes.NewReader([]byte(rec.RequestBody)))
	if err != nil {
		return ReplayResult{}, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-mp-force-provider", providerName)
	// Same sticky opt-out as the CLI replay: forced traffic must not rebind the
	// route's anonymous sticky key to the replay target for the dwell window.
	req.Header.Set("x-mp-sticky", "off")
	// The loopback POST enters through the forward surface: when api keys are
	// configured (non-loopback deployments) it must carry one, or the exchange
	// would report a 401 instead of the replayed answer.
	if key := webauth.FirstToken(cfg.Web.Auth.APIKeysFile); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{Timeout: cfg.Scheduling.Timeout()}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return ReplayResult{}, fmt.Errorf("replay request failed: %w", err)
	}
	defer resp.Body.Close()
	// Cap + 1 byte decides truncation without buffering the whole stream.
	limited, err := io.ReadAll(io.LimitReader(resp.Body, replayBodyCap+1))
	if err != nil {
		return ReplayResult{}, fmt.Errorf("read replay response: %w", err)
	}
	truncated := len(limited) > replayBodyCap
	if truncated {
		limited = limited[:replayBodyCap]
	}
	return ReplayResult{
		Status:    resp.StatusCode,
		Body:      string(limited),
		Truncated: truncated,
		LatencyMs: time.Since(start).Milliseconds(),
	}, nil
}

// TestRoute probes every route target of one exposed model once, in
// scheduling (priority) order — the daemon twin of `model-proxy test
// <model>`. Config and provider implementations are captured once from
// ProbeRuntime (single RuntimeSnapshot per request), and each target uses
// upstreamproxy.ProviderTransport(provCfg.ProxyURL). Per-target failures are
// data (ok:false + reason), never aborts. A target the operator disabled is
// out of rotation and is never probed: it comes back as a skipped data row.
func (s *AdminService) TestRoute(ctx context.Context, model string) (RouteTestResult, error) {
	if model == "" {
		return RouteTestResult{}, NewHTTPError(http.StatusBadRequest, "model is required")
	}
	cfg, providers := s.ports.ProbeRuntime()
	if cfg == nil {
		return RouteTestResult{}, NewHTTPError(http.StatusServiceUnavailable, "no config generation")
	}
	targets, ok := routing.RouteTable(cfg)[model]
	if !ok || len(targets) == 0 {
		return RouteTestResult{}, NewHTTPError(http.StatusNotFound,
			fmt.Sprintf("no route for model %q — available routes: %s", model, cfg.RouteNames()))
	}
	sorted := append([]configdomain.RouteTarget(nil), targets...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Priority < sorted[j].Priority })
	// One projection of the operator override for the whole run: a target
	// disabled mid-run is still skipped, one re-enabled mid-run waits for the
	// next test — never a probe decided target by target against fresh reads.
	disabled := s.disabledModelOverrides()

	result := RouteTestResult{Model: model, Results: []RouteTestTarget{}}
	timeout := cfg.Scheduling.Timeout()
	for _, target := range sorted {
		entry := RouteTestTarget{Provider: target.Provider, Model: target.Model}
		if targetOperatorDisabled(disabled, target.Provider, target.Model) {
			entry.Skipped = true
			entry.Reason = "operator disabled — not probed"
			result.Results = append(result.Results, entry)
			continue
		}
		provCfg, ok := cfg.Providers[target.Provider]
		if !ok {
			entry.Reason = "provider not in config"
			result.Results = append(result.Results, entry)
			continue
		}
		impl := resolveProbeImplFromSnapshot(providers, target.Provider)
		if impl == nil {
			entry.Reason = "provider not available (not logged in?)"
			result.Results = append(result.Results, entry)
			continue
		}
		client := &http.Client{Timeout: timeout, Transport: upstreamproxy.ProviderTransport(provCfg.ProxyURL)}
		r := probe.Exchange(ctx, client, provCfg, impl, target.Model)
		entry.OK = r.OK
		entry.HTTPStatus = r.Status
		entry.Reason = r.Reason
		entry.LatencyMs = r.Latency.Milliseconds()
		result.Results = append(result.Results, entry)
	}
	return result, nil
}

// resolveProbeImplFromSnapshot resolves either a direct provider or the first
// pooled virtual ("name#<accountID>") from one captured snapshot map.
func resolveProbeImplFromSnapshot(providers map[string]provider.Provider, name string) provider.Provider {
	if impl := providers[name]; impl != nil {
		return impl
	}
	prefix := name + "#"
	var bestKey string
	for k, impl := range providers {
		if impl != nil && strings.HasPrefix(k, prefix) && (bestKey == "" || k < bestKey) {
			bestKey = k
		}
	}
	if bestKey != "" {
		return providers[bestKey]
	}
	return nil
}

// PullModelsCatalog force-refreshes the models.dev metadata cache — the
// daemon twin of `model-proxy models pull`. The refreshed cache is consumed
// by the next reload/takeover; the runtime is not reloaded here.
func (s *AdminService) PullModelsCatalog(_ context.Context) (ModelsCatalogPull, error) {
	options := configdomain.ModelsCatalogRefreshOptions(s.homeDir())
	options.Force = true
	options.Warnings = logx.WarnWriter()
	cat, err := catalog.EnsureFresh(options)
	if err != nil {
		return ModelsCatalogPull{}, err
	}
	return ModelsCatalogPull{Status: "refreshed", Count: cat.Count(), ETag: cat.ETag()}, nil
}
