package cli

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"model-proxy/internal/accounts"
	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
	logincore "model-proxy/internal/login"
	"model-proxy/internal/provider"
)

// login_cmd_test.go covers cmdLogin's error/help paths (subprocess) and
// runApiKeyLogin's stdin-driven validation (in-process with a redirected stdin).
// The non-printing account cores (AddApikeyAccount/AddVolcengineAccount/
// RemoveApikeyAccount/ValidateKeyBearerGET/ApiKeyValidationURL) moved to
// internal/login with their tests (accounts_test.go there).

// --- cmdLogin: no provider → usage + available providers ---

// --- cmdLogin: unknown provider → non-zero ---

// --- runApiKeyLogin: empty key → error (stdin redirected) ---

// --- runApiKeyLogin: valid key + mock validation → saved ---

func TestRunApiKeyLogin_ValidKeyMockValidation(t *testing.T) {
	// Stand up a mock usage endpoint that returns 200 (key accepted).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	// Redirect stdin to provide a key.
	clitest.SetStdin(t, "test-api-key\n")

	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"zhipu": {Provider: "zhipu", UsageURL: srv.URL},
		},
	}
	if err := RunApiKeyLoginWithInput(cfg, "zhipu", cfg.Providers["zhipu"], "", "", false); err != nil {
		t.Fatalf("runApiKeyLogin: %v", err)
	}
	// The key should have been saved to the PLURAL pool file
	// (<name>_apikeys.json). The legacy singular <name>_apikey.json is no
	// longer written by runApiKeyLogin — it now routes through the pool-aware
	// path. Assert via loadPool so we also verify the file is parseable.
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil {
		t.Fatalf("load pool: %v", err)
	}
	if len(pool.Accounts) != 1 {
		t.Fatalf("want 1 account in pool, got %d: %+v", len(pool.Accounts), pool.Accounts)
	}
	if pool.Accounts[0].APIKey != "test-api-key" {
		t.Errorf("saved key = %q, want test-api-key", pool.Accounts[0].APIKey)
	}
	// ID must match the sha256[:16] of the key (zhipu is non-volcengine).
	wantID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "test-api-key"})
	if pool.Accounts[0].ID != wantID {
		t.Errorf("saved id = %q, want %q", pool.Accounts[0].ID, wantID)
	}
}

// --- runApiKeyLogin: 401 from validation → error ---

func TestRunApiKeyLogin_Validation401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`unauthorized`))
	}))
	defer srv.Close()

	t.Setenv("HOME", t.TempDir())
	clitest.SetStdin(t, "bad-key\n")

	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu", UsageURL: srv.URL}}}
	err := RunApiKeyLoginWithInput(cfg, "zhipu", cfg.Providers["zhipu"], "", "", false)
	if err == nil || !strings.Contains(err.Error(), "validation failed") {
		t.Errorf("401 validation: err=%v want 'validation failed'", err)
	}
}

// --- pool-aware login: dedup by accountID, --label, --replace ---

// TestRunApiKeyLoginWithInput_DedupSameKey verifies that re-entering the SAME
// key with --replace keeps the pool at size 1 (idempotent replace, not append).
// The id is derived from the key (sha256[:16] for non-volcengine), so the same
// key always maps to the same id → the existing entry is overwritten in place.
func TestRunApiKeyLoginWithInput_DedupSameKey(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	cfg := &configdomain.Config{Listen: "127.0.0.1:1", Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}}
	prov := cfg.Providers["zhipu"]
	clitest.WritePoolFile(t, "zhipu", "zhipu", "DUP-KEY")
	RunApiKeyLoginWithInput(cfg, "zhipu", prov, "DUP-KEY", "renamed", true /*replace*/)
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Accounts) != 1 {
		t.Fatalf("dup key should keep size 1, got %d: %+v", len(pool.Accounts), pool.Accounts)
	}
	// Replace must also update the label.
	if pool.Accounts[0].Label != "renamed" {
		t.Fatalf("replace should update label: got %q want %q", pool.Accounts[0].Label, "renamed")
	}
	if pool.Accounts[0].APIKey != "DUP-KEY" {
		t.Fatalf("replace should keep key: got %q", pool.Accounts[0].APIKey)
	}
}

// TestRunApiKeyLoginWithInput_DedupSameKey_NoReplace_Aborts verifies that when
// the same id already exists and replace is false, the function aborts with
// "login cancelled" (stdin says "n"). The pool is left untouched.
func TestRunApiKeyLoginWithInput_DedupSameKey_NoReplace_Aborts(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	cfg := &configdomain.Config{Listen: "127.0.0.1:1", Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}}
	prov := cfg.Providers["zhipu"]
	clitest.WritePoolFile(t, "zhipu", "zhipu", "DUP-KEY")

	// Redirect stdin to answer "n" to the replace prompt.
	clitest.SetStdin(t, "n\n")

	err := RunApiKeyLoginWithInput(cfg, "zhipu", prov, "DUP-KEY", "", false /*replace*/)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected 'cancelled' error, got %v", err)
	}
	// Pool unchanged.
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "DUP-KEY" {
		t.Fatalf("abort should leave pool untouched: %+v", pool.Accounts)
	}
}

// TestRunApiKeyLoginWithInput_DifferentKeyAppends verifies that a NEW key
// appends a fresh entry to the pool, with the provided label applied.
func TestRunApiKeyLoginWithInput_DifferentKeyAppends(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	cfg := &configdomain.Config{Listen: "127.0.0.1:1", Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}}
	clitest.WritePoolFile(t, "zhipu", "zhipu", "KEY-1")
	RunApiKeyLoginWithInput(cfg, "zhipu", cfg.Providers["zhipu"], "KEY-2", "team", false)
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Accounts) != 2 {
		t.Fatalf("different key should append, got %d: %+v", len(pool.Accounts), pool.Accounts)
	}
	// Label applied to the new entry.
	var labeled *accounts.Account
	for i := range pool.Accounts {
		if pool.Accounts[i].Label == "team" {
			labeled = &pool.Accounts[i]
		}
	}
	if labeled == nil || labeled.APIKey != "KEY-2" {
		t.Fatalf("labeled entry wrong: %+v", labeled)
	}
}

// TestRunApiKeyLoginWithInput_EmptyKey verifies that an empty prompted key
// errors without touching the pool. The direct `in` arg is empty, so the
// function prompts on stdin; we feed it an empty line.
func TestRunApiKeyLoginWithInput_EmptyKey(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	clitest.SetStdin(t, "\n")

	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}}
	err := RunApiKeyLoginWithInput(cfg, "zhipu", cfg.Providers["zhipu"], "", "", false)
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty key: err=%v want 'empty'", err)
	}
}

// TestRunApiKeyLoginWithInput_NoLabel_DefaultsToID verifies that when no label
// is provided, the entry's label defaults to the account id.
func TestRunApiKeyLoginWithInput_NoLabel_DefaultsToID(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	cfg := &configdomain.Config{Listen: "127.0.0.1:1", Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}}
	prov := cfg.Providers["zhipu"]
	if err := RunApiKeyLoginWithInput(cfg, "zhipu", prov, "FRESH-KEY", "", false); err != nil {
		t.Fatal(err)
	}
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if len(pool.Accounts) != 1 {
		t.Fatalf("want 1 account, got %d", len(pool.Accounts))
	}
	wantID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "FRESH-KEY"})
	if pool.Accounts[0].ID != wantID {
		t.Fatalf("id = %q want %q", pool.Accounts[0].ID, wantID)
	}
	if pool.Accounts[0].Label != wantID {
		t.Fatalf("label should default to id: got %q want %q", pool.Accounts[0].Label, wantID)
	}
}

// --- runVolcengineLoginWithInput: writes the pool (triple), dedup by AccessKey ---
//
// These tests moved from internal/app/volcengine_creds_test.go with the login
// core extraction: they exercise the CLI wrapper's pool write/dedup behavior
// (all inputs passed directly, so no stdin prompts), which belongs to this
// package. The app package keeps the pool→virtuals unrolling test.

// stubVolcengineValidator no-ops AK/SK validation for pool dedup/save tests.
func stubVolcengineValidator(t *testing.T) {
	t.Helper()
	orig := logincore.VolcengineAKSKValidator
	logincore.VolcengineAKSKValidator = func(string, string) error { return nil }
	t.Cleanup(func() { logincore.VolcengineAKSKValidator = orig })
}

// TestRunVolcengineLoginWithInput_WritesPoolTriple verifies the pool-aware
// volcengine login writes a pool entry carrying the FULL triple
// {api_key, access_key, secret_key} with id keyed by the AccessKey HASH
// (account-level identity, no credential material — the id reaches logs and
// persisted state). Deleting any of the three fields from the saved entry, or
// keying by api_key, turns this red.
func TestRunVolcengineLoginWithInput_WritesPoolTriple(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	stubVolcengineValidator(t)
	cfg := &configdomain.Config{Listen: "127.0.0.1:1", Providers: map[string]configdomain.Provider{"volcengine": {Provider: "volcengine"}}}
	prov := cfg.Providers["volcengine"]
	if err := RunVolcengineLoginWithInput(cfg, "volcengine", prov,
		"ark-key-1", "AK-ONE", "SK-ONE", "acct-one", false); err != nil {
		t.Fatalf("runVolcengineLoginWithInput: %v", err)
	}
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("volcengine", "volcengine")
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Accounts) != 1 {
		t.Fatalf("want 1 account, got %d: %+v", len(pool.Accounts), pool.Accounts)
	}
	a := pool.Accounts[0]
	// id keyed by the AccessKey hash (account-level identity), NOT the api_key
	// hash and never the raw access key.
	wantID := accounts.AccountID("volcengine", accounts.Credentials{APIKey: "ark-key-1", AccessKey: "AK-ONE", SecretKey: "SK-ONE"})
	if a.ID != wantID {
		t.Errorf("id = %q, want %q (access_key hash)", a.ID, wantID)
	}
	if a.ID == "AK-ONE" || strings.Contains(a.ID, "AK-ONE") {
		t.Errorf("id %q must not carry the raw access key", a.ID)
	}
	if a.APIKey != "ark-key-1" || a.AccessKey != "AK-ONE" || a.SecretKey != "SK-ONE" {
		t.Errorf("saved triple = %+v, want {api_key:ark-key-1 access_key:AK-ONE secret_key:SK-ONE}", a)
	}
	if a.Label != "acct-one" {
		t.Errorf("label = %q, want acct-one", a.Label)
	}
	// The legacy singular file must NOT be written by the pool-aware login.
	if _, err := os.Stat(filepath.Join(dir, ".model-proxy", "volcengine_apikey.json")); !os.IsNotExist(err) {
		t.Errorf("legacy singular file should not exist after pool login (err=%v)", err)
	}
}

// TestRunVolcengineLoginWithInput_DedupByAccessKey verifies that re-logging-in
// the SAME AccessKey with --replace keeps the pool at size 1 and overwrites the
// api_key + secret_key in place (idempotent replace, not append).
func TestRunVolcengineLoginWithInput_DedupByAccessKey(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	stubVolcengineValidator(t)
	cfg := &configdomain.Config{Listen: "127.0.0.1:1", Providers: map[string]configdomain.Provider{"volcengine": {Provider: "volcengine"}}}
	prov := cfg.Providers["volcengine"]
	// Seed an account with AccessKey=AK9.
	if err := RunVolcengineLoginWithInput(cfg, "volcengine", prov,
		"old-ark", "AK9", "old-sk", "first", false); err != nil {
		t.Fatal(err)
	}
	// Replace SAME AccessKey (AK9) with a new api_key + secret_key + label.
	if err := RunVolcengineLoginWithInput(cfg, "volcengine", prov,
		"new-ark", "AK9", "new-sk", "renamed", true /*replace*/); err != nil {
		t.Fatal(err)
	}
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("volcengine", "volcengine")
	if len(pool.Accounts) != 1 {
		t.Fatalf("replace same AccessKey should keep size 1, got %d: %+v", len(pool.Accounts), pool.Accounts)
	}
	a := pool.Accounts[0]
	if a.APIKey != "new-ark" || a.SecretKey != "new-sk" || a.Label != "renamed" {
		t.Errorf("replace did not update fields: got %+v", a)
	}
	if a.AccessKey != "AK9" {
		t.Errorf("AccessKey changed on replace: got %q want AK9", a.AccessKey)
	}
}

// TestRunVolcengineLoginWithInput_DedupNoReplace_Aborts: same AccessKey, no
// --replace, stdin says "n" → "login cancelled", pool untouched.
func TestRunVolcengineLoginWithInput_DedupNoReplace_Aborts(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	stubVolcengineValidator(t)
	cfg := &configdomain.Config{Listen: "127.0.0.1:1", Providers: map[string]configdomain.Provider{"volcengine": {Provider: "volcengine"}}}
	prov := cfg.Providers["volcengine"]
	if err := RunVolcengineLoginWithInput(cfg, "volcengine", prov,
		"old-ark", "AK9", "old-sk", "first", false); err != nil {
		t.Fatal(err)
	}
	// Redirect stdin to answer "n".
	clitest.SetStdin(t, "n\n")

	err := RunVolcengineLoginWithInput(cfg, "volcengine", prov,
		"new-ark", "AK9", "new-sk", "", false /*replace*/)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected 'cancelled' error, got %v", err)
	}
	// Pool unchanged: old key intact.
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("volcengine", "volcengine")
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "old-ark" {
		t.Fatalf("abort should leave pool untouched: %+v", pool.Accounts)
	}
}

// TestRunVolcengineLoginWithInput_DifferentAccessKeyAppends: a NEW AccessKey
// appends a fresh entry to the pool.
func TestRunVolcengineLoginWithInput_DifferentAccessKeyAppends(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	stubVolcengineValidator(t)
	cfg := &configdomain.Config{Listen: "127.0.0.1:1", Providers: map[string]configdomain.Provider{"volcengine": {Provider: "volcengine"}}}
	prov := cfg.Providers["volcengine"]
	if err := RunVolcengineLoginWithInput(cfg, "volcengine", prov,
		"ark-1", "AK1", "sk-1", "a", false); err != nil {
		t.Fatal(err)
	}
	if err := RunVolcengineLoginWithInput(cfg, "volcengine", prov,
		"ark-2", "AK2", "sk-2", "b", false); err != nil {
		t.Fatal(err)
	}
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("volcengine", "volcengine")
	if len(pool.Accounts) != 2 {
		t.Fatalf("different AccessKey should append, got %d: %+v", len(pool.Accounts), pool.Accounts)
	}
	// Both AccessKeys present.
	aks := map[string]bool{}
	for _, a := range pool.Accounts {
		aks[a.AccessKey] = true
	}
	if !aks["AK1"] || !aks["AK2"] {
		t.Fatalf("missing AccessKeys in pool: %+v", pool.Accounts)
	}
}

// --- flag parsing helpers ---

// --- maybeReloadDaemon is a no-op when no daemon/pid file exists ---

// TestMaybeReloadDaemon_NoOpWithoutPidFile pins the contract that
// maybeReloadDaemon returns silently (no error, no fatal) when no pid file
// exists — the foreground/test case. We point --log-file at an empty temp dir
// so resolveLogFile lands in a path with no pid file.
func TestMaybeReloadDaemon_NoOpWithoutPidFile(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("maybeReloadDaemon panicked: %v", r)
		}
	}()
	MaybeReloadDaemon([]string{"--log-file", filepath.Join(t.TempDir(), "none.log")}, nil)
}

// --- aqp/codex CLI login path-key regression ---
//
// Bug: cmdCodexLogin/runLogin previously used the provider_id (aqp/codex), so
// a renamed instance wrote a credential file that the forward path never read.
// Both interactive flows now share this behavior-tested path resolver.
func readLoginRepositoryFile(t *testing.T, relativePath string) []byte {
	t.Helper()
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate login_cmd_test.go")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(testFile), "..", ".."))
	path := filepath.Join(repoRoot, filepath.FromSlash(relativePath))
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read repository file %s: %v", relativePath, err)
	}
	return src
}

// TestAqpCodexLogin_PoolsUnderConfigName re-anchors the credential-identity
// guard on the POOL contract: OAuth logins land in <provName>_apikeys.json
// (keyed by the config top-level name), so a renamed instance (codex-work)
// keeps its own account pool.
func TestAqpCodexLogin_PoolsUnderConfigName(t *testing.T) {
	assertLoginPoolsUnderConfigName(t, "internal/cli/login.go", "RunLogin", "aqp")
	assertCodexFlowPoolsUnderConfigName(t, "internal/cli/login.go", "RunProviderLogin")
}

// assertLoginPoolsUnderConfigName requires every AddOAuthAccount call inside
// functionName to name the provider config key (provName) as its pool key.
func assertLoginPoolsUnderConfigName(t *testing.T, relativePath, functionName, providerID string) {
	t.Helper()
	body := loginFuncBody(t, relativePath, functionName)
	poolCalls := 0
	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "AddOAuthAccount" {
			return true
		}
		poolCalls++
		if len(call.Args) < 2 {
			t.Errorf("%s %s: AddOAuthAccount args = %d, want ≥2", relativePath, functionName, len(call.Args))
			return true
		}
		if arg, ok := call.Args[0].(*ast.Ident); !ok || arg.Name != "provName" {
			t.Errorf("%s %s: AddOAuthAccount must pool under the config name provName", relativePath, functionName)
		}
		if lit, ok := call.Args[1].(*ast.BasicLit); !ok || lit.Value != fmt.Sprintf("%q", providerID) {
			t.Errorf("%s %s: AddOAuthAccount provider id must be %q", relativePath, functionName, providerID)
		}
		return true
	})
	if poolCalls != 1 {
		t.Errorf("%s %s: AddOAuthAccount calls = %d, want exactly 1", relativePath, functionName, poolCalls)
	}
}

// assertCodexFlowPoolsUnderConfigName requires the runCodexLoginFlow dispatch
// to pass the provider config key (provName) — the flow pools under it.
func assertCodexFlowPoolsUnderConfigName(t *testing.T, relativePath, functionName string) {
	t.Helper()
	body := loginFuncBody(t, relativePath, functionName)
	flowCalls := 0
	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		ident, ok := call.Fun.(*ast.Ident)
		if !ok || ident.Name != "runCodexLoginFlow" {
			return true
		}
		flowCalls++
		if len(call.Args) != 1 {
			t.Errorf("%s %s: runCodexLoginFlow args = %d, want 1", relativePath, functionName, len(call.Args))
			return true
		}
		if arg, ok := call.Args[0].(*ast.Ident); !ok || arg.Name != "provName" {
			t.Errorf("%s %s: runCodexLoginFlow must receive the config name provName", relativePath, functionName)
		}
		return true
	})
	if flowCalls != 1 {
		t.Errorf("%s %s: runCodexLoginFlow calls = %d, want exactly 1", relativePath, functionName, flowCalls)
	}
}

func loginFuncBody(t *testing.T, relativePath, functionName string) *ast.BlockStmt {
	t.Helper()
	src := readLoginRepositoryFile(t, relativePath)
	file, err := parser.ParseFile(token.NewFileSet(), relativePath, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", relativePath, err)
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == functionName {
			return fn.Body
		}
	}
	t.Fatalf("%s: function %s not found", relativePath, functionName)
	return nil
}

// TestRunApiKeyLogin_KimiCode_Validation401 pins that kimi-code login now
// validates the key (it routes through the generic addApikeyAccount, which gates
// on usage_url). A 401 from the usage endpoint rejects before the pool is written.
func TestRunApiKeyLogin_KimiCode_Validation401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`unauthorized`))
	}))
	defer srv.Close()

	t.Setenv("HOME", t.TempDir())
	clitest.SetStdin(t, "bad-key\n")

	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"kimi-code": {Provider: "kimi-code", UsageURL: srv.URL}}}
	err := RunApiKeyLoginWithInput(cfg, "kimi-code", cfg.Providers["kimi-code"], "", "", false)
	if err == nil || !strings.Contains(err.Error(), "validation failed") {
		t.Errorf("kimi-code 401: err=%v want 'validation failed'", err)
	}
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("kimi-code", "kimi-code")
	if len(pool.Accounts) != 0 {
		t.Errorf("kimi-code 401 should not save: %+v", pool.Accounts)
	}
}

// TestDefaultsHaveValidationURLs parses both user-facing default configs and
// asserts the URLs on their exact provider entries. A raw substring check can
// pass when a URL survives only in a comment or is attached to the wrong key.
// The wants are per source: the repo config.yaml is the live shipped example
// (volcengine parked — commented out while its Agent Plan is unused, so it is
// pinned ABSENT there), while the `config init` template still ships it
// active with its validation URL.
func TestDefaultsHaveValidationURLs(t *testing.T) {
	const (
		kimiUsageURL       = "https://api.kimi.com/coding/v1/usages"
		volcengineUsageURL = "https://ark.cn-beijing.volces.com/api/plan/v3/models"
	)
	// Providers moved out of the repo example into the provider.json store:
	// the example must carry NO providers (its new invariant), and the shipped
	// defaults the URL pins protect are the `config init` template's.
	// Tolerant providers-only probe: the provider-free example no longer
	// passes whole-config validation (its providers live in the store).
	example := readLoginRepositoryFile(t, "config.yaml")
	var probe struct {
		Providers map[string]configdomain.Provider `yaml:"providers"`
	}
	if err := yaml.Unmarshal(example, &probe); err != nil {
		t.Fatalf("parse config.yaml: %v", err)
	}
	if len(probe.Providers) != 0 {
		names := make([]string, 0, len(probe.Providers))
		for name := range probe.Providers {
			names = append(names, name)
		}
		sort.Strings(names)
		t.Fatalf("config.yaml carries %d providers (%v) — the example must stay provider-free (provider.json owns them)", len(probe.Providers), names)
	}

	tpl, err := configdomain.LoadConfigFromBytes("config init template", []byte(configdomain.DefaultConfigYAML))
	if err != nil {
		t.Fatalf("parse template: %v", err)
	}
	wants := map[string]string{"kimi-code": kimiUsageURL, "volcengine": volcengineUsageURL}
	for providerName, wantURL := range wants {
		prov, ok := tpl.Providers[providerName]
		if !ok {
			t.Errorf("template: provider %q missing", providerName)
			continue
		}
		if prov.UsageURL != wantURL {
			t.Errorf("template: provider %q usage_url = %q, want %q", providerName, prov.UsageURL, wantURL)
		}
	}
}

func TestRunProviderLogin_VolcengineForwardsKeyIn(t *testing.T) {
	dir := t.TempDir()
	clitest.SetPoolHome(t, dir)
	stubVolcengineValidator(t)
	// Empty AK and SK prompts read from stdin; keyIn must supply the Ark API key.
	clitest.SetStdin(t, "\n\n")

	cfg := &configdomain.Config{
		Listen: "127.0.0.1:1",
		Providers: map[string]configdomain.Provider{
			"volcengine": {Provider: "volcengine"},
		},
	}
	if err := RunProviderLogin(cfg, "volcengine", "ark-key-via-keyin", "lbl", false); err != nil {
		t.Fatalf("RunProviderLogin(volcengine, keyIn): %v", err)
	}
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("volcengine", "volcengine")
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "ark-key-via-keyin" {
		t.Fatalf("pool = %+v, want APIKey=ark-key-via-keyin", pool.Accounts)
	}
}

// cmdlogin_test.go covers the CmdLogin process entry in-process: the usage
// path, a full apikey login through the flag/dispatch wiring, the --from-env
// branch, and RunProviderLogin's volcengine dispatch. The log.Fatal error
// paths stay subprocess-covered in internal/cli/login_cmd_test.go.

// writeLoginConfig writes a minimal one-provider config and returns its path.
// baseURL is wired as the provider's openai_base_url (required by config
// validation) so the login-time key validation probes the mock, never a real
// endpoint.
func writeLoginConfig(t *testing.T, baseURL string) string {
	t.Helper()
	yaml := `listen: 127.0.0.1:1
providers:
  zhipu:
    provider_id: zhipu
    openai_base_url: ` + baseURL + `
    models: [glm-x]
routes:
  glm-x:
    - {provider: zhipu, model: glm-x, priority: 1}
`
	return clitest.WriteTempConfig(t, yaml)
}

// TestCmdLogin_NoProviderPrintsUsage covers the no-positional path: usage +
// provider list on stdout, no login attempted, no exit.
func TestCmdLogin_NoProviderPrintsUsage(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer up.Close()
	cfgPath := writeLoginConfig(t, up.URL)
	out := clitest.GrabStdout(t, func() {
		CmdLogin([]string{"--config", cfgPath})
	})
	if !strings.Contains(out, "usage: model-proxy login") || !strings.Contains(out, "zhipu (provider=zhipu)") {
		t.Errorf("usage output missing usage line or provider list:\n%s", out)
	}
	// No login attempted → no pool file.
	if _, err := os.Stat(filepath.Join(accounts.HomeDir(), ".model-proxy", "zhipu_apikeys.json")); !os.IsNotExist(err) {
		t.Errorf("no-provider path must not write a pool (err=%v)", err)
	}
}

// TestCmdLogin_ApiKeyLoginSavesPool drives the full process entry: config load
// → credentials mode → apikey dispatch → stdin key prompt → pool save → daemon
// nudge (no-op without a pid file).
func TestCmdLogin_ApiKeyLoginSavesPool(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer up.Close()
	cfgPath := writeLoginConfig(t, up.URL)
	clitest.SetStdin(t, "sk-cmd-login-key\n")

	CmdLogin([]string{"--config", cfgPath, "zhipu", "--label", "team"})

	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil {
		t.Fatalf("load pool: %v", err)
	}
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "sk-cmd-login-key" || pool.Accounts[0].Label != "team" {
		t.Fatalf("pool after CmdLogin = %+v, want one account {key:sk-cmd-login-key label:team}", pool.Accounts)
	}
}

// TestCmdLogin_FromEnvLogin covers the --from-env branch of the CmdLogin
// dispatch (no stdin key prompt; key comes from the environment).
func TestCmdLogin_FromEnvLogin(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	t.Setenv("MP_CMD_LOGIN_KEY", "sk-from-env-key")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer up.Close()
	cfgPath := writeLoginConfig(t, up.URL)

	CmdLogin([]string{"--config", cfgPath, "zhipu", "--from-env", "MP_CMD_LOGIN_KEY", "--label", "env-team"})

	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil {
		t.Fatalf("load pool: %v", err)
	}
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "sk-from-env-key" || pool.Accounts[0].Label != "env-team" {
		t.Fatalf("pool after --from-env CmdLogin = %+v", pool.Accounts)
	}
}

// TestRunProviderLogin_VolcengineDispatch covers the default→volcengine branch
// of the provider dispatch: all three triple values are prompted on stdin when
// not passed, then the pool-aware save runs.
func TestRunProviderLogin_VolcengineDispatch(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	stubVolcengineValidator(t)
	clitest.SetStdin(t, "ark-key\nAK9\nSK9\n")
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"vol": {Provider: "volcengine"}}}

	if err := RunProviderLogin(cfg, "vol", "", "lbl", false); err != nil {
		t.Fatalf("RunProviderLogin volcengine: %v", err)
	}
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("vol", "volcengine")
	if err != nil {
		t.Fatalf("load pool: %v", err)
	}
	if len(pool.Accounts) != 1 {
		t.Fatalf("want 1 account, got %+v", pool.Accounts)
	}
	a := pool.Accounts[0]
	if a.APIKey != "ark-key" || a.AccessKey != "AK9" || a.SecretKey != "SK9" || a.Label != "lbl" {
		t.Fatalf("saved triple = %+v", a)
	}
}

// TestRunProviderLogin_ApiKeyDispatch covers the default apikey branch of the
// provider dispatch with the key passed directly (no prompt).
func TestRunProviderLogin_ApiKeyDispatch(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}}

	if err := RunProviderLogin(cfg, "zhipu", "sk-direct", "", false); err != nil {
		t.Fatalf("RunProviderLogin apikey: %v", err)
	}
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil {
		t.Fatalf("load pool: %v", err)
	}
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "sk-direct" {
		t.Fatalf("pool after apikey dispatch = %+v", pool.Accounts)
	}
}

func TestCLI_LoginUnknownProvider(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	_, stderr, code := clitest.RunCLI(t, "login", cfg, "nope")
	if code == 0 {
		t.Error("login nope: exit=0 want non-zero")
	}
	if !strings.Contains(stderr, "unknown provider") {
		t.Errorf("login nope stderr missing 'unknown provider':\n%s", stderr)
	}
}

// --- login credential import (--from-codex / --from-env) -------------------
//
// Subprocess coverage for the flag wiring in clilogin.CmdLogin. All
// credentials are synthetic fixtures under a pinned temp HOME; the only
// network touched is a loopback httptest validation server.

// loginImportConfig builds a config with a codex provider and a zhipu
// provider whose usage_url points at the given validation server.
func loginImportConfig(usageURL string) string {
	return `listen: 127.0.0.1:15721
providers:
  codex:
    provider_id: codex
    openai_base_url: https://chatgpt.com/backend-api/codex
  zhipu:
    provider_id: zhipu
    openai_base_url: https://example.invalid/v1
    usage_url: ` + usageURL + `
`
}

func TestCLI_LoginFromEnv(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	cfg := clitest.WriteTempConfig(t, loginImportConfig(srv.URL))
	home := t.TempDir()
	t.Setenv("MP_CLI_FROM_ENV_KEY", "env-key-abc")

	stdout, stderr, code := clitest.RunCLIWithHome(t, home, "login", cfg, "zhipu", "--from-env", "MP_CLI_FROM_ENV_KEY", "--label", "env")
	if code != 0 {
		t.Fatalf("login --from-env: exit=%d stderr=%s", code, stderr)
	}
	if strings.Contains(stdout, "env-key-abc") || strings.Contains(stderr, "env-key-abc") {
		t.Errorf("key value must never be echoed:\nstdout=%s\nstderr=%s", stdout, stderr)
	}
	// Pool file written with the env key + label.
	data, err := os.ReadFile(filepath.Join(home, ".model-proxy", "zhipu_apikeys.json"))
	if err != nil {
		t.Fatalf("pool file not written: %v", err)
	}
	var pool struct {
		Accounts []struct {
			Label  string `json:"label"`
			APIKey string `json:"api_key"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(data, &pool); err != nil {
		t.Fatalf("parse pool: %v", err)
	}
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "env-key-abc" || pool.Accounts[0].Label != "env" {
		t.Fatalf("pool wrong: %+v", pool.Accounts)
	}
}

func TestCLI_LoginFromEnv_MissingVar(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, loginImportConfig(""))
	t.Setenv("MP_CLI_MISSING_KEY", "")
	_, stderr, code := clitest.RunCLI(t, "login", cfg, "zhipu", "--from-env", "MP_CLI_MISSING_KEY")
	if code == 0 {
		t.Fatal("login --from-env with empty var: exit=0 want non-zero")
	}
	if !strings.Contains(stderr, "MP_CLI_MISSING_KEY") {
		t.Errorf("stderr must name the variable:\n%s", stderr)
	}
}

func TestCLI_LoginFromCodex(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, loginImportConfig(""))
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	authJSON := `{"OPENAI_API_KEY": null, "tokens": {"id_token": "FIXTURE-ID", "access_token": "FIXTURE-ACCESS", "refresh_token": "FIXTURE-REFRESH", "account_id": "acct-fixture-1234567890"}, "last_refresh": "2026-08-01T02:03:04Z"}`
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(authJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := clitest.RunCLIWithHome(t, home, "login", cfg, "codex", "--from-codex")
	if code != 0 {
		t.Fatalf("login --from-codex: exit=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "refresh") {
		t.Errorf("stdout missing refresh-on-demand note:\n%s", stdout)
	}
	for _, secret := range []string{"FIXTURE-ID", "FIXTURE-ACCESS", "FIXTURE-REFRESH", "acct-fixture-1234567890"} {
		if strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
			t.Errorf("output leaks fixture material:\nstdout=%s\nstderr=%s", stdout, stderr)
		}
	}
	pool, err := accounts.NewStore(home).Load("codex", "codex")
	if err != nil || len(pool.Accounts) != 1 || !accounts.IsOAuthAccount(pool.Accounts[0]) {
		t.Fatalf("codex pool = %+v, %v (want one oauth-kind account)", pool, err)
	}
	data := pool.Accounts[0].OAuth
	if len(data) == 0 {
		t.Fatal("pool entry carries no oauth blob")
	}
	var af struct {
		AuthMode string `json:"auth_mode"`
		Tokens   struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			IDToken      string `json:"id_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
		LastRefresh string `json:"last_refresh"`
	}
	if err := json.Unmarshal(data, &af); err != nil {
		t.Fatalf("parse written auth file: %v", err)
	}
	if af.AuthMode != "chatgpt" || af.Tokens.AccessToken != "FIXTURE-ACCESS" ||
		af.Tokens.RefreshToken != "FIXTURE-REFRESH" || af.Tokens.IDToken != "FIXTURE-ID" ||
		af.Tokens.AccountID != "acct-fixture-1234567890" || af.LastRefresh != "2026-08-01T02:03:04Z" {
		t.Fatalf("written auth file wrong: %+v", af)
	}
}

func TestCLI_LoginFromCodex_MissingFile(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, loginImportConfig(""))
	_, stderr, code := clitest.RunCLI(t, "login", cfg, "codex", "--from-codex")
	if code == 0 {
		t.Fatal("login --from-codex without auth.json: exit=0 want non-zero")
	}
	if !strings.Contains(stderr, ".codex/auth.json") {
		t.Errorf("stderr must name the missing file:\n%s", stderr)
	}
}

func TestCLI_LoginFromCodex_WrongProvider(t *testing.T) {
	cfg := clitest.WriteTempConfig(t, loginImportConfig(""))
	_, stderr, code := clitest.RunCLI(t, "login", cfg, "zhipu", "--from-codex")
	if code == 0 {
		t.Fatal("login zhipu --from-codex: exit=0 want non-zero")
	}
	if !strings.Contains(stderr, "--from-codex is only valid for codex") {
		t.Errorf("stderr mismatch:\n%s", stderr)
	}
}

// import_test.go covers the credential-import paths: `login codex
// --from-codex` (official codex CLI auth.json) and `login <provider>
// --from-env*` (environment variables). All fixtures are synthetic — no real
// credential file is ever read, and every assertion on error/output text
// verifies that secret VALUES never leak into messages.

const (
	fixtureAccessToken  = "FIXTURE-ACCESS-TOKEN-VALUE"
	fixtureRefreshToken = "FIXTURE-REFRESH-TOKEN-VALUE"
	fixtureIDToken      = "FIXTURE-ID-TOKEN-VALUE"
	fixtureAccountID    = "acct-fixture-1234567890"
)

// writeCodexCLIAuthFile plants a synthetic ~/.codex/auth.json under home.
func writeCodexCLIAuthFile(t *testing.T, home, body string) string {
	t.Helper()
	path := filepath.Join(home, ".codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func validCodexCLIAuthJSON() string {
	return `{
  "OPENAI_API_KEY": null,
  "tokens": {
    "id_token": "` + fixtureIDToken + `",
    "access_token": "` + fixtureAccessToken + `",
    "refresh_token": "` + fixtureRefreshToken + `",
    "account_id": "` + fixtureAccountID + `"
  },
  "last_refresh": "2026-08-01T02:03:04Z"
}`
}

// readWrittenCodexPoolBlob loads the codex OAuth pool under home and returns
// the single account's blob parsed as CodexAuthFile.
func readWrittenCodexPoolBlob(t *testing.T, home, provName string) *provider.CodexAuthFile {
	t.Helper()
	pool, err := accounts.NewStore(home).Load(provName, "codex")
	if err != nil || len(pool.Accounts) != 1 || !accounts.IsOAuthAccount(pool.Accounts[0]) {
		t.Fatalf("codex pool = %+v, %v (want one oauth-kind account)", pool, err)
	}
	var af provider.CodexAuthFile
	if err := json.Unmarshal(pool.Accounts[0].OAuth, &af); err != nil {
		t.Fatalf("blob unreadable: %v", err)
	}
	return &af
}

// --- --from-codex ---

func TestRunCodexImport_OK(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeCodexCLIAuthFile(t, home, validCodexCLIAuthJSON())

	out := clitest.GrabStdout(t, func() {
		if err := RunCodexImport("codex"); err != nil {
			t.Fatalf("RunCodexImport: %v", err)
		}
	})

	// The import lands in the OAuth POOL: one oauth-kind entry whose blob is
	// the CodexAuthFile.
	af := readWrittenCodexPoolBlob(t, home, "codex")
	if af.AuthMode != "chatgpt" {
		t.Errorf("auth_mode = %q, want chatgpt", af.AuthMode)
	}
	if af.Tokens.AccessToken != fixtureAccessToken ||
		af.Tokens.RefreshToken != fixtureRefreshToken ||
		af.Tokens.IDToken != fixtureIDToken ||
		af.Tokens.AccountID != fixtureAccountID {
		t.Errorf("written tokens mismatch: %+v", af.Tokens)
	}
	if af.LastRefresh != "2026-08-01T02:03:04Z" {
		t.Errorf("last_refresh = %q, want preserved from source", af.LastRefresh)
	}
	// UX: expiry note + masked account id; no raw token material in output.
	if !strings.Contains(out, "refresh") {
		t.Errorf("stdout missing refresh-on-demand note:\n%s", out)
	}
	if strings.Contains(out, fixtureAccountID) {
		t.Errorf("stdout leaks full account_id:\n%s", out)
	}
	for _, secret := range []string{fixtureAccessToken, fixtureRefreshToken, fixtureIDToken} {
		if strings.Contains(out, secret) {
			t.Errorf("stdout leaks token material:\n%s", out)
		}
	}
}

func TestRunCodexImport_RenamedProviderWritesConfigNameFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeCodexCLIAuthFile(t, home, validCodexCLIAuthJSON())

	if err := RunCodexImport("codex-work"); err != nil {
		t.Fatalf("RunCodexImport: %v", err)
	}
	// A renamed instance pools under ITS config name (codex-work_apikeys.json).
	if _, err := os.Stat(filepath.Join(home, ".model-proxy", "codex-work_apikeys.json")); err != nil {
		t.Fatalf("renamed instance must pool as codex-work_apikeys.json: %v", err)
	}
}

func TestRunCodexImport_MissingFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	err := RunCodexImport("codex")
	if err == nil {
		t.Fatal("want error for missing auth.json")
	}
	if !strings.Contains(err.Error(), ".codex/auth.json") || !strings.Contains(err.Error(), "codex login") {
		t.Errorf("error should name the missing path and the remedy: %v", err)
	}
	// Nothing written.
	if _, statErr := os.Stat(filepath.Join(home, ".model-proxy", "codex_apikeys.json")); !os.IsNotExist(statErr) {
		t.Errorf("pool file must not be created on failed import")
	}
}

func TestRunCodexImport_CorruptJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeCodexCLIAuthFile(t, home, "{ this is not json "+fixtureAccessToken)

	err := RunCodexImport("codex")
	if err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("err = %v, want 'not valid JSON'", err)
	}
	if strings.Contains(err.Error(), fixtureAccessToken) {
		t.Errorf("error must not quote file content: %v", err)
	}
}

func TestRunCodexImport_MissingTokenNamesField(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeCodexCLIAuthFile(t, home, `{
  "OPENAI_API_KEY": null,
  "tokens": {"id_token": "`+fixtureIDToken+`", "access_token": "`+fixtureAccessToken+`", "account_id": "`+fixtureAccountID+`"}
}`)

	err := RunCodexImport("codex")
	if err == nil || !strings.Contains(err.Error(), "tokens.refresh_token") {
		t.Fatalf("err = %v, want 'tokens.refresh_token' named", err)
	}
	for _, secret := range []string{fixtureAccessToken, fixtureIDToken, fixtureAccountID} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaks fixture value: %v", err)
		}
	}
}

func TestRunCodexImport_APIKeyModeRejected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeCodexCLIAuthFile(t, home, `{"OPENAI_API_KEY": "sk-fixture-secret", "tokens": null}`)

	err := RunCodexImport("codex")
	if err == nil || !strings.Contains(err.Error(), "apikey-mode") {
		t.Fatalf("err = %v, want apikey-mode hint", err)
	}
	if strings.Contains(err.Error(), "sk-fixture-secret") {
		t.Errorf("error leaks OPENAI_API_KEY value: %v", err)
	}
}

// --- --from-env ---

func TestEnvCredentials(t *testing.T) {
	t.Setenv("MP_LOGIN_KEY", "  key-value  ")
	t.Setenv("MP_LOGIN_AK", "ak-value")
	t.Setenv("MP_LOGIN_SK", "sk-value")
	t.Setenv("MP_LOGIN_EMPTY", "   ")

	key, ak, sk, err := envCredentials("MP_LOGIN_KEY", "MP_LOGIN_AK", "MP_LOGIN_SK")
	if err != nil {
		t.Fatalf("envCredentials: %v", err)
	}
	if key != "key-value" || ak != "ak-value" || sk != "sk-value" {
		t.Fatalf("got (%q, %q, %q)", key, ak, sk)
	}

	// Optional ak/sk may be omitted entirely.
	if _, _, _, err := envCredentials("MP_LOGIN_KEY", "", ""); err != nil {
		t.Fatalf("key-only: %v", err)
	}

	// Missing/empty variables are errors naming the VARIABLE, never a value.
	for _, tc := range []struct{ keyVar, akVar, wantName string }{
		{"MP_LOGIN_UNSET", "", "MP_LOGIN_UNSET"},
		{"MP_LOGIN_EMPTY", "", "MP_LOGIN_EMPTY"},
		{"MP_LOGIN_KEY", "MP_LOGIN_UNSET", "MP_LOGIN_UNSET"},
	} {
		_, _, _, err := envCredentials(tc.keyVar, tc.akVar, "")
		if err == nil || !strings.Contains(err.Error(), tc.wantName) {
			t.Errorf("envCredentials(%q, %q): err = %v, want %q named", tc.keyVar, tc.akVar, err, tc.wantName)
		}
	}
}

func TestRunFromEnvLogin_ApiKeyProvider(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	t.Setenv("MP_LOGIN_ZHIPU", "env-key-123")
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"zhipu": {Provider: "zhipu"}}}

	if err := runFromEnvLogin(cfg, "zhipu", cfg.Providers["zhipu"], "MP_LOGIN_ZHIPU", "", "", "team", false); err != nil {
		t.Fatalf("runFromEnvLogin: %v", err)
	}
	pool, err := accounts.NewStore(accounts.HomeDir()).Load("zhipu", "zhipu")
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "env-key-123" || pool.Accounts[0].Label != "team" {
		t.Fatalf("pool wrong: %+v", pool.Accounts)
	}
}

func TestRunFromEnvLogin_RejectedForOAuthProviders(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"codex": {Provider: "codex"},
		"aqp":   {Provider: "aqp"},
	}}
	if err := runFromEnvLogin(cfg, "codex", cfg.Providers["codex"], "MP_LOGIN_ZHIPU", "", "", "", false); err == nil || !strings.Contains(err.Error(), "--from-codex") {
		t.Errorf("codex: err = %v, want --from-codex hint", err)
	}
	if err := runFromEnvLogin(cfg, "aqp", cfg.Providers["aqp"], "MP_LOGIN_ZHIPU", "", "", "", false); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("aqp: err = %v, want not supported", err)
	}
}

func TestRunFromEnvLogin_FlagValidation(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"zhipu": {Provider: "zhipu"},
		"vol":   {Provider: "volcengine"},
	}}
	// ak/sk flags require --from-env.
	if err := runFromEnvLogin(cfg, "vol", cfg.Providers["vol"], "", "MP_A", "", "", false); err == nil || !strings.Contains(err.Error(), "--from-env is required") {
		t.Errorf("ak without key var: err = %v", err)
	}
	// ak/sk flags are volcengine-only.
	if err := runFromEnvLogin(cfg, "zhipu", cfg.Providers["zhipu"], "MP_K", "MP_A", "", "", false); err == nil || !strings.Contains(err.Error(), "only valid for volcengine") {
		t.Errorf("ak on zhipu: err = %v", err)
	}
}

func TestRunVolcengineLoginFromEnv_Triple(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	stubVolcengineValidator(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer up.Close()
	cfg, _ := configdomain.LoadConfigFromBytes("test", []byte("providers:\n  vol:\n    provider_id: volcengine\n    openai_base_url: https://x\n    usage_url: "+up.URL+"\n"))
	prov := cfg.Providers["vol"]

	if err := runVolcengineLoginFromEnv(cfg, "vol", prov, "ark-key", "AK9", "SK9", "volc-label", false); err != nil {
		t.Fatalf("runVolcengineLoginFromEnv: %v", err)
	}
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("vol", "volcengine")
	if len(pool.Accounts) != 1 {
		t.Fatalf("want 1 account: %+v", pool.Accounts)
	}
	a := pool.Accounts[0]
	if a.APIKey != "ark-key" || a.AccessKey != "AK9" || a.SecretKey != "SK9" || a.Label != "volc-label" {
		t.Fatalf("triple/label not saved: %+v", a)
	}
}

// TestRunVolcengineLoginFromEnv_NoAKSKPins pins that the env path never
// prompts for AK/SK: a chat-only login (key only) must succeed with stdin
// closed, and the AK/SK validator must not run.
func TestRunVolcengineLoginFromEnv_NoAKSKPins(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer up.Close()
	cfg, _ := configdomain.LoadConfigFromBytes("test", []byte("providers:\n  vol:\n    provider_id: volcengine\n    openai_base_url: https://x\n    usage_url: "+up.URL+"\n"))
	prov := cfg.Providers["vol"]

	orig := logincore.VolcengineAKSKValidator
	defer func() { logincore.VolcengineAKSKValidator = orig }()
	logincore.VolcengineAKSKValidator = func(string, string) error {
		t.Fatal("validator must not run when AK/SK absent")
		return nil
	}
	// stdin at EOF: any prompt would fail the save.
	clitest.SetStdin(t, "")

	if err := runVolcengineLoginFromEnv(cfg, "vol", prov, "ark-key", "", "", "", false); err != nil {
		t.Fatalf("chat-only env login: %v", err)
	}
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("vol", "volcengine")
	if len(pool.Accounts) != 1 || pool.Accounts[0].APIKey != "ark-key" || pool.Accounts[0].AccessKey != "" {
		t.Fatalf("chat-only account wrong: %+v", pool.Accounts)
	}
}

func TestRunVolcengineLoginFromEnv_PartialAKSKRejected(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"vol": {Provider: "volcengine"}}}
	prov := cfg.Providers["vol"]
	err := runVolcengineLoginFromEnv(cfg, "vol", prov, "ark-key", "AK9", "", "", false)
	if err == nil || !strings.Contains(err.Error(), "both be set") {
		t.Fatalf("err = %v, want 'both be set'", err)
	}
}

// TestRunVolcengineLoginFromEnv_ReplaceConfirmPrompt covers the only stdin
// interaction of the env path: an existing id with replace=false prompts
// "[y/N]"; "y" confirms and the core overwrites the triple in place.
func TestRunVolcengineLoginFromEnv_ReplaceConfirmPrompt(t *testing.T) {
	clitest.SetPoolHome(t, t.TempDir())
	stubVolcengineValidator(t)
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"vol": {Provider: "volcengine"}}}
	prov := cfg.Providers["vol"]
	if err := runVolcengineLoginFromEnv(cfg, "vol", prov, "old-ark", "AK9", "old-sk", "first", false); err != nil {
		t.Fatal(err)
	}

	clitest.SetStdin(t, "y\n")

	if err := runVolcengineLoginFromEnv(cfg, "vol", prov, "new-ark", "AK9", "new-sk", "renamed", false); err != nil {
		t.Fatalf("confirmed replace: %v", err)
	}
	pool, _ := accounts.NewStore(accounts.HomeDir()).Load("vol", "volcengine")
	if len(pool.Accounts) != 1 {
		t.Fatalf("confirmed replace should keep size 1: %+v", pool.Accounts)
	}
	a := pool.Accounts[0]
	if a.APIKey != "new-ark" || a.SecretKey != "new-sk" || a.Label != "renamed" {
		t.Fatalf("confirmed replace did not overwrite: %+v", a)
	}
}
