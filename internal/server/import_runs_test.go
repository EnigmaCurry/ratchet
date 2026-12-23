package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestImportRunsAreBounded: per user in number, age and text; one at work stays.
func TestImportRunsAreBounded(t *testing.T) {
	var q importRuns
	id := func(i int) string { return fmt.Sprintf("import-%09d", i) }
	busy, _ := q.start("u", id(0), "p", true)
	q.set(busy, importRestoring)
	for i := 1; i < 3*importRunsPerUser; i++ {
		run, seen := q.start("u", id(i), "p", true)
		if run == nil || seen != nil {
			t.Fatalf("%d: %v %v", i, run, seen)
		}
		q.finish(run, 200, model.PodImportPayload{}, false)
	}
	if n := len(q.users["u"]); n != importRunsPerUser {
		t.Errorf("%d runs", n)
	}
	for i, want := range map[int]bool{0: true, 1: false, 3*importRunsPerUser - 1: true} {
		if _, ok := q.get("u", id(i)); ok != want {
			t.Errorf("run %d: %v", i, ok)
		}
	}
	// All at work: no room, for this user.
	for i := 0; i < importRunsPerUser; i++ {
		q.start("v", id(i), "p", true)
	}
	if run, seen := q.start("v", id(99), "p", true); run != nil || seen != nil {
		t.Errorf("no room: %v %v", run, seen)
	}
	if run, _ := q.create("w", id(99)); run == nil {
		t.Error("another user has no room")
	}
	// Old ones go, whoever's.
	for _, runs := range q.users {
		for _, run := range runs {
			run.at = run.at.Add(-importRunTTL - time.Minute)
		}
	}
	run, _ := q.start("x", id(1), "p", true)
	if len(q.users) != 1 {
		t.Errorf("old runs of %d users", len(q.users)-1)
	}
	long := strings.Repeat("x", maxImportRunText)
	q.finish(run, 500, model.PodImportPayload{Error: long + long, Warnings: []string{"a", long, "b"}}, false)
	got, _ := q.get("x", id(1))
	if len(got.end.Error) > maxImportRunText+3 || strings.Join(got.end.Warnings, "|") != "a|There were more warnings." {
		t.Errorf("kept %d bytes, warnings of %d", len(got.end.Error), len(strings.Join(got.end.Warnings, "")))
	}
}
