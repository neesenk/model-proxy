package display

import (
	"strings"
	"testing"
	"time"
)

func TestProgressBar(t *testing.T) {
	saved := ColorEnabled
	ColorEnabled = false
	t.Cleanup(func() { ColorEnabled = saved })

	// width < 4 clamps to 4 cells (50% = 2 filled + 2 empty).
	if got := ProgressBar(50, 2); got != "[██░░]" {
		t.Errorf("ProgressBar(50, 2) = %q, want %q", got, "[██░░]")
	}
	if got := ProgressBar(0, 4); got != "[░░░░]" {
		t.Errorf("ProgressBar(0, 4) = %q, want %q", got, "[░░░░]")
	}
	if got := ProgressBar(100, 4); got != "[████]" {
		t.Errorf("ProgressBar(100, 4) = %q, want %q", got, "[████]")
	}
	if got := ProgressBar(-10, 4); got != "[░░░░]" {
		t.Errorf("ProgressBar(-10, 4) = %q, want %q", got, "[░░░░]")
	}
	if got := ProgressBar(150, 4); got != "[████]" {
		t.Errorf("ProgressBar(150, 4) = %q, want %q", got, "[████]")
	}
}

func TestPad(t *testing.T) {
	if got := Pad("ab", 5); got != "ab   " {
		t.Errorf("Pad(%q,5)=%q want %q", "ab", got, "ab   ")
	}
	if got := Pad("abcde", 3); got != "abcde" {
		t.Errorf("Pad(%q,3)=%q want %q (no truncation)", "abcde", got, "abcde")
	}
	if got := Pad("", 3); got != "   " {
		t.Errorf("Pad(%q,3)=%q want %q", "", got, "   ")
	}
}

// Moved from internal/cli/models/models_cli_helpers_test.go: Pad is owned here.
func TestPad_AlreadyLong(t *testing.T) {
	if got := Pad("toolongalready", 5); got != "toolongalready" {
		t.Errorf("Pad(long,5)=%q want passthrough", got)
	}
}

func TestFormatResetAt(t *testing.T) {
	now := time.Date(2026, time.January, 15, 10, 0, 0, 0, time.Local)
	today := time.Date(2026, time.January, 15, 14, 30, 0, 0, time.Local)
	got := formatResetAt(today.UnixMilli(), now)
	if got != "14:30" {
		t.Errorf("formatResetAt(today 14:30)=%q want %q", got, "14:30")
	}
	other := time.Date(2026, time.January, 20, 9, 5, 0, 0, time.Local)
	got = formatResetAt(other.UnixMilli(), now)
	if got != "01-20 09:05" {
		t.Errorf("formatResetAt(other day)=%q want %q", got, "01-20 09:05")
	}
	// Smoke-test the public wrapper too (non-empty output).
	if got := FormatResetAt(other.UnixMilli()); !strings.Contains(got, "09:05") {
		t.Errorf("FormatResetAt(other day)=%q want time 09:05", got)
	}
}
