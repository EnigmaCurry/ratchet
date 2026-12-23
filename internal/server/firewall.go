package server

import (
	"context"
	"fmt"
	"log"
	"net/http"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// podEgressPolicyStore is the narrow store capability that updates ONLY
// pods.egress_policy in place without re-encoding pods.env_json.
type podEgressPolicyStore interface {
	UpdatePodEgressPolicy(ctx context.Context, podID string, policy *model.PodEgressPolicy) (model.Pod, error)
}

var _ podEgressPolicyStore = (*store.SQLiteStore)(nil)

// applyPodFirewallAfterPersist applies a newly persisted Pod egress policy to
// the sandbox runtime: live-reloading nftables rules in place when possible,
// closing SSH/Preview/CDP tunnels and calling ResetPodVM when crossing the
// offline air-gap boundary on a running Pod, or recording on_next_boot when
// the Pod container is currently sleeping.
func (s *Server) applyPodFirewallAfterPersist(ctx context.Context, pod model.Pod) (string, error) {
	if s.deps.Sandbox == nil {
		return "on_next_boot", nil
	}
	liveReloaded, needsReset, err := s.deps.Sandbox.ApplyPodFirewall(ctx, pod)
	if err != nil {
		return "", err
	}
	if needsReset {
		if s.podSSH != nil {
			s.podSSH.ClosePod(pod.ID)
		}
		s.ClosePodPreviewTunnels(pod.ID)
		s.ClosePodCDPSessions(pod.ID)
		if err := s.deps.Sandbox.ResetPodVM(ctx, pod); err != nil {
			return "", err
		}
		s.publishPodVMStatus(ctx, pod)
		return "restarted", nil
	}
	s.publishPodVMStatus(ctx, pod)
	if liveReloaded {
		return "live", nil
	}
	return "on_next_boot", nil
}

// restorePodEgressPolicy rolls back pods.egress_policy in SQLite to prev when
// live runtime enforcement (applyPodFirewallAfterPersist) fails, keeping stored
// policy aligned with active container enforcement without touching env_json.
func (s *Server) restorePodEgressPolicy(ctx context.Context, podID string, prev *model.PodEgressPolicy) {
	rbCtx := context.WithoutCancel(ctx)
	if fwStore, ok := s.deps.Store.(podEgressPolicyStore); ok {
		if _, err := fwStore.UpdatePodEgressPolicy(rbCtx, podID, prev); err != nil {
			log.Printf("ratchet [ERROR] firewall rollback for pod %s: %v", podID, err)
		}
		return
	}
	fresh, err := s.deps.Store.GetPod(rbCtx, podID)
	if err != nil {
		log.Printf("ratchet [ERROR] firewall rollback get pod %s: %v", podID, err)
		return
	}
	if s.isPodLocked(fresh) {
		log.Printf("ratchet [WARN] firewall rollback skipped for locked pod %s", podID)
		return
	}
	fresh.EgressPolicy = prev
	if _, err := s.deps.Store.UpdatePod(rbCtx, fresh); err != nil {
		log.Printf("ratchet [ERROR] firewall rollback update pod %s: %v", podID, err)
	}
}

// handleUpdatePodFirewall validates, persists, and live-applies a Pod's
// outbound network firewall policy (PUT /api/pods/{podID}/firewall).
func (s *Server) handleUpdatePodFirewall(w http.ResponseWriter, r *http.Request) {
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

	var rawPolicy model.PodEgressPolicy
	if err := decodeJSON(r, &rawPolicy); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cleanPolicy, err := model.NormalizeAndValidateEgressPolicy(&rawPolicy)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	prevPolicy := pod.EgressPolicy
	var updated model.Pod
	if fwStore, ok := s.deps.Store.(podEgressPolicyStore); ok {
		updated, err = fwStore.UpdatePodEgressPolicy(r.Context(), pod.ID, &cleanPolicy)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
	} else {
		freshPod, ferr := s.deps.Store.GetPod(r.Context(), pod.ID)
		if ferr != nil {
			s.writeStoreError(w, ferr)
			return
		}
		if s.isPodLocked(freshPod) {
			s.writeStoreError(w, model.ErrPodLocked)
			return
		}
		prevPolicy = freshPod.EgressPolicy
		freshPod.EgressPolicy = &cleanPolicy
		updated, err = s.deps.Store.UpdatePod(r.Context(), freshPod)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
	}

	if updated.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(updated.ID)
	}

	applied, err := s.applyPodFirewallAfterPersist(r.Context(), updated)
	if err != nil {
		s.restorePodEgressPolicy(r.Context(), pod.ID, prevPolicy)
		writeError(w, conflictStatus(err, http.StatusInternalServerError), fmt.Sprintf("failed to apply pod firewall: %v", err))
		return
	}

	outPolicy := cleanPolicy
	if updated.EgressPolicy != nil {
		outPolicy = *updated.EgressPolicy
	}
	writeJSON(w, http.StatusOK, model.UpdatePodFirewallResponse{
		EgressPolicy: outPolicy,
		Applied:      applied,
	})
}
