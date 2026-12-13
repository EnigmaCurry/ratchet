package actor

import (
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"
)

// subscriberBuffer is the size of each SSE subscriber channel. A slow browser
// client (or a client that never drains its channel) must never block actor
// execution, so publishes to a full channel are dropped.
const subscriberBuffer = 128

// presenceSlot is the per-SSE-connection focused-view state. A client reports
// which bot it is currently viewing and whether the tab is visible.
type presenceSlot struct {
	user    string
	botID   string
	visible bool
}

// EventHub is a thread-safe pub/sub broadcaster implementing model.EventBroadcaster
// and model.PresenceTracker. Publishers never block; each subscriber receives
// events on its own buffered channel and events are dropped (not blocked) when
// that channel is full.
type EventHub struct {
	mu       sync.RWMutex
	subs     map[chan model.SSEEvent]struct{}
	presence map[string]*presenceSlot // clientID -> focused-view slot
}

// NewEventHub creates an empty EventHub.
func NewEventHub() *EventHub {
	return &EventHub{
		subs:     make(map[chan model.SSEEvent]struct{}),
		presence: make(map[string]*presenceSlot),
	}
}

// Publish fans the event out to every subscriber without blocking. If a
// subscriber's buffer is full the event is dropped for that subscriber only.
func (h *EventHub) Publish(ev model.SSEEvent) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
			// Slow consumer: drop rather than block the publisher.
		}
	}
}

// Subscribe returns a new buffered channel receiving future events plus an
// unsubscribe function. Unsubscribing is idempotent and closes the channel so
// consumers can range over it safely.
func (h *EventHub) Subscribe() (<-chan model.SSEEvent, func()) {
	ch := make(chan model.SSEEvent, subscriberBuffer)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			if _, ok := h.subs[ch]; ok {
				delete(h.subs, ch)
				close(ch)
			}
			h.mu.Unlock()
		})
	}
	return ch, unsubscribe
}

// SubscribeClient registers a presence-capable SSE subscriber for user and
// returns its random client_id, receive channel, and idempotent unsubscribe.
// The client's presence slot is removed automatically on unsubscribe.
func (h *EventHub) SubscribeClient(user string) (string, <-chan model.SSEEvent, func()) {
	clientID := uuid.NewString()
	ch := make(chan model.SSEEvent, subscriberBuffer)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.presence[clientID] = &presenceSlot{user: user}
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			if _, ok := h.subs[ch]; ok {
				delete(h.subs, ch)
				close(ch)
			}
			delete(h.presence, clientID)
			h.mu.Unlock()
		})
	}
	return clientID, ch, unsubscribe
}

// SetPresence records the focused bot visibility for an active client. Unknown
// or already-closed client IDs are ignored.
func (h *EventHub) SetPresence(clientID, botID string, visible bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if slot, ok := h.presence[clientID]; ok {
		slot.botID = botID
		slot.visible = visible
	}
}

// IsBotFocused reports whether any active SSE client is visibly viewing botID.
func (h *EventHub) IsBotFocused(botID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, slot := range h.presence {
		if slot.visible && slot.botID == botID {
			return true
		}
	}
	return false
}

// SubscriberCount reports the number of active subscribers (used by tests).
func (h *EventHub) SubscriberCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

// tokenDeltaPayload is the payload of a token_delta SSE event.
type tokenDeltaPayload struct {
	Delta string `json:"delta"`
	Seq   uint64 `json:"seq,omitempty"`
}

// botStatePayload is the payload of a bot_state SSE event.
type botStatePayload struct {
	State           string `json:"state"`
	Activity        string `json:"activity,omitempty"`
	CurrentActivity string `json:"current_activity,omitempty"`
	Seq             uint64 `json:"seq,omitempty"`
}
