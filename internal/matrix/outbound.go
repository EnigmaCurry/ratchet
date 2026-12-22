package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// sender is the state of one room's outbound worker. At most one goroutine per
// room sends, so messages stay in order.
type sender struct {
	running  bool
	again    bool // woken while running
	failures int
	retry    *time.Timer
}

// wake makes sure a bot's unsent messages get posted.
func (b *Bridge) wake(botID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if botID == "" || b.stopping || b.ctx.Err() != nil {
		return
	}
	s := b.senders[botID]
	if s == nil {
		s = &sender{}
		b.senders[botID] = s
	}
	if s.running {
		s.again = true
		return
	}
	if s.retry != nil {
		return // backing off; the timer will run it
	}
	s.running = true
	b.wg.Add(1)
	go b.runSender(b.ctx, botID, s)
}

// wakeNow is wake without waiting out a backoff.
func (b *Bridge) wakeNow(botID string) {
	b.mu.Lock()
	if s := b.senders[botID]; s != nil && s.retry != nil {
		s.retry.Stop()
		s.retry = nil
	}
	b.mu.Unlock()
	b.wake(botID)
}

func (b *Bridge) runSender(ctx context.Context, botID string, s *sender) {
	defer b.wg.Done()
	for {
		err := b.drain(ctx, botID)
		b.mu.Lock()
		if b.stopping || ctx.Err() != nil {
			s.running = false
			b.mu.Unlock()
			return
		}
		if err != nil {
			s.failures++
			s.running, s.again = false, false
			delay := retryDelay(err, s.failures)
			s.retry = time.AfterFunc(delay, func() {
				b.mu.Lock()
				s.retry = nil
				stopped := b.stopping || b.ctx.Err() != nil
				b.mu.Unlock()
				if !stopped {
					b.wake(botID)
				}
			})
			first := s.failures == 1
			b.mu.Unlock()
			if first {
				log.Printf("ratchet [WARN] matrix: send for bot %s: %v (will retry)", botID, err)
			}
			_ = b.store.SetMatrixRoomError(ctx, botID, sanitizeError(err))
			return
		}
		s.failures = 0
		if s.again {
			s.again = false
			b.mu.Unlock()
			continue
		}
		delete(b.senders, botID)
		s.running = false
		b.mu.Unlock()
		return
	}
}

// retryDelay picks how long to wait after a failed attempt.
func retryDelay(err error, failures int) time.Duration {
	var ae *APIError
	if errors.As(err, &ae) {
		if ae.RetryAfter > 0 {
			return min(ae.RetryAfter, maxBackoff)
		}
		switch ae.Status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return maxBackoff // needs someone to fix something
		}
	}
	return backoff(failures)
}

func backoff(failures int) time.Duration {
	d := minBackoff
	for i := 1; i < failures && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// canSend verifies that outbound messages may still be posted to botID's room:
// the room is active with an MXID, the bot is not archived or a task, the Pod
// is unencrypted with the bridge enabled, the owner is active with access to
// the Pod, and the room's MXID still matches the owner's current linked MXID.
func (b *Bridge) canSend(ctx context.Context, botID string) (model.MatrixRoom, bool, error) {
	room, err := b.store.GetMatrixRoom(ctx, botID)
	if errors.Is(err, model.ErrNotFound) || (err == nil && (room.State != model.MatrixRoomActive || room.MXID == "")) {
		return model.MatrixRoom{}, false, nil
	}
	if err != nil {
		return model.MatrixRoom{}, false, err
	}
	bot, err := b.store.GetBot(ctx, botID)
	if errors.Is(err, model.ErrNotFound) || (err == nil && (bot.Archived || bot.IsTask())) {
		return model.MatrixRoom{}, false, nil
	}
	if err != nil {
		return model.MatrixRoom{}, false, err
	}
	pod, err := b.store.GetPod(ctx, bot.PodID)
	if errors.Is(err, model.ErrNotFound) || (err == nil && (pod.Encrypted || pod.OwnerUserID == "")) {
		return model.MatrixRoom{}, false, nil
	}
	if err != nil {
		return model.MatrixRoom{}, false, err
	}
	mp, err := b.store.GetMatrixPod(ctx, pod.ID)
	if err != nil {
		return model.MatrixRoom{}, false, err
	}
	if !mp.Enabled {
		return model.MatrixRoom{}, false, nil
	}
	link, err := b.store.GetMatrixLink(ctx, pod.OwnerUserID)
	if errors.Is(err, model.ErrNotFound) || (err == nil && (link.MXID == "" || link.MXID != room.MXID)) {
		return model.MatrixRoom{}, false, nil
	}
	if err != nil {
		return model.MatrixRoom{}, false, err
	}
	active, err := b.ownerActive(ctx, pod)
	if err != nil {
		return model.MatrixRoom{}, false, err
	}
	if !active {
		return model.MatrixRoom{}, false, nil
	}
	return room, true, nil
}

// drain posts everything after a room's cursor.
func (b *Bridge) drain(ctx context.Context, botID string) error {
	for {
		room, ok, err := b.canSend(ctx, botID)
		if err != nil || !ok {
			return err
		}
		msgs, err := b.store.ListMessagesRange(ctx, botID, room.LastBridgedSeq+1, messageBatch)
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			if room.LastError != "" {
				return b.store.SetMatrixRoomError(ctx, botID, "")
			}
			return nil
		}
		for _, m := range msgs {
			parts := renderMessage(m, b.deepLink(botID))
			if len(parts) == 0 {
				continue
			}
			// Re-verify authorization and room state before every send so
			// disabling a user/Pod, unlinking, ownership transfer, or archiving
			// stops a backlog immediately without queuing.
			now, ok, err := b.canSend(ctx, botID)
			if err != nil {
				return err
			}
			if !ok || now.RoomID != room.RoomID || now.MXID != room.MXID {
				return nil
			}
			if now.LastBridgedSeq >= m.Seq {
				continue
			}
			if err := b.post(ctx, now, m.Seq, parts); err != nil {
				return err
			}
			if err := b.store.AdvanceMatrixCursor(ctx, botID, m.Seq); err != nil {
				return err
			}
		}
		now, ok, err := b.canSend(ctx, botID)
		if err != nil || !ok || now.RoomID != room.RoomID || now.MXID != room.MXID {
			return err
		}
		if err := b.store.AdvanceMatrixCursor(ctx, botID, msgs[len(msgs)-1].Seq); err != nil {
			return err
		}
	}
}

func ignoreNotFound(err error) error {
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	return err
}

// post sends one message's parts. Transaction IDs are derived from the
// message, so repeating a part after a crash does not post it twice.
func (b *Bridge) post(ctx context.Context, room model.MatrixRoom, seq int64, parts []messageContent) error {
	ghost := b.ghostID(room.BotID)
	for i, part := range parts {
		txn := fmt.Sprintf("ratchet-%d-%d", seq, i)
		err := b.client.SendMessage(ctx, room.RoomID, ghost, txn, part)
		if isStatus(err, http.StatusBadRequest, http.StatusRequestEntityTooLarge) {
			// The homeserver will never take this one. Say so and move on.
			log.Printf("ratchet [WARN] matrix: message %d for bot %s rejected: %v", seq, room.BotID, err)
			err = b.client.SendMessage(ctx, room.RoomID, ghost, txn+"-rejected",
				notice("A message could not be shown here. Read it in Ratchet: "+b.deepLink(room.BotID)))
			if isStatus(err, http.StatusBadRequest, http.StatusRequestEntityTooLarge) {
				err = nil
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// typingSession tracks one bot's active typing indicator goroutine.
type typingSession struct {
	podID  string
	cancel context.CancelFunc
}

func isArchivedBotPayload(payload any) bool {
	if b, ok := payload.(model.Bot); ok {
		return b.Archived
	}
	if b, ok := payload.(*model.Bot); ok && b != nil {
		return b.Archived
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	var p struct {
		Archived bool `json:"archived"`
	}
	return json.Unmarshal(raw, &p) == nil && p.Archived
}

func (b *Bridge) stopTyping(botID string) {
	if botID == "" {
		return
	}
	b.mu.Lock()
	sess, ok := b.typing[botID]
	if ok {
		delete(b.typing, botID)
	}
	b.mu.Unlock()
	if ok {
		sess.cancel()
	}
}

func (b *Bridge) stopTypingForPod(podID string) {
	if podID == "" {
		return
	}
	var cancels []context.CancelFunc
	b.mu.Lock()
	for botID, sess := range b.typing {
		if sess.podID == podID {
			cancels = append(cancels, sess.cancel)
			delete(b.typing, botID)
		}
	}
	b.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func (b *Bridge) stopTypingForUser(ctx context.Context, userID string) {
	if userID == "" {
		return
	}
	b.mu.Lock()
	botIDs := make([]string, 0, len(b.typing))
	for botID := range b.typing {
		botIDs = append(botIDs, botID)
	}
	b.mu.Unlock()
	for _, botID := range botIDs {
		bot, err := b.store.GetBot(ctx, botID)
		if err != nil {
			b.stopTyping(botID)
			continue
		}
		pod, err := b.store.GetPod(ctx, bot.PodID)
		if err != nil || pod.OwnerUserID == userID {
			b.stopTyping(botID)
		}
	}
}

func (b *Bridge) stopAllTyping() {
	var cancels []context.CancelFunc
	b.mu.Lock()
	for botID, sess := range b.typing {
		cancels = append(cancels, sess.cancel)
		delete(b.typing, botID)
	}
	b.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// onBotState shows a typing indicator while a bot is working.
func (b *Bridge) onBotState(ev model.SSEEvent) {
	if ev.BotID == "" {
		return
	}
	raw, err := json.Marshal(ev.Payload)
	if err != nil {
		return
	}
	var p struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(raw, &p)
	busy := p.State == model.BotStateThinking || p.State == model.BotStateRunningTool || p.State == model.BotStateCompacting

	b.mu.Lock()
	sess, on := b.typing[ev.BotID]
	if busy == on || b.stopping || b.ctx.Err() != nil {
		b.mu.Unlock()
		return
	}
	if !busy {
		delete(b.typing, ev.BotID)
		b.mu.Unlock()
		sess.cancel()
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, typingMaxLifetime)
	sess = &typingSession{podID: ev.PodID, cancel: cancel}
	b.typing[ev.BotID] = sess
	b.wg.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.wg.Done()
		b.showTyping(ctx, ev.BotID, sess)
	}()
}

func (b *Bridge) showTyping(ctx context.Context, botID string, sess *typingSession) {
	defer func() {
		sess.cancel()
		b.mu.Lock()
		if b.typing[botID] == sess {
			delete(b.typing, botID)
		}
		b.mu.Unlock()
	}()
	ghost := b.ghostID(botID)
	shownIn := ""
	clearTyping := func() {
		if shownIn != "" {
			roomID := shownIn
			b.spawn(noticeTimeout, func(ctx context.Context) { _ = b.client.SetTyping(ctx, roomID, ghost, false, 0) })
		}
	}
	for {
		room, ok, err := b.canSend(ctx, botID)
		if err == nil && !ok {
			clearTyping()
			return
		}
		if err == nil && ok {
			// Record shownIn before the request so cancelling mid-request
			// still sends typing=false and never leaves the ghost stuck typing.
			shownIn = room.RoomID
			_ = b.client.SetTyping(ctx, room.RoomID, ghost, true, typingTimeout)
		}
		timer := time.NewTimer(typingRefresh)
		select {
		case <-timer.C:
			continue
		case <-ctx.Done():
			timer.Stop()
			clearTyping()
			return
		}
	}
}
