package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestSec164S2_VisionBudgetExhaustionInfiniteSweepLoop verifies F3:
// A bot paused on an exhausted vision model (while its chat model is unlimited)
// stays paused across SweepBudgetPauses with zero repeated error notices, and
// resumes cleanly once the vision model budget is raised or switched.
func TestSec164S2_VisionBudgetExhaustionInfiniteSweepLoop(t *testing.T) {
	ctx := context.Background()
	f := setupBudgetActorFixture(t, nil)

	epList, _ := f.st.ListLLMEndpointsByOwner(ctx, f.owner.ID)
	epID := epList[0].ID
	modelV, err := f.st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:     epID,
		OwnerUserID:    f.owner.ID,
		ModelID:        "qwen-vision",
		DisplayName:    "Shared Vision",
		MaxTokens:      256,
		SupportsTools:  true,
		SupportsVision: true,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel vision: %v", err)
	}
	_, _ = f.st.GrantLLMModel(ctx, f.grantee.ID, f.owner.ID, modelV.ID)
	_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, modelV.ID, f.grantee.ID, 1000, model.BudgetPeriodDay)

	_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
		SpenderUserID:       f.grantee.ID,
		EndpointOwnerUserID: f.owner.ID,
		EndpointID:          epID,
		LLMModelID:          modelV.ID,
		BotID:               f.bot.ID,
		Purpose:             model.UsagePurposeTurn,
		PromptTokens:        900,
		CompletionTokens:    200,
		Day:                 "2026-06-10",
		CreatedAt:           time.Date(2026, 6, 10, 10, 0, 0, 0, time.UTC),
	}})

	b, _ := f.st.GetBot(ctx, f.bot.ID)
	b.LLMModelID = f.modelB.ID
	b.VisionLLMModelID = modelV.ID
	_, _ = f.st.UpdateBot(ctx, b)

	f.eng.deps.Cfg.DataDir = t.TempDir()
	mediaDir := filepath.Join(f.eng.mediaBaseDir(), "media", f.pod.ID)
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatalf("MkdirAll mediaDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "pic.png"), []byte("\x89PNG\r\n\x1a\nfake-png-bytes"), 0o600); err != nil {
		t.Fatalf("WriteFile pic.png: %v", err)
	}
	imgMsg := fmt.Sprintf("describe this ![pic](/api/pods/%s/media/pic.png)", f.pod.ID)
	if _, err := f.eng.SendUserMessage(ctx, f.bot.ID, "alice", imgMsg); err != nil {
		t.Fatalf("SendUserMessage image: %v", err)
	}

	waitUntil(t, 5*time.Second, "bot pauses on vision model budget", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		return p != nil && p.LLMModelID == modelV.ID && p.Purpose == "vision"
	})

	countNotices := func() int {
		msgs, _ := f.st.ListMessages(ctx, f.bot.ID, 0, 100)
		n := 0
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice {
				n++
			}
		}
		return n
	}
	beforeNotices := countNotices()

	// Repeated sweeps before reset MUST return 0 and add zero notices.
	for i := 0; i < 3; i++ {
		if resumed := f.eng.SweepBudgetPauses(ctx); resumed != 0 {
			t.Fatalf("sweep %d falsely resumed vision-paused bot: resumed=%d", i, resumed)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if afterNotices := countNotices(); afterNotices != beforeNotices {
		t.Fatalf("repeated error notices on vision pause: before=%d after=%d", beforeNotices, afterNotices)
	}

	// Raising vision model budget resumes the bot cleanly and finishes the image turn!
	if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, modelV.ID, f.grantee.ID, 50000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("raise vision budget: %v", err)
	}
	if resumed := f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, modelV.ID); resumed != 1 {
		t.Fatalf("expected vision-paused bot to resume on budget raise, got %d", resumed)
	}
	waitUntil(t, 5*time.Second, "vision turn completes after raise", func() bool {
		return f.hits.Load() == 1
	})
}

// TestSec164S2_ApprovedBashTurnDroppedAfterIter0BudgetPause verifies F4:
// An approved bash command that executes before hitting ErrGrantBudgetExceeded
// on the iter==0 LLM call runs EXACTLY ONCE, and once the budget is raised the
// resumed turn continues cleanly into the LLM with its wake source intact.
func TestSec164S2_ApprovedBashTurnDroppedAfterIter0BudgetPause(t *testing.T) {
	ctx := context.Background()
	f := setupBudgetActorFixture(t, nil)

	_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
		SpenderUserID:       f.grantee.ID,
		EndpointOwnerUserID: f.owner.ID,
		LLMModelID:          f.modelA.ID,
		BotID:               f.bot.ID,
		Purpose:             model.UsagePurposeTurn,
		PromptTokens:        600,
		CompletionTokens:    500,
		Day:                 "2026-06-10",
		CreatedAt:           time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC),
	}})

	now := f.eng.now()
	exp := now.Add(time.Hour)
	apr, err := f.st.CreateBashApproval(ctx, model.BashApproval{
		ID:         "apr-approved-1",
		PodID:      f.pod.ID,
		BotID:      f.bot.ID,
		ToolCallID: "tc-apr-1",
		Status:     model.BashApprovalStatusApproved,
		DecidedBy:  "alice",
		DecidedAt:  &now,
		ExpiresAt:  &exp,
		CreatedAt:  now,
		Payload: model.BashApprovalPayload{
			Tool:     model.BashApprovalToolBash,
			Command:  "echo approved-ok",
			Cwd:      "/workspace",
			ChainID:  "chain-apr-1",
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
	if _, err := f.st.EnqueueMailbox(ctx, approvalEvent(apr, "alice", now)); err != nil {
		t.Fatalf("EnqueueMailbox: %v", err)
	}
	f.eng.wake(f.bot.ID)

	waitUntil(t, 5*time.Second, "paused after approved bash at iter 0", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		b, _ := f.st.GetBot(ctx, f.bot.ID)
		return p != nil && b.State == model.BotStatePausedBudget
	})
	if len(f.sb.bashCalls) != 1 {
		t.Fatalf("expected 1 approved bash execution before pause, got %d", len(f.sb.bashCalls))
	}

	if _, err := f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)

	waitUntil(t, 5*time.Second, "resumed approved bash turn reaches LLM", func() bool {
		return f.hits.Load() == 1
	})
	if len(f.sb.bashCalls) != 1 {
		t.Fatalf("approved bash re-executed on resume! calls=%d", len(f.sb.bashCalls))
	}
}

// TestSec164S2_MidTurnContinuationDropsPeerRequester verifies F6:
// A peer-requested turn (EventBotMessage) pausing on budget at iter > 0
// preserves its peer requester across resume so child tasks relay back cleanly.
func TestSec164S2_MidTurnContinuationDropsPeerRequester(t *testing.T) {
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
								"arguments": `{"title":"subwork","description":"subwork desc","mode":"one_off","prompt":"do the subwork"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":20}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	peerBot, err := f.st.CreateBot(ctx, model.Bot{
		PodID:       f.pod.ID,
		Name:        "peer-a",
		DisplayName: "Peer A",
		LLMModelID:  f.modelB.ID,
	})
	if err != nil {
		t.Fatalf("CreateBot peer: %v", err)
	}

	_, _, err = f.eng.deliver(ctx, f.pod, f.bot, deliverSpec{
		eventType:     model.EventBotMessage,
		content:       "please do subwork for me",
		sender:        peerBot.Name,
		senderPodID:   f.pod.ID,
		senderPodSlug: f.pod.Slug,
		hopCount:      1,
		chainID:       "chain-peer-1",
	})
	if err != nil {
		t.Fatalf("deliver peer message: %v", err)
	}

	waitUntil(t, 5*time.Second, "bot B paused mid-turn", func() bool {
		p, _ := f.st.GetBotBudgetPause(ctx, f.bot.ID)
		b, _ := f.st.GetBot(ctx, f.bot.ID)
		return p != nil && b.State == model.BotStatePausedBudget
	})

	_, _ = f.st.UpdateLLMGrantBudget(ctx, f.owner.ID, f.modelA.ID, f.grantee.ID, 50000, model.BudgetPeriodDay)
	f.eng.ResumeBudgetPausedForGrant(ctx, f.grantee.ID, f.modelA.ID)

	waitUntil(t, 5*time.Second, "bot B started task after resume", func() bool {
		tasks, _ := f.st.ListTasksByParent(ctx, f.bot.ID)
		return len(tasks) > 0
	})
	tasks, _ := f.st.ListTasksByParent(ctx, f.bot.ID)
	if tasks[0].TaskRequesterBotID != peerBot.ID {
		t.Fatalf("mid-turn continuation dropped peer requester: TaskRequesterBotID=%q, want %q",
			tasks[0].TaskRequesterBotID, peerBot.ID)
	}
}

// TestSec164S2_ResumeStormAndSweeperUnderRace tests 25 paused bots across UTC
// rollover with 4 concurrent SweepBudgetPauses goroutines under -race.
func TestSec164S2_ResumeStormAndSweeperUnderRace(t *testing.T) {
	ctx := context.Background()
	var completed atomic.Int32
	f := setupBudgetActorFixture(t, func(w http.ResponseWriter, r *http.Request, hit int32) {
		completed.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"storm-%d\"},\"finish_reason\":\"stop\"}]}\n\n", hit)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":10}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	_ = f.st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{{
		SpenderUserID: f.grantee.ID, EndpointOwnerUserID: f.owner.ID, LLMModelID: f.modelA.ID,
		BotID: f.bot.ID, Purpose: model.UsagePurposeTurn, PromptTokens: 900, CompletionTokens: 200,
		Day: "2026-06-10", CreatedAt: time.Date(2026, 6, 10, 10, 0, 0, 0, time.UTC),
	}})

	const numBots = 25
	for i := 0; i < numBots; i++ {
		b, err := f.st.CreateBot(ctx, model.Bot{
			PodID:       f.pod.ID,
			Name:        fmt.Sprintf("storm-%d", i),
			DisplayName: fmt.Sprintf("Storm %d", i),
			LLMModelID:  f.modelA.ID,
		})
		if err != nil {
			t.Fatalf("CreateBot %d: %v", i, err)
		}
		_, _ = f.eng.SendUserMessage(ctx, b.ID, "alice", fmt.Sprintf("go %d", i))
	}

	waitUntil(t, 10*time.Second, "all 25 bots paused", func() bool {
		pauses, _ := f.st.ListBotBudgetPauses(ctx)
		return len(pauses) == numBots
	})
	if completed.Load() != 0 {
		t.Fatalf("expected 0 upstream LLM hits while paused, got %d", completed.Load())
	}

	f.clockMu.Lock()
	*f.now = time.Date(2026, 6, 11, 0, 0, 1, 0, time.UTC)
	f.clockMu.Unlock()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.eng.SweepBudgetPauses(ctx)
		}()
	}
	wg.Wait()

	waitUntil(t, 10*time.Second, "all 25 bots completed after rollover", func() bool {
		return completed.Load() == numBots
	})
}
