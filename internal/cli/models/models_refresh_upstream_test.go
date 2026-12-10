package models

import (
	"reflect"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/providerbuild"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

func TestFilterKnownDroppedProbeIDs(t *testing.T) {
	ids := []string{"live", "dead", "fresh", "pending", "account", "configured-drop", "accepted"}
	existing := []string{"live", "configured-drop"}
	upstream := map[string]runtimewire.ModelUpstream{
		"live":            {Present: true},
		"dead":            {Present: true, Dropped: true},
		"pending":         {Present: true, Pending: true},
		"account":         {Present: true},
		"configured-drop": {Present: true, Dropped: true},
		"accepted":        {Present: true, Callable: true},
	}
	got := filterKnownDroppedProbeIDs(ids, existing, upstream, false)
	want := []string{"live", "fresh", "pending", "configured-drop", "accepted"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("default probe ids = %v, want %v", got, want)
	}
	if got := filterKnownDroppedProbeIDs(ids, existing, upstream, true); !reflect.DeepEqual(got, ids) {
		t.Fatalf("forced probe ids = %v, want %v", got, ids)
	}
}

func TestProbeAndWriteModelsNewUnknownStaysOutOfConfig(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{
		"aqp": {Models: []string{"old-model"}},
	}}
	var written []string
	writeCalls := 0
	reloadCalls := 0
	ops := probeAndWriteModelsOps{
		filter:   func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		disabled: func(_ *configdomain.Config, _ string, ids []string) ([]string, []string) { return ids, nil },
		probe: func(_ *configdomain.Config, _ string, ids, _ []string) ([]string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]bool, bool, error) {
			return ids, nil, map[string]runtimewire.ModelProtocols{
				"old-model": {Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegTransient, Anthropic: runtimewire.No, Responses: runtimewire.No},
				"new-model": {Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegTransient, Anthropic: runtimewire.No, Responses: runtimewire.No},
			}, map[string]bool{"old-model": false, "new-model": false}, true, nil
		},
		display: func(*configdomain.Config, string, []string, []DropReason, map[string]runtimewire.ModelProtocols, map[string]string, error, bool) {
		},
		write: func(_ string, _ string, names []string) error {
			writeCalls++
			written = append([]string(nil), names...)
			return nil
		},
		reload: func([]string, *configdomain.Config) { reloadCalls++ },
	}
	if err := probeAndWriteModels(cfg, "aqp", []string{"old-model", "new-model"}, []string{"old-model"}, nil, nil, "config.yaml", ops); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Providers["aqp"].Models; !reflect.DeepEqual(got, []string{"old-model"}) {
		t.Fatalf("config models = %v, want only the configured model", got)
	}
	if writeCalls != 0 || len(written) != 0 {
		t.Fatalf("unknown new model was written: calls=%d models=%v", writeCalls, written)
	}
	if reloadCalls != 1 {
		t.Fatalf("reload calls = %d, want 1 for the persisted verdict/ledger", reloadCalls)
	}
}

// TestPartitionNewUncalledModels: a configured id stays whatever the probe
// said; a new id enters only when the probe PROVED it callable. The proof is
// the probe's own — not a reading of the protocol matrix — so a model with no
// leg in the matrix (a decisions-protocol model) is judged like any other.
func TestPartitionNewUncalledModels(t *testing.T) {
	accepted, pending := partitionNewUncalledModels(
		[]string{"configured-unproven", "new-proven", "new-unproven"},
		map[string]bool{"new-proven": true},
		[]string{"configured-unproven"})
	if want := []string{"configured-unproven", "new-proven"}; !reflect.DeepEqual(accepted, want) {
		t.Errorf("accepted = %v, want %v", accepted, want)
	}
	if want := []string{"new-unproven"}; !reflect.DeepEqual(pending, want) {
		t.Errorf("pending = %v, want %v", pending, want)
	}
}

func TestPersistModelCapsFingerprintChangeDropsUpstreamLedger(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldCfg := configdomain.Provider{Provider: "static", OpenAIBaseURL: "http://old.example/v1"}
	newCfg := configdomain.Provider{Provider: "static", OpenAIBaseURL: "http://new.example/v1"}
	now := time.Now()
	if err := runtimewire.SaveModelCapsFile(modelCapsFilePath(), map[string]runtimewire.ProviderModelCaps{
		"zp": {
			Fingerprint: providerbuild.ProtocolConfigFingerprint(oldCfg), ProbedAt: now,
			Models:   map[string]runtimewire.ModelProtocols{"m": {Chat: runtimewire.Yes}},
			Upstream: map[string]runtimewire.ModelUpstream{"m": {FirstSeen: now, LastSeen: now, Present: true}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if !persistModelCaps("zp", newCfg, map[string]runtimewire.ModelProtocols{"m": {Chat: runtimewire.Yes}}, nil) {
		t.Fatal("persistModelCaps failed")
	}
	loaded, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded["zp"].Upstream; len(got) != 0 {
		t.Fatalf("stale upstream ledger survived fingerprint change: %+v", got)
	}
}
