package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Databases from before the bridge gain the message origin on open.
func TestMessageOriginMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ratchet.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "web"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, Role: "user", EventType: model.EventUserMessage, Content: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `ALTER TABLE messages DROP COLUMN origin`); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, Role: "user", EventType: model.EventUserMessage, Content: "new", Origin: model.MessageOriginMatrix}); err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListMessages(ctx, bot.ID, 0, 10)
	if err != nil || len(msgs) != 2 || msgs[0].Origin != "" || msgs[1].Origin != model.MessageOriginMatrix {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
}

func TestMatrixRoomImmediateIdleTriggersAndResumeGuards(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	u1, err := st.EnsureUser(ctx, "u1", "alice", model.UserRoleUser)
	if err != nil {
		t.Fatal(err)
	}
	u2, err := st.EnsureUser(ctx, "u2", "bob", model.UserRoleUser)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "web", OwnerUserID: u1.ID})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteMatrixLink(ctx, model.MatrixLink{UserID: u1.ID, MXID: "@alice:example.com", VerifiedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMatrixPodEnabled(ctx, pod.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateMatrixRoom(ctx, model.MatrixRoom{BotID: bot.ID, RoomID: "!r1:example.com", MXID: "@alice:example.com", State: model.MatrixRoomIdle}); err != nil {
		t.Fatal(err)
	}
	activate := func(t *testing.T) {
		t.Helper()
		ok, err := st.ResumeMatrixRoom(ctx, bot.ID, time.Now())
		if err != nil || !ok {
			t.Fatalf("ResumeMatrixRoom = (%v, %v), want (true, nil)", ok, err)
		}
	}
	roomState := func() string {
		r, err := st.GetMatrixRoom(ctx, bot.ID)
		if err != nil {
			t.Fatal(err)
		}
		return r.State
	}

	// 1. Disabling owner immediately idles room and blocks ResumeMatrixRoom.
	activate(t)
	u1.Disabled = true
	if _, err := st.UpdateUserAdmin(ctx, u1); err != nil {
		t.Fatal(err)
	}
	if got := roomState(); got != model.MatrixRoomIdle {
		t.Fatalf("after user disable: state = %q, want idle", got)
	}
	if ok, err := st.ResumeMatrixRoom(ctx, bot.ID, time.Now()); err != nil || ok {
		t.Fatalf("ResumeMatrixRoom for disabled owner = (%v, %v), want (false, nil)", ok, err)
	}
	u1.Disabled = false
	if _, err := st.UpdateUserAdmin(ctx, u1); err != nil {
		t.Fatal(err)
	}

	// 2. Archiving bot immediately idles room and blocks ResumeMatrixRoom.
	activate(t)
	bot.Archived = true
	if _, err := st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	if got := roomState(); got != model.MatrixRoomIdle {
		t.Fatalf("after bot archive: state = %q, want idle", got)
	}
	if ok, err := st.ResumeMatrixRoom(ctx, bot.ID, time.Now()); err != nil || ok {
		t.Fatalf("ResumeMatrixRoom for archived bot = (%v, %v), want (false, nil)", ok, err)
	}
	bot.Archived = false
	if _, err := st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}

	// 3. Changing Pod ownership immediately idles room and blocks ResumeMatrixRoom
	// until the room's MXID matches the new owner's linked account.
	activate(t)
	if _, err := st.db.ExecContext(ctx, `UPDATE pods SET owner_user_id = ? WHERE id = ?`, u2.ID, pod.ID); err != nil {
		t.Fatal(err)
	}
	if got := roomState(); got != model.MatrixRoomIdle {
		t.Fatalf("after pod ownership change: state = %q, want idle", got)
	}
	if ok, err := st.ResumeMatrixRoom(ctx, bot.ID, time.Now()); err != nil || ok {
		t.Fatalf("ResumeMatrixRoom after ownership change = (%v, %v), want (false, nil)", ok, err)
	}
}
