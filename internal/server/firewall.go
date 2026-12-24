package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sync"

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
		if err := s.resetForFirewall(ctx, pod); err != nil {
			return "", err
		}
		return "restarted", nil
	}
	s.publishPodVMStatus(ctx, pod)
	if liveReloaded {
		return "live", nil
	}
	return "on_next_boot", nil
}

// resetForFirewall ends a running Pod whose container cannot get its firewall policy live.
func (s *Server) resetForFirewall(ctx context.Context, pod model.Pod) error {
	if s.podSSH != nil {
		s.podSSH.ClosePod(pod.ID)
	}
	s.ClosePodPreviewTunnels(pod.ID)
	s.ClosePodCDPSessions(pod.ID)
	if err := s.deps.Sandbox.ResetPodVM(ctx, pod); err != nil {
		return err
	}
	s.publishPodVMStatus(ctx, pod)
	return nil
}

// firewallWrite is a firewall policy that a request stored, or found stored when it came,
// and has not applied yet.
type firewallWrite struct {
	prev   *model.PodEgressPolicy // what the Pod goes back to if that fails
	resent bool                   // it was stored already when the request came
}

// firewallWrites has the open ones of each Pod, the oldest first. They are added and undone
// while EditPod has the store, so the order is that of the store, where a resent policy counts
// from when it came. failures counts, for each Pod, those that ended without being applied. An import stores a policy
// too, but only for a Pod without one, which has no open write.
type firewallWrites struct {
	mu   sync.Mutex
	open map[string][]*firewallWrite

	failures map[string]int
}

func (f *firewallWrites) failuresOf(podID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failures[podID]
}

// resend adds the policy sent, which was the stored one when its request came, with failures
// failures before it. If cur has replaced it by now, and that is not applied yet, it is added
// before that one, which so goes back to it. If cur is there to stay, w is nil: a change is
// newer, and then the policy sent changes nothing, but if it can have been taken back since,
// known is false.
func (f *firewallWrites) resend(podID string, sent, cur *model.PodEgressPolicy, failures int) (w *firewallWrite, known bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	open := f.open[podID]
	i := len(open)
	if !sameJSON(sent, cur) {
		for i--; i >= 0 && !sameJSON(open[i].prev, sent); i-- {
		}
		if i < 0 {
			return nil, f.failures[podID] == failures
		}
	}
	w = &firewallWrite{prev: sent, resent: true}
	f.set(podID, slices.Insert(open, i, w))
	return w, true
}

func (f *firewallWrites) add(podID string, prev *model.PodEgressPolicy) *firewallWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := &firewallWrite{prev: prev}
	f.set(podID, append(f.open[podID], w))
	return w
}

// applied ends w, whose policy is applied. The older ones end with it: when their requests
// fail, there is nothing for them to put back.
func (f *firewallWrites) applied(podID string, w *firewallWrite) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.set(podID, f.open[podID][slices.Index(f.open[podID], w)+1:])
}

// failed ends w. last reports whether nothing was stored since, so that the Pod goes back to
// prev. If something was, that one goes back to prev should it fail too.
func (f *firewallWrites) failed(podID string, w *firewallWrite) (prev *model.PodEgressPolicy, last bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	open := f.open[podID]
	i := slices.Index(open, w)
	if i < 0 {
		return nil, false
	}
	if f.failures == nil {
		f.failures = map[string]int{}
	}
	f.failures[podID]++
	if last = i == len(open)-1; !last {
		open[i+1].prev = w.prev
	}
	f.set(podID, slices.Delete(open, i, i+1))
	return w.prev, last
}

func (f *firewallWrites) set(podID string, open []*firewallWrite) {
	if f.open == nil {
		f.open = map[string][]*firewallWrite{}
	}
	if len(open) == 0 {
		delete(f.open, podID)
	} else {
		f.open[podID] = open
	}
}

// applyFirewallWrite applies the policy of w to pod. If that fails, the Pod gets back the one
// it had before, unless another was stored since, and the error says what became of it. For a
// resent policy it is no failure that another was stored: its request changes nothing.
func (s *Server) applyFirewallWrite(ctx context.Context, pod model.Pod, w *firewallWrite) (applied string, err error) {
	applied, err = s.applyPodFirewallAfterPersist(ctx, pod)
	if err == nil || w.resent && errors.Is(err, model.ErrFirewallChanged) {
		s.firewallWrites.applied(pod.ID, w)
		return applied, nil
	}
	back := s.takeBackFirewall(ctx, pod, w, true)
	switch {
	case back.err != nil:
		err = fmt.Errorf("%w; the policy could not be taken back either, so what is stored may not be what is applied", err)
	case back.again != nil:
		err = fmt.Errorf("%w; the policy from before is stored again, but could not be applied again: %w", err, back.again)
	case back.same:
		err = fmt.Errorf("%w; the policy stays stored, since another request has sent the same one", err)
	case !back.undone && !errors.Is(err, model.ErrFirewallChanged):
		err = fmt.Errorf("%w; meanwhile %w, which stays", err, model.ErrFirewallChanged)
	}
	return "", err
}

// firewallTakenBack is what became of a policy that was not applied. If it is not undone, a
// newer one is stored, which can be the same.
type firewallTakenBack struct {
	undone, same bool
	again        error // from applying the restored one
	err          error // from the store
}

// takeBackFirewall ends w, whose policy is that of pod and is not applied. If nothing was
// stored since, the Pod gets back the policy from before, also in its container if that can
// have another one: if w was tried, or the policy changes by this. The client can be gone.
func (s *Server) takeBackFirewall(ctx context.Context, pod model.Pod, w *firewallWrite, tried bool) (back firewallTakenBack) {
	ctx = context.WithoutCancel(ctx)
	defer s.firewallWrites.failed(pod.ID, w) // if the store did not get to it
	var stored model.Pod
	_, stored, back.err = s.deps.Store.EditPod(ctx, pod.ID, func(cur model.Pod) (c model.PodChange, _ error) {
		var prev *model.PodEgressPolicy
		if prev, back.undone = s.firewallWrites.failed(pod.ID, w); !back.undone {
			back.same = model.EqualEgressPolicy(cur.EgressPolicy, pod.EgressPolicy)
		} else if !sameJSON(prev, cur.EgressPolicy) {
			c.EgressPolicy, tried = &prev, true
		}
		return c, nil
	})
	if back.err != nil {
		log.Printf("ratchet [ERROR] firewall rollback for pod %s: %v", pod.ID, back.err)
		return back
	}
	if back.undone && tried && s.deps.Sandbox != nil {
		needsReset, err := s.deps.Sandbox.PodFirewallTakenBack(ctx, stored, pod.EgressPolicy)
		if err == nil && needsReset {
			err = s.resetForFirewall(ctx, stored)
		}
		if back.again = err; err != nil {
			log.Printf("ratchet [WARN] pod %s: apply its restored firewall policy: %v", pod.ID, err)
		}
	}
	return back
}

// firewallErrorStatus is the status of an error of applyFirewallWrite.
func firewallErrorStatus(err error) int {
	if err == model.ErrFirewallChanged { // nothing else went wrong
		return http.StatusConflict
	}
	return conflictStatus(err, http.StatusInternalServerError)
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
	var write *firewallWrite
	_, updated, err := s.deps.Store.EditPod(r.Context(), pod.ID, func(cur model.Pod) (model.PodChange, error) {
		if s.isPodLocked(cur) {
			return model.PodChange{}, model.ErrPodLocked
		}
		write = s.firewallWrites.add(pod.ID, cur.EgressPolicy)
		return model.PodChange{EgressPolicy: &set}, nil
	})
	if err != nil {
		if write != nil {
			s.firewallWrites.failed(pod.ID, write)
		}
		s.writeStoreError(w, err)
		return
	}

	if updated.Encrypted && s.deps.Vault != nil {
		s.deps.Vault.TouchPod(updated.ID)
	}

	applied, err := s.applyFirewallWrite(r.Context(), updated, write)
	if err != nil {
		writeError(w, firewallErrorStatus(err), fmt.Sprintf("failed to apply pod firewall: %v", err))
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
