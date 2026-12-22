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
	Frozen         bool   // when true, ResolveEffectiveBot reuses this consistent snapshot without re-fetching parent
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
// missing parent) are returned unchanged. When bot.TaskOverlay.Frozen is true,
// the already-overlaid snapshot is reused directly so callers making multiple
// decisions in one turn iteration see a single consistent read.
func ResolveEffectiveBot(ctx context.Context, getter BotGetter, bot Bot) Bot {
	if !bot.IsTask() || bot.ParentBotID == "" || getter == nil {
		return bot
	}
	if bot.TaskOverlay != nil && bot.TaskOverlay.Frozen {
		return bot
	}
	parent, err := getter.GetBot(ctx, bot.ParentBotID)
	if err != nil {
		return bot
	}
	return OverlayTaskFromParent(bot, parent)
}

// FreezeTaskOverlay returns a shallow copy of bot whose TaskOverlay (if any) is
// marked Frozen so subsequent ResolveEffectiveBot calls within the same turn
// iteration reuse this exact parent snapshot without a second DB read.
func FreezeTaskOverlay(bot Bot) Bot {
	if bot.TaskOverlay == nil {
		return bot
	}
	cp := *bot.TaskOverlay
	cp.Frozen = true
	bot.TaskOverlay = &cp
	return bot
}

// ConfiguredModelStore is the minimal store seam for resolving a configured
// model ID (or account default) to its endpoint ID directly from stored rows,
// independent of runtime model availability or fallback state.
type ConfiguredModelStore interface {
	GetLLMModel(ctx context.Context, id string) (LLMModel, error)
	GetUserSettings(ctx context.Context, userID string) (*UserSettings, error)
}

// ResolveConfiguredModelEndpoint resolves modelID (falling back to ownerUserID's
// DefaultLLMModelID when empty) to its stored EndpointID. Returns ("", false)
// when the model or endpoint is unknown, missing, or st is nil.
func ResolveConfiguredModelEndpoint(ctx context.Context, st ConfiguredModelStore, ownerUserID, modelID string) (string, bool) {
	if st == nil {
		return "", false
	}
	id := strings.TrimSpace(modelID)
	if id == "" {
		ownerUserID = strings.TrimSpace(ownerUserID)
		if ownerUserID == "" {
			return "", false
		}
		us, err := st.GetUserSettings(ctx, ownerUserID)
		if err != nil || us == nil {
			return "", false
		}
		id = strings.TrimSpace(us.DefaultLLMModelID)
	}
	if id == "" {
		return "", false
	}
	m, err := st.GetLLMModel(ctx, id)
	if err != nil {
		return "", false
	}
	ep := strings.TrimSpace(m.EndpointID)
	if ep == "" {
		return "", false
	}
	return ep, true
}

// AreConfiguredModelsCrossEndpoint reports whether taskModelID is configured
// on a different endpoint than parentModelID (with empty parentModelID
// resolving to ownerUserID's Account Default). Empty taskModelID inherits the
// parent's model (returns false). Unknown or missing endpoints fail closed
// (returns true) regardless of runtime availability or fallback state.
func AreConfiguredModelsCrossEndpoint(ctx context.Context, st ConfiguredModelStore, ownerUserID, parentModelID, taskModelID string) bool {
	taskModelID = strings.TrimSpace(taskModelID)
	if taskModelID == "" {
		return false
	}
	taskEP, okTask := ResolveConfiguredModelEndpoint(ctx, st, ownerUserID, taskModelID)
	if !okTask {
		return true
	}
	parentEP, okParent := ResolveConfiguredModelEndpoint(ctx, st, ownerUserID, parentModelID)
	if !okParent {
		return true
	}
	return taskEP != parentEP
}
