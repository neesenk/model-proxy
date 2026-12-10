package forward

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"model-proxy/internal/targetexec"
)

// The 2026-12-07 all-targets-failed burst (277 terminal 502s): the head
// account failed while its only sibling was at its concurrency limit, and the
// request was answered at once instead of parking for that sibling's slot.
// Two blind spots in the wait layer produced it — a sibling the scheduler
// left out of the chain (saturated when the pass was scheduled) never reached
// it, and a head that was tried and failed but is still health-"available"
// made the route read as not-all-down. These tests drive both through the
// wait-retry seam (saturatedProviders stands in for the runtime Manager's
// waitableLocked) and pin the boundaries where widening must NOT happen.

// saturate makes the wait layer report exactly the named providers as
// "unavailable solely because its concurrency slots are full".
func (h *harness) saturate(providers ...string) {
	h.state.saturatedProviders = map[string]bool{}
	for _, p := range providers {
		h.state.saturatedProviders[p] = true
	}
}

// droppingSchedule is a Schedule port that leaves out the targets `drop`
// rejects — the runtime scheduler's availability gate, minus the reasons.
func droppingSchedule(drop func(RouteTarget) bool) func(*Config, map[string]string, string, string, bool, []RouteTarget, map[string]bool, uint64) ([]RouteTarget, string, string) {
	return func(_ *Config, _ map[string]string, _, _ string, _ bool, targets []RouteTarget, _ map[string]bool, _ uint64) ([]RouteTarget, string, string) {
		ordered := make([]RouteTarget, 0, len(targets))
		for _, t := range targets {
			if !drop(t) {
				ordered = append(ordered, t)
			}
		}
		return ordered, "", ""
	}
}

func unavailable(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusServiceUnavailable)
}

// saturatedSiblingRoute is route "m": head (always 503) then busy (200), and
// the harness around it.
func saturatedSiblingRoute(t *testing.T) (*harness, *fakeUpstream, *fakeUpstream, *Config) {
	t.Helper()
	head := newFakeUpstream(t, unavailable)
	busy := newFakeUpstream(t, openaiOKResponder("after-slot"))
	h := newHarness()
	cfg := &Config{
		Providers: map[string]Provider{
			"head": {OpenAIBaseURL: head.srv.URL, Provider: "test-static"},
			"busy": {OpenAIBaseURL: busy.srv.URL, Provider: "test-static"},
		},
		Routes:     map[string][]RouteTarget{"m": {{Provider: "head", Model: "real-model"}, {Provider: "busy", Model: "real-model"}}},
		Scheduling: Scheduling{RetryWait: "3s"},
	}
	return h, head, busy, cfg
}

// TestServeTriedHeadAndSaturatedSiblingWaitsForASlot: both targets are in the
// chain; the head fails, the sibling is refused by the dispatch gate (saturated
// between scheduling and dispatch). The head is still health-available, so the
// route is not all-down — yet nothing can serve the request now and a slot is
// about to free: the request parks, and the freed slot is its way in.
func TestServeTriedHeadAndSaturatedSiblingWaitsForASlot(t *testing.T) {
	h, head, busy, cfg := saturatedSiblingRoute(t)
	gate := newFakeHealthGate()
	h.svc.NewHealthGate = func(Snapshot) targetexec.HealthGate { return gate }
	gate.RecordConcurrencyLimit("busy", 1, 0, 1) // a one-slot sibling
	held, _ := gate.TakeInflight("busy")         // whose slot is taken
	h.saturate("busy")
	h.state.freeProviders = map[string]bool{"head": true} // the failed head is not what the wait is for
	waits := 0
	h.state.waitSlot = func(time.Duration) (bool, bool) {
		waits++
		gate.ReleaseInflight(held, targetexec.InflightNoVerdict) // the sibling's request completes
		return true, false
	}

	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "after-slot") {
		t.Fatalf("status = %d body = %s, want the sibling's answer after the slot wait", w.Code, w.Body.String())
	}
	if waits != 1 || busy.hits() != 1 {
		t.Errorf("waits = %d busy hits = %d, want 1 and 1", waits, busy.hits())
	}
	// The park is on the saturated sibling alone: the failed head has a free
	// slot, and a wait that named it would return at once and burn the rounds.
	if got, want := h.state.parkedOnProviders(), [][]string{{"busy"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("parked on %v, want exactly one park on %v", got, want)
	}
	// The woken pass goes for the slot it waited for. It does not run back
	// through the head, which failed just before the park (forward_slot_budget_test.go).
	if head.hits() != 1 {
		t.Errorf("head hits = %d, want 1: the pass after a slot wait leaves out what failed before it", head.hits())
	}
}

// TestServeWaitLayerSeesSiblingTheSchedulerDropped: the sibling was saturated
// when the pass was scheduled, so the scheduler left it out and the chain ran
// on the head alone. The wait layer must still see the sibling — the head is
// down and the sibling is saturated-only is exactly the all-saturated case the
// slot wait exists for.
func TestServeWaitLayerSeesSiblingTheSchedulerDropped(t *testing.T) {
	h, head, busy, cfg := saturatedSiblingRoute(t)
	saturated := true
	h.svc.Schedule = droppingSchedule(func(t RouteTarget) bool { return t.Provider == "busy" && saturated })
	h.saturate("busy")
	h.state.allDown, h.state.allRateLimited = true, true // the head's circuit is open
	waits := 0
	h.state.waitSlot = func(time.Duration) (bool, bool) {
		waits++
		saturated = false // a request on the sibling completes
		return true, false
	}

	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "after-slot") {
		t.Fatalf("status = %d body = %s, want the dropped sibling's answer after the slot wait", w.Code, w.Body.String())
	}
	if waits != 1 || head.hits() != 2 || busy.hits() != 1 {
		t.Errorf("waits = %d hits head/busy = %d/%d, want 1 and 2/1 (all-down parks on the whole set, the head included)", waits, head.hits(), busy.hits())
	}
	if !h.state.waitSaw("busy") {
		t.Errorf("the wait layer was asked about %v only: the scheduler-dropped sibling must reach it", h.state.waitQueried)
	}
}

// TestServePinDoesNotWaitOnSiblingThePinLeftOut: a pin is exclusive — the
// accounts it narrows away are not candidates, saturated or not. The pinned
// hop fails, the request is answered; no slot wait for an account the pin
// would never send it to.
func TestServePinDoesNotWaitOnSiblingThePinLeftOut(t *testing.T) {
	h, head, busy, cfg := saturatedSiblingRoute(t)
	h.state.pins["m"] = true
	h.svc.Schedule = droppingSchedule(func(t RouteTarget) bool { return t.Provider == "busy" })
	h.saturate("busy")
	h.state.allDown, h.state.allRateLimited = true, true
	waits := 0
	h.state.waitSlot = func(time.Duration) (bool, bool) { waits++; return true, false }

	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", openaiChatBody(), nil)
	if w.Code != http.StatusBadGateway || waits != 0 || busy.hits() != 0 {
		t.Fatalf("status = %d waits = %d busy hits = %d, want 502 with no wait and no dispatch to the sibling outside the pin", w.Code, waits, busy.hits())
	}
	if h.state.waitSaw("busy") {
		t.Errorf("the wait layer was asked about the pinned-out sibling: %v", h.state.waitQueried)
	}
	// Nothing is waitable and there is no horizon: the answer comes at the
	// end of the first pass, not after the round budget.
	if head.hits() != 1 {
		t.Errorf("pinned head hits = %d, want 1 (answered at the end of the first pass)", head.hits())
	}
}

// TestServeUnfitDroppedSiblingDoesNotParkTheRequest: a sibling the request
// could never use (its model lacks the image modality the request needs) is
// not a reason to wait, however saturated it is. Only the scheduled chain is
// fit-filtered; a dropped sibling's fit must be checked before it counts.
func TestServeUnfitDroppedSiblingDoesNotParkTheRequest(t *testing.T) {
	h, _, _, cfg := saturatedSiblingRoute(t)
	cfg.Routes["m"] = []RouteTarget{{Provider: "head", Model: "mx"}, {Provider: "busy", Model: "mb"}}
	h.svc.Schedule = droppingSchedule(func(t RouteTarget) bool { return t.Provider == "busy" })
	h.saturate("busy")
	h.state.allDown, h.state.allRateLimited = true, true
	waits := 0
	h.state.waitSlot = func(time.Duration) (bool, bool) { waits++; return true, false }

	snap := h.snapshot(cfg)
	snap.Catalog = r6RerouteCatalog() // mx accepts images, mb does not
	w := h.serve(snap, "openai", "/v1/chat/completions", r6ImageRequest, nil)
	if w.Code != http.StatusBadGateway || waits != 0 {
		t.Fatalf("status = %d waits = %d, want 502 with no wait for a sibling the request cannot use", w.Code, waits)
	}
	if h.state.waitSaw("busy") {
		t.Errorf("the wait layer was asked about the unfit sibling: %v", h.state.waitQueried)
	}
}

// TestServeGradedRouteDoesNotWaitOnSiblingOutsideTheSelectedGrade: a strict
// grade policy admits the selected grade only. A saturated target of another
// grade that the scheduler left out is not a candidate either.
func TestServeGradedRouteDoesNotWaitOnSiblingOutsideTheSelectedGrade(t *testing.T) {
	h, head, busy, cfg := saturatedSiblingRoute(t)
	cfg.Routes["m"] = []RouteTarget{{Provider: "head", Model: "fast"}, {Provider: "busy", Model: "strong"}}
	cfg.RoutePolicies = map[string]RoutePolicy{"m": gradePolicy("strict")}
	h.svc.Schedule = droppingSchedule(func(t RouteTarget) bool { return t.Provider == "busy" })
	h.saturate("busy")
	waits := 0
	h.state.waitSlot = func(time.Duration) (bool, bool) { waits++; return true, false }

	followUp := `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"more"}]}`
	w := h.serve(h.snapshot(cfg), "openai", "/v1/chat/completions", followUp, nil)
	if w.Code != http.StatusBadGateway || waits != 0 || busy.hits() != 0 {
		t.Fatalf("status = %d waits = %d busy hits = %d, want 502 with no wait and no dispatch outside the selected grade", w.Code, waits, busy.hits())
	}
	if head.hits() != 1 {
		t.Errorf("selected-grade head hits = %d, want 1 (answered at the end of the first pass)", head.hits())
	}
}
