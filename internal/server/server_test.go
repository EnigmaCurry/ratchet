package server_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
		LLMBaseURL:           "http://llm-bridge:8000/v1",
		MaxBotHops:           12,
		DefaultContextTokens: 32768,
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
