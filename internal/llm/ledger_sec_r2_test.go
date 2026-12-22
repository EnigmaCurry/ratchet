package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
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

// TestLedgerSecR2_HostileCountsAndMalformedJSONNumbers verifies:
//   - Round 1 overflow/negative/unclamped-cached cases (SSE & non-streaming)
//   - Integral floats (12.0) accepted; non-integral floats (12.5), strings ("100"),
//     and >int64 numbers (1e30, bigints) preserve response content and fall back
//     to local estimation with cached=nil (never aborting calls or dropping SSE chunks)
//   - Later bad SSE chunk invalidates earlier trusted usage for that call
func TestLedgerSecR2_HostileCountsAndMalformedJSONNumbers(t *testing.T) {
	ctx := context.Background()

	t.Run("sse_hostile_int64_overflow_negative_cached", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
			wantEst bool
		}{
			{
				name:    "int64_max_prompt",
				payload: fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n", int64(9223372036854775807)),
				wantEst: true,
			},
			{
				name:    "just_over_100m_cap",
				payload: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":100000001,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n",
				wantEst: true,
			},
			{
				name:    "negative_prompt_and_comp",
				payload: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":-1000,\"completion_tokens\":-50}}\n\ndata: [DONE]\n\n",
				wantEst: true,
			},
			{
				name:    "negative_cached",
				payload: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":-5}}}\n\ndata: [DONE]\n\n",
				wantEst: true,
			},
			{
				name:    "huge_cached_over_cap",
				payload: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":200000000}}}\n\ndata: [DONE]\n\n",
				wantEst: true,
			},
			{
				name:    "just_under_100m_cap_accepted",
				payload: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":99999999,\"completion_tokens\":99999999,\"prompt_tokens_details\":{\"cached_tokens\":50000000}}}\n\ndata: [DONE]\n\n",
				wantEst: false,
			},
			{
				name:    "inconsistent_total_tokens_ignored",
				payload: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":30,\"total_tokens\":999999999999999999999}}\n\ndata: [DONE]\n\n",
				wantEst: false,
			},
			{
				name:    "cached_gt_prompt_clamped",
				payload: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":500}}}\n\ndata: [DONE]\n\n",
				wantEst: false,
			},
			{
				name:    "cached_gt_zero_prompt_falls_back_est",
				payload: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"prompt_tokens_details\":{\"cached_tokens\":50}}}\n\ndata: [DONE]\n\n",
				wantEst: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(tc.payload))
				}))
				defer srv.Close()
				st, rtr, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
				resp, err := rtr.CompleteStream(ctx, model.ChatRequest{
					Target:   tgt,
					UserID:   u.ID,
					BotID:    "bot-sec",
					Messages: []model.ChatMessage{{Role: "user", Content: "hello world"}},
				}, nil)
				if err != nil {
					t.Fatalf("CompleteStream error: %v", err)
				}
				if resp.Content != "hi" {
					t.Fatalf("expected content 'hi', got %q", resp.Content)
				}
				if err := rtr.FlushUsage(ctx); err != nil {
					t.Fatal(err)
				}
				rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
				if err != nil {
					t.Fatal(err)
				}
				if rep.Totals.Calls != 1 {
					t.Fatalf("expected 1 call, got %d", rep.Totals.Calls)
				}
				if tc.wantEst && rep.Totals.EstimatedCalls != 1 {
					t.Fatalf("expected EstimatedCalls=1, got %+v", rep.Totals)
				}
				if !tc.wantEst && rep.Totals.EstimatedCalls != 0 {
					t.Fatalf("expected EstimatedCalls=0, got %+v", rep.Totals)
				}
				if tc.wantEst && (rep.Totals.CachedPromptTokens != nil || rep.Totals.CachedReportedCalls != 0) {
					t.Fatalf("estimated/untrusted call must keep cached nil, got %+v", rep.Totals)
				}
				if rep.Totals.PromptTokens < 0 || rep.Totals.CompletionTokens < 0 || rep.Totals.TotalTokens < 0 {
					t.Fatalf("negative totals: %+v", rep.Totals)
				}
				if rep.Totals.CachedPromptTokens != nil && *rep.Totals.CachedPromptTokens > rep.Totals.PromptTokens {
					t.Fatalf("cached %d > prompt %d", *rep.Totals.CachedPromptTokens, rep.Totals.PromptTokens)
				}
				if tc.name == "inconsistent_total_tokens_ignored" && rep.Totals.TotalTokens != 150 {
					t.Fatalf("expected TotalTokens=150 ignoring wire total_tokens, got %+v", rep.Totals)
				}
				if tc.name == "cached_gt_prompt_clamped" {
					if rep.Totals.CachedPromptTokens == nil || *rep.Totals.CachedPromptTokens != 100 {
						t.Fatalf("expected cached clamped to 100, got %+v", rep.Totals)
					}
				}
			})
		}
	})

	t.Run("json_floats_strings_huge_numbers", func(t *testing.T) {
		sseCases := []struct {
			name        string
			payload     string
			wantContent string
			wantEst     bool
			wantPrompt  int64
			wantComp    int64
		}{
			{
				name:        "sse_same_chunk_content_and_1e30_usage",
				payload:     "data: {\"choices\":[{\"delta\":{\"content\":\"important answer\"}}],\"usage\":{\"prompt_tokens\":1e30,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
				wantContent: "important answer",
				wantEst:     true,
			},
			{
				name:        "sse_same_chunk_content_and_float_12_5_usage",
				payload:     "data: {\"choices\":[{\"delta\":{\"content\":\"important answer\"}}],\"usage\":{\"prompt_tokens\":12.5,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
				wantContent: "important answer",
				wantEst:     true,
			},
			{
				name:        "sse_same_chunk_content_and_integral_float_12_0",
				payload:     "data: {\"choices\":[{\"delta\":{\"content\":\"important answer\"}}],\"usage\":{\"prompt_tokens\":12.0,\"completion_tokens\":5.0}}\n\ndata: [DONE]\n\n",
				wantContent: "important answer",
				wantEst:     false,
				wantPrompt:  12,
				wantComp:    5,
			},
			{
				name:        "sse_same_chunk_content_and_string_usage",
				payload:     "data: {\"choices\":[{\"delta\":{\"content\":\"important answer\"}}],\"usage\":{\"prompt_tokens\":\"100\",\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
				wantContent: "important answer",
				wantEst:     true,
			},
			{
				name:        "sse_multichunk_valid_then_1e30",
				payload:     "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10}}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":1e30,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
				wantContent: "hi",
				wantEst:     true,
			},
			{
				name:        "sse_multichunk_valid_then_negative",
				payload:     "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10}}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":-5,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
				wantContent: "hi",
				wantEst:     true,
			},
			{
				name:        "sse_multichunk_partial_then_final",
				payload:     "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":0,\"prompt_tokens_details\":{\"cached_tokens\":60}}}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":25}}\n\ndata: [DONE]\n\n",
				wantContent: "hi",
				wantEst:     false,
				wantPrompt:  100,
				wantComp:    25,
			},
		}
		for _, tc := range sseCases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(tc.payload))
				}))
				defer srv.Close()
				st, rtr, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
				resp, err := rtr.CompleteStream(ctx, model.ChatRequest{
					Target:   tgt,
					UserID:   u.ID,
					BotID:    "bot-sec",
					Messages: []model.ChatMessage{{Role: "user", Content: "hello"}},
				}, nil)
				if err != nil {
					t.Fatalf("SSE %s returned unexpected error: %v", tc.name, err)
				}
				if resp.Content != tc.wantContent {
					t.Fatalf("SSE %s dropped content: got %q, want %q", tc.name, resp.Content, tc.wantContent)
				}
				if err := rtr.FlushUsage(ctx); err != nil {
					t.Fatal(err)
				}
				rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantEst {
					if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 1 || rep.Totals.CachedPromptTokens != nil || rep.Totals.CachedReportedCalls != 0 {
						t.Fatalf("SSE %s should fall back to estimator with cached=nil, got %+v", tc.name, rep.Totals)
					}
				} else {
					if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 0 || rep.Totals.PromptTokens != tc.wantPrompt || rep.Totals.CompletionTokens != tc.wantComp {
						t.Fatalf("SSE %s wrong exact totals: got %+v, want %d/%d", tc.name, rep.Totals, tc.wantPrompt, tc.wantComp)
					}
				}
				if tc.name == "sse_multichunk_partial_then_final" {
					if rep.Totals.CachedPromptTokens == nil || *rep.Totals.CachedPromptTokens != 60 {
						t.Fatalf("partial_then_final wrong cached: %+v", rep.Totals)
					}
				}
			})
		}

		nonStreamCases := []struct {
			name       string
			body       string
			wantEst    bool
			wantPrompt int64
			wantComp   int64
		}{
			{
				name:    "nonstream_huge_1e30",
				body:    `{"choices":[{"message":{"content":"real reply"}}],"usage":{"prompt_tokens":1e30,"completion_tokens":5}}`,
				wantEst: true,
			},
			{
				name:    "nonstream_float_12_5",
				body:    `{"choices":[{"message":{"content":"real reply"}}],"usage":{"prompt_tokens":12.5,"completion_tokens":5}}`,
				wantEst: true,
			},
			{
				name:       "nonstream_float_12_0_accepted",
				body:       `{"choices":[{"message":{"content":"real reply"}}],"usage":{"prompt_tokens":12.0,"completion_tokens":5.0}}`,
				wantEst:    false,
				wantPrompt: 12,
				wantComp:   5,
			},
			{
				name:    "nonstream_string_100",
				body:    `{"choices":[{"message":{"content":"real reply"}}],"usage":{"prompt_tokens":"100","completion_tokens":5}}`,
				wantEst: true,
			},
			{
				name:    "nonstream_bigint_99999999999999999999999999",
				body:    `{"choices":[{"message":{"content":"real reply"}}],"usage":{"prompt_tokens":99999999999999999999999999,"completion_tokens":5}}`,
				wantEst: true,
			},
			{
				name:    "nonstream_usage_wrong_type_string",
				body:    `{"choices":[{"message":{"content":"real reply"}}],"usage":"not-an-object"}`,
				wantEst: true,
			},
		}
		for _, tc := range nonStreamCases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()
				st, rtr, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
				resp, err := rtr.CompleteStream(ctx, model.ChatRequest{
					Target:   tgt,
					UserID:   u.ID,
					BotID:    "bot-sec",
					Messages: []model.ChatMessage{{Role: "user", Content: "hello"}},
				}, nil)
				if err != nil {
					t.Fatalf("nonstream %s must not fail call: %v", tc.name, err)
				}
				if resp.Content != "real reply" {
					t.Fatalf("nonstream %s lost content: got %q", tc.name, resp.Content)
				}
				if err := rtr.FlushUsage(ctx); err != nil {
					t.Fatal(err)
				}
				rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantEst {
					if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 1 || rep.Totals.CompletionTokens <= 0 || rep.Totals.CachedPromptTokens != nil || rep.Totals.CachedReportedCalls != 0 {
						t.Fatalf("nonstream %s should estimate with cached=nil, got %+v", tc.name, rep.Totals)
					}
				} else {
					if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 0 || rep.Totals.PromptTokens != tc.wantPrompt || rep.Totals.CompletionTokens != tc.wantComp {
						t.Fatalf("nonstream %s wrong exact totals: got %+v, want %d/%d", tc.name, rep.Totals, tc.wantPrompt, tc.wantComp)
					}
				}
			})
		}
	})
}

// TestLedgerSecR2_Nits_GetConnResetAndVisionFallbackEstimate verifies:
//  1. Vision-fallback stripped request estimates prompt WITHOUT 765*len(ImageURLs).
//  2. httptrace.GetConn resets requestSent on transport retry.
func TestLedgerSecR2_Nits_GetConnResetAndVisionFallbackEstimate(t *testing.T) {
	ctx := context.Background()

	t.Run("vision_fallback_estimates_stripped_request", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"image_url is not supported on this model"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"No vision available.\"}}]}\n\ndata: [DONE]\n\n"))
		}))
		defer srv.Close()

		st, rtr, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
		reqWithImages := model.ChatRequest{
			Target: tgt,
			UserID: u.ID,
			BotID:  "bot-sec",
			Messages: []model.ChatMessage{{
				Role:      "user",
				Content:   "Describe these photos",
				ImageURLs: []string{"data:image/png;base64,AAA", "data:image/png;base64,BBB", "data:image/png;base64,CCC"},
			}},
		}
		origEst := EstimateRequestPromptTokens(reqWithImages)
		resp, err := rtr.CompleteStream(ctx, reqWithImages, nil)
		if err != nil {
			t.Fatalf("CompleteStream failed: %v", err)
		}
		if !strings.Contains(resp.VisionFallbackError, "image_url") {
			t.Fatalf("expected VisionFallbackError, got %q", resp.VisionFallbackError)
		}
		if err := rtr.FlushUsage(ctx); err != nil {
			t.Fatal(err)
		}
		rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 1 {
			t.Fatalf("expected 1 estimated call, got %+v", rep.Totals)
		}
		if rep.Totals.PromptTokens >= int64(origEst)-1500 {
			t.Fatalf("expected stripped prompt estimate << origEst (%d), got %d", origEst, rep.Totals.PromptTokens)
		}
	})

	t.Run("httptrace_getconn_resets_request_sent", func(t *testing.T) {
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			tr := httptrace.ContextClientTrace(req.Context())
			if tr == nil || tr.GetConn == nil || tr.WroteRequest == nil {
				return nil, fmt.Errorf("missing expected httptrace hooks")
			}
			tr.GetConn("upstream:443")
			tr.WroteRequest(httptrace.WroteRequestInfo{Err: nil})
			tr.GetConn("upstream:443")
			return nil, fmt.Errorf("simulated dial error on retry")
		})
		c := newClientWithOptions("http://127.0.0.1:1", "", nil, "m", 1, 1024, &http.Client{Transport: rt})
		defer c.Close()
		resp, err := c.runStreamOnce(ctx, model.ChatRequest{
			Model:    "m",
			Messages: []model.ChatMessage{{Role: "user", Content: "hi"}},
		}, nil)
		if err == nil {
			t.Fatalf("expected error from simulated retry failure")
		}
		if resp.ReachedEndpoint {
			t.Fatalf("expected ReachedEndpoint=false after GetConn reset on failed retry, got true")
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
