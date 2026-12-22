package matrix

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

var (
	errNoLink         = errors.New("the Pod's owner has no active account with a linked Matrix ID")
	errEncrypted      = errors.New("the homeserver switched on encryption in a new room, and Ratchet can't use encrypted rooms: turn off encryption by default for private rooms on the homeserver, then use Remove from Matrix and enable the bridge again")
	errLinkEncrypted  = errors.New("it encrypts private rooms by default, which Ratchet can't use; turn that off on the homeserver")
	errLeavingPod     = errors.New("still leaving this Pod's old rooms")
	errLeavingBot     = errors.New("still leaving its old room")
	errKickOldAccount = errors.New("could not remove the previous Matrix account from the room")
	errRoomNotOwned   = errors.New("an existing room with this alias could not be verified as belonging to Ratchet")
)

func (b *Bridge) reconcileLoop(ctx context.Context) {
	defer b.wg.Done()
	failures := 0
	for {
		wait := reconcileInterval
		if err := b.reconcile(ctx); err != nil && ctx.Err() == nil {
			failures++
			wait = max(retryDelay(err, failures), minBackoff)
			if failures == 1 {
				log.Printf("ratchet [WARN] matrix: %v (will retry)", err)
			}
		} else {
			failures = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			b.mu.Lock()
			cancels := b.stopTimersAndTypingLocked()
			b.mu.Unlock()
			for _, c := range cancels {
				c()
			}
			return
		case <-timer.C:
		case <-b.kick:
			timer.Stop()
		}
	}
}

// reconcile makes the homeserver match Ratchet's Pods, bots and opt-ins. It
// returns the first error after doing as much as it can.
func (b *Bridge) reconcile(ctx context.Context) error {
	var first error
	note := func(err error) {
		if first == nil {
			first = err
		}
	}
	leaving, err := b.cleanup(ctx)
	note(err)
	pods, err := b.store.ListEnabledMatrixPods(ctx)
	if err != nil {
		note(err)
		return first
	}
	for _, mp := range pods {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := ""
		if err := b.reconcilePod(ctx, mp, leaving); err != nil {
			msg = sanitizeError(err)
			if !errors.Is(err, errNoLink) && !errors.Is(err, errEncrypted) {
				note(fmt.Errorf("pod %s: %w", mp.PodID, err))
			}
		}
		if err := b.store.SetMatrixPodError(ctx, mp.PodID, msg); err != nil {
			note(err)
		}
	}
	return first
}

// cleanup leaves rooms whose bot, Pod or link is gone. It returns the bots and
// Pods it could not finish, which must not get new rooms yet: the old ones
// still hold their aliases.
func (b *Bridge) cleanup(ctx context.Context) (map[string]bool, error) {
	rows, err := b.store.ListMatrixCleanup(ctx)
	if err != nil {
		return nil, err
	}
	var first error
	pending := map[string]bool{}
	for _, c := range rows {
		if err := b.leaveRoom(ctx, c); err != nil {
			pending[c.RefID] = true
			if first == nil {
				first = fmt.Errorf("leave room %s: %w", c.RoomID, err)
			}
			continue
		}
		if err := b.store.DeleteMatrixCleanup(ctx, c.RoomID); err != nil {
			pending[c.RefID] = true
		}
	}
	return pending, first
}

func (b *Bridge) leaveRoom(ctx context.Context, c model.MatrixCleanup) error {
	as := b.botID()
	if c.Kind == model.MatrixCleanupBot {
		as = b.ghostID(c.RefID)
	}
	var steps []func() error
	if c.Kind == model.MatrixCleanupBot {
		steps = append(steps, func() error {
			return b.client.SendMessage(ctx, c.RoomID, as, "ratchet-goodbye", notice("This room is no longer connected to Ratchet."))
		})
	}
	if c.Kind != model.MatrixCleanupDM {
		steps = append(steps, func() error {
			alias := "#" + b.aliasLocalpart(c.Kind, c.RefID) + ":" + b.cfg.MatrixServerName
			err := b.client.DeleteAlias(ctx, as, alias)
			if isStatus(err, http.StatusForbidden) && as != b.botID() {
				err = b.client.DeleteAlias(ctx, b.botID(), alias)
			}
			return err
		})
	}
	if c.MXID != "" {
		reason := "Removed from Ratchet"
		if c.Kind == model.MatrixCleanupDM {
			reason = "Link cancelled"
		}
		steps = append(steps, func() error {
			return b.client.Kick(ctx, c.RoomID, as, c.MXID, reason)
		})
	}
	steps = append(steps, func() error { return b.client.Leave(ctx, c.RoomID, as) })
	for _, step := range steps {
		// A step that was already done, or can no longer be, is finished.
		if err := step(); err != nil && !isStatus(err, http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound) {
			return err
		}
	}
	return nil
}

func (b *Bridge) ensureUser(ctx context.Context, localpart string) error {
	b.mu.Lock()
	known := b.registered[localpart]
	b.mu.Unlock()
	if known {
		return nil
	}
	if err := b.client.Register(ctx, localpart); err != nil {
		return fmt.Errorf("register %s: %w", localpart, err)
	}
	b.mu.Lock()
	b.registered[localpart] = true
	b.mu.Unlock()
	return nil
}

func displayName(display, name string) string {
	if d := strings.TrimSpace(display); d != "" {
		return d
	}
	return name
}

func (b *Bridge) reconcilePod(ctx context.Context, mp model.MatrixPod, leaving map[string]bool) error {
	pod, err := b.store.GetPod(ctx, mp.PodID)
	if err != nil {
		return ignoreNotFound(err)
	}
	if pod.Encrypted {
		return b.store.SetMatrixPodEnabled(ctx, pod.ID, false)
	}
	link, err := b.store.GetMatrixLink(ctx, pod.OwnerUserID)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return err
	}
	allowed := false
	if err == nil {
		if allowed, err = b.ownerActive(ctx, pod); err != nil {
			return err
		}
	}
	if !allowed {
		if err := b.idleRooms(ctx, pod.ID); err != nil {
			return err
		}
		return errNoLink
	}
	if leaving[pod.ID] {
		return errLeavingPod
	}
	b.mu.Lock()
	reinvite := b.reinvite[pod.ID]
	b.mu.Unlock()

	if err := b.ensureUser(ctx, b.cfg.MatrixPrefix); err != nil {
		return err
	}
	space, err := b.reconcileSpace(ctx, mp, pod, link.MXID, reinvite)
	if err != nil {
		return fmt.Errorf("Space: %w", err)
	}

	bots, err := b.store.ListBotsByPod(ctx, pod.ID)
	if err != nil {
		return err
	}
	var first error
	for _, bot := range bots {
		if bot.IsTask() {
			continue
		}
		if leaving[bot.ID] {
			err = errLeavingBot
		} else {
			err = b.reconcileBot(ctx, pod, bot, space, link.MXID, reinvite)
		}
		if err != nil {
			if first == nil {
				first = fmt.Errorf("bot %s: %w", bot.Name, err)
			}
			var ae *APIError
			if !errors.As(err, &ae) && !errors.Is(err, errEncrypted) {
				return first // connection trouble: the rest would fail too
			}
		}
	}
	if first == nil && reinvite {
		b.mu.Lock()
		delete(b.reinvite, pod.ID)
		b.mu.Unlock()
	}
	return first
}

func (b *Bridge) idleRooms(ctx context.Context, podID string) error {
	rooms, err := b.store.ListMatrixRooms(ctx, podID)
	if err != nil {
		return err
	}
	for _, r := range rooms {
		if _, err := b.store.SetMatrixRoomState(ctx, r.BotID, model.MatrixRoomActive, model.MatrixRoomIdle); err != nil {
			return err
		}
	}
	return nil
}

// kickOldMember removes oldMXID from roomID before a new account is invited or
// trusted with the room. A 400/403/404 response is treated as done only after
// confirming via room membership state that oldMXID is no longer joined or
// invited.
func (b *Bridge) kickOldMember(ctx context.Context, roomID, asUser, oldMXID string) error {
	if oldMXID == "" {
		return nil
	}
	err := b.client.Kick(ctx, roomID, asUser, oldMXID, "Another account was linked")
	if err == nil {
		return nil
	}
	if isStatus(err, http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound) {
		membership, merr := b.client.Membership(ctx, roomID, asUser, oldMXID)
		if merr == nil && (membership == "" || membership == "leave" || membership == "ban") {
			return nil
		}
	}
	return fmt.Errorf("%w: %w", errKickOldAccount, err)
}

func (b *Bridge) reconcileSpace(ctx context.Context, mp model.MatrixPod, pod model.Pod, mxid string, reinvite bool) (string, error) {
	name := displayName(pod.DisplayName, pod.Slug)
	if mp.SpaceRoomID == "" {
		id, err := b.client.CreateRoom(ctx, b.botID(), b.cfg.MatrixServerName, createRoomOptions{
			Name: name, Topic: "Bots in a Ratchet Pod", Alias: b.aliasLocalpart(model.MatrixCleanupPod, pod.ID), Invite: mxid, Space: true,
		})
		if err != nil {
			return "", err
		}
		if err := b.store.SetMatrixPodSpace(ctx, pod.ID, id, mxid); err != nil {
			return "", err
		}
		return id, b.store.SetMatrixPodSynced(ctx, pod.ID, name)
	}
	id := mp.SpaceRoomID
	if mp.MXID != mxid {
		if mp.MXID != "" {
			if err := b.kickOldMember(ctx, id, b.botID(), mp.MXID); err != nil {
				return "", err
			}
			// Mark the old account removed before inviting the new one, without
			// recording the new account as settled yet.
			if err := b.store.SetMatrixPodSpace(ctx, pod.ID, id, ""); err != nil {
				return "", err
			}
		}
		if err := b.client.EnsureInvited(ctx, id, b.botID(), mxid); err != nil {
			return "", err
		}
		if err := b.store.SetMatrixPodSpace(ctx, pod.ID, id, mxid); err != nil {
			return "", err
		}
	} else if reinvite {
		if err := b.client.EnsureInvited(ctx, id, b.botID(), mxid); err != nil {
			return "", err
		}
	}
	if mp.SyncedName != name {
		if err := b.client.SetState(ctx, id, b.botID(), "m.room.name", "", map[string]string{"name": name}); err != nil {
			return "", err
		}
		return id, b.store.SetMatrixPodSynced(ctx, pod.ID, name)
	}
	return id, nil
}

func (b *Bridge) reconcileBot(ctx context.Context, pod model.Pod, bot model.Bot, space, mxid string, reinvite bool) error {
	ghost := b.ghostID(bot.ID)
	name := displayName(bot.DisplayName, bot.Name)
	room, err := b.store.GetMatrixRoom(ctx, bot.ID)
	if errors.Is(err, model.ErrNotFound) {
		if bot.Archived {
			return nil
		}
		if room, err = b.createBotRoom(ctx, pod, bot, name, space, mxid); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if room.State == model.MatrixRoomUnusable {
		return errEncrypted
	}
	if bot.Archived {
		changed, err := b.store.SetMatrixRoomState(ctx, bot.ID, model.MatrixRoomActive, model.MatrixRoomIdle)
		if changed {
			b.noticeLater(room, "This bot was archived in Ratchet, so messages here no longer reach it.")
		}
		return err
	}

	if room.MXID != mxid {
		if room.State == model.MatrixRoomActive {
			if _, err := b.store.SetMatrixRoomState(ctx, bot.ID, model.MatrixRoomActive, model.MatrixRoomIdle); err != nil {
				return err
			}
			room.State = model.MatrixRoomIdle
		}
		if room.MXID != "" {
			if err := b.kickOldMember(ctx, room.RoomID, ghost, room.MXID); err != nil {
				_ = b.store.SetMatrixRoomError(ctx, bot.ID, sanitizeError(err))
				return err
			}
			if err := b.store.SetMatrixRoomMXID(ctx, bot.ID, ""); err != nil {
				return err
			}
			room.MXID = ""
		}
		if err := b.client.EnsureInvited(ctx, room.RoomID, ghost, mxid); err != nil {
			_ = b.store.SetMatrixRoomError(ctx, bot.ID, sanitizeError(err))
			return err
		}
		if err := b.store.SetMatrixRoomMXID(ctx, bot.ID, mxid); err != nil {
			return err
		}
		room.MXID = mxid
		if room.State == model.MatrixRoomLeft {
			if _, err := b.store.SetMatrixRoomState(ctx, bot.ID, model.MatrixRoomLeft, model.MatrixRoomIdle); err != nil {
				return err
			}
			room.State = model.MatrixRoomIdle
		}
	} else if reinvite {
		if _, err := b.store.SetMatrixRoomState(ctx, bot.ID, model.MatrixRoomLeft, model.MatrixRoomIdle); err != nil {
			return err
		}
		if room.State == model.MatrixRoomLeft {
			room.State = model.MatrixRoomIdle
		}
	}

	avatar := avatarStyle(bot)
	if room.SyncedName != name || room.SyncedAvatar != avatar {
		if err := b.syncProfile(ctx, room, bot, name, avatar, space); err != nil {
			return err
		}
	}
	if room.State == model.MatrixRoomIdle {
		// They may have left while bridging was off.
		if err := b.client.EnsureInvited(ctx, room.RoomID, ghost, mxid); err != nil {
			return err
		}
		resumed, err := b.store.ResumeMatrixRoom(ctx, bot.ID, time.Now())
		if err != nil {
			return err
		}
		if resumed {
			b.wakeNow(bot.ID)
		}
	}
	return nil
}

func (b *Bridge) createBotRoom(ctx context.Context, pod model.Pod, bot model.Bot, name, space, mxid string) (model.MatrixRoom, error) {
	ghost := b.ghostID(bot.ID)
	if err := b.ensureUser(ctx, b.cfg.MatrixPrefix+"_"+bot.ID); err != nil {
		return model.MatrixRoom{}, err
	}
	// Before the invitation goes out, so it shows a name rather than an ID.
	if err := b.client.SetDisplayName(ctx, ghost, name); err != nil {
		return model.MatrixRoom{}, err
	}
	id, err := b.client.CreateRoom(ctx, ghost, b.cfg.MatrixServerName, createRoomOptions{
		Name: name, Topic: "Ratchet bot in " + displayName(pod.DisplayName, pod.Slug),
		Alias: b.aliasLocalpart(model.MatrixCleanupBot, bot.ID), Invite: mxid, Direct: true,
		State: []stateEvent{{Type: "m.space.parent", StateKey: space, Content: map[string]any{"via": []string{b.cfg.MatrixServerName}, "canonical": true}}},
	})
	if err != nil {
		return model.MatrixRoom{}, err
	}
	encrypted, err := b.client.IsEncrypted(ctx, id, ghost)
	if err != nil {
		return model.MatrixRoom{}, err
	}
	room := model.MatrixRoom{BotID: bot.ID, RoomID: id, MXID: mxid, State: model.MatrixRoomIdle}
	if encrypted {
		room.State = model.MatrixRoomUnusable
	}
	return room, b.store.CreateMatrixRoom(ctx, room)
}

// syncProfile sends a bot's name and avatar, and lists its room in the Space.
func (b *Bridge) syncProfile(ctx context.Context, room model.MatrixRoom, bot model.Bot, name, avatar, space string) error {
	ghost := b.ghostID(bot.ID)
	if room.SyncedName != name {
		if err := b.client.SetState(ctx, space, b.botID(), "m.space.child", room.RoomID, map[string]any{"via": []string{b.cfg.MatrixServerName}}); err != nil {
			return err
		}
		if err := b.client.SetDisplayName(ctx, ghost, name); err != nil {
			return err
		}
		if err := b.client.SetState(ctx, room.RoomID, ghost, "m.room.name", "", map[string]string{"name": name}); err != nil {
			return err
		}
	}
	if room.SyncedAvatar != avatar {
		mxc, err := b.uploadAvatar(ctx, avatar)
		if err != nil {
			return fmt.Errorf("avatar: %w", err)
		}
		if err := b.client.SetAvatar(ctx, ghost, mxc); err != nil {
			return fmt.Errorf("avatar: %w", err)
		}
	}
	return b.store.SetMatrixRoomSynced(ctx, bot.ID, name, avatar)
}
