package actor

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

var errBrokenStore = errors.New("disk I/O error")

// markStore calls onMark before an approval is marked executed, with the number of the
// attempt, and fails with its error. It refuses the first failClaims claims.
type markStore struct {
	*store.SQLiteStore
	onMark     func(call int) error
	marks      atomic.Int32
	failClaims atomic.Int32
}

func (s *markStore) MarkBashApprovalExecuted(ctx context.Context, id string) error {
	if err := s.onMark(int(s.marks.Add(1))); err != nil {
		return err
	}
	return s.SQLiteStore.MarkBashApprovalExecuted(ctx, id)
}

func (s *markStore) ClaimApprovedBashApprovalForRun(ctx context.Context, id, botID string) (model.BashApproval, error) {
	if s.failClaims.Add(-1) >= 0 {
		return model.BashApproval{}, errBrokenStore
	}
	return s.SQLiteStore.ClaimApprovedBashApprovalForRun(ctx, id, botID)
}

// approveCommand has the bot ask for "make deploy", which is approved for always, and
// waits for the turn after that to end. The model repeats a command that it is told was
// interrupted. told counts the notices about that.
func approveCommand(t *testing.T, h *realRecoveryHarness, eng *Engine) (podID, approvalID string, told func() int) {
	t.Helper()
	ctx := context.Background()
	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u1", BashApprovalPolicy: &model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeRules, Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAsk, Pattern: "make *"}}}})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{ID: "b", PodID: pod.ID, Name: "b", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	h.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		last := req.Messages[len(req.Messages)-1].Content
		if h.llm.requestCount() == 1 || strings.Contains(last, testInterruptedCommand) {
			return model.ChatResponse{ToolCalls: []model.ToolCall{toolCallJSON("c"+newChainID(), "bash", map[string]any{"command": "make deploy"})}}, true
		}
		return model.ChatResponse{Content: "done"}, true
	}
	startEngine(t, eng)
	if _, err := eng.SendUserMessage(ctx, bot.ID, "u1", "deploy"); err != nil {
		t.Fatal(err)
	}
	var apr []model.BashApproval
	waitFor(t, func() bool {
		apr, err = h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
		return err == nil && len(apr) == 1 && !h.isRunning(eng, bot.ID)
	}, "the approval card")
	if _, err := eng.ResolveBashApproval(ctx, bot.ID, apr[0].ID, "u1", model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true, AlwaysAllowPattern: "make deploy"}, true); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, h, eng, bot.ID)
	return pod.ID, apr[0].ID, func() (n int) {
		for _, m := range h.log(t, bot.ID) {
			n += strings.Count(m.Content, testInterruptedCommand)
		}
		return n
	}
}

func waitIdle(t *testing.T, h *realRecoveryHarness, eng *Engine, botID string) {
	t.Helper()
	waitFor(t, func() bool {
		pending, err := h.st.ListBotsWithPendingMailbox(context.Background())
		return err == nil && len(pending) == 0 && !h.isRunning(eng, botID)
	}, "the bot to be idle")
}

// An approved command has ended, and its Pod is unlocked again before the approval is
// marked executed, or that fails: the command is not called interrupted and does not run
// again. If it was never marked, the bot is told after a restart.
func TestFinishedCommandNotCalledInterrupted(t *testing.T) {
	for _, c := range []struct {
		name   string
		failed int // the first attempts to mark that fail
		marks  int32
		status string
	}{
		{"unlock while it is marked", 0, 1, model.BashApprovalStatusExecuted},
		{"marked at the third attempt", 2, 3, model.BashApprovalStatusExecuted},
		{"never marked", 1 << 30, 3, model.BashApprovalStatusRunning},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			h := newRealRecoveryHarness(t)
			eng := h.newEngine()
			st := &markStore{SQLiteStore: h.st}
			st.onMark = func(call int) error {
				eng.RecoverPodInterruptedTurns(ctx, "p")
				if call <= c.failed {
					return errBrokenStore
				}
				return nil
			}
			eng.deps.Store = st
			podID, id, told := approveCommand(t, h, eng)
			eng.RecoverPodInterruptedTurns(ctx, podID)
			waitIdle(t, h, eng, "b")

			if n := len(h.sandbox.bashCalls); n != 1 || told() != 0 {
				t.Errorf("the command ran %d times, told of an interruption %d times; want 1 and 0", n, told())
			}
			if got, err := h.st.GetBashApproval(ctx, id); err != nil || got.Status != c.status {
				t.Errorf("approval %q, %v; want %s", got.Status, err, c.status)
			}
			if n := st.marks.Load(); n != c.marks {
				t.Errorf("%d attempts to mark it, want %d", n, c.marks)
			}
			never := c.status == model.BashApprovalStatusRunning
			if eng.isExecuting(id) != never {
				t.Errorf("remembered as running = %v", !never)
			}
			if logged := hasErrorLog(h, errBrokenStore); logged != never {
				t.Errorf("logged = %v, want %v", logged, never)
			}
			if !never {
				return
			}
			h.llm.respond = nil
			next := h.newEngine()
			startEngine(t, next)
			waitIdle(t, h, next, "b")
			if n := len(h.sandbox.bashCalls); n != 1 || told() != 1 {
				t.Errorf("after a restart: ran %d times, told %d times; want 1 and 1", n, told())
			}
		})
	}
}

func hasErrorLog(h *realRecoveryHarness, err error) bool {
	for _, l := range h.logs.List() {
		if l.Level == "error" && l.Details == err.Error() {
			return true
		}
	}
	return false
}

// An approval that could not be claimed is not remembered as running.
func TestFailedClaimIsForgotten(t *testing.T) {
	h := newRealRecoveryHarness(t)
	eng := h.newEngine()
	st := &markStore{SQLiteStore: h.st, onMark: func(int) error { return nil }}
	st.failClaims.Store(1)
	eng.deps.Store = st
	_, id, _ := approveCommand(t, h, eng)
	if n := len(h.sandbox.bashCalls); n != 0 || st.failClaims.Load() != 0 {
		t.Errorf("the command ran %d times, want 0 after a failed claim (%d left)", n, st.failClaims.Load())
	}
	if eng.isExecuting(id) {
		t.Error("still remembered as running")
	}
}
