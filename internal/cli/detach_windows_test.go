//go:build windows

package cli_test

import (
	"testing"

	serve "model-proxy/internal/cli"
)

func TestSysProcAttrDetachWindows(t *testing.T) {
	if got := serve.SysProcAttrDetach(); got != nil {
		t.Fatalf("SysProcAttrDetach() = %#v, want nil on Windows", got)
	}
}
