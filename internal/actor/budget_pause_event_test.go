package actor

import (
	"context"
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
