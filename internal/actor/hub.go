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

type hubSubscriber struct {
	ch       chan model.SSEEvent
	userID   string
	isAdmin  bool
	unscoped bool
}

// EventHub is a thread-safe pub/sub broadcaster implementing model.EventBroadcaster
// and model.PresenceTracker. Publishers never block; each subscriber receives
// only events authorized for their tenant (via pod_members / UserID / AdminOnly)
// on their own buffered channel.
type EventHub struct {
	mu        sync.RWMutex
	subs      map[chan model.SSEEvent]*hubSubscriber
	presence  map[string]*presenceSlot // clientID -> focused-view slot
	podAccess func(userID, podID string) bool
}

// NewEventHub creates an empty EventHub.
func NewEventHub() *EventHub {
	return &EventHub{
		subs:     make(map[chan model.SSEEvent]*hubSubscriber),
		presence: make(map[string]*presenceSlot),
	}
}

// SetPodAccessChecker registers the callback used to verify whether userID may
// receive SSE events for podID (typically backed by Store.CheckPodAccess).
func (h *EventHub) SetPodAccessChecker(fn func(userID, podID string) bool) {
	h.mu.Lock()
	h.podAccess = fn
	h.mu.Unlock()
}

// Publish fans the event out to every authorized subscriber without blocking.
// If a subscriber's buffer is full the event is dropped for that subscriber only.
func (h *EventHub) Publish(ev model.SSEEvent) {
	h.mu.RLock()
	subs := make([]*hubSubscriber, 0, len(h.subs))
	for _, sub := range h.subs {
		subs = append(subs, sub)
	}
	podAccess := h.podAccess
	h.mu.RUnlock()

	// Cache pod membership checks per userID for this event to avoid redundant
	// lookups when a user has multiple open tabs.
	var accessCache map[string]bool
	canReceive := func(sub *hubSubscriber) bool {
		if sub.unscoped {
			return true
		}
		if ev.AdminOnly {
			return sub.isAdmin
		}
		if ev.UserID != "" {
			return sub.userID != "" && sub.userID == ev.UserID
		}
		if ev.PodID != "" && podAccess != nil {
			if sub.userID == "" {
				return false
			}
			if accessCache == nil {
				accessCache = map[string]bool{}
			}
			allowed, cached := accessCache[sub.userID]
			if !cached {
				allowed = podAccess(sub.userID, ev.PodID)
				accessCache[sub.userID] = allowed
			}
			return allowed
		}
		return true
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, sub := range subs {
		if _, stillOpen := h.subs[sub.ch]; !stillOpen {
			continue
		}
		if !canReceive(sub) {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			// Slow consumer: drop rather than block the publisher.
		}
	}
}

// Subscribe returns a new buffered channel receiving all future events
// (unscoped; intended for internal tests).
func (h *EventHub) Subscribe() (<-chan model.SSEEvent, func()) {
	ch := make(chan model.SSEEvent, subscriberBuffer)
	h.mu.Lock()
	h.subs[ch] = &hubSubscriber{ch: ch, unscoped: true}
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

// SubscribeClient registers a tenant-scoped, presence-capable SSE subscriber
// for user (non-admin role).
func (h *EventHub) SubscribeClient(user string) (string, <-chan model.SSEEvent, func()) {
	return h.SubscribeClientWithRole(user, false)
}

// SubscribeClientWithRole registers a tenant-scoped, presence-capable SSE
// subscriber for userID with optional admin visibility for AdminOnly events.
func (h *EventHub) SubscribeClientWithRole(userID string, isAdmin bool) (string, <-chan model.SSEEvent, func()) {
	clientID := uuid.NewString()
	ch := make(chan model.SSEEvent, subscriberBuffer)
	h.mu.Lock()
	h.subs[ch] = &hubSubscriber{ch: ch, userID: userID, isAdmin: isAdmin}
	h.presence[clientID] = &presenceSlot{user: userID}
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

// IsBotFocusedByUser reports whether userID has an active visible SSE client
// currently viewing botID.
func (h *EventHub) IsBotFocusedByUser(userID, botID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, slot := range h.presence {
		if slot.visible && slot.user == userID && slot.botID == botID {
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
