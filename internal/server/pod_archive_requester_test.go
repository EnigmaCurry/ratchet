package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// Regression (Defect 2): Pod archive restore must pre-allocate all bot IDs
// before restoring any bot's messages so task_event RequesterBotID remaps
// regardless of SortOrder (worker before requester).
func TestPodArchiveRestoreRemapsOutOfOrderRequesterBotID(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs")}}}
	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-dst", Slug: "dst", DisplayName: "Dst"})
	if err != nil {
		t.Fatal(err)
	}

	oldGraphicsID := "old-bot-graphics"
	oldAdminID := "old-bot-admin"
	oldTaskID := "old-task-1"
	oldAdminTaskID := "old-admin-task-1"
	oldChainID := "chain-old-1"
	teRaw, _ := json.Marshal(model.TaskEventPayload{
		TaskID:          oldTaskID,
		TaskTitle:       "Render logo",
		Action:          model.TaskActionCompleted,
		Summary:         "done",
		RequesterBotID:  oldAdminID,
		RequesterName:   "admin",
		RequesterTaskID: oldAdminTaskID,
	})

	manifest := podArchiveManifest{
		Version:     1,
		SourcePodID: "pod-src",
		Bots: []podArchiveBotBundle{
			{
				// graphics precedes admin in m.Bots.
				Bot: model.Bot{ID: oldGraphicsID, Name: "graphics", SortOrder: 1},
				Messages: []model.Message{{
					Seq:       1,
					Role:      "user",
					EventType: model.EventTaskEvent,
					Sender:    "task:" + oldTaskID,
					Content:   string(teRaw),
					CreatedAt: time.Now().UTC(),
				}},
			},
			{
				Bot: model.Bot{ID: oldAdminID, Name: "admin", SortOrder: 2},
			},
		},
		Tasks: []podArchiveBotBundle{
			{
				Bot: model.Bot{
					ID:                   oldTaskID,
					ParentBotID:          oldGraphicsID,
					TaskTitle:            "Render logo",
					TaskStatus:           model.TaskStatusClosed,
					TaskSeq:              1,
					TaskOrigin:           model.TaskOriginBot,
					TaskMode:             model.TaskModeOneOff,
					TaskRequesterBotID:   oldAdminID,
					TaskRequesterPodID:   "pod-src",
					TaskRequesterChainID: oldChainID,
					TaskRequesterHop:     1,
					TaskRequesterTaskID:  oldAdminTaskID,
				},
			},
			{
				Bot: model.Bot{
					ID:          oldAdminTaskID,
					ParentBotID: oldAdminID,
					TaskTitle:   "Admin outer task",
					TaskStatus:  model.TaskStatusOpen,
					TaskSeq:     1,
					TaskOrigin:  model.TaskOriginBot,
					TaskMode:    model.TaskModeOneOff,
				},
			},
		},
		TaskChains: []model.TaskChain{
			{ChainID: oldChainID, TaskID: oldAdminTaskID, PodID: "pod-src"},
		},
	}

	if _, _, err := s.restorePodArchive(ctx, pod, manifest, nil); err != nil {
		t.Fatalf("restorePodArchive: %v", err)
	}

	restoredGraphics, err := st.GetBotByPodAndName(ctx, pod.ID, "graphics")
	if err != nil {
		t.Fatal(err)
	}
	restoredAdmin, err := st.GetBotByPodAndName(ctx, pod.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	adminTasks, err := st.ListTasksByParent(ctx, restoredAdmin.ID)
	if err != nil || len(adminTasks) != 1 {
		t.Fatalf("expected 1 admin task, got %d (err=%v)", len(adminTasks), err)
	}
	graphicsTasks, err := st.ListTasksByParent(ctx, restoredGraphics.ID)
	if err != nil || len(graphicsTasks) != 1 {
		t.Fatalf("expected 1 graphics task, got %d (err=%v)", len(graphicsTasks), err)
	}
	gt := graphicsTasks[0]
	if gt.TaskRequesterBotID != restoredAdmin.ID || gt.TaskRequesterPodID != pod.ID ||
		gt.TaskRequesterTaskID != adminTasks[0].ID || gt.TaskRequesterChainID == "" || gt.TaskRequesterChainID == oldChainID {
		t.Fatalf("restored task requester fields not properly remapped: %+v", gt)
	}

	msgs, err := st.ListMessages(ctx, restoredGraphics.ID, 0, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 message on restored graphics, got %d (err=%v)", len(msgs), err)
	}
	var gotPayload model.TaskEventPayload
	if err := json.Unmarshal([]byte(msgs[0].Content), &gotPayload); err != nil {
		t.Fatal(err)
	}
	if gotPayload.RequesterBotID != restoredAdmin.ID {
		t.Errorf("task_event RequesterBotID = %q, want restored admin ID %q", gotPayload.RequesterBotID, restoredAdmin.ID)
	}
	if gotPayload.RequesterTaskID != adminTasks[0].ID {
		t.Errorf("task_event RequesterTaskID = %q, want restored admin task ID %q", gotPayload.RequesterTaskID, adminTasks[0].ID)
	}
}

// Regression (Defect 3a): Pod archive restore must clear any foreign/unmapped
// task_requester_* fields on both restored tasks and task_event payloads.
func TestPodArchiveRestoreClearsForeignRequesterIDs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	s := &Server{deps: Deps{Store: st, Cfg: config.Config{DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs")}}}
	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-attacker", Slug: "bob", DisplayName: "Bob", OwnerUserID: "user-bob"})
	if err != nil {
		t.Fatal(err)
	}

	foreignBotID := "victim-bot-uuid-999"
	foreignPodID := "victim-pod-uuid-999"
	foreignChainID := "victim-chain-999"
	foreignTaskID := "victim-task-999"

	teRaw, _ := json.Marshal(model.TaskEventPayload{
		TaskID:          "old-t1",
		TaskTitle:       "Probe",
		Action:          model.TaskActionCompleted,
		Summary:         "done",
		RequesterBotID:  foreignBotID,
		RequesterName:   "alice-pod/payroll",
		RequesterTaskID: foreignTaskID,
	})

	manifest := podArchiveManifest{
		Version:     1,
		SourcePodID: "pod-src",
		Bots: []podArchiveBotBundle{
			{
				Bot: model.Bot{ID: "old-w", Name: "worker", SortOrder: 1},
				Messages: []model.Message{{
					Seq:       1,
					Role:      "user",
					EventType: model.EventTaskEvent,
					Sender:    "task:old-t1",
					Content:   string(teRaw),
					CreatedAt: time.Now().UTC(),
				}},
			},
		},
		Tasks: []podArchiveBotBundle{
			{
				Bot: model.Bot{
					ID:                   "old-t1",
					ParentBotID:          "old-w",
					TaskTitle:            "Probe",
					TaskStatus:           model.TaskStatusOpen,
					TaskSeq:              1,
					TaskOrigin:           model.TaskOriginBot,
					TaskMode:             model.TaskModeOneOff,
					TaskRequesterBotID:   foreignBotID,
					TaskRequesterPodID:   foreignPodID,
					TaskRequesterChainID: foreignChainID,
					TaskRequesterHop:     1,
					TaskRequesterTaskID:  foreignTaskID,
				},
			},
		},
	}

	if _, _, err := s.restorePodArchive(ctx, pod, manifest, nil); err != nil {
		t.Fatalf("restorePodArchive: %v", err)
	}
	restoredWorker, err := st.GetBotByPodAndName(ctx, pod.ID, "worker")
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := st.ListTasksByParent(ctx, restoredWorker.ID)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 restored task, got %d (err=%v)", len(tasks), err)
	}
	tk := tasks[0]
	if tk.TaskRequesterBotID != "" || tk.TaskRequesterPodID != "" || tk.TaskRequesterChainID != "" || tk.TaskRequesterHop != 0 || tk.TaskRequesterTaskID != "" {
		t.Errorf("foreign task requester columns must be cleared on restore: bot=%q pod=%q chain=%q hop=%d task=%q",
			tk.TaskRequesterBotID, tk.TaskRequesterPodID, tk.TaskRequesterChainID, tk.TaskRequesterHop, tk.TaskRequesterTaskID)
	}

	msgs, err := st.ListMessages(ctx, restoredWorker.ID, 0, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 message on restored worker, got %d (err=%v)", len(msgs), err)
	}
	var gotPayload model.TaskEventPayload
	if err := json.Unmarshal([]byte(msgs[0].Content), &gotPayload); err != nil {
		t.Fatal(err)
	}
	if gotPayload.RequesterBotID != "" || gotPayload.RequesterName != "" || gotPayload.RequesterTaskID != "" {
		t.Errorf("foreign task_event requester payload fields must be cleared on restore: %+v", gotPayload)
	}
}

// Migration regression: upgrade an exact pre-Stage-2 SQLite DB twice and verify
// existing rows are preserved and new requester columns are writable.
func TestMasterDBMigrationUpgradeAndIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "master-20a4bf6.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`
		CREATE TABLE pods (
			id TEXT PRIMARY KEY,
			owner_user_id TEXT NOT NULL DEFAULT '',
			slug TEXT NOT NULL UNIQUE,
			display_name TEXT NOT NULL DEFAULT '',
			created_by TEXT NOT NULL DEFAULT '',
			sandbox_image TEXT NOT NULL DEFAULT '',
			sandbox_image_set_by TEXT NOT NULL DEFAULT '',
			extra_packages_json TEXT NOT NULL DEFAULT '[]',
			egress_policy_json TEXT NOT NULL DEFAULT '',
			env_json TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			privileged INTEGER NOT NULL DEFAULT 0,
			privileged_active INTEGER NOT NULL DEFAULT 0,
			privileged_restart_required INTEGER NOT NULL DEFAULT 0,
			allow_privileged_messages INTEGER NOT NULL DEFAULT 0,
			allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]',
			idle_reap_seconds INTEGER NOT NULL DEFAULT 0,
			cpu_limit REAL NOT NULL DEFAULT 0,
			memory_limit_mb INTEGER NOT NULL DEFAULT 0,
			encrypted INTEGER NOT NULL DEFAULT 0,
			encrypted_dek TEXT NOT NULL DEFAULT '',
			ssh_enabled INTEGER NOT NULL DEFAULT 0,
			speech_enabled INTEGER NOT NULL DEFAULT 0,
			auto_lock_seconds INTEGER NOT NULL DEFAULT 43200,
			sort_order INTEGER NOT NULL DEFAULT 0,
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
			vision_model TEXT NOT NULL DEFAULT '',
			reasoning_effort TEXT NOT NULL DEFAULT '',
			temperature REAL NOT NULL DEFAULT 0.7,
			tts_enabled INTEGER NOT NULL DEFAULT 0,
			tts_voice TEXT NOT NULL DEFAULT '',
			tts_style TEXT NOT NULL DEFAULT '',
			tts_style_prompt TEXT NOT NULL DEFAULT '',
			avatar_head TEXT NOT NULL DEFAULT '',
			avatar_config TEXT NOT NULL DEFAULT '',
			context_window INTEGER NOT NULL DEFAULT 0,
			default_cwd TEXT NOT NULL DEFAULT '/workspace',
			env_json TEXT NOT NULL DEFAULT '{}',
			disabled_skills_json TEXT NOT NULL DEFAULT '[]',
			active_checkpoint_id TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'sleeping',
			sort_order INTEGER NOT NULL DEFAULT 0,
			archived INTEGER NOT NULL DEFAULT 0,
			kind TEXT NOT NULL DEFAULT 'bot',
			parent_bot_id TEXT NOT NULL DEFAULT '',
			task_title TEXT NOT NULL DEFAULT '',
			task_title_manual INTEGER NOT NULL DEFAULT 0,
			task_description TEXT NOT NULL DEFAULT '',
			task_description_manual INTEGER NOT NULL DEFAULT 0,
			task_status TEXT NOT NULL DEFAULT '',
			task_seq INTEGER NOT NULL DEFAULT 0,
			task_closed_at INTEGER NOT NULL DEFAULT 0,
			task_result TEXT NOT NULL DEFAULT '',
			task_context_snapshot TEXT NOT NULL DEFAULT '',
			task_origin TEXT NOT NULL DEFAULT '',
			task_mode TEXT NOT NULL DEFAULT '',
			task_reported_to_parent INTEGER NOT NULL DEFAULT 0,
			disable_auto_tasks INTEGER NOT NULL DEFAULT 0,
			next_task_seq INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			UNIQUE(pod_id, name)
		);
		INSERT INTO pods (id, slug, display_name) VALUES ('p1', 'main', 'Main');
		INSERT INTO bots (id, pod_id, name, kind, disable_auto_tasks, next_task_seq) VALUES ('b1', 'p1', 'admin', 'bot', 1, 2);
		INSERT INTO bots (id, pod_id, name, kind, parent_bot_id, task_title, task_status, task_seq, task_origin, task_mode)
			VALUES ('t1', 'p1', 'admin--t1', 'task', 'b1', 'User open', 'open', 1, 'user', 'open_ended');
		INSERT INTO bots (id, pod_id, name, kind, parent_bot_id, task_title, task_status, task_seq, task_origin, task_mode)
			VALUES ('t2', 'p1', 'admin--t2', 'task', 'b1', 'Bot one-off', 'closed', 2, 'bot', 'one_off');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("first store.Open: %v", err)
	}
	b1, err := st1.GetBot(ctx, "b1")
	if err != nil || !b1.DisableAutoTasks {
		t.Fatalf("b1 after migration = (%+v, %v)", b1, err)
	}
	t1, err := st1.GetBot(ctx, "t1")
	if err != nil || t1.TaskOrigin != "user" || t1.TaskMode != "open_ended" || t1.TaskRequesterBotID != "" || t1.TaskRequesterHop != 0 {
		t.Fatalf("t1 altered by migration: %+v (err=%v)", t1, err)
	}
	t2, err := st1.GetBot(ctx, "t2")
	if err != nil || t2.TaskOrigin != "bot" || t2.TaskMode != "one_off" || t2.TaskStatus != "closed" || t2.TaskRequesterBotID != "" {
		t.Fatalf("t2 altered by migration: %+v (err=%v)", t2, err)
	}
	_ = st1.Close()

	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("second store.Open: %v", err)
	}
	defer st2.Close()
	created, err := st2.CreateTask(ctx, model.Bot{
		ParentBotID:          "b1",
		TaskTitle:            "Post-upgrade relayed task",
		TaskOrigin:           model.TaskOriginBot,
		TaskMode:             model.TaskModeOneOff,
		TaskRequesterBotID:   "req-bot",
		TaskRequesterPodID:   "p1",
		TaskRequesterChainID: "c-new",
		TaskRequesterHop:     1,
		TaskRequesterTaskID:  "req-t1",
	})
	if err != nil {
		t.Fatalf("CreateTask post-upgrade: %v", err)
	}
	got, err := st2.GetBot(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TaskRequesterBotID != "req-bot" || got.TaskRequesterChainID != "c-new" || got.TaskRequesterHop != 1 || got.TaskRequesterTaskID != "req-t1" {
		t.Fatalf("post-upgrade task requester fields mismatch: %+v", got)
	}
}
