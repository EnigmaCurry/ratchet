package actor

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The last event of a bot tells whether a pause is stored, whoever else changes the pause
// between a write and its event. If not, the browser shows a paused bot that runs, or the
// reverse, until it is reloaded.
func TestLastBudgetPauseEventAgreesWithTheStore(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		paused bool // at the end
		// run has the bot paused first, unless fresh.
		fresh bool
		run   func(t *testing.T, f *budgetActorFixture, st *pauseStore, raise func() int, seen func() []bool)
	}{
		{name: "the pause ends before the turn that stored it tells of it", fresh: true,
			run: func(t *testing.T, f *budgetActorFixture, st *pauseStore, raise func() int, _ func() []bool) {
				st.afterRead = func() { // the turn's last look
					st.afterRead = nil
					if n := raise(); n != 1 {
						t.Errorf("%d resumed, want 1", n)
					}
				}
				if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
					t.Fatal(err)
				}
				waitFor(t, func() bool { return f.hits.Load() == 1 }, "the bot to run")
			}},
		{name: "the pause ends before the sweep that changed it tells of it",
			run: func(t *testing.T, f *budgetActorFixture, st *pauseStore, raise func() int, _ func() []bool) {
				if err := f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
					SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID, BotID: f.bot.ID,
					Purpose: model.UsagePurposeTurn, PromptTokens: 5, Day: "2026-06-10", CreatedAt: f.eng.now(),
				}}); err != nil {
					t.Fatal(err)
				}
				changed := false
				st.afterReplace = func() {
					changed = true
					if n := raise(); n != 1 {
						t.Errorf("%d resumed, want 1", n)
					}
				}
				if f.eng.SweepBudgetPauses(ctx); !changed {
					t.Error("the sweep did not change the pause")
				}
			}},
		{name: "the bot is paused again before the end is told", paused: true,
			run: func(t *testing.T, f *budgetActorFixture, st *pauseStore, raise func() int, _ func() []bool) {
				later, err := f.st.GetBotBudgetPause(ctx, f.bot.ID)
				if err != nil || later == nil {
					t.Fatalf("%+v, %v", later, err)
				}
				later.PausedAt = later.PausedAt.Add(time.Second)
				st.afterEnd = func() {
					st.afterEnd = nil
					if err := f.st.UpsertBotBudgetPause(ctx, *later); err != nil {
						t.Error(err)
					}
					f.eng.showBudgetPause(ctx, f.pod.ID, f.bot.ID, true)
				}
				raise()
			}},
		{name: "the pause ends between the read for an event and the event",
			run: func(t *testing.T, f *budgetActorFixture, st *pauseStore, raise func() int, seen func() []bool) {
				done := make(chan struct{})
				st.afterRead = func() {
					st.afterRead = nil
					go func() {
						defer close(done)
						raise()
					}()
					waitFor(t, func() bool {
						p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID)
						return err == nil && p == nil
					}, "the pause to end")
					// The event of the end is to wait for this one.
					time.Sleep(200 * time.Millisecond)
					if got := seen(); len(got) != 0 {
						t.Errorf("events %v before that of the earlier read", got)
					}
				}
				f.eng.showBudgetPause(ctx, f.pod.ID, f.bot.ID, true)
				<-done
			}},
		{name: "the pause cannot be read for the event",
			run: func(t *testing.T, f *budgetActorFixture, st *pauseStore, raise func() int, seen func() []bool) {
				var fail atomic.Int32
				st.onRead = func(context.Context) error {
					if fail.Add(-1) >= 0 {
						return errBrokenStore
					}
					return nil
				}
				st.afterEnd = func() { fail.Store(3) }
				raise()
				if got := seen(); len(got) != 0 {
					t.Errorf("events %v without a read", got)
				}
				f.eng.SweepBudgetPauses(ctx)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, st, raise := newSpentBudget(t)
			if !tc.fresh {
				if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
					t.Fatal(err)
				}
				f.waitLoopEnd(t)
			}
			ch, stop := f.hub.Subscribe()
			defer stop()
			var events []bool
			seen := func() []bool {
				for {
					select {
					case ev := <-ch:
						if p, ok := ev.Payload.(budgetPauseSSEPayload); ok {
							events = append(events, p.Paused)
						}
					default:
						return events
					}
				}
			}
			tc.run(t, f, st, raise, seen)
			f.waitLoopEnd(t)
			if p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID); err != nil || (p != nil) != tc.paused {
				t.Errorf("the pause: %+v, %v; want one: %v", p, err, tc.paused)
			}
			if got := seen(); len(got) == 0 || got[len(got)-1] != tc.paused {
				t.Errorf("events paused %v, want the last to be %v", got, tc.paused)
			}
		})
	}
}

// pausedBot is a bot that a spent budget has paused; more spends tokens of that budget.
func pausedBot(t *testing.T) (f *budgetActorFixture, st *pauseStore, raise func() int, more func(tokens int64)) {
	t.Helper()
	ctx := context.Background()
	f, st, raise = newSpentBudget(t)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	return f, st, raise, func(tokens int64) {
		if err := f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
			SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID, BotID: f.bot.ID,
			Purpose: model.UsagePurposeTurn, PromptTokens: tokens, Day: "2026-06-10", CreatedAt: f.eng.now(),
		}}); err != nil {
			t.Fatal(err)
		}
	}
}

// lastPauseEvent returns the last event of ch about a pause, or nil.
func lastPauseEvent(ch <-chan model.SSEEvent) (last *budgetPauseSSEPayload) {
	for len(ch) > 0 {
		if p, ok := (<-ch).Payload.(budgetPauseSSEPayload); ok {
			last = &p
		}
	}
	return last
}

// The figures of a pause are told also if their write reports an error, or if the request
// that brought them has ended.
func TestChangedBudgetPauseIsTold(t *testing.T) {
	t.Run("the write reports an error", func(t *testing.T) {
		f, st, _, more := pausedBot(t)
		more(5)
		ch, stop := f.hub.Subscribe()
		defer stop()
		st.replaceReports.Store(1)
		for range 2 {
			f.eng.SweepBudgetPauses(context.Background())
		}
		if p := lastPauseEvent(ch); p == nil || !p.Paused || p.TokensUsed != 1105 {
			t.Errorf("last event %+v, want 1105 tokens used", p)
		}
	})
	t.Run("the request has ended", func(t *testing.T) {
		f, st, _, more := pausedBot(t)
		more(5)
		ch, stop := f.hub.Subscribe()
		defer stop()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st.afterReplace = cancel
		f.eng.SweepBudgetPauses(ctx)
		if p := lastPauseEvent(ch); p == nil || !p.Paused || p.TokensUsed != 1105 {
			t.Errorf("last event %+v, want 1105 tokens used", p)
		}
	})
}

// What a paused bot is said to wait for changes with the reason of its pause.
func TestActivityFollowsTheReasonOfAPause(t *testing.T) {
	ctx := context.Background()
	f, _, _, _ := pausedBot(t)
	p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID)
	if err != nil || p == nil {
		t.Fatalf("%+v, %v", p, err)
	}
	p.PauseReason = model.BudgetPauseReasonInFlight
	if err := f.st.UpsertBotBudgetPause(ctx, *p); err != nil {
		t.Fatal(err)
	}
	f.eng.showBudgetPause(ctx, f.pod.ID, f.bot.ID, true)
	for _, want := range []string{"Paused: waiting for model budget headroom", "Paused: model budget reached"} {
		if s, ok := f.eng.LiveState(f.bot.ID); !ok || s.State != model.BotStatePausedBudget || s.CurrentActivity != want {
			t.Errorf("state %q, %q; want %q", s.State, s.CurrentActivity, want)
		}
		f.eng.SweepBudgetPauses(ctx) // the budget is spent
	}
}

// A bot that is paused again while the end of its last pause is told stays paused: before the
// event of that end, or after it. A bot without events has no loop that would correct it.
func TestEndOfAPauseKeepsTheStateOfTheNext(t *testing.T) {
	ctx := context.Background()
	for _, afterEvent := range []bool{false, true} {
		t.Run(fmt.Sprintf("after the event %v", afterEvent), func(t *testing.T) {
			f, st, raise, _ := pausedBot(t)
			evs, err := f.st.ListBudgetPausedMailbox(ctx, f.bot.ID)
			if err != nil || len(evs) != 1 {
				t.Fatalf("%d parked events, %v", len(evs), err)
			}
			if err := f.st.UpdateMailboxStatus(ctx, evs[0].ID, model.MailboxDone); err != nil {
				t.Fatal(err)
			}
			later, err := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			if err != nil || later == nil {
				t.Fatalf("%+v, %v", later, err)
			}
			later.PausedAt = later.PausedAt.Add(time.Second)
			again := func() {
				if err := f.st.UpsertBotBudgetPause(ctx, *later); err != nil {
					t.Error(err)
				}
				f.eng.showBudgetPause(ctx, f.pod.ID, f.bot.ID, true)
			}
			if afterEvent {
				st.onPending = func() { st.onPending = nil; again() } // the end looks for events after its own
			} else {
				st.afterEnd = again
			}
			if n := raise(); n != 1 {
				t.Errorf("%d resumed, want 1", n)
			}
			f.waitLoopEnd(t)
			if p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID); err != nil || p == nil {
				t.Errorf("the pause: %+v, %v", p, err)
			}
			if b, err := f.st.GetBot(ctx, f.bot.ID); err != nil || b.State != model.BotStatePausedBudget {
				t.Errorf("state %q, %v; want %q", b.State, err, model.BotStatePausedBudget)
			}
		})
	}
}

// The sweep that takes up a bot after an error leaves the state of a bot that runs alone.
func TestSweepKeepsTheStateOfARunningBot(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSpentBudget(t)
	for _, state := range []string{model.BotStateThinking, model.BotStateRunningTool, model.BotStateCompacting, model.BotStateWaitingInput} {
		f.eng.setState(ctx, f.pod.ID, f.bot.ID, state, "busy")
		f.eng.retryLater(f.bot.ID)
		f.eng.SweepBudgetPauses(ctx)
		if b, err := f.st.GetBot(ctx, f.bot.ID); err != nil || b.State != state {
			t.Errorf("state %q, %v; want %q", b.State, err, state)
		}
		if s, _ := f.eng.LiveState(f.bot.ID); s.CurrentActivity != "busy" {
			t.Errorf("%s: activity %q", state, s.CurrentActivity)
		}
	}
}
