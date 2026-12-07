package archtest

import (
	"go/ast"
	"go/token"
	"strings"
	"testing"
)

// The frozen allowlist (architecture_error_vocabulary_contract_test.go) reads
// tables and regexps. The two contracts here close the shapes wording can
// take around them, so that "the common vocabulary only shrinks" holds for
// the whole of internal/targetexec and not only for what the allowlist
// happens to read.

// nonVocabularyTables are the package's tables of strings that are not
// upstream wording.
var nonVocabularyTables = []string{"upstreamHeaderWhitelist"}

// TestTargetexecDeclaresNoVocabularyOutsideTheRuleFiles: a wording table or
// regexp declared anywhere in the package's production code is either frozen
// or named above as not being upstream wording — a new table in another file
// of the package cannot carry wording past the freeze.
func TestTargetexecDeclaresNoVocabularyOutsideTheRuleFiles(t *testing.T) {
	for _, path := range productionGoFilesRecursively(t, "internal/targetexec") {
		if strings.HasSuffix(path, "_test.go") || containsString(commonRuleFiles, path) {
			continue
		}
		file, _ := parseGoFile(t, path)
		for name := range vocabularyTablesIn(file) {
			if _, frozen := frozenCommonVocabulary[name]; !frozen && !containsString(nonVocabularyTables, name) {
				t.Errorf("%s declares the vocabulary %s outside the rule files: upstream wording is declared in the rule files and frozen there", path, name)
			}
		}
	}
}

// inlineValueTokens are the only string literals the common rules may compare
// inline — handed to a text comparison (Contains / EqualFold / HasPrefix /
// HasSuffix) or tested for equality. They are protocol field names and
// values (headers, content types, the refusal page's challenge value) and the
// two values the learn-and-rewrite lessons substitute in the client's request
// (the developer role, the adaptive thinking type): protocol family, decided
// once. Never an upstream's error wording.
var inlineValueTokens = []string{
	"text/html", "content-type", "content-length", "transfer-encoding", "Cf-Mitigated", "challenge",
	"developer", `"developer"`, `"adaptive"`,
}

// inlineUnitTokens are the only string literals the common rules may switch on
// inline: the units of the frozen reset-hint regexes' capture groups. The
// decoder reads what the regexes captured — a unit they do not capture never
// reaches it.
var inlineUnitTokens = []string{
	"天", "小时", "时", "分钟", "分",
	"d", "day", "days", "h", "hr", "hrs", "hour", "hours", "m", "min", "mins", "minute", "minutes",
}

// TestCommonRulesCarryNoInlineWording: the common rules carry upstream wording
// only as a table or a regexp the freeze reads. Written inline — a switch
// case, a literal compared against — it would grow outside the freeze, which
// is how the account-disablement codes once lived.
func TestCommonRulesCarryNoInlineWording(t *testing.T) {
	for _, path := range commonRuleFiles {
		file, _ := parseGoFile(t, path)
		report := func(literal string) {
			t.Errorf("%s compares inline against %q: upstream wording goes into a table the freeze reads, or into the vendor's ErrorTranslator", path, literal)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.CaseClause:
				for _, constant := range node.List {
					if literal, ok := stringConstantIn(constant); ok && !containsString(inlineUnitTokens, literal) {
						report(literal)
					}
				}
			case *ast.BinaryExpr:
				if node.Op == token.EQL || node.Op == token.NEQ {
					for _, side := range []ast.Expr{node.X, node.Y} {
						if literal, ok := stringConstantIn(side); ok && literal != "" && !containsString(inlineValueTokens, literal) {
							report(literal)
						}
					}
				}
			case *ast.CallExpr:
				if len(node.Args) == 0 || !inlineComparison(node.Fun) {
					return true
				}
				if literal, ok := stringConstantIn(node.Args[len(node.Args)-1]); ok && !containsString(inlineValueTokens, literal) {
					report(literal)
				}
			}
			return true
		})
	}
}

// inlineComparison reports whether callee is one of the standard library's
// text comparisons.
func inlineComparison(callee ast.Expr) bool {
	selector, ok := callee.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch selector.Sel.Name {
	case "Contains", "EqualFold", "HasPrefix", "HasSuffix":
		return true
	}
	return false
}
