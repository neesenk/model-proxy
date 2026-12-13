package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// F17 [P1]: CheckNoCrossOriginRedirect replaces net/http's defaultCheckRedirect
// without enforcing a redirect hop cap, allowing an infinite same-origin
// redirect loop.
func TestRepro_CheckNoCrossOriginRedirectAllowsInfiniteSameOriginLoop(t *testing.T) {
	var hops atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hops.Add(1)
		if n > 15 {
			// Hard stop in test server so the test finishes quickly while proving
			// we exceeded stdlib's 10-redirect limit.
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer srv.Close()

	client := &http.Client{CheckRedirect: CheckNoCrossOriginRedirect}
	resp, err := client.Get(srv.URL + "/loop")
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || hops.Load() > 11 {
		t.Fatalf("BUG REPRODUCED: CheckNoCrossOriginRedirect allowed %d same-origin redirects (err=%v); stdlib caps redirects at 10",
			hops.Load(), err)
	}
}

// F18a [P1]: SessionTable.RouteToolsLoad waiter blocks unconditionally on <-done
// without selecting on ctx.Done(), so a canceled concurrent caller hangs until
// the leader finishes aggregating.
func TestRepro_RouteToolsLoadWaiterIgnoresContextCancel(t *testing.T) {
	tbl := NewSessionTable(100, time.Hour)
	sid := tbl.PutRoute("routeA")

	leaderEntered := make(chan struct{})
	releaseLeader := make(chan struct{})
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _ = tbl.RouteToolsLoad(context.Background(), sid, func() ([]ToolSpec, bool, error) {
			close(leaderEntered)
			<-releaseLeader
			return []ToolSpec{{Name: "t1"}}, true, nil
		})
	}()
	<-leaderEntered

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterReturned := make(chan error, 1)
	go func() {
		_, err := tbl.RouteToolsLoad(waiterCtx, sid, func() ([]ToolSpec, bool, error) {
			return nil, false, nil
		})
		waiterReturned <- err
	}()

	cancelWaiter()
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case err := <-waiterReturned:
		close(releaseLeader)
		<-leaderDone
		if err == nil {
			t.Fatalf("waiter returned nil error after context cancel")
		}
	case <-timer.C:
		close(releaseLeader)
		<-leaderDone
		<-waiterReturned
		t.Fatalf("BUG REPRODUCED: RouteToolsLoad waiter ignored ctx cancellation and remained blocked on <-done until leader finished")
	}
}
