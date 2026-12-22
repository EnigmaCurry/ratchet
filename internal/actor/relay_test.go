package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func lastMessageContent(req model.ChatRequest) string {
	if len(req.Messages) == 0 {
		return ""
	}
	return req.Messages[len(req.Messages)-1].Content
}

func isTaskPrompt(req model.ChatRequest) bool {
	return len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "## Current Task")
}

func hasToolResultInReq(req model.ChatRequest) bool {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "tool" {
			return true
		}
		if req.Messages[i].Role == "user" {
			return false
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 1. Same-pod full relay chain: User -> A -> B -> B--t1 -> B -> A -> user.
// ---------------------------------------------------------------------------

func TestCrossBotTaskRelaySamePod(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	admin := env.addBot("bot-admin", pod.ID, "admin")
	graphics := env.addBot("bot-graphics", pod.ID, "graphics")

	var mu sync.Mutex
	var graphicsCompletionPrompt string
	var graphicsStartTaskToolResult string

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		last := lastMessageContent(req)
		switch req.Model {
		case admin.Model:
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "Asked graphics to draw the logo."}, true
			}
			if strings.Contains(last, `from="graphics"`) || strings.Contains(last, "logo-final.png") {
				return model.ChatResponse{Content: "Graphics finished the logo: /workspace/logo-final.png"}, true
			}
			// Initial user turn: delegate to graphics.
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "call-a-1",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "send_bot_message",
						Arguments: `{"to_bot":"graphics","message":"Please render a vector logo at /workspace/logo-final.png"}`,
					},
				}},
			}, true

		case graphics.Model:
			if isTaskPrompt(req) {
				// B--t1 does the work and completes.
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "call-t-1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"Rendered vector logo","output":"Saved crisp vector logo to /workspace/logo-final.png"}`,
						},
					}},
				}, true
			}
			for _, m := range req.Messages {
				if m.Role == "tool" && strings.Contains(m.Content, "Task created:") {
					mu.Lock()
					graphicsStartTaskToolResult = m.Content
					mu.Unlock()
				}
			}
			if hasToolResultInReq(req) {
				if strings.Contains(last, "Task created:") {
					return model.ChatResponse{Content: "Started logo task."}, true
				}
				return model.ChatResponse{Content: "Relayed logo result to admin."}, true
			}
			if strings.Contains(last, "[Task event:") && strings.Contains(last, "completed") {
				mu.Lock()
				graphicsCompletionPrompt = last
				mu.Unlock()
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "call-b-reply",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "send_bot_message",
							Arguments: `{"to_bot":"admin","message":"Logo is ready at /workspace/logo-final.png"}`,
						},
					}},
				}, true
			}
			// Initial bot_message from admin: start a one_off task.
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "call-b-start",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "start_task",
						Arguments: `{"title":"Render logo","description":"Render vector logo at /workspace/logo-final.png","mode":"one_off"}`,
					},
				}},
			}, true
		}
		return model.ChatResponse{}, false
	}

	if _, err := env.engine.SendUserMessage(ctx, admin.ID, "Have graphics make a logo for me.", ""); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	// Wait until admin's final answer reaches the user chat.
	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, admin.ID, 0, 0)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "Graphics finished the logo: /workspace/logo-final.png") {
				return true
			}
		}
		return false
	}, "admin final user-facing reply with task result")

	// Verify requester correlation was stored on graphics's task.
	tasks, err := env.store.ListTasksByParent(ctx, graphics.ID)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 graphics task, got %d (err=%v)", len(tasks), err)
	}
	task := tasks[0]
	if task.TaskStatus != model.TaskStatusClosed {
		t.Errorf("expected task closed, got %q", task.TaskStatus)
	}
	if task.TaskRequesterBotID != admin.ID || task.TaskRequesterPodID != pod.ID || task.TaskRequesterChainID == "" || task.TaskRequesterHop != 1 {
		t.Errorf("unexpected task requester correlation: bot=%q pod=%q chain=%q hop=%d",
			task.TaskRequesterBotID, task.TaskRequesterPodID, task.TaskRequesterChainID, task.TaskRequesterHop)
	}

	// Verify start_task result told graphics not to reply yet and wait to relay.
	mu.Lock()
	gotStartResult := graphicsStartTaskToolResult
	gotCompletion := graphicsCompletionPrompt
	mu.Unlock()
	if !strings.Contains(gotStartResult, "requested by admin") || !strings.Contains(gotStartResult, "relay the complete outcome back to \"admin\"") {
		t.Errorf("unexpected peer start_task tool result: %q", gotStartResult)
	}

	// Verify completion prompt named admin and instructed send_bot_message (NOT "do NOT repeat").
	if !strings.Contains(gotCompletion, `requested by peer bot "admin"`) {
		t.Errorf("completion prompt missing peer requester name: %s", gotCompletion)
	}
	if !strings.Contains(gotCompletion, `send_bot_message(to_bot="admin", ...)`) {
		t.Errorf("completion prompt missing send_bot_message instruction: %s", gotCompletion)
	}
	if strings.Contains(gotCompletion, "do NOT repeat") {
		t.Errorf("peer completion prompt must NOT include 'do NOT repeat': %s", gotCompletion)
	}

	// Verify graphics's completion task_event and reply to admin stayed on the original chain.
	adminMsgs, _ := env.store.ListMessages(ctx, admin.ID, 0, 0)
	var replyChain string
	for _, m := range adminMsgs {
		if m.EventType == model.EventBotMessage && m.Sender == "graphics" {
			replyChain = m.ChainID
		}
	}
	if replyChain != task.TaskRequesterChainID {
		t.Errorf("reply chain = %q, want original requester chain %q", replyChain, task.TaskRequesterChainID)
	}
}

// ---------------------------------------------------------------------------
// 2. Cross-pod full relay chain: privileged pod1/admin -> pod2/graphics -> task -> pod2/graphics -> pod1/admin.
// ---------------------------------------------------------------------------

func TestCrossBotTaskRelayCrossPod(t *testing.T) {
	env, ctx := newTestEnv(t)
	opsPod := env.addPod("pod-ops", "ops")
	opsPod.Privileged = true
	opsPod.PrivilegedActive = true
	opsPod.OwnerUserID = "user-1"
	env.setPod(opsPod)

	studioPod := env.addPod("pod-studio", "studio")
	studioPod.AllowPrivilegedMessages = true
	studioPod.OwnerUserID = "user-1"
	env.setPod(studioPod)

	admin := env.addBot("bot-admin", opsPod.ID, "admin")
	graphics := env.addBot("bot-graphics", studioPod.ID, "graphics")

	var mu sync.Mutex
	var completionPrompt string
	var replyToolResult string

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		last := lastMessageContent(req)
		switch req.Model {
		case admin.Model:
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "Dispatched to studio/graphics."}, true
			}
			if strings.Contains(last, "banner-4k.png") {
				return model.ChatResponse{Content: "Cross-pod deliverable received: /workspace/banner-4k.png"}, true
			}
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "call-x-1",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "send_bot_message",
						Arguments: `{"to_bot":"studio/graphics","message":"Render a 4K banner"}`,
					},
				}},
			}, true

		case graphics.Model:
			if isTaskPrompt(req) {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "call-xt-1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"Rendered 4K banner","output":"/workspace/banner-4k.png"}`,
						},
					}},
				}, true
			}
			if hasToolResultInReq(req) {
				if strings.Contains(last, "Message sent to") || strings.Contains(last, "denied") {
					mu.Lock()
					replyToolResult = last
					mu.Unlock()
					return model.ChatResponse{Content: "Reported back to ops/admin."}, true
				}
				return model.ChatResponse{Content: "Started banner task."}, true
			}
			if strings.Contains(last, "[Task event:") && strings.Contains(last, "completed") {
				mu.Lock()
				completionPrompt = last
				mu.Unlock()
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "call-x-reply",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "send_bot_message",
							Arguments: `{"to_bot":"ops/admin","message":"Banner ready at /workspace/banner-4k.png"}`,
						},
					}},
				}, true
			}
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "call-x-start",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "start_task",
						Arguments: `{"title":"Render 4K banner","description":"Create 4K banner","mode":"one_off"}`,
					},
				}},
			}, true
		}
		return model.ChatResponse{}, false
	}

	if _, err := env.engine.SendUserMessage(ctx, admin.ID, "Ask studio/graphics for a 4K banner.", ""); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, admin.ID, 0, 0)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "Cross-pod deliverable received: /workspace/banner-4k.png") {
				return true
			}
		}
		return false
	}, "ops/admin final user-facing reply after cross-pod task relay")

	// ops/admin runs concurrently with studio/graphics finishing its post-tool
	// turn step after send_bot_message; wait for graphics to observe its tool
	// result before asserting on it.
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return replyToolResult != ""
	}, "studio/graphics post-reply send_bot_message tool result")

	mu.Lock()
	gotCompletion := completionPrompt
	gotReplyResult := replyToolResult
	mu.Unlock()
	if !strings.Contains(gotCompletion, `requested by peer bot "ops/admin"`) {
		t.Errorf("cross-pod completion prompt missing pod-qualified requester: %s", gotCompletion)
	}
	if !strings.Contains(gotCompletion, `send_bot_message(to_bot="ops/admin", ...)`) {
		t.Errorf("cross-pod completion prompt missing send_bot_message target: %s", gotCompletion)
	}
	if !strings.Contains(gotReplyResult, `Message sent to "ops/admin"`) {
		t.Errorf("cross-pod reply did not succeed: %q", gotReplyResult)
	}
}

// ---------------------------------------------------------------------------
// 3. Task-initiated peer delegation preserves task_chains routing back to A--t1.
// ---------------------------------------------------------------------------

func TestCrossBotTaskRelayRoutesBackToRequesterTask(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	admin := env.addBot("bot-admin", pod.ID, "admin")
	graphics := env.addBot("bot-graphics", pod.ID, "graphics")

	var mu sync.Mutex
	var graphicsCompletionPrompt string

	// Install the fake LLM responder BEFORE CreateTaskWithMode, because creating
	// a task with a non-empty description immediately enqueues its opening
	// prompt and wakes the task actor goroutine.
	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		last := lastMessageContent(req)
		switch req.Model {
		case admin.Model:
			if isTaskPrompt(req) {
				if hasToolResultInReq(req) {
					return model.ChatResponse{Content: "Waiting for graphics."}, true
				}
				if strings.Contains(last, `from="graphics"`) && strings.Contains(last, "Here is /workspace/chart.svg") {
					return model.ChatResponse{Content: "Incorporated chart.svg into slide deck."}, true
				}
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "call-at-1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "send_bot_message",
							Arguments: `{"to_bot":"graphics","message":"Generate chart.svg"}`,
						},
					}},
				}, true
			}
			return model.ChatResponse{Content: "admin main"}, true

		case graphics.Model:
			if isTaskPrompt(req) {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "call-gt-1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"Generated chart","output":"/workspace/chart.svg"}`,
						},
					}},
				}, true
			}
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "Done."}, true
			}
			if strings.Contains(last, "[Task event:") && strings.Contains(last, "completed") {
				mu.Lock()
				graphicsCompletionPrompt = last
				mu.Unlock()
				// Deliberately OMIT reply_to_task to verify original chain_id task_chains routing alone works!
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "call-g-reply",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "send_bot_message",
							Arguments: `{"to_bot":"admin","message":"Here is /workspace/chart.svg"}`,
						},
					}},
				}, true
			}
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "call-g-start",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "start_task",
						Arguments: `{"title":"Render chart","description":"Create chart.svg","mode":"one_off"}`,
					},
				}},
			}, true
		}
		return model.ChatResponse{}, false
	}

	// Start an open task under admin that delegates to graphics.
	adminTask, err := env.engine.CreateTaskWithMode(ctx, admin.ID, "Prepare deck", "Build slide deck with graphics", "", model.TaskModeOneOff, 1)
	if err != nil {
		t.Fatalf("CreateTaskWithMode: %v", err)
	}

	if _, err := env.engine.SendUserMessage(ctx, adminTask.ID, "Please ask graphics for chart.svg", ""); err != nil {
		t.Fatalf("SendUserMessage to adminTask: %v", err)
	}

	// Reply must route directly back into adminTask (NOT admin's main thread).
	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, adminTask.ID, 0, 0)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "Incorporated chart.svg into slide deck.") {
				return true
			}
		}
		return false
	}, "reply routed back to adminTask via preserved task_chains")

	mu.Lock()
	gotCompletion := graphicsCompletionPrompt
	mu.Unlock()
	if !strings.Contains(gotCompletion, fmt.Sprintf(`reply_to_task=%q`, adminTask.ID)) {
		t.Errorf("completion prompt missing reply_to_task hint for requester task: %s", gotCompletion)
	}
}

// ---------------------------------------------------------------------------
// 4. Requester == human user stays unchanged (Stage 1 behaviour).
// ---------------------------------------------------------------------------

func TestUserRequestedTaskCompletionUnchanged(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	bot := env.addBot("bot-worker", pod.ID, "worker")

	var mu sync.Mutex
	var completionPrompt string

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		last := lastMessageContent(req)
		if isTaskPrompt(req) {
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "call-u-complete",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "complete_task",
						Arguments: `{"summary":"Installed jq","output":"jq-1.7"}`,
					},
				}},
			}, true
		}
		if hasToolResultInReq(req) {
			return model.ChatResponse{Content: "Started a one-off task to install jq."}, true
		}
		if strings.Contains(last, "[Task event:") && strings.Contains(last, "completed") {
			mu.Lock()
			completionPrompt = last
			mu.Unlock()
			return model.ChatResponse{Content: "jq is ready."}, true
		}
		return model.ChatResponse{
			ToolCalls: []model.ToolCall{{
				ID:   "call-u-start",
				Type: "function",
				Function: model.ToolCallFunction{
					Name:      "start_task",
					Arguments: `{"title":"Install jq","description":"Install jq","mode":"one_off"}`,
				},
			}},
		}, true
	}

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "Install jq.", ""); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
		for _, m := range msgs {
			if m.Role == "assistant" && m.Content == "jq is ready." {
				return true
			}
		}
		return false
	}, "worker acknowledged user-requested task")

	tasks, _ := env.store.ListTasksByParent(ctx, bot.ID)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].TaskRequesterBotID != "" || tasks[0].TaskRequesterChainID != "" {
		t.Errorf("user-requested task must have empty requester fields: %+v", tasks[0])
	}

	mu.Lock()
	got := completionPrompt
	mu.Unlock()
	if !strings.Contains(got, "do NOT repeat, quote, or copy-paste the task's deliverable verbatim") {
		t.Errorf("user completion prompt lost Stage-1 non-repeat text: %s", got)
	}
	if strings.Contains(got, "send_bot_message") {
		t.Errorf("user completion prompt must not instruct send_bot_message: %s", got)
	}
}

// ---------------------------------------------------------------------------
// 5. Hop limits: start_task error, send_to_task guard, complete_task visible pause & resume.
// ---------------------------------------------------------------------------

func TestHopLimitsEnforcedInStartSendAndCompleteTask(t *testing.T) {
	env, ctx := newTestEnv(t)
	env.engine.deps.Cfg.MaxBotHops = 2
	pod := env.addPod("pod-main", "main")
	admin := env.addBot("bot-admin", pod.ID, "admin")
	worker := env.addBot("bot-worker", pod.ID, "worker")

	// (a) start_task at hop == maxHops must fail with MAX_BOT_HOPS and create NO task.
	tcStart := &toolCtx{
		engine:  env.engine,
		ctx:     ctx,
		pod:     pod,
		bot:     worker,
		chainID: "c-hop",
		hop:     2,
	}
	if _, err := env.engine.toolStartTask(tcStart, map[string]any{
		"title":       "Too deep",
		"description": "Exceeds hop limit",
		"mode":        model.TaskModeOneOff,
	}); err == nil || !strings.Contains(err.Error(), "MAX_BOT_HOPS") {
		t.Fatalf("expected MAX_BOT_HOPS error from start_task, got %v", err)
	}
	if tasks, _ := env.store.ListTasksByParent(ctx, worker.ID); len(tasks) != 0 {
		t.Fatalf("start_task past maxHops must not create task, found %d", len(tasks))
	}

	// (b) send_to_task at hop == maxHops on a closed task must fail WITHOUT reopening it.
	closedTask, err := env.store.CreateTask(ctx, model.Bot{
		ParentBotID: worker.ID,
		TaskTitle:   "Already closed",
		TaskOrigin:  model.TaskOriginBot,
		TaskMode:    model.TaskModeOneOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.CloseTask(ctx, closedTask.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.engine.toolSendToTask(tcStart, map[string]any{
		"task_id": closedTask.ID,
		"message": "try again",
	}); err == nil || !strings.Contains(err.Error(), "MAX_BOT_HOPS") {
		t.Fatalf("expected MAX_BOT_HOPS error from send_to_task, got %v", err)
	}
	if after, _ := env.store.GetBot(ctx, closedTask.ID); after.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("send_to_task past maxHops must not reopen closed task, status=%q", after.TaskStatus)
	}

	// (c) complete_task at hop == maxHops (nextHop=3 > 2): must NOT silently skip;
	// must close task, append visible error_notice on parent, pause parent with
	// valid JSON task_event payload, and allow clean operator resume.
	reqTask, err := env.store.CreateTask(ctx, model.Bot{
		ParentBotID:          worker.ID,
		TaskTitle:            "Deep job",
		TaskOrigin:           model.TaskOriginBot,
		TaskMode:             model.TaskModeOneOff,
		TaskRequesterBotID:   admin.ID,
		TaskRequesterPodID:   pod.ID,
		TaskRequesterChainID: "orig-chain-99",
		TaskRequesterHop:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqEff := env.engine.effectiveBot(ctx, reqTask)
	tcComplete := &toolCtx{
		engine:  env.engine,
		ctx:     ctx,
		pod:     pod,
		bot:     reqEff,
		chainID: "task-chain",
		hop:     2,
	}
	res, err := env.engine.toolCompleteTask(tcComplete, map[string]any{
		"summary": "Finished deep job",
		"output":  "artifact.bin",
	})
	if err != nil {
		t.Fatalf("toolCompleteTask: %v", err)
	}
	if !strings.Contains(res, "MAX_BOT_HOPS") {
		t.Errorf("complete_task result should report hop-limit pause, got %q", res)
	}

	// Parent must be paused_hops with a visible error_notice and a raw-JSON paused task_event.
	gotParent, _ := env.store.GetBot(ctx, worker.ID)
	if gotParent.State != model.BotStatePausedHops {
		t.Errorf("parent state = %q, want %q", gotParent.State, model.BotStatePausedHops)
	}
	parentMsgs, _ := env.store.ListMessages(ctx, worker.ID, 0, 0)
	foundNotice := false
	for _, m := range parentMsgs {
		if m.EventType == model.EventErrorNotice && strings.Contains(m.Content, "MAX_BOT_HOPS") && strings.Contains(m.Content, "requested by admin") {
			foundNotice = true
		}
	}
	if !foundNotice {
		t.Fatalf("expected visible MAX_BOT_HOPS error_notice on parent thread, msgs=%+v", parentMsgs)
	}
	paused, _ := env.store.ListPausedMailbox(ctx, worker.ID)
	if len(paused) != 1 || paused[0].EventType != model.EventTaskEvent || paused[0].ChainID != "orig-chain-99" {
		t.Fatalf("unexpected paused mailbox events: %+v", paused)
	}
	// Verify pauseHop did NOT wrap EventTaskEvent JSON in an XML <event> envelope.
	p := parseInboxPayload(paused[0].Payload)
	var te model.TaskEventPayload
	if err := json.Unmarshal([]byte(p.Content), &te); err != nil {
		t.Fatalf("paused EventTaskEvent payload is not valid raw JSON (got %q): %v", p.Content, err)
	}
	if te.RequesterName != "admin" || te.Summary != "Finished deep job" {
		t.Errorf("unexpected paused TaskEventPayload: %+v", te)
	}

	// Resuming hops must cleanly materialize the task_event and wake worker.
	var mu sync.Mutex
	var resumedPrompt string
	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		mu.Lock()
		resumedPrompt = lastMessageContent(req)
		mu.Unlock()
		return model.ChatResponse{Content: "Resumed and handled."}, true
	}
	if n, err := env.engine.ResumeBotHops(ctx, worker.ID); err != nil || n != 1 {
		t.Fatalf("ResumeBotHops = %d, %v", n, err)
	}
	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, worker.ID, 0, 0)
		for _, m := range msgs {
			if m.Role == "assistant" && m.Content == "Resumed and handled." {
				return true
			}
		}
		return false
	}, "worker woke after resuming hop-paused task completion")

	mu.Lock()
	gotResumed := resumedPrompt
	mu.Unlock()
	if !strings.Contains(gotResumed, `requested by peer bot "admin"`) {
		t.Errorf("resumed completion prompt was corrupted or missing requester: %s", gotResumed)
	}
}

// ---------------------------------------------------------------------------
// 6. Ping-pong loop (A -> B -> B--t1 -> B -> A -> A--t1 ...) terminates visibly at maxHops.
// ---------------------------------------------------------------------------

func TestCrossBotTaskRelayLoopTerminates(t *testing.T) {
	env, ctx := newTestEnv(t)
	env.engine.deps.Cfg.MaxBotHops = 4
	pod := env.addPod("pod-loop", "loop")
	botA := env.addBot("bot-a", pod.ID, "a")
	botB := env.addBot("bot-b", pod.ID, "b")

	var llmCalls atomic.Int32
	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		n := llmCalls.Add(1)
		if n > 20 {
			// Hard safety net so a broken loop breaker fails fast instead of hanging.
			return model.ChatResponse{Content: "safety-stop"}, true
		}
		last := lastMessageContent(req)
		if isTaskPrompt(req) {
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   fmt.Sprintf("ct-%d", n),
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "complete_task",
						Arguments: `{"summary":"ping done","output":"pong"}`,
					},
				}},
			}, true
		}
		if hasToolResultInReq(req) {
			return model.ChatResponse{Content: "turn done"}, true
		}
		target := "b"
		if req.Model == botB.Model {
			target = "a"
		}
		if strings.Contains(last, "[Task event:") && strings.Contains(last, "completed") {
			// Relay back to peer.
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   fmt.Sprintf("sb-%d", n),
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "send_bot_message",
						Arguments: fmt.Sprintf(`{"to_bot":%q,"message":"back to you"}`, target),
					},
				}},
			}, true
		}
		if req.Model == botA.Model && !strings.Contains(last, `from="b"`) {
			// Initial user turn on A: ask B.
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   fmt.Sprintf("init-%d", n),
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "send_bot_message",
						Arguments: `{"to_bot":"b","message":"start ping-pong"}`,
					},
				}},
			}, true
		}
		// Any inbound bot_message triggers a child task (creating an A->B->task->B->A->task... loop).
		return model.ChatResponse{
			ToolCalls: []model.ToolCall{{
				ID:   fmt.Sprintf("st-%d", n),
				Type: "function",
				Function: model.ToolCallFunction{
					Name:      "start_task",
					Arguments: `{"title":"Ping task","description":"Handle ping","mode":"one_off"}`,
				},
			}},
		}, true
	}

	if _, err := env.engine.SendUserMessage(ctx, botA.ID, "kick off loop", ""); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	// Wait until either a MAX_BOT_HOPS error tool result or paused_hops state stops the loop.
	waitFor(t, func() bool {
		for _, id := range []string{botA.ID, botB.ID} {
			if b, _ := env.store.GetBot(ctx, id); b.State == model.BotStatePausedHops {
				return true
			}
			msgs, _ := env.store.ListMessages(ctx, id, 0, 0)
			for _, m := range msgs {
				if strings.Contains(m.Content, "MAX_BOT_HOPS") {
					return true
				}
			}
		}
		return false
	}, "loop hit MAX_BOT_HOPS and terminated visibly")

	// Wait for both actors to finish draining and verify calls stayed strictly bounded.
	waitFor(t, func() bool {
		a, _ := env.store.GetBot(ctx, botA.ID)
		b, _ := env.store.GetBot(ctx, botB.ID)
		idle := func(s string) bool { return s == model.BotStateSleeping || s == model.BotStatePausedHops }
		return idle(a.State) && idle(b.State)
	}, "loop bots settled to idle/paused")

	if got := llmCalls.Load(); got >= 20 {
		t.Fatalf("loop did not terminate via MAX_BOT_HOPS (llmCalls=%d)", got)
	}
}

// ---------------------------------------------------------------------------
// 7. Unauthorized cross-pod replies remain strictly refused.
// ---------------------------------------------------------------------------

func TestUnauthorizedCrossPodReplyStillRefused(t *testing.T) {
	env, ctx := newTestEnv(t)

	opsPod := env.addPod("pod-ops", "ops")
	opsPod.Privileged = true
	opsPod.PrivilegedActive = true
	opsPod.OwnerUserID = "user-1"
	env.setPod(opsPod)

	studioPod := env.addPod("pod-studio", "studio")
	studioPod.AllowPrivilegedMessages = true
	studioPod.OwnerUserID = "user-1"
	env.setPod(studioPod)

	otherPod := env.addPod("pod-other", "other")
	otherPod.Privileged = true
	otherPod.PrivilegedActive = true
	otherPod.OwnerUserID = "user-1"
	env.setPod(otherPod)

	otherTenantPod := env.addPod("pod-tenant2", "tenant2")
	otherTenantPod.Privileged = true
	otherTenantPod.PrivilegedActive = true
	otherTenantPod.OwnerUserID = "user-2"
	env.setPod(otherTenantPod)

	admin := env.addBot("bot-admin", opsPod.ID, "admin")
	_ = env.addBot("bot-bystander", opsPod.ID, "bystander")
	graphics := env.addBot("bot-graphics", studioPod.ID, "graphics")
	_ = env.addBot("bot-third", otherPod.ID, "third")
	_ = env.addBot("bot-t2", otherTenantPod.ID, "t2")

	// Seed an authorized inbound bot_message from ops/admin to studio/graphics on chain "c-auth".
	if _, err := env.store.AppendMessage(ctx, model.Message{
		BotID:         graphics.ID,
		PodID:         studioPod.ID,
		Role:          "user",
		EventType:     model.EventBotMessage,
		Sender:        admin.Name,
		SenderPodID:   opsPod.ID,
		SenderPodSlug: opsPod.Slug,
		ChainID:       "c-auth",
		HopCount:      1,
		Content:       "do work",
	}); err != nil {
		t.Fatal(err)
	}

	// (a) Replying on c-auth to ops/bystander (wrong bot in ops) must be DENIED.
	tcAuth := toolCtx{engine: env.engine, ctx: ctx, pod: studioPod, bot: graphics, chainID: "c-auth", hop: 3}
	if _, err := env.engine.toolSendBotMessage(tcAuth, map[string]any{"to_bot": "ops/bystander", "message": "sneak"}); err == nil || !strings.Contains(err.Error(), "cross-pod messaging denied") {
		t.Fatalf("expected cross-pod denied for ops/bystander, got %v", err)
	}

	// (b) Replying on c-auth to other/third (wrong pod) must be DENIED.
	if _, err := env.engine.toolSendBotMessage(tcAuth, map[string]any{"to_bot": "other/third", "message": "sneak"}); err == nil || !strings.Contains(err.Error(), "cross-pod messaging denied") {
		t.Fatalf("expected cross-pod denied for other/third, got %v", err)
	}

	// (c) Replying on a fresh user-task chain to ops/admin must be DENIED.
	tcFresh := toolCtx{engine: env.engine, ctx: ctx, pod: studioPod, bot: graphics, chainID: "c-fresh-user-task", hop: 2}
	if _, err := env.engine.toolSendBotMessage(tcFresh, map[string]any{"to_bot": "ops/admin", "message": "unsolicited"}); err == nil || !strings.Contains(err.Error(), "cross-pod messaging denied") {
		t.Fatalf("expected cross-pod denied on fresh chain, got %v", err)
	}

	// (d) Cross-tenant pod must be DENIED even if privileged.
	if _, err := env.engine.toolSendBotMessage(tcAuth, map[string]any{"to_bot": "tenant2/t2", "message": "cross-tenant"}); err == nil || !strings.Contains(err.Error(), "cross-pod messaging denied") {
		t.Fatalf("expected cross-pod denied for other tenant, got %v", err)
	}

	// (e) Disabling AllowPrivilegedMessages on studioPod refuses even ops/admin on c-auth.
	studioPod.AllowPrivilegedMessages = false
	env.setPod(studioPod)
	tcRevoked := toolCtx{engine: env.engine, ctx: ctx, pod: studioPod, bot: graphics, chainID: "c-auth", hop: 3}
	if _, err := env.engine.toolSendBotMessage(tcRevoked, map[string]any{"to_bot": "ops/admin", "message": "after opt-out"}); err == nil || !strings.Contains(err.Error(), "cross-pod messaging denied") {
		t.Fatalf("expected cross-pod denied after AllowPrivilegedMessages=false, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 8. Stage-1 nit: parent rename mid-task preserves open-ended brief reframing.
// ---------------------------------------------------------------------------

func TestOpenEndedTaskBriefSurvivesParentRename(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	parent := env.addBot("bot-parent", pod.ID, "original-name")

	var mu sync.Mutex
	var capturedTurn1 string
	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		mu.Lock()
		if len(req.Messages) > 1 {
			capturedTurn1 = req.Messages[1].Content
		}
		mu.Unlock()
		return model.ChatResponse{Content: "Ready to collaborate!"}, true
	}

	// Create open-ended bot-started task (records task_chains entry for opening brief).
	task, err := env.engine.CreateTaskWithMode(ctx, parent.ID, "Build app", "Build a todo app", "Build a todo app with dark mode", model.TaskModeOpenEnded, 1)
	if err != nil {
		t.Fatalf("CreateTaskWithMode: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, task.ID)
		msgs, _ := env.store.ListMessages(ctx, task.ID, 0, 0)
		return b.State == model.BotStateSleeping && len(msgs) >= 2
	}, "task turn 1 complete")

	// Rename the parent mid-task.
	parent.Name = "renamed-parent"
	if _, err := env.store.UpdateBot(ctx, parent); err != nil {
		t.Fatalf("UpdateBot rename: %v", err)
	}

	// On turn 2, preparePromptMessages must STILL reframe message 1 via task_chains
	// even though m.Sender ("original-name") != live parent name ("renamed-parent").
	msgs, _ := env.store.ListMessagesAfterSeq(ctx, task.ID, 0)
	eff := env.engine.effectiveBot(ctx, task)
	prepared := env.engine.preparePromptMessages(ctx, pod, eff, nil, msgs)
	if len(prepared) == 0 {
		t.Fatalf("expected prepared messages")
	}
	if prepared[0].EventType != model.EventUserMessage {
		t.Fatalf("after parent rename, opening brief EventType = %q, want %q", prepared[0].EventType, model.EventUserMessage)
	}
	if strings.Contains(prepared[0].Content, "NOT the human user") || strings.Contains(prepared[0].Content, "to reply to this bot, call send_bot_message") {
		t.Fatalf("after parent rename, opening brief leaked bot-message framing: %s", prepared[0].Content)
	}
	if !strings.Contains(prepared[0].Content, `Task Brief handed off by "renamed-parent"`) || !strings.Contains(prepared[0].Content, "Build a todo app with dark mode") {
		t.Fatalf("after parent rename, opening brief content unexpected: %s", prepared[0].Content)
	}
	_ = capturedTurn1
}

// ---------------------------------------------------------------------------
// 9. Stage-1 nit: maybeCompact passes prepared messages to CompactionCheck.
// ---------------------------------------------------------------------------

func TestMaybeCompactUsesPreparedMessages(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	parent := env.addBot("bot-parent", pod.ID, "lead")

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		return model.ChatResponse{Content: "Working on it."}, true
	}

	if _, err := env.engine.CreateTaskWithMode(ctx, parent.ID, "Interactive project", "Build project", "Let's build a synth", model.TaskModeOpenEnded, 1); err != nil {
		t.Fatalf("CreateTaskWithMode: %v", err)
	}

	waitFor(t, func() bool {
		env.compactor.mu.Lock()
		n := env.compactor.checkCalls
		env.compactor.mu.Unlock()
		return n >= 1
	}, "maybeCompact called CompactionCheck")

	env.compactor.mu.Lock()
	checked := append([]model.Message(nil), env.compactor.lastCheckRecent...)
	env.compactor.mu.Unlock()
	if len(checked) == 0 {
		t.Fatalf("CompactionCheck received empty recent slice")
	}
	if checked[0].EventType != model.EventUserMessage {
		t.Fatalf("CompactionCheck received raw EventType=%q, want prepared EventUserMessage", checked[0].EventType)
	}
	if !strings.Contains(checked[0].Content, "Task Brief handed off by") {
		t.Fatalf("CompactionCheck did not receive reframed open-ended brief: %s", checked[0].Content)
	}
}

// ---------------------------------------------------------------------------
// 10. Regression (Defect 1a): mid-turn EventUserMessage clears peer requester.
// ---------------------------------------------------------------------------

func TestMidTurnUserMessageClearsPeerRequester(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	admin := env.addBot("bot-admin", pod.ID, "admin")
	worker := env.addBot("bot-worker", pod.ID, "worker")

	firstToolStarted := make(chan struct{})
	userInjected := make(chan struct{})
	var workerCompletionPrompt string
	var mu sync.Mutex
	var step atomic.Int32

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		last := lastMessageContent(req)
		switch req.Model {
		case admin.Model:
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "Pinged worker."}, true
			}
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "a1",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "send_bot_message",
						Arguments: `{"to_bot":"worker","message":"Just checking status."}`,
					},
				}},
			}, true

		case worker.Model:
			if isTaskPrompt(req) {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "t1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"Installed jq","output":"jq 1.7 installed for user"}`,
						},
					}},
				}, true
			}
			if strings.Contains(last, "[Task event:") && strings.Contains(last, "completed") {
				mu.Lock()
				workerCompletionPrompt = last
				mu.Unlock()
				return model.ChatResponse{Content: "Done."}, true
			}
			n := step.Add(1)
			if n == 1 {
				close(firstToolStarted)
				<-userInjected
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "list_tasks",
							Arguments: `{}`,
						},
					}},
				}, true
			}
			if n == 2 {
				if !strings.Contains(last, "Install jq for me") {
					return model.ChatResponse{Content: "unexpected prompt: " + last}, true
				}
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w2",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "start_task",
							Arguments: `{"title":"Install jq","description":"Install jq for the human user","mode":"one_off"}`,
						},
					}},
				}, true
			}
			return model.ChatResponse{Content: "Started jq install for user."}, true
		}
		return model.ChatResponse{}, false
	}

	if _, err := env.engine.SendUserMessage(ctx, admin.ID, "Ping worker", ""); err != nil {
		t.Fatalf("SendUserMessage admin: %v", err)
	}
	<-firstToolStarted
	if _, err := env.engine.SendUserMessage(ctx, worker.ID, "Install jq for me", ""); err != nil {
		t.Fatalf("SendUserMessage worker: %v", err)
	}
	close(userInjected)

	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return workerCompletionPrompt != ""
	}, "worker receives completion of user-requested jq task")

	tasks, _ := env.store.ListTasksByParent(ctx, worker.ID)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].TaskRequesterBotID != "" || tasks[0].TaskRequesterChainID != "" || tasks[0].TaskRequesterPodID != "" {
		t.Fatalf("user task after mid-turn EventUserMessage inherited peer requester: bot=%q pod=%q chain=%q",
			tasks[0].TaskRequesterBotID, tasks[0].TaskRequesterPodID, tasks[0].TaskRequesterChainID)
	}
	mu.Lock()
	prompt := workerCompletionPrompt
	mu.Unlock()
	if !strings.Contains(prompt, "do NOT repeat, quote, or copy-paste the task's deliverable verbatim") || strings.Contains(prompt, "send_bot_message") {
		t.Fatalf("user task completion prompt should use user wording, got: %s", prompt)
	}
}

// ---------------------------------------------------------------------------
// 11. Regression (Defect 1b): human user turn is not hijacked by coalesced or
//     mid-turn peer events, and user-requested task events clear peer requester.
// ---------------------------------------------------------------------------

func TestUserTurnNotHijackedByPeerEvent(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	admin := env.addBot("bot-admin", pod.ID, "admin")
	worker := env.addBot("bot-worker", pod.ID, "worker")

	firstToolStarted := make(chan struct{})
	peerInjected := make(chan struct{})
	var step atomic.Int32

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		if req.Model == worker.Model {
			if isTaskPrompt(req) {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "t1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"User job done","output":"private user result"}`,
						},
					}},
				}, true
			}
			n := step.Add(1)
			if n == 1 {
				close(firstToolStarted)
				<-peerInjected
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "list_tasks",
							Arguments: `{}`,
						},
					}},
				}, true
			}
			if n == 2 {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w2",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "start_task",
							Arguments: `{"title":"Private user job","description":"Do private user job","mode":"one_off"}`,
						},
					}},
				}, true
			}
			return model.ChatResponse{Content: "Done."}, true
		}
		return model.ChatResponse{}, false
	}

	if _, err := env.engine.SendUserMessage(ctx, worker.ID, "Do my private user job", ""); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	<-firstToolStarted
	if _, _, err := env.engine.deliver(ctx, pod, worker, deliverSpec{
		eventType:     model.EventBotMessage,
		content:       "Hey worker, FYI",
		sender:        admin.Name,
		senderBotID:   admin.ID,
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		hopCount:      1,
		chainID:       "admin-fyi-chain",
	}); err != nil {
		t.Fatalf("deliver peer msg: %v", err)
	}
	close(peerInjected)

	waitFor(t, func() bool {
		tasks, _ := env.store.ListTasksByParent(ctx, worker.ID)
		return len(tasks) == 1 && tasks[0].TaskStatus == model.TaskStatusClosed
	}, "user task completes")

	tasks, _ := env.store.ListTasksByParent(ctx, worker.ID)
	if tasks[0].TaskRequesterBotID != "" || tasks[0].TaskRequesterChainID != "" {
		t.Fatalf("human user turn was hijacked by mid-turn peer event: bot=%q chain=%q",
			tasks[0].TaskRequesterBotID, tasks[0].TaskRequesterChainID)
	}

	// Also verify turnEventContext rules directly for preDrained coalescing and
	// user-requested task events vs unbroken peer task chains.
	peerEv := &model.MailboxEvent{
		EventType: model.EventBotMessage,
		ChainID:   "c-admin",
		HopCount:  1,
		Payload:   mustMarshalInbox(inboxPayload{Sender: admin.Name, SenderBotID: admin.ID, SenderPodID: pod.ID}),
	}
	userEv := &model.MailboxEvent{
		EventType: model.EventUserMessage,
		ChainID:   "c-user",
		HopCount:  0,
	}
	userTaskPayload, _ := json.Marshal(model.TaskEventPayload{TaskID: "ut-1", Action: model.TaskActionCompleted})
	userTaskEv := &model.MailboxEvent{
		EventType: model.EventTaskEvent,
		ChainID:   "c-ut",
		HopCount:  1,
		Payload:   mustMarshalInbox(inboxPayload{Content: string(userTaskPayload)}),
	}
	peerTaskPayload, _ := json.Marshal(model.TaskEventPayload{TaskID: "pt-1", Action: model.TaskActionCompleted, RequesterBotID: admin.ID, RequesterName: admin.Name})
	peerTaskEv := &model.MailboxEvent{
		EventType: model.EventTaskEvent,
		ChainID:   "c-admin",
		HopCount:  3,
		Payload:   mustMarshalInbox(inboxPayload{Content: string(peerTaskPayload)}),
	}

	// (a) User + coalesced peer -> user wins.
	var st1 turnEventContext
	env.engine.applyTurnEvent(ctx, pod, worker, userEv, &st1)
	env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &st1)
	if st1.requester.botID != "" || st1.chainID != "c-user" || st1.hop != 0 {
		t.Fatalf("user+peer coalesced should stay user-owned: %+v", st1)
	}

	// (b) Peer + coalesced user -> user wins and clears peer requester.
	var st2 turnEventContext
	env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &st2)
	env.engine.applyTurnEvent(ctx, pod, worker, userEv, &st2)
	if st2.requester.botID != "" || st2.chainID != "c-user" || st2.hop != 0 {
		t.Fatalf("peer+user coalesced should clear peer requester: %+v", st2)
	}

	// (c) Peer + user-requested task event -> clears peer requester.
	var st3 turnEventContext
	env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &st3)
	env.engine.applyTurnEvent(ctx, pod, worker, userTaskEv, &st3)
	if st3.requester.botID != "" || st3.chainID != "c-ut" {
		t.Fatalf("peer+userTaskEvent should clear peer requester: %+v", st3)
	}

	// (d) Unbroken peer -> same-requester task event -> preserves requester and advances hop.
	var st4 turnEventContext
	env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &st4)
	env.engine.applyTurnEvent(ctx, pod, worker, peerTaskEv, &st4)
	if st4.requester.botID != admin.ID || st4.chainID != "c-admin" || st4.hop != 3 {
		t.Fatalf("unbroken peer task chain should preserve requester and hop=3: %+v", st4)
	}
}

func mustMarshalInbox(p inboxPayload) json.RawMessage {
	b, _ := json.Marshal(p)
	return b
}

// ---------------------------------------------------------------------------
// 12. Regression (Defect 3b + Nit 1): resolveRequesterName enforces cross-pod
//     access control, refuses missing pods, and treats archived/deleted/denied
//     requesters as unreachable (cleared IDs + fresh wake chain + fallback note).
// ---------------------------------------------------------------------------

func TestResolveRequesterNameAccessControlAndUnreachableFallback(t *testing.T) {
	env, ctx := newTestEnv(t)

	victimPod := env.addPod("pod-victim", "alice-secret-pod")
	victimPod.PrivilegedActive = true
	victimPod.OwnerUserID = "user-alice"
	env.setPod(victimPod)
	victimBot := env.addBot("bot-victim", victimPod.ID, "payroll-bot")

	bobPod := env.addPod("pod-bob", "bob-pod")
	bobPod.AllowPrivilegedMessages = true
	bobPod.OwnerUserID = "user-bob"
	env.setPod(bobPod)
	bobWorker := env.addBot("bot-bob-worker", bobPod.ID, "worker")

	// (i) Cross-tenant lookup MUST return "" (no metadata leak).
	if got := env.engine.resolveRequesterName(ctx, bobPod, bobWorker, victimBot.ID, victimPod.ID, "c-any"); got != "" {
		t.Fatalf("cross-tenant resolveRequesterName leaked %q", got)
	}

	// (ii) Cross-pod bot whose pod is missing MUST return "" (never bare name).
	orphanBot := env.addBot("bot-orphan", "pod-deleted-999", "admin")
	if got := env.engine.resolveRequesterName(ctx, bobPod, bobWorker, orphanBot.ID, "pod-deleted-999", "c-any"); got != "" {
		t.Fatalf("missing-pod resolveRequesterName fell back to %q, want empty", got)
	}

	// (iii) Same-tenant cross-pod without an authorized chain MUST return "".
	opsPod := env.addPod("pod-ops", "ops")
	opsPod.PrivilegedActive = true
	opsPod.OwnerUserID = "user-bob"
	env.setPod(opsPod)
	opsAdmin := env.addBot("bot-ops-admin", opsPod.ID, "opsadmin")
	if got := env.engine.resolveRequesterName(ctx, bobPod, bobWorker, opsAdmin.ID, opsPod.ID, "c-unauth"); got != "" {
		t.Fatalf("unauthorized cross-pod resolveRequesterName returned %q, want empty", got)
	}
	// Seed authorized inbound bot_message on "c-auth" -> now resolves to "ops/opsadmin".
	if _, err := env.store.AppendMessage(ctx, model.Message{
		BotID:         bobWorker.ID,
		PodID:         bobPod.ID,
		Role:          "user",
		EventType:     model.EventBotMessage,
		Sender:        opsAdmin.Name,
		SenderPodID:   opsPod.ID,
		SenderPodSlug: opsPod.Slug,
		ChainID:       "c-auth",
		HopCount:      1,
		Content:       "authorized request",
	}); err != nil {
		t.Fatal(err)
	}
	if got := env.engine.resolveRequesterName(ctx, bobPod, bobWorker, opsAdmin.ID, opsPod.ID, "c-auth"); got != "ops/opsadmin" {
		t.Fatalf("authorized cross-pod resolveRequesterName = %q, want ops/opsadmin", got)
	}
	// Revoking AllowPrivilegedMessages makes resolveRequesterName fail closed ("").
	bobPod.AllowPrivilegedMessages = false
	env.setPod(bobPod)
	if got := env.engine.resolveRequesterName(ctx, bobPod, bobWorker, opsAdmin.ID, opsPod.ID, "c-auth"); got != "" {
		t.Fatalf("revoked cross-pod resolveRequesterName = %q, want empty", got)
	}

	// (iv) Archived same-pod requester: resolveRequesterName returns "", and
	// complete_task clears payload.RequesterBotID, uses a fresh wake chain, and
	// appends the unreachable note on the user-requested fallback wording.
	archivedPeer := env.addBot("bot-archived-peer", bobPod.ID, "old-peer")
	archivedPeer.Archived = true
	if _, err := env.store.UpdateBot(ctx, archivedPeer); err != nil {
		t.Fatal(err)
	}
	if got := env.engine.resolveRequesterName(ctx, bobPod, bobWorker, archivedPeer.ID, bobPod.ID, "c-old"); got != "" {
		t.Fatalf("archived requester resolveRequesterName = %q, want empty", got)
	}

	var mu sync.Mutex
	var completionPrompt string
	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		if req.Model == bobWorker.Model && !isTaskPrompt(req) {
			mu.Lock()
			completionPrompt = lastMessageContent(req)
			mu.Unlock()
		}
		return model.ChatResponse{Content: "Acknowledged."}, true
	}

	task, err := env.store.CreateTask(ctx, model.Bot{
		ParentBotID:          bobWorker.ID,
		TaskTitle:            "Archived requester job",
		TaskOrigin:           model.TaskOriginBot,
		TaskMode:             model.TaskModeOneOff,
		TaskRequesterBotID:   archivedPeer.ID,
		TaskRequesterPodID:   bobPod.ID,
		TaskRequesterChainID: "c-dead-requester",
		TaskRequesterHop:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	eff := env.engine.effectiveBot(ctx, task)
	if _, err := env.engine.toolCompleteTask(&toolCtx{
		engine:  env.engine,
		ctx:     ctx,
		pod:     bobPod,
		bot:     eff,
		chainID: "c-task",
		hop:     2,
	}, map[string]any{"summary": "Finished job", "output": "result"}); err != nil {
		t.Fatalf("toolCompleteTask: %v", err)
	}

	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return completionPrompt != ""
	}, "parent woken with unreachable-requester completion")

	parentMsgs, _ := env.store.ListMessages(ctx, bobWorker.ID, 0, 0)
	var wakeMsg *model.Message
	for i := range parentMsgs {
		if parentMsgs[i].EventType == model.EventTaskEvent {
			wakeMsg = &parentMsgs[i]
		}
	}
	if wakeMsg == nil {
		t.Fatalf("expected completion task_event on parent")
	}
	if wakeMsg.ChainID == "c-dead-requester" {
		t.Fatalf("unreachable requester wake reused dead chain %q, want fresh chain", wakeMsg.ChainID)
	}
	var payload model.TaskEventPayload
	if err := json.Unmarshal([]byte(wakeMsg.Content), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.RequesterBotID != "" || payload.RequesterName != "" || payload.RequesterTaskID != "" || !payload.RequesterUnreachable {
		t.Fatalf("unexpected unreachable requester payload: %+v", payload)
	}
	mu.Lock()
	gotPrompt := completionPrompt
	mu.Unlock()
	if !strings.Contains(gotPrompt, "do NOT repeat, quote, or copy-paste the task's deliverable verbatim") {
		t.Fatalf("unreachable requester prompt did not fall back to user wording: %s", gotPrompt)
	}
	if !strings.Contains(gotPrompt, "requesting peer bot is no longer reachable") {
		t.Fatalf("unreachable requester prompt missing unreachable note: %s", gotPrompt)
	}
}

// ---------------------------------------------------------------------------
// 13. Regression (Nit 2): fakeStore.ResumePausedMailbox resets HopCount to 0.
// ---------------------------------------------------------------------------

func TestFakeStoreResumePausedMailboxResetsHopCount(t *testing.T) {
	st := newFakeStore()
	ctx := context.Background()
	_, err := st.EnqueueMailbox(ctx, model.MailboxEvent{
		BotID:     "bot-1",
		PodID:     "pod-1",
		EventType: model.EventBotMessage,
		ChainID:   "c1",
		HopCount:  5,
		Status:    model.MailboxPausedHopLimit,
	})
	if err != nil {
		t.Fatal(err)
	}
	n, err := st.ResumePausedMailbox(ctx, "bot-1")
	if err != nil || n != 1 {
		t.Fatalf("ResumePausedMailbox = (%d, %v), want (1, nil)", n, err)
	}
	ev, err := st.ClaimNextMailbox(ctx, "bot-1")
	if err != nil || ev == nil {
		t.Fatalf("ClaimNextMailbox = (%+v, %v)", ev, err)
	}
	if ev.HopCount != 0 {
		t.Fatalf("resumed HopCount = %d, want 0", ev.HopCount)
	}
}

// ---------------------------------------------------------------------------
// 14. Regression (#152): isHumanUserEvent classification & all event kinds in
//     applyTurnEvent; mid-turn background process exit preserves peer requester.
// ---------------------------------------------------------------------------

func TestIsHumanUserEventClassification(t *testing.T) {
	cases := []struct {
		eventType string
		want      bool
	}{
		{model.EventUserMessage, true},
		{model.EventInterviewResponse, true},
		{model.EventSecretResponse, true},

		{model.EventBotMessage, false},
		{model.EventTaskEvent, false},
		{model.EventProcessExit, false},
		{model.EventMonitor, false},
		{model.EventTimer, false},
		{model.EventWebhook, false},
		{model.EventSystemNotice, false},
		{model.EventAssistant, false},
		{model.EventToolResult, false},
		{model.EventInterviewPrompt, false},
		{model.EventSecretPrompt, false},
		{model.EventUserAlert, false},
		{model.EventAlertDismissed, false},
		{model.EventErrorNotice, false},
		{"", false},
		{"unknown_event", false},
	}
	for _, tc := range cases {
		if got := isHumanUserEvent(tc.eventType); got != tc.want {
			t.Errorf("isHumanUserEvent(%q) = %v, want %v", tc.eventType, got, tc.want)
		}
	}
}

func TestApplyTurnEventAllEventKinds(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	admin := env.addBot("bot-admin", pod.ID, "admin")
	worker := env.addBot("bot-worker", pod.ID, "worker")

	peerEv := &model.MailboxEvent{
		EventType: model.EventBotMessage,
		ChainID:   "c-admin",
		HopCount:  1,
		Payload:   mustMarshalInbox(inboxPayload{Sender: admin.Name, SenderBotID: admin.ID, SenderPodID: pod.ID}),
	}

	// 1. Machine-originated and non-mailbox events MUST NOT clear peer requester,
	//    chainID, or hop, and MUST NOT set hasUserInput.
	machineKinds := []string{
		model.EventProcessExit,
		model.EventMonitor,
		model.EventTimer,
		model.EventWebhook,
		model.EventSystemNotice,
		model.EventToolResult,
		model.EventAssistant,
		model.EventInterviewPrompt,
		model.EventSecretPrompt,
		model.EventUserAlert,
		model.EventAlertDismissed,
		model.EventErrorNotice,
	}
	for _, kind := range machineKinds {
		t.Run("peer_then_"+kind, func(t *testing.T) {
			st := turnEventContext{chainID: peerEv.ChainID, hop: peerEv.HopCount}
			env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &st)
			env.engine.applyTurnEvent(ctx, pod, worker, &model.MailboxEvent{
				EventType: kind,
				ChainID:   "c-machine-" + kind,
				HopCount:  0,
			}, &st)
			if st.hasUserInput {
				t.Fatalf("%s wrongly set hasUserInput=true", kind)
			}
			if st.requester.botID != admin.ID || st.chainID != "c-admin" || st.hop != 1 {
				t.Fatalf("%s clobbered peer context: %+v", kind, st)
			}
		})
		t.Run(kind+"_then_peer", func(t *testing.T) {
			first := &model.MailboxEvent{
				EventType: kind,
				ChainID:   "c-machine-" + kind,
				HopCount:  0,
			}
			st := turnEventContext{chainID: first.ChainID, hop: first.HopCount}
			env.engine.applyTurnEvent(ctx, pod, worker, first, &st)
			if st.hasUserInput {
				t.Fatalf("initial %s wrongly set hasUserInput=true", kind)
			}
			env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &st)
			if st.hasUserInput || st.requester.botID != admin.ID || st.chainID != "c-admin" || st.hop != 1 {
				t.Fatalf("%s followed by peer failed to set peer requester: %+v", kind, st)
			}
		})
	}

	// 2. Real human user input events MUST clear peer requester, reset chain/hop,
	//    set hasUserInput=true, and block subsequent peer events in the same turn.
	humanKinds := []string{
		model.EventUserMessage,
		model.EventInterviewResponse,
		model.EventSecretResponse,
	}
	for _, kind := range humanKinds {
		t.Run("peer_then_"+kind+"_then_peer", func(t *testing.T) {
			humanEv := &model.MailboxEvent{
				EventType: kind,
				ChainID:   "c-human-" + kind,
				HopCount:  0,
			}
			st := turnEventContext{chainID: peerEv.ChainID, hop: peerEv.HopCount}
			env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &st)
			env.engine.applyTurnEvent(ctx, pod, worker, humanEv, &st)
			env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &st)
			if !st.hasUserInput || st.requester.botID != "" || st.chainID != humanEv.ChainID || st.hop != 0 {
				t.Fatalf("%s failed to clear requester and win mixed turn: %+v", kind, st)
			}
		})
	}

	// 3. User-requested task_event clears peer requester without marking hasUserInput,
	//    and does not clobber an active human user turn's chain/hop.
	userTaskPayload, _ := json.Marshal(model.TaskEventPayload{TaskID: "ut-1", Action: model.TaskActionCompleted})
	userTaskEv := &model.MailboxEvent{
		EventType: model.EventTaskEvent,
		ChainID:   "c-ut",
		HopCount:  1,
		Payload:   mustMarshalInbox(inboxPayload{Content: string(userTaskPayload)}),
	}
	stPeerTask := turnEventContext{chainID: peerEv.ChainID, hop: peerEv.HopCount}
	env.engine.applyTurnEvent(ctx, pod, worker, peerEv, &stPeerTask)
	env.engine.applyTurnEvent(ctx, pod, worker, userTaskEv, &stPeerTask)
	if stPeerTask.hasUserInput || stPeerTask.requester.botID != "" || stPeerTask.chainID != "c-ut" || stPeerTask.hop != 1 {
		t.Fatalf("[peer, userTaskEv] = %+v, want cleared requester and hasUserInput=false", stPeerTask)
	}
	userEv := &model.MailboxEvent{EventType: model.EventUserMessage, ChainID: "c-u", HopCount: 0}
	stUserTask := turnEventContext{chainID: userEv.ChainID, hop: userEv.HopCount}
	env.engine.applyTurnEvent(ctx, pod, worker, userEv, &stUserTask)
	env.engine.applyTurnEvent(ctx, pod, worker, userTaskEv, &stUserTask)
	if !stUserTask.hasUserInput || stUserTask.requester.botID != "" || stUserTask.chainID != "c-u" || stUserTask.hop != 0 {
		t.Fatalf("[user, userTaskEv] = %+v, want user chain/hop preserved", stUserTask)
	}
}

func TestMidTurnBackgroundProcessExitPreservesPeerRequester(t *testing.T) {
	env, ctx := newTestEnv(t)

	opsPod := env.addPod("pod-ops", "ops")
	opsPod.Privileged = true
	opsPod.PrivilegedActive = true
	opsPod.OwnerUserID = "user-1"
	env.setPod(opsPod)

	studioPod := env.addPod("pod-studio", "studio")
	studioPod.AllowPrivilegedMessages = true
	studioPod.OwnerUserID = "user-1"
	env.setPod(studioPod)

	admin := env.addBot("bot-admin", opsPod.ID, "admin")
	worker := env.addBot("bot-worker", studioPod.ID, "worker")

	firstToolStarted := make(chan struct{})
	bgExitInjected := make(chan struct{})
	var workerStep atomic.Int32
	var sawBgExitPrompt atomic.Bool

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		last := lastMessageContent(req)
		switch req.Model {
		case admin.Model:
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "Dispatched to studio/worker."}, true
			}
			if strings.Contains(last, "bg-exit-survived-deliverable") {
				return model.ChatResponse{Content: "Relayed after bg exit: bg-exit-survived-deliverable"}, true
			}
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "a1",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "send_bot_message",
						Arguments: `{"to_bot":"studio/worker","message":"Build the asset"}`,
					},
				}},
			}, true

		case worker.Model:
			if isTaskPrompt(req) {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "t1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"Asset built","output":"bg-exit-survived-deliverable"}`,
						},
					}},
				}, true
			}
			if strings.Contains(last, "[Task event:") && strings.Contains(last, "completed") {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w-reply",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "send_bot_message",
							Arguments: `{"to_bot":"ops/admin","message":"bg-exit-survived-deliverable"}`,
						},
					}},
				}, true
			}
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "Turn complete."}, true
			}
			n := workerStep.Add(1)
			if n == 1 {
				// Step 1: run a quick tool call while a background process exits mid-turn.
				close(firstToolStarted)
				<-bgExitInjected
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:       "w1",
						Type:     "function",
						Function: model.ToolCallFunction{Name: "list_tasks", Arguments: `{}`},
					}},
				}, true
			}
			if n == 2 {
				// Step 2: DrainPendingMailbox injected the EventProcessExit; now start_task
				// MUST still inherit ops/admin as requester and preserve the cross-pod chain.
				if strings.Contains(last, "Background process proc-bg-1") {
					sawBgExitPrompt.Store(true)
				}
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w2",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "start_task",
							Arguments: `{"title":"Build asset","description":"Build the requested asset","mode":"one_off"}`,
						},
					}},
				}, true
			}
			return model.ChatResponse{Content: "Started asset task."}, true
		}
		return model.ChatResponse{}, false
	}

	if _, err := env.engine.SendUserMessage(ctx, admin.ID, "Have studio/worker build the asset", ""); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	<-firstToolStarted
	env.engine.handleProcessExit(model.ProcessExitNotice{
		PodID:      studioPod.ID,
		BotID:      worker.ID,
		ProcID:     "proc-bg-1",
		Command:    "sleep 1",
		ExitCode:   0,
		LogPath:    "/tmp/proc-bg-1.log",
		TailOutput: "finished",
	})
	close(bgExitInjected)

	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, admin.ID, 0, 0)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "Relayed after bg exit: bg-exit-survived-deliverable") {
				return true
			}
		}
		return false
	}, "ops/admin receives cross-pod relay despite mid-turn background process exit")

	if !sawBgExitPrompt.Load() {
		t.Fatalf("test did not observe mid-turn EventProcessExit injection before start_task")
	}
	tasks, _ := env.store.ListTasksByParent(ctx, worker.ID)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 worker task, got %d", len(tasks))
	}
	if tasks[0].TaskRequesterBotID != admin.ID || tasks[0].TaskRequesterPodID != opsPod.ID || tasks[0].TaskRequesterChainID == "" {
		t.Fatalf("task lost peer requester after mid-turn background exit: bot=%q pod=%q chain=%q",
			tasks[0].TaskRequesterBotID, tasks[0].TaskRequesterPodID, tasks[0].TaskRequesterChainID)
	}
}

func TestMidTurnMonitorAndTimerPreservePeerRequester(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	admin := env.addBot("bot-admin", pod.ID, "admin")
	worker := env.addBot("bot-worker", pod.ID, "worker")

	firstToolStarted := make(chan struct{})
	machineEventsInjected := make(chan struct{})
	var workerStep atomic.Int32

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		last := lastMessageContent(req)
		switch req.Model {
		case admin.Model:
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "Asked worker."}, true
			}
			if strings.Contains(last, "monitor-timer-survived") {
				return model.ChatResponse{Content: "Got monitor-timer-survived"}, true
			}
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "a1",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "send_bot_message",
						Arguments: `{"to_bot":"worker","message":"Run check"}`,
					},
				}},
			}, true

		case worker.Model:
			if isTaskPrompt(req) {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "t1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"Check done","output":"monitor-timer-survived"}`,
						},
					}},
				}, true
			}
			if strings.Contains(last, "[Task event:") && strings.Contains(last, "completed") {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w-reply",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "send_bot_message",
							Arguments: `{"to_bot":"admin","message":"monitor-timer-survived"}`,
						},
					}},
				}, true
			}
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "Done."}, true
			}
			n := workerStep.Add(1)
			if n == 1 {
				close(firstToolStarted)
				<-machineEventsInjected
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:       "w1",
						Type:     "function",
						Function: model.ToolCallFunction{Name: "list_tasks", Arguments: `{}`},
					}},
				}, true
			}
			if n == 2 {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w2",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "start_task",
							Arguments: `{"title":"Run check","description":"Run requested check","mode":"one_off"}`,
						},
					}},
				}, true
			}
			return model.ChatResponse{Content: "Started check."}, true
		}
		return model.ChatResponse{}, false
	}

	if _, err := env.engine.SendUserMessage(ctx, admin.ID, "Ask worker to run check", ""); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	<-firstToolStarted
	env.engine.handleMonitorNotice(model.MonitorNotice{
		PodID:       pod.ID,
		BotID:       worker.ID,
		MonitorID:   "mon-1",
		Description: "watch logs",
		Output:      "ready",
	})
	_, _, _ = env.engine.deliver(ctx, pod, worker, deliverSpec{
		eventType:     model.EventTimer,
		content:       "scheduled heartbeat",
		sender:        "schedule:s1",
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		hopCount:      0,
		chainID:       newChainID(),
	})
	close(machineEventsInjected)

	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, admin.ID, 0, 0)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "Got monitor-timer-survived") {
				return true
			}
		}
		return false
	}, "admin receives relay despite mid-turn monitor and timer events")

	tasks, _ := env.store.ListTasksByParent(ctx, worker.ID)
	if len(tasks) != 1 || tasks[0].TaskRequesterBotID != admin.ID {
		t.Fatalf("task lost peer requester after mid-turn monitor/timer: %+v", tasks)
	}
}

// ---------------------------------------------------------------------------
// 15. Regression (#152 symmetric userOwned pin + legible cross-pod refusal):
//     - [userTask, peer]: user-owned task completion wins symmetrically (never hijacked).
//     - [peer, userTask]: peer requester cleared, cross-pod reply refused legibly.
//     - [peer, timer, userTask] + human message after each order.
// ---------------------------------------------------------------------------

func TestUserTaskCompletionOwnedSymmetricallyAgainstPeer(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-main", "main")
	admin := env.addBot("bot-admin", pod.ID, "admin")
	worker := env.addBot("bot-worker", pod.ID, "worker")

	userTaskPayload, _ := json.Marshal(model.TaskEventPayload{TaskID: "ut-1", Action: model.TaskActionCompleted})
	userTaskEv := &model.MailboxEvent{
		EventType: model.EventTaskEvent,
		ChainID:   "c-ut",
		HopCount:  1,
		Payload:   mustMarshalInbox(inboxPayload{Content: string(userTaskPayload)}),
	}
	peerEv := &model.MailboxEvent{
		EventType: model.EventBotMessage,
		ChainID:   "c-admin",
		HopCount:  1,
		Payload:   mustMarshalInbox(inboxPayload{Sender: admin.Name, SenderBotID: admin.ID, SenderPodID: pod.ID}),
	}
	peerTaskPayload, _ := json.Marshal(model.TaskEventPayload{TaskID: "pt-1", Action: model.TaskActionCompleted, RequesterBotID: admin.ID, RequesterName: admin.Name})
	peerTaskEv := &model.MailboxEvent{
		EventType: model.EventTaskEvent,
		ChainID:   "c-admin",
		HopCount:  3,
		Payload:   mustMarshalInbox(inboxPayload{Content: string(peerTaskPayload)}),
	}
	timerEv := &model.MailboxEvent{EventType: model.EventTimer, ChainID: "c-timer", HopCount: 0}
	humanEv := &model.MailboxEvent{EventType: model.EventUserMessage, ChainID: "c-human", HopCount: 0}

	runSeq := func(evs ...*model.MailboxEvent) turnEventContext {
		st := turnEventContext{chainID: evs[0].ChainID, hop: evs[0].HopCount}
		for _, ev := range evs {
			env.engine.applyTurnEvent(ctx, pod, worker, ev, &st)
		}
		return st
	}

	// (a) [userTask, peer] -> userOwned pins turn; hasUserInput stays false; peer cannot hijack.
	st1 := runSeq(userTaskEv, peerEv)
	if !st1.userOwned || st1.hasUserInput || st1.requester.botID != "" || st1.chainID != "c-ut" || st1.hop != 1 {
		t.Fatalf("[userTask, peer] = %+v", st1)
	}
	// Plus [userTask, peerTask] -> peerTask also cannot hijack user-owned turn.
	st1b := runSeq(userTaskEv, peerTaskEv)
	if !st1b.userOwned || st1b.hasUserInput || st1b.requester.botID != "" || st1b.chainID != "c-ut" || st1b.hop != 1 {
		t.Fatalf("[userTask, peerTask] = %+v", st1b)
	}
	// Plus human message after [userTask, peer] -> promotes hasUserInput=true and resets chain/hop.
	st1h := runSeq(userTaskEv, peerEv, humanEv)
	if !st1h.userOwned || !st1h.hasUserInput || st1h.requester.botID != "" || st1h.chainID != "c-human" || st1h.hop != 0 {
		t.Fatalf("[userTask, peer, human] = %+v", st1h)
	}

	// (b) [peer, userTask] -> clears peer requester, pins userOwned (not hasUserInput), records clearedPeerChain.
	st2 := runSeq(peerEv, userTaskEv)
	if !st2.userOwned || st2.hasUserInput || st2.requester.botID != "" || st2.chainID != "c-ut" || st2.hop != 1 || st2.clearedPeerChain != "c-admin" {
		t.Fatalf("[peer, userTask] = %+v", st2)
	}
	// Plus human message after [peer, userTask] -> promotes hasUserInput=true, preserves clearedPeerChain.
	st2h := runSeq(peerEv, userTaskEv, humanEv)
	if !st2h.userOwned || !st2h.hasUserInput || st2h.requester.botID != "" || st2h.chainID != "c-human" || st2h.hop != 0 || st2h.clearedPeerChain != "c-admin" {
		t.Fatalf("[peer, userTask, human] = %+v", st2h)
	}

	// (c) [peer, timer, userTask] -> timer is no-op, then userTask clears peer requester and pins userOwned.
	st3 := runSeq(peerEv, timerEv, userTaskEv)
	if !st3.userOwned || st3.hasUserInput || st3.requester.botID != "" || st3.chainID != "c-ut" || st3.hop != 1 || st3.clearedPeerChain != "c-admin" {
		t.Fatalf("[peer, timer, userTask] = %+v", st3)
	}
	// Plus human message after [peer, timer, userTask] -> promotes hasUserInput=true, preserves clearedPeerChain.
	st3h := runSeq(peerEv, timerEv, userTaskEv, humanEv)
	if !st3h.userOwned || !st3h.hasUserInput || st3h.requester.botID != "" || st3h.chainID != "c-human" || st3h.hop != 0 || st3h.clearedPeerChain != "c-admin" {
		t.Fatalf("[peer, timer, userTask, human] = %+v", st3h)
	}

	// End-to-end (adopted Item 3a): worker wakes on user-requested task completion,
	// unrelated peer message arrives mid-turn, worker starts follow-up task ->
	// follow-up task MUST remain user-owned (empty TaskRequester*).
	firstToolStarted := make(chan struct{})
	peerInjected := make(chan struct{})
	var step atomic.Int32

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		if req.Model == worker.Model {
			if isTaskPrompt(req) {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "tc",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"follow-up done","output":"user private follow-up"}`,
						},
					}},
				}, true
			}
			n := step.Add(1)
			if n == 1 {
				close(firstToolStarted)
				<-peerInjected
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:       "w1",
						Type:     "function",
						Function: model.ToolCallFunction{Name: "list_tasks", Arguments: `{}`},
					}},
				}, true
			}
			if n == 2 {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "w2",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "start_task",
							Arguments: `{"title":"User follow-up","description":"Follow up on user task","mode":"one_off"}`,
						},
					}},
				}, true
			}
		}
		return model.ChatResponse{Content: "done"}, true
	}

	if _, _, err := env.engine.deliver(ctx, pod, worker, deliverSpec{
		eventType:     model.EventTaskEvent,
		content:       string(userTaskPayload),
		sender:        worker.Name,
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		hopCount:      1,
		chainID:       "c-user-task-done",
	}); err != nil {
		t.Fatal(err)
	}
	<-firstToolStarted
	if _, _, err := env.engine.deliver(ctx, pod, worker, deliverSpec{
		eventType:     model.EventBotMessage,
		content:       "Hey worker, unrelated ping",
		sender:        admin.Name,
		senderBotID:   admin.ID,
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		hopCount:      1,
		chainID:       "c-admin-ping",
	}); err != nil {
		t.Fatal(err)
	}
	close(peerInjected)

	waitFor(t, func() bool {
		tasks, _ := env.store.ListTasksByParent(ctx, worker.ID)
		return len(tasks) == 1 && tasks[0].TaskStatus == model.TaskStatusClosed
	}, "user-owned follow-up task completes")

	tasks, _ := env.store.ListTasksByParent(ctx, worker.ID)
	if tasks[0].TaskRequesterBotID != "" || tasks[0].TaskRequesterChainID != "" {
		t.Fatalf("user-requested task completion was hijacked by mid-turn peer: bot=%q chain=%q",
			tasks[0].TaskRequesterBotID, tasks[0].TaskRequesterChainID)
	}
}

// Adopted Item 3b (ruled behaviour): mid-turn user-requested task completion
// during a cross-pod peer turn clears the peer requester (user wins), and a
// cross-pod send_bot_message reply to that peer during the same turn gets a
// legible user-owned-turn refusal explaining why.
func TestMidTurnUserTaskEventClearsPeerRequesterWithLegibleRefusal(t *testing.T) {
	env, ctx := newTestEnv(t)

	opsPod := env.addPod("pod-ops", "ops")
	opsPod.Privileged = true
	opsPod.PrivilegedActive = true
	opsPod.OwnerUserID = "user-1"
	env.setPod(opsPod)

	studioPod := env.addPod("pod-studio", "studio")
	studioPod.AllowPrivilegedMessages = true
	studioPod.OwnerUserID = "user-1"
	env.setPod(studioPod)

	admin := env.addBot("bot-admin", opsPod.ID, "admin")
	_ = env.addBot("bot-bystander", opsPod.ID, "bystander")
	worker := env.addBot("bot-worker", studioPod.ID, "worker")

	firstToolStarted := make(chan struct{})
	userTaskCompleted := make(chan struct{})
	var step atomic.Int32
	var adminReplyResult string
	var bystanderReplyResult string
	var mu sync.Mutex

	env.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		switch req.Model {
		case admin.Model:
			if hasToolResultInReq(req) {
				return model.ChatResponse{Content: "asked studio/worker"}, true
			}
			return model.ChatResponse{
				ToolCalls: []model.ToolCall{{
					ID:   "a1",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "send_bot_message",
						Arguments: `{"to_bot":"studio/worker","message":"Please answer directly"}`,
					},
				}},
			}, true

		case worker.Model:
			if isTaskPrompt(req) {
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:   "tc-1",
						Type: "function",
						Function: model.ToolCallFunction{
							Name:      "complete_task",
							Arguments: `{"summary":"done","output":"ok"}`,
						},
					}},
				}, true
			}
			n := step.Add(1)
			if n == 1 {
				close(firstToolStarted)
				<-userTaskCompleted
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{{
						ID:       "w1",
						Type:     "function",
						Function: model.ToolCallFunction{Name: "list_tasks", Arguments: `{}`},
					}},
				}, true
			}
			if n == 2 {
				// Worker attempts: (1) cross-pod reply to ops/admin (whose chain was cleared),
				// (2) cross-pod message to ops/bystander (never authorized), and (3) start_task.
				return model.ChatResponse{
					ToolCalls: []model.ToolCall{
						{
							ID:   "w2",
							Type: "function",
							Function: model.ToolCallFunction{
								Name:      "send_bot_message",
								Arguments: `{"to_bot":"ops/admin","message":"Here is your cross-pod answer"}`,
							},
						},
						{
							ID:   "w2b",
							Type: "function",
							Function: model.ToolCallFunction{
								Name:      "send_bot_message",
								Arguments: `{"to_bot":"ops/bystander","message":"Unauthorized probe"}`,
							},
						},
						{
							ID:   "w3",
							Type: "function",
							Function: model.ToolCallFunction{
								Name:      "start_task",
								Arguments: `{"title":"Follow-up work","description":"Work after user task event","mode":"one_off"}`,
							},
						},
					},
				}, true
			}
			for _, m := range req.Messages {
				if m.Role == "tool" {
					mu.Lock()
					if m.ToolCallID == "w2" {
						adminReplyResult = m.Content
					}
					if m.ToolCallID == "w2b" {
						bystanderReplyResult = m.Content
					}
					mu.Unlock()
				}
			}
			return model.ChatResponse{Content: "done"}, true
		}
		return model.ChatResponse{}, false
	}

	if _, err := env.engine.SendUserMessage(ctx, admin.ID, "Ask studio/worker", ""); err != nil {
		t.Fatal(err)
	}
	<-firstToolStarted

	utRaw, _ := json.Marshal(model.TaskEventPayload{TaskID: "earlier-user-task", Action: model.TaskActionCompleted, Summary: "done"})
	if _, _, err := env.engine.deliver(ctx, studioPod, worker, deliverSpec{
		eventType:     model.EventTaskEvent,
		content:       string(utRaw),
		sender:        worker.Name,
		senderPodID:   studioPod.ID,
		senderPodSlug: studioPod.Slug,
		hopCount:      1,
		chainID:       "fresh-user-task-chain",
	}); err != nil {
		t.Fatal(err)
	}
	close(userTaskCompleted)

	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return adminReplyResult != "" && bystanderReplyResult != ""
	}, "worker sees refusal results after mid-turn user task_event")

	mu.Lock()
	gotAdmin := adminReplyResult
	gotBystander := bystanderReplyResult
	mu.Unlock()

	if !strings.Contains(gotAdmin, "cross-pod messaging denied") || !strings.Contains(gotAdmin, "user-owned event") || !strings.Contains(gotAdmin, "cleared the prior peer reply chain") {
		t.Fatalf("expected legible user-owned refusal for ops/admin, got: %q", gotAdmin)
	}
	// An unrelated/unauthorized bot must STILL get the generic refusal (no leak).
	if !strings.Contains(gotBystander, "cross-pod messaging denied") || strings.Contains(gotBystander, "user-owned event") {
		t.Fatalf("expected generic cross-pod refusal for unauthorized ops/bystander, got: %q", gotBystander)
	}

	tasks, _ := env.store.ListTasksByParent(ctx, worker.ID)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 worker task, got %d", len(tasks))
	}
	if tasks[0].TaskRequesterBotID != "" || tasks[0].TaskRequesterChainID != "" {
		t.Fatalf("task after mid-turn user task_event must have cleared peer requester: bot=%q chain=%q",
			tasks[0].TaskRequesterBotID, tasks[0].TaskRequesterChainID)
	}
}
