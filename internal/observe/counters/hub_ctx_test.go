package counters

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// SubscribeContext must release the subscription when the context is done
// even if the caller never invokes cancel (the leak the explicit-cancel
// contract could not prevent).
func TestSubscribeContextAutoReleases(t *testing.T) {
	h := NewHub()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _, _ = h.SubscribeContext(ctx)
	cancel()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if n := len(*h.subs.Load()); n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("subscription survived context cancellation")
}

// Explicit cancel still works after SubscribeContext, and is safe to repeat.
func TestSubscribeContextExplicitCancelIdempotent(t *testing.T) {
	h := NewHub()
	ch, _, cancel := h.SubscribeContext(context.Background())
	cancel()
	cancel() // must not panic or deadlock
	select {
	case e := <-ch:
		t.Fatalf("received event %+v after cancel", e)
	default:
	}
	if n := len(*h.subs.Load()); n != 0 {
		t.Fatalf("subs = %d after explicit cancel", n)
	}
}

// A live subscription keeps delivering; auto-release only fires on ctx done.
func TestSubscribeContextStillDeliversUntilDone(t *testing.T) {
	h := NewHub()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, _, _ := h.SubscribeContext(ctx)
	h.Publish(Event{Type: "end", RequestID: "r1"})
	select {
	case e := <-ch:
		if e.RequestID != "r1" {
			t.Fatalf("event = %+v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("no event delivered to live subscription")
	}
}

// Exactly-once delivery across snapshot + channel: a Subscribe that lands
// while a Publish is in flight must receive that event either in its recent
// snapshot or on its channel — never both. (Publish loads the subscriber
// snapshot under the same lock as its ring append; loading it after the
// Unlock reopened a duplicate-delivery window when this COW hub landed.)
func TestHubPublishSubscribeExactlyOnce(t *testing.T) {
	h := NewHub()
	const publishers = 4
	var pubWG sync.WaitGroup
	var published atomic.Int64
	stopPub := make(chan struct{})
	for p := 0; p < publishers; p++ {
		pubWG.Add(1)
		go func(p int) {
			defer pubWG.Done()
			for i := 0; ; i++ {
				select {
				case <-stopPub:
					return
				default:
				}
				h.Publish(Event{Type: "start", RequestID: fmt.Sprintf("r-%d-%d", p, i)})
				published.Add(1)
			}
		}(p)
	}

	// Keep publishers running while subscribers attach, receive at least one
	// live channel event, and detach — guaranteeing snapshot+channel overlap.
	deadline := time.Now().Add(2 * time.Second)
	for published.Load() < 20 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if published.Load() == 0 {
		close(stopPub)
		pubWG.Wait()
		t.Fatal("publishers made no progress; overlap precondition failed")
	}

	type collector struct {
		seen    map[string]int
		ch      <-chan Event
		liveGot int
	}
	const numCollectors = 6
	collectors := make([]collector, numCollectors)
	for i := range collectors {
		ch, recent, cancel := h.Subscribe()
		seen := make(map[string]int, len(recent)+16)
		for _, e := range recent {
			seen[e.RequestID]++
		}
		// Wait for at least one live event on ch while publishers are active.
		select {
		case e := <-ch:
			seen[e.RequestID]++
			collectors[i] = collector{seen: seen, ch: ch, liveGot: 1}
		case <-time.After(2 * time.Second):
			cancel()
			close(stopPub)
			pubWG.Wait()
			t.Fatalf("collector %d received no live event while publishers were running", i)
		}
		cancel()
	}

	close(stopPub)
	pubWG.Wait()
	// Publishers are done and every subscription is cancelled: drain any
	// remaining buffered channel events and verify zero duplicates.
	totalLive := 0
	for i := range collectors {
		drain := true
		for drain {
			select {
			case e := <-collectors[i].ch:
				collectors[i].seen[e.RequestID]++
				collectors[i].liveGot++
			default:
				drain = false
			}
		}
		totalLive += collectors[i].liveGot
	}
	if totalLive == 0 {
		t.Fatal("no collector received any live channel event; snapshot+channel overlap was never exercised")
	}
	for i := range collectors {
		for id, n := range collectors[i].seen {
			if n > 1 {
				t.Fatalf("event %s delivered %d times to one subscriber (snapshot + channel overlap)", id, n)
			}
		}
	}
}
