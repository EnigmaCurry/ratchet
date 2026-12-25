package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// bashApprovalActor is the narrow actor capability used by approval HTTP
// handlers and Pod lifecycle hooks (implemented by *actor.Engine).
type bashApprovalActor interface {
	ResolveBashApproval(ctx context.Context, botID, approvalID, who string, req model.BashApprovalActionRequest, isPodOwner bool) (model.BashApprovalActionResponse, error)
	SweepPodExpiredApprovals(ctx context.Context, podID string) int
	CancelBotBashApprovals(ctx context.Context, botID, cancelledBy string) int
	CancelApprovedBashApprovalsForPod(ctx context.Context, podID, cancelledBy string) int
}

var _ bashApprovalActor = (*actor.Engine)(nil)

func (s *Server) bashApprovalStore() model.BashApprovalStore {
	if s.deps.Store == nil {
		return nil
	}
	st, _ := s.deps.Store.(model.BashApprovalStore)
	return st
}

func (s *Server) pendingApprovalCountMap(ctx context.Context) map[string]int {
	st := s.bashApprovalStore()
	if st == nil {
		return nil
	}
	m, err := st.CountPendingBashApprovalsByPodMap(ctx, time.Now().UTC())
	if err != nil {
		return nil
	}
	return m
}

func (s *Server) pendingApprovalCountForPod(ctx context.Context, podID string) int {
	st := s.bashApprovalStore()
	if st == nil {
		return 0
	}
	cnt, err := st.CountPendingBashApprovalsByPod(ctx, podID, time.Now().UTC())
	if err != nil {
		return 0
	}
	return cnt
}

func (s *Server) pendingApprovalPromptsForBot(ctx context.Context, botID string) []model.BashApprovalPrompt {
	st := s.bashApprovalStore()
	if st == nil {
		return nil
	}
	list, err := st.ListPendingBashApprovalsByBot(ctx, botID)
	if err != nil || len(list) == 0 {
		return nil
	}
	now := time.Now().UTC()
	out := make([]model.BashApprovalPrompt, 0, len(list))
	for _, a := range list {
		if a.ExpiresAt != nil && !a.ExpiresAt.After(now) {
			continue
		}
		out = append(out, a.ToPrompt())
	}
	return out
}

// handleGetBashApprovalPreset returns the one-click starter example policy
// rules (GET /api/bash-approval/preset).
func (s *Server) handleGetBashApprovalPreset(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, bashgate.StarterPresetPolicy())
}

// handleUpdatePodBashApprovalPolicy validates and persists a Pod's bash command
// approval policy (PUT /api/pods/{podID}/bash-approval-policy). Owner only.
func (s *Server) handleUpdatePodBashApprovalPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}

	var rawPolicy model.PodBashApprovalPolicy
	if err := decodeJSON(r, &rawPolicy); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cleanPolicy, err := model.NormalizeAndValidateBashApprovalPolicy(&rawPolicy)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	unlock := s.lockPodPolicy(pod.ID)
	defer unlock()
	// The wait can have been long: the user may not own the Pod any more, and may be gone.
	if _, _, ok := s.requirePodAccess(w, r.WithContext(context.WithoutCancel(r.Context())), pod.ID, model.PodRoleOwner); !ok {
		return
	}
	updated, err := s.changePodPolicyLocked(r.Context(), pod.ID, &cleanPolicy, func(ctx context.Context) (model.Pod, error) {
		policy := &cleanPolicy
		return s.changePod(ctx, pod.ID, model.PodChange{BashApprovalPolicy: &policy})
	})
	unlock()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	if updated.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(updated.ID)
	}
	if s.deps.Hub != nil {
		s.deps.Hub.Publish(model.SSEEvent{Type: "pod_updated", PodID: updated.ID, Payload: actor.PodForEvent(r.Context(), s.deps.Store, s.deps.Sandbox, updated)})
	}

	outPolicy := cleanPolicy
	if updated.BashApprovalPolicy != nil {
		outPolicy = *updated.BashApprovalPolicy
	}
	writeJSON(w, http.StatusOK, model.UpdatePodBashApprovalPolicyResponse{
		BashApprovalPolicy: outPolicy,
	})
}

// handleTestPodBashApprovalPolicy evaluates a sample command against either an
// unsaved draft policy or the Pod's saved policy so operators can test rule
// order and syntax before saving (POST /api/pods/{podID}/bash-approval-policy/test).
func (s *Server) handleTestPodBashApprovalPolicy(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}

	var req model.TestBashApprovalPolicyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tool := model.BashApprovalToolBash
	if model.IsFileWriteTool(req.Tool) {
		tool = req.Tool
		if err := bashgate.CheckFilePath(tool, req.Path); err != nil { // the tool refuses it too
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else if req.Tool != "" && req.Tool != tool {
		writeError(w, http.StatusBadRequest, "tool must be bash, write_file or edit_file")
		return
	} else if strings.TrimSpace(req.Command) == "" {
		writeError(w, http.StatusBadRequest, "command is required")
		return
	}

	var policy model.PodBashApprovalPolicy
	if req.Policy != nil {
		clean, verr := model.NormalizeAndValidateBashApprovalPolicy(req.Policy)
		if verr != nil {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
		policy = clean
	} else if pod.BashApprovalPolicy != nil {
		policy = *pod.BashApprovalPolicy
	} else {
		policy = model.PodBashApprovalPolicy{Mode: model.BashApprovalModeOff}
	}

	humanStarted := true
	if req.HumanStarted != nil {
		humanStarted = *req.HumanStarted
	}

	dec, err := bashgate.NewRuleEngine().Evaluate(r.Context(), bashgate.EvalRequest{
		Command:      req.Command,
		Path:         req.Path,
		Tool:         tool,
		HumanStarted: humanStarted,
		Policy:       policy,
		PodEnv:       pod.Env,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, dec)
}

// handleResolveBashApproval answers a pending bash/monitor command approval
// (POST /api/bots/{botID}/approvals/{approvalID}).
// Pod-owner only in this version (ruling g).
func (s *Server) handleResolveBashApproval(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Actor == nil {
		writeError(w, http.StatusServiceUnavailable, "actor runner unavailable")
		return
	}
	aprActor, ok := s.deps.Actor.(bashApprovalActor)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "bash approvals unavailable")
		return
	}
	bot, pod, ok := s.requireUnlockedBot(w, r)
	if !ok {
		return
	}
	if bot.Archived {
		writeError(w, http.StatusConflict, "bot is archived")
		return
	}
	if bot.IsTask() && bot.TaskStatus == model.TaskStatusClosed {
		writeError(w, http.StatusConflict, "task is closed")
		return
	}

	var req model.BashApprovalActionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if decision != "approve" && decision != "deny" {
		writeError(w, http.StatusBadRequest, "decision must be \"approve\" or \"deny\"")
		return
	}
	// Approve checks LLM readiness upfront so we don't run a side-effecting
	// command only to fail the follow-up LLM step. Deny is ALWAYS permitted
	// even if the LLM endpoint is down or revoked.
	if decision == "approve" {
		if !s.requireBotLLMReady(w, r, pod, bot, false) {
			return
		}
	}

	u, uok := s.currentUser(w, r)
	if !uok {
		return
	}
	isOwner, err := s.deps.Store.CheckPodAccess(r.Context(), u.ID, pod.ID, model.PodRoleOwner)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !isOwner {
		writeError(w, http.StatusForbidden, "only the Pod owner may answer command approvals")
		return
	}

	who := s.deps.UserFromContext(r.Context())
	if strings.TrimSpace(who) == "" {
		who = u.Username
	}
	approvalID := strings.TrimSpace(r.PathValue("approvalID"))
	if approvalID == "" {
		writeError(w, http.StatusBadRequest, "approval id is required")
		return
	}

	resp, err := aprActor.ResolveBashApproval(r.Context(), bot.ID, approvalID, who, req, isOwner)
	if err != nil {
		switch {
		case errors.Is(err, model.ErrPodLocked):
			s.writeStoreError(w, err)
		case errors.Is(err, model.ErrNotFound):
			writeError(w, http.StatusNotFound, "approval not found")
		case errors.Is(err, model.ErrBashApprovalExpired):
			writeError(w, http.StatusConflict, "approval has expired")
		case errors.Is(err, model.ErrBashApprovalNotPending):
			writeError(w, http.StatusConflict, "approval is no longer pending")
		case errors.Is(err, model.ErrBashApprovalHashMismatch):
			writeError(w, http.StatusConflict, "approval command hash mismatch")
		case errors.Is(err, actor.ErrBashApprovalOwnerRequired):
			writeError(w, http.StatusForbidden, err.Error())
		case errors.Is(err, actor.ErrBashApprovalPolicyInvalid):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}

	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	writeJSON(w, http.StatusOK, resp)
}
