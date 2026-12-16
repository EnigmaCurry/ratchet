package server_test

import (
	"context"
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

func TestResolveToolErrorEndpointRemoved(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "resolve-removed.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		OwnerUser:            "owner@example.com",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
		MaxBotHops:           12,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         newFakeSandbox(),
		Actor:           &fakeActor{st: st},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	owner, err := st.EnsureUser(ctx, "u-owner", "owner@example.com", model.UserRoleAdmin)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "pod-a", DisplayName: "Pod A", CreatedBy: owner.Username})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "alpha", State: model.BotStateSleeping})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+"/resolve-tool-error", strings.NewReader(`{"tool_call_id":"call_1"}`))
	req.Header.Set("X-Forwarded-User", owner.Username)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /api/bots/{botID}/resolve-tool-error status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
}
