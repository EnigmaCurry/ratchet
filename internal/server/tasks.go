package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// attachNestedTasks populates each real bot's Tasks slice from the Pod's task
// roster. While an encrypted Pod is locked it leaves every Tasks slice nil so
// task metadata (and, for encrypted Pods, sealed task text) is never leaked in
// Pod/Bot listings.
func (s *Server) attachNestedTasks(ctx context.Context, pod model.Pod, bots []model.Bot) error {
	if s.isPodLocked(pod) {
		return nil
	}
	tasks, err := s.deps.Store.ListTasksByPod(ctx, pod.ID)
	if err != nil {
		return err
	}
	byParent := map[string][]model.Bot{}
	for _, t := range tasks {
		s.applyBotLiveState(&t)
		byParent[t.ParentBotID] = append(byParent[t.ParentBotID], t)
	}
	for i := range bots {
		bots[i].Tasks = byParent[bots[i].ID]
	}
	return nil
}

// handleListTasks returns the child tasks of a real bot. A task ID is rejected
// (400) because tasks cannot themselves be parents.
func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	bot, _, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if bot.IsTask() {
		writeError(w, http.StatusBadRequest, "tasks cannot have child tasks")
		return
	}
	tasks, err := s.deps.Store.ListTasksByParent(r.Context(), bot.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if tasks == nil {
		tasks = []model.Bot{}
	}
	for i := range tasks {
		s.applyBotLiveState(&tasks[i])
	}
	writeJSON(w, http.StatusOK, tasks)
}

// handleCreateTask creates a task child of a real, unarchived bot and returns
// the created task JSON. User-initiated tasks start at hop 0.
func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if bot.IsTask() {
		writeError(w, http.StatusBadRequest, "tasks cannot have child tasks")
		return
	}
	if bot.Archived {
		writeError(w, http.StatusConflict, msgBotArchived)
		return
	}
	var req model.TaskCreateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.LLMModelID = strings.TrimSpace(req.LLMModelID)
	if req.LLMModelID != "" {
		botOwnerID := s.botOwnerUserIDForLLM(r.Context(), pod)
		actorUserID := s.actingUserID(r.Context())
		if _, msg := s.validateSelectableTaskModel(r.Context(), botOwnerID, actorUserID, req.LLMModelID, "llm_model_id"); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		if dec := evaluateCrossEndpointPolicy(r.Context(), s.deps.Store, crossEndpointPolicyInput{
			OwnerUserID:          botOwnerID,
			PodEncrypted:         pod.Encrypted,
			ActorIsOwner:         s.isStrictPodOwner(r.Context(), pod, actorUserID),
			ConfirmCrossEndpoint: req.ConfirmCrossEndpoint,
			Before: crossEndpointState{
				ParentChatModelID: bot.LLMModelID,
				BotTaskModelID:    bot.TaskLLMModelID,
				Share:             bot.TaskShareParentContext,
			},
			After: crossEndpointState{
				ParentChatModelID: bot.LLMModelID,
				BotTaskModelID:    bot.TaskLLMModelID,
				Share:             bot.TaskShareParentContext,
				OpenPinnedTasks:   []pinnedTaskModel{{TaskID: "new", ModelID: req.LLMModelID}},
			},
		}); !dec.Allowed {
			writeCrossEndpointPolicyError(w, dec)
			return
		}
	}
	if strings.TrimSpace(req.Prompt) != "" || strings.TrimSpace(req.Description) != "" {
		probe := model.Bot{
			Kind:        model.BotKindTask,
			PodID:       pod.ID,
			ParentBotID: bot.ID,
			LLMModelID:  req.LLMModelID,
		}
		if !s.requireBotLLMReady(w, r, pod, probe, false) {
			return
		}
	}
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	task, err := s.deps.Actor.CreateTaskWithOptions(r.Context(), bot.ID, req, 0)
	if err != nil {
		s.writeOperationError(w, r, "actor", err)
		return
	}
	writeJSON(w, http.StatusCreated, task)
}

// handleCloseTask closes a task via the engine (which cancels its active turn,
// schedules, and hands running jobs to the parent) and returns the updated task.
// The optional JSON body carries model.TaskCloseOptions; an empty body / io.EOF
// succeeds with NotifyParent=false for backward compatibility.
func (s *Server) handleCloseTask(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if !bot.IsTask() {
		writeError(w, http.StatusBadRequest, "bot is not a task")
		return
	}
	var opts model.TaskCloseOptions
	if err := decodeJSON(r, &opts); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if opts.NotifyParent {
		parent, perr := s.deps.Store.GetBot(r.Context(), bot.ParentBotID)
		if perr == nil {
			if !s.requireBotLLMReady(w, r, pod, parent, false) {
				return
			}
		}
	}
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	updated, err := s.deps.Actor.CloseTaskWithOptions(r.Context(), bot.ID, opts)
	if err != nil {
		s.writeOperationError(w, r, "actor", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// enforceReopenTaskCrossEndpointPolicy enforces evaluateCrossEndpointPolicy
// whenever a closed task with a pinned model is about to become open again
// (explicit reopen or auto-reopen via message/interview delivery).
func (s *Server) enforceReopenTaskCrossEndpointPolicy(w http.ResponseWriter, r *http.Request, pod model.Pod, bot model.Bot, confirmCrossEndpoint bool) bool {
	if !bot.IsTask() || bot.TaskStatus != model.TaskStatusClosed || strings.TrimSpace(bot.LLMModelID) == "" {
		return true
	}
	parent, perr := s.deps.Store.GetBot(r.Context(), bot.ParentBotID)
	if perr != nil {
		s.writeStoreError(w, perr)
		return false
	}
	botOwnerID := s.botOwnerUserIDForLLM(r.Context(), pod)
	actorUserID := s.actingUserID(r.Context())
	dec := evaluateCrossEndpointPolicy(r.Context(), s.deps.Store, crossEndpointPolicyInput{
		OwnerUserID:          botOwnerID,
		PodEncrypted:         pod.Encrypted,
		ActorIsOwner:         s.isStrictPodOwner(r.Context(), pod, actorUserID),
		ConfirmCrossEndpoint: confirmCrossEndpoint,
		Before: crossEndpointState{
			ParentChatModelID: parent.LLMModelID,
			BotTaskModelID:    parent.TaskLLMModelID,
			Share:             parent.TaskShareParentContext,
		},
		After: crossEndpointState{
			ParentChatModelID: parent.LLMModelID,
			BotTaskModelID:    parent.TaskLLMModelID,
			Share:             parent.TaskShareParentContext,
			OpenPinnedTasks:   []pinnedTaskModel{{TaskID: bot.ID, ModelID: strings.TrimSpace(bot.LLMModelID)}},
		},
	})
	if !dec.Allowed {
		writeCrossEndpointPolicyError(w, dec)
		return false
	}
	return true
}

// handleReopenTask reopens a closed task and returns the updated task. A task
// whose parent is archived cannot be reopened (tasks follow parent archive).
// Reopening a closed task with a pinned model is subject to the same
// cross-endpoint pairing policy as creating or editing a bot/task model.
func (s *Server) handleReopenTask(w http.ResponseWriter, r *http.Request) {
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if !bot.IsTask() {
		writeError(w, http.StatusBadRequest, "bot is not a task")
		return
	}
	var req model.TaskReopenRequest
	if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if parent, err := s.deps.Store.GetBot(r.Context(), bot.ParentBotID); err == nil && parent.Archived {
		writeError(w, http.StatusConflict, "parent bot is archived — restore it in Pod Settings -> Bots first")
		return
	}
	if !s.enforceReopenTaskCrossEndpointPolicy(w, r, pod, bot, req.ConfirmCrossEndpoint) {
		return
	}
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	updated, err := s.deps.Actor.ReopenTask(r.Context(), bot.ID)
	if err != nil {
		s.writeOperationError(w, r, "actor", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
