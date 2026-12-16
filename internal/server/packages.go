package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// podImageBuilder is the narrow slice of SandboxManager used to build and
// remove per-Pod derived sandbox images with extra apt packages.
// *sandbox.SandboxManager and fakeSandbox both implement it.
type podImageBuilder interface {
	BuildPodImage(ctx context.Context, pod model.Pod, pkgs []string, onLog func(line string)) (string, error)
}

// podExtraPackagesStore is the narrow store capability that updates ONLY
// pods.extra_packages in place without re-encoding pods.env_json.
type podExtraPackagesStore interface {
	UpdatePodExtraPackages(ctx context.Context, podID string, pkgs []string) (model.Pod, error)
}

var (
	_ podImageBuilder       = (*sandbox.SandboxManager)(nil)
	_ podExtraPackagesStore = (*store.SQLiteStore)(nil)
)

type podBuildLogEvent struct {
	Type string `json:"type"`
	Line string `json:"line"`
}

type podBuildDoneEvent struct {
	Type      string   `json:"type"`
	Image     string   `json:"image"`
	Packages  []string `json:"packages"`
	Restarted bool     `json:"restarted"`
}

type podBuildErrorEvent struct {
	Type  string `json:"type"`
	Error string `json:"error"`
}

// resolvePodMemberRole looks up the user's PodRole on pod for UI gating.
func (s *Server) resolvePodMemberRole(ctx context.Context, pod model.Pod, u model.User) model.PodRole {
	if s.deps.Store != nil && u.ID != "" {
		if role, err := s.deps.Store.GetPodMemberRole(ctx, pod.ID, u.ID); err == nil && role != "" {
			return role
		}
	}
	if strings.TrimSpace(pod.OwnerUserID) == "" && u.IsAdmin() {
		return model.PodRoleOwner
	}
	return ""
}

// podContainerRuntimeChanged reports whether restoring an archive manifest
// changed any Pod setting baked into the running sandbox container (derived
// extra_packages, base sandbox_image, container env, or cgroup limits).
func podContainerRuntimeChanged(before, after model.Pod) bool {
	if before.SandboxImage != after.SandboxImage ||
		before.CPULimit != after.CPULimit ||
		before.MemoryLimitMB != after.MemoryLimitMB {
		return true
	}
	if len(before.ExtraPackages) != len(after.ExtraPackages) {
		return true
	}
	for i := range before.ExtraPackages {
		if before.ExtraPackages[i] != after.ExtraPackages[i] {
			return true
		}
	}
	if !model.EqualEgressPolicy(before.EgressPolicy, after.EgressPolicy) {
		return true
	}
	if len(before.Env) != len(after.Env) {
		return true
	}
	for k, v := range before.Env {
		if afterV, ok := after.Env[k]; !ok || afterV != v {
			return true
		}
	}
	return false
}

// handleBuildPodPackages validates and builds a Pod's extra apt packages into a
// derived Docker image, streaming live NDJSON progress lines, persisting the
// validated package list on success, and optionally resetting the Pod container.
func (s *Server) handleBuildPodPackages(w http.ResponseWriter, r *http.Request) {
	pod, err := s.deps.Store.GetPod(r.Context(), r.PathValue("podID"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.isPodLocked(pod) {
		s.writeStoreError(w, model.ErrPodLocked)
		return
	}
	if s.deps.Sandbox == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
		return
	}
	builder, ok := s.deps.Sandbox.(podImageBuilder)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "sandbox does not support image builds")
		return
	}

	var req model.BuildPodPackagesRequest
	if r.Body != nil {
		if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	restart := true
	if req.Restart != nil {
		restart = *req.Restart
	}
	rawPkgs := pod.ExtraPackages
	if req.Packages != nil {
		rawPkgs = *req.Packages
	}
	pkgs, err := model.ValidateAptPackages(rawPkgs)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if pod.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(pod.ID)
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	var streamMu sync.Mutex
	enc := json.NewEncoder(w)
	writeEvent := func(v any) {
		streamMu.Lock()
		defer streamMu.Unlock()
		_ = enc.Encode(v)
		if flusher != nil {
			flusher.Flush()
		}
	}

	imgTag, err := builder.BuildPodImage(r.Context(), pod, pkgs, func(line string) {
		if line == "" {
			return
		}
		writeEvent(podBuildLogEvent{Type: "log", Line: line})
	})
	if err != nil {
		writeEvent(podBuildErrorEvent{Type: "error", Error: err.Error()})
		return
	}

	if s.isPodLocked(pod) {
		writeEvent(podBuildErrorEvent{Type: "error", Error: model.ErrPodLocked.Error()})
		return
	}

	var updated model.Pod
	if pkgStore, ok := s.deps.Store.(podExtraPackagesStore); ok {
		updated, err = pkgStore.UpdatePodExtraPackages(r.Context(), pod.ID, pkgs)
		if err != nil {
			writeEvent(podBuildErrorEvent{Type: "error", Error: err.Error()})
			return
		}
	} else {
		freshPod, ferr := s.deps.Store.GetPod(r.Context(), pod.ID)
		if ferr != nil {
			writeEvent(podBuildErrorEvent{Type: "error", Error: ferr.Error()})
			return
		}
		if s.isPodLocked(freshPod) {
			writeEvent(podBuildErrorEvent{Type: "error", Error: model.ErrPodLocked.Error()})
			return
		}
		freshPod.ExtraPackages = pkgs
		updated, err = s.deps.Store.UpdatePod(r.Context(), freshPod)
		if err != nil {
			writeEvent(podBuildErrorEvent{Type: "error", Error: err.Error()})
			return
		}
	}

	restarted := false
	if restart {
		if s.podSSH != nil {
			s.podSSH.ClosePod(updated.ID)
		}
		s.ClosePodPreviewTunnels(updated.ID)
		s.ClosePodCDPSessions(updated.ID)
		if err := s.deps.Sandbox.ResetPodVM(r.Context(), updated); err != nil {
			writeEvent(podBuildErrorEvent{Type: "error", Error: err.Error()})
			return
		}
		restarted = true
	}
	s.publishPodVMStatus(r.Context(), updated)

	outPkgs := updated.ExtraPackages
	if outPkgs == nil {
		outPkgs = []string{}
	}
	writeEvent(podBuildDoneEvent{
		Type:      "done",
		Image:     imgTag,
		Packages:  outPkgs,
		Restarted: restarted,
	})
}
