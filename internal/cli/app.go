// app.go owns the CLI process composition root: Application command table,
// argument dispatch loop, terminal log-prefix handling, takeover/restore, and
// process-level Run* entries that load config / wire process streams before
// delegating to testable Cmd* functions.
package cli

import (
	"fmt"
	"io"
	"log"
	"os"

	"github.com/mattn/go-isatty"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/takeover"
)

// Command is the process-level adapter for an existing command handler. The
// stream parameters make the front-door contract explicit.
type Command func(args []string, stdin io.Reader, stdout, stderr io.Writer) int

// ProcessCommand adapts a plain handler to the Command contract.
func ProcessCommand(run func([]string)) Command {
	return func(args []string, _ io.Reader, _, _ io.Writer) int {
		run(args)
		return 0
	}
}

// Application is the CLI process composition owner: it binds the concrete
// command handlers once; main only supplies process arguments, streams, and
// the final exit boundary.
type Application struct {
	Serve    func(args []string)
	Commands map[string]Command
}

// NewApplication builds the CLI application. serve is the process-level serve
// driver (it owns signal handling and the listener, so it stays caller-owned).
func NewApplication(serve func(args []string)) *Application {
	app := &Application{Serve: serve}
	app.Commands = map[string]Command{
		"serve":    ProcessCommand(app.Serve),
		"takeover": ProcessCommand(RunTakeover),
		"restore":  ProcessCommand(RunRestore),
		"login":    ProcessCommand(CmdLogin),
		"add":      ProcessCommand(RunAdd),
		"presets":  ProcessCommand(RunPresets),
		"provider": ProcessCommand(RunProvider),
		"logout":   ProcessCommand(RunLogout),
		"usage":    ProcessCommand(RunUsage),
		"models":   ProcessCommand(RunModels),
		"config":   ProcessCommand(CmdConfigRun),
		"routes":   ProcessCommand(RunRoutes),
		"schedule": ProcessCommand(RunSchedule),
		"pin":      ProcessCommand(RunPin),
		"unpin":    ProcessCommand(RunUnpin),
		"unfreeze": ProcessCommand(RunUnfreeze),
		"freeze":   ProcessCommand(RunFreeze),
		"stats":    ProcessCommand(RunStats),
		"doctor":   ProcessCommand(RunDoctor),
		"prune":    ProcessCommand(RunPrune),
		"test":     ProcessCommand(CmdTest),
		"mcp":      ProcessCommand(RunMCP),
		// Stream contract on purpose (no ProcessCommand adapter): the bundled
		// server speaks MCP stdio on the injected stdin/stdout.
		"mcp-server": RunServer,
		"replay":     ProcessCommand(RunReplay),
	}
	return app
}

// Run dispatches args through the registered commands.
func (app *Application) Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return RunArgsWithCommands(args, stdin, stdout, stderr, app.Commands)
}

// RunArgsWithCommands is the CLI dispatch loop: help handling, then the named
// command. Neither layer reads process globals.
func RunArgsWithCommands(
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	commands map[string]Command,
) int {
	if len(args) == 0 {
		_, _ = io.WriteString(stdout, Usage)
		return 1
	}

	cmd := args[0]
	if cmd == "-h" || cmd == "--help" || cmd == "help" {
		_, _ = io.WriteString(stdout, Usage)
		return 0
	}

	if help, ok := Help[cmd]; ok && HasHelpFlag(args[1:]) {
		_, _ = fmt.Fprintln(stdout, help)
		if TakesProvider(cmd) {
			PrintConfigProvidersTo(stdout, args[1:])
		}
		return 0
	}

	run, ok := commands[cmd]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "unknown command: %s\n\n", cmd)
		_, _ = io.WriteString(stdout, Usage)
		return 1
	}
	return run(args[1:], stdin, stdout, stderr)
}

// init drops the standard logger's date/time prefix when the CLI process runs
// on an interactive terminal. serve-family commands override this at startup
// with log.SetFlags(LstdFlags|Lmicroseconds), so daemon and foreground-serve
// operational logs always carry timestamps.
func init() {
	stripLogTimestampsForTerminal(os.Stderr, stdIsTerminal)
}

func stripLogTimestampsForTerminal(stderr io.Writer, isTTY func(fd uintptr) bool) {
	f, ok := stderr.(*os.File)
	if !ok || !isTTY(f.Fd()) {
		return
	}
	log.SetFlags(0)
}

func stdIsTerminal(fd uintptr) bool {
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// HasHelpFlag reports whether args include -h/--help.
func HasHelpFlag(args []string) bool {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			return true
		}
	}
	return false
}

// Process-level command entries: load config / wire process streams, then
// delegate to the testable Cmd* functions.

func RunPin(args []string)         { CmdPin(args, LoadCmdConfig(args)) }
func RunUnpin(args []string)       { CmdUnpin(args, LoadCmdConfig(args)) }
func RunUnfreeze(args []string)    { CmdUnfreeze(args, LoadCmdConfig(args)) }
func RunFreeze(args []string)      { CmdFreeze(args, LoadCmdConfig(args)) }
func RunReplay(args []string)      { CmdReplay(args, LoadCmdConfig(args)) }
func RunUsage(args []string)       { CmdUsage(args, LoadCmdConfig(args)) }
func RunSchedule(args []string)    { CmdSchedule(args, LoadCmdConfig(args)) }
func RunServeStatus(args []string) { CmdServeStatus(args, LoadCmdConfig(args)) }
func RunModels(args []string)      { CmdModels(args, LoadCmdConfig(args), ConfigPath(args)) }
func RunProvider(args []string)    { os.Exit(CmdProvider(args, os.Stdin, os.Stdout, os.Stderr)) }
func RunAdd(args []string)         { os.Exit(CmdAdd(args, os.Stdin, os.Stdout, os.Stderr)) }
func RunPresets(args []string)     { os.Exit(CmdPresets(args, os.Stdin, os.Stdout, os.Stderr)) }

func RunStats(args []string) {
	cfg := LoadCmdConfig(args)
	os.Exit(CmdStats(args, cfg.Listen, os.Stdout, os.Stderr))
}

// RunDoctor is the process-level entry for `doctor`: an invalid config is a
// user-facing diagnostic line (not a log.Fatal), then the offline/live
// scheduling diagnostic runs.
func RunDoctor(args []string) {
	cfg, err := configdomain.LoadEffectiveConfig(ConfigPath(args))
	if err != nil {
		fmt.Println("✗ config invalid: " + err.Error())
		os.Exit(1)
	}
	ApplyProcessConfig(cfg)
	accounts.SetProcessCredentialsMode(cfg.CredentialsMode())
	CmdDoctor(args, cfg, ConfigPath(args))
}

// RunTakeover rewrites a client config to point at the proxy.
// `takeover list` prints the built-in takeover clients.
func RunTakeover(args []string) {
	which := Positional(args)
	if which == "list" {
		for _, c := range takeover.Clients() {
			fmt.Printf("%-12s %-10s %-6s %s\n", c.Name, c.Protocol, c.Format, c.Description)
			fmt.Printf("%-31s%s\n", "", c.File)
		}
		return
	}
	cfg := LoadCmdConfig(args)
	bakDir := takeover.BackupDir(ConfigPath(args))
	facts := takeover.ModelFactsFor(cfg, HomeDir(), takeover.DisabledModelsForHome(HomeDir()))
	if err := takeover.RunTakeover(cfg, which, bakDir, facts); err != nil {
		log.Fatal(err)
	}
}

// RunRestore restores a client config from its takeover backup.
func RunRestore(args []string) {
	which := Positional(args)
	if err := takeover.RunRestore(which, takeover.BackupDir(ConfigPath(args))); err != nil {
		log.Fatal(err)
	}
}
