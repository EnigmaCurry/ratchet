package actor

import (
	"context"
	"encoding/json"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// taskMetadataSystemPrompt instructs the low-priority metadata inference call.
// It is also how test fakes recognize the request.
const taskMetadataSystemPrompt = `You name tasks. Given the first prompt of a task, reply with ONLY a JSON object of the form {"title": "...", "description": "..."}.
- title: a concise 2-6 word title, no quotes, no trailing punctuation.
- description: one concise sentence (at most 160 characters) describing what the task should accomplish.
Do not add any other text.`

const (
	taskMetadataTimeout      = 20 * time.Second
	taskMetadataMaxTokens    = 512
	taskMetadataMaxPrompt    = 4000
	taskMetadataMaxDescRunes = 160
)

// taskNeedsMetadata reports whether a task still has an inferable blank field:
// a title or description that is empty and not manually pinned.
func taskNeedsMetadata(t model.Bot) bool {
	if !t.IsTask() {
		return false
	}
	return (!t.TaskTitleManual && strings.TrimSpace(t.TaskTitle) == "") ||
		(!t.TaskDescriptionManual && strings.TrimSpace(t.TaskDescription) == "")
}

// isTaskPromptMessage reports whether m is a work prompt (a user message, or a
// delegating bot's message) rather than an informational/system event.
func isTaskPromptMessage(m model.Message) bool {
	return m.Role == "user" && (m.EventType == model.EventUserMessage || m.EventType == model.EventBotMessage)
}

// firstTaskPromptForMetadata returns the raw text of a task's first prompt when
// the turn about to run is the task's first one (no checkpoint and no prior
// assistant reply on the thread), the task still needs metadata, and inference
// has not already been launched for it in this process. It does not claim the
// task: spawnTaskMetadataInference does that when it actually launches, so a
// turn cancelled before its first LLM call does not suppress inference. Across
// restarts, the "no prior assistant reply" rule keeps later prompts from
// re-triggering it.
func (e *Engine) firstTaskPromptForMetadata(bot model.Bot, checkpoint *model.Checkpoint, recent []model.Message) string {
	if !taskNeedsMetadata(bot) || checkpoint != nil {
		return ""
	}
	first := ""
	for _, m := range recent {
		if m.Role == "assistant" {
			return ""
		}
		if first == "" && isTaskPromptMessage(m) {
			first = strings.TrimSpace(unwrapEventEnvelope(m.Content))
		}
	}
	if first == "" {
		return ""
	}
	e.mu.Lock()
	started := e.taskMetaStarted[bot.ID]
	e.mu.Unlock()
	if started {
		return ""
	}
	return first
}

// claimTaskMetadataInference marks a task's one-shot inference as launched,
// reporting false if it already was.
func (e *Engine) claimTaskMetadataInference(taskID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.taskMetaStarted == nil {
		e.taskMetaStarted = make(map[string]bool)
	}
	if e.taskMetaStarted[taskID] {
		return false
	}
	e.taskMetaStarted[taskID] = true
	return true
}

// spawnTaskMetadataInference infers a missing title/description for a task
// from its first prompt on a tracked background goroutine. It is started only
// after the task's first P0 turn LLM call has returned, so on a single-slot LLM
// the P3 request never runs ahead of it. It claims the task (at most one launch
// per process) and never touches bot_state or the sandbox turn lifecycle.
func (e *Engine) spawnTaskMetadataInference(pod model.Pod, task model.Bot, firstPrompt string) {
	if e.deps.LLM == nil || strings.TrimSpace(firstPrompt) == "" {
		return
	}
	if e.isHeld(task.ID) || !e.claimTaskMetadataInference(task.ID) {
		return
	}
	e.mu.Lock()
	baseCtx := e.baseCtx
	e.mu.Unlock()
	if baseCtx != nil && baseCtx.Err() != nil {
		return
	}
	if !e.wg.TryAdd() {
		return
	}
	go func() {
		defer e.wg.Done()
		ctx, cancel := context.WithTimeout(baseCtx, taskMetadataTimeout)
		defer cancel()
		e.inferTaskMetadata(ctx, pod, task, firstPrompt)
	}()
}

// inferTaskMetadata runs the P3 low-reasoning inference and stores whatever
// blank, non-manual fields it can fill.
func (e *Engine) inferTaskMetadata(ctx context.Context, pod model.Pod, task model.Bot, firstPrompt string) {
	if e.isPodLocked(pod) {
		return
	}
	if r := []rune(firstPrompt); len(r) > taskMetadataMaxPrompt {
		firstPrompt = string(r[:taskMetadataMaxPrompt]) + "..."
	}
	// Task title & description generation always stays on the parent bot's model
	// while still attributing the usage row to (parent.ID, task.ID).
	metaBot := task
	if task.IsTask() && task.ParentBotID != "" {
		if e.deps.Store != nil {
			if parent, perr := e.deps.Store.GetBot(ctx, task.ParentBotID); perr == nil {
				metaBot = parent
			} else if task.TaskOverlay != nil {
				metaBot = task.TaskOverlay.Parent
			}
		} else if task.TaskOverlay != nil {
			metaBot = task.TaskOverlay.Parent
		}
	}
	target, rerr := e.resolveBotModel(ctx, pod, metaBot, "chat")
	if rerr != nil {
		return
	}
	var streamed strings.Builder
	usageBotID, usageTaskID := model.BotUsageIDs(task)
	resp, err := e.deps.LLM.CompleteStream(ctx, model.ChatRequest{
		Priority:        model.PriorityCompaction,
		UserID:          podOwnerID(pod),
		BotID:           usageBotID,
		TaskID:          usageTaskID,
		Purpose:         model.UsagePurposeTaskTitle,
		Model:           target.ModelID,
		Target:          target,
		ReasoningEffort: "low",
		MaxTokens:       taskMetadataMaxTokens,
		Messages: []model.ChatMessage{
			{Role: "system", Content: taskMetadataSystemPrompt},
			{Role: "user", Content: "First prompt:\n\n" + firstPrompt},
		},
	}, func(d model.StreamDelta) {
		streamed.WriteString(d.ContentDelta)
	})
	if err != nil {
		return
	}
	raw := resp.Content
	if strings.TrimSpace(raw) == "" {
		raw = streamed.String()
	}
	title, desc := parseTaskMetadata(raw)
	if title == "" && desc == "" {
		return
	}
	if e.isPodLocked(pod) || ctx.Err() != nil {
		return
	}
	updated, titleChanged, descChanged, err := e.deps.Store.UpdateTaskAutoMetadata(ctx, task.ID, title, desc)
	if err != nil || e.isPodLocked(pod) || ctx.Err() != nil {
		return
	}
	if titleChanged {
		e.appendTaskEvent(ctx, pod, updated, model.TaskEventPayload{
			Action:    model.TaskActionTitled,
			TaskID:    updated.ID,
			TaskTitle: updated.TaskTitle,
		})
	}
	if titleChanged || descChanged {
		e.publish(model.SSEEvent{Type: "bot_updated", PodID: pod.ID, BotID: updated.ID, Payload: updated})
	}
}

var (
	taskMetaJSONRe  = regexp.MustCompile(`(?s)\{.*\}`)
	taskMetaTitleRe = regexp.MustCompile(`(?im)^\s*[*_#]*\s*title\s*[*_]*\s*:\s*(.+)$`)
	taskMetaDescRe  = regexp.MustCompile(`(?im)^\s*[*_#]*\s*description\s*[*_]*\s*:\s*(.+)$`)
	taskMetaThinkRe = regexp.MustCompile(`(?is)<think>.*?</think>`)
)

// parseTaskMetadata extracts a sanitized title and description from the
// model's reply: a JSON object first, then "Title:" / "Description:" lines.
func parseTaskMetadata(raw string) (string, string) {
	raw = strings.TrimSpace(taskMetaThinkRe.ReplaceAllString(raw, ""))
	if raw == "" {
		return "", ""
	}
	var title, desc string
	if m := taskMetaJSONRe.FindString(raw); m != "" {
		var obj struct {
			Title       string `json:"title"`
			Description string `json:"description"`
		}
		if json.Unmarshal([]byte(m), &obj) == nil {
			title, desc = obj.Title, obj.Description
		}
	}
	if title == "" && desc == "" {
		if m := taskMetaTitleRe.FindStringSubmatch(raw); m != nil {
			title = m[1]
		}
		if m := taskMetaDescRe.FindStringSubmatch(raw); m != nil {
			desc = m[1]
		}
	}
	return sanitizeTaskTitle(title), sanitizeTaskDescription(desc)
}

// sanitizeTaskDescription collapses whitespace, strips wrapping quotes and
// caps an inferred description at taskMetadataMaxDescRunes.
func sanitizeTaskDescription(raw string) string {
	d := strings.Join(strings.Fields(raw), " ")
	d = strings.Trim(d, "\"'`*_ ")
	if r := []rune(d); len(r) > taskMetadataMaxDescRunes {
		d = strings.TrimSpace(string(r[:taskMetadataMaxDescRunes-1])) + "…"
	}
	return d
}

// unwrapEventEnvelope returns the body of an <event ...>...</event> inbound
// envelope (unescaped), or s unchanged when it is not an envelope.
func unwrapEventEnvelope(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "<event") || !strings.HasSuffix(t, "</event>") {
		return s
	}
	open := strings.Index(t, ">")
	if open < 0 {
		return s
	}
	body := t[open+1 : len(t)-len("</event>")]
	return html.UnescapeString(body)
}
