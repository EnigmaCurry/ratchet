package actor

import (
	"strings"
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"
)

// subscriberBuffer is the size of each SSE subscriber channel. A slow browser
// client (or a client that never drains its channel) must never block actor
// execution, so publishes to a full channel are dropped (or, for critical
// non-delta events, the subscriber is evicted — see Publish).
const subscriberBuffer = 256

// subscriberDeltaHeadroom is the fraction of a subscriber channel reserved for
// critical non-delta events (bot_state, message_created, bot_updated, ...).
// Streaming deltas (token_delta / reasoning_delta) are only enqueued while the
// channel is below 3/4 full, so a burst of deltas can never crowd out the
// trailing bot_state: sleeping event that clears the UI's "thinking" spinner.
const subscriberDeltaHeadroom = 3 // numerator over 4 (i.e. 3/4 capacity)

// presenceSlot is the per-SSE-connection focused-view state. A client reports
// which bot(s) it is currently viewing (single pane or multi-tile) and whether
// the tab is visible.
type presenceSlot struct {
	user    string
	botIDs  map[string]struct{}
	visible bool
}

type hubSubscriber struct {
	ch       chan model.SSEEvent
	userID   string
	isAdmin  bool
	unscoped bool
	clientID string // "" for unscoped Subscribe() subscribers
	once     sync.Once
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
	disabled  map[string]bool // users who get nothing; see SetUserDisabled
}

// NewEventHub creates an empty EventHub.
func NewEventHub() *EventHub {
	return &EventHub{
		subs:     make(map[chan model.SSEEvent]*hubSubscriber),
		presence: make(map[string]*presenceSlot),
		disabled: make(map[string]bool),
	}
}

// SetPodAccessChecker registers the callback used to verify whether userID may
// receive SSE events for podID (typically backed by Store.CheckPodAccess).
func (h *EventHub) SetPodAccessChecker(fn func(userID, podID string) bool) {
	h.mu.Lock()
	h.podAccess = fn
	h.mu.Unlock()
}

// SetUserDisabled closes the streams of a user who was disabled. Until they are enabled
// again no event is for them, not even on a stream that is opened after this. The hub keeps
// that in memory, so that it need not ask the store for each event; it does not know who
// was disabled before the server started, whom the server lets open none.
func (h *EventHub) SetUserDisabled(userID string, disabled bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !disabled {
		delete(h.disabled, userID)
		return
	}
	h.disabled[userID] = true
	for _, sub := range h.subs {
		if sub.userID == userID {
			h.evictLocked(sub)
		}
	}
}

// Publish fans the event out to every authorized subscriber without blocking.
// Streaming deltas (token_delta / reasoning_delta) are low priority and are
// silently dropped once a subscriber's channel is more than 3/4 full, leaving
// headroom for critical non-delta events. A critical event that still cannot be
// enqueued (a genuinely stalled client) evicts that subscriber so its browser
// EventSource reconnects and resyncs from the server.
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

	// Resolve authorization (which may hit the store) outside the lock so a slow
	// pod-access lookup never blocks other publishers.
	eligible := make([]*hubSubscriber, 0, len(subs))
	for _, sub := range subs {
		if canReceive(sub) {
			eligible = append(eligible, sub)
		}
	}

	delta := ev.Type == "token_delta" || ev.Type == "reasoning_delta"

	// The send and any eviction happen under the write lock so a concurrent
	// eviction/Unsubscribe (which also closes under this lock) can never race a
	// send on a closed channel.
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sub := range eligible {
		if _, stillOpen := h.subs[sub.ch]; !stillOpen || h.disabled[sub.userID] {
			continue
		}
		if delta {
			if len(sub.ch) >= cap(sub.ch)*subscriberDeltaHeadroom/4 {
				// Drop the low-priority delta gracefully to preserve headroom.
				continue
			}
			select {
			case sub.ch <- ev:
			default:
				// Lost a race with a concurrent drain; dropping a delta is fine.
			}
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			// Critical event and the subscriber is genuinely stalled: evict it
			// so the browser reconnects and resyncs rather than showing a stale
			// UI forever.
			h.evictLocked(sub)
		}
	}
}

// evictLocked removes sub from the hub and closes its channel exactly once. The
// caller must hold h.mu (write lock). It is idempotent and shares the
// subscriber's sync.Once with Unsubscribe, so a concurrent (or later)
// Unsubscribe can never double-close the channel or panic.
func (h *EventHub) evictLocked(sub *hubSubscriber) {
	if _, ok := h.subs[sub.ch]; !ok {
		return
	}
	delete(h.subs, sub.ch)
	if sub.clientID != "" {
		delete(h.presence, sub.clientID)
	}
	sub.once.Do(func() { close(sub.ch) })
}

// Subscribe returns a new buffered channel receiving all future events
// (unscoped; intended for internal tests).
func (h *EventHub) Subscribe() (<-chan model.SSEEvent, func()) {
	return h.subscribeBuffered(subscriberBuffer)
}

// subscribeBuffered is Subscribe with a channel of n events.
func (h *EventHub) subscribeBuffered(n int) (<-chan model.SSEEvent, func()) {
	ch := make(chan model.SSEEvent, n)
	sub := &hubSubscriber{ch: ch, unscoped: true}
	h.mu.Lock()
	h.subs[ch] = sub
	h.mu.Unlock()

	unsubscribe := func() {
		h.mu.Lock()
		h.evictLocked(sub)
		h.mu.Unlock()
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
	sub := &hubSubscriber{ch: ch, userID: userID, isAdmin: isAdmin, clientID: clientID}
	h.mu.Lock()
	h.subs[ch] = sub
	h.presence[clientID] = &presenceSlot{user: userID}
	h.mu.Unlock()

	unsubscribe := func() {
		h.mu.Lock()
		h.evictLocked(sub)
		h.mu.Unlock()
	}
	return clientID, ch, unsubscribe
}

// SetPresence records the visible bot(s) for an active client (union of botID
// and visibleBotIDs, capped at model.MaxPresenceVisibleBots unique non-empty
// IDs). The set is built outside h.mu so map allocation and string trimming
// never block concurrent EventHub.Publish calls. Unknown or already-closed
// client IDs are ignored.
func (h *EventHub) SetPresence(clientID, botID string, visible bool, visibleBotIDs ...string) {
	if clientID == "" {
		return
	}
	capHint := 1 + len(visibleBotIDs)
	if capHint > model.MaxPresenceVisibleBots {
		capHint = model.MaxPresenceVisibleBots
	}
	var set map[string]struct{}
	addID := func(raw string) {
		id := strings.TrimSpace(raw)
		if id == "" {
			return
		}
		if set == nil {
			set = make(map[string]struct{}, capHint)
		}
		if _, exists := set[id]; exists {
			return
		}
		if len(set) >= model.MaxPresenceVisibleBots {
			return
		}
		set[id] = struct{}{}
	}
	addID(botID)
	for _, raw := range visibleBotIDs {
		if len(set) >= model.MaxPresenceVisibleBots {
			break
		}
		addID(raw)
	}

	h.mu.Lock()
	if slot, ok := h.presence[clientID]; ok {
		slot.botIDs = set
		slot.visible = visible
	}
	h.mu.Unlock()
}

// IsBotFocused reports whether any active SSE client is visibly viewing botID.
func (h *EventHub) IsBotFocused(botID string) bool {
	botID = strings.TrimSpace(botID)
	if botID == "" {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, slot := range h.presence {
		if !slot.visible {
			continue
		}
		if _, ok := slot.botIDs[botID]; ok {
			return true
		}
	}
	return false
}

// IsBotFocusedByUser reports whether userID has an active visible SSE client
// currently viewing botID.
func (h *EventHub) IsBotFocusedByUser(userID, botID string) bool {
	botID = strings.TrimSpace(botID)
	if botID == "" {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, slot := range h.presence {
		if !slot.visible || slot.user != userID {
			continue
		}
		if _, ok := slot.botIDs[botID]; ok {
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
