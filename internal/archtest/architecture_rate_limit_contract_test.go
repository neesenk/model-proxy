package archtest

import (
	"go/ast"
	"strings"
	"testing"
)

// TestRateLimitPolicyArchitecture keeps upstream-failure classification and
// horizon policy leaf-owned, behind ONE entry: every path that calls an
// upstream (the executor, BufferedLeg, the decisions selector leg, the guard
// adjudication exchange and model-protocol probes) reads a failed answer through
// targetexec.ClassifyFailure — the vendor's translator first, then the rules
// that name no vendor — and nowhere else. The composition root (internal/app,
// the forward pipeline in internal/forward, plus the thin root package) may
// only adapt the precomputed decision to runtime state — the duplicate ban
// must cover internal/app and internal/forward, where the request path lives
// today.
func TestRateLimitPolicyArchitecture(t *testing.T) {
	forbiddenRoot := map[string]bool{
		"classify429": true, "parseResetHint": true, "hintDuration": true,
		"hasTimeHint": true, "parseTimedRateLimit": true,
		// The classification entry and its policy half: a composition root
		// that reads an upstream answer itself is a second classification.
		"ClassifyFailure": true, "DecideRateLimit": true, "commonFailure": true,
	}
	for _, dir := range []string{".", "internal/app", "internal/forward"} {
		for _, path := range productionGoFilesIn(t, dir) {
			file, fileSet := parseGoFile(t, path)
			for _, declaration := range file.Decls {
				function, ok := declaration.(*ast.FuncDecl)
				if ok && forbiddenRoot[function.Name.Name] {
					t.Errorf("composition-root policy duplicate %s at %s", function.Name.Name, describe(fileSet, function, "function"))
				}
			}
		}
	}

	// The entry and its two halves are each declared once, in the leaf.
	for _, name := range []string{"ClassifyFailure", "DecideRateLimit", "commonFailure"} {
		if got := declarationCountIn(t, "internal/targetexec", name); got != 1 {
			t.Errorf("internal/targetexec must declare exactly one %s, got %d", name, got)
		}
	}
	// The retired status-keyed entries stay retired.
	for _, name := range []string{"ParseRateLimit", "ParseRateLimitFor", "ParseQuotaDenied", "parseConcurrencyLimit"} {
		if got := declarationCountIn(t, "internal/targetexec", name); got != 0 {
			t.Errorf("internal/targetexec declares the retired %s (%d): a failed answer is classified through ClassifyFailure", name, got)
		}
	}

	// Inside the leaf the entry is called exactly once per upstream answer.
	// The executor classifies every answer with a body (the vantage point —
	// how many other requests the account was running — rides into the
	// decision) and decides a rate limit exactly once; BufferedLeg classifies
	// for the one policy it owns (the unsupported-parameter strip) and leaves
	// every other effect to its caller. Neither consults the common rules
	// around the vendor's translator.
	for _, owner := range []struct{ path, receiver, method string }{
		{"internal/targetexec/executor.go", "Executor", "Execute"},
		{"internal/targetexec/buffered_leg.go", "BufferedLeg", "Do"},
	} {
		body := namedMethod(t, mustParseFile(t, owner.path), owner.receiver, owner.method).Body
		if got := namedCallCountInNode(body, "ClassifyFailure"); got != 1 {
			t.Errorf("%s %s.%s ClassifyFailure calls = %d, want 1", owner.path, owner.receiver, owner.method, got)
		}
		if got := namedCallCountInNode(body, "commonFailure"); got != 0 {
			t.Errorf("%s %s.%s commonFailure calls = %d, want 0 (the vendor's translator is asked first)", owner.path, owner.receiver, owner.method, got)
		}
		wantDecisions := map[string]int{"internal/targetexec/executor.go": 1, "internal/targetexec/buffered_leg.go": 0}[owner.path]
		if got := namedCallCountInNode(body, "DecideRateLimit"); got != wantDecisions {
			t.Errorf("%s %s.%s DecideRateLimit calls = %d, want %d", owner.path, owner.receiver, owner.method, got, wantDecisions)
		}
	}

	// The two seams that call an upstream without the executor — the
	// decisions selector leg and the guard adjudication exchange — classify
	// and decide through the same entry, exactly once each.
	for _, seam := range []string{"internal/forward/decisions.go", "internal/app/model_call.go"} {
		file, fileSet := parseGoFile(t, seam)
		for _, entry := range []struct {
			name string
			want int
		}{{"ClassifyFailure", 1}, {"DecideRateLimit", 1}, {"commonFailure", 0}} {
			calls := importedFunctionCallSites(file, fileSet, seam, "model-proxy/internal/targetexec", entry.name)
			if len(calls) != entry.want {
				t.Errorf("%s %s call sites = %v, want exactly %d", seam, entry.name, calls, entry.want)
			}
		}
	}
	// And the decisions/guard seams plus model probes are the only callers
	// outside the leaf: every path that reads an upstream answer classifies
	// through the entry or not at all.
	for _, entry := range []string{"ClassifyFailure", "DecideRateLimit"} {
		calls := importedFunctionCallSitesAcrossProduction(t, "model-proxy/internal/targetexec", entry)
		want := 2
		if entry == "ClassifyFailure" {
			want = 3 // decisions + guard + model-protocol probes
		}
		if len(calls) != want {
			t.Errorf("production %s call sites outside internal/targetexec = %v, want exactly the registered seams (%d)", entry, calls, want)
		}
		for _, call := range calls {
			if call.file != "internal/forward/decisions.go" && call.file != "internal/app/model_call.go" && !(entry == "ClassifyFailure" && call.file == "internal/probe/leg_semantics.go") {
				t.Errorf("%s is called at %s: classify through the owning seam instead", entry, call)
			}
		}
	}

	// The vendor's translator is reached only through the entry: nothing
	// outside the provider package and the entry itself asks a provider what
	// its answer meant.
	for _, path := range productionGoFilesRecursively(t, ".") {
		if path == "internal/targetexec/classify.go" || strings.HasPrefix(path, "internal/provider/") {
			continue
		}
		if mentions := identifierMentions(mustParseFile(t, path), "TranslateError", "ErrorTranslator"); len(mentions) != 0 {
			t.Errorf("%s reaches provider.ErrorTranslator directly (%v): classify through targetexec.ClassifyFailure", path, mentions)
		}
	}

	executor, _ := parseGoFile(t, "internal/targetexec/executor.go")
	if !rateLimitStatePortAcceptsDecision(executor) {
		t.Error("targetexec.State.RecordRateLimit must accept a precomputed RateLimitDecision")
	}
	if !statePortMethodAcceptsDecision(executor, "RecordConcurrencyLimit") {
		t.Error("targetexec.State.RecordConcurrencyLimit must accept a precomputed RateLimitDecision")
	}
}

// identifierMentions lists the functions of file that name any of names
// outside its import block (a call, a selector, a type assertion, an
// embedded field).
func identifierMentions(file *ast.File, names ...string) []string {
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	var functions []string
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok {
			continue
		}
		mentioned := false
		ast.Inspect(function.Body, func(node ast.Node) bool {
			if identifier, ok := node.(*ast.Ident); ok && wanted[identifier.Name] {
				mentioned = true
			}
			return !mentioned
		})
		if mentioned {
			functions = append(functions, function.Name.Name)
		}
	}
	return functions
}

// declarationCountIn counts top-level functions with the given name across a
// directory's production files.
func declarationCountIn(t *testing.T, dir, name string) int {
	t.Helper()
	count := 0
	for _, path := range productionGoFilesIn(t, dir) {
		file, _ := parseGoFile(t, path)
		for _, declaration := range file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && function.Name.Name == name {
				count++
			}
		}
	}
	return count
}

// statePortMethodAcceptsDecision reports whether targetexec.State declares the
// named method with a RateLimitDecision as its second parameter.
func statePortMethodAcceptsDecision(file *ast.File, name string) bool {
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range general.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != "State" {
				continue
			}
			interfaceType, ok := typeSpec.Type.(*ast.InterfaceType)
			if !ok {
				return false
			}
			for _, method := range interfaceType.Methods.List {
				if len(method.Names) != 1 || method.Names[0].Name != name {
					continue
				}
				function, ok := method.Type.(*ast.FuncType)
				return ok && function.Params != nil && len(function.Params.List) == 2 && typeContainsIdent(function.Params.List[1].Type, "RateLimitDecision")
			}
		}
	}
	return false
}

func mustParseFile(t *testing.T, path string) *ast.File {
	t.Helper()
	file, _ := parseGoFile(t, path)
	return file
}

func rateLimitStatePortAcceptsDecision(file *ast.File) bool {
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range general.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != "State" {
				continue
			}
			interfaceType, ok := typeSpec.Type.(*ast.InterfaceType)
			if !ok {
				return false
			}
			for _, method := range interfaceType.Methods.List {
				if len(method.Names) != 1 || method.Names[0].Name != "RecordRateLimit" {
					continue
				}
				function, ok := method.Type.(*ast.FuncType)
				return ok && function.Params != nil && len(function.Params.List) == 2 && typeContainsIdent(function.Params.List[1].Type, "RateLimitDecision")
			}
		}
	}
	return false
}
