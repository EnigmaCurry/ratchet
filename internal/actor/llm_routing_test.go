package actor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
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

func TestActorTruncationRetryRespectsModelMaxTokensAndCeiling(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "auth", "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})

	var (
		mu         sync.Mutex
		seenMaxTok []int
		callNum    int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		callNum++
		n := callNum
		seenMaxTok = append(seenMaxTok, body.MaxTokens)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking...\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	cfg := config.Config{DataDir: tmp, LLMMaxTokens: 16384, DefaultContextTokens: 262144, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP", BaseURL: srv.URL + "/v1", Enabled: true})
	mSmallTok, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "small-4k", ContextWindow: 32768, MaxTokens: 4096, Enabled: true,
	})
	_ = st.SetUserDefaultLLMModel(ctx, admin.ID, mSmallTok.ID)
	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "p"})
	// Also verify legacy stamped 262144 row inherits smaller 32768 model window.
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", LLMModelID: "", ContextWindow: 262144})

	hub := NewEventHub()
	eng := NewEngine(Deps{
		Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router,
		Compactor: compaction.NewCompactor(st, router, 80, 50, 262144),
		Hub: hub, Logs: NewLogBuffer(50, hub),
	})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}

	if _, err := eng.SendUserMessage(ctx, bot.ID, "alice", "go"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		live, _ := eng.LiveState(bot.ID)
		mu.Lock()
		n := len(seenMaxTok)
		mu.Unlock()
		if n >= 2 && live.State == model.BotStateSleeping {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	got := append([]int(nil), seenMaxTok...)
	mu.Unlock()
	if len(got) != 2 || got[0] != 4096 || got[1] != 4096 {
		t.Fatalf("model with configured ceiling 4096 must never exceed 4096 on truncation retry; got %v", got)
	}
	live, _ := eng.LiveState(bot.ID)
	if live.ContextUsage == nil || live.ContextUsage.Window != 32768 {
		t.Fatalf("legacy stamped 262144 bot on 32768 account default model should inherit 32768 window, got %+v", live.ContextUsage)
	}

	// Verify replyReserveTokensFor agrees with ceiling vs uncapped target.
	if r := eng.replyReserveTokensFor(&model.LLMTarget{MaxTokens: 4096, MaxTokensCeiling: 4096}); r != 4096 {
		t.Fatalf("replyReserveTokensFor capped model = %d, want 4096", r)
	}
	if r := boostMaxTokensForTarget(4096, &model.LLMTarget{MaxTokens: 4096}); r != 16384 {
		t.Fatalf("boostMaxTokensForTarget uncapped 4096 = %d, want 16384", r)
	}
}
