package actor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestActorRouterFailClosedTaskInheritanceAndContextWindow(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "actor-llm.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(t.TempDir(), "auth", "secrets.key"))

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	var envCalls, userCalls int
	envSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		envCalls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"env reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer envSrv.Close()

	var lastModel string
	userSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userCalls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"user model reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer userSrv.Close()

	cfg := config.Config{
		LLMBaseURL:           envSrv.URL + "/v1",
		LLMDefaultModel:      "env-default",
		LLMMaxConcurrent:     1,
		LLMMaxTokens:         16384,
		DefaultContextTokens: 262144,
		CompactHighPct:       80,
		CompactLowPct:        50,
		MaxBotHops:           4,
	}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID,
		Name:        "User GPU",
		BaseURL:     userSrv.URL + "/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	m1, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    ep.ID,
		OwnerUserID:   admin.ID,
		ModelID:       "custom-qwen-128k",
		DisplayName:   "Custom Qwen 128K",
		ContextWindow: 131072,
		MaxTokens:     8192,
		SupportsTools: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel: %v", err)
	}

	pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "work"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{
		PodID:         pod.ID,
		Name:          "dev",
		DisplayName:   "Dev",
		LLMModelID:    m1.ID,
		ContextWindow: 0, // inherit from model's 131072
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	hub := NewEventHub()
	logs := NewLogBuffer(50, hub)
	comp := compaction.NewCompactor(st, router, 80, 50, 262144)
	eng := NewEngine(Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   newFakeSandbox(),
		LLM:       router,
		Compactor: comp,
		Hub:       hub,
		Logs:      logs,
	})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 1. Bot with explicit LLMModelID routes to userSrv and context pie sees 131072 window!
	if _, err := eng.SendUserMessage(ctx, bot.ID, "alice", "hello"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := st.ListMessages(ctx, bot.ID, 0, 20)
		live, _ := eng.LiveState(bot.ID)
		if len(msgs) >= 2 && msgs[len(msgs)-1].Role == "assistant" && live.ContextUsage != nil && live.State == model.BotStateSleeping {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if userCalls != 1 || envCalls != 0 || lastModel != "custom-qwen-128k" {
		t.Fatalf("expected 1 user model call (custom-qwen-128k), 0 env calls; got user=%d env=%d model=%q", userCalls, envCalls, lastModel)
	}
	// Context pie should report model's 131072 window (bot.ContextWindow == 0 inherits model window).
	live, _ := eng.LiveState(bot.ID)
	if live.ContextUsage == nil || live.ContextUsage.Window != 131072 {
		t.Fatalf("expected context pie window=131072 from resolved model, got %+v", live.ContextUsage)
	}

	// 2. Delete m1 with resetBots=false -> next turn MUST FAIL CLOSED (0 env calls, clear error notice naming missing model + reset tag).
	if err := st.DeleteLLMModel(ctx, admin.ID, m1.ID, false); err != nil {
		t.Fatalf("DeleteLLMModel: %v", err)
	}
	if _, err := eng.SendUserMessage(ctx, bot.ID, "alice", "still there?"); err != nil {
		t.Fatalf("SendUserMessage 2: %v", err)
	}
	var errNotice *model.Message
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := st.ListMessages(ctx, bot.ID, 0, 20)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].EventType == model.EventErrorNotice {
				m := msgs[i]
				errNotice = &m
				break
			}
		}
		if errNotice != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if errNotice == nil {
		t.Fatalf("expected error_notice on fail-closed turn")
	}
	if envCalls != 0 {
		t.Fatalf("fail-closed violation: env fallback was called %d time(s)!", envCalls)
	}
	if !strings.Contains(errNotice.Content, "<llm_model_unavailable") || !strings.Contains(errNotice.Content, m1.ID) {
		t.Fatalf("error notice missing unavailable marker or model ID: %q", errNotice.Content)
	}
}
