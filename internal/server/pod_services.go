package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

// Pod services API (docs/design.md §4.7). Services are declared in the Pod's
// /workspace/etc/services.toml and supervised by the sandbox manager; these
// routes report and drive them for the UI.
//
// Roles: the full services status (definitions, views with their ports and
// paths, messages, file errors) and a service's log are owner-only, like Pod
// Preview; any member may read the live part (states, and views' names,
// titles and modes, what pod_services events carry). start, stop, restart and
// reload need the editor role, like starting and stopping the Pod terminal.
// In approval mode "all" start, restart and reload need the services file to be
// the one the owner approved, for every role: else they answer 409 and the
// owner gets its approval card (boot_approval.go).
// Every POST goes through the usual CSRF guard. GET and POST answer with the
// full status only to the owner; anyone else gets the live part and generic
// error text, since definitions, messages and file errors can quote the Pod.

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
	pod, _, mgr, ok := s.podServicesAs(w, r, minRole)
	return pod, mgr, ok
}

// podServicesAs is podServicesFor that also says whether the caller may see
// the owner-only status (the owner, or an admin on a legacy ownerless Pod,
// exactly who passes the GET's check).
func (s *Server) podServicesAs(w http.ResponseWriter, r *http.Request, minRole model.PodRole) (model.Pod, bool, podServicesManager, bool) {
	pod, u, ok := s.requirePodAccess(w, r, r.PathValue("podID"), minRole)
	if !ok {
		return model.Pod{}, false, nil, false
	}
	mgr, ok := s.deps.Sandbox.(podServicesManager)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "sandbox does not support pod services")
		return model.Pod{}, false, nil, false
	}
	owner, err := s.deps.Store.CheckPodAccess(r.Context(), u.ID, pod.ID, model.PodRoleOwner)
	if err != nil {
		s.writeStoreError(w, err)
		return model.Pod{}, false, nil, false
	}
	if !owner && strings.TrimSpace(pod.OwnerUserID) == "" && u.IsAdmin() {
		owner = true
	}
	return pod, owner, mgr, true
}

// writeServicesResult answers a POST: the full status for the owner, the
// live part for anyone else.
func writeServicesResult(w http.ResponseWriter, st podsvc.Status, owner bool) {
	if owner {
		writeJSON(w, http.StatusOK, st)
		return
	}
	writeJSON(w, http.StatusOK, st.Live())
}

// handleGetPodServices reports declared services and views, the file's parse
// error if any, and live state. It never boots the Pod or touches the Vault;
// a locked Pod reports locked and nothing else. Any member may ask: the owner
// gets the full status, anyone else its live part (podsvc.Event: states, and
// views' names, titles and modes, so they can open Webview tiles; never
// commands, env, ports, paths, messages, logs or file errors).
func (s *Server) handleGetPodServices(w http.ResponseWriter, r *http.Request) {
	pod, owner, mgr, ok := s.podServicesAs(w, r, model.PodRoleViewer)
	if !ok {
		return
	}
	if s.isPodLocked(pod) {
		writeServicesResult(w, podsvc.Status{PodID: pod.ID, Encrypted: true, Locked: true, ConfigPath: podsvc.ConfigPath,
			Services: []podsvc.ServiceStatus{}, Views: []podsvc.View{}}, owner)
		return
	}
	st, err := mgr.PodServices(r.Context(), pod)
	if err != nil {
		s.writePodServicesErrorAs(w, err, nil, owner)
		return
	}
	writeServicesResult(w, st, owner)
}

func (s *Server) handleReloadPodServices(w http.ResponseWriter, r *http.Request) {
	pod, owner, mgr, ok := s.podServicesAs(w, r, model.PodRoleEditor)
	if !ok {
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	st, err := mgr.ReloadPodServices(r.Context(), pod)
	if err != nil {
		s.writePodServicesErrorAs(w, err, &st, owner)
		return
	}
	writeServicesResult(w, st, owner)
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
	pod, owner, mgr, ok := s.podServicesAs(w, r, model.PodRoleEditor)
	if !ok {
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	st, err := mgr.PodServiceAction(r.Context(), pod, name, action)
	if err != nil {
		s.writePodServicesErrorAs(w, err, &st, owner)
		return
	}
	writeServicesResult(w, st, owner)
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

// writePodServicesError maps service errors to status codes for the owner.
func (s *Server) writePodServicesError(w http.ResponseWriter, err error, st *podsvc.Status) {
	s.writePodServicesErrorAs(w, err, st, true)
}

// writePodServicesErrorAs maps service errors to status codes. When st is set
// and names the Pod, the current status goes with the error: in full for the
// owner; for anyone else only its live part, with generic error text.
func (s *Server) writePodServicesErrorAs(w http.ResponseWriter, err error, st *podsvc.Status, owner bool) {
	var pe *podsvc.ParseError
	code := 0
	switch {
	case errors.Is(err, model.ErrPodLocked), errors.Is(err, model.ErrPodDeleted), errors.Is(err, model.ErrUserQuotaExceeded), errors.Is(err, sandbox.ErrForeignInstance):
		s.writeStoreError(w, err)
		return
	case errors.Is(err, sandbox.ErrServiceNotFound):
		code = http.StatusNotFound
	case errors.Is(err, sandbox.ErrStartupNotApproved):
		// Mode "all": the owner answers on the card this has opened.
		body := map[string]any{"error": err.Error(), "code": "startup_not_approved"}
		if st != nil && st.PodID != "" && owner {
			body["status"] = st
		} else if st != nil && st.PodID != "" {
			body["status"] = st.Live()
		}
		writeJSON(w, http.StatusConflict, body)
		return
	case errors.Is(err, sandbox.ErrPodNotRunning):
		code = http.StatusConflict
	case errors.As(err, &pe):
		code = http.StatusUnprocessableEntity
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, podsvc.ErrParseBusy):
		code = http.StatusServiceUnavailable
	default:
		code = http.StatusInternalServerError
	}
	if !owner {
		msg := map[int]string{
			http.StatusNotFound:            "service not found",
			http.StatusConflict:            "pod is not running",
			http.StatusUnprocessableEntity: "the services file has errors (the pod's owner can see them)",
			http.StatusServiceUnavailable:  "busy, try again",
		}[code]
		if msg == "" {
			msg = "the services action failed"
		}
		body := map[string]any{"error": msg}
		if st != nil && st.PodID != "" {
			body["status"] = st.Live()
		}
		writeJSON(w, code, body)
		return
	}
	body := map[string]any{"error": err.Error()}
	if st != nil && st.PodID != "" {
		body["status"] = st
	}
	writeJSON(w, code, body)
}
