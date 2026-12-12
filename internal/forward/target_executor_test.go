package forward

import (
	"net/http"
	"path/filepath"
	"testing"

	"model-proxy/internal/protocol"
)

// TestTargetExecutorKeepsANilResponsesStateANilInterface: the executor guards
// its Responses continuation writes with `Responses != nil`. Assigning a nil
// *ResponsesStateStore into that interface field would make the guards true
// with nothing behind them — a typed-nil trap that is harmless only for as
// long as every guard has a second condition. With no store configured the
// executor must see a nil interface; with one, the store itself.
func TestTargetExecutorKeepsANilResponsesStateANilInterface(t *testing.T) {
	services := Services{
		Client:     &http.Client{},
		NewState:   func(Snapshot, Runtime) State { return newFakeHealthGate() },
		NewEffects: func(uint64) Effects { return &fakeEffects{} },
	}
	build := func() Executor {
		return pipeline{svc: services}.targetExecutor(Runtime{}, Snapshot{}, "up")
	}
	if got := build().Responses; got != nil {
		t.Fatalf("executor.Responses = %#v with no state store, want a nil interface", got)
	}

	store := protocol.NewResponsesStateStore(filepath.Join(t.TempDir(), "responses_state.json"))
	t.Cleanup(store.Close)
	services.ResponsesState = store
	if got := build().Responses; got == nil {
		t.Fatal("executor.Responses is nil with a state store configured")
	}
}
