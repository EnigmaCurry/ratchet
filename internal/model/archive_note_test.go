package model

import (
	"strings"
	"testing"
	"time"
)

func TestMissedSchedulesNoteCounts(t *testing.T) {
	for _, c := range []struct {
		timers, repeating int
		want              string
	}{
		{1, 0, "Unarchived: 1 timer that came due while archived was skipped."},
		{2, 0, "Unarchived: 2 timers that came due while archived were skipped."},
		{0, 1, "Unarchived: 1 repeating schedule that came due while archived was skipped."},
		{1, 2, "Unarchived: 1 timer and 2 repeating schedules that came due while archived were skipped."},
	} {
		if got := MissedSchedulesNote("b", "p", "pod", c.timers, c.repeating, time.Now()).Content; !strings.Contains(got, ">"+c.want+"<") {
			t.Errorf("%d timers, %d repeating: %q, want %q", c.timers, c.repeating, got, c.want)
		}
	}
}
