package actor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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

	var lastModel string
	var userCalls int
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
	if userCalls != 1 || lastModel != "custom-qwen-128k" {
		t.Fatalf("expected 1 user model call (custom-qwen-128k); got user=%d model=%q", userCalls, lastModel)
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
	if !strings.Contains(errNotice.Content, "<llm_model_unavailable") || !strings.Contains(errNotice.Content, m1.ID) || !strings.Contains(errNotice.Content, `account_default="0"`) {
		t.Fatalf("error notice missing unavailable marker, model ID, or account_default=0: %q", errNotice.Content)
	}
}

func TestActorAccountDefaultFailClosedAndSanitizedResolveError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "actor-def.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	keyPath := filepath.Join(tmp, "auth", "secrets.key")
	sealer := secrets.NewFileSealer(keyPath)
	sealer.SetHasSealedDataCheck(func() (bool, error) {
		return st.HasSealedLLMEndpoints(context.Background())
	})

	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	cfg := config.Config{DefaultContextTokens: 262144, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	keyEnc, err := sealer.Seal("sk-secret-key-9999", secrets.EndpointAAD(admin.ID, "ep-1", "api_key"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID: "ep-1", OwnerUserID: admin.ID, Name: "Keyed EP", BaseURL: srv.URL + "/v1", APIKeyEnc: keyEnc, Enabled: true,
	})
	m1, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "m1", DisplayName: "Primary Model", Enabled: true,
	})
	_ = st.SetUserDefaultLLMModel(ctx, admin.ID, m1.ID)

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "p"})
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b"}) // uses Account Default ("")

	hub := NewEventHub()
	eng := NewEngine(Deps{
		Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router,
		Compactor: compaction.NewCompactor(st, router, 80, 50, 262144),
		Hub:       hub, Logs: NewLogBuffer(50, hub),
	})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 1. Delete account default -> bot on Account Default fails closed with account_default="1".
	if err := st.DeleteLLMModel(ctx, admin.ID, m1.ID, false); err != nil {
		t.Fatalf("DeleteLLMModel: %v", err)
	}
	if _, err := eng.SendUserMessage(ctx, bot.ID, "admin", "hello"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	var notice1 *model.Message
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := st.ListMessages(ctx, bot.ID, 0, 20)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].EventType == model.EventErrorNotice {
				m := msgs[i]
				notice1 = &m
				break
			}
		}
		if notice1 != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if notice1 == nil {
		t.Fatalf("expected fail-closed error_notice for missing account default")
	}
	if !strings.Contains(notice1.Content, "<llm_model_unavailable") || !strings.Contains(notice1.Content, `account_default="1"`) {
		t.Fatalf("expected account_default=1 marker in error_notice, got %q", notice1.Content)
	}

	// 2. Carried security fix: when secrets.key is missing, error_notice MUST NOT leak keyPath or internal error strings.
	cancel()
	m2, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "m2", DisplayName: "Keyed Model", Enabled: true,
	})
	_ = st.SetUserDefaultLLMModel(ctx, admin.ID, m2.ID)
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("remove keyPath: %v", err)
	}
	sealer2 := secrets.NewFileSealer(keyPath)
	sealer2.SetHasSealedDataCheck(func() (bool, error) {
		return st.HasSealedLLMEndpoints(context.Background())
	})
	router2 := llm.NewRouter(st, sealer2, cfg)
	defer router2.Close()
	hub2 := NewEventHub()
	eng2 := NewEngine(Deps{
		Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router2,
		Compactor: compaction.NewCompactor(st, router2, 80, 50, 262144),
		Hub:       hub2, Logs: NewLogBuffer(50, hub2),
	})
	runCtx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	if err := eng2.Start(runCtx2); err != nil {
		t.Fatalf("Start eng2: %v", err)
	}

	if _, err := eng2.SendUserMessage(ctx, bot.ID, "admin", "try keyed"); err != nil {
		t.Fatalf("SendUserMessage 2: %v", err)
	}
	var notice2 *model.Message
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := st.ListMessages(ctx, bot.ID, 0, 20)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].EventType == model.EventErrorNotice && msgs[i].Seq != notice1.Seq {
				m := msgs[i]
				notice2 = &m
				break
			}
		}
		if notice2 != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if notice2 == nil {
		t.Fatalf("expected sanitized error_notice when secrets.key missing")
	}
	if strings.Contains(notice2.Content, keyPath) || strings.Contains(notice2.Content, "secrets.key") || strings.Contains(notice2.Content, "no such file") {
		t.Fatalf("error_notice leaked internal secrets keyfile path or OS error: %q", notice2.Content)
	}
	if !strings.Contains(notice2.Content, "API key") && !strings.Contains(notice2.Content, "unavailable") {
		t.Fatalf("expected clear sanitized notice, got %q", notice2.Content)
	}
}

// TestStage2SecRegression_D3e_ActorErrorNoticeNeverLeaksGrantorBaseURL verifies
// D3e: when a grantee's bot turn fails on a granted model, the EventErrorNotice
// and UI logs NEVER contain the grantor's BaseURL, EndpointName, or raw url.Error.
func TestStage2SecRegression_D3e_ActorErrorNoticeNeverLeaksGrantorBaseURL(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))

	admin, _ := st.CreateUser(ctx, model.User{ID: "admin-1", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob-1", Username: "bob", Role: model.UserRoleUser})

	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	secretAdminURL := dead.URL + "/secret-upstream-token-path/v1"
	dead.Close()

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID,
		Name:        "Private Admin GPU",
		BaseURL:     secretAdminURL,
		Enabled:     true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: admin.ID,
		ModelID:     "qwen-lan",
		Enabled:     true,
	})
	_, _ = st.GrantLLMModel(ctx, bob.ID, admin.ID, m.ID)
	_ = st.SetUserDefaultLLMModel(ctx, bob.ID, m.ID)

	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bob-pod"})
	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "helper"})

	cfg := config.Config{DataDir: dir, DefaultContextTokens: 131072, CompactHighPct: 80, CompactLowPct: 50}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	hub := NewEventHub()
	logs := NewLogBuffer(50, hub)
	eng := NewEngine(Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   newFakeSandbox(),
		LLM:       router,
		Compactor: compaction.NewCompactor(st, router, 80, 50, 131072),
		Hub:       hub,
		Logs:      logs,
	})
	runCtx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer cancel()

	if _, err := eng.SendUserMessage(ctx, bobBot.ID, bob.ID, "hello"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := st.ListMessages(ctx, bobBot.ID, 0, 20)
		for _, msg := range msgs {
			if msg.EventType == model.EventErrorNotice {
				for _, forbidden := range []string{secretAdminURL, dead.URL, "secret-upstream-token-path", "Private Admin GPU", "dial tcp"} {
					if strings.Contains(msg.Content, forbidden) {
						t.Fatalf("D3e violation: grantee EventErrorNotice leaked %q: %s", forbidden, msg.Content)
					}
				}
				if !strings.Contains(msg.Content, "shared endpoint") {
					t.Fatalf("expected generic shared endpoint notice, got: %s", msg.Content)
				}
				for _, entry := range logs.List() {
					if strings.Contains(entry.Message+entry.Details, secretAdminURL) || strings.Contains(entry.Message+entry.Details, "secret-upstream-token-path") {
						t.Fatalf("D3e violation: UI log buffer leaked grantor BaseURL: %+v", entry)
					}
				}
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for EventErrorNotice")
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

	cfg := config.Config{DataDir: tmp, DefaultContextTokens: 262144, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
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
		Hub:       hub, Logs: NewLogBuffer(50, hub),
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

// TestStage3MidTurnGrantRevocationStopsNextIteration verifies that revoking a
// grantee's model grant during tool execution immediately fails closed on the
// very next LLM iteration with zero additional provider calls and zero grantor
// endpoint leaks.
func TestStage3MidTurnGrantRevocationStopsNextIteration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))

	admin, _ := st.CreateUser(ctx, model.User{ID: "adm-mt", Username: "adm-mt", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob-mt", Username: "bob-mt", Role: model.UserRoleUser})

	var calls atomic.Int32
	revoked := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo hi\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"SHOULD NOT RUN\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer provider.Close()

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID, Name: "Admin-Secret-LAN-EP", BaseURL: provider.URL + "/v1", Enabled: true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "qwen-shared", DisplayName: "Qwen Shared", Enabled: true,
	})
	_, _ = st.GrantLLMModel(ctx, bob.ID, admin.ID, m.ID)
	_ = st.SetUserDefaultLLMModel(ctx, bob.ID, m.ID)

	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bob-mt-pod"})
	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "worker"})

	sb := newFakeSandbox()
	sb.onBash = func(req model.BashRequest) (model.BashResult, error) {
		// Revoke Bob's grant mid-turn right while tool #1 executes!
		if err := st.RevokeLLMModelGrant(context.Background(), admin.ID, m.ID, bob.ID); err != nil {
			t.Errorf("RevokeLLMModelGrant: %v", err)
		}
		select {
		case <-revoked:
		default:
			close(revoked)
		}
		return model.BashResult{Output: "hi\n", ExitCode: 0}, nil
	}

	cfg := config.Config{DataDir: dir, DefaultContextTokens: 131072, CompactHighPct: 80, CompactLowPct: 50}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	hub := NewEventHub()
	logs := NewLogBuffer(50, hub)
	eng := NewEngine(Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   sb,
		LLM:       router,
		Compactor: compaction.NewCompactor(st, router, 80, 50, 131072),
		Hub:       hub,
		Logs:      logs,
	})
	runCtx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer cancel()

	if _, err := eng.SendUserMessage(ctx, bobBot.ID, bob.ID, "run echo hi"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	var notice *model.Message
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := st.ListMessages(ctx, bobBot.ID, 0, 50)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].EventType == model.EventErrorNotice && strings.Contains(msgs[i].Content, "<llm_model_unavailable") {
				cp := msgs[i]
				notice = &cp
				break
			}
		}
		if notice != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if notice == nil {
		t.Fatalf("expected <llm_model_unavailable> notice after mid-turn revocation")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 LLM call (iteration 2 blocked after revoke), got %d", calls.Load())
	}
	if strings.Contains(notice.Content, provider.URL) || strings.Contains(notice.Content, "Admin-Secret-LAN-EP") {
		t.Fatalf("mid-turn revocation notice leaked grantor details: %q", notice.Content)
	}
}
