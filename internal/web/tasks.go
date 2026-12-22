package web

import (
	"context"
	"errors"
	"runtime/debug"
	"sync"

	"model-proxy/internal/observe/logx"
)

// errTaskPanicked is the client-visible cause of a panicked task. The panic
// value and stack go to the log only.
var errTaskPanicked = errors.New("internal error: background task panicked; see the server log")

// taskOwner owns background work started by the Web transport. Admission and
// WaitGroup.Add share a mutex with Close, so an accepted login poll can finish
// its application-defined credential commit before shutdown returns.
type taskOwner struct {
	mu       sync.Mutex
	stopping bool
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func newTaskOwner() *taskOwner {
	ctx, cancel := context.WithCancel(context.Background())
	return &taskOwner{ctx: ctx, cancel: cancel}
}

// Run admits task unless shutdown has started. The task receives a context
// cancelled by Close; it is responsible for honoring cancellation up to its
// own commit boundary.
//
// A panic in the task's own goroutine is contained here: the process also
// carries the forwarding path, which an admin task must not take down. It is
// logged with its stack, then onPanic (optional) moves the task's visible
// state to a terminal error before Close can observe the task as finished.
func (owner *taskOwner) Run(name string, task func(context.Context), onPanic func(error)) bool {
	if owner == nil || task == nil {
		return false
	}
	owner.mu.Lock()
	if owner.stopping {
		owner.mu.Unlock()
		return false
	}
	owner.wg.Add(1)
	ctx := owner.ctx
	owner.mu.Unlock()
	go func() {
		defer owner.wg.Done()
		defer func() {
			if value := recover(); value != nil {
				logx.Errorf("[web] background task %q panicked: %v\n%s", name, value, debug.Stack())
				if onPanic != nil {
					onPanic(errTaskPanicked)
				}
			}
		}()
		task(ctx)
	}()
	return true
}

// Close is idempotent. It rejects later work, cancels admitted work, and waits
// until every admitted task exits.
func (owner *taskOwner) Close() {
	if owner == nil {
		return
	}
	owner.mu.Lock()
	if !owner.stopping {
		owner.stopping = true
		owner.cancel()
	}
	owner.mu.Unlock()
	owner.wg.Wait()
}
