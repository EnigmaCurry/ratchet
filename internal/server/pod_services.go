package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

// Pod services API (docs/design.md §4.7). Services are declared in the Pod's
// /workspace/etc/services.toml and supervised by the sandbox manager; these
// routes report and drive them for the UI.
//
// Roles: reading the services and views (which name the Pod's ports) and a
// service's log is owner-only, like Pod Preview. start, stop, restart and
// reload need the editor role, like starting and stopping the Pod terminal.
// Every POST goes through the usual CSRF guard.

// podServicesManager is the slice of SandboxManager these routes need;
// s.deps.Sandbox is type-asserted to it (same pattern as podTerminalManager).
type podServicesManager interface {
	PodServices(ctx context.Context, pod model.Pod) (podsvc.Status, error)
	ReloadPodServices(ctx context.Context, pod model.Pod) (podsvc.Status, error)
	PodServiceAction(ctx context.Context, pod model.Pod, name, action string) (podsvc.Status, error)
	PodServiceLogs(ctx context.Context, pod model.Pod, name string, lines int) (string, error)
}

func (s *Server) registerPodServiceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/pods/{podID}/services", s.handleGetPodServices)
	mux.HandleFunc("POST /api/pods/{podID}/services/reload", s.handleReloadPodServices)
	mux.HandleFunc("POST /api/pods/{podID}/services/{name}/{action}", s.handlePodServiceAction)
	mux.HandleFunc("GET /api/pods/{podID}/services/{name}/logs", s.handleGetPodServiceLogs)
}

func (s *Server) podServicesFor(w http.ResponseWriter, r *http.Request, minRole model.PodRole) (model.Pod, podServicesManager, bool) {
	pod, _, ok := s.requirePodAccess(w, r, r.PathValue("podID"), minRole)
	if !ok {
		return model.Pod{}, nil, false
	}
	mgr, ok := s.deps.Sandbox.(podServicesManager)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "sandbox does not support pod services")
		return model.Pod{}, nil, false
	}
	return pod, mgr, true
}

// handleGetPodServices reports declared services and views, the file's parse
// error if any, and live state. It never boots the Pod or touches the Vault;
// a locked Pod reports locked and nothing else.
func (s *Server) handleGetPodServices(w http.ResponseWriter, r *http.Request) {
	pod, mgr, ok := s.podServicesFor(w, r, model.PodRoleOwner)
	if !ok {
		return
	}
	if s.isPodLocked(pod) {
		writeJSON(w, http.StatusOK, podsvc.Status{PodID: pod.ID, Encrypted: true, Locked: true, ConfigPath: podsvc.ConfigPath,
			Services: []podsvc.ServiceStatus{}, Views: []podsvc.View{}})
		return
	}
	st, err := mgr.PodServices(r.Context(), pod)
	if err != nil {
		s.writePodServicesError(w, err, nil)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleReloadPodServices(w http.ResponseWriter, r *http.Request) {
	pod, mgr, ok := s.podServicesFor(w, r, model.PodRoleEditor)
	if !ok {
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	st, err := mgr.ReloadPodServices(r.Context(), pod)
	if err != nil {
		s.writePodServicesError(w, err, &st)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handlePodServiceAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	switch action {
	case "start", "stop", "restart":
	default:
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	name := r.PathValue("name")
	if !podsvc.ValidName(name) {
		writeError(w, http.StatusBadRequest, "invalid service name")
		return
	}
	pod, mgr, ok := s.podServicesFor(w, r, model.PodRoleEditor)
	if !ok {
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	st, err := mgr.PodServiceAction(r.Context(), pod, name, action)
	if err != nil {
		s.writePodServicesError(w, err, &st)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleGetPodServiceLogs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !podsvc.ValidName(name) {
		writeError(w, http.StatusBadRequest, "invalid service name")
		return
	}
	lines := 100
	if v := r.URL.Query().Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			writeError(w, http.StatusBadRequest, "tail must be 1-1000")
			return
		}
		lines = n
	}
	pod, mgr, ok := s.podServicesFor(w, r, model.PodRoleOwner)
	if !ok {
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	out, err := mgr.PodServiceLogs(r.Context(), pod, name, lines)
	if err != nil {
		s.writePodServicesError(w, err, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pod_id":   pod.ID,
		"name":     name,
		"log_path": podsvc.LogPathFor(name),
		"log":      out,
	})
}

// writePodServicesError maps service errors to status codes. When st is set
// and names the Pod, the current status goes with the error.
func (s *Server) writePodServicesError(w http.ResponseWriter, err error, st *podsvc.Status) {
	var pe *podsvc.ParseError
	code := 0
	switch {
	case errors.Is(err, model.ErrPodLocked), errors.Is(err, model.ErrUserQuotaExceeded):
		s.writeStoreError(w, err)
		return
	case errors.Is(err, sandbox.ErrServiceNotFound):
		code = http.StatusNotFound
	case errors.Is(err, sandbox.ErrPodNotRunning):
		code = http.StatusConflict
	case errors.As(err, &pe):
		code = http.StatusUnprocessableEntity
	default:
		code = http.StatusInternalServerError
	}
	body := map[string]any{"error": err.Error()}
	if st != nil && st.PodID != "" {
		body["status"] = st
	}
	writeJSON(w, code, body)
}
