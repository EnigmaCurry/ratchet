package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

// A Pod's base sandbox image is admin-only (backlog #66): the image runs with
// more rights than the Pod's own processes during boot (gocryptfs mount for
// encrypted Pods), so only an admin may choose one. A custom image no admin
// set or approved is quarantined: the sandbox refuses to start the Pod (see
// SandboxManager.podImageQuarantined) until an admin approves it or the owner
// resets the Pod to the server default.

// sandboxImageDefaultToken is the request value that resets a Pod to the
// server default image (stored as "").
const sandboxImageDefaultToken = "default"

const (
	msgSandboxImageAdminOnly = "only admins may choose a custom sandbox image"
	msgSandboxImageAwaiting  = "This Pod's custom sandbox image is awaiting admin approval. An admin can approve it, or the owner can reset it to the server default image."
)

// operatorSandboxImage is RATCHET_SANDBOX_IMAGE (or the built-in default).
func (s *Server) operatorSandboxImage() string {
	if img := strings.TrimSpace(s.deps.Cfg.SandboxImage); img != "" {
		return img
	}
	return model.DefaultSandboxImage
}

// decoratePod fills the derived Pod.SandboxImageStatus and Pod.BashWritesNote.
func (s *Server) decoratePod(p *model.Pod) {
	p.BashWritesNote = bashgate.SSHWriteNote(p.Env)
	p.SandboxImageStatus = p.SandboxImageStatusFor(s.operatorSandboxImage())
}

// resolveSandboxImageRequest decides what a create/update request does with
// the base image. raw is the requested value, current the Pod's stored image
// ("" for a new Pod). It returns the image to store ("" = server default) and
// the admin who set it, or an HTTP status and message when refused.
//
//   - "" keeps the current image (a new Pod gets the default);
//   - "default" or the operator image resets to the default (anyone who may
//     edit the Pod);
//   - the current image again is a no-op (the UI re-sends the form);
//   - anything else is a custom image: admins only, and it must be a valid
//     image reference.
func (s *Server) resolveSandboxImageRequest(u model.User, raw, current, currentSetBy string) (image, setBy string, status int, msg string) {
	req := strings.TrimSpace(raw)
	current = strings.TrimSpace(current)
	switch {
	case req == "":
		return current, currentSetBy, 0, ""
	case strings.EqualFold(req, sandboxImageDefaultToken) || model.IsDefaultSandboxImage(req, s.operatorSandboxImage()):
		return "", "", 0, ""
	case req == current:
		return current, currentSetBy, 0, ""
	}
	if !u.IsAdmin() {
		return "", "", http.StatusForbidden, msgSandboxImageAdminOnly
	}
	clean, err := sandbox.ValidateBaseSandboxImage(req)
	if err != nil {
		return "", "", http.StatusBadRequest, err.Error()
	}
	return clean, u.ID, 0, ""
}

// applyPodSandboxImageChange acts on a Pod whose base image changed: the
// derived extra-packages image (built FROM the old base) is always dropped, so
// the next boot rebuilds it from the new base, and the container (and
// sidecar) is removed so it restarts on the new image. A locked encrypted Pod
// has no container to restart, so only the restart is skipped for it; the
// sandbox also rebuilds any derived image whose recorded base is not the
// current one.
func (s *Server) applyPodSandboxImageChange(ctx context.Context, before, after model.Pod) {
	if strings.TrimSpace(before.SandboxImage) == strings.TrimSpace(after.SandboxImage) &&
		before.SandboxImageStatusFor(s.operatorSandboxImage()) == after.SandboxImageStatusFor(s.operatorSandboxImage()) {
		return
	}
	if s.deps.Sandbox == nil {
		return
	}
	if strings.TrimSpace(before.SandboxImage) != strings.TrimSpace(after.SandboxImage) {
		if len(after.ExtraPackages) > 0 {
			if builder, ok := s.deps.Sandbox.(podImageBuilder); ok {
				_, _ = builder.BuildPodImage(ctx, after, nil, nil)
			}
		}
		if !s.isPodLocked(after) {
			if s.podSSH != nil {
				s.podSSH.ClosePod(after.ID)
			}
			s.ClosePodPreviewTunnels(after.ID)
			s.ClosePodCDPSessions(after.ID)
			s.tryResetPodVM(ctx, after, "after its image was changed")
		}
	}
	s.publishPodVMStatus(ctx, after)
}

func (s *Server) recordSandboxImageLog(level string, pod model.Pod, msg, details string) {
	if s.deps.Logs == nil {
		return
	}
	s.deps.Logs.Record(model.LogEntry{
		Level:   level,
		Source:  "sandbox",
		PodID:   pod.ID,
		PodSlug: pod.Slug,
		Message: msg,
		Details: details,
	})
}

// handleResetPodSandboxImage lets a Pod's owner go back to the server default
// image (the way out of quarantine without an admin).
func (s *Server) handleResetPodSandboxImage(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	updated, err := s.deps.Store.SetPodSandboxImage(r.Context(), pod.ID, "", "")
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.applyPodSandboxImageChange(r.Context(), pod, updated)
	updated.Locked = s.isPodLocked(updated)
	s.decoratePod(&updated)
	writeJSON(w, http.StatusOK, updated)
}

// adminSandboxImageSummary is one Pod with a custom image, as admins see it.
// It names the Pod and its owner and nothing of the Pod's contents.
type adminSandboxImageSummary struct {
	PodID          string `json:"pod_id"`
	PodSlug        string `json:"pod_slug"`
	DisplayName    string `json:"display_name"`
	OwnerUserID    string `json:"owner_user_id"`
	OwnerUsername  string `json:"owner_username,omitempty"`
	SandboxImage   string `json:"sandbox_image"`
	Status         string `json:"status"`
	SetByUserID    string `json:"set_by_user_id,omitempty"`
	SetByUsername  string `json:"set_by_username,omitempty"`
	OwnerIsAdmin   bool   `json:"owner_is_admin"`
	ExtraPackages  int    `json:"extra_packages"`
	Encrypted      bool   `json:"encrypted"`
	Privileged     bool   `json:"privileged"`
	OperatorImage  string `json:"operator_image"`
	RequiresAction bool   `json:"requires_action"`
}

func (s *Server) adminSandboxImageSummary(ctx context.Context, pod model.Pod, users map[string]model.User) adminSandboxImageSummary {
	status := pod.SandboxImageStatusFor(s.operatorSandboxImage())
	out := adminSandboxImageSummary{
		PodID:          pod.ID,
		PodSlug:        pod.Slug,
		DisplayName:    pod.DisplayName,
		OwnerUserID:    pod.OwnerUserID,
		SandboxImage:   strings.TrimSpace(pod.SandboxImage),
		Status:         status,
		SetByUserID:    strings.TrimSpace(pod.SandboxImageSetBy),
		ExtraPackages:  len(pod.ExtraPackages),
		Encrypted:      pod.Encrypted,
		Privileged:     pod.Privileged,
		OperatorImage:  s.operatorSandboxImage(),
		RequiresAction: status == model.SandboxImageStatusQuarantined,
	}
	lookup := func(id string) (model.User, bool) {
		if id == "" {
			return model.User{}, false
		}
		if u, ok := users[id]; ok {
			return u, true
		}
		u, err := s.deps.Store.GetUser(ctx, id)
		if err != nil {
			return model.User{}, false
		}
		users[id] = u
		return u, true
	}
	if u, ok := lookup(pod.OwnerUserID); ok {
		out.OwnerUsername = u.Username
		out.OwnerIsAdmin = u.IsAdmin()
	}
	if u, ok := lookup(out.SetByUserID); ok {
		out.SetByUsername = u.Username
	}
	return out
}

// handleAdminListSandboxImages lists every Pod (any owner) whose base image is
// not the server default, quarantined ones first.
func (s *Server) handleAdminListSandboxImages(w http.ResponseWriter, r *http.Request) {
	pods, err := s.deps.Store.ListPods(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	users := map[string]model.User{}
	quarantined := []adminSandboxImageSummary{}
	approved := []adminSandboxImageSummary{}
	for _, p := range pods {
		sum := s.adminSandboxImageSummary(r.Context(), p, users)
		switch sum.Status {
		case model.SandboxImageStatusQuarantined:
			quarantined = append(quarantined, sum)
		case model.SandboxImageStatusApproved:
			approved = append(approved, sum)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"operator_image": s.operatorSandboxImage(),
		"pods":           append(quarantined, approved...),
	})
}

type adminSandboxImageRequest struct {
	SandboxImage string `json:"sandbox_image"`
}

// handleAdminSetPodSandboxImage sets any Pod's base image ("" or "default" =
// the server default). The admin is recorded as the one who set it.
func (s *Server) handleAdminSetPodSandboxImage(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var req adminSandboxImageRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	image, setBy := "", ""
	raw := strings.TrimSpace(req.SandboxImage)
	if raw != "" && !strings.EqualFold(raw, sandboxImageDefaultToken) && !model.IsDefaultSandboxImage(raw, s.operatorSandboxImage()) {
		clean, verr := sandbox.ValidateBaseSandboxImage(raw)
		if verr != nil {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
		image, setBy = clean, admin.ID
	}
	updated, err := s.deps.Store.SetPodSandboxImage(r.Context(), pod.ID, image, setBy)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.applyPodSandboxImageChange(r.Context(), pod, updated)
	shown := image
	if shown == "" {
		shown = "server default (" + s.operatorSandboxImage() + ")"
	}
	s.recordSandboxImageLog("info", updated, "Sandbox image set by admin", fmt.Sprintf("%s set the sandbox image to %s", admin.Username, shown))
	writeJSON(w, http.StatusOK, s.adminSandboxImageSummary(r.Context(), updated, map[string]model.User{}))
}

var errSandboxImageChanged = errors.New("the Pod's sandbox image changed; reload and review it before approving")

// handleAdminApprovePodSandboxImage approves a quarantined Pod's custom image
// as it stands. The request names the image being approved; if the Pod's
// image changed meanwhile the approval is refused (409).
func (s *Server) handleAdminApprovePodSandboxImage(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	var req adminSandboxImageRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	current := strings.TrimSpace(pod.SandboxImage)
	if model.IsDefaultSandboxImage(current, s.operatorSandboxImage()) {
		writeError(w, http.StatusConflict, "this Pod uses the server default image; there is nothing to approve")
		return
	}
	if strings.TrimSpace(req.SandboxImage) != current {
		writeError(w, http.StatusConflict, errSandboxImageChanged.Error())
		return
	}
	if _, verr := sandbox.ValidateBaseSandboxImage(current); verr != nil {
		writeError(w, http.StatusBadRequest, verr.Error())
		return
	}
	_, updated, err := s.deps.Store.EditPod(r.Context(), pod.ID, func(cur model.Pod) (model.PodChange, error) {
		if strings.TrimSpace(cur.SandboxImage) != current {
			return model.PodChange{}, errSandboxImageChanged
		}
		return model.PodChange{SandboxImageSetBy: &admin.ID}, nil
	})
	if errors.Is(err, errSandboxImageChanged) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.applyPodSandboxImageChange(r.Context(), pod, updated)
	s.recordSandboxImageLog("info", updated, "Sandbox image approved by admin", fmt.Sprintf("%s approved the sandbox image %s", admin.Username, current))
	writeJSON(w, http.StatusOK, s.adminSandboxImageSummary(r.Context(), updated, map[string]model.User{}))
}
