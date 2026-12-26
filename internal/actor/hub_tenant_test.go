package actor

import (
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestEventHubTenantIsolationAndAdminLogs(t *testing.T) {
	hub := NewEventHub()
	hub.SetPodAccessChecker(func(userID, podID string) bool {
		return (userID == "alice" && podID == "pod-alice") || (userID == "bob" && podID == "pod-bob")
	})

	_, chAlice, unsubAlice := hub.SubscribeClientWithRole("alice", true)
	defer unsubAlice()
	_, chBob, unsubBob := hub.SubscribeClientWithRole("bob", false)
	defer unsubBob()

	// 1. Pod-scoped event for Alice must NOT reach Bob.
	hub.Publish(model.SSEEvent{Type: "message_created", PodID: "pod-alice", Payload: "secret"})
	select {
	case ev := <-chAlice:
		if ev.PodID != "pod-alice" {
			t.Fatalf("unexpected alice event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatalf("alice did not receive own pod event")
	}
	select {
	case ev := <-chBob:
		t.Fatalf("bob leaked alice's pod event: %+v", ev)
	case <-time.After(30 * time.Millisecond):
	}

	// 2. AdminOnly log event reaches admin Alice, NOT non-admin Bob.
	hub.Publish(model.SSEEvent{Type: "log_entry", PodID: "pod-bob", Payload: "sys", AdminOnly: true})
	select {
	case ev := <-chAlice:
		if ev.Type != "log_entry" {
			t.Fatalf("unexpected admin event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatalf("admin alice did not receive log_entry")
	}
	select {
	case ev := <-chBob:
		t.Fatalf("non-admin bob leaked admin log_entry: %+v", ev)
	case <-time.After(30 * time.Millisecond):
	}

	// 3. UserID-scoped event reaches only Bob.
	hub.Publish(model.SSEEvent{Type: "pods_reordered", UserID: "bob", Payload: []string{"pod-bob"}})
	select {
	case ev := <-chBob:
		if ev.Type != "pods_reordered" {
			t.Fatalf("unexpected bob event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatalf("bob did not receive user-scoped event")
	}
	select {
	case ev := <-chAlice:
		t.Fatalf("alice leaked bob's user-scoped event: %+v", ev)
	case <-time.After(30 * time.Millisecond):
	}
}

// TestHubDisabledUser: the streams of a disabled user are closed, and a stream that is
// opened all the same gets nothing, of any kind, until they are enabled again.
func TestHubDisabledUser(t *testing.T) {
	hub := NewEventHub()
	hub.SetPodAccessChecker(func(string, string) bool { return true })
	events := []model.SSEEvent{{Type: "pod", PodID: "p"}, {Type: "user", UserID: "u"}, {Type: "admin", AdminOnly: true}, {Type: "all"}, {Type: "token_delta", PodID: "p"}}
	_, open, stop := hub.SubscribeClientWithRole("u", true)
	defer stop()
	_, other, stopOther := hub.SubscribeClientWithRole("other", true)
	defer stopOther()
	all, stopAll := hub.Subscribe()
	defer stopAll()

	hub.SetUserDisabled("u", true)
	_, late, stopLate := hub.SubscribeClientWithRole("u", true)
	defer stopLate()
	for _, ev := range events {
		hub.Publish(ev)
	}
	if ev, isOpen := <-open; isOpen {
		t.Errorf("the open stream got %v", ev)
	}
	if len(late) != 0 || len(other) != len(events)-1 || len(all) != len(events) {
		t.Errorf("the disabled user got %d, another %d, the server %d", len(late), len(other), len(all))
	}
	hub.SetUserDisabled("u", false)
	for _, ev := range events {
		hub.Publish(ev)
	}
	if len(late) != len(events) {
		t.Errorf("enabled again they got %d", len(late))
	}
}

// TestHubDisabledMeanwhile: a user is disabled while an event asks for their access.
func TestHubDisabledMeanwhile(t *testing.T) {
	hub := NewEventHub()
	hub.SetPodAccessChecker(func(user, _ string) bool { hub.SetUserDisabled(user, true); return true })
	_, open, stop := hub.SubscribeClient("u")
	defer stop()
	hub.Publish(model.SSEEvent{Type: "pod", PodID: "p"})
	if ev, isOpen := <-open; isOpen {
		t.Errorf("they got %v", ev)
	}
}
