package server

import (
	"testing"
	"time"
)

// TestTopFailureIsLoggedOnce: the same failure of a Pod is logged again only after a while,
// with how often it came meanwhile, and another one at once.
func TestTopFailureIsLoggedOnce(t *testing.T) {
	defer func(d time.Duration) { topFailureEvery = d }(topFailureEvery)
	topFailureEvery = time.Hour
	var f topFailures
	want := func(pod, text string, more int, ok bool) {
		t.Helper()
		if m, o := f.due(pod, text); m != more || o != ok {
			t.Errorf("%s %q: %d %v, want %d %v", pod, text, m, o, more, ok)
		}
	}
	want("p", "exec 0123456789ab: refused on port 80", 0, true)
	for range 3 {
		want("p", "exec ba9876543210: refused on port 81", 0, false)
	}
	want("q", "exec 0123456789ab: refused on port 80", 0, true)
	f.of["p"].at = time.Now().Add(-2 * time.Hour)
	want("p", "exec 0123456789ab: refused on port 80", 3, true)
	want("p", "exec 0123456789ab: refused on port 80", 0, false)
	want("p", "timed out", 0, true)
	f.forget("p")
	want("p", "timed out", 0, true)
}
