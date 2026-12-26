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
	number int                    // of the policy in podFirewallWrites.stored
}

// firewallWrites has those of each Pod. They are added and undone while EditPod has the store,
// so their order is that of the store, where a resent policy counts from when it came. An
// import stores a policy too, but only for a Pod without one, which has no open write.
type firewallWrites struct {
	mu   sync.Mutex
	pods map[string]*podFirewallWrites
}

type podFirewallWrites struct {
	stored  int              // how many policies requests have stored
	applied int              // the number of the newest applied one: it and older ones stay
	open    []*firewallWrite // the oldest first
}

// pod returns those of a Pod. Caller must hold f.mu.
func (f *firewallWrites) pod(podID string) *podFirewallWrites {
	if f.pods == nil {
		f.pods = map[string]*podFirewallWrites{}
	}
	if f.pods[podID] == nil {
		f.pods[podID] = &podFirewallWrites{}
	}
	return f.pods[podID]
}

// storedFor is how many policies were stored for a Pod by now.
func (f *firewallWrites) storedFor(podID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.pods[podID]; p != nil {
		return p.stored
	}
	return 0
}

// forget drops what is known of a Pod that is deleted. Requests for it can go on.
func (f *firewallWrites) forget(podID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pods, podID)
}

// resend adds the policy sent, which was the stored one when its request came, with number
// policies stored by then. It goes before the newer ones, the first of which so goes back to
// it. If a newer one is applied, w is nil: the policy sent changes nothing then. known is
// false if it was taken back since. cur is the policy that is stored now.
func (f *firewallWrites) resend(podID string, sent, cur *model.PodEgressPolicy, number int) (w *firewallWrite, known bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pod(podID)
	if p.applied > number {
		return nil, true
	}
	i := slices.IndexFunc(p.open, func(w *firewallWrite) bool { return w.number > number })
	if i < 0 {
		i = len(p.open)
	} else {
		cur = p.open[i].prev
	}
	if !sameJSON(sent, cur) {
		return nil, false
	}
	w = &firewallWrite{prev: sent, resent: true, number: number}
	p.open = slices.Insert(p.open, i, w)
	return w, true
}

func (f *firewallWrites) add(podID string, prev *model.PodEgressPolicy) *firewallWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pod(podID)
	p.stored++
	w := &firewallWrite{prev: prev, number: p.stored}
	p.open = append(p.open, w)
	return w
}

// applied ends w, whose policy is applied. The older ones end with it: when their requests
// fail, there is nothing for them to put back.
func (f *firewallWrites) applied(podID string, w *firewallWrite) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pods[podID]
	if p == nil {
		return
	}
	if i := slices.Index(p.open, w); i >= 0 {
		p.open, p.applied = slices.Delete(p.open, 0, i+1), w.number
	}
}

// failed ends w. last reports whether nothing was stored since, so that the Pod goes back to
// prev. If something was, that one goes back to prev should it fail too.
func (f *firewallWrites) failed(podID string, w *firewallWrite) (prev *model.PodEgressPolicy, last bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pods[podID]
	if p == nil {
		return nil, false
	}
	i := slices.Index(p.open, w)
	if i < 0 {
		return nil, false
	}
	if last = i == len(p.open)-1; !last {
		p.open[i+1].prev = w.prev
	}
	p.open = slices.Delete(p.open, i, i+1)
	return w.prev, last
}

// podAndFirewalls is the stored Pod, and how many firewall policies were stored for it then.
func (s *Server) podAndFirewalls(ctx context.Context, podID string) (pod model.Pod, number int, err error) {
	for {
		number = s.firewallWrites.storedFor(podID)
		if pod, err = s.deps.Store.GetPod(ctx, podID); err != nil || s.firewallWrites.storedFor(podID) == number {
			return pod, number, err
		}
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
	back := s.takeBackFirewall(ctx, pod, w)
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
// stored since, the Pod gets back the policy from before, also in its container. That can have
// another one even if w was never tried and is the same: an older request that failed can have
// loaded its own, and left this to w, which was newer. The client can be gone.
func (s *Server) takeBackFirewall(ctx context.Context, pod model.Pod, w *firewallWrite) (back firewallTakenBack) {
	ctx = context.WithoutCancel(ctx)
	defer s.firewallWrites.failed(pod.ID, w) // if the store did not get to it
	var stored model.Pod
	_, stored, back.err = s.deps.Store.EditPod(ctx, pod.ID, func(cur model.Pod) (c model.PodChange, _ error) {
		var prev *model.PodEgressPolicy
		if prev, back.undone = s.firewallWrites.failed(pod.ID, w); !back.undone {
			back.same = model.EqualEgressPolicy(cur.EgressPolicy, pod.EgressPolicy)
		} else if !sameJSON(prev, cur.EgressPolicy) {
			c.EgressPolicy = &prev
		}
		return c, nil
	})
	if back.err != nil {
		log.Printf("ratchet [ERROR] firewall rollback for pod %s: %v", pod.ID, back.err)
		return back
	}
	if back.undone && s.deps.Sandbox != nil {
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

	u, ok := s.currentUser(w, r)
	if !ok {
		return
	}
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
		if s.stillOwnerOrAnswer(w, r, u.ID, pod.ID) {
			writeError(w, firewallErrorStatus(err), fmt.Sprintf("failed to apply pod firewall: %v", err))
		}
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
