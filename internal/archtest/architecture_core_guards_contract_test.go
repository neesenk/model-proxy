package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestCommittedPublishesRequestCountLast pins pitfalls #34:
// targetExecutionEffects.Committed must publish the request count
// (counters.EvRequests) AFTER all latency/duration/generation/token samples
// have been recorded, so any concurrent reader observing the request count
// also sees its samples.
func TestCommittedPublishesRequestCountLast(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, repoRooted(t, "internal/app/target_pipeline.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse target_pipeline.go: %v", err)
	}
	var committed *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "Committed" && fn.Recv != nil {
			committed = fn
			break
		}
	}
	if committed == nil {
		t.Fatal("targetExecutionEffects.Committed not found in internal/app/target_pipeline.go")
	}

	var incRequestsPos token.Pos
	var lastSamplePos token.Pos
	var lastSampleName string
	sampleMethods := map[string]bool{
		"AddLatency": true, "AddDuration": true, "AddGeneration": true, "Add": true,
	}
	ast.Inspect(committed.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if sel.Sel.Name == "Inc" {
			for _, arg := range call.Args {
				if argSel, ok := arg.(*ast.SelectorExpr); ok && argSel.Sel.Name == "EvRequests" {
					incRequestsPos = call.Pos()
				}
			}
		}
		if sampleMethods[sel.Sel.Name] && call.Pos() > lastSamplePos {
			lastSamplePos = call.Pos()
			lastSampleName = sel.Sel.Name
		}
		return true
	})
	if incRequestsPos == token.NoPos {
		t.Fatal("Committed does not publish counters.EvRequests")
	}
	if lastSamplePos == token.NoPos {
		t.Fatal("Committed does not record any latency/duration/generation sample")
	}
	if incRequestsPos < lastSamplePos {
		t.Fatalf("Committed publishes counters.EvRequests (%s) before %s (%s) — pitfalls #34 requires request count last",
			fset.Position(incRequestsPos), lastSampleName, fset.Position(lastSamplePos))
	}
}

// TestServeOnceClosesEveryAbandonedChain pins that every exit in
// internal/forward/forward.go's serveOnce that sets res.clientGone = true also
// invokes noteAbandonedChain in the same block (preventing unanswered chains
// from ending on "trying next" in serve.log).
func TestServeOnceClosesEveryAbandonedChain(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, repoRooted(t, "internal/forward/forward.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse forward.go: %v", err)
	}
	var serveOnce *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "serveOnce" {
			serveOnce = fn
			break
		}
	}
	if serveOnce == nil {
		t.Fatal("serveOnce not found in internal/forward/forward.go")
	}

	foundExits := 0
	ast.Inspect(serveOnce.Body, func(n ast.Node) bool {
		block, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}
		setsClientGone := false
		callsNote := false
		for _, stmt := range block.List {
			if assign, ok := stmt.(*ast.AssignStmt); ok {
				for _, lhs := range assign.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "clientGone" {
						setsClientGone = true
					}
				}
			}
			if exprStmt, ok := stmt.(*ast.ExprStmt); ok {
				if call, ok := exprStmt.X.(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "noteAbandonedChain" {
						callsNote = true
					}
				}
			}
		}
		if setsClientGone {
			foundExits++
			if !callsNote {
				t.Errorf("serveOnce block at %s sets clientGone without calling noteAbandonedChain", fset.Position(block.Pos()))
			}
		}
		return true
	})
	if foundExits < 2 {
		t.Fatalf("expected at least 2 clientGone exits in serveOnce, found %d", foundExits)
	}
}

// TestOverviewDependencyDocMirrorsPolicy pins that the package allowlist in
// docs/architecture/overview.md stays in sync with internalRepositoryImportPolicy.
func TestOverviewDependencyDocMirrorsPolicy(t *testing.T) {
	raw, err := os.ReadFile(repoRooted(t, "docs/architecture/overview.md"))
	if err != nil {
		t.Fatalf("read overview.md: %v", err)
	}
	content := string(raw)
	start := strings.Index(content, "以下闭合 allowlist")
	if start < 0 {
		t.Fatal("overview.md missing dependency allowlist section")
	}
	section := content[start:]
	if end := strings.Index(section, "\n`internal/display`"); end > 0 {
		section = section[:end]
	}

	// Join wrapped bullet lines so each "- ..." item is a single logical line.
	var items []string
	for _, line := range strings.Split(section, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- ") {
			items = append(items, strings.TrimPrefix(trimmed, "- "))
		} else if len(items) > 0 && trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, "以下") && !strings.HasPrefix(trimmed, "该清单") {
			items[len(items)-1] += " " + trimmed
		}
	}

	docPolicy := map[string][]string{}
	leafRe := regexp.MustCompile("`([a-z0-9_/]+)`")
	edgeRe := regexp.MustCompile("^`([a-z0-9_/]+)\\s*→\\s*([^`]+)`")

	for _, item := range items {
		if strings.HasPrefix(item, "叶子包") {
			idx := strings.Index(item, "：")
			if idx < 0 {
				continue
			}
			for _, m := range leafRe.FindAllStringSubmatch(item[idx:], -1) {
				docPolicy["model-proxy/internal/"+m[1]] = nil
			}
			continue
		}
		if m := edgeRe.FindStringSubmatch(item); m != nil {
			pkg := "model-proxy/internal/" + m[1]
			var deps []string
			for _, dep := range strings.Split(m[2], ",") {
				dep = strings.TrimSpace(dep)
				if dep != "" {
					deps = append(deps, "model-proxy/internal/"+dep)
				}
			}
			sort.Strings(deps)
			docPolicy[pkg] = deps
		}
	}

	policy := internalRepositoryImportPolicy()
	for pkg, allowed := range policy {
		docDeps, ok := docPolicy[pkg]
		if !ok {
			t.Errorf("policy package %s missing from docs/architecture/overview.md allowlist", pkg)
			continue
		}
		var want []string
		for dep := range allowed {
			want = append(want, dep)
		}
		sort.Strings(want)
		if strings.Join(docDeps, ",") != strings.Join(want, ",") {
			t.Errorf("overview.md deps for %s = %v, policy = %v", pkg, docDeps, want)
		}
	}
	for pkg := range docPolicy {
		if _, ok := policy[pkg]; !ok {
			t.Errorf("overview.md lists package %s not present in internalRepositoryImportPolicy", pkg)
		}
	}
}

// TestCommonRulesCarryNoInlineWording pins that commonFailure in
// internal/provider/classify.go classifies upstream errors only through
// the frozen vocabulary tables (never inline vendor/body string literals).
func TestCommonRulesCarryNoInlineWording(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, repoRooted(t, "internal/provider/classify.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse classify.go: %v", err)
	}
	var commonFn *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "commonFailure" {
			commonFn = fn
			break
		}
	}
	if commonFn == nil {
		t.Fatal("commonFailure not found in internal/provider/error_translator.go")
	}
	ast.Inspect(commonFn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if sel.Sel.Name == "Contains" || sel.Sel.Name == "HasPrefix" || sel.Sel.Name == "HasSuffix" {
			for _, arg := range call.Args {
				if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					t.Errorf("commonFailure contains inline wording literal %s at %s — move to vendor ErrorTranslator or frozen table",
						lit.Value, fset.Position(lit.Pos()))
				}
			}
		}
		return true
	})
}

// TestWebPackageHasNoRawGoroutines pins the AGENTS.md / overview.md boundary:
// internal/web production files outside the tracked task owner (tasks.go) must
// not spawn untracked raw goroutines.
func TestWebPackageHasNoRawGoroutines(t *testing.T) {
	root := repoRooted(t, "internal/web")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read internal/web: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "tasks.go" {
			continue
		}
		path := filepath.Join(root, name)
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if gs, ok := n.(*ast.GoStmt); ok {
				t.Errorf("internal/web/%s spawns raw goroutine at %s — background tasks must be owned by runtime lifecycle",
					name, fset.Position(gs.Pos()))
			}
			return true
		})
	}
}

// TestNoEventNamedTestFiles prevents regression/review test sprawl
// (docs/engineering/code-slimming.md): regression tests belong in the existing
// domain *_test.go / *.test.mjs file rather than one-off event/review/repro
// dump files.
func TestNoEventNamedTestFiles(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)^(review_|repro_|bugfix_|hotfix_|fix_|issue_|pr_|audit_)|(_repro|_bugfix|_hotfix)_(test\.go|test\.mjs)$|review_repro\.test\.mjs$`)
	root := repoRooted(t, ".")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, "_test.go") && !strings.HasSuffix(name, ".test.mjs") {
			return nil
		}
		if forbidden.MatchString(name) {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s uses an event/review/repro test filename — add regression tests to the owning domain test file instead (see AGENTS.md / docs/engineering/code-slimming.md)", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}
