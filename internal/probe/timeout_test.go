package probe

import (
	"testing"
	"time"
)

func TestBoundModelProbeTimeout(t *testing.T) {
	tests := []struct {
		name       string
		configured time.Duration
		want       time.Duration
	}{
		{name: "long forward timeout is capped", configured: 30 * time.Minute, want: 30 * time.Second},
		{name: "zero is capped", configured: 0, want: 30 * time.Second},
		{name: "shorter explicit timeout is preserved", configured: 2500 * time.Millisecond, want: 2500 * time.Millisecond},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BoundModelProbeTimeout(tc.configured); got != tc.want {
				t.Fatalf("BoundModelProbeTimeout(%s) = %s, want %s", tc.configured, got, tc.want)
			}
		})
	}
}
