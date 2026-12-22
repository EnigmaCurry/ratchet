package llm

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func setupTaskRouterFixture(t *testing.T) (context.Context, *store.SQLiteStore, *Router, model.User, model.User, model.Pod, model.LLMEndpoint, model.LLMEndpoint) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "router-task.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	r := NewRouter(st, sealer, config.Config{DefaultContextTokens: 65536})
	t.Cleanup(r.Close)

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser, AllowPrivateLLMEndpoints: true})
	if err != nil {
		t.Fatal(err)
	}
	epA, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:18001/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	epB, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:18002/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "work", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, st, r, admin, bob, pod, epA, epB
}

func TestRouterTaskModelPrecedenceFallbackAndNeverThirdModel(t *testing.T) {
	ctx, st, r, admin, _, pod, epA, epB := setupTaskRouterFixture(t)

	mParent, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "parent-m", DisplayName: "Parent Model",
		ContextWindow: 262144, SupportsTools: true, SupportsVision: false, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mParentVision, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "parent-vis", DisplayName: "Parent Vision",
		ContextWindow: 131072, SupportsTools: false, SupportsVision: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mDefaultTask, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "default-task-m", DisplayName: "Default Task Model",
		ContextWindow: 65536, SupportsTools: true, SupportsVision: false, DefaultReasoningEffort: "low", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mOwnTask, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "own-task-m", DisplayName: "Own Task Model",
		ContextWindow: 32768, SupportsTools: true, SupportsVision: true, DefaultReasoningEffort: "medium", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	parent, err := st.CreateBot(ctx, model.Bot{
		PodID:            pod.ID,
		Name:             "coder",
		LLMModelID:       mParent.ID,
		VisionLLMModelID: mParentVision.ID,
		TaskLLMModelID:   mDefaultTask.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskOwn, err := st.CreateTask(ctx, model.Bot{
		PodID:       pod.ID,
		ParentBotID: parent.ID,
		LLMModelID:  mOwnTask.ID,
		TaskTitle:   "Pinned task",
	})
	if err != nil {
		t.Fatal(err)
	}
	taskDefault, err := st.CreateTask(ctx, model.Bot{
		PodID:       pod.ID,
		ParentBotID: parent.ID,
		TaskTitle:   "Default task",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Level 1: task own llm_model_id wins over parent.task_llm_model_id and parent.llm_model_id.
	got, err := r.ResolveBotModel(ctx, pod, taskOwn, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel(taskOwn, chat): %v", err)
	}
	if got.ModelRowID != mOwnTask.ID || !got.IsTaskOverride || !got.RequireTools || got.TaskFallback != nil {
		t.Fatalf("level 1 mismatch: %+v", got)
	}

	// Idempotent when called with an already-overlaid Bot from model.ResolveEffectiveBot.
	overlaid := model.ResolveEffectiveBot(ctx, st, taskOwn)
	got2, err := r.ResolveBotModel(ctx, pod, overlaid, "chat")
	if err != nil || got2.ModelRowID != mOwnTask.ID {
		t.Fatalf("idempotent resolve mismatch: got=%+v err=%v", got2, err)
	}

	// Vision on taskOwn (SupportsVision=true) uses taskOwn's model.
	gotVis, err := r.ResolveBotModel(ctx, pod, taskOwn, "vision")
	if err != nil || gotVis.ModelRowID != mOwnTask.ID {
		t.Fatalf("taskOwn vision = %+v err=%v, want %s", gotVis, err, mOwnTask.ID)
	}

	// Level 2: task without own pin uses parent.task_llm_model_id.
	gotDef, err := r.ResolveBotModel(ctx, pod, taskDefault, "chat")
	if err != nil || gotDef.ModelRowID != mDefaultTask.ID || !gotDef.IsTaskOverride || gotDef.TaskFallback != nil {
		t.Fatalf("level 2 mismatch: %+v err=%v", gotDef, err)
	}

	// Vision on taskDefault (mDefaultTask.SupportsVision=false) uses parent's vision model!
	gotDefVis, err := r.ResolveBotModel(ctx, pod, taskDefault, "vision")
	if err != nil || gotDefVis.ModelRowID != mParentVision.ID || gotDefVis.TaskFallback != nil {
		t.Fatalf("taskDefault vision = %+v err=%v, want parent vision %s", gotDefVis, err, mParentVision.ID)
	}

	// Fallback: disable mOwnTask -> MUST fall back straight to parent's model (mParent),
	// NEVER to the third model (parent.TaskLLMModelID == mDefaultTask)!
	mOwnDisabled := mOwnTask
	mOwnDisabled.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mOwnDisabled); err != nil {
		t.Fatal(err)
	}
	fbDisabled, err := r.ResolveBotModel(ctx, pod, taskOwn, "chat")
	if err != nil {
		t.Fatalf("fallback disabled failed: %v", err)
	}
	if fbDisabled.ModelRowID != mParent.ID {
		t.Fatalf("fallback picked %s, want parent %s (must NEVER pick 3rd model %s)", fbDisabled.ModelRowID, mParent.ID, mDefaultTask.ID)
	}
	if fbDisabled.TaskFallback == nil || fbDisabled.TaskFallback.Cause != model.TaskFallbackCauseDisabled || fbDisabled.TaskFallback.ModelRowID != mOwnTask.ID {
		t.Fatalf("unexpected TaskFallback metadata: %+v", fbDisabled.TaskFallback)
	}

	// Fallback: !SupportsTools -> TaskFallbackCauseNoTools -> parent's model.
	mOwnNoTools := mOwnTask
	mOwnNoTools.Enabled = true
	mOwnNoTools.SupportsTools = false
	if _, err := st.UpdateLLMModel(ctx, mOwnNoTools); err != nil {
		t.Fatal(err)
	}
	fbNoTools, err := r.ResolveBotModel(ctx, pod, taskOwn, "chat")
	if err != nil {
		t.Fatalf("fallback no_tools failed: %v", err)
	}
	if fbNoTools.ModelRowID != mParent.ID || fbNoTools.TaskFallback == nil || fbNoTools.TaskFallback.Cause != model.TaskFallbackCauseNoTools {
		t.Fatalf("unexpected no_tools fallback: %+v", fbNoTools)
	}

	// Fallback: disabled endpoint -> TaskFallbackCauseEndpointDisabled -> parent's model.
	mOwnNoTools.SupportsTools = true
	if _, err := st.UpdateLLMModel(ctx, mOwnNoTools); err != nil {
		t.Fatal(err)
	}
	epBDisabled := epB
	epBDisabled.Enabled = false
	if _, err := st.UpdateLLMEndpoint(ctx, epBDisabled); err != nil {
		t.Fatal(err)
	}
	fbEpOff, err := r.ResolveBotModel(ctx, pod, taskOwn, "chat")
	if err != nil {
		t.Fatalf("fallback endpoint_disabled failed: %v", err)
	}
	if fbEpOff.ModelRowID != mParent.ID || fbEpOff.TaskFallback == nil || fbEpOff.TaskFallback.Cause != model.TaskFallbackCauseEndpointDisabled {
		t.Fatalf("unexpected endpoint_disabled fallback: %+v", fbEpOff)
	}

	// Parent also unavailable -> fail closed!
	mParentOff := mParent
	mParentOff.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mParentOff); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ResolveBotModel(ctx, pod, taskOwn, "chat"); !errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("expected fail-closed ErrBotModelUnavailable when parent is also unavailable, got %v", err)
	}

	// Restore parent & clear task_llm_model_id -> level 3 inherits parent directly (no fallback).
	mParentOff.Enabled = true
	if _, err := st.UpdateLLMModel(ctx, mParentOff); err != nil {
		t.Fatal(err)
	}
	parent.TaskLLMModelID = ""
	if _, err := st.UpdateBot(ctx, parent); err != nil {
		t.Fatal(err)
	}
	gotInherit, err := r.ResolveBotModel(ctx, pod, taskDefault, "chat")
	if err != nil || gotInherit.ModelRowID != mParent.ID || gotInherit.TaskFallback != nil || gotInherit.IsTaskOverride {
		t.Fatalf("level 3 inherit mismatch: %+v err=%v", gotInherit, err)
	}
}

func TestRouterTaskRevokedGrantFallbackDoesNotLeakModelDetails(t *testing.T) {
	ctx, st, r, admin, bob, _, epA, epB := setupTaskRouterFixture(t)

	// Bob owns epBob + mBobParent; Admin grants mSecret to Bob.
	epBob, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: bob.ID, Name: "BobEP", BaseURL: "http://127.0.0.1:18009/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	mBobParent, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epBob.ID, OwnerUserID: bob.ID, ModelID: "bob-parent", DisplayName: "Bob Parent",
		SupportsTools: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = epA
	mSecret, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "secret-wire-id-999", DisplayName: "TopSecret Admin Model",
		SupportsTools: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, mSecret.ID); err != nil {
		t.Fatal(err)
	}
	bobPod, err := st.CreatePod(ctx, model.Pod{Slug: "bob-work", OwnerUserID: bob.ID, CreatedBy: bob.ID})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bobot", LLMModelID: mBobParent.ID})
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.CreateTask(ctx, model.Bot{PodID: bobPod.ID, ParentBotID: parent.ID, LLMModelID: mSecret.ID, TaskTitle: "Secret task"})
	if err != nil {
		t.Fatal(err)
	}

	// Revoke grant -> fallback to mBobParent, and TaskFallback must NOT leak secret name, wire ID, or grantor.
	if err := st.RevokeLLMModelGrant(ctx, admin.ID, mSecret.ID, bob.ID); err != nil {
		t.Fatal(err)
	}
	got, err := r.ResolveBotModel(ctx, bobPod, task, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel after revoke: %v", err)
	}
	if got.ModelRowID != mBobParent.ID || got.TaskFallback == nil {
		t.Fatalf("expected fallback to mBobParent, got %+v", got)
	}
	if got.TaskFallback.Cause != model.TaskFallbackCauseUnavailable {
		t.Fatalf("cause = %q, want unavailable", got.TaskFallback.Cause)
	}
	for _, forbidden := range []string{"TopSecret Admin Model", "secret-wire-id-999", "admin"} {
		if strings.Contains(got.TaskFallback.Reason, forbidden) || strings.Contains(got.TaskFallback.ModelLabel, forbidden) {
			t.Fatalf("fallback leaked inaccessible detail %q: %+v", forbidden, got.TaskFallback)
		}
	}
}

func TestRouterGrantBudgetExhaustedDoesNotTriggerTaskFallback(t *testing.T) {
	ctx, st, r, admin, _, pod, epA, epB := setupTaskRouterFixture(t)

	mParent, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "parent-m", DisplayName: "Parent",
		SupportsTools: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mTask, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "task-m", DisplayName: "Task",
		SupportsTools: true, SupportsVision: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", LLMModelID: mParent.ID})
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.CreateTask(ctx, model.Bot{PodID: pod.ID, ParentBotID: parent.ID, LLMModelID: mTask.ID, TaskTitle: "Budgeted"})
	if err != nil {
		t.Fatal(err)
	}

	// Install stub budget checker that exhausts mTask's budget.
	r.SetBudgetChecker(func(_ context.Context, _ string, target *model.LLMTarget) error {
		if target.ModelRowID == mTask.ID {
			return &model.GrantBudgetExceededError{
				ModelRowID: mTask.ID,
				ModelLabel: target.DisplayName,
				Reason:     "daily token cap reached",
			}
		}
		return nil
	})

	for _, purpose := range []string{"chat", "vision"} {
		got, err := r.ResolveBotModel(ctx, pod, task, purpose)
		if !errors.Is(err, model.ErrGrantBudgetExceeded) {
			t.Fatalf("purpose=%s: expected ErrGrantBudgetExceeded (no fallback), got target=%+v err=%v", purpose, got, err)
		}
		if errors.Is(err, model.ErrBotModelUnavailable) {
			t.Fatalf("purpose=%s: GrantBudgetExceededError must NOT match ErrBotModelUnavailable", purpose)
		}
	}

	// Also verify verifyTargetBeforeDispatch rejects budget exhaustion without matching ErrBotModelUnavailable.
	r.SetBudgetChecker(nil)
	target, err := r.ResolveBotModel(ctx, pod, task, "chat")
	if err != nil {
		t.Fatal(err)
	}
	r.SetBudgetChecker(func(_ context.Context, _ string, tgt *model.LLMTarget) error {
		return &model.GrantBudgetExceededError{ModelRowID: tgt.ModelRowID, Reason: "exhausted"}
	})
	err = r.verifyTargetBeforeDispatch(ctx, target, admin.ID)
	if !errors.Is(err, model.ErrGrantBudgetExceeded) || errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("verifyTargetBeforeDispatch budget check = %v, want ErrGrantBudgetExceeded only", err)
	}

	// And verify verifyTargetBeforeDispatch catches SupportsTools=false on RequireTools=true targets.
	r.SetBudgetChecker(nil)
	mNoTools := mTask
	mNoTools.SupportsTools = false
	if _, err := st.UpdateLLMModel(ctx, mNoTools); err != nil {
		t.Fatal(err)
	}
	err = r.verifyTargetBeforeDispatch(ctx, target, admin.ID)
	var unavail *model.BotModelUnavailableError
	if !errors.As(err, &unavail) || unavail.Cause != model.TaskFallbackCauseNoTools {
		t.Fatalf("verifyTargetBeforeDispatch no_tools = %v, want BotModelUnavailableError(no_tools)", err)
	}
}

func TestRouterHoldsParentContextStaysOnParentModel(t *testing.T) {
	ctx, st, r, admin, bob, pod, epA, epB := setupTaskRouterFixture(t)

	mA1, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a1", DisplayName: "Model A1",
		SupportsTools: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mA2, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a2", DisplayName: "Model A2",
		SupportsTools: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mB, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "Model B",
		SupportsTools: true, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	parent, err := st.CreateBot(ctx, model.Bot{
		PodID:                  pod.ID,
		Name:                   "coder",
		LLMModelID:             mA1.ID,
		TaskLLMModelID:         mB.ID,
		TaskShareParentContext: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.CreateTask(ctx, model.Bot{PodID: pod.ID, ParentBotID: parent.ID, TaskTitle: "Sticky"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetTaskHoldsParentContext(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	task, _ = st.GetBot(ctx, task.ID)

	// 1. HoldsParentContext=true + cross-endpoint + share=false -> stays on parent's chat model (mA1).
	got, err := r.ResolveBotModel(ctx, pod, task, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel holds_parent_context: %v", err)
	}
	if got.ModelRowID != mA1.ID || got.TaskFallback == nil {
		t.Fatalf("expected parent model mA1 with TaskFallback, got %+v", got)
	}
	if got.TaskFallback.Cause != model.TaskFallbackCauseHoldsParentContext || got.TaskFallback.ModelLabel != "" {
		t.Fatalf("TaskFallback = %+v, want cause=%q and empty ModelLabel (no leak)", got.TaskFallback, model.TaskFallbackCauseHoldsParentContext)
	}

	// 2. Same-endpoint task model (mA2 on epA) runs on mA2 even with HoldsParentContext=true and share=false.
	parentSame := parent
	parentSame.TaskLLMModelID = mA2.ID
	if _, err := st.UpdateBot(ctx, parentSame); err != nil {
		t.Fatal(err)
	}
	gotSame, err := r.ResolveBotModel(ctx, pod, task, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel same endpoint: %v", err)
	}
	if gotSame.ModelRowID != mA2.ID || gotSame.TaskFallback != nil {
		t.Fatalf("expected same-endpoint mA2 without fallback, got %+v", gotSame)
	}

	// 3. Turning TaskShareParentContext=true lets the task run on cross-endpoint mB.
	parentShare := parent
	parentShare.TaskLLMModelID = mB.ID
	parentShare.TaskShareParentContext = true
	if _, err := st.UpdateBot(ctx, parentShare); err != nil {
		t.Fatal(err)
	}
	gotShare, err := r.ResolveBotModel(ctx, pod, task, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel share=true: %v", err)
	}
	if gotShare.ModelRowID != mB.ID || gotShare.TaskFallback != nil {
		t.Fatalf("expected mB when share=true, got %+v", gotShare)
	}

	// 4. Inaccessible cross-endpoint model on bob's pod does NOT leak ModelLabel.
	epBob, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: bob.ID, Name: "BobEP", BaseURL: "http://127.0.0.1:18099/v1", Enabled: true})
	mBob, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epBob.ID, OwnerUserID: bob.ID, ModelID: "bob-m", DisplayName: "BobModel", SupportsTools: true, Enabled: true})
	bobPod, _ := st.CreatePod(ctx, model.Pod{Slug: "bob-sticky", OwnerUserID: bob.ID, CreatedBy: bob.ID})
	bobParent, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bobbot", LLMModelID: mBob.ID})
	bobTask, _ := st.CreateTask(ctx, model.Bot{PodID: bobPod.ID, ParentBotID: bobParent.ID, LLMModelID: mB.ID, TaskTitle: "NoLeak"})
	_ = st.SetTaskHoldsParentContext(ctx, bobTask.ID)
	bobTask, _ = st.GetBot(ctx, bobTask.ID)
	gotBob, err := r.ResolveBotModel(ctx, bobPod, bobTask, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel bob inaccessible: %v", err)
	}
	if gotBob.ModelRowID != mBob.ID || gotBob.TaskFallback == nil || gotBob.TaskFallback.ModelLabel != "" {
		t.Fatalf("expected mBob with empty ModelLabel (no leak), got %+v", gotBob)
	}
}
