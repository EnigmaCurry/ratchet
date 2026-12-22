package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func TestTaskDescriptionManualPersistence(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "p")
	parent := mustCreateBot(t, s, pod.ID, "agent")

	task, err := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskDescription: "d", TaskDescriptionManual: true})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetBot(ctx, task.ID)
	if !got.TaskDescriptionManual || got.TaskTitleManual {
		t.Fatalf("CreateTask flags = %+v", got)
	}

	upd, err := s.UpdateTaskMetadata(ctx, task.ID, "T", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if upd.TaskTitle != "T" || !upd.TaskTitleManual || upd.TaskDescription != "" || upd.TaskDescriptionManual {
		t.Fatalf("UpdateTaskMetadata = %+v", upd)
	}

	restored, err := s.RestoreTask(ctx, model.Bot{ParentBotID: parent.ID, TaskSeq: 7, TaskDescription: "r", TaskDescriptionManual: true, TaskStatus: model.TaskStatusOpen})
	if err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetBot(ctx, restored.ID)
	if !got.TaskDescriptionManual {
		t.Fatalf("RestoreTask lost task_description_manual: %+v", got)
	}

	// Regular bots still round-trip through CreateBot with the new column.
	b, err := s.GetBot(ctx, parent.ID)
	if err != nil || b.TaskDescriptionManual {
		t.Fatalf("bot row = %+v, %v", b, err)
	}
}

func TestUpdateTaskAutoMetadata(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "p")
	parent := mustCreateBot(t, s, pod.ID, "agent")

	blank, _ := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})
	upd, tc, dc, err := s.UpdateTaskAutoMetadata(ctx, blank.ID, "  Auto Title ", " Auto desc. ")
	if err != nil || !tc || !dc || upd.TaskTitle != "Auto Title" || upd.TaskDescription != "Auto desc." || upd.TaskTitleManual || upd.TaskDescriptionManual {
		t.Fatalf("blank fill = %+v tc=%v dc=%v err=%v", upd, tc, dc, err)
	}
	// Already filled: never overwritten.
	upd, tc, dc, err = s.UpdateTaskAutoMetadata(ctx, blank.ID, "Other", "Other.")
	if err != nil || tc || dc || upd.TaskTitle != "Auto Title" || upd.TaskDescription != "Auto desc." {
		t.Fatalf("refill = %+v tc=%v dc=%v err=%v", upd, tc, dc, err)
	}

	// Manual flags block even when the stored value is blank.
	pinned, _ := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})
	if _, err := s.UpdateTaskMetadata(ctx, pinned.ID, "", true, "", true); err != nil {
		t.Fatal(err)
	}
	upd, tc, dc, err = s.UpdateTaskAutoMetadata(ctx, pinned.ID, "Auto", "Auto.")
	if err != nil || tc || dc || upd.TaskTitle != "" || upd.TaskDescription != "" {
		t.Fatalf("pinned = %+v tc=%v dc=%v err=%v", upd, tc, dc, err)
	}

	// Empty inferred values change nothing; only the description is filled.
	half, _ := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: "Kept", TaskTitleManual: true})
	upd, tc, dc, err = s.UpdateTaskAutoMetadata(ctx, half.ID, "", "Filled.")
	if err != nil || tc || !dc || upd.TaskTitle != "Kept" || upd.TaskDescription != "Filled." {
		t.Fatalf("half = %+v tc=%v dc=%v err=%v", upd, tc, dc, err)
	}

	if _, _, _, err := s.UpdateTaskAutoMetadata(ctx, parent.ID, "x", "y"); err == nil {
		t.Fatalf("non-task should be refused")
	}
	if _, _, _, err := s.UpdateTaskAutoMetadata(ctx, "missing", "x", "y"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing task err = %v", err)
	}
}

func TestUpdateTaskAutoMetadataConcurrent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "p")
	parent := mustCreateBot(t, s, pod.ID, "agent")
	task, _ := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})

	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	titleWins, descWins := 0, 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, tc, dc, err := s.UpdateTaskAutoMetadata(ctx, task.ID, "Title "+string(rune('A'+i)), "Desc "+string(rune('A'+i)))
			if err != nil {
				t.Errorf("concurrent update: %v", err)
				return
			}
			mu.Lock()
			if tc {
				titleWins++
			}
			if dc {
				descWins++
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if titleWins != 1 || descWins != 1 {
		t.Fatalf("exactly one writer should win: title=%d desc=%d", titleWins, descWins)
	}
}

func TestUpdateTaskAutoMetadataEncryptedPod(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	vt := vault.New()
	dek, _ := vault.GenerateDEK()
	pod, err := s.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatal(err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)
	parent := mustCreateBot(t, s, pod.ID, "agent")
	task, err := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})
	if err != nil {
		t.Fatal(err)
	}
	const secret = "Secret Auto Title"
	upd, tc, _, err := s.UpdateTaskAutoMetadata(ctx, task.ID, secret, "")
	if err != nil || !tc || upd.TaskTitle != secret {
		t.Fatalf("unlocked auto update = %+v tc=%v err=%v", upd, tc, err)
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var title string
	if err := raw.QueryRow(`SELECT task_title FROM bots WHERE id = ?`, task.ID).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if !vault.IsEncryptedPodText(title) {
		t.Fatalf("auto title stored in plaintext: %q", title)
	}

	// Locked: fail closed even though a locked read decodes fields as blank.
	vt.LockPod(pod.ID)
	if _, _, _, err := s.UpdateTaskAutoMetadata(ctx, task.ID, "x", "y"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked auto update = %v, want ErrPodLocked", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	got, _ := s.GetBot(ctx, task.ID)
	if got.TaskTitle != secret || got.TaskDescription != "" {
		t.Fatalf("locked call must not write: %+v", got)
	}
}

func strPtr(s string) *string { return &s }

func TestPatchTaskMetadata(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod := mustCreatePod(t, s, "p")
	parent := mustCreateBot(t, s, pod.ID, "agent")

	// Omitted fields keep value and manual flag; an inferred (unpinned) title
	// survives a description-only patch.
	task, _ := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})
	if _, _, _, err := s.UpdateTaskAutoMetadata(ctx, task.ID, "Inferred", ""); err != nil {
		t.Fatal(err)
	}
	upd, tc, err := s.PatchTaskMetadata(ctx, task.ID, nil, strPtr("  Manual desc  "))
	if err != nil || tc || upd.TaskTitle != "Inferred" || upd.TaskTitleManual || upd.TaskDescription != "Manual desc" || !upd.TaskDescriptionManual {
		t.Fatalf("desc-only patch = %+v tc=%v err=%v", upd, tc, err)
	}
	// Inference can no longer touch the pinned description.
	if _, _, dc, _ := s.UpdateTaskAutoMetadata(ctx, task.ID, "", "Auto"); dc {
		t.Fatalf("pinned description overwritten by inference")
	}

	// Vice versa: an inferred description survives a title-only patch.
	t2, _ := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})
	if _, _, _, err := s.UpdateTaskAutoMetadata(ctx, t2.ID, "", "Inferred desc."); err != nil {
		t.Fatal(err)
	}
	upd, tc, err = s.PatchTaskMetadata(ctx, t2.ID, strPtr(" Title "), nil)
	if err != nil || !tc || upd.TaskTitle != "Title" || !upd.TaskTitleManual || upd.TaskDescription != "Inferred desc." || upd.TaskDescriptionManual {
		t.Fatalf("title-only patch = %+v tc=%v err=%v", upd, tc, err)
	}
	// Same title again: no change reported.
	if _, tc, _ = s.PatchTaskMetadata(ctx, t2.ID, strPtr("Title"), nil); tc {
		t.Fatalf("unchanged title reported as changed")
	}

	// nil/nil leaves everything intact.
	before, _ := s.GetBot(ctx, t2.ID)
	upd, tc, err = s.PatchTaskMetadata(ctx, t2.ID, nil, nil)
	if err != nil || tc || upd.TaskTitle != before.TaskTitle || upd.TaskTitleManual != before.TaskTitleManual ||
		upd.TaskDescription != before.TaskDescription || upd.TaskDescriptionManual != before.TaskDescriptionManual {
		t.Fatalf("nil patch changed task: before=%+v after=%+v", before, upd)
	}

	// blank→blank does not pin; clearing a non-empty value pins it blank.
	t3, _ := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID})
	upd, tc, _ = s.PatchTaskMetadata(ctx, t3.ID, strPtr(" "), strPtr(""))
	if tc || upd.TaskTitleManual || upd.TaskDescriptionManual {
		t.Fatalf("blank→blank pinned: %+v", upd)
	}
	upd, tc, _ = s.PatchTaskMetadata(ctx, t2.ID, strPtr(""), strPtr(""))
	if tc || upd.TaskTitle != "" || !upd.TaskTitleManual || upd.TaskDescription != "" || !upd.TaskDescriptionManual {
		t.Fatalf("clear = %+v tc=%v", upd, tc)
	}
	// An already-pinned field stays pinned on a blank→blank save.
	upd, _, _ = s.PatchTaskMetadata(ctx, t2.ID, strPtr(""), nil)
	if !upd.TaskTitleManual {
		t.Fatalf("existing manual flag dropped: %+v", upd)
	}

	if _, _, err := s.PatchTaskMetadata(ctx, parent.ID, strPtr("x"), nil); err == nil {
		t.Fatalf("non-task should be refused")
	}
	if _, _, err := s.PatchTaskMetadata(ctx, "missing", strPtr("x"), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
}

func TestPatchTaskMetadataEncryptedPod(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	vt := vault.New()
	dek, _ := vault.GenerateDEK()
	pod, err := s.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatal(err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)
	parent := mustCreateBot(t, s, pod.ID, "agent")
	task, err := s.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: "Old", TaskTitleManual: true})
	if err != nil {
		t.Fatal(err)
	}
	upd, tc, err := s.PatchTaskMetadata(ctx, task.ID, strPtr("Secret Title"), strPtr("Secret desc"))
	if err != nil || !tc || upd.TaskTitle != "Secret Title" || upd.TaskDescription != "Secret desc" {
		t.Fatalf("unlocked patch = %+v tc=%v err=%v", upd, tc, err)
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var title, desc string
	if err := raw.QueryRow(`SELECT task_title, task_description FROM bots WHERE id = ?`, task.ID).Scan(&title, &desc); err != nil {
		t.Fatal(err)
	}
	if !vault.IsEncryptedPodText(title) || !vault.IsEncryptedPodText(desc) {
		t.Fatalf("patched fields stored in plaintext: %q / %q", title, desc)
	}

	vt.LockPod(pod.ID)
	if _, _, err := s.PatchTaskMetadata(ctx, task.ID, nil, strPtr("")); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked patch = %v, want ErrPodLocked", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	if got, _ := s.GetBot(ctx, task.ID); got.TaskDescription != "Secret desc" {
		t.Fatalf("locked patch must not write: %+v", got)
	}
}

func TestTaskRequesterPersistenceAndMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pod, err := s.CreatePod(ctx, model.Pod{Slug: "work", DisplayName: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	parent := mustCreateBot(t, s, pod.ID, "graphics")
	requester := mustCreateBot(t, s, pod.ID, "admin")

	created, err := s.CreateTask(ctx, model.Bot{
		ParentBotID:          parent.ID,
		TaskTitle:            "Draw banner",
		TaskTitleManual:      true,
		TaskOrigin:           model.TaskOriginBot,
		TaskMode:             model.TaskModeOneOff,
		TaskRequesterBotID:   requester.ID,
		TaskRequesterPodID:   pod.ID,
		TaskRequesterChainID: "chain-origin-1",
		TaskRequesterHop:     1,
		TaskRequesterTaskID:  "req-task-7",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	got, err := s.GetBot(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.TaskRequesterBotID != requester.ID || got.TaskRequesterPodID != pod.ID ||
		got.TaskRequesterChainID != "chain-origin-1" || got.TaskRequesterHop != 1 ||
		got.TaskRequesterTaskID != "req-task-7" {
		t.Fatalf("requester fields did not round-trip: %+v", got)
	}

	restored, err := s.RestoreTask(ctx, model.Bot{
		ParentBotID:          parent.ID,
		TaskTitle:            "Restored task",
		TaskTitleManual:      true,
		TaskSeq:              9,
		TaskStatus:           model.TaskStatusOpen,
		TaskOrigin:           model.TaskOriginBot,
		TaskMode:             model.TaskModeOneOff,
		TaskRequesterBotID:   requester.ID,
		TaskRequesterPodID:   pod.ID,
		TaskRequesterChainID: "chain-restored",
		TaskRequesterHop:     2,
		TaskRequesterTaskID:  "req-task-9",
	})
	if err != nil {
		t.Fatalf("RestoreTask: %v", err)
	}
	gotRestored, err := s.GetBot(ctx, restored.ID)
	if err != nil {
		t.Fatalf("GetBot restored: %v", err)
	}
	if gotRestored.TaskRequesterBotID != requester.ID || gotRestored.TaskRequesterPodID != pod.ID ||
		gotRestored.TaskRequesterChainID != "chain-restored" || gotRestored.TaskRequesterHop != 2 ||
		gotRestored.TaskRequesterTaskID != "req-task-9" {
		t.Fatalf("restored requester fields did not round-trip: %+v", gotRestored)
	}
	_ = s.Close()

	// Re-open idempotency check (migrations must succeed cleanly on already-migrated DB).
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer s2.Close()
	gotAgain, err := s2.GetBot(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetBot after reopen: %v", err)
	}
	if gotAgain.TaskRequesterChainID != "chain-origin-1" || gotAgain.TaskRequesterHop != 1 {
		t.Fatalf("requester fields lost after reopen: %+v", gotAgain)
	}
}

func TestTaskRequesterLegacySchemaUpgrade(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-requester.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Create minimal pre-stage-2 pods + bots tables without task_requester_* columns.
	if _, err := raw.Exec(`
		CREATE TABLE pods (
			id TEXT PRIMARY KEY,
			slug TEXT NOT NULL UNIQUE,
			display_name TEXT NOT NULL DEFAULT '',
			created_by TEXT NOT NULL DEFAULT '',
			sandbox_image TEXT NOT NULL DEFAULT '',
			env_json TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			privileged INTEGER NOT NULL DEFAULT 0,
			allow_privileged_messages INTEGER NOT NULL DEFAULT 0,
			allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]',
			idle_reap_seconds INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE bots (
			id TEXT PRIMARY KEY,
			pod_id TEXT NOT NULL,
			name TEXT NOT NULL,
			display_name TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			system_prompt TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			reasoning_effort TEXT NOT NULL DEFAULT '',
			temperature REAL NOT NULL DEFAULT 0,
			context_window INTEGER NOT NULL DEFAULT 0,
			default_cwd TEXT NOT NULL DEFAULT '',
			env_json TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			active_checkpoint_id TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'sleeping',
			created_at INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO pods (id, slug, display_name) VALUES ('p1', 'work', 'Work');
		INSERT INTO bots (id, pod_id, name) VALUES ('b1', 'p1', 'worker');
	`); err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}
	_ = raw.Close()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy DB: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	got, err := s.GetBot(ctx, "b1")
	if err != nil {
		t.Fatalf("GetBot after migration: %v", err)
	}
	if got.TaskRequesterBotID != "" || got.TaskRequesterPodID != "" || got.TaskRequesterChainID != "" || got.TaskRequesterHop != 0 || got.TaskRequesterTaskID != "" {
		t.Fatalf("unexpected non-empty requester defaults on migrated bot: %+v", got)
	}
	// Newly migrated requester columns must be writable on new tasks.
	created, err := s.CreateTask(ctx, model.Bot{
		ParentBotID:          "b1",
		TaskTitle:            "Post-upgrade peer task",
		TaskOrigin:           model.TaskOriginBot,
		TaskMode:             model.TaskModeOneOff,
		TaskRequesterBotID:   "req-1",
		TaskRequesterPodID:   "p1",
		TaskRequesterChainID: "c-upg",
		TaskRequesterHop:     1,
	})
	if err != nil {
		t.Fatalf("CreateTask after migration: %v", err)
	}
	reloaded, err := s.GetBot(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetBot created task: %v", err)
	}
	if reloaded.TaskRequesterBotID != "req-1" || reloaded.TaskRequesterChainID != "c-upg" || reloaded.TaskRequesterHop != 1 {
		t.Fatalf("requester fields after migration = %+v", reloaded)
	}
}
