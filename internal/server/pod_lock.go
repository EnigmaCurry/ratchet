package server

import (
	"context"
	"errors"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

// encryptedWorkspaceDetacher is the sandbox's DetachEncryptedWorkspace:
// unmount an encrypted Pod's plaintext without waiting for the Pod's lock.
type encryptedWorkspaceDetacher interface {
	DetachEncryptedWorkspace(ctx context.Context, pod model.Pod) error
}

// finishPodLock ends what still runs in a Pod whose key is gone. It is the Vault's OnLock:
// on an error the Pod stays locked and this is called again. It does all it can first.
func (s *Server) finishPodLock(podID string) error {
	ctx := context.Background()
	pod, err := s.deps.Store.GetPod(ctx, podID)
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var failed []error
	// The key is gone: unmount the plaintext workspace first.
	if d, ok := s.deps.Sandbox.(encryptedWorkspaceDetacher); ok {
		failed = append(failed, ownFailure(d.DetachEncryptedWorkspace(ctx, pod)))
	}
	s.ClosePodSSHSessions(pod.ID)
	s.ClosePodPreviewTunnels(pod.ID)
	bots, err := s.deps.Store.ListBotsByPod(ctx, pod.ID)
	failed = append(failed, err)
	tasks, err := s.deps.Store.ListTasksByPod(ctx, pod.ID)
	failed = append(failed, err)
	for _, b := range append(bots, tasks...) {
		if s.deps.Actor != nil {
			s.deps.Actor.StopBot(b.ID)
		}
		s.purgeBotTTSSummaries(b.ID)
	}
	if a, ok := s.deps.Actor.(bashApprovalActor); ok {
		a.CancelApprovedBashApprovalsForPod(ctx, pod.ID, "system:pod_auto_locked")
	}
	s.ClosePodCDPSessions(pod.ID)
	if s.deps.Sandbox != nil {
		failed = append(failed, ownFailure(s.deps.Sandbox.ResetPodVM(ctx, pod)))
		actor.ForgetPodTop(s.deps.Sandbox, pod.ID) // its processes are not to stay in memory
	}
	s.publishPodVMStatus(ctx, pod)
	return errors.Join(failed...)
}

// ownFailure is err without what only says that a resource belongs to another Ratchet
// instance: that one is not this one's to end.
func ownFailure(err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var own []error
		for _, e := range joined.Unwrap() {
			own = append(own, ownFailure(e))
		}
		return errors.Join(own...)
	}
	if errors.Is(err, sandbox.ErrForeignInstance) {
		return nil
	}
	return err
}
