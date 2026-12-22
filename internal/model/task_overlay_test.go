package model

import (
	"context"
	"errors"
	"testing"
)

type stubBotGetter map[string]Bot

func (g stubBotGetter) GetBot(_ context.Context, id string) (Bot, error) {
	if b, ok := g[id]; ok {
		return b, nil
	}
	return Bot{}, ErrNotFound
}

func TestOverlayTaskFromParentThreeLevelPrecedence(t *testing.T) {
	parent := Bot{
		ID:                     "parent-1",
		PodID:                  "pod-1",
		Name:                   "coder",
		Kind:                   BotKindBot,
		LLMModelID:             "m-parent",
		TaskLLMModelID:         "m-parent-task",
		VisionLLMModelID:       "m-vision",
		ReasoningEffort:        "high",
		Temperature:            0.6,
		ContextWindow:          131072,
		SystemPrompt:           "parent prompt",
		DefaultCwd:             "/workspace/proj",
		TTSEnabled:             true,
		TTSVoice:               "nova",
		TaskShareParentContext: true,
	}

	// Level 1: task's own llm_model_id wins over parent's task_llm_model_id and llm_model_id.
	taskOwn := Bot{
		ID:            "task-1",
		PodID:         "pod-1",
		Name:          "coder--t1",
		Kind:          BotKindTask,
		ParentBotID:   parent.ID,
		LLMModelID:    "m-task-own",
		ContextWindow: 262144, // legacy stamped value on task row must be ignored
		TaskTitle:     "Fix bug",
	}
	eff := OverlayTaskFromParent(taskOwn, parent)
	if eff.LLMModelID != "m-task-own" {
		t.Fatalf("level 1 LLMModelID = %q, want m-task-own", eff.LLMModelID)
	}
	if eff.ContextWindow != 0 || eff.ReasoningEffort != "" {
		t.Fatalf("level 1 should clear ContextWindow/ReasoningEffort for model record, got cw=%d eff=%q", eff.ContextWindow, eff.ReasoningEffort)
	}
	if eff.TaskOverlay == nil || eff.TaskOverlay.OverrideID != "m-task-own" || eff.TaskOverlay.OverrideSource != TaskModelSourceTask || eff.TaskOverlay.OwnLLMModelID != "m-task-own" {
		t.Fatalf("level 1 TaskOverlay = %+v", eff.TaskOverlay)
	}
	if eff.Temperature != 0.6 || eff.SystemPrompt != "parent prompt" || eff.DefaultCwd != "/workspace/proj" || !eff.TTSEnabled || !eff.TaskShareParentContext {
		t.Fatalf("level 1 other overlaid fields changed unexpectedly: %+v", eff)
	}

	// Re-overlaying is idempotent even if parent's task_llm_model_id changes live.
	parentChanged := parent
	parentChanged.TaskLLMModelID = "m-parent-task-2"
	eff2 := OverlayTaskFromParent(eff, parentChanged)
	if eff2.LLMModelID != "m-task-own" || eff2.TaskOverlay.OverrideSource != TaskModelSourceTask {
		t.Fatalf("re-overlay broke fixed task override: id=%q overlay=%+v", eff2.LLMModelID, eff2.TaskOverlay)
	}

	// Level 2: empty task.llm_model_id inherits parent.task_llm_model_id live.
	taskInherit := Bot{
		ID:          "task-2",
		PodID:       "pod-1",
		Name:        "coder--t2",
		Kind:        BotKindTask,
		ParentBotID: parent.ID,
	}
	effL2 := OverlayTaskFromParent(taskInherit, parent)
	if effL2.LLMModelID != "m-parent-task" || effL2.TaskOverlay.OverrideSource != TaskModelSourceParentTaskDefault {
		t.Fatalf("level 2 got id=%q overlay=%+v", effL2.LLMModelID, effL2.TaskOverlay)
	}
	if effL2.ContextWindow != 0 || effL2.ReasoningEffort != "" {
		t.Fatalf("level 2 should clear ContextWindow/ReasoningEffort, got cw=%d eff=%q", effL2.ContextWindow, effL2.ReasoningEffort)
	}
	// Live parent update propagates when re-overlaid.
	effL2Live := OverlayTaskFromParent(effL2, parentChanged)
	if effL2Live.LLMModelID != "m-parent-task-2" || effL2Live.TaskOverlay.OwnLLMModelID != "" {
		t.Fatalf("level 2 live update failed: id=%q overlay=%+v", effL2Live.LLMModelID, effL2Live.TaskOverlay)
	}

	// Level 3: empty task.llm_model_id and empty parent.task_llm_model_id inherit parent.llm_model_id + parent's ContextWindow/ReasoningEffort.
	parentNoTaskModel := parent
	parentNoTaskModel.TaskLLMModelID = ""
	effL3 := OverlayTaskFromParent(effL2, parentNoTaskModel)
	if effL3.LLMModelID != "m-parent" || effL3.TaskOverlay.OverrideID != "" || effL3.TaskOverlay.OverrideSource != "" {
		t.Fatalf("level 3 got id=%q overlay=%+v", effL3.LLMModelID, effL3.TaskOverlay)
	}
	if effL3.ContextWindow != 131072 || effL3.ReasoningEffort != "high" {
		t.Fatalf("level 3 should keep parent ContextWindow/ReasoningEffort, got cw=%d eff=%q", effL3.ContextWindow, effL3.ReasoningEffort)
	}

	// ResolveEffectiveBot fetches parent from BotGetter and leaves real bots untouched.
	getter := stubBotGetter{parent.ID: parent}
	gotTask := ResolveEffectiveBot(context.Background(), getter, taskInherit)
	if gotTask.LLMModelID != "m-parent-task" {
		t.Fatalf("ResolveEffectiveBot task = %q, want m-parent-task", gotTask.LLMModelID)
	}
	gotReal := ResolveEffectiveBot(context.Background(), getter, parent)
	if gotReal.LLMModelID != "m-parent" || gotReal.TaskOverlay != nil {
		t.Fatalf("ResolveEffectiveBot mutated real bot: %+v", gotReal)
	}
}

func TestGrantBudgetExceededErrorDistinctFromUnavailable(t *testing.T) {
	err := &GrantBudgetExceededError{
		BotID:      "task-1",
		ModelRowID: "m-1",
		ModelLabel: "Shared Model",
		Reason:     "monthly token cap reached",
	}
	if !errors.Is(err, ErrGrantBudgetExceeded) {
		t.Fatal("expected GrantBudgetExceededError to match ErrGrantBudgetExceeded")
	}
	if errors.Is(err, ErrBotModelUnavailable) {
		t.Fatal("GrantBudgetExceededError must NOT match ErrBotModelUnavailable")
	}
	if errors.Is(err, ErrNoLLMConfigured) {
		t.Fatal("GrantBudgetExceededError must NOT match ErrNoLLMConfigured")
	}
}
