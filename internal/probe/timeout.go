package probe

import "time"

// DefaultModelProbeTimeout bounds one model-protocol probe leg. Forward's
// upstream_timeout is a streaming budget and must not let an administrative
// refresh hang on one upstream for many minutes.
const DefaultModelProbeTimeout = 30 * time.Second

// BoundModelProbeTimeout preserves a shorter caller timeout and otherwise
// applies DefaultModelProbeTimeout. A zero/unset timeout receives the same cap.
func BoundModelProbeTimeout(configured time.Duration) time.Duration {
	if configured > 0 && configured < DefaultModelProbeTimeout {
		return configured
	}
	return DefaultModelProbeTimeout
}
