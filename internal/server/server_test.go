package server_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

type fakeActor struct {
	st          model.Store
	lastWebhook string
	stopped     map[string]bool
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

func (f *fakeActor) TriggerWebhook(_ context.Context, wh model.Webhook, _ map[string]string, rawBody string) (string, error) {
	f.lastWebhook = wh.Slug + ":" + rawBody
	return "ev-123", nil
}

func (f *fakeActor) StopBot(botID string) bool {
	if f.stopped == nil {
		f.stopped = map[string]bool{}
	}
	f.stopped[botID] = true
	return true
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

func TestServerAuthPodsBotsWebhooksAndUI(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthUserHeader:       "X-Forwarded-User",
		SandboxImage:         "ratchet-sandbox:latest",
		DefaultIdleReapS:     120,
		LLMDefaultModel:      "Qwen4-35B-A3B",
		LLMBaseURL:           "http://bifrost:8080/v1",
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

// fakeSandbox is a minimal model.SandboxManager used by media/file endpoint
// tests.
type fakeSandbox struct {
	mu      sync.Mutex
	bytes   map[string][]byte // keyed by path, served by ReadFileBytes
	written map[string][]byte // keyed by path, captured by WriteFileBytesIfActive
}

func newFakeSandbox() *fakeSandbox {
	return &fakeSandbox{bytes: map[string][]byte{}, written: map[string][]byte{}}
}

func (f *fakeSandbox) EnsurePodResources(context.Context, model.Pod) error { return nil }
func (f *fakeSandbox) RunBash(context.Context, model.BashRequest) (model.BashResult, error) {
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
	v, ok := f.bytes[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	if maxBytes > 0 && len(v) > maxBytes {
		v = v[:maxBytes]
	}
	return v, nil
}
func (f *fakeSandbox) WriteFile(context.Context, model.Pod, string, string) error { return nil }
func (f *fakeSandbox) WriteFileBytesIfActive(_ context.Context, _ model.Pod, path string, data []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.written[path] = append([]byte(nil), data...)
	return true, nil
}
func (f *fakeSandbox) EditFile(context.Context, model.Pod, string, string, string) error {
	return nil
}
func (f *fakeSandbox) ReadRawFileIfActive(context.Context, model.Pod, string) (string, bool, error) {
	return "", false, nil
}
func (f *fakeSandbox) ListPodSkillFilesIfActive(context.Context, model.Pod, string) ([]model.SkillFileEntry, bool, error) {
	return nil, false, nil
}
func (f *fakeSandbox) PodStatus(_ context.Context, pod model.Pod) (model.PodVMStatus, error) {
	return model.PodVMStatus{PodID: pod.ID, PodSlug: pod.Slug, State: "reaped"}, nil
}
func (f *fakeSandbox) ResetPodVM(context.Context, model.Pod) error               { return nil }
func (f *fakeSandbox) RemovePodResources(context.Context, model.Pod, bool) error { return nil }
func (f *fakeSandbox) BeginTurn(string)                                          {}
func (f *fakeSandbox) EndTurn(string)                                            {}
func (f *fakeSandbox) SetExitCallback(func(model.ProcessExitNotice))             {}
func (f *fakeSandbox) StartReaper(context.Context)                               {}

func TestInterviewReplyAndMediaEndpoints(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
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
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/octet-stream" || rec.Header().Get("Content-Disposition") != "attachment" {
		t.Fatalf("bin file headers wrong: code=%d ct=%q disp=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"))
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
