package actor

import (
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/voicestyle"
)

func TestUsageAttributionThreadedAcrossActorCallSites(t *testing.T) {
	env, ctx := newTestEnv(t)
	pushResp := func(modelName string, resp model.ChatResponse) {
		env.llm.mu.Lock()
		env.llm.byModel[modelName] = append(env.llm.byModel[modelName], resp)
		env.llm.mu.Unlock()
	}

	pod, err := env.store.CreatePod(ctx, model.Pod{OwnerUserID: "u-alice", CreatedBy: "u-alice", Slug: "work"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	parent, err := env.store.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", Model: "m1"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	task, err := env.store.CreateTask(ctx, model.Bot{
		PodID:       pod.ID,
		Name:        "coder--t1",
		Kind:        model.BotKindTask,
		ParentBotID: parent.ID,
		TaskStatus:  model.TaskStatusOpen,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// 1. Main bot turn -> Purpose=turn, BotID=parent.ID, TaskID="".
	pushResp("m1", model.ChatResponse{Content: "hello from bot"})
	if _, err := env.engine.SendUserMessage(ctx, parent.ID, "alice", "ping"); err != nil {
		t.Fatalf("SendUserMessage parent: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, parent.ID)
		return b.State == model.BotStateSleeping && env.llm.requestCount() >= 1
	}, "parent turn completes")
	env.llm.mu.Lock()
	botReq := env.llm.requests[0]
	env.llm.mu.Unlock()
	if botReq.Purpose != model.UsagePurposeTurn || botReq.BotID != parent.ID || botReq.TaskID != "" {
		t.Fatalf("parent turn attribution mismatch: purpose=%q bot=%q task=%q", botReq.Purpose, botReq.BotID, botReq.TaskID)
	}

	// 2. Child task turn + async task title inference ->
	//    turn has Purpose=turn, BotID=parent.ID, TaskID=task.ID;
	//    task metadata has Purpose=task_title, BotID=parent.ID, TaskID=task.ID.
	pushResp("m1", model.ChatResponse{Content: "hello from task"})
	env.llm.mu.Lock()
	env.llm.metaResponses = append(env.llm.metaResponses, model.ChatResponse{
		Content: `{"title":"Fix login","description":"Resolve login bug"}`,
	})
	env.llm.mu.Unlock()
	if _, err := env.engine.SendUserMessage(ctx, task.ID, "alice", "fix the login flow please"); err != nil {
		t.Fatalf("SendUserMessage task: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && env.llm.metaRequestCount() >= 1
	}, "task turn and metadata inference complete")
	env.llm.mu.Lock()
	taskTurnReq := env.llm.requests[len(env.llm.requests)-1]
	metaReq := env.llm.metaRequests[0]
	env.llm.mu.Unlock()
	if taskTurnReq.Purpose != model.UsagePurposeTurn || taskTurnReq.BotID != parent.ID || taskTurnReq.TaskID != task.ID {
		t.Fatalf("task turn attribution mismatch: purpose=%q bot=%q task=%q", taskTurnReq.Purpose, taskTurnReq.BotID, taskTurnReq.TaskID)
	}
	if metaReq.Purpose != model.UsagePurposeTaskTitle || metaReq.BotID != parent.ID || metaReq.TaskID != task.ID {
		t.Fatalf("task_title attribution mismatch: purpose=%q bot=%q task=%q", metaReq.Purpose, metaReq.BotID, metaReq.TaskID)
	}

	// 3. Actor fallback voice summary -> Purpose=voice_summary, BotID=parent.ID, TaskID=task.ID.
	pushResp("m1", model.ChatResponse{Content: "Done fixing login."})
	_ = env.engine.summarizeForFallbackSpeech(ctx, pod, task, voicestyle.Resolve(voicestyle.Default, ""), strings.Repeat("Long answer text. ", 40))
	env.llm.mu.Lock()
	voiceReq := env.llm.requests[len(env.llm.requests)-1]
	env.llm.mu.Unlock()
	if voiceReq.Purpose != model.UsagePurposeVoiceSummary || voiceReq.BotID != parent.ID || voiceReq.TaskID != task.ID {
		t.Fatalf("voice_summary attribution mismatch: purpose=%q bot=%q task=%q", voiceReq.Purpose, voiceReq.BotID, voiceReq.TaskID)
	}

	// 4. Actor Goldeneye vision fallback -> Purpose=vision, BotID=parent.ID, TaskID="".
	parentWithVision := parent
	parentWithVision.VisionModel = "v1"
	pushResp("v1", model.ChatResponse{Content: `{"eye_v":0.44}`})
	opts := env.engine.goldeneyeAlignOptions(ctx, pod, parentWithVision, "", "")
	if opts.FallbackVision == nil {
		t.Fatalf("expected non-nil FallbackVision")
	}
	if _, err := opts.FallbackVision(ctx, []byte("png"), "measure"); err != nil {
		t.Fatalf("FallbackVision: %v", err)
	}
	env.llm.mu.Lock()
	visReq := env.llm.requests[len(env.llm.requests)-1]
	env.llm.mu.Unlock()
	if visReq.Purpose != model.UsagePurposeVision || visReq.BotID != parent.ID || visReq.TaskID != "" {
		t.Fatalf("vision fallback attribution mismatch: purpose=%q bot=%q task=%q", visReq.Purpose, visReq.BotID, visReq.TaskID)
	}
}
