package actor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// lockStore locks the Pod right before or right after an approval is decided.
type lockStore struct {
	*store.SQLiteStore
	lock          func()
	before, after bool
}

func (s *lockStore) around() func() {
	if s.before {
		s.before = false
		s.lock()
	}
	return func() {
		if s.after {
			s.after = false
			s.lock()
		}
	}
}

func (s *lockStore) DenyBashApproval(ctx context.Context, id, botID, by, reason string, now time.Time, rec model.BashApprovalRecorder) (model.BashApproval, error) {
	defer s.around()()
	return s.SQLiteStore.DenyBashApproval(ctx, id, botID, by, reason, now, rec)
}

func (s *lockStore) ApproveBashApproval(ctx context.Context, id, botID, by, hash, pattern string, now time.Time, rec model.BashApprovalRecorder) (model.BashApproval, error) {
	defer s.around()()
	return s.SQLiteStore.ApproveBashApproval(ctx, id, botID, by, hash, pattern, now, rec)
}

func (s *lockStore) ExpireBashApproval(ctx context.Context, id string, now time.Time, rec model.BashApprovalRecorder) (model.BashApproval, bool, error) {
	defer s.around()()
	return s.SQLiteStore.ExpireBashApproval(ctx, id, now, rec)
}

func (s *lockStore) MarkBashApprovalInterrupted(ctx context.Context, id string, rec model.BashApprovalRecorder) error {
	defer s.around()()
	return s.SQLiteStore.MarkBashApprovalInterrupted(ctx, id, rec)
}

// openCard has a bot of an encrypted Pod with the key k ask for "make deploy".
func openCard(t *testing.T, h *realRecoveryHarness, eng *Engine) (pod model.Pod, approvalID string) {
	t.Helper()
	ctx := context.Background()
	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u1", Encrypted: true, AutoLockSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	h.vt.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
	if _, err := h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.CreateBot(ctx, model.Bot{ID: "b", PodID: pod.ID, Name: "b", Model: "m", State: model.BotStateSleeping}); err != nil {
		t.Fatal(err)
	}
	h.llm.respond = func(model.ChatRequest) (model.ChatResponse, bool) {
		if h.llm.requestCount() == 1 {
			return model.ChatResponse{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "make deploy"})}}, true
		}
		return model.ChatResponse{Content: "done"}, true
	}
	startEngine(t, eng)
	if _, err := eng.SendUserMessage(ctx, "b", "u1", "deploy"); err != nil {
		t.Fatal(err)
	}
	var apr []model.BashApproval
	waitFor(t, func() bool {
		apr, err = h.st.ListPendingBashApprovalsByBot(ctx, "b")
		return err == nil && len(apr) == 1 && !h.isRunning(eng, "b")
	}, "the approval card")
	return pod, apr[0].ID
}

// The Pod is locked in the moment an approval is decided. Either nothing is decided, or the
// bot is told once, at unlock. No command runs.
func TestApprovalDecidedAsPodIsLocked(t *testing.T) {
	decide := func(eng *Engine, id, decision string) error {
		_, err := eng.ResolveBashApproval(context.Background(), "b", id, "u1", model.BashApprovalActionRequest{Decision: decision, Reason: "not now"}, true)
		return err
	}
	for _, c := range []struct {
		name   string
		act    func(h *realRecoveryHarness, eng *Engine, id string) error
		notice string
		status string
	}{
		{"deny", func(_ *realRecoveryHarness, eng *Engine, id string) error { return decide(eng, id, "deny") },
			"was refused by u1 and did NOT run. Reason: not now", model.BashApprovalStatusDenied},
		{"expiry", func(_ *realRecoveryHarness, eng *Engine, _ string) error {
			later := time.Now().Add(1000 * time.Hour)
			eng.SetClock(func() time.Time { return later })
			eng.SweepExpiredApprovals(context.Background())
			return nil
		}, "timed out, not approved", model.BashApprovalStatusExpired},
		{"interrupted", func(h *realRecoveryHarness, eng *Engine, id string) error {
			ctx := context.Background()
			if _, err := h.st.ApproveBashApproval(ctx, id, "b", "u1", "", "", time.Now(), nil); err != nil {
				return err
			}
			if _, err := h.st.ClaimApprovedBashApprovalForRun(ctx, id, "b"); err != nil {
				return err
			}
			eng.RecoverPodInterruptedTurns(ctx, "p")
			return nil
		}, "was interrupted by a Ratchet daemon restart", model.BashApprovalStatusInterrupted},
	} {
		for _, before := range []bool{true, false} {
			name := c.name + ", locked after"
			if before {
				name = c.name + ", locked before"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				h := newRealRecoveryHarness(t)
				eng := h.newEngine()
				st := &lockStore{SQLiteStore: h.st, lock: func() { h.vt.LockPod("p") }}
				eng.deps.Store = st
				pod, id := openCard(t, h, eng)
				st.before, st.after = before, !before
				err := c.act(h, eng, id)
				if refused := errors.Is(err, model.ErrPodLocked); err != nil && !refused || refused != (before && (c.name == "deny" || c.name == "approve")) {
					t.Fatalf("err = %v", err)
				}
				waitFor(t, func() bool { return !h.isRunning(eng, "b") }, "the loop to end")
				eng.CancelApprovedBashApprovalsForPod(ctx, "p", "system:pod_locked")

				unlock := func() {
					h.vt.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
					eng.RecoverPodInterruptedTurns(ctx, "p")
					eng.SweepPodExpiredApprovals(ctx, "p")
					eng.WakePendingForPod(ctx, "p")
				}
				unlock()
				if err != nil {
					waitFor(t, func() bool { return !h.isRunning(eng, "b") }, "the loop to end")
					if got, gerr := h.st.GetBashApproval(ctx, id); gerr != nil || got.Status != model.BashApprovalStatusPending {
						t.Fatalf("approval %q, %v after a refused answer; want it pending", got.Status, gerr)
					}
					if bot, gerr := h.st.GetBot(ctx, "b"); gerr != nil || bot.State != model.BotStateWaitingInput {
						t.Errorf("state %q, %v with an open card", bot.State, gerr)
					}
					return
				}
				waitFor(t, func() bool {
					bot, gerr := h.st.GetBot(ctx, "b")
					return gerr == nil && bot.State == model.BotStateSleeping && h.llm.requestCount() == 2 && !h.isRunning(eng, "b")
				}, "the bot to go on after the unlock")
				unlock()
				waitIdle(t, h, eng, "b")
				told := 0
				for _, m := range h.log(t, "b") {
					if m.Role == "user" {
						told += strings.Count(m.Content, c.notice)
					}
				}
				if told != 1 || h.llm.requestCount() != 2 || len(h.sandbox.bashCalls) != 0 {
					t.Errorf("told %d times in %d model calls, %d commands ran; want 1, 2 and 0", told, h.llm.requestCount(), len(h.sandbox.bashCalls))
				}
				if got, gerr := h.st.GetBashApproval(ctx, id); gerr != nil || got.Status != c.status {
					t.Errorf("approval %q, %v; want %s", got.Status, gerr, c.status)
				}
			})
		}
	}
}
