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
