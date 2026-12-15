// Package config owns the `config` command family: `config init` (template
// + interactive wizard), `config print`, and `config check`.
package cli

import (
	"fmt"
	"log"
	"model-proxy/internal/accounts"
	"model-proxy/internal/display"
	"model-proxy/internal/routing"
	"os"
	"strings"

	configdomain "model-proxy/internal/config"
)

func CmdConfig(args []string, cfg *configdomain.Config) {
	sub := Positional(args)
	if sub == "" {
		fmt.Println("usage: model-proxy config [init|print|check]")
		os.Exit(1)
	}
	switch sub {
	case "init":
		// Refuse to clobber an existing ./config.yaml: init is a one-shot
		// template writer, and overwriting would silently destroy the user's
		// live config (the file `serve` loads by default).
		if _, err := os.Stat("config.yaml"); err == nil {
			fmt.Fprintln(os.Stderr, "config.yaml already exists — refusing to overwrite it (move it aside or delete it first)")
			os.Exit(1)
		} else if !os.IsNotExist(err) {
			log.Fatal(err)
		}
		// Interactive terminal: guided wizard (client detection, provider
		// selection, optional takeover). Pipes/scripts keep the static template.
		if configInitInteractive() {
			if err := runConfigInitWizard(os.Stdin, os.Stdout); err != nil {
				log.Fatal(err)
			}
			return
		}
		// provider.json is the provider authority: the template's providers:
		// block seeds the store (when absent) and is NOT written into
		// config.yaml, where it would merge over — and silently mask — every
		// later store edit (provider rm/set, models refresh, Web edits).
		configBytes, _, serr := configdomain.StripProvidersYAML([]byte(configdomain.DefaultConfigYAML))
		if serr != nil {
			log.Fatal(serr)
		}
		if err := os.WriteFile("config.yaml", configBytes, 0o644); err != nil {
			log.Fatal(err)
		}
		if _, err := os.Stat(configdomain.ProviderStorePath()); os.IsNotExist(err) {
			if tpl, terr := configdomain.LoadConfigFromBytes("config.yaml", []byte(configdomain.DefaultConfigYAML)); terr == nil && len(tpl.Providers) > 0 {
				if err := os.MkdirAll(accounts.HomeDir()+"/.model-proxy", 0o700); err != nil {
					log.Fatal(err)
				}
				if err := configdomain.SaveProviderStore(configdomain.ProviderStorePath(), tpl.Providers); err != nil {
					log.Fatal(err)
				}
			}
		}
		fmt.Println("wrote config.yaml")
	case "print":
		fmt.Printf("listen: %s\n", cfg.Listen)
		for name, prov := range cfg.Providers {
			fmt.Printf("provider %s: openai_base_url=%s provider_id=%s priority=%d (%d models)\n", name, prov.OpenAIBaseURL, prov.Provider, prov.Priority, len(prov.Models))
		}
		for exposed, targets := range routing.RouteTable(cfg) {
			fmt.Printf("route %s: %d targets\n", exposed, len(targets))
		}
	case "check":
		fmt.Println(display.Green("✓ config valid"))
		fmt.Printf("  listen:    %s\n", cfg.Listen)
		fmt.Printf("  log_file:  %s\n", cfg.LogFile)
		fmt.Printf("  providers: %d\n", len(cfg.Providers))
		for name, prov := range cfg.Providers {
			fmt.Printf("    %s: %s (%s, %d models)\n", name, prov.OpenAIBaseURL, prov.Provider, len(prov.Models))
		}
		table := routing.RouteTable(cfg)
		fmt.Printf("  routes:    %d (derived from provider model lists; explicit routes override)\n", len(table))
		for _, name := range strings.Split(cfg.RouteNames(), ", ") {
			if name != "" {
				fmt.Printf("    %s: %d targets\n", name, len(table[name]))
			}
		}
		s := cfg.Scheduling
		fmt.Printf("  scheduling: threshold=%d cooldown=%s persist=%s rate_backoff=%s timeout=%s dwell=%s\n",
			s.Threshold(), s.Cooldown(), s.Persist(), s.RateBackoff(), s.Timeout(), s.Dwell())
		cm := accounts.CredentialMode(cfg.Credentials)
		fmt.Printf("  credentials: %s (%s)\n", cm.Mode, cm.Source)
		for _, w := range cfg.IgnoredProviderWarnings() {
			fmt.Println(display.Yellow("  ⚠ " + w))
		}
		// Config-time routing hazards (explicit routes only — implicit routes are
		// a daemon-side concept; the daemon logs these at boot/reload).
		for _, w := range routing.ConfigRoutingWarnings(cfg, cfg.Routes) {
			fmt.Println(display.Yellow("  ⚠ " + w))
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown config subcommand: %s\n", sub)
		os.Exit(1)
	}
}

// CmdConfigRun is the process-level entry: it owns config loading (init skips
// it) and delegates to CmdConfig.
func CmdConfigRun(args []string) {
	// config init writes the template without loading config; print/check need
	// a loaded config. The subcommand comes from Positional and the config path
	// from a FULL-args scan (like every other command), so
	// `model-proxy config --config X check` works regardless of flag position.
	if Positional(args) == "init" {
		CmdConfig(args, nil)
		return
	}
	cfg, err := configdomain.LoadEffectiveConfig(ConfigPath(args))
	if err != nil {
		log.Fatal(err)
	}
	// Apply this config's credentials mode so the check summary reports the
	// OAuth side's config-driven resolution (not a bare default).
	accounts.SetProcessCredentialsMode(cfg.CredentialsMode())
	CmdConfig(args, cfg)
}
