package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestSec164S2_ReserveWaitStarvesOwnerAndOtherTenantsOnSFQPool verifies F1:
// Budget reservation waiting happens OUTSIDE endpoint SFQ slots, so a grantee
// with 1 slow stream + 3 waiting calls cannot saturate max_concurrent=4 and
// starve the model owner or other grantees on the same endpoint.
func TestSec164S2_ReserveWaitStarvesOwnerAndOtherTenantsOnSFQPool(t *testing.T) {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{}, 1)
	var ownerHit atomic.Int32
	var aliceHits atomic.Int32

	st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		msg := ""
		if len(body.Messages) > 0 {
			msg = body.Messages[0].Content
		}
		if msg == "owner-urgent" {
			ownerHit.Add(1)
			writeSSEUsageResponse(w, "owner-ok", 50, 10, 0)
			return
		}
		n := aliceHits.Add(1)
		if n == 1 {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-streamGate
		}
		writeSSEUsageResponse(w, "alice-ok", 100, 50, 0)
	})

	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}

	aliceTarget, err := router.ResolveBotModel(ctx, model.Pod{ID: "p-a", OwnerUserID: alice.ID}, model.Bot{ID: "b-a", PodID: "p-a"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel alice: %v", err)
	}
	ownerTarget, err := router.ResolveBotModel(ctx, model.Pod{ID: "p-o", OwnerUserID: owner.ID}, model.Bot{ID: "b-o", PodID: "p-o"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel owner: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = router.CompleteStream(ctx, model.ChatRequest{
			Priority:  model.PriorityUI,
			UserID:    alice.ID,
			BotID:     "b-a-0",
			Purpose:   model.UsagePurposeTurn,
			Target:    aliceTarget,
			MaxTokens: 1000,
			Messages:  []model.ChatMessage{{Role: "user", Content: "alice-slow"}},
		}, nil)
	}()
	<-firstEntered

	for i := 1; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = router.CompleteStream(ctx, model.ChatRequest{
				Priority:  model.PriorityUI,
				UserID:    alice.ID,
				BotID:     fmt.Sprintf("b-a-%d", idx),
				Purpose:   model.UsagePurposeTurn,
				Target:    aliceTarget,
				MaxTokens: 1000,
				Messages:  []model.ChatMessage{{Role: "user", Content: fmt.Sprintf("alice-wait-%d", idx)}},
			}, nil)
		}(i)
	}
	time.Sleep(80 * time.Millisecond)

	// Model owner runs a P0 call on their own endpoint: MUST complete immediately!
	ownerCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	_, ownerErr := router.CompleteStream(ownerCtx, model.ChatRequest{
		Priority:  model.PriorityUI,
		UserID:    owner.ID,
		BotID:     "b-o",
		Purpose:   model.UsagePurposeTurn,
		Target:    ownerTarget,
		MaxTokens: 256,
		Messages:  []model.ChatMessage{{Role: "user", Content: "owner-urgent"}},
	}, nil)

	close(streamGate)
	wg.Wait()

	if ownerErr != nil || ownerHit.Load() != 1 {
		t.Fatalf("model owner starved on their own endpoint: err=%v ownerHit=%d", ownerErr, ownerHit.Load())
	}
}

// TestSec164S2_ReserveWaitTimeoutAndRaiseWakeup verifies F1's bounded wait
// timeout (refuses with GrantBudgetExceededError) and immediate wakeup when
// the owner raises or clears the budget via NotifyGrantChanged.
func TestSec164S2_ReserveWaitTimeoutAndRaiseWakeup(t *testing.T) {
	t.Run("bounded_timeout_refuses_with_budget_error", func(t *testing.T) {
		ctx := context.Background()
		gate := make(chan struct{})
		firstEntered := make(chan struct{}, 1)
		var hits atomic.Int32

		st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				firstEntered <- struct{}{}
				<-gate
			}
			writeSSEUsageResponse(w, "ok", 50, 20, 0)
		})
		router.SetBudgetWaitTimeout(120 * time.Millisecond)
		if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay); err != nil {
			t.Fatal(err)
		}
		target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = router.CompleteStream(ctx, model.ChatRequest{
				UserID: alice.ID, BotID: "b1", Target: target, MaxTokens: 1000,
				Messages: []model.ChatMessage{{Role: "user", Content: "slow"}},
			}, nil)
		}()
		<-firstEntered

		_, call2Err := router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b2", Target: target, MaxTokens: 1000,
			Messages: []model.ChatMessage{{Role: "user", Content: "waiter"}},
		}, nil)
		close(gate)
		wg.Wait()

		if !errors.Is(call2Err, model.ErrGrantBudgetExceeded) {
			t.Fatalf("expected GrantBudgetExceededError on reserve wait timeout, got %v", call2Err)
		}
		if hits.Load() != 1 {
			t.Fatalf("timed-out call must not hit upstream: hits=%d", hits.Load())
		}
	})

	t.Run("budget_raise_wakes_waiter_while_call1_still_open", func(t *testing.T) {
		ctx := context.Background()
		gate := make(chan struct{})
		firstEntered := make(chan struct{}, 1)
		var call2Hit atomic.Int32

		st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Messages []struct{ Content string } `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Messages) > 0 && body.Messages[0].Content == "slow" {
				firstEntered <- struct{}{}
				<-gate
			} else {
				call2Hit.Add(1)
			}
			writeSSEUsageResponse(w, "ok", 50, 20, 0)
		})
		if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay); err != nil {
			t.Fatal(err)
		}
		target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = router.CompleteStream(ctx, model.ChatRequest{
				UserID: alice.ID, BotID: "b1", Target: target, MaxTokens: 1000,
				Messages: []model.ChatMessage{{Role: "user", Content: "slow"}},
			}, nil)
		}()
		<-firstEntered

		call2Done := make(chan error, 1)
		go func() {
			_, err := router.CompleteStream(ctx, model.ChatRequest{
				UserID: alice.ID, BotID: "b2", Target: target, MaxTokens: 1000,
				Messages: []model.ChatMessage{{Role: "user", Content: "waiter"}},
			}, nil)
			call2Done <- err
		}()
		time.Sleep(60 * time.Millisecond)

		// Raise budget to 10,000 and notify router while Call 1 is STILL blocked!
		if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 10000, model.BudgetPeriodDay); err != nil {
			t.Fatal(err)
		}
		router.NotifyGrantChanged(alice.ID, m.ID)

		select {
		case err := <-call2Done:
			if err != nil {
				close(gate)
				wg.Wait()
				t.Fatalf("expected waiter to succeed immediately on budget raise, got %v", err)
			}
		case <-time.After(2 * time.Second):
			close(gate)
			wg.Wait()
			t.Fatal("waiter did not wake up on NotifyGrantChanged after budget raise")
		}
		if call2Hit.Load() != 1 {
			t.Fatalf("expected call2 to reach upstream, call2Hit=%d", call2Hit.Load())
		}
		close(gate)
		wg.Wait()
	})
}

// TestSec164S2_RevokedGrantBypassOnReserveWakeup verifies F2:
// Revoking a grant, disabling a model/endpoint/user, or removing tool support
// while Call 2 waits in Reserve MUST fail closed on wakeup.
func TestSec164S2_RevokedGrantBypassOnReserveWakeup(t *testing.T) {
	for _, mode := range []string{"revoke_grant", "disable_model", "disable_endpoint", "disable_user", "drop_tools"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			gate := make(chan struct{})
			firstEntered := make(chan struct{}, 1)
			var hits atomic.Int32

			st, router, owner, alice, ep, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					select {
					case firstEntered <- struct{}{}:
					default:
					}
					<-gate
				}
				writeSSEUsageResponse(w, "ok", 80, 20, 0)
			})

			if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 5000, model.BudgetPeriodDay); err != nil {
				t.Fatalf("UpdateLLMGrantBudget: %v", err)
			}
			target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p-a", OwnerUserID: alice.ID}, model.Bot{ID: "b-a", PodID: "p-a"}, "chat")
			if err != nil {
				t.Fatalf("ResolveBotModel: %v", err)
			}
			if mode == "drop_tools" {
				target.RequireTools = true
			}

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = router.CompleteStream(ctx, model.ChatRequest{
					UserID: alice.ID, BotID: "b1", Purpose: model.UsagePurposeTurn,
					Target: target, MaxTokens: 5000,
					Messages: []model.ChatMessage{{Role: "user", Content: "call-1"}},
				}, nil)
			}()
			<-firstEntered

			var call2Err error
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, call2Err = router.CompleteStream(ctx, model.ChatRequest{
					UserID: alice.ID, BotID: "b2", Purpose: model.UsagePurposeTurn,
					Target: target, MaxTokens: 5000,
					Messages: []model.ChatMessage{{Role: "user", Content: "call-2"}},
				}, nil)
			}()
			time.Sleep(60 * time.Millisecond)

			switch mode {
			case "revoke_grant":
				if err := st.RevokeLLMModelGrant(ctx, owner.ID, m.ID, alice.ID); err != nil {
					t.Fatalf("RevokeLLMModelGrant: %v", err)
				}
			case "disable_model":
				m.Enabled = false
				if _, err := st.UpdateLLMModel(ctx, m); err != nil {
					t.Fatalf("UpdateLLMModel disable: %v", err)
				}
			case "disable_endpoint":
				ep.Enabled = false
				if _, err := st.UpdateLLMEndpoint(ctx, ep); err != nil {
					t.Fatalf("UpdateLLMEndpoint disable: %v", err)
				}
			case "disable_user":
				alice.Disabled = true
				if _, err := st.UpdateUserAdmin(ctx, alice); err != nil {
					t.Fatalf("UpdateUserAdmin disable: %v", err)
				}
			case "drop_tools":
				m.SupportsTools = false
				if _, err := st.UpdateLLMModel(ctx, m); err != nil {
					t.Fatalf("UpdateLLMModel drop tools: %v", err)
				}
			}

			close(gate)
			wg.Wait()

			if hits.Load() != 1 || !errors.Is(call2Err, model.ErrBotModelUnavailable) {
				t.Fatalf("Call 2 bypassed %s after Reserve wakeup: hits=%d call2Err=%v", mode, hits.Load(), call2Err)
			}
		})
	}
}

// TestSec164S2_ConcurrentReserveMultiCallOvershoot verifies F7:
// Reserve admits a concurrent call ONLY if reserved == 0 or
// used + reserved + estTokens <= limit, preventing 2 concurrent calls from
// both overshooting a 10,000-token budget.
func TestSec164S2_ConcurrentReserveMultiCallOvershoot(t *testing.T) {
	ctx := context.Background()
	gate := make(chan struct{})
	firstEntered := make(chan struct{}, 1)
	var hits atomic.Int32

	st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-gate
		}
		writeSSEUsageResponse(w, "big", 2000, 9000, 0)
	})

	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 10000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}
	target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p-a", OwnerUserID: alice.ID}, model.Bot{ID: "b-a", PodID: "p-a"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b-0", Purpose: model.UsagePurposeTurn,
			Target: target, MaxTokens: 9000,
			Messages: []model.ChatMessage{{Role: "user", Content: "short"}},
		}, nil)
	}()
	<-firstEntered

	var call2Err error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, call2Err = router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b-1", Purpose: model.UsagePurposeTurn,
			Target: target, MaxTokens: 9000,
			Messages: []model.ChatMessage{{Role: "user", Content: "short"}},
		}, nil)
	}()

	time.Sleep(80 * time.Millisecond)
	close(gate)
	wg.Wait()

	if hits.Load() != 1 || !errors.Is(call2Err, model.ErrGrantBudgetExceeded) {
		used, _ := st.QueryGrantPeriodSpend(ctx, alice.ID, m.ID, "2000-01-01", "2099-12-31")
		t.Fatalf("multi-call overshoot occurred: hits=%d total_spend=%d call2Err=%v", hits.Load(), used, call2Err)
	}
}

// TestSec164S2_MidnightCrossingNoticeAndPromptZeroFallback verifies Nit 1
// (prompt=0, comp>0 on budgeted call estimates prompt tokens) and Nit 2
// (call reserved at 23:59:59 UTC and settled at 00:00:01 UTC evaluates notices
// against Day 2).
func TestSec164S2_MidnightCrossingNoticeAndPromptZeroFallback(t *testing.T) {
	ctx := context.Background()
	t.Run("midnight_crossing_evaluates_day2_notice", func(t *testing.T) {
		var clockMu sync.Mutex
		now := time.Date(2026, 6, 10, 23, 59, 59, 0, time.UTC)

		st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
			// Advance clock across UTC midnight before returning response!
			clockMu.Lock()
			now = time.Date(2026, 6, 11, 0, 0, 1, 0, time.UTC)
			clockMu.Unlock()
			writeSSEUsageResponse(w, "midnight", 850, 50, 0)
		})
		router.SetClock(func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		})
		var notices []model.LLMBudgetNotice
		var nMu sync.Mutex
		router.SetBudgetNoticeHandler(func(n model.LLMBudgetNotice) {
			nMu.Lock()
			notices = append(notices, n)
			nMu.Unlock()
		})
		if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay); err != nil {
			t.Fatal(err)
		}
		target, _ := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
		if _, err := router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b", Target: target,
			Messages: []model.ChatMessage{{Role: "user", Content: "hi"}},
		}, nil); err != nil {
			t.Fatal(err)
		}
		nMu.Lock()
		defer nMu.Unlock()
		if len(notices) != 1 || notices[0].PeriodKey != "day:2026-06-11" || notices[0].Threshold != model.BudgetNoticeThresholdWarn80 {
			t.Fatalf("expected day:2026-06-11 warn80 notice on midnight crossing, got %+v", notices)
		}
	})

	t.Run("budgeted_prompt_zero_comp_positive_falls_back_to_estimator", func(t *testing.T) {
		st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSEUsageResponse(w, "ok", 0, 5, 0)
		})
		if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 10, model.BudgetPeriodDay); err != nil {
			t.Fatal(err)
		}
		target, _ := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
		if _, err := router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b", Target: target,
			Messages: []model.ChatMessage{{Role: "user", Content: "this prompt has plenty of tokens so prompt_tokens=0 must estimate"}},
		}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b", Target: target,
			Messages: []model.ChatMessage{{Role: "user", Content: "blocked"}},
		}, nil); !errors.Is(err, model.ErrGrantBudgetExceeded) {
			t.Fatalf("expected prompt=0 fallback to enforce budget, got %v", err)
		}
	})
}

type failingInsertStore struct {
	model.Store
	failInsert atomic.Bool
	hasty      atomic.Bool // an insert had less time than the store may wait
}

func (f *failingInsertStore) InsertLLMUsageBatch(ctx context.Context, events []model.LLMUsageEvent) error {
	if d, ok := ctx.Deadline(); ok && time.Until(d) <= model.StoreBusyTimeout {
		f.hasty.Store(true)
	}
	if f.failInsert.Load() {
		return errors.New("simulated sqlite disk full")
	}
	return f.Store.InsertLLMUsageBatch(ctx, events)
}

func TestSec164S2_AccountingHardeningChecks(t *testing.T) {
	ctx := context.Background()

	t.Run("revoke_regrant_restart_two_models_and_grantee_isolation", func(t *testing.T) {
		var mode atomic.Int32
		st, router, owner, alice, ep, m1, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
			switch mode.Load() {
			case 1:
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial reply text here\"}}]}\n\n")
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				<-r.Context().Done()
			case 2:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("upstream error"))
			default:
				writeSSEUsageResponse(w, "ok", 400, 200, 100)
			}
		})

		bob, _ := st.CreateUser(ctx, model.User{Username: "bob", DisplayName: "Bob", Role: model.UserRoleUser})
		m2, _ := st.CreateLLMModel(ctx, model.LLMModel{
			EndpointID: ep.ID, OwnerUserID: owner.ID, ModelID: "qwen-m2", DisplayName: "Model 2",
			MaxTokens: 256, SupportsTools: true, Enabled: true,
		})
		_, _ = st.GrantLLMModel(ctx, alice.ID, owner.ID, m2.ID)
		_, _ = st.GrantLLMModel(ctx, bob.ID, owner.ID, m1.ID)
		_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m1.ID, alice.ID, 1000, model.BudgetPeriodDay)
		_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m2.ID, alice.ID, 1000, model.BudgetPeriodDay)
		_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m1.ID, bob.ID, 1000, model.BudgetPeriodDay)

		now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
		router.SetClock(func() time.Time { return now })

		aliceT1, _ := router.ResolveBotModel(ctx, model.Pod{ID: "pa", OwnerUserID: alice.ID}, model.Bot{ID: "ba", PodID: "pa", LLMModelID: m1.ID}, "chat")
		aliceT2, _ := router.ResolveBotModel(ctx, model.Pod{ID: "pa", OwnerUserID: alice.ID}, model.Bot{ID: "ba2", PodID: "pa", LLMModelID: m2.ID}, "chat")
		bobT1, _ := router.ResolveBotModel(ctx, model.Pod{ID: "pb", OwnerUserID: bob.ID}, model.Bot{ID: "bb", PodID: "pb", LLMModelID: m1.ID}, "chat")

		if _, err := router.CompleteStream(ctx, model.ChatRequest{UserID: alice.ID, BotID: "ba", Target: aliceT1, Messages: []model.ChatMessage{{Role: "user", Content: "1"}}}, nil); err != nil {
			t.Fatalf("alice m1 call 1: %v", err)
		}
		if _, err := router.CompleteStream(ctx, model.ChatRequest{UserID: alice.ID, BotID: "ba", Target: aliceT1, Messages: []model.ChatMessage{{Role: "user", Content: "2"}}}, nil); err != nil {
			t.Fatalf("alice m1 call 2: %v", err)
		}
		if _, err := router.CompleteStream(ctx, model.ChatRequest{UserID: alice.ID, BotID: "ba", Target: aliceT1, Messages: []model.ChatMessage{{Role: "user", Content: "3"}}}, nil); !errors.Is(err, model.ErrGrantBudgetExceeded) {
			t.Fatalf("alice m1 call 3 expected budget exceeded, got %v", err)
		}

		if err := st.RevokeLLMModelGrant(ctx, owner.ID, m1.ID, alice.ID); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if _, err := st.GrantLLMModel(ctx, alice.ID, owner.ID, m1.ID); err != nil {
			t.Fatalf("re-grant: %v", err)
		}
		if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m1.ID, alice.ID, 1000, model.BudgetPeriodDay); err != nil {
			t.Fatalf("re-budget: %v", err)
		}
		if _, err := router.ResolveBotModel(ctx, model.Pod{ID: "pa", OwnerUserID: alice.ID}, model.Bot{ID: "ba", PodID: "pa", LLMModelID: m1.ID}, "chat"); !errors.Is(err, model.ErrGrantBudgetExceeded) {
			t.Fatalf("revoke+regrant bypassed budget! err=%v", err)
		}

		router2 := NewRouter(st, nil, config.Config{DefaultContextTokens: 32768})
		defer router2.Close()
		router2.SetClock(func() time.Time { return now })
		if _, err := router2.ResolveBotModel(ctx, model.Pod{ID: "pa", OwnerUserID: alice.ID}, model.Bot{ID: "ba", PodID: "pa", LLMModelID: m1.ID}, "chat"); !errors.Is(err, model.ErrGrantBudgetExceeded) {
			t.Fatalf("restart bypassed budget! err=%v", err)
		}

		if _, err := router.CompleteStream(ctx, model.ChatRequest{UserID: alice.ID, BotID: "ba2", Target: aliceT2, Messages: []model.ChatMessage{{Role: "user", Content: "m2"}}}, nil); err != nil {
			t.Fatalf("alice m2 should work independently: %v", err)
		}
		if _, err := router.CompleteStream(ctx, model.ChatRequest{UserID: bob.ID, BotID: "bb", Target: bobT1, Messages: []model.ChatMessage{{Role: "user", Content: "bob"}}}, nil); err != nil {
			t.Fatalf("bob m1 should not be affected by alice: %v", err)
		}

		mode.Store(1)
		cctx, ccancel := context.WithCancel(ctx)
		_, _ = router.CompleteStream(cctx, model.ChatRequest{
			UserID: bob.ID, BotID: "bb", Target: bobT1,
			Messages: []model.ChatMessage{{Role: "user", Content: "long prompt for midstream cancel estimation test"}},
		}, func(d model.StreamDelta) {
			if d.ContentDelta != "" {
				ccancel()
			}
		})
		var usedAfterCancel int64
		dl := time.Now().Add(2 * time.Second)
		for time.Now().Before(dl) {
			usedAfterCancel, _ = st.QueryGrantPeriodSpend(ctx, bob.ID, m1.ID, "2026-07-31", "2026-07-31")
			if usedAfterCancel > 600 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if usedAfterCancel <= 600 {
			t.Fatalf("mid-stream cancel failed to record estimated tokens: used=%d", usedAfterCancel)
		}

		mode.Store(2)
		if _, err := router.CompleteStream(ctx, model.ChatRequest{
			UserID: bob.ID, BotID: "bb", Target: bobT1,
			Messages: []model.ChatMessage{{Role: "user", Content: "error call prompt"}},
		}, nil); err == nil {
			t.Fatalf("expected HTTP 500 error")
		}
		usedAfterErr, _ := st.QueryGrantPeriodSpend(ctx, bob.ID, m1.ID, "2026-07-31", "2026-07-31")
		if usedAfterErr != usedAfterCancel {
			t.Fatalf("HTTP 500 should not charge tokens: before=%d after=%d", usedAfterCancel, usedAfterErr)
		}
		mode.Store(0)
		if _, err := router.CompleteStream(ctx, model.ChatRequest{
			UserID: bob.ID, BotID: "bb", Target: bobT1,
			Messages: []model.ChatMessage{{Role: "user", Content: "after 500"}},
		}, nil); err != nil {
			t.Fatalf("HTTP 500 leaked budget reservation! next call failed: %v", err)
		}
	})

	t.Run("db_write_failure_in_memory_fallback", func(t *testing.T) {
		st, _, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSEUsageResponse(w, "ok", 600, 500, 0)
		})
		if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay); err != nil {
			t.Fatalf("UpdateLLMGrantBudget: %v", err)
		}
		fst := &failingInsertStore{Store: st}
		fst.failInsert.Store(true)
		router := NewRouter(fst, nil, config.Config{DefaultContextTokens: 32768})
		defer router.Close()

		target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
		if err != nil {
			t.Fatalf("ResolveBotModel: %v", err)
		}
		if _, err := router.CompleteStream(ctx, model.ChatRequest{UserID: alice.ID, BotID: "b", Target: target, Messages: []model.ChatMessage{{Role: "user", Content: "1"}}}, nil); err != nil {
			t.Fatalf("call 1: %v", err)
		}
		if _, err := router.CompleteStream(ctx, model.ChatRequest{UserID: alice.ID, BotID: "b", Target: target, Messages: []model.ChatMessage{{Role: "user", Content: "2"}}}, nil); !errors.Is(err, model.ErrGrantBudgetExceeded) {
			t.Fatalf("DB write failure fallback failed to block call 2! err=%v", err)
		}
		if fst.hasty.Load() {
			t.Errorf("the ledger write gives up before the store does (%v)", model.StoreBusyTimeout)
		}
	})

	t.Run("rollup_crossing_month_period", func(t *testing.T) {
		st, router, owner, alice, ep, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSEUsageResponse(w, "ok", 100, 100, 0)
		})
		if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodMonth); err != nil {
			t.Fatalf("UpdateLLMGrantBudget: %v", err)
		}
		_ = st.InsertLLMUsageBatch(ctx, []model.LLMUsageEvent{
			{SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, EndpointID: ep.ID, LLMModelID: m.ID, BotID: "b1", Purpose: model.UsagePurposeTurn, PromptTokens: 500, CompletionTokens: 100, Day: "2026-07-01", CreatedAt: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)},
			{SpenderUserID: alice.ID, EndpointOwnerUserID: owner.ID, EndpointID: ep.ID, LLMModelID: m.ID, BotID: "b1", Purpose: model.UsagePurposeTurn, PromptTokens: 300, CompletionTokens: 100, Day: "2026-07-31", CreatedAt: time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC)},
		})
		if _, err := st.RollupLLMUsage(ctx, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("RollupLLMUsage: %v", err)
		}
		julySpend, err := st.QueryGrantPeriodSpend(ctx, alice.ID, m.ID, "2026-07-01", "2026-07-31")
		if err != nil || julySpend != 1000 {
			t.Fatalf("split daily+events July spend = %d (err=%v), want 1000", julySpend, err)
		}
		router.SetClock(func() time.Time { return time.Date(2026, 7, 31, 23, 59, 59, 0, time.UTC) })
		if _, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b1", PodID: "p"}, "chat"); !errors.Is(err, model.ErrGrantBudgetExceeded) {
			t.Fatalf("expected blocked at 2026-07-31 23:59:59, got %v", err)
		}
		router.SetClock(func() time.Time { return time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC) })
		if _, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b1", PodID: "p"}, "chat"); err != nil {
			t.Fatalf("expected allowed at 2026-08-01 00:00:00, got %v", err)
		}
	})
}
