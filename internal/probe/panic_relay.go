package probe

import (
	"fmt"
	"runtime/debug"
	"sync"
)

// panicRelay carries a panic from a fan-out goroutine to the goroutine that
// waits for the fan-out. A panic can only be recovered on its own goroutine,
// so without the relay a probe panic would kill the process no matter what
// the caller's task owner contains. Policy stays with the caller: the daemon's
// owners recover, the CLI crashes with the original stack.
type panicRelay struct {
	once   sync.Once
	caught *relayedPanic
}

type relayedPanic struct {
	value any
	stack []byte
}

// String makes both the runtime's crash output and a recovering owner's log
// show the origin, not just the rethrow site.
func (p *relayedPanic) String() string {
	return fmt.Sprintf("%v\n\nprobe goroutine:\n%s", p.value, p.stack)
}

// capture must be deferred directly by the fan-out goroutine, after (so that
// it runs before) its WaitGroup.Done. The first panic wins.
func (r *panicRelay) capture() {
	value := recover()
	if value == nil {
		return
	}
	r.once.Do(func() {
		if relayed, ok := value.(*relayedPanic); ok {
			r.caught = relayed // nested fan-out: keep the innermost stack
			return
		}
		r.caught = &relayedPanic{value: value, stack: debug.Stack()}
	})
}

// rethrow runs on the waiting goroutine once every fan-out goroutine is done.
func (r *panicRelay) rethrow() {
	if r.caught != nil {
		panic(r.caught)
	}
}
