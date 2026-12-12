package providerbuild

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestResolveCodexClientVersion(t *testing.T) {
	cli := func() string { return "0.144.1" }
	cache := func() string { return "0.130.0" }

	// nil probes are "no answer", not a panic — offline callers (takeover's
	// AuthenticatedProvidersForHome) pass zero BuildOptions and must not need
	// the process/filesystem probes just to fold a codex provider into the
	// authenticated set.
	if got := resolveCodexClientVersion("", nil, nil); got != defaultCodexClientVersion {
		t.Errorf("nil probes should fall back to the constant: got %q want %q", got, defaultCodexClientVersion)
	}
	if got := resolveCodexClientVersion("0.200.0", nil, nil); got != "0.200.0" {
		t.Errorf("config should win over nil probes: got %q", got)
	}

	// config value wins.
	if got := resolveCodexClientVersion("0.200.0", cli, cache); got != "0.200.0" {
		t.Errorf("config should win: got %q want 0.200.0", got)
	}
	// config empty -> cli.
	if got := resolveCodexClientVersion("", cli, cache); got != "0.144.1" {
		t.Errorf("cli fallback: got %q want 0.144.1", got)
	}
	// config + cli empty -> cache.
	if got := resolveCodexClientVersion("", func() string { return "" }, cache); got != "0.130.0" {
		t.Errorf("cache fallback: got %q want 0.130.0", got)
	}
	// all empty -> constant.
	if got := resolveCodexClientVersion("", func() string { return "" }, func() string { return "" }); got != defaultCodexClientVersion {
		t.Errorf("constant fallback: got %q want %q", got, defaultCodexClientVersion)
	}
	// whitespace-only config is treated as empty.
	if got := resolveCodexClientVersion("  ", cli, cache); got != "0.144.1" {
		t.Errorf("whitespace config should fall through: got %q", got)
	}
}

func TestParseSemver(t *testing.T) {
	cases := []struct{ in, want string }{
		{"codex 0.144.1", "0.144.1"},
		{"codex 0.144.1\n", "0.144.1"},
		{"codex 1.0.0 (abcd123) ", "1.0.0"},
		{"no version here", ""},
	}
	for _, c := range cases {
		if got := parseSemver(c.in); got != c.want {
			t.Errorf("parseSemver(%q): got %q want %q", c.in, got, c.want)
		}
	}
}

func TestCodexHomeAndCLIVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	if got, want := codexHome(), filepath.Join(home, ".codex"); got != want {
		t.Errorf("codexHome() = %q, want %q", got, want)
	}
	custom := filepath.Join(home, "custom-codex")
	t.Setenv("CODEX_HOME", custom)
	if got := codexHome(); got != custom {
		t.Errorf("codexHome(CODEX_HOME) = %q, want %q", got, custom)
	}

	// Missing codex binary on isolated PATH returns "".
	emptyBin := t.TempDir()
	t.Setenv("PATH", emptyBin)
	if got := codexCLIVersion(); got != "" {
		t.Errorf("codexCLIVersion(absent) = %q, want empty", got)
	}

	// Present fake codex binary returns parsed semver.
	if runtime.GOOS != "windows" {
		fake := filepath.Join(emptyBin, "codex")
		if err := os.WriteFile(fake, []byte("#!/bin/sh\necho 'codex 0.155.2'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := codexCLIVersion(); got != "0.155.2" {
			t.Errorf("codexCLIVersion(fake) = %q, want 0.155.2", got)
		}
	}
}
