package actor

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func (h *realRecoveryHarness) unlock(pod model.Pod, eng *Engine) {
	ctx := context.Background()
	h.vt.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
	eng.RecoverPodInterruptedTurns(ctx, pod.ID)
	eng.SweepPodExpiredApprovals(ctx, pod.ID)
	eng.ResumeBudgetPausedForPod(ctx, pod.ID)
	eng.WakePendingForPod(ctx, pod.ID)
}

// outcome fails unless the bot was told text once, ran commands and the approval is in status.
func (h *realRecoveryHarness) outcome(t *testing.T, botID, id, text string, ran int, status string) {
	t.Helper()
	told := 0
	for _, m := range h.log(t, botID) {
		if m.Role == "user" {
			told += strings.Count(m.Content, text)
		}
	}
	if n := len(h.sandbox.bashCalls); told != 1 || n != ran {
		t.Errorf("told %d times, %d commands ran; want 1 and %d", told, n, ran)
	}
	if got, err := h.st.GetBashApproval(context.Background(), id); err != nil || got.Status != status {
		t.Errorf("approval %q, %v; want %s", got.Status, err, status)
	}
}

// approved has the approval approved with its event in the queue, but not taken up.
func (h *realRecoveryHarness) approved(t *testing.T, id string) model.MailboxEvent {
	t.Helper()
	var ev model.MailboxEvent
	if _, err := h.st.ApproveBashApproval(context.Background(), id, "b", "u1", "", "", time.Now(), func(apr model.BashApproval) *model.BashApprovalRecord {
		ev = approvalEvent(apr, "u1", time.Now())
		return &model.BashApprovalRecord{Event: &ev}
	}); err != nil {
		t.Fatal(err)
	}
	return ev
}

// The bot is told that an approved command did not run, and its turn is then cut short. It
// is not told again, and the command does not run after all.
func TestNotRunIsToldOnce(t *testing.T) {
	for _, cause := range []string{"claim fails", "lock"} {
		for _, then := range []string{"three budget pauses", "ended but not archived"} {
			t.Run(cause+", "+then, func(t *testing.T) {
				ctx := context.Background()
				h := newRealRecoveryHarness(t)
				eng := h.newEngine()
				st := &faultStore{SQLiteStore: h.st}
				eng.deps.Store = st
				pod, id := openCard(t, h, eng)
				inCall, goOn := make(chan struct{}), make(chan struct{})
				h.llm.mu.Lock()
				if then == "three budget pauses" {
					spent := &model.GrantBudgetExceededError{ModelRowID: "m1", PauseReason: "exhausted", TokenLimit: 1, TokensUsed: 2, BudgetPeriod: "day", ResetAt: time.Now().Add(time.Hour)}
					h.llm.errs = []error{spent, spent, spent}
				} else {
					h.llm.onCall = func(n int, _ model.ChatRequest) {
						if n == 2 {
							close(inCall)
							<-goOn
						}
					}
				}
				h.llm.mu.Unlock()
				h.approved(t, id)
				if cause == "lock" {
					h.vt.LockPod("p")
				} else {
					f := func(what string) error {
						if what == "claim" {
							return errBrokenStore
						}
						return nil
					}
					st.fail.Store(&f)
				}
				h.unlock(pod, eng)
				if then == "three budget pauses" {
					for n := 2; n <= 4; n++ {
						waitFor(t, func() bool {
							p, err := h.st.GetBotBudgetPause(ctx, "b")
							return err == nil && p != nil && h.llm.requestCount() == n && !h.isRunning(eng, "b")
						}, "the pause")
						st.fail.Store(nil)
						eng.ResumeBudgetPausedForGrant(ctx, "u1", "m1")
					}
				} else {
					<-inCall
					st.fail.Store(nil)
					release := eng.EndBot("b")
					close(goOn)
					release()
				}
				waitFor(t, func() bool {
					log := h.log(t, "b")
					return log[len(log)-1].Content == "done" && !h.isRunning(eng, "b")
				}, "the bot to answer")
				waitIdle(t, h, eng, "b")
				h.outcome(t, "b", id, "did NOT run", 0, model.BashApprovalStatusCancelled)
			})
		}
	}
}

// Nothing that was approved before an unlock of an encrypted Pod runs after it, however the
// Pod came to be locked, also if the bot is woken the moment the key is there.
func TestUnlockCancelsApprovedCommand(t *testing.T) {
	for _, c := range []string{"restart", "restart as the event was taken up", "time over, not noticed yet", "locked"} {
		t.Run(c, func(t *testing.T) {
			h := newRealRecoveryHarness(t)
			eng := h.newEngine()
			pod, id := openCard(t, h, eng)
			ev := h.approved(t, id)
			switch c {
			case "time over, not noticed yet":
				h.vt.UpdatePodAutoLock("p", 1)
				time.Sleep(1100 * time.Millisecond) // the Vault has only the real clock
			case "restart as the event was taken up":
				if err := h.st.UpdateMailboxStatus(context.Background(), ev.ID, model.MailboxProcessing); err != nil {
					t.Fatal(err)
				}
				fallthrough
			case "restart":
				h.vt.LockPod("p") // a new process has no key
				eng = h.newEngine()
				startEngine(t, eng)
			default:
				h.vt.LockPod("p")
			}
			h.vt.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
			eng.wake("b")
			h.unlock(pod, eng)
			waitFor(t, func() bool { return h.llm.requestCount() >= 2 && !h.isRunning(eng, "b") }, "the bot to go on")
			waitIdle(t, h, eng, "b")
			h.outcome(t, "b", id, "it was cancelled because the Pod was locked", 0, model.BashApprovalStatusCancelled)
		})
	}
}

// An unlock of a Pod that is not locked leaves an approved command alone.
func TestSecondUnlockLeavesApprovedCommand(t *testing.T) {
	h := newRealRecoveryHarness(t)
	eng := h.newEngine()
	pod, id := openCard(t, h, eng)
	h.approved(t, id)
	h.unlock(pod, eng)
	waitFor(t, func() bool { return h.llm.requestCount() == 2 }, "the bot to go on")
	waitIdle(t, h, eng, "b")
	h.outcome(t, "b", id, "approved by u1", 1, model.BashApprovalStatusExecuted)
}

// A rule from "always allow" does not run a command that a lock has cancelled. It allows
// it if the bot asks for it again.
func TestAlwaysAllowAfterLock(t *testing.T) {
	ctx := context.Background()
	for _, again := range []bool{false, true} {
		h := newRealRecoveryHarness(t)
		eng := h.newEngine()
		st := &lockStore{SQLiteStore: h.st, lock: func() { h.vt.LockPod("p") }}
		eng.deps.Store = st
		pod, _ := openCard(t, h, eng)
		// openCard's Pod has approval mode "all", which has no rules.
		cards, err := h.st.ListPendingBashApprovalsByBot(ctx, "b")
		if err != nil || len(cards) != 1 {
			t.Fatalf("cards %v, %v", cards, err)
		}
		if _, err := eng.ResolveBashApproval(ctx, "b", cards[0].ID, "u1", model.BashApprovalActionRequest{Decision: "deny"}, true); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return h.llm.requestCount() == 2 }, "the answer")
		waitIdle(t, h, eng, "b")
		if _, err := h.st.UpdatePodBashApprovalPolicy(ctx, "p", &model.PodBashApprovalPolicy{
			Mode: model.BashApprovalModeRules, Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAsk, Pattern: "make *"}}}); err != nil {
			t.Fatal(err)
		}
		h.llm.mu.Lock()
		h.llm.respond = func(model.ChatRequest) (model.ChatResponse, bool) {
			if n := h.llm.requestCount(); n == 3 || again && n == 4 {
				return model.ChatResponse{ToolCalls: []model.ToolCall{toolCallJSON("c"+newChainID(), "bash", map[string]any{"command": "make deploy"})}}, true
			}
			return model.ChatResponse{Content: "done"}, true
		}
		h.llm.mu.Unlock()
		if _, err := eng.SendUserMessage(ctx, "b", "u1", "deploy"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool {
			cards, err = h.st.ListPendingBashApprovalsByBot(ctx, "b")
			return err == nil && len(cards) == 1 && !h.isRunning(eng, "b")
		}, "the second card")
		st.afterEdit = true // locked as soon as it is approved and the rule is stored
		if _, err := eng.ResolveBashApproval(ctx, "b", cards[0].ID, "u1", model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true, AlwaysAllowPattern: "make deploy"}, true); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return !h.isRunning(eng, "b") }, "the loop to end")
		h.unlock(pod, eng)
		calls, ran := 4, 0
		if again {
			calls, ran = 5, 1
		}
		waitFor(t, func() bool { return h.llm.requestCount() == calls }, "the bot to go on")
		waitIdle(t, h, eng, "b")
		h.outcome(t, "b", cards[0].ID, "it was cancelled because the Pod was locked", ran, model.BashApprovalStatusCancelled)
		if left, err := h.st.ListPendingBashApprovalsByBot(ctx, "b"); err != nil || len(left) != 0 {
			t.Errorf("asks again: %v, %v", left, err)
		}
	}
}

// A Pod that is not encrypted has no lock. After a restart an approved command that had
// not started runs, or if its event had been taken up already, the turn counts as
// interrupted. docs/design.md says so.
func TestApprovedCommandAfterRestartWithoutLock(t *testing.T) {
	ctx := context.Background()
	for _, takenUp := range []bool{false, true} {
		h, bot := newArchiveHarness(t)
		apr, err := h.st.CreateBashApproval(ctx, model.BashApproval{PodID: bot.PodID, BotID: bot.ID, Status: model.BashApprovalStatusApproved, DecidedBy: "u1",
			Payload: model.BashApprovalPayload{Tool: model.BashApprovalToolBash, Command: "make deploy", Cwd: "/workspace"}})
		if err != nil {
			t.Fatal(err)
		}
		ev := approvalEvent(apr, "u1", time.Now())
		ran, status, text := 1, model.BashApprovalStatusExecuted, "approved by u1"
		if takenUp {
			ev.Status = model.MailboxProcessing
			ran, status, text = 0, model.BashApprovalStatusApproved, "previous turn was interrupted by a Ratchet daemon restart"
		}
		if _, err := h.st.EnqueueMailbox(ctx, ev); err != nil {
			t.Fatal(err)
		}
		eng := h.newEngine()
		startEngine(t, eng)
		waitFor(t, func() bool { return h.llm.requestCount() == 1 }, "the bot to go on")
		waitIdle(t, h, eng, bot.ID)
		h.outcome(t, bot.ID, apr.ID, text, ran, status)
	}
}

// claimedStore stores a claim and fails all the same.
type claimedStore struct {
	*store.SQLiteStore
	fails atomic.Bool
}

func (s *claimedStore) ClaimApprovedBashApprovalForRun(ctx context.Context, id, botID string) (model.BashApproval, error) {
	apr, err := s.SQLiteStore.ClaimApprovedBashApprovalForRun(ctx, id, botID)
	if s.fails.CompareAndSwap(true, false) {
		return model.BashApproval{}, errBrokenStore
	}
	return apr, err
}

// The output of an approved command cannot be stored since the Pod is locked, or it is not
// known whether the command was claimed. The bot is told once that it was interrupted.
func TestApprovedCommandWithoutOutput(t *testing.T) {
	for _, c := range []string{"Pod locked while it runs", "claim stored but failed"} {
		t.Run(c, func(t *testing.T) {
			h := newRealRecoveryHarness(t)
			eng := h.newEngine()
			st := &claimedStore{SQLiteStore: h.st}
			eng.deps.Store = st
			pod, id := openCard(t, h, eng)
			ran := 0
			if c == "claim stored but failed" {
				st.fails.Store(true)
			} else {
				ran = 1
				h.sandbox.onBash = func(model.BashRequest) (model.BashResult, error) {
					h.vt.LockPod("p")
					return model.BashResult{Output: "deployed"}, nil
				}
			}
			h.approved(t, id)
			eng.wake("b")
			if ran == 1 {
				waitFor(t, func() bool {
					_, unlocked := h.vt.PeekPodDEK("p")
					return !unlocked && !h.isRunning(eng, "b")
				}, "the loop to end")
			}
			h.unlock(pod, eng)
			waitFor(t, func() bool { return h.llm.requestCount() == 2 }, "the bot to go on")
			waitIdle(t, h, eng, "b")
			h.unlock(pod, eng)
			waitIdle(t, h, eng, "b")
			h.outcome(t, "b", id, testInterruptedCommand, ran, model.BashApprovalStatusInterrupted)
			for _, m := range h.log(t, "b") {
				if strings.Contains(m.Content, "did NOT run") {
					t.Errorf("told also: %s", m.Content)
				}
			}
			if eng.isExecuting(id) {
				t.Error("still remembered as running")
			}
		})
	}
}

func (s *faultStore) DrainPendingMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	if err := s.err("drain"); err != nil {
		return nil, err
	}
	return s.SQLiteStore.DrainPendingMailbox(ctx, botID)
}

// The queue cannot be read at the start of a turn. An approved command in it is not taken
// for a message between tool calls, but runs in the next turn.
func TestApprovedCommandMissedAtTurnStart(t *testing.T) {
	ctx := context.Background()
	h := newRealRecoveryHarness(t)
	eng := h.newEngine()
	st := &faultStore{SQLiteStore: h.st}
	eng.deps.Store = st
	_, id := openCard(t, h, eng)
	payload, _ := json.Marshal(inboxPayload{Content: "ONE", Sender: "u1"})
	if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: "b", PodID: "p", EventType: model.EventUserMessage, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.approved(t, id)
	h.llm.mu.Lock()
	h.llm.respond = func(model.ChatRequest) (model.ChatResponse, bool) {
		if h.llm.requestCount() == 2 {
			return model.ChatResponse{ToolCalls: []model.ToolCall{toolCall("list_schedules", "{}")}}, true
		}
		return model.ChatResponse{Content: "done"}, true
	}
	h.llm.mu.Unlock()
	var failed atomic.Bool
	f := func(what string) error {
		if what == "drain" && failed.CompareAndSwap(false, true) {
			return errBrokenStore
		}
		return nil
	}
	st.fail.Store(&f)
	eng.wake("b")
	waitFor(t, func() bool {
		apr, err := h.st.GetBashApproval(ctx, id)
		return err == nil && apr.Status == model.BashApprovalStatusExecuted
	}, "the command to run")
	waitIdle(t, h, eng, "b")
	h.outcome(t, "b", id, "approved by u1", 1, model.BashApprovalStatusExecuted)
}

// A queued message that can never be stored is logged once.
func TestFailureOfEventIsLoggedOnce(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	st := &faultStore{SQLiteStore: h.st}
	eng.deps.Store = st
	var tries atomic.Int32
	f := func(what string) error {
		if what == "message" {
			tries.Add(1)
			return errBrokenStore
		}
		return nil
	}
	logged := func() (n int) {
		for _, l := range h.logs.List() {
			if l.Level == "error" && strings.Contains(l.Message, "Failed to store a queued message") {
				n++
			}
		}
		return n
	}
	startEngine(t, eng)
	for round := 1; round <= 2; round++ {
		st.fail.Store(&f)
		tries.Store(0)
		payload, _ := json.Marshal(inboxPayload{Content: "ONE", Sender: "u1"})
		if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: bot.PodID, EventType: model.EventUserMessage, Payload: payload}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool {
			eng.wake(bot.ID)
			return tries.Load() >= 5
		}, "five tries")
		st.fail.Store(nil)
		waitFor(t, func() bool {
			if h.llm.requestCount() < round {
				eng.wake(bot.ID)
			}
			return h.llm.requestCount() == round && !h.isRunning(eng, bot.ID)
		}, "the answer")
		waitIdle(t, h, eng, bot.ID)
		if n := logged(); n != round {
			t.Errorf("logged %d times for %d events", n, round)
		}
	}
	remembered := func() int {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return len(eng.failedEvents)
	}
	if n := remembered(); n != 0 {
		t.Errorf("%d events still remembered", n)
	}

	// Nor is one that an archive drops.
	st.fail.Store(&f)
	payload, _ := json.Marshal(inboxPayload{Content: "ONE", Sender: "u1"})
	if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: bot.PodID, EventType: model.EventUserMessage, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	eng.wake(bot.ID)
	waitFor(t, func() bool { return remembered() == 1 }, "the failure")
	release := eng.EndBot(bot.ID)
	archiveBot(t, h.st, bot.ID, true)
	release()
	waitFor(t, func() bool { return remembered() == 0 }, "the dropped event to be forgotten")
}
