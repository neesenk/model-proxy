package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"model-proxy/internal/accounts"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

// accountProbeUpstream is a probe upstream that records the model each request
// names and answers 200. probe.Callable is synchronous, so a mutex-guarded
// slice is the whole ledger.
func accountProbeUpstream(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var probed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		probed = append(probed, req.Model)
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), probed...)
	}
}

// accountProbeService wires one account ("up#<accountID>") whose operator
// override projection is overrides (nil = nothing disabled).
func accountProbeService(t *testing.T, cfg *configdomain.Config, accountID string, overrides map[string][]string) *AdminService {
	t.Helper()
	setTestHome(t)
	if err := accounts.NewStore(accounts.HomeDir()).Save("up", "zhipu", accounts.Pool{Accounts: []accounts.Account{
		{ID: accountID, APIKey: "k"},
	}}); err != nil {
		t.Fatal(err)
	}
	ports := probePorts(cfg, map[string]provider.Provider{"up#" + accountID: fakeProbeImpl{}})
	ports.DisabledModels = func() map[string][]string { return overrides }
	return NewAdminService(ports)
}

// TestProbeAccountSkipsOperatorDisabledModel: the account test names the first
// model the operator has NOT disabled — a disabled model is never routed or
// exposed, so probing it says nothing about what the account serves, and it
// spends a real upstream request on a model taken out of rotation (live
// 2026-12-14: the model five providers' account test named was disabled).
// Candidates are the provider's models in RouteModelsForProvider order (its
// sorted model set), then its models: list.
func TestProbeAccountSkipsOperatorDisabledModel(t *testing.T) {
	accountID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	upstream, probed := accountProbeUpstream(t)
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up": {Provider: "zhipu", OpenAIBaseURL: upstream.URL, Models: []string{"a-off", "live"}},
		},
	}
	service := accountProbeService(t, cfg, accountID, map[string][]string{"up": {"a-off"}})

	result, err := service.ProbeAccount(context.Background(), "up", accountID)
	if err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if !result.OK || result.Model != "live" {
		t.Fatalf("probe result = %+v, want the first model that is not disabled (live)", result)
	}
	if got := probed(); !reflect.DeepEqual(got, []string{"live"}) {
		t.Fatalf("upstream probes = %v, want exactly one probe naming live", got)
	}
}

// TestProbeAccountEveryModelDisabled: with nothing left to name, the account
// test answers the existing 400 "no model to probe" class naming the disabled
// models, instead of falling back to one of them.
func TestProbeAccountEveryModelDisabled(t *testing.T) {
	accountID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	upstream, probed := accountProbeUpstream(t)
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"up": {Provider: "zhipu", OpenAIBaseURL: upstream.URL, Models: []string{"a-off"}},
		},
	}
	service := accountProbeService(t, cfg, accountID, map[string][]string{"up": {"a-off"}})

	_, err := service.ProbeAccount(context.Background(), "up", accountID)
	if httpErrorStatus(t, err) != http.StatusBadRequest || !strings.Contains(err.Error(), "operator-disabled") {
		t.Fatalf("err = %v (status %d), want 400 naming the disabled models", err, httpErrorStatus(t, err))
	}
	if got := probed(); len(got) != 0 {
		t.Fatalf("upstream probes = %v, want none", got)
	}
}

// TestProbeAccountDisabledKeyScope pins which disable entries apply to ONE
// account's test: the provider's own key (it covers every account) and this
// account's virtual key ("up#<id>") — the pair scheduling's TargetDisabled
// consults. An entry under a sibling account's virtual key does not apply:
// this account still routes the model.
func TestProbeAccountDisabledKeyScope(t *testing.T) {
	accountID := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "k"})
	sibling := accounts.AccountID("zhipu", accounts.Credentials{APIKey: "kb"})
	for _, tc := range []struct {
		name      string
		overrides map[string][]string
		wantModel string
	}{
		{"provider key", map[string][]string{"up": {"a-m"}}, "fallback"},
		{"own virtual key", map[string][]string{"up#" + accountID: {"a-m"}}, "fallback"},
		{"sibling virtual key", map[string][]string{"up#" + sibling: {"a-m"}}, "a-m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, probed := accountProbeUpstream(t)
			cfg := &configdomain.Config{
				Providers: map[string]configdomain.Provider{
					"up": {Provider: "zhipu", OpenAIBaseURL: upstream.URL, Models: []string{"a-m", "fallback"}},
				},
			}
			service := accountProbeService(t, cfg, accountID, tc.overrides)

			result, err := service.ProbeAccount(context.Background(), "up", accountID)
			if err != nil || result.Model != tc.wantModel {
				t.Fatalf("probe = %+v, err %v; want the first model this account may serve (%s)", result, err, tc.wantModel)
			}
			if got := probed(); !reflect.DeepEqual(got, []string{tc.wantModel}) {
				t.Fatalf("upstream probes = %v, want exactly one probe naming %s", got, tc.wantModel)
			}
		})
	}
}
