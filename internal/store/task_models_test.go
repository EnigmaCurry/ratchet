package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestTaskModelColumnsRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "task-models.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	u, err := st.CreateUser(ctx, model.User{ID: "u-1", Username: "alice", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "work", OwnerUserID: u.ID, CreatedBy: u.ID})
	if err != nil {
		t.Fatal(err)
	}

	parent, err := st.CreateBot(ctx, model.Bot{
		PodID:                  pod.ID,
		Name:                   "coder",
		LLMModelID:             "m-parent",
		TaskLLMModelID:         "m-task-default",
		TaskShareParentContext: true,
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	gotParent, err := st.GetBot(ctx, parent.ID)
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if gotParent.TaskLLMModelID != "m-task-default" || !gotParent.TaskShareParentContext {
		t.Fatalf("CreateBot round-trip mismatch: %+v", gotParent)
	}

	gotParent.TaskLLMModelID = "m-task-updated"
	gotParent.TaskShareParentContext = false
	if _, err := st.UpdateBot(ctx, gotParent); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}
	gotParent, err = st.GetBot(ctx, parent.ID)
	if err != nil {
		t.Fatalf("GetBot after update: %v", err)
	}
	if gotParent.TaskLLMModelID != "m-task-updated" || gotParent.TaskShareParentContext {
		t.Fatalf("UpdateBot round-trip mismatch: %+v", gotParent)
	}

	task, err := st.CreateTask(ctx, model.Bot{
		PodID:       pod.ID,
		ParentBotID: parent.ID,
		LLMModelID:  "m-task-explicit",
		TaskTitle:   "Run tests",
		TaskOrigin:  model.TaskOriginUser,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	gotTask, err := st.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetBot task: %v", err)
	}
	if gotTask.LLMModelID != "m-task-explicit" || gotTask.TaskFallbackNoticedKey != "" || gotTask.HoldsParentContext {
		t.Fatalf("CreateTask round-trip mismatch: %+v", gotTask)
	}
	if err := st.SetTaskHoldsParentContext(ctx, task.ID); err != nil {
		t.Fatalf("SetTaskHoldsParentContext: %v", err)
	}
	gotTask, err = st.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotTask.HoldsParentContext {
		t.Fatalf("expected HoldsParentContext=true after SetTaskHoldsParentContext")
	}

	if err := st.SetTaskFallbackNoticedKey(ctx, task.ID, "m-task-explicit:disabled"); err != nil {
		t.Fatalf("SetTaskFallbackNoticedKey set: %v", err)
	}
	gotTask, err = st.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotTask.TaskFallbackNoticedKey != "m-task-explicit:disabled" {
		t.Fatalf("TaskFallbackNoticedKey = %q, want m-task-explicit:disabled", gotTask.TaskFallbackNoticedKey)
	}
	if err := st.SetTaskFallbackNoticedKey(ctx, task.ID, ""); err != nil {
		t.Fatalf("SetTaskFallbackNoticedKey clear: %v", err)
	}
	gotTask, err = st.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotTask.TaskFallbackNoticedKey != "" {
		t.Fatalf("TaskFallbackNoticedKey after clear = %q, want empty", gotTask.TaskFallbackNoticedKey)
	}

	restored, err := st.RestoreTask(ctx, model.Bot{
		PodID:              pod.ID,
		ParentBotID:        parent.ID,
		LLMModelID:         "m-restored",
		TaskTitle:          "Restored task",
		TaskStatus:         model.TaskStatusOpen,
		TaskSeq:            9,
		TaskOrigin:         model.TaskOriginUser,
		TaskMode:           model.TaskModeOpenEnded,
		HoldsParentContext: true,
	})
	if err != nil {
		t.Fatalf("RestoreTask: %v", err)
	}
	gotRestored, err := st.GetBot(ctx, restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotRestored.HoldsParentContext {
		t.Fatalf("RestoreTask did not preserve HoldsParentContext=true")
	}
	if gotRestored.LLMModelID != "m-restored" {
		t.Fatalf("RestoreTask LLMModelID = %q, want m-restored", gotRestored.LLMModelID)
	}
}

func TestDeleteLLMModelAndEndpointResetBotsPreservesTaskPins(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "reset-bots.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})
	if err != nil {
		t.Fatal(err)
	}
	ep1, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP1", BaseURL: "http://127.0.0.1:8001/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ep2, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP2", BaseURL: "http://127.0.0.1:8002/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	mA, err := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep1.ID, OwnerUserID: admin.ID, ModelID: "model-a", DisplayName: "Model A", Enabled: true, SupportsTools: true})
	if err != nil {
		t.Fatal(err)
	}
	mB, err := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep2.ID, OwnerUserID: admin.ID, ModelID: "model-b", DisplayName: "Model B", Enabled: true, SupportsTools: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, mA.ID); err != nil {
		t.Fatal(err)
	}

	podAdmin, err := st.CreatePod(ctx, model.Pod{Slug: "admin-pod", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	podBob, err := st.CreatePod(ctx, model.Pod{Slug: "bob-pod", OwnerUserID: bob.ID, CreatedBy: bob.ID})
	if err != nil {
		t.Fatal(err)
	}

	// Admin bot uses mA as its task default, and mB as chat + vision + task default on a second bot.
	bot1, err := st.CreateBot(ctx, model.Bot{
		PodID:          podAdmin.ID,
		Name:           "bot1",
		LLMModelID:     mB.ID,
		TaskLLMModelID: mA.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	bot2, err := st.CreateBot(ctx, model.Bot{
		PodID:            podAdmin.ID,
		Name:             "bot2",
		LLMModelID:       mB.ID,
		VisionLLMModelID: mB.ID,
		TaskLLMModelID:   mB.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Bob's bot uses granted mA ONLY as its task default.
	bobBot, err := st.CreateBot(ctx, model.Bot{
		PodID:          podBob.ID,
		Name:           "bob-bot",
		TaskLLMModelID: mA.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Tasks explicitly pinned to mA and mB must NOT be wiped by reset_bots.
	taskPinnedA, err := st.CreateTask(ctx, model.Bot{
		PodID:       podAdmin.ID,
		ParentBotID: bot1.ID,
		LLMModelID:  mA.ID,
		TaskTitle:   "Pinned A",
	})
	if err != nil {
		t.Fatal(err)
	}
	taskPinnedB, err := st.CreateTask(ctx, model.Bot{
		PodID:       podAdmin.ID,
		ParentBotID: bot2.ID,
		LLMModelID:  mB.ID,
		TaskTitle:   "Pinned B",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify ListBotsUsingLLMModel / ListBotsUsingLLMEndpoint report UsesTasks and exclude kind='task'.
	refsA, err := st.ListBotsUsingLLMModel(ctx, admin.ID, mA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(refsA) != 1 || refsA[0].BotID != bot1.ID {
		t.Fatalf("ListBotsUsingLLMModel(admin, mA) = %+v, want [bot1]", refsA)
	}
	if !refsA[0].UsesTasks || refsA[0].UsesChat || refsA[0].UsesVision {
		t.Fatalf("unexpected ref flags for mA: %+v", refsA[0])
	}

	epRefs1, err := st.ListBotsUsingLLMEndpoint(ctx, admin.ID, ep1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(epRefs1) != 1 || epRefs1[0].BotID != bot1.ID || !epRefs1[0].UsesTasks {
		t.Fatalf("ListBotsUsingLLMEndpoint(admin, ep1) = %+v, want [bot1 UsesTasks=true]", epRefs1)
	}

	// Verify ListLLMGrantsForModel counts bob's bot referencing mA via task_llm_model_id.
	grants, err := st.ListLLMGrantsForModel(ctx, admin.ID, mA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 1 || grants[0].BotCount != 1 {
		t.Fatalf("ListLLMGrantsForModel(mA) = %+v, want 1 grant with BotCount=1", grants)
	}
	_ = bobBot

	// Delete mA with reset_bots=true: parent bots' task_llm_model_id must clear,
	// while taskPinnedA.LLMModelID must remain intact!
	if err := st.DeleteLLMModel(ctx, admin.ID, mA.ID, true); err != nil {
		t.Fatalf("DeleteLLMModel(mA, resetBots=true): %v", err)
	}
	gotBot1, err := st.GetBot(ctx, bot1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBot1.TaskLLMModelID != "" {
		t.Fatalf("bot1.TaskLLMModelID = %q, want empty after DeleteLLMModel resetBots", gotBot1.TaskLLMModelID)
	}
	if gotBot1.LLMModelID != mB.ID {
		t.Fatalf("bot1.LLMModelID = %q, want untouched %q", gotBot1.LLMModelID, mB.ID)
	}
	// Grantee's bot belongs to bob, not admin, so admin's reset_bots must NOT
	// silently rewrite bob's bot (bob's tasks fall back with notice instead).
	gotBobBot, err := st.GetBot(ctx, bobBot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBobBot.TaskLLMModelID != mA.ID {
		t.Fatalf("bobBot.TaskLLMModelID = %q, want untouched %q (grantee bot)", gotBobBot.TaskLLMModelID, mA.ID)
	}
	gotTaskA, err := st.GetBot(ctx, taskPinnedA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotTaskA.LLMModelID != mA.ID {
		t.Fatalf("taskPinnedA.LLMModelID = %q, want preserved %q", gotTaskA.LLMModelID, mA.ID)
	}

	// Delete ep2 (owning mB) with reset_bots=true: bot2's chat/vision/task defaults clear,
	// while taskPinnedB.LLMModelID remains intact!
	if err := st.DeleteLLMEndpoint(ctx, admin.ID, ep2.ID, true); err != nil {
		t.Fatalf("DeleteLLMEndpoint(ep2, resetBots=true): %v", err)
	}
	gotBot2, err := st.GetBot(ctx, bot2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBot2.LLMModelID != "" || gotBot2.VisionLLMModelID != "" || gotBot2.TaskLLMModelID != "" {
		t.Fatalf("bot2 model columns not cleared after DeleteLLMEndpoint resetBots: %+v", gotBot2)
	}
	gotTaskB, err := st.GetBot(ctx, taskPinnedB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotTaskB.LLMModelID != mB.ID {
		t.Fatalf("taskPinnedB.LLMModelID = %q, want preserved %q", gotTaskB.LLMModelID, mB.ID)
	}
}

func TestTaskModelsUpgradeFromMasterAndIntegrationReachIdenticalSchema(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	fresh, err := Open(filepath.Join(dir, "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	wantSnap := snapshotSQLiteSchema(t, fresh.db)
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. Simulate master (21b2703): strip Matrix, llm_usage_*, AND the 3 new bots columns.
	masterPath := filepath.Join(dir, "master-21b2703.db")
	masterDB, err := Open(masterPath)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := masterDB.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	podM, err := masterDB.CreatePod(ctx, model.Pod{Slug: "mpod", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	botM, err := masterDB.CreateBot(ctx, model.Bot{PodID: podM.ID, Name: "mbot", LLMModelID: "m-1"})
	if err != nil {
		t.Fatal(err)
	}
	taskM, err := masterDB.CreateTask(ctx, model.Bot{PodID: podM.ID, ParentBotID: botM.ID, TaskTitle: "legacy task"})
	if err != nil {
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
		`DROP INDEX IF EXISTS idx_llm_usage_events_spender`,
		`DROP INDEX IF EXISTS idx_llm_usage_events_owner`,
		`DROP INDEX IF EXISTS idx_llm_usage_events_day`,
		`DROP INDEX IF EXISTS idx_llm_usage_daily_spender`,
		`DROP INDEX IF EXISTS idx_llm_usage_daily_owner`,
		`DROP TABLE IF EXISTS llm_usage_events`,
		`DROP TABLE IF EXISTS llm_usage_daily`,
		`ALTER TABLE bots DROP COLUMN task_llm_model_id`,
		`ALTER TABLE bots DROP COLUMN task_share_parent_context`,
		`ALTER TABLE bots DROP COLUMN task_fallback_noticed_key`,
		`ALTER TABLE bots DROP COLUMN holds_parent_context`,
	} {
		if _, err := masterDB.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("downgrade master (%s): %v", stmt, err)
		}
	}
	if err := masterDB.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Simulate integration (5572196): Matrix + llm_usage_* present; strip only the 3 new bots columns.
	integPath := filepath.Join(dir, "integration-5572196.db")
	integDB, err := Open(integPath)
	if err != nil {
		t.Fatal(err)
	}
	uInt, err := integDB.CreateUser(ctx, model.User{ID: "u-int", Username: "integ", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	podI, err := integDB.CreatePod(ctx, model.Pod{Slug: "ipod", OwnerUserID: uInt.ID, CreatedBy: uInt.ID})
	if err != nil {
		t.Fatal(err)
	}
	botI, err := integDB.CreateBot(ctx, model.Bot{PodID: podI.ID, Name: "ibot", LLMModelID: "m-2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := integDB.CompleteMatrixLink(ctx, model.MatrixLink{UserID: uInt.ID, MXID: "@integ:example.com", VerifiedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE bots DROP COLUMN task_llm_model_id`,
		`ALTER TABLE bots DROP COLUMN task_share_parent_context`,
		`ALTER TABLE bots DROP COLUMN task_fallback_noticed_key`,
		`ALTER TABLE bots DROP COLUMN holds_parent_context`,
	} {
		if _, err := integDB.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("downgrade integration (%s): %v", stmt, err)
		}
	}
	if err := integDB.Close(); err != nil {
		t.Fatal(err)
	}

	// 3. Upgrade both twice (idempotency) and verify exact schema convergence + preserved data.
	for attempt := 1; attempt <= 2; attempt++ {
		upM, err := Open(masterPath)
		if err != nil {
			t.Fatalf("upgrade master attempt %d: %v", attempt, err)
		}
		assertSchemaEqual(t, fmt.Sprintf("master->task-models attempt %d", attempt), snapshotSQLiteSchema(t, upM.db), wantSnap)
		if got, err := upM.GetBot(ctx, taskM.ID); err != nil || got.TaskTitle != "legacy task" || got.LLMModelID != "" {
			t.Fatalf("upgraded master task mismatch: %+v err=%v", got, err)
		}
		if attempt == 1 {
			b, err := upM.GetBot(ctx, botM.ID)
			if err != nil {
				t.Fatal(err)
			}
			b.TaskLLMModelID = "m-task"
			if _, err := upM.UpdateBot(ctx, b); err != nil {
				t.Fatalf("UpdateBot on upgraded master: %v", err)
			}
		}
		if err := upM.Close(); err != nil {
			t.Fatal(err)
		}

		upI, err := Open(integPath)
		if err != nil {
			t.Fatalf("upgrade integration attempt %d: %v", attempt, err)
		}
		assertSchemaEqual(t, fmt.Sprintf("integration->task-models attempt %d", attempt), snapshotSQLiteSchema(t, upI.db), wantSnap)
		if got, err := upI.GetBot(ctx, botI.ID); err != nil || got.LLMModelID != "m-2" {
			t.Fatalf("upgraded integration bot mismatch: %+v err=%v", got, err)
		}
		if err := upI.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
