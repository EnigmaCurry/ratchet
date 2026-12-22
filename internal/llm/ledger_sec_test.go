package llm

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func setupLedgerSecRouter(t *testing.T, baseURL, apiKey string, headers map[string]string) (*store.SQLiteStore, *Router, model.User, model.LLMModel, *model.LLMTarget) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ledger-sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sealer := secrets.NewFileSealer(filepath.Join(t.TempDir(), "auth", "secrets.key"))
	u, err := st.CreateUser(ctx, model.User{ID: "u-sec", Username: "secuser", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	ep := model.LLMEndpoint{
		ID:          "ep-sec",
		OwnerUserID: u.ID,
		Name:        "SecEP",
		BaseURL:     baseURL,
		Enabled:     true,
	}
	if apiKey != "" {
		enc, err := sealer.Seal(apiKey, secrets.EndpointAAD(u.ID, ep.ID, "api_key"))
		if err != nil {
			t.Fatal(err)
		}
		ep.APIKeyEnc = enc
	}
	if len(headers) > 0 {
		raw, _ := ledgerSecJSONMarshal(headers)
		enc, err := sealer.Seal(string(raw), secrets.EndpointAAD(u.ID, ep.ID, "headers"))
		if err != nil {
			t.Fatal(err)
		}
		ep.HeadersEnc = enc
	}
	ep, err = st.CreateLLMEndpoint(ctx, ep)
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.CreateLLMModel(ctx, model.LLMModel{
		ID:          "m-sec",
		EndpointID:  ep.ID,
		OwnerUserID: u.ID,
		ModelID:     "sec-wire-model",
		DisplayName: "Sec Model",
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{ID: "pod-sec", Slug: "secpod", OwnerUserID: u.ID, CreatedBy: u.ID})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{ID: "bot-sec", PodID: pod.ID, Name: "secbot", LLMModelID: m.ID})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRouter(st, sealer, config.Config{})
	t.Cleanup(r.Close)
	tgt, err := r.ResolveBotModel(ctx, pod, bot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel: %v", err)
	}
	return st, r, u, m, tgt
}

func ledgerSecJSONMarshal(m map[string]string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("{")
	first := true
	for k, val := range m {
		if !first {
			b.WriteString(",")
		}
		first = false
		fmt.Fprintf(&b, "%q:%q", k, val)
	}
	b.WriteString("}")
	return b.Bytes(), nil
}

// Verifies hostile user-configured endpoints sending huge int64, negative, or
// unclamped cached token counts cannot wrap TotalTokens negative, break
// QueryUserLLMUsage, skip completion estimation, or store cached > prompt.
func TestLedgerSec_HostileEndpointOverflowAndNegativeUsage(t *testing.T) {
	ctx := context.Background()

	// Part 1: Huge int64 values -> rejected at parse boundary, estimated, cached=0, never wraps or DoSes.
	t.Run("huge_values_overflow_and_dos", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":9000000000000000000,\"completion_tokens\":9000000000000000000}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		st, r, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
		req := model.ChatRequest{
			UserID:   u.ID,
			BotID:    "bot-sec",
			Purpose:  model.UsagePurposeTurn,
			Target:   tgt,
			Messages: []model.ChatMessage{{Role: "user", Content: "hi"}},
		}

		if _, err := r.CompleteStream(ctx, req, func(model.StreamDelta) {}); err != nil {
			t.Fatalf("call 1: %v", err)
		}
		if err := r.FlushUsage(ctx); err != nil {
			t.Fatal(err)
		}
		rep1, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
		if err != nil {
			t.Fatalf("QueryUserLLMUsage after 1 hostile call failed: %v", err)
		}
		if rep1.Totals.TotalTokens < 0 || rep1.Totals.PromptTokens > model.MaxReasonableTokensPerCall || rep1.Totals.CompletionTokens > model.MaxReasonableTokensPerCall {
			t.Fatalf("hostile call produced out-of-range totals: %+v", rep1.Totals)
		}
		if rep1.Totals.EstimatedCalls != 1 {
			t.Fatalf("expected hostile call to fall back to estimator (estimated=1), got %+v", rep1.Totals)
		}
		if rep1.Totals.CachedPromptTokens == nil || *rep1.Totals.CachedPromptTokens != 0 {
			t.Fatalf("expected untrusted usage to set cached=0, got %v", rep1.Totals.CachedPromptTokens)
		}

		if _, err := r.CompleteStream(ctx, req, func(model.StreamDelta) {}); err != nil {
			t.Fatalf("call 2: %v", err)
		}
		if err := r.FlushUsage(ctx); err != nil {
			t.Fatal(err)
		}
		rep2, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
		if err != nil {
			t.Fatalf("2 hostile calls broke QueryUserLLMUsage: %v", err)
		}
		if rep2.Totals.Calls != 2 || rep2.Totals.EstimatedCalls != 2 || rep2.Totals.PromptTokens < 0 || rep2.Totals.TotalTokens < 0 {
			t.Fatalf("2 hostile calls produced bad totals: %+v", rep2.Totals)
		}
	})

	// Part 2: Non-streaming negative prompt/completion, negative/huge cached, and prompt=0 with cached>0.
	t.Run("negative_and_unclamped_cached", func(t *testing.T) {
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode.Load() {
			case 1:
				// Non-streaming: negative prompt_tokens + huge cached_tokens -> untrusted -> estimator + cached=0.
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[{"message":{"content":"hello world"},"finish_reason":"stop"}],"usage":{"prompt_tokens":-500,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":999999}}}`)
			case 2:
				// Streaming: prompt_tokens=0, completion_tokens=50, cached_tokens=50000 -> clamped to cached=0.
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":50,\"prompt_tokens_details\":{\"cached_tokens\":50000}}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			case 3:
				// Non-streaming: positive prompt_tokens, NEGATIVE completion_tokens on non-empty reply -> untrusted -> estimator + cached=0.
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[{"message":{"content":"This is a substantial assistant reply that definitely has tokens."},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":-999}}`)
			case 4:
				// Streaming: negative cached_tokens -> untrusted -> estimator + cached=0.
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":-7}}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}
		}))
		defer srv.Close()

		baseReq := model.ChatRequest{
			BotID:    "bot-sec",
			Purpose:  model.UsagePurposeTurn,
			Messages: []model.ChatMessage{{Role: "user", Content: "hello"}},
		}

		// Mode 1
		st1, r1, u1, _, tgt1 := setupLedgerSecRouter(t, srv.URL, "", nil)
		mode.Store(1)
		req1 := baseReq
		req1.UserID = u1.ID
		req1.Target = tgt1
		if _, err := r1.CompleteStream(ctx, req1, func(model.StreamDelta) {}); err != nil {
			t.Fatal(err)
		}
		_ = r1.FlushUsage(ctx)
		rep1, err := st1.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u1.ID})
		if err != nil {
			t.Fatal(err)
		}
		if rep1.Totals.EstimatedCalls != 1 || rep1.Totals.CachedPromptTokens == nil || *rep1.Totals.CachedPromptTokens != 0 || *rep1.Totals.CachedPromptTokens > rep1.Totals.PromptTokens {
			t.Fatalf("mode 1 failed: %+v", rep1.Totals)
		}

		// Mode 2 (prompt=0, cached=50000 -> cached clamped to 0)
		st2, r2, u2, _, tgt2 := setupLedgerSecRouter(t, srv.URL, "", nil)
		mode.Store(2)
		req2 := baseReq
		req2.UserID = u2.ID
		req2.Target = tgt2
		if _, err := r2.CompleteStream(ctx, req2, func(model.StreamDelta) {}); err != nil {
			t.Fatal(err)
		}
		_ = r2.FlushUsage(ctx)
		rep2, _ := st2.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u2.ID})
		if rep2.Totals.CachedPromptTokens == nil || *rep2.Totals.CachedPromptTokens != 0 || *rep2.Totals.CachedPromptTokens > rep2.Totals.PromptTokens {
			t.Fatalf("mode 2 cached not clamped to prompt=0: %+v", rep2.Totals)
		}

		// Mode 3 (non-streaming negative completion -> estimator path, completion > 0, cached=0, estimated=1)
		st3, r3, u3, _, tgt3 := setupLedgerSecRouter(t, srv.URL, "", nil)
		mode.Store(3)
		req3 := baseReq
		req3.UserID = u3.ID
		req3.Target = tgt3
		if _, err := r3.CompleteStream(ctx, req3, func(model.StreamDelta) {}); err != nil {
			t.Fatal(err)
		}
		_ = r3.FlushUsage(ctx)
		rep3, _ := st3.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u3.ID})
		if rep3.Totals.CompletionTokens <= 0 || rep3.Totals.EstimatedCalls != 1 || rep3.Totals.CachedPromptTokens == nil || *rep3.Totals.CachedPromptTokens != 0 {
			t.Fatalf("mode 3 negative completion failed: %+v", rep3.Totals)
		}

		// Mode 4 (streaming negative cached_tokens -> untrusted -> estimator + cached=0)
		st4, r4, u4, _, tgt4 := setupLedgerSecRouter(t, srv.URL, "", nil)
		mode.Store(4)
		req4 := baseReq
		req4.UserID = u4.ID
		req4.Target = tgt4
		if _, err := r4.CompleteStream(ctx, req4, func(model.StreamDelta) {}); err != nil {
			t.Fatal(err)
		}
		_ = r4.FlushUsage(ctx)
		rep4, _ := st4.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u4.ID})
		if rep4.Totals.EstimatedCalls != 1 || rep4.Totals.CachedPromptTokens == nil || *rep4.Totals.CachedPromptTokens != 0 {
			t.Fatalf("mode 4 negative cached failed: %+v", rep4.Totals)
		}
	})
}
