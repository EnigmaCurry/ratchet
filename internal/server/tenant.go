package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// currentUser resolves the authenticated tenant user record. In dev/proxy mode
// (or legacy tests), a missing users row is lazily provisioned via EnsureUser
// (first user becomes admin). Disabled accounts are rejected with 403.
func (s *Server) currentUser(w http.ResponseWriter, r *http.Request) (model.User, bool) {
	userID := strings.TrimSpace(s.deps.UserFromContext(r.Context()))
	if userID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return model.User{}, false
	}
	if s.deps.Store == nil {
		return model.User{ID: userID, Username: userID, DisplayName: userID, Role: model.UserRoleAdmin}, true
	}
	u, err := s.deps.Store.GetUser(r.Context(), userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Provision user lazily when running in dev/proxy mode or when an
			// earlier FIDO credential pre-dated the users table.
			role := ""
			if s.deps.Cfg.EffectiveAuthMode() == "dev" {
				role = model.UserRoleAdmin
			}
			u, err = s.deps.Store.EnsureUser(r.Context(), userID, userID, role)
			if err != nil {
				s.writeStoreError(w, err)
				return model.User{}, false
			}
		} else {
			s.writeStoreError(w, err)
			return model.User{}, false
		}
	}
	if u.Disabled {
		writeError(w, http.StatusForbidden, msgAccountDisabled)
		return model.User{}, false
	}
	return u, true
}

// resolveUserReadOnly looks up the user without writing an HTTP error (used by
// GET /api/me).
func (s *Server) resolveUserReadOnly(ctx context.Context, userID string) model.User {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return model.User{}
	}
	if s.deps.Store == nil {
		return model.User{ID: userID, Username: userID, DisplayName: userID, Role: model.UserRoleAdmin}
	}
	u, err := s.deps.Store.GetUser(ctx, userID)
	if err == nil {
		return u
	}
	role := ""
	if s.deps.Cfg.EffectiveAuthMode() == "dev" {
		role = model.UserRoleAdmin
	}
	if ensured, eerr := s.deps.Store.EnsureUser(ctx, userID, userID, role); eerr == nil {
		return ensured
	}
	return model.User{ID: userID, Username: userID, DisplayName: userID, Role: model.UserRoleUser}
}

// requireAdmin enforces that the authenticated user is an active admin.
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (model.User, bool) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return model.User{}, false
	}
	if !u.IsAdmin() {
		writeError(w, http.StatusForbidden, "admin privileges required")
		return model.User{}, false
	}
	return u, true
}

// requirePodAccess is the single authorization seam for every Pod-scoped
// endpoint. It checks pod_members via Store.CheckPodAccess so future multi-user
// Pod sharing works without changing handlers. Missing or unauthorized Pods
// both return 404 Not Found to prevent cross-tenant existence probing.
func (s *Server) requirePodAccess(w http.ResponseWriter, r *http.Request, podID string, minRole model.PodRole) (model.Pod, model.User, bool) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return model.Pod{}, model.User{}, false
	}
	pod, err := s.deps.Store.GetPod(r.Context(), podID)
	if err != nil {
		s.writeAccessLookupError(w, err)
		return model.Pod{}, model.User{}, false
	}
	allowed, err := s.hasPodAccess(r.Context(), u, pod, minRole)
	if err != nil {
		s.writeStoreError(w, err)
		return model.Pod{}, model.User{}, false
	}
	if !allowed {
		writeError(w, http.StatusNotFound, "not found")
		return model.Pod{}, model.User{}, false
	}
	return pod, u, true
}

// hasPodAccess is requirePodAccess's check. A legacy Pod with no owner is reachable
// only by active admins, never by every tenant.
func (s *Server) hasPodAccess(ctx context.Context, u model.User, pod model.Pod, minRole model.PodRole) (bool, error) {
	allowed, err := s.deps.Store.CheckPodAccess(ctx, u.ID, pod.ID, minRole)
	if err != nil {
		return false, err
	}
	return allowed || (strings.TrimSpace(pod.OwnerUserID) == "" && u.IsAdmin()), nil
}

// accessLostError is the answer to one who may not do any more what they began.
type accessLostError struct {
	status int
	text   string
}

func (e *accessLostError) Error() string { return e.text }

// stillOwner is requirePodAccess's check for an owner, for what goes on after a wait. An
// error that says that userID is none any more is an accessLostError.
func (s *Server) stillOwner(ctx context.Context, userID, podID string) error {
	notFound := &accessLostError{http.StatusNotFound, "not found"}
	u, err := s.deps.Store.GetUser(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return notFound
	}
	if err != nil {
		return err
	}
	if u.Disabled {
		return &accessLostError{http.StatusForbidden, msgAccountDisabled}
	}
	if ok, err := s.mayImport(ctx, u, podID); err != nil {
		return err
	} else if !ok {
		return notFound
	}
	return nil
}

// requireBotAccess resolves botID and checks Pod membership on bot.PodID.
func (s *Server) requireBotAccess(w http.ResponseWriter, r *http.Request, botID string, minRole model.PodRole) (model.Bot, model.Pod, model.User, bool) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return model.Bot{}, model.Pod{}, model.User{}, false
	}
	bot, err := s.deps.Store.GetBot(r.Context(), botID)
	if err != nil {
		s.writeAccessLookupError(w, err)
		return model.Bot{}, model.Pod{}, model.User{}, false
	}
	pod, err := s.deps.Store.GetPod(r.Context(), bot.PodID)
	if err != nil {
		s.writeAccessLookupError(w, err)
		return model.Bot{}, model.Pod{}, model.User{}, false
	}
	allowed, err := s.deps.Store.CheckPodAccess(r.Context(), u.ID, pod.ID, minRole)
	if err != nil {
		s.writeStoreError(w, err)
		return model.Bot{}, model.Pod{}, model.User{}, false
	}
	if !allowed {
		// A legacy Pod with no owner is reachable only by active admins, never
		// by every tenant; everything else stays 404 to prevent probing.
		if strings.TrimSpace(pod.OwnerUserID) != "" || !u.IsAdmin() {
			writeError(w, http.StatusNotFound, "not found")
			return model.Bot{}, model.Pod{}, model.User{}, false
		}
	}
	return bot, pod, u, true
}

// requireWebhookAccess resolves webhookID and checks Pod membership.
func (s *Server) requireWebhookAccess(w http.ResponseWriter, r *http.Request, webhookID string, minRole model.PodRole) (model.Webhook, model.Pod, model.User, bool) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return model.Webhook{}, model.Pod{}, model.User{}, false
	}
	wh, err := s.deps.Store.GetWebhook(r.Context(), webhookID)
	if err != nil {
		s.writeAccessLookupError(w, err)
		return model.Webhook{}, model.Pod{}, model.User{}, false
	}
	pod, err := s.deps.Store.GetPod(r.Context(), wh.PodID)
	if err != nil {
		s.writeAccessLookupError(w, err)
		return model.Webhook{}, model.Pod{}, model.User{}, false
	}
	allowed, err := s.deps.Store.CheckPodAccess(r.Context(), u.ID, pod.ID, minRole)
	if err != nil {
		s.writeStoreError(w, err)
		return model.Webhook{}, model.Pod{}, model.User{}, false
	}
	if !allowed {
		// A legacy Pod with no owner is reachable only by active admins, never
		// by every tenant; everything else stays 404 to prevent probing.
		if strings.TrimSpace(pod.OwnerUserID) != "" || !u.IsAdmin() {
			s.refuseWebhookChange(w, r, u, pod)
			return model.Webhook{}, model.Pod{}, model.User{}, false
		}
	}
	return wh, pod, u, true
}

// refuseWebhookChange answers a user who may not change the webhooks of pod. One who can see
// them, as a viewer, is told why; to others the Pod does not exist.
func (s *Server) refuseWebhookChange(w http.ResponseWriter, r *http.Request, u model.User, pod model.Pod) {
	if sees, err := s.hasPodAccess(r.Context(), u, pod, model.PodRoleViewer); err != nil || !sees {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeError(w, http.StatusForbidden, "only an owner or an editor of this Pod can change its webhooks")
}

// writeAccessLookupError maps a missing target row to the same generic 404 body
// returned when the caller lacks Pod membership, so status and body do not
// distinguish nonexistent IDs from another tenant's resources.
func (s *Server) writeAccessLookupError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	s.writeStoreError(w, err)
}

func (s *Server) effectiveUserMaxPods(u model.User) int {
	if u.MaxPods > 0 {
		return u.MaxPods
	}
	return s.deps.Cfg.DefaultUserMaxPods
}

// --- Self-Service Account Profile -------------------------------------------

func (s *Server) handleGetAccountProfile(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, model.AccountProfileResponse{
		ID:               u.ID,
		Username:         u.Username,
		DisplayName:      u.DisplayName,
		Email:            u.Email,
		Role:             u.Role,
		MaxPods:          s.effectiveUserMaxPods(u),
		MaxRunningPods:   firstPosInt(u.MaxRunningPods, s.deps.Cfg.DefaultUserMaxRunningPods),
		MaxTotalCPUs:     firstPosFloat(u.MaxTotalCPUs, s.deps.Cfg.DefaultUserMaxCPUs),
		MaxTotalMemoryMB: firstPosInt64(u.MaxTotalMemoryMB, s.deps.Cfg.DefaultUserMaxMemoryMB),
	})
}

func (s *Server) handleUpdateAccountProfile(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var req model.AccountProfileUpdateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The username is fixed once chosen at sign-up; only an admin can rename an
	// account. Sending the current username (or none) is accepted.
	if username := strings.ToLower(strings.TrimSpace(req.Username)); username != "" && username != u.Username {
		writeError(w, http.StatusForbidden, "usernames can only be changed by an admin")
		return
	}
	_, updated, err := s.deps.Store.EditUser(r.Context(), u.ID, func(model.User, int) (model.UserChange, error) {
		return model.UserChange{DisplayName: &req.DisplayName, Email: &req.Email}, nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, model.AccountProfileResponse{
		ID:               updated.ID,
		Username:         updated.Username,
		DisplayName:      updated.DisplayName,
		Email:            updated.Email,
		Role:             updated.Role,
		MaxPods:          s.effectiveUserMaxPods(updated),
		MaxRunningPods:   firstPosInt(updated.MaxRunningPods, s.deps.Cfg.DefaultUserMaxRunningPods),
		MaxTotalCPUs:     firstPosFloat(updated.MaxTotalCPUs, s.deps.Cfg.DefaultUserMaxCPUs),
		MaxTotalMemoryMB: firstPosInt64(updated.MaxTotalMemoryMB, s.deps.Cfg.DefaultUserMaxMemoryMB),
	})
}

// --- Admin User & Invite Management -----------------------------------------

func (s *Server) handleAdminListUsers(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	users, err := s.deps.Store.ListUsers(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := make([]model.AdminUserSummary, 0, len(users))
	for _, u := range users {
		podCount, _ := s.deps.Store.CountPodsByOwner(r.Context(), u.ID)
		sessions, _ := s.deps.Store.ListAuthSessions(r.Context(), u.ID)
		creds, _ := s.deps.Store.ListLoginCredentialsForUser(r.Context(), u.ID)
		grantees, _ := s.deps.Store.ListLLMGranteeUserIDsForGrantor(r.Context(), u.ID)
		out = append(out, model.AdminUserSummary{
			User:                  u,
			PodCount:              podCount,
			SessionCount:          len(sessions),
			CredentialCount:       len(creds),
			SharedLLMGranteeCount: len(grantees),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

var errLastAdmin = errors.New("cannot disable or demote the last active admin")

func (s *Server) handleAdminUpdateUser(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	target, err := s.deps.Store.GetUser(r.Context(), targetID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var req model.AdminUpdateUserRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// As with a Pod, only what differs from the user as this request found it is a change:
	// the rest stays as it is stored by the time that this is saved.
	var change model.UserChange
	if req.Username != nil {
		if name := strings.ToLower(strings.TrimSpace(*req.Username)); name != "" && name != target.Username {
			if code, err := s.checkNewUsername(r.Context(), name, target.ID); err != nil {
				writeError(w, code, err.Error())
				return
			}
			change.Username = &name
		}
	}
	if req.Role != nil {
		role := strings.ToLower(strings.TrimSpace(*req.Role))
		if role != model.UserRoleAdmin && role != model.UserRoleUser {
			writeError(w, http.StatusBadRequest, "role must be \"admin\" or \"user\"")
			return
		}
		named(&change.Role, target.Role, role)
	}
	if req.Disabled != nil {
		named(&change.Disabled, target.Disabled, *req.Disabled)
	}
	if req.AllowPrivateLLMEndpoints != nil {
		named(&change.AllowPrivateLLMEndpoints, target.AllowPrivateLLMEndpoints, *req.AllowPrivateLLMEndpoints)
	}
	if req.MaxPods != nil {
		if *req.MaxPods < 0 {
			writeError(w, http.StatusBadRequest, "max_pods must be >= 0")
			return
		}
		named(&change.MaxPods, target.MaxPods, *req.MaxPods)
	}
	if req.MaxRunningPods != nil {
		if *req.MaxRunningPods < 0 {
			writeError(w, http.StatusBadRequest, "max_running_pods must be >= 0")
			return
		}
		named(&change.MaxRunningPods, target.MaxRunningPods, *req.MaxRunningPods)
	}
	// A quota from before there were bounds goes on, also when the form sends it back.
	var newCPUs float64
	var newMemoryMB int64
	if req.MaxTotalCPUs != nil {
		if *req.MaxTotalCPUs < 0 {
			writeError(w, http.StatusBadRequest, "max_total_cpus must be >= 0")
			return
		}
		if named(&change.MaxTotalCPUs, target.MaxTotalCPUs, *req.MaxTotalCPUs); change.MaxTotalCPUs != nil {
			newCPUs = *change.MaxTotalCPUs
		}
	}
	if req.MaxTotalMemoryMB != nil {
		if *req.MaxTotalMemoryMB < 0 {
			writeError(w, http.StatusBadRequest, "max_total_memory_mb must be >= 0")
			return
		}
		if named(&change.MaxTotalMemoryMB, target.MaxTotalMemoryMB, *req.MaxTotalMemoryMB); change.MaxTotalMemoryMB != nil {
			newMemoryMB = *change.MaxTotalMemoryMB
		}
	}
	if err := model.CheckUserQuota(newCPUs, newMemoryMB); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	before, updated, err := s.deps.Store.EditUser(r.Context(), target.ID, func(cur model.User, activeAdmins int) (model.UserChange, error) {
		// Guard: never demote or disable the last active admin.
		stays := (change.Role == nil || *change.Role == model.UserRoleAdmin) && (change.Disabled == nil || !*change.Disabled)
		if cur.IsAdmin() && !stays && activeAdmins <= 1 {
			return model.UserChange{}, errLastAdmin
		}
		c := change
		// A display name left at its default (the old username) follows the rename.
		if c.Username != nil && cur.DisplayName == cur.Username {
			c.DisplayName = c.Username
		}
		return c, nil
	})
	if err != nil {
		switch {
		case errors.Is(err, errLastAdmin):
			writeError(w, http.StatusBadRequest, err.Error())
		case strings.Contains(err.Error(), "already exists"):
			writeError(w, http.StatusConflict, "that username is already taken; choose another")
		default:
			s.writeStoreError(w, err)
		}
		return
	}
	// The rest belongs to the change, also if the client leaves, or if this admin has just
	// ended their own requests.
	r = r.WithContext(context.WithoutCancel(r.Context()))
	if updated.Disabled || before.Disabled {
		s.applyUserAccess(r.Context(), updated)
	}
	if s.deps.LLMRouter != nil && (req.AllowPrivateLLMEndpoints != nil || req.Role != nil || req.Disabled != nil) {
		if eps, eerr := s.deps.Store.ListLLMEndpointsByOwner(r.Context(), updated.ID); eerr == nil {
			for _, ep := range eps {
				s.deps.LLMRouter.InvalidateEndpoint(ep.ID)
			}
		}
		if req.Role != nil || req.Disabled != nil {
			s.deps.LLMRouter.NotifyModelGrantsChanged("")
		}
	}
	if req.Disabled != nil || req.Role != nil {
		// Disabling/re-enabling or demoting/promoting a grantor affects both
		// the user and every grantee holding a grant on their models.
		grantees, _ := s.deps.Store.ListLLMGranteeUserIDsForGrantor(r.Context(), updated.ID)
		s.publishAccountLLMUpdated(append([]string{updated.ID}, grantees...)...)
	} else if req.AllowPrivateLLMEndpoints != nil {
		s.publishAccountLLMUpdated(updated.ID)
	}
	if updated.Disabled {
		_ = s.deps.Store.DeleteAllAuthSessions(r.Context(), updated.ID)
		// Disabling also ends the user's previews in proxy and dev modes,
		// which have no login session to delete.
		s.RevalidatePreviewSessions(r.Context())
		if s.deps.Matrix != nil {
			s.deps.Matrix.OnUserDisabled(r.Context(), updated.ID)
		}
	} else if before.Disabled && s.deps.Matrix != nil {
		s.deps.Matrix.Kick()
	}
	if updated.MaxTotalCPUs != before.MaxTotalCPUs || updated.MaxTotalMemoryMB != before.MaxTotalMemoryMB {
		s.publishQuotaChange(r.Context(), updated.ID)
	}
	writeJSON(w, http.StatusOK, updated)
}

// publishQuotaChange tells the user's open pages that their quota changed, and all members
// of the user's Pods how it caps those now (PodVMStatus.QuotaCPUCap).
func (s *Server) publishQuotaChange(ctx context.Context, userID string) {
	if s.deps.Hub == nil {
		return
	}
	s.deps.Hub.Publish(model.SSEEvent{Type: "account_quota_updated", UserID: userID, Payload: map[string]any{}})
	pods, err := s.deps.Store.ListPodsForUser(ctx, userID)
	if err != nil {
		log.Printf("ratchet [WARN] list the Pods of a user with a new quota: %v", err)
		return
	}
	for _, pod := range pods {
		if pod.OwnerUserID == userID {
			go s.publishPodVMStatus(context.WithoutCancel(ctx), pod) // waits for a Pod that starts
		}
	}
}

func (s *Server) handleAdminRevokeUserSessions(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	if _, err := s.deps.Store.GetUser(r.Context(), targetID); err != nil {
		s.writeStoreError(w, err)
		return
	}
	if err := s.deps.Store.DeleteAllAuthSessions(r.Context(), targetID); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.RevalidatePreviewSessions(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminCreateInvite(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	var req model.AdminCreateInviteRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := model.CheckUserQuota(req.MaxTotalCPUs, req.MaxTotalMemoryMB); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	role := strings.ToLower(strings.TrimSpace(req.Role))
	if role == "" {
		role = model.UserRoleUser
	}
	if role != model.UserRoleUser && role != model.UserRoleAdmin {
		writeError(w, http.StatusBadRequest, "role must be \"user\" or \"admin\"")
		return
	}
	if suggested := strings.ToLower(strings.TrimSpace(req.Username)); suggested != "" {
		// Catch a bad suggested name now rather than when the invitee opens the link.
		if code, err := s.checkNewUsername(r.Context(), suggested, ""); err != nil {
			writeError(w, code, err.Error())
			return
		}
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if ttl > 30*24*time.Hour {
		ttl = 30 * 24 * time.Hour
	}

	validateOwnedGrantableModel := func(rawID, label string) (string, string, bool) {
		mid := strings.TrimSpace(rawID)
		if mid == "" {
			return "", "", true
		}
		m, err := s.deps.Store.GetLLMModelForOwner(r.Context(), admin.ID, mid)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				writeError(w, http.StatusNotFound, fmt.Sprintf("%s not found in your account", label))
				return "", "", false
			}
			s.writeStoreError(w, err)
			return "", "", false
		}
		ep, err := s.deps.Store.GetLLMEndpointForOwner(r.Context(), admin.ID, m.EndpointID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				writeError(w, http.StatusNotFound, fmt.Sprintf("%s endpoint not found", label))
				return "", "", false
			}
			s.writeStoreError(w, err)
			return "", "", false
		}
		if !m.Enabled || !ep.Enabled {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("cannot attach a disabled %s or endpoint to an invite", label))
			return "", "", false
		}
		name := m.DisplayName
		if name == "" {
			name = m.ModelID
		}
		return m.ID, name, true
	}

	grantedModelID, grantedModelName, ok := validateOwnedGrantableModel(req.GrantedLLMModelID, "default model")
	if !ok {
		return
	}
	grantedVisionID, grantedVisionName, ok := validateOwnedGrantableModel(req.GrantedVisionLLMModelID, "vision model")
	if !ok {
		return
	}

	raw, hash, err := auth.GenerateToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().UTC()
	saved, err := s.deps.Store.CreateBootstrapToken(r.Context(), model.AuthBootstrapToken{
		TokenHash:               hash,
		User:                    strings.ToLower(strings.TrimSpace(req.Username)),
		Purpose:                 "invite",
		Role:                    role,
		InvitedBy:               admin.ID,
		GrantedLLMModelID:       grantedModelID,
		GrantedVisionLLMModelID: grantedVisionID,
		MaxPods:                 req.MaxPods,
		MaxRunningPods:          req.MaxRunningPods,
		MaxTotalCPUs:            req.MaxTotalCPUs,
		MaxTotalMemoryMB:        req.MaxTotalMemoryMB,
		CreatedAt:               now,
		ExpiresAt:               now.Add(ttl),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	inviteURL := strings.TrimRight(s.expectedOrigin(r), "/") + "/login#invite=" + raw
	writeJSON(w, http.StatusCreated, model.AdminInviteResponse{
		ID:                        saved.ID,
		Purpose:                   saved.Purpose,
		Username:                  saved.User,
		Role:                      saved.Role,
		Token:                     raw,
		URL:                       inviteURL,
		ExpiresAt:                 saved.ExpiresAt,
		GrantedLLMModelID:         saved.GrantedLLMModelID,
		GrantedLLMModelName:       grantedModelName,
		GrantedVisionLLMModelID:   saved.GrantedVisionLLMModelID,
		GrantedVisionLLMModelName: grantedVisionName,
		MaxPods:                   saved.MaxPods,
		MaxRunningPods:            saved.MaxRunningPods,
		MaxTotalCPUs:              saved.MaxTotalCPUs,
		MaxTotalMemoryMB:          saved.MaxTotalMemoryMB,
	})
}

func (s *Server) handleAdminCreateRecoveryLink(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	target, err := s.deps.Store.GetUser(r.Context(), targetID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if target.Disabled {
		writeError(w, http.StatusBadRequest, "cannot create recovery link for a disabled user")
		return
	}
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().UTC()
	saved, err := s.deps.Store.CreateBootstrapToken(r.Context(), model.AuthBootstrapToken{
		TokenHash: hash,
		User:      target.ID,
		Purpose:   "enroll",
		Role:      target.Role,
		InvitedBy: admin.ID,
		CreatedAt: now,
		ExpiresAt: now.Add(30 * time.Minute),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	recoveryURL := strings.TrimRight(s.expectedOrigin(r), "/") + "/login#bootstrap=" + raw
	writeJSON(w, http.StatusCreated, model.AdminInviteResponse{
		ID:        saved.ID,
		Purpose:   saved.Purpose,
		Username:  target.Username,
		Role:      target.Role,
		Token:     raw,
		URL:       recoveryURL,
		ExpiresAt: saved.ExpiresAt,
	})
}

func (s *Server) handleAdminListInvites(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	tokens, err := s.deps.Store.ListPendingBootstrapTokens(r.Context(), time.Now().UTC())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	// First-run bootstrap tokens are unusable once an admin exists (and are
	// deleted when the first admin enrolls), so they are not invites.
	invites := make([]model.AuthBootstrapToken, 0, len(tokens))
	for _, t := range tokens {
		if t.Purpose != "bootstrap" {
			if t.GrantedLLMModelID != "" {
				t.GrantedLLMModelName = s.inviteModelDisplayName(r.Context(), t.InvitedBy, t.GrantedLLMModelID)
			}
			if t.GrantedVisionLLMModelID != "" {
				t.GrantedVisionLLMModelName = s.inviteModelDisplayName(r.Context(), t.InvitedBy, t.GrantedVisionLLMModelID)
			}
			invites = append(invites, t)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"invites": invites})
}

func (s *Server) handleAdminDeleteInvite(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if err := s.deps.Store.DeleteBootstrapToken(r.Context(), r.PathValue("id")); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// withAdmin wraps an HTTP handler with requireAdmin enforcement.
func (s *Server) withAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		h(w, r)
	}
}

// withPodAccess wraps a {podID} route with pod_members ACL enforcement.
func (s *Server) withPodAccess(minRole model.PodRole, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := s.requirePodAccess(w, r, r.PathValue("podID"), minRole); !ok {
			return
		}
		h(w, r)
	}
}

// withPodWebhookAccess is withPodAccess for an editor, with the answer of refuseWebhookChange.
func (s *Server) withPodWebhookAccess(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pod, u, ok := s.requirePodAccess(w, r, r.PathValue("podID"), model.PodRoleViewer)
		if !ok {
			return
		}
		if allowed, err := s.hasPodAccess(r.Context(), u, pod, model.PodRoleEditor); err != nil {
			s.writeStoreError(w, err)
		} else if !allowed {
			s.refuseWebhookChange(w, r, u, pod)
		} else {
			h(w, r)
		}
	}
}

// withBotAccess wraps a {botID} route with pod_members ACL enforcement via bot.PodID.
func (s *Server) withBotAccess(minRole model.PodRole, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, _, ok := s.requireBotAccess(w, r, r.PathValue("botID"), minRole); !ok {
			return
		}
		h(w, r)
	}
}

// withWebhookAccess wraps a {webhookID} route with pod_members ACL enforcement via wh.PodID.
func (s *Server) withWebhookAccess(minRole model.PodRole, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, _, ok := s.requireWebhookAccess(w, r, r.PathValue("webhookID"), minRole); !ok {
			return
		}
		h(w, r)
	}
}

func firstPosInt(a, b int) int {
	if a > 0 {
		return a
	}
	return b
}

func firstPosInt64(a, b int64) int64 {
	if a > 0 {
		return a
	}
	return b
}

func firstPosFloat(a, b float64) float64 {
	if a > 0 {
		return a
	}
	return b
}
