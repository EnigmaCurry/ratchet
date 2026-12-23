package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
		if rep1.Totals.CachedPromptTokens != nil || rep1.Totals.CachedReportedCalls != 0 {
			t.Fatalf("expected untrusted usage to keep cached nil (unknown), got ptr=%v calls=%d", rep1.Totals.CachedPromptTokens, rep1.Totals.CachedReportedCalls)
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
		if rep1.Totals.EstimatedCalls != 1 || rep1.Totals.CachedPromptTokens != nil || rep1.Totals.CachedReportedCalls != 0 {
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
		if rep3.Totals.CompletionTokens <= 0 || rep3.Totals.EstimatedCalls != 1 || rep3.Totals.CachedPromptTokens != nil || rep3.Totals.CachedReportedCalls != 0 {
			t.Fatalf("mode 3 negative completion failed: %+v", rep3.Totals)
		}

		// Mode 4 (streaming negative cached_tokens -> untrusted -> estimator + cached=nil)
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
		if rep4.Totals.EstimatedCalls != 1 || rep4.Totals.CachedPromptTokens != nil || rep4.Totals.CachedReportedCalls != 0 {
			t.Fatalf("mode 4 negative cached failed: %+v", rep4.Totals)
		}
	})
}

// Verifies Router.Close() drains active runAndRelease goroutines (within a
// bounded timeout) before closing usageWriter so cancelled in-flight calls'
// estimated usage is preserved on graceful shutdown.
func TestLedgerSec_ShutdownDropsCancelledInFlightUsage(t *testing.T) {
	ctx := context.Background()
	bodyReceived := make(chan struct{})
	releaseServer := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		close(bodyReceived)
		<-releaseServer
	}))
	defer srv.Close()

	st, r, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
	callCtx, cancelCall := context.WithCancel(ctx)
	req := model.ChatRequest{
		UserID:   u.ID,
		BotID:    "bot-sec",
		Purpose:  model.UsagePurposeTurn,
		Target:   tgt,
		Messages: []model.ChatMessage{{Role: "user", Content: "prompt sent before shutdown"}},
	}

	done := make(chan error, 1)
	go func() {
		_, err := r.CompleteStream(callCtx, req, func(model.StreamDelta) {})
		done <- err
	}()

	<-bodyReceived
	cancelCall()
	<-done
	go func() {
		time.Sleep(15 * time.Millisecond)
		close(releaseServer)
	}()
	r.Close()

	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 1 {
		t.Fatalf("Router.Close() lost cancelled in-flight usage: %+v", rep.Totals)
	}
}

// Verifies Router.Close() never deadlocks when an upstream call never returns.
func TestRouterCloseDrainTimeoutDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	inHandler := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inHandler)
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	_, r, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
	r.drainTimeout = 60 * time.Millisecond

	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = r.CompleteStream(callCtx, model.ChatRequest{
			UserID:   u.ID,
			BotID:    "bot-sec",
			Purpose:  model.UsagePurposeTurn,
			Target:   tgt,
			Messages: []model.ChatMessage{{Role: "user", Content: "hung call"}},
		}, nil)
	}()

	<-inHandler
	start := time.Now()
	r.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Router.Close() did not respect bounded drain timeout: took %s", elapsed)
	}
}

// Verifies vision-fallback retry (where ImageURLs are stripped after an
// unsupported-image error) estimates prompt tokens from the stripped text-only
// request actually sent rather than overcounting EstimatedTokensPerImage.
func TestVisionFallbackEstimatesStrippedRequest(t *testing.T) {
	ctx := context.Background()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, `{"error":{"message":"image_url multimodal input not supported"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"no vision available\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	st, r, u, _, tgt := setupLedgerSecRouter(t, srv.URL, "", nil)
	_, err := r.CompleteStream(ctx, model.ChatRequest{
		UserID:  u.ID,
		BotID:   "bot-sec",
		Purpose: model.UsagePurposeTurn,
		Target:  tgt,
		Messages: []model.ChatMessage{{
			Role:      "user",
			Content:   "describe these images",
			ImageURLs: []string{"data:image/png;base64,AAA", "data:image/png;base64,BBB"},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("CompleteStream vision fallback: %v", err)
	}
	if err := r.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Calls != 1 || rep.Totals.EstimatedCalls != 1 {
		t.Fatalf("expected 1 estimated call, got %+v", rep.Totals)
	}
	// Two images would add 2*765=1530 tokens if estimated from the pre-strip request;
	// the stripped text-only fallback prompt is ~100 tokens.
	if rep.Totals.PromptTokens >= EstimatedTokensPerImage {
		t.Fatalf("vision fallback overcounted stripped images: prompt_tokens=%d (per-image=%d)", rep.Totals.PromptTokens, EstimatedTokensPerImage)
	}
}

// No secrets in ledger rows or logs; slow DB does not block turns; retries
// (stream_options + reasoning_effort) do not double-record.
func TestLedgerSec_NoSecretsSlowDBAndNoDoubleRecord(t *testing.T) {
	ctx := context.Background()
	const (
		secretPrompt = "SUPER_SECRET_PROMPT_DO_NOT_LOG_12345"
		secretKey    = "sk-super-secret-api-key-987654321"
		secretHdrVal = "Bearer-Custom-Secret-Header-55555"
	)

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			http.Error(w, `{"error":{"message":"unknown field stream_options"}}`, http.StatusBadRequest)
			return
		}
		if n == 2 {
			http.Error(w, `{"error":{"message":"unsupported parameter reasoning_effort"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"TOP_SECRET_COMPLETION_ABCDE\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":30}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	st, r, u, _, tgt := setupLedgerSecRouter(t, srv.URL, secretKey, map[string]string{"X-Custom-Auth": secretHdrVal})
	req := model.ChatRequest{
		UserID:          u.ID,
		BotID:           "bot-sec",
		Purpose:         model.UsagePurposeTurn,
		ReasoningEffort: "high",
		Target:          tgt,
		Messages:        []model.ChatMessage{{Role: "user", Content: secretPrompt}},
	}
	if _, err := r.CompleteStream(ctx, req, func(model.StreamDelta) {}); err != nil {
		t.Fatalf("CompleteStream with retries: %v", err)
	}
	if err := r.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 HTTP attempts (2 retries + 1 success), got %d", attempts.Load())
	}
	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: u.ID})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Calls != 1 || rep.Totals.PromptTokens != 120 || rep.Totals.CompletionTokens != 30 {
		t.Fatalf("double-record or wrong counts on retry: %+v", rep.Totals)
	}

	logs := logBuf.String()
	for _, secret := range []string{secretPrompt, secretKey, secretHdrVal, "TOP_SECRET_COMPLETION_ABCDE"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("SECRET LEAKED IN LOGS (%q): %s", secret, logs)
		}
	}

	slowSt := &slowUsageStore{Store: st, delay: 100 * time.Millisecond}
	w := newUsageWriter(slowSt)
	start := time.Now()
	for i := 0; i < 700; i++ {
		w.enqueue(model.LLMUsageEvent{
			SpenderUserID: u.ID,
			LLMModelID:    "m-sec",
			Purpose:       model.UsagePurposeTurn,
			PromptTokens:  10,
		})
	}
	elapsed := time.Since(start)
	if elapsed > 50*time.Millisecond {
		t.Fatalf("usageWriter.enqueue blocked caller for %s under slow DB", elapsed)
	}
	if w.dropped.Load() == 0 {
		t.Fatalf("expected buffer cap (512) to drop excess events under slow DB, dropped=0")
	}
	w.Close()
}

type slowUsageStore struct {
	model.Store
	delay time.Duration
	mu    sync.Mutex
}

func (s *slowUsageStore) InsertLLMUsageBatch(ctx context.Context, events []model.LLMUsageEvent) error {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// Verify httptrace.WroteRequest works over real HTTP/2 (cancel before vs after body written).
func TestLedgerSec_HTTP2CancelBeforeAndAfterBodyWritten(t *testing.T) {
	ctx := context.Background()
	bodyWritten := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2 request, got %s", r.Proto)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		select {
		case <-bodyWritten:
		default:
			close(bodyWritten)
		}
		<-release
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer func() {
		close(release)
		srv.Close()
	}()

	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.ForceAttemptHTTP2 = true
	httpc := &http.Client{Transport: tr}

	client := newClientWithOptions(srv.URL, "", nil, "m-h2", 2, 1024, httpc)
	defer client.Close()

	preCtx, preCancel := context.WithCancel(ctx)
	preCancel()
	var reachedPre atomic.Bool
	donePre := make(chan struct{})
	_, _ = client.completeStreamWithHooks(preCtx, model.ChatRequest{
		Model:    "m-h2",
		Messages: []model.ChatMessage{{Role: "user", Content: "pre-cancel h2"}},
	}, nil, func(_ model.ChatRequest, resp model.ChatResponse, _ time.Duration, _ error) {
		reachedPre.Store(resp.ReachedEndpoint)
		close(donePre)
	}, func(model.StreamDelta) {})
	select {
	case <-donePre:
		if reachedPre.Load() {
			t.Fatalf("HTTP/2 pre-cancelled call wrongly reported ReachedEndpoint=true")
		}
	case <-time.After(100 * time.Millisecond):
	}

	postCtx, postCancel := context.WithCancel(ctx)
	var reachedPost atomic.Bool
	donePost := make(chan struct{})
	go func() {
		_, _ = client.completeStreamWithHooks(postCtx, model.ChatRequest{
			Model:    "m-h2",
			Messages: []model.ChatMessage{{Role: "user", Content: "post-body-cancel h2"}},
		}, nil, func(_ model.ChatRequest, resp model.ChatResponse, _ time.Duration, _ error) {
			reachedPost.Store(resp.ReachedEndpoint)
			close(donePost)
		}, func(model.StreamDelta) {})
	}()

	<-bodyWritten
	postCancel()
	select {
	case <-donePost:
		if !reachedPost.Load() {
			t.Fatalf("HTTP/2 post-body pre-header cancel reported ReachedEndpoint=false, want true")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for HTTP/2 afterDispatch")
	}
}

// hookConn passes every Write through hook, which gets the real Write to call.
type hookConn struct {
	net.Conn
	hook func(p []byte, write func([]byte) (int, error)) (int, error)
}

func (c *hookConn) Write(p []byte) (int, error) { return c.hook(p, c.Conn.Write) }

// isRequestBody tells a request body from HTTP/2 control frames (SETTINGS ack,
// WINDOW_UPDATE), which stay well under 100 bytes and must not be held, as they
// share the connection's write lock. The bodies in these tests are larger.
func isRequestBody(p []byte) bool { return len(p) > 100 }

// newHTTP2HookServer starts an HTTP/2 server and a transport to it whose
// connections write through hook. dials counts the connections made.
func newHTTP2HookServer(t *testing.T, handler http.HandlerFunc, hook func([]byte, func([]byte) (int, error)) (int, error)) (url string, tr *http.Transport, dials *atomic.Int32) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2 request, got %s", r.Proto)
		}
		handler(w, r)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dials = new(atomic.Int32)
	tr = srv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.ForceAttemptHTTP2 = true
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &hookConn{Conn: conn, hook: hook}, nil
	}
	t.Cleanup(tr.CloseIdleConnections)
	return srv.URL, tr, dials
}

func hookChatRequest() model.ChatRequest {
	return model.ChatRequest{Messages: []model.ChatMessage{{Role: "user", Content: strings.Repeat("prompt ", 50)}}}
}

// A cancel can make an HTTP/2 call return after the upstream has the complete
// request but before the transport's write goroutine has reported it. That call
// still counts as having reached the endpoint.
func TestLedgerSec_HTTP2CancelBeforeWriteIsReported(t *testing.T) {
	bodyRead := make(chan struct{})
	release := make(chan struct{})
	var armed atomic.Bool
	url, tr, _ := newHTTP2HookServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(bodyRead)
		<-r.Context().Done()
	}, func(p []byte, write func([]byte) (int, error)) (int, error) {
		n, err := write(p)
		if armed.Load() && isRequestBody(p) {
			<-release // delivered, but not reported yet
		}
		return n, err
	})
	// Keep the write open well past the return of RoundTrip, so that a client
	// that does not wait for it always decides first. A client that does wait
	// gets the answer long before requestWriteSettle.
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer time.AfterFunc(requestWriteSettle/10, func() { close(release) })
		return tr.RoundTrip(r)
	})
	client := newClientWithOptions(url, "", nil, "m-h2", 1, 1024, &http.Client{Transport: rt})
	defer client.Close()

	ctx, cancel := context.WithCancel(httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		WroteHeaders: func() { armed.Store(true) },
	}))
	defer cancel()
	go func() {
		select {
		case <-bodyRead:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for the server to read the body")
		}
		cancel()
	}()
	resp, err := client.runStreamOnce(ctx, hookChatRequest(), func(model.StreamDelta) {})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if !resp.ReachedEndpoint {
		t.Fatal("upstream read the whole request, but ReachedEndpoint=false")
	}
}

// A cancelled call whose body write is stuck gives up on it after a bounded
// wait, and is not recorded.
func TestLedgerSec_HTTP2CancelDuringStuckWrite(t *testing.T) {
	stuck := make(chan struct{})
	release := make(chan struct{})
	var armed atomic.Bool
	var once sync.Once
	url, tr, _ := newHTTP2HookServer(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}, func(p []byte, write func([]byte) (int, error)) (int, error) {
		if armed.Load() && isRequestBody(p) {
			once.Do(func() { close(stuck) })
			<-release
		}
		return write(p)
	})
	client := newClientWithOptions(url, "", nil, "m-h2", 1, 1024, &http.Client{Transport: tr})
	defer client.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		WroteHeaders: func() { armed.Store(true) },
	}))
	defer cancel()
	type result struct {
		resp model.ChatResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := client.runStreamOnce(ctx, hookChatRequest(), func(model.StreamDelta) {})
		done <- result{resp, err}
	}()
	select {
	case <-stuck:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the body write")
	}
	cancel()
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", got.err)
		}
		if got.resp.ReachedEndpoint {
			t.Fatal("the body never left, but ReachedEndpoint=true")
		}
	case <-time.After(requestWriteSettle + 4*time.Second):
		t.Fatal("cancelled call still waits for its stuck write")
	}
}

// A failed HTTP/2 header write fires WroteHeaders but never WroteRequest. With
// no cancel there is no write to wait for, so the call must fail at once.
func TestLedgerSec_HTTP2HeaderWriteFailsPromptly(t *testing.T) {
	errBroken := errors.New("test: broken pipe")
	var broken atomic.Bool
	url, tr, dials := newHTTP2HookServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}, func(p []byte, write func([]byte) (int, error)) (int, error) {
		if broken.Load() {
			return 0, errBroken
		}
		return write(p)
	})
	client := newClientWithOptions(url, "", nil, "m-h2", 1, 1024, &http.Client{Transport: tr})
	defer client.Close()

	if _, err := client.runStreamOnce(context.Background(), hookChatRequest(), func(model.StreamDelta) {}); err != nil {
		t.Fatalf("first call on the connection: %v", err)
	}
	broken.Store(true)

	var wroteHeaders, wroteRequest atomic.Bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		WroteHeaders: func() { wroteHeaders.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { wroteRequest.Store(true) },
	})
	type result struct {
		resp model.ChatResponse
		err  error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		resp, err := client.runStreamOnce(ctx, hookChatRequest(), func(model.StreamDelta) {})
		done <- result{resp, err}
	}()
	select {
	case got := <-done:
		if elapsed := time.Since(start); elapsed >= requestWriteSettle {
			t.Errorf("failed header write took %s to return", elapsed)
		}
		if !errors.Is(got.err, errBroken) {
			t.Errorf("expected the write error, got %v", got.err)
		}
		if got.resp.ReachedEndpoint {
			t.Error("the headers never left, but ReachedEndpoint=true")
		}
	case <-time.After(requestWriteSettle + 4*time.Second):
		t.Fatal("failed header write never returned")
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("expected the second call to reuse the connection, got %d dials", n)
	}
	if !wroteHeaders.Load() || wroteRequest.Load() {
		t.Errorf("transport events changed: WroteHeaders=%v WroteRequest=%v, want true, false", wroteHeaders.Load(), wroteRequest.Load())
	}
}

// A call cancelled while its body is still held back by flow control did not
// deliver a request, and must not be recorded.
func TestLedgerSec_HTTP2CancelDuringBodyWrite(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started) // never reads the body
		<-r.Context().Done()
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client := newClientWithOptions(srv.URL, "", nil, "m-h2", 1, 1024, srv.Client())
	defer client.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for the request to start")
		}
		cancel()
	}()
	resp, err := client.runStreamOnce(ctx, model.ChatRequest{
		Messages: []model.ChatMessage{{Role: "user", Content: strings.Repeat("x", 8<<20)}},
	}, func(model.StreamDelta) {})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if resp.ReachedEndpoint {
		t.Fatal("cancelled mid-body, but ReachedEndpoint=true")
	}
}
