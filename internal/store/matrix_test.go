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

// TestMatrixMXIDMigrationAndLowerUniqueIndex simulates upgrading a database
// created at 6fabfc6 (without idx_matrix_links_mxid_lower) containing
// mixed-case MXIDs across all Matrix tables and colliding case-variant links.
func TestMatrixMXIDMigrationAndLowerUniqueIndex(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade-6fabfc6.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	u1, err := st.EnsureUser(ctx, "u1", "alice1", model.UserRoleUser)
	if err != nil {
		t.Fatal(err)
	}
	u2, err := st.EnsureUser(ctx, "u2", "alice2", model.UserRoleUser)
	if err != nil {
		t.Fatal(err)
	}
	u3, err := st.EnsureUser(ctx, "u3", "bob", model.UserRoleUser)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := st.CreatePod(ctx, model.Pod{Slug: "web1", OwnerUserID: u1.ID})
	if err != nil {
		t.Fatal(err)
	}
	b1, err := st.CreateBot(ctx, model.Bot{PodID: p1.ID, Name: "bot1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := st.CreatePod(ctx, model.Pod{Slug: "web2", OwnerUserID: u2.ID})
	if err != nil {
		t.Fatal(err)
	}
	b2, err := st.CreateBot(ctx, model.Bot{PodID: p2.ID, Name: "bot2", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate 6fabfc6 schema by dropping the new lowercased unique index and
	// inserting raw mixed-case + colliding rows directly.
	if _, err := st.db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_matrix_links_mxid_lower`); err != nil {
		t.Fatal(err)
	}
	older := toNanos(time.Now().Add(-2 * time.Hour))
	newer := toNanos(time.Now().Add(-1 * time.Hour))
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO matrix_links (user_id, mxid, dm_room_id, verified_at) VALUES (?, ?, ?, ?)`, []any{u1.ID, "@Alice:Example.COM", "!dm1:example.com", older}},
		{`INSERT INTO matrix_links (user_id, mxid, dm_room_id, verified_at) VALUES (?, ?, ?, ?)`, []any{u2.ID, "@alice:example.com", "!dm2:example.com", newer}},
		{`INSERT INTO matrix_link_codes (user_id, mxid, dm_room_id, code_hash, attempts, expires_at) VALUES (?, ?, ?, ?, 0, ?)`, []any{u3.ID, "@Bob:Example.COM", "!dm3:example.com", "hash", toNanos(time.Now().Add(time.Hour))}},
		{`INSERT INTO matrix_pods (pod_id, enabled, space_room_id, mxid) VALUES (?, 1, ?, ?)`, []any{p1.ID, "!sp1:example.com", "@Alice:Example.COM"}},
		{`INSERT INTO matrix_pods (pod_id, enabled, space_room_id, mxid) VALUES (?, 1, ?, ?)`, []any{p2.ID, "!sp2:example.com", "@alice:example.com"}},
		{`INSERT INTO matrix_rooms (bot_id, room_id, mxid, state) VALUES (?, ?, ?, 'active')`, []any{b1.ID, "!r1:example.com", "@Alice:Example.COM"}},
		{`INSERT INTO matrix_rooms (bot_id, room_id, mxid, state) VALUES (?, ?, ?, 'active')`, []any{b2.ID, "!r2:example.com", "@alice:example.com"}},
		{`INSERT INTO matrix_cleanup (room_id, kind, ref_id, mxid) VALUES (?, 'dm', ?, ?)`, []any{"!old-dm:example.com", "old-user", "@OldUser:Example.COM"}},
	} {
		if _, err := st.db.ExecContext(ctx, stmt.q, stmt.args...); err != nil {
			t.Fatalf("seed %s: %v", stmt.q, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open (upgrade) and also re-open a second time to verify idempotency.
	for attempt := 1; attempt <= 2; attempt++ {
		st, err = Open(dbPath)
		if err != nil {
			t.Fatalf("open attempt %d: %v", attempt, err)
		}

		// 1. Oldest verified link (u1) kept and lowercased; its Pod/room stay active.
		l1, err := st.GetMatrixLink(ctx, u1.ID)
		if err != nil {
			t.Fatalf("attempt %d: u1 link: %v", attempt, err)
		}
		if l1.MXID != "@alice:example.com" {
			t.Fatalf("attempt %d: u1 link MXID = %q, want @alice:example.com", attempt, l1.MXID)
		}
		mp1, _ := st.GetMatrixPod(ctx, p1.ID)
		if !mp1.Enabled || mp1.MXID != "@alice:example.com" {
			t.Fatalf("attempt %d: p1 = %+v", attempt, mp1)
		}
		r1, _ := st.GetMatrixRoom(ctx, b1.ID)
		if r1.State != model.MatrixRoomActive || r1.MXID != "@alice:example.com" {
			t.Fatalf("attempt %d: r1 = %+v", attempt, r1)
		}

		// 2. Colliding newer link (u2) removed; its Pod disabled, room idled,
		// DM queued for cleanup; Pod ownership NEVER handed to u1.
		if _, err := st.GetMatrixLink(ctx, u2.ID); err != ErrNotFound {
			t.Fatalf("attempt %d: expected colliding u2 link removed (ErrNotFound), got %v", attempt, err)
		}
		mp2, _ := st.GetMatrixPod(ctx, p2.ID)
		if mp2.Enabled {
			t.Fatalf("attempt %d: losing u2 pod must be disabled: %+v", attempt, mp2)
		}
		r2, _ := st.GetMatrixRoom(ctx, b2.ID)
		if r2.State != model.MatrixRoomIdle {
			t.Fatalf("attempt %d: losing u2 room state = %q, want idle", attempt, r2.State)
		}
		gotP2, _ := st.GetPod(ctx, p2.ID)
		if gotP2.OwnerUserID != u2.ID {
			t.Fatalf("attempt %d: losing pod owner changed to %q", attempt, gotP2.OwnerUserID)
		}

		// 3. Pending link code & cleanup rows lowercased (and u2's DM queued).
		code, err := st.GetMatrixLinkCode(ctx, u3.ID)
		if err != nil || code.MXID != "@bob:example.com" {
			t.Fatalf("attempt %d: u3 pending code = %+v, %v", attempt, code, err)
		}
		cleanups, err := st.ListMatrixCleanup(ctx)
		if err != nil {
			t.Fatal(err)
		}
		seenCleanup := map[string]string{}
		for _, c := range cleanups {
			seenCleanup[c.RoomID] = c.MXID
		}
		if seenCleanup["!old-dm:example.com"] != "@olduser:example.com" {
			t.Fatalf("attempt %d: cleanup mxid not lowercased: %+v", attempt, seenCleanup)
		}
		if seenCleanup["!dm2:example.com"] != "@alice:example.com" {
			t.Fatalf("attempt %d: losing link DM not queued for cleanup: %+v", attempt, seenCleanup)
		}

		// 4. Schema-level UNIQUE index on LOWER(mxid) blocks mixed-case duplicates
		// both via CompleteMatrixLink and via raw SQL.
		if err := st.CompleteMatrixLink(ctx, model.MatrixLink{UserID: u2.ID, MXID: "@ALICE:example.com", VerifiedAt: time.Now()}); err == nil {
			t.Fatalf("attempt %d: CompleteMatrixLink allowed duplicate case variant", attempt)
		}
		if _, err := st.db.ExecContext(ctx, `INSERT INTO matrix_links (user_id, mxid, dm_room_id, verified_at) VALUES (?, ?, '', 1)`, u2.ID, "@ALICE:EXAMPLE.COM"); err == nil {
			t.Fatalf("attempt %d: raw SQL INSERT bypassed idx_matrix_links_mxid_lower", attempt)
		}

		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
