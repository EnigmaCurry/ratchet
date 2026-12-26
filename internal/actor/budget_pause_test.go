package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

type budgetActorFixture struct {
	st      *store.SQLiteStore
	router  *llm.Router
	eng     *Engine
	hub     *EventHub
	sb      *fakeSandbox
	owner   model.User
	grantee model.User
	modelA  model.LLMModel
	modelB  model.LLMModel
	pod     model.Pod
	bot     model.Bot
	hits    *atomic.Int32
	clockMu *sync.Mutex
	now     *time.Time
}

// waitTurnEnded waits until nothing works on the bot's events.
func (f *budgetActorFixture) waitTurnEnded(t *testing.T, botID string) {
	t.Helper()
	waitUntil(t, 30*time.Second, "the turn to end", func() bool {
		f.eng.mu.Lock()
		defer f.eng.mu.Unlock()
		return !f.eng.running[botID]
	})
}

func setupBudgetActorFixture(t *testing.T, onReq func(w http.ResponseWriter, r *http.Request, hit int32)) *budgetActorFixture {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "budget-actor.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	owner, _ := st.CreateUser(ctx, model.User{
		ID:                       "u-owner",
		Username:                 "owner",
		DisplayName:              "Owner",
		Role:                     model.UserRoleAdmin,
		AllowPrivateLLMEndpoints: true,
	})
	grantee, _ := st.CreateUser(ctx, model.User{
		ID:          "u-alice",
		Username:    "alice",
		DisplayName: "Alice",
		Role:        model.UserRoleUser,
	})

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if onReq != nil {
			onReq(w, r, n)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":600,\"completion_tokens\":500}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: owner.ID,
		Name:        "Shared GPU",
		BaseURL:     srv.URL + "/v1",
		Enabled:     true,
	})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    ep.ID,
		OwnerUserID:   owner.ID,
		ModelID:       "shared-a",
		DisplayName:   "Shared Secret Name A",
		MaxTokens:     256,
		SupportsTools: true,
		Enabled:       true,
	})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    ep.ID,
		OwnerUserID:   owner.ID,
		ModelID:       "shared-b",
		DisplayName:   "Unlimited Model B",
		MaxTokens:     256,
		SupportsTools: true,
		Enabled:       true,
	})
	_, _ = st.GrantLLMModel(ctx, grantee.ID, owner.ID, mA.ID)
	_, _ = st.GrantLLMModel(ctx, grantee.ID, owner.ID, mB.ID)
	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, mA.ID, grantee.ID, 1000, model.BudgetPeriodDay)
	_ = st.SetUserDefaultLLMModel(ctx, grantee.ID, mA.ID)

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: grantee.ID, CreatedBy: grantee.ID, Slug: "alice-pod", DisplayName: "Alice Pod"})
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "helper", DisplayName: "Helper", LLMModelID: mA.ID})

	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clockFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	router.SetClock(clockFn)
	t.Cleanup(router.Close)

	hub := NewEventHub()
	sb := newFakeSandbox()
	eng := NewEngine(Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   sb,
		LLM:       router,
		Compactor: compaction.NewCompactor(st, router, 80, 50, 65536),
		Hub:       hub,
		Logs:      NewLogBuffer(50, hub),
	})
	eng.SetClock(clockFn)

	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(func() {
		cancel()
		eng.Wait()
	})
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	return &budgetActorFixture{
		st:      st,
		router:  router,
		eng:     eng,
		hub:     hub,
		sb:      sb,
		owner:   owner,
		grantee: grantee,
		modelA:  mA,
		modelB:  mB,
		pod:     pod,
		bot:     bot,
		hits:    &hits,
		clockMu: &clockMu,
		now:     &now,
	}
}

func TestActorBudgetPauseFastFailNoLoopAndResumeOnRaiseOrRollover(t *testing.T) {
	ctx := context.Background()
	f := setupBudgetActorFixture(t, nil)

	// Turn 1 spends 1100 tokens (> 1000 limit) and succeeds (1-call overshoot).
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "first turn"); err != nil {
		t.Fatalf("SendUserMessage 1: %v", err)
	}
	waitUntil(t, 5*time.Second, "turn 1 reply", func() bool {
		msgs, _ := f.st.ListMessages(ctx, f.bot.ID, 0, 20)
		for _, m := range msgs {
			if m.Role == "assistant" && m.Content == "reply-1" {
				return true
			}
		}
		return false
	})

	// Turn 2 is refused by budget and transitions the bot durably to paused_budget.
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "second turn should pause"); err != nil {
		t.Fatalf("SendUserMessage 2: %v", err)
	}
	waitUntil(t, 5*time.Second, "bot enters paused_budget", func() bool {
		b, _ := f.st.GetBot(ctx, f.bot.ID)
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		return b.State == model.BotStatePausedBudget && p != nil
	})
	if f.hits.Load() != 1 {
		t.Fatalf("refused turn must not reach upstream LLM: hits=%d, want 1", f.hits.Load())
	}

	// Timeline error notice must NOT leak private ModelLabel ("Shared Secret Name A").
	msgs, _ := f.st.ListMessages(ctx, f.bot.ID, 0, 50)
	foundNotice := false
	for _, m := range msgs {
		if m.EventType == model.EventErrorNotice && strings.Contains(m.Content, "Model budget exhausted") {
			foundNotice = true
			if strings.Contains(m.Content, "Shared Secret Name A") {
				t.Fatalf("timeline notice leaked model name: %q", m.Content)
			}
		}
	}
	if !foundNotice {
		t.Fatal("expected EventErrorNotice on budget pause")
	}

	// Sending a user message while budget-paused MUST fail fast with ErrGrantBudgetExceeded.
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "blocked message"); !errors.Is(err, model.ErrGrantBudgetExceeded) {
		t.Fatalf("SendUserMessage while paused = %v, want ErrGrantBudgetExceeded", err)
	}

	// Cron, one-shot timer, webhook, and repeated monitor events MUST NOT loop or call LLM.
	now := f.eng.now()
	cronSc, err := f.st.CreateSchedule(ctx, model.Schedule{
		BotID: f.bot.ID, Kind: "cron", Spec: "* * * * *", Prompt: "cron tick", NextRunAt: now.Add(-time.Second), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateSchedule cron: %v", err)
	}
	onceSc, err := f.st.CreateSchedule(ctx, model.Schedule{
		BotID: f.bot.ID, Kind: "once", Prompt: "once reminder", NextRunAt: now.Add(-time.Second), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateSchedule once: %v", err)
	}
	f.eng.tickSchedules(ctx, now)
	cronAfter, _ := f.st.GetSchedule(ctx, cronSc.ID)
	if !cronAfter.NextRunAt.After(now) {
		t.Fatalf("cron next_run_at not advanced while paused: %v", cronAfter.NextRunAt)
	}
	onceAfter, _ := f.st.GetSchedule(ctx, onceSc.ID)
	if !onceAfter.Enabled || !onceAfter.NextRunAt.After(now) {
		t.Fatalf("one-shot schedule should defer to reset_at while paused: %+v", onceAfter)
	}

	sealWithTestKey(t, f.st)
	wh, _ := f.st.CreateWebhook(ctx, model.Webhook{
		SecretMode: "bearer",
		PodID:      f.pod.ID, TargetBotID: f.bot.ID, Slug: "wh1", SecretValue: "a-secret-for-tests", PromptTemplate: "hook: {{body}}",
	})
	if _, err := f.eng.DeliverWebhook(ctx, wh, nil, `{"a":1}`, "wh-req-1"); err != nil {
		t.Fatalf("DeliverWebhook while paused: %v", err)
	}
	for i := 0; i < 5; i++ {
		f.eng.handleMonitorNotice(model.MonitorNotice{
			PodID: f.pod.ID, BotID: f.bot.ID, MonitorID: "mon-1", Description: "watch", Output: fmt.Sprintf("line %d", i),
		})
	}
	time.Sleep(80 * time.Millisecond)
	if f.hits.Load() != 1 {
		t.Fatalf("no-loop guard violated: upstream hits=%d, want 1", f.hits.Load())
	}
	// Verify monitor stdout was coalesced (at most 1 monitor mailbox row parked).
	parked, _ := f.st.ListBudgetPausedMailbox(ctx, f.bot.ID)
	monCount := 0
	for _, ev := range parked {
		if ev.EventType == model.EventMonitor {
			monCount++
		}
	}
	if monCount != 1 {
		t.Fatalf("expected monitor output coalesced to 1 parked event, got %d", monCount)
	}

	// Raising the budget resumes the bot automatically without a restart and replays the parked turn!
	if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 5000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget raise: %v", err)
	}
	resumed := f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)
	if resumed != 1 {
		t.Fatalf("ResumeBudgetPausedForGrant = %d, want 1", resumed)
	}
	waitUntil(t, 5*time.Second, "resumed turn completes", func() bool {
		msgs, _ := f.st.ListMessages(ctx, f.bot.ID, 0, 50)
		for _, m := range msgs {
			if m.Role == "assistant" && m.Content == "reply-2" {
				return true
			}
		}
		return false
	})
	if p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID); p != nil {
		t.Fatalf("expected bot_budget_pauses cleared after resume, got %+v", p)
	}
}

func TestActorBudgetPauseResumesOnUTCRolloverAndModelSwitch(t *testing.T) {
	ctx := context.Background()
	f := setupBudgetActorFixture(t, nil)

	// Exhaust budget (turn 1 -> 1100 > 1000), then pause on turn 2.
	_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 1")
	waitUntil(t, 5*time.Second, "turn 1 done", func() bool { return f.hits.Load() == 1 })
	_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 2")
	waitUntil(t, 5*time.Second, "paused_budget", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		return p != nil
	})

	// Advance UTC clock across midnight and run SweepBudgetPauses -> bot resumes!
	f.clockMu.Lock()
	*f.now = time.Date(2026, 6, 11, 0, 0, 5, 0, time.UTC)
	f.clockMu.Unlock()

	if n := f.eng.SweepBudgetPauses(ctx); n != 1 {
		t.Fatalf("SweepBudgetPauses after midnight = %d, want 1", n)
	}
	waitUntil(t, 5*time.Second, "rollover turn 2 completes", func() bool {
		return f.hits.Load() >= 2
	})

	// Turn 2 also spent 1100 on June 11 (> 1000). Send turn 3 -> pauses again.
	waitUntil(t, 5*time.Second, "bot idle after turn 2", func() bool {
		b, _ := f.st.GetBot(ctx, f.bot.ID)
		return b.State == model.BotStateSleeping
	})
	_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 3")
	waitUntil(t, 5*time.Second, "paused_budget again", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		return p != nil
	})

	// Switch bot to unlimited modelB and call ResumeBudgetPausedForBot -> resumes!
	b, _ := f.st.GetBot(ctx, f.bot.ID)
	b.LLMModelID = f.modelB.ID
	if _, err := f.st.UpdateBot(ctx, b); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}
	if n := f.eng.ResumeBudgetPausedForBot(ctx, f.bot.ID); n != 1 {
		t.Fatalf("ResumeBudgetPausedForBot after model switch = %d, want 1", n)
	}
	waitUntil(t, 5*time.Second, "turn 3 completes on model B", func() bool {
		return f.hits.Load() >= 3
	})
}

func TestActorBudgetPauseMidTurnToolCallDoesNotRerunToolOnResume(t *testing.T) {
	ctx := context.Background()
	var f *budgetActorFixture
	f = setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
		w.Header().Set("Content-Type", "text/event-stream")
		if hit == 1 {
			// Iter 0: return a tool_call for bash and spend 1100 tokens (> 1000 limit).
			chunk := map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0,
							"id":    "call_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "bash",
								"arguments": `{"command":"echo hi"}`,
							},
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
		// Iter 1 (after budget raise & resume): finish cleanly with final text.
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"all done after tool\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "run echo hi"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	// Iter 0 runs bash once, then iter 1 hits ErrGrantBudgetExceeded -> pauses durably!
	waitUntil(t, 5*time.Second, "paused mid-turn after tool call", func() bool {
		b, _ := f.st.GetBot(ctx, f.bot.ID)
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		return b.State == model.BotStatePausedBudget && p != nil
	})
	if len(f.sb.bashCalls) != 1 {
		t.Fatalf("expected 1 bash call before pause, got %d", len(f.sb.bashCalls))
	}

	// Raise budget and resume: bot must finish with "all done after tool" WITHOUT re-running bash!
	_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 5000, model.BudgetPeriodDay)
	f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)

	waitUntil(t, 5*time.Second, "mid-turn resumed reply", func() bool {
		msgs, _ := f.st.ListMessages(ctx, f.bot.ID, 0, 50)
		for _, m := range msgs {
			if m.Role == "assistant" && m.Content == "all done after tool" {
				return true
			}
		}
		return false
	})
	if len(f.sb.bashCalls) != 1 {
		t.Fatalf("bash tool was re-executed on resume! calls=%d, want 1", len(f.sb.bashCalls))
	}
}

func TestActorBudgetPauseArchivedBotNeverWakesAndCancelsPendingApproval(t *testing.T) {
	ctx := context.Background()
	f := setupBudgetActorFixture(t, nil)

	// Exhaust budget and pause bot.
	_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 1")
	waitUntil(t, 5*time.Second, "turn 1 done", func() bool { return f.hits.Load() == 1 })

	// Create a stray pending bash approval for this bot before it pauses.
	exp := f.eng.now().Add(time.Hour)
	_, err := f.st.CreateBashApproval(ctx, model.BashApproval{
		ID:            "apr-stray",
		PodID:         f.pod.ID,
		BotID:         f.bot.ID,
		ToolCallID:    "tc-1",
		Status:        model.BashApprovalStatusPending,
		CommandSHA256: "abc",
		Payload:       model.BashApprovalPayload{Command: "ls"},
		ExpiresAt:     &exp,
		CreatedAt:     f.eng.now(),
	})
	if err != nil {
		t.Fatalf("CreateBashApproval: %v", err)
	}
	// Cancel it directly via pauseBotForBudget path by running a turn once approval is resolved,
	// or verify cancelPendingBashApprovalsForBudgetPause cancels stray approvals cleanly.
	f.eng.cancelPendingBashApprovalsForBudgetPause(ctx, f.pod, f.bot, f.eng.now())
	pendingAprs, err := f.st.ListPendingBashApprovalsByBot(ctx, f.bot.ID)
	if err != nil || len(pendingAprs) != 0 {
		t.Fatalf("expected 0 pending bash approvals after budget pause cancel, got %d (err=%v)", len(pendingAprs), err)
	}

	// Pause bot on turn 2.
	_, _ = f.eng.SendUserMessage(ctx, f.bot.ID, "alice", "turn 2")
	waitUntil(t, 5*time.Second, "paused_budget", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		return p != nil
	})

	// Archive bot via EndBot lifecycle: raising budget and sweeping must NEVER wake it!
	release := f.eng.EndBot(f.bot.ID)
	b, _ := f.st.GetBot(ctx, f.bot.ID)
	b.Archived = true
	_, _ = f.st.UpdateBot(ctx, b)
	release()

	_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay)
	if n := f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID); n != 0 {
		t.Fatalf("archived bot should not be resumed, got %d", n)
	}
	if n := f.eng.SweepBudgetPauses(ctx); n != 0 {
		t.Fatalf("SweepBudgetPauses should not wake archived bot, got %d", n)
	}
	time.Sleep(60 * time.Millisecond)
	if f.hits.Load() != 1 {
		t.Fatalf("archived paused bot made an LLM call! hits=%d", f.hits.Load())
	}
}
