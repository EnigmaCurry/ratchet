package matrix

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"
)

const (
	linkCodeTTL     = 10 * time.Minute
	maxLinkAttempts = 5
)

// UserError is a request the bridge refuses, with a message for the user.
type UserError struct {
	Status  int
	Message string
}

func (e *UserError) Error() string { return e.Message }

func refuse(status int, msg string) error { return &UserError{Status: status, Message: msg} }

// AccountStatus describes a user's Matrix link.
type AccountStatus struct {
	ServerName       string     `json:"server_name"`
	BridgeBot        string     `json:"bridge_bot"`
	Linked           bool       `json:"linked"`
	MXID             string     `json:"mxid,omitempty"`
	PendingMXID      string     `json:"pending_mxid,omitempty"` // a code was sent and not yet entered
	PendingExpiresAt *time.Time `json:"pending_expires_at,omitempty"`
}

// PodStatus describes a Pod's bridge.
type PodStatus struct {
	Enabled     bool   `json:"enabled"`
	Provisioned bool   `json:"provisioned"`           // rooms exist, even if switched off
	Unavailable string `json:"unavailable,omitempty"` // why it cannot be switched on
	Linked      bool   `json:"linked"`
	MXID        string `json:"mxid,omitempty"`
	Bots        int    `json:"bots"`   // bots that should have a room
	Active      int    `json:"active"` // rooms where messages flow
	Left        int    `json:"left"`   // rooms the owner left
	Error       string `json:"error,omitempty"`
}

// AccountStatus returns userID's link status.
func (b *Bridge) AccountStatus(ctx context.Context, userID string) (AccountStatus, error) {
	st := AccountStatus{ServerName: b.cfg.MatrixServerName, BridgeBot: b.botID()}
	link, err := b.store.GetMatrixLink(ctx, userID)
	if err == nil {
		st.Linked, st.MXID = true, link.MXID
		return st, nil
	}
	if !errors.Is(err, model.ErrNotFound) {
		return st, err
	}
	code, err := b.store.GetMatrixLinkCode(ctx, userID)
	if err != nil {
		return st, ignoreNotFound(err)
	}
	if time.Now().Before(code.ExpiresAt) && code.Attempts < maxLinkAttempts {
		st.PendingMXID, st.PendingExpiresAt = code.MXID, &code.ExpiresAt
	}
	return st, nil
}

// mxidLocalpartRe enforces the modern Matrix user-ID localpart character set
// (a-z, 0-9, ., _, =, -, /, +). Total MXID length is capped at 255 bytes per
// the Matrix specification.
var mxidLocalpartRe = regexp.MustCompile(`^[a-z0-9._=/+-]+$`)

const maxMXIDLen = 255

// ParseMXID validates and canonicalizes a Matrix account that may be linked: a
// person's, on the configured homeserver. Localparts are canonicalized to
// lowercase so uniqueness, rate limits, and bridge-namespace reservation are
// consistent across case variants.
func (b *Bridge) ParseMXID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "@") {
		return "", refuse(http.StatusBadRequest, "Enter a full Matrix ID, such as @you:"+b.cfg.MatrixServerName)
	}
	localRaw, server, ok := strings.Cut(trimmed[1:], ":")
	local := strings.ToLower(localRaw)
	if !ok || !mxidLocalpartRe.MatchString(local) {
		return "", refuse(http.StatusBadRequest, "Enter a full Matrix ID, such as @you:"+b.cfg.MatrixServerName)
	}
	serverName := strings.ToLower(b.cfg.MatrixServerName)
	if !strings.EqualFold(server, serverName) {
		return "", refuse(http.StatusBadRequest, "Only accounts on "+b.cfg.MatrixServerName+" can be linked")
	}
	canonical := "@" + local + ":" + serverName
	if len(canonical) > maxMXIDLen {
		return "", refuse(http.StatusBadRequest, "Matrix ID is too long")
	}
	prefix := strings.ToLower(b.cfg.MatrixPrefix)
	if local == prefix || strings.HasPrefix(local, prefix+"_") {
		return "", refuse(http.StatusBadRequest, "That account belongs to the bridge")
	}
	return canonical, nil
}

// StartLink sends a one-time code to a Matrix account that userID says is
// theirs. mxid must come from ParseMXID.
func (b *Bridge) StartLink(ctx context.Context, userID, mxid string) error {
	mxid = strings.ToLower(strings.TrimSpace(mxid))
	b.linkMu.Lock()
	defer b.linkMu.Unlock()
	if _, err := b.store.GetMatrixLink(ctx, userID); err == nil {
		return refuse(http.StatusConflict, "Unlink your current Matrix account first")
	} else if !errors.Is(err, model.ErrNotFound) {
		return err
	}
	if owner, err := b.store.MatrixIDLinkedTo(ctx, mxid); err != nil {
		return err
	} else if owner != "" {
		return refuse(http.StatusConflict, "That Matrix account can't be linked")
	}
	roomID := ""
	if old, err := b.store.GetMatrixLinkCode(ctx, userID); err == nil {
		if old.MXID == mxid {
			roomID = old.DMRoomID
		} else if err := b.store.DeleteMatrixLinkCode(ctx, userID, true); err != nil {
			return err
		}
	} else if !errors.Is(err, model.ErrNotFound) {
		return err
	}

	fail := func(err error) error {
		log.Printf("ratchet [WARN] matrix: link request: %v", err)
		return refuse(http.StatusBadGateway, "The Matrix homeserver could not send the code: "+sanitizeError(err))
	}
	if err := b.ensureUser(ctx, b.cfg.MatrixPrefix); err != nil {
		return fail(err)
	}
	if roomID != "" {
		if err := b.client.EnsureInvited(ctx, roomID, b.botID(), mxid); err != nil {
			return fail(err)
		}
	} else {
		id, err := b.client.CreateRoom(ctx, b.botID(), b.cfg.MatrixServerName, createRoomOptions{
			Name: "Ratchet", Topic: "Links your Matrix account to Ratchet", Invite: mxid, Direct: true,
		})
		if err != nil {
			return fail(err)
		}
		roomID = id
		encrypted, err := b.client.IsEncrypted(ctx, id, b.botID())
		if err == nil && encrypted {
			err = errLinkEncrypted
		}
		if err != nil {
			_ = b.store.AddMatrixCleanup(ctx, model.MatrixCleanup{RoomID: id, Kind: model.MatrixCleanupDM, RefID: userID, MXID: mxid})
			b.Kick()
			return fail(err)
		}
	}
	code, err := newLinkCode()
	if err != nil {
		return err
	}
	if err := b.store.PutMatrixLinkCode(ctx, model.MatrixLinkCode{
		UserID: userID, MXID: mxid, DMRoomID: roomID, CodeHash: hashLinkCode(code), ExpiresAt: time.Now().Add(linkCodeTTL),
	}); err != nil {
		return err
	}
	text := "Someone signed in to Ratchet at " + b.cfg.EffectiveOrigin() + " wants to link this Matrix account.\n\n" +
		"If that was you, enter this code there within 10 minutes: " + code + "\n\n" +
		"If not, ignore this message and don't share the code."
	if err := b.client.SendMessage(ctx, roomID, b.botID(), "ratchet-link-"+uuid.NewString(), messageContent{MsgType: "m.text", Body: text}); err != nil {
		return fail(err)
	}
	return nil
}

// VerifyLink completes a link with the code its owner received.
func (b *Bridge) VerifyLink(ctx context.Context, userID, code string) error {
	b.linkMu.Lock()
	defer b.linkMu.Unlock()
	pending, err := b.store.GetMatrixLinkCode(ctx, userID)
	if errors.Is(err, model.ErrNotFound) || (err == nil && !time.Now().Before(pending.ExpiresAt)) {
		return refuse(http.StatusGone, "That code has expired. Request a new one")
	}
	if err != nil {
		return err
	}
	if ok, err := b.store.CountMatrixLinkAttempt(ctx, userID, maxLinkAttempts); err != nil {
		return err
	} else if !ok {
		return refuse(http.StatusTooManyRequests, "Too many wrong codes. Request a new one")
	}
	if subtle.ConstantTimeCompare([]byte(hashLinkCode(code)), []byte(pending.CodeHash)) != 1 {
		return refuse(http.StatusForbidden, "That code is not correct")
	}
	mxid := strings.ToLower(strings.TrimSpace(pending.MXID))
	if err := b.store.CompleteMatrixLink(ctx, model.MatrixLink{UserID: userID, MXID: mxid, DMRoomID: pending.DMRoomID, VerifiedAt: time.Now()}); err != nil {
		if owner, oerr := b.store.MatrixIDLinkedTo(ctx, mxid); oerr == nil && owner != "" {
			return refuse(http.StatusConflict, "That Matrix account can't be linked")
		}
		return err
	}
	b.spawn(noticeTimeout, func(ctx context.Context) {
		_ = b.client.SendMessage(ctx, pending.DMRoomID, b.botID(), "ratchet-linked-"+uuid.NewString(),
			notice("Linked. Turn on \"Bridge to Matrix\" in a Pod's settings to chat with its bots here."))
	})
	b.Kick()
	return nil
}

// Unlink removes userID's Matrix account, or cancels a pending request, and
// stops bridging all their Pods.
func (b *Bridge) Unlink(ctx context.Context, userID string) error {
	b.linkMu.Lock()
	defer b.linkMu.Unlock()
	if err := b.store.DeleteMatrixLinkCode(ctx, userID, true); err != nil {
		return err
	}
	if err := b.store.DeleteMatrixLink(ctx, userID); err != nil {
		return err
	}
	b.stopTypingForUser(ctx, userID)
	b.Kick()
	return nil
}

func newLinkCode() (string, error) {
	raw := make([]byte, 5)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	s := base32.StdEncoding.EncodeToString(raw)
	return s[:4] + "-" + s[4:], nil
}

func hashLinkCode(code string) string {
	code = strings.Map(func(r rune) rune {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, strings.ToUpper(code))
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// PodStatus returns a Pod's bridge status.
func (b *Bridge) PodStatus(ctx context.Context, pod model.Pod) (PodStatus, error) {
	mp, err := b.store.GetMatrixPod(ctx, pod.ID)
	if err != nil {
		return PodStatus{}, err
	}
	st := PodStatus{Enabled: mp.Enabled, Error: mp.LastError}
	if pod.Encrypted {
		st.Unavailable = "Encrypted Pods can't be bridged: their messages would be stored in plain text on the homeserver."
		return st, nil
	}
	link, err := b.store.GetMatrixLink(ctx, pod.OwnerUserID)
	if err == nil {
		st.Linked, st.MXID = true, link.MXID
	} else if !errors.Is(err, model.ErrNotFound) {
		return st, err
	}
	bots, err := b.store.ListBotsByPod(ctx, pod.ID)
	if err != nil {
		return st, err
	}
	for _, bot := range bots {
		if !bot.IsTask() && !bot.Archived {
			st.Bots++
		}
	}
	rooms, err := b.store.ListMatrixRooms(ctx, pod.ID)
	if err != nil {
		return st, err
	}
	st.Provisioned = mp.SpaceRoomID != "" || len(rooms) > 0
	for _, r := range rooms {
		switch r.State {
		case model.MatrixRoomActive:
			st.Active++
		case model.MatrixRoomLeft:
			st.Left++
		}
		if st.Error == "" && mp.Enabled {
			st.Error = r.LastError
		}
	}
	return st, nil
}

// SetPodEnabled opts a Pod in or out. Opting out takes effect before it
// returns; rooms are created in the background.
func (b *Bridge) SetPodEnabled(ctx context.Context, pod model.Pod, enabled bool) error {
	if enabled {
		if pod.Encrypted {
			return refuse(http.StatusConflict, "Encrypted Pods can't be bridged to Matrix")
		}
		if _, err := b.store.GetMatrixLink(ctx, pod.OwnerUserID); errors.Is(err, model.ErrNotFound) {
			return refuse(http.StatusConflict, "Link your Matrix account first")
		} else if err != nil {
			return err
		}
	}
	if err := b.store.SetMatrixPodEnabled(ctx, pod.ID, enabled); err != nil {
		return err
	}
	if !enabled {
		b.stopTypingForPod(pod.ID)
	}
	b.Kick()
	return nil
}

// Reinvite sends new invitations to rooms the owner left.
func (b *Bridge) Reinvite(podID string) {
	b.mu.Lock()
	b.reinvite[podID] = true
	b.mu.Unlock()
	b.Kick()
}

// RemovePod disconnects a Pod and leaves its rooms.
func (b *Bridge) RemovePod(ctx context.Context, podID string) error {
	if err := b.store.RemoveMatrixPod(ctx, podID); err != nil {
		return err
	}
	b.stopTypingForPod(podID)
	b.Kick()
	return nil
}

// OnUserDisabled stops bridging for a newly disabled user immediately and
// wakes the reconciler.
func (b *Bridge) OnUserDisabled(ctx context.Context, userID string) {
	b.stopTypingForUser(ctx, userID)
	b.Kick()
}

// OnPodDeleted clears active typing indicators for a deleted Pod and wakes
// the reconciler to process queued room cleanups immediately.
func (b *Bridge) OnPodDeleted(podID string) {
	b.stopTypingForPod(podID)
	b.Kick()
}

// OnBotArchived notifies a newly archived bot's Matrix room if the Pod bridge
// is enabled and the owner is active and still linked to that room.
func (b *Bridge) OnBotArchived(ctx context.Context, botID string) {
	b.stopTyping(botID)
	room, err := b.store.GetMatrixRoom(ctx, botID)
	if err != nil || room.RoomID == "" || room.MXID == "" || room.State == model.MatrixRoomUnusable {
		b.Kick()
		return
	}
	bot, err := b.store.GetBot(ctx, botID)
	if err != nil || bot.IsTask() {
		b.Kick()
		return
	}
	pod, err := b.store.GetPod(ctx, bot.PodID)
	if err != nil || pod.Encrypted || pod.OwnerUserID == "" {
		b.Kick()
		return
	}
	mp, err := b.store.GetMatrixPod(ctx, pod.ID)
	if err != nil || !mp.Enabled {
		b.Kick()
		return
	}
	link, err := b.store.GetMatrixLink(ctx, pod.OwnerUserID)
	if err != nil || link.MXID != room.MXID {
		b.Kick()
		return
	}
	if active, err := b.ownerActive(ctx, pod); err == nil && active {
		b.noticeLater(room, "This bot was archived in Ratchet, so messages here no longer reach it.")
	}
	b.Kick()
}
