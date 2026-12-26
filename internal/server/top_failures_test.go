package server

import (
	"fmt"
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
	want("p", "exec 0123456789ab: refused on port 40080", 0, true)
	for range 3 {
		want("p", "exec ba9876543210: refused on port 40081", 0, false)
	}
	want("q", "exec 0123456789ab: refused on port 40080", 0, true)
	f.of["p"][0].at = time.Now().Add(-2 * time.Hour)
	want("p", "exec 0123456789ab: refused on port 40080", 3, true)
	want("p", "exec 0123456789ab: refused on port 40080", 0, false)
	want("p", "timed out", 0, true)
	f.forget("p")
	want("p", "timed out", 0, true)
}

// TestTopFailuresInTurn: each of several failures is logged once and counted, and a Pod has only
// a few of them.
func TestTopFailuresInTurn(t *testing.T) {
	defer func(d time.Duration) { topFailureEvery = d }(topFailureEvery)
	topFailureEvery = time.Hour
	var f topFailures
	texts, logged := []string{"refused", "timed out", "no such exec"}, 0
	for i := range 30 {
		if _, ok := f.due("p", texts[i%len(texts)]); ok {
			logged++
		}
	}
	if logged != len(texts) {
		t.Errorf("%d entries, want %d", logged, len(texts))
	}
	for _, last := range f.of["p"] {
		last.at = time.Now().Add(-2 * time.Hour)
	}
	for _, text := range texts {
		if more, ok := f.due("p", text); !ok || more != 9 {
			t.Errorf("%s: %d %v, want 9 more", text, more, ok)
		}
	}
	for i := range 100 {
		f.due("p", fmt.Sprintf("failure %d", i))
		f.due("p", "refused")
	}
	if n := len(f.of["p"]); n != topFailuresKept {
		t.Errorf("%d are kept", n)
	}
	if _, ok := f.due("p", "refused"); ok {
		t.Error("one that comes all the time was forgotten")
	}
}

// TestSameTopFailure: a status tells failures apart, what differs each time does not.
func TestSameTopFailure(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"docker: HTTP 500", "docker: HTTP 404", false},
		{"exit status 126", "exit status 137", false},
		{"exec 0123456789abcdef01 failed", "exec fedcba987654321000 failed", true},
		{"exec 0b7e1c52-9d3a-4c1f-8a6b-1f2e3d4c5b6a", "exec 1c8f2d63-ae4b-4d20-9b7c-203f4e5d6c7b", true},
		{"pid 12345 is gone", "pid 6789 is gone", true},
		{"read tcp 127.0.0.1:40122: reset", "read tcp 127.0.0.1:51966: reset", true},
		{"gave up after 1.52s", "gave up after 998ms", true},
		{"gave up after 1m30.5s", "gave up after 45s", true},
		{"HTTP 500 after 2s", "HTTP 502 after 3s", false},
	} {
		var f topFailures
		f.due("p", c.a)
		if _, ok := f.due("p", c.b); ok == c.same {
			t.Errorf("%q and %q: the same is %v, want %v", c.a, c.b, !ok, c.same)
		}
	}
}
