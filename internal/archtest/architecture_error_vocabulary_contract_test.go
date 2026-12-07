package archtest

import (
	"go/ast"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The common layer of upstream-failure classification — the entry, its rules
// and the vocabulary they read — knows no vendor. A vendor's error wording
// lives in that vendor's provider.ErrorTranslator; the common layer keeps
// only the common semantics (docs/architecture/routing-and-failure.md,
// 「错误翻译协议」 and 「公共词表」; decision 74). These contracts keep it that
// way after review: naming a vendor in the common layer, growing the common
// vocabulary — in a table, a regexp or inline — or writing a translator that
// is not wired into its provider all fail here.

// commonRuleFiles are the common rules of failure classification. Every
// comment and string in them must name no vendor.
var commonRuleFiles = []string{
	"internal/targetexec/classify.go",
	"internal/targetexec/rate_limit.go",
	"internal/targetexec/failure.go",
	"internal/provider/error_translator.go",
	"internal/provider/gateway_refusal.go",
}

// upstreamVendors names the vendors the proxy speaks to — the providers of
// internal/provider, plus the vendor names behind them. A vendor's error
// wording belongs to its own ErrorTranslator, never to the common layer. A
// new vendor's translator file must bring its vendor here (checked below).
var upstreamVendors = []string{
	"aqp", "bigmodel", "codex", "compass", "deepseek", "glm", "kimi", "kimi-code", "mimo",
	"moonshot", "opencode", "openrouter", "qwen", "qwen-plan", "shopee", "step-plan",
	"stepfun", "typesafe", "volcengine", "zhipu",
}

// frozenCommonVocabulary is the common layer's ENTIRE vocabulary of upstream
// wording, entry for entry, as read from the rule files: a marker table (in
// source order) or the one pattern of a regexp. It is an allowlist that only
// shrinks — a wording stays only while no vendor is on record for it, and is
// re-homed into that vendor's translator when its provenance is found.
//
// To SHRINK it: delete the entry from the rule file and from here, in the
// same change. To add or reword an entry is to grow the common layer's
// knowledge of upstream wording: put the wording in the vendor's
// ErrorTranslator instead (internal/provider/AGENTS.md), and ask before
// adding anything here.
var frozenCommonVocabulary = map[string][]string{
	"dailyQuotaMarkers": {
		"today's quota", "todays quota", "daily quota", "daily limit", "per-day", "per day quota",
		"每日限额", "每日额度", "日配额", "今日额度",
	},
	"quotaExhaustedMarkers": {
		"insufficient_quota", "insufficient quota",
		"exceeded your current quota", "quota exhausted", "quota_exhausted", "credit balance",
		"balance not enough",
		"额度不足", "配额不足", "套餐额度", "配额已用完", "额度已用完",
	},
	"retryAfterRe":    {`(?i)retry[ -]?after[^0-9]{0,20}(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)`},
	"resetInRe":       {`(?i)resets?\s*(?:after|in)[^0-9]{0,20}((?:\d+\s*[hms]\s*){1,3})`},
	"resetInWordsRe":  {`(?i)resets?\s*(?:after|in)[^0-9]{0,20}(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)`},
	"cnResetHintRe":   {`(\d+)\s*(个)?\s*(天|小时|时|分钟|分|秒)\s*(?:之)?后\s*(?:再)?(?:重试|重发|重置|恢复|尝试|再试|试|开放)`},
	"rfc3339KeyedRe":  {`(?i)(?:reset|retry)[^\n]{0,40}?(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:Z|[+-]\d{2}:?\d{2}))`},
	"durationTokenRe": {`(\d+)\s*([hms])`},

	"contextOverflowMarkers": {
		"context_length_exceeded", "maximum context length", "context window", "context length",
		"prompt is too long", "reduce the length", "too many tokens",
	},
	"modelDeniedMarkers": {
		"model not found", "model_not_found", "model does not exist", "no such model",
		"model is not available", "model unavailable", "do not have access to model",
		"not have access to the model", "no access to model", "not entitled to access model",
		"invalid model",
		"模型不存在", "模型已下线", "模型不可用", "无权限访问模型", "没有该模型的访问权限",
	},
	"missingModel": {`\bmodel ['"]?[a-z0-9_./:-]+['"]? does not exist\b`},

	"unsupportedParamRE":  {`(?i)unsupported[ _]parameter[^a-z0-9]{0,12}["'` + "`" + `]?([a-zA-Z0-9_.\-]{1,64})`},
	"unknownParamRE":      {`(?i)unknown[ _](?:parameter|param|field|argument)[^a-z0-9]{0,12}["'` + "`" + `]?([a-zA-Z0-9_.\-]{1,64})`},
	"unrecognizedParamRE": {`(?i)unrecognized[ _](?:parameter|param|field)[^a-z0-9]{0,12}["'` + "`" + `]?([a-zA-Z0-9_.\-]{1,64})`},
	"notSupportedRE":      {`(?i)(?:parameter|param|field)[^a-z0-9]{0,12}["'` + "`" + `]?([a-zA-Z0-9_.\-]{1,64})["'` + "`" + `]?[^a-z0-9]{0,20}(?:is\s+)?not\s+(?:supported|allowed|recognized)`},
	"jsonParamRE":         {`"param"\s*:\s*"([a-zA-Z0-9_.\-]{1,64})"`},
	"developerRolePathRe": {`(?i)messages\.role.{0,80}developer`},

	"contentRefusalMarkers": {
		"content policy", "content_policy", "content filter", "content_filter", "content filtering",
		"content moderation", "safety system", "output blocked", "blocked by content",
		"response protection", "flagged as sensitive",
		"内容安全", "内容审核", "敏感内容", "安全策略", "不符合相关法律法规",
	},

	"accountDisabledCodes":  {"account_disabled", "account_deactivated", "account_suspended"},
	"unsupportedWords":      {"unsupported"},
	"nginxForbidden":        {`(?i)^\s*<html>\s*<head><title>403 Forbidden</title></head>\s*<body>\s*<center><h1>403 Forbidden</h1></center>\s*<hr><center>(?:nginx|openresty|tengine)(?:/[0-9.]+)?</center>\s*</body>\s*</html>\s*$`},
	"gatewayBanner":         {`(?i)<center>(?:nginx|openresty|tengine)(?:/[0-9.]+)?<`},
	"gatewayRefusalMarkers": {"http 403", "<title>403 forbidden</title>"},

	"htmlPrefixes": {"<!doctype", "<html", "<head", "<body", "<title", "<script"},
	"htmlTitleRE":  {`(?is)<title[^>]*>([^<]{0,120})`},
}

// TestCommonFailureVocabularyNamesNoVendor: the common rules name no vendor,
// in code or in comment.
func TestCommonFailureVocabularyNamesNoVendor(t *testing.T) {
	vendors := make([]*regexp.Regexp, 0, len(upstreamVendors))
	for _, vendor := range upstreamVendors {
		vendors = append(vendors, regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(vendor)+`\b`))
	}
	for _, path := range commonRuleFiles {
		source := readRepoFile(t, path)
		for i, vendor := range upstreamVendors {
			if site := vendors[i].FindStringIndex(source); site != nil {
				line := 1 + strings.Count(source[:site[0]], "\n")
				t.Errorf("%s names vendor %q (line %d): a vendor's error wording belongs in its provider.ErrorTranslator, not in the common layer", path, vendor, line)
			}
		}
	}
}

// TestCommonVocabularyIsAFrozenAllowlist: every table and pattern of upstream
// wording the common rules read is the frozen allowlist above — no table the
// allowlist does not name, no entry the allowlist does not carry, in the
// same order — and the rest of the package declares no wording table of its
// own (architecture_error_wording_inline_contract_test.go).
func TestCommonVocabularyIsAFrozenAllowlist(t *testing.T) {
	found := map[string][]string{}
	for _, path := range commonRuleFiles {
		file, _ := parseGoFile(t, path)
		for name, entries := range vocabularyTablesIn(file) {
			if _, seen := found[name]; seen {
				t.Errorf("%s redeclares the vocabulary table %s: one table, one rule file", path, name)
			}
			found[name] = entries
		}
	}
	for name, want := range frozenCommonVocabulary {
		got, ok := found[name]
		if !ok {
			t.Errorf("common vocabulary %s is not declared by the rule files; if it was removed on purpose, shrink frozenCommonVocabulary in the same change", name)
			continue
		}
		if strings.Join(got, "\x1f") != strings.Join(want, "\x1f") {
			t.Errorf("common vocabulary %s = %q, want exactly %q: the allowlist only shrinks — new or reworded upstream wording goes into the vendor's ErrorTranslator (internal/provider), not here", name, got, want)
		}
	}
	for name := range found {
		if _, frozen := frozenCommonVocabulary[name]; !frozen {
			t.Errorf("common rule file declares the vocabulary %s that frozenCommonVocabulary does not carry: the common layer may not learn upstream wording without a decision (docs/architecture/routing-and-failure.md, 「公共词表」)", name)
		}
	}
}

// TestVendorErrorTranslatorsAreWired: a translator is declared only in the
// provider package — where vendor knowledge lives — is declared once, and is
// embedded by exactly one provider there, so no dialect is translated but
// left unreachable.
func TestVendorErrorTranslatorsAreWired(t *testing.T) {
	declared := map[string]string{}     // translator type -> declaring file
	embeddings := map[string][]string{} // translator type -> embedding provider structs
	for _, path := range productionGoFilesRecursively(t, ".") {
		file, _ := parseGoFile(t, path)
		inProvider := strings.HasPrefix(path, "internal/provider/")
		for _, declaration := range file.Decls {
			switch declaration := declaration.(type) {
			case *ast.FuncDecl:
				if declaration.Name.Name == "TranslateError" && !inProvider {
					t.Errorf("%s declares TranslateError: a vendor's error wording is translated in internal/provider only", path)
				}
			case *ast.GenDecl:
				for _, spec := range declaration.Specs {
					typeSpec, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					name := typeSpec.Name.Name
					if strings.HasSuffix(name, "ErrorTranslator") && name != "ErrorTranslator" {
						if !inProvider {
							t.Errorf("%s declares translator type %s: vendor knowledge lives in internal/provider", path, name)
						}
						if previous, seen := declared[name]; seen {
							t.Errorf("translator type %s is declared twice (%s, %s)", name, previous, path)
						}
						declared[name] = path
					}
					if structure, ok := typeSpec.Type.(*ast.StructType); ok && structure.Fields != nil {
						for _, field := range structure.Fields.List {
							if len(field.Names) != 0 {
								continue // a named field is a dependency, not an embedding
							}
							if embedded, ok := field.Type.(*ast.Ident); ok && strings.HasSuffix(embedded.Name, "ErrorTranslator") && embedded.Name != "ErrorTranslator" {
								embeddings[embedded.Name] = append(embeddings[embedded.Name], typeSpec.Name.Name)
							}
						}
					}
				}
			}
		}
	}
	for name, path := range declared {
		if len(embeddings[name]) != 1 {
			t.Errorf("translator %s (%s) is embedded by %d provider structs %v, want exactly one: a translator nobody embeds is never asked", name, path, len(embeddings[name]), embeddings[name])
		}
		// A translator file names its vendor; the no-vendor guard must know it.
		vendor := strings.TrimSuffix(strings.TrimPrefix(path, "internal/provider/"), "_errors.go")
		if vendor == path || !containsString(upstreamVendors, strings.ReplaceAll(vendor, "_", "-")) {
			t.Errorf("translator %s lives in %s: name the file <vendor>_errors.go and add %q to upstreamVendors so the common-layer guard knows the vendor", name, path, vendor)
		}
	}
}

// vocabularyTablesIn returns every top-level var of file that is a table of
// string markers ([][]byte or []string) or one regexp.MustCompile pattern,
// with its entries in source order. A table of any other element shape is
// reported as an unnamed entry so the caller fails on it.
func vocabularyTablesIn(file *ast.File) map[string][]string {
	tables := map[string][]string{}
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.VAR {
			continue
		}
		for _, spec := range general.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range value.Names {
				if i >= len(value.Values) {
					continue
				}
				if entries, ok := vocabularyEntriesIn(value.Values[i]); ok {
					tables[name.Name] = entries
				}
			}
		}
	}
	return tables
}

// vocabularyEntriesIn reads one marker table or regexp pattern. ok is false
// for a value that is neither.
func vocabularyEntriesIn(expression ast.Expr) ([]string, bool) {
	switch expression := expression.(type) {
	case *ast.CompositeLit:
		if _, slice := expression.Type.(*ast.ArrayType); expression.Type != nil && !slice {
			return nil, false // a value of another shape, e.g. an interface assertion
		}
		entries := make([]string, 0, len(expression.Elts))
		for _, element := range expression.Elts {
			literal, ok := stringConstantIn(element)
			if !ok {
				return nil, false
			}
			entries = append(entries, literal)
		}
		return entries, true
	case *ast.CallExpr:
		if callableName(expression.Fun) == "MustCompile" && len(expression.Args) == 1 {
			if pattern, ok := stringConstantIn(expression.Args[0]); ok {
				return []string{pattern}, true
			}
		}
	}
	return nil, false
}

// stringConstantIn evaluates a string literal, a []byte("…") conversion or a
// concatenation of string literals to its value.
func stringConstantIn(expression ast.Expr) (string, bool) {
	switch expression := expression.(type) {
	case *ast.BasicLit:
		if expression.Kind == token.STRING {
			if value, err := strconv.Unquote(expression.Value); err == nil {
				return value, true
			}
		}
	case *ast.CallExpr:
		if len(expression.Args) == 1 {
			return stringConstantIn(expression.Args[0])
		}
	case *ast.BinaryExpr:
		if expression.Op == token.ADD {
			if left, ok := stringConstantIn(expression.X); ok {
				if right, ok := stringConstantIn(expression.Y); ok {
					return left + right, true
				}
			}
		}
	}
	return "", false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// readRepoFile returns a repository file's text.
func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	source, err := os.ReadFile(repoRooted(t, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(source)
}
