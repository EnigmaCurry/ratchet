package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const testInterruptedCommand = "was interrupted by a Ratchet daemon restart, a lock of its Pod or a database error while running"

// runningListStore calls onList between the reading and the return of a list of running
// approvals that is not empty.
type runningListStore struct {
	*store.SQLiteStore
	onList func()
}

func (s *runningListStore) ListRunningBashApprovalRefs(ctx context.Context, podID string) ([]model.BashApprovalRef, error) {
	refs, err := s.SQLiteStore.ListRunningBashApprovalRefs(ctx, podID)
	if len(refs) > 0 && s.onList != nil {
		s.onList()
	}
	return refs, err
}

// A Pod is unlocked again while an approved command runs, and the model repeats a command
// that it is told was interrupted: it is not told so, and the command runs once.
func TestSecondUnlockLeavesRunningCommand(t *testing.T) {
	for name, endsMeanwhile := range map[string]bool{"command goes on": false, "command ends after recovery listed it": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := newRealRecoveryHarness(t)
			pod, err := h.st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u1", BashApprovalPolicy: &model.PodBashApprovalPolicy{
				Mode: model.BashApprovalModeRules, Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAsk, Pattern: "make *"}}}})
			if err != nil {
				t.Fatal(err)
			}
			bot, err := h.st.CreateBot(ctx, model.Bot{ID: "b", PodID: pod.ID, Name: "b", Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			call := func(id string) model.ChatResponse {
				return model.ChatResponse{ToolCalls: []model.ToolCall{toolCallJSON(id, "bash", map[string]any{"command": "make deploy"})}}
			}
			h.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
				text := ""
				for _, m := range req.Messages {
					text += m.Content
				}
				if h.llm.requestCount() == 1 {
					return call("c1"), true
				}
				if strings.Contains(text, testInterruptedCommand) && len(h.sandbox.bashCalls) == 1 {
					return call("c2"), true
				}
				return model.ChatResponse{Content: "done"}, true
			}

			eng := h.newEngine()
			st := &runningListStore{SQLiteStore: h.st}
			eng.deps.Store = st
			running, finish := make(chan struct{}, 2), make(chan struct{})
			h.sandbox.onBash = func(model.BashRequest) (model.BashResult, error) {
				running <- struct{}{}
				<-finish
				return model.BashResult{Output: "deployed"}, nil
			}
			startEngine(t, eng)
			idle := func() bool { return !h.isRunning(eng, bot.ID) }
			if _, err := eng.SendUserMessage(ctx, bot.ID, "u1", "deploy"); err != nil {
				t.Fatal(err)
			}
			var apr []model.BashApproval
			waitFor(t, func() bool {
				apr, err = h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
				return err == nil && len(apr) == 1 && idle()
			}, "the approval card")
			if _, err := eng.ResolveBashApproval(ctx, bot.ID, apr[0].ID, "u1", model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true, AlwaysAllowPattern: "make deploy"}, true); err != nil {
				t.Fatal(err)
			}
			<-running
			if endsMeanwhile {
				st.onList = func() {
					close(finish)
					waitFor(t, idle, "the turn to end")
				}
			}
			eng.RecoverPodInterruptedTurns(ctx, pod.ID)
			if !endsMeanwhile {
				close(finish)
			}
			waitFor(t, idle, "the turn to end")

			if n := len(h.sandbox.bashCalls); n != 1 {
				t.Errorf("the command ran %d times", n)
			}
			if got, err := h.st.GetBashApproval(ctx, apr[0].ID); err != nil || got.Status != model.BashApprovalStatusExecuted {
				t.Errorf("approval %q, %v; want executed", got.Status, err)
			}
			for _, m := range h.log(t, bot.ID) {
				if strings.Contains(m.Content, testInterruptedCommand) {
					t.Errorf("told of an interruption: %s", m.Content)
				}
			}
			if len(eng.executing) != 0 {
				t.Errorf("still remembered as running: %v", eng.executing)
			}
		})
	}
}

// After a restart an approval that was running is recovered at the unlock, also if a
// message has woken the bot before, and its command does not run again.
func TestRestartRecoversRunningCommand(t *testing.T) {
	for _, messageFirst := range []bool{false, true} {
		ctx := context.Background()
		h := newRealRecoveryHarness(t)
		pod, err := h.st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u1", Encrypted: true, AutoLockSeconds: 3600})
		if err != nil {
			t.Fatal(err)
		}
		dek := []byte(strings.Repeat("k", 32))
		h.vt.UnlockPodWithDEK(pod, dek)
		bot, err := h.st.CreateBot(ctx, model.Bot{ID: "b", PodID: pod.ID, Name: "b", Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		// What the process that ended had left.
		apr, err := h.st.CreateBashApproval(ctx, model.BashApproval{PodID: pod.ID, BotID: bot.ID, Status: model.BashApprovalStatusRunning,
			Payload: model.BashApprovalPayload{Tool: model.BashApprovalToolBash, Command: "make deploy", Cwd: "/workspace"}})
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(inboxPayload{AlreadyAppended: true, ApprovalID: apr.ID, ApprovalDecision: model.BashApprovalStatusApproved})
		if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: pod.ID, EventType: model.EventBashApprovalResponse, Payload: payload, Status: model.MailboxProcessing}); err != nil {
			t.Fatal(err)
		}
		h.vt.LockPod(pod.ID)

		eng := h.newEngine()
		inTurn, finish := make(chan struct{}, 9), make(chan struct{})
		h.llm.onCall = func(int, model.ChatRequest) { inTurn <- struct{}{}; <-finish }
		startEngine(t, eng)
		h.vt.UnlockPodWithDEK(pod, dek)
		if messageFirst {
			if _, err := eng.SendUserMessage(ctx, bot.ID, "u1", "hello"); err != nil {
				t.Fatal(err)
			}
			<-inTurn
		}
		eng.RecoverPodInterruptedTurns(ctx, pod.ID)
		close(finish)
		waitFor(t, func() bool {
			pending, err := h.st.ListBotsWithPendingMailbox(ctx)
			return err == nil && len(pending) == 0 && !h.isRunning(eng, bot.ID)
		}, "the bot to be idle")

		if got, err := h.st.GetBashApproval(ctx, apr.ID); err != nil || got.Status != model.BashApprovalStatusInterrupted {
			t.Errorf("message first %v: approval %q, %v; want interrupted", messageFirst, got.Status, err)
		}
		told := 0
		for _, m := range h.log(t, bot.ID) {
			told += strings.Count(m.Content, testInterruptedCommand)
		}
		if told != 1 || len(h.sandbox.bashCalls) != 0 {
			t.Errorf("message first %v: told %d times, ran %d times; want 1 and 0", messageFirst, told, len(h.sandbox.bashCalls))
		}
	}
}

// pauseReadStore calls onRead between the reading and the return of a budget pause that
// is there, with the number of such reads.
type pauseReadStore struct {
	*store.SQLiteStore
	onRead func(call int)
	calls  atomic.Int32
}

func (s *pauseReadStore) GetBotBudgetPause(ctx context.Context, botID string) (*model.BotBudgetPause, error) {
	p, err := s.SQLiteStore.GetBotBudgetPause(ctx, botID)
	if p != nil {
		s.onRead(int(s.calls.Add(1)))
	}
	return p, err
}

// The budget is raised while the bot's loop ends because of the pause. The turn reads the
// pause twice and the loop up to three times; after the last it can no longer refuse the wake.
func TestBudgetRaisedWhileLoopEnds(t *testing.T) {
	for _, at := range []int{1, 2, 3, 4, 5} {
		t.Run(fmt.Sprintf("read %d", at), func(t *testing.T) {
			ctx := context.Background()
			f := setupBudgetActorFixture(t, nil)
			if err := f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
				SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID, BotID: f.bot.ID,
				Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500, Day: "2026-06-10", CreatedAt: f.eng.now(),
			}}); err != nil {
				t.Fatal(err)
			}
			resumed := make(chan int, 1)
			st := &pauseReadStore{SQLiteStore: f.st}
			st.onRead = func(call int) {
				if call != at {
					return
				}
				resume := func() {
					if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay); err != nil {
						t.Error(err)
					}
					resumed <- f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
				}
				if at == 2 || at == 5 {
					go resume() // this read is under a mutex that a resume takes
				} else {
					resume()
				}
			}
			eng := NewEngine(f.eng.deps)
			eng.deps.Store = st
			eng.SetClock(f.eng.now)
			f.eng = eng
			startEngine(t, eng)
			if _, err := eng.SendUserMessage(ctx, f.bot.ID, "alice", "work"); err != nil {
				t.Fatal(err)
			}
			select {
			case n := <-resumed:
				if n != 1 {
					t.Fatalf("%d bots resumed", n)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("the loop read the pause only %d times", st.calls.Load())
			}
			waitFor(t, func() bool {
				pending, err := f.st.ListBotsWithPendingMailbox(ctx)
				eng.mu.Lock()
				defer eng.mu.Unlock()
				return err == nil && len(pending) == 0 && !eng.running[f.bot.ID]
			}, "the message to be taken up")
			waitFor(t, func() bool {
				bot, err := f.st.GetBot(ctx, f.bot.ID)
				return err == nil && bot.State == model.BotStateSleeping
			}, "the bot to sleep")
			if n := f.hits.Load(); n != 1 {
				t.Errorf("%d model calls, want the one that answers", n)
			}
		})
	}
}
