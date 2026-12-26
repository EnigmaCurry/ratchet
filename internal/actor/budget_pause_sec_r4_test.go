package actor

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func countBotErrorNotices(t *testing.T, st model.Store, botID string) (int, []string) {
	t.Helper()
	msgs, err := st.ListMessages(context.Background(), botID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages(%s): %v", botID, err)
	}
	var out []string
	for _, m := range msgs {
		if m.EventType == model.EventErrorNotice {
			out = append(out, m.Content)
		}
	}
	return len(out), out
}

func TestR4_NoticeDedupAndModelSwitchProbes(t *testing.T) {
	t.Run("model_switch_to_exhausted_modelB_updates_pause_model_id_and_resumes_on_modelB_raise", func(t *testing.T) {
		ctx := context.Background()
		var hits atomic.Int32
		f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
			n := hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		})

		if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelB.ID, f.grantee.ID, 2000, model.BudgetPeriodMonth); err != nil {
			t.Fatalf("UpdateLLMGrantBudget B: %v", err)
		}

		now := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
		if err := f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
			{
				SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
				BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
				Day: "2026-06-10", CreatedAt: now,
			},
			{
				SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelB.ID,
				BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 1500, CompletionTokens: 700,
				Day: "2026-06-10", CreatedAt: now,
			},
		}); err != nil {
			t.Fatalf("InsertLLMUsageBatch: %v", err)
		}

		if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "hello A"); err != nil {
			t.Fatalf("SendUserMessage: %v", err)
		}
		waitUntil(t, 3*time.Second, "bot paused on model A", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil && p.LLMModelID == f.modelA.ID
		})
		// Seed a stale Model A inFlightReserveNeeded to prove model switch clears it.
		f.eng.setInFlightReserveNeeded(model.BotBudgetPause{BotID: f.bot.ID, PausedAt: f.eng.now()}, 14000)

		b, err := f.st.GetBot(ctx, f.bot.ID)
		if err != nil {
			t.Fatalf("GetBot: %v", err)
		}
		b.LLMModelID = f.modelB.ID
		if _, err := f.st.UpdateBot(ctx, b); err != nil {
			t.Fatalf("UpdateBot: %v", err)
		}
		if resumed := f.eng.ResumeBudgetPausedForBot(ctx, f.bot.ID); resumed != 0 {
			t.Fatalf("expected resumed=0 because model B is exhausted, got %d", resumed)
		}

		p, err := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		if err != nil || p == nil {
			t.Fatalf("GetBotBudgetPause after switch = (%+v, %v)", p, err)
		}
		if p.LLMModelID != f.modelB.ID {
			t.Fatalf("bot_budget_pauses.llm_model_id = %q, want modelB=%q", p.LLMModelID, f.modelB.ID)
		}
		if p.BudgetPeriod != model.BudgetPeriodMonth || p.TokenLimit != 2000 || p.TokensUsed != 2200 {
			t.Fatalf("pause metadata not updated for model B: %+v", p)
		}
		if need := f.eng.getInFlightReserveNeeded(model.BotBudgetPause{BotID: f.bot.ID, PausedAt: f.eng.now()}); need != 0 {
			t.Fatalf("inFlightReserveNeeded not cleared on model switch: got %d, want 0", need)
		}

		if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelB.ID, f.grantee.ID, 50000, model.BudgetPeriodMonth); err != nil {
			t.Fatalf("raise Model B budget: %v", err)
		}
		if resumed := f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelB.ID); resumed != 1 {
			t.Fatalf("ResumeBudgetPausedForGrant(grantee, modelB) = %d, want 1", resumed)
		}
		waitUntil(t, 3*time.Second, "bot completes on model B after raise", func() bool {
			return hits.Load() == 1
		})
	})

	t.Run("notice_dedup_different_model_at_reserve_must_not_hide_modelB_notice", func(t *testing.T) {
		ctx := context.Background()
		f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		})

		if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelB.ID, f.grantee.ID, 5000, model.BudgetPeriodMonth); err != nil {
			t.Fatalf("UpdateLLMGrantBudget B: %v", err)
		}

		now := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
		_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
			SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
			BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
			Day: "2026-06-10", CreatedAt: now,
		}})

		if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 1"); err != nil {
			t.Fatalf("SendUserMessage: %v", err)
		}
		waitUntil(t, 3*time.Second, "bot paused on model A with notice", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			if p == nil || p.LLMModelID != f.modelA.ID {
				return false
			}
			n, _ := countBotErrorNotices(t, f.st, f.bot.ID)
			return n == 1
		})

		_ = f.st.DeleteBotBudgetPause(ctx, f.bot.ID)
		pod, _ := f.st.GetPod(ctx, f.pod.ID)
		b, _ := f.st.GetBot(ctx, f.bot.ID)
		b.LLMModelID = f.modelB.ID
		_, _ = f.st.UpdateBot(ctx, b)
		b, _ = f.st.GetBot(ctx, f.bot.ID)

		modelBErr := &model.GrantBudgetExceededError{
			BotID:        b.ID,
			ModelRowID:   f.modelB.ID,
			ModelLabel:   "Shared Secret Name B",
			BudgetPeriod: model.BudgetPeriodMonth,
			TokenLimit:   5000,
			TokensUsed:   5500,
			ResetAt:      time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
			PauseReason:  model.BudgetPauseReasonExhausted,
			Reason:       "5500 / 5000 tokens used this month (resets 2026-07-01 00:00 UTC)",
		}
		ev := &model.MailboxEvent{ID: "ev-999", BotID: b.ID, PodID: pod.ID, EventType: model.EventUserMessage}
		f.eng.pauseBotForBudget(ctx, pod, b, ev, nil, false, "chat", turnEventContext{}, modelBErr)

		n2, contents := countBotErrorNotices(t, f.st, f.bot.ID)
		if n2 != 2 {
			t.Fatalf("switching to different exhausted Model B hid its pause notice: got %d notices (want 2); notices=%q", n2, contents)
		}

		// Same episode re-pause on Model B (both with existingPause and after deleting pause row) MUST NOT add a 3rd notice.
		f.eng.pauseBotForBudget(ctx, pod, b, ev, nil, false, "chat", turnEventContext{}, modelBErr)
		_ = f.st.DeleteBotBudgetPause(ctx, f.bot.ID)
		f.eng.pauseBotForBudget(ctx, pod, b, ev, nil, false, "chat", turnEventContext{}, modelBErr)
		// Cold post-restart (!seen) with exact same notice body MUST ALSO suppress duplicate.
		f.eng.clearBudgetPauseNoticeEpisode(b.ID)
		_ = f.st.DeleteBotBudgetPause(ctx, f.bot.ID)
		f.eng.pauseBotForBudget(ctx, pod, b, ev, nil, false, "chat", turnEventContext{}, modelBErr)
		if n3, _ := countBotErrorNotices(t, f.st, f.bot.ID); n3 != 2 {
			t.Fatalf("duplicate notice posted inside same Model B pause episode: got %d, want 2", n3)
		}
	})

	t.Run("notice_dedup_new_episode_after_revoke_and_regrant_must_not_hide_notice", func(t *testing.T) {
		ctx := context.Background()
		f := setupBudgetActorFixture(t, nil)

		now := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
		_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
			SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
			BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
			Day: "2026-06-10", CreatedAt: now,
		}})

		if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 1"); err != nil {
			t.Fatalf("SendUserMessage 1: %v", err)
		}
		waitUntil(t, 3*time.Second, "bot paused turn 1", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})

		if err := f.st.RevokeLLMModelGrant(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
		waitUntil(t, 2*time.Second, "pause cleared on revoke", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p == nil
		})
		_, _ = f.st.ResumeBudgetPausedMailbox(ctx, f.bot.ID)
		for {
			ev, err := f.st.ClaimNextMailbox(ctx, f.bot.ID)
			if err != nil || ev == nil {
				break
			}
			_ = f.st.UpdateMailboxStatus(ctx, ev.ID, model.MailboxDone)
		}

		if _, err := f.st.GrantLLMModel(ctx, f.grantee.ID, f.owner.ID, f.modelA.ID); err != nil {
			t.Fatalf("Re-grant: %v", err)
		}
		if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 1000, model.BudgetPeriodDay); err != nil {
			t.Fatalf("UpdateLLMGrantBudget: %v", err)
		}
		if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "brand new turn 2"); err != nil {
			t.Fatalf("SendUserMessage 2: %v", err)
		}
		waitUntil(t, 3*time.Second, "bot paused turn 2", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})

		n, contents := countBotErrorNotices(t, f.st, f.bot.ID)
		if n != 2 {
			t.Fatalf("new pause episode after revoke+regrant hid its notice: got %d (want 2); notices=%q", n, contents)
		}
	})

	t.Run("notice_dedup_new_episode_after_stop_and_after_upstream_error", func(t *testing.T) {
		ctx := context.Background()
		var mode atomic.Int32 // 1 = block until stop, 2 = return HTTP 500
		entered := make(chan struct{}, 2)
		stopGate := make(chan struct{})
		var stopOnce sync.Once
		releaseStop := func() { stopOnce.Do(func() { close(stopGate) }) }
		defer releaseStop()

		f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
			switch mode.Load() {
			case 1:
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-stopGate:
				case <-r.Context().Done():
				}
			case 2:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"upstream boom"}}`))
			default:
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}
		})

		now := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
		_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
			SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
			BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
			Day: "2026-06-10", CreatedAt: now,
		}})

		// Episode 1: paused on exhausted model A -> 1 budget notice.
		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "ep1")
		waitUntil(t, 3*time.Second, "ep1 paused", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})

		// Raise budget, resume into a blocked call, and click Stop (finishTurnEvents(MailboxDone)).
		mode.Store(1)
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay)
		f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
		<-entered
		f.eng.StopBot(f.bot.ID)
		waitUntil(t, 3*time.Second, "bot sleeping after Stop", func() bool {
			b, _ := f.st.GetBot(ctx, f.bot.ID)
			return b.State == model.BotStateSleeping
		})

		// Lower budget back below settled spend and start Episode 2 -> MUST post a 2nd budget notice!
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 1000, model.BudgetPeriodDay)
		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "ep2 after stop")
		waitUntil(t, 3*time.Second, "ep2 paused after stop", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})
		countBudgetNotices := func() int {
			_, list := countBotErrorNotices(t, f.st, f.bot.ID)
			n := 0
			for _, s := range list {
				if strings.Contains(s, "Model budget exhausted") {
					n++
				}
			}
			return n
		}
		if got := countBudgetNotices(); got != 2 {
			t.Fatalf("expected 2 budget notices after Stop ended episode 1, got %d", got)
		}

		// Now raise budget, resume into an upstream HTTP 500 error (finishTurnEvents(MailboxFailed)).
		mode.Store(2)
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay)
		f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
		waitUntil(t, 3*time.Second, "bot sleeping after upstream 500", func() bool {
			b, _ := f.st.GetBot(ctx, f.bot.ID)
			_, list := countBotErrorNotices(t, f.st, f.bot.ID)
			for _, s := range list {
				if strings.Contains(s, "LLM request failed") && b.State == model.BotStateSleeping {
					return true
				}
			}
			return false
		})

		// Lower budget back below settled spend and start Episode 3 -> MUST post a 3rd budget notice!
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 1000, model.BudgetPeriodDay)
		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "ep3 after 500")
		waitUntil(t, 3*time.Second, "ep3 paused after 500", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})
		if got := countBudgetNotices(); got != 3 {
			t.Fatalf("expected 3 budget notices after upstream 500 ended episode 2, got %d", got)
		}
	})

	t.Run("notice_dedup_new_episode_after_successful_step_and_exhausted_after_in_flight", func(t *testing.T) {
		ctx := context.Background()
		var hits atomic.Int32
		f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
			n := hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":600,\"completion_tokens\":500}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		})

		now := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
		_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
			SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
			BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
			Day: "2026-06-10", CreatedAt: now,
		}})
		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "ep1")
		waitUntil(t, 3*time.Second, "ep1 paused", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 2000, model.BudgetPeriodDay)
		f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
		waitUntil(t, 3*time.Second, "ep1 succeeded", func() bool {
			return hits.Load() == 1
		})
		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "ep2")
		waitUntil(t, 3*time.Second, "ep2 paused", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})
		if n, _ := countBotErrorNotices(t, f.st, f.bot.ID); n != 2 {
			t.Fatalf("expected 2 notices after successful step + new exhaustion episode, got %d", n)
		}

		bot2, _ := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "bot-if-ex", DisplayName: "Bot IF->EX", LLMModelID: f.modelA.ID})
		pod, _ := f.st.GetPod(ctx, f.pod.ID)
		ev := &model.MailboxEvent{ID: "ev-1001", BotID: bot2.ID, PodID: pod.ID, EventType: model.EventUserMessage}
		f.eng.pauseBotForBudget(ctx, pod, bot2, ev, nil, false, "chat", turnEventContext{budgetChanges: f.eng.budgetChanges.Load()}, &model.GrantBudgetExceededError{
			BotID: bot2.ID, ModelRowID: f.modelA.ID, BudgetPeriod: model.BudgetPeriodDay,
			TokenLimit: 2000, TokensUsed: 1000, ResetAt: now.Add(time.Hour),
			PauseReason: model.BudgetPauseReasonInFlight, ReserveNeeded: 1500,
			Reason: "in-flight calls are holding remaining budget headroom",
		})
		// No call runs here and the budget is used up, so the pause is one for that by now. Put
		// it back as it is while other calls still run.
		held, err := f.st.GetBotBudgetPause(ctx, bot2.ID)
		if err != nil || held == nil || held.PauseReason != model.BudgetPauseReasonExhausted {
			t.Fatalf("a pause for calls that have ended: %+v, %v", held, err)
		}
		held.PauseReason = model.BudgetPauseReasonInFlight
		if err := f.st.UpsertBotBudgetPause(ctx, *held); err != nil {
			t.Fatal(err)
		}
		f.eng.pauseBotForBudget(ctx, pod, bot2, ev, nil, false, "chat", turnEventContext{budgetChanges: f.eng.budgetChanges.Load()}, &model.GrantBudgetExceededError{
			BotID: bot2.ID, ModelRowID: f.modelA.ID, BudgetPeriod: model.BudgetPeriodDay,
			TokenLimit: 2000, TokensUsed: 2200, ResetAt: now.Add(time.Hour),
			PauseReason: model.BudgetPauseReasonExhausted,
			Reason:      "2200 / 2000 tokens used this day",
		})
		if nIFEX, msgsIFEX := countBotErrorNotices(t, f.st, bot2.ID); nIFEX != 2 {
			t.Fatalf("expected 2 notices for in_flight -> exhausted in pauseBotForBudget, got %d (%q)", nIFEX, msgsIFEX)
		}
	})
}

func TestR4_RealisticSizesRaiseMidPauseScopedSweepAndMaps(t *testing.T) {
	t.Run("raise_mid_pause_wakes_large_prompt_bot_while_bot1_still_streams", func(t *testing.T) {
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

		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 20000, model.BudgetPeriodDay)
		if ep, err := f.st.GetLLMEndpoint(ctx, f.modelA.EndpointID); err == nil {
			ep.MaxConcurrent = 4
			_, _ = f.st.UpdateLLMEndpoint(ctx, ep)
			f.router.InvalidateEndpoint(ep.ID)
		}
		f.router.SetBudgetWaitTimeout(120 * time.Millisecond)

		bot2, _ := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "bot-raise-mid", DisplayName: "Bot Raise Mid", LLMModelID: f.modelA.ID})
		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "short")
		<-firstEntered
		_, _ = f.eng.SendUserMessage(ctx, bot2.ID, "alice", strings.Repeat("context ", 550))
		waitUntil(t, 3*time.Second, "bot2 paused in_flight", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
			return p != nil && p.PauseReason == model.BudgetPauseReasonInFlight
		})
		// Its turn stores the pause before it ends, and until then can resume the bot itself.
		f.waitTurnEnded(t, bot2.ID)

		if need := f.eng.getInFlightReserveNeeded(model.BotBudgetPause{BotID: bot2.ID, PausedAt: f.eng.now()}); need <= 256 {
			t.Fatalf("expected large ReserveNeeded > 256, got %d", need)
		}

		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 60000, model.BudgetPeriodDay)
		if resumed := f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID); resumed != 1 {
			t.Fatalf("ResumeBudgetPausedForGrant after raise to 60k = %d, want 1", resumed)
		}
		waitUntil(t, 3*time.Second, "bot2 completes while bot1 still streaming", func() bool {
			return hits.Load() == 2
		})
		if need := f.eng.getInFlightReserveNeeded(model.BotBudgetPause{BotID: bot2.ID, PausedAt: f.eng.now()}); need != 0 {
			t.Fatalf("expected inFlightReserveNeeded cleared on resume, got %d", need)
		}
		closeGate()
	})

	t.Run("scoped_sweep_cross_purpose_and_256_key_fallback_and_deleted_bot_map_cleanup", func(t *testing.T) {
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
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		})
		var closeOnce sync.Once
		closeGate := func() { closeOnce.Do(func() { close(streamGate) }) }
		defer closeGate()

		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 20000, model.BudgetPeriodDay)
		f.router.SetBudgetWaitTimeout(100 * time.Millisecond)

		bot2, _ := f.st.CreateBot(ctx, model.Bot{
			PodID: f.pod.ID, Name: "bot-vision-paused", DisplayName: "Bot Vision",
			LLMModelID: f.modelA.ID, VisionLLMModelID: f.modelA.ID,
		})

		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "chat holding modelA")
		<-firstEntered

		now := f.eng.now()
		_ = f.st.UpsertBotBudgetPause(ctx, model.BotBudgetPause{
			BotID: bot2.ID, PodID: f.pod.ID, SpenderID: f.grantee.ID, LLMModelID: f.modelA.ID,
			Purpose: "vision", PauseReason: model.BudgetPauseReasonInFlight,
			BudgetPeriod: model.BudgetPeriodDay, TokenLimit: 20000, TokensUsed: 0,
			ResetAt: now.Add(time.Hour), PausedAt: now,
		})
		_, _ = f.st.EnqueueMailbox(ctx, model.MailboxEvent{
			BotID: bot2.ID, PodID: f.pod.ID, EventType: model.EventUserMessage,
			Status: model.MailboxPausedBudget, CreatedAt: now,
		})

		closeGate()
		waitUntil(t, 3*time.Second, "vision-paused bot2 resumed by chat release on modelA", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
			return p == nil
		})

		bot3, _ := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "bot-256", DisplayName: "Bot 256", LLMModelID: f.modelA.ID})
		_ = f.st.UpsertBotBudgetPause(ctx, model.BotBudgetPause{
			BotID: bot3.ID, PodID: f.pod.ID, SpenderID: f.grantee.ID, LLMModelID: f.modelA.ID,
			Purpose: "chat", PauseReason: model.BudgetPauseReasonInFlight,
			BudgetPeriod: model.BudgetPeriodDay, TokenLimit: 20000, TokensUsed: 0,
			ResetAt: now.Add(time.Hour), PausedAt: now,
		})
		f.eng.budgetPauseMu.Lock()
		f.eng.budgetReleaseAll = false
		clear(f.eng.budgetReleasePending)
		for i := 0; i < maxScopedBudgetReleaseKeys; i++ {
			f.eng.budgetReleasePending[budgetReleaseKey{
				spenderUserID: fmt.Sprintf("u-other-%d", i),
				modelRowID:    fmt.Sprintf("m-other-%d", i),
			}] = struct{}{}
		}
		f.eng.budgetPauseMu.Unlock()
		// One more distinct key overflows maxScopedBudgetReleaseKeys -> budgetReleaseAll=true.
		f.eng.enqueueBudgetReleaseSweep("u-other-overflow", "m-other-overflow")
		waitUntil(t, 3*time.Second, ">256 key fallback resumes bot3", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, bot3.ID)
			return p == nil
		})

		f.eng.setInFlightReserveNeeded(model.BotBudgetPause{BotID: bot3.ID, PausedAt: f.eng.now()}, 12345)
		f.eng.budgetPauseMu.Lock()
		f.eng.budgetPauseNoticed[bot3.ID] = budgetPauseNoticeKey{modelID: f.modelA.ID, pauseReason: model.BudgetPauseReasonInFlight}
		f.eng.budgetPauseMu.Unlock()
		rel := f.eng.EndBot(bot3.ID)
		rel()
		f.eng.budgetPauseMu.Lock()
		_, hasNeed := f.eng.inFlightReserveNeeded[bot3.ID]
		_, hasNoticed := f.eng.budgetPauseNoticed[bot3.ID]
		f.eng.budgetPauseMu.Unlock()
		if hasNeed || hasNoticed {
			t.Fatalf("EndBot leaked map entries: hasNeed=%v hasNoticed=%v", hasNeed, hasNoticed)
		}

		// Deleted-bot sweep cleanup (bot deleted directly without EndBot).
		bot4, _ := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "bot-del-direct", DisplayName: "Bot Del Direct", LLMModelID: f.modelA.ID})
		f.eng.setInFlightReserveNeeded(model.BotBudgetPause{BotID: bot4.ID, PausedAt: f.eng.now()}, 9999)
		f.eng.budgetPauseMu.Lock()
		f.eng.budgetPauseNoticed[bot4.ID] = budgetPauseNoticeKey{modelID: f.modelA.ID, pauseReason: model.BudgetPauseReasonInFlight}
		f.eng.budgetPauseMu.Unlock()
		_ = f.st.DeleteBot(ctx, bot4.ID)
		f.eng.tryResumeBudgetPausedBot(ctx, model.BotBudgetPause{BotID: bot4.ID, PodID: f.pod.ID}, false)
		f.eng.budgetPauseMu.Lock()
		_, leakedNeed := f.eng.inFlightReserveNeeded[bot4.ID]
		_, leakedNoticed := f.eng.budgetPauseNoticed[bot4.ID]
		f.eng.budgetPauseMu.Unlock()
		if leakedNeed || leakedNoticed {
			t.Fatalf("deleted-bot tryResumeBudgetPausedBot leaked map entries: leakedNeed=%v leakedNoticed=%v", leakedNeed, leakedNoticed)
		}
	})
}

// TestBudgetPauseLogsAtInfoOnceWithoutLeakingNamesAndFormatsNotice verifies D3
// (info-level log once per pause episode, zero grantee Pod/Bot names leaked)
// and the notice formatting nit (comma-formatted counts, no double "UTC)).").
func TestBudgetPauseLogsAtInfoOnceWithoutLeakingNamesAndFormatsNotice(t *testing.T) {
	ctx := context.Background()
	f := setupBudgetActorFixture(t, nil)

	now := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
	_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
		SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
		BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
		Day: "2026-06-10", CreatedAt: now,
	}})

	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "trigger pause"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitUntil(t, 3*time.Second, "bot paused", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		return p != nil
	})

	// Force a same-episode re-pause to prove no duplicate log or notice is emitted.
	pod, _ := f.st.GetPod(ctx, f.pod.ID)
	bot, _ := f.st.GetBot(ctx, f.bot.ID)
	ev := &model.MailboxEvent{ID: "ev-dup", BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage}
	f.eng.pauseBotForBudget(ctx, pod, bot, ev, nil, false, "chat", turnEventContext{}, &model.GrantBudgetExceededError{
		BotID: bot.ID, ModelRowID: f.modelA.ID, BudgetPeriod: model.BudgetPeriodDay,
		TokenLimit: 1000, TokensUsed: 1100, ResetAt: time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC),
		PauseReason: model.BudgetPauseReasonExhausted,
		Reason:      "1,100 / 1,000 tokens used this day; resets 2026-06-11 00:00 UTC",
	})

	// Verify D3: logged at info (never warn/error), once, with no PodSlug/BotName.
	var budgetLogs []model.LogEntry
	for _, entry := range f.eng.deps.Logs.List() {
		if entry.Source == "llm" && strings.Contains(entry.Message, "budget") {
			budgetLogs = append(budgetLogs, entry)
		}
	}
	if len(budgetLogs) != 1 {
		t.Fatalf("expected exactly 1 budget pause log entry, got %d: %+v", len(budgetLogs), budgetLogs)
	}
	if budgetLogs[0].Level != "info" {
		t.Fatalf("budget pause log level = %q, want info (must not toast admins)", budgetLogs[0].Level)
	}
	if budgetLogs[0].PodSlug != "" || budgetLogs[0].BotName != "" || budgetLogs[0].Details != "" {
		t.Fatalf("budget pause log leaked grantee details: %+v", budgetLogs[0])
	}

	// Verify notice formatting: comma-formatted counts and no double "UTC)).".
	n, notices := countBotErrorNotices(t, f.st, f.bot.ID)
	if n != 1 {
		t.Fatalf("expected 1 notice, got %d", n)
	}
	if !strings.Contains(notices[0], "1,100 / 1,000") {
		t.Fatalf("notice missing comma-formatted token counts: %q", notices[0])
	}
	if strings.Contains(notices[0], "UTC)).") {
		t.Fatalf("notice contains ugly double closing paren UTC)).: %q", notices[0])
	}
}
