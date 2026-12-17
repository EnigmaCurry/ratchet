package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

func TestPodVolumeUsageEndpoint(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "vol-pod", DisplayName: "Vol"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	locked, err := st.CreatePod(ctx, model.Pod{Slug: "vol-secret", DisplayName: "Secret", Encrypted: true})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}

	sb := newFakeSandbox()
	measured := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	sb.volumeUsage = model.PodVolumeUsage{VolumeName: "ratchet-ws-vol-pod", Exists: true, UsedBytes: 1395864371, MeasuredAt: measured}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	rec := get("/api/pods/" + pod.ID + "/volume")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET volume: %d %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q", cc)
	}
	var got model.PodVolumeUsage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.PodID != pod.ID || !got.Exists || got.UsedBytes != 1395864371 || !got.MeasuredAt.Equal(measured) {
		t.Fatalf("unexpected usage: %+v", got)
	}

	if rec = get("/api/pods/" + pod.ID + "/volume?refresh=1"); rec.Code != http.StatusOK {
		t.Fatalf("GET volume refresh: %d", rec.Code)
	}
	// A locked encrypted Pod is measured as-is (ciphertext); nothing is unlocked.
	rec = get("/api/pods/" + locked.ID + "/volume")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET locked volume: %d %s", rec.Code, rec.Body.String())
	}
	got = model.PodVolumeUsage{}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.PodID != locked.ID || !got.Encrypted {
		t.Fatalf("locked usage: %+v", got)
	}
	sb.mu.Lock()
	refreshes := append([]bool(nil), sb.volumeRefresh...)
	users := append([]string(nil), sb.volumeUsers...)
	sb.mu.Unlock()
	if len(refreshes) != 3 || refreshes[0] || !refreshes[1] || refreshes[2] {
		t.Fatalf("refresh flags = %v, want [false true false]", refreshes)
	}
	for _, u := range users {
		if u != "ryan@rymcg.tech" {
			t.Fatalf("limits must be keyed by the requesting user, got %q", u)
		}
	}

	// Failures are a quiet 503 that does not leak runtime details.
	sb.mu.Lock()
	sb.volumeErr = errors.New("docker: HTTP 500: secret host path /var/lib/docker")
	sb.mu.Unlock()
	rec = get("/api/pods/" + pod.ID + "/volume")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failure status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "/var/lib/docker") {
		t.Fatalf("error leaked: %s", rec.Body.String())
	}

	// Busy: a distinct, retryable 503.
	sb.mu.Lock()
	sb.volumeErr = fmt.Errorf("wrapped: %w", sandbox.ErrVolumeUsageBusy)
	sb.mu.Unlock()
	rec = get("/api/pods/" + pod.ID + "/volume")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "busy") || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("busy: %d %q retry-after=%q", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}

	// Unknown Pod -> 404.
	if rec = get("/api/pods/nope/volume"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown pod status = %d", rec.Code)
	}
}
