package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

type staticKeyring struct {
	mu   sync.RWMutex
	keys map[string][]byte
}

func (k *staticKeyring) PeekPodDEK(podID string) ([]byte, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	src, ok := k.keys[podID]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(src))
	copy(cp, src)
	return cp, true
}

func (k *staticKeyring) lock(podID string) {
	k.mu.Lock()
	delete(k.keys, podID)
	k.mu.Unlock()
}

func (k *staticKeyring) unlock(podID string, dek []byte) {
	k.mu.Lock()
	cp := make([]byte, len(dek))
	copy(cp, dek)
	k.keys[podID] = cp
	k.mu.Unlock()
}

func TestPodBashApprovalPolicyPersistenceAndEncryption(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bash-policy.db")

	// 1. Seed a legacy pods table predating bash_approval_policy.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	_, err = rawDB.Exec(`CREATE TABLE pods (
		id                          TEXT PRIMARY KEY,
		owner_user_id               TEXT NOT NULL DEFAULT '',
		slug                        TEXT NOT NULL,
		display_name                TEXT NOT NULL DEFAULT '',
		created_by                  TEXT NOT NULL DEFAULT '',
		sandbox_image               TEXT NOT NULL DEFAULT '',
		extra_packages              TEXT NOT NULL DEFAULT '[]',
		egress_policy               TEXT NOT NULL DEFAULT '',
		env_json                    TEXT NOT NULL DEFAULT '{}',
		disabled_skills_json        TEXT NOT NULL DEFAULT '[]',
		privileged                  INTEGER NOT NULL DEFAULT 0,
		allow_privileged_messages   INTEGER NOT NULL DEFAULT 0,
		allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]',
		idle_reap_seconds           INTEGER NOT NULL DEFAULT 0,
		cpu_limit                   REAL NOT NULL DEFAULT 0,
		memory_limit_mb             INTEGER NOT NULL DEFAULT 0,
		encrypted                   INTEGER NOT NULL DEFAULT 0,
		encrypted_dek               TEXT NOT NULL DEFAULT '',
		ssh_enabled                 INTEGER NOT NULL DEFAULT 0,
		auto_lock_seconds           INTEGER NOT NULL DEFAULT 0,
		sort_order                  INTEGER NOT NULL DEFAULT 0,
		preview_key                 TEXT NOT NULL DEFAULT '',
		created_at                  INTEGER NOT NULL DEFAULT 0,
		UNIQUE(owner_user_id, slug)
	);
	INSERT INTO pods (id, owner_user_id, slug, display_name, created_by, created_at)
	VALUES ('legacy-pod', 'u-1', 'legacypod', 'Legacy Pod', 'u-1', 1000);`)
	if err != nil {
		rawDB.Close()
		t.Fatalf("seed legacy pods: %v", err)
	}
	rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	legacy, err := st.GetPod(ctx, "legacy-pod")
	if err != nil || legacy.BashApprovalPolicy != nil {
		t.Fatalf("legacy pod = (%+v, %v), want nil policy", legacy.BashApprovalPolicy, err)
	}

	// 2. Unencrypted Pod policy CRUD + TimeoutHours=0 preserved.
	zero := 0
	pol := &model.PodBashApprovalPolicy{
		Mode:         " RULES ",
		TimeoutHours: &zero,
		Rules: []model.BashApprovalRule{
			{Action: " ASK ", Pattern: " rm -rf * ", Comment: "dangerous"},
		},
	}
	created, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:        "u-1",
		Slug:               "gated",
		DisplayName:        "Gated",
		BashApprovalPolicy: pol,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	wantPol := &model.PodBashApprovalPolicy{
		Mode:         model.BashApprovalModeRules,
		TimeoutHours: &zero,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAsk, Pattern: "rm -rf *", Comment: "dangerous"},
		},
	}
	if !reflect.DeepEqual(created.BashApprovalPolicy, wantPol) {
		t.Fatalf("created policy = %#v, want %#v", created.BashApprovalPolicy, wantPol)
	}

	// 3. Encrypted Pod seals bash_approval_policy under Pod DEK, fails closed while locked,
	// and UpdatePodBashApprovalPolicy does not touch env_json.
	dek := make([]byte, 32)
	for i := range dek {
		dek[i] = byte(i + 1)
	}
	kr := &staticKeyring{keys: map[string][]byte{}}
	st.SetKeyring(kr)

	encPod, err := st.CreatePod(ctx, model.Pod{
		ID:          "enc-pod",
		OwnerUserID: "u-1",
		Slug:        "encgated",
		DisplayName: "Encrypted Gated",
		Encrypted:   true,
	})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}

	// While locked: UpdatePodBashApprovalPolicy fails closed with ErrPodLocked.
	if _, err := st.UpdatePodBashApprovalPolicy(ctx, encPod.ID, wantPol); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("UpdatePodBashApprovalPolicy while locked = %v, want ErrPodLocked", err)
	}

	// Unlock and save policy + env.
	kr.unlock(encPod.ID, dek)
	encPod.Env = map[string]string{"SECRET_TOKEN": "hunter2"}
	if _, err := st.UpdatePod(ctx, encPod); err != nil {
		t.Fatalf("UpdatePod env: %v", err)
	}
	var envBefore string
	if err := st.db.QueryRowContext(ctx, `SELECT env_json FROM pods WHERE id = ?`, encPod.ID).Scan(&envBefore); err != nil {
		t.Fatalf("select env_json: %v", err)
	}

	upd, err := st.UpdatePodBashApprovalPolicy(ctx, encPod.ID, &model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeRules,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAsk, Pattern: "ssh prod-secret-host *"},
		},
	})
	if err != nil {
		t.Fatalf("UpdatePodBashApprovalPolicy unlocked: %v", err)
	}
	if upd.BashApprovalPolicy == nil || len(upd.BashApprovalPolicy.Rules) != 1 || upd.BashApprovalPolicy.Rules[0].Pattern != "ssh prod-secret-host *" {
		t.Fatalf("unexpected updated policy: %#v", upd.BashApprovalPolicy)
	}
	var rawPolicy, envAfter string
	if err := st.db.QueryRowContext(ctx, `SELECT bash_approval_policy, env_json FROM pods WHERE id = ?`, encPod.ID).Scan(&rawPolicy, &envAfter); err != nil {
		t.Fatalf("select raw columns: %v", err)
	}
	if !strings.HasPrefix(rawPolicy, "enc:v1:") || strings.Contains(rawPolicy, "prod-secret-host") {
		t.Fatalf("expected sealed bash_approval_policy, got %q", rawPolicy)
	}
	if envAfter != envBefore {
		t.Fatalf("UpdatePodBashApprovalPolicy modified env_json")
	}

	// Lock again: GetPod succeeds with nil BashApprovalPolicy (no plaintext leak).
	kr.lock(encPod.ID)
	lockedPod, err := st.GetPod(ctx, encPod.ID)
	if err != nil {
		t.Fatalf("GetPod while locked: %v", err)
	}
	if lockedPod.BashApprovalPolicy != nil {
		t.Fatalf("locked pod leaked BashApprovalPolicy: %#v", lockedPod.BashApprovalPolicy)
	}

	// 4. Corrupted plaintext policy fails closed.
	if _, err := st.db.ExecContext(ctx, `UPDATE pods SET bash_approval_policy = '{corrupt' WHERE id = 'legacy-pod'`); err != nil {
		t.Fatalf("corrupt policy: %v", err)
	}
	if _, err := st.GetPod(ctx, "legacy-pod"); err == nil {
		t.Fatal("expected GetPod to fail closed on corrupted bash_approval_policy")
	}
}

func TestBashApprovalsLifecycleRacesEncryptionAndCleanup(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "approvals.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	dek := make([]byte, 32)
	for i := range dek {
		dek[i] = byte(0xA0 + i)
	}
	kr := &staticKeyring{keys: map[string][]byte{}}
	st.SetKeyring(kr)

	pod, err := st.CreatePod(ctx, model.Pod{ID: "p1", OwnerUserID: "u1", Slug: "p1", Encrypted: true})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	kr.unlock(pod.ID, dek)

	bot, err := st.CreateBot(ctx, model.Bot{ID: "b1", PodID: pod.ID, Name: "ops"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	task, err := st.CreateTask(ctx, model.Bot{ID: "t1", PodID: pod.ID, ParentBotID: bot.ID, Name: "t1", TaskTitle: "child"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	now := time.Now().UTC()
	exp := now.Add(24 * time.Hour)
	payload := model.BashApprovalPayload{
		Tool:             model.BashApprovalToolBash,
		Command:          "rm -rf /workspace/secret-dir",
		Cwd:              "/workspace",
		Background:       true,
		Mode:             model.BashApprovalModeRules,
		MatchedRuleIndex: 0,
		WakeSource: model.BashApprovalWakeSource{
			EventType:    model.EventUserMessage,
			Sender:       "alice",
			HumanStarted: true,
		},
		ChainID:  "chain-1",
		HopCount: 2,
	}

	apr, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID:      pod.ID,
		BotID:      bot.ID,
		ToolCallID: "call-1",
		Payload:    payload,
		ExpiresAt:  &exp,
		CreatedAt:  now,
	})
	if err != nil {
		t.Fatalf("CreateBashApproval: %v", err)
	}

	// Verify sealed at rest in SQLite.
	var rawPayload string
	if err := st.db.QueryRowContext(ctx, `SELECT payload_json FROM bash_approvals WHERE id = ?`, apr.ID).Scan(&rawPayload); err != nil {
		t.Fatalf("select payload_json: %v", err)
	}
	if !strings.HasPrefix(rawPayload, "enc:v1:") || strings.Contains(rawPayload, "secret-dir") {
		t.Fatalf("expected sealed payload_json, got %q", rawPayload)
	}

	// At most one pending approval per bot enforced at DB level.
	if _, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID:   pod.ID,
		BotID:   bot.ID,
		Payload: payload,
	}); !errors.Is(err, model.ErrBashApprovalAlreadyOpen) {
		t.Fatalf("second pending approval = %v, want ErrBashApprovalAlreadyOpen", err)
	}

	// While locked: GetBashApproval and ListPending fail with ErrPodLocked,
	// while CountPendingBashApprovalsByPod and HasPendingBashApproval still work!
	kr.lock(pod.ID)
	if _, err := st.GetBashApproval(ctx, apr.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("GetBashApproval locked = %v, want ErrPodLocked", err)
	}
	if _, err := st.ListPendingBashApprovalsByBot(ctx, bot.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("ListPending locked = %v, want ErrPodLocked", err)
	}
	if cnt, err := st.CountPendingBashApprovalsByPod(ctx, pod.ID, now); err != nil || cnt != 1 {
		t.Fatalf("CountPending locked = (%d, %v), want (1, nil)", cnt, err)
	}
	if has, err := st.HasPendingBashApproval(ctx, bot.ID, now); err != nil || !has {
		t.Fatalf("HasPending locked = (%v, %v), want (true, nil)", has, err)
	}
	// Expiry while locked returns ErrPodLocked and leaves row pending.
	if _, expired, err := st.ExpireBashApproval(ctx, apr.ID, exp.Add(time.Minute), nil); !errors.Is(err, model.ErrPodLocked) || expired {
		t.Fatalf("ExpireBashApproval locked = (%v, %v), want ErrPodLocked", expired, err)
	}

	// Unlock again.
	kr.unlock(pod.ID, dek)
	// Hash mismatch rejected.
	if _, err := st.ApproveBashApproval(ctx, apr.ID, bot.ID, "alice", "deadbeef", "", now.Add(time.Minute), nil); !errors.Is(err, model.ErrBashApprovalHashMismatch) {
		t.Fatalf("Approve hash mismatch = %v, want ErrBashApprovalHashMismatch", err)
	}
	// Late approve after expires_at refused!
	if _, err := st.ApproveBashApproval(ctx, apr.ID, bot.ID, "alice", apr.CommandSHA256, "", exp.Add(time.Second), nil); !errors.Is(err, model.ErrBashApprovalExpired) {
		t.Fatalf("Approve after expiry = %v, want ErrBashApprovalExpired", err)
	}

	// Concurrent Approve vs Deny vs Approve race: exactly ONE wins!
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var rerr error
			if idx%2 == 0 {
				_, rerr = st.ApproveBashApproval(ctx, apr.ID, bot.ID, "alice", apr.CommandSHA256, "", now.Add(time.Minute), nil)
			} else {
				_, rerr = st.DenyBashApproval(ctx, apr.ID, bot.ID, "alice", "nope", now.Add(time.Minute), nil)
			}
			if rerr == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("concurrent decision race winners = %d, want exactly 1", winners)
	}
	gotAfterRace, err := st.GetBashApproval(ctx, apr.ID)
	if err != nil {
		t.Fatalf("GetBashApproval after race: %v", err)
	}
	wantCancelled := 1
	if gotAfterRace.Status == model.BashApprovalStatusApproved {
		// CancelPendingBashApprovalsByBot cancels both pending and approved-not-yet-started rows.
		wantCancelled = 2
	}

	// Test single-use ClaimApprovedBashApprovalForRun on a fresh approval.
	apr2, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID:     pod.ID,
		BotID:     task.ID,
		Payload:   payload,
		ExpiresAt: &exp,
		CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateBashApproval apr2: %v", err)
	}
	if _, err := st.ApproveBashApproval(ctx, apr2.ID, task.ID, "alice", apr2.CommandSHA256, "rm -rf /workspace/*", now.Add(time.Minute), nil); err != nil {
		t.Fatalf("Approve apr2: %v", err)
	}
	claimed, err := st.ClaimApprovedBashApprovalForRun(ctx, apr2.ID, task.ID)
	if err != nil || claimed.Status != model.BashApprovalStatusRunning || claimed.Payload.AlwaysAllowPattern != "rm -rf /workspace/*" {
		t.Fatalf("ClaimApproved = (%+v, %v)", claimed, err)
	}
	// Replay claim must fail!
	if _, err := st.ClaimApprovedBashApprovalForRun(ctx, apr2.ID, task.ID); !errors.Is(err, model.ErrBashApprovalNotApproved) {
		t.Fatalf("replay ClaimApproved = %v, want ErrBashApprovalNotApproved", err)
	}
	if err := st.MarkBashApprovalExecuted(ctx, apr2.ID); err != nil {
		t.Fatalf("MarkBashApprovalExecuted: %v", err)
	}

	// Test ExpireBashApproval when unlocked.
	apr3, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID:     pod.ID,
		BotID:     task.ID,
		Payload:   payload,
		ExpiresAt: &exp,
		CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateBashApproval apr3: %v", err)
	}
	expApr, didExpire, err := st.ExpireBashApproval(ctx, apr3.ID, exp.Add(time.Minute), nil)
	if err != nil || !didExpire || expApr.Status != model.BashApprovalStatusExpired || expApr.DecidedBy != "system:timeout" {
		t.Fatalf("ExpireBashApproval = (%+v, %v, %v)", expApr, didExpire, err)
	}

	// Test CancelPendingBashApprovalsByBot cancels parent AND child tasks.
	apr4, err := st.CreateBashApproval(ctx, model.BashApproval{
		PodID:     pod.ID,
		BotID:     task.ID,
		Payload:   payload,
		ExpiresAt: &exp,
		CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateBashApproval apr4: %v", err)
	}
	cancelled, err := st.CancelPendingBashApprovalsByBot(ctx, bot.ID, "alice", now.Add(2*time.Minute))
	if err != nil || cancelled != wantCancelled {
		t.Fatalf("CancelPendingBashApprovalsByBot = (%d, %v), want %d", cancelled, err, wantCancelled)
	}
	got4, err := st.GetBashApproval(ctx, apr4.ID)
	if err != nil || got4.Status != model.BashApprovalStatusCancelled {
		t.Fatalf("apr4 after cancel = (%+v, %v), want cancelled", got4.Status, err)
	}

	// Test MigrateEncryptedPod seals legacy plaintext rows.
	if _, err := st.db.ExecContext(ctx,
		`UPDATE pods SET bash_approval_policy = '{"mode":"all"}' WHERE id = ?`, pod.ID); err != nil {
		t.Fatalf("seed plaintext policy: %v", err)
	}
	if _, err := st.db.ExecContext(ctx,
		`UPDATE bash_approvals SET payload_json = '{"command":"ls"}' WHERE id = ?`, apr4.ID); err != nil {
		t.Fatalf("seed plaintext approval: %v", err)
	}
	if err := st.MigrateEncryptedPod(ctx, pod.ID); err != nil {
		t.Fatalf("MigrateEncryptedPod: %v", err)
	}
	var migPol, migApr string
	_ = st.db.QueryRowContext(ctx, `SELECT bash_approval_policy FROM pods WHERE id = ?`, pod.ID).Scan(&migPol)
	_ = st.db.QueryRowContext(ctx, `SELECT payload_json FROM bash_approvals WHERE id = ?`, apr4.ID).Scan(&migApr)
	if !strings.HasPrefix(migPol, "enc:v1:") || !strings.HasPrefix(migApr, "enc:v1:") {
		t.Fatalf("MigrateEncryptedPod failed to seal: pol=%q apr=%q", migPol, migApr)
	}

	// Test ResetPodHistory wipes bash_approvals even while locked.
	kr.lock(pod.ID)
	if err := st.ResetPodHistory(ctx, pod.ID); err != nil {
		t.Fatalf("ResetPodHistory locked: %v", err)
	}
	var rem int
	_ = st.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM bash_approvals WHERE pod_id = ?`, pod.ID).Scan(&rem)
	if rem != 0 {
		t.Fatalf("ResetPodHistory left %d bash_approvals rows", rem)
	}
}

// What a decision leaves is stored with it, sealed on an encrypted Pod. If it cannot be
// stored, or the key is gone, nothing is decided.
func TestBashApprovalRecord(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "approvals.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	kr := &staticKeyring{keys: map[string][]byte{}}
	st.SetKeyring(kr)
	pod, err := st.CreatePod(ctx, model.Pod{ID: "p1", OwnerUserID: "u1", Slug: "p1", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	dek := []byte(strings.Repeat("k", 32))
	kr.unlock(pod.ID, dek)
	if _, err := st.CreateBot(ctx, model.Bot{ID: "b1", PodID: pod.ID, Name: "ops"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	exp := now.Add(time.Minute)
	for _, c := range []struct {
		name   string
		status string // before the decision
		decide func(id string, rec model.BashApprovalRecorder) error
		want   string
	}{
		{"deny", model.BashApprovalStatusPending, func(id string, rec model.BashApprovalRecorder) error {
			_, err := st.DenyBashApproval(ctx, id, "b1", "u1", "SECRET reason", now, rec)
			return err
		}, model.BashApprovalStatusDenied},
		{"approve", model.BashApprovalStatusPending, func(id string, rec model.BashApprovalRecorder) error {
			_, err := st.ApproveBashApproval(ctx, id, "b1", "u1", "", "", now, rec)
			return err
		}, model.BashApprovalStatusApproved},
		{"expire", model.BashApprovalStatusPending, func(id string, rec model.BashApprovalRecorder) error {
			_, _, err := st.ExpireBashApproval(ctx, id, exp.Add(time.Second), rec)
			return err
		}, model.BashApprovalStatusExpired},
		{"interrupt", model.BashApprovalStatusRunning, func(id string, rec model.BashApprovalRecorder) error {
			return st.MarkBashApprovalInterrupted(ctx, id, rec)
		}, model.BashApprovalStatusInterrupted},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := model.BashApprovalPayload{Tool: "bash", Command: "echo SECRET", Cwd: "/workspace"}
			apr, err := st.CreateBashApproval(ctx, model.BashApproval{PodID: "p1", BotID: "b1", Status: c.status, ExpiresAt: &exp,
				CommandSHA256: model.ComputeBashApprovalHash("p1", "b1", p), Payload: p})
			if err != nil {
				t.Fatal(err)
			}
			evID := "ev-" + c.name
			count := func() (n int) {
				if err := st.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM mailbox_events) + (SELECT count(*) FROM messages)`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			var rec model.BashApprovalRecord
			record := func(got model.BashApproval) *model.BashApprovalRecord {
				if got.Status != c.want || got.Payload.Command != p.Command {
					t.Errorf("recorded for %q of status %q, want %s", got.Payload.Command, got.Status, c.want)
				}
				rec = model.BashApprovalRecord{
					Messages: []model.Message{{BotID: "b1", PodID: "p1", Role: "user", Content: "SECRET notice", OfEvent: evID}},
					Event:    &model.MailboxEvent{ID: evID, BotID: "b1", PodID: "p1", EventType: model.EventBashApprovalResponse, Payload: []byte(`{"content":"SECRET notice"}`), Status: model.MailboxPending, CreatedAt: now},
				}
				if c.name == "approve" { // an event without its message
					rec.Messages[0].OfEvent = ""
				}
				return &rec
			}
			unchanged := func(why string, err error, before int) {
				t.Helper()
				var status string
				if serr := st.db.QueryRowContext(ctx, `SELECT status FROM bash_approvals WHERE id = ?`, apr.ID).Scan(&status); serr != nil {
					t.Fatal(serr)
				}
				if err == nil || status != c.status || count() != before {
					t.Errorf("%s: err = %v, status %q, %d rows more; want an error, %s and 0", why, err, status, count()-before, c.status)
				}
			}
			before := count()
			kr.lock("p1")
			err = c.decide(apr.ID, record)
			unchanged("locked", err, before)
			if !errors.Is(err, model.ErrPodLocked) {
				t.Errorf("locked: %v", err)
			}
			kr.unlock("p1", dek)
			for _, table := range []string{"messages", "mailbox_events"} {
				if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER broken BEFORE INSERT ON `+table+` BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
					t.Fatal(err)
				}
				unchanged(table, c.decide(apr.ID, record), before)
				if _, err := st.db.ExecContext(ctx, `DROP TRIGGER broken`); err != nil {
					t.Fatal(err)
				}
			}

			if err := c.decide(apr.ID, record); err != nil {
				t.Fatal(err)
			}
			var payload, content string
			if err := st.db.QueryRowContext(ctx, `SELECT e.payload_json, m.content FROM mailbox_events e, messages m WHERE e.id = ? AND m.seq = ?`, evID, rec.Messages[0].Seq).Scan(&payload, &content); err != nil {
				t.Fatal(err)
			}
			for _, raw := range []string{payload, content} {
				if !strings.HasPrefix(raw, "enc:v1:") {
					t.Errorf("not sealed: %q", raw)
				}
			}
			ev, err := st.ClaimNextMailbox(ctx, "b1")
			if err != nil || ev == nil || ev.ID != evID || strings.Contains(string(ev.Payload), `"already_appended":true`) == (c.name == "approve") || !strings.Contains(string(ev.Payload), "SECRET notice") {
				t.Errorf("event %+v, %v", ev, err)
			}
			if err := c.decide(apr.ID, func(model.BashApproval) *model.BashApprovalRecord {
				t.Error("recorded twice")
				return nil
			}); err == nil && c.name != "expire" {
				t.Error("decided twice")
			}
		})
	}
}

// The output of a command is stored together with the mark that it was executed, or neither.
func TestOutputOfApproval(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "approvals.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p1", OwnerUserID: "u1", Slug: "p1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBot(ctx, model.Bot{ID: "b1", PodID: "p1", Name: "ops"}); err != nil {
		t.Fatal(err)
	}
	apr, err := st.CreateBashApproval(ctx, model.BashApproval{PodID: "p1", BotID: "b1", Status: model.BashApprovalStatusRunning, Payload: model.BashApprovalPayload{Command: "make"}})
	if err != nil {
		t.Fatal(err)
	}
	store := func(wantErr bool, status string, messages int) {
		t.Helper()
		_, err := st.AppendMessage(ctx, model.Message{BotID: "b1", PodID: "p1", Role: "user", Content: "output", OutputOf: apr.ID})
		got, gerr := st.GetBashApproval(ctx, apr.ID)
		msgs, merr := st.ListMessagesAfterSeq(ctx, "b1", 0)
		if (err != nil) != wantErr || gerr != nil || merr != nil || got.Status != status || len(msgs) != messages {
			t.Errorf("%v: approval %q, %v, %d messages, %v; want %s and %d", err, got.Status, gerr, len(msgs), merr, status, messages)
		}
	}
	for _, broken := range []string{"INSERT ON messages", "UPDATE ON bash_approvals"} {
		if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER broken BEFORE `+broken+` BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
			t.Fatal(err)
		}
		store(true, model.BashApprovalStatusRunning, 0)
		if _, err := st.db.ExecContext(ctx, `DROP TRIGGER broken`); err != nil {
			t.Fatal(err)
		}
	}
	store(false, model.BashApprovalStatusExecuted, 1)
	store(true, model.BashApprovalStatusExecuted, 1) // a second try
}
