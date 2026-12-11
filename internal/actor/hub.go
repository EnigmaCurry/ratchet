package actor

import (
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// subscriberBuffer is the size of each SSE subscriber channel. A slow browser
// client (or a client that never drains its channel) must never block actor
// execution, so publishes to a full channel are dropped.
const subscriberBuffer = 128

// EventHub is a thread-safe pub/sub broadcaster implementing model.EventBroadcaster.
// Publishers never block; each subscriber receives events on its own buffered
// channel and events are dropped (not blocked) when that channel is full.
type EventHub struct {
	mu   sync.RWMutex
	subs map[chan model.SSEEvent]struct{}
}

// NewEventHub creates an empty EventHub.
func NewEventHub() *EventHub {
	return &EventHub{subs: make(map[chan model.SSEEvent]struct{})}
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
