package server

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	previewBookmarkMaxPerPod  = 100
	previewBookmarkMaxNameLen = 100
	previewBookmarkMaxPathLen = 2048
)

// previewBookmarkStore is the slice of the store that holds preview
// bookmarks. Like previewStore it is asserted from Deps.Store, so test
// doubles of the main store interface need not implement it.
type previewBookmarkStore interface {
	ListPreviewBookmarks(ctx context.Context, podID string) ([]model.PreviewBookmark, error)
	CreatePreviewBookmark(ctx context.Context, b model.PreviewBookmark) (model.PreviewBookmark, error)
	UpdatePreviewBookmark(ctx context.Context, b model.PreviewBookmark) error
	DeletePreviewBookmark(ctx context.Context, podID, id string) error
}

func (s *Server) previewBookmarks() previewBookmarkStore {
	st, _ := s.deps.Store.(previewBookmarkStore)
	return st
}

// requirePreviewBookmarks resolves the Pod (owner only) and the bookmark
// store for a bookmark route, writing the error response itself.
func (s *Server) requirePreviewBookmarks(w http.ResponseWriter, r *http.Request) (model.Pod, previewBookmarkStore, bool) {
	pod, _, ok := s.requirePodAccess(w, r, r.PathValue("podID"), model.PodRoleOwner)
	if !ok {
		return model.Pod{}, nil, false
	}
	st := s.previewBookmarks()
	if (s.preview == nil && !s.previewCDPEnabled()) || st == nil {
		writeError(w, http.StatusNotFound, "preview is not enabled")
		return model.Pod{}, nil, false
	}
	return pod, st, true
}

func hasPreviewBookmarkControlChar(s string) bool {
	return strings.ContainsFunc(s, func(c rune) bool { return c < 0x20 || c == 0x7f })
}

// decodePreviewBookmark reads and validates a bookmark body. The same rules
// apply to its path as to a path a preview is opened at.
func decodePreviewBookmark(w http.ResponseWriter, r *http.Request) (model.PreviewBookmark, bool) {
	var req struct {
		Name string `json:"name"`
		Port int    `json:"port"`
		Path string `json:"path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return model.PreviewBookmark{}, false
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Path == "" {
		req.Path = "/"
	}
	switch {
	case req.Name == "":
		writeError(w, http.StatusBadRequest, "name is required")
	case utf8.RuneCountInString(req.Name) > previewBookmarkMaxNameLen:
		writeError(w, http.StatusBadRequest, "name is too long")
	case hasPreviewBookmarkControlChar(req.Name):
		writeError(w, http.StatusBadRequest, "name must not contain control characters")
	case req.Port < 1 || req.Port > 65535:
		writeError(w, http.StatusBadRequest, "port must be between 1 and 65535")
	case len(req.Path) > previewBookmarkMaxPathLen:
		writeError(w, http.StatusBadRequest, "path is too long")
	case !validPreviewPath(req.Path) || strings.HasPrefix(req.Path, previewReservedPrefix):
		writeError(w, http.StatusBadRequest, "path must be an absolute path on the preview host")
	default:
		return model.PreviewBookmark{Name: req.Name, Port: req.Port, Path: req.Path}, true
	}
	return model.PreviewBookmark{}, false
}

// GET /api/pods/{podID}/preview/bookmarks
func (s *Server) handleListPodPreviewBookmarks(w http.ResponseWriter, r *http.Request) {
	pod, st, ok := s.requirePreviewBookmarks(w, r)
	if !ok {
		return
	}
	list, err := st.ListPreviewBookmarks(r.Context(), pod.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bookmarks": list})
}

// POST /api/pods/{podID}/preview/bookmarks
func (s *Server) handleCreatePodPreviewBookmark(w http.ResponseWriter, r *http.Request) {
	pod, st, ok := s.requirePreviewBookmarks(w, r)
	if !ok {
		return
	}
	b, ok := decodePreviewBookmark(w, r)
	if !ok {
		return
	}
	// Listing first also fails closed for a locked Pod before anything is written.
	existing, err := st.ListPreviewBookmarks(r.Context(), pod.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if len(existing) >= previewBookmarkMaxPerPod {
		writeError(w, http.StatusConflict, "this Pod already has the maximum number of bookmarks")
		return
	}
	b.PodID = pod.ID
	created, err := st.CreatePreviewBookmark(r.Context(), b)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

// PUT /api/pods/{podID}/preview/bookmarks/{bookmarkID}
func (s *Server) handleUpdatePodPreviewBookmark(w http.ResponseWriter, r *http.Request) {
	pod, st, ok := s.requirePreviewBookmarks(w, r)
	if !ok {
		return
	}
	b, ok := decodePreviewBookmark(w, r)
	if !ok {
		return
	}
	b.ID, b.PodID = r.PathValue("bookmarkID"), pod.ID
	if err := st.UpdatePreviewBookmark(r.Context(), b); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": b.ID, "pod_id": b.PodID, "name": b.Name, "port": b.Port, "path": b.Path})
}

// DELETE /api/pods/{podID}/preview/bookmarks/{bookmarkID}
func (s *Server) handleDeletePodPreviewBookmark(w http.ResponseWriter, r *http.Request) {
	pod, st, ok := s.requirePreviewBookmarks(w, r)
	if !ok {
		return
	}
	if err := st.DeletePreviewBookmark(r.Context(), pod.ID, r.PathValue("bookmarkID")); err != nil {
		s.writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
