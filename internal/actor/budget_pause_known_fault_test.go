package actor

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestKnownFault_StaleResumePausesAgain shows a KNOWN FAULT of the product and fails until that
// is fixed, so it only runs with RATCHET_KNOWN_FAULTS=1.
//
// Two may resume the same paused bot at once, for example the request that raises its budget
// and the bot's own turn, which looks again after it stored the pause. Both have read the
// pause. The first ends it and forgets how much the bot needs. To the second the need is then
// unknown, so any call in flight is in the way, and it stores its copy of the pause again:
// the bot stays paused, however much budget is left, until the grant's other calls end.
func TestKnownFault_StaleResumePausesAgain(t *testing.T) {
	if os.Getenv("RATCHET_KNOWN_FAULTS") == "" {
		t.Skip("a known fault of tryResumeBudgetPausedBot: set RATCHET_KNOWN_FAULTS=1 to see it")
	}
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
