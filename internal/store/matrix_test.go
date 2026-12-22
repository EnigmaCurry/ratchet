package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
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

type schemaSnapshot struct {
	tables   map[string]map[string]string // table -> colName -> "type|notnull|dflt|pk"
	indexes  map[string]string            // index name -> normalized SQL
	triggers map[string]string            // trigger name -> normalized SQL
}

func snapshotSQLiteSchema(t *testing.T, db *sql.DB) schemaSnapshot {
	t.Helper()
	snap := schemaSnapshot{
		tables:   map[string]map[string]string{},
		indexes:  map[string]string{},
		triggers: map[string]string{},
	}
	rows, err := db.Query(`SELECT type, name, COALESCE(sql, '') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	defer rows.Close()
	var tableNames []string
	for rows.Next() {
		var typ, name, def string
		if err := rows.Scan(&typ, &name, &def); err != nil {
			t.Fatal(err)
		}
		norm := strings.Join(strings.Fields(def), " ")
		switch typ {
		case "table":
			tableNames = append(tableNames, name)
		case "index":
			if def != "" { // skip autoindexes; explicit indexes only
				snap.indexes[name] = norm
			}
		case "trigger":
			snap.triggers[name] = norm
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range tableNames {
		cols := map[string]string{}
		crows, err := db.Query(fmt.Sprintf(`PRAGMA table_info("%s")`, tbl))
		if err != nil {
			t.Fatalf("PRAGMA table_info(%s): %v", tbl, err)
		}
		for crows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt sql.NullString
			if err := crows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				crows.Close()
				t.Fatal(err)
			}
			cols[name] = fmt.Sprintf("%s|%d|%s|%d", strings.ToUpper(ctype), notnull, dflt.String, pk)
		}
		crows.Close()
		snap.tables[tbl] = cols
	}
	return snap
}

func assertSchemaEqual(t *testing.T, label string, got, want schemaSnapshot) {
	t.Helper()
	keysOf := func(m map[string]map[string]string) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	if !reflect.DeepEqual(keysOf(got.tables), keysOf(want.tables)) {
		t.Fatalf("%s: tables mismatch\n got: %v\nwant: %v", label, keysOf(got.tables), keysOf(want.tables))
	}
	for tbl, wantCols := range want.tables {
		if !reflect.DeepEqual(got.tables[tbl], wantCols) {
			t.Fatalf("%s: table %q columns mismatch\n got: %#v\nwant: %#v", label, tbl, got.tables[tbl], wantCols)
		}
	}
	if !reflect.DeepEqual(got.indexes, want.indexes) {
		t.Fatalf("%s: indexes mismatch\n got: %#v\nwant: %#v", label, got.indexes, want.indexes)
	}
	if !reflect.DeepEqual(got.triggers, want.triggers) {
		t.Fatalf("%s: triggers mismatch\n got: %#v\nwant: %#v", label, got.triggers, want.triggers)
	}
}

// TestDBUpgradeFromMasterAndMatrixReachIdenticalSchema verifies that upgrading
// a database from master (e415504, no matrix tables/triggers/messages.origin)
// and upgrading a database from matrix (0441679, no LLM tables/columns or
// task_requester_* columns) both converge to the exact same schema as a fresh
// database while preserving existing data.
func TestDBUpgradeFromMasterAndMatrixReachIdenticalSchema(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// 1. Fresh reference schema.
	freshPath := filepath.Join(dir, "fresh.db")
	fresh, err := Open(freshPath)
	if err != nil {
		t.Fatal(err)
	}
	wantSnap := snapshotSQLiteSchema(t, fresh.db)
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Build a master (e415504) DB: strip all Matrix tables, triggers,
	//    indexes, and messages.origin; seed master LLM + task_requester data.
	masterPath := filepath.Join(dir, "master-e415504.db")
	masterDB, err := Open(masterPath)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := masterDB.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin, AllowPrivateLLMEndpoints: true})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := masterDB.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "Local", BaseURL: "http://127.0.0.1:8000/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	lm, err := masterDB.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "m1", DisplayName: "M1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := masterDB.SetUserDefaultLLMModel(ctx, admin.ID, lm.ID); err != nil {
		t.Fatal(err)
	}
	podM, err := masterDB.CreatePod(ctx, model.Pod{Slug: "mpod", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	botM, err := masterDB.CreateBot(ctx, model.Bot{PodID: podM.ID, Name: "mbot", LLMModelID: lm.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := masterDB.AppendMessage(ctx, model.Message{BotID: botM.ID, Role: "user", EventType: model.EventUserMessage, Content: "master msg"}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`PRAGMA foreign_keys = OFF`,
		`DROP TRIGGER IF EXISTS matrix_rooms_ad`,
		`DROP TRIGGER IF EXISTS matrix_pods_ad`,
		`DROP TRIGGER IF EXISTS users_disabled_matrix_au`,
		`DROP TRIGGER IF EXISTS pods_owner_matrix_au`,
		`DROP TRIGGER IF EXISTS bots_archived_matrix_au`,
		`DROP TRIGGER IF EXISTS messages_ai`,
		`DROP TRIGGER IF EXISTS messages_ad`,
		`DROP TRIGGER IF EXISTS messages_au`,
		`DROP INDEX IF EXISTS idx_matrix_links_mxid_lower`,
		`DROP INDEX IF EXISTS idx_matrix_seen_events_seen`,
		`DROP INDEX IF EXISTS idx_matrix_transactions_seen`,
		`DROP TABLE IF EXISTS matrix_links`,
		`DROP TABLE IF EXISTS matrix_link_codes`,
		`DROP TABLE IF EXISTS matrix_pods`,
		`DROP TABLE IF EXISTS matrix_rooms`,
		`DROP TABLE IF EXISTS matrix_cleanup`,
		`DROP TABLE IF EXISTS matrix_seen_events`,
		`DROP TABLE IF EXISTS matrix_transactions`,
		`ALTER TABLE messages DROP COLUMN origin`,
	} {
		if _, err := masterDB.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("downgrade master DB (%s): %v", stmt, err)
		}
	}
	if err := masterDB.Close(); err != nil {
		t.Fatal(err)
	}

	// 3. Build a matrix (0441679) DB: strip all LLM tables/indexes and the
	//    columns added on master since 20a4bf6; seed Matrix data.
	matrixPath := filepath.Join(dir, "matrix-0441679.db")
	matrixDB, err := Open(matrixPath)
	if err != nil {
		t.Fatal(err)
	}
	uMat, err := matrixDB.CreateUser(ctx, model.User{ID: "u-mat", Username: "mat", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	podX, err := matrixDB.CreatePod(ctx, model.Pod{Slug: "xpod", OwnerUserID: uMat.ID, CreatedBy: uMat.ID})
	if err != nil {
		t.Fatal(err)
	}
	botX, err := matrixDB.CreateBot(ctx, model.Bot{PodID: podX.ID, Name: "xbot"})
	if err != nil {
		t.Fatal(err)
	}
	if err := matrixDB.CompleteMatrixLink(ctx, model.MatrixLink{UserID: uMat.ID, MXID: "@mat:example.com", VerifiedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := matrixDB.SetMatrixPodEnabled(ctx, podX.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := matrixDB.CreateMatrixRoom(ctx, model.MatrixRoom{BotID: botX.ID, RoomID: "!xroom:example.com", MXID: "@mat:example.com", State: model.MatrixRoomActive}); err != nil {
		t.Fatal(err)
	}
	if _, err := matrixDB.AppendMessage(ctx, model.Message{BotID: botX.ID, Role: "user", EventType: model.EventUserMessage, Origin: model.MessageOriginMatrix, Content: "matrix msg"}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`PRAGMA foreign_keys = OFF`,
		`DROP INDEX IF EXISTS idx_user_llm_grants_grantee`,
		`DROP INDEX IF EXISTS idx_llm_models_endpoint`,
		`DROP INDEX IF EXISTS idx_llm_models_owner`,
		`DROP INDEX IF EXISTS idx_llm_endpoints_owner`,
		`DROP TABLE IF EXISTS user_llm_grants`,
		`DROP TABLE IF EXISTS llm_models`,
		`DROP TABLE IF EXISTS llm_endpoints`,
		`ALTER TABLE users DROP COLUMN allow_private_llm_endpoints`,
		`ALTER TABLE bots DROP COLUMN llm_model_id`,
		`ALTER TABLE bots DROP COLUMN vision_llm_model_id`,
		`ALTER TABLE bots DROP COLUMN task_requester_bot_id`,
		`ALTER TABLE bots DROP COLUMN task_requester_pod_id`,
		`ALTER TABLE bots DROP COLUMN task_requester_chain_id`,
		`ALTER TABLE bots DROP COLUMN task_requester_hop`,
		`ALTER TABLE bots DROP COLUMN task_requester_task_id`,
		`ALTER TABLE auth_bootstrap_tokens DROP COLUMN granted_llm_model_id`,
		`ALTER TABLE auth_bootstrap_tokens DROP COLUMN granted_vision_llm_model_id`,
		`ALTER TABLE user_settings DROP COLUMN default_llm_model_id`,
		`ALTER TABLE user_settings DROP COLUMN default_vision_llm_model_id`,
	} {
		if _, err := matrixDB.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("downgrade matrix DB (%s): %v", stmt, err)
		}
	}
	if err := matrixDB.Close(); err != nil {
		t.Fatal(err)
	}

	// 4. Upgrade BOTH databases (twice each for idempotency) and verify exact
	//    schema convergence with fresh.db plus preserved data & new features.
	for attempt := 1; attempt <= 2; attempt++ {
		upM, err := Open(masterPath)
		if err != nil {
			t.Fatalf("upgrade master attempt %d: %v", attempt, err)
		}
		assertSchemaEqual(t, fmt.Sprintf("master->merged attempt %d", attempt), snapshotSQLiteSchema(t, upM.db), wantSnap)
		gotModel, err := upM.GetLLMModelForOwner(ctx, admin.ID, lm.ID)
		if err != nil || gotModel.ModelID != "m1" {
			t.Fatalf("upgraded master lost LLM model: %+v, err=%v", gotModel, err)
		}
		if attempt == 1 {
			if err := upM.CompleteMatrixLink(ctx, model.MatrixLink{UserID: admin.ID, MXID: "@admin:example.com", VerifiedAt: time.Now()}); err != nil {
				t.Fatalf("upgraded master Matrix link failed: %v", err)
			}
		}
		if err := upM.Close(); err != nil {
			t.Fatal(err)
		}

		upX, err := Open(matrixPath)
		if err != nil {
			t.Fatalf("upgrade matrix attempt %d: %v", attempt, err)
		}
		assertSchemaEqual(t, fmt.Sprintf("matrix->merged attempt %d", attempt), snapshotSQLiteSchema(t, upX.db), wantSnap)
		gotLink, err := upX.GetMatrixLink(ctx, uMat.ID)
		if err != nil || gotLink.MXID != "@mat:example.com" {
			t.Fatalf("upgraded matrix lost Matrix link: %+v, err=%v", gotLink, err)
		}
		msgs, err := upX.ListMessages(ctx, botX.ID, 0, 10)
		if err != nil || len(msgs) != 1 || msgs[0].Origin != model.MessageOriginMatrix {
			t.Fatalf("upgraded matrix lost message origin: %+v, err=%v", msgs, err)
		}
		if attempt == 1 {
			if _, err := upX.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: uMat.ID, Name: "NewEP", BaseURL: "https://api.example.com/v1", Enabled: true}); err != nil {
				t.Fatalf("upgraded matrix LLM endpoint creation failed: %v", err)
			}
		}
		if err := upX.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
