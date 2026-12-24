package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

const maxWorkspaceMutationBodyBytes = 1 << 20

func decodeStrictWorkspaceJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxWorkspaceMutationBodyBytes)
	defer r.Body.Close()

	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON request body: "+err.Error())
		return false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON request body: unexpected trailing data")
		return false
	}
	return true
}

func (s *Server) requireUnlockedWorkspacePod(w http.ResponseWriter, r *http.Request) (model.Pod, bool) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return model.Pod{}, false
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return model.Pod{}, false
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return model.Pod{}, false
	}
	return pod, true
}

func (s *Server) writeWorkspaceMutationError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, model.ErrPodLocked):
		s.writeStoreError(w, model.ErrPodLocked)
	case errors.Is(err, model.ErrWorkspaceNotFound), errors.Is(err, os.ErrNotExist):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, model.ErrWorkspaceConflict), errors.Is(err, os.ErrExist):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, model.ErrWorkspaceInvalidPath):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.writeOperationError(w, r, "sandbox", err)
	}
}

func (s *Server) handleDeleteWorkspacePaths(w http.ResponseWriter, r *http.Request) {
	pod, ok := s.requireUnlockedWorkspacePod(w, r)
	if !ok {
		return
	}
	var req model.WorkspaceDeleteRequest
	if !decodeStrictWorkspaceJSON(w, r, &req) {
		return
	}
	cleaned, err := sandbox.NormalizeWorkspaceBatchPaths(req.Paths)
	if err != nil {
		s.writeWorkspaceMutationError(w, r, err)
		return
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	deleted, err := s.deps.Sandbox.DeleteWorkspacePaths(r.Context(), pod, cleaned)
	if err != nil {
		s.writeWorkspaceMutationError(w, r, err)
		return
	}
	if deleted == nil {
		deleted = []string{}
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	s.publishPodVMStatus(r.Context(), pod)
	if len(deleted) > 0 {
		s.publishWorkspaceChanged(pod, deleted, "delete")
	}
	writeJSON(w, http.StatusOK, model.WorkspaceDeleteResponse{Deleted: deleted})
}

func (s *Server) handleRenameWorkspacePath(w http.ResponseWriter, r *http.Request) {
	pod, ok := s.requireUnlockedWorkspacePod(w, r)
	if !ok {
		return
	}
	var req model.WorkspaceRenameRequest
	if !decodeStrictWorkspaceJSON(w, r, &req) {
		return
	}
	cleanSrc, err := sandbox.NormalizeWorkspaceTargetPath(req.Path)
	if err != nil {
		s.writeWorkspaceMutationError(w, r, err)
		return
	}
	if err := sandbox.ValidateWorkspaceBaseName(req.NewName); err != nil {
		s.writeWorkspaceMutationError(w, r, err)
		return
	}
	dstCandidate := filepath.Join(filepath.Dir(cleanSrc), req.NewName)
	if dstCandidate == "/workspace/.ratchet" || strings.HasPrefix(dstCandidate, "/workspace/.ratchet/") {
		writeError(w, http.StatusBadRequest, "/workspace/.ratchet is protected")
		return
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	dstPath, err := s.deps.Sandbox.RenameWorkspacePath(r.Context(), pod, cleanSrc, req.NewName)
	if err != nil {
		s.writeWorkspaceMutationError(w, r, err)
		return
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	s.publishPodVMStatus(r.Context(), pod)
	affected := []string{cleanSrc}
	if dstPath != "" && dstPath != cleanSrc {
		affected = append(affected, dstPath)
	}
	s.publishWorkspaceChanged(pod, affected, "rename")
	writeJSON(w, http.StatusOK, model.WorkspaceRenameResponse{
		From: cleanSrc,
		To:   dstPath,
		Path: dstPath,
		Name: filepath.Base(dstPath),
	})
}

func (s *Server) handleMoveWorkspacePaths(w http.ResponseWriter, r *http.Request) {
	pod, ok := s.requireUnlockedWorkspacePod(w, r)
	if !ok {
		return
	}
	var req model.WorkspaceMoveRequest
	if !decodeStrictWorkspaceJSON(w, r, &req) {
		return
	}
	cleanedPaths, err := sandbox.NormalizeWorkspaceBatchPaths(req.Paths)
	if err != nil {
		s.writeWorkspaceMutationError(w, r, err)
		return
	}
	cleanDest, err := sandbox.NormalizeWorkspaceDestDir(req.DestDir)
	if err != nil {
		s.writeWorkspaceMutationError(w, r, err)
		return
	}
	for _, src := range cleanedPaths {
		if cleanDest == src || strings.HasPrefix(cleanDest, src+"/") {
			writeError(w, http.StatusBadRequest, "cannot move a directory into itself or its own descendant")
			return
		}
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	moved, err := s.deps.Sandbox.MoveWorkspacePaths(r.Context(), pod, cleanedPaths, cleanDest)
	if err != nil {
		s.writeWorkspaceMutationError(w, r, err)
		return
	}
	if moved == nil {
		moved = []model.WorkspaceMovedItem{}
	}
	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}
	s.publishPodVMStatus(r.Context(), pod)
	if len(moved) > 0 {
		affected := make([]string, 0, len(moved)*2)
		for _, it := range moved {
			affected = append(affected, it.From, it.To)
		}
		s.publishWorkspaceChanged(pod, affected, "move")
	}
	writeJSON(w, http.StatusOK, model.WorkspaceMoveResponse{
		DestDir: cleanDest,
		Moved:   moved,
	})
}
