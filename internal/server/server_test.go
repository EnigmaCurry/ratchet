package server_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/tts"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	_ "modernc.org/sqlite"
)

type fakeActor struct {
	mu            sync.Mutex
	st            model.Store
	lastWebhook   string
	stopped       map[string]bool
	live          map[string]model.BotLiveState
	bootSeq       uint64
	recoveredPods []string
}

func (f *fakeActor) SendUserMessage(ctx context.Context, botID, sender, content string) (model.Message, error) {
	b, err := f.st.GetBot(ctx, botID)
	if err != nil {
		return model.Message{}, err
	}
	return f.st.AppendMessage(ctx, model.Message{
		BotID:     b.ID,
		PodID:     b.PodID,
		Role:      "user",
		EventType: model.EventUserMessage,
		Sender:    sender,
		ChainID:   "chain-1",
		HopCount:  0,
		Content:   content,
	})
}

func (f *fakeActor) SubmitInterviewReply(ctx context.Context, botID, sender string, req model.InterviewReplyRequest) (model.Message, error) {
	b, err := f.st.GetBot(ctx, botID)
	if err != nil {
		return model.Message{}, err
	}
	return f.st.AppendMessage(ctx, model.Message{
		BotID:     b.ID,
		PodID:     b.PodID,
		Role:      "user",
		EventType: model.EventInterviewResponse,
		Sender:    sender,
		ChainID:   "chain-iv",
		HopCount:  0,
		Content:   req.Title,
	})
}

func (f *fakeActor) BuiltinSystemPrompt(ctx context.Context, pod model.Pod, bot model.Bot) (string, error) {
	return "builtin-system-prompt-preview", nil
}

func (f *fakeActor) SubmitSecret(ctx context.Context, botID, sender string, req model.SecretSubmitRequest) (model.Message, error) {
	b, err := f.st.GetBot(ctx, botID)
	if err != nil {
		return model.Message{}, err
	}
	content := fmt.Sprintf("<event type=\"secret_response\" secret_id=%q/>", req.SecretID)
	if req.Cancelled {
		content = fmt.Sprintf("<event type=\"secret_response\" secret_id=%q>declined</event>", req.SecretID)
	}
	return f.st.AppendMessage(ctx, model.Message{
		BotID:     b.ID,
		PodID:     b.PodID,
		Role:      "user",
		EventType: model.EventSecretResponse,
		Sender:    sender,
		ChainID:   "chain-secret",
		HopCount:  0,
		Content:   content,
	})
}

func (f *fakeActor) DeliverWebhook(ctx context.Context, wh model.Webhook, headers map[string]string, rawBody, requestID string) (model.MailboxEvent, error) {
	f.mu.Lock()
	f.lastWebhook = wh.Slug + ":" + rawBody
	f.mu.Unlock()
	if requestID == "" {
		requestID = model.FormatWebhookRequestID(wh, model.ExtractWebhookDeliveryIDFromMap(headers))
	}
	if f.st != nil && wh.TargetBotID != "" {
		return f.st.EnqueueMailbox(ctx, model.MailboxEvent{
			BotID:     wh.TargetBotID,
			PodID:     wh.PodID,
			RequestID: requestID,
			EventType: model.EventWebhook,
			Payload:   json.RawMessage(`{}`),
		})
	}
	return model.MailboxEvent{ID: "ev-123", RequestID: requestID}, nil
}

func (f *fakeActor) StopBot(botID string) bool {
	if f.stopped == nil {
		f.stopped = map[string]bool{}
	}
	f.stopped[botID] = true
	return true
}

func (f *fakeActor) EndBot(botID string) func() {
	f.StopBot(botID)
	if tasks, err := f.st.ListTasksByParent(context.Background(), botID); err == nil {
		for _, tk := range tasks {
			f.StopBot(tk.ID)
		}
	}
	return func() {}
}

func (f *fakeActor) ResetBotHistoryState(botIDs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped == nil {
		f.stopped = map[string]bool{}
	}
	for _, id := range botIDs {
		f.stopped[id] = true
	}
}

func (f *fakeActor) ResumeBotHops(ctx context.Context, botID string) (int, error) {
	return f.st.ResumePausedMailbox(ctx, botID)
}

func (f *fakeActor) CompactBot(ctx context.Context, botID string) (*model.Checkpoint, error) {
	cp, err := f.st.CreateCheckpoint(ctx, model.Checkpoint{
		BotID:             botID,
		CoveredThroughSeq: 1,
		SummaryMarkdown:   "## Objectives\n- Test summary",
		TokenEstimate:     10,
	})
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

func (f *fakeActor) LiveState(botID string) (model.BotLiveState, bool) {
	if f.live == nil {
		return model.BotLiveState{}, false
	}
	ls, ok := f.live[botID]
	return ls, ok
}

func (f *fakeActor) BootSeq() uint64 { return f.bootSeq }

func (f *fakeActor) RecoverPodInterruptedTurns(_ context.Context, podID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recoveredPods = append(f.recoveredPods, podID)
}

func (f *fakeActor) CreateTask(ctx context.Context, parentBotID, title, description, prompt string, hop int) (model.Bot, error) {
	return f.CreateTaskWithOptions(ctx, parentBotID, model.TaskCreateRequest{
		Title:       title,
		Description: description,
		Prompt:      prompt,
	}, hop)
}

func (f *fakeActor) CreateTaskWithOptions(ctx context.Context, parentBotID string, req model.TaskCreateRequest, hop int) (model.Bot, error) {
	return f.st.CreateTask(ctx, model.Bot{
		ParentBotID:     parentBotID,
		LLMModelID:      strings.TrimSpace(req.LLMModelID),
		TaskTitle:       req.Title,
		TaskTitleManual: req.Title != "",
		TaskDescription: req.Description,
	})
}

func (f *fakeActor) CloseTaskWithOptions(ctx context.Context, taskID string, opts model.TaskCloseOptions) (model.Bot, error) {
	result := ""
	if opts.NotifyParent {
		summary := strings.TrimSpace(opts.Summary)
		if summary == "" {
			summary = "Task completed and reported by user"
		}
		result = summary
		if out := strings.TrimSpace(opts.Output); out != "" {
			result += "\n\n" + out
		}
		if facts := strings.TrimSpace(opts.Facts); facts != "" {
			result += "\n\n" + facts
		}
	}
	closed, err := f.st.CloseTask(ctx, taskID, result)
	if err != nil {
		return model.Bot{}, err
	}
	if opts.NotifyParent {
		if err := f.st.MarkTaskReportedToParent(ctx, taskID); err != nil {
			return model.Bot{}, err
		}
		closed.TaskReportedToParent = true
	}
	return closed, nil
}

func (f *fakeActor) ReopenTask(ctx context.Context, taskID string) (model.Bot, error) {
	return f.st.ReopenTask(ctx, taskID)
}

func TestServerAuthPodsBotsWebhooksAndUI(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	defer st.Close()

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		SandboxImage:         "ratchet-sandbox:latest",
		DefaultIdleReapS:     120,
		MaxBotHops:           12,
		DefaultContextTokens: 32768,
		DataDir:              filepath.Join(tmp, "data"),
	}
	fa := &fakeActor{st: st}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Actor:           fa,
		SearXNGEnabled:  true,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		VerifyWebhook:   auth.VerifyWebhook,
		UIHandler:       ui.Handler(),
	})

	// 1. /healthz is unauthenticated
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz expected 200, got %d", rec.Code)
	}

	// 2. /api/me without header returns 401
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/me", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/me without header expected 401, got %d", rec.Code)
	}

	// 3. /api/me with X-Forwarded-User returns identity
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/me expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var me model.MeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if me.User != "ryan@rymcg.tech" || !me.SearXNGEnabled {
		t.Fatalf("unexpected me response: %+v", me)
	}

	// 4. Embedded SPA UI serves index.html when authenticated
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Ratchet") {
		t.Fatalf("GET / expected 200 SPA HTML, got %d", rec.Code)
	}

	// 5. Create Pod with privileged=true -> PrivilegedActive=false, PrivilegedRestartNeeded=true
	podBody := `{"slug":"infra","display_name":"Infra Pod","privileged":true,"allow_privileged_messages":false}`
	req = httptest.NewRequest(http.MethodPost, "/api/pods", strings.NewReader(podBody))
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/pods expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	if err := json.Unmarshal(rec.Body.Bytes(), &pod); err != nil {
		t.Fatalf("decode pod: %v", err)
	}
	if !pod.Privileged || pod.PrivilegedActive || !pod.PrivilegedRestartNeeded {
		t.Fatalf("expected restart-latched privileged state, got %+v", pod)
	}

	// 6. Create Bot inside Pod & send message
	botBody := `{"name":"ops","display_name":"Ops Bot","description":"Manages drtctl"}`
	req = httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/bots", strings.NewReader(botBody))
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST bot expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var bot model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &bot)

	req = httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+"/messages", strings.NewReader(`{"content":"check droplets"}`))
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST message expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/bots/"+bot.ID+"/messages", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET messages expected 200, got %d", rec.Code)
	}
	var thread model.ThreadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &thread)
	if len(thread.Messages) != 1 || thread.Messages[0].Content != "check droplets" {
		t.Fatalf("unexpected thread messages: %+v", thread.Messages)
	}

	// 7. Create HMAC webhook (authenticated) & trigger public ingress WITHOUT oauth2-proxy header
	secret := "topsecret-hmac-key"
	whBody := `{"slug":"gh-push","target_bot_id":"` + bot.ID + `","secret_mode":"hmac_sha256","secret_value":"` + secret + `","prompt_template":"Deploy {{payload}}","enabled":true}`
	req = httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/webhooks", strings.NewReader(whBody))
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST webhook expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Listing webhooks strips secret_value
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/webhooks", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var hooks []model.Webhook
	_ = json.Unmarshal(rec.Body.Bytes(), &hooks)
	if len(hooks) != 1 || hooks[0].SecretValue != "" {
		t.Fatalf("expected 1 webhook with masked secret, got %+v", hooks)
	}

	// Public webhook ingress without signature -> 401
	payload := []byte(`{"ref":"refs/heads/main"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/webhooks/gh-push", bytes.NewReader(payload))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned webhook expected 401, got %d", rec.Code)
	}

	// Public webhook ingress with valid HMAC-SHA256 & NO oauth2-proxy header -> 202 Accepted
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	req = httptest.NewRequest(http.MethodPost, "/api/webhooks/gh-push", bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", sig)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("signed webhook expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(fa.lastWebhook, "gh-push:") {
		t.Fatalf("expected TriggerWebhook call, got %q", fa.lastWebhook)
	}
}

func TestLiveStateOverlayAndThreadLiveBlock(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "live-pod", DisplayName: "Live"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(context.Background(), model.Bot{ID: "bot-live", PodID: pod.ID, Name: "live", DisplayName: "Live Bot", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	fa := &fakeActor{st: st, live: map[string]model.BotLiveState{
		bot.ID: {
			BotID:     bot.ID,
			PodID:     pod.ID,
			State:     model.BotStateThinking,
			Content:   "hello ",
			Reasoning: "step 1...",
			Seq:       7,
			ContextUsage: &model.ContextUsage{
				Tokens: 53000, Window: 128000, CompactAt: 89702, Seq: 6,
			},
		},
	}}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Actor:           fa,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// 1. GET /api/pods overlays live state onto the durable bot record.
	req := httptest.NewRequest(http.MethodGet, "/api/pods", nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/pods expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var pods []model.PodWithDetails
	if err := json.Unmarshal(rec.Body.Bytes(), &pods); err != nil {
		t.Fatalf("decode pods: %v", err)
	}
	if len(pods) != 1 || len(pods[0].Bots) != 1 {
		t.Fatalf("unexpected pods response: %+v", pods)
	}
	if got := pods[0].Bots[0]; got.State != model.BotStateThinking || got.StateSeq != 7 {
		t.Fatalf("expected pod bot state=thinking state_seq=7, got state=%q state_seq=%d", got.State, got.StateSeq)
	}

	// 2. GET /api/bots/{id} overlays live state too.
	req = httptest.NewRequest(http.MethodGet, "/api/bots/"+bot.ID, nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/bots/{id} expected 200, got %d", rec.Code)
	}
	var gotSingle model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &gotSingle); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if gotSingle.State != model.BotStateThinking || gotSingle.StateSeq != 7 {
		t.Fatalf("expected bot state=thinking state_seq=7, got state=%q state_seq=%d", gotSingle.State, gotSingle.StateSeq)
	}

	// 3. GET /api/bots/{id}/messages returns the live block with content/reasoning.
	req = httptest.NewRequest(http.MethodGet, "/api/bots/"+bot.ID+"/messages", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET messages expected 200, got %d", rec.Code)
	}
	var thread model.ThreadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &thread); err != nil {
		t.Fatalf("decode thread: %v", err)
	}
	if thread.Live == nil || thread.Live.State != model.BotStateThinking ||
		thread.Live.Content != "hello " || thread.Live.Reasoning != "step 1..." || thread.Live.Seq != 7 {
		t.Fatalf("unexpected live block: %+v", thread.Live)
	}
	// The live block carries the compactor's context usage for the pie.
	if cu := thread.Live.ContextUsage; cu == nil || cu.Tokens != 53000 || cu.Window != 128000 || cu.CompactAt != 89702 || cu.Seq != 6 {
		t.Fatalf("unexpected live context usage: %+v", thread.Live.ContextUsage)
	}
	if !strings.Contains(rec.Body.String(), `"context_usage":{"tokens":53000,"window":128000,"compact_at":89702,"seq":6}`) {
		t.Fatalf("thread JSON lacks context_usage: %s", rec.Body.String())
	}

	// 4. Incremental fetch (before_seq != 0) must NOT include a live block.
	req = httptest.NewRequest(http.MethodGet, "/api/bots/"+bot.ID+"/messages?before_seq=1", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var threadInc model.ThreadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &threadInc)
	if threadInc.Live != nil {
		t.Fatalf("expected no live block on incremental fetch, got %+v", threadInc.Live)
	}

	// 5. Fallback: with no actor live state, a canonical live block is still
	// returned from the durable bot record, carrying the engine's boot seq.
	fa.live = nil
	fa.bootSeq = 1_800_000_000_000_000
	req = httptest.NewRequest(http.MethodGet, "/api/bots/"+bot.ID+"/messages", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var threadFallback model.ThreadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &threadFallback)
	if threadFallback.Live == nil || threadFallback.Live.State != model.BotStateSleeping ||
		threadFallback.Live.BotID != bot.ID || threadFallback.Live.PodID != pod.ID {
		t.Fatalf("unexpected fallback live block: %+v", threadFallback.Live)
	}
	if threadFallback.Live.Seq != fa.bootSeq {
		t.Fatalf("fallback live block seq = %d, want boot seq %d", threadFallback.Live.Seq, fa.bootSeq)
	}
	// Nothing measured since boot: no usage, so the UI hides the pie.
	if threadFallback.Live.ContextUsage != nil || strings.Contains(rec.Body.String(), "context_usage") {
		t.Fatalf("expected no context usage in fallback live block: %s", rec.Body.String())
	}

	// 6. A bot with no live state since boot (e.g. healed from thinking or
	// compacting to sleeping at daemon start) reports its durable state with
	// the boot seq, never seq 0: a browser that kept a seq from the previous
	// process drops seq 0 and would show the old busy state forever.
	req = httptest.NewRequest(http.MethodGet, "/api/pods", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	pods = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &pods); err != nil {
		t.Fatalf("decode pods: %v", err)
	}
	if got := pods[0].Bots[0]; got.State != model.BotStateSleeping || got.StateSeq != fa.bootSeq {
		t.Fatalf("no-live-entry pod bot: state=%q state_seq=%d, want sleeping/%d", got.State, got.StateSeq, fa.bootSeq)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/bots/"+bot.ID, nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	gotSingle = model.Bot{}
	if err := json.Unmarshal(rec.Body.Bytes(), &gotSingle); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if gotSingle.State != model.BotStateSleeping || gotSingle.StateSeq != fa.bootSeq {
		t.Fatalf("no-live-entry bot: state=%q state_seq=%d, want sleeping/%d", gotSingle.State, gotSingle.StateSeq, fa.bootSeq)
	}
}

// fakeSandbox is a minimal model.SandboxManager used by media/file endpoint
// tests.
type fakeSandbox struct {
	mu      sync.Mutex
	bytes   map[string][]byte // keyed by path, served by ReadFileBytes
	written map[string][]byte // keyed by path, captured by WriteFileBytesIfActive
	dirs    map[string]bool   // directory paths, used by ListWorkspaceDir

	listWorkspaceErr   error
	readWorkspaceErr   error
	readWorkspaceCount int

	// Streaming /files support (StatWorkspaceFile / OpenWorkspaceFileRange).
	bigFiles       map[string]int64     // simulated large files: path -> size, byte i = byte(i % 251)
	mtimes         map[string]time.Time // optional per-path mtimes reported by StatWorkspaceFile
	statErr        error
	openErr        error
	statCount      int
	openRanges     [][2]int64 // recorded [offset, length] pairs
	openClosed     int
	readBytesCount int

	exportBytes []byte
	exportErr   error

	importedBytes map[string][]byte // keyed by pod ID, captured by ImportWorkspace7z
	importedAs    model.Pod         // the Pod the last import extracted into
	importApplied func()            // called once the archive's settings are stored
	importErr     error

	uploadedFiles map[string][]byte // keyed by pod.ID + ":" + path, captured by WriteWorkspaceFile
	uploadErr     error

	workspaceFiles map[string][]byte // keyed by full path, used by export/import round-trips

	topStatus   model.PodVMStatus
	topErr      error
	statusErr   error // PodStatus error; nil returns a reaped status
	killErr     error
	killed      []killReq
	resetPods   []string
	appliedPods []model.Pod
	changedPods []model.Pod     // given to ChangePodLimits: as it is, with the new limits
	limitsErr   error           // of ChangePodLimits, before it saves
	onLimits    func(model.Pod) // called by ChangePodLimits before it saves
	quotaCPUs   float64         // the QuotaCPUCap and QuotaMemoryCapMB of PodStatus
	quotaMemMB  int64
	onStatus    func() // called by PodStatus first, if not nil
	onTop       func() // called by PodTop first, if not nil
	renames     []renameReq

	volumeUsage   model.PodVolumeUsage
	volumeErr     error
	volumeRefresh []bool
	volumeUsers   []string

	binaries         *model.PodBinariesResponse
	binariesErr      error
	lastBinariesWake bool

	termActive    bool
	termActiveErr error
	serveErr      error
	serveStill    bool          // tmuxStillActive returned with serveErr
	termBlock     chan struct{} // non-nil: PodTerminalActive and StopPodTerminal wait for ctx or its close
	serveCalls    int
	serveViews    []string
	viewKills     []string
	viewKilled    bool
	viewKillErr   error
	lastResize    [2]int
	stopKilled    int
	stopErr       error
	stopCalls     int

	sshEnsureErr  error
	sshServeErr   error
	sshServeCalls int
	sshServedPods []string
	sshServedKeys [][]string

	resetErr           error
	recreatedPods      []string
	recreateErr        error
	buildLogs          []string
	buildErr           error
	buildCalls         []podBuildCall
	firewallCalls      []model.Pod
	firewallLive       bool
	firewallNeedsReset bool
	firewallErr        error
}

type podBuildCall struct {
	pod  model.Pod
	pkgs []string
}

type killReq struct {
	pid    int
	signal string
}

type renameReq struct {
	pod     model.Pod
	oldName string
	newName string
}

func newFakeSandbox() *fakeSandbox {
	return &fakeSandbox{bytes: map[string][]byte{}, written: map[string][]byte{}, dirs: map[string]bool{"/workspace": true}, uploadedFiles: map[string][]byte{}, workspaceFiles: map[string][]byte{}}
}

func (f *fakeSandbox) EnsurePodResources(context.Context, model.Pod) error { return nil }

func (f *fakeSandbox) PodVolumeUsage(_ context.Context, pod model.Pod, user string, refresh bool) (model.PodVolumeUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumeRefresh = append(f.volumeRefresh, refresh)
	f.volumeUsers = append(f.volumeUsers, user)
	if f.volumeErr != nil {
		return model.PodVolumeUsage{}, f.volumeErr
	}
	u := f.volumeUsage
	u.Encrypted = pod.Encrypted
	return u, nil
}

func (f *fakeSandbox) RunBash(_ context.Context, req model.BashRequest) (model.BashResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return model.BashResult{}, nil
}
func (f *fakeSandbox) ManageProcess(context.Context, model.Pod, string, string, int) (string, error) {
	return "", nil
}
func (f *fakeSandbox) ReadFile(context.Context, model.Pod, string, int, int) (string, error) {
	return "", nil
}
func (f *fakeSandbox) ReadFileBytes(_ context.Context, _ model.Pod, path string, maxBytes int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readBytesCount++
	v, ok := f.bytes[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	if maxBytes > 0 && len(v) > maxBytes {
		v = v[:maxBytes]
	}
	return v, nil
}
func (f *fakeSandbox) ListWorkspaceDir(_ context.Context, _ model.Pod, dirPath string) ([]model.WorkspaceEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listWorkspaceErr != nil {
		return nil, f.listWorkspaceErr
	}
	clean := filepath.Clean(dirPath)
	if clean != "/workspace" && !strings.HasPrefix(clean, "/workspace/") {
		return nil, fmt.Errorf("path escapes /workspace")
	}
	if clean != "/workspace" && !f.dirs[clean] {
		return nil, os.ErrNotExist
	}
	var entries []model.WorkspaceEntry
	seen := map[string]bool{}
	for p, v := range f.bytes {
		if filepath.Dir(p) == clean {
			seen[p] = true
			entries = append(entries, model.WorkspaceEntry{Name: filepath.Base(p), Path: p, Size: int64(len(v))})
		}
	}
	for p, v := range f.written {
		if filepath.Dir(p) == clean && !seen[p] {
			seen[p] = true
			entries = append(entries, model.WorkspaceEntry{Name: filepath.Base(p), Path: p, Size: int64(len(v))})
		}
	}
	dirIsEmpty := func(dir string) bool {
		for p := range f.bytes {
			if filepath.Dir(p) == dir {
				return false
			}
		}
		for p := range f.written {
			if filepath.Dir(p) == dir {
				return false
			}
		}
		for sd := range f.dirs {
			if sd != dir && filepath.Dir(sd) == dir {
				return false
			}
		}
		return true
	}
	for d := range f.dirs {
		if d != clean && filepath.Dir(d) == clean {
			entries = append(entries, model.WorkspaceEntry{Name: filepath.Base(d), Path: d, IsDir: true, Empty: dirIsEmpty(d)})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		li, lj := strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name)
		if li != lj {
			return li < lj
		}
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

// fakePatternReader yields byte(i % 251) for absolute offset i, simulating a
// large file without allocating it.
type fakePatternReader struct{ off, remaining int64 }

func (r *fakePatternReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	for i := range p {
		p[i] = byte((r.off + int64(i)) % 251)
	}
	r.off += int64(len(p))
	r.remaining -= int64(len(p))
	return len(p), nil
}

type fakeRangeCloser struct {
	io.Reader
	f    *fakeSandbox
	once sync.Once
}

func (c *fakeRangeCloser) Close() error {
	c.once.Do(func() {
		c.f.mu.Lock()
		c.f.openClosed++
		c.f.mu.Unlock()
	})
	return nil
}

// lookupFileLocked returns (data, size, isBig, isDir, found).
func (f *fakeSandbox) lookupFileLocked(path string) ([]byte, int64, bool, bool, bool) {
	if path == "/workspace" || f.dirs[path] {
		return nil, 0, false, true, true
	}
	if n, ok := f.bigFiles[path]; ok {
		return nil, n, true, false, true
	}
	if v, ok := f.bytes[path]; ok {
		return v, int64(len(v)), false, false, true
	}
	if v, ok := f.written[path]; ok {
		return v, int64(len(v)), false, false, true
	}
	return nil, 0, false, false, false
}

func (f *fakeSandbox) StatWorkspaceFile(_ context.Context, _ model.Pod, path string) (model.WorkspaceFileStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statCount++
	if f.statErr != nil {
		return model.WorkspaceFileStat{}, f.statErr
	}
	_, size, _, isDir, found := f.lookupFileLocked(path)
	if !found {
		return model.WorkspaceFileStat{}, fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, path)
	}
	return model.WorkspaceFileStat{Path: path, IsDir: isDir, Size: size, ModTime: f.mtimes[path]}, nil
}

func (f *fakeSandbox) OpenWorkspaceFileRange(_ context.Context, _ model.Pod, path string, offset, length int64) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openErr != nil {
		return nil, f.openErr
	}
	data, size, isBig, isDir, found := f.lookupFileLocked(path)
	if !found {
		return nil, fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, path)
	}
	if isDir {
		return nil, fmt.Errorf("%w: %s", model.ErrWorkspaceNotRegularFile, path)
	}
	f.openRanges = append(f.openRanges, [2]int64{offset, length})
	if offset > size {
		offset = size
	}
	if offset+length > size {
		length = size - offset
	}
	var r io.Reader
	if isBig {
		r = &fakePatternReader{off: offset, remaining: length}
	} else {
		r = bytes.NewReader(data[offset : offset+length])
	}
	return &fakeRangeCloser{Reader: r, f: f}, nil
}

func (f *fakeSandbox) ReadWorkspaceFile(_ context.Context, _ model.Pod, path string, maxBytes int) (model.WorkspaceFilePreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readWorkspaceCount++
	if f.readWorkspaceErr != nil {
		return model.WorkspaceFilePreview{}, f.readWorkspaceErr
	}
	if path == "/workspace" || f.dirs[path] {
		return model.WorkspaceFilePreview{Path: path, IsDir: true}, nil
	}
	v, ok := f.bytes[path]
	if !ok {
		if w, wok := f.written[path]; wok {
			v = w
		} else {
			return model.WorkspaceFilePreview{}, os.ErrNotExist
		}
	}
	data := v
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[:maxBytes]
	}
	return model.WorkspaceFilePreview{
		Path:      path,
		IsDir:     false,
		Data:      data,
		TotalSize: int64(len(v)),
		Truncated: int64(len(v)) > int64(len(data)),
	}, nil
}
func (f *fakeSandbox) WriteFile(context.Context, model.Pod, string, string) error { return nil }
func (f *fakeSandbox) ExportWorkspace7z(_ context.Context, _ model.Pod, manifest []byte, dst io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exportErr != nil {
		return f.exportErr
	}
	data := f.exportBytes
	if data == nil && (len(f.workspaceFiles) > 0 || manifest != nil) {
		files := maps.Clone(f.workspaceFiles)
		delete(files, "/workspace/"+model.PodArchiveManifestName)
		if manifest != nil {
			files["/workspace/"+model.PodArchiveManifestName] = manifest
		}
		b, err := json.Marshal(files)
		if err != nil {
			return err
		}
		data = b
	}
	if _, err := dst.Write(data); err != nil {
		return err
	}
	return nil
}
func (f *fakeSandbox) ImportWorkspace7z(ctx context.Context, pod model.Pod, src io.Reader, apply func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.importErr != nil {
		return f.importErr
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	found := model.ArchiveManifest{Problem: "it has no Pod settings"}
	var archived map[string][]byte
	if json.Unmarshal(data, &archived) == nil && archived["/workspace/"+model.PodArchiveManifestName] != nil {
		found = model.ArchiveManifest{Data: archived["/workspace/"+model.PodArchiveManifestName]}
	}
	f.mu.Unlock()
	read, err := apply(ctx, found)
	if f.importApplied != nil {
		f.importApplied()
	}
	if err == nil {
		pod, err = read(ctx)
	}
	f.mu.Lock()
	if err != nil {
		return err
	}
	if f.importedBytes == nil {
		f.importedBytes = map[string][]byte{}
	}
	f.importedBytes[pod.ID], f.importedAs = data, pod
	// Round-trip: decode a serialized workspace-files map back into the fake's
	// in-memory filesystem; like the real one, without the manifest.
	var m map[string][]byte
	if err := json.Unmarshal(data, &m); err == nil {
		delete(m, "/workspace/"+model.PodArchiveManifestName)
		for p, b := range m {
			f.workspaceFiles[p] = append([]byte(nil), b...)
			f.bytes[p] = append([]byte(nil), b...)
		}
	}
	return nil
}
func (f *fakeSandbox) WriteWorkspaceFile(_ context.Context, pod model.Pod, path string, src io.Reader) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploadErr != nil {
		return 0, f.uploadErr
	}
	var data []byte
	if src != nil {
		b, err := io.ReadAll(src)
		if err != nil {
			return 0, err
		}
		data = b
	}
	if f.uploadedFiles == nil {
		f.uploadedFiles = map[string][]byte{}
	}
	f.uploadedFiles[pod.ID+":"+path] = append([]byte(nil), data...)
	if f.workspaceFiles == nil {
		f.workspaceFiles = map[string][]byte{}
	}
	f.workspaceFiles[path] = append([]byte(nil), data...)
	return int64(len(data)), nil
}
func (f *fakeSandbox) hasPathLocked(p string) (exists bool, isDir bool) {
	if p == "/workspace" || f.dirs[p] {
		return true, true
	}
	if _, ok := f.bytes[p]; ok {
		return true, false
	}
	if _, ok := f.written[p]; ok {
		return true, false
	}
	if _, ok := f.workspaceFiles[p]; ok {
		return true, false
	}
	return false, false
}
func (f *fakeSandbox) dedupeWorkspaceTargetsLocked(cleaned []string) []string {
	dirSet := map[string]bool{}
	for _, p := range cleaned {
		if ok, isDir := f.hasPathLocked(p); ok && isDir {
			dirSet[p] = true
		}
	}
	out := make([]string, 0, len(cleaned))
	for _, p := range cleaned {
		skip := false
		for d := range dirSet {
			if p != d && strings.HasPrefix(p, d+"/") {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, p)
		}
	}
	return out
}
func (f *fakeSandbox) DeleteWorkspacePaths(_ context.Context, _ model.Pod, paths []string) ([]string, error) {
	cleaned, err := sandbox.NormalizeWorkspaceBatchPaths(paths)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	targets := f.dedupeWorkspaceTargetsLocked(cleaned)
	for _, p := range targets {
		if ok, _ := f.hasPathLocked(p); !ok {
			return nil, fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, p)
		}
	}
	for _, p := range targets {
		_, isDir := f.hasPathLocked(p)
		delete(f.bytes, p)
		delete(f.written, p)
		delete(f.workspaceFiles, p)
		delete(f.dirs, p)
		if isDir {
			prefix := p + "/"
			for k := range f.bytes {
				if strings.HasPrefix(k, prefix) {
					delete(f.bytes, k)
				}
			}
			for k := range f.written {
				if strings.HasPrefix(k, prefix) {
					delete(f.written, k)
				}
			}
			for k := range f.workspaceFiles {
				if strings.HasPrefix(k, prefix) {
					delete(f.workspaceFiles, k)
				}
			}
			for k := range f.dirs {
				if strings.HasPrefix(k, prefix) {
					delete(f.dirs, k)
				}
			}
		}
	}
	return targets, nil
}
func (f *fakeSandbox) relocateLocked(src, dst string, isDir bool) {
	if v, ok := f.bytes[src]; ok {
		f.bytes[dst] = v
		delete(f.bytes, src)
	}
	if v, ok := f.written[src]; ok {
		f.written[dst] = v
		delete(f.written, src)
	}
	if v, ok := f.workspaceFiles[src]; ok {
		f.workspaceFiles[dst] = v
		delete(f.workspaceFiles, src)
	}
	if isDir {
		delete(f.dirs, src)
		f.dirs[dst] = true
		prefix := src + "/"
		for k, v := range f.bytes {
			if strings.HasPrefix(k, prefix) {
				f.bytes[dst+"/"+strings.TrimPrefix(k, prefix)] = v
				delete(f.bytes, k)
			}
		}
		for k, v := range f.written {
			if strings.HasPrefix(k, prefix) {
				f.written[dst+"/"+strings.TrimPrefix(k, prefix)] = v
				delete(f.written, k)
			}
		}
		for k, v := range f.workspaceFiles {
			if strings.HasPrefix(k, prefix) {
				f.workspaceFiles[dst+"/"+strings.TrimPrefix(k, prefix)] = v
				delete(f.workspaceFiles, k)
			}
		}
		var subDirs []string
		for k := range f.dirs {
			if strings.HasPrefix(k, prefix) {
				subDirs = append(subDirs, k)
			}
		}
		for _, k := range subDirs {
			delete(f.dirs, k)
			f.dirs[dst+"/"+strings.TrimPrefix(k, prefix)] = true
		}
	}
}
func (f *fakeSandbox) RenameWorkspacePath(_ context.Context, _ model.Pod, srcPath, newName string) (string, error) {
	cleanSrc, err := sandbox.NormalizeWorkspaceTargetPath(srcPath)
	if err != nil {
		return "", err
	}
	if err := sandbox.ValidateWorkspaceBaseName(newName); err != nil {
		return "", err
	}
	dst := filepath.Join(filepath.Dir(cleanSrc), newName)
	if dst == "/workspace/.ratchet" || strings.HasPrefix(dst, "/workspace/.ratchet/") {
		return "", fmt.Errorf("%w: /workspace/.ratchet is protected", model.ErrWorkspaceInvalidPath)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ok, isDir := f.hasPathLocked(cleanSrc)
	if !ok {
		return "", fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, cleanSrc)
	}
	if dst == cleanSrc {
		return dst, nil
	}
	if dstExists, _ := f.hasPathLocked(dst); dstExists {
		return "", fmt.Errorf("%w: %s", model.ErrWorkspaceConflict, dst)
	}
	f.relocateLocked(cleanSrc, dst, isDir)
	return dst, nil
}
func (f *fakeSandbox) MoveWorkspacePaths(_ context.Context, _ model.Pod, paths []string, destDir string) ([]model.WorkspaceMovedItem, error) {
	cleanedPaths, err := sandbox.NormalizeWorkspaceBatchPaths(paths)
	if err != nil {
		return nil, err
	}
	cleanDest, err := sandbox.NormalizeWorkspaceDestDir(destDir)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	destExists, destIsDir := f.hasPathLocked(cleanDest)
	if !destExists {
		return nil, fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, cleanDest)
	}
	if !destIsDir {
		return nil, fmt.Errorf("%w: destination %s is not a directory", model.ErrWorkspaceInvalidPath, cleanDest)
	}
	targets := f.dedupeWorkspaceTargetsLocked(cleanedPaths)
	type plannedMove struct {
		src   string
		dst   string
		isDir bool
	}
	seenBases := map[string]bool{}
	var plan []plannedMove
	for _, src := range targets {
		ok, isDir := f.hasPathLocked(src)
		if !ok {
			return nil, fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, src)
		}
		if cleanDest == src || strings.HasPrefix(cleanDest, src+"/") {
			return nil, fmt.Errorf("%w: cannot move %s into itself or its descendant %s", model.ErrWorkspaceInvalidPath, src, cleanDest)
		}
		base := filepath.Base(src)
		if seenBases[base] {
			return nil, fmt.Errorf("%w: duplicate filename %q in selection", model.ErrWorkspaceConflict, base)
		}
		seenBases[base] = true
		dst := filepath.Join(cleanDest, base)
		if dst == "/workspace/.ratchet" || strings.HasPrefix(dst, "/workspace/.ratchet/") {
			return nil, fmt.Errorf("%w: /workspace/.ratchet is protected", model.ErrWorkspaceInvalidPath)
		}
		if filepath.Dir(src) == cleanDest {
			continue
		}
		if dstExists, _ := f.hasPathLocked(dst); dstExists {
			return nil, fmt.Errorf("%w: %s", model.ErrWorkspaceConflict, dst)
		}
		plan = append(plan, plannedMove{src: src, dst: dst, isDir: isDir})
	}
	moved := make([]model.WorkspaceMovedItem, 0, len(plan))
	for _, pm := range plan {
		f.relocateLocked(pm.src, pm.dst, pm.isDir)
		moved = append(moved, model.WorkspaceMovedItem{From: pm.src, To: pm.dst})
	}
	return moved, nil
}
func (f *fakeSandbox) WriteFileBytesIfActive(_ context.Context, _ model.Pod, path string, data []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.written[path] = append([]byte(nil), data...)
	return true, nil
}
func (f *fakeSandbox) EditFile(context.Context, model.Pod, string, string, string) error {
	return nil
}
func (f *fakeSandbox) WriteFileExact(context.Context, model.Pod, string, string) error { return nil }
func (f *fakeSandbox) EditFileExact(context.Context, model.Pod, string, string, string) error {
	return nil
}
func (f *fakeSandbox) ReadRawFileIfActive(context.Context, model.Pod, string) (string, bool, error) {
	return "", false, nil
}
func (f *fakeSandbox) ListPodSkillFilesIfActive(context.Context, model.Pod, string) ([]model.SkillFileEntry, bool, error) {
	return nil, false, nil
}
func (f *fakeSandbox) PodStatus(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	if f.onStatus != nil {
		f.onStatus()
	}
	if err := ctx.Err(); err != nil {
		return model.PodVMStatus{}, err
	}
	f.mu.Lock()
	serr := f.statusErr
	st := model.PodVMStatus{PodID: pod.ID, PodSlug: pod.Slug, State: "reaped", QuotaCPUCap: f.quotaCPUs, QuotaMemoryCapMB: f.quotaMemMB}
	f.mu.Unlock()
	if serr != nil {
		return model.PodVMStatus{}, serr
	}
	return st, nil
}
func (f *fakeSandbox) PodTop(_ context.Context, pod model.Pod) (model.PodVMStatus, error) {
	if f.onTop != nil {
		f.onTop()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.topStatus, f.topErr
}
func (f *fakeSandbox) ListPodBinaries(_ context.Context, pod model.Pod, wake bool) (model.PodBinariesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastBinariesWake = wake
	if f.binariesErr != nil {
		return model.PodBinariesResponse{}, f.binariesErr
	}
	if f.binaries != nil {
		return *f.binaries, nil
	}
	return model.PodBinariesResponse{
		PodID:     pod.ID,
		Active:    true,
		State:     "active",
		PathDirs:  []model.PodPathDir{},
		MiseTools: []model.PodMiseTool{},
		Binaries:  []model.PodBinary{},
	}, nil
}
func (f *fakeSandbox) ApplyPodLimits(_ context.Context, pod model.Pod) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appliedPods = append(f.appliedPods, pod)
	return nil
}
func (f *fakeSandbox) ChangePodLimits(ctx context.Context, pod model.Pod, save func(ctx context.Context) (model.Pod, error)) (model.Pod, error) {
	f.mu.Lock()
	err, on := f.limitsErr, f.onLimits
	f.changedPods = append(f.changedPods, pod)
	f.mu.Unlock()
	if on != nil {
		on(pod)
	}
	if err != nil {
		return model.Pod{}, err
	}
	updated, err := save(ctx)
	if err == nil {
		_ = f.ApplyPodLimits(ctx, updated)
	}
	return updated, err
}
func (f *fakeSandbox) ApplyPodFirewall(_ context.Context, pod model.Pod) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.firewallCalls = append(f.firewallCalls, pod)
	if f.firewallErr != nil {
		return false, false, f.firewallErr
	}
	return f.firewallLive, f.firewallNeedsReset, nil
}
func (f *fakeSandbox) PodFirewallTakenBack(context.Context, model.Pod, *model.PodEgressPolicy) (bool, error) {
	return false, nil
}
func (f *fakeSandbox) KillPodPID(_ context.Context, pod model.Pod, pid int, signal string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, killReq{pid: pid, signal: signal})
	return f.killErr
}
func (f *fakeSandbox) ResetPodVM(_ context.Context, pod model.Pod) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resetErr != nil {
		return f.resetErr
	}
	f.resetPods = append(f.resetPods, pod.ID)
	return nil
}
func (f *fakeSandbox) BuildPodImage(_ context.Context, pod model.Pod, pkgs []string, onLog func(line string)) (string, error) {
	cleanPkgs, err := model.ValidateAptPackages(pkgs)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	f.buildCalls = append(f.buildCalls, podBuildCall{pod: pod, pkgs: append([]string(nil), cleanPkgs...)})
	logs := append([]string(nil), f.buildLogs...)
	berr := f.buildErr
	f.mu.Unlock()

	for _, line := range logs {
		if onLog != nil {
			onLog(line)
		}
	}
	if berr != nil {
		return "", berr
	}
	if len(cleanPkgs) == 0 {
		return "", nil
	}
	return sandbox.PodCustomImageName(pod), nil
}
func (f *fakeSandbox) RemovePodResources(context.Context, model.Pod, bool) error { return nil }
func (f *fakeSandbox) RecreatePodWorkspace(_ context.Context, pod model.Pod) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recreateErr != nil {
		return f.recreateErr
	}
	f.recreatedPods = append(f.recreatedPods, pod.ID)
	return nil
}
func (f *fakeSandbox) hasRename(oldName, newName string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.renames {
		if r.oldName == oldName && r.newName == newName {
			return true
		}
	}
	return false
}
func (f *fakeSandbox) RenameBotWorkspace(_ context.Context, pod model.Pod, oldName, newName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renames = append(f.renames, renameReq{pod: pod, oldName: oldName, newName: newName})
	return nil
}
func (f *fakeSandbox) BeginTurn(string)                              {}
func (f *fakeSandbox) EndTurn(string)                                {}
func (f *fakeSandbox) SetExitCallback(func(model.ProcessExitNotice)) {}
func (f *fakeSandbox) SetVMStatusCallback(func(model.PodVMStatus))   {}
func (f *fakeSandbox) StartReaper(context.Context)                   {}

func (f *fakeSandbox) PodTerminalActive(ctx context.Context, _ model.Pod) (bool, error) {
	f.mu.Lock()
	block := f.termBlock
	f.mu.Unlock()
	if block != nil {
		// A stopped tmux server: the exec never answers.
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-block:
			return false, errors.New("released")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.termActive, f.termActiveErr
}

func (f *fakeSandbox) StopPodTerminal(ctx context.Context, _ model.Pod) (int, error) {
	f.mu.Lock()
	f.stopCalls++
	block := f.termBlock
	f.mu.Unlock()
	if block != nil {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-block:
			return 0, errors.New("released")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopKilled, f.stopErr
}

func (f *fakeSandbox) KillPodTerminalView(_ context.Context, _ model.Pod, view string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.viewKills = append(f.viewKills, view)
	return f.viewKilled, f.viewKillErr
}

func (f *fakeSandbox) ServePodTerminal(ctx context.Context, pod model.Pod, start bool, view string, rows, cols int, stdin io.Reader, stdout io.Writer, onStarted func(func(int, int))) (bool, int, error) {
	f.mu.Lock()
	f.serveCalls++
	f.serveViews = append(f.serveViews, view)
	termActive := f.termActive
	serveErr := f.serveErr
	serveStill := f.serveStill
	f.mu.Unlock()

	if serveErr != nil {
		return serveStill, 0, serveErr
	}
	if !start && !termActive {
		return false, 0, model.ErrTerminalNotRunning
	}
	if onStarted != nil {
		onStarted(func(r, c int) {
			f.mu.Lock()
			f.lastResize = [2]int{r, c}
			f.mu.Unlock()
		})
	}

	buf := make([]byte, 4096)
	for {
		type readRes struct {
			n   int
			err error
		}
		ch := make(chan readRes, 1)
		go func() {
			n, err := stdin.Read(buf)
			ch <- readRes{n, err}
		}()
		select {
		case <-ctx.Done():
			return false, 0, nil
		case rr := <-ch:
			if rr.n > 0 {
				data := append([]byte(nil), buf[:rr.n]...)
				if i := bytes.IndexByte(data, 0x04); i >= 0 {
					if i > 0 {
						_, _ = stdout.Write(data[:i])
					}
					return false, 0, nil
				}
				_, _ = stdout.Write(data)
			}
			if rr.err != nil {
				return false, 0, nil
			}
		}
	}
}

func (f *fakeSandbox) EnsurePodRunning(_ context.Context, _ model.Pod) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sshEnsureErr != nil {
		return "", f.sshEnsureErr
	}
	return "fake-container-id", nil
}

func (f *fakeSandbox) ServePodSSH(_ context.Context, pod model.Pod, authorizedKeys []string) (*sandbox.SSHSession, error) {
	f.mu.Lock()
	f.sshServeCalls++
	f.sshServedPods = append(f.sshServedPods, pod.ID)
	f.sshServedKeys = append(f.sshServedKeys, append([]string(nil), authorizedKeys...))
	serveErr := f.sshServeErr
	f.mu.Unlock()
	return nil, serveErr
}

func TestInterviewReplyAndMediaEndpoints(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:       "proxy",
		AuthUserHeader: "X-Forwarded-User",
		DataDir:        tmp,
		MaxBotHops:     12,
	}
	fa := &fakeActor{st: st}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	authHeader := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// Create pod + bot for the interview-reply route.
	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "media-pod", DisplayName: "Media"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(context.Background(), model.Bot{ID: "bot-iv", PodID: pod.ID, Name: "iv", DisplayName: "IV", State: model.BotStateWaitingInput})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	// 1. POST interview reply -> 201 model.Message.
	ivBody := `{"interview_id":"iv-1","title":"DB Choice","answers":[{"question_id":"q1","header":"Database","question":"Which DB?","selected":["SQLite"]}],"notes":"prefer WAL"}`
	req := httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+"/interview-reply", strings.NewReader(ivBody))
	authHeader(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("interview-reply expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var msg model.Message
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatalf("decode interview reply: %v", err)
	}
	if msg.EventType != model.EventInterviewResponse {
		t.Fatalf("expected interview_response message, got %+v", msg)
	}

	// 2. GET /api/pods/{podID}/files serves PNG bytes with image MIME.
	png := []byte{0x89, 'P', 'N', 'G', 0x00, 0x00, 0x00, 0x0d}
	sb.bytes["/workspace/reports/chart.png"] = png
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/files?path=/workspace/reports/chart.png", nil)
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET files expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content-type = %q, want image/png", ct)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}
	if !bytes.Equal(rec.Body.Bytes(), png) {
		t.Fatalf("PNG bytes corrupted: %v", rec.Body.Bytes())
	}

	// Non-image extension gets attachment disposition.
	sb.bytes["/workspace/reports/data.bin"] = []byte("data")
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/files?path=/workspace/reports/data.bin", nil)
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("bin file headers wrong: code=%d ct=%q disp=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"))
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, "data.bin") {
		t.Fatalf("bin file disposition = %q, want attachment with filename data.bin", cd)
	}

	// Reject non-/workspace path.
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/files?path=/etc/passwd", nil)
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-workspace path, got %d", rec.Code)
	}

	// 3. POST media upload -> 201 UploadMediaResponse, file written to DataDir.
	raw := []byte("fake-png-bytes")
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)
	upBody, _ := json.Marshal(model.UploadMediaRequest{Filename: "my sketch.png", DataURL: dataURL})
	req = httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/media", bytes.NewReader(upBody))
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST media expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var up model.UploadMediaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatalf("decode media response: %v", err)
	}
	if !strings.HasSuffix(up.Filename, ".png") || up.WorkspacePath != "/workspace/uploads/"+up.Filename {
		t.Fatalf("unexpected media response: %+v", up)
	}
	if !strings.HasPrefix(up.URL, "/api/pods/"+pod.ID+"/media/") {
		t.Fatalf("unexpected media URL: %q", up.URL)
	}
	// Written to disk and best-effort into active sandbox.
	if got, err := os.ReadFile(filepath.Join(tmp, "media", pod.ID, up.Filename)); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("media file on disk mismatch: %v", err)
	}
	if got := sb.written["/workspace/uploads/"+up.Filename]; !bytes.Equal(got, raw) {
		t.Fatalf("media not written into active sandbox: %v", got)
	}

	// 4. GET media serves with cache + nosniff headers.
	req = httptest.NewRequest(http.MethodGet, up.URL, nil)
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET media expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "private, max-age=86400" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("media headers wrong: cache=%q nosniff=%q", rec.Header().Get("Cache-Control"), rec.Header().Get("X-Content-Type-Options"))
	}
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatalf("media bytes mismatch: %v", rec.Body.Bytes())
	}

	// 5. Traversal/`..` filename rejected.
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/media/a..b", nil)
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal filename, got %d", rec.Code)
	}
}

// fakeTranscriber is a minimal model.Transcriber for the transcribe endpoint.
type fakeTranscriber struct {
	enabled bool
	model   string
	resp    model.TranscribeResponse
	err     error
	lastReq model.TranscribeRequest
}

func (f *fakeTranscriber) Enabled() bool { return f.enabled }
func (f *fakeTranscriber) Model() string { return f.model }
func (f *fakeTranscriber) Transcribe(_ context.Context, req model.TranscribeRequest) (model.TranscribeResponse, error) {
	f.lastReq = req
	return f.resp, f.err
}

// fakeLogs is a minimal model.LogStore.
type fakeLogs struct {
	mu      sync.Mutex
	entries []model.LogEntry
}

func (f *fakeLogs) Record(e model.LogEntry) model.LogEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return e
}
func (f *fakeLogs) List() []model.LogEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]model.LogEntry, len(f.entries))
	copy(out, f.entries)
	return out
}
func (f *fakeLogs) Clear() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = nil
}

func newTranscribeServer(tr model.Transcriber, logs model.LogStore) *server.Server {
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	return server.New(server.Deps{
		Cfg:             cfg,
		Transcriber:     tr,
		Logs:            logs,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
}

func TestTranscribeEndpoint(t *testing.T) {
	ft := &fakeTranscriber{
		enabled: true,
		model:   "CohereLabs/cohere-transcribe-2.0",
		resp:    model.TranscribeResponse{Text: "hello there", Language: "en", Model: "CohereLabs/cohere-transcribe-2.0"},
	}
	logs := &fakeLogs{}
	srv := newTranscribeServer(ft, logs)

	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// 1. /api/me reports stt_enabled + stt_model.
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/me expected 200, got %d", rec.Code)
	}
	var me model.MeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if !me.STTEnabled || me.STTModel != "CohereLabs/cohere-transcribe-2.0" {
		t.Fatalf("unexpected STT in me response: %+v", me)
	}

	// 2. Multipart upload succeeds.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "clip.webm")
	_, _ = fw.Write([]byte("AUDIO-BYTES"))
	_ = mw.WriteField("language", "en")
	_ = mw.WriteField("transcript_mode", "clean")
	_ = mw.Close()
	req = httptest.NewRequest(http.MethodPost, "/api/transcribe", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("multipart transcribe expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp model.TranscribeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode transcribe response: %v", err)
	}
	if resp.Text != "hello there" {
		t.Fatalf("text = %q", resp.Text)
	}
	if string(ft.lastReq.Audio) != "AUDIO-BYTES" || ft.lastReq.Language != "en" || ft.lastReq.Filename != "clip.webm" {
		t.Fatalf("unexpected transcribe request: %+v", ft.lastReq)
	}

	// 3. JSON base64 upload succeeds.
	jsonBody := `{"audio_base64":"` + base64.StdEncoding.EncodeToString([]byte("AUDIO2")) + `","filename":"x.webm","language":"fr","transcript_mode":"verbatim"}`
	req = httptest.NewRequest(http.MethodPost, "/api/transcribe", strings.NewReader(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("json transcribe expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if string(ft.lastReq.Audio) != "AUDIO2" || ft.lastReq.Language != "fr" || ft.lastReq.TranscriptMode != "verbatim" {
		t.Fatalf("unexpected JSON transcribe request: %+v", ft.lastReq)
	}
}

func TestTranscribeDisabled(t *testing.T) {
	srv := newTranscribeServer(nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/transcribe", strings.NewReader("x"))
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "voice transcription is not configured") {
		t.Fatalf("unexpected 503 body: %s", rec.Body.String())
	}
}

func TestMeVisionModel(t *testing.T) {
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/me expected 200, got %d", rec.Code)
	}
	var me model.MeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if me.VisionModel != "" || me.LLMBaseURL != "" {
		t.Fatalf("Stage 2 /api/me must not expose legacy env VisionModel/LLMBaseURL, got VisionModel=%q LLMBaseURL=%q", me.VisionModel, me.LLMBaseURL)
	}
}

func TestPodTopAndKillRoutes(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "top-pod", DisplayName: "Top"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	sb := newFakeSandbox()
	sb.topStatus = model.PodVMStatus{PodID: pod.ID, PodSlug: pod.Slug, State: "active", CPUPercent: 12.5, MemoryBytes: 1048576}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// GET top.
	req := httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/top", nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET top expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var top model.PodVMStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("decode top: %v", err)
	}
	if top.State != "active" || top.CPUPercent != 12.5 {
		t.Fatalf("unexpected top: %+v", top)
	}

	// Kill with a signal.
	req = httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/processes/100/kill", strings.NewReader(`{"signal":"KILL"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("kill expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	sb.mu.Lock()
	killed := len(sb.killed)
	var lastSig string
	if killed > 0 {
		lastSig = sb.killed[killed-1].signal
	}
	sb.mu.Unlock()
	if killed != 1 || lastSig != "KILL" {
		t.Fatalf("unexpected kill requests: %+v", sb.killed)
	}

	// Invalid pid -> 400.
	req = httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/processes/notanumber/kill", strings.NewReader(`{}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid pid expected 400, got %d", rec.Code)
	}
}

func TestPodBinariesEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "bin-pod", DisplayName: "Bin"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	locked, err := st.CreatePod(context.Background(), model.Pod{Slug: "secret-pod", DisplayName: "Secret", Encrypted: true})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}

	sb := newFakeSandbox()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// 1. 200 active response with mise_tools / path_dirs / binaries.
	sb.mu.Lock()
	sb.binaries = &model.PodBinariesResponse{
		Active: true,
		State:  "active",
		PathDirs: []model.PodPathDir{
			{Path: "/usr/bin", Origin: "system", Exists: true, Count: 1},
		},
		MiseTools: []model.PodMiseTool{
			{Name: "docker-cli", Version: "27.5.1", Active: true, Binaries: []string{"docker"}},
		},
		Binaries: []model.PodBinary{
			{Name: "git", Path: "/usr/bin/git", Dir: "/usr/bin", Origin: "system"},
		},
	}
	sb.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/binaries", nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET binaries expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var res model.PodBinariesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode binaries: %v", err)
	}
	if !res.Active || res.State != "active" {
		t.Fatalf("unexpected active response: %+v", res)
	}
	if len(res.PathDirs) != 1 || len(res.MiseTools) != 1 || len(res.Binaries) != 1 {
		t.Fatalf("unexpected slices: %+v", res)
	}
	if res.MiseTools[0].Name != "docker-cli" || res.Binaries[0].Name != "git" {
		t.Fatalf("unexpected contents: %+v", res)
	}

	// 2. 200 passive response on a locked encrypted pod.
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+locked.ID+"/binaries", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("locked passive expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var lockedRes model.PodBinariesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &lockedRes); err != nil {
		t.Fatalf("decode locked binaries: %v", err)
	}
	if lockedRes.Active || lockedRes.State != "locked" || !lockedRes.Locked || !lockedRes.Encrypted {
		t.Fatalf("unexpected locked response: %+v", lockedRes)
	}

	// 3. 423 when ?wake=1 is requested on a locked encrypted pod.
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+locked.ID+"/binaries?wake=1", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked wake expected 423, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. 200 with lastBinariesWake == true when ?wake=1 on an unlocked pod.
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/binaries?wake=1", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("wake active expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	sb.mu.Lock()
	gotWake := sb.lastBinariesWake
	sb.mu.Unlock()
	if !gotWake {
		t.Fatal("expected lastBinariesWake == true after ?wake=1")
	}

	// 5. 404 on unknown pod.
	req = httptest.NewRequest(http.MethodGet, "/api/pods/does-not-exist/binaries", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown pod expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestTranscribeUpstreamFailureLogsAnd502(t *testing.T) {
	ft := &fakeTranscriber{enabled: true, err: fmt.Errorf("upstream boom")}
	logs := &fakeLogs{}
	srv := newTranscribeServer(ft, logs)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "clip.webm")
	_, _ = fw.Write([]byte("AUDIO"))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/transcribe", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream boom") {
		t.Fatalf("502 body missing error detail: %s", rec.Body.String())
	}
	entries := logs.List()
	if len(entries) != 1 || entries[0].Source != "stt" || entries[0].Level != "error" || !strings.Contains(entries[0].Details, "upstream boom") {
		t.Fatalf("unexpected log entries: %+v", entries)
	}
}

func TestDeleteLastBotSleepsPodVM(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "sleep-pod", DisplayName: "Sleep"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	b1, err := st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "b1", DisplayName: "B1"})
	if err != nil {
		t.Fatalf("CreateBot b1: %v", err)
	}
	b2, err := st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "b2", DisplayName: "B2"})
	if err != nil {
		t.Fatalf("CreateBot b2: %v", err)
	}

	sb := newFakeSandbox()
	fa := &fakeActor{st: st}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	archive := func(botID string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/bots/"+botID+"/archive", strings.NewReader(`{"archived":true}`))
		req.Header.Set("Content-Type", "application/json")
		authHdr(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("archive %s expected 200, got %d: %s", botID, rec.Code, rec.Body.String())
		}
	}
	archive(b1.ID)
	archive(b2.ID)

	// Deleting the first bot while b2 remains must NOT reset/sleep the Pod VM.
	req := httptest.NewRequest(http.MethodDelete, "/api/bots/"+b1.ID, nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE b1 expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	sb.mu.Lock()
	resetsAfterFirst := len(sb.resetPods)
	sb.mu.Unlock()
	if resetsAfterFirst != 0 {
		t.Fatalf("expected 0 Pod VM resets while another bot remains, got %d", resetsAfterFirst)
	}

	// Deleting the last remaining bot in the Pod MUST put the Pod VM to sleep.
	req = httptest.NewRequest(http.MethodDelete, "/api/bots/"+b2.ID, nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE b2 expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	sb.mu.Lock()
	gotResets := append([]string(nil), sb.resetPods...)
	sb.mu.Unlock()
	if len(gotResets) != 1 || gotResets[0] != pod.ID {
		t.Fatalf("expected ResetPodVM(%q) after deleting last bot, got %v", pod.ID, gotResets)
	}
}

func TestPodResourceLimitsAndContainerResetRoutes(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	sb := newFakeSandbox()
	cfg := config.Config{
		AuthMode:           "proxy",
		AuthUserHeader:     "X-Forwarded-User",
		DefaultIdleReapS:   120,
		DefaultPodCPUs:     1.5,
		DefaultPodMemoryMB: 2048,
		MaxPodCPUs:         8.0,
		MaxPodMemoryMB:     16384,
		MaxBotHops:         12,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// 1. POST /api/pods without explicit limits inherits Control Plane defaults.
	req := httptest.NewRequest(http.MethodPost, "/api/pods", strings.NewReader(`{"slug":"res-pod","display_name":"Res"}`))
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pod expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)
	if pod.CPULimit != 1.5 || pod.MemoryLimitMB != 2048 {
		t.Fatalf("expected default (1.5 CPUs, 2048 MB), got (%v, %d)", pod.CPULimit, pod.MemoryLimitMB)
	}

	// 2. PUT /api/pods/{id} updates limits and calls ApplyPodLimits on SandboxManager.
	req = httptest.NewRequest(http.MethodPut, "/api/pods/"+pod.ID, strings.NewReader(`{"display_name":"Res","cpu_limit":4,"memory_limit_mb":8192}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update pod expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)
	if pod.CPULimit != 4.0 || pod.MemoryLimitMB != 8192 {
		t.Fatalf("expected updated (4.0, 8192), got (%v, %d)", pod.CPULimit, pod.MemoryLimitMB)
	}
	sb.mu.Lock()
	applied := append([]model.Pod(nil), sb.appliedPods...)
	sb.mu.Unlock()
	if len(applied) != 1 || applied[0].CPULimit != 4.0 || applied[0].MemoryLimitMB != 8192 {
		t.Fatalf("expected ApplyPodLimits called with (4.0, 8192), got %+v", applied)
	}

	// The same limits again: the container can have others.
	req = httptest.NewRequest(http.MethodPut, "/api/pods/"+pod.ID, strings.NewReader(`{"display_name":"Res","cpu_limit":4,"memory_limit_mb":8192}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	sb.mu.Lock()
	applied = append([]model.Pod(nil), sb.appliedPods...)
	sb.mu.Unlock()
	if rec.Code != http.StatusOK || len(applied) != 2 || applied[1].CPULimit != 4.0 || applied[1].MemoryLimitMB != 8192 {
		t.Fatalf("saved again: %d, applied %+v; want (4.0, 8192) once more", rec.Code, applied)
	}

	// 3. PUT /api/pods/{id} with explicit 0 clears limits back to unlimited.
	req = httptest.NewRequest(http.MethodPut, "/api/pods/"+pod.ID, strings.NewReader(`{"display_name":"Res","cpu_limit":0,"memory_limit_mb":0}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear limits expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)
	if pod.CPULimit != 0 || pod.MemoryLimitMB != 0 {
		t.Fatalf("expected cleared (0, 0), got (%v, %d)", pod.CPULimit, pod.MemoryLimitMB)
	}

	// 4. Exceeding MaxPodCPUs or invalid tiny memory_limit_mb (< 16 MB) returns 400.
	req = httptest.NewRequest(http.MethodPut, "/api/pods/"+pod.ID, strings.NewReader(`{"cpu_limit":16}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("exceeding MaxPodCPUs expected 400, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPut, "/api/pods/"+pod.ID, strings.NewReader(`{"memory_limit_mb":4}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("memory_limit_mb < 16 expected 400, got %d", rec.Code)
	}

	// 5. POST /api/pods/{id}/container/reset alias resets the Pod container.
	req = httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/container/reset", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /container/reset expected 200, got %d", rec.Code)
	}
	sb.mu.Lock()
	resetCount := len(sb.resetPods)
	sb.mu.Unlock()
	if resetCount != 1 {
		t.Fatalf("expected 1 container reset, got %d", resetCount)
	}
}

func testCBORUint(major byte, n uint64) []byte {
	if n < 24 {
		return []byte{(major << 5) | byte(n)}
	}
	return []byte{(major << 5) | 24, byte(n)}
}

func testBuildEd25519Attestation(rpID, chalB64, origin string, credID []byte) (ed25519.PrivateKey, model.WebAuthnRegistrationPayload) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var cose bytes.Buffer
	cose.Write(testCBORUint(5, 4))
	cose.Write(testCBORUint(0, 1))
	cose.Write(testCBORUint(0, 1))
	cose.Write(testCBORUint(0, 3))
	cose.Write(testCBORUint(1, 7)) // -8 EdDSA
	cose.Write(testCBORUint(1, 0)) // -1
	cose.Write(testCBORUint(0, 6)) // Ed25519
	cose.Write(testCBORUint(1, 1)) // -2
	cose.Write(append(testCBORUint(2, uint64(len(pub))), pub...))

	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x01 | 0x40) // UP + AT
	_ = binary.Write(&authData, binary.BigEndian, uint32(1))
	authData.Write(make([]byte, 16))
	_ = binary.Write(&authData, binary.BigEndian, uint16(len(credID)))
	authData.Write(credID)
	authData.Write(cose.Bytes())

	var att bytes.Buffer
	att.Write(testCBORUint(5, 2))
	att.Write(append(testCBORUint(3, 3), []byte("fmt")...))
	att.Write(append(testCBORUint(3, 4), []byte("none")...))
	att.Write(append(testCBORUint(3, 8), []byte("authData")...))
	att.Write(append(testCBORUint(2, uint64(authData.Len())), authData.Bytes()...))

	cd, _ := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": chalB64,
		"origin":    origin,
	})
	idB64 := base64.RawURLEncoding.EncodeToString(credID)
	return priv, model.WebAuthnRegistrationPayload{
		ID:                idB64,
		RawID:             idB64,
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(cd),
		AttestationObject: base64.RawURLEncoding.EncodeToString(att.Bytes()),
		Transports:        []string{"usb"},
	}
}

func testBuildEd25519Assertion(rpID, chalB64, origin string, credID []byte, priv ed25519.PrivateKey, signCount uint32) model.WebAuthnAssertionPayload {
	return testBuildEd25519AssertionFlags(rpID, chalB64, origin, credID, priv, 0x01, signCount)
}

func testBuildEd25519AssertionFlags(rpID, chalB64, origin string, credID []byte, priv ed25519.PrivateKey, flags byte, signCount uint32) model.WebAuthnAssertionPayload {
	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(flags)
	_ = binary.Write(&authData, binary.BigEndian, signCount)

	cd, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": chalB64,
		"origin":    origin,
	})
	cdHash := sha256.Sum256(cd)
	signed := append(append([]byte(nil), authData.Bytes()...), cdHash[:]...)
	sig := ed25519.Sign(priv, signed)
	idB64 := base64.RawURLEncoding.EncodeToString(credID)
	return model.WebAuthnAssertionPayload{
		ID:                idB64,
		RawID:             idB64,
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(cd),
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(authData.Bytes()),
		Signature:         base64.RawURLEncoding.EncodeToString(sig),
	}
}

// testBuildP256Attestation builds a synthetic WebAuthn ECDSA P-256 (ES256)
// registration ceremony for a FIDO2 hardware key, returning the private key and
// the registration payload.
func testBuildP256Attestation(rpID, chalB64, origin string, credID []byte) (*ecdsa.PrivateKey, model.WebAuthnRegistrationPayload) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	x := make([]byte, 32)
	y := make([]byte, 32)
	priv.PublicKey.X.FillBytes(x)
	priv.PublicKey.Y.FillBytes(y)

	// COSE_Key map {1:2 (EC2), 3:-7 (ES256), -1:1 (P-256), -2:x, -3:y}
	var cose bytes.Buffer
	cose.Write(testCBORUint(5, 5))
	cose.Write(testCBORUint(0, 1))
	cose.Write(testCBORUint(0, 2))
	cose.Write(testCBORUint(0, 3))
	cose.Write(testCBORUint(1, 6)) // -7 ES256
	cose.Write(testCBORUint(1, 0)) // -1
	cose.Write(testCBORUint(0, 1)) // crv P-256
	cose.Write(testCBORUint(1, 1)) // -2
	cose.Write(append(testCBORUint(2, 32), x...))
	cose.Write(testCBORUint(1, 2)) // -3
	cose.Write(append(testCBORUint(2, 32), y...))

	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x01 | 0x40) // UP + AT
	_ = binary.Write(&authData, binary.BigEndian, uint32(1))
	authData.Write(make([]byte, 16))
	_ = binary.Write(&authData, binary.BigEndian, uint16(len(credID)))
	authData.Write(credID)
	authData.Write(cose.Bytes())

	var att bytes.Buffer
	att.Write(testCBORUint(5, 2))
	att.Write(append(testCBORUint(3, 3), []byte("fmt")...))
	att.Write(append(testCBORUint(3, 4), []byte("none")...))
	att.Write(append(testCBORUint(3, 8), []byte("authData")...))
	att.Write(append(testCBORUint(2, uint64(authData.Len())), authData.Bytes()...))

	cd, _ := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": chalB64,
		"origin":    origin,
	})
	idB64 := base64.RawURLEncoding.EncodeToString(credID)
	return priv, model.WebAuthnRegistrationPayload{
		ID:                idB64,
		RawID:             idB64,
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(cd),
		AttestationObject: base64.RawURLEncoding.EncodeToString(att.Bytes()),
		Transports:        []string{"usb"},
	}
}

// testBuildP256Assertion builds a synthetic WebAuthn ECDSA P-256 (ES256)
// assertion for a FIDO2 hardware key.
func testBuildP256Assertion(rpID, chalB64, origin string, credID []byte, priv *ecdsa.PrivateKey, signCount uint32) model.WebAuthnAssertionPayload {
	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x01) // UP
	_ = binary.Write(&authData, binary.BigEndian, signCount)

	cd, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": chalB64,
		"origin":    origin,
	})
	cdHash := sha256.Sum256(cd)
	signed := append(append([]byte(nil), authData.Bytes()...), cdHash[:]...)
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	if err != nil {
		panic(err)
	}
	idB64 := base64.RawURLEncoding.EncodeToString(credID)
	return model.WebAuthnAssertionPayload{
		ID:                idB64,
		RawID:             idB64,
		Type:              "public-key",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(cd),
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(authData.Bytes()),
		Signature:         base64.RawURLEncoding.EncodeToString(sig),
	}
}

func TestZeroKnowledgeVaultWebAuthnPRFAndEncryptedPodUnlock(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Auth-Request-Email",
		SandboxImage:     "ratchet-sandbox:latest",
		DefaultIdleReapS: 120,
		DefaultAutoLockS: 43200,
		WebAuthnRPID:     "ratchet.d.rymcg.tech",
		WebAuthnOrigin:   "https://ratchet.d.rymcg.tech",
		DataDir:          filepath.Join(tmp, "data"),
	}
	sb := &fakeSandbox{}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("X-Auth-Request-Email", "ryan@rymcg.tech")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Creating an encrypted Pod before Vault initialization must return 400.
	rec := doJSON(http.MethodPost, "/api/pods", map[string]any{"slug": "secret", "encrypted": true})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 before vault setup, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Enroll YubiKey #1 using the 2-touch PRF flow (simulating YubiKey 5.4 firmware).
	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey 5C"})
	if rec.Code != http.StatusOK {
		t.Fatalf("register/begin: %d %s", rec.Code, rec.Body.String())
	}
	var regBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &regBegin)
	pkMap := regBegin.PublicKey.(map[string]any)
	chalReg := pkMap["challenge"].(string)

	cred1ID := []byte("yk5-primary-cred")
	priv1, regPayload := testBuildEd25519Attestation(cfg.WebAuthnRPID, chalReg, cfg.WebAuthnOrigin, cred1ID)

	// Send finish WITHOUT prf_output -> server issues 2nd-touch activation challenge.
	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{
		ChallengeID: regBegin.ChallengeID,
		Name:        "YubiKey 5C",
		Credential:  regPayload,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("register/finish (2-touch step 1): %d %s", rec.Code, rec.Body.String())
	}
	var finStep1 model.WebAuthnFinishRegisterResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &finStep1)
	if !finStep1.ActivationRequired || finStep1.PendingID == "" {
		t.Fatalf("expected ActivationRequired=true, got %+v", finStep1)
	}

	actMap := finStep1.PublicKey.(map[string]any)
	actChal := actMap["challenge"].(string)
	prf1Raw := sha256.Sum256([]byte("hw-hmac-secret-yk1:" + finStep1.PRFSalt))
	prf1B64 := base64.RawURLEncoding.EncodeToString(prf1Raw[:])
	actAssert := testBuildEd25519Assertion(cfg.WebAuthnRPID, actChal, cfg.WebAuthnOrigin, cred1ID, priv1, 2)

	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/activate", model.WebAuthnActivateRegisterRequest{
		PendingID:   finStep1.PendingID,
		ChallengeID: finStep1.ChallengeID,
		PRFOutput:   prf1B64,
		Credential:  actAssert,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register/activate: %d %s", rec.Code, rec.Body.String())
	}
	var finDone model.WebAuthnFinishRegisterResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &finDone)
	if finDone.Credential == nil || !strings.HasPrefix(finDone.RecoveryKey, "RATCHET-RK-") {
		t.Fatalf("expected enrolled credential + RATCHET-RK recovery key, got %+v", finDone)
	}
	recoveryKey := finDone.RecoveryKey

	// 3. Create encrypted Pod -> starts unlocked (12h default auto_lock_seconds).
	rec = doJSON(http.MethodPost, "/api/pods", map[string]any{"slug": "secret", "encrypted": true})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create encrypted pod: %d %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)
	if !pod.Encrypted || pod.AutoLockSeconds != 43200 || pod.Locked {
		t.Fatalf("unexpected created encrypted pod: %+v", pod)
	}

	// 4. Deleting the last hardware key while an encrypted Pod exists must be rejected.
	rec = doJSON(http.MethodPost, "/api/security/step-up", model.StepUpVerifyRequest{
		Method:      "recovery",
		RecoveryKey: recoveryKey,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("step-up: %d %s", rec.Code, rec.Body.String())
	}
	var stepUp model.StepUpVerifyResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &stepUp)

	rec = doJSON(http.MethodDelete, "/api/security/webauthn/"+finDone.Credential.ID, model.DeleteFactorRequest{
		StepUpToken: stepUp.StepUpToken,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting last key with encrypted pod, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Lock the Pod -> wipes DEK from RAM and marks VMStatus locked.
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/lock", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("lock pod: %d %s", rec.Code, rec.Body.String())
	}
	var lockSt model.PodVMStatus
	_ = json.Unmarshal(rec.Body.Bytes(), &lockSt)
	if !lockSt.Locked || lockSt.State != "locked" {
		t.Fatalf("expected locked status, got %+v", lockSt)
	}

	// 6. Unlock the Pod via WebAuthn PRF hardware key touch!
	rec = doJSON(http.MethodPost, "/api/security/webauthn/authenticate/begin", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticate/begin: %d %s", rec.Code, rec.Body.String())
	}
	var authBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &authBegin)
	authChal := authBegin.PublicKey.(map[string]any)["challenge"].(string)
	unlockAssert := testBuildEd25519Assertion(cfg.WebAuthnRPID, authChal, cfg.WebAuthnOrigin, cred1ID, priv1, 3)

	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/unlock", model.UnlockPodRequest{
		Method:      "webauthn",
		ChallengeID: authBegin.ChallengeID,
		Credential:  &unlockAssert,
		PRFOutput:   prf1B64,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("unlock via WebAuthn PRF: %d %s", rec.Code, rec.Body.String())
	}
	var unlockResp model.UnlockPodResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &unlockResp)
	if !unlockResp.Unlocked || unlockResp.VMStatus.Locked {
		t.Fatalf("expected unlocked pod via PRF, got %+v", unlockResp)
	}

	// 7. Lock again, then unlock via Offline Recovery Key!
	_ = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/lock", nil)
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/unlock", model.UnlockPodRequest{
		Method:      "recovery",
		RecoveryKey: recoveryKey,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("unlock via recovery key: %d %s", rec.Code, rec.Body.String())
	}

	// 8. Deleting an encrypted Pod (even while unlocked in RAM!) must require fresh key re-auth.
	rec = doJSON(http.MethodDelete, "/api/pods/"+pod.ID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 deleting encrypted pod without key re-auth, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(http.MethodDelete, "/api/pods/"+pod.ID, model.DeletePodRequest{
		Method:      "recovery",
		RecoveryKey: "RATCHET-RK-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 deleting encrypted pod with wrong key, got %d: %s", rec.Code, rec.Body.String())
	}

	// Fresh WebAuthn hardware key touch authorizes deletion (204 No Content).
	rec = doJSON(http.MethodPost, "/api/security/webauthn/authenticate/begin", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &authBegin)
	delChal := authBegin.PublicKey.(map[string]any)["challenge"].(string)
	delAssert := testBuildEd25519Assertion(cfg.WebAuthnRPID, delChal, cfg.WebAuthnOrigin, cred1ID, priv1, 4)
	rec = doJSON(http.MethodDelete, "/api/pods/"+pod.ID, model.DeletePodRequest{
		Method:      "webauthn",
		ChallengeID: authBegin.ChallengeID,
		Credential:  &delAssert,
		PRFOutput:   prf1B64,
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting encrypted pod with WebAuthn touch, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec = doJSON(http.MethodGet, "/api/pods/"+pod.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after encrypted pod deletion, got %d", rec.Code)
	}

	// 9. Once 0 encrypted Pods remain, removing the last hardware key succeeds AND
	// automatically resets vault_config so a fresh hardware key + recovery key can
	// be registered without needing the old Offline Recovery Key!
	rec = doJSON(http.MethodDelete, "/api/security/webauthn/"+finDone.Credential.ID, model.DeleteFactorRequest{
		StepUpToken: stepUp.StepUpToken,
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting last key after encrypted pods deleted, got %d: %s", rec.Code, rec.Body.String())
	}

	// Also verify self-healing if an orphaned vault_config row existed with 0 keys & 0 encrypted Pods.
	_ = st.SaveVaultConfig(t.Context(), model.VaultConfig{
		User:               "ryan@rymcg.tech",
		PublicKeyB64:       "orphaned-pub",
		PRFSaltB64:         "orphaned-salt",
		RecoverySaltB64:    "orphaned-rsalt",
		RecoveryWrappedKey: "orphaned-rwrap",
	})
	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "Fresh YubiKey"})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected orphaned empty vault_config to auto-reset on register/begin, got %d: %s", rec.Code, rec.Body.String())
	}
	var freshBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &freshBegin)
	freshChal := freshBegin.PublicKey.(map[string]any)["challenge"].(string)
	cred2ID := []byte("yk5-fresh-cred")
	_, freshRegPayload := testBuildEd25519Attestation(cfg.WebAuthnRPID, freshChal, cfg.WebAuthnOrigin, cred2ID)
	freshPRFRaw := sha256.Sum256([]byte("hw-fresh:" + freshBegin.PRFSalt))
	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{
		ChallengeID: freshBegin.ChallengeID,
		Name:        "Fresh YubiKey",
		PRFOutput:   base64.RawURLEncoding.EncodeToString(freshPRFRaw[:]),
		Credential:  freshRegPayload,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 re-enrolling fresh YubiKey without recovery key, got %d: %s", rec.Code, rec.Body.String())
	}
	var freshDone model.WebAuthnFinishRegisterResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &freshDone)
	if !strings.HasPrefix(freshDone.RecoveryKey, "RATCHET-RK-") || freshDone.RecoveryKey == recoveryKey {
		t.Fatalf("expected brand-new RATCHET-RK recovery key after empty-vault reset, got %q", freshDone.RecoveryKey)
	}
}

func TestWebAuthnPreferredCTAP2AndU2FRejection(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Auth-Request-Email",
		SandboxImage:     "ratchet-sandbox:latest",
		DefaultIdleReapS: 120,
		DefaultAutoLockS: 43200,
		WebAuthnRPID:     "ratchet.d.rymcg.tech",
		WebAuthnOrigin:   "https://ratchet.d.rymcg.tech",
		DataDir:          filepath.Join(tmp, "data"),
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         &fakeSandbox{},
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("X-Auth-Request-Email", "ryan@rymcg.tech")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Default register/begin uses userVerification="preferred" so dual-protocol
	// keys like YubiKey 5 negotiate CTAP2/FIDO2 (`hmac-secret`) in Firefox instead
	// of downgrading to legacy CTAP1/U2F.
	rec := doJSON(http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey 5"})
	var regBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &regBegin)
	regOpts := regBegin.PublicKey.(map[string]any)
	authSel := regOpts["authenticatorSelection"].(map[string]any)
	if authSel["userVerification"] != "preferred" {
		t.Fatalf("expected default registration userVerification=preferred, got %v", authSel["userVerification"])
	}

	// 2. If a U2F-only key (e.g. YubiKey 4 / NEO) responds with fmt="fido-u2f",
	// register/finish immediately rejects it on touch #1 with an actionable U2F error.
	credID := []byte("yubikey-4-u2f-only")
	_, u2fPayload := testBuildEd25519Attestation(cfg.WebAuthnRPID, regOpts["challenge"].(string), cfg.WebAuthnOrigin, credID)
	rawAtt, _ := vault.DecodeBase64Loose(u2fPayload.AttestationObject)
	u2fAtt := bytes.Replace(rawAtt, append(testCBORUint(3, 4), []byte("none")...), append(testCBORUint(3, 8), []byte("fido-u2f")...), 1)
	u2fPayload.AttestationObject = base64.RawURLEncoding.EncodeToString(u2fAtt)

	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{
		ChallengeID: regBegin.ChallengeID,
		Name:        "YubiKey 4",
		Credential:  u2fPayload,
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "fido-u2f") {
		t.Fatalf("expected 400 fido-u2f rejection, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Enrolling a FIDO2 key under default "preferred" also asserts with "preferred".
	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey 5C"})
	_ = json.Unmarshal(rec.Body.Bytes(), &regBegin)
	regOpts = regBegin.PublicKey.(map[string]any)
	yk5ID := []byte("yk5-ctap2-cred")
	priv, regPayload := testBuildEd25519Attestation(cfg.WebAuthnRPID, regOpts["challenge"].(string), cfg.WebAuthnOrigin, yk5ID)
	prfRaw := sha256.Sum256([]byte("ctap2-prf:" + regBegin.PRFSalt))
	prfB64 := base64.RawURLEncoding.EncodeToString(prfRaw[:])

	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{
		ChallengeID: regBegin.ChallengeID,
		Name:        "YubiKey 5C",
		PRFOutput:   prfB64,
		Credential:  regPayload,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register/finish YubiKey 5C: %d %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(http.MethodPost, "/api/pods", map[string]any{"slug": "vaulted", "encrypted": true})
	var pod model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)
	_ = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/lock", nil)

	rec = doJSON(http.MethodPost, "/api/security/webauthn/authenticate/begin", nil)
	var authBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &authBegin)
	authMap := authBegin.PublicKey.(map[string]any)
	if authMap["userVerification"] != "preferred" {
		t.Fatalf("expected assertion userVerification=preferred, got %v", authMap["userVerification"])
	}
	assertPayload := testBuildEd25519AssertionFlags(cfg.WebAuthnRPID, authMap["challenge"].(string), cfg.WebAuthnOrigin, yk5ID, priv, 0x01|0x04, 2)
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/unlock", model.UnlockPodRequest{
		Method:      "webauthn",
		ChallengeID: authBegin.ChallengeID,
		Credential:  &assertPayload,
		PRFOutput:   prfB64,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("unlock pod: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCreatePodOptionalSlugAutoDerivesAndDefaults(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Forwarded-User",
		SandboxImage:     "ratchet-sandbox:latest",
		DefaultIdleReapS: 120,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         &fakeSandbox{},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	postPod := func(body string) model.Pod {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/pods", strings.NewReader(body))
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST /api/pods (%s): expected 201, got %d: %s", body, rec.Code, rec.Body.String())
		}
		var p model.Pod
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("decode pod: %v", err)
		}
		return p
	}

	// 1. Completely blank slug & display_name -> defaults to pod-1 / "Pod 1", then pod-2 / "Pod 2".
	p1 := postPod(`{}`)
	if p1.Slug != "pod-1" || p1.DisplayName != "Pod 1" {
		t.Fatalf("expected pod-1 / Pod 1, got slug=%q display=%q", p1.Slug, p1.DisplayName)
	}
	p2 := postPod(`{}`)
	if p2.Slug != "pod-2" || p2.DisplayName != "Pod 2" {
		t.Fatalf("expected pod-2 / Pod 2, got slug=%q display=%q", p2.Slug, p2.DisplayName)
	}

	// 2. Display name without slug -> slugifies and auto-deduplicates on collision.
	p3 := postPod(`{"display_name":"My Infra Lab!"}`)
	if p3.Slug != "my-infra-lab" || p3.DisplayName != "My Infra Lab!" {
		t.Fatalf("expected slug=my-infra-lab, got %q", p3.Slug)
	}
	p4 := postPod(`{"display_name":"My Infra Lab!"}`)
	if p4.Slug != "my-infra-lab-2" {
		t.Fatalf("expected deduplicated slug=my-infra-lab-2, got %q", p4.Slug)
	}
}

// seedVaultConfig generates a fresh zero-knowledge Vault keypair and persists its
// public half so encrypted Pods can be created in tests without a hardware key.
func seedVaultConfig(t *testing.T, st *store.SQLiteStore, user string) {
	t.Helper()
	_, pubB64, err := vault.GenerateVaultKeypair()
	if err != nil {
		t.Fatalf("GenerateVaultKeypair: %v", err)
	}
	salt, err := vault.GeneratePRFSalt()
	if err != nil {
		t.Fatalf("GeneratePRFSalt: %v", err)
	}
	if err := st.SaveVaultConfig(context.Background(), model.VaultConfig{
		User: user, PublicKeyB64: pubB64, PRFSaltB64: salt,
	}); err != nil {
		t.Fatalf("SaveVaultConfig: %v", err)
	}
}

func TestCreatePodAutoCreatesDefaultBot(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DefaultContextTokens: 32768,
		SandboxImage:         "ratchet-sandbox:latest",
		DefaultIdleReapS:     120,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         newFakeSandbox(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// Auto-derived slug from display name.
	req := httptest.NewRequest(http.MethodPost, "/api/pods", strings.NewReader(`{"display_name":"Research Lab"}`))
	authHdr(req)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/pods expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	if err := json.Unmarshal(rec.Body.Bytes(), &pod); err != nil {
		t.Fatalf("decode pod: %v", err)
	}
	if pod.Slug != "research-lab" || pod.DisplayName != "Research Lab" {
		t.Fatalf("expected research-lab / Research Lab, got %q / %q", pod.Slug, pod.DisplayName)
	}

	// GET /api/pods/{id}/bots -> exactly one default bot named after the pod.
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/bots", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET bots expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var bots []model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &bots); err != nil {
		t.Fatalf("decode bots: %v", err)
	}
	if len(bots) != 1 {
		t.Fatalf("expected 1 default bot, got %d: %+v", len(bots), bots)
	}
	b := bots[0]
	if b.Name != pod.Slug || b.DisplayName != pod.DisplayName {
		t.Fatalf("default bot name/display mismatch: %+v", b)
	}
	if b.Model != "" || b.LLMModelID != "" || b.ContextWindow != 0 ||
		b.DefaultCwd != "/workspace" || b.State != model.BotStateSleeping {
		t.Fatalf("default bot fields mismatch: %+v", b)
	}

	// GET /api/pods also surfaces the default bot.
	req = httptest.NewRequest(http.MethodGet, "/api/pods", nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET pods expected 200, got %d", rec.Code)
	}
	var pods []model.PodWithDetails
	if err := json.Unmarshal(rec.Body.Bytes(), &pods); err != nil {
		t.Fatalf("decode pods: %v", err)
	}
	if len(pods) != 1 || len(pods[0].Bots) != 1 || pods[0].Bots[0].Name != pod.Slug {
		t.Fatalf("GET /api/pods expected 1 pod with 1 default bot, got %+v", pods)
	}
}

func TestCreatePodAutoCreatesDefaultBotEncrypted(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	user := "ryan@rymcg.tech"
	seedVaultConfig(t, st, user)

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DefaultContextTokens: 32768,
		SandboxImage:         "ratchet-sandbox:latest",
		DefaultIdleReapS:     120,
		DefaultAutoLockS:     43200,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         newFakeSandbox(),
		Vault:           vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})

	req := httptest.NewRequest(http.MethodPost, "/api/pods", strings.NewReader(`{"slug":"secret","encrypted":true}`))
	req.Header.Set("X-Forwarded-User", user)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/pods encrypted expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	if err := json.Unmarshal(rec.Body.Bytes(), &pod); err != nil {
		t.Fatalf("decode pod: %v", err)
	}
	if !pod.Encrypted {
		t.Fatalf("expected encrypted pod, got %+v", pod)
	}

	bots, err := st.ListBotsByPod(context.Background(), pod.ID)
	if err != nil {
		t.Fatalf("ListBotsByPod: %v", err)
	}
	if len(bots) != 1 || bots[0].Name != "secret" || bots[0].DisplayName != "secret" {
		t.Fatalf("expected 1 default bot 'secret', got %+v", bots)
	}
}

func TestUpdateBotRenameMigratesSkillsAndWorkspace(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	pod, err := st.CreatePod(ctx, model.Pod{Slug: "rename-pod", DisplayName: "Rename"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "old-name", DisplayName: "Old", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	if _, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "other", DisplayName: "Other", State: model.BotStateSleeping}); err != nil {
		t.Fatalf("CreateBot other: %v", err)
	}
	// Seed a cached skill under the old bot workspace path.
	if err := st.SaveCachedPodSkills(ctx, pod.ID, "old-name", []model.SkillMeta{
		{Name: "alpha", Scope: "bot", SandboxPath: "/workspace/bots/old-name/skills/alpha/SKILL.md"},
		{Name: "beta", Scope: "pod", SandboxPath: "/workspace/skills/beta/SKILL.md"},
	}); err != nil {
		t.Fatalf("SaveCachedPodSkills: %v", err)
	}

	sb := newFakeSandbox()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// Duplicate name within the same pod is rejected.
	req := httptest.NewRequest(http.MethodPut, "/api/bots/"+bot.ID, strings.NewReader(`{"name":"other"}`))
	authHdr(req)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate rename expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// Valid rename updates Name/DisplayName, migrates skills, and renames the workspace.
	req = httptest.NewRequest(http.MethodPut, "/api/bots/"+bot.ID, strings.NewReader(`{"name":"new-name","display_name":"New Name"}`))
	authHdr(req)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var updated model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated bot: %v", err)
	}
	if updated.Name != "new-name" || updated.DisplayName != "New Name" {
		t.Fatalf("unexpected updated bot: %+v", updated)
	}

	migrated, err := st.GetCachedPodSkills(ctx, pod.ID, "new-name")
	if err != nil {
		t.Fatalf("GetCachedPodSkills(new): %v", err)
	}
	var alphaPath, betaPath string
	for _, sk := range migrated {
		switch sk.Name {
		case "alpha":
			alphaPath = sk.SandboxPath
		case "beta":
			betaPath = sk.SandboxPath
		}
	}
	if alphaPath != "/workspace/bots/new-name/skills/alpha/SKILL.md" {
		t.Fatalf("alpha path not migrated: %q", alphaPath)
	}
	if betaPath != "/workspace/skills/beta/SKILL.md" {
		t.Fatalf("pod-scoped beta path unexpectedly changed: %q", betaPath)
	}
	if stale, err := st.GetCachedPodSkills(ctx, pod.ID, "old-name"); err != nil || len(stale) != 0 {
		t.Fatalf("expected stale old-name cache removed, got %+v (err=%v)", stale, err)
	}

	sb.mu.Lock()
	renames := append([]renameReq(nil), sb.renames...)
	sb.mu.Unlock()
	if len(renames) != 1 || renames[0].oldName != "old-name" || renames[0].newName != "new-name" || renames[0].pod.ID != pod.ID {
		t.Fatalf("expected RenameBotWorkspace(pod, old-name, new-name), got %+v", renames)
	}
}

func TestWebhooksRejectedOnEncryptedPods(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	user := "ryan@rymcg.tech"
	seedVaultConfig(t, st, user)

	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Forwarded-User",
		SandboxImage:     "ratchet-sandbox:latest",
		DefaultIdleReapS: 120,
		DefaultAutoLockS: 43200,
	}
	fa := &fakeActor{st: st}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         newFakeSandbox(),
		Actor:           fa,
		Vault:           vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})

	// Create the encrypted pod via the handler (also auto-creates a default bot).
	req := httptest.NewRequest(http.MethodPost, "/api/pods", strings.NewReader(`{"slug":"secret","encrypted":true}`))
	req.Header.Set("X-Forwarded-User", user)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create encrypted pod: %d %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)
	defaultBot, err := st.GetBotByPodAndName(ctx, pod.ID, "secret")
	if err != nil {
		t.Fatalf("default bot: %v", err)
	}

	// 1. Creating a webhook on an encrypted pod is forbidden.
	req = httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/webhooks", strings.NewReader(
		`{"slug":"gh-secret","target_bot_id":"`+defaultBot.ID+`","secret_mode":"bearer","enabled":true}`))
	req.Header.Set("X-Forwarded-User", user)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create webhook on encrypted pod expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Seed a webhook row directly so we can verify update/ingress are also blocked.
	sealWithTestKey(t, st)
	wh, err := st.CreateWebhook(ctx, model.Webhook{
		Slug: "gh-secret", PodID: pod.ID, TargetBotID: defaultBot.ID,
		SecretMode: "bearer", SecretValue: "a-secret-for-tests", Enabled: true,
	})
	if err != nil {
		t.Fatalf("seed webhook: %v", err)
	}

	// 2. Updating a webhook on an encrypted pod is forbidden.
	req = httptest.NewRequest(http.MethodPut, "/api/webhooks/"+wh.ID, strings.NewReader(`{"enabled":false}`))
	req.Header.Set("X-Forwarded-User", user)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("update webhook on encrypted pod expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Ingress on a webhook of an encrypted pod is forbidden (and never enqueues).
	req = httptest.NewRequest(http.MethodPost, "/api/webhooks/gh-secret", strings.NewReader(`{"payload":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("webhook ingress on encrypted pod expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if fa.lastWebhook != "" {
		t.Fatalf("expected no webhook trigger (no mailbox enqueue), got %q", fa.lastWebhook)
	}
}

func TestWorkspaceListEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: tmp, MaxBotHops: 12}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHeader := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "ws-pod", DisplayName: "WS"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	sb.bytes["/workspace/report.md"] = []byte("# Hi\n")
	sb.bytes["/workspace/main.go"] = []byte("package main\n")
	sb.bytes["/workspace/.hidden"] = []byte("secret\n")
	sb.dirs["/workspace/docs"] = true
	sb.dirs["/workspace/src"] = true
	sb.bytes["/workspace/src/app.go"] = []byte("package src\n")

	get := func(url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		authHeader(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	rec := get("/api/pods/" + pod.ID + "/workspace/list?path=/workspace")
	if rec.Code != http.StatusOK {
		t.Fatalf("list expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var list model.WorkspaceListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if list.Path != "/workspace" {
		t.Fatalf("list path = %q, want /workspace", list.Path)
	}
	names := make([]string, len(list.Entries))
	for i, e := range list.Entries {
		names[i] = e.Name
	}
	want := []string{"docs", "src", ".hidden", "main.go", "report.md"}
	if len(names) != len(want) {
		t.Fatalf("list order = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("list order = %v, want %v", names, want)
		}
	}
	if !list.Entries[0].IsDir || !list.Entries[1].IsDir {
		t.Fatalf("expected directories first: %+v", list.Entries)
	}
	if !list.Entries[0].Empty || list.Entries[1].Empty {
		t.Fatalf("expected docs Empty=true and src Empty=false, got docs=%v src=%v", list.Entries[0].Empty, list.Entries[1].Empty)
	}
	if list.Entries[2].Name != ".hidden" || list.Entries[2].IsDir {
		t.Fatalf("expected .hidden file after dirs: %+v", list.Entries[2])
	}

	// Outside /workspace (and traversal) -> 400.
	if rec := get("/api/pods/" + pod.ID + "/workspace/list?path=/etc/passwd"); rec.Code != http.StatusBadRequest {
		t.Fatalf("outside path expected 400, got %d", rec.Code)
	}
	if rec := get("/api/pods/" + pod.ID + "/workspace/list?path=/workspace/../etc"); rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal expected 400, got %d", rec.Code)
	}

	// Missing directory -> 404.
	if rec := get("/api/pods/" + pod.ID + "/workspace/list?path=/workspace/nope"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing dir expected 404, got %d", rec.Code)
	}

	// Locked (encrypted) pod -> 423.
	sb.listWorkspaceErr = model.ErrPodLocked
	if rec := get("/api/pods/" + pod.ID + "/workspace/list?path=/workspace"); rec.Code != http.StatusLocked {
		t.Fatalf("locked expected 423, got %d", rec.Code)
	}
	sb.listWorkspaceErr = nil
}

func TestWorkspaceViewEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: tmp, MaxBotHops: 12}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHeader := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "ws-view-pod", DisplayName: "WSView"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	sb.bytes["/workspace/report.md"] = []byte("# Hello\n")
	sb.bytes["/workspace/main.go"] = []byte("package main\n")
	sb.bytes["/workspace/image.png"] = []byte{0x89, 'P', 'N', 'G', 0x00, 0x00, 0x00, 0x0d}
	sb.bytes["/workspace/data.bin"] = []byte{0x00, 0x01, 0x02, 0x03}
	sb.bytes["/workspace/big.txt"] = []byte(strings.Repeat("a", (1<<20)+100))
	sb.dirs["/workspace/docs"] = true

	get := func(url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		authHeader(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	view := func(path string) (int, model.WorkspaceFileViewResponse) {
		rec := get("/api/pods/" + pod.ID + "/workspace/view?path=" + path)
		var resp model.WorkspaceFileViewResponse
		if rec.Code == http.StatusOK {
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		}
		return rec.Code, resp
	}

	// Markdown.
	code, resp := view("/workspace/report.md")
	if code != http.StatusOK || resp.Kind != "markdown" || resp.MIME != "text/markdown; charset=utf-8" || resp.Content != "# Hello\n" {
		t.Fatalf("markdown view = %d %+v", code, resp)
	}

	// Code/text.
	code, resp = view("/workspace/main.go")
	if code != http.StatusOK || resp.Kind != "text" || resp.MIME != "text/plain; charset=utf-8" || resp.Content != "package main\n" {
		t.Fatalf("text view = %d %+v", code, resp)
	}

	// PNG image with raw_url.
	code, resp = view("/workspace/image.png")
	if code != http.StatusOK || resp.Kind != "image" || resp.MIME != "image/png" || resp.Content != "" {
		t.Fatalf("image view = %d %+v", code, resp)
	}
	if !strings.HasPrefix(resp.RawURL, "/api/pods/"+pod.ID+"/files?path=") {
		t.Fatalf("image raw_url = %q", resp.RawURL)
	}

	// Binary with NUL bytes.
	code, resp = view("/workspace/data.bin")
	if code != http.StatusOK || resp.Kind != "binary" || resp.MIME != "application/octet-stream" || resp.Content != "" {
		t.Fatalf("binary view = %d %+v", code, resp)
	}

	// >1 MiB text truncation, UTF-8 intact.
	code, resp = view("/workspace/big.txt")
	if code != http.StatusOK || resp.Kind != "text" || !resp.Truncated || len(resp.Content) != 1<<20 {
		t.Fatalf("truncated text view = %d kind=%s truncated=%v len=%d", code, resp.Kind, resp.Truncated, len(resp.Content))
	}

	// Directory -> 400.
	if code, _ := view("/workspace/docs"); code != http.StatusBadRequest {
		t.Fatalf("directory view expected 400, got %d", code)
	}

	// Root -> 400 (view only accepts paths under /workspace).
	if code, _ := view("/workspace"); code != http.StatusBadRequest {
		t.Fatalf("root view expected 400, got %d", code)
	}
}

func TestWorkspaceExportEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Forwarded-User",
		WebAuthnRPID:     "ratchet.d.rymcg.tech",
		DefaultAutoLockS: 43200,
		MaxBotHops:       12,
	}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		authHdr(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	plain, err := st.CreatePod(context.Background(), model.Pod{Slug: "plain", DisplayName: "Plain"})
	if err != nil {
		t.Fatalf("CreatePod plain: %v", err)
	}
	enc, err := st.CreatePod(context.Background(), model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod enc: %v", err)
	}

	// 1. GET /api/security/status returns the authoritative WebAuthn rp_id.
	rec := get("/api/security/status")
	if rec.Code != http.StatusOK {
		t.Fatalf("security/status expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var sec model.SecurityStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sec); err != nil {
		t.Fatalf("decode security status: %v", err)
	}
	if sec.RPID != cfg.WebAuthnRPID {
		t.Fatalf("rp_id = %q, want %q", sec.RPID, cfg.WebAuthnRPID)
	}

	// 2. Unencrypted export -> 200 + exact .7z payload + download headers.
	payload := []byte{0x37, 0x7a, 0xbc, 0xaf, 0x27, 0x1c, 0x00, 0x01, 0x02}
	sb.exportBytes = payload
	sb.exportErr = nil
	rec = get("/api/pods/" + plain.ID + "/workspace/export")
	if rec.Code != http.StatusOK {
		t.Fatalf("plain export expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-7z-compressed" {
		t.Fatalf("content-type = %q", ct)
	}
	today := time.Now().Format("2006-01-02")
	wantCD := fmt.Sprintf(`attachment; filename="ratchet.d.rymcg.tech-plain-%s.7z"`, today)
	if cd := rec.Header().Get("Content-Disposition"); cd != wantCD {
		t.Fatalf("content-disposition = %q, want %q", cd, wantCD)
	}

	// Explicit X-Forwarded-Host full domain name takes precedence and strips port.
	xfReq := httptest.NewRequest(http.MethodGet, "/api/pods/"+plain.ID+"/workspace/export", nil)
	authHdr(xfReq)
	xfReq.Header.Set("X-Forwarded-Host", "sub.ratchet.d.rymcg.tech:8443")
	xfRec := httptest.NewRecorder()
	srv.ServeHTTP(xfRec, xfReq)
	wantXFCD := fmt.Sprintf(`attachment; filename="sub.ratchet.d.rymcg.tech-plain-%s.7z"`, today)
	if cd := xfRec.Header().Get("Content-Disposition"); cd != wantXFCD {
		t.Fatalf("x-forwarded-host content-disposition = %q, want %q", cd, wantXFCD)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing no-store header")
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("payload = %v, want %v", rec.Body.Bytes(), payload)
	}

	// 3. Locked encrypted Pod -> 423 Locked JSON error.
	rec = get("/api/pods/" + enc.ID + "/workspace/export")
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked export expected 423, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Unlocked encrypted Pod -> 200 + .7z payload (browser wraps into .7z.fido).
	vt.UnlockPodWithDEK(enc, bytes.Repeat([]byte{0xab}, 32))
	rec = get("/api/pods/" + enc.ID + "/workspace/export")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("unlocked export expected 200 + payload, got %d: %v", rec.Code, rec.Body.Bytes())
	}

	// 5. Sandbox error before any bytes written -> 500 JSON (not a committed 200).
	sb.exportErr = fmt.Errorf("sandbox: export boom")
	sb.exportBytes = nil
	rec = get("/api/pods/" + plain.ID + "/workspace/export")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("error export expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "export boom") {
		t.Fatalf("500 body missing error detail: %s", rec.Body.String())
	}
}

func TestWorkspaceImportEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		WebAuthnRPID:         "ratchet.d.rymcg.tech",
		DefaultAutoLockS:     43200,
		MaxBotHops:           12,
		DefaultContextTokens: 4096,
	}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})

	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	post := func(path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		authHdr(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. 200 on a valid .7z upload: the raw body reaches the sandbox, and the
	//    restored /workspace/bots/reviewer directory becomes a bot row.
	plain, err := st.CreatePod(context.Background(), model.Pod{Slug: "plain", DisplayName: "Plain"})
	if err != nil {
		t.Fatalf("CreatePod plain: %v", err)
	}
	sb.mu.Lock()
	sb.dirs["/workspace/bots"] = true
	sb.dirs["/workspace/bots/reviewer"] = true
	sb.mu.Unlock()

	payload := []byte{0x37, 0x7a, 0xbc, 0xaf, 0x27, 0x1c, 0x00, 0x01, 0x02}
	rec := post("/api/pods/"+plain.ID+"/workspace/import", payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid import expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	sb.mu.Lock()
	gotBytes := append([]byte(nil), sb.importedBytes[plain.ID]...)
	sb.mu.Unlock()
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("importedBytes = %v, want %v", gotBytes, payload)
	}

	bots, err := st.ListBotsByPod(context.Background(), plain.ID)
	if err != nil {
		t.Fatalf("ListBotsByPod: %v", err)
	}
	found := false
	for _, b := range bots {
		if b.Name == "reviewer" {
			found = true
			if b.DisplayName != "reviewer" || b.DefaultCwd != "/workspace" || b.State != model.BotStateSleeping {
				t.Fatalf("discovered bot fields wrong: %+v", b)
			}
		}
	}
	if !found {
		t.Fatalf("expected discovered bot 'reviewer', got %+v", bots)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if resp["restored"] != true {
		t.Fatalf("restored = %v, want true", resp["restored"])
	}
	disc, ok := resp["discovered_bots"].([]any)
	if !ok || len(disc) != 1 || disc[0] != "reviewer" {
		t.Fatalf("discovered_bots = %v", resp["discovered_bots"])
	}

	// 2. 423 on a locked encrypted Pod.
	enc, err := st.CreatePod(context.Background(), model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod enc: %v", err)
	}
	rec = post("/api/pods/"+enc.ID+"/workspace/import", payload)
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked import expected 423, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. 400 on model.ErrInvalidArchive.
	sb.mu.Lock()
	sb.importErr = model.ErrInvalidArchive
	sb.mu.Unlock()
	rec = post("/api/pods/"+plain.ID+"/workspace/import", payload)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid archive expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. With ?rollback_on_error=1 a failed import deletes the freshly created Pod.
	rec = post("/api/pods/"+plain.ID+"/workspace/import?rollback_on_error=1", payload)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rollback import expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := st.GetPod(context.Background(), plain.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected rolled-back pod to be deleted (ErrNotFound), got %v", err)
	}
}

func TestGetPodFileContentDispositionFilename(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: tmp, MaxBotHops: 12}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "file-pod", DisplayName: "Files"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	sb.bytes["/workspace/docs/report.txt"] = []byte("report body\n")
	sb.bytes["/workspace/img/pic.png"] = []byte{0x89, 'P', 'N', 'G', 0x00, 0x00, 0x00, 0x0d}

	get := func(url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		authHdr(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Non-image file: attachment + filename.
	rec := get("/api/pods/" + pod.ID + "/files?path=/workspace/docs/report.txt")
	if rec.Code != http.StatusOK {
		t.Fatalf("report.txt expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, "report.txt") {
		t.Fatalf("report.txt content-disposition = %q", cd)
	}

	// Image preview (no download): inline + filename.
	rec = get("/api/pods/" + pod.ID + "/files?path=/workspace/img/pic.png")
	if rec.Code != http.StatusOK {
		t.Fatalf("pic.png expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "inline") || !strings.Contains(cd, "pic.png") {
		t.Fatalf("pic.png content-disposition = %q", cd)
	}

	// Explicit download=1 on an image: attachment + filename.
	rec = get("/api/pods/" + pod.ID + "/files?path=/workspace/img/pic.png&download=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("pic.png download expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, "pic.png") {
		t.Fatalf("pic.png download content-disposition = %q", cd)
	}
}

func TestWorkspaceFileUploadEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Forwarded-User",
		DefaultAutoLockS: 43200,
		MaxBotHops:       12,
	}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	post := func(path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		authHdr(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	plain, err := st.CreatePod(context.Background(), model.Pod{Slug: "plain", DisplayName: "Plain"})
	if err != nil {
		t.Fatalf("CreatePod plain: %v", err)
	}
	enc, err := st.CreatePod(context.Background(), model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod enc: %v", err)
	}

	// 1. Locked encrypted Pod -> 423.
	rec := post("/api/pods/"+enc.ID+"/workspace/upload?path=/workspace/x.bin", []byte("x"))
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked upload expected 423, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Valid binary upload -> 200 with exact bytes and response JSON.
	payload := []byte{0x00, 0x01, 0x02, 0xff, 0x00, 'A', '\n'}
	rec = post("/api/pods/"+plain.ID+"/workspace/upload?path=/workspace/uploads/data.bin", payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid upload expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	sb.mu.Lock()
	got := append([]byte(nil), sb.uploadedFiles[plain.ID+":/workspace/uploads/data.bin"]...)
	sb.mu.Unlock()
	if !bytes.Equal(got, payload) {
		t.Fatalf("uploaded bytes = %v, want %v", got, payload)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if resp["path"] != "/workspace/uploads/data.bin" || resp["name"] != "data.bin" || resp["size"] != float64(len(payload)) {
		t.Fatalf("upload response = %v", resp)
	}

	// 3. Invalid paths -> 400.
	for _, p := range []string{"/workspace", "/workspace/../etc/passwd", "/workspace/.ratchet/x"} {
		rec = post("/api/pods/"+plain.ID+"/workspace/upload?path="+url.QueryEscape(p), []byte("x"))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("path %q expected 400, got %d: %s", p, rec.Code, rec.Body.String())
		}
	}

	// 4. Existing directory -> 400.
	sb.mu.Lock()
	sb.uploadErr = model.ErrPathIsDirectory
	sb.mu.Unlock()
	rec = post("/api/pods/"+plain.ID+"/workspace/upload?path=/workspace/uploads/data.bin", payload)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("directory upload expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Pod terminal: status/stop/reup REST endpoints
// ---------------------------------------------------------------------------

func TestPodTerminalStatusStopAndReup(t *testing.T) {
	const rpID = "ratchet.d.rymcg.tech"
	const origin = "https://ratchet.d.rymcg.tech"
	const user = "ryan@rymcg.tech"

	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Forwarded-User",
		DefaultAutoLockS: 43200,
		MaxBotHops:       12,
		WebAuthnRPID:     rpID,
		WebAuthnOrigin:   origin,
	}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("X-Forwarded-User", user)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	prfOf := func(salt, tag string) string {
		raw := sha256.Sum256([]byte(tag + ":" + salt))
		return base64.RawURLEncoding.EncodeToString(raw[:])
	}

	// Enroll FIDO2 key A (P-256 / ES256) and capture the one-time recovery key.
	rec := do(http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "Key A"})
	if rec.Code != http.StatusOK {
		t.Fatalf("register/begin A: %d %s", rec.Code, rec.Body.String())
	}
	var beginA model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &beginA)
	chalA := beginA.PublicKey.(map[string]any)["challenge"].(string)
	credAID := []byte("p256-key-a-credential")
	privA, regA := testBuildP256Attestation(rpID, chalA, origin, credAID)
	prfA := prfOf(beginA.PRFSalt, "key-a")
	rec = do(http.MethodPost, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{
		ChallengeID: beginA.ChallengeID,
		Name:        "Key A",
		PRFOutput:   prfA,
		Credential:  regA,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register/finish A: %d %s", rec.Code, rec.Body.String())
	}
	var finA model.WebAuthnFinishRegisterResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &finA)
	if finA.Credential == nil || !strings.HasPrefix(finA.RecoveryKey, "RATCHET-RK-") {
		t.Fatalf("expected key A credential + recovery key, got %+v", finA)
	}
	credAB64 := finA.Credential.CredentialIDB64
	recoveryKey := finA.RecoveryKey

	// Enroll backup FIDO2 key B via a step-up token from key A.
	rec = do(http.MethodPost, "/api/security/webauthn/authenticate/begin", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticate/begin for step-up: %d %s", rec.Code, rec.Body.String())
	}
	var authBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &authBegin)
	authChal := authBegin.PublicKey.(map[string]any)["challenge"].(string)
	stepAssert := testBuildP256Assertion(rpID, authChal, origin, credAID, privA, 2)
	rec = do(http.MethodPost, "/api/security/step-up", model.StepUpVerifyRequest{
		Method:      "webauthn",
		ChallengeID: authBegin.ChallengeID,
		Credential:  &stepAssert,
		PRFOutput:   prfA,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("step-up via key A: %d %s", rec.Code, rec.Body.String())
	}
	var stepUp model.StepUpVerifyResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &stepUp)

	rec = do(http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "Key B", "step_up_token": stepUp.StepUpToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("register/begin B: %d %s", rec.Code, rec.Body.String())
	}
	var beginB model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &beginB)
	chalB := beginB.PublicKey.(map[string]any)["challenge"].(string)
	credBID := []byte("p256-key-b-credential")
	privB, regB := testBuildP256Attestation(rpID, chalB, origin, credBID)
	prfB := prfOf(beginB.PRFSalt, "key-b")
	rec = do(http.MethodPost, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{
		ChallengeID: beginB.ChallengeID,
		Name:        "Key B",
		StepUpToken: stepUp.StepUpToken,
		PRFOutput:   prfB,
		Credential:  regB,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register/finish B: %d %s", rec.Code, rec.Body.String())
	}
	var finB model.WebAuthnFinishRegisterResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &finB)
	credBB64 := finB.Credential.CredentialIDB64
	if credAB64 == credBB64 {
		t.Fatal("key A and key B credential IDs must differ")
	}

	// Create an encrypted Pod (starts unlocked in RAM with an empty origin) and a plain Pod.
	rec = do(http.MethodPost, "/api/pods", map[string]any{"slug": "secret-term", "display_name": "Secret", "encrypted": true})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create encrypted pod: %d %s", rec.Code, rec.Body.String())
	}
	var enc model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	rec = do(http.MethodPost, "/api/pods", map[string]any{"slug": "plain-term", "display_name": "Plain"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create plain pod: %d %s", rec.Code, rec.Body.String())
	}
	var plain model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &plain)

	// 1. Reup with no WebAuthn assertion is rejected 401 Unauthorized.
	rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock/reup", map[string]any{"hours": 0})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("reup without assertion expected 401, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Lock the Pod and unlock it with key A -> Pod origin latches to key A.
	_ = do(http.MethodPost, "/api/pods/"+enc.ID+"/lock", nil)
	rec = do(http.MethodPost, "/api/security/webauthn/authenticate/begin", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &authBegin)
	unlockChal := authBegin.PublicKey.(map[string]any)["challenge"].(string)
	unlockAssert := testBuildP256Assertion(rpID, unlockChal, origin, credAID, privA, 3)
	rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock", model.UnlockPodRequest{
		Method:      "webauthn",
		ChallengeID: authBegin.ChallengeID,
		Credential:  &unlockAssert,
		PRFOutput:   prfA,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("unlock via key A: %d %s", rec.Code, rec.Body.String())
	}
	var unlockResp model.UnlockPodResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &unlockResp)
	if !unlockResp.Unlocked || unlockResp.UnlockedUntil == nil {
		t.Fatalf("expected unlocked pod via key A, got %+v", unlockResp)
	}
	untilBefore := *unlockResp.UnlockedUntil

	// 3. reup/begin returns allowCredentials containing ONLY key A.
	rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock/reup/begin", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("reup/begin: %d %s", rec.Code, rec.Body.String())
	}
	var reupBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &reupBegin)
	allow, _ := reupBegin.PublicKey.(map[string]any)["allowCredentials"].([]any)
	if len(allow) != 1 {
		t.Fatalf("expected allowCredentials with exactly 1 key (A), got %d", len(allow))
	}
	onlyCred, _ := allow[0].(map[string]any)
	if onlyCred["id"] != credAB64 {
		t.Fatalf("expected allowCredentials to contain only key A (%s), got %v", credAB64, onlyCred["id"])
	}
	reupChal := reupBegin.PublicKey.(map[string]any)["challenge"].(string)

	// 4. Reup signed by backup key B is rejected 403 (same FIDO2 token required).
	reupBAssert := testBuildP256Assertion(rpID, reupChal, origin, credBID, privB, 2)
	rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock/reup", map[string]any{
		"hours":        24,
		"method":       "webauthn",
		"challenge_id": reupBegin.ChallengeID,
		"credential":   reupBAssert,
		"prf_output":   prfB,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("reup via key B expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "same FIDO2 security key") {
		t.Fatalf("expected same-key rejection message, got %s", rec.Body.String())
	}

	// 5. Reup signed by key A with valid PRF output succeeds and advances unlocked_until.
	reupAAssert := testBuildP256Assertion(rpID, reupChal, origin, credAID, privA, 4)
	rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock/reup", map[string]any{
		"hours":        24,
		"method":       "webauthn",
		"challenge_id": reupBegin.ChallengeID,
		"credential":   reupAAssert,
		"prf_output":   prfA,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("reup via key A expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var reupResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &reupResp)
	untilAfterS, _ := reupResp["unlocked_until"].(string)
	untilAfter, err := time.Parse(time.RFC3339Nano, untilAfterS)
	if err != nil {
		t.Fatalf("parse reup unlocked_until: %v", err)
	}
	if !untilAfter.After(untilBefore) {
		t.Fatalf("reup(+24h) until %v should be later than unlock until %v", untilAfter, untilBefore)
	}

	// 6. Unlocking with the Offline Recovery Key forbids timeout extension (403).
	_ = do(http.MethodPost, "/api/pods/"+enc.ID+"/lock", nil)
	rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock", model.UnlockPodRequest{
		Method:      "recovery",
		RecoveryKey: recoveryKey,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("unlock via recovery key: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock/reup/begin", map[string]any{})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("reup/begin after recovery unlock expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock/reup", map[string]any{
		"hours":        24,
		"method":       "webauthn",
		"challenge_id": "irrelevant",
		"credential":   reupAAssert,
		"prf_output":   prfA,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("reup after recovery unlock expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Plain Pod terminal status + stop endpoints remain intact.
	rec = do(http.MethodGet, "/api/pods/"+plain.ID+"/terminal/status", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("terminal/status expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var status map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &status)
	if status["active"] != false || status["encrypted"] != false || status["locked"] != false {
		t.Fatalf("unexpected plain status: %+v", status)
	}
	sb.stopKilled = 7
	rec = do(http.MethodPost, "/api/pods/"+plain.ID+"/terminal/stop", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("terminal/stop expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var stop map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &stop)
	if stop["active"] != false || stop["killed_pids"] != float64(7) {
		t.Fatalf("unexpected stop response: %+v", stop)
	}
	sb.mu.Lock()
	if sb.stopCalls != 1 {
		sb.mu.Unlock()
		t.Fatalf("StopPodTerminal calls = %d, want 1", sb.stopCalls)
	}
	sb.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Pod terminal: WebSocket RFC 6455 end-to-end
// ---------------------------------------------------------------------------

func wsTestDial(t *testing.T, tsURL, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	u, err := url.Parse(tsURL)
	if err != nil {
		t.Fatalf("parse ts url: %v", err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	key := base64.StdEncoding.EncodeToString([]byte("ratchet-test-key-0123456789abcdef"))
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"X-Forwarded-User: ryan@rymcg.tech\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101, got %q", statusLine)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	return conn, br
}

func wsWriteFrame(t *testing.T, conn net.Conn, opcode byte, payload []byte) {
	t.Helper()
	wsWriteFrameFin(t, conn, true, opcode, payload)
}

func wsWriteFrameFin(t *testing.T, conn net.Conn, fin bool, opcode byte, payload []byte) {
	t.Helper()
	var hdr [10]byte
	b0 := opcode & 0x0f
	if fin {
		b0 |= 0x80
	}
	hdr[0] = b0
	l := len(payload)
	n := 0
	switch {
	case l < 126:
		hdr[1] = 0x80 | byte(l)
		n = 2
	case l <= 0xffff:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	if _, err := conn.Write(hdr[:n]); err != nil {
		t.Fatalf("write frame header: %v", err)
	}
	maskKey := [4]byte{0x11, 0x22, 0x33, 0x44}
	if _, err := conn.Write(maskKey[:]); err != nil {
		t.Fatalf("write mask key: %v", err)
	}
	if l > 0 {
		masked := make([]byte, l)
		for i := range payload {
			masked[i] = payload[i] ^ maskKey[i%4]
		}
		if _, err := conn.Write(masked); err != nil {
			t.Fatalf("write frame payload: %v", err)
		}
	}
}

func wsReadFrameRaw(br *bufio.Reader) (opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(br, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode = hdr[0] & 0x0f
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	payload = make([]byte, length)
	if length > 0 {
		if _, err = io.ReadFull(br, payload); err != nil {
			return 0, nil, err
		}
	}
	return opcode, payload, nil
}

func wsReadFrame(t *testing.T, br *bufio.Reader) (opcode byte, payload []byte) {
	t.Helper()
	opcode, payload, err := wsReadFrameRaw(br)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	return opcode, payload
}

func wsReadText(t *testing.T, br *bufio.Reader) map[string]any {
	t.Helper()
	op, payload := wsReadFrame(t, br)
	if op != 0x1 {
		t.Fatalf("expected text frame (0x1), got opcode 0x%x payload=%q", op, payload)
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatalf("decode text frame %q: %v", payload, err)
	}
	return m
}

func wsReadClose(t *testing.T, br *bufio.Reader) {
	t.Helper()
	op, payload := wsReadFrame(t, br)
	if op != 0x8 {
		t.Fatalf("expected close frame (0x8), got opcode 0x%x", op)
	}
	if len(payload) >= 2 && binary.BigEndian.Uint16(payload[:2]) != 1000 {
		t.Fatalf("expected close code 1000, got %d", binary.BigEndian.Uint16(payload[:2]))
	}
}

func TestPodTerminalWebSocketEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Forwarded-User",
		DefaultAutoLockS: 43200,
		MaxBotHops:       12,
	}
	sb := newFakeSandbox()
	vt := vault.New()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	t.Run("attach-inactive", func(t *testing.T) {
		pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "ws-attach", DisplayName: "Attach"})
		if err != nil {
			t.Fatalf("CreatePod: %v", err)
		}
		sb.mu.Lock()
		sb.termActive = false
		sb.mu.Unlock()

		_, br := wsTestDial(t, ts.URL, "/api/pods/"+pod.ID+"/terminal/ws?mode=attach")
		m := wsReadText(t, br)
		if m["type"] != "inactive" || m["tmux_active"] != false {
			t.Fatalf("unexpected attach-inactive message: %+v", m)
		}
		wsReadClose(t, br)
	})

	t.Run("start-bidirectional", func(t *testing.T) {
		pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "ws-start", DisplayName: "Start"})
		if err != nil {
			t.Fatalf("CreatePod: %v", err)
		}
		conn, br := wsTestDial(t, ts.URL, "/api/pods/"+pod.ID+"/terminal/ws?mode=start&cols=100&rows=40")

		m := wsReadText(t, br)
		if m["type"] != "ready" || m["tmux_active"] != true {
			t.Fatalf("unexpected ready message: %+v", m)
		}

		// Bidirectional binary PTY bytes.
		wsWriteFrame(t, conn, 0x2, []byte("hello "))
		op, payload := wsReadFrame(t, br)
		if op != 0x2 || string(payload) != "hello " {
			t.Fatalf("echo = op 0x%x %q, want binary \"hello \"", op, payload)
		}

		// Resize control message.
		wsWriteFrame(t, conn, 0x1, []byte(`{"type":"resize","rows":50,"cols":120}`))

		// Ctrl-D (0x04) exits the only tmux session.
		wsWriteFrame(t, conn, 0x2, []byte{0x04})
		m = wsReadText(t, br)
		if m["type"] != "exit" || m["tmux_active"] != false {
			t.Fatalf("unexpected exit message: %+v", m)
		}
		wsReadClose(t, br)

		sb.mu.Lock()
		lastResize := sb.lastResize
		sb.mu.Unlock()
		if lastResize != [2]int{50, 120} {
			t.Fatalf("lastResize = %v, want [50 120]", lastResize)
		}
	})

	t.Run("ping-pong", func(t *testing.T) {
		pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "ws-ping", DisplayName: "Ping"})
		if err != nil {
			t.Fatalf("CreatePod: %v", err)
		}
		conn, br := wsTestDial(t, ts.URL, "/api/pods/"+pod.ID+"/terminal/ws?mode=start")

		m := wsReadText(t, br)
		if m["type"] != "ready" {
			t.Fatalf("unexpected ready message: %+v", m)
		}

		// Ping -> auto Pong.
		wsWriteFrame(t, conn, 0x9, []byte("keepalive"))
		op, _ := wsReadFrame(t, br)
		if op != 0xA {
			t.Fatalf("expected pong (0xA), got opcode 0x%x", op)
		}

		// Fragmented text control message reassembles to {"type":"ping"}.
		wsWriteFrameFin(t, conn, false, 0x1, []byte(`{"type":"pi`))
		wsWriteFrameFin(t, conn, true, 0x0, []byte(`ng"}`))
		m = wsReadText(t, br)
		if m["type"] != "pong" {
			t.Fatalf("unexpected fragmented ping reply: %+v", m)
		}

		// Clean shutdown via Ctrl-D.
		wsWriteFrame(t, conn, 0x2, []byte{0x04})
		m = wsReadText(t, br)
		if m["type"] != "exit" {
			t.Fatalf("unexpected exit message: %+v", m)
		}
		wsReadClose(t, br)
	})

	t.Run("encrypted-lockout-mid-session", func(t *testing.T) {
		pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "ws-lock", DisplayName: "Lock", Encrypted: true, AutoLockSeconds: 1})
		if err != nil {
			t.Fatalf("CreatePod: %v", err)
		}
		vt.UnlockPodWithDEK(pod, bytes.Repeat([]byte{0xcd}, 32))

		conn, br := wsTestDial(t, ts.URL, "/api/pods/"+pod.ID+"/terminal/ws?mode=start")
		_ = conn.SetReadDeadline(time.Now().Add(6 * time.Second))

		m := wsReadText(t, br)
		if m["type"] != "ready" || m["tmux_active"] != true {
			t.Fatalf("unexpected ready message: %+v", m)
		}

		// The 1s auto-lock expires and the 2s enforcer should force lockout.
		_ = conn.SetReadDeadline(time.Now().Add(6 * time.Second))
		var gotLocked bool
		for {
			op, payload, err := wsReadFrameRaw(br)
			if err != nil {
				t.Fatalf("read frame while awaiting lockout: %v", err)
			}
			if op == 0x1 {
				var msg map[string]any
				if json.Unmarshal(payload, &msg) == nil && msg["type"] == "locked" {
					gotLocked = true
					break
				}
			}
		}
		if !gotLocked {
			t.Fatal("did not receive locked message before deadline")
		}
		wsReadClose(t, br)

		sb.mu.Lock()
		reset := append([]string(nil), sb.resetPods...)
		sb.mu.Unlock()
		if len(reset) != 1 || reset[0] != pod.ID {
			t.Fatalf("expected ResetPodVM(%q), got %v", pod.ID, reset)
		}
	})
}

func TestEncryptedPodChatMediaAndLockIsolation(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	dek, _ := vault.GenerateDEK()

	pod, err := st.CreatePod(context.Background(), model.Pod{
		Slug:            "secret",
		DisplayName:     "Secret",
		Encrypted:       true,
		EncryptedDEK:    "sealed-dek",
		AutoLockSeconds: 43200,
	})
	if err != nil {
		t.Fatalf("create pod: %v", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	bot, err := st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("create bot: %v", err)
	}

	cfg := config.Config{
		AuthMode:       "proxy",
		AuthUserHeader: "X-Forwarded-User",
		DataDir:        filepath.Join(tmp, "data"),
		BlobsDir:       filepath.Join(tmp, "blobs"),
	}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		Actor:           &fakeActor{st: st},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("X-Forwarded-User", "ryan@example.com")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Post a message (encrypted at rest, plaintext returned).
	rec := doJSON(http.MethodPost, "/api/bots/"+bot.ID+"/messages", model.SendMessageRequest{Content: "hello secret world"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body.String())
	}

	// Upload an image (sealed at rest, plaintext pushed to sandbox path).
	imgBytes := []byte("RAW-IMAGE-BYTES-SECRET")
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgBytes)
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/media", model.UploadMediaRequest{Filename: "sketch.png", DataURL: dataURL})
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload media: %d %s", rec.Code, rec.Body.String())
	}
	var upload model.UploadMediaResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &upload)
	if upload.Filename == "" {
		t.Fatalf("upload response missing filename: %s", rec.Body.String())
	}

	// GET messages returns plaintext.
	rec = doJSON(http.MethodGet, "/api/bots/"+bot.ID+"/messages", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get messages: %d %s", rec.Code, rec.Body.String())
	}
	var thread model.ThreadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &thread)
	if len(thread.Messages) != 1 || thread.Messages[0].Content != "hello secret world" {
		t.Fatalf("get messages plaintext mismatch: %+v", thread.Messages)
	}

	// GET media returns decrypted bytes with no-store cache control.
	rec = doJSON(http.MethodGet, "/api/pods/"+pod.ID+"/media/"+upload.Filename, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get media: %d %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", cc)
	}
	if !bytes.Equal(rec.Body.Bytes(), imgBytes) {
		t.Fatalf("get media returned wrong bytes")
	}

	// Raw media file on disk is sealed.
	raw, err := os.ReadFile(filepath.Join(cfg.DataDir, "media", pod.ID, upload.Filename))
	if err != nil {
		t.Fatalf("read raw media: %v", err)
	}
	if !vault.IsEncryptedPodBytes(raw) {
		t.Fatal("expected RPODENC magic on stored media file")
	}
	if bytes.Contains(raw, imgBytes) {
		t.Fatal("stored media leaks plaintext")
	}

	// Lock the Pod and assert every chat/media surface fails closed with 423.
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/lock", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("lock pod: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/bots/" + bot.ID + "/messages", nil},
		{http.MethodPost, "/api/bots/" + bot.ID + "/messages", model.SendMessageRequest{Content: "locked"}},
		{http.MethodPost, "/api/bots/" + bot.ID + "/interview-reply", model.InterviewReplyRequest{}},
		{http.MethodPost, "/api/bots/" + bot.ID + "/compact", nil},
		{http.MethodGet, "/api/bots/" + bot.ID + "/schedules", nil},
		{http.MethodGet, "/api/pods/" + pod.ID + "/media/" + upload.Filename, nil},
		{http.MethodPost, "/api/pods/" + pod.ID + "/media", model.UploadMediaRequest{Filename: "x.png", DataURL: dataURL}},
	} {
		r := doJSON(tc.method, tc.path, tc.body)
		if r.Code != http.StatusLocked {
			t.Fatalf("%s %s while locked = %d, want 423 (body=%s)", tc.method, tc.path, r.Code, r.Body.String())
		}
	}

	// Unlock (directly via the keyring) -> chat + media decrypt again.
	vt.UnlockPodWithDEK(pod, dek)
	rec = doJSON(http.MethodGet, "/api/bots/"+bot.ID+"/messages", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get messages after unlock: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &thread)
	if len(thread.Messages) != 1 || thread.Messages[0].Content != "hello secret world" {
		t.Fatalf("get messages after unlock plaintext mismatch: %+v", thread.Messages)
	}
	rec = doJSON(http.MethodGet, "/api/pods/"+pod.ID+"/media/"+upload.Filename, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), imgBytes) {
		t.Fatalf("get media after unlock: %d", rec.Code)
	}

	// Delete-cleanup: deleting an (unencrypted) Pod removes its media + blobs dirs.
	plainPod, err := st.CreatePod(context.Background(), model.Pod{Slug: "plain", DisplayName: "Plain"})
	if err != nil {
		t.Fatalf("create plain pod: %v", err)
	}
	_ = os.MkdirAll(filepath.Join(cfg.DataDir, "media", plainPod.ID), 0o755)
	_ = os.WriteFile(filepath.Join(cfg.DataDir, "media", plainPod.ID, "x.png"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(cfg.BlobsDir, plainPod.ID), 0o755)
	_ = os.WriteFile(filepath.Join(cfg.BlobsDir, plainPod.ID, "y.txt"), []byte("y"), 0o644)

	rec = doJSON(http.MethodDelete, "/api/pods/"+plainPod.ID, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete plain pod: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "media", plainPod.ID)); !os.IsNotExist(err) {
		t.Fatalf("media dir not removed after pod delete (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.BlobsDir, plainPod.ID)); !os.IsNotExist(err) {
		t.Fatalf("blobs dir not removed after pod delete (err=%v)", err)
	}
}

// fakeTTS is a minimal model.Synthesizer for the TTS endpoints.
type fakeTTS struct {
	enabled      bool
	defaultVoice string
	sampleRate   int
	voiceRates   map[string]int
	voices       []string
	voicesErr    error
	pcm          []byte
	streamErr    error
	speakCalls   int
	lastReq      model.SpeechRequest
}

func (f *fakeTTS) Enabled() bool { return f.enabled }
func (f *fakeTTS) DefaultVoice() string {
	if f.defaultVoice == "" {
		return "default"
	}
	return f.defaultVoice
}
func (f *fakeTTS) SampleRateForVoice(voice string) int {
	if f.voiceRates != nil {
		if r, ok := f.voiceRates[voice]; ok && r > 0 {
			return r
		}
	}
	if f.sampleRate > 0 {
		return f.sampleRate
	}
	return 24000
}
func (f *fakeTTS) ListVoices(context.Context) ([]string, error) { return f.voices, f.voicesErr }
func (f *fakeTTS) StreamSpeech(_ context.Context, req model.SpeechRequest, dst io.Writer) error {
	f.speakCalls++
	f.lastReq = req
	if f.streamErr != nil {
		return f.streamErr
	}
	_, _ = dst.Write(f.pcm)
	return nil
}

// fakeSpeechLLM is a minimal model.LLMClient for the spoken-summary path.
type fakeSpeechLLM struct {
	mu       sync.Mutex
	content  string
	err      error
	callCnt  int
	requests []model.ChatRequest
}

func (f *fakeSpeechLLM) CompleteStream(_ context.Context, req model.ChatRequest, _ func(model.StreamDelta)) (model.ChatResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.callCnt++
	f.requests = append(f.requests, req)
	if f.err != nil {
		return model.ChatResponse{}, f.err
	}
	return model.ChatResponse{Content: f.content}, nil
}

func (f *fakeSpeechLLM) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.callCnt
}

func newTTSStoreServer(t *testing.T, synth model.Synthesizer, llm model.LLMClient) (*server.Server, *store.SQLiteStore, *vault.Vault) {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	t.Cleanup(func() { st.Close() })
	vt := vault.New()
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		MaxBotHops:           12,
		DefaultContextTokens: 32768,
		DataDir:              filepath.Join(tmp, "data"),
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Vault:           vt,
		TTS:             synth,
		LLM:             llm,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	return srv, st, vt
}

func TestMeReportsTTSEnabledAndDefaultVoice(t *testing.T) {
	ft := &fakeTTS{enabled: true, defaultVoice: "Harper"}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		TTS:             ft,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/me expected 200, got %d", rec.Code)
	}
	var me model.MeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if !me.TTSEnabled || me.TTSDefaultVoice != "Harper" {
		t.Fatalf("unexpected me TTS fields: %+v", me)
	}

	// Disabled TTS reports tts_enabled=false and no default voice.
	off := server.New(server.Deps{
		Cfg:             cfg,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	req = httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	off.ServeHTTP(rec, req)
	var meOff model.MeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &meOff)
	if meOff.TTSEnabled || meOff.TTSDefaultVoice != "" {
		t.Fatalf("disabled me TTS fields: %+v", meOff)
	}
}

func TestTTSVoicesAndSpeak(t *testing.T) {
	ft := &fakeTTS{
		enabled:      true,
		defaultVoice: "Harper",
		voices:       []string{"default", "Harper", "Zoey"},
		pcm:          []byte("PCM-BYTES"),
	}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		TTS:             ft,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	req := httptest.NewRequest(http.MethodGet, "/api/tts/voices", nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/tts/voices expected 200, got %d", rec.Code)
	}
	var vr model.TTSVoicesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &vr); err != nil {
		t.Fatalf("decode voices: %v", err)
	}
	if !vr.Enabled || vr.DefaultVoice != "Harper" || len(vr.Voices) != 3 || vr.Voices[0] != "default" {
		t.Fatalf("unexpected voices response: %+v", vr)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(`{"text":"hello there","voice":"Zoey"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/tts/speak expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "audio/pcm") {
		t.Fatalf("content-type = %q", rec.Header().Get("Content-Type"))
	}
	if rec.Body.String() != "PCM-BYTES" {
		t.Fatalf("speak body = %q", rec.Body.String())
	}
	if ft.lastReq.Voice != "Zoey" || ft.lastReq.Text != "hello there" || ft.lastReq.Tone != "" {
		t.Fatalf("unexpected speak request: %+v", ft.lastReq)
	}

	// Validated tone (case-insensitive) is normalized and forwarded to Synthesizer.
	req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(`{"text":"great news <p:500> everyone","voice":"caramel-2-female","tone":" HAPPY "}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/tts/speak with tone expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ft.lastReq.Tone != "happy" || ft.lastReq.Voice != "caramel-2-female" || ft.lastReq.Text != "great news <p:500> everyone" {
		t.Fatalf("expected normalized tone='happy' and intact pause hint, got %+v", ft.lastReq)
	}

	// Unknown tone is cleared to "" before invoking Synthesizer.
	req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(`{"text":"still works","voice":"caramel-2-female","tone":"sarcastic"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/tts/speak with unknown tone expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ft.lastReq.Tone != "" {
		t.Fatalf("expected unknown tone to clear to empty string, got %q", ft.lastReq.Tone)
	}

	// Pause-only text (e.g. "<p:500>") is rejected with 400 Bad Request rather than synthesized.
	req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(`{"text":"  <p:200> <p:500> ","voice":"caramel-2-female","tone":"thinking"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("pause-only /api/tts/speak expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// 1000-rune cap slicing right after '<' (index 999) or mid-'<p:500>' strips the partial fragment cleanly.
	for pad := 0; pad <= 5; pad++ {
		prefix := strings.Repeat("w", 999-pad)
		bodyJSON := fmt.Sprintf(`{"text":%q,"voice":"caramel-2-female","skip_pronunciations":true}`, prefix+" <p:500> extra")
		req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(bodyJSON))
		authHdr(req)
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("pad=%d truncated /api/tts/speak got %d: %s", pad, rec.Code, rec.Body.String())
		}
		if strings.Contains(ft.lastReq.Text, "<") || ft.lastReq.Text != prefix {
			t.Fatalf("pad=%d truncated /api/tts/speak left broken pause fragment: %q", pad, ft.lastReq.Text)
		}
	}
}

func TestCaramelAndPhononDynamicSampleRateEndpoints(t *testing.T) {
	phononUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/voices":
			_, _ = w.Write([]byte(`{"voices":["Harper","Miles"]}`))
		case "/v1/audio/speech":
			_, _ = w.Write([]byte("PHONON-24K-PCM"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer phononUpstream.Close()

	caramelUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			_, _ = w.Write([]byte(`{"voices":["female","male"]}`))
		case "/v1/audio/speech":
			_, _ = w.Write([]byte("CARAMEL-48K-PCM"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer caramelUpstream.Close()

	mc := tts.NewMultiClient(
		tts.NewClient(phononUpstream.URL+"/v1", "", "default", phononUpstream.Client()),
		tts.NewCaramelClient(tts.CaramelOptions{BaseURL: caramelUpstream.URL}, caramelUpstream.Client()),
		"default",
	)
	srv, st, _ := newTTSStoreServer(t, mc, nil)
	ctx := context.Background()
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// 1. GET /api/tts/voices lists Phonon + Caramel voices cleanly.
	req := httptest.NewRequest(http.MethodGet, "/api/tts/voices", nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/tts/voices expected 200, got %d", rec.Code)
	}
	var vr model.TTSVoicesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &vr); err != nil {
		t.Fatalf("decode voices: %v", err)
	}
	wantVoices := []string{"default", "Harper", "Miles", "caramel-2-female", "caramel-2-male"}
	if fmt.Sprint(vr.Voices) != fmt.Sprint(wantVoices) {
		t.Fatalf("voices = %v, want %v", vr.Voices, wantVoices)
	}

	// 2. POST /api/tts/speak with Phonon voice -> 24000 Hz headers.
	req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(`{"text":"hello phonon","voice":"Harper"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("phonon speak: %d: %s", rec.Code, rec.Body.String())
	}
	if sr := rec.Header().Get("X-TTS-Sample-Rate"); sr != "24000" {
		t.Fatalf("Phonon X-TTS-Sample-Rate = %q, want 24000", sr)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/pcm; rate=24000; encoding=signed-integer; bits=16; channels=1" {
		t.Fatalf("Phonon Content-Type = %q", ct)
	}
	if rec.Body.String() != "PHONON-24K-PCM" {
		t.Fatalf("Phonon body = %q", rec.Body.String())
	}

	// 3. POST /api/tts/speak with Caramel voice -> 48000 Hz headers.
	req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(`{"text":"hello caramel","voice":"caramel-2-female"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("caramel speak: %d: %s", rec.Code, rec.Body.String())
	}
	if sr := rec.Header().Get("X-TTS-Sample-Rate"); sr != "48000" {
		t.Fatalf("Caramel X-TTS-Sample-Rate = %q, want 48000", sr)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/pcm; rate=48000; encoding=signed-integer; bits=16; channels=1" {
		t.Fatalf("Caramel Content-Type = %q", ct)
	}
	if rec.Body.String() != "CARAMEL-48K-PCM" {
		t.Fatalf("Caramel body = %q", rec.Body.String())
	}

	// 4. POST /api/bots/{botID}/messages/{seq}/speech honors bot's Caramel voice (48000 Hz)
	// and Phonon voice (24000 Hz).
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "caramel-pod", DisplayName: "Caramel Pod"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{
		PodID:      pod.ID,
		Name:       "speaker",
		State:      model.BotStateSleeping,
		TTSEnabled: true,
		TTSVoice:   "caramel-2-male",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	saved, err := st.AppendMessage(ctx, model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "assistant",
		Content:   "All checks passed cleanly.",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	msgSpeechPath := fmt.Sprintf("/api/bots/%s/messages/%d/speech", bot.ID, saved.Seq)
	req = httptest.NewRequest(http.MethodPost, msgSpeechPath, strings.NewReader(`{}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("message speech caramel: %d: %s", rec.Code, rec.Body.String())
	}
	if sr := rec.Header().Get("X-TTS-Sample-Rate"); sr != "48000" {
		t.Fatalf("message speech Caramel X-TTS-Sample-Rate = %q, want 48000", sr)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/pcm; rate=48000; encoding=signed-integer; bits=16; channels=1" {
		t.Fatalf("message speech Caramel Content-Type = %q", ct)
	}
	if rec.Body.String() != "CARAMEL-48K-PCM" {
		t.Fatalf("message speech Caramel body = %q", rec.Body.String())
	}

	// Explicit Phonon voice override on the same message -> 24000 Hz.
	req = httptest.NewRequest(http.MethodPost, msgSpeechPath, strings.NewReader(`{"voice":"Miles"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("message speech phonon override: %d: %s", rec.Code, rec.Body.String())
	}
	if sr := rec.Header().Get("X-TTS-Sample-Rate"); sr != "24000" {
		t.Fatalf("message speech Phonon X-TTS-Sample-Rate = %q, want 24000", sr)
	}
	if rec.Body.String() != "PHONON-24K-PCM" {
		t.Fatalf("message speech Phonon body = %q", rec.Body.String())
	}

	// 5. Default voice pointing to Caramel ("caramel-2-female") with voice="default"
	// (including a bot whose persisted TTSVoice is literally "default") -> 48000 Hz
	// and X-TTS-Voice: caramel-2-female.
	mcDefaultCaramel := tts.NewMultiClient(
		tts.NewClient(phononUpstream.URL+"/v1", "", "caramel-2-female", phononUpstream.Client()),
		tts.NewCaramelClient(tts.CaramelOptions{BaseURL: caramelUpstream.URL}, caramelUpstream.Client()),
		"caramel-2-female",
	)
	srvDefaultCaramel, stDef, _ := newTTSStoreServer(t, mcDefaultCaramel, nil)
	req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(`{"text":"default is caramel","voice":"default"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srvDefaultCaramel.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("X-TTS-Sample-Rate") != "48000" || rec.Header().Get("X-TTS-Voice") != "caramel-2-female" || rec.Body.String() != "CARAMEL-48K-PCM" {
		t.Fatalf("default=caramel-2-female speak: code=%d sr=%q voice=%q body=%q", rec.Code, rec.Header().Get("X-TTS-Sample-Rate"), rec.Header().Get("X-TTS-Voice"), rec.Body.String())
	}

	defPod, err := stDef.CreatePod(ctx, model.Pod{Slug: "def-caramel", DisplayName: "Def Caramel"})
	if err != nil {
		t.Fatalf("CreatePod def: %v", err)
	}
	defBot, err := stDef.CreateBot(ctx, model.Bot{
		PodID:      defPod.ID,
		Name:       "def-bot",
		State:      model.BotStateSleeping,
		TTSEnabled: true,
		TTSVoice:   "default",
	})
	if err != nil {
		t.Fatalf("CreateBot def: %v", err)
	}
	defMsg, err := stDef.AppendMessage(ctx, model.Message{
		BotID:     defBot.ID,
		PodID:     defPod.ID,
		Role:      "assistant",
		Content:   "Literal default bot voice test.",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("AppendMessage def: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/bots/%s/messages/%d/speech", defBot.ID, defMsg.Seq), strings.NewReader(`{}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srvDefaultCaramel.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("X-TTS-Sample-Rate") != "48000" || rec.Header().Get("X-TTS-Voice") != "caramel-2-female" || rec.Body.String() != "CARAMEL-48K-PCM" {
		t.Fatalf("literal default bot message speech: code=%d sr=%q voice=%q body=%q", rec.Code, rec.Header().Get("X-TTS-Sample-Rate"), rec.Header().Get("X-TTS-Voice"), rec.Body.String())
	}

	// 6. Empty 200 OK body from Caramel returns HTTP 502 JSON error (never empty 200 OK).
	emptyCaramelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer emptyCaramelSrv.Close()
	srvEmptyCaramel, _, _ := newTTSStoreServer(t, tts.NewMultiClient(
		nil,
		tts.NewCaramelClient(tts.CaramelOptions{BaseURL: emptyCaramelSrv.URL}, emptyCaramelSrv.Client()),
		"default",
	), nil)
	req = httptest.NewRequest(http.MethodPost, "/api/tts/speak", strings.NewReader(`{"text":"should 502"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srvEmptyCaramel.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("empty Caramel 200 stream expected 502, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestUpdateBotTTSAndPartialPutPreservesFields(t *testing.T) {
	srv, st, _ := newTTSStoreServer(t, nil, nil)
	ctx := context.Background()

	pod, err := st.CreatePod(ctx, model.Pod{Slug: "webapp", DisplayName: "Web App"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "ops", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// Set TTS + temperature via a full PUT.
	req := httptest.NewRequest(http.MethodPut, "/api/bots/"+bot.ID, strings.NewReader(`{"temperature":0.7,"tts_enabled":true,"tts_voice":"Harper"}`))
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT bot expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var updated model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if !updated.TTSEnabled || updated.TTSVoice != "Harper" || updated.Temperature != 0.7 {
		t.Fatalf("unexpected bot after PUT: %+v", updated)
	}

	// A partial PUT without tts_enabled/tts_voice/temperature must preserve them.
	req = httptest.NewRequest(http.MethodPut, "/api/bots/"+bot.ID, strings.NewReader(`{"description":"new desc"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("partial PUT expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if !updated.TTSEnabled || updated.TTSVoice != "Harper" || updated.Temperature != 0.7 {
		t.Fatalf("partial PUT lost fields: %+v", updated)
	}

	// POST /api/bots/{id}/tts updates TTS fields in isolation.
	req = httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+"/tts", strings.NewReader(`{"tts_voice":"Zoey"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST tts expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if updated.TTSVoice != "Zoey" || !updated.TTSEnabled {
		t.Fatalf("unexpected bot after POST tts: %+v", updated)
	}
}

func TestCreateAndUpdateBotAvatarHead(t *testing.T) {
	srv, st, _ := newTTSStoreServer(t, nil, nil)
	ctx := context.Background()

	pod, err := st.CreatePod(ctx, model.Pod{Slug: "avatars", DisplayName: "Avatars"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// POST with "cyber" persists "cyber".
	req := httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/bots", strings.NewReader(`{"name":"cyber","avatar_head":"cyber"}`))
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST bot expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var bot model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &bot); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if bot.AvatarHead != model.AvatarHeadCyber {
		t.Fatalf("POST AvatarHead = %q, want %q", bot.AvatarHead, model.AvatarHeadCyber)
	}
	stored, err := st.GetBot(ctx, bot.ID)
	if err != nil || stored.AvatarHead != model.AvatarHeadCyber {
		t.Fatalf("stored AvatarHead = %q, %v", stored.AvatarHead, err)
	}

	// A partial PUT omitting avatar_head preserves "cyber".
	req = httptest.NewRequest(http.MethodPut, "/api/bots/"+bot.ID, strings.NewReader(`{"description":"new desc"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("partial PUT expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bot); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if bot.AvatarHead != model.AvatarHeadCyber {
		t.Fatalf("partial PUT lost AvatarHead: %q", bot.AvatarHead)
	}

	// PUT with "ratchet" updates to "ratchet".
	req = httptest.NewRequest(http.MethodPut, "/api/bots/"+bot.ID, strings.NewReader(`{"avatar_head":"ratchet"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT avatar_head expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bot); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if bot.AvatarHead != model.AvatarHeadRatchet {
		t.Fatalf("PUT AvatarHead = %q, want %q", bot.AvatarHead, model.AvatarHeadRatchet)
	}

	// Bogus values are rejected with 400 on both create and update.
	req = httptest.NewRequest(http.MethodPost, "/api/pods/"+pod.ID+"/bots", strings.NewReader(`{"name":"bogus","avatar_head":"bogus"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST bogus avatar_head expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPut, "/api/bots/"+bot.ID, strings.NewReader(`{"avatar_head":"bogus"}`))
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT bogus avatar_head expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if stored, err := st.GetBot(ctx, bot.ID); err != nil || stored.AvatarHead != model.AvatarHeadRatchet {
		t.Fatalf("bogus PUT changed stored AvatarHead = %q, %v", stored.AvatarHead, err)
	}
}

func TestListPodsLatestReplySeqLockedZeroes(t *testing.T) {
	srv, st, vt := newTTSStoreServer(t, nil, nil)
	ctx := context.Background()

	// Plain pod: final assistant reply sets a non-zero latest_reply_seq.
	plainPod, err := st.CreatePod(ctx, model.Pod{Slug: "plain", DisplayName: "Plain"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	plainBot, err := st.CreateBot(ctx, model.Bot{PodID: plainPod.ID, Name: "ops", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	plainReply, err := st.AppendMessage(ctx, model.Message{BotID: plainBot.ID, PodID: plainPod.ID, Role: "assistant", Content: "all done"})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	// Encrypted pod: reply while unlocked, then lock.
	dek, _ := vault.GenerateDEK()
	encPod, err := st.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	vt.UnlockPodWithDEK(encPod, dek)
	encBot, err := st.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot encrypted: %v", err)
	}
	encReply, err := st.AppendMessage(ctx, model.Message{BotID: encBot.ID, PodID: encPod.ID, Role: "assistant", Content: "secret result"})
	if err != nil {
		t.Fatalf("AppendMessage encrypted: %v", err)
	}
	vt.LockPod(encPod.ID)

	req := httptest.NewRequest(http.MethodGet, "/api/pods", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/pods expected 200, got %d", rec.Code)
	}
	var pods []model.PodWithDetails
	if err := json.Unmarshal(rec.Body.Bytes(), &pods); err != nil {
		t.Fatalf("decode pods: %v", err)
	}
	byID := map[string]model.PodWithDetails{}
	for _, p := range pods {
		byID[p.ID] = p
	}
	if got := byID[plainPod.ID].Bots[0].LatestReplySeq; got != plainReply.Seq {
		t.Fatalf("plain latest_reply_seq = %d, want %d", got, plainReply.Seq)
	}
	if got := len(byID[encPod.ID].Bots); got != 0 {
		t.Fatalf("locked encrypted pod lists %d bots, want 0", got)
	}

	// Unlocking re-exposes the bot with its real latest_reply_seq.
	vt.UnlockPodWithDEK(encPod, dek)
	req = httptest.NewRequest(http.MethodGet, "/api/pods", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/pods after unlock expected 200, got %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pods); err != nil {
		t.Fatalf("decode pods after unlock: %v", err)
	}
	byID = map[string]model.PodWithDetails{}
	for _, p := range pods {
		byID[p.ID] = p
	}
	if got := len(byID[encPod.ID].Bots); got != 1 {
		t.Fatalf("unlocked encrypted pod lists %d bots, want 1", got)
	}
	if got := byID[encPod.ID].Bots[0].LatestReplySeq; got != encReply.Seq {
		t.Fatalf("unlocked encrypted latest_reply_seq = %d, want %d", got, encReply.Seq)
	}
}

func TestEncryptedPodAndBotEnvHTTP(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "ratchet.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	const user = "ryan@rymcg.tech"

	// Seed a zero-knowledge Vault keypair with an Offline Recovery Key so the
	// encrypted Pod can be created and later unlocked without a hardware key.
	priv, pubB64, err := vault.GenerateVaultKeypair()
	if err != nil {
		t.Fatalf("GenerateVaultKeypair: %v", err)
	}
	salt, err := vault.GeneratePRFSalt()
	if err != nil {
		t.Fatalf("GeneratePRFSalt: %v", err)
	}
	recoveryKey, err := vault.GenerateRecoveryKey()
	if err != nil {
		t.Fatalf("GenerateRecoveryKey: %v", err)
	}
	recSalt, recWrap, err := vault.WrapVaultKeyWithRecovery(priv, user, recoveryKey)
	if err != nil {
		t.Fatalf("WrapVaultKeyWithRecovery: %v", err)
	}
	if err := st.SaveVaultConfig(context.Background(), model.VaultConfig{
		User: user, PublicKeyB64: pubB64, PRFSaltB64: salt,
		RecoverySaltB64: recSalt, RecoveryWrappedKey: recWrap,
	}); err != nil {
		t.Fatalf("SaveVaultConfig: %v", err)
	}

	vt := vault.New()
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		SandboxImage:         "ratchet-sandbox:latest",
		DefaultIdleReapS:     120,
		DefaultAutoLockS:     43200,
		DefaultContextTokens: 32768,
		DataDir:              filepath.Join(tmp, "data"),
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         &fakeSandbox{},
		Vault:           vt,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("X-Forwarded-User", user)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Create an encrypted Pod with env, then set the default bot's env.
	rec := doJSON(http.MethodPost, "/api/pods", map[string]any{
		"slug": "secret", "encrypted": true,
		"env": map[string]string{"API_TOKEN": "top-secret"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create encrypted pod: %d %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	if err := json.Unmarshal(rec.Body.Bytes(), &pod); err != nil {
		t.Fatalf("decode pod: %v", err)
	}
	if !pod.Encrypted || pod.Locked {
		t.Fatalf("unexpected created pod: %+v", pod)
	}

	botsRec := doJSON(http.MethodGet, "/api/pods/"+pod.ID+"/bots", nil)
	if botsRec.Code != http.StatusOK {
		t.Fatalf("list bots: %d %s", botsRec.Code, botsRec.Body.String())
	}
	var bots []model.Bot
	if err := json.Unmarshal(botsRec.Body.Bytes(), &bots); err != nil {
		t.Fatalf("decode bots: %v", err)
	}
	if len(bots) != 1 {
		t.Fatalf("expected 1 default bot, got %d", len(bots))
	}
	bot := bots[0]

	updRec := doJSON(http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
		"env":         map[string]string{"BOT_KEY": "bot-secret"},
		"tts_enabled": true,
	})
	if updRec.Code != http.StatusOK {
		t.Fatalf("update bot env: %d %s", updRec.Code, updRec.Body.String())
	}

	// 2. Unlocked reads return both secrets; raw SQLite holds only ciphertext.
	listRec := doJSON(http.MethodGet, "/api/pods", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list pods: %d %s", listRec.Code, listRec.Body.String())
	}
	var pods []model.PodWithDetails
	if err := json.Unmarshal(listRec.Body.Bytes(), &pods); err != nil {
		t.Fatalf("decode pods: %v", err)
	}
	var found model.PodWithDetails
	for _, p := range pods {
		if p.ID == pod.ID {
			found = p
		}
	}
	if found.Env["API_TOKEN"] != "top-secret" {
		t.Fatalf("unlocked pod env = %+v", found.Env)
	}
	var foundBot model.Bot
	for _, b := range found.Bots {
		if b.ID == bot.ID {
			foundBot = b
		}
	}
	if foundBot.Env["BOT_KEY"] != "bot-secret" {
		t.Fatalf("unlocked bot env = %+v", foundBot.Env)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	defer raw.Close()
	var podRaw, botRaw string
	if err := raw.QueryRow(`SELECT env_json FROM pods WHERE id = ?`, pod.ID).Scan(&podRaw); err != nil {
		t.Fatalf("raw pod env: %v", err)
	}
	if err := raw.QueryRow(`SELECT env_json FROM bots WHERE id = ?`, bot.ID).Scan(&botRaw); err != nil {
		t.Fatalf("raw bot env: %v", err)
	}
	for name, v := range map[string]string{"pod": podRaw, "bot": botRaw} {
		if !vault.IsEncryptedPodText(v) {
			t.Fatalf("%s env not encrypted: %q", name, v)
		}
		for _, leak := range []string{"API_TOKEN", "top-secret", "BOT_KEY", "bot-secret"} {
			if strings.Contains(v, leak) {
				t.Fatalf("%s env leaks %q: %q", name, leak, v)
			}
		}
	}

	// 3. Lock the Pod: bots and env are omitted everywhere, and bot endpoints reject.
	if rec := doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/lock", nil); rec.Code != http.StatusOK {
		t.Fatalf("lock pod: %d %s", rec.Code, rec.Body.String())
	}
	listRec = doJSON(http.MethodGet, "/api/pods", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("locked list pods: %d %s", listRec.Code, listRec.Body.String())
	}
	var lockedPods []model.PodWithDetails
	if err := json.Unmarshal(listRec.Body.Bytes(), &lockedPods); err != nil {
		t.Fatalf("decode locked pods: %v", err)
	}
	for _, p := range lockedPods {
		if p.ID == pod.ID {
			if len(p.Env) != 0 {
				t.Fatalf("locked list pods env = %+v", p.Env)
			}
			if len(p.Bots) != 0 {
				t.Fatalf("locked list pods lists %d bots, want 0", len(p.Bots))
			}
		}
	}
	getPodRec := doJSON(http.MethodGet, "/api/pods/"+pod.ID, nil)
	var lockedPod model.PodWithDetails
	if err := json.Unmarshal(getPodRec.Body.Bytes(), &lockedPod); err != nil {
		t.Fatalf("decode locked pod: %v", err)
	}
	if len(lockedPod.Env) != 0 {
		t.Fatalf("locked get pod env = %+v", lockedPod.Env)
	}
	if len(lockedPod.Bots) != 0 {
		t.Fatalf("locked get pod lists %d bots, want 0", len(lockedPod.Bots))
	}
	lockedBotsRec := doJSON(http.MethodGet, "/api/pods/"+pod.ID+"/bots", nil)
	if lockedBotsRec.Code != http.StatusOK {
		t.Fatalf("locked list pod bots: %d %s", lockedBotsRec.Code, lockedBotsRec.Body.String())
	}
	var lockedBots []model.Bot
	if err := json.Unmarshal(lockedBotsRec.Body.Bytes(), &lockedBots); err != nil {
		t.Fatalf("decode locked pod bots: %v", err)
	}
	if len(lockedBots) != 0 {
		t.Fatalf("locked list pod bots = %d, want 0", len(lockedBots))
	}
	if rec := doJSON(http.MethodGet, "/api/bots/"+bot.ID, nil); rec.Code != http.StatusLocked {
		t.Fatalf("locked get bot expected 423, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/bots", map[string]any{"name": "nope"}); rec.Code != http.StatusLocked {
		t.Fatalf("locked create bot expected 423, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Partial pod PUT omitting env succeeds while locked WITHOUT wiping ciphertext;
	//    bot PUTs are rejected outright (bots of a locked Pod aren't listed at all).
	if rec := doJSON(http.MethodPut, "/api/pods/"+pod.ID, map[string]any{"display_name": "Locked Rename"}); rec.Code != http.StatusOK {
		t.Fatalf("locked partial pod PUT: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"tts_enabled": false}); rec.Code != http.StatusLocked {
		t.Fatalf("locked partial bot PUT expected 423, got %d: %s", rec.Code, rec.Body.String())
	}
	var podRawAfter string
	if err := raw.QueryRow(`SELECT env_json FROM pods WHERE id = ?`, pod.ID).Scan(&podRawAfter); err != nil {
		t.Fatalf("raw pod env after partial PUT: %v", err)
	}
	if podRawAfter != podRaw {
		t.Fatalf("locked partial pod PUT wiped env: %q != %q", podRawAfter, podRaw)
	}

	// 5. Env-bearing PUTs while locked fail with 423.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/api/pods/" + pod.ID, map[string]any{"env": map[string]string{"X": "1"}}},
		{http.MethodPut, "/api/pods/" + pod.ID, map[string]any{"env": map[string]string{}}},
		{http.MethodPut, "/api/bots/" + bot.ID, map[string]any{"env": map[string]string{"X": "1"}}},
		{http.MethodPut, "/api/bots/" + bot.ID, map[string]any{"env": map[string]string{}}},
	} {
		if rec := doJSON(tc.method, tc.path, tc.body); rec.Code != http.StatusLocked {
			t.Fatalf("%s %s while locked expected 423, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 6. Unlock with the Offline Recovery Key; both secrets and the pod field edit
	//    made while locked are intact.
	unlockRec := doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/unlock", model.UnlockPodRequest{
		Method:      "recovery",
		RecoveryKey: recoveryKey,
	})
	if unlockRec.Code != http.StatusOK {
		t.Fatalf("unlock via recovery key: %d %s", unlockRec.Code, unlockRec.Body.String())
	}
	finalRec := doJSON(http.MethodGet, "/api/pods/"+pod.ID, nil)
	var finalPod model.PodWithDetails
	if err := json.Unmarshal(finalRec.Body.Bytes(), &finalPod); err != nil {
		t.Fatalf("decode final pod: %v", err)
	}
	if finalPod.Env["API_TOKEN"] != "top-secret" {
		t.Fatalf("final pod env = %+v", finalPod.Env)
	}
	if finalPod.DisplayName != "Locked Rename" {
		t.Fatalf("final pod display_name = %q, want %q", finalPod.DisplayName, "Locked Rename")
	}
	var finalBot model.Bot
	for _, b := range finalPod.Bots {
		if b.ID == bot.ID {
			finalBot = b
		}
	}
	if finalBot.Env["BOT_KEY"] != "bot-secret" {
		t.Fatalf("final bot env = %+v", finalBot.Env)
	}
	if !finalBot.TTSEnabled {
		t.Fatalf("final bot tts_enabled = false, want true")
	}

	// GET /api/pods, GET /api/pods/{podID}, and GET /api/pods/{podID}/bots all
	// list the single bot again with its decrypted env once unlocked.
	for _, tc := range []struct {
		name string
		path string
	}{
		{"list pods", "/api/pods"},
		{"get pod", "/api/pods/" + pod.ID},
		{"list pod bots", "/api/pods/" + pod.ID + "/bots"},
	} {
		rec := doJSON(http.MethodGet, tc.path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s after unlock expected 200, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		var gotBots []model.Bot
		switch tc.name {
		case "list pods":
			var ps []model.PodWithDetails
			if err := json.Unmarshal(rec.Body.Bytes(), &ps); err != nil {
				t.Fatalf("decode %s: %v", tc.name, err)
			}
			for _, pp := range ps {
				if pp.ID == pod.ID {
					gotBots = pp.Bots
				}
			}
		case "get pod":
			var pd model.PodWithDetails
			if err := json.Unmarshal(rec.Body.Bytes(), &pd); err != nil {
				t.Fatalf("decode %s: %v", tc.name, err)
			}
			gotBots = pd.Bots
		default:
			if err := json.Unmarshal(rec.Body.Bytes(), &gotBots); err != nil {
				t.Fatalf("decode %s: %v", tc.name, err)
			}
		}
		if len(gotBots) != 1 {
			t.Fatalf("%s after unlock lists %d bots, want 1", tc.name, len(gotBots))
		}
		if gotBots[0].Env["BOT_KEY"] != "bot-secret" {
			t.Fatalf("%s after unlock bot env = %+v", tc.name, gotBots[0].Env)
		}
	}
}

func TestSpeakBotMessageSummarizesAndCaches(t *testing.T) {
	const summary = "The deployment succeeded and the service is live."
	llm := &fakeSpeechLLM{content: summary}
	ft := &fakeTTS{enabled: true, defaultVoice: "Harper", pcm: []byte("PCM-BYTES")}
	srv, st, _ := newTTSStoreServer(t, ft, llm)
	ctx := context.Background()

	pod, err := st.CreatePod(ctx, model.Pod{Slug: "webapp", DisplayName: "Web App"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "ops", State: model.BotStateSleeping, Model: "Qwen4-35B-A3B"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	longContent := "Here is the full report.\n\n| Service | Status |\n|---|---|\n| web | ok |\n| db | ok |\n\n```go\nfmt.Println(\"deployed\")\n```\n\nThe rollout finished cleanly and everything is healthy."
	msg, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", Content: longContent})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	speakURL := "/api/bots/" + bot.ID + "/messages/" + fmt.Sprint(msg.Seq) + "/speech"

	req := httptest.NewRequest(http.MethodPost, speakURL, nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("speech expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if llm.CallCount() != 1 {
		t.Fatalf("LLM calls = %d, want 1", llm.CallCount())
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "audio/pcm") {
		t.Fatalf("content-type = %q", rec.Header().Get("Content-Type"))
	}
	if got, _ := url.PathUnescape(rec.Header().Get("X-TTS-Summary")); got != summary {
		t.Fatalf("X-TTS-Summary = %q, want %q", got, summary)
	}
	if rec.Header().Get("X-TTS-Voice") != "Harper" {
		t.Fatalf("X-TTS-Voice = %q", rec.Header().Get("X-TTS-Voice"))
	}
	if rec.Body.String() != "PCM-BYTES" {
		t.Fatalf("speech body = %q", rec.Body.String())
	}

	// Repeat call must hit the cache (no additional LLM calls) and re-stream PCM.
	req = httptest.NewRequest(http.MethodPost, speakURL, nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cached speech expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if llm.CallCount() != 1 {
		t.Fatalf("LLM calls after repeat = %d, want 1", llm.CallCount())
	}
	if rec.Body.String() != "PCM-BYTES" {
		t.Fatalf("cached speech body = %q", rec.Body.String())
	}
}

func TestSpeakBotMessageShortFastPath(t *testing.T) {
	llm := &fakeSpeechLLM{content: "should not be used"}
	ft := &fakeTTS{enabled: true, defaultVoice: "Harper", pcm: []byte("PCM-BYTES")}
	srv, st, _ := newTTSStoreServer(t, ft, llm)
	ctx := context.Background()

	pod, err := st.CreatePod(ctx, model.Pod{Slug: "webapp", DisplayName: "Web App"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "ops", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	msg, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", Content: "All tests passed."})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+"/messages/"+fmt.Sprint(msg.Seq)+"/speech", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("speech expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if llm.CallCount() != 0 {
		t.Fatalf("LLM calls = %d, want 0 (fast path)", llm.CallCount())
	}
	if rec.Body.String() != "PCM-BYTES" {
		t.Fatalf("speech body = %q", rec.Body.String())
	}
	if got, _ := url.PathUnescape(rec.Header().Get("X-TTS-Summary")); got != "All tests passed." {
		t.Fatalf("X-TTS-Summary = %q, want %q", got, "All tests passed.")
	}

	// Multi-line bold / multi-sentence joke also takes the verbatim fast path
	// with 0 LLM calls and preserves the full punchline.
	jokeMsg, err := st.AppendMessage(ctx, model.Message{
		BotID:   bot.ID,
		PodID:   pod.ID,
		Role:    "assistant",
		Content: "Knock, knock!\nWho's there?\nLettuce.\nLettuce who?\n**Lettuce in, it's cold out here!**",
	})
	if err != nil {
		t.Fatalf("AppendMessage joke: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+"/messages/"+fmt.Sprint(jokeMsg.Seq)+"/speech", nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("joke speech expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if llm.CallCount() != 0 {
		t.Fatalf("joke LLM calls = %d, want 0 (fast path)", llm.CallCount())
	}
	wantJoke := "Knock, knock! Who's there? Lettuce. Lettuce who? Lettuce in, it's cold out here!"
	if got, _ := url.PathUnescape(rec.Header().Get("X-TTS-Summary")); got != wantJoke {
		t.Fatalf("joke X-TTS-Summary = %q, want %q", got, wantJoke)
	}
}

func TestSpeakBotMessageLockedPodReturns423(t *testing.T) {
	const summary = "The secret was applied successfully."
	llm := &fakeSpeechLLM{content: summary}
	ft := &fakeTTS{enabled: true, defaultVoice: "Harper", pcm: []byte("PCM-BYTES")}
	srv, st, vt := newTTSStoreServer(t, ft, llm)
	ctx := context.Background()

	dek, _ := vault.GenerateDEK()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "agent", State: model.BotStateSleeping, Model: "Qwen4-35B-A3B"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	longContent := "The secret report follows.\n\n| Key | Value |\n|---|---|\n| token | abc |\n\n```\nsecret code\n```\n\nEverything is applied."
	msg, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", Content: longContent})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	speakURL := "/api/bots/" + bot.ID + "/messages/" + fmt.Sprint(msg.Seq) + "/speech"
	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	// Cache the summary while unlocked.
	req := httptest.NewRequest(http.MethodPost, speakURL, nil)
	authHdr(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlocked speech expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if llm.CallCount() != 1 {
		t.Fatalf("LLM calls = %d, want 1", llm.CallCount())
	}

	// Lock, then the same request must return 423 even though it was cached.
	vt.LockPod(pod.ID)
	req = httptest.NewRequest(http.MethodPost, speakURL, nil)
	authHdr(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked speech expected 423, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestArchiveKeyringEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	const user = "ryan@rymcg.tech"
	if err := st.SaveVaultConfig(context.Background(), model.VaultConfig{
		User:               user,
		PublicKeyB64:       "pub-key-b64",
		PRFSaltB64:         "prf-salt-b64",
		RecoverySaltB64:    "rec-salt-b64",
		RecoveryWrappedKey: "rec-wrapped-key",
	}); err != nil {
		t.Fatalf("SaveVaultConfig: %v", err)
	}
	if _, err := st.CreateWebAuthnCredential(context.Background(), model.WebAuthnCredential{
		User:             user,
		Name:             "YubiKey 5",
		CredentialIDB64:  "cred-abc-123",
		PublicKeyAlg:     -7,
		PublicKeyB64:     "pkix-b64",
		PRFSaltB64:       "prf-salt-b64",
		WrappedKey:       "prf-wrapped-vault-key",
		UserVerification: "required",
		Transports:       []string{"usb", "nfc"},
	}); err != nil {
		t.Fatalf("CreateWebAuthnCredential: %v", err)
	}

	cfg := config.Config{
		AuthMode:       "proxy",
		AuthUserHeader: "X-Forwarded-User",
		WebAuthnRPID:   "ratchet.example.com",
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         newFakeSandbox(),
		Vault:           vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/security/archive-keyring", nil)
	req.Header.Set("X-Forwarded-User", user)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive-keyring expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want %q", cc, "private, no-store")
	}

	var resp model.ArchiveKeyringResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode archive-keyring: %v", err)
	}
	if !resp.VaultInitialized || resp.User != user || resp.RPID != cfg.WebAuthnRPID {
		t.Fatalf("unexpected keyring meta: %+v", resp)
	}
	if resp.PublicKeyB64 != "pub-key-b64" || resp.PRFSaltB64 != "prf-salt-b64" {
		t.Fatalf("unexpected keyring pub/salt: %+v", resp)
	}
	if resp.RecoverySaltB64 != "rec-salt-b64" || resp.RecoveryWrappedKey != "rec-wrapped-key" {
		t.Fatalf("unexpected recovery slot: %+v", resp)
	}
	if resp.PBKDF2Iter != 100000 {
		t.Fatalf("pbkdf2_iter = %d, want 100000", resp.PBKDF2Iter)
	}
	if len(resp.Credentials) != 1 {
		t.Fatalf("credentials = %d, want 1", len(resp.Credentials))
	}
	c := resp.Credentials[0]
	if c.CredentialIDB64 != "cred-abc-123" || c.WrappedKey != "prf-wrapped-vault-key" || c.UserVerification != "required" {
		t.Fatalf("unexpected credential: %+v", c)
	}
	if len(c.Transports) != 2 || c.Transports[0] != "usb" || c.Transports[1] != "nfc" {
		t.Fatalf("unexpected transports: %+v", c.Transports)
	}
}

type fakeImageGen struct {
	lastReq     model.ImageGenRequest
	result      model.ImageGenResult
	models      []string
	recommended string
	err         error
}

func (f *fakeImageGen) Generate(ctx context.Context, req model.ImageGenRequest) (model.ImageGenResult, error) {
	f.lastReq = req
	return f.result, f.err
}

func (f *fakeImageGen) ListModels(ctx context.Context, baseURL, apiKey string) ([]string, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	if len(f.models) > 0 {
		return f.models, f.recommended, nil
	}
	return []string{"dall-e-3", "dall-e-2"}, "dall-e-3", nil
}

var serverTestPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}

func TestAccountImageSettingsMaskingAndPreserveKey(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	defer st.Close()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	do := func(method, path, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	decode := func(rec *httptest.ResponseRecorder) model.AccountImageSettingsResponse {
		var r model.AccountImageSettingsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
			t.Fatalf("decode: %v (body=%s)", err, rec.Body.String())
		}
		return r
	}

	rec := do(http.MethodGet, "/api/account/image-settings", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	if r := decode(rec); r.Enabled || r.HasAPIKey || r.APIKeyHint != "" {
		t.Fatalf("unexpected initial settings: %+v", r)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q", cc)
	}

	rec = do(http.MethodPut, "/api/account/image-settings", `{"image_base_url":"https://api.openai.com/v1","image_model":"gpt-image-1","image_api_key":"sk-abcdef1234"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body.String())
	}
	r := decode(rec)
	if !r.Enabled || !r.HasAPIKey || r.APIKeyHint != "sk-…1234" {
		t.Fatalf("unexpected PUT settings: %+v", r)
	}
	if strings.Contains(rec.Body.String(), "sk-abcdef1234") {
		t.Fatalf("raw key leaked: %s", rec.Body.String())
	}

	rec = do(http.MethodPut, "/api/account/image-settings", `{"image_base_url":"https://api.openai.com/v2"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT preserve: %d %s", rec.Code, rec.Body.String())
	}
	r = decode(rec)
	if !r.HasAPIKey || r.APIKeyHint != "sk-…1234" {
		t.Fatalf("key should be preserved: %+v", r)
	}

	rec = do(http.MethodPut, "/api/account/image-settings", `{"clear_api_key":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT clear: %d %s", rec.Code, rec.Body.String())
	}
	r = decode(rec)
	if r.HasAPIKey || r.APIKeyHint != "" {
		t.Fatalf("key should be cleared: %+v", r)
	}

	rec = do(http.MethodGet, "/api/account/image-settings", "")
	r = decode(rec)
	if r.HasAPIKey || strings.Contains(rec.Body.String(), "sk-abcdef1234") {
		t.Fatalf("GET leaked or still has key: %+v / %s", r, rec.Body.String())
	}

	// Invalid base URL is rejected.
	rec = do(http.MethodPut, "/api/account/image-settings", `{"image_base_url":"ftp://nope"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT invalid base url: %d %s", rec.Code, rec.Body.String())
	}

	// Model discovery endpoint lists filtered image models and auto-selects default on PUT when image_model omitted.
	upstreamModels := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-discover-9999" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"dall-e-2"},{"id":"dall-e-3"}]}`))
	}))
	defer upstreamModels.Close()

	rec = do(http.MethodPost, "/api/account/image-settings/models", fmt.Sprintf(`{"image_base_url":%q,"image_api_key":"sk-discover-9999"}`, upstreamModels.URL))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST models: %d %s", rec.Code, rec.Body.String())
	}
	var mresp model.AccountImageModelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &mresp); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	if mresp.Recommended != "dall-e-3" || len(mresp.Models) != 2 || mresp.Models[0] != "dall-e-3" {
		t.Fatalf("unexpected models response: %+v", mresp)
	}

	rec = do(http.MethodPut, "/api/account/image-settings", fmt.Sprintf(`{"image_base_url":%q,"image_api_key":"sk-discover-9999"}`, upstreamModels.URL))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT auto-select model: %d %s", rec.Code, rec.Body.String())
	}
	if r := decode(rec); r.ImageModel != "dall-e-3" {
		t.Fatalf("expected auto-selected image_model dall-e-3, got %+v", r)
	}
}

func TestAccountTTSPronunciationsAndSpeakSubstitution(t *testing.T) {
	ft := &fakeTTS{enabled: true, defaultVoice: "Harper", pcm: []byte("PCM-BYTES")}
	srv, st, _ := newTTSStoreServer(t, ft, nil)
	ctx := context.Background()

	do := func(method, path, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	decodePron := func(rec *httptest.ResponseRecorder) model.AccountTTSPronunciationsResponse {
		var r model.AccountTTSPronunciationsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
			t.Fatalf("decode: %v (body=%s)", err, rec.Body.String())
		}
		return r
	}

	// 1. Initial GET returns the built-in defaults with is_custom=false.
	rec := do(http.MethodGet, "/api/account/tts-pronunciations", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q", cc)
	}
	r := decodePron(rec)
	if r.IsCustom {
		t.Fatalf("initial is_custom = true")
	}
	if len(r.Rules) != 2 || r.Rules[0].Term != "doctl" || r.Rules[0].Spoken != "Doe cuttle" ||
		r.Rules[1].Term != "d.rymcg.tech" || r.Rules[1].Spoken != "D dot rye mik Jee dot tech" {
		t.Fatalf("initial rules = %+v", r.Rules)
	}
	if len(r.Defaults) != 2 || r.Defaults[0].Spoken != "Doe cuttle" {
		t.Fatalf("initial defaults = %+v", r.Defaults)
	}

	// 2. POST /api/tts/speak applies pronunciations to the synthesized text.
	rec = do(http.MethodPost, "/api/tts/speak", `{"text":"Deploy with doctl to d.rymcg.tech."}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("speak: %d %s", rec.Code, rec.Body.String())
	}
	if ft.lastReq.Text != "Deploy with Doe cuttle to D dot rye mik Jee dot tech." {
		t.Fatalf("speak text = %q", ft.lastReq.Text)
	}

	// 3. skip_pronunciations leaves the text untouched.
	rec = do(http.MethodPost, "/api/tts/speak", `{"text":"doctl","skip_pronunciations":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("speak skip: %d %s", rec.Code, rec.Body.String())
	}
	if ft.lastReq.Text != "doctl" {
		t.Fatalf("speak skip text = %q", ft.lastReq.Text)
	}

	// 4. PUT pronunciations: remove doctl, keep d.rymcg.tech, add kubectl.
	rec = do(http.MethodPut, "/api/account/tts-pronunciations", `{"rules":[{"term":"d.rymcg.tech","spoken":"D dot rye mik Jee dot tech"},{"term":"kubectl","spoken":"KUBE-CONTROL"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT pronunciations: %d %s", rec.Code, rec.Body.String())
	}
	r = decodePron(rec)
	if !r.IsCustom {
		t.Fatalf("PUT pronunciations is_custom = false")
	}
	if len(r.Rules) != 2 || r.Rules[0].Term != "d.rymcg.tech" || r.Rules[1].Term != "kubectl" {
		t.Fatalf("PUT pronunciations rules = %+v", r.Rules)
	}
	rec = do(http.MethodPost, "/api/tts/speak", `{"text":"doctl kubectl"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("speak after PUT: %d %s", rec.Code, rec.Body.String())
	}
	if ft.lastReq.Text != "doctl KUBE-CONTROL" {
		t.Fatalf("speak after PUT text = %q", ft.lastReq.Text)
	}

	// 5. Neither account route clobbers the other's persisted fields.
	rec = do(http.MethodPut, "/api/account/image-settings", `{"image_base_url":"https://api.openai.com/v1","image_model":"gpt-image-1","image_api_key":"sk-abcdef1234"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT image-settings: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPut, "/api/account/tts-pronunciations", `{"rules":[{"term":"kubectl","spoken":"KUBE-CONTROL"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT pronunciations 2: %d %s", rec.Code, rec.Body.String())
	}
	us, err := st.GetUserSettings(ctx, "ryan@rymcg.tech")
	if err != nil || us == nil {
		t.Fatalf("GetUserSettings: %+v, %v", us, err)
	}
	if us.ImageAPIKey != "sk-abcdef1234" {
		t.Fatalf("image_api_key clobbered by pronunciations PUT: %q", us.ImageAPIKey)
	}
	if !strings.Contains(us.TTSPronunciationsJSON, "kubectl") {
		t.Fatalf("tts_pronunciations_json = %q", us.TTSPronunciationsJSON)
	}

	rec = do(http.MethodPut, "/api/account/image-settings", `{"image_base_url":"https://api.openai.com/v2","image_model":"m"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT image-settings 2: %d %s", rec.Code, rec.Body.String())
	}
	us, _ = st.GetUserSettings(ctx, "ryan@rymcg.tech")
	if !strings.Contains(us.TTSPronunciationsJSON, "kubectl") {
		t.Fatalf("tts_pronunciations_json clobbered by image-settings PUT: %q", us.TTSPronunciationsJSON)
	}
	if us.ImageAPIKey != "sk-abcdef1234" {
		t.Fatalf("image_api_key not preserved by image-settings partial PUT: %q", us.ImageAPIKey)
	}

	// 6. Empty rules delete ALL defaults and persist is_custom=true, rules=[].
	rec = do(http.MethodPut, "/api/account/tts-pronunciations", `{"rules":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT empty rules: %d %s", rec.Code, rec.Body.String())
	}
	r = decodePron(rec)
	if !r.IsCustom {
		t.Fatalf("empty rules is_custom = false")
	}
	if r.Rules == nil || len(r.Rules) != 0 {
		t.Fatalf("empty rules rules = %#v", r.Rules)
	}
	rec = do(http.MethodGet, "/api/account/tts-pronunciations", "")
	r = decodePron(rec)
	if !r.IsCustom || len(r.Rules) != 0 {
		t.Fatalf("empty rules GET = %+v", r)
	}
	rec = do(http.MethodPost, "/api/tts/speak", `{"text":"doctl"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("speak empty rules: %d %s", rec.Code, rec.Body.String())
	}
	if ft.lastReq.Text != "doctl" {
		t.Fatalf("speak empty rules text = %q", ft.lastReq.Text)
	}

	// 7. reset_defaults restores is_custom=false and the 2 built-in defaults.
	rec = do(http.MethodPut, "/api/account/tts-pronunciations", `{"reset_defaults":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT reset_defaults: %d %s", rec.Code, rec.Body.String())
	}
	r = decodePron(rec)
	if r.IsCustom {
		t.Fatalf("reset_defaults is_custom = true")
	}
	if len(r.Rules) != 2 || r.Rules[0].Term != "doctl" || r.Rules[1].Term != "d.rymcg.tech" {
		t.Fatalf("reset_defaults rules = %+v", r.Rules)
	}
}

func TestBotGoldeneyeAvatarConfigAndGenerateTextureEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	defer st.Close()
	ctx := context.Background()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "art", DisplayName: "Art", CreatedBy: "ryan@rymcg.tech"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "painter", DisplayName: "Painter", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	fig := &fakeImageGen{result: model.ImageGenResult{Data: serverTestPNG, MIME: "image/png"}}
	sb := newFakeSandbox()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		ImageGen:        fig,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	do := func(method, path, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	rec := do(http.MethodPut, "/api/bots/"+bot.ID, `{"avatar_head":"goldeneye","avatar_config":"{\"shape\":\"oval\"}"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT bot: %d %s", rec.Code, rec.Body.String())
	}
	var updated model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode bot: %v", err)
	}
	if updated.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("avatar_head = %q", updated.AvatarHead)
	}
	if !strings.Contains(updated.AvatarConfig, "oval") {
		t.Fatalf("avatar_config = %q", updated.AvatarConfig)
	}

	if err := st.UpsertUserSettings(ctx, model.UserSettings{User: "ryan@rymcg.tech", ImageBaseURL: "http://img:8080/v1", ImageAPIKey: "sk-test"}); err != nil {
		t.Fatalf("UpsertUserSettings: %v", err)
	}

	body := `{"prompt":"a blue-skinned alien","shape":"oval","eye_color":"#617d89","template_data_url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(serverTestPNG) + `"}`
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/generate-texture", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST generate-texture: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Bot        model.Bot `json:"bot"`
		Path       string    `json:"path"`
		TextureURL string    `json:"texture_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode generate-texture: %v", err)
	}
	if resp.Bot.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("bot avatar_head = %q", resp.Bot.AvatarHead)
	}
	if !strings.Contains(resp.Bot.AvatarConfig, "texture") || !strings.Contains(resp.Bot.AvatarConfig, "oval") || !strings.Contains(resp.Bot.AvatarConfig, "#617d89") {
		t.Fatalf("bot avatar_config = %q", resp.Bot.AvatarConfig)
	}
	wantPath := "/workspace/bots/painter/goldeneye-texture.png"
	if resp.Path != wantPath {
		t.Fatalf("path = %q, want %q", resp.Path, wantPath)
	}
	if !strings.Contains(resp.TextureURL, "goldeneye-texture.png") {
		t.Fatalf("texture_url = %q", resp.TextureURL)
	}
	if got := sb.uploadedFiles[pod.ID+":"+wantPath]; string(got) != string(serverTestPNG) {
		t.Fatalf("workspace file = %x", got)
	}
	if string(fig.lastReq.ReferenceImage) != string(serverTestPNG) {
		t.Fatalf("reference image = %x", fig.lastReq.ReferenceImage)
	}
	if !strings.Contains(fig.lastReq.Prompt, "GOLDENEYE_UV_V1") {
		t.Fatalf("prompt not wrapped: %q", fig.lastReq.Prompt)
	}
	if fig.lastReq.Size != "1024x1024" {
		t.Fatalf("size = %q", fig.lastReq.Size)
	}
}

func TestBotGoldeneyeGenerateTorsoTextureEndpoint(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	defer st.Close()
	ctx := context.Background()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "torso", DisplayName: "Torso", CreatedBy: "ryan@rymcg.tech"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coat", DisplayName: "Coat", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	fig := &fakeImageGen{result: model.ImageGenResult{
		Data:          serverTestPNG,
		MIME:          "image/png",
		RevisedPrompt: "a revised torso prompt",
		Model:         "gpt-image-1",
	}}
	sb := newFakeSandbox()
	hub := &fakeHub{}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		ImageGen:        fig,
		Hub:             hub,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	do := func(method, path, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	if err := st.UpsertUserSettings(ctx, model.UserSettings{User: "ryan@rymcg.tech", ImageBaseURL: "http://img:8080/v1", ImageAPIKey: "sk-test"}); err != nil {
		t.Fatalf("UpsertUserSettings: %v", err)
	}

	// Empty prompt is rejected.
	if rec := do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/generate-torso-texture", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty prompt: %d %s", rec.Code, rec.Body.String())
	}

	// Full generation with torso_style="trenchcoat".
	rec := do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/generate-torso-texture", `{"prompt":"a weathered black trenchcoat over a ribbed grey turtleneck","torso_style":"trenchcoat"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST generate-torso-texture: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK            bool   `json:"ok"`
		Path          string `json:"path"`
		TextureURL    string `json:"texture_url"`
		RevisedPrompt string `json:"revised_prompt"`
		Model         string `json:"model"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode generate-torso-texture: %v", err)
	}
	if !resp.OK {
		t.Fatalf("ok = false")
	}
	wantPath := "/workspace/bots/coat/goldeneye-torso.png"
	if resp.Path != wantPath {
		t.Fatalf("path = %q, want %q", resp.Path, wantPath)
	}
	if !strings.Contains(resp.TextureURL, "goldeneye-torso.png") {
		t.Fatalf("texture_url = %q", resp.TextureURL)
	}
	if resp.RevisedPrompt != "a revised torso prompt" || resp.Model != "gpt-image-1" {
		t.Fatalf("revised_prompt/model = %q / %q", resp.RevisedPrompt, resp.Model)
	}

	// Generated bytes were written to the workspace.
	if got := sb.uploadedFiles[pod.ID+":"+wantPath]; string(got) != string(serverTestPNG) {
		t.Fatalf("workspace torso file = %x", got)
	}
	// Prompt wrapped, high fidelity, 1024, and a default Go torso template.
	if !strings.Contains(fig.lastReq.Prompt, "GOLDENEYE_TORSO_UV_V1") {
		t.Fatalf("prompt not wrapped: %q", fig.lastReq.Prompt)
	}
	if fig.lastReq.InputFidelity != "high" {
		t.Fatalf("InputFidelity = %q, want high", fig.lastReq.InputFidelity)
	}
	if fig.lastReq.Size != "1024x1024" {
		t.Fatalf("size = %q", fig.lastReq.Size)
	}
	if len(fig.lastReq.ReferenceImage) == 0 {
		t.Fatalf("ReferenceImage empty; want default torso template")
	}
	if _, err := png.Decode(bytes.NewReader(fig.lastReq.ReferenceImage)); err != nil {
		t.Fatalf("default torso ReferenceImage is not a valid PNG: %v", err)
	}

	// Bot switched to goldeneye with torsoTexture + torsoStyle in avatar_config.
	got, err := st.GetBot(ctx, bot.ID)
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("avatar_head = %q, want goldeneye", got.AvatarHead)
	}
	if !strings.Contains(got.AvatarConfig, "torsoTexture") || !strings.Contains(got.AvatarConfig, "trenchcoat") {
		t.Fatalf("avatar_config = %q", got.AvatarConfig)
	}

	// torso_style="auto" deletes torsoStyle while still setting torsoTexture.
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/generate-torso-texture", `{"prompt":"a plain grey coat","torso_style":"auto"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST generate-torso-texture auto: %d %s", rec.Code, rec.Body.String())
	}
	got, err = st.GetBot(ctx, bot.ID)
	if err != nil {
		t.Fatalf("GetBot (auto): %v", err)
	}
	var cfgMap map[string]any
	if err := json.Unmarshal([]byte(got.AvatarConfig), &cfgMap); err != nil {
		t.Fatalf("avatar_config invalid: %v", err)
	}
	if _, exists := cfgMap["torsoStyle"]; exists {
		t.Fatalf("torsoStyle should be deleted for auto, got %v", cfgMap["torsoStyle"])
	}
	if _, exists := cfgMap["torsoTexture"]; !exists {
		t.Fatalf("torsoTexture missing after auto: %v", cfgMap)
	}

	// A bot_updated SSE event was published.
	saw := false
	for _, ev := range hub.events() {
		if ev.Type == "bot_updated" && ev.BotID == bot.ID {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("expected bot_updated SSE event")
	}
}

func TestBotGoldeneyeAlignTextureAndGenerateAlignment(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	defer st.Close()
	ctx := context.Background()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "art2", DisplayName: "Art2", CreatedBy: "ryan@rymcg.tech"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "sculptor", DisplayName: "Sculptor", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	// A real, decodable face-pelt PNG so alignment succeeds.
	templatePNG, err := imagegen.RenderGoldeneyeUVTemplatePNG(1024)
	if err != nil {
		t.Fatalf("RenderGoldeneyeUVTemplatePNG: %v", err)
	}

	sb := newFakeSandbox()
	sb.bytes["/workspace/textures/source.png"] = templatePNG
	fig := &fakeImageGen{result: model.ImageGenResult{Data: templatePNG, MIME: "image/png"}}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		ImageGen:        fig,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	do := func(method, path, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	if err := st.UpsertUserSettings(ctx, model.UserSettings{User: "ryan@rymcg.tech", ImageBaseURL: "http://img:8080/v1", ImageAPIKey: "sk-test"}); err != nil {
		t.Fatalf("UpsertUserSettings: %v", err)
	}

	// 1. POST /api/bots/{botID}/avatar/align-texture with an explicit path.
	rec := do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/align-texture", `{"path":"/workspace/textures/source.png"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST align-texture: %d %s", rec.Code, rec.Body.String())
	}
	var alignResp struct {
		Bot              model.Bot `json:"bot"`
		Path             string    `json:"path"`
		TextureURL       string    `json:"texture_url"`
		AlignMethod      string    `json:"align_method"`
		DetectedEyeColor string    `json:"detected_eye_color"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &alignResp); err != nil {
		t.Fatalf("decode align-texture: %v", err)
	}
	if alignResp.Bot.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("avatar_head = %q, want goldeneye", alignResp.Bot.AvatarHead)
	}
	if !strings.Contains(alignResp.TextureURL, "goldeneye-texture.png") {
		t.Fatalf("texture_url = %q", alignResp.TextureURL)
	}
	if alignResp.AlignMethod == "" || alignResp.DetectedEyeColor == "" {
		t.Fatalf("align metadata missing: method=%q eye=%q", alignResp.AlignMethod, alignResp.DetectedEyeColor)
	}
	wantPath := "/workspace/bots/sculptor/goldeneye-texture.png"
	if got := sb.uploadedFiles[pod.ID+":"+wantPath]; len(got) == 0 {
		t.Fatalf("aligned texture not written")
	} else if _, err := png.Decode(bytes.NewReader(got)); err != nil {
		t.Fatalf("aligned texture is not a valid PNG: %v", err)
	}

	// 2. POST generate-texture with no template_data_url: default Go reference
	// template is populated and InputFidelity: "high" is passed.
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/generate-texture", `{"prompt":"a blue-skinned alien","shape":"oval"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST generate-texture: %d %s", rec.Code, rec.Body.String())
	}
	if fig.lastReq.InputFidelity != "high" {
		t.Fatalf("InputFidelity = %q, want high", fig.lastReq.InputFidelity)
	}
	if len(fig.lastReq.ReferenceImage) == 0 {
		t.Fatalf("ReferenceImage empty; want default Go template")
	}
	if _, err := png.Decode(bytes.NewReader(fig.lastReq.ReferenceImage)); err != nil {
		t.Fatalf("default ReferenceImage is not a valid PNG: %v", err)
	}
	var genResp struct {
		AlignMethod      string `json:"align_method"`
		DetectedEyeColor string `json:"detected_eye_color"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &genResp); err != nil {
		t.Fatalf("decode generate-texture: %v", err)
	}
	if genResp.AlignMethod == "" || genResp.DetectedEyeColor == "" {
		t.Fatalf("generate-texture align metadata missing: method=%q eye=%q", genResp.AlignMethod, genResp.DetectedEyeColor)
	}
	if got := sb.uploadedFiles[pod.ID+":"+wantPath]; len(got) == 0 {
		t.Fatalf("aligned generated texture not written")
	} else if _, err := png.Decode(bytes.NewReader(got)); err != nil {
		t.Fatalf("aligned generated texture is not a valid PNG: %v", err)
	}
}

// fakeHub is a minimal model.EventBroadcaster for route tests.
type fakeHub struct {
	mu   sync.Mutex
	evts []model.SSEEvent
}

func (f *fakeHub) Publish(ev model.SSEEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evts = append(f.evts, ev)
}

func (f *fakeHub) Subscribe() (<-chan model.SSEEvent, func()) {
	return make(chan model.SSEEvent), func() {}
}

func (f *fakeHub) events() []model.SSEEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.SSEEvent(nil), f.evts...)
}

func TestSecretAlertAndBuiltinPromptEndpoints(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: tmp, MaxBotHops: 12}
	fa := &fakeActor{st: st}
	sb := newFakeSandbox()
	hub := &fakeHub{}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		Hub:             hub,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	authHeader := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "sec-pod", DisplayName: "Sec"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(context.Background(), model.Bot{ID: "bot-sec", PodID: pod.ID, Name: "sec", DisplayName: "Sec", State: model.BotStateWaitingInput})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	// 1. POST /api/bots/{botID}/secret -> 200 secret_response.
	secBody := `{"secret_id":"sec-12345678","value":"dop_v1_SUPER_SECRET_TOKEN_999"}`
	req := httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+"/secret", strings.NewReader(secBody))
	authHeader(req)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("secret submit expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	var secretMsg model.Message
	if err := json.Unmarshal(rec.Body.Bytes(), &secretMsg); err != nil {
		t.Fatalf("decode secret response: %v", err)
	}
	if secretMsg.EventType != model.EventSecretResponse {
		t.Fatalf("expected secret_response, got %+v", secretMsg)
	}

	// 2. POST /api/bots/{botID}/alerts/{alertID}/dismiss -> 200 + system message + broadcast.
	req = httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+"/alerts/al-abc12345/dismiss", nil)
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("alert dismiss expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var dismissed model.Message
	if err := json.Unmarshal(rec.Body.Bytes(), &dismissed); err != nil {
		t.Fatalf("decode dismissed message: %v", err)
	}
	if dismissed.Role != "system" || dismissed.EventType != model.EventAlertDismissed {
		t.Fatalf("unexpected dismissed message: %+v", dismissed)
	}
	if !strings.Contains(dismissed.Content, `alert_id="al-abc12345"`) || !strings.Contains(dismissed.Content, `type="alert_dismissed"`) {
		t.Fatalf("dismissed content malformed: %q", dismissed.Content)
	}
	sawMessageCreated := false
	for _, ev := range hub.events() {
		if ev.Type == "message_created" && ev.BotID == bot.ID {
			sawMessageCreated = true
		}
	}
	if !sawMessageCreated {
		t.Fatal("expected message_created broadcast for alert dismissal")
	}

	// 3. GET builtin-system-prompt with bot_id.
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/builtin-system-prompt?bot_id="+bot.ID, nil)
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("builtin prompt expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var bp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &bp); err != nil {
		t.Fatalf("decode builtin prompt: %v", err)
	}
	if bp["builtin_prompt"] == "" {
		t.Fatal("builtin_prompt must be non-empty")
	}

	// 4. GET builtin-system-prompt without bot_id (New Bot modal).
	req = httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/builtin-system-prompt", nil)
	authHeader(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("builtin prompt (no bot) expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	bp = map[string]string{}
	if err := json.Unmarshal(rec.Body.Bytes(), &bp); err != nil {
		t.Fatalf("decode builtin prompt (no bot): %v", err)
	}
	if bp["builtin_prompt"] == "" {
		t.Fatal("builtin_prompt (no bot) must be non-empty")
	}
}

func TestReorderPodsAndBotsEndpoints(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: tmp, MaxBotHops: 12, DefaultContextTokens: 32768}
	fa := &fakeActor{st: st}
	sb := newFakeSandbox()
	hub := &fakeHub{}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		Hub:             hub,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHeader := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rd)
		authHeader(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Create three pods via the API.
	var pods []model.Pod
	for _, slug := range []string{"alpha", "beta", "gamma"} {
		rec := do(http.MethodPost, "/api/pods", map[string]any{"slug": slug, "display_name": slug})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create pod %s: %d %s", slug, rec.Code, rec.Body.String())
		}
		var p model.Pod
		_ = json.Unmarshal(rec.Body.Bytes(), &p)
		pods = append(pods, p)
	}

	// Reorder pods: gamma, alpha, beta.
	rec := do(http.MethodPut, "/api/pods/order", model.ReorderPodsRequest{PodIDs: []string{pods[2].ID, pods[0].ID, pods[1].ID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/pods/order: %d %s", rec.Code, rec.Body.String())
	}

	// Empty pod_ids -> 400.
	rec = do(http.MethodPut, "/api/pods/order", model.ReorderPodsRequest{PodIDs: []string{}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty pod_ids expected 400, got %d", rec.Code)
	}

	// GET /api/pods reflects the new order.
	listRec := do(http.MethodGet, "/api/pods", nil)
	var detail []model.PodWithDetails
	_ = json.Unmarshal(listRec.Body.Bytes(), &detail)
	if len(detail) != 3 || detail[0].ID != pods[2].ID || detail[1].ID != pods[0].ID || detail[2].ID != pods[1].ID {
		t.Fatalf("pod order = %+v", detail)
	}

	// SSE pods_reordered broadcast.
	sawPodsReordered := false
	for _, ev := range hub.events() {
		if ev.Type == "pods_reordered" {
			sawPodsReordered = true
		}
	}
	if !sawPodsReordered {
		t.Fatal("expected pods_reordered SSE event")
	}

	// Create a second bot in pods[0] and reorder them.
	rec = do(http.MethodPost, "/api/pods/"+pods[0].ID+"/bots", map[string]any{"name": "second", "display_name": "Second"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create second bot: %d %s", rec.Code, rec.Body.String())
	}
	var second model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &second)

	firstRec := do(http.MethodGet, "/api/pods/"+pods[0].ID+"/bots", nil)
	var podBots []model.Bot
	_ = json.Unmarshal(firstRec.Body.Bytes(), &podBots)
	if len(podBots) != 2 {
		t.Fatalf("expected 2 bots in pod, got %d", len(podBots))
	}
	var firstID string
	for _, b := range podBots {
		if b.ID != second.ID {
			firstID = b.ID
		}
	}

	rec = do(http.MethodPut, "/api/pods/"+pods[0].ID+"/bots/order", model.ReorderPodBotsRequest{BotIDs: []string{second.ID, firstID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT bots/order: %d %s", rec.Code, rec.Body.String())
	}

	afterRec := do(http.MethodGet, "/api/pods/"+pods[0].ID+"/bots", nil)
	var after []model.Bot
	_ = json.Unmarshal(afterRec.Body.Bytes(), &after)
	if len(after) != 2 || after[0].ID != second.ID || after[1].ID != firstID {
		t.Fatalf("bot order after reorder = %+v", after)
	}

	sawBotsReordered := false
	for _, ev := range hub.events() {
		if ev.Type == "bots_reordered" && ev.PodID == pods[0].ID {
			sawBotsReordered = true
		}
	}
	if !sawBotsReordered {
		t.Fatal("expected bots_reordered SSE event")
	}

	// Empty bot_ids -> 400.
	rec = do(http.MethodPut, "/api/pods/"+pods[0].ID+"/bots/order", model.ReorderPodBotsRequest{BotIDs: []string{}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty bot_ids expected 400, got %d", rec.Code)
	}

	// Reordering bots on a locked encrypted Pod -> 423.
	lockedPod, err := st.CreatePod(context.Background(), model.Pod{Slug: "locked", DisplayName: "Locked", Encrypted: true})
	if err != nil {
		t.Fatalf("CreatePod locked: %v", err)
	}
	rec = do(http.MethodPut, "/api/pods/"+lockedPod.ID+"/bots/order", model.ReorderPodBotsRequest{BotIDs: []string{"any"}})
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked bot reorder expected 423, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateBotAvatarThemeAndLargeConfig(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: tmp, MaxBotHops: 12, DefaultContextTokens: 32768}
	fa := &fakeActor{st: st}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Actor:           fa,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	authHeader := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rd)
		authHeader(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	rec := do(http.MethodPost, "/api/pods", map[string]any{"slug": "avatars", "display_name": "Avatars"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pod: %d %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)

	// The default bot auto-created with the Pod gets a random ratchetTheme.
	botsRec := do(http.MethodGet, "/api/pods/"+pod.ID+"/bots", nil)
	var defaultBots []model.Bot
	_ = json.Unmarshal(botsRec.Body.Bytes(), &defaultBots)
	if len(defaultBots) != 1 {
		t.Fatalf("expected 1 default bot, got %d", len(defaultBots))
	}
	var themeCfg map[string]any
	if err := json.Unmarshal([]byte(defaultBots[0].AvatarConfig), &themeCfg); err != nil {
		t.Fatalf("default bot avatar_config invalid: %v (%q)", err, defaultBots[0].AvatarConfig)
	}
	if th, _ := themeCfg["ratchetTheme"].(string); th == "" {
		t.Fatalf("default bot missing ratchetTheme: %+v", themeCfg)
	} else {
		found := false
		for _, cand := range model.RatchetColorThemes {
			if cand == th {
				found = true
			}
		}
		if !found {
			t.Fatalf("default bot ratchetTheme %q not a known theme", th)
		}
	}

	// A newly created bot with no avatar_head/avatar_config also gets a theme.
	rec = do(http.MethodPost, "/api/pods/"+pod.ID+"/bots", map[string]any{"name": "fresh", "display_name": "Fresh"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create fresh bot: %d %s", rec.Code, rec.Body.String())
	}
	var fresh model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &fresh)
	themeCfg = map[string]any{}
	if err := json.Unmarshal([]byte(fresh.AvatarConfig), &themeCfg); err != nil {
		t.Fatalf("fresh bot avatar_config invalid: %v", err)
	}
	if th, _ := themeCfg["ratchetTheme"].(string); th == "" {
		t.Fatalf("fresh bot missing ratchetTheme: %+v", themeCfg)
	}

	// A large (< 32 KiB) avatar_config with chestSvg is accepted.
	inner := strings.Repeat(`<path d="M0 0 L10 10"/>`, 800)
	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">` + inner + `</svg>`
	cfgBytes, _ := json.Marshal(map[string]any{"ratchetTheme": "cobalt", "chestSvg": svg})
	if len(cfgBytes) <= 8192 || len(cfgBytes) >= 32768 {
		t.Fatalf("test config size %d not in (8192, 32768) range", len(cfgBytes))
	}
	rec = do(http.MethodPost, "/api/pods/"+pod.ID+"/bots", map[string]any{
		"name": "big", "avatar_head": "ratchet", "avatar_config": string(cfgBytes),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("large avatar_config expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var big model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &big)
	if !strings.Contains(big.AvatarConfig, "chestSvg") {
		t.Fatalf("large config lost chestSvg: %q", big.AvatarConfig)
	}

	// Oversized (> 32 KiB) avatar_config is rejected.
	tooBig, _ := json.Marshal(map[string]any{"ratchetTheme": "cobalt", "chestSvg": strings.Repeat("x", 33000)})
	rec = do(http.MethodPost, "/api/pods/"+pod.ID+"/bots", map[string]any{
		"name": "toobig", "avatar_head": "ratchet", "avatar_config": string(tooBig),
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized avatar_config expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestArchiveBotEndpointAndTwoStepDelete(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	fa := &fakeActor{st: st}
	sb := newFakeSandbox()
	hub := &fakeHub{}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		Hub:             hub,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		authHdr(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "arch-pod", DisplayName: "Arch"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "worker", DisplayName: "Worker", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	bot2, err := st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "worker2", DisplayName: "Worker 2", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot bot2: %v", err)
	}
	if _, err := st.CreateSchedule(context.Background(), model.Schedule{
		BotID: bot.ID, Kind: "once", Spec: "60", Prompt: "hi",
		NextRunAt: time.Now().Add(time.Hour), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	// 1. Archive -> 200, archived true, ActiveScheduleCount drops to 0.
	rec := do(http.MethodPost, "/api/bots/"+bot.ID+"/archive", `{"archived":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var archived model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &archived); err != nil {
		t.Fatalf("decode archived bot: %v", err)
	}
	if !archived.Archived {
		t.Fatalf("archived bot not marked archived")
	}
	if archived.ActiveScheduleCount != 0 {
		t.Fatalf("archived ActiveScheduleCount = %d, want 0", archived.ActiveScheduleCount)
	}
	if !regexp.MustCompile(`^worker-archived-[0-9a-f]{6}$`).MatchString(archived.Name) {
		t.Fatalf("archived bot name = %q, want worker-archived-<hex>", archived.Name)
	}
	if archived.DisplayName != "Worker" {
		t.Fatalf("archived display name = %q, want unchanged", archived.DisplayName)
	}
	if !sb.hasRename("worker", archived.Name) {
		t.Fatalf("expected workspace rename worker -> %s", archived.Name)
	}
	got, _ := st.GetBot(context.Background(), bot.ID)
	if got.State != model.BotStateSleeping {
		t.Fatalf("archived bot state = %q, want sleeping", got.State)
	}

	// 2. POST /messages on archived bot -> 409.
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/messages", `{"content":"hi"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("messages on archived bot expected 409, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. DELETE unarchived bot -> 409.
	rec = do(http.MethodDelete, "/api/bots/"+bot2.ID, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete unarchived expected 409, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. archived:false restores the bot (and its active schedule count).
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/archive", `{"archived":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("unarchive expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got, _ = st.GetBot(context.Background(), bot.ID)
	if got.Archived {
		t.Fatalf("bot should be unarchived")
	}
	if got.ActiveScheduleCount != 1 {
		t.Fatalf("unarchived ActiveScheduleCount = %d, want 1", got.ActiveScheduleCount)
	}
	if got.Name != "worker" {
		t.Fatalf("restored bot name = %q, want worker", got.Name)
	}

	// 5. Partial reorder with an archived bot present succeeds.
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/archive", `{"archived":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-archive expected 200, got %d", rec.Code)
	}
	rec = do(http.MethodPut, "/api/pods/"+pod.ID+"/bots/order", `{"bot_ids":["`+bot2.ID+`"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("reorder with archived bot expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. DELETE archived bot -> 204 + bot_deleted SSE.
	rec = do(http.MethodDelete, "/api/bots/"+bot.ID, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete archived expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	foundDeleted := false
	for _, ev := range hub.events() {
		if ev.Type == "bot_deleted" && ev.BotID == bot.ID {
			foundDeleted = true
		}
	}
	if !foundDeleted {
		t.Fatalf("expected bot_deleted SSE for %s", bot.ID)
	}

	// 7. DELETE the pod removes both the archived-remaining and active bots.
	if err := st.DeletePod(context.Background(), pod.ID); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	if _, err := st.GetBot(context.Background(), bot2.ID); err != store.ErrNotFound {
		t.Fatalf("active bot survived pod delete: %v", err)
	}
}

func TestPodArchiveFullExportAndImportRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		MaxBotHops:           12,
		DefaultContextTokens: 4096,
	}
	sb := newFakeSandbox()
	fa := &fakeActor{st: st}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		authHdr(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	ctx := context.Background()

	// --- Source Pod A with a customized active bot + archived bot -------------
	podA, err := st.CreatePod(ctx, model.Pod{
		Slug: "srca", DisplayName: "Source A",
		Env:            map[string]string{"PODK": "PODV"},
		DisabledSkills: []string{"web_fetch"},
	})
	if err != nil {
		t.Fatalf("CreatePod A: %v", err)
	}
	// Preview bookmarks travel with the archive; the Pod's preview key does not.
	bmA, err := st.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: podA.ID, Name: "App", Port: 3000, Path: "/dash?tab=1"})
	if err != nil {
		t.Fatalf("CreatePreviewBookmark: %v", err)
	}
	if _, err := st.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: podA.ID, Name: "Docs", Port: 8000, Path: "/"}); err != nil {
		t.Fatalf("CreatePreviewBookmark: %v", err)
	}
	for _, badName := range []string{"Bad\x00Null", "Bad\nNewline", "Bad\tTab", "Bad\x7fDel"} {
		if _, err := st.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: podA.ID, Name: badName, Port: 9000, Path: "/"}); err != nil {
			t.Fatalf("CreatePreviewBookmark(%q): %v", badName, err)
		}
	}
	keyA, err := st.EnsurePodPreviewKey(ctx, podA.ID)
	if err != nil {
		t.Fatalf("EnsurePodPreviewKey A: %v", err)
	}
	avA := `{"texture":"/api/pods/` + podA.ID + `/workspace/raw?path=%2Fworkspace%2Fbots%2Fcustom%2Ftex.png","shape":"oval"}`
	botA1, err := st.CreateBot(ctx, model.Bot{
		PodID: podA.ID, Name: "custom", DisplayName: "Custom", SortOrder: 1,
		SystemPrompt: "you are custom", Model: "m1", AvatarHead: model.AvatarHeadGoldeneye,
		AvatarConfig: avA, Env: map[string]string{"K": "V"},
		ContextWindow: 8000, DefaultCwd: "/workspace/bots/custom", TTSEnabled: true, TTSVoice: "nova",
		State: model.BotStateSleeping,
	})
	if err != nil {
		t.Fatalf("CreateBot custom: %v", err)
	}
	if _, err := st.CreateBot(ctx, model.Bot{
		PodID: podA.ID, Name: "archivedbot", DisplayName: "Archived", SortOrder: 2, Archived: true, State: model.BotStateSleeping,
	}); err != nil {
		t.Fatalf("CreateBot archived: %v", err)
	}

	// Chronological chat history with explicit timestamps.
	base := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	for i, content := range []string{"first", "second", "third"} {
		if _, err := st.AppendMessage(ctx, model.Message{
			BotID: botA1.ID, PodID: podA.ID, Role: "user", EventType: model.EventUserMessage,
			Content: content, CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	cp, err := st.CreateCheckpoint(ctx, model.Checkpoint{
		BotID: botA1.ID, CoveredThroughSeq: 2, SummaryMarkdown: "## summary", TokenEstimate: 10,
	})
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	if err := st.SetBotActiveCheckpoint(ctx, botA1.ID, cp.ID); err != nil {
		t.Fatalf("SetBotActiveCheckpoint: %v", err)
	}
	if _, err := st.CreateSchedule(ctx, model.Schedule{
		BotID: botA1.ID, Kind: "cron", Spec: "0 * * * *", Prompt: "tick",
		NextRunAt: base.Add(24 * time.Hour), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	if err := st.SaveCachedMemory(ctx, botA1.ID, "pinned memory"); err != nil {
		t.Fatalf("SaveCachedMemory: %v", err)
	}
	// Media + spilled blob on disk (unencrypted).
	_ = os.MkdirAll(filepath.Join(cfg.DataDir, "media", podA.ID), 0o755)
	_ = os.WriteFile(filepath.Join(cfg.DataDir, "media", podA.ID, "pic.png"), []byte("PNGDATA"), 0o644)
	_ = os.MkdirAll(filepath.Join(cfg.BlobsDir, podA.ID), 0o755)
	_ = os.WriteFile(filepath.Join(cfg.BlobsDir, podA.ID, "b1.txt"), []byte("spilled text"), 0o644)

	// --- Export Pod A ---------------------------------------------------------
	rec := do(http.MethodGet, "/api/pods/"+podA.ID+"/workspace/export", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export A expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	archiveBytes := append([]byte(nil), rec.Body.Bytes()...)
	// Manifest must not linger in live /workspace after export.
	sb.mu.Lock()
	_, manifestAfterExport := sb.workspaceFiles["/workspace/.ratchet-pod-archive.json"]
	sb.mu.Unlock()
	if manifestAfterExport {
		t.Fatalf("manifest lingered in workspace after export")
	}

	// --- Create fresh Pod B with an auto-created empty placeholder bot ---------
	podB, err := st.CreatePod(ctx, model.Pod{Slug: "dstb", DisplayName: "Dest B"})
	if err != nil {
		t.Fatalf("CreatePod B: %v", err)
	}
	placeholder, err := st.CreateBot(ctx, model.Bot{PodID: podB.ID, Name: "assistant", DisplayName: "Assistant", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot placeholder: %v", err)
	}

	// --- Import archive into Pod B --------------------------------------------
	rec = do(http.MethodPost, "/api/pods/"+podB.ID+"/workspace/import", string(archiveBytes))
	if rec.Code != http.StatusOK {
		t.Fatalf("import B expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	bmsB, err := st.ListPreviewBookmarks(ctx, podB.ID)
	if err != nil || len(bmsB) != 2 {
		t.Fatalf("restored bookmarks = %+v, %v; want 2", bmsB, err)
	}
	if bmsB[0].Name != "App" || bmsB[0].Port != 3000 || bmsB[0].Path != "/dash?tab=1" || bmsB[1].Name != "Docs" || bmsB[1].Port != 8000 {
		t.Fatalf("restored bookmarks = %+v", bmsB)
	}
	if bmsB[0].ID == bmA.ID || bmsB[0].PodID != podB.ID {
		t.Fatalf("restored bookmark kept the source identity: %+v", bmsB[0])
	}
	if bmsA, _ := st.ListPreviewBookmarks(ctx, podA.ID); len(bmsA) != 6 {
		t.Fatalf("source Pod's bookmarks changed: %+v", bmsA)
	}
	if strings.Contains(string(archiveBytes), keyA) {
		t.Fatal("the archive contains the source Pod's preview key")
	}
	if keyB, err := st.EnsurePodPreviewKey(ctx, podB.ID); err != nil || keyB == keyA {
		t.Fatalf("restored Pod's preview key = %q, %v; must differ from the source's", keyB, err)
	}
	var importResp struct {
		RestoredBots   []string `json:"restored_bots"`
		DiscoveredBots []string `json:"discovered_bots"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &importResp); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if len(importResp.RestoredBots) != 2 {
		t.Fatalf("restored_bots = %v, want 2", importResp.RestoredBots)
	}

	// Manifest unlinked after import.
	sb.mu.Lock()
	_, manifestAfterImport := sb.bytes["/workspace/.ratchet-pod-archive.json"]
	sb.mu.Unlock()
	if manifestAfterImport {
		t.Fatalf("manifest lingered in workspace after import")
	}

	// Placeholder assistant bot was replaced; the archive's exact roster remains.
	bots, err := st.ListBotsByPod(ctx, podB.ID)
	if err != nil {
		t.Fatalf("ListBotsByPod B: %v", err)
	}
	if len(bots) != 2 {
		t.Fatalf("pod B bot count = %d, want 2: %+v", len(bots), bots)
	}
	var custom, archived *model.Bot
	for i := range bots {
		if bots[i].Name == "custom" {
			custom = &bots[i]
		}
		if bots[i].Name == "archivedbot" {
			archived = &bots[i]
		}
		if bots[i].ID == placeholder.ID {
			t.Fatalf("placeholder assistant bot was not replaced")
		}
	}
	if custom == nil || archived == nil {
		t.Fatalf("restored bots missing: %+v", bots)
	}
	if custom.Archived || !archived.Archived {
		t.Fatalf("archived flags wrong: custom=%v archived=%v", custom.Archived, archived.Archived)
	}
	if custom.SortOrder != 1 || archived.SortOrder != 2 {
		t.Fatalf("sort_order wrong: custom=%d archived=%d", custom.SortOrder, archived.SortOrder)
	}
	if custom.SystemPrompt != "you are custom" || custom.Env["K"] != "V" || custom.TTSVoice != "nova" {
		t.Fatalf("custom bot config lost: %+v", custom)
	}
	wantAv := `{"texture":"/api/pods/` + podB.ID + `/workspace/raw?path=%2Fworkspace%2Fbots%2Fcustom%2Ftex.png","shape":"oval"}`
	if !strings.Contains(custom.AvatarConfig, "/api/pods/"+podB.ID+"/workspace/raw") || !strings.Contains(custom.AvatarConfig, "shape") {
		t.Fatalf("avatar config not rewritten to pod B: %s", custom.AvatarConfig)
	}
	if strings.Contains(custom.AvatarConfig, podA.ID) {
		t.Fatalf("avatar config still references source pod: %s (want %s)", custom.AvatarConfig, wantAv)
	}

	// Message history restored in order with preserved timestamps.
	msgs, err := st.ListMessagesRange(ctx, custom.ID, 1, 100)
	if err != nil {
		t.Fatalf("ListMessagesRange: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("message count = %d, want 3", len(msgs))
	}
	if msgs[0].Content != "first" || msgs[1].Content != "second" || msgs[2].Content != "third" {
		t.Fatalf("message order/content wrong: %+v", msgs)
	}
	if !msgs[0].CreatedAt.Equal(base) {
		t.Fatalf("message timestamp not preserved: %v != %v", msgs[0].CreatedAt, base)
	}

	// Active checkpoint restored and remapped.
	if custom.ActiveCheckpointID == "" {
		t.Fatalf("active checkpoint not restored")
	}
	restoredCP, err := st.GetCheckpoint(ctx, custom.ActiveCheckpointID)
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if restoredCP.CoveredThroughSeq != msgs[1].Seq {
		t.Fatalf("checkpoint covered_through_seq = %d, want %d (second replayed message)", restoredCP.CoveredThroughSeq, msgs[1].Seq)
	}

	// Schedule restored.
	scs, err := st.ListSchedulesByBot(ctx, custom.ID)
	if err != nil {
		t.Fatalf("ListSchedulesByBot: %v", err)
	}
	if len(scs) != 1 || scs[0].Prompt != "tick" {
		t.Fatalf("schedule not restored: %+v", scs)
	}

	// Cached memory restored.
	if mem, _ := st.GetCachedMemory(ctx, custom.ID); mem != "pinned memory" {
		t.Fatalf("cached memory = %q, want %q", mem, "pinned memory")
	}

	// Media + blob restored on disk under pod B.
	if got, _ := os.ReadFile(filepath.Join(cfg.DataDir, "media", podB.ID, "pic.png")); string(got) != "PNGDATA" {
		t.Fatalf("media not restored: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(cfg.BlobsDir, podB.ID, "b1.txt")); string(got) != "spilled text" {
		t.Fatalf("blob not restored: %q", got)
	}
}

func TestListBotSpeech(t *testing.T) {
	srv, st, vt := newTTSStoreServer(t, nil, nil)
	ctx := context.Background()

	pod, err := st.CreatePod(ctx, model.Pod{Slug: "speech", DisplayName: "Speech"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "speaker", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	authHdr := func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ryan@rymcg.tech") }
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		authHdr(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	decode := func(rec *httptest.ResponseRecorder) model.SpeechHistoryResponse {
		t.Helper()
		var resp model.SpeechHistoryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode speech history: %v", err)
		}
		return resp
	}

	// Empty bot -> 200 with non-nil empty events.
	rec := get("/api/bots/" + bot.ID + "/speech")
	if rec.Code != http.StatusOK {
		t.Fatalf("empty GET speech = %d: %s", rec.Code, rec.Body.String())
	}
	empty := decode(rec)
	if empty.HasMore || empty.Events == nil || len(empty.Events) != 0 {
		t.Fatalf("empty speech response = %+v", empty)
	}

	// Append events 1..5 (event-2 carries a Caramel emotion tone).
	var ids []int64
	for i := 1; i <= 5; i++ {
		toneVal := ""
		if i == 2 {
			toneVal = "happy"
		}
		ev, err := st.AppendSpeechEvent(ctx, model.SpeechEvent{
			BotID: bot.ID, PodID: pod.ID, Text: fmt.Sprintf("event-%d", i), Voice: "Harper", Tone: toneVal, Phase: "opening", Seq: int64(i),
		})
		if err != nil {
			t.Fatalf("AppendSpeechEvent %d: %v", i, err)
		}
		ids = append(ids, ev.ID)
	}

	// Full listing is chronological (oldest -> newest), preserves tone, and has_more=false.
	rec = get("/api/bots/" + bot.ID + "/speech")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET speech = %d: %s", rec.Code, rec.Body.String())
	}
	full := decode(rec)
	if full.HasMore || len(full.Events) != 5 {
		t.Fatalf("full speech = %+v", full)
	}
	if full.Events[1].Tone != "happy" || full.Events[0].Tone != "" {
		t.Fatalf("expected speech history to return tone='happy' on event-2, got %+v", full.Events)
	}
	for i, ev := range full.Events {
		if ev.Text != fmt.Sprintf("event-%d", i+1) {
			t.Fatalf("speech order wrong at %d: %+v", i, full.Events)
		}
	}

	// limit=2 -> newest two ascending, has_more=true.
	rec = get("/api/bots/" + bot.ID + "/speech?limit=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET speech limit=2 = %d", rec.Code)
	}
	limited := decode(rec)
	if !limited.HasMore || len(limited.Events) != 2 || limited.Events[0].Text != "event-4" || limited.Events[1].Text != "event-5" {
		t.Fatalf("limited speech = %+v", limited)
	}

	// before_id pagination: events strictly older than event-3.
	rec = get("/api/bots/" + bot.ID + "/speech?before_id=" + strconv.FormatInt(ids[2], 10))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET speech before_id = %d", rec.Code)
	}
	before := decode(rec)
	if before.HasMore || len(before.Events) != 2 || before.Events[0].Text != "event-1" || before.Events[1].Text != "event-2" {
		t.Fatalf("before_id speech = %+v", before)
	}

	// Unknown bot -> 404.
	rec = get("/api/bots/nope/speech")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown bot speech = %d, want 404", rec.Code)
	}

	// Locked encrypted pod -> 423.
	dek, _ := vault.GenerateDEK()
	encPod, err := st.CreatePod(ctx, model.Pod{Slug: "secret", DisplayName: "Secret", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	vt.UnlockPodWithDEK(encPod, dek)
	encBot, err := st.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "agent", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot encrypted: %v", err)
	}
	if _, err := st.AppendSpeechEvent(ctx, model.SpeechEvent{BotID: encBot.ID, PodID: encPod.ID, Text: "secret speech", Voice: "Harper", Phase: "opening"}); err != nil {
		t.Fatalf("AppendSpeechEvent encrypted: %v", err)
	}
	vt.LockPod(encPod.ID)
	rec = get("/api/bots/" + encBot.ID + "/speech")
	if rec.Code != http.StatusLocked {
		t.Fatalf("locked encrypted speech = %d, want 423: %s", rec.Code, rec.Body.String())
	}
}

func TestUnownedPodBotAndWebhookAdminOnly(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	_, adminCookies := bootstrapAdmin(t, srv, st, "ryan", newFidoKey(t))
	_, userCookies := registerWithToken(t, srv, mintToken(t, st, "invite", "", "user"), "bob", "Key", newFidoKey(t))

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "legacy", DisplayName: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if pod.OwnerUserID != "" {
		t.Fatalf("fixture pod has owner %q", pod.OwnerUserID)
	}
	bot, err := st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "legacybot"})
	if err != nil {
		t.Fatal(err)
	}
	sealWithTestKey(t, st.(*store.SQLiteStore))
	wh, err := st.CreateWebhook(context.Background(), model.Webhook{Slug: "legacy-wh", PodID: pod.ID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "a-secret-for-tests"})
	if err != nil {
		t.Fatal(err)
	}
	origin := map[string]string{"Origin": fidoOrigin}

	// A non-admin tenant user must not reach a legacy owner-less Pod's bot or
	// webhook: both resolve through the Pod and must return 404 (no probing).
	if rr := doFidoJSON(t, srv, http.MethodGet, "/api/bots/"+bot.ID, nil, nil, userCookies); rr.Code != http.StatusNotFound {
		t.Fatalf("non-admin GET bot on unowned pod code=%d, want 404", rr.Code)
	}
	if rr := doFidoJSON(t, srv, http.MethodPut, "/api/webhooks/"+wh.ID, map[string]any{"enabled": true}, origin, userCookies); rr.Code != http.StatusNotFound {
		t.Fatalf("non-admin PUT webhook on unowned pod code=%d, want 404", rr.Code)
	}

	// An active admin can still reach both.
	if rr := doFidoJSON(t, srv, http.MethodGet, "/api/bots/"+bot.ID, nil, nil, adminCookies); rr.Code != http.StatusOK {
		t.Fatalf("admin GET bot on unowned pod code=%d, want 200", rr.Code)
	}
	if rr := doFidoJSON(t, srv, http.MethodPut, "/api/webhooks/"+wh.ID, map[string]any{"enabled": true}, origin, adminCookies); rr.Code != http.StatusOK {
		t.Fatalf("admin PUT webhook on unowned pod code=%d, want 200", rr.Code)
	}
}

func TestUnownedPodExplicitMemberHasNormalAccess(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	_, _ = bootstrapAdmin(t, srv, st, "ryan", newFidoKey(t))
	bobID, bobCookies := registerWithToken(t, srv, mintToken(t, st, "invite", "", "user"), "bob", "Key", newFidoKey(t))

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "legacy", DisplayName: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "legacybot"})
	if err != nil {
		t.Fatal(err)
	}
	sealWithTestKey(t, st.(*store.SQLiteStore))
	wh, err := st.CreateWebhook(context.Background(), model.Webhook{Slug: "legacy-wh", PodID: pod.ID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "a-secret-for-tests"})
	if err != nil {
		t.Fatal(err)
	}
	origin := map[string]string{"Origin": fidoOrigin}

	// Before membership bob is a stranger to the unowned Pod and gets 404.
	if rr := doFidoJSON(t, srv, http.MethodGet, "/api/bots/"+bot.ID, nil, nil, bobCookies); rr.Code != http.StatusNotFound {
		t.Fatalf("non-member GET bot code=%d, want 404", rr.Code)
	}

	// An explicit pod member keeps normal access even though the Pod has no owner.
	if err := st.SetPodMember(context.Background(), pod.ID, bobID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	if rr := doFidoJSON(t, srv, http.MethodGet, "/api/bots/"+bot.ID, nil, nil, bobCookies); rr.Code != http.StatusOK {
		t.Fatalf("member GET bot code=%d, want 200", rr.Code)
	}
	if rr := doFidoJSON(t, srv, http.MethodPut, "/api/webhooks/"+wh.ID, map[string]any{"enabled": true}, origin, bobCookies); rr.Code != http.StatusOK {
		t.Fatalf("member PUT webhook code=%d, want 200", rr.Code)
	}
}

// A browser reports how a bot's own avatar shader fared; the report is kept
// beside the shader for the bot to read, cleaned, and dropped if it is about
// some other version of the source.
func TestBotAvatarShaderReport(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "shade", DisplayName: "Shade", CreatedBy: "ryan@rymcg.tech"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	src := "void mainImage(out vec4 fragColor, in vec2 fragCoord) {\n  fragColor = vec4(wobble);\n}\n"
	id := model.AvatarShaderID(src)
	cfgJSON, _ := json.Marshal(map[string]any{"ratchetTheme": "outrun", "shader": src, "shaderId": id})
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "painter", DisplayName: "Painter", State: model.BotStateSleeping, AvatarHead: model.AvatarHeadShader, AvatarConfig: string(cfgJSON)})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12, AvatarShaders: true}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	statusOf := func() map[string]any {
		got, err := st.GetBot(ctx, bot.ID)
		if err != nil {
			t.Fatalf("GetBot: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(got.AvatarConfig), &m); err != nil {
			t.Fatalf("avatar_config: %v", err)
		}
		if m["shader"] != src || m["ratchetTheme"] != "outrun" {
			t.Fatalf("the report disturbed the rest of the config: %s", got.AvatarConfig)
		}
		status, _ := m["shaderStatus"].(map[string]any)
		return status
	}

	// The server says whether shaders are allowed at all.
	rec := do(http.MethodGet, "/api/me", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"avatar_shaders_enabled":true`) {
		t.Fatalf("GET /api/me: %d %s", rec.Code, rec.Body.String())
	}

	// A report of another version of the shader is ignored.
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/shader-report", `{"shader_id":"0000000000000000","ok":true,"resolution":512}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"recorded":false`) || statusOf() != nil {
		t.Fatalf("a stale report was kept: %d %s", rec.Code, rec.Body.String())
	}

	// A compile error is kept, cleaned of anything but plain text.
	body, _ := json.Marshal(map[string]any{"shader_id": id, "ok": false, "stage": "compile", "message": "ERROR: line 2: 'wobble' : undeclared identifier\x1b[0mé", "resolution": 512})
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/shader-report", string(body))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"recorded":true`) {
		t.Fatalf("POST shader-report: %d %s", rec.Code, rec.Body.String())
	}
	status := statusOf()
	if status == nil || status["ok"] != false || status["stage"] != "compile" || status["id"] != id || status["message"] != "ERROR: line 2: 'wobble' : undeclared identifier[0m" {
		t.Fatalf("compile report = %v", status)
	}
	if _, has := status["resolution"]; has {
		t.Fatalf("a failed shader has no size: %v", status)
	}

	// A later report that it runs replaces it. An unknown stage is not kept.
	rec = do(http.MethodPost, "/api/bots/"+bot.ID+"/avatar/shader-report", `{"shader_id":"`+id+`","ok":true,"stage":"nonsense","message":"ignored","resolution":384,"frame_ms":3.2}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST shader-report ok: %d %s", rec.Code, rec.Body.String())
	}
	status = statusOf()
	if status == nil || status["ok"] != true || status["resolution"] != float64(384) || status["frameMs"] != 3.2 || status["stage"] != nil || status["message"] != nil {
		t.Fatalf("ok report = %v", status)
	}

	// A shader that breaks the rules cannot be stored through the bot API either.
	rec = do(http.MethodPut, "/api/bots/"+bot.ID, `{"avatar_config":"{\"shader\":\"void main() {}\"}"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT bot with a bad shader: %d %s", rec.Code, rec.Body.String())
	}
}

func TestWorkspaceChangedSSEOnHTTPMutationsAndViewContentHash(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: tmp, MaxBotHops: 12}
	sb := newFakeSandbox()
	hub := &fakeHub{}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           &fakeActor{st: st},
		Hub:             hub,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	ctx := context.Background()
	const user = "ryan@rymcg.tech"
	if _, err := st.EnsureUser(ctx, user, user, model.UserRoleAdmin); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "alpha", DisplayName: "Alpha", OwnerUserID: user, CreatedBy: user})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := st.SetPodMember(ctx, pod.ID, user, model.PodRoleOwner); err != nil {
		t.Fatalf("SetPodMember: %v", err)
	}
	encPod, err := st.CreatePod(ctx, model.Pod{Slug: "locked", DisplayName: "Locked", OwnerUserID: user, CreatedBy: user, Encrypted: true, AutoLockSeconds: 3600})
	if err != nil {
		t.Fatalf("CreatePod enc: %v", err)
	}
	if err := st.SetPodMember(ctx, encPod.ID, user, model.PodRoleOwner); err != nil {
		t.Fatalf("SetPodMember enc: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{
		PodID:         pod.ID,
		Name:          "coder",
		DisplayName:   "Coder",
		Model:         "qwen",
		ContextWindow: 8192,
		DefaultCwd:    "/workspace",
		State:         model.BotStateSleeping,
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	doRaw := func(method, path, contentType string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("X-Forwarded-User", user)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	workspaceEventsSince := func(startIdx int) []model.WorkspaceChangedPayload {
		all := hub.events()
		var out []model.WorkspaceChangedPayload
		for _, ev := range all[startIdx:] {
			if ev.Type != "workspace_changed" {
				continue
			}
			p, ok := ev.Payload.(model.WorkspaceChangedPayload)
			if !ok {
				t.Fatalf("workspace_changed payload = %T, want model.WorkspaceChangedPayload", ev.Payload)
			}
			out = append(out, p)
		}
		return out
	}

	// 1. Upload to locked pod (423) and invalid path (400) emit zero workspace_changed events.
	mark := len(hub.events())
	if rec := doRaw(http.MethodPost, "/api/pods/"+encPod.ID+"/workspace/upload?path=/workspace/a.txt", "application/octet-stream", []byte("hi")); rec.Code != http.StatusLocked {
		t.Fatalf("locked upload code = %d, want 423", rec.Code)
	}
	if rec := doRaw(http.MethodPost, "/api/pods/"+pod.ID+"/workspace/upload?path=/workspace", "application/octet-stream", []byte("hi")); rec.Code != http.StatusBadRequest {
		t.Fatalf("root upload code = %d, want 400", rec.Code)
	}
	if got := workspaceEventsSince(mark); len(got) != 0 {
		t.Fatalf("failed uploads emitted workspace_changed: %+v", got)
	}

	// 2. Valid workspace file upload emits workspace_changed with cleaned path and reason "upload".
	mark = len(hub.events())
	rec := doRaw(http.MethodPost, "/api/pods/"+pod.ID+"/workspace/upload?path=/workspace/docs/../docs/spec.md", "application/octet-stream", []byte("# Spec v1\n"))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload code = %d: %s", rec.Code, rec.Body.String())
	}
	evts := workspaceEventsSince(mark)
	if len(evts) != 1 || evts[0].PodID != pod.ID || evts[0].Reason != "upload" || len(evts[0].Paths) != 1 || evts[0].Paths[0] != "/workspace/docs/spec.md" {
		t.Fatalf("upload workspace_changed = %+v", evts)
	}

	// 3. Workspace archive import emits wildcard workspace_changed with reason "import".
	mark = len(hub.events())
	rec = doRaw(http.MethodPost, "/api/pods/"+pod.ID+"/workspace/import", "application/x-7z-compressed", []byte("7Z-ARCHIVE"))
	if rec.Code != http.StatusOK {
		t.Fatalf("import code = %d: %s", rec.Code, rec.Body.String())
	}
	evts = workspaceEventsSince(mark)
	if len(evts) != 1 || evts[0].PodID != pod.ID || evts[0].Reason != "import" || len(evts[0].Paths) != 0 {
		t.Fatalf("import workspace_changed = %+v", evts)
	}

	// 4. Bot rename emits workspace_changed for old and new /workspace/bots/<name> directories.
	mark = len(hub.events())
	rec = doRaw(http.MethodPut, "/api/bots/"+bot.ID, "application/json", []byte(`{"name":"architect","display_name":"Architect"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("rename bot code = %d: %s", rec.Code, rec.Body.String())
	}
	evts = workspaceEventsSince(mark)
	if len(evts) != 1 || evts[0].PodID != pod.ID || evts[0].Reason != "rename_bot" ||
		len(evts[0].Paths) != 2 || evts[0].Paths[0] != "/workspace/bots/coder" || evts[0].Paths[1] != "/workspace/bots/architect" {
		t.Fatalf("rename_bot workspace_changed = %+v", evts)
	}

	// 5. Bot archive emits workspace_changed for archived /workspace/bots/<name> rename.
	mark = len(hub.events())
	rec = doRaw(http.MethodPost, "/api/bots/"+bot.ID+"/archive", "application/json", []byte(`{"archived":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("archive bot code = %d: %s", rec.Code, rec.Body.String())
	}
	evts = workspaceEventsSince(mark)
	if len(evts) != 1 || evts[0].PodID != pod.ID || evts[0].Reason != "archive_bot" ||
		len(evts[0].Paths) != 2 || evts[0].Paths[0] != "/workspace/bots/architect" || !strings.HasPrefix(evts[0].Paths[1], "/workspace/bots/architect-archived-") {
		t.Fatalf("archive_bot workspace_changed = %+v", evts)
	}

	// 6. Workspace view returns content_hash that detects same-size file replacements (including raster images).
	sb.mu.Lock()
	sb.bytes["/workspace/plot.png"] = []byte{0x89, 'P', 'N', 'G', 0x01, 0x02, 0x03, 0x04}
	sb.mu.Unlock()
	rec1 := doRaw(http.MethodGet, "/api/pods/"+pod.ID+"/workspace/view?path=/workspace/plot.png", "", nil)
	if rec1.Code != http.StatusOK {
		t.Fatalf("view1 code = %d: %s", rec1.Code, rec1.Body.String())
	}
	var v1 model.WorkspaceFileViewResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &v1); err != nil {
		t.Fatalf("decode v1: %v", err)
	}
	if v1.ContentHash == "" {
		t.Fatal("expected non-empty content_hash in workspace/view response")
	}

	// Identical bytes -> identical content_hash.
	rec1b := doRaw(http.MethodGet, "/api/pods/"+pod.ID+"/workspace/view?path=/workspace/plot.png", "", nil)
	var v1b model.WorkspaceFileViewResponse
	_ = json.Unmarshal(rec1b.Body.Bytes(), &v1b)
	if v1b.ContentHash != v1.ContentHash {
		t.Fatalf("identical file content_hash changed: %q vs %q", v1.ContentHash, v1b.ContentHash)
	}

	// Same byte length (8 bytes), different pixels -> different content_hash.
	sb.mu.Lock()
	sb.bytes["/workspace/plot.png"] = []byte{0x89, 'P', 'N', 'G', 0x09, 0x09, 0x09, 0x09}
	sb.mu.Unlock()
	rec2 := doRaw(http.MethodGet, "/api/pods/"+pod.ID+"/workspace/view?path=/workspace/plot.png", "", nil)
	var v2 model.WorkspaceFileViewResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &v2)
	if v2.TotalSize != v1.TotalSize || v2.ContentHash == "" || v2.ContentHash == v1.ContentHash {
		t.Fatalf("expected distinct content_hash on same-size image replacement: v1=%+v v2=%+v", v1, v2)
	}
}

type webhookCountingLLM struct {
	calls atomic.Int64
}

func (l *webhookCountingLLM) CompleteStream(_ context.Context, _ model.ChatRequest, _ func(model.StreamDelta)) (model.ChatResponse, error) {
	n := l.calls.Add(1)
	return model.ChatResponse{Content: fmt.Sprintf("handled webhook #%d", n), FinishReason: "stop"}, nil
}

func TestWebhookIngressIdempotencyHeadersAndConcurrency(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "ratchet.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	defer st.Close()

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	defer rawDB.Close()

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		MaxBotHops:           12,
		DefaultContextTokens: 32768,
		DataDir:              tmp,
	}
	sb := newFakeSandbox()
	hub := &fakeHub{}
	llm := &webhookCountingLLM{}
	comp := compaction.NewCompactor(st, llm, 80, 40, 32768)
	engine := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   sb,
		LLM:       llm,
		Compactor: comp,
		Hub:       hub,
	})
	engineCtx, cancelEngine := context.WithCancel(context.Background())
	defer cancelEngine()
	if err := engine.Start(engineCtx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}

	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           engine,
		Hub:             hub,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		VerifyWebhook:   auth.VerifyWebhook,
		UIHandler:       ui.Handler(),
	})

	ctx := context.Background()
	const user = "ryan@rymcg.tech"
	if _, err := st.EnsureUser(ctx, user, user, model.UserRoleAdmin); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "ci", DisplayName: "CI", OwnerUserID: user, CreatedBy: user})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := st.SetPodMember(ctx, pod.ID, user, model.PodRoleOwner); err != nil {
		t.Fatalf("SetPodMember: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{
		PodID:         pod.ID,
		Name:          "deployer",
		DisplayName:   "Deployer",
		Model:         "qwen-test",
		ContextWindow: 32768,
		State:         model.BotStateSleeping,
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	const secret = "webhook-hmac-secret"
	wh, err := st.CreateWebhook(ctx, model.Webhook{
		Slug:           "gh-deploy",
		PodID:          pod.ID,
		TargetBotID:    bot.ID,
		SecretMode:     "hmac_sha256",
		SecretValue:    secret,
		PromptTemplate: "Deploy {{payload}}",
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}

	type whResp struct {
		Accepted     bool   `json:"accepted"`
		EventID      string `json:"event_id"`
		Deduplicated bool   `json:"deduplicated"`
	}
	postWebhook := func(payload []byte, hdrs map[string]string) (int, whResp, string) {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(payload)
		sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/gh-deploy", bytes.NewReader(payload))
		req.Header.Set("X-Hub-Signature-256", sig)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var parsed whResp
		_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
		return rec.Code, parsed, rec.Body.String()
	}

	waitForTurns := func(wantLLM int64, wantDone int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var doneCount int
			_ = rawDB.QueryRow(`SELECT COUNT(*) FROM mailbox_events WHERE bot_id = ? AND status = ?`, bot.ID, model.MailboxDone).Scan(&doneCount)
			if llm.calls.Load() == wantLLM && doneCount == wantDone {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		var doneCount int
		_ = rawDB.QueryRow(`SELECT COUNT(*) FROM mailbox_events WHERE bot_id = ? AND status = ?`, bot.ID, model.MailboxDone).Scan(&doneCount)
		t.Fatalf("timed out waiting for turns: llm.calls=%d (want %d), done=%d (want %d)", llm.calls.Load(), wantLLM, doneCount, wantDone)
	}

	countMailboxRows := func() int {
		t.Helper()
		var n int
		if err := rawDB.QueryRow(`SELECT COUNT(*) FROM mailbox_events WHERE bot_id = ?`, bot.ID).Scan(&n); err != nil {
			t.Fatalf("count mailbox_events: %v", err)
		}
		return n
	}
	countWebhookMessages := func() int {
		t.Helper()
		msgs, err := st.ListMessagesAfterSeq(ctx, bot.ID, 0)
		if err != nil {
			t.Fatalf("ListMessagesAfterSeq: %v", err)
		}
		n := 0
		for _, m := range msgs {
			if m.EventType == model.EventWebhook {
				n++
			}
		}
		var rawN int
		if err := rawDB.QueryRow(`SELECT COUNT(*) FROM messages WHERE bot_id = ? AND event_type = ?`, bot.ID, model.EventWebhook).Scan(&rawN); err != nil {
			t.Fatalf("raw count webhook messages: %v", err)
		}
		if rawN != n {
			t.Fatalf("raw SQLite webhook_event count %d != ListMessagesAfterSeq count %d", rawN, n)
		}
		return n
	}
	countWebhookSSE := func() int {
		n := 0
		for _, ev := range hub.events() {
			if ev.Type == "message_created" && ev.BotID == bot.ID {
				if m, ok := ev.Payload.(model.Message); ok && m.EventType == model.EventWebhook {
					n++
				}
			}
		}
		return n
	}

	// 1. Concurrent storm of 16 identical requests with X-GitHub-Delivery: deliv-123
	// followed by sequential replays must admit ONCE (1 mailbox row, 1 webhook_event
	// message, 1 message_created SSE, 1 bot wake).
	body := []byte(`{"ref":"refs/heads/main","sha":"abc123"}`)
	const concurrent = 16
	codes := make([]int, concurrent)
	resps := make([]whResp, concurrent)
	rawBodies := make([]string, concurrent)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(concurrent)
	for i := 0; i < concurrent; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			codes[i], resps[i], rawBodies[i] = postWebhook(body, map[string]string{
				"X-GitHub-Delivery": "deliv-123",
			})
		}()
	}
	close(start)
	wg.Wait()

	freshCount := 0
	dedupCount := 0
	eventID := ""
	for i := 0; i < concurrent; i++ {
		if codes[i] != http.StatusAccepted || !resps[i].Accepted || resps[i].EventID == "" {
			t.Fatalf("worker %d response = (%d, %+v, %s)", i, codes[i], resps[i], rawBodies[i])
		}
		if eventID == "" {
			eventID = resps[i].EventID
		} else if resps[i].EventID != eventID {
			t.Fatalf("worker %d event_id = %q, want %q", i, resps[i].EventID, eventID)
		}
		if resps[i].Deduplicated {
			dedupCount++
		} else {
			freshCount++
		}
	}
	if freshCount != 1 || dedupCount != concurrent-1 {
		t.Fatalf("concurrent responses: fresh=%d deduplicated=%d (want 1 and %d)", freshCount, dedupCount, concurrent-1)
	}

	waitForTurns(1, 1)

	// Record LastTriggeredAt after first admission; sequential deduplicated replay
	// must NOT advance LastTriggeredAt.
	whAfterFirst, err := st.GetWebhook(ctx, wh.ID)
	if err != nil || whAfterFirst.LastTriggeredAt == nil {
		t.Fatalf("GetWebhook after first admission: %+v, %v", whAfterFirst, err)
	}
	firstTriggeredAt := *whAfterFirst.LastTriggeredAt
	time.Sleep(10 * time.Millisecond)

	// Sequential replay after turn finished returns 202 Accepted with deduplicated=true
	// and does not append a message, emit SSE, touch LastTriggeredAt, or wake the bot.
	code, seqResp, seqRaw := postWebhook(body, map[string]string{
		"X-GitHub-Delivery": "  deliv-123  ",
	})
	if code != http.StatusAccepted || !seqResp.Accepted || !seqResp.Deduplicated || seqResp.EventID != eventID {
		t.Fatalf("sequential replay = (%d, %+v, %s), want 202 deduplicated=true event_id=%s", code, seqResp, seqRaw, eventID)
	}
	whAfterDup, err := st.GetWebhook(ctx, wh.ID)
	if err != nil || whAfterDup.LastTriggeredAt == nil || !whAfterDup.LastTriggeredAt.Equal(firstTriggeredAt) {
		t.Fatalf("LastTriggeredAt mutated on deduplicated retry: got %v, want %v", whAfterDup.LastTriggeredAt, firstTriggeredAt)
	}

	var storedReqID string
	if err := rawDB.QueryRow(`SELECT request_id FROM mailbox_events WHERE id = ?`, eventID).Scan(&storedReqID); err != nil {
		t.Fatalf("scan stored request_id: %v", err)
	}
	if want := "webhook:" + wh.ID + ":deliv-123"; storedReqID != want {
		t.Fatalf("stored request_id = %q, want %q", storedReqID, want)
	}
	if got := countMailboxRows(); got != 1 {
		t.Fatalf("mailbox_events count = %d, want 1", got)
	}
	if got := countWebhookMessages(); got != 1 {
		t.Fatalf("webhook_event messages count = %d, want 1", got)
	}
	if got := countWebhookSSE(); got != 1 {
		t.Fatalf("webhook_event SSE count = %d, want 1", got)
	}
	if got := llm.calls.Load(); got != 1 {
		t.Fatalf("LLM calls = %d, want 1", got)
	}

	// 2. Verify header priority order (1..6) and length bounding (<= 256 bytes).
	// When X-Forgejo-Delivery and lower-priority headers are both present, X-Forgejo-Delivery wins.
	code, prioResp, prioRaw := postWebhook(body, map[string]string{
		"X-GitHub-Delivery":   "   ", // empty trimmed -> skipped
		"X-Forgejo-Delivery":  "fg-prio-1",
		"X-Gitea-Delivery":    "gt-ignored",
		"X-Gitlab-Event-UUID": "gl-ignored",
		"X-Webhook-Delivery":  "wh-ignored",
		"Idempotency-Key":     "ik-ignored",
	})
	if code != http.StatusAccepted || prioResp.Deduplicated {
		t.Fatalf("priority initial = (%d, %+v, %s)", code, prioResp, prioRaw)
	}
	waitForTurns(2, 2)
	// Replaying with ONLY X-Forgejo-Delivery: fg-prio-1 must deduplicate against prioResp.EventID!
	code, prioDup, _ := postWebhook(body, map[string]string{"X-Forgejo-Delivery": "fg-prio-1"})
	if code != http.StatusAccepted || !prioDup.Deduplicated || prioDup.EventID != prioResp.EventID {
		t.Fatalf("X-Forgejo-Delivery priority replay = (%d, %+v), want deduplicated event_id=%s", code, prioDup, prioResp.EventID)
	}

	// Verify remaining headers in priority chain (Gitea, GitLab, X-Webhook-Delivery, Idempotency-Key) + >256-char bound.
	overlongKey := strings.Repeat("k", 400)
	for idx, tc := range []struct {
		hdrs       map[string]string
		wantSuffix string
	}{
		{map[string]string{"X-Gitea-Delivery": "gt-1", "Idempotency-Key": "other"}, "gt-1"},
		{map[string]string{"X-Gitlab-Event-UUID": "gl-uuid-1", "Idempotency-Key": "other"}, "gl-uuid-1"},
		{map[string]string{"X-Webhook-Delivery": "generic-wh-1", "Idempotency-Key": "other"}, "generic-wh-1"},
		{map[string]string{"Idempotency-Key": overlongKey}, strings.Repeat("k", 256)},
	} {
		wantTurns := int64(3 + idx)
		c1, r1, raw1 := postWebhook(body, tc.hdrs)
		if c1 != http.StatusAccepted || r1.Deduplicated {
			t.Fatalf("case %d initial = (%d, %+v, %s)", idx, c1, r1, raw1)
		}
		waitForTurns(wantTurns, int(wantTurns))

		var gotReq string
		if err := rawDB.QueryRow(`SELECT request_id FROM mailbox_events WHERE id = ?`, r1.EventID).Scan(&gotReq); err != nil {
			t.Fatalf("case %d scan request_id: %v", idx, err)
		}
		if wantReq := "webhook:" + wh.ID + ":" + tc.wantSuffix; gotReq != wantReq {
			t.Fatalf("case %d request_id = %q (len=%d), want %q", idx, gotReq, len(gotReq), wantReq)
		}

		c2, r2, _ := postWebhook(body, tc.hdrs)
		if c2 != http.StatusAccepted || !r2.Deduplicated || r2.EventID != r1.EventID {
			t.Fatalf("case %d replay = (%d, %+v), want deduplicated event_id=%s", idx, c2, r2, r1.EventID)
		}
	}

	// 3. Multi-byte UTF-8 rune boundary truncation at byte 256 in BoundWebhookDeliveryID & HTTP ingress.
	// 3-byte "€" starting at byte 255 straddles byte 256 (bytes 255..257) -> cut cleanly at 255 bytes.
	utf8Straddle3 := strings.Repeat("a", 255) + "€tail"
	if got := model.BoundWebhookDeliveryID(utf8Straddle3); len(got) != 255 || !utf8.ValidString(got) || got != strings.Repeat("a", 255) {
		t.Fatalf("3-byte straddle BoundWebhookDeliveryID = len %d valid=%v %q", len(got), utf8.ValidString(got), got)
	}
	// 4-byte "🚀" starting at byte 252 fits exactly in 256 bytes; starting at 253 straddles byte 256 -> cut at 253.
	utf8Exact4 := strings.Repeat("b", 252) + "🚀tail"
	if got := model.BoundWebhookDeliveryID(utf8Exact4); len(got) != 256 || !utf8.ValidString(got) || got != strings.Repeat("b", 252)+"🚀" {
		t.Fatalf("4-byte exact BoundWebhookDeliveryID = len %d valid=%v", len(got), utf8.ValidString(got))
	}
	utf8Straddle4 := strings.Repeat("c", 253) + "🚀tail"
	if got := model.BoundWebhookDeliveryID(utf8Straddle4); len(got) != 253 || !utf8.ValidString(got) || got != strings.Repeat("c", 253) {
		t.Fatalf("4-byte straddle BoundWebhookDeliveryID = len %d valid=%v", len(got), utf8.ValidString(got))
	}
	cUTF, rUTF, _ := postWebhook(body, map[string]string{"X-GitHub-Delivery": utf8Straddle3})
	if cUTF != http.StatusAccepted || rUTF.Deduplicated {
		t.Fatalf("UTF-8 straddle HTTP delivery = (%d, %+v)", cUTF, rUTF)
	}
	waitForTurns(7, 7)
	var storedUTFReq string
	if err := rawDB.QueryRow(`SELECT request_id FROM mailbox_events WHERE id = ?`, rUTF.EventID).Scan(&storedUTFReq); err != nil {
		t.Fatalf("scan UTF-8 request_id: %v", err)
	}
	if !utf8.ValidString(storedUTFReq) || storedUTFReq != "webhook:"+wh.ID+":"+strings.Repeat("a", 255) {
		t.Fatalf("stored UTF-8 request_id = %q (valid=%v)", storedUTFReq, utf8.ValidString(storedUTFReq))
	}

	// 4. Failed-auth (401) request MUST NOT poison X-GitHub-Delivery for a subsequent
	// validly authenticated request carrying the same delivery ID.
	badReq := httptest.NewRequest(http.MethodPost, "/api/webhooks/gh-deploy", bytes.NewReader(body))
	badReq.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	badReq.Header.Set("X-GitHub-Delivery", "deliv-after-401")
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature expected 401, got %d: %s", badRec.Code, badRec.Body.String())
	}
	cAuth, rAuth, rawAuth := postWebhook(body, map[string]string{"X-GitHub-Delivery": "deliv-after-401"})
	if cAuth != http.StatusAccepted || !rAuth.Accepted || rAuth.Deduplicated {
		t.Fatalf("valid delivery after 401 should not be poisoned: (%d, %+v, %s)", cAuth, rAuth, rawAuth)
	}
	waitForTurns(8, 8)

	// 5. Omitted delivery headers allow repeated deliveries without deduplicating.
	// Wait for the first turn to complete before posting the second so start-of-turn
	// mailbox coalescing does not batch both headerless deliveries into one LLM call.
	cNo1, rNo1, _ := postWebhook(body, nil)
	if cNo1 != http.StatusAccepted || rNo1.Deduplicated {
		t.Fatalf("omitted header 1 = (%d %+v)", cNo1, rNo1)
	}
	waitForTurns(9, 9)
	cNo2, rNo2, _ := postWebhook(body, nil)
	if cNo2 != http.StatusAccepted || rNo2.Deduplicated || rNo1.EventID == rNo2.EventID {
		t.Fatalf("omitted header 2 = (%d %+v), first=%s", cNo2, rNo2, rNo1.EventID)
	}
	waitForTurns(10, 10)
	if got := countMailboxRows(); got != 10 {
		t.Fatalf("final mailbox_events count = %d, want 10", got)
	}
	if got := countWebhookMessages(); got != 10 {
		t.Fatalf("final webhook_event messages count = %d, want 10", got)
	}
}

// sealWithTestKey has st seal its secrets with a key that is in no file.
func sealWithTestKey(t testing.TB, st *store.SQLiteStore) {
	t.Helper()
	sealer, err := secrets.NewFromKey([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	st.SetSealer(sealer)
}
