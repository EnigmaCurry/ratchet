package actor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// A bot is refused because another one's call holds the budget. That call ends before the pause
// is stored, so its end wakes nobody: the bot looks once more itself, and does not wait for
// the next sweep. It stays paused if there is no budget for it. No sweep runs here.
func TestPauseSeesACallThatEndedBeforeIt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ends     bool // the other call does, before the pause is stored
		used     int  // the tokens of that call; the limit is 300
		switched bool // the pause was one of another model, and the call ends while it is moved
		calls    int32
		reason   string // of the pause that stays
	}{
		{name: "budget left", ends: true, used: 70, calls: 2},
		{name: "budget used up", ends: true, used: 500, calls: 1, reason: model.BudgetPauseReasonExhausted},
		{name: "the call goes on", calls: 1, reason: model.BudgetPauseReasonInFlight},
		{name: "another model, budget left", ends: true, used: 70, switched: true, calls: 2},
		{name: "another model, budget used up", ends: true, used: 500, switched: true, calls: 1, reason: model.BudgetPauseReasonExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":0}}\n\ndata: [DONE]\n\n", tc.used)
			})
			st := &pauseStore{SQLiteStore: f.st}
			eng := NewEngine(f.eng.deps)
			eng.deps.Store = st
			eng.SetClock(f.eng.now)
			f.router.SetBudgetReleasedHandler(nil) // the engine of the fixture does not sweep
			f.router.SetBudgetWaitTimeout(50 * time.Millisecond)
			if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 300, model.BudgetPeriodDay); err != nil {
				t.Fatal(err)
			}
			bot2, err := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "two", DisplayName: "Two", LLMModelID: f.modelA.ID})
			if err != nil {
				t.Fatal(err)
			}
			target, err := f.router.ResolveBotModel(ctx, f.pod, bot2, "chat")
			if err != nil {
				t.Fatal(err)
			}
			ended := false
			end := func() {
				if ended {
					return
				}
				ended = true
				close(gate)
				waitUntil(t, 30*time.Second, "the other call to have ended", func() bool {
					var gbe *model.GrantBudgetExceededError
					err := f.router.CheckBudgetHeadroom(ctx, f.grantee.ID, bot2.ID, target, 0, true)
					return !errors.As(err, &gbe) || gbe.PauseReason != model.BudgetPauseReasonInFlight
				})
			}
			defer end()
			if _, err := eng.SendUserMessage(ctx, f.bot.ID, "alice", "hi"); err != nil {
				t.Fatal(err)
			}
			<-entered

			if tc.switched {
				p := model.BotBudgetPause{BotID: bot2.ID, PodID: f.pod.ID, SpenderID: f.grantee.ID, LLMModelID: f.modelB.ID,
					Purpose: "chat", PauseReason: model.BudgetPauseReasonExhausted, BudgetPeriod: model.BudgetPeriodDay, TokenLimit: 1, PausedAt: eng.now()}
				if err := f.st.UpsertBotBudgetPause(ctx, p); err != nil {
					t.Fatal(err)
				}
				if _, err := f.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot2.ID, PodID: f.pod.ID, EventType: model.EventUserMessage,
					Payload: []byte(`{"content":"hello"}`), Status: model.MailboxPausedBudget, CreatedAt: eng.now()}); err != nil {
					t.Fatal(err)
				}
				st.onReplace = end
				eng.ResumeBudgetPausedForBot(ctx, bot2.ID)
			} else {
				st.onUpsert = func() error {
					if tc.ends {
						end()
					}
					return nil
				}
				if _, err := eng.SendUserMessage(ctx, bot2.ID, "alice", "hello"); err != nil {
					t.Fatal(err)
				}
			}
			f.eng = eng
			waitUntil(t, 5*time.Second, "what is to become of the bot", func() bool {
				p, err := f.st.GetBotBudgetPause(ctx, bot2.ID)
				if err != nil || hits.Load() < tc.calls {
					return false
				}
				return tc.reason == "" && p == nil || p != nil && p.PauseReason == tc.reason
			})
			f.waitTurnEnded(t, bot2.ID)
			if n := hits.Load(); n != tc.calls {
				t.Errorf("%d calls, want %d", n, tc.calls)
			}
			if p, err := f.st.GetBotBudgetPause(ctx, bot2.ID); err != nil || (p != nil) != (tc.reason != "") {
				t.Errorf("the pause: %+v, %v; want %q", p, err, tc.reason)
			}
		})
	}
}
