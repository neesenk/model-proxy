package app

import (
	"bytes"
	"encoding/json"
	"io"
	"model-proxy/internal/accounts"
	"model-proxy/internal/appapi"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	"model-proxy/internal/providerstore"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// ---- web_config_test.go ----

func TestConfigPutValid(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	original := []byte("listen: 127.0.0.1:17000\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n")
	os.WriteFile(cfgPath, original, 0o644)

	w, p := newTestWeb(t)
	w.configFile = cfgPath
	edited := []byte("listen: 127.0.0.1:17001\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n")
	rec := httptest.NewRecorder()
	body := `{"yaml":"` + strings.ReplaceAll(strings.ReplaceAll(string(edited), "\n", "\\n"), `"`, `\"`) + `"}`
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	got, _ := os.ReadFile(cfgPath)
	if !bytes.Equal(got, edited) {
		t.Errorf("config not written; got %q want %q", got, edited)
	}
	bak := readLatestBackup(t, cfgPath)
	if !bytes.Equal(bak, original) {
		t.Errorf("backup not original; got %q", bak)
	}
	// reload happened: p.cfg.Listen updated.
	if p.cfg.Listen != "127.0.0.1:17001" {
		t.Errorf("reload did not apply: listen=%q", p.cfg.Listen)
	}
}

func TestConfigPutInvalidNoWrite(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	original := []byte("listen: 127.0.0.1:17000\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n")
	os.WriteFile(cfgPath, original, 0o644)

	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	// invalid: route references a missing provider
	bad := []byte("listen: 127.0.0.1:17000\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\nroutes:\n  m: [{provider: ghost, model: m}]\n")
	rec := httptest.NewRecorder()
	body := `{"yaml":"` + strings.ReplaceAll(strings.ReplaceAll(string(bad), "\n", "\\n"), `"`, `\"`) + `"}`
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config", strings.NewReader(body)))
	if rec.Code != 400 {
		t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}
	got, _ := os.ReadFile(cfgPath)
	if !bytes.Equal(got, original) {
		t.Errorf("invalid write should not touch config; got %q", got)
	}
	if entries, _ := os.ReadDir(filepath.Join(filepath.Dir(cfgPath), ".model-proxy", "back")); len(entries) != 0 {
		t.Errorf("invalid write should not create a backup; .model-proxy/back/ has %d entries", len(entries))
	}
}

// readLatestBackup returns the contents of the most recent backup in the
// `.model-proxy/back/` directory sibling of cfgPath (timestamped names sort
// lexically = chronologically). Fails the test if no backup exists.
func readLatestBackup(t *testing.T, cfgPath string) []byte {
	t.Helper()
	dir := filepath.Join(filepath.Dir(cfgPath), ".model-proxy", "back")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("no backup dir %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		t.Fatalf("no backup in %s", dir)
	}
	sort.Strings(names)
	b, err := os.ReadFile(filepath.Join(dir, names[len(names)-1]))
	if err != nil {
		t.Fatalf("read backup %s: %v", names[len(names)-1], err)
	}
	return b
}

func TestConfigEditPreservesComments(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	original := []byte("# top comment\nlisten: 127.0.0.1:17000 # inline\n# scheduling block\nscheduling:\n  circuit_threshold: 3\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n")
	os.WriteFile(cfgPath, original, 0o644)
	w, p := newTestWeb(t)
	w.configFile = cfgPath

	rec := httptest.NewRecorder()
	body := `{"kind":"scheduling","data":{"circuit_threshold":5}}`
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	got, _ := os.ReadFile(cfgPath)
	gs := string(got)
	if !strings.Contains(gs, "# top comment") {
		t.Errorf("top comment lost:\n%s", gs)
	}
	if !strings.Contains(gs, "# scheduling block") {
		t.Errorf("scheduling comment lost:\n%s", gs)
	}
	if !strings.Contains(gs, "circuit_threshold: 5") {
		t.Errorf("threshold not updated to 5:\n%s", gs)
	}
	if p.cfg.Scheduling.CircuitThreshold != 5 {
		t.Errorf("reload did not apply threshold 5: %d", p.cfg.Scheduling.CircuitThreshold)
	}
}

func TestConfigEditGeneral(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("listen: 127.0.0.1:17000\nlog_level: info\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit", strings.NewReader(`{"kind":"general","data":{"listen":"127.0.0.1:18000"}}`)))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	got, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(got), "listen: 127.0.0.1:18000") {
		t.Errorf("listen not updated:\n%s", got)
	}
}

// TestConfigEditUnknownKind asserts a bogus kind returns 400, not 500 or a
// panic. provider/route are valid kinds as of Task 9
// (covered by TestConfigEditProviderBilling / TestConfigEditRouteCRUD), so this
// test now only covers the genuinely unknown case.
func TestConfigEditUnknownKind(t *testing.T) {
	w, _ := newTestWeb(t)
	for _, kind := range []string{"bogus"} {
		rec := httptest.NewRecorder()
		body := `{"kind":"` + kind + `","name":"x","data":{}}`
		serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit", strings.NewReader(body)))
		if rec.Code != 400 {
			t.Errorf("kind=%s status=%d want 400 body=%s", kind, rec.Code, rec.Body.String())
		}
	}
}

func TestConfigEditProviderBilling(t *testing.T) {
	// Per-test HOME: provider edits persist into the provider.json store.
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("providers:\n  deepseek:\n    provider_id: deepseek\n    openai_base_url: https://api.deepseek.com\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit",
		strings.NewReader(`{"kind":"provider","name":"deepseek","data":{"billing":"plan"}}`)))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	store, err := providerstore.Load(providerstore.Path())
	if err != nil {
		t.Fatalf("load store: %v", err)
	}
	if store["deepseek"].Billing != "plan" {
		t.Errorf("store billing = %q, want plan (store: %+v)", store["deepseek"].Billing, store)
	}
}

// TestConfigEditProviderModels asserts the provider form's models field writes a
// models: sequence (one entry per array element) under providers.<name>, and
// that an absent models key leaves an existing list untouched.
func TestConfigEditProviderModels(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("providers:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n    models:\n      - glm-4.5\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath

	// Set models to a new list -> the old entry is replaced, order preserved.
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit",
		strings.NewReader(`{"kind":"provider","name":"zhipu","data":{"models":["glm-4.6","glm-4.5-air"]}}`)))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	store := loadProviderStoreForTest(t)
	if got := store["zhipu"].Models; len(got) != 2 || got[0] != "glm-4.6" || got[1] != "glm-4.5-air" {
		t.Errorf("store models = %v, want [glm-4.6 glm-4.5-air]", got)
	}

	// An edit WITHOUT models must leave the list intact (non-destructive).
	rec2 := httptest.NewRecorder()
	serveWeb(w, rec2, httptest.NewRequest("POST", "/api/config/edit",
		strings.NewReader(`{"kind":"provider","name":"zhipu","data":{"billing":"plan"}}`)))
	if rec2.Code != 200 {
		t.Fatalf("status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	store = loadProviderStoreForTest(t)
	if got := store["zhipu"].Models; len(got) != 2 || got[0] != "glm-4.6" {
		t.Errorf("models dropped by a models-less edit: %v", got)
	}
}

func loadProviderStoreForTest(t *testing.T) map[string]configdomain.Provider {
	t.Helper()
	store, err := providerstore.Load(providerstore.Path())
	if err != nil {
		t.Fatalf("load provider store: %v", err)
	}
	return store
}

// TestConfigGetProviderModels asserts /api/config surfaces provider_models
// (name -> models list) so the Provider form can prefill.
func TestConfigGetProviderModels(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("listen: 127.0.0.1:0\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n    models:\n      - glm-4.5\n      - glm-4.6\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("GET", "/api/config", nil))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ProviderModels map[string][]string `json:"provider_models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v body=%s", err, rec.Body.String())
	}
	got := resp.ProviderModels["zhipu"]
	want := []string{"glm-4.5", "glm-4.6"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("provider_models[zhipu] = %v, want %v", got, want)
	}
}

// TestConfigGetRoutes asserts /api/config surfaces structured routes
// (exposed -> [{provider, model, priority}]) so the Routes form can prefill +
// edit each route's targets as provider/model/priority rows. A target that
// omits priority inherits its provider's priority (0 when the provider sets
// none either).
func TestConfigGetRoutes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("listen: 127.0.0.1:0\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n  deepseek:\n    provider_id: deepseek\n    openai_base_url: https://y\nroutes:\n  glm-4.6:\n    - {provider: zhipu, model: glm-4.6, priority: 1}\n    - {provider: deepseek, model: deepseek-chat}\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("GET", "/api/config", nil))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Routes map[string][]struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Priority int    `json:"priority"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v body=%s", err, rec.Body.String())
	}
	got := resp.Routes["glm-4.6"]
	if len(got) != 2 {
		t.Fatalf("routes[glm-4.6] = %d targets, want 2", len(got))
	}
	// First target carries an explicit priority; second omits it -> 0.
	if got[0].Provider != "zhipu" || got[0].Model != "glm-4.6" || got[0].Priority != 1 {
		t.Errorf("target[0] = %+v, want zhipu/glm-4.6/priority 1", got[0])
	}
	if got[1].Provider != "deepseek" || got[1].Model != "deepseek-chat" || got[1].Priority != 0 {
		t.Errorf("target[1] = %+v, want deepseek/deepseek-chat/priority 0 (unset)", got[1])
	}
}

// TestConfigEditProviderAddWithProviderID asserts the "add provider" flow
// succeeds: a new provider block must carry provider_id (configuration validation
// rejects an empty one) and openai_base_url. Pre-fix editStructured never wrote
// provider_id, so adding a provider always 400'd with "provider_id is empty".
func TestConfigEditProviderAddWithProviderID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	// Minimal valid config: one existing provider + listen.
	os.WriteFile(cfgPath, []byte("listen: 127.0.0.1:17000\nproviders:\n  deepseek:\n    provider_id: deepseek\n    openai_base_url: https://api.deepseek.com\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit",
		strings.NewReader(`{"kind":"provider","name":"zhipu-work","data":{"provider_id":"zhipu","openai_base_url":"https://open.bigmodel.cn/api/paas/v4","billing":"plan"}}`)))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	store := loadProviderStoreForTest(t)
	added := store["zhipu-work"]
	// The new entry must set provider_id + openai_base_url (validates) and
	// carry the requested billing.
	if added.Provider != "zhipu" || added.OpenAIBaseURL != "https://open.bigmodel.cn/api/paas/v4" || added.Billing != "plan" {
		t.Errorf("added entry = %+v", added)
	}
	// The existing provider must survive (absorbed into the store).
	if _, ok := store["deepseek"]; !ok {
		t.Errorf("existing provider dropped: %+v", store)
	}
}

// TestConfigEditProviderAddMissingProviderID asserts that adding a provider
// WITHOUT provider_id still fails validation (the guard the Web UI relies on),
// and that the on-disk config is unchanged.
// TestConfigEditProviderAddRequiresBaseURL pins the fail-closed guard now
// that provider_id is no longer a form input (a NEW provider defaults to
// static — TestEditConfigProviderAddDefaultsToStatic): an entry with NO
// upstream base URL is still rejected 400 and nothing is written.
func TestConfigEditProviderAddRequiresBaseURL(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	original := []byte("listen: 127.0.0.1:17000\nproviders:\n  deepseek:\n    provider_id: deepseek\n    openai_base_url: https://api.deepseek.com\n")
	os.WriteFile(cfgPath, original, 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit",
		strings.NewReader(`{"kind":"provider","name":"ghost","data":{"billing":"plan"}}`)))
	if rec.Code != 400 {
		t.Fatalf("status=%d want 400 (no base URL), body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "base_url") {
		t.Errorf("error should name the base URL requirement, got: %s", rec.Body.String())
	}
	got, _ := os.ReadFile(cfgPath)
	if !bytes.Equal(got, original) {
		t.Errorf("config changed on a failed validate - should be unchanged:\n%s", got)
	}
}

// TestAccountsListMasked asserts /api/accounts NEVER serializes any secret
// (api_key / access_key / secret_key / SSO cookie) while still emitting the
// real account id (the UI needs it to remove accounts). The acct struct has no
// field for any secret — by construction they can't be serialized — and the
// test verifies the raw api_key string is absent from the body AND the real id
// is present.
func TestConfigEditRouteCRUD(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("providers:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\nroutes:\n  m: [{provider: zhipu, model: m}]\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit",
		strings.NewReader(`{"kind":"route","name":"m","data":{"targets":[{"provider":"zhipu","model":"m","priority":1}]}}`)))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	got, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(got), "priority: 1") {
		t.Errorf("route target not updated:\n%s", got)
	}
}

// TestAccountsAddRemove covers the POST (add) + DELETE (remove) account flows.
// apikey add must validate against usage_url, save to the pool, and trigger a
// best-effort reload (ignored on failure — the account was still persisted).
// aqp/codex add must 400 (they use the async login flow, not the apikey core)
// rather than silently no-op'ing or attempting the apikey path. remove empties
// the pool; an unknown provider add must 404 (route table intact).
// TestConfigEditSchedulingNewIntKey asserts that a structured edit which ADDS a
// brand-new int key (circuit_threshold) to a config with NO scheduling block
// produces a value node whose tag yaml.v3 infers as int (not an explicit !!str).
// Before the scalarNode fix, the new node was !!str "5", yaml.v3 emitted the
// explicit tag, and reload failed "cannot unmarshal !!str 5 into int" (400).
//
// RED-before evidence: with the old scalarNode (Tag: "!!str"), this test fails
// at the status check (got 400 with "cannot unmarshal !!str", want 200) and the
// threshold assertion never runs. After the fix (Tag: ""), yaml.v3 infers int
// from "5" and reload succeeds with CircuitThreshold == 5.
func TestConfigEditSchedulingNewIntKey(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	// Config with NO scheduling block — editScheduling must create both the
	// block and the circuit_threshold key from scratch.
	original := []byte("listen: 127.0.0.1:17000\nproviders:\n  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n")
	os.WriteFile(cfgPath, original, 0o644)
	w, p := newTestWeb(t)
	w.configFile = cfgPath

	rec := httptest.NewRecorder()
	body := `{"kind":"scheduling","data":{"circuit_threshold":5}}`
	serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	// Reload must have decoded the new int key correctly.
	if p.cfg.Scheduling.CircuitThreshold != 5 {
		t.Errorf("reload did not apply threshold 5: %d", p.cfg.Scheduling.CircuitThreshold)
	}
	// The emitted YAML must NOT carry an explicit !!str tag on the value.
	got, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(got), "!!str") {
		t.Errorf("emitted YAML has explicit !!str tag (should infer int):\n%s", got)
	}
}

// TestConfigGetDerivedRoutesAndProviderMeta asserts /api/config surfaces the
// EFFECTIVE route table: models derived from provider model lists (aliases
// applied, priority inherited per provider) alongside explicit routes, plus
// provider_meta (priority + alias) for the UI.
func TestConfigGetDerivedRoutesAndProviderMeta(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("listen: 127.0.0.1:0\nproviders:\n  kimi-code:\n    provider_id: kimi-code\n    openai_base_url: https://x\n    priority: 1\n    alias: {k3: kimi-k3}\n    models: [k3]\n  aqp:\n    provider_id: aqp\n    openai_base_url: https://y\n    priority: 2\n    models: [kimi-k3]\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("GET", "/api/config", nil))
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ProviderMeta map[string]struct {
			Priority int               `json:"priority"`
			Alias    map[string]string `json:"alias"`
		} `json:"provider_meta"`
		Routes map[string][]struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Priority int    `json:"priority"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v body=%s", err, rec.Body.String())
	}
	if pm := resp.ProviderMeta["kimi-code"]; pm.Priority != 1 || pm.Alias["k3"] != "kimi-k3" {
		t.Errorf("provider_meta[kimi-code] = %+v, want priority 1 + alias k3→kimi-k3", pm)
	}
	got := resp.Routes["kimi-k3"]
	if len(got) != 2 {
		t.Fatalf("routes[kimi-k3] = %d targets, want 2 (aggregated): %+v", len(got), got)
	}
	if got[0].Provider != "kimi-code" || got[0].Model != "k3" || got[0].Priority != 1 {
		t.Errorf("target[0] = %+v, want kimi-code/k3 with inherited priority 1", got[0])
	}
	if got[1].Provider != "aqp" || got[1].Model != "kimi-k3" || got[1].Priority != 2 {
		t.Errorf("target[1] = %+v, want aqp/kimi-k3 with provider priority 2", got[1])
	}
	if _, aliasedAway := resp.Routes["k3"]; aliasedAway {
		t.Errorf("aliased-away k3 must not appear as its own route: %+v", resp.Routes)
	}
}

// ---- web_presets_test.go ----

// web_presets_test.go pins the S3 web preset endpoints against the REAL
// proxyWebAPI adapter (not a stub): list derives the shared catalog, and
// AddPreset merges + validates + surfaces ambiguity through the same
// configedit pipeline the CLI uses.

func TestWebPresetsListAndAdd(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("listen: 127.0.0.1:0\nproviders:\n  deepseek: {provider_id: deepseek, openai_base_url: https://d}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := configdomain.LoadConfigFromBytes(cfgPath, mustReadFile(t, cfgPath))
	if err != nil {
		t.Fatalf("base config invalid: %v", err)
	}
	p := newTestProxy(t, cfg)
	w := NewWebServer(p, cfgPath)

	catalog := w.api.Presets()
	if len(catalog) == 0 {
		t.Fatal("Presets() returned an empty catalog")
	}
	found := false
	for _, pr := range catalog {
		if pr.Name == "zhipu" {
			found = true
		}
	}
	if !found {
		t.Fatal("catalog missing zhipu preset")
	}

	// AddPreset merges the preset into the provider store (the yaml's own
	// providers block is absorbed by the same mutation).
	t.Setenv("HOME", t.TempDir())
	genBefore := p.configGeneration.Load()
	if _, _, err := w.api.AddPreset("zhipu"); err != nil {
		t.Fatalf("AddPreset(zhipu): %v", err)
	}
	store := loadProviderStoreForTest(t)
	if _, ok := store["zhipu"]; !ok {
		t.Fatalf("store after AddPreset = %+v, want the zhipu preset entry", store)
	}
	if _, ok := store["deepseek"]; !ok {
		t.Fatalf("store after AddPreset = %+v, want the absorbed deepseek fixture", store)
	}

	// Regression: AddPreset must hot-reload like every other mutation path —
	// the running proxy serves the new provider immediately, not only after
	// some later mutation happens to reload.
	if gen := p.configGeneration.Load(); gen <= genBefore {
		t.Fatalf("config generation after AddPreset = %d, want > %d (no hot-reload)", gen, genBefore)
	}
	p.mu.RLock()
	_, live := p.cfg.Providers["zhipu"]
	p.mu.RUnlock()
	if !live {
		t.Fatal("live config after AddPreset missing zhipu provider (no hot-reload)")
	}

	// Idempotent: second AddPreset succeeds without duplicating.
	if _, _, err := w.api.AddPreset("zhipu"); err != nil {
		t.Fatalf("idempotent AddPreset: %v", err)
	}

	// Unknown preset fails closed.
	if _, _, err := w.api.AddPreset("no-such-preset"); err == nil {
		t.Fatal("unknown preset must error")
	}
}

// TestWebAddPresetSurfacesAmbiguity pins the warning contract: adding a
// preset whose models overlap another configured provider without explicit
// routes returns those models for the UI to surface.
func TestWebAddPresetSurfacesAmbiguity(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	base := "listen: 127.0.0.1:0\nproviders:\n" +
		"  zhipu:\n    provider_id: zhipu\n    openai_base_url: https://x\n    models: [shared-model]\n"
	if err := os.WriteFile(cfgPath, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := configdomain.LoadConfigFromBytes(cfgPath, mustReadFile(t, cfgPath))
	if err != nil {
		t.Fatalf("base config invalid: %v", err)
	}
	p := newTestProxy(t, cfg)
	w := NewWebServer(p, cfgPath)

	// Seed a second provider that also serves shared-model, then add the
	// zhipu preset (template models are disjoint from shared-model, so seed
	// the overlap via deepseek whose template block we merge first).
	if _, _, err := w.api.AddPreset("deepseek"); err != nil {
		t.Fatalf("AddPreset(deepseek): %v", err)
	}
	// Direct the overlap: patch deepseek's models to include shared-model via
	// the structured edit port, then re-derive ambiguity by adding zhipu
	// (already present → merge no-op, ambiguity still computed).
	if err := w.api.EditConfig(editReqForProviderModels("deepseek", "shared-model")); err != nil {
		t.Fatalf("edit deepseek models: %v", err)
	}
	warnings, reloadWarning, err := w.api.AddPreset("zhipu")
	if err != nil {
		t.Fatalf("AddPreset(zhipu): %v", err)
	}
	if reloadWarning != "" {
		t.Fatalf("reload warning on healthy reload = %q, want empty", reloadWarning)
	}
	// zhipu (seeded) serves shared-model; deepseek now also serves it with no
	// explicit route → exactly that model must surface as a warning.
	if len(warnings) != 1 || warnings[0] != "shared-model" {
		t.Fatalf("warnings = %v, want [shared-model]", warnings)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func editReqForProviderModels(provider, model string) appapi.EditRequest {
	return appapi.EditRequest{
		Kind: "provider",
		Name: provider,
		Data: map[string]any{"models": []any{model}},
	}
}

// ---- webapi_docs_contract_test.go ----

// This file pins docs sync for the /api/config surface (docs/web-api.md 契约:
// "新增或修改 /api/* 字段时先更新 docs/web-api.md，再更新前端"): the JSON keys
// the response struct emits must be exactly the keys documented in the
// endpoint table row, in both directions. Adding a field without documenting
// it — or documenting a removed field — fails here.

// documentedConfigKeys extracts the `{a, b, ...}` key list from the
// `| GET | `/api/config` | ... |` row of docs/web-api.md.
func documentedConfigKeys(t *testing.T) map[string]bool {
	t.Helper()
	data, err := os.ReadFile("../../docs/web-api.md")
	if err != nil {
		t.Fatalf("read docs/web-api.md: %v", err)
	}
	var row string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "| GET |") && strings.Contains(line, "`/api/config`") {
			row = line
			break
		}
	}
	if row == "" {
		t.Fatal("docs/web-api.md has no `| GET | `/api/config` |` row — docs contract is blind")
	}
	m := regexp.MustCompile(`\{([^{}]*)\}`).FindStringSubmatch(row)
	if m == nil {
		t.Fatalf("api/config row documents no `{...}` key list: %s", row)
	}
	out := map[string]bool{}
	for _, k := range strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || r == ' ' }) {
		if k != "" {
			out[k] = true
		}
	}
	if len(out) == 0 {
		t.Fatalf("api/config row documents an empty key list: %s", row)
	}
	return out
}

func configDocumentJSONKeys(t *testing.T) map[string]bool {
	t.Helper()
	typ := reflect.TypeOf(appapi.ConfigDocument{})
	out := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("json")
		name := strings.Split(tag, ",")[0]
		if name == "" || name == "-" {
			t.Fatalf("ConfigDocument field %s has no json tag — every field is API surface", typ.Field(i).Name)
		}
		out[name] = true
	}
	return out
}

func TestAPIConfigDocsMatchResponseStruct(t *testing.T) {
	docs := documentedConfigKeys(t)
	code := configDocumentJSONKeys(t)

	var missingDocs, staleDocs []string
	for k := range code {
		if !docs[k] {
			missingDocs = append(missingDocs, k)
		}
	}
	for k := range docs {
		if !code[k] {
			staleDocs = append(staleDocs, k)
		}
	}
	sort.Strings(missingDocs)
	sort.Strings(staleDocs)
	if len(missingDocs) > 0 {
		t.Errorf("GET /api/config emits undocumented field(s) %s — document them in docs/web-api.md first (assets/AGENTS.md rule)", strings.Join(missingDocs, ", "))
	}
	if len(staleDocs) > 0 {
		t.Errorf("docs/web-api.md documents field(s) %s that GET /api/config no longer emits — stale docs?", strings.Join(staleDocs, ", "))
	}
}

// ---- proxy_admin_commands_test.go ----

func TestWebAccountProbeUsesAdminCapabilityAndPreservesResponseShape(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// IDs are derived from credentials (AccountID), like login does.
	accountID := accounts.AccountID("static", accounts.Credentials{APIKey: "test-key"})
	if err := accounts.NewStore(accounts.HomeDir()).Save("up", "static", accounts.Pool{Accounts: []accounts.Account{{
		ID:     accountID,
		APIKey: "test-key",
	}}}); err != nil {
		t.Fatal(err)
	}

	var gotModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode upstream body: %v", err)
		}
		gotModel = body.Model
		if got := r.Header.Get("Authorization"); got != "Bearer TEST" {
			t.Errorf("Authorization = %q, want exact fake-provider header", got)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	p := newTestProxy(t, &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up": {
				Provider:      testProviderID,
				OpenAIBaseURL: upstream.URL,
				Models:        []string{"configured-model"},
			},
		},
	})
	p.mu.Lock()
	// The pool is plural, so the probe resolves the account's virtual key —
	// inject the fake impl under it.
	p.providers = map[string]provider.Provider{"up#" + accountID: &fakeProviderImpl{}}
	p.mu.Unlock()

	w := NewWebServer(p, "test-config.yaml")
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest(
		http.MethodPost,
		"/api/accounts/up/"+accountID+"/test",
		strings.NewReader(""),
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Status     string `json:"status"`
		HTTPStatus int    `json:"http_status"`
		Provider   string `json:"provider"`
		AccountID  string `json:"account_id"`
		Model      string `json:"model"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "ok" || got.HTTPStatus != http.StatusOK ||
		got.Provider != "up" || got.AccountID != accountID ||
		got.Model != "configured-model" || gotModel != "configured-model" {
		t.Fatalf("probe response/upstream mismatch: response=%+v upstreamModel=%q", got, gotModel)
	}
}

// ---- request_body_limit_test.go ----

// TestForward_RequestBodyLimit: the inbound body is fully buffered for routing
// and conversion, so anything over max_request_body_bytes must be rejected with
// 413 BEFORE any routing work. The default cap (64 MiB) must keep ordinary
// requests flowing; an explicit small cap must be honored.
func TestForward_RequestBodyLimit(t *testing.T) {
	base := testConfigYAML("routes:\n  glm: [{provider: zhipu, model: glm}]\n")
	newProxy := func(extra string) *Proxy {
		cfg, err := configdomain.LoadConfigFromBytes("test", []byte(base+extra))
		if err != nil {
			t.Fatal(err)
		}
		return newTestProxy(t, cfg)
	}
	post := func(p *Proxy, pad int) int {
		body := `{"model":"glm","stream":false,"pad":"` + strings.Repeat("x", pad) + `"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		p.Handler(rec, req)
		return rec.Code
	}

	// Default cap: an ordinary request passes the gate, then fails on the
	// unroutable test upstream with a deterministic 502 — exactly that status
	// proves the gate opened (413 = gate rejected; anything else = new bug).
	p := newProxy("")
	if code := post(p, 1024); code != http.StatusBadGateway {
		t.Errorf("default cap: status=%d, want 502 (gate opened, unroutable upstream)", code)
	}

	// Explicit cap: a body larger than the cap is rejected with 413 up front.
	p = newProxy("max_request_body_bytes: 512\n")
	if code := post(p, 2048); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: status=%d, want 413", code)
	}
	// A body under the explicit cap passes the gate (deterministic 502 again).
	if code := post(p, 16); code != http.StatusBadGateway {
		t.Errorf("small body: status=%d, want 502 (gate opened, unroutable upstream)", code)
	}
}

// ---- models_test.go ----

// TestServeModels_ListsExposedModels verifies /v1/models lists exposed model
// names: explicit route keys (including claude-* alias routes) ∪ derived names.
func TestServeModels_ListsExposedModels(t *testing.T) {
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"aqp": {OpenAIBaseURL: "http://x", Provider: "aqp",
				Models: []string{"glm-5.2"}},
		},
		Routes: map[string][]configdomain.RouteTarget{
			"glm-5.2":          {{Provider: "aqp", Model: "glm-5.2"}},
			"claude-opus-4-7":  {{Provider: "aqp", Model: "glm-5.2"}},
			"claude-haiku-4-5": {{Provider: "aqp", Model: "glm-5.2"}},
		},
	}
	loginOAuthFixture(t, "aqp", "aqp")
	p := newTestProxy(t, cfg)
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	resp, err := http.Get(px.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	var list struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("parse: %v body=%s", err, string(body))
	}
	if list.Object != "list" || len(list.Data) != 3 {
		t.Errorf("expected 3 models (1 route + 2 claude alias routes), got %+v", list)
	}
	ids := map[string]bool{}
	for _, m := range list.Data {
		ids[m.ID] = true
	}
	for _, want := range []string{"glm-5.2", "claude-opus-4-7", "claude-haiku-4-5"} {
		if !ids[want] {
			t.Errorf("expected %s in %v", want, ids)
		}
	}
}

// TestServeModels_NoRoutesReturnsEmpty verifies /v1/models returns an empty list
// when there are no routes.
func TestServeModels_NoRoutesReturnsEmpty(t *testing.T) {
	cfg := &configdomain.Config{
		Listen: "127.0.0.1:0",
		Providers: map[string]configdomain.Provider{
			"other": {OpenAIBaseURL: "http://x", Provider: testProviderID},
		},
		Routes: map[string][]configdomain.RouteTarget{},
	}
	loginOAuthFixture(t, "aqp", "aqp")
	p := newTestProxy(t, cfg)
	px := httptest.NewServer(http.HandlerFunc(p.Handler))
	defer px.Close()

	resp, err := http.Get(px.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var list struct {
		Object string `json:"object"`
		Data   []any  `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if list.Object != "list" || len(list.Data) != 0 {
		t.Errorf("expected empty list, got %+v", list)
	}
}

// ---- pprof_endpoint_test.go ----

// TestHandler_PprofEndpointIsOptIn: /debug/pprof/ must be unreachable by
// default (falls through to the unknown-path 502) and served when the proxy
// was constructed with MP_PPROF=1.
func TestHandler_PprofEndpointIsOptIn(t *testing.T) {
	cfg, _ := configdomain.LoadConfigFromBytes("test", []byte(testConfigYAML()))
	get := func(p *Proxy, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		p.Handler(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	p := newTestProxy(t, cfg)
	if rec := get(p, "/debug/pprof/"); rec.Code == http.StatusOK {
		t.Errorf("pprof index served without MP_PPROF: status=%d", rec.Code)
	}

	t.Setenv("MP_PPROF", "1")
	pOn := newTestProxy(t, cfg)
	rec := get(pOn, "/debug/pprof/")
	if rec.Code != http.StatusOK {
		t.Errorf("pprof index: status=%d, want 200", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "profiles") {
		t.Errorf("pprof index body does not look like the profile list: %q", body)
	}
}

// TestConfigSettingsFormRoundTrip exercises the Config-tab settings form end to
// end: GET /api/config projects the scalar blocks, and POST /api/config/edit
// writes request_log/stats/general through the same validate+save+reload
// pipeline (with null deleting a key so the code default applies again).
func TestConfigSettingsFormRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	original := `listen: 127.0.0.1:0
log_level: warn
providers:
  zhipu: {provider_id: zhipu, openai_base_url: https://x}
scheduling:
  circuit_threshold: 7
  sticky_dwell: 2m
request_log:
  enabled: true
  max_file_size: 1048576
stats:
  retention: 720h
`
	if err := os.WriteFile(cfgPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	w, p := newTestWeb(t)
	w.configFile = cfgPath

	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /api/config status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Settings struct {
			LogLevel   string `json:"log_level"`
			Scheduling struct {
				CircuitThreshold  *int   `json:"circuit_threshold"`
				StickyDwell       string `json:"sticky_dwell"`
				QuotaSwitchMargin *int   `json:"quota_switch_margin"`
			} `json:"scheduling"`
			RequestLog struct {
				Enabled     bool  `json:"enabled"`
				MaxFileSize int64 `json:"max_file_size"`
			} `json:"request_log"`
			Stats struct {
				Retention string `json:"retention"`
			} `json:"stats"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode settings: %v body=%s", err, rec.Body.String())
	}
	if got.Settings.LogLevel != "warn" || got.Settings.Scheduling.StickyDwell != "2m" {
		t.Errorf("settings = %+v", got.Settings)
	}
	if got.Settings.Scheduling.CircuitThreshold == nil || *got.Settings.Scheduling.CircuitThreshold != 7 {
		t.Errorf("circuit_threshold = %v", got.Settings.Scheduling.CircuitThreshold)
	}
	if got.Settings.Scheduling.QuotaSwitchMargin != nil {
		t.Errorf("unset quota_switch_margin = %v, want null", *got.Settings.Scheduling.QuotaSwitchMargin)
	}
	if !got.Settings.RequestLog.Enabled || got.Settings.RequestLog.MaxFileSize != 1048576 {
		t.Errorf("request_log = %+v", got.Settings.RequestLog)
	}
	if got.Settings.Stats.Retention != "720h" {
		t.Errorf("stats = %+v", got.Settings.Stats)
	}

	edit := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		serveWeb(w, rec, httptest.NewRequest(http.MethodPost, "/api/config/edit", strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("POST /api/config/edit %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	edit(`{"kind":"scheduling","data":{"circuit_threshold":null,"sticky_dwell":"5m"}}`)
	edit(`{"kind":"stats","data":{"retention":"0"}}`)
	edit(`{"kind":"request_log","data":{"max_file_size":1073741824}}`)

	content, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	if strings.Contains(text, "circuit_threshold") {
		t.Errorf("null edit must delete circuit_threshold:\n%s", text)
	}
	for _, want := range []string{"sticky_dwell: 5m", "max_file_size: 1073741824", `retention: "0"`} {
		if !strings.Contains(text, want) {
			t.Errorf("edited config missing %q:\n%s", want, text)
		}
	}
	// The reload is process-local: the live config must reflect the edits.
	if p.cfg.Scheduling.CircuitThreshold != 0 || p.cfg.Scheduling.StickyDwell != "5m" {
		t.Errorf("reloaded scheduling = %+v", p.cfg.Scheduling)
	}
	if p.cfg.Stats.Retention != "0" {
		t.Errorf("reloaded stats = %+v", p.cfg.Stats)
	}
}

// TestConfigEditProviderProxyAndPriority pins the provider-settings dialog's
// backend: proxy_url set / off / null (= inherit) and priority go through the
// store mutation, null on a provider scalar clears the key instead of
// writing "<nil>", the whole-config validation still rejects junk, and a
// proxy_url that is not a string is refused rather than read as "clear".
func TestConfigEditProviderProxyAndPriority(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("providers:\n  deepseek:\n    provider_id: deepseek\n    openai_base_url: https://api.deepseek.com\n    usage_url: https://api.deepseek.com/user/balance\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	edit := func(data string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		serveWeb(w, rec, httptest.NewRequest("POST", "/api/config/edit",
			strings.NewReader(`{"kind":"provider","name":"deepseek","data":`+data+`}`)))
		return rec
	}
	load := func() configdomain.Provider {
		t.Helper()
		store, err := providerstore.Load(providerstore.Path())
		if err != nil {
			t.Fatalf("load store: %v", err)
		}
		return store["deepseek"]
	}
	if rec := edit(`{"proxy_url":"http://127.0.0.1:7897","priority":3,"usage_url":null}`); rec.Code != 200 {
		t.Fatalf("set: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if e := load(); e.ProxyURL != "http://127.0.0.1:7897" || e.Priority != 3 || e.UsageURL != "" {
		t.Errorf("after set = %+v", e)
	}
	// A proxy_url of the wrong JSON type is neither a URL nor null: it is
	// refused and the setting stays. A failed type assertion used to read as
	// "clear" and answer 200, so a client bug silently moved the provider onto
	// the global chain.
	for _, junk := range []string{`123`, `true`, `{"url":"http://127.0.0.1:7897"}`, `["off"]`} {
		rec := edit(`{"proxy_url":` + junk + `}`)
		if rec.Code != http.StatusBadRequest || load().ProxyURL != "http://127.0.0.1:7897" {
			t.Errorf("proxy_url %s: status=%d proxy=%q, want 400 with the setting untouched (body %s)", junk, rec.Code, load().ProxyURL, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "proxy_url") {
			t.Errorf("proxy_url %s: body = %s, want the refusal to name the key", junk, rec.Body.String())
		}
	}
	if rec := edit(`{"proxy_url":"off"}`); rec.Code != 200 || load().ProxyURL != "off" {
		t.Fatalf("off: status=%d proxy=%q", rec.Code, load().ProxyURL)
	}
	if rec := edit(`{"proxy_url":null}`); rec.Code != 200 || load().ProxyURL != "" {
		t.Fatalf("inherit: status=%d proxy=%q", rec.Code, load().ProxyURL)
	}
	if rec := edit(`{"proxy_url":"not a url"}`); rec.Code == 200 || load().ProxyURL != "" {
		t.Errorf("invalid URL: status=%d proxy=%q (store must be untouched)", rec.Code, load().ProxyURL)
	}
	if rec := edit(`{"priority":-1}`); rec.Code == 200 || load().Priority != 3 {
		t.Errorf("negative priority: status=%d priority=%d", rec.Code, load().Priority)
	}
}

// TestConfigGetProviderMetaExposesSettings: the dialog prefill reads
// provider_meta — proxy_url without its userinfo.
func TestConfigGetProviderMetaExposesSettings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	os.WriteFile(cfgPath, []byte("providers:\n  deepseek:\n    provider_id: deepseek\n    openai_base_url: https://api.deepseek.com\n    proxy_url: http://user:secret@127.0.0.1:7897\n    billing: pay-as-you-go\n"), 0o644)
	w, _ := newTestWeb(t)
	w.configFile = cfgPath
	rec := httptest.NewRecorder()
	serveWeb(w, rec, httptest.NewRequest("GET", "/api/config", nil))
	var doc struct {
		ProviderMeta map[string]struct {
			Priority         int               `json:"priority"`
			ProxyURL         string            `json:"proxy_url"`
			OpenAIBaseURL    string            `json:"openai_base_url"`
			AnthropicBaseURL string            `json:"anthropic_base_url"`
			UsageURL         string            `json:"usage_url"`
			Billing          string            `json:"billing"`
			Alias            map[string]string `json:"alias"`
		} `json:"provider_meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	meta := doc.ProviderMeta["deepseek"]
	metaJSON, _ := json.Marshal(doc.ProviderMeta)
	if meta.ProxyURL != "http://127.0.0.1:7897" || strings.Contains(string(metaJSON), "secret") {
		t.Errorf("provider_meta proxy_url = %q, want the redacted URL (userinfo never reaches the UI)", meta.ProxyURL)
	}
	if meta.OpenAIBaseURL != "https://api.deepseek.com" || meta.Billing != "pay-as-you-go" || meta.UsageURL != "" {
		t.Errorf("meta = %+v", meta)
	}
}
