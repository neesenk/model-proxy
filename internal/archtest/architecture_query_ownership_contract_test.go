package archtest

import (
	"fmt"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// TestCLIDiagRequestLogQueryOwnership keeps the offline routing report on the
// requestlog package's read API. The SQLite schema, index filename and JSONL
// seek coordinates belong to internal/observe/requestlog; a CLI that opens the
// database directly becomes a second schema owner and drifts on the next index
// migration.
func TestCLIDiagRequestLogQueryOwnership(t *testing.T) {
	files, err := collectInternalGoFiles(repoRooted(t, "internal"))
	if err != nil {
		t.Fatalf("collect internal go files: %v", err)
	}
	if violations := sqliteImportViolations(files, "internal/cli/diag"); len(violations) != 0 {
		t.Fatalf("CLI diagnostics must consume requestlog queries, not own SQLite access:\n%s", strings.Join(violations, "\n"))
	}

	pkg, _ := parseGoPackage(t, "internal/cli/diag")
	report := namedFunction(t, pkg, "CmdRoutingReport")
	if got := namedCallCountInNode(report.Body, "QueryIndexedMetadata"); got != 1 {
		t.Fatalf("CmdRoutingReport QueryIndexedMetadata calls = %d, want exactly 1 requestlog-owned query", got)
	}
}

func sqliteImportViolations(filesByDir map[string][]string, dir string) []string {
	var violations []string
	for _, file := range filesByDir[dir] {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: parse: %v", file, err))
			continue
		}
		for _, spec := range parsed.Imports {
			path := strings.Trim(spec.Path.Value, `"`)
			if path == "database/sql" || strings.HasPrefix(path, "modernc.org/sqlite") {
				violations = append(violations, fmt.Sprintf("%s: %s belongs to the observe storage owner, not %s", file, path, dir))
			}
		}
	}
	return violations
}

func TestCLIDiagSQLiteImportGuardControls(t *testing.T) {
	good := map[string][]string{"internal/cli/diag": {writeFileForContract(t, "good.go", `package diag
import "model-proxy/internal/observe/requestlog"
`)}}
	if violations := sqliteImportViolations(good, "internal/cli/diag"); len(violations) != 0 {
		t.Fatalf("requestlog import flagged: %v", violations)
	}
	bad := map[string][]string{"internal/cli/diag": {writeFileForContract(t, "bad.go", `package diag
import (
	"database/sql"
	_ "modernc.org/sqlite"
)
`)}}
	if violations := sqliteImportViolations(bad, "internal/cli/diag"); len(violations) != 2 {
		t.Fatalf("direct SQLite imports not caught: %v", violations)
	}
}
