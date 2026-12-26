package server

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// setTopFailureEvery sets topFailureEvery for a test.
func setTopFailureEvery(t *testing.T, d time.Duration) {
	old := topFailureEvery
	topFailureEvery = d
	t.Cleanup(func() { topFailureEvery = old })
}

// later has d go by for the failures of pod.
func (f *topFailures) later(pod string, d time.Duration) {
	p := f.of[pod]
	p.since = p.since.Add(-d)
	for _, last := range p.kept {
		last.at = last.at.Add(-d)
	}
}

// TestTopFailureIsLoggedOnce: the same failure of a Pod is logged again only after a while,
// with how often it came meanwhile, and another one at once.
func TestTopFailureIsLoggedOnce(t *testing.T) {
	setTopFailureEvery(t, time.Hour)
	var f topFailures
	want := func(pod, text string, more int, ok bool) {
		t.Helper()
		if n, o := f.due(pod, text); n != (topFailureNotes{more: more}) || o != ok {
			t.Errorf("%s %q: %+v %v, want %d %v", pod, text, n, o, more, ok)
		}
	}
	want("p", "exec 0123456789ab: refused on port 40080", 0, true)
	for range 3 {
		want("p", "exec ba9876543210: refused on port 40081", 0, false)
	}
	want("q", "exec 0123456789ab: refused on port 40080", 0, true)
	f.later("p", 2*time.Hour)
	want("p", "exec 0123456789ab: refused on port 40080", 3, true)
	want("p", "exec 0123456789ab: refused on port 40080", 0, false)
	f.later("p", 2*time.Hour)
	want("p", "exec 0123456789ab: refused on port 40080", 1, true) // not 3 or 4: it counts anew
	want("p", "timed out", 0, true)
	f.forget("p")
	want("p", "timed out", 0, true)
}

// TestTopFailuresInTurn: each of several failures is logged once and counted, and of all of them
// a Pod has the last topFailuresKept, in the order in which they were seen.
func TestTopFailuresInTurn(t *testing.T) {
	setTopFailureEvery(t, time.Hour)
	var f topFailures
	text := func(i int) string { return fmt.Sprintf("failure %d", i) }
	logged := 0
	for i := range 80 {
		if _, ok := f.due("p", text(i%8)); ok {
			logged++
		}
	}
	if logged != 8 {
		t.Errorf("%d entries, want 8", logged)
	}
	f.later("p", 2*time.Hour)
	for i := range 8 {
		if n, ok := f.due("p", text(i)); !ok || n != (topFailureNotes{more: 9}) {
			t.Errorf("%s: %+v %v, want 9 more", text(i), n, ok)
		}
	}
	f.due("p", text(0)) // so that the oldest is the next one
	f.of["p"].logged = 0
	f.due("p", "another")
	if n := len(f.of["p"].kept); n != 8 {
		t.Errorf("%d are kept", n)
	}
	if _, ok := f.due("p", text(0)); ok {
		t.Error("the one seen last was forgotten")
	}
	if _, ok := f.due("p", text(1)); !ok {
		t.Error("the one not seen for the longest time was kept")
	}
}

// TestTopFailureFlood: an hour of an open live top, whatever its failures say, does not flood
// the log.
func TestTopFailureFlood(t *testing.T) {
	setTopFailureEvery(t, 5*time.Minute)
	for name, c := range map[string]struct {
		text func(i int) string
		most int
	}{
		"container IP":   {func(i int) string { return fmt.Sprintf("dial tcp 172.17.%d.%d:9222: refused", i/250, i%250) }, 12},
		"container IPv6": {func(i int) string { return fmt.Sprintf("dial tcp [fd00:dead::%x]:9222: refused", i+1) }, 12},
		"pid":            {func(i int) string { return fmt.Sprintf("nsenter: cannot open /proc/%d/ns/mnt", 100+i%900) }, 12},
		"time of runc": {func(i int) string {
			at := time.Unix(1766700000+int64(2*i), 0).UTC().Format(time.RFC3339)
			return `OCI runtime exec failed: time="` + at + `" level=error msg="exec failed"`
		}, 12},
		"8 hex digits":  {func(i int) string { return fmt.Sprintf("unit libpod-%08x failed", uint32(i)*2654435761) }, 12},
		"9 in turn":     {func(i int) string { return "failure " + string(rune('a'+i%9)) }, 12 * 9},
		"all different": {func(i int) string { return fmt.Sprintf("failure %d-%d", i/100, i%100) }, 12 * 9},
	} {
		var f topFailures
		logged, told, full := 0, 0, 0
		for i := range 1800 {
			if n, ok := f.due("p", c.text(i)); ok {
				logged++
				told += 1 + n.more + n.held
				if n.full {
					full++
				}
			}
			f.later("p", 2*time.Second)
		}
		for _, last := range f.of["p"].kept {
			told += last.more
		}
		told += f.of["p"].held
		if logged > c.most || logged < 12 {
			t.Errorf("%s: %d entries in an hour, want at most %d", name, logged, c.most)
		}
		if told != 1800 {
			t.Errorf("%s: %d of 1800 are told", name, told)
		}
		if (full > 0) != (c.most > 12) {
			t.Errorf("%s: %d entries say that there are more", name, full)
		}
	}
}

// TestLongTopFailure: a long text takes no long time, and its begin tells which failure it is.
func TestLongTopFailure(t *testing.T) {
	setTopFailureEvery(t, time.Hour)
	for _, part := range []string{"1.1234h", "1234h1.", "éé:"} {
		var f topFailures
		long := "x" + strings.Repeat(part, 32<<10/len(part)) // the cut is in an é
		began := time.Now()
		_, first := f.due("p", long+"a")
		notes, second := f.due("p", long+"b")
		if took := time.Since(began); took > time.Second { // a few ms, some 100 with -race, and 9 s of the whole text
			t.Errorf("%s: %v", part, took)
		}
		if !first || second || notes.full || f.of["p"].kept[0].more != 1 {
			t.Errorf("%s: logged %v %v, want only the first", part, first, second)
		}
		if text := f.of["p"].kept[0].text; len(text) > topFailureTextKept || !utf8.ValidString(text) {
			t.Errorf("%s: %d bytes are kept: %q", part, len(text), text)
		}
		if _, ok := f.due("p", "y"+long); !ok {
			t.Errorf("%s: another begin is the same", part)
		}
	}
}

// TestTopFailureWindow: the 8 entries are counted from the first of them, also those of a
// failure that was there before, which is counted while it is not logged.
func TestTopFailureWindow(t *testing.T) {
	setTopFailureEvery(t, time.Hour)
	var f topFailures
	want := func(text string, notes topFailureNotes, ok bool) {
		t.Helper()
		if n, o := f.due("p", text); n != notes || o != ok {
			t.Errorf("%s: %+v %v, want %+v %v", text, n, o, notes, ok)
		}
	}
	for i := range 8 {
		want(fmt.Sprintf("failure %d", i), topFailureNotes{}, true)
		f.later("p", 5*time.Minute)
	}
	want("failure 8", topFailureNotes{full: true}, true)
	want("failure 8", topFailureNotes{}, false) // it is not one of the kept, but held
	f.later("p", 19*time.Minute)                // 59 since the first
	want("failure 9", topFailureNotes{}, false)
	f.later("p", 2*time.Minute)
	want("failure 0", topFailureNotes{held: 2}, true)

	f.later("p", 2*time.Hour)
	for i := range 7 {
		want(fmt.Sprintf("failure %d", i), topFailureNotes{}, true)
	}
	want("another", topFailureNotes{}, true) // for failure 7
	want("one more", topFailureNotes{full: true}, true)
	f.of["p"].kept[3].at = time.Now().Add(-2 * time.Hour)
	want("failure 3", topFailureNotes{}, false) // due, but there were 8
	f.later("p", 2*time.Hour)
	want("failure 3", topFailureNotes{more: 1}, true)
}

// TestTopFailuresHeldBack: the entry after topFailuresKept others says that more are held back,
// and the next one after a while how many were.
func TestTopFailuresHeldBack(t *testing.T) {
	setTopFailureEvery(t, time.Hour)
	logs := actor.NewLogBuffer(50, nil)
	s := &Server{deps: Deps{Logs: logs}}
	fails := func(text string) {
		s.logTopFailure(t.Context(), model.Pod{ID: "p"}, actor.LastPodTop{Err: errors.New(text), NewErr: true})
	}
	want := func(n int, details string) {
		t.Helper()
		list := logs.List()
		if len(list) != n {
			t.Fatalf("%d entries, want %d", len(list), n)
		}
		has := func(e model.LogEntry) bool { return e.Details == details }
		if !slices.ContainsFunc(list, has) {
			t.Errorf("none is %q: %+v", details, list)
		}
	}
	for i := range 8 {
		fails(fmt.Sprintf("failure %d", i))
	}
	want(8, "failure 7")
	fails("failure 8")
	want(9, "failure 8 (listing the processes of Pod p; there are too many different failures: more of them are held back for some minutes, and then counted)")
	for i := range 5 {
		fails(fmt.Sprintf("failure %d", 9+i))
	}
	fails("failure 3")
	want(9, "failure 7")
	s.topFailures.later("p", 2*time.Hour)
	fails("failure 3")
	want(10, "failure 3 (listing the processes of Pod p; 1 more times since the last entry; 5 other failures before it were not logged)")
	fails("failure 20")
	want(11, "failure 20")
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
		{"dial tcp 10.0.0.1:2375: refused", "dial tcp 10.0.12.200:2375: refused", true},
		{"dial tcp 10.0.0.1:80: refused", "dial tcp 10.0.0.1:443: refused", false},
		{"no route to fd00::1: refused", "no route to 2001:db8:0:0:1:2:3:4: refused", true},
		{"dial [::1]:443: HTTP 500", "dial [fe80::1%eth0]:443: HTTP 500", true},
		{"dial [::1]:443: HTTP 500", "dial [::1]:443: HTTP 404", false},
		{"std::fs::read failed", "std::fs::write failed", false},
		{"link 02:42:ac:11:00:02 down", "link 02:42:ac:11:00:1f down", true},
		{"at 2026-12-26T10:11:12.123456789Z", "at 2026-12-27T01:02:03+01:00", true},
		{"2026/12/26 10:11:12 HTTP 500", "2026/12/27 01:02:03 HTTP 500", true},
		{"2026/12/26 10:11:12 HTTP 500", "2026/12/26 10:11:12 HTTP 404", false},
		{"Sat, 26 Dec 2026 10:11:12 GMT", "Fri, 1 Jan 2027 01:02:03 GMT", true},
		{"no route to fd00::1.", "no route to fd00::2.", true},
		{"PID 12 is gone", "PID 345 is gone", true},
		{"unit 0b7e1c52 failed", "unit AC8F2D63 failed", true},
		{"pid 12 is gone", "pid 345 is gone", true},
		{"process 12: exit status 126", "process 345: exit status 126", true},
		{"process 12: exit status 126", "process 12: exit status 137", false},
		{"open /proc/12/ns/mnt", "open /proc/345/ns/mnt", true},
		{"open /proc/self/fd/7", "open /proc/self/fd/11", true},
	} {
		var f topFailures
		f.due("p", c.a)
		if _, ok := f.due("p", c.b); ok == c.same {
			t.Errorf("%q and %q: the same is %v, want %v", c.a, c.b, !ok, c.same)
		}
	}
}
