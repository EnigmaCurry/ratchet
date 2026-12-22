package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestLedgerSecR2_RouterCloseDrainHungAndRace checks:
//  1. Cancelled in-flight call right before Router.Close() IS recorded.
//  2. Hung call does not block Router.Close() past ~3s (and no panic/race when it finishes after Close).
//  3. Concurrent CompleteStream + InvalidateEndpoint + Router.Close() under -race.
func TestLedgerSecR2_RouterCloseDrainHungAndRace(t *testing.T) {
	t.Run("shutdown_drains_inflight_cancelled_call", func(t *testing.T) {
		ctx := context.Background()
		reqReceived := make(chan struct{})
		stopSrv := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(reqReceived)
			select {
			case <-r.Context().Done():
			case <-stopSrv:
			}
		}))
		defer func() {
			close(stopSrv)
			srv.CloseClientConnections()
			srv.Close()
		}()

		st, rtr, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
		callCtx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = rtr.CompleteStream(callCtx, model.ChatRequest{
				Target:   tgt,
				UserID:   u.ID,
				BotID:    "bot-sec",
				Messages: []model.ChatMessage{{Role: "user", Content: "drain me please"}},
			}, nil)
		}()
		<-reqReceived
		cancel()
		rtr.Close()
		wg.Wait()

		rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 1 {
			t.Fatalf("expected 1 drained estimated call after Router.Close(), got %+v", rep.Totals)
		}
	})

	t.Run("hung_call_bounded_by_3s_and_late_write_safe", func(t *testing.T) {
		ctx := context.Background()
		reqReceived := make(chan struct{})
		releaseSrv := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(reqReceived)
			<-releaseSrv
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"too late"}}],"usage":{"prompt_tokens":50,"completion_tokens":10}}`))
		}))
		defer srv.Close()

		_, rtr, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
		rtr.drainTimeout = 120 * time.Millisecond
		var callDone sync.WaitGroup
		callDone.Add(1)
		go func() {
			defer callDone.Done()
			_, _ = rtr.CompleteStream(ctx, model.ChatRequest{
				Target:   tgt,
				UserID:   u.ID,
				BotID:    "bot-sec",
				Messages: []model.ChatMessage{{Role: "user", Content: "hung call"}},
			}, nil)
		}()
		<-reqReceived

		start := time.Now()
		rtr.Close()
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Router.Close() blocked too long on hung call: %v", elapsed)
		}

		// Unblocking after Router.Close() and r.usage.Close() must not panic or race.
		close(releaseSrv)
		callDone.Wait()
	})

	t.Run("invalidate_endpoint_vs_router_close_activewg_race", func(t *testing.T) {
		ctx := context.Background()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(500 * time.Microsecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`))
		}))
		defer srv.Close()

		st, r0, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
		r0.Close()

		for iter := 0; iter < 40; iter++ {
			rtr := NewRouter(st, r0.sealer, r0.cfg)
			var wg sync.WaitGroup
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for k := 0; k < 3; k++ {
						_, _ = rtr.CompleteStream(ctx, model.ChatRequest{
							Target:   tgt,
							UserID:   u.ID,
							BotID:    "bot-sec",
							Messages: []model.ChatMessage{{Role: "user", Content: "race test"}},
						}, nil)
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < 5; k++ {
					rtr.InvalidateEndpoint(tgt.EndpointID)
					time.Sleep(100 * time.Microsecond)
				}
			}()
			time.Sleep(500 * time.Microsecond)
			rtr.Close()
			wg.Wait()
		}
	})
}

// TestRouterCloseStressInvalidateEvictCallsAndClose hammers every pool unlink
// path (InvalidateEndpoint, evictIdlePools, stale-pool config replacement via
// alternating headers) concurrently with CompleteStream and Router.Close().
func TestRouterCloseStressInvalidateEvictCallsAndClose(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`))
	}))
	defer srv.Close()

	st, r0, u, _, tgtBase := setupLedgerSecRouter(t, srv.URL, "", nil)
	r0.Close()

	for iter := 0; iter < 20; iter++ {
		rtr := NewRouter(st, r0.sealer, r0.cfg)
		rtr.idleTTL = time.Nanosecond
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			gIdx := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < 4; k++ {
					// Alternate headers to trigger stale-pool replacement in acquirePoolForTarget.
					tCopy := *tgtBase
					tCopy.Headers = map[string]string{"X-Iter": fmt.Sprintf("%d-%d", gIdx, k%2)}
					_, _ = rtr.CompleteStream(ctx, model.ChatRequest{
						Target:   &tCopy,
						UserID:   u.ID,
						BotID:    "bot-sec",
						Messages: []model.ChatMessage{{Role: "user", Content: "stress"}},
					}, nil)
				}
			}()
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			for k := 0; k < 6; k++ {
				rtr.InvalidateEndpoint(tgtBase.EndpointID)
				time.Sleep(50 * time.Microsecond)
			}
		}()
		go func() {
			defer wg.Done()
			for k := 0; k < 6; k++ {
				rtr.evictIdlePools(time.Now().Add(time.Hour))
				time.Sleep(50 * time.Microsecond)
			}
		}()
		time.Sleep(300 * time.Microsecond)
		rtr.Close()
		wg.Wait()
	}
}
