package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// The owner's pronunciation guide is copied into their running Pods: when they
// save it, and when a Pod's container first reports a status.
func TestPodPronunciationsFile(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	const user = "ryan@rymcg.tech"
	if _, err := st.EnsureUser(ctx, user, user, model.UserRoleUser); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	if _, err := st.EnsureUser(ctx, "someone-else", "someone-else", model.UserRoleUser); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	mine, err := st.CreatePod(ctx, model.Pod{OwnerUserID: user, CreatedBy: user, Slug: "video", DisplayName: "Video"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	theirs, err := st.CreatePod(ctx, model.Pod{OwnerUserID: "someone-else", CreatedBy: "someone-else", Slug: "other", DisplayName: "Other"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	sb := &podWriteSandbox{fakeSandbox: newFakeSandbox(), pods: map[string]string{}}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: t.TempDir()}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Vault:           vault.New(),
		Sandbox:         sb,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	read := func(podID string) (rules []model.TTSPronunciationRule, custom, ok bool) {
		raw, ok := sb.get(podID)
		if !ok {
			return nil, false, false
		}
		var f struct {
			Rules    []model.TTSPronunciationRule `json:"rules"`
			IsCustom bool                         `json:"is_custom"`
		}
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			t.Fatalf("file is not JSON: %v (%s)", err, raw)
		}
		return f.Rules, f.IsCustom, true
	}
	eventually := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	// A Pod's first status for a container writes the defaults (nothing saved yet).
	srv.NotePodVMStatus(model.PodVMStatus{PodID: mine.ID, State: "active", ContainerID: "c1"})
	eventually("the file after boot", func() bool { _, _, ok := read(mine.ID); return ok })
	if rules, custom, _ := read(mine.ID); custom || len(rules) != 2 || rules[0].Term != "doctl" {
		t.Fatalf("boot file = %+v custom=%v, want the 2 defaults", rules, custom)
	}
	// Further statuses for the same container do not write again.
	writes := sb.count()
	srv.NotePodVMStatus(model.PodVMStatus{PodID: mine.ID, State: "idle_grace", ContainerID: "c1"})
	time.Sleep(50 * time.Millisecond)
	if sb.count() != writes {
		t.Fatalf("a repeated status wrote the file again")
	}

	// Saving the guide rewrites the file in the user's Pod, and only there.
	req := httptest.NewRequest(http.MethodPut, "/api/account/tts-pronunciations", strings.NewReader(`{"rules":[{"term":"Qwen","spoken":"Chwen"}]}`))
	req.Header.Set("X-Forwarded-User", user)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body.String())
	}
	eventually("the saved guide", func() bool {
		rules, custom, _ := read(mine.ID)
		return custom && len(rules) == 1 && rules[0].Spoken == "Chwen"
	})
	if _, _, ok := read(theirs.ID); ok {
		t.Fatalf("another user's Pod received the file")
	}
	if got := sb.path(); got != server.PodPronunciationsPath {
		t.Fatalf("wrote %q, want %q", got, server.PodPronunciationsPath)
	}

	// A new container (the Pod was restarted) gets the saved guide again.
	srv.NotePodVMStatus(model.PodVMStatus{PodID: mine.ID, State: "reaped"})
	sb.forget(mine.ID)
	srv.NotePodVMStatus(model.PodVMStatus{PodID: mine.ID, State: "active", ContainerID: "c2"})
	eventually("the file after a restart", func() bool { rules, custom, _ := read(mine.ID); return custom && len(rules) == 1 })
}

// podWriteSandbox records WriteFileBytesIfActive per Pod.
type podWriteSandbox struct {
	*fakeSandbox
	pods     map[string]string
	n        int
	lastPath string
}

func (s *podWriteSandbox) WriteFileBytesIfActive(_ context.Context, pod model.Pod, path string, data []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pods[pod.ID] = string(data)
	s.n++
	s.lastPath = path
	return true, nil
}

func (s *podWriteSandbox) get(podID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.pods[podID]
	return v, ok
}

func (s *podWriteSandbox) forget(podID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pods, podID)
}

func (s *podWriteSandbox) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

func (s *podWriteSandbox) path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPath
}
