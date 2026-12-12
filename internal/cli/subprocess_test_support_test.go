package cli

import (
	"os"
	"testing"

	"model-proxy/internal/cli/clitest"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/display"
)

// TestHelperProcess is the unified subprocess entrypoint for all CLI command
// tests that call os.Exit / log.Fatal, and doubles as the fake MCP stdio child
// when MCP_STDIO_CHILD is set without MP_CLI_HELPER=1.
func TestHelperProcess(t *testing.T) {
	switch os.Getenv("MCP_STDIO_CHILD") {
	case "1", "no-proto", "dies":
		if os.Getenv("MP_CLI_HELPER") != "1" {
			os.Exit(runStdioChild())
		}
	}
	daemonEnv := func() DaemonEnv {
		return DaemonEnv{LoadConfig: configdomain.LoadConfig, Executable: os.Args[0], Stdout: os.Stdout, Stderr: os.Stderr}
	}
	clitest.HelperProcess(t, map[string]func([]string){
		"add":      RunAdd,
		"config":   CmdConfigRun,
		"doctor":   RunDoctor,
		"freeze":   RunFreeze,
		"login":    CmdLogin,
		"logout":   RunLogout,
		"mcp":      RunMCP,
		"models":   RunModels,
		"pin":      RunPin,
		"presets":  RunPresets,
		"provider": RunProvider,
		"replay":   RunReplay,
		"restore":  RunRestore,
		"routes":   RunRoutes,
		"schedule": RunSchedule,
		"takeover": RunTakeover,
		"test":     CmdTest,
		"unfreeze": RunUnfreeze,
		"unpin":    RunUnpin,
		"usage":    RunUsage,
		"stop": func(args []string) {
			CmdStop(daemonEnv(), ParseArgs(args), display.Yellow, display.Gray, display.Green)
		},
		"reload": func(args []string) {
			CmdReload(daemonEnv(), ParseArgs(args), display.Yellow, display.Gray, display.Green)
		},
	})
}

// isolateHome pins HOME to a fresh temp dir for in-process command tests so
// LazyAccountStore never resolves the real ~/.model-proxy.
func isolateHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
}
