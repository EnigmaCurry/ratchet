package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// TestResetPodWorkspace verifies the unencrypted Pod path: the owner can reset
// the workspace (recreating the volume and wiping chat messages, child tasks,
// spilled blobs and uploaded chat media) while the Pod config, parent bots,
// their settings, recurring cron schedules, and access members all stay intact;
// a bot's custom /workspace/bots avatar texture is preserved; a non-owner is
// denied; and a foreign-instance error maps to 409 without wiping history.
func TestResetPodWorkspace(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	owner := "ryan@rymcg.tech"
	viewer := "viewer@example.com"

	blobsDir := filepath.Join(tmp, "blobs")
	dataDir := filepath.Join(tmp, "data")

	pod, err := st.CreatePod(ctx, model.Pod{Slug: "reset-me", DisplayName: "Reset Me", CreatedBy: owner, Env: map[string]string{"FOO": "bar"}})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	texturePath := "/workspace/bots/resetbot/goldeneye-texture.png"
	avatarCfg := `{"texture":"/api/pods/` + pod.ID + `/files?path=` + url.QueryEscape(texturePath) + `"}`
	bot, err := st.CreateBot(ctx, model.Bot{
		PodID: pod.ID, Name: "resetbot", DisplayName: "Reset Bot", SystemPrompt: "sys",
		Model: "m1", AvatarHead: model.AvatarHeadGoldeneye, AvatarConfig: avatarCfg,
		Env: map[string]string{"B": "1"}, DisabledSkills: []string{"web_search"},
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	task, err := st.CreateTask(ctx, model.Bot{ParentBotID: bot.ID, TaskTitle: "child task"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Sender: owner, ChainID: "chain-1", Content: "hello"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{BotID: task.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Sender: owner, ChainID: "chain-2", Content: "task note"}); err != nil {
		t.Fatalf("AppendMessage task: %v", err)
	}
	// Recurring cron survives; the one-shot conversation timer is wiped.
	if _, err := st.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "cron", Spec: "0 * * * *", Prompt: "tick", Enabled: true, NextRunAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("CreateSchedule cron: %v", err)
	}
	if _, err := st.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", Spec: "60", Prompt: "once", Enabled: true, NextRunAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("CreateSchedule once: %v", err)
	}
	if err := st.SetPodMember(ctx, pod.ID, viewer, model.PodRoleViewer); err != nil {
		t.Fatalf("SetPodMember: %v", err)
	}

	// Real spilled-blob and uploaded-chat-media dirs the reset must remove.
	blobFile := filepath.Join(blobsDir, pod.ID, "spilled.txt")
	mediaFile := filepath.Join(dataDir, "media", pod.ID, "upload.png")
	if err := os.MkdirAll(filepath.Dir(blobFile), 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	if err := os.WriteFile(blobFile, []byte("blob"), 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(mediaFile), 0o755); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	if err := os.WriteFile(mediaFile, []byte("media"), 0o644); err != nil {
		t.Fatalf("write media: %v", err)
	}

	sb := newFakeSandbox()
	sb.mu.Lock()
	sb.bytes[texturePath] = []byte("texture-bytes")
	sb.mu.Unlock()
	fa := &fakeActor{st: st}
	hub := &fakeHub{}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", BlobsDir: blobsDir, DataDir: dataDir}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
		Hub:             hub,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})

	do := func(user, method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Forwarded-User", user)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Owner reset succeeds.
	rec := do(owner, http.MethodPost, "/api/pods/"+pod.ID+"/workspace/reset")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner reset expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["pod_id"] != pod.ID {
		t.Errorf("pod_id = %v, want %q", resp["pod_id"], pod.ID)
	}

	// RecreatePodWorkspace was called once.
	sb.mu.Lock()
	recreated := append([]string(nil), sb.recreatedPods...)
	sb.mu.Unlock()
	if len(recreated) != 1 || recreated[0] != pod.ID {
		t.Errorf("RecreatePodWorkspace calls = %v, want [%s]", recreated, pod.ID)
	}

	// Both the parent bot and the child task were stopped.
	fa.mu.Lock()
	stoppedBot := fa.stopped[bot.ID]
	stoppedTask := fa.stopped[task.ID]
	fa.mu.Unlock()
	if !stoppedBot {
		t.Error("parent bot not stopped")
	}
	if !stoppedTask {
		t.Error("child task not stopped")
	}

	// Pod config, parent bot settings and the recurring cron schedule survive.
	gotPod, err := st.GetPod(ctx, pod.ID)
	if err != nil {
		t.Fatalf("pod gone after reset: %v", err)
	}
	if gotPod.Slug != "reset-me" || gotPod.Env["FOO"] != "bar" {
		t.Errorf("pod config lost: slug=%q env=%v", gotPod.Slug, gotPod.Env)
	}
	bots, err := st.ListBotsByPod(ctx, pod.ID)
	if err != nil || len(bots) != 1 {
		t.Fatalf("bots after reset = %v (err %v)", bots, err)
	}
	gotBot := bots[0]
	if gotBot.Name != "resetbot" || gotBot.Model != "m1" || gotBot.SystemPrompt != "sys" ||
		gotBot.AvatarHead != model.AvatarHeadGoldeneye || gotBot.AvatarConfig != avatarCfg ||
		gotBot.Env["B"] != "1" || len(gotBot.DisabledSkills) != 1 || gotBot.DisabledSkills[0] != "web_search" {
		t.Errorf("parent bot settings lost: %+v", gotBot)
	}
	if gotBot.State != model.BotStateSleeping || gotBot.ActiveCheckpointID != "" {
		t.Errorf("parent runtime not reset: state=%q cp=%q", gotBot.State, gotBot.ActiveCheckpointID)
	}
	schedules, err := st.ListSchedulesByBot(ctx, bot.ID)
	if err != nil || len(schedules) != 1 || schedules[0].Kind != "cron" {
		t.Fatalf("schedules after reset = %+v (err %v), want only the cron", schedules, err)
	}
	members, err := st.ListPodMembers(ctx, pod.ID)
	if err != nil || len(members) != 2 {
		t.Fatalf("members after reset = %+v (err %v)", members, err)
	}

	// Chat messages and child tasks are wiped.
	msgs, err := st.ListMessages(ctx, bot.ID, 0, 100)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("messages after reset = %+v (err %v), want empty", msgs, err)
	}
	tasks, err := st.ListTasksByPod(ctx, pod.ID)
	if err != nil || len(tasks) != 0 {
		t.Fatalf("tasks after reset = %+v (err %v), want none", tasks, err)
	}

	// Spilled blobs and uploaded chat media dirs are wiped.
	if _, err := os.Stat(blobFile); !os.IsNotExist(err) {
		t.Errorf("blob file still exists after reset (stat err %v)", err)
	}
	if _, err := os.Stat(mediaFile); !os.IsNotExist(err) {
		t.Errorf("media file still exists after reset (stat err %v)", err)
	}

	// The bot's avatar texture file was restored after RecreatePodWorkspace.
	sb.mu.Lock()
	restored := append([]byte(nil), sb.workspaceFiles[texturePath]...)
	sb.mu.Unlock()
	if string(restored) != "texture-bytes" {
		t.Errorf("avatar texture not restored: %q", restored)
	}

	// pod_history_reset SSE event published.
	hub.mu.Lock()
	evts := append([]model.SSEEvent(nil), hub.evts...)
	hub.mu.Unlock()
	found := false
	for _, ev := range evts {
		if ev.Type == "pod_history_reset" && ev.PodID == pod.ID {
			found = true
		}
	}
	if !found {
		t.Errorf("pod_history_reset SSE event not published; events = %+v", evts)
	}

	// A non-owner (viewer) member is denied: the pod_members ACL seam answers
	// 404 (as every other pod route does) rather than revealing the Pod.
	rec = do(viewer, http.MethodPost, "/api/pods/"+pod.ID+"/workspace/reset")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("viewer reset expected 404, got %d", rec.Code)
	}

	// A foreign-instance refusal maps to 409 and leaves DB history intact.
	if _, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Sender: owner, ChainID: "chain-3", Content: "keep me"}); err != nil {
		t.Fatalf("AppendMessage before foreign reset: %v", err)
	}
	sb.mu.Lock()
	sb.recreateErr = sandbox.ErrForeignInstance
	sb.mu.Unlock()
	rec = do(owner, http.MethodPost, "/api/pods/"+pod.ID+"/workspace/reset")
	if rec.Code != http.StatusConflict {
		t.Fatalf("foreign reset expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	msgs, err = st.ListMessages(ctx, bot.ID, 0, 100)
	if err != nil || len(msgs) != 1 || msgs[0].Content != "keep me" {
		t.Fatalf("foreign reset wiped history: messages = %+v (err %v)", msgs, err)
	}
}

// TestResetPodWorkspaceEncrypted verifies the encrypted Pod step-up: without a
// fresh proof the reset is refused (403), and with the Offline Recovery Key it
// succeeds (200) while keeping the Pod, its EncryptedDEK and bots intact — and
// it neither locks an already-unlocked Pod nor unlocks a locked one.
func TestResetPodWorkspaceEncrypted(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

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
	sb := newFakeSandbox()
	fa := &fakeActor{st: st}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           fa,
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

	// Enroll a YubiKey and capture the Offline Recovery Key (2-touch PRF flow).
	rec := doJSON(http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey 5C"})
	if rec.Code != http.StatusOK {
		t.Fatalf("register/begin: %d %s", rec.Code, rec.Body.String())
	}
	var regBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &regBegin)
	chalReg := regBegin.PublicKey.(map[string]any)["challenge"].(string)
	credID := []byte("yk5-reset-cred")
	priv, regPayload := testBuildEd25519Attestation(cfg.WebAuthnRPID, chalReg, cfg.WebAuthnOrigin, credID)

	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{
		ChallengeID: regBegin.ChallengeID,
		Name:        "YubiKey 5C",
		Credential:  regPayload,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("register/finish: %d %s", rec.Code, rec.Body.String())
	}
	var finStep1 model.WebAuthnFinishRegisterResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &finStep1)
	if !finStep1.ActivationRequired || finStep1.PendingID == "" {
		t.Fatalf("expected activation-required finish, got %+v", finStep1)
	}
	actChal := finStep1.PublicKey.(map[string]any)["challenge"].(string)
	prfRaw := sha256.Sum256([]byte("hw-reset-secret:" + finStep1.PRFSalt))
	prfB64 := base64.RawURLEncoding.EncodeToString(prfRaw[:])
	actAssert := testBuildEd25519Assertion(cfg.WebAuthnRPID, actChal, cfg.WebAuthnOrigin, credID, priv, 2)

	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/activate", model.WebAuthnActivateRegisterRequest{
		PendingID:   finStep1.PendingID,
		ChallengeID: finStep1.ChallengeID,
		PRFOutput:   prfB64,
		Credential:  actAssert,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register/activate: %d %s", rec.Code, rec.Body.String())
	}
	var finDone model.WebAuthnFinishRegisterResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &finDone)
	recoveryKey := finDone.RecoveryKey
	if !strings.HasPrefix(recoveryKey, "RATCHET-RK-") {
		t.Fatalf("expected recovery key, got %q", recoveryKey)
	}

	// Create an encrypted Pod (starts unlocked).
	rec = doJSON(http.MethodPost, "/api/pods", map[string]any{"slug": "secret", "encrypted": true})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create encrypted pod: %d %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)
	original, err := st.GetPod(ctx, pod.ID)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	originalDEK := original.EncryptedDEK
	bots, err := st.ListBotsByPod(ctx, pod.ID)
	if err != nil || len(bots) != 1 {
		t.Fatalf("encrypted pod default bot = %v (err %v)", bots, err)
	}

	// No step-up proof -> 403.
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/workspace/reset", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("reset without proof expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Valid recovery key on the unlocked Pod -> 200, stays unlocked, intact.
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/workspace/reset", model.DeletePodRequest{Method: "recovery", RecoveryKey: recoveryKey})
	if rec.Code != http.StatusOK {
		t.Fatalf("reset with recovery key expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got, err := st.GetPod(ctx, pod.ID)
	if err != nil || got.EncryptedDEK != originalDEK {
		t.Fatalf("EncryptedDEK changed after reset (err %v)", err)
	}
	if locked, _ := vt.PodLockState(got); locked {
		t.Error("an already-unlocked Pod got locked by the reset")
	}

	// Lock, then reset with the recovery key again -> 200, stays locked.
	_ = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/lock", nil)
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/workspace/reset", model.DeletePodRequest{Method: "recovery", RecoveryKey: recoveryKey})
	if rec.Code != http.StatusOK {
		t.Fatalf("reset of locked pod expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got, err = st.GetPod(ctx, pod.ID)
	if err != nil || got.EncryptedDEK != originalDEK {
		t.Fatalf("EncryptedDEK changed after locked reset (err %v)", err)
	}
	if locked, _ := vt.PodLockState(got); !locked {
		t.Error("a locked Pod got unlocked by the reset")
	}
	botsAfter, err := st.ListBotsByPod(ctx, pod.ID)
	if err != nil || len(botsAfter) != 1 {
		t.Fatalf("bots after encrypted reset = %v (err %v)", botsAfter, err)
	}
}
