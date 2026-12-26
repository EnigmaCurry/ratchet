package actor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestR3_LargePromptInFlightPauseFlapsWithSweeper verifies R3-F1:
// When Bot 2's prompt + MaxTokens exceeds remaining headroom (limit - reserved),
// while target.MaxTokens alone (256) still fits in limit - reserved,
// CheckBudgetHeadroom uses Bot 2's remembered ReserveNeeded so SweepBudgetPauses
// produces 0 flaps and 0 duplicate notices while Bot 1 streams, and Bot 2
// resumes automatically once Bot 1 finishes.
func TestR3_LargePromptInFlightPauseFlapsWithSweeper(t *testing.T) {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstHit atomic.Bool
	var hits atomic.Int32

	f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
		n := hits.Add(1)
		if firstHit.CompareAndSwap(false, true) {
			close(firstEntered)
			<-streamGate
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	var closeOnce sync.Once
	closeGate := func() { closeOnce.Do(func() { close(streamGate) }) }
	defer closeGate()

	// Model A has MaxTokens=256. Ratchet's system prompt + tools estimate ~12-13k
	// tokens -> Bot 1 reserves ~13k, Bot 2 needs ~14k (27k > 20k) while
	// 13k + 256 <= 20k.
	if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 20000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	f.router.SetBudgetWaitTimeout(120 * time.Millisecond)

	bot2, err := f.st.CreateBot(ctx, model.Bot{
		PodID:       f.pod.ID,
		Name:        "bot-large-prompt",
		DisplayName: "Bot Large Prompt",
		LLMModelID:  f.modelA.ID,
	})
	if err != nil {
		t.Fatalf("CreateBot bot2: %v", err)
	}

	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "short"); err != nil {
		t.Fatalf("SendUserMessage bot1: %v", err)
	}
	<-firstEntered

	bigPrompt := strings.Repeat("context ", 550)
	if _, err := f.eng.SendUserMessage(ctx, bot2.ID, "alice", bigPrompt); err != nil {
		t.Fatalf("SendUserMessage bot2: %v", err)
	}
	waitUntil(t, 3*time.Second, "bot2 paused in_flight", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
		return p != nil && p.PauseReason == model.BudgetPauseReasonInFlight
	})

	countNotices := func() int {
		msgs, _ := f.st.ListMessages(ctx, bot2.ID, 0, 100)
		n := 0
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice {
				n++
			}
		}
		return n
	}

	flaps := 0
	for sweep := 1; sweep <= 3; sweep++ {
		if n := f.eng.SweepBudgetPauses(ctx); n > 0 {
			flaps += n
		}
	}

	notices := countNotices()
	hitsDuring := hits.Load()
	if flaps != 0 || notices != 1 {
		closeGate()
		t.Fatalf("large-prompt in_flight sweep flapped: flaps=%d notices=%d upstream_hits_during=%d", flaps, notices, hitsDuring)
	}

	// Release Bot 1; scoped release hook resumes Bot 2 automatically.
	closeGate()
	waitUntil(t, 3*time.Second, "bot2 completes after bot1 settles", func() bool {
		return hits.Load() == 2
	})
}

// TestR3_RestartInFlightPauseStaysHeldWhileReservedAndNoDuplicateNotice tests
// the daemon-restart path with realistic sizes (limit=20,000, Bot 1 holding
// ~13k reserve, Bot 2's in-memory inFlightReserveNeeded and budgetPauseNoticed
// cleared as after restart):
//  1. Sweeps keep Bot 2 paused while reserved > 0 (0 flaps, 1 notice total).
//  2. Even if Bot 2 is manually woken while Bot 1 still holds headroom and
//     re-pauses with the same in_flight reason, zero duplicate notice is added.
//  3. Once Bot 1 settles, Bot 2 resumes automatically and completes.
func TestR3_RestartInFlightPauseStaysHeldWhileReservedAndNoDuplicateNotice(t *testing.T) {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstHit atomic.Bool
	var hits atomic.Int32

	f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
		n := hits.Add(1)
		if firstHit.CompareAndSwap(false, true) {
			close(firstEntered)
			<-streamGate
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	var closeOnce sync.Once
	closeGate := func() { closeOnce.Do(func() { close(streamGate) }) }
	defer closeGate()

	if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 20000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	f.router.SetBudgetWaitTimeout(120 * time.Millisecond)

	bot2, err := f.st.CreateBot(ctx, model.Bot{
		PodID:       f.pod.ID,
		Name:        "bot-restart-inflight",
		DisplayName: "Bot Restart InFlight",
		LLMModelID:  f.modelA.ID,
	})
	if err != nil {
		t.Fatalf("CreateBot bot2: %v", err)
	}

	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "short"); err != nil {
		t.Fatalf("SendUserMessage bot1: %v", err)
	}
	<-firstEntered

	bigPrompt := strings.Repeat("context ", 550)
	if _, err := f.eng.SendUserMessage(ctx, bot2.ID, "alice", bigPrompt); err != nil {
		t.Fatalf("SendUserMessage bot2: %v", err)
	}
	waitUntil(t, 3*time.Second, "bot2 paused in_flight", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
		return p != nil && p.PauseReason == model.BudgetPauseReasonInFlight
	})

	// Simulate daemon restart: wipe all in-memory reserve-need and notice-dedup maps!
	f.eng.clearBudgetPauseRuntimeState(bot2.ID)

	// Periodic sweeps MUST keep Bot 2 paused while reserved > 0 (requireZeroReserved=true).
	for sweep := 1; sweep <= 3; sweep++ {
		if resumed := f.eng.SweepBudgetPauses(ctx); resumed != 0 {
			closeGate()
			t.Fatalf("restart path sweep %d resumed bot2 while Bot 1 still held reserve (resumed=%d)", sweep, resumed)
		}
	}

	// Even if Bot 2's pause row is cleared externally and Bot 2 wakes + re-pauses
	// on the same in_flight episode after restart, no duplicate notice may be posted.
	_ = f.st.DeleteBotBudgetPause(ctx, bot2.ID)
	_, _ = f.st.ResumeBudgetPausedMailbox(ctx, bot2.ID)
	f.eng.wake(bot2.ID)
	waitUntil(t, 3*time.Second, "bot2 re-paused after forced wake", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
		return p != nil && p.PauseReason == model.BudgetPauseReasonInFlight
	})

	msgs, _ := f.st.ListMessages(ctx, bot2.ID, 0, 100)
	notices := 0
	for _, m := range msgs {
		if m.EventType == model.EventErrorNotice {
			notices++
		}
	}
	if notices != 1 {
		closeGate()
		t.Fatalf("expected exactly 1 notice across restart + forced re-pause episode, got %d", notices)
	}

	// Release Bot 1 -> Bot 2 resumes automatically via scoped release hook and finishes!
	closeGate()
	waitUntil(t, 3*time.Second, "bot2 completes after bot1 settles", func() bool {
		return hits.Load() == 2
	})
}

// TestR3_ExhaustedToInFlightToResumedAndMaxHoldActorUX verifies that when a
// budgeted call hits maxCallHold, Bot 1 fails cleanly with a sanitized error
// notice (no retry loop), releases headroom, and wakes Bot 2 via releaseHook.
func TestR3_ExhaustedToInFlightToResumedAndMaxHoldActorUX(t *testing.T) {
	// The hold runs from when bot1's call begins. If the machine is so busy that it ends
	// before bot2 has paused, there was nothing to see: again with a longer one.
	for hold := 250 * time.Millisecond; !pausedThenReleasedByMaxHold(t, hold); hold *= 4 {
		if hold > 10*time.Second {
			t.Fatalf("bot2 did not pause within %v", hold)
		}
	}
}

// pausedThenReleasedByMaxHold reports whether bot2 was seen to pause while bot1's call held
// the budget.
func pausedThenReleasedByMaxHold(t *testing.T, hold time.Duration) bool {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstHit atomic.Bool
	var hits atomic.Int32

	f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
		n := hits.Add(1)
		if firstHit.CompareAndSwap(false, true) {
			close(firstEntered)
			<-streamGate
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"resumed-ok-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	var closeOnce sync.Once
	closeGate := func() { closeOnce.Do(func() { close(streamGate) }) }
	defer closeGate()

	_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 300, model.BudgetPeriodDay)
	f.router.SetBudgetWaitTimeout(80 * time.Millisecond)
	f.router.SetBudgetMaxCallDuration(hold)

	bot2, _ := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "bot-b", DisplayName: "Bot B", LLMModelID: f.modelA.ID})

	_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hang please")
	<-firstEntered

	_, _ = f.eng.SendUserMessage(ctx, bot2.ID, "alice", "follow up")
	bot1Failed := func() bool {
		b, _ := f.st.GetBot(ctx, f.bot.ID)
		msgs, _ := f.st.ListMessages(ctx, f.bot.ID, 0, 50)
		hasErr := false
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice && strings.Contains(m.Content, "LLM request failed") {
				hasErr = true
			}
		}
		return b.State == model.BotStateSleeping && hasErr
	}
	paused := false
	waitUntil(t, hold+30*time.Second, "bot2 paused in_flight, or bot1's end", func() bool {
		over := bot1Failed() // looked at first: a pause seen after it began before it
		p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
		paused = p != nil && p.PauseReason == model.BudgetPauseReasonInFlight
		return paused || over
	})
	if !paused {
		return false
	}
	// The end of a call wakes only a bot whose pause is stored by then; one that pauses just
	// after it looks itself. That wake is what is tested here, so bot1's call must still hold
	// the budget now.
	f.waitTurnEnded(t, bot2.ID)
	target, err := f.router.ResolveBotModel(ctx, f.pod, bot2, "chat")
	if err == nil {
		err = f.router.CheckBudgetHeadroom(ctx, f.grantee.ID, bot2.ID, target, 0, true)
	}
	var held *model.GrantBudgetExceededError
	if err != nil && !errors.As(err, &held) {
		t.Fatal(err)
	}
	if held == nil || held.PauseReason != model.BudgetPauseReasonInFlight { // the call is over
		return false
	}

	waitUntil(t, hold+30*time.Second, "bot1 fails cleanly after maxCallHold", bot1Failed)

	waitUntil(t, 10*time.Second, "bot2 leaves in_flight after bot1 maxCallHold, before the next sweep", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
		return p == nil || p.PauseReason == model.BudgetPauseReasonExhausted
	})
	closeGate()
	return true
}
