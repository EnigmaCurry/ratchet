package model

import (
	"context"
	"strings"
)

// Task model override provenance values recorded on TaskOverlayInfo.
const (
	TaskModelSourceTask              = "task"
	TaskModelSourceParentTaskDefault = "parent_task_default"
)

// TaskOverlayInfo records the provenance of OverlayTaskFromParent so every
// caller (Engine.effectiveBot, Router.ResolveBotModel, Server.effectiveBotForRequest)
// sees the exact same 3-level model selection and live parent snapshot, even
// when ResolveEffectiveBot is invoked more than once on the same Bot value.
type TaskOverlayInfo struct {
	OwnLLMModelID  string // task's own stored llm_model_id ("" = inherit)
	OverrideID     string // winning task override: OwnLLMModelID else parent.TaskLLMModelID ("" = inherit parent)
	OverrideSource string // TaskModelSourceTask | TaskModelSourceParentTaskDefault | ""
	Parent         Bot    // live parent bot snapshot overlaid onto this task
}

// BotGetter is the minimal store seam needed by ResolveEffectiveBot.
type BotGetter interface {
	GetBot(ctx context.Context, id string) (Bot, error)
}

// TaskModelOverride returns the winning task-specific model override ID and its
// source using the canonical precedence:
//  1. task's own llm_model_id (fixed at creation)
//  2. parent's task_llm_model_id (live per-bot default for tasks)
//  3. "" (inherit the parent bot's own chat model)
//
// If task has already been overlaid by OverlayTaskFromParent, its original
// OwnLLMModelID is preserved so repeated overlays stay idempotent.
func TaskModelOverride(task, parent Bot) (overrideID, source string) {
	if !task.IsTask() {
		return "", ""
	}
	ownID := strings.TrimSpace(task.LLMModelID)
	if task.TaskOverlay != nil {
		ownID = strings.TrimSpace(task.TaskOverlay.OwnLLMModelID)
	}
	if ownID != "" {
		return ownID, TaskModelSourceTask
	}
	if pTaskID := strings.TrimSpace(parent.TaskLLMModelID); pTaskID != "" {
		return pTaskID, TaskModelSourceParentTaskDefault
	}
	return "", ""
}

// OverlayTaskFromParent is the single shared parent->task live-config overlay
// used by actor.Engine, llm.Router, and server.Server.
//
// Model precedence for a task:
//  1. task's own llm_model_id
//  2. parent's task_llm_model_id
//  3. parent's llm_model_id (and Account Default if empty)
//
// When a task has an active override (level 1 or 2), ContextWindow and
// ReasoningEffort are left unset (0 / "") so the chosen model's own record
// governs context window, compaction thresholds, and default reasoning effort.
// When inheriting the parent's model (level 3), parent's ContextWindow and
// ReasoningEffort are overlaid unchanged. All other parent config fields
// (Model, VisionModel, VisionLLMModelID, Temperature, SystemPrompt, Env,
// DisabledSkills, TTS*, Avatar*, DefaultCwd, TaskShareParentContext) are
// overlaid unchanged while preserving the task's own identity and metadata.
func OverlayTaskFromParent(bot, parent Bot) Bot {
	if !bot.IsTask() {
		return bot
	}
	ownID := strings.TrimSpace(bot.LLMModelID)
	if bot.TaskOverlay != nil {
		ownID = strings.TrimSpace(bot.TaskOverlay.OwnLLMModelID)
	}
	overrideID, overrideSource := TaskModelOverride(bot, parent)

	bot.Model = parent.Model
	bot.VisionModel = parent.VisionModel
	if overrideID != "" {
		bot.LLMModelID = overrideID
		bot.ContextWindow = 0
		bot.ReasoningEffort = ""
	} else {
		bot.LLMModelID = strings.TrimSpace(parent.LLMModelID)
		bot.ContextWindow = parent.ContextWindow
		bot.ReasoningEffort = parent.ReasoningEffort
	}
	bot.VisionLLMModelID = parent.VisionLLMModelID
	bot.Temperature = parent.Temperature
	bot.SystemPrompt = parent.SystemPrompt
	bot.Env = parent.Env
	bot.DisabledSkills = parent.DisabledSkills
	bot.TTSEnabled = parent.TTSEnabled
	bot.TTSVoice = parent.TTSVoice
	bot.TTSStyle = parent.TTSStyle
	bot.TTSStylePrompt = parent.TTSStylePrompt
	bot.AvatarHead = parent.AvatarHead
	bot.AvatarConfig = parent.AvatarConfig
	bot.DefaultCwd = parent.DefaultCwd
	bot.TaskShareParentContext = parent.TaskShareParentContext
	bot.TaskOverlay = &TaskOverlayInfo{
		OwnLLMModelID:  ownID,
		OverrideID:     overrideID,
		OverrideSource: overrideSource,
		Parent:         parent,
	}
	return bot
}

// ResolveEffectiveBot fetches a task's live parent bot from getter and returns
// OverlayTaskFromParent(bot, parent). Real bots (or tasks without a store or
// missing parent) are returned unchanged.
func ResolveEffectiveBot(ctx context.Context, getter BotGetter, bot Bot) Bot {
	if !bot.IsTask() || bot.ParentBotID == "" || getter == nil {
		return bot
	}
	parent, err := getter.GetBot(ctx, bot.ParentBotID)
	if err != nil {
		return bot
	}
	return OverlayTaskFromParent(bot, parent)
}
