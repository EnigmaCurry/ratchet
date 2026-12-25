package actor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestR5_NoticeEdgesAndCrashRetryAndCompactionLeakAndQuota(t *testing.T) {
	t.Run("notice_episode_ends_on_upstream_500_error_and_posts_fresh_notice", func(t *testing.T) {
		ctx := context.Background()
		var failNext atomic.Bool
		f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
			if failNext.Load() {
				http.Error(w, "upstream 500", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":600,\"completion_tokens\":500}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		})

		now := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
		_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
			SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
			BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
			Day: "2026-06-10", CreatedAt: now,
		}})

		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 1")
		waitUntil(t, 3*time.Second, "paused turn 1", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})

		// Raise budget, fail upstream 500 -> finishTurnEvents(MailboxFailed) clears episode.
		failNext.Store(true)
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 5000, model.BudgetPeriodDay)
		f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
		waitUntil(t, 3*time.Second, "turn 1 failed 500", func() bool {
			b, _ := f.st.GetBot(ctx, f.bot.ID)
			n, _ := countBotErrorNotices(t, f.st, f.bot.ID)
			return b.State == model.BotStateSleeping && n >= 2
		})

		// Lower budget back below spent (1000 < 1100) and send Turn 2 -> MUST post fresh budget notice.
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 1000, model.BudgetPeriodDay)
		_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 2")
		waitUntil(t, 3*time.Second, "paused turn 2", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})
		_, contents := countBotErrorNotices(t, f.st, f.bot.ID)
		budgetNotices := 0
		for _, c := range contents {
			if strings.Contains(c, "Model budget exhausted") {
				budgetNotices++
			}
		}
		if budgetNotices != 2 {
			t.Fatalf("expected 2 budget notices across 500 error boundary, got %d (%q)", budgetNotices, contents)
		}
	})

	t.Run("crash_between_notice_and_upsert_does_not_double_notice_on_cold_retry", func(t *testing.T) {
		ctx := context.Background()
		f := setupBudgetActorFixture(t, nil)
		pod, _ := f.st.GetPod(ctx, f.pod.ID)
		bot, _ := f.st.GetBot(ctx, f.bot.ID)
		gbe := &model.GrantBudgetExceededError{
			BotID: bot.ID, ModelRowID: f.modelA.ID, BudgetPeriod: model.BudgetPeriodDay,
			TokenLimit: 1000, TokensUsed: 1100, ResetAt: time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC),
			PauseReason: model.BudgetPauseReasonExhausted,
			Reason:      "1,100 / 1,000 tokens used this day; resets 2026-06-11 00:00 UTC",
		}
		// Simulate crash right after appendErrorNotice before UpsertBotBudgetPause.
		noticeContent := formatGrantBudgetExceededNotice(gbe)
		f.eng.appendErrorNotice(ctx, pod, bot, "c1", 0, noticeContent)
		// Cold restart state (no pause row, empty in-memory maps).
		f.eng.clearBudgetPauseRuntimeState(bot.ID)

		// Now retry hits pauseBotForBudget with exact same error.
		ev := &model.MailboxEvent{ID: "ev-retry", BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage}
		f.eng.pauseBotForBudget(ctx, pod, bot, ev, nil, false, "chat", turnEventContext{}, gbe)

		n, contents := countBotErrorNotices(t, f.st, bot.ID)
		if n != 1 {
			t.Fatalf("cold retry after crash between notice & upsert doubled notice: got %d (%q)", n, contents)
		}
	})

	t.Run("compaction_budget_exhausted_log_must_not_leak_grantee_pod_or_bot_names", func(t *testing.T) {
		ctx := context.Background()
		f := setupBudgetActorFixture(t, nil)

		// Create a second non-owner admin to confirm admin SSE broadcasts stay redacted too.
		otherAdmin, err := f.st.CreateUser(ctx, model.User{
			ID: "u-other-admin", Username: "other-admin", DisplayName: "Other Admin", Role: model.UserRoleAdmin,
		})
		if err != nil {
			t.Fatalf("CreateUser other-admin: %v", err)
		}

		// Create a grantee Pod/Bot with distinctive private names.
		privPod, err := f.st.CreatePod(ctx, model.Pod{
			OwnerUserID: f.grantee.ID, CreatedBy: f.grantee.ID,
			Slug: "grantee-private-pod-xyz", DisplayName: "Private Pod",
		})
		if err != nil {
			t.Fatalf("CreatePod: %v", err)
		}
		privBot, err := f.st.CreateBot(ctx, model.Bot{
			PodID: privPod.ID, Name: "grantee-private-bot-abc", DisplayName: "Private Bot",
			LLMModelID: f.modelA.ID, ContextWindow: 400, // small window to trigger compaction
		})
		if err != nil {
			t.Fatalf("CreateBot: %v", err)
		}
		// Exhaust Model A budget.
		now := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
		_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
			SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
			BotID: privBot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
			Day: "2026-06-10", CreatedAt: now,
		}})
		// Seed alternating user/assistant turns exceeding 80% of 65536 context window so maybeCompact runs.
		for i := 0; i < 6; i++ {
			_, _ = f.st.AppendMessage(ctx, model.Message{
				BotID: privBot.ID, PodID: privPod.ID, Role: "user",
				EventType: model.EventUserMessage, Sender: "alice",
				Content:   strings.Repeat("question ", 5000),
				CreatedAt: now,
			})
			_, _ = f.st.AppendMessage(ctx, model.Message{
				BotID: privBot.ID, PodID: privPod.ID, Role: "assistant",
				EventType: "", Sender: privBot.Name,
				Content:   strings.Repeat("answer ", 5000),
				CreatedAt: now,
			})
		}

		// Subscribe both model owner (admin) and another admin to SSE hub.
		_, ownerAdminCh, stopOwnerAdmin := f.hub.SubscribeClientWithRole(f.owner.ID, true)
		defer stopOwnerAdmin()
		_, otherAdminCh, stopOtherAdmin := f.hub.SubscribeClientWithRole(otherAdmin.ID, true)
		defer stopOtherAdmin()

		assertCompactionBudgetLogsRedacted := func(label string) {
			t.Helper()
			var buffered []model.LogEntry
			for _, entry := range f.eng.deps.Logs.List() {
				if entry.Source == "compaction" {
					buffered = append(buffered, entry)
				}
			}
			drainLogs := func(ch <-chan model.SSEEvent) []model.LogEntry {
				var out []model.LogEntry
				for {
					select {
					case ev := <-ch:
						if ev.Type == "log_entry" {
							if le, ok := ev.Payload.(model.LogEntry); ok && le.Source == "compaction" {
								out = append(out, le)
							}
						}
					default:
						return out
					}
				}
			}
			ownerSSE := drainLogs(ownerAdminCh)
			otherSSE := drainLogs(otherAdminCh)

			if len(buffered) == 0 || len(ownerSSE) == 0 || len(otherSSE) == 0 {
				t.Fatalf("%s: expected redacted compaction log in buffer (%d), owner SSE (%d), and admin SSE (%d)",
					label, len(buffered), len(ownerSSE), len(otherSSE))
			}
			all := make([]model.LogEntry, 0, len(buffered)+len(ownerSSE)+len(otherSSE))
			all = append(all, buffered...)
			all = append(all, ownerSSE...)
			all = append(all, otherSSE...)
			for _, le := range all {
				if le.Level != "info" || le.PodSlug != "" || le.BotName != "" || le.PodID != "" || le.BotID != "" || le.Details != "" {
					t.Errorf("%s: compaction budget log leaked grantee info or non-info level: level=%q pod_slug=%q bot_name=%q pod_id=%q bot_id=%q details=%q msg=%q",
						label, le.Level, le.PodSlug, le.BotName, le.PodID, le.BotID, le.Details, le.Message)
				}
				if strings.Contains(le.Message, privPod.Slug) || strings.Contains(le.Message, privBot.Name) ||
					strings.Contains(le.Message, privPod.ID) || strings.Contains(le.Message, privBot.ID) {
					t.Errorf("%s: compaction budget log message leaked grantee identifier: %q", label, le.Message)
				}
			}
		}

		// 1. Background compaction (maybeCompact).
		f.eng.maybeCompact(ctx, privPod, privBot, "system prefix", nil)
		assertCompactionBudgetLogsRedacted("maybeCompact")

		// 2. Manual compaction (CompactBot) when budget is exhausted at resolveBotModel.
		f.eng.deps.Logs.Clear()
		_, cerr := f.eng.CompactBot(ctx, privBot.ID)
		if !errors.Is(cerr, model.ErrGrantBudgetExceeded) {
			t.Fatalf("CompactBot(resolveBotModel) expected ErrGrantBudgetExceeded, got %v", cerr)
		}
		assertCompactionBudgetLogsRedacted("CompactBot/resolveBotModel")

		// 3. Manual compaction (CompactBot) when resolveBotModel passes but CompactNow hits ErrGrantBudgetExceeded.
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay)
		var checkerCalls atomic.Int32
		f.router.SetBudgetChecker(func(ctx context.Context, ownerUserID string, target *model.LLMTarget) error {
			if checkerCalls.Add(1) == 1 {
				return nil // allow CompactBot's initial resolveBotModel
			}
			return &model.GrantBudgetExceededError{
				BotID:        privBot.ID,
				ModelRowID:   f.modelA.ID,
				ModelLabel:   "Shared Secret Name A",
				BudgetPeriod: model.BudgetPeriodDay,
				TokenLimit:   1000,
				TokensUsed:   1100,
				PauseReason:  model.BudgetPauseReasonExhausted,
				Reason:       "1,100 / 1,000 tokens used this day",
			}
		})
		defer f.router.SetBudgetChecker(nil)
		f.eng.deps.Logs.Clear()
		_, cerr = f.eng.CompactBot(ctx, privBot.ID)
		if !errors.Is(cerr, model.ErrGrantBudgetExceeded) {
			t.Fatalf("CompactBot(CompactNow) expected ErrGrantBudgetExceeded, got %v", cerr)
		}
		assertCompactionBudgetLogsRedacted("CompactBot/CompactNow")
	})

	t.Run("budget_resumed_pod_refused_for_quota_429_does_not_loop_or_lose_approved_record", func(t *testing.T) {
		ctx := context.Background()
		var llmHits atomic.Int32
		f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
			n := llmHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"quota-handled-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		})

		// Configure Pod in approval mode "all" and make Sandbox.Exec return ErrUserQuotaExceeded.
		pod, _ := f.st.GetPod(ctx, f.pod.ID)
		pod.BashApprovalPolicy = &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
		_, _ = f.st.UpdatePod(ctx, pod)
		f.sb.mu.Lock()
		f.sb.bashErr = fmt.Errorf("%w: running Pods 2 / 2", model.ErrUserQuotaExceeded)
		f.sb.mu.Unlock()
		bashCalls := func() int {
			f.sb.mu.Lock()
			defer f.sb.mu.Unlock()
			return len(f.sb.bashCalls)
		}

		// Exhaust budget, seed an approved bash command, park it behind budget pause.
		now := f.eng.now()
		_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
			SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
			BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 600, CompletionTokens: 500,
			Day: "2026-06-10", CreatedAt: now,
		}})
		exp := now.Add(time.Hour)
		apr, err := f.st.CreateBashApproval(ctx, model.BashApproval{
			ID:         "apr-quota-1",
			PodID:      f.pod.ID,
			BotID:      f.bot.ID,
			ToolCallID: "tc-quota-1",
			Status:     model.BashApprovalStatusApproved,
			DecidedBy:  "alice",
			DecidedAt:  &now,
			ExpiresAt:  &exp,
			CreatedAt:  now,
			Payload: model.BashApprovalPayload{
				Tool:    model.BashApprovalToolBash,
				Command: "echo hi",
				Cwd:     "/workspace",
			},
		})
		if err != nil {
			t.Fatalf("CreateBashApproval: %v", err)
		}
		if _, err := f.st.EnqueueMailbox(ctx, approvalEvent(apr, "alice", now)); err != nil {
			t.Fatalf("EnqueueMailbox: %v", err)
		}
		f.eng.wake(f.bot.ID)

		waitUntil(t, 3*time.Second, "bot pauses for budget after quota-failed approved bash", func() bool {
			p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
			return p != nil
		})
		// Confirm the approved command was marked executed and its quota error was recorded (not lost).
		gotApr, err := f.st.GetBashApproval(ctx, apr.ID)
		if err != nil || gotApr.Status != model.BashApprovalStatusExecuted {
			t.Fatalf("approval status = (%+v, %v), want executed", gotApr, err)
		}
		msgs, _ := f.st.ListMessages(ctx, f.bot.ID, 0, 50)
		sawQuotaErr := false
		for _, m := range msgs {
			if strings.Contains(m.Content, "user resource quota exceeded") {
				sawQuotaErr = true
			}
		}
		if !sawQuotaErr {
			t.Fatalf("quota error from approved bash was lost from transcript: %+v", msgs)
		}
		if bashCalls() != 1 {
			t.Fatalf("expected 1 sandbox exec call, got %d", bashCalls())
		}

		// Now raise budget -> continuation resumes, does NOT re-run the bash command,
		// completes with 1 LLM call, and stops cleanly (no loop).
		_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay)
		f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
		waitUntil(t, 3*time.Second, "continuation finishes once after budget raise", func() bool {
			b, _ := f.st.GetBot(ctx, f.bot.ID)
			return llmHits.Load() == 1 && b.State == model.BotStateSleeping
		})
		time.Sleep(150 * time.Millisecond)
		if llmHits.Load() != 1 || bashCalls() != 1 {
			t.Fatalf("unexpected retry loop: llmHits=%d execCalls=%d", llmHits.Load(), bashCalls())
		}
	})
}
