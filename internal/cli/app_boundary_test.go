package cli

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"model-proxy/internal/cli/clitest"
)

// serveStub is a no-op process-level serve driver for Application composition
// tests; the serve command is never dispatched by these tests.
func serveStub([]string) {}

func TestRunCLIArgsTopLevelContract(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantStdout string
		wantStderr string
		wantCode   int
	}{
		{
			name:       "no arguments",
			wantStdout: Usage,
			wantCode:   1,
		},
		{
			name:       "short help",
			args:       []string{"-h"},
			wantStdout: Usage,
			wantCode:   0,
		},
		{
			name:       "long help",
			args:       []string{"--help"},
			wantStdout: Usage,
			wantCode:   0,
		},
		{
			name:       "help command",
			args:       []string{"help"},
			wantStdout: Usage,
			wantCode:   0,
		},
		{
			name:       "unknown command",
			args:       []string{"not-a-command"},
			wantStdout: Usage,
			wantStderr: "unknown command: not-a-command\n\n",
			wantCode:   1,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := NewApplication(serveStub).Run(
				test.args,
				strings.NewReader("stdin must not be read for top-level routing"),
				&stdout,
				&stderr,
			)
			requireCLIResult(
				t,
				code,
				stdout.String(),
				stderr.String(),
				test.wantCode,
				test.wantStdout,
				test.wantStderr,
			)
		})
	}
}

func TestRunCLIArgsCommandHelpContract(t *testing.T) {
	helpCommands := []string{
		"add",
		"config",
		"doctor",
		"freeze",
		"login",
		"logout",
		"mcp",
		"mcp-server",
		"models",
		"pin",
		"presets",
		"provider",
		"prune",
		"replay",
		"restore",
		"routes",
		"schedule",
		"serve",
		"stats",
		"takeover",
		"test",
		"unfreeze",
		"unpin",
		"usage",
	}
	gotCommands := make([]string, 0, len(Help))
	for command := range Help {
		gotCommands = append(gotCommands, command)
	}
	sort.Strings(gotCommands)
	if got, want := strings.Join(gotCommands, ","), strings.Join(helpCommands, ","); got != want {
		t.Fatalf("Help keys = %q, want exactly %q; update the exhaustive help cases", got, want)
	}

	// The provider appendix reads providers from the provider.json store
	// (HOME-anchored): pin HOME before WriteTempConfig seeds provider.json so
	// the machine's real store can never leak into the expected output.
	t.Setenv("HOME", t.TempDir())
	configFile := clitest.WriteTempConfig(t, clitest.MinimalConfig)
	providerAppendix := fmt.Sprintf(
		"\nProviders (from config):\n  %-14s  provider=%-12s  %s\n",
		"aqp",
		"aqp",
		"https://example.invalid/compass-api/v1",
	)

	for _, command := range helpCommands {
		command := command
		t.Run(command, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := NewApplication(serveStub).Run(
				[]string{command, "--help", "--config", configFile},
				strings.NewReader("stdin must not be read for command help"),
				&stdout,
				&stderr,
			)
			wantStdout := Help[command] + "\n"
			if TakesProvider(command) {
				wantStdout += providerAppendix
			}
			requireCLIResult(
				t,
				code,
				stdout.String(),
				stderr.String(),
				0,
				wantStdout,
				"",
			)
		})
	}

	t.Run("short flag uses the same exact output", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := NewApplication(serveStub).Run(
			[]string{"serve", "-h"},
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		requireCLIResult(
			t,
			code,
			stdout.String(),
			stderr.String(),
			0,
			Help["serve"]+"\n",
			"",
		)
	})
}

func TestRunCLIArgsDispatchContract(t *testing.T) {
	t.Parallel()

	stdin := strings.NewReader("input")
	var stdout, stderr bytes.Buffer
	var gotArgs []string
	commands := map[string]Command{
		"probe": func(args []string, gotStdin io.Reader, gotStdout, gotStderr io.Writer) int {
			gotArgs = append([]string(nil), args...)
			if gotStdin != stdin {
				t.Error("handler did not receive the injected stdin")
			}
			_, _ = io.WriteString(gotStdout, "probe stdout\n")
			_, _ = io.WriteString(gotStderr, "probe stderr\n")
			return 7
		},
	}
	code := RunArgsWithCommands(
		[]string{"probe", "first", "--flag"},
		stdin,
		&stdout,
		&stderr,
		commands,
	)
	requireCLIResult(
		t,
		code,
		stdout.String(),
		stderr.String(),
		7,
		"probe stdout\n",
		"probe stderr\n",
	)
	if got, want := strings.Join(gotArgs, "\x00"), "first\x00--flag"; got != want {
		t.Fatalf("handler args = %q, want %q", gotArgs, []string{"first", "--flag"})
	}
}

func TestCLICommandRegistryIsExhaustive(t *testing.T) {
	wantTargets := map[string]string{
		"add":      "RunAdd",
		"presets":  "RunPresets",
		"provider": "RunProvider",
		"config":   "CmdConfigRun",
		"doctor":   "RunDoctor",
		"freeze":   "RunFreeze",
		"login":    "CmdLogin",
		"logout":   "RunLogout",
		"mcp":      "RunMCP",
		// Stream-bound direct binding (no ProcessCommand adapter): the
		// bundled stdio MCP server consumes the injected stdin/stdout. The
		// archtest interaction contract keeps the explicit allowlist.
		"mcp-server": "RunServer",
		"models":     "RunModels",
		"pin":        "RunPin",
		"prune":      "RunPrune",
		"replay":     "RunReplay",
		"restore":    "RunRestore",
		"schedule":   "RunSchedule",
		"serve":      "app.Serve",
		"stats":      "RunStats",
		"takeover":   "RunTakeover",
		"test":       "CmdTest",
		"unfreeze":   "RunUnfreeze",
		"unpin":      "RunUnpin",
		"usage":      "RunUsage",
		"routes":     "RunRoutes",
	}
	app := NewApplication(serveStub)
	gotCommands := make([]string, 0, len(app.Commands))
	for command := range app.Commands {
		gotCommands = append(gotCommands, command)
	}
	sort.Strings(gotCommands)
	wantCommands := make([]string, 0, len(wantTargets))
	for command := range wantTargets {
		wantCommands = append(wantCommands, command)
	}
	sort.Strings(wantCommands)
	if got, want := strings.Join(gotCommands, ","), strings.Join(wantCommands, ","); got != want {
		t.Fatalf("CLI command registry = %q, want exactly %q", got, want)
	}

	gotTargets := parseApplicationCommandTargets(t)
	if len(gotTargets) != len(wantTargets) {
		t.Fatalf("CLI command target count = %d, want %d: %#v", len(gotTargets), len(wantTargets), gotTargets)
	}
	for command, wantTarget := range wantTargets {
		if gotTarget := gotTargets[command]; gotTarget != wantTarget {
			t.Errorf("NewApplication().commands[%q] target = %q, want %q", command, gotTarget, wantTarget)
		}
	}
}

func parseApplicationCommandTargets(t *testing.T) map[string]string {
	t.Helper()
	files := parseCLIProductionFiles(t)
	constructor := findCLIProductionFunc(t, files, "NewApplication")
	targets := map[string]string{}
	assignments := 0
	ast.Inspect(constructor.Body, func(node ast.Node) bool {
		assignment, ok := node.(*ast.AssignStmt)
		if !ok || assignment.Tok != token.ASSIGN || len(assignment.Lhs) != 1 || len(assignment.Rhs) != 1 {
			return true
		}
		field, ok := assignment.Lhs[0].(*ast.SelectorExpr)
		if !ok || field.Sel.Name != "Commands" || !identIs(field.X, "app") {
			return true
		}
		assignments++
		literal, ok := assignment.Rhs[0].(*ast.CompositeLit)
		if !ok {
			t.Fatalf("NewApplication app.Commands value = %T, want map literal", assignment.Rhs[0])
		}
		for _, element := range literal.Elts {
			entry, ok := element.(*ast.KeyValueExpr)
			if !ok {
				t.Fatalf("NewApplication app.Commands element = %T, want key/value", element)
			}
			key, ok := entry.Key.(*ast.BasicLit)
			if !ok || key.Kind != token.STRING {
				t.Fatalf("NewApplication app.Commands key = %T, want string literal", entry.Key)
			}
			command := strings.Trim(key.Value, `"`)
			if call, ok := entry.Value.(*ast.CallExpr); ok && len(call.Args) == 1 && identIs(call.Fun, "ProcessCommand") {
				entry.Value = call.Args[0]
			} else if _, ok := entry.Value.(*ast.SelectorExpr); !ok {
				if _, ok := entry.Value.(*ast.Ident); !ok {
					t.Fatalf("NewApplication().commands[%q] value = %T, want ProcessCommand(handler) or a direct stream-bound handler", command, entry.Value)
				}
			}
			handler := expressionName(entry.Value)
			if handler == "" {
				t.Fatalf("NewApplication().commands[%q] handler = %T, want concrete handler", command, entry.Value)
			}
			if previous, exists := targets[command]; exists {
				t.Fatalf("duplicate NewApplication().commands[%q]: %s and %s", command, previous, handler)
			}
			targets[command] = handler
		}
		return true
	})
	if assignments != 1 {
		t.Fatalf("NewApplication app.Commands assignments = %d, want exactly 1 concrete map", assignments)
	}
	return targets
}

func requireCLIResult(
	t *testing.T,
	code int,
	stdout string,
	stderr string,
	wantCode int,
	wantStdout string,
	wantStderr string,
) {
	t.Helper()
	if code != wantCode {
		t.Errorf("exit code = %d, want %d", code, wantCode)
	}
	if stdout != wantStdout {
		t.Errorf("stdout mismatch\n--- got ---\n%q\n--- want ---\n%q", stdout, wantStdout)
	}
	if stderr != wantStderr {
		t.Errorf("stderr mismatch\n--- got ---\n%q\n--- want ---\n%q", stderr, wantStderr)
	}
}

func parseCLIProductionFiles(t *testing.T) []*ast.File {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fileSet := token.NewFileSet()
	files := make([]*ast.File, 0, len(paths))
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		files = append(files, file)
	}
	if len(files) == 0 {
		t.Fatal("no production Go files found")
	}
	return files
}

func findCLIProductionFunc(t *testing.T, files []*ast.File, name string) *ast.FuncDecl {
	t.Helper()
	var found []*ast.FuncDecl
	for _, file := range files {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if ok && function.Recv == nil && function.Name.Name == name {
				found = append(found, function)
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("production function %s declarations = %d, want exactly 1", name, len(found))
	}
	return found[0]
}

func identIs(expression ast.Expr, name string) bool {
	identifier, ok := expression.(*ast.Ident)
	return ok && identifier.Name == name
}

func expressionName(expression ast.Expr) string {
	switch value := expression.(type) {
	case *ast.Ident:
		return value.Name
	case *ast.SelectorExpr:
		base := expressionName(value.X)
		if base == "" {
			return ""
		}
		return base + "." + value.Sel.Name
	case *ast.ParenExpr:
		return expressionName(value.X)
	default:
		return ""
	}
}

// stripLogTimestampsForTerminal: log flags only change for an interactive
// terminal — buffers, /dev/null and pipes keep the default timestamps.
func TestStripLogTimestampsForTerminal(t *testing.T) {
	saved := log.Flags()
	t.Cleanup(func() { log.SetFlags(saved) })

	yes := func(uintptr) bool { return true }
	no := func(uintptr) bool { return false }

	// Non-file writer (test buffers, dispatch streams): never strips.
	log.SetFlags(log.LstdFlags)
	stripLogTimestampsForTerminal(&bytes.Buffer{}, yes)
	if log.Flags() != log.LstdFlags {
		t.Errorf("buffer stderr: flags changed to %d, want untouched", log.Flags())
	}

	// A real file that is NOT a terminal (/dev/null): never strips.
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	stripLogTimestampsForTerminal(devnull, no)
	if log.Flags() != log.LstdFlags {
		t.Errorf("non-tty file: flags changed to %d, want untouched", log.Flags())
	}

	// A terminal: timestamps stripped so CLI output reads like command
	// output, not a log file.
	stripLogTimestampsForTerminal(devnull, yes)
	if log.Flags() != 0 {
		t.Errorf("tty: flags = %d, want 0 (no timestamp prefix)", log.Flags())
	}
}

// This file pins the cross-referenced CLI wiring that must move together:
// command registry (app.go NewApplication) ↔ -h usage list + per-command help
// (help.go) ↔ docs sections (CLI.md) ↔ the test-subprocess dispatch
// (subprocess_test_support_test.go). Each contract is checked against the real
// registry so adding/removing a command without updating its help text or docs
// fails here instead of drifting silently.

// usageCommandNames extracts the first token of every command line in the
// Usage "Commands:" section (e.g. "  routes [model]       ..." -> "routes").
func usageCommandNames(t *testing.T) map[string]string {
	t.Helper()
	start := strings.Index(Usage, "Commands:\n")
	end := strings.Index(Usage, "Options:")
	if start < 0 || end < 0 || end < start {
		t.Fatal("Usage: cannot locate Commands:/Options: sections")
	}
	out := map[string]string{}
	line := regexp.MustCompile(`^  (\S+)(.*)$`)
	for _, l := range strings.Split(Usage[start+len("Commands:\n"):end], "\n") {
		m := line.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		out[m[1]] = strings.TrimSpace(m[2])
	}
	if len(out) == 0 {
		t.Fatal("Usage: no command lines parsed")
	}
	return out
}

// registeredCommands builds the registry the same way production does.
func registeredCommands(t *testing.T) map[string]bool {
	t.Helper()
	app := NewApplication(func([]string) {})
	if len(app.Commands) == 0 {
		t.Fatal("NewApplication registered no commands")
	}
	out := make(map[string]bool, len(app.Commands))
	for cmd := range app.Commands {
		out[cmd] = true
	}
	return out
}

// TestHelpCoversRegisteredCommands pins the help contract in BOTH directions:
// every command registered in NewApplication must appear in the `-h` usage
// list AND have a per-command `<command> -h` entry (Help map), and every
// usage-listed command must be registered (minus `help`, which the dispatcher
// intercepts instead of registering). Adding a command without its help text —
// or leaving a stale entry after removing one — fails here.
func TestHelpCoversRegisteredCommands(t *testing.T) {
	registry := registeredCommands(t)
	usage := usageCommandNames(t)

	for cmd := range registry {
		if _, ok := usage[cmd]; !ok {
			t.Errorf("command %q is registered but missing from the -h usage list", cmd)
		}
		if _, ok := Help[cmd]; !ok {
			t.Errorf("command %q is registered but has no per-command help entry (Help map)", cmd)
		}
	}
	for cmd, desc := range usage {
		if _, registered := registry[cmd]; !registered && cmd != "help" {
			t.Errorf("usage list has %q but it is not a registered command (stale entry?)", cmd)
		}
		if desc == "" {
			t.Errorf("usage entry %q has no description", cmd)
		}
		if _, ok := Help[cmd]; cmd == "help" && ok {
			t.Error("help is intercepted before the Help map; a Help[\"help\"] entry is dead text")
		}
	}
	if _, ok := usage["help"]; !ok {
		t.Error("usage list must document the help command")
	}
}

// TestSubprocessDispatchCasesAreRegisteredCommands pins the test-infrastructure
// side of the same wiring: every `"<cmd>":` handler key in the helper-process
// dispatch (subprocess_test_support_test.go) must name a registered command.
// runCLI tests route through that map, so a stale or mistyped key either
// silently never runs or 2s with "unknown MP_SUBCMD".
func TestSubprocessDispatchCasesAreRegisteredCommands(t *testing.T) {
	data, err := os.ReadFile("subprocess_test_support_test.go")
	if err != nil {
		t.Fatalf("read subprocess dispatch: %v", err)
	}
	registry := registeredCommands(t)
	// stop/reload are `serve` subcommands with direct dispatch entries here
	// (their handlers are cliserve.Cmd*), not top-level registry commands.
	serveSubcommands := map[string]bool{"stop": true, "reload": true}
	re := regexp.MustCompile(`(?m)^\t\t"([a-z]+)":`)
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(data), -1) {
		cmd := m[1]
		seen[cmd] = true
		if !registry[cmd] && !serveSubcommands[cmd] {
			t.Errorf("subprocess dispatch has case %q but %q is not a registered command (stale entry?)", cmd, cmd)
		}
	}
	if len(seen) == 0 {
		t.Fatal("no cases parsed from subprocess_test_support_test.go — dispatch contract is blind")
	}
}

// TestCLIMDDocumentsRegisteredCommands pins docs sync (AGENTS 红线 6): every
// registered command must have a `## N. `…“ section in CLI.md, and every
// command named in a CLI.md section heading must be registered. `help` is the
// only exemption (it has no section; the -h list documents it).
func TestCLIMDDocumentsRegisteredCommands(t *testing.T) {
	data, err := os.ReadFile("../../CLI.md")
	if err != nil {
		t.Fatalf("read CLI.md: %v", err)
	}
	documented := map[string]bool{}
	heading := regexp.MustCompile(`(?m)^## .*$`)
	tick := regexp.MustCompile("`([^`]+)`")
	for _, line := range heading.FindAllString(string(data), -1) {
		for _, phrase := range tick.FindAllStringSubmatch(line, -1) {
			cmd := strings.Fields(phrase[1])[0]
			cmd = strings.TrimSuffix(cmd, "|") // e.g. `config init|print|check`
			if strings.HasPrefix(cmd, "-") {
				continue // flag phrases (e.g. `--live`), not commands
			}
			documented[cmd] = true
		}
	}
	if len(documented) == 0 {
		t.Fatal("no command headings parsed from CLI.md — docs contract is blind")
	}

	registry := registeredCommands(t)
	var missing, stale []string
	for cmd := range registry {
		if cmd != "help" && !documented[cmd] {
			missing = append(missing, cmd)
		}
	}
	for cmd := range documented {
		if !registry[cmd] && cmd != "help" {
			stale = append(stale, cmd)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) > 0 {
		t.Errorf("CLI.md has no section for registered command(s): %s — add a `## N. ` section per command", strings.Join(missing, ", "))
	}
	if len(stale) > 0 {
		t.Errorf("CLI.md sections name unregistered command(s): %s — stale docs after a removal?", strings.Join(stale, ", "))
	}
}

// TestPruneHelpDocumentsArchives keeps `prune -h` in step with CLI.md §24 and
// the command's behavior: since the request-log cold tier, prune deletes .zst
// archives too, ages them by the day stamp carried in the name, and passes
// over .zst.tmp files. The help text stayed at the pre-archive mtime-only
// wording while the package comment and CLI.md moved (2026-11-26 audit).
func TestPruneHelpDocumentsArchives(t *testing.T) {
	help := Help["prune"]
	if help == "" {
		t.Fatal("Help map has no prune entry")
	}
	for _, want := range []string{".zst archives", "day stamp", ".zst.tmp"} {
		if !strings.Contains(help, want) {
			t.Errorf("prune help does not mention %q:\n%s", want, help)
		}
	}
	if strings.Contains(help, "(mtime, same rule") {
		t.Errorf("prune help still carries the pre-archive mtime-only wording:\n%s", help)
	}
}

func TestTakesProvider(t *testing.T) {
	for _, cmd := range []string{"login", "logout", "usage"} {
		if !TakesProvider(cmd) {
			t.Errorf("TakesProvider(%q)=false want true", cmd)
		}
	}
	for _, cmd := range []string{"models", "serve", "schedule", "doctor", "config", "takeover", "help", ""} {
		if TakesProvider(cmd) {
			t.Errorf("TakesProvider(%q)=true want false", cmd)
		}
	}
}
