package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
	"model-proxy/internal/provider"
)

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

	t.Run("route preview", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/debug/route", strings.NewReader(`{"model":"m"}`))
		rec := httptest.NewRecorder()
		p.serveRoutePreview(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("route preview status = %d, want 200", rec.Code)
		}
		var payload struct {
			Ordered []struct {
				Provider string `json:"provider"`
			} `json:"ordered"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Ordered) == 0 || payload.Ordered[0].Provider != "candidate" {
			t.Fatalf("route preview ordered = %+v, want candidate first under the frozen 3h window", payload.Ordered)
		}
	})
}
