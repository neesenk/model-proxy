// pin_health.go owns the daemon runtime control commands: `pin`/`unpin`
// (temporary runtime route hot-switch), `freeze` (operator-exclude a provider
// from scheduling), and `unfreeze` (clear frozen runtime health state).
package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
)

// CmdPin sets a pin with <route> <provider> [--ttl DUR], or lists active pins
// when invoked with no positional arguments.
func CmdPin(args []string, cfg *configdomain.Config) {
	base := "http://" + cfg.Listen
	pos := PositionalArgs(args)
	if len(pos) == 0 {
		out, err := DoListPins(base)
		EmitPinResult(os.Stdout, os.Stderr, out, err, cfg.Listen)
		return
	}
	if len(pos) < 2 {
		fmt.Fprintf(os.Stderr, "%s usage: model-proxy pin <route> <provider> [--ttl DUR]\n", display.Red("✗"))
		os.Exit(1)
	}
	out, err := DoPin(base, pos[0], pos[1], ParsePinTTL(args))
	EmitPinResult(os.Stdout, os.Stderr, out, err, cfg.Listen)
}

// CmdUnpin removes a route's pin.
func CmdUnpin(args []string, cfg *configdomain.Config) {
	pos := PositionalArgs(args)
	if len(pos) == 0 {
		fmt.Fprintf(os.Stderr, "%s usage: model-proxy unpin <route>\n", display.Red("✗"))
		os.Exit(1)
	}
	out, err := DoUnpin("http://"+cfg.Listen, pos[0])
	EmitPinResult(os.Stdout, os.Stderr, out, err, cfg.Listen)
}

// CmdFreeze marks a provider operator-frozen via POST /api/health/freeze.
func CmdFreeze(args []string, cfg *configdomain.Config) {
	pos := PositionalArgs(args)
	if len(pos) == 0 {
		fmt.Fprintf(os.Stderr, "%s usage: model-proxy freeze <provider>\n", display.Red("✗"))
		os.Exit(1)
	}
	out, err := DoFreeze("http://"+cfg.Listen, pos[0])
	EmitPinResult(os.Stdout, os.Stderr, out, err, cfg.Listen)
}

// CmdUnfreeze clears frozen runtime health state via POST /api/health/reset
// (all providers when invoked without arguments).
func CmdUnfreeze(args []string, cfg *configdomain.Config) {
	provider := ""
	if pos := PositionalArgs(args); len(pos) > 0 {
		provider = pos[0]
	}
	out, err := DoUnfreeze("http://"+cfg.Listen, provider)
	EmitPinResult(os.Stdout, os.Stderr, out, err, cfg.Listen)
}

// EmitPinResult prints a Do* result line to stdout, or a ✗ error to stderr +
// exit 1. Extracted so tests drive Do* directly without os.Exit.
func EmitPinResult(stdout, stderr io.Writer, out string, err error, listen string) {
	if err != nil {
		if IsDaemonUnreachable(err) {
			fmt.Fprintf(stderr, "%s cannot reach daemon at %s: %v\nis `model-proxy serve` running?\n", display.Red("✗"), listen, err)
		} else {
			fmt.Fprintf(stderr, "%s %s\n", display.Red("✗"), err)
		}
		os.Exit(1)
	}
	fmt.Fprint(stdout, out)
}

// DoPin sets a pin via POST /api/pin and returns the rendered result line.
func DoPin(base, route, provider string, ttl time.Duration) (string, error) {
	var out struct {
		ExpiresAt string `json:"expires_at"`
	}
	payload := map[string]any{
		"route": route, "provider": provider, "ttl_seconds": int64(ttl.Seconds()),
	}
	if err := daemonPostJSONDecode(base, "/api/pin", payload, "pin", &out); err != nil {
		return "", err
	}
	suffix := "no expiry (until unpin or restart)"
	if out.ExpiresAt != "" {
		suffix = "expires " + out.ExpiresAt
	}
	return fmt.Sprintf("%s pinned %s → %s (%s)\n", display.Green("✓"), route, provider, suffix), nil
}

// DoUnpin removes a pin via DELETE /api/pin?route= and returns the result line.
func DoUnpin(base, route string) (string, error) {
	rb, status, err := DaemonDo(http.MethodDelete, base, "/api/pin?"+url.Values{"route": {route}}.Encode())
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("daemon returned HTTP %d: %s", status, display.Truncate(string(rb), 200))
	}
	var out struct {
		Removed bool `json:"removed"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return "", fmt.Errorf("parse unpin response: %v", err)
	}
	if out.Removed {
		return fmt.Sprintf("%s unpinned %s\n", display.Green("✓"), route), nil
	}
	return fmt.Sprintf("%s no pin on %s\n", display.Dim("•"), route), nil
}

// DoListPins fetches GET /api/pin and returns the rendered pin table.
func DoListPins(base string) (string, error) {
	rb, status, err := DaemonGet(base, "/api/pin")
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("daemon returned HTTP %d: %s", status, display.Truncate(string(rb), 200))
	}
	var out struct {
		Pins []struct {
			Route     string `json:"route"`
			Provider  string `json:"provider"`
			ExpiresAt string `json:"expires_at"`
		} `json:"pins"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return "", fmt.Errorf("parse pins response: %w", err)
	}
	if len(out.Pins) == 0 {
		return "(no active pins)\n", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-24s %-20s %s\n", "ROUTE", "PROVIDER", "EXPIRES")
	for _, p := range out.Pins {
		exp := p.ExpiresAt
		if exp == "" {
			exp = "never"
		}
		fmt.Fprintf(&b, "%-24.24s %-20.20s %s\n", p.Route, p.Provider, exp)
	}
	return b.String(), nil
}

// DoFreeze posts /api/health/freeze and renders the result line.
func DoFreeze(base, provider string) (string, error) {
	var out struct {
		Frozen []string `json:"frozen"`
	}
	if err := postProviderOp(base, "/api/health/freeze", provider, &out); err != nil {
		return "", err
	}
	if len(out.Frozen) == 0 {
		return fmt.Sprintf("%s no matching provider for %s\n", display.Dim("•"), provider), nil
	}
	return fmt.Sprintf("%s froze %s: %s\n", display.Green("✓"), provider, strings.Join(out.Frozen, ", ")), nil
}

// DoUnfreeze posts /api/health/reset and renders the result line.
func DoUnfreeze(base, provider string) (string, error) {
	var out struct {
		Cleared           []string `json:"cleared"`
		ModelLocksCleared int      `json:"model_locks_cleared"`
	}
	if err := postProviderOp(base, "/api/health/reset", provider, &out); err != nil {
		return "", err
	}
	scope := "all providers"
	if provider != "" {
		scope = provider
	}
	if len(out.Cleared) == 0 && out.ModelLocksCleared == 0 {
		return fmt.Sprintf("%s no frozen state on %s\n", display.Dim("•"), scope), nil
	}
	names := strings.Join(out.Cleared, ", ")
	if names == "" {
		names = "(no provider cooldowns)"
	}
	return fmt.Sprintf("%s unfroze %s: %s (+%d model lock(s))\n", display.Green("✓"), scope, names, out.ModelLocksCleared), nil
}

// IsDaemonUnreachable reports whether err is a connection failure to the daemon
// (so the CLI can append the "is model-proxy serve running?" hint).
func IsDaemonUnreachable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "connection refused")
}

// ParsePinTTL extracts a --ttl duration from args (e.g. "--ttl 1h" or "--ttl=1h").
// Zero (the default) means no expiry.
func ParsePinTTL(args []string) time.Duration {
	if s := FlagStringValue(args, "--ttl"); s != "" {
		return ParseTTLValue(s)
	}
	return 0
}

func ParseTTLValue(s string) time.Duration {
	if d, err := time.ParseDuration(s); err == nil {
		return d
	}
	fmt.Fprintf(os.Stderr, "%s invalid --ttl %q (use a Go duration like 1h, 30m, 2h45m)\n", display.Red("✗"), s)
	os.Exit(1)
	return 0
}
