package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestR2_LostWakeupDuringGrantRaiseBetweenReadAndLock verifies that a budget
// raise + NotifyGrantChanged arriving between reserveGrantBudgetBeforeQueue's
// initial GetAccessibleLLMModel read (or revalidate read) and gs.mu.Lock()
// never causes a lost wake-up (monotonic generation counter triggers an
// immediate revalidation instead of sleeping for waitTimeout).
type delayGrantStore struct {
	model.Store
	hookActive   atomic.Bool
	enteredGet   chan struct{}
	releaseGet   chan struct{}
	targetUserID string
}

func (d *delayGrantStore) GetAccessibleLLMModel(ctx context.Context, userID, modelRowID string) (*model.AccessibleLLMModel, error) {
	acc, err := d.Store.GetAccessibleLLMModel(ctx, userID, modelRowID)
	if d.hookActive.Load() && userID == d.targetUserID {
		d.hookActive.Store(false)
		close(d.enteredGet)
		<-d.releaseGet
	}
	return acc, err
}

func TestR2_LostWakeupDuringGrantRaiseBetweenReadAndLock(t *testing.T) {
	ctx := context.Background()
	gate := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstHit atomic.Bool

	st, _, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if firstHit.CompareAndSwap(false, true) {
			close(firstEntered)
			<-gate
		}
		writeSSEUsageResponse(w, "ok", 100, 50, 0)
	})

	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 10000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("UpdateLLMGrantBudget: %v", err)
	}

	dst := &delayGrantStore{
		Store:        st,
		enteredGet:   make(chan struct{}),
		releaseGet:   make(chan struct{}),
		targetUserID: alice.ID,
	}
	router := NewRouter(dst, nil, config.Config{DefaultContextTokens: 32768})
	defer router.Close()
	router.SetBudgetWaitTimeout(300 * time.Millisecond)

	target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}

	// Call 1 holds reservation of ~9005 on 10,000 budget.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b1", Purpose: model.UsagePurposeTurn,
			Target: target, MaxTokens: 9000,
			Messages: []model.ChatMessage{{Role: "user", Content: "c1"}},
		}, nil)
	}()
	<-firstEntered

	// Arm delay hook so Call 2 pauses right AFTER reading stale TokenLimit=10000
	// and right BEFORE Reserve acquires gs.mu.Lock().
	dst.hookActive.Store(true)
	call2Done := make(chan error, 1)
	go func() {
		_, cerr := router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b2", Purpose: model.UsagePurposeTurn,
			Target: target, MaxTokens: 9000,
			Messages: []model.ChatMessage{{Role: "user", Content: "c2"}},
		}, nil)
		call2Done <- cerr
	}()
	<-dst.enteredGet

	// While Call 2 holds stale limit=10000 (not yet in Reserve), Owner raises budget to 500,000 and calls NotifyGrantChanged.
	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 500000, model.BudgetPeriodDay); err != nil {
		t.Fatalf("raise budget: %v", err)
	}
	router.NotifyGrantChanged(alice.ID, m.ID)

	// Now let Call 2 enter Reserve with stale limit=10000.
	close(dst.releaseGet)

	start := time.Now()
	cerr := <-call2Done
	elapsed := time.Since(start)

	close(gate)
	wg.Wait()

	if cerr != nil {
		t.Errorf("lost wake-up: Call 2 failed after %v with err=%v despite budget raised to 500,000 and NotifyGrantChanged called", elapsed, cerr)
	}
}

// TestR2_ThunderingHerdWakeStormLockOrderAndOwnerFairness tests:
// - 32 concurrent grantee waiters parked outside SFQ (at the per-grant cap)
// - Repeated grant edits (wake storm) do NOT reset the waitTimeout deadline
// - Context deadlines during revalidation return context.DeadlineExceeded, NOT BotModelUnavailableError
// - Concurrent Owner + Grantee B calls succeed promptly without starvation
func TestR2_ThunderingHerdWakeStormLockOrderAndOwnerFairness(t *testing.T) {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{}, 1)
	var ownerHits atomic.Int32
	var bobHits atomic.Int32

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
		switch msg {
		case "owner-call":
			ownerHits.Add(1)
			writeSSEUsageResponse(w, "owner-ok", 50, 20, 0)
			return
		case "bob-call":
			bobHits.Add(1)
			writeSSEUsageResponse(w, "bob-ok", 50, 20, 0)
			return
		case "alice-slow":
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-streamGate
			writeSSEUsageResponse(w, "alice-done", 100, 50, 0)
			return
		default:
			writeSSEUsageResponse(w, "ok", 50, 20, 0)
		}
	})

	bob, _ := st.CreateUser(ctx, model.User{Username: "bob-r2", Role: model.UserRoleUser})
	_, _ = st.GrantLLMModel(ctx, bob.ID, owner.ID, m.ID)
	_ = st.SetUserDefaultLLMModel(ctx, bob.ID, m.ID)
	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay)
	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, bob.ID, 100000, model.BudgetPeriodDay)

	aliceTarget, _ := router.ResolveBotModel(ctx, model.Pod{ID: "pa", OwnerUserID: alice.ID}, model.Bot{ID: "ba", PodID: "pa"}, "chat")
	bobTarget, _ := router.ResolveBotModel(ctx, model.Pod{ID: "pb", OwnerUserID: bob.ID}, model.Bot{ID: "bb", PodID: "pb"}, "chat")
	ownerTarget, _ := router.ResolveBotModel(ctx, model.Pod{ID: "po", OwnerUserID: owner.ID}, model.Bot{ID: "bo", PodID: "po"}, "chat")

	var gateClosed atomic.Bool
	closeGateOnce := func() {
		if gateClosed.CompareAndSwap(false, true) {
			close(streamGate)
		}
	}
	defer closeGateOnce()

	var wg sync.WaitGroup
	// 1 slow Alice call holds reservation (~1005 on 1000 budget).
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "ba-0", Target: aliceTarget, MaxTokens: 1000,
			Messages: []model.ChatMessage{{Role: "user", Content: "alice-slow"}},
		}, nil)
	}()
	<-firstEntered

	// park starts as many of Alice's calls as may wait at once, some of them with a deadline.
	const numWaiters = maxBudgetReserveWaiters
	park := func(ctx context.Context, deadline time.Duration) (done chan struct{}, timedOut, canceled *atomic.Int32) {
		done, timedOut, canceled = make(chan struct{}), new(atomic.Int32), new(atomic.Int32)
		var waiters sync.WaitGroup
		for idx := range numWaiters {
			waiters.Go(func() {
				wctx := ctx
				if idx%4 == 0 && deadline > 0 {
					var cancel context.CancelFunc
					wctx, cancel = context.WithTimeout(ctx, deadline)
					defer cancel()
				}
				_, cerr := router.CompleteStream(wctx, model.ChatRequest{
					UserID: alice.ID, BotID: fmt.Sprintf("ba-%d", idx+1), Target: aliceTarget, MaxTokens: 1000,
					Messages: []model.ChatMessage{{Role: "user", Content: "alice-wait"}},
				}, nil)
				if errors.Is(cerr, model.ErrGrantBudgetExceeded) {
					var gbe *model.GrantBudgetExceededError
					if !errors.As(cerr, &gbe) || gbe.PauseReason != model.BudgetPauseReasonInFlight {
						t.Errorf("waiter %d expected PauseReason=in_flight, got %v", idx, cerr)
					}
					timedOut.Add(1)
				} else if errors.Is(cerr, context.DeadlineExceeded) || errors.Is(cerr, context.Canceled) {
					if errors.Is(cerr, model.ErrBotModelUnavailable) {
						t.Errorf("waiter %d context error must never match ErrBotModelUnavailable: %v", idx, cerr)
					}
					canceled.Add(1)
				} else {
					t.Errorf("waiter %d unexpected err: %v", idx, cerr)
				}
			})
		}
		go func() { waiters.Wait(); close(done) }()
		return done, timedOut, canceled
	}
	gs := router.budget.stateFor(budgetGrantKey{spenderUserID: alice.ID, modelRowID: m.ID})
	parked := func() int {
		gs.mu.Lock()
		defer gs.mu.Unlock()
		return int(gs.waiters)
	}
	// storm wakes the waiters so many times, or until stop is closed.
	storm := func(times int, stop chan struct{}) {
		for i := range times {
			router.NotifyGrantChanged(alice.ID, m.ID)
			if i%5 == 0 {
				router.NotifyModelGrantsChanged(m.ID)
			}
			select {
			case <-stop:
				return
			case <-time.After(8 * time.Millisecond):
			}
		}
	}

	// Owner and Bob complete while Alice's call and all her waiters stay, so they do not
	// wait for any of them.
	router.SetBudgetWaitTimeout(time.Hour)
	parkCtx, parkCancel := context.WithCancel(ctx)
	defer parkCancel()
	waitersDone, timedOut, canceled := park(parkCtx, 0)
	for deadline := time.Now().Add(30 * time.Second); parked() != numWaiters; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d waiters parked, want %d", parked(), numWaiters)
		}
	}
	var storms sync.WaitGroup
	stopStorm := make(chan struct{})
	storms.Go(func() { storm(20, stopStorm) }) // each one also sends Bob back to look at his grant
calls:
	for i := 0; i < 5; i++ {
		for _, call := range []struct {
			who, userID, botID string
			target             *model.LLMTarget
		}{{"owner", owner.ID, "bo", ownerTarget}, {"bob", bob.ID, "bb", bobTarget}} {
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			_, err := router.CompleteStream(cctx, model.ChatRequest{
				UserID: call.userID, BotID: call.botID, Target: call.target, MaxTokens: 128,
				Messages: []model.ChatMessage{{Role: "user", Content: call.who + "-call"}},
			}, nil)
			cancel()
			if err != nil {
				t.Errorf("%s call %d starved during Alice wake storm: %v", call.who, i, err)
				break calls
			}
		}
	}
	close(stopStorm)
	storms.Wait()
	if n := parked(); n != numWaiters {
		t.Errorf("%d of Alice's %d calls still wait", n, numWaiters)
	}
	parkCancel()
	<-waitersDone
	if timedOut.Load() != 0 || canceled.Load() != numWaiters {
		t.Errorf("expected all %d waiters canceled, got timedOut=%d canceled=%d", numWaiters, timedOut.Load(), canceled.Load())
	}

	if t.Failed() {
		closeGateOnce()
		wg.Wait()
		return
	}

	// Being woken does not restart a waiter's time: the storm goes on until all have ended.
	router.SetBudgetWaitTimeout(250 * time.Millisecond)
	waitersDone, timedOut, canceled = park(ctx, 100*time.Millisecond)
	stopStorm = make(chan struct{})
	storms.Go(func() { storm(math.MaxInt, stopStorm) })
	select {
	case <-waitersDone:
	case <-time.After(30 * time.Second):
		t.Errorf("%d waiters are still there after 30s of wakes, with a wait of 250ms", parked())
	}
	close(stopStorm)
	storms.Wait()
	closeGateOnce()
	<-waitersDone
	wg.Wait()
	if timedOut.Load()+canceled.Load() != numWaiters {
		t.Errorf("expected all %d waiters refused/canceled, got timedOut=%d canceled=%d", numWaiters, timedOut.Load(), canceled.Load())
	}
	if ownerHits.Load() != 5 || bobHits.Load() != 5 {
		t.Errorf("owner=%d bob=%d, want 5/5", ownerHits.Load(), bobHits.Load())
	}
}

// TestR2_WaitEndsInItsTime: a call that waits for budget alone gives up after the wait
// timeout, not before it and not much later. If the machine stalls one wait, another is
// timed; one that is too long by itself is so each time.
func TestR2_WaitEndsInItsTime(t *testing.T) {
	ctx := context.Background()
	gate, entered := make(chan struct{}), make(chan struct{})
	st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		close(entered) // the only call that gets here
		<-gate
		writeSSEUsageResponse(w, "done", 100, 50, 0)
	})
	if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay); err != nil {
		t.Fatal(err)
	}
	target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
	if err != nil {
		t.Fatal(err)
	}
	call := func(ctx context.Context) error {
		_, err := router.CompleteStream(ctx, model.ChatRequest{UserID: alice.ID, BotID: "b", Target: target, MaxTokens: 1000,
			Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil)
		return err
	}
	var holder sync.WaitGroup
	holder.Go(func() { _ = call(ctx) })
	defer holder.Wait()
	defer close(gate)
	<-entered

	const wait = 500 * time.Millisecond
	router.SetBudgetWaitTimeout(wait)
	for try := 1; ; try++ {
		wctx, cancel := context.WithTimeout(ctx, 4*wait)
		at := time.Now()
		err := call(wctx)
		took := time.Since(at)
		cancel()
		inTime := errors.Is(err, model.ErrGrantBudgetExceeded)
		if !inTime && !errors.Is(err, context.DeadlineExceeded) || inTime && took < wait {
			t.Fatalf("a wait of %v ended after %v with %v", wait, took, err)
		}
		if inTime {
			return
		}
		if try == 3 {
			t.Fatalf("a wait of %v was not over after %v, %d times", wait, took, try)
		}
	}
}

// TestR2_OvershootBound20ConcurrentCalls verifies maximum overshoot under
// 20 concurrent calls across large/small max_tokens and over-estimate actuals.
func TestR2_OvershootBound20ConcurrentCalls(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		limit     int64
		maxTokens int
		perCall   int
	}{
		{"large_max_tokens", 10000, 9000, 9000},
		{"small_max_tokens", 10000, 2000, 2000},
		{"over_estimate_actual", 10000, 2000, 3500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				time.Sleep(15 * time.Millisecond)
				writeSSEUsageResponse(w, "ok", tc.perCall/2, tc.perCall-(tc.perCall/2), 0)
			})
			_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, tc.limit, model.BudgetPeriodDay)
			target, _ := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")

			var wg sync.WaitGroup
			for i := 0; i < 20; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					_, _ = router.CompleteStream(ctx, model.ChatRequest{
						UserID: alice.ID, BotID: fmt.Sprintf("b-%d", idx), Target: target,
						MaxTokens: tc.maxTokens,
						Messages:  []model.ChatMessage{{Role: "user", Content: "go"}},
					}, nil)
				}(i)
			}
			wg.Wait()

			used, _ := st.QueryGrantPeriodSpend(ctx, alice.ID, m.ID, "2000-01-01", "2099-12-31")
			overshoot := used - tc.limit
			t.Logf("%s: limit=%d maxTok=%d perCall=%d hits=%d total_spend=%d overshoot=%d",
				tc.name, tc.limit, tc.maxTokens, tc.perCall, hits.Load(), used, overshoot)
			if tc.perCall <= tc.maxTokens && overshoot > int64(tc.maxTokens)+20 {
				t.Errorf("%s: overshoot %d exceeded single-call bound %d (hits=%d)", tc.name, overshoot, tc.maxTokens, hits.Load())
			}
		})
	}
}

// TestR2_ContextCancelDuringRevalidateReturnsContextError verifies that
// context cancellation/timeout during granted or owner access verification
// returns context.Canceled / context.DeadlineExceeded verbatim instead of
// wrapping it into *model.BotModelUnavailableError (which would trigger silent
// task-model fallback or false "Model unavailable" notices).
func TestR2_ContextCancelDuringRevalidateReturnsContextError(t *testing.T) {
	ctx := context.Background()
	st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSEUsageResponse(w, "ok", 50, 20, 0)
	})
	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 10000, model.BudgetPeriodDay)

	aliceTarget, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel alice: %v", err)
	}
	ownerTarget, err := router.ResolveBotModel(ctx, model.Pod{ID: "po", OwnerUserID: owner.ID}, model.Bot{ID: "bo", PodID: "po"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel owner: %v", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()

	if _, _, err := router.verifyGrantedAccess(cctx, aliceTarget, alice.ID); !errors.Is(err, context.Canceled) || errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("verifyGrantedAccess on canceled ctx = %v, want context.Canceled (not BotModelUnavailableError)", err)
	}
	if err := router.verifyAccessBeforeDispatch(cctx, ownerTarget, owner.ID, true); !errors.Is(err, context.Canceled) || errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("verifyAccessBeforeDispatch(owner) on canceled ctx = %v, want context.Canceled", err)
	}
	if _, err := router.ResolveBotModel(cctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat"); !errors.Is(err, context.Canceled) || errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("ResolveBotModel on canceled ctx = %v, want context.Canceled", err)
	}
}

// TestR2_WaiterCapRefusesExcessWaitersImmediately verifies that at most
// maxBudgetReserveWaiters (32) waiters may park per (spender, model); callers
// above the cap fail fast with GrantBudgetExceededError (PauseReason=in_flight)
// instead of sleeping for waitTimeout or piling up unbounded goroutines.
func TestR2_WaiterCapRefusesExcessWaitersImmediately(t *testing.T) {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{}, 1)

	st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case firstEntered <- struct{}{}:
			<-streamGate
		default:
		}
		writeSSEUsageResponse(w, "ok", 50, 20, 0)
	})
	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 1000, model.BudgetPeriodDay)
	// Long waitTimeout so fast-refused excess waiters are unmistakably distinguished.
	router.SetBudgetWaitTimeout(5 * time.Second)

	target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}

	var firstWG sync.WaitGroup
	firstWG.Add(1)
	go func() {
		defer firstWG.Done()
		_, _ = router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b0", Target: target, MaxTokens: 1000,
			Messages: []model.ChatMessage{{Role: "user", Content: "first"}},
		}, nil)
	}()
	<-firstEntered

	// Park exactly maxBudgetReserveWaiters (32) waiters.
	parkCtx, parkCancel := context.WithCancel(ctx)
	var parkedWG sync.WaitGroup
	for i := 0; i < maxBudgetReserveWaiters; i++ {
		parkedWG.Add(1)
		go func(idx int) {
			defer parkedWG.Done()
			_, _ = router.CompleteStream(parkCtx, model.ChatRequest{
				UserID: alice.ID, BotID: fmt.Sprintf("w-%d", idx), Target: target, MaxTokens: 1000,
				Messages: []model.ChatMessage{{Role: "user", Content: "wait"}},
			}, nil)
		}(i)
	}

	// Wait until all 32 waiters have actually parked in gs.waiters.
	gs := router.budget.stateFor(budgetGrantKey{spenderUserID: alice.ID, modelRowID: m.ID})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gs.mu.Lock()
		w := gs.waiters
		gs.mu.Unlock()
		if w == maxBudgetReserveWaiters {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	gs.mu.Lock()
	gotWaiters := gs.waiters
	gs.mu.Unlock()
	if gotWaiters != maxBudgetReserveWaiters {
		parkCancel()
		close(streamGate)
		parkedWG.Wait()
		firstWG.Wait()
		t.Fatalf("expected %d parked waiters, got %d", maxBudgetReserveWaiters, gotWaiters)
	}

	// The 33rd caller MUST be refused immediately (far under the 5s waitTimeout).
	start := time.Now()
	_, err = router.CompleteStream(ctx, model.ChatRequest{
		UserID: alice.ID, BotID: "overflow", Target: target, MaxTokens: 1000,
		Messages: []model.ChatMessage{{Role: "user", Content: "excess"}},
	}, nil)
	elapsed := time.Since(start)

	parkCancel()
	parkedWG.Wait()
	close(streamGate)
	firstWG.Wait()

	if !errors.Is(err, model.ErrGrantBudgetExceeded) {
		t.Fatalf("excess waiter err = %v, want ErrGrantBudgetExceeded", err)
	}
	var gbe *model.GrantBudgetExceededError
	if !errors.As(err, &gbe) || gbe.PauseReason != model.BudgetPauseReasonInFlight {
		t.Fatalf("excess waiter PauseReason = %+v, want %q", gbe, model.BudgetPauseReasonInFlight)
	}
	if elapsed >= 1*time.Second {
		t.Fatalf("excess waiter took %v (expected immediate refusal below 5s waitTimeout)", elapsed)
	}
	// Verify waiter counter drained cleanly to 0 after cancellation.
	gs.mu.Lock()
	remaining := gs.waiters
	gs.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("gs.waiters leaked: got %d, want 0", remaining)
	}
}

// TestR2_HungStreamMaxHoldReleasesReserveAndUnblocksWaiter verifies that a
// permanently hung upstream stream cannot hold a grant budget reservation
// forever: maxCallHold cancels the call, settles estimated spend, releases the
// reserve, and lets CheckBudgetHeadroom + waiting calls proceed cleanly.
func TestR2_HungStreamMaxHoldReleasesReserveAndUnblocksWaiter(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	firstEntered := make(chan struct{}, 1)

	st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			// Hang until client disconnects (simulating a permanently wedged upstream).
			<-r.Context().Done()
			return
		}
		writeSSEUsageResponse(w, "recovered-ok", 40, 20, 0)
	})

	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 500, model.BudgetPeriodDay)
	router.SetBudgetMaxCallDuration(180 * time.Millisecond)
	router.SetBudgetWaitTimeout(2 * time.Second)

	target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}

	firstErrCh := make(chan error, 1)
	go func() {
		_, cerr := router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b1", Target: target, MaxTokens: 400,
			Messages: []model.ChatMessage{{Role: "user", Content: "hung call"}},
		}, nil)
		firstErrCh <- cerr
	}()
	<-firstEntered

	// While call 1 is wedged, CheckBudgetHeadroom MUST report in_flight refusal.
	herr := router.CheckBudgetHeadroom(ctx, alice.ID, "b2", target, 0, false)
	var hgbe *model.GrantBudgetExceededError
	if !errors.As(herr, &hgbe) || hgbe.PauseReason != model.BudgetPauseReasonInFlight || !strings.Contains(hgbe.Reason, "in-flight") {
		t.Fatalf("CheckBudgetHeadroom while hung = %v, want in-flight GrantBudgetExceededError", herr)
	}

	// Call 2 waits for Call 1's maxCallHold (180ms) to expire and settle, then succeeds!
	resp2, err2 := router.CompleteStream(ctx, model.ChatRequest{
		UserID: alice.ID, BotID: "b2", Target: target, MaxTokens: 400,
		Messages: []model.ChatMessage{{Role: "user", Content: "call 2"}},
	}, nil)
	if err2 != nil {
		t.Fatalf("Call 2 should succeed once hung Call 1 hits maxCallHold: %v", err2)
	}
	if resp2.Content != "recovered-ok" {
		t.Fatalf("Call 2 content = %q, want recovered-ok", resp2.Content)
	}

	err1 := <-firstErrCh
	if !errors.Is(err1, context.DeadlineExceeded) {
		t.Fatalf("hung Call 1 err = %v, want context.DeadlineExceeded", err1)
	}
	if herr2 := router.CheckBudgetHeadroom(ctx, alice.ID, "b2", target, 0, false); herr2 != nil {
		t.Fatalf("CheckBudgetHeadroom after both settled = %v, want nil", herr2)
	}
}

// TestR3_CheckBudgetHeadroomRespectsMinNeededAndRequireZeroReserved verifies
// R3-F1 at the router layer: when Bot 1 holds a reserve that fits target.MaxTokens
// alone (reserved + MaxTokens <= limit) yet cannot fit Bot 2's remembered
// prompt+output estimate (minNeeded), CheckBudgetHeadroom stays refused; and
// when minNeeded is unknown (restart path, requireZeroReserved=true), any
// reserved > 0 stays refused until in-flight calls settle.
func TestR3_CheckBudgetHeadroomRespectsMinNeededAndRequireZeroReserved(t *testing.T) {
	ctx := context.Background()
	streamGate := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstHit atomic.Bool

	st, router, owner, alice, _, m, _ := setupBudgetFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if firstHit.CompareAndSwap(false, true) {
			close(firstEntered)
			<-streamGate
		}
		writeSSEUsageResponse(w, "ok", 100, 50, 0)
	})
	var closeOnce sync.Once
	closeGate := func() { closeOnce.Do(func() { close(streamGate) }) }
	defer closeGate()

	// Limit = 20,000; Bot 1 reserves ~13,000 (prompt ~12,750 + max_tokens 256).
	_, _ = st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, alice.ID, 20000, model.BudgetPeriodDay)
	router.SetBudgetWaitTimeout(80 * time.Millisecond)

	target, err := router.ResolveBotModel(ctx, model.Pod{ID: "p", OwnerUserID: alice.ID}, model.Bot{ID: "b", PodID: "p"}, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = router.CompleteStream(ctx, model.ChatRequest{
			UserID: alice.ID, BotID: "b1", Target: target, MaxTokens: 256,
			Messages: []model.ChatMessage{{Role: "user", Content: strings.Repeat("a", 51000)}},
		}, nil)
	}()
	<-firstEntered

	// Bot 2 needs ~14,000 tokens -> times out with ReserveNeeded >= 13,500.
	_, err2 := router.CompleteStream(ctx, model.ChatRequest{
		UserID: alice.ID, BotID: "b2", Target: target, MaxTokens: 256,
		Messages: []model.ChatMessage{{Role: "user", Content: strings.Repeat("b", 55000)}},
	}, nil)
	var gbe *model.GrantBudgetExceededError
	if !errors.As(err2, &gbe) || gbe.PauseReason != model.BudgetPauseReasonInFlight {
		t.Fatalf("Bot 2 err = %v, want in_flight GrantBudgetExceededError", err2)
	}
	if gbe.ReserveNeeded < 13500 {
		t.Fatalf("ReserveNeeded = %d, want >= 13500", gbe.ReserveNeeded)
	}

	// With minNeeded=gbe.ReserveNeeded, CheckBudgetHeadroom MUST refuse (13k + 14k > 20k).
	if herr := router.CheckBudgetHeadroom(ctx, alice.ID, "b2", target, gbe.ReserveNeeded, false); !errors.Is(herr, model.ErrGrantBudgetExceeded) {
		t.Fatalf("CheckBudgetHeadroom(minNeeded=%d) = %v, want ErrGrantBudgetExceeded", gbe.ReserveNeeded, herr)
	}
	// Restart path (minNeeded=0, requireZeroReserved=true): MUST refuse while reserved > 0.
	if herr := router.CheckBudgetHeadroom(ctx, alice.ID, "b2", target, 0, true); !errors.Is(herr, model.ErrGrantBudgetExceeded) {
		t.Fatalf("CheckBudgetHeadroom(requireZeroReserved=true) = %v, want ErrGrantBudgetExceeded", herr)
	}
	// Raising limit above 13k + 14k (e.g. 40,000) MUST admit when minNeeded is known!
	targetRaised := *target
	targetRaised.GrantTokenLimit = 40000
	if herr := router.CheckBudgetHeadroom(ctx, alice.ID, "b2", &targetRaised, gbe.ReserveNeeded, false); herr != nil {
		t.Fatalf("CheckBudgetHeadroom after budget raise to 40k = %v, want nil", herr)
	}

	closeGate()
	wg.Wait()
	// Once Bot 1 settles (reserved == 0), restart path also admits cleanly.
	if herr := router.CheckBudgetHeadroom(ctx, alice.ID, "b2", target, 0, true); herr != nil {
		t.Fatalf("CheckBudgetHeadroom after settle = %v, want nil", herr)
	}
}
