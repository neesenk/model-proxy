package admin

import (
	"testing"

	"model-proxy/internal/cli/clitest"
)

// TestHelperProcess is the subprocess entrypoint for admin command tests
// (CmdPin/CmdUnpin/CmdUnfreeze/CmdFreeze/ParseTTLValue os.Exit on usage and
// daemon error paths). See clitest.HelperProcess.
func TestHelperProcess(t *testing.T) {
	clitest.HelperProcess(t, map[string]func([]string){
		"pin":      RunPin,
		"unpin":    RunUnpin,
		"unfreeze": RunUnfreeze,
		"freeze":   RunFreeze,
	})
}

// isolateHome pins HOME to a fresh temp dir for the in-process command tests:
// the credential-pool seam (framework.LazyAccountStore) resolves HomeDir
// lazily on every call precisely so tests can isolate it, and without this an
// in-process RunPin/RunUnpin/RunFreeze/RunUnfreeze would resolve the real
// ~/.model-proxy. The subprocess runner (clitest.RunCLI*) already pins HOME
// and TMPDIR per invocation; these four tests bypass it.
func isolateHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
}
