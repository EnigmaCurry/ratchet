package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestRouterUsageRecordingPurposesCachedEstimationCancelAndRefusal(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router_usage.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(t.TempDir(), "auth", "secrets.key"))

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	bob, err := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	var modeMu sync.Mutex
	mode := "openai_cached"
	streamStarted := make(chan struct{}, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modeMu.Lock()
		m := mode
		modeMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		switch m {
		case "openai_cached":
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": "ok"}, "finish_reason": "stop"}},
				"usage": map[string]any{
					"prompt_tokens":     1000,
					"completion_tokens": 120,
					"prompt_tokens_details": map[string]any{
						"cached_tokens": 700,
					},
				},
			})
			_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: [DONE]\n\n"))
		case "llama_cached":
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": "llama"}, "finish_reason": "stop"}},
				"usage": map[string]any{
					"prompt_tokens":     800,
					"completion_tokens": 80,
				},
				"timings": map[string]any{
					"cache_n": 500,
				},
			})
			_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: [DONE]\n\n"))
		case "no_usage":
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": strings.Repeat("x", 40)}, "finish_reason": "stop"}},
			})
			_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: [DONE]\n\n"))
		case "cancel_midstream":
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": strings.Repeat("y", 80)}}},
			})
			_, _ = w.Write([]byte("data: " + string(chunk) + "\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case streamStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		case "http_500":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
		}
	}))
	defer srv.Close()

	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID: "ep-1", OwnerUserID: admin.ID, Name: "Stub", BaseURL: srv.URL + "/v1", MaxConcurrent: 2, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	mdl, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID: "m-1", EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "stub-model", DisplayName: "Stub", SupportsTools: true, SupportsVision: true, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel: %v", err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, mdl.ID); err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}
	if err := st.SetUserDefaultLLMModel(ctx, bob.ID, mdl.ID); err != nil {
		t.Fatalf("SetUserDefaultLLMModel: %v", err)
	}

	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-bob", OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "main"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	parentBot, err := st.CreateBot(ctx, model.Bot{ID: "bot-parent", PodID: pod.ID, Name: "coder"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	taskBot, err := st.CreateTask(ctx, model.Bot{ID: "task-child", PodID: pod.ID, Name: "coder--t1", Kind: model.BotKindTask, ParentBotID: parentBot.ID})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	router := llm.NewRouter(st, sealer, config.Config{DefaultContextTokens: 65536})
	defer router.Close()

	target, err := router.ResolveBotModel(ctx, pod, taskBot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}

	setMode := func(m string) {
		modeMu.Lock()
		mode = m
		modeMu.Unlock()
	}

	// 1. OpenAI cached_tokens + task attribution (BotID=parent, TaskID=task) + turn purpose.
	botID, taskID := model.BotUsageIDs(taskBot)
	setMode("openai_cached")
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		Priority: model.PriorityUI, UserID: bob.ID, BotID: botID, TaskID: taskID,
		Purpose: model.UsagePurposeTurn, Target: target,
		Messages: []model.ChatMessage{{Role: "user", Content: "hi"}},
	}, nil); err != nil {
		t.Fatalf("openai_cached call: %v", err)
	}

	// 2. llama.cpp timings.cache_n + compaction purpose.
	setMode("llama_cached")
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		Priority: model.PriorityCompaction, UserID: bob.ID, BotID: parentBot.ID,
		Purpose: model.UsagePurposeCompaction, Target: target,
		Messages: []model.ChatMessage{{Role: "user", Content: "summarize"}},
	}, nil); err != nil {
		t.Fatalf("llama_cached call: %v", err)
	}

	// 3. No usage reported + large base64 image -> estimated=true, fixed per-image estimate.
	setMode("no_usage")
	bigImg := "data:image/png;base64," + strings.Repeat("Z", 300*1024)
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		Priority: model.PriorityUI, UserID: bob.ID, BotID: parentBot.ID,
		Purpose: model.UsagePurposeVision, Target: target,
		Messages: []model.ChatMessage{{Role: "user", Content: "align", ImageURLs: []string{bigImg}}},
	}, nil); err != nil {
		t.Fatalf("no_usage vision call: %v", err)
	}

	// 4. Other purposes: task_title, voice_summary, tts_text.
	setMode("openai_cached")
	for _, p := range []string{model.UsagePurposeTaskTitle, model.UsagePurposeVoiceSummary, model.UsagePurposeTTSText} {
		if _, err := router.CompleteStream(ctx, model.ChatRequest{
			Priority: model.PriorityUI, UserID: bob.ID, BotID: parentBot.ID,
			Purpose: p, Target: target,
			Messages: []model.ChatMessage{{Role: "user", Content: "test " + p}},
		}, nil); err != nil {
			t.Fatalf("purpose %s call: %v", p, err)
		}
	}

	// 5. Cancelled mid-stream call -> MUST record estimated spend via afterDispatch.
	setMode("cancel_midstream")
	cancelCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan error, 1)
	go func() {
		_, cerr := router.CompleteStream(cancelCtx, model.ChatRequest{
			Priority: model.PriorityUI, UserID: bob.ID, BotID: parentBot.ID,
			Purpose: model.UsagePurposeTurn, Target: target,
			Messages: []model.ChatMessage{{Role: "user", Content: strings.Repeat("hello ", 40)}},
		}, nil)
		doneCh <- cerr
	}()
	select {
	case <-streamStarted:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for midstream start")
	}
	if err := <-doneCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 6. Upstream HTTP 500 -> did NOT generate completion -> must record nothing.
	setMode("http_500")
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		Priority: model.PriorityUI, UserID: bob.ID, BotID: parentBot.ID,
		Purpose: model.UsagePurposeTurn, Target: target,
		Messages: []model.ChatMessage{{Role: "user", Content: "fail"}},
	}, nil); err == nil {
		t.Fatalf("expected error on http_500")
	}

	// 7. Refused before dispatch (grant revoked) -> must record nothing.
	setMode("openai_cached")
	if err := st.RevokeLLMModelGrant(ctx, admin.ID, mdl.ID, bob.ID); err != nil {
		t.Fatalf("RevokeLLMModelGrant: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		Priority: model.PriorityUI, UserID: bob.ID, BotID: parentBot.ID,
		Purpose: model.UsagePurposeTurn, Target: target,
		Messages: []model.ChatMessage{{Role: "user", Content: "revoked"}},
	}, nil); !errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("expected ErrBotModelUnavailable after revoke, got %v", err)
	}

	// 8. TestModel probe must NOT record any ledger rows.
	probeRes := llm.TestModel(ctx, llm.ProbeEndpointConfig{
		BaseURL: srv.URL + "/v1",
		Policy:  llm.URLPolicy{AllowPrivate: true},
	}, mdl.ModelID, false)
	if !probeRes.Checks.Completion.OK {
		t.Fatalf("expected probe completion ok, got %+v", probeRes)
	}

	// Wait briefly for the cancelled call's runAndRelease goroutine to enqueue
	// afterDispatch, then flush the async writer synchronously.
	time.Sleep(50 * time.Millisecond)
	if err := router.FlushUsage(ctx); err != nil {
		t.Fatalf("FlushUsage: %v", err)
	}

	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: bob.ID})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage: %v", err)
	}
	// Expected recorded calls:
	// 1 (openai_cached turn) + 1 (llama_cached compaction) + 1 (no_usage vision)
	// + 3 (task_title, voice_summary, tts_text) + 1 (cancel_midstream turn) = 7 calls!
	// Excluded: http_500, revoked beforeDispatch, TestModel probe.
	if rep.Totals.Calls != 7 {
		t.Fatalf("got %d recorded calls, want 7 (report=%+v)", rep.Totals.Calls, rep)
	}
	if rep.Totals.EstimatedCalls != 2 {
		t.Fatalf("got %d estimated calls, want 2 (no_usage vision + cancel_midstream)", rep.Totals.EstimatedCalls)
	}
	// All 7 calls attributed to parentBot.ID (including taskBot's turn!).
	if len(rep.ByBot) != 1 || rep.ByBot[0].BotID != parentBot.ID || rep.ByBot[0].Calls != 7 {
		t.Fatalf("expected all 7 calls attributed to parent bot %q, got %+v", parentBot.ID, rep.ByBot)
	}
	// All 6 distinct purposes present!
	byP := map[string]model.LLMUsagePurposeRow{}
	for _, r := range rep.ByPurpose {
		byP[r.Purpose] = r
	}
	for _, wantP := range []string{
		model.UsagePurposeTurn, model.UsagePurposeCompaction, model.UsagePurposeVision,
		model.UsagePurposeTaskTitle, model.UsagePurposeVoiceSummary, model.UsagePurposeTTSText,
	} {
		if _, ok := byP[wantP]; !ok {
			t.Fatalf("missing purpose %q in %+v", wantP, rep.ByPurpose)
		}
	}
	// Vision call used fixed per-image estimate (~765 + small text), NOT 300KB/4 = 75,000!
	if v := byP[model.UsagePurposeVision]; v.PromptTokens < llm.EstimatedTokensPerImage || v.PromptTokens > llm.EstimatedTokensPerImage+50 {
		t.Fatalf("vision estimated prompt_tokens=%d, want near %d", v.PromptTokens, llm.EstimatedTokensPerImage)
	}
	// Cached tokens: 700 (turn) + 500 (compaction) + 3*700 (task_title/voice/tts) = 3300.
	if rep.Totals.CachedPromptTokens == nil || *rep.Totals.CachedPromptTokens != 3300 {
		t.Fatalf("got cached=%v, want 3300", rep.Totals.CachedPromptTokens)
	}
	// Vision (no_usage) must keep CachedPromptTokens == nil (unknown).
	if byP[model.UsagePurposeVision].CachedPromptTokens != nil {
		t.Fatalf("expected nil cached tokens for estimated vision call, got %v", byP[model.UsagePurposeVision].CachedPromptTokens)
	}
}

type failingUsageStore struct {
	model.Store
	insertCalls int
	hasty       bool // an insert had less time than the store may wait
	mu          sync.Mutex
}

func (f *failingUsageStore) InsertLLMUsageBatch(ctx context.Context, events []model.LLMUsageEvent) error {
	f.mu.Lock()
	f.insertCalls++
	if d, ok := ctx.Deadline(); ok && time.Until(d) <= model.StoreBusyTimeout {
		f.hasty = true
	}
	f.mu.Unlock()
	return errors.New("disk full")
}

func TestRouterUsageWriteFailureDoesNotFailModelCall(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "fail_write.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(t.TempDir(), "auth", "secrets.key"))

	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	srv := newFakeOpenAIServer(t, "still succeeds", 0, nil)
	defer srv.Close()
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID: "ep-1", OwnerUserID: admin.ID, Name: "Stub", BaseURL: srv.URL + "/v1", Enabled: true,
	})
	mdl, _ := st.CreateLLMModel(ctx, model.LLMModel{
		ID: "m-1", EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "m", DisplayName: "M", Enabled: true,
	})
	_ = st.SetUserDefaultLLMModel(ctx, admin.ID, mdl.ID)
	pod, _ := st.CreatePod(ctx, model.Pod{ID: "pod-1", OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "main"})
	bot, _ := st.CreateBot(ctx, model.Bot{ID: "bot-1", PodID: pod.ID, Name: "coder"})

	wrapped := &failingUsageStore{Store: st}
	router := llm.NewRouter(wrapped, sealer, config.Config{DefaultContextTokens: 65536})
	target, err := router.ResolveBotModel(ctx, pod, bot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}
	resp, err := router.CompleteStream(ctx, model.ChatRequest{
		Priority: model.PriorityUI, UserID: admin.ID, BotID: bot.ID,
		Purpose: model.UsagePurposeTurn, Target: target,
		Messages: []model.ChatMessage{{Role: "user", Content: "hi"}},
	}, nil)
	if err != nil || resp.Content != "still succeeds" {
		t.Fatalf("model call must succeed even when ledger insert fails: resp=%+v err=%v", resp, err)
	}
	router.Close()
	wrapped.mu.Lock()
	calls, hasty := wrapped.insertCalls, wrapped.hasty
	wrapped.mu.Unlock()
	if calls == 0 {
		t.Fatalf("expected async writer to attempt InsertLLMUsageBatch on Close")
	}
	if hasty {
		t.Errorf("the usage writer gives up before the store does (%v)", model.StoreBusyTimeout)
	}
}

func TestRouterUsagePreHeaderCancelOnlyRecordsAfterRequestBodyWritten(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "wire_cancel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(t.TempDir(), "auth", "secrets.key"))

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin, AllowPrivateLLMEndpoints: true})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-1", OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "main"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{ID: "bot-1", PodID: pod.ID, Name: "coder"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	// 1. Endpoint whose TCP listener accepts connections and stalls the TLS
	//    handshake, so the HTTP request body is NEVER written to the wire.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()
	connAccepted := make(chan struct{}, 1)
	stopAccept := make(chan struct{})
	defer close(stopAccept)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		select {
		case connAccepted <- struct{}{}:
		default:
		}
		<-stopAccept
	}()

	epPreWire, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:          "ep-prewire",
		OwnerUserID: admin.ID,
		Name:        "StalledTLS",
		BaseURL:     "https://" + ln.Addr().String() + "/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint prewire: %v", err)
	}
	mdlPreWire, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID:          "m-prewire",
		EndpointID:  epPreWire.ID,
		OwnerUserID: admin.ID,
		ModelID:     "m-prewire",
		DisplayName: "PreWire",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel prewire: %v", err)
	}

	// 2. Endpoint that receives the complete HTTP request body and then stalls
	//    before writing response headers (simulating prompt eval / TTFT).
	bodyReceived := make(chan struct{}, 1)
	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case bodyReceived <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer stallSrv.Close()

	epPostWire, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:          "ep-postwire",
		OwnerUserID: admin.ID,
		Name:        "StalledHeaders",
		BaseURL:     stallSrv.URL + "/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint postwire: %v", err)
	}
	mdlPostWire, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID:          "m-postwire",
		EndpointID:  epPostWire.ID,
		OwnerUserID: admin.ID,
		ModelID:     "m-postwire",
		DisplayName: "PostWire",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel postwire: %v", err)
	}

	router := llm.NewRouter(st, sealer, config.Config{DefaultContextTokens: 65536})
	defer router.Close()

	// Case A: Cancelled during stalled TLS handshake (before request written).
	bot.LLMModelID = mdlPreWire.ID
	targetPre, err := router.ResolveBotModel(ctx, pod, bot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel prewire: %v", err)
	}
	preCtx, preCancel := context.WithCancel(ctx)
	preDone := make(chan error, 1)
	go func() {
		_, cerr := router.CompleteStream(preCtx, model.ChatRequest{
			Priority: model.PriorityUI, UserID: admin.ID, BotID: bot.ID,
			Purpose: model.UsagePurposeTurn, Target: targetPre,
			Messages: []model.ChatMessage{{Role: "user", Content: "cancelled before request written"}},
		}, nil)
		preDone <- cerr
	}()
	select {
	case <-connAccepted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for TCP connection to stalled TLS listener")
	}
	preCancel()
	if cerr := <-preDone; cerr == nil {
		t.Fatal("expected error from pre-wire cancellation")
	}

	// Case B: Cancelled after request body is written to the wire, before
	// response headers arrive.
	bot.LLMModelID = mdlPostWire.ID
	targetPost, err := router.ResolveBotModel(ctx, pod, bot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel postwire: %v", err)
	}
	wroteReq := make(chan struct{}, 1)
	postCtx, postCancel := context.WithCancel(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				select {
				case wroteReq <- struct{}{}:
				default:
				}
			}
		},
	}))
	postDone := make(chan error, 1)
	go func() {
		_, cerr := router.CompleteStream(postCtx, model.ChatRequest{
			Priority: model.PriorityUI, UserID: admin.ID, BotID: bot.ID,
			Purpose: model.UsagePurposeTurn, Target: targetPost,
			Messages: []model.ChatMessage{{Role: "user", Content: strings.Repeat("prompt payload ", 40)}},
		}, nil)
		postDone <- cerr
	}()
	select {
	case <-wroteReq:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WroteRequest")
	}
	select {
	case <-bodyReceived:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server to receive request body")
	}
	postCancel()
	if cerr := <-postDone; cerr == nil {
		t.Fatal("expected error from post-wire cancellation")
	}

	// Wait briefly for async afterDispatch enqueue, then flush.
	time.Sleep(50 * time.Millisecond)
	if err := router.FlushUsage(ctx); err != nil {
		t.Fatalf("FlushUsage: %v", err)
	}

	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: admin.ID})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage: %v", err)
	}
	if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 1 {
		t.Fatalf("expected exactly 1 estimated call (post-wire only), got %+v", rep.Totals)
	}
	if len(rep.ByModel) != 1 || rep.ByModel[0].LLMModelID != mdlPostWire.ID {
		t.Fatalf("expected only post-wire model %q recorded, got %+v", mdlPostWire.ID, rep.ByModel)
	}
	if rep.Totals.PromptTokens <= 0 || rep.Totals.CompletionTokens != 0 {
		t.Fatalf("expected positive estimated prompt tokens and 0 completion tokens, got %+v", rep.Totals)
	}
}
