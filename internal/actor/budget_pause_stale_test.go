package actor

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Two may resume the same paused bot at once, for example the request that raises its budget
// and the bot's own turn, which looks again after it stored the pause. Both have read the
// pause. The first ends it and forgets how much the bot needs. To the second the need is then
// unknown, so any call in flight is in the way. It must not store its copy of the pause again:
// the bot would stay paused, however much budget is left, until the grant's other calls end.
func TestStaleResumeDoesNotPauseAgain(t *testing.T) {
	ctx := context.Background()
	gate, entered := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	f := setupBudgetActorFixture(t, func(w http.ResponseWriter, _ *http.Request, _ int32) {
		if hits.Add(1) == 1 {
			close(entered)
			<-gate
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\ndata: [DONE]\n\n")
	})
	defer close(gate)
	raise := func(limit int64) {
		if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, limit, model.BudgetPeriodDay); err != nil {
			t.Fatal(err)
		}
	}
	raise(20000)
	ep, err := f.st.GetLLMEndpoint(ctx, f.modelA.EndpointID)
	if err != nil {
		t.Fatal(err)
	}
	ep.MaxConcurrent = 4
	if _, err := f.st.UpdateLLMEndpoint(ctx, ep); err != nil {
		t.Fatal(err)
	}
	f.router.InvalidateEndpoint(ep.ID)
	f.router.SetBudgetWaitTimeout(50 * time.Millisecond)

	bot2, err := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "two", DisplayName: "Two", LLMModelID: f.modelA.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "short"); err != nil {
		t.Fatal(err)
	}
	<-entered // the first bot's call goes on until the test ends
	if _, err := f.eng.SendUserMessage(ctx, bot2.ID, "alice", strings.Repeat("context ", 550)); err != nil {
		t.Fatal(err)
	}
	var stale *model.BotBudgetPause // as the second one read it
	waitUntil(t, 30*time.Second, "the pause", func() bool {
		stale, _ = f.st.GetBotBudgetPause(ctx, bot2.ID)
		return stale != nil
	})
	f.waitTurnEnded(t, bot2.ID)

	raise(60000)
	if n := f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID); n != 1 {
		t.Fatalf("%d resumed, want 1", n)
	}
	f.eng.tryResumeBudgetPausedBot(ctx, *stale, true)
	if p, err := f.st.GetBotBudgetPause(ctx, bot2.ID); err != nil || p != nil {
		t.Errorf("the bot is paused again with a limit of 60000 tokens: %+v, %v", p, err)
	}
}

// While somebody looks at a pause, it ends, the bot is paused again, and the budget is gone.
// That later pause, and what is known of the call that it refused, stay as they are.
func TestStaleResumeLeavesALaterPause(t *testing.T) {
	ctx := context.Background()
	f, st, raise := newSpentBudget(t)
	limit := func(n int64) {
		if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, n, model.BudgetPeriodDay); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	first, err := f.st.GetBotBudgetPause(ctx, f.bot.ID)
	if err != nil || first == nil {
		t.Fatalf("%+v, %v", first, err)
	}
	later := *first
	later.PausedAt = first.PausedAt.Add(time.Second)
	pauseAgain := func() {
		if err := f.st.UpsertBotBudgetPause(ctx, later); err != nil {
			t.Fatal(err)
		}
		f.eng.setInFlightReserveNeeded(later, 777)
	}
	check := func(what string) {
		t.Helper()
		if p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID); err != nil || p == nil || *p != later {
			t.Errorf("%s: the later pause is %+v, %v, want %+v", what, p, err, later)
		}
		if n := f.eng.getInFlightReserveNeeded(later); n != 777 {
			t.Errorf("%s: its call needs %d, want 777", what, n)
		}
	}

	// The budget was raised when it looked, and is lowered again before it ends the pause.
	limit(50000)
	st.onEnd = func() {
		st.onEnd = nil
		limit(first.TokenLimit)
		pauseAgain()
	}
	later.PauseReason = model.BudgetPauseReasonExhausted
	if !f.eng.sawChange(*first) {
		t.Error("did not see that the pause is another one")
	}
	check("an end of the pause")

	// The limit has changed, so it would store the pause that it read with the new one.
	limit(first.TokenLimit + 1)
	if !f.eng.sawChange(*first) {
		t.Error("did not see that the pause is another one")
	}
	check("a change of the pause")

	if n := raise(); n != 1 {
		t.Errorf("%d resumed with a raised budget, want 1", n)
	}
}

func (e *Engine) sawChange(p model.BotBudgetPause) bool {
	resumed, changed := e.resumeBudgetPause(context.Background(), p, false)
	return changed && !resumed
}

// A pause that somebody else has changed since it was read is read and looked at again. The bot
// stays paused without budget, and is resumed at once with it.
func TestResumeLooksAgainAtAChangedPause(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSpentBudget(t)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	for _, budget := range []bool{false, true} {
		read, err := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		if err != nil || read == nil {
			t.Fatalf("%+v, %v", read, err)
		}
		changed := *read
		changed.TokensUsed++
		if ok, err := f.st.ReplaceBotBudgetPause(ctx, *read, changed); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if budget {
			if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay); err != nil {
				t.Fatal(err)
			}
		}
		if resumed := f.eng.tryResumeBudgetPausedBot(ctx, *read, false); resumed != budget {
			t.Errorf("resumed: %v, there is budget: %v", resumed, budget)
		}
		if p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID); err != nil || (p == nil) != budget {
			t.Errorf("there is budget: %v, the pause: %+v, %v", budget, p, err)
		}
	}
}

// The bot is paused again just after its pause has ended. What the later pause needs is not
// forgotten with that of the first.
func TestEndOfAPauseKeepsTheNeedOfTheNext(t *testing.T) {
	ctx := context.Background()
	f, st, raise := newSpentBudget(t)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	first, err := f.st.GetBotBudgetPause(ctx, f.bot.ID)
	if err != nil || first == nil {
		t.Fatalf("%+v, %v", first, err)
	}
	later := *first
	later.PausedAt = first.PausedAt.Add(time.Second)
	st.afterEnd = func() {
		st.afterEnd = nil
		f.eng.setInFlightReserveNeeded(later, 777)
		if err := f.st.UpsertBotBudgetPause(ctx, later); err != nil {
			t.Error(err)
		}
	}
	if n := raise(); n != 1 {
		t.Errorf("%d resumed, want 1", n)
	}
	if n := f.eng.getInFlightReserveNeeded(later); n != 777 {
		t.Errorf("the later pause needs %d, want 777", n)
	}
}

// The store ends a pause but reports an error. The next try finds none, and the bot is woken
// all the same.
func TestResumeAfterAnEndThatReportedAnError(t *testing.T) {
	ctx := context.Background()
	f, st, raise := newSpentBudget(t)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
		t.Fatal(err)
	}
	f.waitLoopEnd(t)
	st.endReports.Store(1)
	if n := raise(); n != 1 {
		t.Errorf("%d resumed, want 1", n)
	}
	waitFor(t, func() bool {
		b, err := f.st.GetBot(ctx, f.bot.ID)
		return err == nil && b.State == model.BotStateSleeping
	}, "the bot to have run and to sleep")
	f.waitLoopEnd(t)
	if evs, err := f.st.ListBotsWithPendingMailbox(ctx); err != nil || len(evs) != 0 {
		t.Errorf("events still queued: %v, %v", evs, err)
	}
}

// Every try to end a pause ends it or finds it ended, but reports an error. No pause is left
// for a sweep to find; the next one takes up the bot all the same.
func TestSweepAfterEndsThatAllReportedAnError(t *testing.T) {
	ctx := context.Background()
	for _, events := range []bool{true, false} {
		t.Run(fmt.Sprintf("parked events %v", events), func(t *testing.T) {
			f, st, raise := newSpentBudget(t)
			if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
				t.Fatal(err)
			}
			f.waitLoopEnd(t)
			calls := int32(1)
			if !events {
				calls = 0
				evs, err := f.st.ListBudgetPausedMailbox(ctx, f.bot.ID)
				if err != nil || len(evs) != 1 {
					t.Fatalf("%d parked events, %v", len(evs), err)
				}
				if err := f.st.UpdateMailboxStatus(ctx, evs[0].ID, model.MailboxDone); err != nil {
					t.Fatal(err)
				}
			}
			ch, stop := f.hub.Subscribe()
			defer stop()
			st.endReports.Store(3)
			if n := raise(); n != 0 {
				t.Errorf("%d resumed, want 0", n)
			}
			if p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID); err != nil || p != nil {
				t.Fatalf("the pause: %+v, %v; want none", p, err)
			}
			f.eng.SweepBudgetPauses(ctx)
			waitFor(t, func() bool {
				b, err := f.st.GetBot(ctx, f.bot.ID)
				return err == nil && b.State == model.BotStateSleeping && f.hits.Load() == calls
			}, "the bot to have run and to sleep")
			f.waitLoopEnd(t)
			f.queued(t, 0, 0, false)
			told := false
			for len(ch) > 0 {
				if p, ok := (<-ch).Payload.(budgetPauseSSEPayload); ok {
					told = !p.Paused
				}
			}
			if !told {
				t.Error("no event tells of the end")
			}
		})
	}
}
