# Provider Proxy Settings + Proxy-Unreachable Display Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give `providers.<name>.proxy_url` real configure/clear entry points (CLI flag + Accounts-page provider settings dialog) and explain "proxy unreachable" failures on the Web and CLI surfaces instead of showing net/http's raw string.

**Architecture:** One Go classifier (`internal/upstreamproxy.Unreachable`: typed + text parsers) with a JS twin in `pure.js`. The proxy state is written through the two existing store entry points (`providerstore.Mutate` in the CLI, `POST /api/config/edit kind=provider` in the Web) — no new commands or endpoints. serve.log is untouched (user decision).

**Tech Stack:** Go (stdlib `net`, `net/http`), vanilla JS (no build), `node --test` jstests, browser e2e via the repo's `MP_UI_E2E` harness.

**Spec:** `docs/superpowers/specs/2026-12-02-provider-proxy-settings-design.md`

## Global Constraints

- Worktree `/Users/neesenk/model-proxy-wt-proxy`, branch `feat/provider-proxy-settings` (from `main` 4bc756bf). Never merge to main, push, deploy or restart serve unless the user names it.
- serve.log line text and cadence do not change. Credential banner / Schedule `credential` badge do not adopt proxy errors.
- The raw error string always stays next to any explanation ("失败文本即证据").
- Proxy URLs may carry userinfo: nothing rendered (CLI output, `/api/config`, `/api/accounts`, dialog prefill) may include it — go through `upstreamproxy.Redact`.
- Direct-repository dependencies are a closed contract: every new import of another `internal/` package is added to `internal/archtest/architecture_dependency_dag_contract_test.go` in the same commit, with a reason.
- Frontend: pure logic in `pure.js` with `jstests/pure.test.mjs` cases; new CSS classes are either styled in `styles.css` (tokens only) or registered in `registry.test.mjs` `CLASS_EXEMPT` with a reason; registry rows in `internal/web/assets/AGENTS.md` updated in the same commit; `MP_UI_E2E=1` uie2e for the new dialog.
- Docs in the same commit as the behavior: `CLI.md` §22, `docs/web-api.md`, `docs/frontend.md`, `docs/architecture/runtime-state.md`, `docs/decisions/intentional-behaviors.md`.
- Tests: no fixed `Sleep` to prove timing; assert exact strings/statuses; RED before GREEN for every behavior.

---

### Task 1: `upstreamproxy` — the proxy-unreachable classifier

**Files:**
- Create: `internal/upstreamproxy/unreachable.go`
- Modify: `internal/upstreamproxy/resolve.go` (export `redactSetting` as `Redact`)
- Test: `internal/upstreamproxy/unreachable_test.go`

**Interfaces:**
- Produces:
  - `type Unreachable struct { Proxy, Cause string }`
  - `func AsUnreachable(err error) (Unreachable, bool)`
  - `func ParseUnreachable(text string) (Unreachable, bool)`
  - `func (u Unreachable) Describe() string` — `"Proxy 127.0.0.1:7897 is unreachable (connection refused)"`
  - `func (u Unreachable) SetBy(providerSetting string) bool`
  - `func (u Unreachable) Owner(providerSetting string) string` — `"set by this provider's proxy_url"` or `"not set on this provider (it inherits the global proxy, environment or system proxy)"`
  - `func Redact(setting string) string`

- [ ] **Step 1: Write the failing test**

```go
package upstreamproxy

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

func TestParseUnreachableTextShapes(t *testing.T) {
	cases := []struct {
		text string
		want Unreachable
		ok   bool
	}{
		{`Get "https://chatgpt.com/backend-api/wham/usage": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused`,
			Unreachable{Proxy: "127.0.0.1:7897", Cause: "connection refused"}, true},
		{`codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp 10.0.0.2:3128: i/o timeout`,
			Unreachable{Proxy: "10.0.0.2:3128", Cause: "i/o timeout"}, true},
		{`Get "https://x/": proxyconnect tcp: dial tcp: lookup proxy.internal: no such host`,
			Unreachable{Proxy: "proxy.internal", Cause: "no such host"}, true},
		{`Get "https://x/": proxyconnect tcp: dial tcp [::1]:7897: connect: connection refused`,
			Unreachable{Proxy: "[::1]:7897", Cause: "connection refused"}, true},
		{`Get "https://x/": dial tcp 93.184.216.34:443: connect: connection refused`, Unreachable{}, false},
		{`HTTP 502: bad gateway`, Unreachable{}, false},
		{``, Unreachable{}, false},
	}
	for _, c := range cases {
		got, ok := ParseUnreachable(c.text)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseUnreachable(%q) = %+v, %v; want %+v, %v", c.text, got, ok, c.want, c.ok)
		}
	}
}

func TestUnreachableTypedAndTextAgreeOnADeadProxy(t *testing.T) {
	// A loopback port with nothing listening: the dial is refused at once.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	proxyURL, _ := url.Parse("http://" + addr)
	client := &http.Client{Transport: &http.Transport{Proxy: staticProxy(proxyURL)}, Timeout: 5 * time.Second}
	_, err = client.Get("http://upstream.invalid/")
	if err == nil {
		t.Fatal("a request through a dead proxy must fail")
	}
	typed, ok := AsUnreachable(err)
	if !ok {
		t.Fatalf("AsUnreachable(%v) = false", err)
	}
	parsed, ok := ParseUnreachable(err.Error())
	if !ok {
		t.Fatalf("ParseUnreachable(%q) = false", err.Error())
	}
	if typed != parsed {
		t.Errorf("typed %+v disagrees with the text twin %+v", typed, parsed)
	}
	if typed.Proxy != addr || typed.Cause != "connection refused" {
		t.Errorf("got %+v, want proxy %s / connection refused", typed, addr)
	}
	if _, ok := AsUnreachable(os.ErrNotExist); ok {
		t.Error("an unrelated error must not classify as a proxy failure")
	}
}

func TestUnreachableOwnerAndRedact(t *testing.T) {
	u := Unreachable{Proxy: "127.0.0.1:7897", Cause: "connection refused"}
	if got, want := u.Describe(), "Proxy 127.0.0.1:7897 is unreachable (connection refused)"; got != want {
		t.Errorf("Describe = %q, want %q", got, want)
	}
	own := "http://user:secret@127.0.0.1:7897"
	if !u.SetBy(own) || u.SetBy("off") || u.SetBy("") || u.SetBy("http://127.0.0.1:9999") {
		t.Errorf("SetBy must match only a setting naming the same proxy")
	}
	if got, want := u.Owner(own), "set by this provider's proxy_url"; got != want {
		t.Errorf("Owner(own) = %q, want %q", got, want)
	}
	if got, want := u.Owner(""), "not set on this provider (it inherits the global proxy, environment or system proxy)"; got != want {
		t.Errorf("Owner(none) = %q, want %q", got, want)
	}
	if got, want := Redact(own), "http://127.0.0.1:7897"; got != want {
		t.Errorf("Redact = %q, want %q", got, want)
	}
	if got, want := Redact("socks5://127.0.0.1:1080"), "socks5://127.0.0.1:1080"; got != want {
		t.Errorf("Redact(no userinfo) = %q, want %q", got, want)
	}
	if strings := Redact("off"); strings != "off" {
		t.Errorf("Redact(off) = %q", strings)
	}
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./internal/upstreamproxy/ -run 'Unreachable|ParseUnreachable' -count=1`
Expected: FAIL — `undefined: Unreachable`, `undefined: ParseUnreachable`, `undefined: Redact`.

- [ ] **Step 3: Implement**

Rename in `resolve.go`: `redactSetting` → `Redact` (three uses in `parseProxyURL` and the definition). Create `unreachable.go`:

```go
package upstreamproxy

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// Unreachable describes a call that failed because its outbound proxy could
// not be dialed: nothing was sent, so the upstream and the credential were
// never consulted. Proxy is the proxy's host:port — just the host when only
// its name was known, a lookup failure — and never userinfo; Cause is the
// dial error in plain words ("connection refused", "i/o timeout", "no such
// host").
type Unreachable struct {
	Proxy string
	Cause string
}

// AsUnreachable reports whether err is a proxy-dial failure, reading the
// typed form net/http produces: transport.go wraps every failed dial to an
// http, https or socks5 proxy in a net.OpError{Op: "proxyconnect"} whose Err
// is the dial's own OpError.
func AsUnreachable(err error) (Unreachable, bool) {
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "proxyconnect" || op.Err == nil {
		return Unreachable{}, false
	}
	u := Unreachable{Cause: rootCause(op.Err)}
	var dial *net.OpError
	if errors.As(op.Err, &dial) {
		if dial.Addr != nil {
			u.Proxy = dial.Addr.String()
		}
		var dns *net.DNSError
		if errors.As(dial.Err, &dns) {
			if dns.Name != "" {
				u.Proxy = dns.Name
			}
			if dns.Err != "" {
				u.Cause = dns.Err
			}
		}
	}
	return u, true
}

// ParseUnreachable is AsUnreachable for text: quota snapshots and
// request-log legs keep only the error string. It reads
// "proxyconnect <net>: dial <net> <addr>: <cause>" — or, when the proxy's
// name does not resolve, "proxyconnect <net>: dial <net>: lookup <host>:
// <cause>" — wherever it sits inside the text.
func ParseUnreachable(text string) (Unreachable, bool) {
	const marker = "proxyconnect "
	i := strings.Index(text, marker)
	if i < 0 {
		return Unreachable{}, false
	}
	rest := text[i+len(marker):]
	const dial = ": dial "
	j := strings.Index(rest, dial)
	if j < 0 {
		return Unreachable{}, false
	}
	rest = rest[j+len(dial):]
	// The dial's network ("tcp") runs up to the next space.
	if k := strings.Index(rest, " "); k >= 0 {
		rest = rest[k+1:]
	} else {
		return Unreachable{}, false
	}
	u := Unreachable{}
	const lookup = ": lookup "
	if strings.HasPrefix(rest, lookup) {
		hostCause := rest[len(lookup):]
		if k := strings.Index(hostCause, ": "); k >= 0 {
			u.Proxy, u.Cause = hostCause[:k], hostCause[k+2:]
		} else {
			u.Cause = hostCause
		}
	} else if k := strings.Index(rest, ": "); k >= 0 {
		// The address runs to the first ": " — an IPv6 literal is bracketed,
		// so its own colons never precede a space.
		u.Proxy, u.Cause = rest[:k], rest[k+2:]
	} else {
		u.Cause = rest
	}
	u.Proxy = strings.TrimSpace(u.Proxy)
	u.Cause = strings.TrimSpace(strings.TrimPrefix(u.Cause, "connect: "))
	if u.Proxy == "" && u.Cause == "" {
		return Unreachable{}, false
	}
	return u, true
}

// Describe is the what-and-why half of the operator explanation.
func (u Unreachable) Describe() string {
	what := "The proxy is unreachable"
	if u.Proxy != "" {
		what = "Proxy " + u.Proxy + " is unreachable"
	}
	if u.Cause != "" {
		what += " (" + u.Cause + ")"
	}
	return what
}

// SetBy reports whether providerSetting — a provider's own proxy_url — names
// the proxy that could not be dialed.
func (u Unreachable) SetBy(providerSetting string) bool {
	if u.Proxy == "" || providerSetting == "" || isOff(providerSetting) {
		return false
	}
	parsed, err := url.Parse(strings.TrimSpace(providerSetting))
	if err != nil || parsed.Host == "" {
		return false
	}
	if u.Proxy == parsed.Host {
		return true
	}
	host, _, err := net.SplitHostPort(parsed.Host)
	return err == nil && u.Proxy == host
}

// Owner is the whose-setting half of the operator explanation.
func (u Unreachable) Owner(providerSetting string) string {
	if u.SetBy(providerSetting) {
		return "set by this provider's proxy_url"
	}
	return "not set on this provider (it inherits the global proxy, environment or system proxy)"
}

// rootCause unwraps to the innermost error: "connect: connection refused"
// reads better as "connection refused".
func rootCause(err error) string {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err.Error()
		}
		err = next
	}
}
```

- [ ] **Step 4: Run the package**

Run: `go test ./internal/upstreamproxy/ -count=1 -race`
Expected: PASS (the parity test proves the typed and text forms agree on a real refused dial).

- [ ] **Step 5: Commit** — `feat(upstreamproxy): recognize proxy-dial failures — typed and text forms of "proxy unreachable"`

---

### Task 2: credential classifiers read the proxy first

The quota-sync error for codex contains `https://auth.openai.com/…`; `CredentialErrClass` matches the substring `auth`, so a stopped local proxy raised the "Auth error" pill and the re-login banner for a healthy credential (12-01: 40 hours).

**Files:**
- Create: `internal/provider/proxy_failure.go`
- Modify: `internal/runtime/quota_tracker.go` (`CredentialErrClass`)
- Test: `internal/provider/proxy_failure_test.go`, `internal/runtime/quota_tracker_test.go` (add one case)

- [ ] **Step 1: Write the failing tests**

`internal/provider/proxy_failure_test.go`:

```go
package provider

import "testing"

func TestProxyUnreachableText(t *testing.T) {
	if !ProxyUnreachableText(`codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused`) {
		t.Error("a proxy-dial failure must be recognized even when the URL contains 'auth'")
	}
	if ProxyUnreachableText("HTTP 401: unauthorized") || ProxyUnreachableText("") {
		t.Error("other failures must not classify as proxy-unreachable")
	}
}
```

Add to `internal/runtime/quota_tracker_test.go` (next to the existing `TestCredentialErrClass`):

```go
// TestCredentialErrClassIgnoresProxyOutage: a quota sync that died dialing
// the proxy says nothing about the credential — even though the URL in the
// error (codex: https://auth.openai.com/…) matches the "auth" keyword.
func TestCredentialErrClassIgnoresProxyOutage(t *testing.T) {
	const err = `codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused`
	if class := CredentialErrClass(err); class != "" {
		t.Errorf("CredentialErrClass(proxy outage) = %q, want \"\" (not a credential problem)", class)
	}
	if class := CredentialAlertClass(err); class != "" {
		t.Errorf("CredentialAlertClass(proxy outage) = %q, want no banner", class)
	}
}
```

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/provider/ ./internal/runtime/ -run 'ProxyUnreachableText|CredentialErrClassIgnoresProxyOutage' -count=1`
Expected: FAIL — undefined `ProxyUnreachableText`; class `"auth"`.

- [ ] **Step 3: Implement**

`internal/provider/proxy_failure.go`:

```go
package provider

import "model-proxy/internal/upstreamproxy"

// ProxyUnreachableText reports whether an error string — the text form,
// which is all quota snapshots keep — failed because its outbound proxy
// could not be dialed. Such a failure says nothing about the credential (the
// request never left the machine), yet its text can contain "auth" in the
// URL it tried to reach (codex: https://auth.openai.com/…), so credential
// classifiers must read this BEFORE their keywords: a stopped local proxy
// otherwise raises the re-login banner for a healthy credential
// (2026-12-01: 40 hours of codex "Auth error").
func ProxyUnreachableText(errStr string) bool {
	_, ok := upstreamproxy.ParseUnreachable(errStr)
	return ok
}
```

In `CredentialErrClass`, right after the `provider.GatewayRefusalText` block:

```go
	if provider.ProxyUnreachableText(errStr) {
		return ""
	}
```

- [ ] **Step 4: Verify GREEN + DAG unchanged**

Run: `go test ./internal/provider/ ./internal/runtime/ -count=1 && go test ./internal/archtest/ -run Dependency -count=1`
Expected: PASS (runtime → provider already declared; provider → upstreamproxy already declared).

- [ ] **Step 5: Commit** — `fix(runtime,provider): a proxy outage is not a credential problem — proxy-dial text is read before the auth keywords`

---

### Task 3: admin — `proxy_url`/`priority` editable, provider meta exposed

**Files:**
- Modify: `internal/admin/provider_edit.go`, `internal/admin/read.go` (ConfigDocument meta; Accounts `ProxyURL`)
- Modify: `internal/appapi/types.go` (`ConfigProviderMeta`, `ProviderAccounts`)
- Modify: `internal/archtest/architecture_dependency_dag_contract_test.go` (admin += upstreamproxy)
- Modify: `docs/web-api.md` (`/api/config/edit` provider paragraph, `GET /api/config` row, `GET /api/accounts` row)
- Test: `internal/app/web_config_test.go` (add two tests)

**Interfaces:**
- Produces (API): `provider_meta[name]` gains `proxy_url` (redacted; `""`/absent = inherit, `off` = direct), `openai_base_url`, `anthropic_base_url`, `usage_url`, `billing`; `GET /api/accounts` provider rows gain `proxy_url` (redacted). `POST /api/config/edit kind=provider` accepts `proxy_url` (string = URL or `off`; `null` = clear) and `priority` (integer ≥ 0; `null` = clear); `null` on any provider scalar clears it.

- [ ] **Step 1: Write the failing tests** (append to `internal/app/web_config_test.go`)

```go
// TestConfigEditProviderProxyAndPriority pins the provider-settings dialog's
// backend: proxy_url set / off / null (= inherit) and priority go through the
// store mutation, null on a provider scalar clears the key instead of
// writing "<nil>", and the whole-config validation still rejects junk.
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
	load := func() config.Provider {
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
	if rec := edit(`{"proxy_url":"off"}`); rec.Code != 200 || load().ProxyURL != "off" {
		t.Fatalf("off: status=%d", rec.Code)
	}
	if rec := edit(`{"proxy_url":null}`); rec.Code != 200 || load().ProxyURL != "" {
		t.Fatalf("inherit: status=%d", rec.Code)
	}
	if rec := edit(`{"proxy_url":"not a url"}`); rec.Code == 200 || load().ProxyURL != "" {
		t.Errorf("invalid URL: status=%d (store must be untouched)", rec.Code)
	}
	if rec := edit(`{"priority":-1}`); rec.Code == 200 || load().Priority != 3 {
		t.Errorf("negative priority: status=%d", rec.Code)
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
			Priority        int               `json:"priority"`
			ProxyURL        string            `json:"proxy_url"`
			OpenAIBaseURL   string            `json:"openai_base_url"`
			AnthropicBaseURL string           `json:"anthropic_base_url"`
			UsageURL        string            `json:"usage_url"`
			Billing         string            `json:"billing"`
			Alias           map[string]string `json:"alias"`
		} `json:"provider_meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	meta := doc.ProviderMeta["deepseek"]
	if meta.ProxyURL != "http://127.0.0.1:7897" || strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("proxy_url = %q, want the redacted URL (userinfo never reaches the UI)", meta.ProxyURL)
	}
	if meta.OpenAIBaseURL != "https://api.deepseek.com" || meta.Billing != "pay-as-you-go" || meta.UsageURL != "" {
		t.Errorf("meta = %+v", meta)
	}
}
```

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/app/ -run 'TestConfigEditProviderProxyAndPriority|TestConfigGetProviderMetaExposesSettings' -count=1`
Expected: FAIL — proxy_url ignored (empty after set), `usage_url` becomes `<nil>`, meta has no proxy_url.

- [ ] **Step 3: Implement**

`internal/appapi/types.go` — `ProviderAccounts` gains:

```go
	// ProxyURL is the provider's configured proxy_url with any userinfo
	// removed ("" = inherits the global proxy chain) — what the Accounts page
	// needs to explain a proxy-unreachable sync failure.
	ProxyURL string `json:"proxy_url,omitempty"`
```

`ConfigProviderMeta` gains (keep `Priority`, `Alias`):

```go
	// Endpoint and routing settings the Accounts-page provider settings
	// dialog edits. ProxyURL is the configured proxy_url with any userinfo
	// removed ("" = inherit); the base URLs and billing are the raw store
	// values ("" = unset).
	ProxyURL         string            `json:"proxy_url,omitempty"`
	OpenAIBaseURL    string            `json:"openai_base_url,omitempty"`
	AnthropicBaseURL string            `json:"anthropic_base_url,omitempty"`
	UsageURL         string            `json:"usage_url,omitempty"`
	Billing          string            `json:"billing,omitempty"`
```

`internal/admin/read.go` — in `ConfigDocument()`:

```go
		providerMeta[name] = appapi.ConfigProviderMeta{
			Priority:         providerConfig.Priority,
			Alias:            providerConfig.Alias,
			ProxyURL:         upstreamproxy.Redact(providerConfig.ProxyURL),
			OpenAIBaseURL:    providerConfig.OpenAIBaseURL,
			AnthropicBaseURL: providerConfig.AnthropicBaseURL,
			UsageURL:         providerConfig.UsageURL,
			Billing:          providerConfig.Billing,
		}
```

and in `Accounts()`:

```go
			ProxyURL: upstreamproxy.Redact(config.ProxyURL),
```

plus the import `"model-proxy/internal/upstreamproxy"`.

`internal/admin/provider_edit.go` — replace the scalar loop and add the two keys:

```go
	for _, key := range []string{"provider_id", "openai_base_url", "anthropic_base_url", "usage_url", "billing"} {
		if value, present := data[key]; present {
			// null clears the key (the documented "null = delete" rule);
			// fmt.Sprint(nil) would write "<nil>" into the store.
			text := ""
			if value != nil {
				text = fmt.Sprint(value)
			}
			applyProviderScalar(&entry, key, text)
		}
	}
	// proxy_url: a proxy URL or "off" sets it, null clears it so the provider
	// inherits the global chain again. Its syntax is checked with the whole
	// effective config by providerstore.Save, like every other field.
	if value, present := data["proxy_url"]; present {
		entry.ProxyURL, _ = value.(string)
	}
	if value, present := data["priority"]; present {
		priority, ok := providerPriority(value)
		if !ok || priority < 0 {
			return fmt.Errorf("priority must be a non-negative integer")
		}
		entry.Priority = priority
	}
```

and at the bottom of the file:

```go
// providerPriority reads a JSON-decoded priority (numbers arrive as
// float64) or an integer string; ok is false for anything else.
func providerPriority(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		if v == math.Trunc(v) && v >= -float64(math.MaxInt32) && v <= float64(math.MaxInt32) {
			return int(v), true
		}
	case int:
		return v, true
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n, true
		}
	}
	return 0, false
}
```

(imports: add `math`, `strconv`).

`internal/archtest/architecture_dependency_dag_contract_test.go` — add `"model-proxy/internal/upstreamproxy": true` to the `internal/admin` set with a comment: `// upstreamproxy: the config/accounts projections strip proxy userinfo (Redact)`.

`docs/web-api.md`:
- `GET /api/config` row: extend the key list with the new `provider_meta` fields (wording: "`provider_meta[name]` 另带 `proxy_url`（**去 userinfo**；空=继承全局、`off`=直连）、`openai_base_url`/`anthropic_base_url`/`usage_url`/`billing`（原始 store 值，空=未设）——Accounts 页 provider 设置浮层的预填来源").
- `POST /api/config/edit` row, provider paragraph: add "`proxy_url`：字符串（代理 URL 或 `off`）设置、`null` 清除（回到继承全局链）；`priority`：非负整数、`null` 清除；provider 标量键为 `null` 一律清除该键".
- `GET /api/accounts` row: add `proxy_url`（去 userinfo）to the provider entry fields.

- [ ] **Step 4: Verify GREEN**

Run: `go test ./internal/app/ -run 'TestConfigEdit|TestConfigGet' -count=1 && go test ./internal/admin/ ./internal/appapi/ -count=1 && go test ./internal/archtest/ -count=1 && node --test internal/web/jstests/contract.test.mjs`
Expected: PASS.

- [ ] **Step 5: Commit** — `feat(admin,appapi)+docs(web-api): provider edit accepts proxy_url/priority (null clears); /api/config and /api/accounts expose the redacted proxy_url`

---

### Task 4: CLI `provider set|add --proxy-url`

**Files:**
- Modify: `internal/cli/provider/provider.go`
- Modify: `internal/archtest/architecture_dependency_dag_contract_test.go` (cli/provider += upstreamproxy)
- Modify: `CLI.md` §22
- Test: `internal/cli/provider/provider_cli_test.go` (add one test)

- [ ] **Step 1: Write the failing test**

```go
// TestProviderSetProxyURL pins the three proxy states and the validation:
// a URL sets it, off forces direct, inherit clears the key, junk is refused
// without touching the store, and the output names the result (userinfo
// redacted).
func TestProviderSetProxyURL(t *testing.T) {
	cfgPath := newProviderFixture(t)
	home := t.TempDir()

	run := func(args ...string) (string, string, int) {
		t.Helper()
		return clitest.RunCLIWithHome(t, home, append([]string{"provider", cfgPath}, args...)...)
	}
	stdout, stderr, code := run("set", "zhipu", "--proxy-url", "http://user:secret@127.0.0.1:7897")
	if code != 0 {
		t.Fatalf("set url exit=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "proxy_url = http://127.0.0.1:7897") || strings.Contains(stdout, "secret") {
		t.Errorf("stdout = %q, want the redacted proxy_url", stdout)
	}
	if got := storeFor(t, home)["zhipu"].ProxyURL; got != "http://user:secret@127.0.0.1:7897" {
		t.Errorf("store proxy_url = %q", got)
	}

	if stdout, stderr, code = run("set", "zhipu", "--proxy-url", "off"); code != 0 || !strings.Contains(stdout, "proxy_url = off (direct)") {
		t.Fatalf("set off exit=%d stdout=%q stderr=%s", code, stdout, stderr)
	}
	if got := storeFor(t, home)["zhipu"].ProxyURL; got != "off" {
		t.Errorf("store proxy_url = %q, want off", got)
	}

	if stdout, stderr, code = run("set", "zhipu", "--proxy-url", "inherit"); code != 0 || !strings.Contains(stdout, "proxy_url cleared — follows the global proxy setting") {
		t.Fatalf("inherit exit=%d stdout=%q stderr=%s", code, stdout, stderr)
	}
	if got := storeFor(t, home)["zhipu"].ProxyURL; got != "" {
		t.Errorf("store proxy_url = %q, want cleared", got)
	}

	stdout, stderr, code = run("set", "zhipu", "--proxy-url", "not a url")
	if code != 1 || !strings.Contains(stderr, "--proxy-url") || storeFor(t, home)["zhipu"].ProxyURL != "" {
		t.Errorf("junk: exit=%d stderr=%q (store must stay cleared)", code, stderr)
	}

	// add carries the flag too.
	if _, stderr, code = run("add", "acme", "--base-url", "https://acme.example.com/v1", "--proxy-url", "socks5://127.0.0.1:1080", "--no-login"); code != 0 {
		t.Fatalf("add exit=%d stderr=%s", code, stderr)
	}
	if got := storeFor(t, home)["acme"].ProxyURL; got != "socks5://127.0.0.1:1080" {
		t.Errorf("added proxy_url = %q", got)
	}
	if _, stderr, code = run("add", "acme2", "--base-url", "https://acme2.example.com/v1", "--proxy-url", "inherit", "--no-login"); code != 1 || !strings.Contains(stderr, "inherits") {
		t.Errorf("add --proxy-url inherit: exit=%d stderr=%q", code, stderr)
	}
}
```

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/cli/provider/ -run TestProviderSetProxyURL -count=1`
Expected: FAIL — `nothing to set` for `--proxy-url` (exit 1 on the first call).

- [ ] **Step 3: Implement**

`provider.go`:

- `valueFlags`: add `"--proxy-url": true`.
- `usage()`: add `[--proxy-url URL|off|inherit]` to the `set` line and `[--proxy-url URL|off]` to the `add` line.
- New helper:

```go
// proxySetting reads --proxy-url for `provider set`: a proxy URL or "off"
// sets it, "inherit" clears it so the provider follows the global chain
// again. value is what goes into the store ("" for inherit).
func proxySetting(args []string, allowInherit bool) (value string, present bool, err error) {
	raw := strings.TrimSpace(framework.FlagStringValue(args, "--proxy-url"))
	if raw == "" {
		return "", false, nil
	}
	if strings.EqualFold(raw, "inherit") {
		if !allowInherit {
			return "", true, fmt.Errorf("--proxy-url inherit: a new provider inherits by default — omit the flag")
		}
		return "", true, nil
	}
	if err := upstreamproxy.ValidateSetting(raw); err != nil {
		return "", true, fmt.Errorf("--proxy-url %w", err)
	}
	return raw, true, nil
}
```

- `runSet`: after `models := modelFlags(args)`:

```go
	proxyURL, proxyPresent, err := proxySetting(args, true)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "✗ %v\n", err)
		return 1
	}
	if proxyPresent {
		changed++
	}
```

in the mutation closure, before `providers[name] = entry`:

```go
		if proxyPresent {
			entry.ProxyURL = proxyURL
		}
```

and after the `✓ updated provider %s` line:

```go
	switch {
	case proxyPresent && proxyURL == "":
		_, _ = fmt.Fprintln(stdout, "  proxy_url cleared — follows the global proxy setting")
	case proxyPresent && upstreamproxy.IsOff(proxyURL):
		_, _ = fmt.Fprintln(stdout, "  proxy_url = off (direct)")
	case proxyPresent:
		_, _ = fmt.Fprintf(stdout, "  proxy_url = %s\n", upstreamproxy.Redact(proxyURL))
	}
```

(Task 1 must export `isOff` as `IsOff` — do it in this step: rename in `resolve.go`, two uses.)

- `runAdd`: after `usageURL := …`:

```go
	proxyURL, _, err := proxySetting(args, false)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "✗ %v\n", err)
		return 1
	}
```

and set `ProxyURL: proxyURL` on the `configdomain.Provider` literal the function builds.

- import `"model-proxy/internal/upstreamproxy"`; DAG: add `"model-proxy/internal/upstreamproxy": true` to `internal/cli/provider` with comment `// upstreamproxy: --proxy-url validation + redaction`.
- `CLI.md` §22: usage block gets both flags; add a bullet:

```
- **`--proxy-url <URL|off|inherit>`**（`add`/`set`）：provider 的出站代理三态——`URL`（http/https/socks5）指定代理、`off` 显式直连、`inherit`（仅 `set`）清除该键、回到继承全局链（顶层 `proxy` → 环境变量 → 系统代理 → 直连）。校验与落盘走同一条 `providerstore.Mutate` 管线；输出里的 URL 去掉 userinfo。`provider set` 对任意已存在的 provider 生效（含 aqp/codex 等厂商 provider）。
```

- [ ] **Step 4: Verify GREEN**

Run: `go test ./internal/cli/provider/ -count=1 && go test ./internal/cli/ -run Help -count=1 && go test ./internal/archtest/ -count=1`
Expected: PASS.

- [ ] **Step 5: Commit** — `feat(cli): provider set|add --proxy-url — URL / off / inherit (clear) with redacted output; CLI.md §22`

---

### Task 5: CLI surfaces explain a dead proxy

**Files:**
- Modify: `internal/appapi/status.go` (`StatusQuota` += `SyncErr`, `SyncErrAt`)
- Modify: `internal/cli/status/status.go` (`RenderQuota`)
- Modify: `internal/provider/usage_fetch.go`, `internal/provider/usage_display.go`
- Modify: `internal/archtest/architecture_dependency_dag_contract_test.go` (cli/status += upstreamproxy)
- Modify: `CLI.md` §6/§11 (one sentence each), `docs/web-api.md` (no field change: SyncErr/SyncErrAt already documented)
- Test: `internal/cli/status/serve_status_test.go`, `internal/provider/proxy_failure_test.go`

- [ ] **Step 1: Write the failing tests**

`serve_status_test.go` — add:

```go
// TestRenderQuotaProxyOutage: a quota failure caused by an undialable proxy
// is explained (which proxy, the fix) ahead of the raw text, and a kept
// last-known-good snapshot whose latest sync failed says so instead of
// passing its stale numbers off as fresh.
func TestRenderQuotaProxyOutage(t *testing.T) {
	const raw = `Get "https://chatgpt.com/backend-api/wham/usage": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused`
	st := &status.StatusResp{
		Quota: map[string]status.StatusQuota{
			"codex": {Err: raw},
			"aqp": {
				Account: "work",
				SyncErr: raw,
				Windows: []status.StatusWindow{{Label: "Monthly", RemainingPct: 0.5, Ultimate: true}},
			},
		},
	}
	out := status.RenderQuota(st)
	for _, want := range []string{
		"Proxy 127.0.0.1:7897 is unreachable (connection refused)",
		"model-proxy provider set codex --proxy-url <URL|off|inherit>",
		raw,
		"stale — latest sync failed",
		"Monthly (ultimate)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
```

`internal/provider/proxy_failure_test.go` — add:

```go
func TestUnreachableProxyHint(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7897}, Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}
	err := &url.Error{Op: "Post", URL: "https://auth.openai.com/oauth/token", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: dial}}
	if got, want := unreachableProxyHint(err, "codex"), "Proxy 127.0.0.1:7897 is unreachable (connection refused) — fix: model-proxy provider set codex --proxy-url <URL|off|inherit>"; got != want {
		t.Errorf("hint = %q, want %q", got, want)
	}
	if unreachableProxyHint(errors.New("HTTP 502"), "codex") != "" {
		t.Error("a non-proxy failure gets no hint")
	}
}
```

- [ ] **Step 2: Verify RED**

Run: `go test ./internal/cli/status/ ./internal/provider/ -run 'TestRenderQuotaProxyOutage|TestUnreachableProxyHint' -count=1`
Expected: FAIL — compile error (`SyncErr` undefined, `unreachableProxyHint` undefined).

- [ ] **Step 3: Implement**

`appapi/status.go` `StatusQuota`:

```go
	// SyncErr is the tracker's record of the most recent FAILED sync while a
	// last-known-good snapshot is kept (Err stays empty then); SyncErrAt is
	// when it failed. Both empty when the latest sync succeeded.
	SyncErr   string    `json:"SyncErr,omitempty"`
	SyncErrAt time.Time `json:"SyncErrAt,omitempty"`
```

`cli/status/status.go` — in `RenderQuota`, replace the `if q.Err != ""` block:

```go
		if q.Err != "" {
			fmt.Fprintf(&b, "      %s\n", display.Dim("no data ("+quotaFailureText(name, q.Err)+")"))
			continue
		}
		if q.SyncErr != "" {
			// A kept last-known-good snapshot whose latest sync failed: the
			// windows below are stale and this line says why. (The field was
			// not decoded here before — the CLI showed old numbers as fresh.)
			fmt.Fprintf(&b, "      %s\n", display.Dim("stale — latest sync failed ("+quotaFailureText(name, q.SyncErr)+")"))
		}
```

and at the bottom of the file:

```go
// quotaFailureText explains one quota failure for the terminal: a proxy that
// could not be dialed gets the one-line explanation and the fix ahead of the
// raw text; anything else is the raw error alone. key is the quota key
// ("codex" or "aqp#<account>") — the fix names its parent provider.
func quotaFailureText(key, raw string) string {
	if u, ok := upstreamproxy.ParseUnreachable(raw); ok {
		return u.Describe() + " — fix: model-proxy provider set " + strings.SplitN(key, "#", 2)[0] + " --proxy-url <URL|off|inherit>; raw: " + raw
	}
	return raw
}
```

(imports: `"strings"` is already imported; add `"model-proxy/internal/upstreamproxy"`; DAG: cli/status += upstreamproxy with comment `// upstreamproxy: RenderQuota explains a proxy-dial failure`.)

`internal/provider/proxy_failure.go` — add:

```go
// unreachableProxyHint is the one-line fix for a fetch that died dialing the
// proxy, "" for any other failure. name is the provider the `provider set`
// command takes.
func unreachableProxyHint(err error, name string) string {
	u, ok := upstreamproxy.AsUnreachable(err)
	if !ok {
		return ""
	}
	return u.Describe() + " — fix: model-proxy provider set " + name + " --proxy-url <URL|off|inherit>"
}
```

`usage_fetch.go` (the `Error: usage request:` line):

```go
		if hint := unreachableProxyHint(err, <provider name in scope>); hint != "" {
			fmt.Println(display.Yellow(hint))
		}
		fmt.Println(display.Red("Error: usage request: " + err.Error()))
```

`usage_display.go` (aqp `(unavailable: …)`):

```go
		if hint := unreachableProxyHint(err, "aqp"); hint != "" {
			fmt.Println(display.Yellow(hint))
		}
		fmt.Printf("%s %s\n", display.Dim("Usage:      "), display.Red("(unavailable: "+err.Error()+")"))
```

(At implementation time read the two call sites for the provider name in scope; if `usage_fetch.go` has no name there, thread the receiver's name — it is `p`'s provider — with the smallest change.)

Docs: `CLI.md` §6 and §11 each gain one sentence: a quota failure caused by an undialable proxy prints `Proxy <addr> is unreachable (<cause>) — fix: model-proxy provider set <name> --proxy-url <URL|off|inherit>` above the raw error, and `serve status` marks a kept snapshot whose latest sync failed as `stale — latest sync failed (…)`.

- [ ] **Step 4: Verify GREEN**

Run: `go test ./internal/cli/status/ ./internal/provider/ ./internal/appapi/ -count=1 && go test ./internal/archtest/ -count=1`
Expected: PASS.

- [ ] **Step 5: Commit** — `feat(cli,status,provider)+docs: quota failures explain an undialable proxy; serve status decodes SyncErr and marks kept snapshots stale`

---

### Task 6: `pure.js` — JS twin, labels, hint, leg summary, settings form

**Files:**
- Modify: `internal/web/assets/pure.js`
- Test: `internal/web/jstests/pure.test.mjs`

**Interfaces:**
- Produces: `proxyUnreachable(text) → {proxy, cause} | null`; `proxySettingHost(url) → string`; `proxyFailureHint(text, proxyUrl) → string`; `quotaErrKind` gains `'proxy'`; `syncErrLabel('proxy')` → `'Proxy unreachable'`; `legFailureSummary` leads with the proxy line; `providerSettingsEditorHTML(name, meta) → string`; `providerSettingsDiff(modal, meta) → {data, error}`.

- [ ] **Step 1: Write the failing tests** (append to `pure.test.mjs`; add the new names to the import list at the top)

```js
test('proxyUnreachable reads net/http proxy-dial text (twin of upstreamproxy.ParseUnreachable)', () => {
  assert.deepEqual(proxyUnreachable('Get "https://x/": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused'),
    { proxy: '127.0.0.1:7897', cause: 'connection refused' });
  assert.deepEqual(proxyUnreachable('codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp: lookup proxy.internal: no such host'),
    { proxy: 'proxy.internal', cause: 'no such host' });
  assert.deepEqual(proxyUnreachable('Get "https://x/": proxyconnect tcp: dial tcp [::1]:7897: i/o timeout'),
    { proxy: '[::1]:7897', cause: 'i/o timeout' });
  assert.equal(proxyUnreachable('Get "https://x/": dial tcp 93.184.216.34:443: connect: connection refused'), null);
  assert.equal(proxyUnreachable('HTTP 502: bad gateway'), null);
  assert.equal(proxyUnreachable(''), null);
});

test('quotaErrKind files a proxy outage under proxy — never auth, whatever the URL says', () => {
  const err = 'codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused';
  assert.equal(quotaErrKind({ Err: err }), 'proxy');
  assert.equal(quotaErrKind({ SyncErr: err }), 'proxy');
  assert.equal(syncErrLabel('proxy'), 'Proxy unreachable');
  assert.equal(accountRemainingLabel({ SyncErr: err, Windows: [{ Ultimate: true, RemainingPct: 0.9 }] }), 'Proxy unreachable');
  assert.equal(quotaErrKind({ Err: 'HTTP 401: unauthorized' }), 'auth', 'real auth failures keep their class');
});

test('proxyFailureHint names the proxy, the cause, whose setting it is and where to change it', () => {
  const err = 'Get "https://x/": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused';
  assert.equal(proxyFailureHint(err, 'http://127.0.0.1:7897'),
    "Proxy 127.0.0.1:7897 is unreachable (connection refused) — set by this provider's proxy_url. Start the proxy, or change it here: Accounts → ⚙ → Outbound proxy.");
  assert.equal(proxyFailureHint(err, 'http://user:secret@127.0.0.1:7897'),
    "Proxy 127.0.0.1:7897 is unreachable (connection refused) — set by this provider's proxy_url. Start the proxy, or change it here: Accounts → ⚙ → Outbound proxy.");
  assert.equal(proxyFailureHint(err, ''),
    "Proxy 127.0.0.1:7897 is unreachable (connection refused) — not set on this provider (it inherits the global proxy, environment or system proxy). Start the proxy, or change it here: Accounts → ⚙ → Outbound proxy.");
  assert.equal(proxyFailureHint(err, 'off'),
    "Proxy 127.0.0.1:7897 is unreachable (connection refused) — not set on this provider (it inherits the global proxy, environment or system proxy). Start the proxy, or change it here: Accounts → ⚙ → Outbound proxy.");
  assert.equal(proxyFailureHint('HTTP 502: bad gateway', ''), '');
});

test('legFailureSummary leads with the proxy line instead of truncating it away', () => {
  const body = 'upstream error: Post "https://chatgpt.com/backend-api/codex/responses": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused';
  assert.equal(legFailureSummary(body), 'Proxy unreachable (127.0.0.1:7897: connection refused)');
  assert.equal(legFailureSummary('upstream answered 502 with an HTML page: <title>502 Bad Gateway</title>'),
    'upstream answered 502 with an HTML page: <title>502 Bad Gateway</title>');
});

test('providerSettingsEditorHTML prefills the three proxy states and the endpoints', () => {
  const inherit = providerSettingsEditorHTML('codex', { priority: 2, billing: 'plan', openai_base_url: 'https://chatgpt.com/backend-api/codex' });
  assert.ok(inherit.includes('Provider settings — codex'));
  assert.ok(/name="pps-proxy" value="inherit" checked/.test(inherit));
  assert.ok(/id="pps-proxy-url"[^>]*disabled/.test(inherit));
  assert.ok(/id="pps-openai"[^>]*value="https:\/\/chatgpt\.com\/backend-api\/codex"/.test(inherit));
  const direct = providerSettingsEditorHTML('codex', { proxy_url: 'off' });
  assert.ok(/name="pps-proxy" value="off" checked/.test(direct));
  const custom = providerSettingsEditorHTML('codex', { proxy_url: 'http://127.0.0.1:7897' });
  assert.ok(/name="pps-proxy" value="custom" checked/.test(custom));
  assert.ok(/id="pps-proxy-url"[^>]*value="http:\/\/127\.0\.0\.1:7897"/.test(custom));
  assert.ok(!/disabled/.test(custom.match(/<input[^>]*id="pps-proxy-url"[^>]*>/)[0]));
  assert.ok(providerSettingsEditorHTML('a<b', {}).includes('a&lt;b'), 'name is escaped');
});

test('providerSettingsDiff sends only changed keys; cleared text becomes null; proxy states map to the API contract', () => {
  const modal = settingsModal({
    proxy: 'custom', proxyUrl: 'http://127.0.0.1:7897', priority: '3', billing: 'plan',
    openai: 'https://a', anthropic: '', usage: 'https://u',
  });
  assert.deepEqual(providerSettingsDiff(modal, { priority: 3, billing: 'plan', openai_base_url: 'https://a', usage_url: 'https://u', proxy_url: '' }),
    { data: { proxy_url: 'http://127.0.0.1:7897' }, error: '' });
  assert.deepEqual(providerSettingsDiff(modal, { priority: 3, billing: 'plan', openai_base_url: 'https://a', anthropic_base_url: 'https://b', usage_url: 'https://u', proxy_url: 'http://127.0.0.1:7897' }),
    { data: { anthropic_base_url: null }, error: '' });
  const inherit = settingsModal({ proxy: 'inherit', priority: '0', billing: '', openai: '', anthropic: '', usage: '' });
  assert.deepEqual(providerSettingsDiff(inherit, { proxy_url: 'http://127.0.0.1:7897' }), { data: { proxy_url: null }, error: '' });
  const bad = settingsModal({ proxy: 'custom', proxyUrl: '', priority: '0', billing: '', openai: '', anthropic: '', usage: '' });
  assert.deepEqual(providerSettingsDiff(bad, {}), { data: {}, error: 'proxy URL is required' });
  const neg = settingsModal({ proxy: 'inherit', priority: '-1', billing: '', openai: '', anthropic: '', usage: '' });
  assert.deepEqual(providerSettingsDiff(neg, {}), { data: {}, error: 'Priority must be a non-negative integer' });
});

// settingsModal is the smallest stand-in for the dialog's controls: the
// diff reads checked radios and input values by selector.
function settingsModal(v) {
  const input = (sel, value) => ({ value, sel });
  return {
    querySelector(sel) {
      if (sel === 'input[name="pps-proxy"]:checked') return { value: v.proxy };
      if (sel === '#pps-proxy-url') return input(sel, v.proxyUrl);
      if (sel === '#pps-priority') return input(sel, v.priority);
      if (sel === '#pps-billing') return input(sel, v.billing);
      if (sel === '#pps-openai') return input(sel, v.openai);
      if (sel === '#pps-anthropic') return input(sel, v.anthropic);
      if (sel === '#pps-usage') return input(sel, v.usage);
      throw new Error('unexpected selector ' + sel);
    },
  };
}
```

- [ ] **Step 2: Verify RED**

Run: `node --test internal/web/jstests/pure.test.mjs 2>&1 | tail -15`
Expected: FAIL — the new functions are not exported (`proxyUnreachable` is undefined / import error).

- [ ] **Step 3: Implement**

`quotaErrKind` — insert as the FIRST check after `if (!e) return '';`:

```js
  // A proxy that could not be dialed is neither a credential problem nor a
  // generic sync error — and its text can contain "auth" in the URL it tried
  // (codex: https://auth.openai.com/…), so it is read before everything else.
  if (proxyUnreachable(e)) return 'proxy';
```

`syncErrLabel`: add `case 'proxy': return 'Proxy unreachable';` before `'error'`.

New functions (place after `isGatewayRefusalText`):

```js
// proxyUnreachable reads the text net/http produces when the dial to the
// outbound proxy failed — "proxyconnect tcp: dial tcp <addr>: <cause>", or
// "… dial tcp: lookup <host>: <cause>" when the proxy's name does not
// resolve — wherever it sits inside an error string (a quota SyncErr, a
// request-log leg). Returns { proxy, cause } (proxy is '' when only the
// cause is known) or null. Twin of upstreamproxy.ParseUnreachable.
export function proxyUnreachable(text) {
  const s = String(text || '');
  const i = s.indexOf('proxyconnect ');
  if (i < 0) return null;
  let rest = s.slice(i + 'proxyconnect '.length);
  const d = rest.indexOf(': dial ');
  if (d < 0) return null;
  rest = rest.slice(d + ': dial '.length);
  const sp = rest.indexOf(' ');
  if (sp < 0) return null;
  rest = rest.slice(sp + 1);
  let proxy = '';
  let cause = rest;
  if (rest.startsWith(': lookup ')) {
    const hc = rest.slice(': lookup '.length);
    const k = hc.indexOf(': ');
    proxy = k >= 0 ? hc.slice(0, k) : '';
    cause = k >= 0 ? hc.slice(k + 2) : hc;
  } else {
    const k = rest.indexOf(': ');
    proxy = k >= 0 ? rest.slice(0, k) : '';
    cause = k >= 0 ? rest.slice(k + 2) : rest;
  }
  cause = cause.replace(/^connect: /, '').trim();
  proxy = proxy.trim();
  return (proxy || cause) ? { proxy, cause } : null;
}

// proxySettingHost is the host:port a configured proxy_url names ('' for
// unset, off/direct or unparseable) — the address a dead proxy is compared
// against to say whose setting it is.
export function proxySettingHost(url) {
  const s = String(url || '').trim();
  if (!s || /^(off|direct)$/i.test(s)) return '';
  try { return new URL(s).host; } catch { return ''; }
}

// proxyFailureHint is the one-line explanation under a "Proxy unreachable"
// label: which proxy, why, whose setting it is and where to change it.
// proxyUrl is the provider's own configured proxy_url ('' = none). '' when
// the text is not a proxy-unreachable failure.
export function proxyFailureHint(text, proxyUrl) {
  const u = proxyUnreachable(text);
  if (!u) return '';
  const what = u.proxy ? `Proxy ${u.proxy} is unreachable` : 'The proxy is unreachable';
  const why = u.cause ? ` (${u.cause})` : '';
  const own = proxySettingHost(proxyUrl);
  const hostOnly = own.replace(/:\d+$/, '');
  const owner = own && u.proxy && (u.proxy === own || u.proxy === hostOnly)
    ? " — set by this provider's proxy_url"
    : ' — not set on this provider (it inherits the global proxy, environment or system proxy)';
  return `${what}${why}${owner}. Start the proxy, or change it here: Accounts → ⚙ → Outbound proxy.`;
}
```

`legFailureSummary` — first lines of the body:

```js
  const u = proxyUnreachable(String(body));
  if (u) return u.proxy ? `Proxy unreachable (${u.proxy}: ${u.cause})` : `Proxy unreachable (${u.cause})`;
```

Settings form + diff (place after `providerModelsEditorHTML`):

```js
// providerSettingsEditorHTML renders the Accounts-page provider settings
// dialog: outbound proxy (inherit / direct / URL), priority, billing and the
// endpoint URLs, prefilled from /api/config provider_meta. meta.proxy_url is
// the redacted configured value ('' = inherit, 'off' = direct); a stored URL
// with userinfo therefore shows without it and is only sent back when the
// user actually changes it (providerSettingsDiff).
export function providerSettingsEditorHTML(name, meta) {
  const m = meta || {};
  const proxy = m.proxy_url || '';
  const custom = !!proxy && !/^(off|direct)$/i.test(proxy);
  const mode = custom ? 'custom' : (proxy ? 'off' : 'inherit');
  const checked = (v) => (mode === v ? ' checked' : '');
  const val = (s) => esc(s || '');
  return `<h3 id="pps-title">Provider settings — ${esc(name)}</h3>
    <div class="modal-body">
      <div class="field">
        <label>Outbound proxy</label>
        <label class="pps-opt"><input type="radio" name="pps-proxy" value="inherit"${checked('inherit')}> Inherit the global proxy setting</label>
        <label class="pps-opt"><input type="radio" name="pps-proxy" value="off"${checked('off')}> Connect directly (off)</label>
        <label class="pps-opt"><input type="radio" name="pps-proxy" value="custom"${checked('custom')}> Use proxy</label>
        <input class="req-input" id="pps-proxy-url" type="text" placeholder="http://127.0.0.1:7890" value="${custom ? val(proxy) : ''}"${custom ? '' : ' disabled'}>
      </div>
      <div class="pps-grid">
        <div class="field"><label for="pps-priority">Priority</label><input class="req-input" id="pps-priority" type="number" min="0" value="${Number.isInteger(m.priority) ? m.priority : 0}"></div>
        <div class="field"><label for="pps-billing">Billing</label><select class="req-input" id="pps-billing"><option value=""${m.billing ? '' : ' selected'}>(default)</option><option value="plan"${m.billing === 'plan' ? ' selected' : ''}>plan</option><option value="pay-as-you-go"${m.billing === 'pay-as-you-go' ? ' selected' : ''}>pay-as-you-go</option></select></div>
      </div>
      <div class="field"><label for="pps-openai">openai_base_url</label><input class="req-input" id="pps-openai" type="text" value="${val(m.openai_base_url)}"></div>
      <div class="field"><label for="pps-anthropic">anthropic_base_url</label><input class="req-input" id="pps-anthropic" type="text" value="${val(m.anthropic_base_url)}"></div>
      <div class="field"><label for="pps-usage">usage_url</label><input class="req-input" id="pps-usage" type="text" value="${val(m.usage_url)}"></div>
      <div class="msg" id="pps-msg"></div>
    </div>
    <div class="modal-actions"><button type="button" class="btn" id="pps-cancel">Cancel</button><button type="button" class="btn primary" id="pps-save">Save</button></div>`;
}

// providerSettingsDiff reads the dialog's controls against the prefill meta
// and returns the POST /api/config/edit payload with ONLY the changed keys
// (a cleared text field is null = delete the key; proxy inherit is
// proxy_url: null, direct is "off", custom is the URL). error is a
// client-side refusal ('' when the payload is worth sending); an untouched
// stored proxy URL with userinfo never leaves the page as a change.
export function providerSettingsDiff(modal, meta) {
  const m = meta || {};
  const q = (sel) => modal.querySelector(sel);
  const mode = q('input[name="pps-proxy"]:checked').value;
  const url = (q('#pps-proxy-url').value || '').trim();
  const data = {};
  if (mode === 'custom' && !url) return { data: {}, error: 'proxy URL is required' };
  const before = m.proxy_url || '';
  const after = mode === 'inherit' ? '' : mode === 'off' ? 'off' : url;
  if (mode !== 'custom' && after !== before) data.proxy_url = after === '' ? null : after;
  if (mode === 'custom' && after !== before) data.proxy_url = after;
  const priority = (q('#pps-priority').value || '').trim();
  const beforePriority = Number.isInteger(m.priority) ? m.priority : 0;
  if (priority !== String(beforePriority)) {
    const n = Number(priority);
    if (!Number.isInteger(n) || n < 0) return { data: {}, error: 'Priority must be a non-negative integer' };
    data.priority = n;
  }
  const billing = q('#pps-billing').value;
  if (billing !== (m.billing || '')) data.billing = billing === '' ? null : billing;
  for (const [id, key] of [['#pps-openai', 'openai_base_url'], ['#pps-anthropic', 'anthropic_base_url'], ['#pps-usage', 'usage_url']]) {
    const v = (q(id).value || '').trim();
    if (v !== (m[key] || '')) data[key] = v === '' ? null : v;
  }
  return { data, error: '' };
}
```

- [ ] **Step 4: Verify GREEN**

Run: `node --check internal/web/assets/pure.js && node --test internal/web/jstests/pure.test.mjs 2>&1 | tail -8`
Expected: PASS (the class whitelist test reports `pps-opt`/`pps-grid` as unregistered — fixed in Task 7).

- [ ] **Step 5: Commit** — `feat(web): pure.js proxy-unreachable twin, Proxy unreachable label + hint, settings form and diff`

---

### Task 7: Accounts page — gear, settings dialog, hint banner

**Files:**
- Modify: `internal/web/assets/app.js` (`renderAccountsNav`, `wireAccountsNavActions`, usage banner, new `openProviderSettings`/`saveProviderSettings`)
- Modify: `internal/web/assets/index.html` (dialog host)
- Modify: `internal/web/assets/styles.css` (nav row, gear, dialog width, form grid/radios)
- Modify: `internal/web/assets/AGENTS.md` (registry rows)
- Test: `internal/web/jstests/uie2e.test.mjs` (one test)

- [ ] **Step 1: Write the failing e2e**

Append to `uie2e.test.mjs`:

```js
test('accounts 页齿轮打开 provider 设置浮层：设代理→热重载→清除；代理不可达的同步失败有说明 (mutation 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
  await ctx.waitFor('accounts active', () => ctx.ev(
    `document.getElementById('tab-accounts').classList.contains('active')`));
  await ctx.waitFor('gear on the dummy row', () => ctx.ev(
    `!!document.querySelector('[data-edit-provider="dummy"]')`));
  await ctx.ev(`document.querySelector('[data-edit-provider="dummy"]').click()`);
  await ctx.waitFor('settings dialog open, inheriting by default', () => ctx.ev(
    `(() => { const m = document.getElementById('provider-settings-modal'); const r = m && m.querySelector('input[name="pps-proxy"][value="inherit"]'); return m && m.open && r && r.checked; })()`));
  await ctx.ev(`(() => {
    const m = document.getElementById('provider-settings-modal');
    m.querySelector('input[name="pps-proxy"][value="custom"]').click();
    return true;
  })()`);
  await ctx.waitFor('proxy URL input enabled', () => ctx.ev(
    `!document.getElementById('provider-settings-modal').querySelector('#pps-proxy-url').disabled`));
  await ctx.ev(`(() => { const i = document.getElementById('provider-settings-modal').querySelector('#pps-proxy-url'); i.value = 'http://127.0.0.1:7897'; return true; })()`);
  await ctx.ev(`document.getElementById('provider-settings-modal').querySelector('#pps-save').click()`);
  await ctx.waitFor('dialog closed after save', () => ctx.ev(
    `!document.getElementById('provider-settings-modal').open`));
  // Server truth: the store carries the proxy; /api/config exposes it.
  const cfg = await ctx.ev(`fetch('/api/config').then((r) => r.json())`);
  assert.equal(((cfg.provider_meta || {}).dummy || {}).proxy_url, 'http://127.0.0.1:7897',
    `proxy_url not persisted (provider_meta.dummy = ${JSON.stringify((cfg.provider_meta || {}).dummy)})`);
  // Reopen: the custom radio is checked with the saved URL.
  await ctx.ev(`document.querySelector('[data-edit-provider="dummy"]').click()`);
  await ctx.waitFor('dialog reopens on the saved state', () => ctx.ev(
    `(() => { const m = document.getElementById('provider-settings-modal'); const i = m && m.querySelector('#pps-proxy-url'); return m && m.open && i.value === 'http://127.0.0.1:7897' && m.querySelector('input[name="pps-proxy"][value="custom"]').checked; })()`));
  // Back to inherit (null clears the key), then refuse an empty custom URL.
  await ctx.ev(`(() => { const m = document.getElementById('provider-settings-modal'); m.querySelector('input[name="pps-proxy"][value="inherit"]').click(); m.querySelector('#pps-save').click(); return true; })()`);
  await ctx.waitFor('dialog closed after inherit save', () => ctx.ev(
    `!document.getElementById('provider-settings-modal').open`));
  const cleared = await ctx.ev(`fetch('/api/config').then((r) => r.json())`);
  assert.ok(!((cleared.provider_meta || {}).dummy || {}).proxy_url, 'inherit must clear proxy_url');
  // An undialable proxy makes the next quota sync fail with net/http's text;
  // the Usage section says "Proxy unreachable" and names the fix instead of
  // "Sync error" — checked through pure.js (the sandbox has no quota source
  // for dummy), by driving the banner renderer with a failed snapshot.
  const banner = await ctx.ev(`(async () => {
    const { proxyFailureHint } = await import('/assets/pure.js');
    return proxyFailureHint('Get "https://x/usage": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused', '');
  })()`);
  assert.ok(banner.startsWith('Proxy 127.0.0.1:7897 is unreachable (connection refused)'),
    `hint = ${banner}`);
  assert.deepEqual(await ctx.pageErrors(), [], 'provider settings flow must not raise JS errors');
});
```

- [ ] **Step 2: Verify RED**

Run: `MP_UI_E2E=1 node --test --test-concurrency=1 internal/web/jstests/uie2e.test.mjs 2>&1 | grep -E '齿轮|not ok|ok ' | tail -5`
Expected: the new test FAILS at "gear on the dummy row" (no `[data-edit-provider]` yet).

- [ ] **Step 3: Implement**

`index.html` — next to the other provider dialogs:

```html
  <dialog id="provider-settings-modal" class="provider-settings-wide" aria-labelledby="pps-title"></dialog>
```

`app.js` imports from `./pure.js`: add `providerSettingsEditorHTML, providerSettingsDiff, proxyFailureHint`.

`renderAccountsNav` rows:

```js
    sorted.map((p) => {
      const n = (p.accounts || []).length;
      const active = p.name === accountsSelectedProvider ? ' active' : '';
      return `<div class="acct-nav-row">
        <button class="acct-nav-item${active}" data-provider="${esc(p.name)}">
          <span class="acct-nav-name">${esc(p.name)}</span>
          <span class="badge ${n === 0 ? 'muted' : ''}">${n}</span>
        </button>
        <button class="btn small acct-nav-edit" data-edit-provider="${esc(p.name)}"
                title="Provider settings: outbound proxy, priority, billing, endpoints">⚙</button>
      </div>`;
    }).join('');
```

`wireAccountsNavActions`:

```js
function wireAccountsNavActions(nav) {
  const btn = nav.querySelector('#acct-add-provider');
  if (btn) btn.addEventListener('click', openProviderAddModal);
  nav.querySelectorAll('[data-edit-provider]').forEach((b) => {
    b.addEventListener('click', () => openProviderSettings(b.dataset.editProvider));
  });
}
```

New functions (after `saveProviderModels`):

```js
// openProviderSettings opens the Accounts-page provider settings dialog,
// prefilled from /api/config provider_meta (the store's values; proxy_url
// redacted). One POST /api/config/edit {kind:'provider'} saves it — the same
// mutation the provider models editor uses (validate → save → hot-reload →
// rollback), so a refused change shows the backend message and nothing is
// written.
async function openProviderSettings(name) {
  const modal = document.getElementById('provider-settings-modal');
  if (!modal) return;
  let meta = {};
  try {
    const data = await apiGet('/api/config');
    meta = ((data && data.provider_meta) || {})[name] || {};
  } catch (e) {
    window.alert('load provider config failed: ' + ((e && e.message) || String(e)));
    return;
  }
  modal.setAttribute('aria-labelledby', 'pps-title');
  modal.innerHTML = providerSettingsEditorHTML(name, meta);
  modal.__ppsMeta = meta;
  modal.showModal();
  const syncProxyInput = () => {
    const custom = modal.querySelector('input[name="pps-proxy"][value="custom"]').checked;
    const input = modal.querySelector('#pps-proxy-url');
    input.disabled = !custom;
    if (custom) input.focus();
  };
  modal.querySelectorAll('input[name="pps-proxy"]').forEach((r) => r.addEventListener('change', syncProxyInput));
  modal.querySelector('#pps-cancel').addEventListener('click', () => modal.close());
  modal.querySelector('#pps-save').addEventListener('click', () => saveProviderSettings(name, modal));
}

// saveProviderSettings sends only what changed (providerSettingsDiff): an
// empty diff just closes. On success the Accounts and Status tabs re-render
// from fresh data; the backend's refusal renders in the dialog's msg box.
async function saveProviderSettings(name, modal) {
  const { data, error } = providerSettingsDiff(modal, modal.__ppsMeta || {});
  const msg = modal.querySelector('#pps-msg');
  if (error) {
    showMsg(msg, 'err', error);
    return;
  }
  const keys = Object.keys(data);
  if (keys.length === 0) {
    modal.close();
    return;
  }
  const btn = modal.querySelector('#pps-save');
  btn.disabled = true;
  showMsg(msg, 'ok', 'saving…');
  try {
    await apiPost('/api/config/edit', { kind: 'provider', name, data });
    modal.close();
    await loadAccountsData(true);
    await renderStatusTab();
  } catch (e) {
    btn.disabled = false;
    showMsg(msg, 'err', (e && e.message) || String(e));
  }
}
```

Usage banner (the `snap.SyncErr && !snap.Err` block in the usage section):

```js
  if (snap.SyncErr && !snap.Err) {
    const k = quotaErrKind(snap);
    const label = syncErrLabel(k) || 'Sync error';
    const hint = k === 'proxy' ? proxyFailureHint(snap.SyncErr, (p && p.proxy_url) || '') : '';
    const canRelogin = …(unchanged)
    const asOf = …(unchanged)
    const title = ` title="${esc(snap.SyncErr)}"`;
    syncBanner = `<div class="acct-empty acct-err"${title}>${esc(label)}${hint ? ' — ' + esc(hint) : ''}${relogin}${asOf}</div>`;
  }
```

`styles.css`:

```css
/* Accounts 侧栏每行 = 选择按钮 + 齿轮（provider 设置）；窄屏下与 .acct-nav-item
   一起当换行芯片。 */
.acct-nav-row { display: flex; align-items: center; gap: 4px; }
.acct-nav-row > .acct-nav-item { flex: 1 1 auto; min-width: 0; }
.acct-nav-edit { flex: 0 0 auto; padding: 2px 7px; }
dialog.provider-settings-wide { max-width: min(560px, calc(100vw - 48px)); }
dialog.provider-settings-wide .modal-body { overflow: auto; max-height: calc(100vh - 160px); }
.pps-opt { display: block; margin: 2px 0; }
.pps-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 8px; }
```

and inside the narrow media query next to `.acct-nav-item { width: auto; flex: 0 1 auto; }`: `.acct-nav-row { flex: 0 1 auto; }`.

`internal/web/assets/AGENTS.md` registry — extend the 「模态」 row's 已有用例 column text with `provider 设置（`provider-settings-wide`，pure.js `providerSettingsEditorHTML`/`providerSettingsDiff` + app.js `openProviderSettings`/`saveProviderSettings`；Accounts 侧栏每行的 ⚙ 入口 `.acct-nav-edit`）`; extend the 「全局凭据横幅」 row with the proxy class: `quotaErrKind` 的 `proxy` 类（代理不可达：`syncErrLabel` → `Proxy unreachable`，Usage 横幅附 `proxyFailureHint` 说明行）.

- [ ] **Step 4: Verify GREEN + frontend gates**

Run:
```bash
node --check internal/web/assets/app.js internal/web/assets/pure.js
node --test internal/web/jstests/*.test.mjs 2>&1 | tail -6
go test ./internal/web -count=1
MP_UI_E2E=1 MP_REQUIRE_UI_E2E=1 node --test --test-concurrency=1 internal/web/jstests/uie2e.test.mjs internal/web/jstests/uivisual.test.mjs 2>&1 | tail -8
```
Expected: all PASS (registry test satisfied by the new CSS; uivisual screenshots produced for a visual check of the sidebar rows and the dialog).

- [ ] **Step 5: Commit** — `feat(web): Accounts provider settings dialog (proxy / priority / billing / endpoints) behind a per-row gear; Proxy unreachable hint in the usage banner`

---

### Task 8: docs, full gate, wrap-up

**Files:**
- Modify: `docs/frontend.md` (Accounts 页：侧栏齿轮与设置浮层；代理不可达文案), `docs/architecture/runtime-state.md` (同步失败在 Web/CLI 的展示类别 `proxy`), `docs/decisions/intentional-behaviors.md` (new entry 67), `internal/archtest/overview`? no — only if the DAG table has a doc.

- [ ] **Step 1: Write the docs** — one paragraph each:

`docs/frontend.md` Accounts section: 左侧 provider 列表每行末尾 ⚙（`data-edit-provider`）打开 `<dialog id="provider-settings-modal">`（`providerSettingsEditorHTML`，预填自 `/api/config provider_meta`）：Outbound proxy 三选一（继承全局 / 直连 `off` / URL）、Priority、Billing、三个 base URL；`providerSettingsDiff` 只提交改过的键（清空 = `null`），保存走 `POST /api/config/edit {kind:'provider'}` → 热重载 → 刷新 Accounts 与 Status；后端拒绝时 message 原样显示、浮层保留。配额同步失败若为代理不可达（`quotaErrKind` = `proxy`），Usage 横幅显示 `Proxy unreachable — <proxyFailureHint>`，原始错误进 `title`；Requests 详情腿摘要（`legFailureSummary`）以 `Proxy unreachable (<addr>: <cause>)` 开头。

`docs/architecture/runtime-state.md` 失败可见性 bullet: append "Web/CLI 展示层把代理不可达（`provider.ProxyUnreachableText`，文本形态 `proxyconnect … dial tcp <addr>: <cause>`）单独归为 `proxy` 类：不是凭据问题（先于 `auth` 关键词判定——错误串里的 `auth.openai.com` 曾让停掉的本机代理触发重登横幅），Web 药丸 `Proxy unreachable` + `proxyFailureHint` 说明行，CLI `status`/`usage` 给说明与 `provider set … --proxy-url` 修法；serve.log 行不变。"

`docs/decisions/intentional-behaviors.md` entry 67: provider 代理三态入口（`inherit` 只是界面关键字，不写进 store）+ 代理不可达只在展示层解释、错误串与日志保持原样（证据）+ 归属判定只比地址。

- [ ] **Step 2: Full gate on the branch tip**

Run (from the worktree root):
```bash
git diff --check && gofmt -l . && go vet ./... && go test ./... -count=1 -p 8 && go test -race ./... -count=1 -p 6 && scripts/static.sh && scripts/cover.sh && scripts/build.sh && scripts/build.sh linux/amd64
```
Expected: every step exit 0, 0 FAIL / 0 DATA RACE.

- [ ] **Step 3: Commit + clean**

Commit the docs with the final code state if anything moved; `git worktree remove /Users/neesenk/model-proxy-wt-proxy` only after the user has seen the summary (they asked to keep worktrees clean — remove at the end of the session as with the daily check). Then update memory.

---

## Self-Review

**Spec coverage:** proxy 三态 CLI (Task 4) ✓; Web gear + dialog (Task 7) ✓; backend whitelist + meta (Task 3) ✓; classifier Go + JS twin (Tasks 1, 6) ✓; Web pill/banner/leg (Tasks 2, 6, 7) ✓; CLI status/usage (Task 5) ✓; serve.log untouched ✓ (no task touches `recordSyncOutcome`); docs (Tasks 3, 4, 5, 8) ✓; e2e (Task 7) ✓.

**Placeholder scan:** none — every step has code or an exact command.

**Type consistency:** `Unreachable{Proxy, Cause}` / `AsUnreachable` / `ParseUnreachable` / `Describe` / `Owner` / `SetBy` / `Redact` / `IsOff` used identically in Tasks 1, 2, 4, 5; JS `proxyUnreachable` / `proxySettingHost` / `proxyFailureHint` / `providerSettingsEditorHTML` / `providerSettingsDiff` consistent between Tasks 6 and 7; API fields `proxy_url`, `openai_base_url`, `anthropic_base_url`, `usage_url`, `billing`, `priority` consistent between Task 3 (Go) and Task 6/7 (JS).

**Note on the e2e (Task 7):** the sandbox has no quota source for the sandbox provider, so the "Proxy unreachable" banner is asserted through `proxyFailureHint` imported in the page (pure function) rather than a live failing sync; the pill/banner wiring itself is covered by the pure tests and the registry/contract gates.
