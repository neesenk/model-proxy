package cli

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"model-proxy/internal/accounts"
	"model-proxy/internal/display"
	logincore "model-proxy/internal/login"
	"os"
	"strconv"
	"strings"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// runApiKeyLoginWithInput performs a pool-aware apikey login. The key may be
// passed directly (tests, or a future --key flag) or, when empty, prompted on
// stdin. The key is validated against the provider's usage_url if configured
// (401/403 rejects). The account is deduped by id (accounts.AccountID): a new
// id appends; an existing id with replace=true (or an interactive `y` on stdin
// when replace=false) overwrites the entry's key/label in place; an existing
// id without confirmation aborts with "login cancelled". The entry's label
// defaults to the id when not supplied. The pool is written to
// ~/.model-proxy/<name>_apikeys.json via the login core.
//
// Locking: ALL stdin (key prompt + replace confirmation) and the usage-URL
// validation happen BEFORE the cross-process lock — a holder who walks away
// mid-prompt would otherwise stall every other login/logout for the 60s stale
// window. The replace confirmation is resolved with a read-only LoadPool before
// the lock; the authoritative load→dedup→save then runs under the pool lock (in
// logincore.AddApikeyAccount). The read-twice is safe: the inside-lock load
// re-finds the entry by id (which may have changed between the two loads), so a
// concurrent mutation is reconciled rather than clobbered.
//
// This is the CLI wrapper: it owns stdin prompting + stdout printing, then
// delegates the validate→dedup→save core to logincore.AddApikeyAccount (reused
// by the web layer, Task 12).
func RunApiKeyLoginWithInput(cfg *configdomain.Config, provName string, prov configdomain.Provider, in, label string, replace bool) error {
	// === BEFORE LOCK: key prompt ===
	key := strings.TrimSpace(in)
	if key == "" {
		fmt.Printf("Enter API key for %s: ", provName)
		reader := bufio.NewReader(os.Stdin)
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return fmt.Errorf("read API key: %w", err)
		}
		key = strings.TrimSpace(line)
	}
	if key == "" {
		return fmt.Errorf("empty API key")
	}
	if logincore.ApiKeyValidationURL(prov) != "" {
		fmt.Fprintf(os.Stderr, "Validating API key...\n")
	}

	// Resolve the replace confirmation BEFORE the lock (stdin must never block
	// the cross-process lock). A read-only LoadPool + scan for the id decides
	// whether to prompt; if the user declines, abort without acquiring the lock.
	id := accounts.AccountID(prov.Provider, accounts.Credentials{APIKey: key})
	if err := confirmReplace(provName, prov.Provider, id, replace); err != nil {
		return err
	}
	replace = true // user confirmed (or no duplicate); tell the core to overwrite

	if _, err := logincore.AddApikeyAccount(cfg, provName, prov, accounts.Credentials{APIKey: key}, label, replace); err != nil {
		return err
	}
	// Print the confirmation line (label resolved from the freshly-saved pool,
	// which may have been re-sorted by the pool save).
	printSaved(provName, prov.Provider, id)
	return nil
}

func RunLogin(cfg *configdomain.Config, provName, label string) error {
	c := logincore.NewAqpClient()

	// 1. Bootstrap: get the login URL + SSO_A cookie.
	loginURL, err := c.BootstrapLoginURLContext(context.Background())
	if err != nil {
		return err
	}

	// 2. Loopback callback server.
	ls, err := NewLoopbackServer()
	if err != nil {
		return fmt.Errorf("failed to allocate loopback port: %w", err)
	}
	if err := ls.Start(); err != nil {
		return fmt.Errorf("failed to start local login success page: %w", err)
	}
	defer ls.Stop()

	// Set the loopback callback as `next` on the soup.shopee.io login URL.
	finalURL := WithNextCallback(loginURL, ls.CallbackURL())

	fmt.Printf(`
Open a browser (or copy the link below into one) to complete your company Google login:
  %s

After logging in, the browser will try to redirect back to this machine:
  %s

  • If the page shows "✓ Login successful" — you're done, come back here.
  • If the connection fails (e.g. you're logging in over SSH, or the port is
    unreachable) — that's normal, just come back here and press ENTER.
`, finalURL, ls.CallbackURL())
	fmt.Println("Once you've finished logging in (or the redirect above succeeded), come back here and press ENTER...")
	// Try to open the browser automatically (works locally); on remote/SSH it
	// usually fails — the user can copy the link above manually.
	if err := OpenBrowser(finalURL); err != nil {
		fmt.Printf("(could not open the browser automatically: %v — please open the link above manually)\n", err)
	}

	// 3. Wait for the loopback callback OR the user pressing ENTER. The former is
	//    the local case; the latter covers remote SSH. Either signal means "login
	//    complete"; the session (SSO_C) is then resolved by polling auth/info with
	//    the jar's SSO_A — no cookie needs to travel back from the browser.
	if err := WaitForLoginSignal(ls, 5*time.Minute); err != nil {
		return err
	}
	fmt.Println("[GoogleGateway] Received login-complete signal, checking AQP session")
	fmt.Println("[GoogleGateway] Ignoring OAuth callback code/state (AQP Soup SSO flow)")

	// 4. Poll auth/info until retcode==0 && hasAccess. The jar (with SSO_A) is
	//    upgraded to SSO_C by the 200's Set-Cookie.
	if _, err := c.PollSessionContext(context.Background(), 3*time.Minute); err != nil {
		return err
	}
	ssoCookie := c.SessionCookie()

	// 5. Provision the managed API key — get_or_generate returns the full identity
	//    (api_key + project_id + employee_*), so we call it first to populate the
	//    account, then persist.
	keyData, err := c.FetchAPIKeyContext(context.Background())
	if err != nil {
		return fmt.Errorf("api key provisioning: %w", err)
	}

	// 6. Persist the account.
	a := &provider.AqpAccountData{
		AccountID:        keyData.EmployeeEmail,
		Email:            keyData.EmployeeEmail,
		ProjectID:        keyData.ProjectID,
		SSOSessionCookie: ssoCookie,
		LastRefreshAt:    time.Now().Unix(),
	}
	seed, err := logincore.AqpOAuthSeed(a)
	if err != nil {
		return fmt.Errorf("failed to persist account: %w", err)
	}
	seed.Label = label
	if _, err := logincore.AddOAuthAccount(provName, "aqp", seed); err != nil {
		return fmt.Errorf("failed to persist account: %w", err)
	}

	fmt.Printf("%s login complete: %s (project=%s)\n", display.Green("[GoogleGateway]"), display.Bold(display.Cyan(a.Email)), display.Gray(a.ProjectID))
	fmt.Printf("  %s %s\n", display.Dim("store:"), display.Gray(logincore.PoolPath(provName)))
	fmt.Printf("\n%s You can now run `%s`.\n", display.Green("Login complete."), display.Cyan("model-proxy serve"))
	return nil
}

// CmdLogin is the process-level login entry: it loads config, dispatches the
// provider login flow, and signals a running daemon to hot-reload.
// RunProviderLogin runs the provider-specific login flow for an entry that
// already exists in cfg.Providers. keyIn feeds API-key prompts ("" reads
// stdin); label/replace pass through to the pool-aware apikey login. It
// returns errors instead of exiting, so non-CLI orchestrators (the `add`
// command) can drive the same dispatch. The codex case resolves the store
// path here so renamed instances keep writing <provName>_oauth_auth.json.
func RunProviderLogin(cfg *configdomain.Config, provName, keyIn, label string, replace bool) error {
	// Backstop for callers that bypass CmdLogin (presets `add`, the web
	// layer): the pool save paths resolve stores through the process default,
	// so apply this config's credentials mode (pools + OAuth) before any I/O.
	ApplyProcessConfig(cfg)
	prov := cfg.Providers[provName]
	switch prov.Provider {
	case "aqp":
		return RunLogin(cfg, provName, label)
	case "codex":
		return runCodexLoginFlow(provName)
	default:
		if prov.Provider == "volcengine" {
			return RunVolcengineLoginWithInput(cfg, provName, prov, keyIn, "", "", label, replace)
		}
		return RunApiKeyLoginWithInput(cfg, provName, prov, keyIn, label, replace)
	}
}

func CmdLogin(args []string) {
	cfg, err := configdomain.LoadEffectiveConfig(ConfigPath(args))
	if err != nil {
		log.Fatal(err)
	}
	// Apply the configured credentials mode before any pool/OAuth I/O (the
	// login/logout save paths resolve stores through the process default).
	ApplyProcessConfig(cfg)
	provName := Positional(args)
	if provName == "" {
		fmt.Println("usage: model-proxy login <provider> [--label <name>] [--replace] [--from-env VAR [--from-env-ak VAR --from-env-sk VAR] | --from-codex]")
		fmt.Println("available providers:")
		for name, p := range cfg.Providers {
			fmt.Printf("  %s (provider=%s)\n", name, p.Provider)
		}
		return
	}
	if _, ok := cfg.Providers[provName]; !ok {
		log.Fatalf("unknown provider %q; available: %s", provName, cfg.ProviderNames())
	}
	label := FlagStringValue(args, "--label")
	replace := HasFlagValue(args, "--replace")
	fromCodex := HasFlagValue(args, "--from-codex")
	fromEnv := FlagStringValue(args, "--from-env")
	fromEnvAK := FlagStringValue(args, "--from-env-ak")
	fromEnvSK := FlagStringValue(args, "--from-env-sk")

	// Import shortcuts: --from-codex reuses the official codex CLI login;
	// --from-env* reads apikey-class secrets from environment variables. Both
	// converge on the same save/reload path as interactive login.
	prov := cfg.Providers[provName]
	switch {
	case fromCodex:
		if fromEnv != "" || fromEnvAK != "" || fromEnvSK != "" {
			log.Fatal("--from-codex cannot be combined with --from-env/--from-env-ak/--from-env-sk")
		}
		if prov.Provider != "codex" {
			log.Fatalf("--from-codex is only valid for codex providers (%s is provider=%s)", provName, prov.Provider)
		}
		if err := RunCodexImport(provName); err != nil {
			log.Fatalf("login failed: %v", err)
		}
	case fromEnv != "" || fromEnvAK != "" || fromEnvSK != "":
		if err := runFromEnvLogin(cfg, provName, prov, fromEnv, fromEnvAK, fromEnvSK, label, replace); err != nil {
			log.Fatalf("login failed: %v", err)
		}
	default:
		if err := RunProviderLogin(cfg, provName, "", label, replace); err != nil {
			log.Fatalf("login failed: %v", err)
		}
	}
	// After ANY successful login, signal a running serve to hot-reload. The
	// full args are passed so a serve started with `--log-file` is found at the
	// pid file that flag derives.
	MaybeReloadDaemon(args, cfg)
}

// confirmReplace resolves the replace confirmation BEFORE the cross-process
// lock (stdin must never block the lock): a read-only LoadPool scan for id
// decides whether to prompt; if the user declines, the flow aborts without
// acquiring the lock. replace == true (flag) skips the prompt.
func confirmReplace(provName, providerID, id string, replace bool) error {
	if replace {
		return nil
	}
	existing, err := logincore.LoadPool(provName, providerID)
	if err != nil {
		return fmt.Errorf("load pool: %w", err)
	}
	for _, a := range existing.Accounts {
		if a.ID != id {
			continue
		}
		fmt.Printf("Account %q is already logged in. Replace its key? [y/N] ", a.Label)
		reader := bufio.NewReader(os.Stdin)
		ans, _ := reader.ReadString('\n')
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(ans)), "y") {
			return fmt.Errorf("login cancelled")
		}
		break
	}
	return nil
}

// printSaved prints the confirmation line; the label is resolved from the
// freshly-saved pool, which may have been re-sorted by the pool save.
func printSaved(provName, providerID, id string) {
	pool, _ := logincore.LoadPool(provName, providerID)
	fmt.Println(display.Green("✓ Saved account ") + display.Gray(accounts.Mask(id)+" ("+logincore.AccountLabel(pool, id)+")"))
}

// runCodexLoginFlow performs the interactive device flow and persists tokens to
// the OAuth pool via internal/login.
func runCodexLoginFlow(provName string) error {
	opts := &logincore.CodexLoginServerOptions{}
	opts.Defaults()

	fmt.Println("Requesting device code from OpenAI...")
	uc, err := logincore.RequestUserCodeContext(context.Background(), opts, provider.CodexOAuthClientID)
	if err != nil {
		return err
	}
	fmt.Printf("\n  Open this URL: %s\n", logincore.CodexOAuthVerifyURL)
	fmt.Printf("  Enter code:   %s\n\n", uc.UserCode)
	fmt.Println("Waiting for authorization (15 min timeout)...")

	interval, _ := strconv.Atoi(uc.Interval)
	cs, err := logincore.PollForTokenContext(context.Background(), opts, uc.DeviceAuthID, uc.UserCode, interval)
	if err != nil {
		return err
	}
	fmt.Println("Authorized. Exchanging code for tokens...")
	af, err := logincore.ExchangeCodeForTokensContext(context.Background(), opts, provider.CodexOAuthClientID, cs.AuthorizationCode, cs.CodeVerifier)
	if err != nil {
		return err
	}
	seed, err := logincore.CodexOAuthSeed(af)
	if err != nil {
		return err
	}
	id, err := logincore.AddOAuthAccount(provName, "codex", seed)
	if err != nil {
		return fmt.Errorf("failed to persist account: %w", err)
	}
	fmt.Printf("✓ codex OAuth account saved (pool %s, id %s)\n", provName, accounts.Mask(id))
	if af.Tokens.AccountID != "" {
		fmt.Printf("  account_id: %s\n", af.Tokens.AccountID)
	}
	fmt.Println("\nYou can now use codex-native models (gpt-5.5) through the proxy.")
	return nil
}

// RunVolcengineLoginWithInput performs a pool-aware volcengine login: prompts
// on stdin for any missing triple member before taking the cross-process lock,
// confirms replacement, then delegates validation and persistence to internal/login.
func RunVolcengineLoginWithInput(cfg *configdomain.Config, provName string, prov configdomain.Provider, inKey, inAK, inSK, label string, replace bool) error {
	apiKey := strings.TrimSpace(inKey)
	if apiKey == "" {
		fmt.Printf("Ark API Key (对话用，控制台创建): ")
		_, _ = fmt.Scanln(&apiKey)
	}
	ak := strings.TrimSpace(inAK)
	if ak == "" {
		fmt.Printf("Volcengine Access Key ID (GetAFPUsage 用，IAM 密钥): ")
		_, _ = fmt.Scanln(&ak)
	}
	sk := strings.TrimSpace(inSK)
	if sk == "" {
		fmt.Printf("Volcengine Secret Access Key: ")
		_, _ = fmt.Scanln(&sk)
	}
	if apiKey == "" {
		return fmt.Errorf("API key is required")
	}

	id := accounts.AccountID(prov.Provider, accounts.Credentials{APIKey: apiKey, AccessKey: ak})
	if err := confirmReplace(provName, prov.Provider, id, replace); err != nil {
		return err
	}
	replace = true

	if prov.UsageURL != "" || (ak != "" && sk != "") {
		fmt.Fprintf(os.Stderr, "Validating credentials...\n")
	}
	if _, err := logincore.AddVolcengineAccount(cfg, provName, prov, accounts.Credentials{APIKey: apiKey, AccessKey: ak, SecretKey: sk}, label, replace); err != nil {
		return err
	}
	printSaved(provName, prov.Provider, id)
	return nil
}
