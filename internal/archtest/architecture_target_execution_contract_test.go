package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// TestTargetExecutionArchitecture protects the next layer below targetexec.Plan:
// targetexec.Attempt is a deliberately small data contract, the executor has no
// composition-root escape hatch, and pool resolution reaches health only
// through resolverState.
func TestTargetExecutionArchitecture(t *testing.T) {
	forwardPackage, _ := parseGoPackage(t, "internal/forward")

	t.Run("targetexec Attempt has only its five execution contract fields", func(t *testing.T) {
		f, _ := parseGoFile(t, "internal/targetexec/attempt.go")
		fields := namedStructFields(t, f, "Attempt")
		want := map[string]bool{
			"runtime": true, "plan": true, "exchange": true, "scope": true, "policy": true,
		}
		if len(fields) != len(want) {
			t.Errorf("targetexec.Attempt fields = %v, want exactly %v", sortedFieldNames(fields), sortedBoolNames(want))
		}
		for name := range fields {
			if !want[name] {
				t.Errorf("targetexec.Attempt must not retain %q outside its five-field contract", name)
			}
		}
		for name := range want {
			if _, ok := fields[name]; !ok {
				t.Errorf("targetexec.Attempt missing required contract field %q", name)
			}
		}
		for name, typ := range fields {
			if typeContainsIdent(typ, "any") {
				t.Errorf("targetexec.Attempt.%s must remain strongly typed", name)
			}
		}
	})

	t.Run("attempt groups keep exact fields and no owner duplication", func(t *testing.T) {
		f, _ := parseGoFile(t, "internal/targetexec/attempt.go")
		contracts := []struct {
			name      string
			want      map[string]bool
			forbidden map[string]bool
		}{
			{
				name: "Runtime",
				want: map[string]bool{"Scheduling": true, "Generation": true},
				forbidden: map[string]bool{
					"Proxy": true, "Config": true, "any": true,
					"RuntimeSnapshot": true, "targetPlan": true,
				},
			},
			{
				name: "Exchange",
				want: map[string]bool{"Request": true, "Writer": true, "Body": true},
				forbidden: map[string]bool{
					"Proxy": true, "Config": true, "Store": true, "any": true,
					"RuntimeSnapshot": true, "targetPlan": true,
				},
			},
			{
				name: "Scope",
				want: map[string]bool{
					"CalledModel": true, "Agent": true, "Log": true,
					"ResponseContext": true, "ResponsesHistory": true, "ResponsesSession": true,
				},
				// ResponsesHistory is intentionally []any because it carries
				// protocol JSON; the group still cannot regain root owners.
				forbidden: map[string]bool{
					"Proxy": true, "Config": true, "Store": true,
					"RuntimeSnapshot": true, "targetPlan": true,
				},
			},
			{
				name: "Policy",
				want: map[string]bool{"Force": true, "LastTarget": true, "ContextRetry": true},
				forbidden: map[string]bool{
					"Proxy": true, "Config": true, "Store": true, "any": true,
					"RuntimeSnapshot": true, "targetPlan": true,
				},
			},
		}
		for _, contract := range contracts {
			if got := structContractViolations(namedStructFields(t, f, contract.name), contract.want, contract.forbidden); len(got) != 0 {
				t.Errorf("%s contract violations: %v", contract.name, got)
			}
		}
	})
	t.Run("only targetexec NewAttempt may construct Attempt", func(t *testing.T) {
		factoryCount := 0
		literalSites := []string{}
		paths := productionGoFilesIn(t, "internal/targetexec")
		for _, path := range paths {
			f, fset := parseGoFile(t, path)
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				if fn.Name.Name == "NewAttempt" {
					factoryCount++
				}
				for _, site := range compositeLiteralSites(fn.Body, "Attempt") {
					if fn.Name.Name != "NewAttempt" {
						literalSites = append(literalSites, describe(fset, site, fn.Name.Name+" constructs targetexec.Attempt"))
					}
				}
			}
		}
		if factoryCount != 1 {
			t.Errorf("targetexec.NewAttempt declarations = %d, want exactly 1", factoryCount)
		}
		if len(literalSites) != 0 {
			t.Errorf("targetexec.Attempt composite literals must be confined to targetexec.NewAttempt: %v", literalSites)
		}
		constructorCalls := importedFunctionReferenceSitesAcrossProduction(
			t,
			"model-proxy/internal/targetexec",
			"NewAttempt",
		)
		if len(constructorCalls) != 1 ||
			constructorCalls[0].file != "internal/forward/attempt.go" || constructorCalls[0].function != "newTargetAttempt" {
			t.Errorf("targetexec.NewAttempt production reference sites = %v, want only forward/attempt.go:newTargetAttempt direct call", constructorCalls)
		}
		if sites := packageLocalFunctionCallSites(t, "internal/targetexec", "NewAttempt"); len(sites) != 0 {
			t.Errorf("targetexec package-local NewAttempt calls = %v, want none outside the forward factory", sites)
		}
		serveOnce := namedMethod(t, forwardPackage, "pipeline", "serveOnce")
		if !assignedFactoryValueExecuted(serveOnce.Body, "newTargetAttempt", "targetExecutor", "Execute") {
			t.Error("pipeline.serveOnce must pass the attempt assigned from newTargetAttempt to targetexec.Executor.Execute")
		}
		if !executorRuntimeBoundToAttempt(serveOnce.Body, "targetExecutor", "Execute") {
			t.Error("pipeline.serveOnce must bind targetExecutor to the exact attempt.Runtime generation")
		}
	})

	t.Run("targetexec Executor owns IO without root scheduling reload or Web access", func(t *testing.T) {
		f, fset := parseGoFile(t, "internal/targetexec/executor.go")
		executorFields := namedStructFields(t, f, "Executor")
		wantFields := map[string]bool{
			"Client": true, "State": true, "Effects": true, "Responses": true,
		}
		if got := structContractViolations(executorFields, wantFields, map[string]bool{
			"Proxy": true, "RuntimeSnapshot": true, "targetPlan": true, "any": true,
		}); len(got) != 0 {
			t.Errorf("targetexec.Executor contract violations: %v", got)
		}
		execute := namedMethod(t, f, "Executor", "Execute")
		if functionSignatureContainsIdent(execute, "Proxy") {
			t.Error("targetexec.Executor.Execute must not receive *Proxy")
		}
		forbidden := map[string]bool{
			"schedule": true, "reload": true, "SnapshotRuntime": true,
			"NewWebServer": true, "serveHTTPUntilShutdown": true,
			"contextOverflowRetry": true,
		}
		if got := forbiddenCallSites(f, fset, forbidden, nil); len(got) != 0 {
			t.Errorf("internal/targetexec/executor.go crossed orchestration boundary: %v", got)
		}
		forbiddenTypes := map[string]bool{
			"Proxy": true, "proxyLifecycle": true,
			"RuntimeSnapshot": true, "targetPlan": true,
		}
		if got := forbiddenIdentifierSites(f, fset, forbiddenTypes); len(got) != 0 {
			t.Errorf("internal/targetexec/executor.go retained forbidden owner/orchestration types: %v", got)
		}
		allowedImports := cloneBoolMap(internalRepositoryImportPolicy()["model-proxy/internal/targetexec"])
		delete(allowedImports, "model-proxy/internal/provider") // executor.go must not build providers directly.
		if got := unexpectedRepositoryImports(f, allowedImports); len(got) != 0 {
			t.Errorf("internal/targetexec/executor.go imports outside its execution leaves: %v", got)
		}

		adapter, adapterSet := parseGoFile(t, "internal/forward/plan.go")
		factory := namedMethod(t, adapter, "pipeline", "targetExecutor")
		adapterForbidden := map[string]bool{
			"Do": true, "ConvertResponse": true,
			"ConvertSSE": true, "flushCopy": true, "contextOverflowRetry": true,
		}
		if got := forbiddenCallSites(factory.Body, adapterSet, adapterForbidden, nil); len(got) != 0 {
			t.Errorf("targetExecutor factory contains execution/orchestration logic: %v", got)
		}
	})

	t.Run("resolver depends on ResolverState instead of Proxy", func(t *testing.T) {
		// The resolver struct and its narrow state port now live in
		// internal/routing; the root file only aliases them.
		f, _ := parseGoFile(t, "internal/routing/resolver.go")
		fields := namedStructFields(t, f, "Resolver")
		if got := simpleTypeName(fields["state"]); got != "ResolverState" {
			t.Errorf("Resolver.state type = %q, want ResolverState", got)
		}
		for name, typ := range fields {
			if typeContainsIdent(typ, "Proxy") {
				t.Errorf("Resolver.%s retains forbidden Proxy dependency", name)
			}
		}
		factory := namedFunction(t, f, "NewResolver")
		if functionSignatureContainsIdent(factory, "Proxy") {
			t.Error("NewResolver must receive ResolverState, not *Proxy")
		}

		countGenerationBoundResolvers := func(node ast.Node, factory string) (calls, bound int) {
			t.Helper()
			ast.Inspect(node, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || callableName(call.Fun) != factory {
					return true
				}
				calls++
				if len(call.Args) == 0 {
					return true
				}
				if selector, ok := call.Args[len(call.Args)-1].(*ast.SelectorExpr); ok &&
					selector.Sel.Name == "Generation" {
					bound++
				}
				return true
			})
			return calls, bound
		}
		decisions, _ := parseGoFile(t, "internal/forward/decisions.go")
		if calls, bound := countGenerationBoundResolvers(decisions, "NewResolver"); calls != 1 || bound != calls {
			t.Errorf("Decisions resolver call must bind runtime generation: calls=%d bound=%d", calls, bound)
		}
	})
}

// TestCommittedPublishesRequestCountLast pins the order in which the commit
// effect writes its counters: every per-commit sample (first-byte
// latency/TTFT, duration, generation — in the metrics store and in the agent
// sink) is written before the request counts, and the target's Requests in
// the metrics store is the last counter write. The counters are individually
// atomic, not jointly, and a Content-Length answer reaches its client before
// the post-copy effect runs — so this order is what makes "wait for Requests"
// (awaitCommitMetrics) a sound readiness signal for the rest of the same
// commit. With Requests published first, a reader scheduled between it and
// AddDuration saw a request with no duration (CI 46311116241; pitfalls #34).
func TestCommittedPublishesRequestCountLast(t *testing.T) {
	// Synthetic positive/negative controls for the guard itself.
	parse := func(src string) (*ast.File, *token.FileSet) {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "synthetic.go", "package main\n"+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f, fset
	}
	const samples = `effects.proxy.metrics.Inc("attempts", "ok", counters.EvAttemptOK)
	effects.proxy.metrics.AddLatency(target.Provider, target.Model, up, ttft)
	effects.proxy.metrics.AddDuration(target.Provider, target.Model, total)
	effects.proxy.metrics.AddGeneration(target.Provider, target.Model, gen)`
	const agentSamples = `effects.proxy.agents.AddLatency(agent, target.Provider, target.Model, up, ttft)
	effects.proxy.agents.AddDuration(agent, target.Provider, target.Model, total)
	effects.proxy.agents.AddGeneration(agent, target.Provider, target.Model, gen)`
	const agentCount = `effects.proxy.agents.IncRequests(agent, target.Provider, target.Model)`
	const targetCount = `effects.proxy.metrics.Inc(target.Provider, target.Model, counters.EvRequests)`
	for _, tc := range []struct {
		name string
		body string
		want []string
	}{
		{
			name: "samples, agent count, target count last",
			body: samples + "\n" + agentSamples + "\n" + agentCount + "\n" + targetCount,
		},
		{
			name: "request counts published first",
			body: targetCount + "\n" + agentCount + "\n" + samples + "\n" + agentSamples,
			want: []string{"effects.proxy.agents.IncRequests", "effects.proxy.metrics.Inc(counters.EvRequests)"},
		},
		{
			name: "target count before the agent sink's samples",
			body: samples + "\n" + targetCount + "\n" + agentSamples + "\n" + agentCount,
			want: []string{"effects.proxy.metrics.Inc(counters.EvRequests)"},
		},
		{
			name: "a sample write is missing",
			body: "effects.proxy.metrics.Inc(\"attempts\", \"ok\", counters.EvAttemptOK)\n" +
				"effects.proxy.metrics.AddLatency(target.Provider, target.Model, up, ttft)\n" +
				"effects.proxy.metrics.AddDuration(target.Provider, target.Model, total)\n" +
				agentSamples + "\n" + agentCount + "\n" + targetCount,
			want: []string{"effects.proxy.metrics.AddGeneration calls = 0, want exactly 1"},
		},
		{
			name: "a count write is duplicated",
			body: samples + "\n" + agentSamples + "\n" + agentCount + "\n" + agentCount + "\n" + targetCount,
			want: []string{"effects.proxy.agents.IncRequests calls = 2, want exactly 1"},
		},
	} {
		f, fset := parse("type effects struct{}\nfunc (effects) Committed() {\n" + tc.body + "\n}")
		fn := namedMethod(t, f, "effects", "Committed")
		got := committedCounterOrderViolations(fset, fn)
		if len(got) != len(tc.want) {
			t.Errorf("%s: violations = %v, want %v", tc.name, got, tc.want)
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], tc.want[i]) {
				t.Errorf("%s: violations[%d] = %q, want it to mention %q", tc.name, i, got[i], tc.want[i])
			}
		}
	}

	f, fset := parseGoFile(t, "internal/app/target_pipeline.go")
	fn := namedMethod(t, f, "targetExecutionEffects", "Committed")
	if got := committedCounterOrderViolations(fset, fn); len(got) != 0 {
		t.Errorf("targetExecutionEffects.Committed must publish the request counts after every sample of the same commit (awaitCommitMetrics polls the target's Requests; pitfalls #34): %s", strings.Join(got, "; "))
	}
}

// committedCounterOrderViolations reports how a Committed effect breaks the
// publish order: the sample writes (any order among themselves) precede the
// agent sink's request count, which precedes the target's Requests in the
// metrics store. Each watched call must appear exactly once.
func committedCounterOrderViolations(fset *token.FileSet, fn *ast.FuncDecl) []string {
	const (
		metricsRequests = "effects.proxy.metrics.Inc(counters.EvRequests)"
		agentRequests   = "effects.proxy.agents.IncRequests"
	)
	positions := map[string][]token.Pos{}
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		path := expressionPath(call.Fun)
		if path == "effects.proxy.metrics.Inc" && len(call.Args) == 3 && expressionPath(call.Args[2]) == "counters.EvRequests" {
			path = metricsRequests
		}
		positions[path] = append(positions[path], call.Pos())
		return true
	})

	var violations []string
	latest := token.Pos(0)
	for _, tier := range [][]string{
		{
			"effects.proxy.metrics.AddLatency",
			"effects.proxy.metrics.AddDuration",
			"effects.proxy.metrics.AddGeneration",
			"effects.proxy.agents.AddLatency",
			"effects.proxy.agents.AddDuration",
			"effects.proxy.agents.AddGeneration",
		},
		{agentRequests},
		{metricsRequests},
	} {
		// tierLatest carries the latest accepted write into the next tier; a
		// violation never lowers it.
		tierLatest := latest
		for _, path := range tier {
			switch len(positions[path]) {
			case 0:
				violations = append(violations, fmt.Sprintf("%s calls = 0, want exactly 1", path))
			case 1:
				at := positions[path][0]
				if at < latest {
					violations = append(violations, fmt.Sprintf("%s at %s precedes a write that must be published before it", path, fset.Position(at)))
				} else if at > tierLatest {
					tierLatest = at
				}
			default:
				violations = append(violations, fmt.Sprintf("%s calls = %d, want exactly 1", path, len(positions[path])))
			}
		}
		latest = tierLatest
	}
	return violations
}

// TestServeOnceClosesEveryAbandonedChain pins that each exit by which
// serveOnce stops a failover chain on a dead caller context hands the chain
// to noteAbandonedChain — the loop-top guard (the context died between the
// last leg and the next hop) and the executor's OutcomeClientGone. Both are
// `res.clientGone = true` followed by a break; the closing line is what keeps
// serve.log from ending an answered-nowhere chain at "trying next" (the
// 2026-11-30 daily check found three). Within one pass the loop-top window is
// microseconds wide and cannot be driven from outside, so the two call sites
// are pinned here; across passes the caller can leave between a failed pass
// and the next one's scheduling, which is how internal/forward's
// failover_abandoned_multipass_test.go reaches the guard in behavior.
func TestServeOnceClosesEveryAbandonedChain(t *testing.T) {
	// clientGoneExitsWithoutClosingLine reports every `res.clientGone = true`
	// statement that is not immediately followed by a noteAbandonedChain call.
	clientGoneExitsWithoutClosingLine := func(fset *token.FileSet, fn *ast.FuncDecl) (violations []string, exits int) {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			block, ok := n.(*ast.BlockStmt)
			if !ok {
				return true
			}
			for i, stmt := range block.List {
				assign, ok := stmt.(*ast.AssignStmt)
				if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
					continue
				}
				lhs, isSel := assign.Lhs[0].(*ast.SelectorExpr)
				rhs, isTrue := assign.Rhs[0].(*ast.Ident)
				if !isSel || lhs.Sel.Name != "clientGone" || !isTrue || rhs.Name != "true" {
					continue
				}
				exits++
				if i+1 < len(block.List) {
					if expr, ok := block.List[i+1].(*ast.ExprStmt); ok {
						if call, ok := expr.X.(*ast.CallExpr); ok {
							if fun, ok := call.Fun.(*ast.Ident); ok && fun.Name == "noteAbandonedChain" {
								continue
							}
						}
					}
				}
				violations = append(violations, fmt.Sprintf("res.clientGone = true at %s is not followed by noteAbandonedChain", fset.Position(assign.Pos())))
			}
			return true
		})
		return violations, exits
	}
	parse := func(src string) (*ast.File, *token.FileSet) {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "synthetic.go", "package main\n"+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f, fset
	}
	const guardExit = `if r.Context().Err() != nil {
			res.clientGone = true
			noteAbandonedChain(proto, exposed, failedHops, r.Context(), false)
			break
		}`
	const executorExit = `if result.Outcome == targetexec.OutcomeClientGone {
			res.clientGone = true
			noteAbandonedChain(proto, exposed, failedHops, r.Context(), true)
			break
		}`
	for _, tc := range []struct {
		name  string
		body  string
		want  []string
		wantN int
	}{
		{name: "both exits close the chain", body: guardExit + "\n" + executorExit, wantN: 2},
		{
			name: "the loop-top guard exits silently",
			body: `if r.Context().Err() != nil {
			res.clientGone = true
			break
		}` + "\n" + executorExit,
			want:  []string{"res.clientGone = true at synthetic.go:5:4 is not followed by noteAbandonedChain"},
			wantN: 2,
		},
		{
			name:  "the executor exit closes silently",
			body:  guardExit + "\nif result.Outcome == targetexec.OutcomeClientGone {\n\t\t\tres.clientGone = true\n\t\t\tbreak\n\t\t}",
			want:  []string{"res.clientGone = true at synthetic.go:10:4 is not followed by noteAbandonedChain"},
			wantN: 2,
		},
	} {
		f, fset := parse("type pipeline struct{}\nfunc (pipeline) serveOnce() {\n" + tc.body + "\n}")
		fn := namedMethod(t, f, "pipeline", "serveOnce")
		got, exits := clientGoneExitsWithoutClosingLine(fset, fn)
		if strings.Join(got, "\n") != strings.Join(tc.want, "\n") || exits != tc.wantN {
			t.Errorf("%s: violations/exits = %q/%d, want %q/%d", tc.name, got, exits, tc.want, tc.wantN)
		}
	}

	f, fset := parseGoFile(t, "internal/forward/forward.go")
	fn := namedMethod(t, f, "pipeline", "serveOnce")
	got, exits := clientGoneExitsWithoutClosingLine(fset, fn)
	if len(got) != 0 {
		t.Errorf("serveOnce exits a dead-context chain without its closing line: %v", got)
	}
	if exits != 2 {
		t.Errorf("serveOnce `res.clientGone = true` exits = %d, want exactly 2 (loop-top guard + executor outcome)", exits)
	}
}
