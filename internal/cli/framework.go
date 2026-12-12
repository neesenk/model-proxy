// framework.go owns the CLI-wide shared helpers: --config and flag/positional
// extraction, process-level config wiring (LoadCmdConfig / ApplyProcessConfig),
// lazy HOME-isolated account store, compact number formatting, and per-provider
// upstream HTTP proxy client pooling.
package cli

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/upstreamproxy"
)

// ConfigPath resolves the config file path: --config flag > ~/.model-proxy/
// config.yaml > ./config.yaml. The first existing file wins; if none exists,
// "./config.yaml" is returned so LoadConfig reports a clear "not found".
func ConfigPath(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--config" || a == "-config" {
			if i+1 < len(args) {
				return args[i+1]
			}
		}
		if strings.HasPrefix(a, "--config=") {
			return strings.TrimPrefix(a, "--config=")
		}
		if strings.HasPrefix(a, "-config=") {
			return strings.TrimPrefix(a, "-config=")
		}
	}
	home := ""
	if h, err := os.UserHomeDir(); err == nil {
		home = h
	}
	if home != "" {
		p := filepath.Join(home, ".model-proxy", "config.yaml")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "config.yaml"
}

// Positional returns the first non-flag positional arg (skipping --config and
// its value).
func Positional(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--config" || a == "-config" {
			i++
			continue
		}
		if strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "-config=") {
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a
	}
	return ""
}

// FlagStringValue scans args for a `--name value` or `--name=value` flag and
// returns its value ("" if absent).
func FlagStringValue(args []string, flag string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, flag+"=") {
			return strings.TrimPrefix(a, flag+"=")
		}
	}
	return ""
}

// HasFlagValue reports whether args contains `flag` (either form).
func HasFlagValue(args []string, flag string) bool {
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

// PositionalArgs returns every non-flag positional arg in order: --flag value
// pairs and --flag=value forms are skipped (used by pin/unpin/replay to pull
// <route> [<provider>] / <id>).
func PositionalArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--config" || a == "-config" {
			i++ // skip its value
			continue
		}
		if strings.HasPrefix(a, "-config=") {
			continue
		}
		if strings.HasPrefix(a, "--") {
			if !strings.Contains(a, "=") {
				i++ // skip --flag value
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

// Plural returns sing for n==1 else plur.
func Plural(n int, sing, plur string) string {
	if n == 1 {
		return sing
	}
	return plur
}

// HomeDir resolves the user home directory (credential files live under
// ~/.model-proxy).
func HomeDir() string {
	return accounts.HomeDir()
}

// LazyAccountStore caches the credential-pool store keyed by the current home
// directory, so tests can isolate HOME (t.Setenv) before first use — a
// package-init-time store would pin the real home directory.
type LazyAccountStore struct {
	mu  sync.Mutex
	key string
	val accounts.Store
}

// Get returns the store for the current home directory, rebuilding it when
// HOME changed since the last call.
func (s *LazyAccountStore) Get() accounts.Store {
	home := HomeDir()
	s.mu.Lock()
	defer s.mu.Unlock()
	if home != s.key {
		s.val = accounts.NewStore(home)
		s.key = home
	}
	return s.val
}

var accountStoreLazy LazyAccountStore

func accountStore() accounts.Store { return accountStoreLazy.Get() }

// ApplyProcessConfig applies the process-wide settings derived from a loaded
// config: credentials mode, S2 auth token files for the shared daemon client,
// and the global upstream proxy default for one-shot CLI calls.
func ApplyProcessConfig(cfg *configdomain.Config) {
	accounts.SetProcessCredentialsMode(cfg.CredentialsMode())
	SetDaemonAuthFiles(cfg.Web.Auth.AdminTokenFile, cfg.Web.Auth.APIKeysFile)
	upstreamproxy.SetDefaultProxy(cfg.Proxy)
}

// LoadCmdConfig loads the CLI config or exits. Commands with custom error
// handling for an invalid config (doctor's diagnostic line) load on their own
// and must still call ApplyProcessConfig.
func LoadCmdConfig(args []string) *configdomain.Config {
	cfg, err := configdomain.LoadEffectiveConfig(ConfigPath(args))
	if err != nil {
		log.Fatal(err)
	}
	ApplyProcessConfig(cfg)
	return cfg
}

// CompactNum renders a count compactly: 0, 5, 567, 1k, 1.2k, 450k, 1.2M, 5.6B.
// Rounding that would carry a value up to 1000 of its unit promotes to the next
// unit instead (e.g. 999999 → "1M", not "1000k").
func CompactNum(n uint64) string {
	switch {
	case n >= 1_000_000_000:
		return scaleNum(float64(n)/1e9, "B", "")
	case n >= 1_000_000:
		return scaleNum(float64(n)/1e6, "M", "B")
	case n >= 1_000:
		return scaleNum(float64(n)/1e3, "k", "M")
	}
	return strconv.FormatUint(n, 10)
}

func scaleNum(v float64, suf, next string) string {
	r := int64(v*10 + 0.5)
	if r >= 10000 {
		if next != "" {
			return "1" + next
		}
		return "1000" + suf
	}
	return trimNumZero(fmt.Sprintf("%.1f", float64(r)/10)) + suf
}

func trimNumZero(s string) string {
	if i := strings.Index(s, "."); i >= 0 && strings.HasSuffix(s, "0") {
		return s[:i]
	}
	return s
}

// providerResolver is the CLI-process twin of the daemon's proxy resolver
// (internal/app proxy_transport.go): one process-lifetime system-proxy
// detection, shared by every per-provider client below.
var providerResolver = upstreamproxy.NewResolver()

var (
	providerClientsMu sync.Mutex
	providerClients   = map[string]*http.Client{}
)

// ProviderClient returns an HTTP client whose transport follows the FULL
// per-provider proxy resolution — providers.<name>.proxy_url → global proxy →
// env → system proxy → direct — the same order the daemon's forward path uses.
func ProviderClient(cfg *configdomain.Config, provCfg *configdomain.Provider) *http.Client {
	perProvider := ""
	if provCfg != nil {
		perProvider = provCfg.ProxyURL
	}
	return ProxyClient(cfg, perProvider)
}

// ProxyClient resolves an outbound HTTP client with an explicit proxy override
// (e.g. mcp.<name>.proxy_url): proxyURL → global proxy → env → system → direct.
func ProxyClient(cfg *configdomain.Config, proxyURL string) *http.Client {
	global := ""
	if cfg != nil {
		global = cfg.Proxy
	}
	key, proxyFunc, err := providerResolver.Resolve(global, proxyURL)
	if err != nil {
		return &http.Client{Transport: upstreamproxy.AutoTransport()}
	}
	providerClientsMu.Lock()
	defer providerClientsMu.Unlock()
	if client, ok := providerClients[key]; ok {
		return client
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxyFunc
	client := &http.Client{Transport: transport}
	providerClients[key] = client
	return client
}
