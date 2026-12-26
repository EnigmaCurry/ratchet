package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

var errBrokenStore = errors.New("disk I/O error")

// markStore calls onMark before the output of a command is stored, and its approval marked
// executed, with the number of the attempt, and fails with its error. It refuses the first failClaims claims.
type markStore struct {
	*store.SQLiteStore
	onMark     func(call int) error
	marks      atomic.Int32
	failClaims atomic.Int32
}

func (s *markStore) AppendMessage(ctx context.Context, m model.Message) (model.Message, error) {
	if m.OutputOf != "" {
		if err := s.onMark(int(s.marks.Add(1))); err != nil {
			return model.Message{}, err
		}
	}
	return s.SQLiteStore.AppendMessage(ctx, m)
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
// again.
func TestFinishedCommandNotCalledInterrupted(t *testing.T) {
	for _, c := range []struct {
		name   string
		failed int // the first attempts to mark that fail
		marks  int32
		again  bool // an archive that fails has the event run again
	}{
		{"unlock while it is marked", 0, 1, false},
		{"marked at the third attempt", 2, 3, false},
		{"event run again", 2, 3, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			h := newRealRecoveryHarness(t)
			eng := h.newEngine()
			st := &markStore{SQLiteStore: h.st}
			st.onMark = func(call int) error {
				eng.RecoverPodInterruptedTurns(ctx, "p")
				if c.again && call == 1 {
					eng.EndBot("b")()
				}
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
			if got, err := h.st.GetBashApproval(ctx, id); err != nil || got.Status != model.BashApprovalStatusExecuted {
				t.Errorf("approval %q, %v; want executed", got.Status, err)
			}
			if n := st.marks.Load(); n != c.marks {
				t.Errorf("%d attempts to mark it, want %d", n, c.marks)
			}
			if eng.isExecuting(id) {
				t.Error("still remembered as running")
			}
			log := h.log(t, "b")
			if log[len(log)-1].Role != "assistant" {
				t.Errorf("the last message is %q, want an answer to the output", log[len(log)-1].Content)
			}
			for _, m := range log {
				if strings.Contains(m.Content, "did NOT run") {
					t.Errorf("told that the command did not run: %q", m.Content)
				}
			}
		})
	}
}

// endingStore ends the engine right before or right after the output of a command is stored.
type endingStore struct {
	*store.SQLiteStore
	before bool
	stop   func()
}

func (s *endingStore) AppendMessage(ctx context.Context, m model.Message) (model.Message, error) {
	end := func(now bool) {
		if now && strings.Contains(m.Content, "approved by u1") {
			go s.stop()
			<-ctx.Done()
		}
	}
	end(s.before)
	saved, err := s.SQLiteStore.AppendMessage(ctx, m)
	end(!s.before)
	return saved, err
}

// Ratchet ends as the output of an approved command is stored. After the restart the bot
// has either the output or the notice that the command was interrupted, not both.
func TestRestartAsOutputIsStored(t *testing.T) {
	for _, before := range []bool{true, false} {
		ctx := context.Background()
		h := newRealRecoveryHarness(t)
		eng := h.newEngine()
		st := &endingStore{SQLiteStore: h.st, before: before}
		eng.deps.Store = st
		pod, id := openCard(t, h, eng)
		ended := make(chan struct{})
		st.stop = func() { h.stop(); close(ended) }
		h.approved(t, id)
		eng.wake("b")
		<-ended

		next := h.newEngine()
		startEngine(t, next)
		h.unlock(pod, next)
		waitFor(t, func() bool { return h.llm.requestCount() >= 2 }, "the bot to go on")
		waitIdle(t, h, next, "b")
		output, told := 0, 0
		for _, m := range h.log(t, "b") {
			if m.Role == "user" {
				output += strings.Count(m.Content, "approved by u1")
				told += strings.Count(m.Content, testInterruptedCommand)
			}
		}
		want := [3]int{1, 1, 0}
		if before {
			want = [3]int{1, 0, 1}
		}
		if got := [3]int{len(h.sandbox.bashCalls), output, told}; got != want {
			t.Errorf("ended before = %v: ran, output, told of an interruption = %v; want %v", before, got, want)
		}
		if apr, err := h.st.GetBashApproval(ctx, id); err != nil || (apr.Status == model.BashApprovalStatusExecuted) == before {
			t.Errorf("ended before = %v: approval %q, %v", before, apr.Status, err)
		}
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
	st.failClaims.Store(3)
	eng.deps.Store = st
	_, id, _ := approveCommand(t, h, eng)
	if n := len(h.sandbox.bashCalls); n != 0 || st.failClaims.Load() != 0 {
		t.Errorf("the command ran %d times, want 0 after a failed claim (%d left)", n, st.failClaims.Load())
	}
	if eng.isExecuting(id) {
		t.Error("still remembered as running")
	}
}

// stateStore calls onState before a state of a bot is written, and onRead before a bot or
// a budget pause is read.
type stateStore struct {
	*store.SQLiteStore
	onState func(state string)
	onRead  func(what string)
}

func (s *stateStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	if s.onRead != nil {
		s.onRead("bot")
	}
	return s.SQLiteStore.GetBot(ctx, id)
}

func (s *stateStore) GetBotBudgetPause(ctx context.Context, botID string) (*model.BotBudgetPause, error) {
	if s.onRead != nil {
		s.onRead("pause")
	}
	return s.SQLiteStore.GetBotBudgetPause(ctx, botID)
}

func (s *stateStore) UpdateBotState(ctx context.Context, botID, state string) error {
	s.onState(state)
	return s.SQLiteStore.UpdateBotState(ctx, botID, state)
}

// While a bot's loop (or compaction) writes the state it ends with, or just before that,
// something wakes the bot. The state it then has is that of the next turn. Nobody waits
// for the engine mutex meanwhile.
func TestStateOfEndedLoopDoesNotReplaceNext(t *testing.T) {
	for _, c := range []struct {
		name  string
		state string // the state that is written at the end
		nth   int32  // which write of it that is
		read  string // or: the next turn begins before this read that comes before the write
	}{
		{"no more events", model.BotStateSleeping, 1, ""},
		{"approval card open", model.BotStateWaitingInput, 2, ""}, // the first is by the turn
		{"Pod locked", model.BotStateWaitingInput, 1, ""},
		{"bot held", model.BotStateSleeping, 1, ""},
		{"compaction", model.BotStateSleeping, 1, ""},
		{"no more events", "", 0, "bot"},
		{"approval card open", "", 0, "bot"},
		{"Pod locked", "", 0, "bot"},
		{"compaction", "", 0, "pause"},
	} {
		t.Run(strings.TrimSpace(c.name+" "+c.read), func(t *testing.T) {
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
			var armed atomic.Bool // the loop runs whose end this is about
			h.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
				last := req.Messages[len(req.Messages)-1].Content
				if strings.Contains(last, "FIRST") {
					armed.Store(true)
				}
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
				if state == model.BotStateCompacting {
					armed.Store(true)
				}
				if state != c.state || writes.Add(1) != c.nth {
					return
				}
				defer close(written)
				free := make(chan struct{})
				go func() { eng.isHeld("other"); close(free); meanwhile() }()
				select {
				case <-free:
				case <-time.After(5 * time.Second):
					t.Error("the engine mutex is held while a state is written")
				}
				select {
				case <-inTurn:
					t.Error("the next turn did not wait to write its state")
					began = true
				case <-time.After(50 * time.Millisecond):
				}
			}}
			st.onRead = func(what string) {
				// Under the engine mutex the loop has not ended yet.
				if what != c.read || !armed.Load() || !eng.mu.TryLock() {
					return
				}
				running := eng.running[bot.ID]
				eng.mu.Unlock()
				if running || !armed.CompareAndSwap(true, false) {
					return
				}
				defer close(written)
				go meanwhile()
				select {
				case <-inTurn:
					began = true
				case <-time.After(10 * time.Second):
					t.Error("no next turn")
				}
			}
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
				eng.mu.Lock()
				eng.running[bot.ID] = true
				eng.mu.Unlock()
				armed.Store(true)
				eng.wg.TryAdd()
				go eng.runActorLoop(bot.ID)
			case "bot held":
				enqueue()
				eng.mu.Lock()
				eng.running[bot.ID] = true // a loop that has begun before the hold
				eng.mu.Unlock()
				release = eng.holdBot(bot.ID, false)
				eng.wg.TryAdd()
				go eng.runActorLoop(bot.ID)
			case "compaction":
				if _, err := eng.CompactBot(ctx, bot.ID); err != nil && strings.Contains(err.Error(), "busy") {
					t.Fatal(err)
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
			// What was held up has returned from the hook; give the write time to land.
			for range 20 {
				b, err := h.st.GetBot(ctx, bot.ID)
				live, _ := eng.LiveState(bot.ID)
				if err != nil || b.State != model.BotStateThinking || live.State != model.BotStateThinking {
					t.Errorf("state %q, live %q during the next turn, %v; want thinking", b.State, live.State, err)
					break
				}
				time.Sleep(time.Millisecond)
			}
			close(finish)
			waitIdle(t, h, eng, bot.ID)
			waitFor(t, func() bool {
				b, err := h.st.GetBot(ctx, bot.ID)
				return err == nil && b.State == model.BotStateSleeping
			}, "the bot to be shown sleeping")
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
	waitFor(t, func() bool {
		eng.liveMu.RLock()
		defer eng.liveMu.RUnlock()
		return eng.live[bot.ID] != nil && !h.isRunning(eng, bot.ID)
	}, "the loop to end and write its state")
	if b, err := h.st.GetBot(ctx, bot.ID); err != nil || b.State != model.BotStateSleeping {
		t.Errorf("state %q, %v; want sleeping", b.State, err)
	}
}

// Of two states the one of the later place stays, in whatever order they are written.
func TestLaterStateStays(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	older, newer := eng.nextStateSeq(), eng.nextStateSeq()
	eng.setStateAt(ctx, newer, bot.PodID, bot.ID, model.BotStateThinking, "")
	eng.setStateAt(ctx, older, bot.PodID, bot.ID, model.BotStateSleeping, "")
	b, err := h.st.GetBot(ctx, bot.ID)
	live, _ := eng.LiveState(bot.ID)
	if err != nil || b.State != model.BotStateThinking || live.State != model.BotStateThinking {
		t.Errorf("state %q, live %q, %v; want thinking", b.State, live.State, err)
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
// again and the loop ends; the next sweep wakes the bot. If one is gone the event is done.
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
			waitFor(t, func() bool {
				b, err := h.st.GetBot(ctx, bot.ID)
				return err == nil && b.State == model.BotStateSleeping
			}, "the bot to be shown sleeping")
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
			waitFor(t, func() bool { eng.SweepBudgetPauses(ctx); return h.llm.requestCount() > 0 }, "a sweep to wake the bot")
			waitIdle(t, h, eng, bot.ID)
			if n := h.llm.requestCount(); n != 1 {
				t.Errorf("%d turns after the sweep, want one for both events", n)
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

// pauseStore calls its hooks around accesses to budget pauses.
type pauseStore struct {
	*store.SQLiteStore
	onRead         func(ctx context.Context) error
	afterRead      func()       // a pause that is there was read
	onUpsert       func() error // before a pause is stored
	afterUpsert    func()
	onReplace      func() // before a pause is changed
	afterReplace   func()
	onPending      func()       // before the bots with queued events are listed
	onEnd          func()       // before a pause is ended
	afterEnd       func()       // of a pause
	replaceReports atomic.Int32 // the first changes that report an error all the same
	endReports     atomic.Int32 // the first ends that report an error all the same
	failResume     atomic.Int32 // the first calls that fail
	failGetBot     atomic.Int32
}

func (s *pauseStore) GetBotBudgetPause(ctx context.Context, botID string) (*model.BotBudgetPause, error) {
	if s.onRead != nil {
		if err := s.onRead(ctx); err != nil {
			return nil, err
		}
	}
	p, err := s.SQLiteStore.GetBotBudgetPause(ctx, botID)
	if p != nil && s.afterRead != nil {
		s.afterRead()
	}
	return p, err
}

func (s *pauseStore) UpsertBotBudgetPause(ctx context.Context, p model.BotBudgetPause) error {
	if s.onUpsert != nil {
		if err := s.onUpsert(); err != nil {
			return err
		}
	}
	err := s.SQLiteStore.UpsertBotBudgetPause(ctx, p)
	if s.afterUpsert != nil {
		s.afterUpsert()
	}
	return err
}

func (s *pauseStore) ReplaceBotBudgetPause(ctx context.Context, prev, next model.BotBudgetPause) (bool, error) {
	if s.onReplace != nil {
		s.onReplace()
	}
	ok, err := s.SQLiteStore.ReplaceBotBudgetPause(ctx, prev, next)
	if s.afterReplace != nil {
		s.afterReplace()
	}
	if s.replaceReports.Add(-1) >= 0 {
		return false, errBrokenStore
	}
	return ok, err
}

func (s *pauseStore) EndBudgetPause(ctx context.Context, p model.BotBudgetPause) (int, bool, error) {
	if s.failResume.Add(-1) >= 0 {
		return 0, false, errBrokenStore
	}
	if s.onEnd != nil {
		s.onEnd()
	}
	n, ended, err := s.SQLiteStore.EndBudgetPause(ctx, p)
	if s.afterEnd != nil {
		s.afterEnd()
	}
	if s.endReports.Add(-1) >= 0 {
		return 0, false, errBrokenStore
	}
	return n, ended, err
}

func (s *pauseStore) ListBotsWithPendingMailbox(ctx context.Context) ([]string, error) {
	if s.onPending != nil {
		s.onPending()
	}
	return s.SQLiteStore.ListBotsWithPendingMailbox(ctx)
}

func (s *pauseStore) ResumeBudgetPausedMailbox(ctx context.Context, botID string) (int, error) {
	if s.failResume.Add(-1) >= 0 {
		return 0, errBrokenStore
	}
	return s.SQLiteStore.ResumeBudgetPausedMailbox(ctx, botID)
}

func (s *pauseStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	if s.failGetBot.Add(-1) >= 0 {
		return model.Bot{}, errBrokenStore
	}
	return s.SQLiteStore.GetBot(ctx, id)
}

// newSpentBudget returns a bot whose budget is used up, an engine on st that has not
// begun, and what raises the budget.
func newSpentBudget(t *testing.T) (f *budgetActorFixture, st *pauseStore, raise func() int) {
	t.Helper()
	ctx := context.Background()
	f = setupBudgetActorFixture(t, nil)
	if err := f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
		SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID, BotID: f.bot.ID,
		Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500, Day: "2026-06-10", CreatedAt: f.eng.now(),
	}}); err != nil {
		t.Fatal(err)
	}
	st = &pauseStore{SQLiteStore: f.st}
	eng := NewEngine(f.eng.deps)
	eng.deps.Store = st
	eng.SetClock(f.eng.now)
	f.eng = eng
	return f, st, func() int {
		if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay); err != nil {
			t.Error(err)
		}
		return eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
	}
}

func (f *budgetActorFixture) waitLoopEnd(t *testing.T) {
	t.Helper()
	waitFor(t, func() bool {
		f.eng.mu.Lock()
		defer f.eng.mu.Unlock()
		return !f.eng.running[f.bot.ID]
	}, "the bot's loop to end")
}

// queued fails unless the bot has these numbers of queued and of parked events, and a
// pause or none.
func (f *budgetActorFixture) queued(t *testing.T, pending, parked int, paused bool) {
	t.Helper()
	ctx := context.Background()
	ids, err := f.st.ListBotsWithPendingMailbox(ctx)
	if err != nil || containsString(ids, f.bot.ID) != (pending > 0) {
		t.Errorf("queued events: %v, %v; want %d", ids, err, pending)
	}
	if evs, err := f.st.ListBudgetPausedMailbox(ctx, f.bot.ID); err != nil || len(evs) != parked {
		t.Errorf("%d parked events, %v; want %d", len(evs), err, parked)
	}
	if evs, err := f.st.ListProcessingMailboxEvents(ctx); err != nil || len(evs) != 0 {
		t.Errorf("%d events in progress, %v", len(evs), err)
	}
	if p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID); err != nil || (p != nil) != paused {
		t.Errorf("pause %+v, %v; want one: %v", p, err, paused)
	}
}

// The budget of a paused bot is raised between the moment an event for it finds the pause
// and the moment the event is stored: the event is run, not parked for good.
func TestEventParkedWhileBudgetIsRaised(t *testing.T) {
	ctx := context.Background()
	webhook := func(f *budgetActorFixture, requestID string) error {
		_, _, err := f.eng.deliver(ctx, f.pod, f.bot, deliverSpec{eventType: model.EventWebhook, content: "NEWS", sender: "x", chainID: newChainID(), requestID: requestID})
		return err
	}
	for _, c := range []struct {
		name    string
		prepare func(t *testing.T, f *budgetActorFixture) (deliver func() error)
	}{
		{"event", func(t *testing.T, f *budgetActorFixture) func() error {
			return func() error { return webhook(f, "") }
		}},
		{"event with a request ID", func(t *testing.T, f *budgetActorFixture) func() error {
			return func() error { return webhook(f, "r1") }
		}},
		{"event repeated after a failure", func(t *testing.T, f *budgetActorFixture) func() error {
			payload, _ := json.Marshal(inboxPayload{Content: "NEWS", Sender: "x", AlreadyAppended: true})
			ev, err := f.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: f.bot.ID, PodID: f.pod.ID, RequestID: "r1", EventType: model.EventWebhook, Payload: payload, Status: model.MailboxAdmitting})
			if err != nil {
				t.Fatal(err)
			}
			f.eng.markAdmittingPromotable(ev.ID)
			return func() error { return webhook(f, "r1") }
		}},
		{"result of a task", func(t *testing.T, f *budgetActorFixture) func() error {
			task, err := f.st.CreateTask(ctx, model.Bot{PodID: f.pod.ID, Name: "helper--t1", ParentBotID: f.bot.ID, TaskTitle: "work",
				TaskStatus: model.TaskStatusOpen, TaskOrigin: model.TaskOriginBot, TaskMode: model.TaskModeOneOff})
			if err != nil {
				t.Fatal(err)
			}
			return func() error {
				_, err := f.eng.dispatchTool(&toolCtx{engine: f.eng, ctx: ctx, pod: f.pod, bot: task, chainID: newChainID()}, "complete_task", map[string]any{"summary": "NEWS"})
				return err
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, st, raise := newSpentBudget(t)
			var armed atomic.Bool
			st.afterRead = func() {
				if armed.CompareAndSwap(true, false) && raise() != 1 {
					t.Error("not resumed")
				}
			}
			startEngine(t, f.eng)
			if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "first"); err != nil {
				t.Fatal(err)
			}
			f.waitLoopEnd(t)
			f.queued(t, 0, 1, true)
			deliver := c.prepare(t, f)
			armed.Store(true)
			if err := deliver(); err != nil {
				t.Fatal(err)
			}
			if armed.Load() {
				t.Fatal("the pause was not read")
			}
			waitFor(t, func() bool {
				ids, err := f.st.ListBotsWithPendingMailbox(ctx)
				return err == nil && len(ids) == 0
			}, "the events to be taken up")
			f.waitLoopEnd(t)
			f.queued(t, 0, 0, false)
			if f.hits.Load() == 0 {
				t.Error("no model call")
			}
		})
	}
}

// The budget is raised just when a bot's pause has been stored: what its turn then parks
// is run. Until the pause is stored nothing is parked.
func TestBudgetRaisedWhilePauseIsStored(t *testing.T) {
	ctx := context.Background()
	f, st, raise := newSpentBudget(t)
	st.onUpsert = func() error {
		if evs, err := f.st.ListBudgetPausedMailbox(ctx, f.bot.ID); err != nil || len(evs) != 0 {
			t.Errorf("%d events parked before the pause is stored, %v", len(evs), err)
		}
		return nil
	}
	st.afterUpsert = func() {
		if raise() != 1 {
			t.Error("not resumed")
		}
	}
	startEngine(t, f.eng)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "first"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	f.queued(t, 0, 0, false)
	if n := f.hits.Load(); n != 1 {
		t.Errorf("%d model calls, want 1", n)
	}
	waitFor(t, func() bool {
		b, err := f.st.GetBot(ctx, f.bot.ID)
		return err == nil && b.State == model.BotStateSleeping
	}, "the bot to be shown sleeping")
}

// A pause that cannot be stored parks nothing: the event stays queued, the loop ends, and
// the next sweep wakes the bot, which is then paused.
func TestPauseNotStored(t *testing.T) {
	ctx := context.Background()
	f, st, raise := newSpentBudget(t)
	var tries atomic.Int32
	st.onUpsert = func() error {
		if tries.Add(1) <= 3 {
			return errBrokenStore
		}
		return nil
	}
	startEngine(t, f.eng)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "first"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	f.queued(t, 1, 0, false)
	if n := tries.Load(); n != 3 {
		t.Errorf("%d attempts to store the pause, want 3", n)
	}
	waitFor(t, func() bool { f.eng.SweepBudgetPauses(ctx); return tries.Load() > 3 }, "a sweep to wake the bot")
	f.waitLoopEnd(t)
	f.queued(t, 0, 1, true)
	raise()
	f.waitLoopEnd(t)
	f.queued(t, 0, 0, false)
}

// A budget is raised, and a store access of the resume fails or the request that raised it
// is cut off. No event stays parked without something that resumes it: that is the same
// resume, or the next sweep.
func TestFailedResumeIsRepeated(t *testing.T) {
	for _, c := range []struct {
		name    string
		resumed int // at once
		prepare func(st *pauseStore, cancel func())
	}{
		{"bot not read", 0, func(st *pauseStore, _ func()) { st.failGetBot.Store(1) }},
		{"request cut off", 1, func(st *pauseStore, cancel func()) { st.afterEnd = cancel }},
		{"events not resumed twice", 1, func(st *pauseStore, _ func()) { st.failResume.Store(2) }},
		{"events not resumed", 0, func(st *pauseStore, _ func()) { st.failResume.Store(3) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f, st, _ := newSpentBudget(t)
			startEngine(t, f.eng)
			if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "first"); err != nil {
				t.Fatal(err)
			}
			f.waitLoopEnd(t)
			f.queued(t, 0, 1, true)
			if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay); err != nil {
				t.Fatal(err)
			}
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			c.prepare(st, cancel)
			if n := f.eng.ResumeBudgetPausedForGrant(request, f.grantee.ID, f.modelA.ID); n != c.resumed {
				t.Errorf("%d bots resumed, want %d", n, c.resumed)
			}
			if c.resumed == 0 {
				f.queued(t, 0, 1, true)
				f.eng.SweepBudgetPauses(ctx)
			}
			waitFor(t, func() bool { return f.hits.Load() > 0 }, "a model call")
			f.waitLoopEnd(t)
			f.queued(t, 0, 0, false)
		})
	}
}

// The pause of a bot has ended while an event was parked, and the event cannot be resumed,
// or the bot then not be read to wake it: the next sweep does it.
func TestParkedEventResumedBySweep(t *testing.T) {
	for _, what := range []string{"event not resumed", "bot not read"} {
		t.Run(what, func(t *testing.T) {
			ctx := context.Background()
			f, st, _ := newSpentBudget(t)
			startEngine(t, f.eng)
			if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "first"); err != nil {
				t.Fatal(err)
			}
			f.waitLoopEnd(t)
			if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay); err != nil {
				t.Fatal(err)
			}
			if err := f.st.DeleteBotBudgetPause(ctx, f.bot.ID); err != nil {
				t.Fatal(err)
			}
			pending, parked := 0, 1
			if what == "bot not read" {
				st.failGetBot.Store(1)
				pending, parked = 1, 0
			} else {
				st.failResume.Store(3)
			}
			if ok := f.eng.resumeIfNotPaused(ctx, f.bot.ID); ok != (pending == 1) {
				t.Errorf("resumed = %v", ok)
			}
			f.queued(t, pending, parked, false)
			f.eng.SweepBudgetPauses(ctx)
			waitFor(t, func() bool { return f.hits.Load() > 0 }, "a model call")
			f.waitLoopEnd(t)
			f.queued(t, 0, 0, false)
		})
	}
}

// The budget is raised while a bot's turn, which found it used up, has not stored the pause
// yet: the bot goes on without waiting for a sweep.
func TestBudgetRaisedBeforePauseIsStored(t *testing.T) {
	ctx := context.Background()
	f, st, raise := newSpentBudget(t)
	st.onUpsert = func() error {
		if raise() != 0 {
			t.Error("resumed before there is a pause")
		}
		return nil
	}
	startEngine(t, f.eng)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "first"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	f.queued(t, 0, 0, false)
	if n := f.hits.Load(); n != 1 {
		t.Errorf("%d model calls, want 1", n)
	}
}

// While it cannot be read whether a bot is paused, its newer events do not overtake those
// that the pause has parked.
func TestPauseThatCannotBeRead(t *testing.T) {
	for _, readable := range []int32{0, 1, 2} { // how often it can be read before that
		t.Run(fmt.Sprint(readable), func(t *testing.T) { testPauseThatCannotBeRead(t, readable) })
	}
}

func testPauseThatCannotBeRead(t *testing.T, readable int32) {
	ctx := context.Background()
	f, st, raise := newSpentBudget(t)
	var broken atomic.Bool
	var reads atomic.Int32
	st.onRead = func(context.Context) error {
		if broken.Load() && reads.Add(1) > readable {
			return errBrokenStore
		}
		return nil
	}
	startEngine(t, f.eng)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "first"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	f.queued(t, 0, 1, true)
	if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: f.bot.ID, PodID: f.pod.ID, EventType: model.EventUserMessage, Payload: []byte(`{"content":"second"}`)}); err != nil {
		t.Fatal(err)
	}
	broken.Store(true)
	f.eng.wake(f.bot.ID)
	f.waitLoopEnd(t)
	broken.Store(false)
	f.queued(t, 1, 1, true)
	if n := f.hits.Load(); n != 0 {
		t.Errorf("%d model calls while it is not known whether the bot is paused", n)
	}
	if raise() != 1 {
		t.Error("not resumed")
	}
	waitFor(t, func() bool { return f.hits.Load() > 0 }, "a model call")
	f.waitLoopEnd(t)
	f.queued(t, 0, 0, false)
	if n := f.hits.Load(); n != 1 {
		t.Errorf("%d model calls, want one with both messages", n)
	}
}

// A sweep that hangs on the store for a bot to be tried again ends with the engine.
func TestSweepEndsWithEngine(t *testing.T) {
	f, st, _ := newSpentBudget(t)
	ctx, cancel := context.WithCancel(context.Background())
	var reads atomic.Int32
	st.onRead = func(ctx context.Context) error {
		reads.Add(1)
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}
	for _, id := range []string{"x", "y", "z"} {
		f.eng.retryLater(id)
	}
	ended := make(chan struct{})
	go func() { f.eng.SweepBudgetPauses(ctx); close(ended) }()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep goes on")
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
}

// Of a deleted bot no state is remembered.
func TestStateOfDeletedBotIsForgotten(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	startEngine(t, eng)
	task, err := h.st.CreateTask(ctx, model.Bot{PodID: bot.PodID, Name: "helper--t1", ParentBotID: bot.ID, TaskTitle: "work", TaskStatus: model.TaskStatusOpen})
	if err != nil {
		t.Fatal(err)
	}
	inTurn := make(chan struct{}, 2)
	h.llm.respond = func(model.ChatRequest) (model.ChatResponse, bool) {
		inTurn <- struct{}{}
		time.Sleep(20 * time.Millisecond)
		return model.ChatResponse{Content: "done"}, true
	}
	for _, id := range []string{bot.ID, task.ID} {
		if _, err := eng.SendUserMessage(ctx, id, "u1", "hi"); err != nil {
			t.Fatal(err)
		}
		<-inTurn
	}
	known := func(id string) bool {
		_, ordered := eng.stateOrders.Load(id)
		eng.liveMu.Lock()
		defer eng.liveMu.Unlock()
		return ordered || eng.live[id] != nil
	}
	if !known(bot.ID) || !known(task.ID) {
		t.Fatal("no state yet")
	}
	release := eng.EndBot(bot.ID)
	if err := h.st.DeleteBot(ctx, bot.ID); err != nil {
		t.Fatal(err)
	}
	release()
	for _, id := range []string{bot.ID, task.ID} {
		waitFor(t, func() bool { return !h.isRunning(eng, id) && !known(id) }, "the state to be forgotten")
	}
	eng.setState(ctx, bot.PodID, bot.ID, model.BotStateSleeping, "") // as by a loop that ends late
	if known(bot.ID) {
		t.Error("remembered again")
	}
}
