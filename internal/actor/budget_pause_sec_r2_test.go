package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestR2_WaitTimeoutCausesPauseResumeFlappingWithSweeper verifies R2-F1:
// When Bot 2 times out waiting for Bot 1's in-flight budget reservation:
//  1. Bot 2 pauses with PauseReason=in_flight and honest "in-flight calls"
//     wording (NOT misleading "Model budget exhausted (0 / 300)").
//  2. Periodic SweepBudgetPauses ticks count in-flight reserves, keeping Bot 2
//     paused with zero flaps and zero repeated notices while Bot 1 streams.
//  3. Once Bot 1 finishes under budget, the next sweep resumes Bot 2 cleanly
//     and Bot 2 completes its turn.
func TestR2_WaitTimeoutCausesPauseResumeFlappingWithSweeper(t *testing.T) {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstHit atomic.Bool
	var upstreamHits atomic.Int32

	f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
		n := upstreamHits.Add(1)
		if firstHit.CompareAndSwap(false, true) {
			close(firstEntered)
			<-streamGate
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	// Model A has MaxTokens=256 in fixture; set budget to 300/day so Bot 1's
	// reservation (~260+) leaves < 260 headroom and Bot 2 must wait on Reserve.
	if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 300, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	f.router.SetBudgetWaitTimeout(120 * time.Millisecond)

	bot2, err := f.st.CreateBot(ctx, model.Bot{
		PodID:       f.pod.ID,
		Name:        "bot-2",
		DisplayName: "Bot 2",
		LLMModelID:  f.modelA.ID,
	})
	if err != nil {
		t.Fatalf("CreateBot bot2: %v", err)
	}

	// Start Bot 1's slow stream (holds reservation, settled spend = 0 / 300).
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "slow reasoning task"); err != nil {
		t.Fatalf("SendUserMessage bot1: %v", err)
	}
	<-firstEntered

	// Start Bot 2 concurrently: hits 120ms Reserve timeout -> pauses cleanly.
	if _, err := f.eng.SendUserMessage(ctx, bot2.ID, "alice", "quick question"); err != nil {
		t.Fatalf("SendUserMessage bot2: %v", err)
	}
	waitUntil(t, 3*time.Second, "bot2 paused after wait timeout", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
		return p != nil
	})

	// Verify pause reason and honest notice wording.
	p, err := f.st.GetBotBudgetPause(ctx, bot2.ID)
	if err != nil || p == nil {
		t.Fatalf("GetBotBudgetPause bot2 = (%+v, %v)", p, err)
	}
	if p.PauseReason != model.BudgetPauseReasonInFlight {
		t.Fatalf("bot2 PauseReason = %q, want %q", p.PauseReason, model.BudgetPauseReasonInFlight)
	}

	countNotices := func() (int, string) {
		msgs, _ := f.st.ListMessages(ctx, bot2.ID, 0, 100)
		n := 0
		sample := ""
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice {
				n++
				if sample == "" {
					sample = m.Content
				}
			}
		}
		return n, sample
	}

	// Simulate 4 periodic 15s sweeps while Bot 1's slow stream is still running.
	flaps := 0
	for sweep := 1; sweep <= 4; sweep++ {
		if n := f.eng.SweepBudgetPauses(ctx); n > 0 {
			flaps += n
		}
	}

	notices, sample := countNotices()
	hitsWhileSlow := upstreamHits.Load()

	if flaps != 0 || notices != 1 {
		close(streamGate)
		t.Fatalf("wait-timeout pause flapped during sweeper ticks: flaps=%d notices=%d upstream_hits=%d sample=%q",
			flaps, notices, hitsWhileSlow, sample)
	}
	if strings.Contains(sample, "Model budget exhausted") {
		close(streamGate)
		t.Fatalf("wait-timeout notice falsely claimed budget exhausted: %q", sample)
	}
	if !strings.Contains(sample, "in-flight") {
		close(streamGate)
		t.Fatalf("wait-timeout notice missing honest in-flight wording: %q", sample)
	}

	// Release Bot 1's stream (settles 150 / 300 tokens). Next sweep MUST resume
	// Bot 2 cleanly and let it finish its turn.
	close(streamGate)
	waitUntil(t, 3*time.Second, "bot1 finishes and settles", func() bool {
		used, _ := f.st.QueryGrantPeriodSpend(ctx, f.grantee.ID, f.modelA.ID, "2026-06-10", "2026-06-10")
		return used >= 150
	})

	if resumed := f.eng.SweepBudgetPauses(ctx); resumed != 1 {
		t.Fatalf("SweepBudgetPauses after Bot 1 settled = %d, want 1", resumed)
	}
	waitUntil(t, 3*time.Second, "bot2 completes resumed turn", func() bool {
		return upstreamHits.Load() == 2
	})
}

// TestR2_InFlightPauseTransitionsToExhaustedWithoutFlapping verifies that when
// Bot 1 settles OVER the grant budget while Bot 2 is paused with in_flight,
// SweepBudgetPauses updates Bot 2's pause metadata to exhausted without waking
// Bot 2 or posting duplicate notices.
func TestR2_InFlightPauseTransitionsToExhaustedWithoutFlapping(t *testing.T) {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstHit atomic.Bool

	f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
		if firstHit.CompareAndSwap(false, true) {
			close(firstEntered)
			<-streamGate
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"heavy\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":250,\"completion_tokens\":100}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 300, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	f.router.SetBudgetWaitTimeout(120 * time.Millisecond)

	bot2, err := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "bot-2", DisplayName: "Bot 2", LLMModelID: f.modelA.ID})
	if err != nil {
		t.Fatalf("CreateBot bot2: %v", err)
	}

	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "heavy turn"); err != nil {
		t.Fatalf("SendUserMessage bot1: %v", err)
	}
	<-firstEntered

	if _, err := f.eng.SendUserMessage(ctx, bot2.ID, "alice", "waiting turn"); err != nil {
		t.Fatalf("SendUserMessage bot2: %v", err)
	}
	waitUntil(t, 3*time.Second, "bot2 paused in_flight", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, bot2.ID)
		return p != nil && p.PauseReason == model.BudgetPauseReasonInFlight
	})

	// Bot 1 finishes and settles 350 / 300 tokens (exhausting the budget).
	close(streamGate)
	waitUntil(t, 3*time.Second, "bot1 settles over budget", func() bool {
		used, _ := f.st.QueryGrantPeriodSpend(ctx, f.grantee.ID, f.modelA.ID, "2026-06-10", "2026-06-10")
		return used >= 350
	})

	if resumed := f.eng.SweepBudgetPauses(ctx); resumed != 0 {
		t.Fatalf("SweepBudgetPauses should keep bot2 paused when settled spend >= limit, got resumed=%d", resumed)
	}
	p, err := f.st.GetBotBudgetPause(ctx, bot2.ID)
	if err != nil || p == nil {
		t.Fatalf("GetBotBudgetPause after settle = (%+v, %v)", p, err)
	}
	if p.PauseReason != model.BudgetPauseReasonExhausted || p.TokensUsed < 350 {
		t.Fatalf("expected pause updated to exhausted with used>=350, got %+v", p)
	}
	msgs, _ := f.st.ListMessages(ctx, bot2.ID, 0, 100)
	notices := 0
	for _, m := range msgs {
		if m.EventType == model.EventErrorNotice {
			notices++
		}
	}
	if notices != 1 {
		t.Fatalf("expected exactly 1 notice across transition, got %d", notices)
	}
}

// TestR2_ApprovedBashRunsExactlyOnceInBothRulesAndAllModes verifies approved bash
// execution runs once across iter==0 budget pause/resume in both rules and all modes.
func TestR2_ApprovedBashRunsExactlyOnceInBothRulesAndAllModes(t *testing.T) {
	for _, mode := range []string{model.BashApprovalModeRules, model.BashApprovalModeAll} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := setupBudgetActorFixture(t, nil)

			pod, _ := f.st.GetPod(ctx, f.pod.ID)
			pod.BashApprovalPolicy = &model.PodBashApprovalPolicy{Mode: mode}
			if _, err := f.st.UpdatePod(ctx, pod); err != nil {
				t.Fatalf("UpdatePod: %v", err)
			}

			_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
				SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
				BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
				Day: "2026-06-10", CreatedAt: time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC),
			}})

			now := f.eng.now()
			exp := now.Add(time.Hour)
			apr, err := f.st.CreateBashApproval(ctx, model.BashApproval{
				ID:         "apr-" + mode,
				PodID:      f.pod.ID,
				BotID:      f.bot.ID,
				ToolCallID: "tc-" + mode,
				Status:     model.BashApprovalStatusApproved,
				DecidedBy:  "alice",
				DecidedAt:  &now,
				ExpiresAt:  &exp,
				CreatedAt:  now,
				Payload: model.BashApprovalPayload{
					Tool:     model.BashApprovalToolBash,
					Command:  "echo once-" + mode,
					Cwd:      "/workspace",
					ChainID:  "chain-" + mode,
					HopCount: 0,
					WakeSource: model.BashApprovalWakeSource{
						EventType:    model.EventUserMessage,
						Sender:       "alice",
						HumanStarted: true,
						Label:        "alice",
					},
				},
			})
			if err != nil {
				t.Fatalf("CreateBashApproval: %v", err)
			}
			if err := f.eng.enqueueApprovedExecutionWake(ctx, f.pod, f.bot, apr, now); err != nil {
				t.Fatalf("enqueueApprovedExecutionWake: %v", err)
			}

			waitUntil(t, 5*time.Second, "paused after approved bash", func() bool {
				p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
				return p != nil
			})
			if len(f.sb.bashCalls) != 1 {
				t.Fatalf("expected 1 bash call before pause, got %d", len(f.sb.bashCalls))
			}

			_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay)
			f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)

			waitUntil(t, 5*time.Second, "resumed turn completes", func() bool {
				return f.hits.Load() == 1
			})
			if len(f.sb.bashCalls) != 1 {
				t.Fatalf("mode=%s: approved bash re-executed on resume! calls=%d", mode, len(f.sb.bashCalls))
			}
		})
	}
}

// TestR2_TimerCoalescedWithPeerBotMessageDropsRequesterOnMidTurnPause verifies
// R2-F4b: when [EventTimer, EventBotMessage] coalesces into one turn and pauses
// at iter>0, the continuation row restores peer requester provenance so tasks
// started after resume keep TaskRequesterBotID == peerBot.ID.
func TestR2_TimerCoalescedWithPeerBotMessageDropsRequesterOnMidTurnPause(t *testing.T) {
	ctx := context.Background()
	f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
		w.Header().Set("Content-Type", "text/event-stream")
		if hit == 1 {
			chunk := map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0, "id": "call_1", "type": "function",
							"function": map[string]any{"name": "bash", "arguments": `{"command":"echo prep"}`},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":600,\"completion_tokens\":500}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		if hit == 2 {
			chunk := map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0, "id": "call_2", "type": "function",
							"function": map[string]any{
								"name":      "start_task",
								"arguments": `{"title":"sub","description":"desc","mode":"one_off","prompt":"do it"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	peerBot, _ := f.st.CreateBot(ctx, model.Bot{PodID: f.pod.ID, Name: "peer-a", DisplayName: "Peer A", LLMModelID: f.modelB.ID})

	// Enqueue EventTimer FIRST, then EventBotMessage BEFORE waking so both coalesce into 1 turn.
	now := f.eng.now()
	timerPayload, _ := json.Marshal(inboxPayload{Content: "tick", Sender: "timer"})
	peerPayload, _ := json.Marshal(inboxPayload{Content: "peer request", Sender: peerBot.Name, SenderPodID: f.pod.ID, SenderPodSlug: f.pod.Slug})
	_, _ = f.st.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID: f.bot.ID, PodID: f.pod.ID, EventType: model.EventTimer, Payload: timerPayload,
		ChainID: "chain-timer", HopCount: 0, Status: model.MailboxPending, CreatedAt: now,
	})
	_, _ = f.st.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID: f.bot.ID, PodID: f.pod.ID, EventType: model.EventBotMessage, Payload: peerPayload,
		ChainID: "chain-peer", HopCount: 1, Status: model.MailboxPending, CreatedAt: now.Add(time.Millisecond),
	})
	f.eng.wake(f.bot.ID)

	waitUntil(t, 5*time.Second, "paused mid-turn", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		return p != nil
	})
	_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay)
	f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)

	waitUntil(t, 5*time.Second, "task created", func() bool {
		tasks, _ := f.st.ListTasksByParent(ctx, f.bot.ID)
		return len(tasks) > 0
	})
	tasks, _ := f.st.ListTasksByParent(ctx, f.bot.ID)
	if tasks[0].TaskRequesterBotID != peerBot.ID {
		t.Errorf("[EventTimer, EventBotMessage] continuation dropped peer requester: TaskRequesterBotID=%q, want %q",
			tasks[0].TaskRequesterBotID, peerBot.ID)
	}
}
