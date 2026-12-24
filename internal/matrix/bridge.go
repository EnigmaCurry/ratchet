package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"
)

const (
	reconcileInterval = time.Minute
	minBackoff        = 2 * time.Second
	maxBackoff        = 5 * time.Minute
	noticeTimeout     = 30 * time.Second
	messageBatch      = 50
	// maxAdmitAttempts stops one event that can never be stored from holding
	// up every later one.
	maxAdmitAttempts = 5
	typingTimeout    = 30 * time.Second
	typingRefresh    = 20 * time.Second
	// maxBackgroundConcurrency caps simultaneous homeserver calls from best-effort
	// background tasks (notices, read receipts, typing clears).
	maxBackgroundConcurrency = 16
	// maxBackgroundPending caps total queued + running background tasks.
	maxBackgroundPending = 256
	// staleNoticeWindow limits rate-limited stale-message notices to recent
	// pre-bridge_from drops (such as NTP clock skew or messages sent moments
	// before enabling), avoiding noise on ancient historical replays.
	staleNoticeWindow   = 15 * time.Minute
	staleNoticeCooldown = 30 * time.Second
)

// typingMaxLifetime caps how long a typing indicator goroutine may stay alive
// without an explicit non-busy bot_state event (var so tests can shorten it).
var typingMaxLifetime = 10 * time.Minute

// Store is what the bridge needs from Ratchet's database.
type Store interface {
	GetUser(ctx context.Context, id string) (model.User, error)
	GetPod(ctx context.Context, id string) (model.Pod, error)
	GetBot(ctx context.Context, id string) (model.Bot, error)
	ListBotsByPod(ctx context.Context, podID string) ([]model.Bot, error)
	CheckPodAccess(ctx context.Context, userID, podID string, minRole model.PodRole) (bool, error)
	ListMessagesRange(ctx context.Context, botID string, startSeq int64, limit int) ([]model.Message, error)

	GetMatrixLink(ctx context.Context, userID string) (model.MatrixLink, error)
	MatrixIDLinkedTo(ctx context.Context, mxid string) (string, error)
	GetMatrixLinkCode(ctx context.Context, userID string) (model.MatrixLinkCode, error)
	PutMatrixLinkCode(ctx context.Context, c model.MatrixLinkCode) error
	CountMatrixLinkAttempt(ctx context.Context, userID string, maxAttempts int) (bool, error)
	DeleteMatrixLinkCode(ctx context.Context, userID string, leaveRoom bool) error
	CompleteMatrixLink(ctx context.Context, l model.MatrixLink) error
	DeleteMatrixLink(ctx context.Context, userID string) error

	GetMatrixPod(ctx context.Context, podID string) (model.MatrixPod, error)
	ListEnabledMatrixPods(ctx context.Context) ([]model.MatrixPod, error)
	SetMatrixPodEnabled(ctx context.Context, podID string, enabled bool) error
	SetMatrixPodSpace(ctx context.Context, podID, roomID, mxid string) error
	SetMatrixPodSynced(ctx context.Context, podID, name string) error
	SetMatrixPodError(ctx context.Context, podID, msg string) error
	RemoveMatrixPod(ctx context.Context, podID string) error

	GetMatrixRoom(ctx context.Context, botID string) (model.MatrixRoom, error)
	GetMatrixRoomByID(ctx context.Context, roomID string) (model.MatrixRoom, error)
	ListMatrixRooms(ctx context.Context, podID string) ([]model.MatrixRoom, error)
	CreateMatrixRoom(ctx context.Context, r model.MatrixRoom) error
	ResumeMatrixRoom(ctx context.Context, botID string, from time.Time) (bool, error)
	SetMatrixRoomState(ctx context.Context, botID, from, state string) (bool, error)
	SetMatrixRoomMXID(ctx context.Context, botID, mxid string) error
	SetMatrixRoomSynced(ctx context.Context, botID, name, avatar string) error
	SetMatrixRoomError(ctx context.Context, botID, msg string) error
	AdvanceMatrixCursor(ctx context.Context, botID string, seq int64) error

	ListMatrixCleanup(ctx context.Context) ([]model.MatrixCleanup, error)
	AddMatrixCleanup(ctx context.Context, c model.MatrixCleanup) error
	DeleteMatrixCleanup(ctx context.Context, roomID string) error

	HasMatrixSeenEvent(ctx context.Context, eventID string) (bool, error)
	RecordMatrixSeenEvent(ctx context.Context, eventID string, at time.Time) error
	HasMatrixTransaction(ctx context.Context, txnID string) (bool, error)
	RecordMatrixTransaction(ctx context.Context, txnID string, at time.Time) error
}

// Engine delivers a message to a bot's main thread. Repeating a requestID must
// do nothing.
type Engine interface {
	SendUserMessageFrom(ctx context.Context, botID, sender, content, origin, requestID string) (model.Message, error)
}

// Bridge connects opted-in Pods to the homeserver.
type Bridge struct {
	cfg    config.Config
	store  Store
	engine Engine
	hub    model.EventBroadcaster
	client *Client

	kick      chan struct{} // wakes the reconciler
	bgSem     chan struct{} // bounds concurrent background tasks
	bgPending chan struct{} // bounds queued + running background tasks
	wg        sync.WaitGroup

	mu          sync.Mutex
	ctx         context.Context    // set by Start; its end stops everything
	cancel      context.CancelFunc // cancels ctx on Wait
	stopping    bool               // set before wg.Wait so wg.Add never races Wait
	lastDropLog time.Time          // rate-limits background queue full log lines
	registered  map[string]bool    // localparts known to exist
	reinvite    map[string]bool    // Pods whose owner asked for new invitations
	senders     map[string]*sender
	typing      map[string]*typingSession
	attempts    map[string]int // failed admissions by event ID
	avatars     map[string]string
	staleNotice map[string]time.Time // room ID -> last stale-message notice time

	linkMu sync.Mutex // serializes link requests
}

// New builds a Bridge. Call Start to run it.
func New(cfg config.Config, store Store, engine Engine, hub model.EventBroadcaster) *Bridge {
	return &Bridge{
		cfg: cfg, store: store, engine: engine, hub: hub,
		client:      NewClient(cfg, nil),
		kick:        make(chan struct{}, 1),
		bgSem:       make(chan struct{}, maxBackgroundConcurrency),
		bgPending:   make(chan struct{}, maxBackgroundPending),
		ctx:         context.Background(),
		registered:  map[string]bool{},
		reinvite:    map[string]bool{},
		senders:     map[string]*sender{},
		typing:      map[string]*typingSession{},
		attempts:    map[string]int{},
		avatars:     map[string]string{},
		staleNotice: map[string]time.Time{},
	}
}

// Start runs the bridge until ctx ends. Homeserver problems never stop it.
func (b *Bridge) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	b.mu.Lock()
	b.ctx = ctx
	b.cancel = cancel
	b.stopping = false
	b.wg.Add(2)
	b.mu.Unlock()
	go b.reconcileLoop(ctx)
	go b.watch(ctx)
}

// Wait blocks until every goroutine has stopped, after Start's context ends.
// It stops pending retry timers and prevents concurrent callers from starting
// new background work while waiting.
func (b *Bridge) Wait() {
	b.mu.Lock()
	b.stopping = true
	cancel := b.cancel
	cancels := b.stopTimersAndTypingLocked()
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, c := range cancels {
		c()
	}
	b.wg.Wait()
}

// stopTimersAndTypingLocked stops every outbound retry timer and detaches all
// typing sessions. Caller must hold b.mu and invoke the returned cancel funcs
// after releasing b.mu.
func (b *Bridge) stopTimersAndTypingLocked() []context.CancelFunc {
	for _, s := range b.senders {
		if s.retry != nil {
			s.retry.Stop()
			s.retry = nil
		}
	}
	var cancels []context.CancelFunc
	for botID, sess := range b.typing {
		cancels = append(cancels, sess.cancel)
		delete(b.typing, botID)
	}
	return cancels
}

// spawn runs fn in the background with a time limit and bounded concurrency.
func (b *Bridge) spawn(limit time.Duration, fn func(ctx context.Context)) {
	b.mu.Lock()
	if b.stopping || b.ctx.Err() != nil {
		b.mu.Unlock()
		return
	}
	parent := b.ctx
	select {
	case b.bgPending <- struct{}{}:
	default:
		shouldLog := time.Since(b.lastDropLog) >= 10*time.Second
		if shouldLog {
			b.lastDropLog = time.Now()
		}
		b.mu.Unlock()
		if shouldLog {
			log.Printf("ratchet [WARN] matrix: background task queue full; dropping task")
		}
		return
	}
	b.wg.Add(1)
	b.mu.Unlock()
	go func() {
		defer func() {
			<-b.bgPending
			b.wg.Done()
		}()
		select {
		case b.bgSem <- struct{}{}:
		case <-parent.Done():
			return
		}
		defer func() { <-b.bgSem }()
		ctx, cancel := context.WithTimeout(parent, limit)
		defer cancel()
		fn(ctx)
	}()
}

// Kick makes the bridge compare the homeserver with Ratchet's state now.
func (b *Bridge) Kick() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

func (b *Bridge) ghostID(botID string) string {
	return "@" + b.cfg.MatrixPrefix + "_" + botID + ":" + b.cfg.MatrixServerName
}

func (b *Bridge) botID() string { return BridgeBotID(b.cfg) }

func (b *Bridge) aliasLocalpart(kind, id string) string {
	return b.cfg.MatrixPrefix + "_" + kind + "_" + id
}

func (b *Bridge) deepLink(botID string) string {
	return strings.TrimRight(b.cfg.EffectiveOrigin(), "/") + "/#/bot/" + botID
}

// watch turns Ratchet's events into work. The hub drops subscribers that fall
// behind, so an event is only ever a hint: the database says what to do.
func (b *Bridge) watch(ctx context.Context) {
	defer b.wg.Done()
	for ctx.Err() == nil {
		events, unsubscribe := b.hub.Subscribe()
		b.wakeAll(ctx)
		b.Kick()
		open := true
		for open {
			var ev model.SSEEvent
			select {
			case <-ctx.Done():
				unsubscribe()
				b.stopAllTyping()
				return
			case ev, open = <-events:
			}
			if !open {
				// Hub evicted us for falling behind; clear any typing
				// indicators whose end-of-turn bot_state may have been dropped.
				b.stopAllTyping()
				break
			}
			switch ev.Type {
			case "message_created":
				b.wake(ev.BotID)
			case "bot_state":
				b.onBotState(ev)
			case "bot_created", "pod_updated":
				b.Kick()
			case "bot_updated":
				if isArchivedBotPayload(ev.Payload) {
					b.stopTyping(ev.BotID)
				}
				b.Kick()
			case "bot_deleted":
				b.stopTyping(ev.BotID)
				b.Kick()
			case "pod_deleted":
				b.stopTypingForPod(ev.PodID)
				b.Kick()
			case "pod_history_reset":
				b.onHistoryReset(ev.PodID)
			}
		}
		unsubscribe()
	}
}

func (b *Bridge) wakeAll(ctx context.Context) {
	rooms, err := b.store.ListMatrixRooms(ctx, "")
	if err != nil {
		log.Printf("ratchet [WARN] matrix: list rooms: %v", err)
		return
	}
	for _, r := range rooms {
		if r.State == model.MatrixRoomActive {
			b.wake(r.BotID)
		}
	}
}

func (b *Bridge) onHistoryReset(podID string) {
	b.spawn(noticeTimeout, func(ctx context.Context) {
		rooms, _ := b.store.ListMatrixRooms(ctx, podID)
		for _, r := range rooms {
			room, ok, err := b.canSend(ctx, r.BotID)
			if err != nil || !ok {
				continue
			}
			b.sendNotice(ctx, room, "This bot's history was reset in Ratchet. The messages above stay in Matrix, but the bot no longer remembers them.")
		}
	})
}

// sendNotice posts a best-effort notice from a room's ghost. If txnID is empty,
// a random one is generated.
func (b *Bridge) sendNoticeWithTxn(ctx context.Context, r model.MatrixRoom, txnID, text string) {
	if txnID == "" {
		txnID = "ratchet-notice-" + uuid.NewString()
	}
	if err := b.client.SendMessage(ctx, r.RoomID, b.ghostID(r.BotID), txnID, notice(text)); err != nil {
		log.Printf("ratchet [WARN] matrix: notice in %s: %v", r.RoomID, err)
	}
}

func (b *Bridge) sendNotice(ctx context.Context, r model.MatrixRoom, text string) {
	b.sendNoticeWithTxn(ctx, r, "", text)
}

func (b *Bridge) noticeLater(r model.MatrixRoom, text string) {
	b.spawn(noticeTimeout, func(ctx context.Context) { b.sendNotice(ctx, r, text) })
}

// noticeLaterForEvent posts a notice keyed to an inbound event ID so retried
// batches are deduplicated by the homeserver.
func (b *Bridge) noticeLaterForEvent(r model.MatrixRoom, eventID, text string) {
	txnID := ""
	if eventID != "" {
		txnID = "ratchet-notice-" + eventID
	}
	b.spawn(noticeTimeout, func(ctx context.Context) { b.sendNoticeWithTxn(ctx, r, txnID, text) })
}

// ---------------------------------------------------------------------------
// Matrix -> Ratchet
// ---------------------------------------------------------------------------

// HandleEvents processes a slice of events without a homeserver transaction ID.
func (b *Bridge) HandleEvents(ctx context.Context, events []Event) error {
	return b.HandleTransaction(ctx, "", events)
}

func (b *Bridge) isStopping() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopping || b.ctx.Err() != nil
}

// HandleTransaction implements EventSink. A non-empty txnID that has already
// been acknowledged is accepted immediately without reprocessing, including
// across restarts.
func (b *Bridge) HandleTransaction(ctx context.Context, txnID string, events []Event) error {
	if b.isStopping() {
		return context.Canceled
	}
	if txnID != "" {
		seen, err := b.store.HasMatrixTransaction(ctx, txnID)
		if err != nil {
			return fmt.Errorf("txn %s: %w", txnID, err)
		}
		if seen {
			return nil
		}
	}
	for _, ev := range events {
		if b.isStopping() {
			return context.Canceled
		}
		err := b.handleEvent(ctx, ev)
		if err == nil {
			b.forgetAttempts(ev.ID)
			continue
		}
		if ctx.Err() != nil || b.isStopping() || b.countAttempt(ev.ID) < maxAdmitAttempts {
			return fmt.Errorf("event %s: %w", ev.ID, err)
		}
		b.forgetAttempts(ev.ID)
		log.Printf("ratchet [ERROR] matrix: giving up on event %s in %s: %v", ev.ID, ev.RoomID, err)
		_ = b.store.RecordMatrixSeenEvent(ctx, ev.ID, time.Now())
		if ev.Type == "m.room.message" {
			if room, rerr := b.store.GetMatrixRoomByID(ctx, ev.RoomID); rerr == nil && ev.Sender == room.MXID {
				b.noticeLaterForEvent(room, ev.ID, "Ratchet could not accept that message. Please send it again.")
			}
		}
	}
	if txnID != "" {
		if err := b.store.RecordMatrixTransaction(ctx, txnID, time.Now()); err != nil {
			return fmt.Errorf("record txn %s: %w", txnID, err)
		}
	}
	return nil
}

func (b *Bridge) countAttempt(id string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.attempts[id]++
	return b.attempts[id]
}

func (b *Bridge) forgetAttempts(id string) {
	b.mu.Lock()
	delete(b.attempts, id)
	b.mu.Unlock()
}

func (b *Bridge) allowStaleNotice(roomID string) bool {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if last, ok := b.staleNotice[roomID]; ok && now.Sub(last) < staleNoticeCooldown {
		return false
	}
	b.staleNotice[roomID] = now
	return true
}

// handleEvent delivers or rejects one event. An error means "try again".
func (b *Bridge) handleEvent(ctx context.Context, ev Event) error {
	if ev.ID == "" {
		return nil
	}
	switch ev.Type {
	case "m.room.message", "m.room.encrypted", "m.room.member":
	default:
		return nil
	}
	room, err := b.store.GetMatrixRoomByID(ctx, ev.RoomID)
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	seen, err := b.store.HasMatrixSeenEvent(ctx, ev.ID)
	if err != nil {
		return err
	}
	if seen {
		return nil
	}
	// Events predating bridge_from (when bridging was last enabled, re-invited,
	// or reset) are never delivered, with no backward grace window. Compare at
	// millisecond precision to match Matrix's origin_server_ts.
	stale := ev.Timestamp < room.BridgeFrom.UnixMilli()

	if ev.Type == "m.room.member" {
		var c struct {
			Membership string `json:"membership"`
		}
		_ = json.Unmarshal(ev.Content, &c)
		if !stale && ev.StateKey != nil && *ev.StateKey == room.MXID && (c.Membership == "leave" || c.Membership == "ban") {
			if _, err := b.store.SetMatrixRoomState(ctx, room.BotID, model.MatrixRoomActive, model.MatrixRoomLeft); err != nil {
				return err
			}
			_ = b.store.RecordMatrixSeenEvent(ctx, ev.ID, time.Now())
		}
		return nil
	}

	owner, ok, err := b.authorize(ctx, room, ev.Sender)
	if err != nil {
		return err
	}
	if !ok {
		if ev.Sender != b.ghostID(room.BotID) {
			log.Printf("ratchet [WARN] matrix: ignored event %s from %s in %s", ev.ID, ev.Sender, ev.RoomID)
		}
		return nil
	}
	// Check staleness before replying to an idle/left room so old replayed
	// events never spam stopped rooms or trigger prompts. Keep bridge_from
	// strict (no skew allowance), but log every dropped stale owner message
	// (IDs and timestamps only, no content) and post a rate-limited notice in
	// active rooms for recent pre-bridge_from drops (e.g. slight clock skew).
	if stale {
		if ev.Type == "m.room.message" {
			text, problem := messageText(ev.Content)
			if text == "" && problem == "" {
				return nil
			}
		}
		log.Printf("ratchet [INFO] matrix: dropped stale event %s in %s (origin_server_ts=%d, bridge_from_ms=%d, state=%s)",
			ev.ID, ev.RoomID, ev.Timestamp, room.BridgeFrom.UnixMilli(), room.State)
		if room.State == model.MatrixRoomActive && !b.isStopping() &&
			ev.Timestamp > 0 && room.BridgeFrom.UnixMilli()-ev.Timestamp <= staleNoticeWindow.Milliseconds() &&
			b.allowStaleNotice(room.RoomID) {
			b.noticeLaterForEvent(room, ev.ID, "Not delivered: a message sent before the bridge was ready was ignored. Please send it again.")
		}
		return nil
	}
	var text, problem string
	if ev.Type == "m.room.message" {
		text, problem = messageText(ev.Content)
		// Ignore m.notice, redacted, and empty events silently even in idle rooms.
		if text == "" && problem == "" {
			return nil
		}
	}
	if room.State != model.MatrixRoomActive {
		if b.isStopping() {
			return context.Canceled
		}
		b.noticeLaterForEvent(room, ev.ID, "Not delivered: this bot isn't connected to Matrix right now.")
		_ = b.store.RecordMatrixSeenEvent(ctx, ev.ID, time.Now())
		return nil
	}
	if ev.Type == "m.room.encrypted" {
		if b.isStopping() {
			return context.Canceled
		}
		b.noticeLaterForEvent(room, ev.ID, "Not delivered: Ratchet can't read encrypted messages.")
		_ = b.store.RecordMatrixSeenEvent(ctx, ev.ID, time.Now())
		return nil
	}
	if problem != "" {
		if b.isStopping() {
			return context.Canceled
		}
		b.noticeLaterForEvent(room, ev.ID, problem)
		_ = b.store.RecordMatrixSeenEvent(ctx, ev.ID, time.Now())
		return nil
	}
	if checker, ok := b.engine.(interface {
		CheckBotLLMReady(ctx context.Context, botID string) error
	}); ok {
		if err := checker.CheckBotLLMReady(ctx, room.BotID); err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return nil // deleted meanwhile
			}
			if !b.isStopping() && isPermanentDeliveryError(err) {
				log.Printf("ratchet [WARN] matrix: bot %s not LLM-ready for event %s: %v", room.BotID, ev.ID, err)
				b.noticeLaterForEvent(room, ev.ID, refusalNotice(err, b.deepLink(room.BotID)))
				_ = b.store.RecordMatrixSeenEvent(ctx, ev.ID, time.Now())
				return nil
			}
			return err
		}
	}
	_, err = b.engine.SendUserMessageFrom(ctx, room.BotID, owner, text, model.MessageOriginMatrix, "matrix:"+ev.ID)
	if errors.Is(err, model.ErrNotFound) {
		return nil // deleted meanwhile
	}
	if err != nil {
		if !b.isStopping() && isPermanentDeliveryError(err) {
			// Known domain refusal that will never succeed on retry: acknowledge
			// the transaction and tell the owner rather than stalling the
			// homeserver queue with 503 retries.
			log.Printf("ratchet [WARN] matrix: engine refused event %s for bot %s: %v", ev.ID, room.BotID, err)
			b.noticeLaterForEvent(room, ev.ID, refusalNotice(err, b.deepLink(room.BotID)))
			_ = b.store.RecordMatrixSeenEvent(ctx, ev.ID, time.Now())
			return nil
		}
		return err
	}
	_ = b.store.RecordMatrixSeenEvent(ctx, ev.ID, time.Now())
	b.spawn(noticeTimeout, func(ctx context.Context) {
		_ = b.client.MarkRead(ctx, room.RoomID, b.ghostID(room.BotID), ev.ID)
	})
	return nil
}

// refusalNotice returns a sanitized user-facing room notice for a permanent
// delivery refusal. It never interpolates raw error strings (which may name
// internal endpoints or configuration details).
func refusalNotice(err error, link string) string {
	switch {
	case errors.Is(err, model.ErrNoLLMConfigured):
		return "Not delivered: no working LLM model is configured for this account. Set one up in Ratchet: " + link
	case errors.Is(err, model.ErrBotModelUnavailable):
		return "Not delivered: this bot's selected LLM model is unavailable. Choose a working model in Ratchet: " + link
	case errors.Is(err, model.ErrGrantBudgetExceeded):
		return "Not delivered: this bot's selected LLM model budget is exhausted. Check model settings in Ratchet: " + link
	case errors.Is(err, model.ErrBotArchived):
		return "Not delivered: this bot is archived. Unarchive it in Ratchet: " + link
	default:
		return "Not delivered: Ratchet could not accept this message right now. Check the bot in Ratchet: " + link
	}
}

// permanentDeliveryErrors lists refusals that will never succeed on retry and
// should be acknowledged (HTTP 200) with a visible room notice rather than
// 503-retried. Everything not on this allowlist (unknown errors, DB/closed-
// connection faults, secrets key unavailability, context cancellation,
// shutdown) is treated as transient and retried by the homeserver up to
// maxAdmitAttempts.
var permanentDeliveryErrors = []error{
	model.ErrPodLocked,
	model.ErrUserDisabled,
	model.ErrUserQuotaExceeded,
	model.ErrPodImageNotApproved,
	model.ErrEncryptedPodsUnavailable,
	model.ErrNoLLMConfigured,
	model.ErrBotModelUnavailable,
	model.ErrGrantBudgetExceeded,
	model.ErrBotArchived,
}

func isPermanentDeliveryError(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range permanentDeliveryErrors {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// authorize reports whether sender may talk to a room's bot, and returns the
// Ratchet user they act as: the Pod's owner, through their linked account.
func (b *Bridge) authorize(ctx context.Context, room model.MatrixRoom, sender string) (owner string, ok bool, err error) {
	if sender == "" || sender != room.MXID {
		return "", false, nil
	}
	missing := func(err error) (string, bool, error) {
		if errors.Is(err, model.ErrNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	bot, err := b.store.GetBot(ctx, room.BotID)
	if err != nil {
		return missing(err)
	}
	pod, err := b.store.GetPod(ctx, bot.PodID)
	if err != nil {
		return missing(err)
	}
	if pod.Encrypted || pod.OwnerUserID == "" || bot.IsTask() || bot.Archived {
		return "", false, nil
	}
	link, err := b.store.GetMatrixLink(ctx, pod.OwnerUserID)
	if err != nil {
		return missing(err)
	}
	if link.MXID != sender {
		return "", false, nil
	}
	if active, err := b.ownerActive(ctx, pod); err != nil || !active {
		return "", false, err
	}
	return pod.OwnerUserID, true, nil
}

// ownerActive reports whether a Pod's owner still has a working account with
// access to it.
func (b *Bridge) ownerActive(ctx context.Context, pod model.Pod) (bool, error) {
	user, err := b.store.GetUser(ctx, pod.OwnerUserID)
	if errors.Is(err, model.ErrNotFound) {
		return false, nil
	}
	if err != nil || user.Disabled {
		return false, err
	}
	return b.store.CheckPodAccess(ctx, user.ID, pod.ID, model.PodRoleOwner)
}

// messageText extracts what to deliver from an m.room.message, or explains why
// it cannot be delivered.
func messageText(raw json.RawMessage) (text, problem string) {
	var c struct {
		MsgType string `json:"msgtype"`
		Body    string `json:"body"`
		Rel     struct {
			Type    string          `json:"rel_type"`
			ReplyTo json.RawMessage `json:"m.in_reply_to"`
		} `json:"m.relates_to"`
	}
	if json.Unmarshal(raw, &c) != nil || c.MsgType == "" {
		return "", "" // malformed or redacted
	}
	if c.Rel.Type == "m.replace" {
		return "", "Edits aren't sent to the bot: it may already have acted on the original. Send a new message instead."
	}
	switch c.MsgType {
	case "m.text":
	case "m.notice":
		return "", ""
	default:
		return "", "Not delivered: only text messages can be sent to the bot from Matrix."
	}
	text = c.Body
	if len(c.Rel.ReplyTo) > 0 {
		text = stripReplyFallback(text)
	}
	return strings.TrimSpace(text), ""
}

// stripReplyFallback removes the quoted copy of the original message that
// older clients put at the start of a reply.
func stripReplyFallback(s string) string {
	if !strings.HasPrefix(s, "> <") && !strings.HasPrefix(s, "> * <") {
		return s
	}
	lines := strings.Split(s, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], ">") {
		i++
	}
	return strings.Join(lines[i:], "\n")
}
