package server

import (
	"context"
	"fmt"
	"log"
	"net/http"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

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

// restorePodEgressPolicy puts back the policy prev, which the Pod had before set was stored,
// after set could not be applied to its running container. If another one was stored since,
// that stays.
func (s *Server) restorePodEgressPolicy(ctx context.Context, podID string, set, prev *model.PodEgressPolicy) {
	_, _, err := s.deps.Store.EditPod(context.WithoutCancel(ctx), podID, func(pod model.Pod) (c model.PodChange, _ error) {
		if sameJSON(pod.EgressPolicy, set) {
			c.EgressPolicy = &prev
		}
		return c, nil
	})
	if err != nil {
		log.Printf("ratchet [ERROR] firewall rollback for pod %s: %v", podID, err)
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

	set := &cleanPolicy
	before, updated, err := s.deps.Store.EditPod(r.Context(), pod.ID, func(cur model.Pod) (model.PodChange, error) {
		if s.isPodLocked(cur) {
			return model.PodChange{}, model.ErrPodLocked
		}
		return model.PodChange{EgressPolicy: &set}, nil
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	if updated.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(updated.ID)
	}

	applied, err := s.applyPodFirewallAfterPersist(r.Context(), updated)
	if err != nil {
		s.restorePodEgressPolicy(r.Context(), pod.ID, set, before.EgressPolicy)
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
