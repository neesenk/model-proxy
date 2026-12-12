package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
)

// repoRoot resolves the module root (the directory containing go.mod) from
// this source file's location, so contract tests keep writing
// module-root-relative paths regardless of the test binary's cwd.
var repoRootOnce = sync.OnceValues(func() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("runtime.Caller failed")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return "", fmt.Errorf("go.mod not found at inferred repo root %s: %w", root, err)
	}
	return root, nil
})

func repoRoot(t testing.TB) string {
	t.Helper()
	root, err := repoRootOnce()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func repoRooted(t testing.TB, path string) string {
	t.Helper()
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(repoRoot(t), path)
}

func repoRootRel(t testing.TB, path string) string {
	t.Helper()
	rel, err := filepath.Rel(repoRoot(t), path)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func parseGoFile(t *testing.T, path string) (*ast.File, *token.FileSet) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, repoRooted(t, path), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f, fset
}

func productionGoFilesRecursively(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(repoRooted(t, root), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", ".worktree", "testdata", "vendor":
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			out = append(out, repoRootRel(t, path))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return sortedNames(out)
}

func unexpectedRepositoryImports(f *ast.File, allowed map[string]bool) []string {
	var out []string
	for _, spec := range f.Imports {
		importPath := strings.Trim(spec.Path.Value, `"`)
		if strings.HasPrefix(importPath, "model-proxy/") && !allowed[importPath] {
			out = append(out, importPath)
		}
	}
	return sortedNames(out)
}

func sortedBoolNames(names map[string]bool) []string {
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	return sortedNames(out)
}

func sortedNames(names []string) []string {
	sort.Strings(names)
	return names
}

func callableName(expr ast.Expr) string {
	switch fn := expr.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	default:
		return ""
	}
}
