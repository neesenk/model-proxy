package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

func TestCurrentGeneration(t *testing.T) {
	tr := NewQuotaTracker("", nil, nil, newTestManager(0))
	if got := tr.CurrentGeneration(); got != 0 {
		t.Errorf("nil Generation func = %d, want 0", got)
	}
	tr.Generation = func() uint64 { return 7 }
	if got := tr.CurrentGeneration(); got != 7 {
		t.Errorf("Generation func = %d, want 7", got)
	}
}

func TestPollAllMergesAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.json")
	tr := NewQuotaTracker(path,
		func() *configdomain.Config { return &configdomain.Config{} },
		func() map[string]provider.Provider {
			return map[string]provider.Provider{
				"x":     planQuota(0.5),
				"ghost": planQuota(0.8),
			}
		},
		newTestManager(0))
	tr.PollAll(time.Now())
	if s := tr.Snapshot("x"); s == nil || s.RemainingPct != 0.5 {
		t.Fatalf("PollAll snapshot x = %+v", s)
	}
	if s := tr.Snapshot("ghost"); s == nil || s.RemainingPct != 0.8 {
		t.Fatalf("PollAll snapshot ghost = %+v", s)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "ghost") {
		t.Fatalf("precondition failed: ghost was not persisted to %s: %s", path, raw)
	}

	// Load restores only keys that exist in the CURRENT provider set (the
	// production order is BuildProviders → Start → Load, so provs() is
	// populated). Quota keys include pool virtual ids: keys from removed
	// accounts/providers must NOT merge back — they used to re-persist
	// forever and revive on every restart.
	fresh := NewQuotaTracker(path,
		func() *configdomain.Config { return &configdomain.Config{} },
		func() map[string]provider.Provider { return map[string]provider.Provider{"x": planQuota(0)} },
		newTestManager(0))
	fresh.Load()
	if s := fresh.Snapshot("x"); s == nil || s.RemainingPct != 0.5 {
		t.Fatalf("Load snapshot = %+v", s)
	}
	if s := fresh.Snapshot("ghost"); s != nil {
		t.Fatalf("ghost key restored = %+v, want filtered", s)
	}
	if err := fresh.Persist(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "ghost") {
		t.Fatal("ghost key re-persisted — stale quota keys never shrink")
	}
}

func TestPollOneUnknownKey(t *testing.T) {
	tr := NewQuotaTracker("", nil,
		func() map[string]provider.Provider { return nil }, newTestManager(0))
	if tr.PollOne("missing") {
		t.Error("PollOne on unknown key must return false")
	}
}

func TestPollOneCommits(t *testing.T) {
	tr := NewQuotaTracker("", nil,
		func() map[string]provider.Provider { return map[string]provider.Provider{"x": planQuota(0.9)} },
		newTestManager(0))
	if !tr.PollOne("x") {
		t.Fatal("PollOne returned false for live provider")
	}
	if s := tr.Snapshot("x"); s == nil || s.RemainingPct != 0.9 {
		t.Fatalf("PollOne snapshot = %+v", s)
	}
}

// PollAll polls EVERY provider: what a provider's Quota() returns (measured
// windows, a console-only snapshot, or nothing) is the implementation's call,
// and the config `billing:` label must not gate polling. A pay-as-you-go
// provider whose implementation reports a console-only snapshot keeps it — that
// snapshot is how the console URL reaches the CLI and the Web UI.
func TestPollAllPollsEveryProviderRegardlessOfBillingLabel(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"shopee": {Billing: "pay-as-you-go"},
			"zhipu":  {},
			// Pay-as-you-go WITH a usage endpoint (deepseek's /user/balance):
			// the balance IS its quota window.
			"deepseek": {Billing: "pay-as-you-go", UsageURL: "http://x/user/balance"},
		},
	}
	mgr := newTestManager(0)
	tr := NewQuotaTracker("", func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider {
			return map[string]provider.Provider{
				"shopee":   planQuota(0.5),
				"zhipu":    planQuota(0.8),
				"deepseek": planQuota(-1),
			}
		}, mgr)
	// Seed a stale snapshot to verify a poll REPLACES it (not drops the key).
	tr.SetSnapshot("shopee", &provider.QuotaSnapshot{Billing: provider.BillingUnknown, RemainingPct: 0.1})
	tr.PollAll(time.Now())
	if s := tr.Snapshot("shopee"); s == nil || s.RemainingPct != 0.5 {
		t.Fatalf("pay-as-you-go snapshot = %+v, want the fresh poll (0.5)", s)
	}
	if s := tr.Snapshot("zhipu"); s == nil || s.RemainingPct != 0.8 {
		t.Fatalf("plan provider snapshot = %+v, want RemainingPct 0.8", s)
	}
	if s := tr.Snapshot("deepseek"); s == nil {
		t.Fatal("pay-as-you-go provider with usage_url must be polled, got nil snapshot")
	}
}

func TestPollAllPoolsEveryProviderRegardlessOfBillingLabel(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"shopee": {Billing: "pay-as-you-go"},
			"zhipu":  {},
		},
	}
	tr := NewQuotaTracker("", func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider {
			return map[string]provider.Provider{
				"shopee#acc1": planQuota(0.5),
				"zhipu#acc1":  planQuota(0.6),
			}
		}, newTestManager(0))
	tr.PollAll(time.Now())
	if s := tr.Snapshot("shopee#acc1"); s == nil || s.RemainingPct != 0.5 {
		t.Fatalf("pay-as-you-go pool virtual snapshot = %+v, want RemainingPct 0.5", s)
	}
	if s := tr.Snapshot("zhipu#acc1"); s == nil || s.RemainingPct != 0.6 {
		t.Fatalf("plan pool virtual snapshot = %+v, want RemainingPct 0.6", s)
	}
}

// PollOne (the Web UI's per-account "Refresh usage") re-polls any LIVE provider
// key — the billing label is not a gate. It still fails closed for a key that
// isn't a live provider.
func TestPollOneAcceptsAnyLiveProviderKey(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"shopee":   {Billing: "pay-as-you-go"},
			"deepseek": {Billing: "pay-as-you-go", UsageURL: "http://x/user/balance"},
		},
	}
	tr := NewQuotaTracker("", func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider {
			return map[string]provider.Provider{
				"shopee":   planQuota(0.5),
				"deepseek": planQuota(-1),
			}
		}, newTestManager(0))
	if !tr.PollOne("shopee") {
		t.Fatal("PollOne must accept a live pay-as-you-go provider (its Quota() decides what to report)")
	}
	if s := tr.Snapshot("shopee"); s == nil || s.RemainingPct != 0.5 {
		t.Fatalf("pay-as-you-go PollOne snapshot = %+v, want RemainingPct 0.5", s)
	}
	if !tr.PollOne("deepseek") {
		t.Fatal("PollOne must accept a pay-as-you-go provider with usage_url")
	}
	if s := tr.Snapshot("deepseek"); s == nil {
		t.Fatal("PollOne(deepseek) committed no snapshot")
	}
	if tr.PollOne("not-a-provider") {
		t.Fatal("PollOne must return false for a key that is not a live provider")
	}
}

// Load restores EVERY persisted snapshot for a live provider — the billing
// label is not a filter. Only keys whose provider is no longer live are
// dropped (they would otherwise be re-persisted forever).
func TestLoadRestoresEveryLiveProviderSnapshot(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{
			"shopee":   {Billing: "pay-as-you-go"},
			"zhipu":    {},
			"deepseek": {Billing: "pay-as-you-go", UsageURL: "http://x/user/balance"},
		},
	}
	path := filepath.Join(t.TempDir(), "q.json")
	wrap := map[string]any{
		"providers": map[string]PersistedQuotaSnapshot{
			"shopee":   {Billing: provider.BillingUnknown},
			"zhipu":    {Billing: provider.BillingPlan, RemainingPct: 0.7},
			"deepseek": {Billing: provider.BillingPayG, RemainingPct: -1},
		},
	}
	data, err := json.Marshal(wrap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	tr := NewQuotaTracker(path, func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider {
			return map[string]provider.Provider{
				"shopee":   planQuota(0.5),
				"zhipu":    planQuota(0.7),
				"deepseek": planQuota(-1),
			}
		}, newTestManager(0))
	tr.Load()
	if s := tr.Snapshot("shopee"); s == nil {
		t.Fatal("loaded pay-as-you-go snapshot must be kept, got nil")
	}
	if s := tr.Snapshot("zhipu"); s == nil || s.RemainingPct != 0.7 {
		t.Fatalf("loaded plan snapshot = %+v, want RemainingPct 0.7", s)
	}
	if s := tr.Snapshot("deepseek"); s == nil {
		t.Fatal("loaded pay-as-you-go snapshot with usage_url must be kept, got nil")
	}
}

// Notes (the provider implementation's console/usage URLs) must survive a
// persist → load cycle: they are the only usage surface for console-only
// providers (mimo/qwen-plan), and dropping them on restart would
// blank the CLI/Web UI link until the next poll.
func TestPersistLoadRoundTripsNotes(t *testing.T) {
	cfg := &configdomain.Config{
		Providers: map[string]configdomain.Provider{"mimo": {}},
	}
	path := filepath.Join(t.TempDir(), "q.json")
	tr := NewQuotaTracker(path, func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider {
			return map[string]provider.Provider{"mimo": planQuota(-1)}
		}, newTestManager(0))
	notes := []string{"console only", "Balance & recharge: https://example.com/console"}
	tr.SetSnapshot("mimo", &provider.QuotaSnapshot{
		Billing: provider.BillingUnknown, RemainingPct: -1, Notes: notes,
	})
	if err := tr.Persist(); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	fresh := NewQuotaTracker(path, func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider {
			return map[string]provider.Provider{"mimo": planQuota(-1)}
		}, newTestManager(0))
	fresh.Load()
	got := fresh.Snapshot("mimo")
	if got == nil {
		t.Fatal("reloaded snapshot missing")
	}
	if !reflect.DeepEqual(got.Notes, notes) {
		t.Fatalf("reloaded Notes = %q, want %q (console link must survive restart)", got.Notes, notes)
	}
}

// An explicit upstream call-eligibility denial (Allowed=false) must survive the
// standalone tracker's persist → load cycle: a denied Step Plan account that
// comes back as "not reported" (nil) after a restart is fail-open until the
// next poll. A state file written before the field existed carries no
// "allowed" key and must restore as nil — the pre-existing providers' reading.
func TestPersistLoadRoundTripsAllowedAndLegacyNil(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"step-plan": {}}}
	path := filepath.Join(t.TempDir(), "q.json")
	newTracker := func() *QuotaTracker {
		return NewQuotaTracker(path, func() *configdomain.Config { return cfg },
			func() map[string]provider.Provider { return map[string]provider.Provider{"step-plan": planQuota(0.5)} }, newTestManager(0))
	}
	tr := newTracker()
	allowed := false
	tr.SetSnapshot("step-plan", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, RemainingPct: 0.5, Allowed: &allowed, AsOf: time.Now(),
	})
	if err := tr.Persist(); err != nil {
		t.Fatal(err)
	}
	fresh := newTracker()
	fresh.Load()
	got := fresh.Snapshot("step-plan")
	if got == nil || got.Allowed == nil || *got.Allowed {
		t.Fatalf("restored Allowed = %+v", got)
	}

	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	legacy := `{"providers":{"step-plan":{"billing":1,"remaining_pct":0.5,"windows":[],"as_of":"2026-12-09T00:00:00Z"}}}`
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyTracker := NewQuotaTracker(legacyPath, func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider { return map[string]provider.Provider{"step-plan": planQuota(0.5)} }, newTestManager(0))
	legacyTracker.Load()
	if got := legacyTracker.Snapshot("step-plan"); got == nil || got.Allowed != nil {
		t.Fatalf("legacy Allowed must restore as nil: %+v", got)
	}
}

// The verdict's on-disk shape is a durable contract: the key is exactly
// "allowed", written only when the upstream reported a verdict. An unreported
// verdict must add nothing to the file — every pre-existing provider's state
// file stays what it was — while false and true both come back from a
// restart with their value intact. Driven through the production chain of the
// standalone tracker: a poll commits the provider's measurement and persists.
func TestPollPersistLoadAllowedOnDiskShape(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"step-plan": {}}}
	cases := []struct {
		name     string
		reported bool
		allowed  bool
		// wantKey is the raw JSON under "allowed"; "" means the key is absent.
		wantKey string
	}{
		{name: "not reported"},
		{name: "denied", reported: true, wantKey: "false"},
		{name: "allowed", reported: true, allowed: true, wantKey: "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "q.json")
			newTracker := func(p provider.Provider) *QuotaTracker {
				return NewQuotaTracker(path, func() *configdomain.Config { return cfg },
					func() map[string]provider.Provider { return map[string]provider.Provider{"step-plan": p} }, newTestManager(0))
			}
			measured := &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: 0.5}
			if tc.reported {
				allowed := tc.allowed
				measured.Allowed = &allowed
			}
			newTracker(fixedQuota(measured)).PollAll(time.Now())
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("the poll did not persist the measurement: %v", err)
			}
			var onDisk struct {
				Providers map[string]map[string]json.RawMessage `json:"providers"`
			}
			if err := json.Unmarshal(raw, &onDisk); err != nil {
				t.Fatalf("state file is not valid JSON: %v\n%s", err, raw)
			}
			entry := onDisk.Providers["step-plan"]
			if entry == nil {
				t.Fatalf("persisted providers missing step-plan:\n%s", raw)
			}
			key := ""
			if value, present := entry["allowed"]; present {
				key = string(value)
			}
			if key != tc.wantKey {
				t.Fatalf("on-disk allowed = %q, want %q (\"\" = key absent)\n%s", key, tc.wantKey, raw)
			}

			fresh := newTracker(planQuota(0.5))
			fresh.Load()
			got := fresh.Snapshot("step-plan")
			if got == nil || got.Billing != provider.BillingPlan || got.RemainingPct != 0.5 {
				t.Fatalf("reloaded snapshot = %+v, want the persisted plan measurement", got)
			}
			switch {
			case !tc.reported && got.Allowed != nil:
				t.Fatalf("an unreported verdict restored as %v, want nil", *got.Allowed)
			case tc.reported && got.Allowed == nil:
				t.Fatalf("the reported verdict %v restored as nil", tc.allowed)
			case tc.reported && *got.Allowed != tc.allowed:
				t.Fatalf("restored Allowed = %v, want %v", *got.Allowed, tc.allowed)
			}
		})
	}
}

func TestCommitSnapshotGenerationGate(t *testing.T) {
	tr := NewQuotaTracker("", nil, nil, newTestManager(3))
	tr.Generation = func() uint64 { return 3 }
	if tr.CommitSnapshot(2, "x", &provider.QuotaSnapshot{}) {
		t.Error("stale generation commit must be rejected")
	}
	if !tr.CommitSnapshot(3, "x", &provider.QuotaSnapshot{RemainingPct: 1}) {
		t.Error("current generation commit must be accepted")
	}
}

func TestFetchQuotaRetriesTransient(t *testing.T) {
	tr := NewQuotaTracker("", nil, nil, newTestManager(0))
	tr.SetRetryBackoff(time.Millisecond)
	calls := 0
	errs := []string{"timeout", "connection refused"}
	p := &quotaFake{quota: func() (*provider.QuotaSnapshot, error) {
		calls++
		if calls <= len(errs) {
			return &provider.QuotaSnapshot{Billing: provider.BillingUnknown, Err: errs[calls-1]}, nil
		}
		return &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: 0.3, AsOf: time.Now()}, nil
	}}
	s := tr.FetchQuota(p, time.Now())
	if s.Err != "" || s.RemainingPct != 0.3 {
		t.Fatalf("FetchQuota = %+v, want recovered 0.3", s)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3", calls)
	}
}

func TestFetchQuotaNoRetryPermanent(t *testing.T) {
	tr := NewQuotaTracker("", nil, nil, newTestManager(0))
	tr.SetRetryBackoff(time.Millisecond)
	calls := 0
	p := &quotaFake{quota: func() (*provider.QuotaSnapshot, error) {
		calls++
		if calls <= 1 {
			return &provider.QuotaSnapshot{Billing: provider.BillingUnknown, Err: "http 401 unauthorized"}, nil
		}
		return nil, nil // unreachable in this test; second call never happens
	}}
	s := tr.FetchQuota(p, time.Now())
	if s.Err == "" {
		t.Fatal("permanent error must surface")
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (no retry)", calls)
	}
}

func TestIsTransientQuotaErr(t *testing.T) {
	permanent := []string{"not logged in", "http 401", "session expired", "ak/sk not configured"}
	for _, e := range permanent {
		if IsTransientQuotaErr(e) {
			t.Errorf("IsTransientQuotaErr(%q) = true, want false", e)
		}
	}
	for _, e := range []string{"timeout", "no such host", "http 502 bad gateway", "weird new failure"} {
		if !IsTransientQuotaErr(e) {
			t.Errorf("IsTransientQuotaErr(%q) = false, want true", e)
		}
	}
}

func TestSetSnapshotAndStopChannel(t *testing.T) {
	tr := NewQuotaTracker("", nil, nil, newTestManager(0))
	tr.SetSnapshot("a", &provider.QuotaSnapshot{RemainingPct: 0.1})
	if s := tr.Snapshot("a"); s == nil || s.RemainingPct != 0.1 {
		t.Fatalf("SetSnapshot = %+v", s)
	}
	select {
	case <-tr.StopChannel():
		t.Fatal("stop channel closed before Stop")
	default:
	}
	tr.Stop()
	select {
	case <-tr.StopChannel():
	default:
		t.Fatal("stop channel open after Stop")
	}
	if tr.AdmissionOpen() {
		t.Error("AdmissionOpen true after Stop")
	}
	if tr.Launch(func() {}) {
		t.Error("Launch admitted after Stop")
	}
	if !tr.Stopped() {
		t.Error("Stopped false after Stop")
	}
}

func TestPersistInMemoryNoop(t *testing.T) {
	tr := NewQuotaTracker("", nil, nil, newTestManager(0))
	if err := tr.Persist(); err != nil {
		t.Errorf("in-memory Persist = %v, want nil", err)
	}
}

func TestLoadMissingAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	tr := NewQuotaTracker(filepath.Join(dir, "absent.json"), nil, nil, newTestManager(0))
	tr.Load() // must not panic

	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr2 := NewQuotaTracker(bad, nil, nil, newTestManager(0))
	tr2.Load() // must not panic
}

// TestQuotaTrackerFreshnessMaxAgeFrozenAtStart: the freshness window must be
// frozen to the SAME poll interval the ticker captured at Start. A hot
// quota_poll_interval change used to shrink the freshness window (read live
// per request) while the ticker kept the old cadence — every poll cycle's
// tail flagged fresh snapshots stale, flapping tiers and the
// skip-quota-exhausted fail-open (pitfalls #29: the change needs a restart;
// both sides must honor that).
func TestQuotaTrackerFreshnessMaxAgeFrozenAtStart(t *testing.T) {
	cfg := &configdomain.Config{Scheduling: configdomain.Scheduling{QuotaPollInterval: "5m"}}
	tracker := NewQuotaTracker("", func() *configdomain.Config { return cfg }, func() map[string]provider.Provider {
		return nil
	}, newTestManager(0))
	defer tracker.Stop()
	if got := tracker.FreshnessMaxAge(); got != 15*time.Minute {
		t.Fatalf("pre-Start FreshnessMaxAge = %v, want 3×5m (live-config fallback)", got)
	}
	tracker.Start()
	// Hot-shrink the interval: the window must stay frozen at Start's cadence.
	cfg.Scheduling.QuotaPollInterval = "1m"
	if got := tracker.FreshnessMaxAge(); got != 15*time.Minute {
		t.Fatalf("post-Start FreshnessMaxAge = %v, want frozen 15m despite hot change to 1m", got)
	}
}

// TestNewQuotaTrackerNilManagerPanics: a nil runtime Manager must fail loudly
// at construction (fail-closed contract), not at first use.
func TestNewQuotaTrackerNilManagerPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewQuotaTracker(nil manager) did not panic")
		}
	}()
	NewQuotaTracker("", nil, nil, nil)
}

// TestSyncErrorsRecordedClearedPruned pins the tracker-side failed-sync
// record — the only surface where a failed sync stays visible (the Manager
// keeps the last-known-good snapshot, quotaSyncFailedKeepsExisting): a failed
// PollOne records Err+At while the stored snapshot stays untouched, the next
// successful poll clears the record, and ClearForGeneration prunes keys the
// current provider set no longer has. Nil-receiver SyncErrors stays nil-safe
// (a quota-disabled Proxy has no tracker).
func TestSyncErrorsRecordedClearedPruned(t *testing.T) {
	expired := "session expired (HTTP 401): Session expired - re-login: `model-proxy login aqp`"
	errSnapshot := func() (*provider.QuotaSnapshot, error) {
		return &provider.QuotaSnapshot{Billing: provider.BillingUnknown, Err: expired}, nil
	}
	okSnapshot := func() (*provider.QuotaSnapshot, error) {
		return &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: 0.9, AsOf: time.Now()}, nil
	}
	// One fake per provider so flipping aqp to success never touches ghost.
	aqpFake := &quotaFake{quota: errSnapshot}
	ghostFake := &quotaFake{quota: errSnapshot}
	live := map[string]provider.Provider{"aqp": aqpFake, "ghost": ghostFake}
	provs := func() map[string]provider.Provider { return live }
	tr := NewQuotaTracker("", nil, provs, newTestManager(0))
	// Seed last-known-good so the failed sync keeps it (the kept-snapshot
	// contract) instead of storing the error snapshot.
	tr.SetSnapshot("aqp", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, RemainingPct: 0.4, AsOf: time.Now(),
	})

	if tr.PollOne("aqp") {
		t.Fatal("PollOne with a failed sync must return false (last-known-good kept)")
	}
	errs := tr.SyncErrors()
	if errs["aqp"].Err != expired || errs["aqp"].At.IsZero() {
		t.Fatalf("SyncErrors[aqp] = %+v, want the recorded failure with a timestamp", errs["aqp"])
	}
	if s := tr.Snapshot("aqp"); s == nil || s.Err != "" || s.RemainingPct != 0.4 {
		t.Fatalf("stored snapshot = %+v, want the untouched last-known-good 0.4", s)
	}

	// A successful sync clears the record.
	aqpFake.quota = okSnapshot
	if !tr.PollOne("aqp") {
		t.Fatal("PollOne with a successful sync must return true")
	}
	if _, still := tr.SyncErrors()["aqp"]; still {
		t.Fatal("successful sync did not clear the failed-sync record")
	}

	// Reload drops the ghost provider: its record must not keep advertising a
	// failure for a key nothing will ever sync again. (Ghost has no stored
	// snapshot, so its failed sync is a first observation — the error snapshot
	// commits and PollOne reports true; the record is what we assert on.)
	if !tr.PollOne("ghost") {
		t.Fatal("ghost's failed FIRST observation commits (no last-known-good to keep)")
	}
	if _, still := tr.SyncErrors()["ghost"]; !still {
		t.Fatal("ghost record missing before the prune check")
	}
	delete(live, "ghost") // reload: the new provider set no longer has ghost
	tr.ClearForGeneration(0)
	if _, still := tr.SyncErrors()["ghost"]; still {
		t.Fatal("ClearForGeneration did not prune the removed provider's sync-error record")
	}

	// Nil-receiver safety: a quota-disabled Proxy calls SyncErrors on a nil
	// tracker and must get nothing, not a panic.
	var disabled *QuotaTracker
	if errs := disabled.SyncErrors(); errs != nil {
		t.Fatalf("nil tracker SyncErrors = %v, want nil", errs)
	}
}

// TestSyncErrorsStaleGenerationPollDoesNotRepopulate pins the concurrent reload
// race: a poll (PollAllGeneration / PollOne / RefreshOne) already in flight
// when an account is removed and the generation advances must not re-insert
// that removed account's failed-sync record after the reload pruned it.
func TestSyncErrorsStaleGenerationPollDoesNotRepopulate(t *testing.T) {
	cases := []struct {
		name string
		run  func(tr *QuotaTracker, now time.Time)
	}{
		{
			name: "PollAllGeneration",
			run:  func(tr *QuotaTracker, now time.Time) { tr.PollAllGeneration(now, 1) },
		},
		{
			name: "PollOne",
			run:  func(tr *QuotaTracker, _ time.Time) { tr.PollOne("codex#removed") },
		},
		{
			name: "RefreshOne",
			run:  func(tr *QuotaTracker, _ time.Time) { tr.RefreshOne("codex#removed", 1) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var startedOnce sync.Once
			removedFake := &quotaFake{quota: func() (*provider.QuotaSnapshot, error) {
				startedOnce.Do(func() { close(started) })
				<-release
				return &provider.QuotaSnapshot{Billing: provider.BillingUnknown, Err: "HTTP 401"}, nil
			}}

			var mu sync.RWMutex
			live := map[string]provider.Provider{"codex#removed": removedFake}
			var gen atomic.Uint64
			gen.Store(1)
			m := newTestManager(1)
			cfg := &configdomain.Config{}
			tr := NewQuotaTracker("", func() *configdomain.Config { return cfg }, func() map[string]provider.Provider {
				mu.RLock()
				defer mu.RUnlock()
				cp := make(map[string]provider.Provider, len(live))
				for k, v := range live {
					cp[k] = v
				}
				return cp
			}, m)
			tr.Generation = gen.Load
			tr.SetRetryBackoff(0)

			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.run(tr, time.Now())
			}()

			<-started
			// Simulate reload removing the account and advancing generation.
			mu.Lock()
			delete(live, "codex#removed")
			mu.Unlock()
			gen.Store(2)
			m.ReplaceGeneration(2, nil)
			tr.ClearForGeneration(2)

			close(release)
			<-done

			if errs := tr.SyncErrors(); len(errs) != 0 {
				t.Fatalf("stale generation %s repopulated syncErrs after reload: %+v", tc.name, errs)
			}
		})
	}
}

// TestPruneSyncErrors pins the reload-side prune seam: removed keys drop from
// syncErrs while surviving keys keep both their syncErrs and their cached quota
// snapshots; a stale-generation call is rejected so a late reload cannot prune
// a newer generation's entries; nil receiver is a no-op.
func TestPruneSyncErrors(t *testing.T) {
	errSnap := func(msg string) func() (*provider.QuotaSnapshot, error) {
		return func() (*provider.QuotaSnapshot, error) {
			return &provider.QuotaSnapshot{Billing: provider.BillingUnknown, Err: msg}, nil
		}
	}
	live := map[string]provider.Provider{
		"codex#keep":   &quotaFake{quota: errSnap("HTTP 401")},
		"codex#remove": &quotaFake{quota: errSnap("HTTP 401")},
	}
	var gen atomic.Uint64
	gen.Store(3)
	m := newTestManager(3)
	tr := NewQuotaTracker("", nil, func() map[string]provider.Provider { return live }, m)
	tr.Generation = gen.Load
	tr.SetRetryBackoff(0)

	// Seed a last-known-good snapshot on the surviving account: PruneSyncErrors
	// must never wipe quota snapshots (unlike ClearForGeneration).
	tr.SetSnapshot("codex#keep", &provider.QuotaSnapshot{
		Billing: provider.BillingPlan, RemainingPct: 0.6, AsOf: time.Now(),
	})
	tr.PollOne("codex#keep")
	tr.PollOne("codex#remove")

	// Stale generation prune must be ignored.
	tr.PruneSyncErrors(2, nil)
	if errs := tr.SyncErrors(); len(errs) != 2 {
		t.Fatalf("stale-generation PruneSyncErrors mutated syncErrs: %+v", errs)
	}

	// Current generation prune drops only removed keys and preserves snapshots.
	tr.PruneSyncErrors(3, map[string]bool{"codex#keep": true})
	errs := tr.SyncErrors()
	if _, leaked := errs["codex#remove"]; leaked {
		t.Fatalf("PruneSyncErrors kept removed key: %+v", errs)
	}
	if errs["codex#keep"].Err != "HTTP 401" {
		t.Fatalf("PruneSyncErrors dropped surviving key: %+v", errs)
	}
	if snap := tr.Snapshot("codex#keep"); snap == nil || snap.RemainingPct != 0.6 {
		t.Fatalf("PruneSyncErrors wiped surviving quota snapshot: %+v", snap)
	}

	var disabled *QuotaTracker
	disabled.PruneSyncErrors(3, nil)
}

// TestCredentialErrClass pins the credential classification shared by the
// Schedule badge and the Accounts pill: credential classes name themselves,
// everything else (network blip, 5xx, parse) must NOT be badged as a
// credential problem.
func TestCredentialErrClass(t *testing.T) {
	cases := []struct {
		err  string
		want string
	}{
		{"session expired (HTTP 401): Session expired - re-login: `model-proxy login aqp`", "session-expired"},
		{"not logged in", "not-logged-in"},
		{"no project_id in store; run `model-proxy login aqp` (or --import) to populate it", "not-logged-in"},
		{"auth: mint aqp key: HTTP 401: {\"message\":\"denied\"}", "auth"},
		{"monthly usage HTTP 403: forbidden", "auth"},
		{"zhipu usage unauthorized", "auth"},
		{"monthly usage request failed: context deadline exceeded", ""},
		{"monthly usage HTTP 500: boom", ""},
		{"", ""},
		// A gateway refusal is the gateway's security policy refusing the
		// network path, not the key (live shape, 2026-11-26: the stock nginx
		// page flattened and cut inside the server banner): no credential
		// class, so no Accounts pill and no global banner.
		{"monthly usage HTTP 403: <html> <head><title>403 Forbidden</title></head> <body> <center><h1>403 Forbidden</h1></center> <hr><center>nginx</cente...", ""},
		{"mint aqp key: HTTP 403: <html> <head><title>403 Forbidden</title></head> <body> <center><h1>403 Forbidden</h1></center> <hr><center>openresty</body>", ""},
	}
	for _, c := range cases {
		if got := CredentialErrClass(c.err); got != c.want {
			t.Errorf("CredentialErrClass(%q) = %q, want %q", c.err, got, c.want)
		}
	}
}

// The global Web banner is the operator's loudest surface: a gateway refusal
// must never raise it (it would send them to re-login or replace a key that
// is fine), while a genuinely rejected key still does.
func TestCredentialAlertClassIgnoresGatewayRefusal(t *testing.T) {
	t.Parallel()
	live := "monthly usage HTTP 403: <html> <head><title>403 Forbidden</title></head> <body> <center><h1>403 Forbidden</h1></center> <hr><center>nginx</cente..."
	if got := CredentialAlertClass(live); got != "" {
		t.Fatalf("CredentialAlertClass(gateway refusal) = %q, want no banner", got)
	}
	if got := CredentialAlertClass("auth: mint aqp key: HTTP 401: denied"); got != "auth" {
		t.Fatalf("CredentialAlertClass(rejected key) = %q, want the auth banner", got)
	}
}

// TestCredentialErrClassIgnoresProxyOutage: a quota sync that died dialing
// the proxy says nothing about the credential — even though the URL in the
// error (codex: https://auth.openai.com/…) matches the "auth" keyword. Before
// this, a stopped local proxy raised the re-login banner for a healthy
// credential (2026-12-01: 40 hours of codex "Auth error").
func TestCredentialErrClassIgnoresProxyOutage(t *testing.T) {
	const err = `codex oauth refresh: Post "https://auth.openai.com/oauth/token": proxyconnect tcp: dial tcp 127.0.0.1:7897: connect: connection refused`
	if class := CredentialErrClass(err); class != "" {
		t.Errorf("CredentialErrClass(proxy outage) = %q, want \"\" (not a credential problem)", class)
	}
	if class := CredentialAlertClass(err); class != "" {
		t.Errorf("CredentialAlertClass(proxy outage) = %q, want no banner", class)
	}
	// A real auth failure at the same host keeps its class.
	if class := CredentialErrClass(`Post "https://auth.openai.com/oauth/token": HTTP 401: unauthorized`); class != "auth" {
		t.Errorf("CredentialErrClass(401) = %q, want auth", class)
	}
}

// A provider whose Quota panics is a failed sync of that provider alone: its
// last snapshot stays, siblings commit, and a later good poll recovers it.
func TestPollContainsProviderQuotaPanic(t *testing.T) {
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"bad": {}, "good": {}}}
	var calls atomic.Int32
	var healed atomic.Bool
	bad := &quotaFake{quota: func() (*provider.QuotaSnapshot, error) {
		calls.Add(1)
		if !healed.Load() {
			panic("secret-panic-value")
		}
		return &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: 0.9}, nil
	}}
	tr := NewQuotaTracker("", func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider {
			return map[string]provider.Provider{"bad": bad, "good": planQuota(0.5)}
		}, newTestManager(0))
	tr.SetSnapshot("bad", &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: 0.3})

	tr.PollAll(time.Now())
	if got := calls.Load(); got != 1 {
		t.Fatalf("panicking Quota called %d times, want 1 (no retry)", got)
	}
	if s := tr.Snapshot("bad"); s == nil || s.RemainingPct != 0.3 {
		t.Fatalf("bad snapshot = %+v, want the last good one (0.3)", s)
	}
	if s := tr.Snapshot("good"); s == nil || s.RemainingPct != 0.5 {
		t.Fatalf("good snapshot = %+v, want 0.5", s)
	}
	if got := tr.SyncErrors()["bad"].Err; got != quotaPanicErr {
		t.Fatalf("sync error = %q, want the fixed text", got)
	}

	healed.Store(true)
	if !tr.PollOne("bad") {
		t.Fatal("PollOne after recovery was not applied")
	}
	if s := tr.Snapshot("bad"); s == nil || s.RemainingPct != 0.9 || len(tr.SyncErrors()) != 0 {
		t.Fatalf("after recovery snapshot = %+v, errors = %+v", s, tr.SyncErrors())
	}
}

// newStandaloneTracker builds a QuotaTracker with an isolated Manager for
// tests (no Proxy lifecycle).
func newStandaloneTracker(
	path string,
	cfg func() *configdomain.Config,
	provs func() map[string]provider.Provider,
) *QuotaTracker {
	manager := &Manager{}
	manager.ReplaceGeneration(0, nil)
	return NewQuotaTracker(path, cfg, provs, manager)
}

// TestQuotaTracker_RefreshOneCoalescesConcurrent: many concurrent refreshOne
// calls for one provider collapse to a single Quota() call (in-flight guard).
func TestQuotaTracker_RefreshOneCoalescesConcurrent(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	prov := &quotaFake{quota: func() (*provider.QuotaSnapshot, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: 0.5, AsOf: time.Now()}, nil
	}}
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"x": {Provider: "zhipu"}}}
	tr := newStandaloneTracker(filepath.Join(t.TempDir(), "q.json"),
		func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider { return map[string]provider.Provider{"x": prov} })
	var first sync.WaitGroup
	first.Add(1)
	go func() { defer first.Done(); tr.RefreshOne("x") }()
	<-started

	var coalesced sync.WaitGroup
	for i := 0; i < 11; i++ {
		coalesced.Add(1)
		go func() { defer coalesced.Done(); tr.RefreshOne("x") }()
	}
	coalesced.Wait()
	close(release)
	first.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent refreshOne: Quota() called %d times, want exactly 1", got)
	}
	if got := tr.Snapshot("x"); got == nil || got.RemainingPct != 0.5 {
		t.Fatalf("coalesced refresh snapshot = %+v, want RemainingPct=0.5", got)
	}
}

// TestQuotaTracker_RefreshOneDebouncesSequential: a second refreshOne within
// pollInterval/2 of the first is dropped (debounce).
func TestQuotaTracker_RefreshOneDebouncesSequential(t *testing.T) {
	var calls atomic.Int32
	prov := &quotaFake{quota: func() (*provider.QuotaSnapshot, error) {
		calls.Add(1) // pollInterval default 5m -> half 2.5m
		return &provider.QuotaSnapshot{Billing: provider.BillingPlan, RemainingPct: 0.5, AsOf: time.Now()}, nil
	}}
	cfg := &configdomain.Config{Providers: map[string]configdomain.Provider{"x": {Provider: "zhipu"}}}
	tr := newStandaloneTracker(filepath.Join(t.TempDir(), "q.json"),
		func() *configdomain.Config { return cfg },
		func() map[string]provider.Provider { return map[string]provider.Provider{"x": prov} })
	tr.RefreshOne("x") // calls=1, sets last
	tr.RefreshOne("x") // within 2.5m -> debounced
	if got := calls.Load(); got != 1 {
		t.Errorf("sequential refreshOne: Quota() called %d times, want 1 (debounced)", got)
	}
}

// TestQuotaTracker_StickyPersistLoad: persist() writes sticky from the atomic
// full snapshot and load() restores it into loadedSticky, so the proxy resumes
// parking on the same providers after a restart.
func TestQuotaTracker_StickyPersistLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota_state.json")
	tr := newStandaloneTracker(path, func() *configdomain.Config { return &configdomain.Config{} }, func() map[string]provider.Provider { return nil })
	since := time.Unix(123, 0)
	tr.FullSnapshot = func() PersistedFullSnapshot {
		return PersistedFullSnapshot{
			Sticky: map[string]Sticky{
				"glm-5.2": {Provider: "zhipu", Since: since},
			},
		}
	}
	if err := tr.Persist(); err != nil {
		t.Fatal(err)
	}

	tr2 := newStandaloneTracker(path, func() *configdomain.Config { return &configdomain.Config{} }, func() map[string]provider.Provider { return nil })
	tr2.Load()
	got := tr2.LoadedSticky["glm-5.2"]
	if got.Provider != "zhipu" || !got.Since.Equal(since) {
		t.Fatalf("sticky not restored: %+v", got)
	}
}

func TestQuotaTracker_PollAfter(t *testing.T) {
	dir := t.TempDir()
	cfg := func() *configdomain.Config { return &configdomain.Config{} }
	var called atomic.Int32
	provs := func() map[string]provider.Provider {
		called.Add(1)
		return nil
	}
	tr := newStandaloneTracker(dir+"/q.json", cfg, provs)
	tr.Start()
	defer tr.Stop()
	// pollAfter → pollAll → provs(). Measure the delta: start()'s bootstrap poll
	// (10s) and the ticker (5m default) can't fire within this window, so any
	// provs() call after dispatch must come from the pollAfter path.
	before := called.Load()
	tr.PollAfter(50 * time.Millisecond)
	pollFor(t, func() bool { return called.Load() > before }, 5*time.Second,
		"PollAfter did not trigger a poll")
}

// TestQuotaPersist_ConcurrentTrackersNoRenameRace (bug 3): two+ trackers
// sharing one state file — as parallel NewProxy tests under one binary create —
// must not lose a rename to ENOENT. The fixed ".tmp" name guarded only by a
// per-instance mutex made the loser's rename fail (the visible symptom: the
// /api/health/reset handler returned 500 "persist failed: rename ...: no such
// file or directory"); unique same-dir temp files remove the contention and keep
// the final file valid (atomic rename → last writer wins).
func TestQuotaPersist_ConcurrentTrackersNoRenameRace(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/quota_state.json"
	cfg := func() *configdomain.Config { return &configdomain.Config{} }
	provs := func() map[string]provider.Provider { return nil }
	var wg sync.WaitGroup
	const trackers, persists = 3, 30
	for i := 0; i < trackers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr := newStandaloneTracker(path, cfg, provs)
			for j := 0; j < persists; j++ {
				if err := tr.Persist(); err != nil {
					t.Errorf("persist failed: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("state file missing after persists: %v", err)
	}
	if !json.Valid(data) {
		t.Errorf("state file not valid JSON after concurrent persists: %s", data)
	}
}
