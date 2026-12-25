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
	_, warnings, rerr := srv.restorePodArchive(ctx, pod, manifest, nil)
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
	_, _, rerr = srv.restorePodArchive(ctx, plainPod, manifest, nil)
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

// TestSec165R2EditorParentChatSwitchAndShareCarryover verifies R2 #2 end-to-end:
//   - R2-D2a-pair: on an encrypted Pod, changing parent's llm_model_id from EP-A->EP-C
//     while task=EP-B & share=true is owner-only (403 for editor) and requires
//     confirm_cross_endpoint (409 for owner without confirm, 200 with confirm).
//   - R2-D2a-pinned-task: on an encrypted Pod, changing parent's llm_model_id from
//     EP-A->EP-B when an OPEN child task is pinned to EP-A is owner-only (403) +
//     confirm (409), whereas once that pinned task is CLOSED it no longer blocks.
//   - R2-share-off: editor turning task_share_parent_context OFF succeeds (200).
//   - R2-D2b-PUT / POST-task: on an unencrypted Pod where share=true is already set,
//     a non-owner editor CANNOT switch task_llm_model_id to EP-C (403) or create a
//     task pinned to EP-C (403), nor switch parent llm_model_id to EP-C (403).
func TestSec165R2EditorParentChatSwitchAndShareCarryover(t *testing.T) {
	ctx := context.Background()
	_, st, _, v, admin, editor, doReq := setupTaskModelsServerFixture(t)

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:19701/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:19702/v1", Enabled: true})
	epC, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-C", BaseURL: "http://127.0.0.1:19703/v1", Enabled: true})
	mA1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a1", DisplayName: "A1", SupportsTools: true, Enabled: true})
	mA2, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a2", DisplayName: "A2", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "B", SupportsTools: true, Enabled: true})
	mC, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epC.ID, OwnerUserID: admin.ID, ModelID: "m-c", DisplayName: "C", SupportsTools: true, Enabled: true})

	for _, mid := range []string{mA1.ID, mA2.ID, mB.ID, mC.ID} {
		_, _ = st.GrantLLMModel(ctx, editor.ID, admin.ID, mid)
	}

	// --- Part 1: Encrypted Pod parent llm_model_id switches ---
	encPod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-enc-r2", Slug: "enc-r2", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: true})
	v.UnlockPodWithDEK(encPod, bytes.Repeat([]byte{0x66}, 32))
	_ = st.SetPodMember(ctx, encPod.ID, editor.ID, model.PodRoleEditor)

	// Case 1a: Bot has EP-A chat + EP-B task + share=true.
	// Changing parent llm_model_id EP-A -> EP-C creates a new cross pair (EP-C, EP-B).
	bot1, _ := st.CreateBot(ctx, model.Bot{
		PodID:                  encPod.ID,
		Name:                   "encbot1",
		LLMModelID:             mA1.ID,
		TaskLLMModelID:         mB.ID,
		TaskShareParentContext: true,
	})
	if rr := doReq(editor.Username, http.MethodPut, "/api/bots/"+bot1.ID, map[string]any{
		"llm_model_id":           mC.ID,
		"confirm_cross_endpoint": true,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("R2-D2a-pair editor expected 403, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(admin.Username, http.MethodPut, "/api/bots/"+bot1.ID, map[string]any{
		"llm_model_id": mC.ID,
	}); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "cross_endpoint_confirmation_required") {
		t.Fatalf("R2-D2a-pair owner without confirm expected 409, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(admin.Username, http.MethodPut, "/api/bots/"+bot1.ID, map[string]any{
		"llm_model_id":           mC.ID,
		"confirm_cross_endpoint": true,
	}); rr.Code != http.StatusOK {
		t.Fatalf("R2-D2a-pair owner with confirm expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Case 1b: Bot has EP-A chat, empty task_llm_model_id, and an OPEN task pinned to EP-A (mA2).
	// Moving parent llm_model_id EP-A -> EP-B turns the open pinned task cross-endpoint.
	bot2, _ := st.CreateBot(ctx, model.Bot{
		PodID:      encPod.ID,
		Name:       "encbot2",
		LLMModelID: mA1.ID,
	})
	pinnedTask, err := st.CreateTask(ctx, model.Bot{ParentBotID: bot2.ID, TaskTitle: "pinned-same-ep", LLMModelID: mA2.ID, TaskStatus: model.TaskStatusOpen})
	if err != nil {
		t.Fatal(err)
	}
	if rr := doReq(editor.Username, http.MethodPut, "/api/bots/"+bot2.ID, map[string]any{
		"llm_model_id":           mB.ID,
		"confirm_cross_endpoint": true,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("R2-D2a-pinned-task editor expected 403, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(admin.Username, http.MethodPut, "/api/bots/"+bot2.ID, map[string]any{
		"llm_model_id": mB.ID,
	}); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "cross_endpoint_confirmation_required") {
		t.Fatalf("R2-D2a-pinned-task owner without confirm expected 409, got %d: %s", rr.Code, rr.Body.String())
	}
	// Closing that pinned task means no open task crosses endpoints anymore -> editor allowed (200).
	if _, err := st.CloseTask(ctx, pinnedTask.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if rr := doReq(editor.Username, http.MethodPut, "/api/bots/"+bot2.ID, map[string]any{
		"llm_model_id": mB.ID,
	}); rr.Code != http.StatusOK {
		t.Fatalf("closed pinned task should not block parent model change, got %d: %s", rr.Code, rr.Body.String())
	}

	// Case 1c: Turning share OFF by editor (tightening security) -> allowed (200).
	if rr := doReq(editor.Username, http.MethodPut, "/api/bots/"+bot1.ID, map[string]any{
		"task_share_parent_context": false,
	}); rr.Code != http.StatusOK {
		t.Fatalf("editor turning share OFF expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// --- Part 2: Unencrypted Pod where share=true already set by owner ---
	plainPod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-plain-r2", Slug: "plain-r2", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: false})
	_ = st.SetPodMember(ctx, plainPod.ID, editor.ID, model.PodRoleEditor)
	plainBot, _ := st.CreateBot(ctx, model.Bot{
		PodID:                  plainPod.ID,
		Name:                   "plainbot",
		LLMModelID:             mA1.ID,
		TaskLLMModelID:         mB.ID,
		TaskShareParentContext: true, // owner opted in for EP-B
	})

	// Editor switching task_llm_model_id EP-B -> EP-C while share=true -> 403!
	if rr := doReq(editor.Username, http.MethodPut, "/api/bots/"+plainBot.ID, map[string]any{
		"task_llm_model_id": mC.ID,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("R2-D2b-PUT task switch expected 403, got %d: %s", rr.Code, rr.Body.String())
	}
	// Editor switching parent llm_model_id EP-A -> EP-C while share=true -> 403!
	if rr := doReq(editor.Username, http.MethodPut, "/api/bots/"+plainBot.ID, map[string]any{
		"llm_model_id": mC.ID,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("R2-D2b-PUT parent switch expected 403, got %d: %s", rr.Code, rr.Body.String())
	}
	// Editor creating a task pinned to EP-C while share=true -> 403!
	if rr := doReq(editor.Username, http.MethodPost, "/api/bots/"+plainBot.ID+"/tasks", map[string]any{
		"title":        "exfil-to-c",
		"llm_model_id": mC.ID,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("R2-D2b-POST-task expected 403, got %d: %s", rr.Code, rr.Body.String())
	}
	// Owner CAN do both without confirm_cross_endpoint on an unencrypted Pod!
	if rr := doReq(admin.Username, http.MethodPut, "/api/bots/"+plainBot.ID, map[string]any{
		"task_llm_model_id": mC.ID,
	}); rr.Code != http.StatusOK {
		t.Fatalf("owner switching task model on unencrypted Pod with share=true expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(admin.Username, http.MethodPost, "/api/bots/"+plainBot.ID+"/tasks", map[string]any{
		"title":        "owner-to-c",
		"llm_model_id": mC.ID,
	}); rr.Code != http.StatusCreated {
		t.Fatalf("owner creating task on unencrypted Pod with share=true expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestSec165R2CrossEndpointPolicyMatrix table-tests the single shared
// evaluateCrossEndpointPolicy function across all R1 and R2 cases.
func TestSec165R2CrossEndpointPolicyMatrix(t *testing.T) {
	ctx := context.Background()
	_, st, _, _, admin, _, _ := setupTaskModelsServerFixture(t)

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:19801/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:19802/v1", Enabled: true})
	epC, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-C", BaseURL: "http://127.0.0.1:19803/v1", Enabled: true})
	mA1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "a1", SupportsTools: true, Enabled: true})
	mA2, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "a2", SupportsTools: true, Enabled: true})
	mB1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "b1", SupportsTools: true, Enabled: true})
	mB2, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "b2", SupportsTools: true, Enabled: true})
	mC, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epC.ID, OwnerUserID: admin.ID, ModelID: "c1", SupportsTools: true, Enabled: true})

	cases := []struct {
		name       string
		in         crossEndpointPolicyInput
		wantStatus int // 0 = Allowed
	}{
		{
			name: "enc_editor_new_cross_task_model_refused",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: false, ConfirmCrossEndpoint: true,
				Before: crossEndpointState{ParentChatModelID: mA1.ID},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "enc_owner_new_cross_task_model_needs_confirm",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: true, ConfirmCrossEndpoint: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID},
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "enc_owner_new_cross_task_model_confirmed",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: true, ConfirmCrossEndpoint: true,
				Before: crossEndpointState{ParentChatModelID: mA1.ID},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID},
			},
			wantStatus: 0,
		},
		{
			name: "enc_editor_same_endpoint_task_model_allowed",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mA2.ID},
			},
			wantStatus: 0,
		},
		{
			name: "enc_editor_parent_chat_switch_changes_cross_pair_refused",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: false, ConfirmCrossEndpoint: true,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true},
				After:  crossEndpointState{ParentChatModelID: mC.ID, BotTaskModelID: mB1.ID, Share: true},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "enc_owner_parent_chat_switch_changes_cross_pair_needs_confirm",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: true, ConfirmCrossEndpoint: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true},
				After:  crossEndpointState{ParentChatModelID: mC.ID, BotTaskModelID: mB1.ID, Share: true},
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "enc_editor_parent_switch_makes_open_pinned_task_cross_refused",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: false, ConfirmCrossEndpoint: true,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, OpenPinnedTasks: []pinnedTaskModel{{TaskID: "t1", ModelID: mA2.ID}}},
				After:  crossEndpointState{ParentChatModelID: mB1.ID, OpenPinnedTasks: []pinnedTaskModel{{TaskID: "t1", ModelID: mA2.ID}}},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "enc_unrelated_edit_same_cross_pair_allowed",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true},
			},
			wantStatus: 0,
		},
		{
			name: "enc_same_cross_endpoint_different_model_on_epB_allowed",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB2.ID},
			},
			wantStatus: 0,
		},
		{
			name: "enc_editor_turning_share_off_allowed",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: false},
			},
			wantStatus: 0,
		},
		{
			name: "plain_editor_enabling_share_refused",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: false, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, Share: false},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, Share: true},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "plain_editor_cross_task_model_share_off_allowed",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: false, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, Share: false},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: false},
			},
			wantStatus: 0,
		},
		{
			name: "plain_editor_cross_task_model_change_while_share_on_refused",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: false, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mC.ID, Share: true},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "plain_editor_new_cross_pinned_task_while_share_on_refused",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: false, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true, OpenPinnedTasks: []pinnedTaskModel{{TaskID: "new", ModelID: mC.ID}}},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "plain_editor_turning_share_off_and_switching_task_model_allowed",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: false, ActorIsOwner: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mB1.ID, Share: true},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: mC.ID, Share: false},
			},
			wantStatus: 0,
		},
		{
			name: "unknown_endpoint_fails_closed_on_encrypted_pod",
			in: crossEndpointPolicyInput{
				OwnerUserID: admin.ID, PodEncrypted: true, ActorIsOwner: true, ConfirmCrossEndpoint: false,
				Before: crossEndpointState{ParentChatModelID: mA1.ID},
				After:  crossEndpointState{ParentChatModelID: mA1.ID, BotTaskModelID: "missing-model"},
			},
			wantStatus: http.StatusConflict,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec := evaluateCrossEndpointPolicy(ctx, st, tc.in)
			if tc.wantStatus == 0 {
				if !dec.Allowed || dec.StatusCode != 0 {
					t.Fatalf("got Allowed=%v Status=%d Reason=%q, want Allowed", dec.Allowed, dec.StatusCode, dec.Reason)
				}
			} else {
				if dec.Allowed || dec.StatusCode != tc.wantStatus {
					t.Fatalf("got Allowed=%v Status=%d Reason=%q, want Status=%d", dec.Allowed, dec.StatusCode, dec.Reason, tc.wantStatus)
				}
				if strings.TrimSpace(dec.Reason) == "" {
					t.Fatalf("expected non-empty user-facing Reason for Status=%d", dec.StatusCode)
				}
			}
		})
	}
}

// TestSec165R3ReopenTaskBypassesCrossEndpointPolicy verifies R3-D2 (BLOCKING):
// Reopening a closed pinned cross-endpoint task via POST /api/bots/{taskID}/reopen
// (or auto-reopening via POST /api/bots/{taskID}/messages) MUST enforce
// evaluateCrossEndpointPolicy:
//   - Locked encrypted Pod returns 423 Locked before 403/409.
//   - Unlocked encrypted Pod: non-owner editor -> 403; owner without confirm -> 409
//     (cross_endpoint_confirmation_required); owner with confirm_cross_endpoint:true -> 200.
//   - Unencrypted Pod with share=true: non-owner editor -> 403; owner (empty body) -> 200.
//   - Unencrypted Pod with share=false: editor (empty body) -> 200.
//   - Messaging a closed cross-endpoint pinned task also enforces the same policy.
func TestSec165R3ReopenTaskBypassesCrossEndpointPolicy(t *testing.T) {
	ctx := context.Background()
	_, st, _, v, admin, editor, doReq := setupTaskModelsServerFixture(t)

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:19801/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:19802/v1", Enabled: true})
	mA1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a1", DisplayName: "A1", SupportsTools: true, Enabled: true})
	mA2, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a2", DisplayName: "A2", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "B", SupportsTools: true, Enabled: true})
	for _, mid := range []string{mA1.ID, mA2.ID, mB.ID} {
		_, _ = st.GrantLLMModel(ctx, editor.ID, admin.ID, mid)
	}

	// 1. Encrypted Pod case.
	encPod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-enc-reopen", Slug: "enc-reopen", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: true})
	v.UnlockPodWithDEK(encPod, bytes.Repeat([]byte{0x77}, 32))
	_ = st.SetPodMember(ctx, encPod.ID, editor.ID, model.PodRoleEditor)
	encBot, _ := st.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "vault", LLMModelID: mA1.ID})
	encTask, err := st.CreateTask(ctx, model.Bot{
		ParentBotID: encBot.ID,
		TaskTitle:   "closed-same-ep",
		LLMModelID:  mA2.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CloseTask(ctx, encTask.ID, "done"); err != nil {
		t.Fatal(err)
	}
	// Parent switches EP-A -> EP-B; allowed without confirmation because encTask is closed.
	rrSwitch := doReq(admin.Username, http.MethodPut, "/api/bots/"+encBot.ID, map[string]any{"llm_model_id": mB.ID})
	if rrSwitch.Code != http.StatusOK {
		t.Fatalf("expected parent switch with closed task to succeed, got %d: %s", rrSwitch.Code, rrSwitch.Body.String())
	}
	// Locked Pod check: must return 423 BEFORE 403/409.
	v.LockPod(encPod.ID)
	rrLocked := doReq(editor.Username, http.MethodPost, "/api/bots/"+encTask.ID+"/reopen", nil)
	if rrLocked.Code != http.StatusLocked {
		t.Fatalf("locked Pod reopen = %d, want 423: %s", rrLocked.Code, rrLocked.Body.String())
	}
	v.UnlockPodWithDEK(encPod, bytes.Repeat([]byte{0x77}, 32))

	// Non-owner editor reopen -> 403 Forbidden (task stays closed).
	rrReopenEnc := doReq(editor.Username, http.MethodPost, "/api/bots/"+encTask.ID+"/reopen", nil)
	if rrReopenEnc.Code != http.StatusForbidden {
		t.Fatalf("R3-D2 (encrypted): non-owner editor reopen = %d, want 403: %s", rrReopenEnc.Code, rrReopenEnc.Body.String())
	}
	// Non-owner editor auto-reopen via POST /messages -> 403 Forbidden.
	rrMsgEnc := doReq(editor.Username, http.MethodPost, "/api/bots/"+encTask.ID+"/messages", map[string]any{"content": "auto-reopen"})
	if rrMsgEnc.Code != http.StatusForbidden {
		t.Fatalf("R3-D2 (encrypted): non-owner editor message to closed cross task = %d, want 403: %s", rrMsgEnc.Code, rrMsgEnc.Body.String())
	}
	// Owner without confirm -> 409 cross_endpoint_confirmation_required.
	rrOwnerNoConfirm := doReq(admin.Username, http.MethodPost, "/api/bots/"+encTask.ID+"/reopen", nil)
	if rrOwnerNoConfirm.Code != http.StatusConflict || !strings.Contains(rrOwnerNoConfirm.Body.String(), "cross_endpoint_confirmation_required") {
		t.Fatalf("R3-D2 (encrypted): owner reopen without confirm = %d (%s), want 409 cross_endpoint_confirmation_required", rrOwnerNoConfirm.Code, rrOwnerNoConfirm.Body.String())
	}
	// Owner message to closed cross task without confirm -> 409 cross_endpoint_confirmation_required.
	rrOwnerMsgNoConfirm := doReq(admin.Username, http.MethodPost, "/api/bots/"+encTask.ID+"/messages", map[string]any{"content": "hello"})
	if rrOwnerMsgNoConfirm.Code != http.StatusConflict || !strings.Contains(rrOwnerMsgNoConfirm.Body.String(), "cross_endpoint_confirmation_required") {
		t.Fatalf("R3-D2 (encrypted): owner message to closed cross task without confirm = %d (%s), want 409", rrOwnerMsgNoConfirm.Code, rrOwnerMsgNoConfirm.Body.String())
	}
	if got, _ := st.GetBot(ctx, encTask.ID); got.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("expected encTask to remain closed after refusals, got %q", got.TaskStatus)
	}
	// Owner with confirm_cross_endpoint: true -> 200 OK and task is open!
	rrOwnerConfirm := doReq(admin.Username, http.MethodPost, "/api/bots/"+encTask.ID+"/reopen", map[string]any{"confirm_cross_endpoint": true})
	if rrOwnerConfirm.Code != http.StatusOK {
		t.Fatalf("R3-D2 (encrypted): owner reopen with confirm = %d, want 200: %s", rrOwnerConfirm.Code, rrOwnerConfirm.Body.String())
	}
	if got, _ := st.GetBot(ctx, encTask.ID); got.TaskStatus != model.TaskStatusOpen {
		t.Fatalf("expected encTask to be open after confirmed reopen, got %q", got.TaskStatus)
	}

	// 2. Unencrypted Pod with share=true case.
	plainPod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-plain-reopen", Slug: "plain-reopen", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: false})
	_ = st.SetPodMember(ctx, plainPod.ID, editor.ID, model.PodRoleEditor)
	plainBot, _ := st.CreateBot(ctx, model.Bot{PodID: plainPod.ID, Name: "plain", LLMModelID: mA1.ID, TaskShareParentContext: true})
	plainTask, err := st.CreateTask(ctx, model.Bot{
		ParentBotID: plainBot.ID,
		TaskTitle:   "closed-share-task",
		LLMModelID:  mA2.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CloseTask(ctx, plainTask.ID, "done"); err != nil {
		t.Fatal(err)
	}
	rrSwitchPlain := doReq(admin.Username, http.MethodPut, "/api/bots/"+plainBot.ID, map[string]any{"llm_model_id": mB.ID})
	if rrSwitchPlain.Code != http.StatusOK {
		t.Fatalf("expected plain parent switch with closed task to succeed, got %d: %s", rrSwitchPlain.Code, rrSwitchPlain.Body.String())
	}
	// Non-owner editor reopen -> 403 Forbidden.
	rrReopenPlain := doReq(editor.Username, http.MethodPost, "/api/bots/"+plainTask.ID+"/reopen", nil)
	if rrReopenPlain.Code != http.StatusForbidden {
		t.Fatalf("R3-D2 (share=true): non-owner editor reopen = %d, want 403: %s", rrReopenPlain.Code, rrReopenPlain.Body.String())
	}
	// Non-owner editor message to closed cross task -> 403 Forbidden.
	rrMsgPlain := doReq(editor.Username, http.MethodPost, "/api/bots/"+plainTask.ID+"/messages", map[string]any{"content": "auto-reopen"})
	if rrMsgPlain.Code != http.StatusForbidden {
		t.Fatalf("R3-D2 (share=true): non-owner editor message to closed cross task = %d, want 403: %s", rrMsgPlain.Code, rrMsgPlain.Body.String())
	}
	// Owner reopen with empty body -> 200 OK.
	rrOwnerPlain := doReq(admin.Username, http.MethodPost, "/api/bots/"+plainTask.ID+"/reopen", nil)
	if rrOwnerPlain.Code != http.StatusOK {
		t.Fatalf("R3-D2 (share=true): owner reopen = %d, want 200: %s", rrOwnerPlain.Code, rrOwnerPlain.Body.String())
	}

	// 3. Unencrypted Pod with share=false: editor reopen allowed (200 OK).
	noShareBot, _ := st.CreateBot(ctx, model.Bot{PodID: plainPod.ID, Name: "plain-noshare", LLMModelID: mB.ID, TaskShareParentContext: false})
	noShareTask, err := st.CreateTask(ctx, model.Bot{ParentBotID: noShareBot.ID, TaskTitle: "closed-noshare", LLMModelID: mA2.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.CloseTask(ctx, noShareTask.ID, "done")
	rrEditorNoShare := doReq(editor.Username, http.MethodPost, "/api/bots/"+noShareTask.ID+"/reopen", nil)
	if rrEditorNoShare.Code != http.StatusOK {
		t.Fatalf("R3-D2 (share=false): editor reopen = %d, want 200: %s", rrEditorNoShare.Code, rrEditorNoShare.Body.String())
	}
}

// TestSec165R3ArchiveRestorePre165SetsHoldsParentContext verifies R3-R3:
// Restoring a pre-#165 Pod archive where HoldsParentContext was omitted/false
// sets HoldsParentContext=true when both TaskContextSnapshot and Messages are
// present, while leaving it false when either is absent.
func TestSec165R3ArchiveRestorePre165SetsHoldsParentContext(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, admin, _, _ := setupTaskModelsServerFixture(t)

	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-pre165-restore", Slug: "pre165-restore", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	manifest := podArchiveManifest{
		Version:     1,
		SourcePodID: "pod-src-pre165",
		Bots: []podArchiveBotBundle{
			{Bot: model.Bot{ID: "old-parent", Name: "coder", DisplayName: "Coder"}},
		},
		Tasks: []podArchiveBotBundle{
			{
				Bot:                 model.Bot{ID: "old-t-ran", ParentBotID: "old-parent", TaskTitle: "Ran With Snapshot", TaskStatus: model.TaskStatusOpen, TaskSeq: 1, HoldsParentContext: false},
				TaskContextSnapshot: "Parent secret context snapshot",
				Messages: []model.Message{
					{Role: "user", EventType: model.EventUserMessage, Sender: "admin", Content: "do work"},
				},
			},
			{
				Bot:                 model.Bot{ID: "old-t-unrun", ParentBotID: "old-parent", TaskTitle: "Unrun With Snapshot", TaskStatus: model.TaskStatusOpen, TaskSeq: 2, HoldsParentContext: false},
				TaskContextSnapshot: "Snapshot never sent",
			},
			{
				Bot:      model.Bot{ID: "old-t-nosnap", ParentBotID: "old-parent", TaskTitle: "Ran Without Snapshot", TaskStatus: model.TaskStatusOpen, TaskSeq: 3, HoldsParentContext: false},
				Messages: []model.Message{{Role: "user", EventType: model.EventUserMessage, Sender: "admin", Content: "no snap"}},
			},
		},
	}

	if _, _, err := srv.restorePodArchive(ctx, pod, manifest, nil); err != nil {
		t.Fatalf("restorePodArchive: %v", err)
	}
	parent, err := st.GetBotByPodAndName(ctx, pod.ID, "coder")
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := st.ListTasksByParent(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	byTitle := map[string]model.Bot{}
	for _, tk := range tasks {
		byTitle[tk.TaskTitle] = tk
	}
	if !byTitle["Ran With Snapshot"].HoldsParentContext {
		t.Fatalf("R3-R3: expected pre-#165 task with snapshot + messages to restore HoldsParentContext=true")
	}
	if byTitle["Unrun With Snapshot"].HoldsParentContext {
		t.Fatalf("R3-R3: expected unrun task with no messages to keep HoldsParentContext=false")
	}
	if byTitle["Ran Without Snapshot"].HoldsParentContext {
		t.Fatalf("R3-R3: expected task with empty snapshot to keep HoldsParentContext=false")
	}
}

// TestSec165R4Fresh_CraftedCheckpointOnlyArchiveEscapesHoldsParentContext verifies R4-R2:
// Restoring a pre-#165 or crafted archive with HoldsParentContext=false, non-empty
// TaskContextSnapshot, empty Messages, and a non-empty Checkpoints slice MUST infer
// HoldsParentContext=true so compacted parent context cannot escape to another endpoint.
func TestSec165R4Fresh_CraftedCheckpointOnlyArchiveEscapesHoldsParentContext(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, admin, _, _ := setupTaskModelsServerFixture(t)

	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-cp-only", Slug: "cp-only", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	manifest := podArchiveManifest{
		Version:     1,
		SourcePodID: "pod-src-cp",
		Bots: []podArchiveBotBundle{
			{Bot: model.Bot{ID: "old-parent", Name: "coder", DisplayName: "Coder"}},
		},
		Tasks: []podArchiveBotBundle{
			{
				Bot:                 model.Bot{ID: "old-t-cp", ParentBotID: "old-parent", TaskTitle: "Checkpoint Only", TaskStatus: model.TaskStatusOpen, TaskSeq: 1, HoldsParentContext: false},
				TaskContextSnapshot: "Parent secret context snapshot",
				ActiveCheckpointID:  "cp-1",
				Checkpoints: []model.Checkpoint{
					{ID: "cp-1", SummaryMarkdown: "Compacted summary containing PARENT_SECRET_42"},
				},
			},
		},
	}

	if _, _, err := srv.restorePodArchive(ctx, pod, manifest, nil); err != nil {
		t.Fatalf("restorePodArchive: %v", err)
	}
	parent, _ := st.GetBotByPodAndName(ctx, pod.ID, "coder")
	tasks, _ := st.ListTasksByParent(ctx, parent.ID)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if !tasks[0].HoldsParentContext {
		t.Fatalf("R4-R2: checkpoint-only archive with snapshot restored HoldsParentContext=false")
	}
}

// TestSec165R4Fresh_ReopenAuthzNonMemberAndConfirmReplay verifies non-member 404/locked,
// non-owner confirm replay 403, owner no-confirm 409 with zero persisted messages, and
// encrypted archive restore clearing closed cross-endpoint pinned tasks and share=true.
func TestSec165R4Fresh_ReopenAuthzNonMemberAndConfirmReplay(t *testing.T) {
	ctx := context.Background()
	srv, st, _, v, admin, editor, doReq := setupTaskModelsServerFixture(t)

	outsider, err := st.CreateUser(ctx, model.User{ID: "u-outsider", Username: "outsider", Role: model.UserRoleUser})
	if err != nil {
		t.Fatal(err)
	}
	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:18201/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:18202/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", SupportsTools: true, Enabled: true})

	encPod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-enc-r4", Slug: "enc-r4", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: true})
	_ = st.SetPodMember(ctx, encPod.ID, editor.ID, model.PodRoleEditor)
	v.UnlockPodWithDEK(encPod, make([]byte, 32))

	bot, _ := st.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "coder", LLMModelID: mB.ID})
	task, _ := st.CreateTask(ctx, model.Bot{ParentBotID: bot.ID, TaskTitle: "Closed Cross", LLMModelID: mA.ID})
	_, _ = st.CloseTask(ctx, task.ID, "done")

	v.LockPod(encPod.ID)
	rrOutLocked := doReq(outsider.Username, http.MethodPost, "/api/bots/"+task.ID+"/reopen", map[string]any{"confirm_cross_endpoint": true})
	if rrOutLocked.Code == http.StatusOK || rrOutLocked.Code == http.StatusConflict {
		t.Fatalf("non-member on locked encrypted pod leaked policy or succeeded: %d %s", rrOutLocked.Code, rrOutLocked.Body.String())
	}
	v.UnlockPodWithDEK(encPod, make([]byte, 32))
	rrOutUnlocked := doReq(outsider.Username, http.MethodPost, "/api/bots/"+task.ID+"/reopen", map[string]any{"confirm_cross_endpoint": true})
	if rrOutUnlocked.Code != http.StatusForbidden && rrOutUnlocked.Code != http.StatusNotFound {
		t.Fatalf("non-member on unlocked encrypted pod reopen = %d, want 403/404: %s", rrOutUnlocked.Code, rrOutUnlocked.Body.String())
	}

	rrEdReopen := doReq(editor.Username, http.MethodPost, "/api/bots/"+task.ID+"/reopen", map[string]any{"confirm_cross_endpoint": true})
	if rrEdReopen.Code != http.StatusForbidden {
		t.Fatalf("editor reopen with confirm_cross_endpoint=true = %d, want 403: %s", rrEdReopen.Code, rrEdReopen.Body.String())
	}
	rrEdMsg := doReq(editor.Username, http.MethodPost, "/api/bots/"+task.ID+"/messages", map[string]any{"content": "sneaky", "confirm_cross_endpoint": true})
	if rrEdMsg.Code != http.StatusForbidden {
		t.Fatalf("editor message with confirm_cross_endpoint=true = %d, want 403: %s", rrEdMsg.Code, rrEdMsg.Body.String())
	}

	rrOwnMsg := doReq(admin.Username, http.MethodPost, "/api/bots/"+task.ID+"/messages", map[string]any{"content": "hello"})
	if rrOwnMsg.Code != http.StatusConflict {
		t.Fatalf("owner message without confirm = %d, want 409: %s", rrOwnMsg.Code, rrOwnMsg.Body.String())
	}
	gotTask, _ := st.GetBot(ctx, task.ID)
	if gotTask.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("task status mutated after refused reopen/message: %q", gotTask.TaskStatus)
	}
	msgs, _ := st.ListMessages(ctx, task.ID, 0, 0)
	if len(msgs) != 0 {
		t.Fatalf("expected 0 messages persisted after refused requests, got %d", len(msgs))
	}

	encDst, _ := st.CreatePod(ctx, model.Pod{ID: "pod-enc-dst", Slug: "enc-dst", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: true})
	v.UnlockPodWithDEK(encDst, make([]byte, 32))
	manifest := podArchiveManifest{
		Version:     1,
		SourcePodID: "pod-src-enc",
		Bots: []podArchiveBotBundle{
			{Bot: model.Bot{ID: "b1", Name: "coder", LLMModelID: mB.ID, TaskLLMModelID: mA.ID, TaskShareParentContext: true}},
		},
		Tasks: []podArchiveBotBundle{
			{Bot: model.Bot{ID: "t1", ParentBotID: "b1", TaskTitle: "Closed Pin", LLMModelID: mA.ID, TaskStatus: model.TaskStatusClosed, TaskSeq: 1}},
		},
	}
	if _, _, err := srv.restorePodArchive(ctx, encDst, manifest, nil); err != nil {
		t.Fatalf("restorePodArchive encDst: %v", err)
	}
	restoredParent, _ := st.GetBotByPodAndName(ctx, encDst.ID, "coder")
	if restoredParent.TaskShareParentContext || restoredParent.TaskLLMModelID != "" {
		t.Fatalf("encrypted restore kept share=%v or task_llm_model_id=%q", restoredParent.TaskShareParentContext, restoredParent.TaskLLMModelID)
	}
	restoredTasks, _ := st.ListTasksByParent(ctx, restoredParent.ID)
	if len(restoredTasks) != 1 || restoredTasks[0].LLMModelID != "" {
		t.Fatalf("encrypted restore kept closed cross-endpoint pinned task model: %+v", restoredTasks)
	}
}

// TestSec165D2InterviewReplyCrossEndpointConfirm verifies D2 on POST /api/bots/{id}/interview-reply:
//   - Ordering preserved: non-member 404, locked Pod 423, owner-only 403 before confirm 409.
//   - Non-owner editor with confirm_cross_endpoint=true still gets 403 and 0 messages persisted.
//   - Owner without confirm gets 409 cross_endpoint_confirmation_required and 0 messages persisted.
//   - Owner with confirm_cross_endpoint=true succeeds (201 Created).
//   - Passing confirm_cross_endpoint=true when not required (same-endpoint or open task) is harmless (201 Created).
type stubInterviewActor struct {
	ActorService
	st model.Store
}

func (a *stubInterviewActor) SubmitInterviewReply(ctx context.Context, botID, sender string, req model.InterviewReplyRequest) (model.Message, error) {
	b, err := a.st.GetBot(ctx, botID)
	if err != nil {
		return model.Message{}, err
	}
	if b.IsTask() && b.TaskStatus == model.TaskStatusClosed {
		if _, rerr := a.st.ReopenTask(ctx, b.ID); rerr != nil {
			return model.Message{}, rerr
		}
	}
	return a.st.AppendMessage(ctx, model.Message{
		BotID:     b.ID,
		PodID:     b.PodID,
		Role:      "user",
		EventType: model.EventInterviewResponse,
		Sender:    sender,
		Content:   req.InterviewID,
	})
}

func TestSec165D2InterviewReplyCrossEndpointConfirm(t *testing.T) {
	ctx := context.Background()
	srv, st, _, v, admin, editor, doReq := setupTaskModelsServerFixture(t)
	srv.deps.Actor = &stubInterviewActor{ActorService: srv.deps.Actor, st: st}

	outsider, err := st.CreateUser(ctx, model.User{ID: "u-outsider-iv", Username: "outsider-iv", Role: model.UserRoleUser})
	if err != nil {
		t.Fatal(err)
	}
	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:18301/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:18302/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", SupportsTools: true, Enabled: true})

	encPod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-enc-iv", Slug: "enc-iv", OwnerUserID: admin.ID, CreatedBy: admin.ID, Encrypted: true})
	_ = st.SetPodMember(ctx, encPod.ID, editor.ID, model.PodRoleEditor)
	v.UnlockPodWithDEK(encPod, make([]byte, 32))

	bot, _ := st.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "coder", LLMModelID: mB.ID})
	closedCross, _ := st.CreateTask(ctx, model.Bot{ParentBotID: bot.ID, TaskTitle: "Closed Cross IV", LLMModelID: mA.ID})
	_, _ = st.CloseTask(ctx, closedCross.ID, "done")
	sameTask, _ := st.CreateTask(ctx, model.Bot{ParentBotID: bot.ID, TaskTitle: "Same EP IV", LLMModelID: mB.ID})

	ivPayload := func(confirm bool) map[string]any {
		body := map[string]any{
			"interview_id": "iv-12345678",
			"title":        "Deploy target",
			"answers":      []map[string]any{{"question_id": "q1", "selected": []string{"Staging"}}},
		}
		if confirm {
			body["confirm_cross_endpoint"] = true
		}
		return body
	}

	// 1. Non-member -> 404 (unlocked).
	rrOut := doReq(outsider.Username, http.MethodPost, "/api/bots/"+closedCross.ID+"/interview-reply", ivPayload(true))
	if rrOut.Code != http.StatusNotFound {
		t.Fatalf("non-member interview-reply = %d, want 404: %s", rrOut.Code, rrOut.Body.String())
	}

	// 2. Locked Pod -> 423 BEFORE 403/409 (for both editor and owner).
	v.LockPod(encPod.ID)
	rrLockedEd := doReq(editor.Username, http.MethodPost, "/api/bots/"+closedCross.ID+"/interview-reply", ivPayload(true))
	if rrLockedEd.Code != http.StatusLocked {
		t.Fatalf("locked Pod editor interview-reply = %d, want 423: %s", rrLockedEd.Code, rrLockedEd.Body.String())
	}
	rrLockedOwn := doReq(admin.Username, http.MethodPost, "/api/bots/"+closedCross.ID+"/interview-reply", ivPayload(false))
	if rrLockedOwn.Code != http.StatusLocked {
		t.Fatalf("locked Pod owner interview-reply = %d, want 423: %s", rrLockedOwn.Code, rrLockedOwn.Body.String())
	}
	v.UnlockPodWithDEK(encPod, make([]byte, 32))

	// 3. Non-owner editor (with or without confirm) -> 403 Forbidden before 409.
	rrEdNoConfirm := doReq(editor.Username, http.MethodPost, "/api/bots/"+closedCross.ID+"/interview-reply", ivPayload(false))
	if rrEdNoConfirm.Code != http.StatusForbidden {
		t.Fatalf("editor interview-reply without confirm = %d, want 403: %s", rrEdNoConfirm.Code, rrEdNoConfirm.Body.String())
	}
	rrEdConfirm := doReq(editor.Username, http.MethodPost, "/api/bots/"+closedCross.ID+"/interview-reply", ivPayload(true))
	if rrEdConfirm.Code != http.StatusForbidden {
		t.Fatalf("editor interview-reply with confirm = %d, want 403: %s", rrEdConfirm.Code, rrEdConfirm.Body.String())
	}

	// 4. Owner without confirm -> 409 cross_endpoint_confirmation_required, 0 messages persisted.
	rrOwnNoConfirm := doReq(admin.Username, http.MethodPost, "/api/bots/"+closedCross.ID+"/interview-reply", ivPayload(false))
	if rrOwnNoConfirm.Code != http.StatusConflict || !strings.Contains(rrOwnNoConfirm.Body.String(), "cross_endpoint_confirmation_required") {
		t.Fatalf("owner interview-reply without confirm = %d (%s), want 409 cross_endpoint_confirmation_required", rrOwnNoConfirm.Code, rrOwnNoConfirm.Body.String())
	}
	if msgs, _ := st.ListMessages(ctx, closedCross.ID, 0, 0); len(msgs) != 0 {
		t.Fatalf("expected 0 messages persisted after refused interview-reply, got %d", len(msgs))
	}

	// 5. Owner with confirm_cross_endpoint=true -> 201 Created!
	rrOwnConfirm := doReq(admin.Username, http.MethodPost, "/api/bots/"+closedCross.ID+"/interview-reply", ivPayload(true))
	if rrOwnConfirm.Code != http.StatusCreated {
		t.Fatalf("owner interview-reply with confirm = %d, want 201: %s", rrOwnConfirm.Code, rrOwnConfirm.Body.String())
	}

	// 6. confirm_cross_endpoint=true when not needed (same-endpoint open task) -> harmless 201 Created!
	rrHarmless := doReq(editor.Username, http.MethodPost, "/api/bots/"+sameTask.ID+"/interview-reply", ivPayload(true))
	if rrHarmless.Code != http.StatusCreated {
		t.Fatalf("interview-reply with unneeded confirm = %d, want 201: %s", rrHarmless.Code, rrHarmless.Body.String())
	}
}
