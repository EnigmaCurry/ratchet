package actor

import (
	"fmt"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// drainAvailable synchronously reads every event already buffered on ch,
// stopping when the channel is empty (or closed). Publish is synchronous and
// non-blocking, so all published events are already buffered before this runs.
func drainAvailable(ch <-chan model.SSEEvent) []model.SSEEvent {
	var out []model.SSEEvent
	for {
		select {
		case ev, open := <-ch:
			if !open {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestEventHubDeltaFloodNeverDropsCriticalState(t *testing.T) {
	hub := NewEventHub()
	ch, unsub := hub.Subscribe()
	defer unsub()

	// Flood a stalled subscriber with far more deltas than the buffer holds.
	// Deltas must stop filling at 3/4 capacity, reserving headroom so the
	// trailing critical bot_state: sleeping is never dropped.
	for i := 0; i < 350; i++ {
		hub.Publish(model.SSEEvent{
			Type:    "token_delta",
			PodID:   "pod",
			BotID:   "bot",
			Payload: tokenDeltaPayload{Delta: "x", Seq: uint64(i + 1)},
		})
	}
	hub.Publish(model.SSEEvent{
		Type:    "bot_state",
		PodID:   "pod",
		BotID:   "bot",
		Payload: botStatePayload{State: model.BotStateSleeping, Seq: 999},
	})

	events := drainAvailable(ch)
	if len(events) == 0 {
		t.Fatal("expected buffered events, got none")
	}
	last := events[len(events)-1]
	if last.Type != "bot_state" {
		t.Fatalf("trailing event = %q, want bot_state (delta flood must not crowd it out)", last.Type)
	}
	if p, ok := last.Payload.(botStatePayload); !ok || p.State != model.BotStateSleeping {
		t.Fatalf("trailing bot_state payload = %+v, want sleeping", last.Payload)
	}
}

func TestEventHubDeltaFloodNeverDropsWorkspaceChanged(t *testing.T) {
	hub := NewEventHub()
	ch, unsub := hub.Subscribe()
	defer unsub()

	for i := 0; i < 350; i++ {
		kind := "token_delta"
		if i%2 == 1 {
			kind = "reasoning_delta"
		}
		hub.Publish(model.SSEEvent{
			Type:    kind,
			PodID:   "pod-1",
			BotID:   "bot-1",
			Payload: tokenDeltaPayload{Delta: "tok", Seq: uint64(i + 1)},
		})
	}
	hub.Publish(model.SSEEvent{
		Type:  "workspace_changed",
		PodID: "pod-1",
		BotID: "bot-1",
		Payload: model.WorkspaceChangedPayload{
			PodID:  "pod-1",
			Paths:  []string{"/workspace/report.md"},
			Reason: "write_file",
		},
	})

	events := drainAvailable(ch)
	if len(events) == 0 {
		t.Fatal("expected buffered events, got none")
	}
	last := events[len(events)-1]
	if last.Type != "workspace_changed" {
		t.Fatalf("trailing event = %q, want workspace_changed (non-delta headroom must protect it)", last.Type)
	}
	p, ok := last.Payload.(model.WorkspaceChangedPayload)
	if !ok || p.PodID != "pod-1" || p.Reason != "write_file" || len(p.Paths) != 1 || p.Paths[0] != "/workspace/report.md" {
		t.Fatalf("trailing workspace_changed payload = %+v", last.Payload)
	}
}

func TestEventHubEvictsStalledSubscriberAndUnsubscribeIsSafe(t *testing.T) {
	hub := NewEventHub()
	ch, unsub := hub.Subscribe()

	// More than the buffer's worth of critical non-delta events to a subscriber
	// that never drains: once the buffer overflows, the subscriber is evicted.
	for i := 0; i < 300; i++ {
		hub.Publish(model.SSEEvent{Type: "message_created", PodID: "pod", BotID: "bot", Payload: "x"})
	}

	if got := hub.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount = %d, want 0 (stalled subscriber evicted)", got)
	}

	// The evicted subscriber's channel is closed so its SSE handler exits and
	// the browser reconnects.
	closed := false
	for {
		_, open := <-ch
		if !open {
			closed = true
			break
		}
	}
	if !closed {
		t.Fatal("subscriber channel should be closed after eviction")
	}

	// Unsubscribe afterwards must be a safe no-op (never a double close/panic).
	unsub()
	unsub()
}

func TestEventHubConcurrentPublishAndUnsubscribeNoPanic(t *testing.T) {
	hub := NewEventHub()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2000; i++ {
			hub.Publish(model.SSEEvent{Type: "message_created", PodID: "pod", BotID: "bot", Payload: "x"})
		}
	}()

	// Churn subscribers in/out concurrently with the publisher, racing
	// eviction against Unsubscribe. The shared sync.Once must keep the channel
	// from ever being closed twice.
	for i := 0; i < 50; i++ {
		ch, unsub := hub.Subscribe()
		go func() {
			unsub()
		}()
		// Best-effort drain so the subscriber is sometimes stalled, sometimes
		// draining, exercising both the drop and evict paths.
		for j := 0; j < 4; j++ {
			select {
			case <-ch:
			default:
			}
		}
		unsub()
	}
	<-done
}

func TestEventHubSetPresenceCapDedupAndEmpty(t *testing.T) {
	hub := NewEventHub()
	clientID, _, unsub := hub.SubscribeClient("alice")
	defer unsub()

	// Empty IDs leave slot empty and unfocused.
	hub.SetPresence(clientID, "   ", true, "", "  ")
	if hub.IsBotFocused("   ") || hub.IsBotFocused("") {
		t.Fatal("blank bot IDs must never register as focused")
	}

	// Duplicates and blanks do not consume cap slots; cap stops at MaxPresenceVisibleBots unique IDs.
	ids := make([]string, 0, 150)
	for i := 0; i < 30; i++ {
		ids = append(ids, "", "  ", "bot-primary", "tile-000")
	}
	for i := 0; i < model.MaxPresenceVisibleBots+10; i++ {
		ids = append(ids, fmt.Sprintf("tile-%03d", i))
	}
	hub.SetPresence(clientID, " bot-primary ", true, ids...)

	if !hub.IsBotFocusedByUser("alice", "bot-primary") {
		t.Fatal("expected bot-primary focused for alice")
	}
	lastKept := fmt.Sprintf("tile-%03d", model.MaxPresenceVisibleBots-2)
	firstDropped := fmt.Sprintf("tile-%03d", model.MaxPresenceVisibleBots-1)
	if !hub.IsBotFocusedByUser("alice", lastKept) {
		t.Fatalf("expected %s within cap (%d) to be focused", lastKept, model.MaxPresenceVisibleBots)
	}
	if hub.IsBotFocusedByUser("alice", firstDropped) {
		t.Fatalf("expected %s beyond cap (%d) to be dropped", firstDropped, model.MaxPresenceVisibleBots)
	}
}
