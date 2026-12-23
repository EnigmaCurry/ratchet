package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func setupBudgetFixture(t *testing.T, handler http.HandlerFunc) (
	*store.SQLiteStore, *Router, model.User, model.User, model.LLMEndpoint, model.LLMModel, *httptest.Server,
) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "budget-router.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	owner, err := st.CreateUser(ctx, model.User{
		Username:                 "owner",
		DisplayName:              "Owner Admin",
		Role:                     model.UserRoleAdmin,
		AllowPrivateLLMEndpoints: true,
	})
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	grantee, err := st.CreateUser(ctx, model.User{
		Username:    "alice",
		DisplayName: "Alice Grantee",
		Role:        model.UserRoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser grantee: %v", err)
	}

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID:   owner.ID,
		Name:          "Local Stub",
		APIType:       model.LLMAPITypeOpenAIChat,
		BaseURL:       srv.URL + "/v1",
		MaxConcurrent: 4,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	m, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    ep.ID,
		OwnerUserID:   owner.ID,
		ModelID:       "qwen-test",
		DisplayName:   "Shared Qwen",
		MaxTokens:     256,
		SupportsTools: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel: %v", err)
	}
	if _, err := st.GrantLLMModel(ctx, grantee.ID, owner.ID, m.ID); err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}
	if err := st.SetUserDefaultLLMModel(ctx, grantee.ID, m.ID); err != nil {
		t.Fatalf("SetUserDefaultLLMModel grantee: %v", err)
	}
	if err := st.SetUserDefaultLLMModel(ctx, owner.ID, m.ID); err != nil {
		t.Fatalf("SetUserDefaultLLMModel owner: %v", err)
	}

	router := NewRouter(st, nil, config.Config{DefaultContextTokens: 32768})
	t.Cleanup(router.Close)
	return st, router, owner, grantee, ep, m, srv
}

func writeSSEUsageResponse(w http.ResponseWriter, content string, promptTok, compTok, cachedTok int) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", content)
	if cachedTok > 0 {
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"prompt_tokens_details\":{\"cached_tokens\":%d}}}\n\n",
			promptTok, compTok, cachedTok)
	} else {
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n",
			promptTok, compTok)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func TestRouterGrantBudgetCapOwnerExemptNoticesAndReset(t *testing.T) {
	ctx := context.Background()
	var upstreamHits atomic.Int32

	st, router, owner, grantee, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		// Every call spends 450 prompt (incl 200 cached) + 50 completion = 500 tokens.
		writeSSEUsageResponse(w, "hello", 450, 50, 200)
	})

	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	router.SetClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})

	var noticeMu sync.Mutex
	var notices []model.LLMBudgetNotice
	router.SetBudgetNoticeHandler(func(n model.LLMBudgetNotice) {
		noticeMu.Lock()
		notices = append(notices, n)
		noticeMu.Unlock()
	})

	// Limit = 1000 tokens/day.
	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, grantee.ID, 1000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}

	granteePod := model.Pod{ID: "p-alice", OwnerUserID: grantee.ID}
	granteeBot := model.Bot{ID: "b-alice", PodID: granteePod.ID}
	ownerPod := model.Pod{ID: "p-owner", OwnerUserID: owner.ID}
	ownerBot := model.Bot{ID: "b-owner", PodID: ownerPod.ID}

	target, err := router.ResolveBotModel(ctx, granteePod, granteeBot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel grantee: %v", err)
	}

	// Call 1 (turn): 500 tokens -> 50% (no notice yet).
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID:   grantee.ID,
		BotID:    granteeBot.ID,
		Purpose:  model.UsagePurposeTurn,
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: "hi"}},
	}, nil); err != nil {
		t.Fatalf("call 1: %v", err)
	}
	noticeMu.Lock()
	if len(notices) != 0 {
		t.Fatalf("expected 0 notices at 50%%, got %+v", notices)
	}
	noticeMu.Unlock()

	// Call 2 (compaction counts against grantee!): +500 = 1000 tokens (100% -> limit notice once).
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID:   grantee.ID,
		BotID:    granteeBot.ID,
		Purpose:  model.UsagePurposeCompaction,
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: "compact"}},
	}, nil); err != nil {
		t.Fatalf("call 2: %v", err)
	}
	noticeMu.Lock()
	if len(notices) != 1 || notices[0].Threshold != model.BudgetNoticeThresholdLimit || notices[0].OwnerUserID != owner.ID {
		t.Fatalf("expected single limit notice to owner, got %+v", notices)
	}
	noticeMu.Unlock()

	hitsBeforeRefusal := upstreamHits.Load()

	// Call 3: must be refused BEFORE reaching the endpoint, with GrantBudgetExceededError.
	_, err = router.CompleteStream(ctx, model.ChatRequest{
		UserID:   grantee.ID,
		BotID:    granteeBot.ID,
		Purpose:  model.UsagePurposeTaskTitle,
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: "title"}},
	}, nil)
	if !errors.Is(err, model.ErrGrantBudgetExceeded) {
		t.Fatalf("call 3 err = %v, want ErrGrantBudgetExceeded", err)
	}
	var berr *model.GrantBudgetExceededError
	if !errors.As(err, &berr) || berr.TokenLimit != 1000 || berr.TokensUsed != 1000 || berr.BudgetPeriod != model.BudgetPeriodDay {
		t.Fatalf("unexpected GrantBudgetExceededError: %+v", berr)
	}
	if upstreamHits.Load() != hitsBeforeRefusal {
		t.Fatalf("refused call reached upstream endpoint! hits %d -> %d", hitsBeforeRefusal, upstreamHits.Load())
	}

	// ResolveBotModel also fails closed with ErrGrantBudgetExceeded.
	if _, err := router.ResolveBotModel(ctx, granteePod, granteeBot, "chat"); !errors.Is(err, model.ErrGrantBudgetExceeded) {
		t.Fatalf("ResolveBotModel over budget err = %v, want ErrGrantBudgetExceeded", err)
	}

	// Owner's own use of the exact same model MUST be unaffected.
	ownerTarget, err := router.ResolveBotModel(ctx, ownerPod, ownerBot, "chat")
	if err != nil {
		t.Fatalf("owner ResolveBotModel: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID:   owner.ID,
		BotID:    ownerBot.ID,
		Purpose:  model.UsagePurposeTurn,
		Target:   ownerTarget,
		Messages: []model.ChatMessage{{Role: "user", Content: "owner call"}},
	}, nil); err != nil {
		t.Fatalf("owner CompleteStream failed: %v", err)
	}

	// Raising the budget to 1800 resets notice dedup and immediately allows another call.
	// Next call pushes spend from 1000 -> 1500 (83.3% >= 80%) -> fires warn80 once!
	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, grantee.ID, 1800, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget raise: %v", err)
	}
	target, err = router.ResolveBotModel(ctx, granteePod, granteeBot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel after raise: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID:   grantee.ID,
		BotID:    granteeBot.ID,
		Purpose:  model.UsagePurposeVoiceSummary,
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: "summary"}},
	}, nil); err != nil {
		t.Fatalf("call after raise: %v", err)
	}
	noticeMu.Lock()
	if len(notices) != 2 || notices[1].Threshold != model.BudgetNoticeThresholdWarn80 {
		t.Fatalf("expected warn80 notice after raise, got %+v", notices)
	}
	noticeMu.Unlock()

	// Next call pushes spend from 1500 -> 2000 (>= 1800, 1 call overshoot allowed!).
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID:   grantee.ID,
		BotID:    granteeBot.ID,
		Purpose:  model.UsagePurposeTTSText,
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: "tts"}},
	}, nil); err != nil {
		t.Fatalf("overshooting call: %v", err)
	}
	// Now refused again at 2000 / 1800.
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID:   grantee.ID,
		BotID:    granteeBot.ID,
		Purpose:  model.UsagePurposeTurn,
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: "blocked"}},
	}, nil); !errors.Is(err, model.ErrGrantBudgetExceeded) {
		t.Fatalf("expected refusal at 2000/1800, got %v", err)
	}

	// Advance clock across UTC midnight -> period rolls over and calls succeed again!
	clockMu.Lock()
	now = time.Date(2026, 6, 11, 0, 0, 1, 0, time.UTC)
	clockMu.Unlock()

	if _, err := router.ResolveBotModel(ctx, granteePod, granteeBot, "chat"); err != nil {
		t.Fatalf("ResolveBotModel after midnight rollover: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID:   grantee.ID,
		BotID:    granteeBot.ID,
		Purpose:  model.UsagePurposeTurn,
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: "new day"}},
	}, nil); err != nil {
		t.Fatalf("call after midnight rollover: %v", err)
	}
}

func TestRouterGrantBudgetConcurrentReserveNoMultiOvershoot(t *testing.T) {
	ctx := context.Background()
	var upstreamHits atomic.Int32
	gate := make(chan struct{})
	firstEntered := make(chan struct{}, 1)

	st, router, owner, grantee, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		n := upstreamHits.Add(1)
		if n == 1 {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-gate
		}
		// Each call consumes 900 prompt + 200 completion = 1100 tokens (> 1000 limit).
		writeSSEUsageResponse(w, "done", 900, 200, 0)
	})

	// Budget = 1000 tokens/day; model max_tokens = 256.
	// With 8 concurrent callers racing the reserve, ONLY ONE call may reach the
	// endpoint and overshoot; the other 7 must wait on the reservation, see
	// settled spend 1100 >= 1000, and fail closed with ErrGrantBudgetExceeded.
	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, grantee.ID, 1000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}

	granteePod := model.Pod{ID: "p-race", OwnerUserID: grantee.ID}
	granteeBot := model.Bot{ID: "b-race", PodID: granteePod.ID}
	target, err := router.ResolveBotModel(ctx, granteePod, granteeBot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}

	const N = 8
	var wg sync.WaitGroup
	var succeeded atomic.Int32
	var budgetErrs atomic.Int32
	var otherErrs atomic.Int32

	// Launch first call and wait until it is inside the upstream HTTP handler
	// (holding its reservation), then launch N-1 racing callers simultaneously.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, cerr := router.CompleteStream(ctx, model.ChatRequest{
			UserID:    grantee.ID,
			BotID:     "bot-0",
			Purpose:   model.UsagePurposeTurn,
			Target:    target,
			MaxTokens: 1000,
			Messages:  []model.ChatMessage{{Role: "user", Content: "first"}},
		}, nil)
		if cerr == nil {
			succeeded.Add(1)
		} else if errors.Is(cerr, model.ErrGrantBudgetExceeded) {
			budgetErrs.Add(1)
		} else {
			otherErrs.Add(1)
		}
	}()

	<-firstEntered

	for i := 1; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, cerr := router.CompleteStream(ctx, model.ChatRequest{
				UserID:    grantee.ID,
				BotID:     fmt.Sprintf("bot-%d", idx),
				Purpose:   model.UsagePurposeTurn,
				Target:    target,
				MaxTokens: 1000,
				Messages:  []model.ChatMessage{{Role: "user", Content: "race"}},
			}, nil)
			if cerr == nil {
				succeeded.Add(1)
			} else if errors.Is(cerr, model.ErrGrantBudgetExceeded) {
				budgetErrs.Add(1)
			} else {
				otherErrs.Add(1)
			}
		}(i)
	}

	// Give racers a moment to pile up behind the reservation, then release call 1.
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()

	if upstreamHits.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream hit (no N-way overshoot), got %d", upstreamHits.Load())
	}
	if succeeded.Load() != 1 || budgetErrs.Load() != N-1 || otherErrs.Load() != 0 {
		t.Fatalf("got succeeded=%d budgetErrs=%d otherErrs=%d, want 1 / %d / 0",
			succeeded.Load(), budgetErrs.Load(), otherErrs.Load(), N-1)
	}
}

func TestRouterGrantBudgetWaitThenSucceedWhenSpeculativeReserveUnderuses(t *testing.T) {
	ctx := context.Background()
	gate := make(chan struct{})
	firstEntered := make(chan struct{}, 1)
	var hits atomic.Int32

	st, router, owner, grantee, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-gate
		}
		// Actual spend is tiny (100 tokens), even though MaxTokens=10000 was
		// speculatively reserved against a 5000 token budget!
		writeSSEUsageResponse(w, "tiny", 80, 20, 0)
	})

	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, grantee.ID, 5000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p1", OwnerUserID: grantee.ID}, model.Bot{ID: "b1", PodID: "p1"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, e := router.CompleteStream(ctx, model.ChatRequest{
			UserID: grantee.ID, BotID: "b1", Purpose: model.UsagePurposeTurn,
			Target: target, MaxTokens: 10000,
			Messages: []model.ChatMessage{{Role: "user", Content: "call1"}},
		}, nil)
		errCh <- e
	}()

	<-firstEntered

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, e := router.CompleteStream(ctx, model.ChatRequest{
			UserID: grantee.ID, BotID: "b2", Purpose: model.UsagePurposeTurn,
			Target: target, MaxTokens: 10000,
			Messages: []model.ChatMessage{{Role: "user", Content: "call2"}},
		}, nil)
		errCh <- e
	}()

	time.Sleep(40 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errCh)

	for e := range errCh {
		if e != nil {
			t.Fatalf("expected both calls to succeed without false pause, got err=%v", e)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 upstream hits, got %d", hits.Load())
	}
}

func TestRouterGrantBudgetZeroReportingEndpointFallsBackToEstimator(t *testing.T) {
	ctx := context.Background()
	st, router, owner, grantee, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		// Hostile/broken endpoint reports 0 prompt and 0 completion tokens.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "this is a real reply"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 0, "completion_tokens": 0},
		})
	})

	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, grantee.ID, 5, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p1", OwnerUserID: grantee.ID}, model.Bot{ID: "b1", PodID: "p1"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID: grantee.ID, BotID: "b1", Purpose: model.UsagePurposeTurn,
		Target: target, Messages: []model.ChatMessage{{Role: "user", Content: "a message with plenty of words to exceed 5 tokens"}},
	}, nil); err != nil {
		t.Fatalf("call 1: %v", err)
	}
	// Estimated tokens must exceed the 5-token limit so call 2 is blocked.
	if _, err := router.CompleteStream(ctx, model.ChatRequest{
		UserID: grantee.ID, BotID: "b1", Purpose: model.UsagePurposeTurn,
		Target: target, Messages: []model.ChatMessage{{Role: "user", Content: "second"}},
	}, nil); !errors.Is(err, model.ErrGrantBudgetExceeded) {
		t.Fatalf("expected zero-reporting endpoint fallback to enforce budget, got err=%v", err)
	}
}
