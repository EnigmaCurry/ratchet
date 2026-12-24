package actor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// stateStore calls onState before a state of a bot is written.
type stateStore struct {
	*store.SQLiteStore
	onState func(state string)
}

func (s *stateStore) UpdateBotState(ctx context.Context, botID, state string) error {
	s.onState(state)
	return s.SQLiteStore.UpdateBotState(ctx, botID, state)
}

// While a bot's loop (or compaction) writes the state it ends with, something wakes the
// bot. The state it then has is that of the next turn.
func TestStateOfEndedLoopDoesNotReplaceNext(t *testing.T) {
	for _, c := range []struct {
		name  string
		state string // the state that is written at the end
		nth   int32  // which write of it that is
	}{
		{"no more events", model.BotStateSleeping, 1},
		{"approval card open", model.BotStateWaitingInput, 2}, // the first is by the turn
		{"Pod locked", model.BotStateWaitingInput, 1},
		{"bot held", model.BotStateSleeping, 1},
		{"compaction", model.BotStateSleeping, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			h := newRealRecoveryHarness(t)
			spec := model.Pod{ID: "p", Slug: "p", OwnerUserID: "u1", Encrypted: c.name == "Pod locked"}
			if !spec.Encrypted {
				spec.BashApprovalPolicy = &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules,
					Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAsk, Pattern: "make *"}}}
			}
			pod, err := h.st.CreatePod(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			h.vt.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
			bot, err := h.st.CreateBot(ctx, model.Bot{ID: "b", PodID: pod.ID, Name: "b", Model: "m", State: model.BotStateSleeping})
			if err != nil {
				t.Fatal(err)
			}
			eng := h.newEngine()
			var locked atomic.Bool
			eng.deps.IsPodLocked = func(model.Pod) bool { return locked.Load() }
			message := func() {
				if _, err := eng.SendUserMessage(ctx, bot.ID, "u1", "NEXT"); err != nil {
					t.Error(err)
				}
			}
			var release func()
			meanwhile := message
			switch c.name {
			case "approval card open":
				meanwhile = func() {
					apr, err := h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
					if err != nil || len(apr) != 1 {
						t.Errorf("%d approval cards, %v", len(apr), err)
						return
					}
					if _, err := eng.ResolveBashApproval(ctx, bot.ID, apr[0].ID, "u1", model.BashApprovalActionRequest{Decision: "deny"}, true); err != nil {
						t.Error(err)
					}
				}
			case "Pod locked":
				meanwhile = func() { locked.Store(false); eng.wake(bot.ID) }
			case "bot held":
				meanwhile = func() { release() }
			}

			inTurn, finish := make(chan struct{}, 9), make(chan struct{})
			h.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
				last := req.Messages[len(req.Messages)-1].Content
				switch {
				case strings.Contains(last, "FIRST") && c.name == "approval card open":
					return model.ChatResponse{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "make deploy"})}}, true
				case strings.Contains(last, "NEXT") || strings.Contains(last, "refused"):
					inTurn <- struct{}{}
					<-finish
				}
				return model.ChatResponse{Content: "done"}, true
			}
			var writes atomic.Int32
			written := make(chan struct{})
			began := false
			st := &stateStore{SQLiteStore: h.st, onState: func(state string) {
				if state != c.state || writes.Add(1) != c.nth {
					return
				}
				defer close(written)
				go meanwhile()
				select {
				case <-inTurn:
					t.Error("the next turn began before this state was written")
					began = true
				case <-time.After(50 * time.Millisecond):
				}
			}}
			eng.deps.Store = st
			startEngine(t, eng)
			enqueue := func() {
				payload, _ := json.Marshal(inboxPayload{Content: "NEXT", Sender: "u1"})
				if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage, Payload: payload, Status: model.MailboxPending}); err != nil {
					t.Fatal(err)
				}
			}
			switch c.name {
			case "Pod locked":
				if err := h.st.UpdateBotState(ctx, bot.ID, model.BotStateWaitingInput); err != nil {
					t.Fatal(err)
				}
				enqueue()
				locked.Store(true)
				eng.wake(bot.ID)
			case "bot held":
				enqueue()
				eng.mu.Lock()
				eng.running[bot.ID] = true // a loop that has begun before the hold
				eng.mu.Unlock()
				release = eng.holdBot(bot.ID, false)
				eng.wg.TryAdd()
				go eng.runActorLoop(bot.ID)
			case "compaction":
				if _, err := eng.CompactBot(ctx, bot.ID); err != nil {
					t.Log(err)
				}
			default:
				if _, err := eng.SendUserMessage(ctx, bot.ID, "u1", "FIRST"); err != nil {
					t.Fatal(err)
				}
			}
			for _, ch := range []chan struct{}{written, inTurn} {
				if ch == inTurn && began {
					continue
				}
				select {
				case <-ch:
				case <-time.After(10 * time.Second):
					t.Fatal("no state written, or no next turn")
				}
			}
			// The write that was held up has returned from the hook; give it time to land.
			for range 20 {
				if b, err := h.st.GetBot(ctx, bot.ID); err != nil || b.State != model.BotStateThinking {
					t.Errorf("state %q during the next turn, %v; want thinking", b.State, err)
					break
				}
				time.Sleep(time.Millisecond)
			}
			close(finish)
			waitIdle(t, h, eng, bot.ID)
			if b, err := h.st.GetBot(ctx, bot.ID); err != nil || b.State != model.BotStateSleeping {
				t.Errorf("state %q at the end, %v; want sleeping", b.State, err)
			}
		})
	}
}

// A bot that waited for an approval is not shown waiting any more if locking its Pod
// cancels that while the bot's loop ends because of the lock.
func TestLockedPodBotNotLeftWaiting(t *testing.T) {
	ctx := context.Background()
	h := newRealRecoveryHarness(t)
	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p", OwnerUserID: "u1", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	h.vt.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
	bot, err := h.st.CreateBot(ctx, model.Bot{ID: "b", PodID: pod.ID, Name: "b", Model: "m", State: model.BotStateSleeping})
	if err != nil {
		t.Fatal(err)
	}
	eng := h.newEngine()
	var lock atomic.Bool
	eng.deps.IsPodLocked = func(model.Pod) bool {
		if lock.Load() { // the loop has read the bot; now its approval is cancelled
			if err := h.st.UpdateBotState(ctx, bot.ID, model.BotStateSleeping); err != nil {
				t.Error(err)
			}
		}
		return lock.Load()
	}
	startEngine(t, eng)
	if err := h.st.UpdateBotState(ctx, bot.ID, model.BotStateWaitingInput); err != nil {
		t.Fatal(err)
	}
	lock.Store(true)
	eng.wake(bot.ID)
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the loop to end")
	if b, err := h.st.GetBot(ctx, bot.ID); err != nil || b.State != model.BotStateSleeping {
		t.Errorf("state %q, %v; want sleeping", b.State, err)
	}
}

// brokenReadStore fails to read a bot (or its Pod) once it has an event in progress, as
// many times as fails says.
type brokenReadStore struct {
	*store.SQLiteStore
	pods  bool // fail GetPod, not GetBot
	err   error
	fails atomic.Int32
	reads atomic.Int32 // the failed ones
}

func (s *brokenReadStore) fail(ctx context.Context) error {
	if evs, err := s.SQLiteStore.ListProcessingMailboxEvents(ctx); err != nil || len(evs) == 0 || s.fails.Add(-1) < 0 {
		return err
	}
	s.reads.Add(1)
	return s.err
}

func (s *brokenReadStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	if !s.pods {
		if err := s.fail(ctx); err != nil {
			return model.Bot{}, err
		}
	}
	return s.SQLiteStore.GetBot(ctx, id)
}

func (s *brokenReadStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	if s.pods {
		if err := s.fail(ctx); err != nil {
			return model.Pod{}, err
		}
	}
	return s.SQLiteStore.GetPod(ctx, id)
}

// The bot or its Pod cannot be read for a turn: after three attempts the event is queued
// again and the loop ends; the next wake runs it. If one is gone the event is done.
func TestEventStaysQueuedIfBotOrPodNotRead(t *testing.T) {
	for _, c := range []struct {
		name  string
		pods  bool
		err   error
		fails int32
		reads int32
		kept  bool
	}{
		{"bot", false, errBrokenStore, 1 << 30, 3, true},
		{"Pod", true, errBrokenStore, 1 << 30, 3, true},
		{"Pod, twice", true, errBrokenStore, 2, 2, false},
		{"Pod gone", true, store.ErrNotFound, 1, 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			h, bot := newArchiveHarness(t)
			eng := h.newEngine()
			st := &brokenReadStore{SQLiteStore: h.st, pods: c.pods, err: c.err}
			st.fails.Store(c.fails)
			eng.deps.Store = st
			startEngine(t, eng)
			for _, text := range []string{"one", "two"} {
				payload, _ := json.Marshal(inboxPayload{Content: text, Sender: "u1"})
				if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: bot.PodID, EventType: model.EventUserMessage, Payload: payload, Status: model.MailboxPending}); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.st.UpdateBotState(ctx, bot.ID, model.BotStateThinking); err != nil { // by an earlier turn of the loop
				t.Fatal(err)
			}
			eng.wake(bot.ID)
			waitFor(t, func() bool { return st.reads.Load() >= c.reads && !h.isRunning(eng, bot.ID) }, "the loop to end")
			time.Sleep(20 * time.Millisecond)
			if n := st.reads.Load(); n != c.reads || h.isRunning(eng, bot.ID) {
				t.Errorf("%d failed reads, want %d", n, c.reads)
			}
			if evs, err := h.st.ListProcessingMailboxEvents(ctx); err != nil || len(evs) != 0 {
				t.Errorf("%d events left in progress, %v", len(evs), err)
			}
			if b, err := h.st.GetBot(ctx, bot.ID); err != nil || b.State != model.BotStateSleeping {
				t.Errorf("state %q, %v; want sleeping", b.State, err)
			}
			if logged := hasErrorLog(h, errBrokenStore); logged != c.kept {
				t.Errorf("logged = %v, want %v", logged, c.kept)
			}
			turns := 1
			if c.kept {
				turns = 0
			}
			if n := h.llm.requestCount(); n != turns {
				t.Errorf("%d turns, want %d", n, turns)
			}
			if !c.kept {
				return
			}
			st.fails.Store(0)
			eng.wake(bot.ID)
			waitIdle(t, h, eng, bot.ID)
			if n := h.llm.requestCount(); n != 1 {
				t.Errorf("%d turns after the next wake, want one for both events", n)
			}
			for _, m := range h.log(t, bot.ID) {
				if strings.Contains(m.Content, "interrupted by a Ratchet daemon restart") {
					t.Errorf("told of a restart: %s", m.Content)
				}
			}
		})
	}
}

// Recovery cannot read the Pod of an interrupted turn, and wakes the bot for what is
// queued. That stays queued, and the turn is recovered later.
func TestQueuedEventsStayPendingIfRecoveryCannotReadPod(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	st := &brokenReadStore{SQLiteStore: h.st, pods: true, err: errBrokenStore}
	eng.deps.Store = st
	startEngine(t, eng)
	ids := map[string]string{}
	for _, status := range []string{model.MailboxProcessing, model.MailboxPending} {
		payload, _ := json.Marshal(inboxPayload{Content: status, Sender: "u1"})
		ev, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: bot.PodID, EventType: model.EventUserMessage, Payload: payload, Status: status})
		if err != nil {
			t.Fatal(err)
		}
		ids[status] = ev.ID
	}
	st.fails.Store(1 << 30)
	eng.RecoverInterruptedTurns(ctx)
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the loop to end")
	evs, err := h.st.ListProcessingMailboxEvents(ctx)
	if err != nil || len(evs) != 1 || evs[0].ID != ids[model.MailboxProcessing] {
		t.Errorf("in progress: %+v, %v; want only the interrupted event", evs, err)
	}
	if p, err := h.st.ListBotsWithPendingMailbox(ctx); err != nil || len(p) != 1 {
		t.Errorf("bots with queued events: %v, %v", p, err)
	}
	st.fails.Store(0)
	eng.RecoverInterruptedTurns(ctx)
	waitIdle(t, h, eng, bot.ID)
	if n := h.llm.requestCount(); n != 1 {
		t.Errorf("%d turns after the next recovery, want 1", n)
	}
	h.noQueued(t, bot.ID)
}
