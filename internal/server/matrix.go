package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// registerMatrixRoutes adds the Matrix bridge's management API. It is called
// only while the bridge is on; otherwise these paths do not exist.
func (s *Server) registerMatrixRoutes(authed *http.ServeMux) {
	authed.HandleFunc("GET /api/account/matrix", s.handleGetAccountMatrix)
	authed.HandleFunc("POST /api/account/matrix/link", s.handleStartMatrixLink)
	authed.HandleFunc("POST /api/account/matrix/verify", s.handleVerifyMatrixLink)
	authed.HandleFunc("DELETE /api/account/matrix", s.handleUnlinkMatrix)
	authed.HandleFunc("GET /api/pods/{podID}/matrix", s.withMatrixPod(nil))
	authed.HandleFunc("PUT /api/pods/{podID}/matrix", s.withMatrixPod(func(r *http.Request, pod model.Pod) error {
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decodeJSON(r, &req); err != nil || req.Enabled == nil {
			return &matrix.UserError{Status: http.StatusBadRequest, Message: "enabled must be true or false"}
		}
		return s.deps.Matrix.SetPodEnabled(r.Context(), pod, *req.Enabled)
	}))
	authed.HandleFunc("POST /api/pods/{podID}/matrix/invite", s.withMatrixPod(func(_ *http.Request, pod model.Pod) error {
		s.deps.Matrix.Reinvite(pod.ID)
		return nil
	}))
	authed.HandleFunc("DELETE /api/pods/{podID}/matrix", s.withMatrixPod(func(r *http.Request, pod model.Pod) error {
		return s.deps.Matrix.RemovePod(r.Context(), pod.ID)
	}))
}

func (s *Server) writeMatrixError(w http.ResponseWriter, r *http.Request, err error) {
	var ue *matrix.UserError
	if errors.As(err, &ue) {
		writeError(w, ue.Status, ue.Message)
		return
	}
	s.writeOperationError(w, r, "matrix", err)
}

// withMatrixPod authorizes a Pod's owner, runs action if there is one, and
// answers with the Pod's bridge status.
func (s *Server) withMatrixPod(action func(r *http.Request, pod model.Pod) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pod, u, ok := s.requirePodAccess(w, r, r.PathValue("podID"), model.PodRoleOwner)
		if !ok {
			return
		}
		if pod.OwnerUserID != u.ID {
			writeError(w, http.StatusForbidden, "only the Pod's owner can bridge it to Matrix")
			return
		}
		if action != nil {
			if err := action(r, pod); err != nil {
				s.writeMatrixError(w, r, err)
				return
			}
		}
		st, err := s.deps.Matrix.PodStatus(r.Context(), pod)
		if err != nil {
			s.writeMatrixError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, st)
	}
}

func (s *Server) writeAccountMatrix(w http.ResponseWriter, r *http.Request, userID string) {
	st, err := s.deps.Matrix.AccountStatus(r.Context(), userID)
	if err != nil {
		s.writeMatrixError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleGetAccountMatrix(w http.ResponseWriter, r *http.Request) {
	if u, ok := s.currentUser(w, r); ok {
		s.writeAccountMatrix(w, r, u.ID)
	}
}

func (s *Server) handleStartMatrixLink(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var req struct {
		MXID string `json:"mxid"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mxid, err := s.deps.Matrix.ParseMXID(req.MXID)
	if err != nil {
		s.writeMatrixError(w, r, err)
		return
	}
	// Limited per user and per canonical target MXID, so nobody can be flooded
	// with codes or bypass the limit with case variants.
	if !s.matrixRateLimit.allowAndRecord("user:"+u.ID, "mxid:"+strings.ToLower(mxid)) {
		writeError(w, http.StatusTooManyRequests, "too many link requests; try again later")
		return
	}
	if err := s.deps.Matrix.StartLink(r.Context(), u.ID, mxid); err != nil {
		s.writeMatrixError(w, r, err)
		return
	}
	s.writeAccountMatrix(w, r, u.ID)
}

func (s *Server) handleVerifyMatrixLink(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.deps.Matrix.VerifyLink(r.Context(), u.ID, req.Code); err != nil {
		s.writeMatrixError(w, r, err)
		return
	}
	s.writeAccountMatrix(w, r, u.ID)
}

func (s *Server) handleUnlinkMatrix(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if err := s.deps.Matrix.Unlink(r.Context(), u.ID); err != nil {
		s.writeMatrixError(w, r, err)
		return
	}
	s.writeAccountMatrix(w, r, u.ID)
}
