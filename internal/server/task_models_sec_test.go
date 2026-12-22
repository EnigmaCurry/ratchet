package server

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestSec165EncryptedPodNonOwnerConfirmAndArchiveRestore verifies D1 & D6a:
//   - D1a: task_share_parent_context may be turned ON only by the Pod owner, on
//     any Pod (encrypted or unencrypted), with no admin fallback and no editor fallback.
//   - D1b: on an encrypted Pod, any cross-endpoint bot task model or task model
//     pin is owner-only (403 for non-owners, even admins) and requires
//     confirm_cross_endpoint (409 for owner without confirmation). On an
//     unencrypted Pod, an editor may pick a cross-endpoint task model (valid
//     for owner & editor) when task_share_parent_context stays false.
//   - D1c: archive restore onto an encrypted Pod clears cross-endpoint
//     bot.TaskLLMModelID, task.LLMModelID, and TaskShareParentContext with
//     warnings while preserving same-endpoint task models; unencrypted restore
//     preserves cross-endpoint models after re-validation.
//   - D1d: PUT /api/bots/{id} on a locked encrypted Pod returns 423 Locked
//     before any 409 confirmation or 403 owner check.
func TestSec165EncryptedPodNonOwnerConfirmAndArchiveRestore(t *testing.T) {
	ctx := context.Background()
	srv, st, _, v, admin, editor, doReq := setupTaskModelsServerFixture(t)

	// Add a second admin who is NOT the Pod owner (only PodRoleEditor) to prove
	// there is no admin fallback for Pod-owner-only cross-endpoint controls.
	otherAdmin, err := st.CreateUser(ctx, model.User{ID: "u-admin2", Username: "admin2", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:19301/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:19302/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", DisplayName: "Model A", SupportsTools: true, Enabled: true})
	mA2, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a2", DisplayName: "Model A2", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "Model B", SupportsTools: true, Enabled: true})

	// Owner shares mA, mA2, and mB with both editor and otherAdmin.
	for _, grantee := range []string{editor.ID, otherAdmin.ID} {
		_, _ = st.GrantLLMModel(ctx, grantee, admin.ID, mA.ID)
		_, _ = st.GrantLLMModel(ctx, grantee, admin.ID, mA2.ID)
		_, _ = st.GrantLLMModel(ctx, grantee, admin.ID, mB.ID)
	}

	// --- Encrypted Pod owned by admin ---
	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-enc-sec", Slug: "enc-sec", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	v.UnlockPodWithDEK(pod, bytes.Repeat([]byte{0x55}, 32))
	if err := st.SetPodMember(ctx, pod.ID, editor.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodMember(ctx, pod.ID, otherAdmin.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "vaultbot", LLMModelID: mA.ID})
	if err != nil {
		t.Fatal(err)
	}

	// Both regular editor and non-owner admin must get 403 on encrypted cross-endpoint
	// mutations and on task_share_parent_context, even when confirm_cross_endpoint=true.
	for _, actorUser := range []model.User{editor, otherAdmin} {
		rr := doReq(actorUser.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
			"task_llm_model_id":         mB.ID,
			"task_share_parent_context": true,
			"confirm_cross_endpoint":    true,
		})
		if rr.Code != http.StatusForbidden {
			t.Fatalf("D1a-PUT (%s) expected 403, got %d: %s", actorUser.Username, rr.Code, rr.Body.String())
		}

		// Cross-endpoint task model alone (without sharing) on encrypted Pod is also owner-only (403).
		rrCrossOnly := doReq(actorUser.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
			"task_llm_model_id":      mB.ID,
			"confirm_cross_endpoint": true,
		})
		if rrCrossOnly.Code != http.StatusForbidden {
			t.Fatalf("D1b-PUT-cross (%s) expected 403, got %d: %s", actorUser.Username, rrCrossOnly.Code, rrCrossOnly.Body.String())
		}

		// Creating a cross-endpoint task on encrypted Pod is owner-only (403).
		rrTask := doReq(actorUser.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{
			"title":                  "exfil-task",
			"llm_model_id":           mB.ID,
			"confirm_cross_endpoint": true,
		})
		if rrTask.Code != http.StatusForbidden {
			t.Fatalf("D1b-POST-task (%s) expected 403, got %d: %s", actorUser.Username, rrTask.Code, rrTask.Body.String())
		}

		// Creating a bot with cross-endpoint task model or sharing on encrypted Pod is owner-only (403).
		rrBot := doReq(actorUser.Username, http.MethodPost, "/api/pods/"+pod.ID+"/bots", map[string]any{
			"name":                      "editor-bot-" + actorUser.Username,
			"llm_model_id":              mA.ID,
			"task_llm_model_id":         mB.ID,
			"task_share_parent_context": true,
			"confirm_cross_endpoint":    true,
		})
		if rrBot.Code != http.StatusForbidden {
			t.Fatalf("D1b-POST-bot (%s) expected 403, got %d: %s", actorUser.Username, rrBot.Code, rrBot.Body.String())
		}

		// Same-endpoint task model on encrypted Pod is still allowed for an editor.
		rrSame := doReq(actorUser.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
			"task_llm_model_id": mA2.ID,
		})
		if rrSame.Code != http.StatusOK {
			t.Fatalf("same-endpoint PUT (%s) expected 200, got %d: %s", actorUser.Username, rrSame.Code, rrSame.Body.String())
		}
	}

	// --- Unencrypted Pod owned by admin ---
	plainPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-plain-sec", Slug: "plain-sec", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodMember(ctx, plainPod.ID, editor.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodMember(ctx, plainPod.ID, otherAdmin.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	plainBot, err := st.CreateBot(ctx, model.Bot{PodID: plainPod.ID, Name: "plainbot", LLMModelID: mA.ID})
	if err != nil {
		t.Fatal(err)
	}

	// D1a on unencrypted Pod: non-owner (editor AND non-owner admin) CANNOT enable task_share_parent_context (403).
	for _, actorUser := range []model.User{editor, otherAdmin} {
		rrShare := doReq(actorUser.Username, http.MethodPut, "/api/bots/"+plainBot.ID, map[string]any{
			"task_share_parent_context": true,
		})
		if rrShare.Code != http.StatusForbidden {
			t.Fatalf("D1a unencrypted PUT share (%s) expected 403, got %d: %s", actorUser.Username, rrShare.Code, rrShare.Body.String())
		}
		rrCreateShare := doReq(actorUser.Username, http.MethodPost, "/api/pods/"+plainPod.ID+"/bots", map[string]any{
			"name":                      "plain-share-" + actorUser.Username,
			"llm_model_id":              mA.ID,
			"task_share_parent_context": true,
		})
		if rrCreateShare.Code != http.StatusForbidden {
			t.Fatalf("D1a unencrypted POST share (%s) expected 403, got %d: %s", actorUser.Username, rrCreateShare.Code, rrCreateShare.Body.String())
		}
	}
	// D1b on unencrypted Pod: editor MAY pick a cross-endpoint task model (without sharing) when valid for owner & editor.
	if rr := doReq(editor.Username, http.MethodPut, "/api/bots/"+plainBot.ID, map[string]any{
		"task_llm_model_id": mB.ID,
	}); rr.Code != http.StatusOK {
		t.Fatalf("D1b unencrypted editor cross-endpoint bot task model expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(editor.Username, http.MethodPost, "/api/bots/"+plainBot.ID+"/tasks", map[string]any{
		"title":        "editor-plain-cross",
		"llm_model_id": mB.ID,
	}); rr.Code != http.StatusCreated {
		t.Fatalf("D1b unencrypted editor cross-endpoint task expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	// Owner CAN enable task_share_parent_context on unencrypted Pod without confirm_cross_endpoint.
	if rr := doReq(admin.Username, http.MethodPut, "/api/bots/"+plainBot.ID, map[string]any{
		"task_share_parent_context": true,
	}); rr.Code != http.StatusOK {
		t.Fatalf("owner enabling share on unencrypted Pod expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// --- D1d: Locked encrypted Pod PUT returns 423 BEFORE 409 or 403 ---
	v.LockPod(pod.ID)
	for _, actorUser := range []model.User{admin, editor} {
		rrLocked := doReq(actorUser.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
			"task_llm_model_id":         mB.ID,
			"task_share_parent_context": true,
		})
		if rrLocked.Code != http.StatusLocked {
			t.Fatalf("D1d locked PUT (%s) expected 423 Locked, got %d: %s", actorUser.Username, rrLocked.Code, rrLocked.Body.String())
		}
		rrLockedTask := doReq(actorUser.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{
			"title":        "locked-task",
			"llm_model_id": mB.ID,
		})
		if rrLockedTask.Code != http.StatusLocked {
			t.Fatalf("D1d locked POST task (%s) expected 423 Locked, got %d: %s", actorUser.Username, rrLockedTask.Code, rrLockedTask.Body.String())
		}
	}

	// --- D1c: Archive restore onto encrypted Pod clears cross-endpoint bot & task models + sharing with warnings,
	// while keeping same-endpoint task models; unencrypted restore keeps cross-endpoint models.
	v.UnlockPodWithDEK(pod, bytes.Repeat([]byte{0x55}, 32))
	manifest := podArchiveManifest{
		Version:     1,
		SourcePodID: "pod-src",
		Bots: []podArchiveBotBundle{
			{
				Bot: model.Bot{
					ID:                     "arch-bot-cross",
					Name:                   "imported-cross",
					DisplayName:            "Imported Cross",
					LLMModelID:             mA.ID,
					TaskLLMModelID:         mB.ID, // cross-endpoint -> cleared on encrypted Pod
					TaskShareParentContext: true,  // cleared on encrypted Pod
				},
			},
			{
				Bot: model.Bot{
					ID:             "arch-bot-same",
					Name:           "imported-same",
					DisplayName:    "Imported Same",
					LLMModelID:     mA.ID,
					TaskLLMModelID: mA2.ID, // same-endpoint -> preserved on encrypted Pod
				},
			},
		},
		Tasks: []podArchiveBotBundle{
			{
				Bot: model.Bot{
					ID:          "arch-task-cross",
					ParentBotID: "arch-bot-cross",
					Kind:        model.BotKindTask,
					TaskTitle:   "Imported Cross Task",
					TaskStatus:  model.TaskStatusOpen,
					TaskSeq:     1,
					TaskOrigin:  model.TaskOriginUser,
					TaskMode:    model.TaskModeOpenEnded,
					LLMModelID:  mB.ID, // cross-endpoint -> cleared on encrypted Pod
				},
			},
			{
				Bot: model.Bot{
					ID:          "arch-task-same",
					ParentBotID: "arch-bot-same",
					Kind:        model.BotKindTask,
					TaskTitle:   "Imported Same Task",
					TaskStatus:  model.TaskStatusOpen,
					TaskSeq:     1,
					TaskOrigin:  model.TaskOriginUser,
					TaskMode:    model.TaskModeOpenEnded,
					LLMModelID:  mA2.ID, // same-endpoint -> preserved
				},
			},
		},
	}
	_, warnings, rerr := srv.restorePodArchive(ctx, pod, manifest)
	if rerr != nil {
		t.Fatalf("restorePodArchive (encrypted): %v", rerr)
	}
	joinedWarn := strings.Join(warnings, "\n")
	for _, want := range []string{"cross-endpoint task model cleared", "cross-endpoint parent context sharing cleared"} {
		if !strings.Contains(joinedWarn, want) {
			t.Fatalf("expected restore warning containing %q, got: %v", want, warnings)
		}
	}
	impCross, err := st.GetBotByPodAndName(ctx, pod.ID, "imported-cross")
	if err != nil {
		t.Fatal(err)
	}
	if impCross.TaskShareParentContext {
		t.Fatalf("encrypted restore must clear TaskShareParentContext")
	}
	if impCross.TaskLLMModelID != "" {
		t.Fatalf("encrypted restore must clear cross-endpoint bot.TaskLLMModelID, got %q", impCross.TaskLLMModelID)
	}
	crossTasks, _ := st.ListTasksByParent(ctx, impCross.ID)
	if len(crossTasks) != 1 || crossTasks[0].LLMModelID != "" {
		t.Fatalf("encrypted restore must clear cross-endpoint task.LLMModelID, got %+v", crossTasks)
	}
	impSame, err := st.GetBotByPodAndName(ctx, pod.ID, "imported-same")
	if err != nil {
		t.Fatal(err)
	}
	if impSame.TaskLLMModelID != mA2.ID {
		t.Fatalf("encrypted restore should preserve same-endpoint bot.TaskLLMModelID=%q, got %q", mA2.ID, impSame.TaskLLMModelID)
	}
	sameTasks, _ := st.ListTasksByParent(ctx, impSame.ID)
	if len(sameTasks) != 1 || sameTasks[0].LLMModelID != mA2.ID {
		t.Fatalf("encrypted restore should preserve same-endpoint task.LLMModelID=%q, got %+v", mA2.ID, sameTasks)
	}

	// Unencrypted Pod archive restore preserves cross-endpoint models after re-validation.
	_, _, rerr = srv.restorePodArchive(ctx, plainPod, manifest)
	if rerr != nil {
		t.Fatalf("restorePodArchive (unencrypted): %v", rerr)
	}
	plainImpCross, err := st.GetBotByPodAndName(ctx, plainPod.ID, "imported-cross")
	if err != nil {
		t.Fatal(err)
	}
	if plainImpCross.TaskLLMModelID != mB.ID {
		t.Fatalf("unencrypted restore should preserve valid cross-endpoint bot.TaskLLMModelID=%q, got %q", mB.ID, plainImpCross.TaskLLMModelID)
	}
	plainCrossTasks, _ := st.ListTasksByParent(ctx, plainImpCross.ID)
	if len(plainCrossTasks) != 1 || plainCrossTasks[0].LLMModelID != mB.ID {
		t.Fatalf("unencrypted restore should preserve valid cross-endpoint task.LLMModelID=%q, got %+v", mB.ID, plainCrossTasks)
	}
}

// TestSec165AuthorizationIDORAndNoLeak verifies:
//   - PodRoleEditor cannot assign owner's unshared model (400, identical msg to nonexistent ID)
//   - PodRoleEditor cannot assign editor's own model (not owned/granted to Pod owner) -> 400
//   - PodRoleViewer cannot mutate bot/create task -> 404
//   - Outsider cannot read/mutate -> 404
//   - Task mutation rejects llm_model_id, task_llm_model_id, task_share_parent_context, confirm_cross_endpoint -> 400
//   - Non-owner views never leak inaccessible model name, wire ID, endpoint, or grantor
func TestSec165AuthorizationIDORAndNoLeak(t *testing.T) {
	ctx := context.Background()
	_, st, _, _, admin, editor, doReq := setupTaskModelsServerFixture(t)

	viewer, _ := st.CreateUser(ctx, model.User{ID: "u-viewer", Username: "viewer", Role: model.UserRoleUser})
	outsider, _ := st.CreateUser(ctx, model.User{ID: "u-outsider", Username: "outsider", Role: model.UserRoleUser})

	epAdmin, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "AdminSecretEP", BaseURL: "http://127.0.0.1:19401/v1", Enabled: true})
	mAdminPriv, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epAdmin.ID, OwnerUserID: admin.ID, ModelID: "secret-wire-admin", DisplayName: "TopSecretAdminModel", SupportsTools: true, Enabled: true})

	epEditor, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: editor.ID, Name: "EditorExfilEP", BaseURL: "https://example.com/v1", Enabled: true})
	mEditorOwn, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epEditor.ID, OwnerUserID: editor.ID, ModelID: "editor-exfil-wire", DisplayName: "EditorExfilModel", SupportsTools: true, Enabled: true})

	pod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-shared", Slug: "shared", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	_ = st.SetPodMember(ctx, pod.ID, editor.ID, model.PodRoleEditor)
	_ = st.SetPodMember(ctx, pod.ID, viewer.ID, model.PodRoleViewer)

	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "helper", LLMModelID: mAdminPriv.ID, TaskLLMModelID: mAdminPriv.ID})

	// 1. Editor cannot assign admin's unshared model; error matches nonexistent UUID (no oracle).
	rrPriv := doReq(editor.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{"title": "t1", "llm_model_id": mAdminPriv.ID})
	rrFake := doReq(editor.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{"title": "t2", "llm_model_id": "00000000-0000-0000-0000-000000000000"})
	if rrPriv.Code != http.StatusBadRequest || rrFake.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for both priv and nonexistent: priv=%d fake=%d", rrPriv.Code, rrFake.Code)
	}
	if rrPriv.Body.String() != rrFake.Body.String() {
		t.Fatalf("IDOR oracle mismatch: priv=%q fake=%q", rrPriv.Body.String(), rrFake.Body.String())
	}

	// 2. Editor cannot assign editor's OWN model onto admin's bot/task (no exfiltration to editor's endpoint).
	rrExfilTask := doReq(editor.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{"title": "t3", "llm_model_id": mEditorOwn.ID})
	if rrExfilTask.Code != http.StatusBadRequest {
		t.Fatalf("editor assigned own model to admin's task: %d %s", rrExfilTask.Code, rrExfilTask.Body.String())
	}
	rrExfilBot := doReq(editor.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"task_llm_model_id": mEditorOwn.ID})
	if rrExfilBot.Code != http.StatusBadRequest {
		t.Fatalf("editor assigned own model to admin's bot: %d %s", rrExfilBot.Code, rrExfilBot.Body.String())
	}

	// 3. Viewer & outsider cannot mutate; outsider cannot read.
	if rr := doReq(viewer.Username, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"task_llm_model_id": ""}); rr.Code != http.StatusNotFound {
		t.Fatalf("viewer PUT bot expected 404, got %d", rr.Code)
	}
	if rr := doReq(viewer.Username, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{"title": "v"}); rr.Code != http.StatusNotFound {
		t.Fatalf("viewer POST task expected 404, got %d", rr.Code)
	}
	if rr := doReq(outsider.Username, http.MethodGet, "/api/bots/"+bot.ID, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("outsider GET bot expected 404, got %d", rr.Code)
	}

	// 4. Viewer GET bot/tasks leaks NO model name, wire ID, endpoint name/URL, or grantor.
	rrView := doReq(viewer.Username, http.MethodGet, "/api/bots/"+bot.ID, nil)
	if rrView.Code != http.StatusOK {
		t.Fatalf("viewer GET bot: %d %s", rrView.Code, rrView.Body.String())
	}
	for _, secret := range []string{"TopSecretAdminModel", "secret-wire-admin", "AdminSecretEP", "19401"} {
		if strings.Contains(rrView.Body.String(), secret) {
			t.Fatalf("viewer GET bot leaked %q: %s", secret, rrView.Body.String())
		}
	}

	// 5. PUT on task rejects all model/policy mutation fields.
	task, err := st.CreateTask(ctx, model.Bot{ParentBotID: bot.ID, TaskTitle: "immutable-task", LLMModelID: mAdminPriv.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"llm_model_id", "task_llm_model_id", "task_share_parent_context", "confirm_cross_endpoint"} {
		rrMut := doReq(admin.Username, http.MethodPut, "/api/bots/"+task.ID, map[string]any{field: "anything"})
		if rrMut.Code != http.StatusBadRequest {
			t.Fatalf("PUT task field %s expected 400, got %d: %s", field, rrMut.Code, rrMut.Body.String())
		}
	}
}
