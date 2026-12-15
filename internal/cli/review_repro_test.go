package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	runtimewire "model-proxy/internal/runtime/wirecap"
)

type reproDecisionsProv struct{}

func (*reproDecisionsProv) AuthHeaders(*http.Request) error                              { return nil }
func (*reproDecisionsProv) Refresh() error                                               { return nil }
func (*reproDecisionsProv) RewriteRequest(u string, b []byte, _ string) (string, []byte) { return u, b }
func (*reproDecisionsProv) Quota() (*provider.QuotaSnapshot, error)                      { return nil, nil }
func (*reproDecisionsProv) FetchModels(context.Context) ([]string, error)                { return nil, nil }
func (*reproDecisionsProv) ExtraHeaders(*http.Request, []byte, string, string)           {}
func (*reproDecisionsProv) FilterModelIDs(ids []string) ([]string, []string)             { return ids, nil }
func (*reproDecisionsProv) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{Method: http.MethodPost, Path: "/systemone", Body: []byte(`{"model":"` + modelID + `"}`)}
}

// F21 [P1]: CLI models refresh on a decisions provider (typesafe) records
// protocols[id] = {Chat:No, Anthropic:No, Responses:No} even when a new model
// encounters a transient 503. persistUpstreamLedger then computes
// record.Pending = matrix.ProbePending() == false, so filterKnownDroppedProbeIDs
// permanently skips the new model on every future non-force refresh.
func TestRepro_DecisionsNewModelTransientFailureSetsPendingFalse(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Upstream decisions endpoint returns transient 503 for new model "jev-new".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"overloaded"}`))
	}))
	defer srv.Close()

	provCfg := configdomain.Provider{
		Provider:         "typesafe",
		DecisionsBaseURL: srv.URL,
		Models:           []string{"jev-old"},
	}

	// 1. Probe new model "jev-new" via decisions path -> kept with callable=false.
	kept, dropped, protocols, callable, probePending, _, err := checkDecisionsProviderModels(
		"typesafe", provCfg, &reproDecisionsProv{}, srv.Client(), []string{"jev-new"}, nil,
	)
	if err != nil {
		t.Fatalf("checkDecisionsProviderModels: %v", err)
	}
	if len(dropped) != 0 || len(kept) != 1 || callable["jev-new"] {
		t.Fatalf("unexpected probe result: kept=%v dropped=%v callable=%v", kept, dropped, callable)
	}

	// 2. Partition moves uncalled new model "jev-new" into pending.
	_, pending := partitionNewUncalledModels(kept, callable, []string{"jev-old"})
	if len(pending) != 1 || pending[0] != "jev-new" {
		t.Fatalf("partitionNewUncalledModels pending=%v, want [jev-new]", pending)
	}

	// 3. Persist upstream ledger — BUG: reads matrix.ProbePending() == false!
	persistUpstreamLedger("typesafe", provCfg, []string{"jev-old"}, []string{"jev-old", "jev-new"},
		protocols, callable, probePending, dropped, pending, nil)

	// 4. Reload ledger and run next non-force refresh's filterKnownDroppedProbeIDs.
	caps, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil {
		t.Fatalf("LoadModelCaps: %v", err)
	}
	rec := caps["typesafe"].Upstream["jev-new"]
	toProbe := filterKnownDroppedProbeIDs([]string{"jev-old", "jev-new"}, []string{"jev-old"}, caps["typesafe"].Upstream, false)

	foundNew := false
	for _, id := range toProbe {
		if id == "jev-new" {
			foundNew = true
		}
	}
	if !rec.Pending || !foundNew {
		t.Fatalf("BUG REPRODUCED: decisions new model 'jev-new' after transient 503 persisted Pending=%v (want true) and next refresh probe list=%v permanently skips it",
			rec.Pending, toProbe)
	}
}

// Regression: d52cd23b set Pending=true for EVERY model partitioned into
// pending, including ones whose only answers were quota/auth, so each default
// `models refresh` re-probed them against the exhausted account (CLI.md:
// those wait for --force). The ledger now stores the probe's own pending
// verdict.
func TestPersistUpstreamLedgerQuotaOnlyNewModelIsNotPending(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	provCfg := configdomain.Provider{Provider: "zhipu", OpenAIBaseURL: "https://example.invalid/v1", Models: []string{"glm-old"}}
	quota := runtimewire.ModelProtocols{
		Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegQuota,
		Anthropic: runtimewire.No, Responses: runtimewire.No,
	}
	transient := runtimewire.ModelProtocols{
		Chat: runtimewire.Unknown, ChatCause: runtimewire.ModelLegTransient,
		Anthropic: runtimewire.No, Responses: runtimewire.No,
	}
	protocols := map[string]runtimewire.ModelProtocols{"glm-quota": quota, "glm-flaky": transient}
	callable := map[string]bool{"glm-quota": false, "glm-flaky": false}
	probePending := map[string]bool{"glm-flaky": true}
	if !persistUpstreamLedger("zhipu", provCfg, []string{"glm-old"}, []string{"glm-old", "glm-quota", "glm-flaky"},
		protocols, callable, probePending, nil, []string{"glm-quota", "glm-flaky"}, nil) {
		t.Fatal("persistUpstreamLedger failed")
	}
	caps, err := runtimewire.LoadModelCapsFile(modelCapsFilePath())
	if err != nil {
		t.Fatal(err)
	}
	upstream := caps["zhipu"].Upstream
	if upstream["glm-quota"].Pending {
		t.Errorf("quota-only new model persisted Pending=true")
	}
	if !upstream["glm-flaky"].Pending {
		t.Errorf("transient new model persisted Pending=false")
	}
	toProbe := filterKnownDroppedProbeIDs([]string{"glm-old", "glm-quota", "glm-flaky"}, []string{"glm-old"}, upstream, false)
	for _, id := range toProbe {
		if id == "glm-quota" {
			t.Errorf("default refresh re-probes quota-only model: %v", toProbe)
		}
	}
}
