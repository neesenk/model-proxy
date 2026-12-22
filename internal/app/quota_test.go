package app

import (
	"context"
	"encoding/json"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// ---- quota_test.go ----

// The Parse*Quota parser tests moved to the provider package in Phase 1
// (provider/quota_parse_test.go) so go test ./provider covers the parsers.
// This file keeps runtimestate.QuotaTracker and root scheduling-adapter tests.

// snapshotProv is a test Provider returning a fixed snapshot.
type snapshotProv struct{ rem float64 }

func (s *snapshotProv) AuthHeaders(*http.Request) error                        { return nil }
func (s *snapshotProv) Refresh() error                                         { return nil }
func (s *snapshotProv) RewriteRequest(string, []byte, string) (string, []byte) { return "", nil }
func (s *snapshotProv) FetchModels(context.Context) ([]string, error)          { return nil, nil }
func (s *snapshotProv) Quota() (*provider.QuotaSnapshot, error) {
	return &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: s.rem, AsOf: time.Now()}, nil
}
func (s *snapshotProv) ProbeRequest(modelID string) provider.ProbeRequest {
	return provider.ProbeRequest{Method: http.MethodPost, Path: "/chat/completions"}
}
func (s *snapshotProv) ExtraHeaders(*http.Request, []byte, string, string)   {}
func (s *snapshotProv) FilterModelIDs(ids []string) (kept, dropped []string) { return ids, nil }

// quotaCallProv wraps snapshotProv, counting Quota() calls.
type quotaCallProv struct {
	snapshotProv
	calls *atomic.Int32
}

func (q *quotaCallProv) Quota() (*provider.QuotaSnapshot, error) {
	q.calls.Add(1)
	return &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: 0.5, AsOf: time.Now()}, nil
}

// TestQuotaPersist_DaemonNotesRoundTrip (d473cb2 follow-up): the daemon wires
// p.quota.FullSnapshot = p.snapshotPersistedState, so its persist path projects
// quotas through snapshotPersistedState — which dropped Notes. The standalone
// tracker branch was fixed, but the daemon's quota_state.json still carried no
// notes, blanking the console/usage link (the only usage surface of
// console-only providers) after every restart until the next poll.
// This test exercises the DAEMON shape: a real Proxy commits a snapshot and
// persists through its FullSnapshot branch, the on-disk JSON is parsed (not
// grepped) for the exact notes, and a fresh proxy on the same state file
// restores them on boot.
func TestQuotaPersist_DaemonNotesRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"console-only": {OpenAIBaseURL: "http://x", Provider: testProviderID}},
		Routes:    map[string][]configdomain.RouteTarget{},
	}
	statePath := filepath.Join(t.TempDir(), "quota_state.json")

	p1 := newTestProxyAt(t, cfg, statePath)
	notes := []string{"console only", "Balance & recharge: https://example.com/console"}
	// The console-only quota shape: BillingUnknown with the console URL in Notes.
	p1.quota.SetSnapshot("console-only", &provider.QuotaSnapshot{
		Billing: provider.BillingUnknown, RemainingPct: -1, Notes: notes, AsOf: time.Now(),
	})
	if err := p1.quota.Persist(); err != nil {
		t.Fatalf("daemon persist: %v", err)
	}

	// The daemon-written state file itself must carry the notes.
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk struct {
		Providers map[string]runtimestate.PersistedQuotaSnapshot `json:"providers"`
	}
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("state file is not valid JSON: %v\n%s", err, raw)
	}
	persisted, ok := onDisk.Providers["console-only"]
	if !ok {
		t.Fatalf("persisted providers missing console-only:\n%s", raw)
	}
	if !reflect.DeepEqual(persisted.Notes, notes) {
		t.Fatalf("persisted notes = %q, want %q (daemon FullSnapshot projection dropped them)", persisted.Notes, notes)
	}

	// Restart: a fresh proxy boots on the same file and restores the notes.
	p2 := newTestProxyAt(t, cfg, statePath)
	s := p2.quota.Snapshot("console-only")
	if s == nil {
		t.Fatal("restored quota snapshot missing after daemon restart")
	}
	if !reflect.DeepEqual(s.Notes, notes) {
		t.Fatalf("restored notes = %q, want %q (console link must survive restart)", s.Notes, notes)
	}
}

// TestQuotaPersist_DaemonAllowedVerdictsOnDisk completes the daemon path for
// all three verdict states and follows the restored state to its reader. On
// disk the "allowed" key is written only for a reported verdict (an
// unreported one leaves pre-existing providers' state files as they were);
// false and true keep their value across the restart; and the restarted
// proxy's /api/status carries each verdict in its quota entry — read through
// the real chain (restored Manager snapshot → admin projection → web
// transport), not a hand-built DashboardState.
func TestQuotaPersist_DaemonAllowedVerdictsOnDisk(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	no, yes := false, true
	verdicts := []struct {
		name    string
		allowed *bool
		// diskKey is the raw JSON under "allowed" in quota_state.json; "" = absent.
		diskKey string
	}{
		{"unreported", nil, ""},
		{"denied", &no, "false"},
		{"allowed", &yes, "true"},
	}
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{}, Routes: map[string][]configdomain.RouteTarget{}}
	for _, v := range verdicts {
		cfg.Providers[v.name] = configdomain.Provider{OpenAIBaseURL: "http://x", Provider: testProviderID}
	}
	statePath := filepath.Join(t.TempDir(), "quota_state.json")
	p1 := newTestProxyAt(t, cfg, statePath)
	for _, v := range verdicts {
		p1.quota.SetSnapshot(v.name, &provider.QuotaSnapshot{
			Billing: provider.BillingPlan, RemainingPct: 0.5, Allowed: v.allowed, AsOf: time.Now(),
		})
	}
	if err := p1.quota.Persist(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk struct {
		Providers map[string]map[string]json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("state file is not valid JSON: %v\n%s", err, raw)
	}
	for _, v := range verdicts {
		key := ""
		if value, present := onDisk.Providers[v.name]["allowed"]; present {
			key = string(value)
		}
		if key != v.diskKey {
			t.Fatalf("daemon persisted %s allowed = %q, want %q (\"\" = key absent)\n%s", v.name, key, v.diskKey, raw)
		}
	}

	// Restart on the same file.
	p2 := newTestProxyAt(t, cfg, statePath)
	for _, v := range verdicts {
		got := p2.quota.Snapshot(v.name)
		if got == nil {
			t.Fatalf("daemon restart lost the %s quota snapshot", v.name)
		}
		switch {
		case v.allowed == nil && got.Allowed != nil:
			t.Fatalf("daemon restored %s Allowed = %v, want nil", v.name, *got.Allowed)
		case v.allowed != nil && got.Allowed == nil:
			t.Fatalf("daemon restored %s Allowed = nil, want %v", v.name, *v.allowed)
		case v.allowed != nil && *got.Allowed != *v.allowed:
			t.Fatalf("daemon restored %s Allowed = %v, want %v", v.name, *got.Allowed, *v.allowed)
		}
	}

	// What /api/status serves from the restarted proxy. The quota entry is a
	// provider.QuotaSnapshot: every field is present, so an unreported verdict
	// reads as JSON null there (the key is absent only on disk).
	mux := http.NewServeMux()
	NewWebServer(p2, "test-config.yaml").Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var status struct {
		Quota map[string]map[string]json.RawMessage `json:"quota"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("status body is not a JSON object: %v: %s", err, rec.Body.String())
	}
	for _, v := range verdicts {
		want := v.diskKey
		if want == "" {
			want = "null"
		}
		if got := string(status.Quota[v.name]["Allowed"]); got != want {
			t.Fatalf("/api/status quota[%s].Allowed = %s, want %s", v.name, got, want)
		}
	}
}

// ---- quota_test_support_test.go ----

// TestSchedulePreviewsUseFrozenQuotaFreshnessWindow pins the preview paths to
// the same freshness window as real scheduling. The tracker freezes the window
// at Start; a hot config edit changes the live fallback but must not make the
// preview disagree with the next real request until the daemon restarts.
func TestSchedulePreviewsUseFrozenQuotaFreshnessWindow(t *testing.T) {
	p := newQuotaProxy(t,
		map[string]configdomain.Provider{"unknown": {}, "candidate": {}},
		map[string][]configdomain.RouteTarget{"m": {
			{Provider: "unknown", Model: "unknown-model", Priority: 1},
			{Provider: "candidate", Model: "candidate-model", Priority: 1},
		}})
	p.cfg.Scheduling.QuotaPollInterval = "1h"
	p.quota.Start() // freezes max age at 3h; the bootstrap poll is 10s away
	p.cfg.Scheduling.QuotaPollInterval = "1m"
	p.quota.SetSnapshot("candidate", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan,
		AsOf:    time.Now().Add(-2 * time.Hour),
	})

	t.Run("schedule status", func(t *testing.T) {
		var payload struct {
			Models map[string]struct {
				First string `json:"first"`
			} `json:"models"`
		}
		if err := json.Unmarshal(p.scheduleStatus(), &payload); err != nil {
			t.Fatal(err)
		}
		if got := payload.Models["m"].First; got != "candidate" {
			t.Fatalf("schedule preview first = %q, want candidate under the frozen 3h window", got)
		}
	})
}
