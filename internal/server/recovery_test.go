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
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

type recoveryStubLLM struct {
	mu       sync.Mutex
	requests []model.ChatRequest
	reply    string
}

func (l *recoveryStubLLM) CompleteStream(_ context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	l.mu.Lock()
	l.requests = append(l.requests, req)
	reply := l.reply
	l.mu.Unlock()
	if onDelta != nil && reply != "" {
		onDelta(model.StreamDelta{ContentDelta: reply})
	}
	return model.ChatResponse{Content: reply, FinishReason: "stop"}, nil
}

func (l *recoveryStubLLM) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.requests)
}

type recoveryCountingSandbox struct {
	*fakeSandbox
	bashMu    sync.Mutex
	bashCalls int
}

func (s *recoveryCountingSandbox) RunBash(ctx context.Context, req model.BashRequest) (model.BashResult, error) {
	s.bashMu.Lock()
	s.bashCalls++
	s.bashMu.Unlock()
	return s.fakeSandbox.RunBash(ctx, req)
}

func (s *recoveryCountingSandbox) countBash() int {
	s.bashMu.Lock()
	defer s.bashMu.Unlock()
	return s.bashCalls
}

func TestUnlockEncryptedPodTriggersDeferredRestartRecovery(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	st.SetKeyring(vt)

	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Auth-Request-Email",
		SandboxImage:     "ratchet-sandbox:latest",
		DefaultIdleReapS: 120,
		DefaultAutoLockS: 43200,
		WebAuthnRPID:     "ratchet.d.rymcg.tech",
		WebAuthnOrigin:   "https://ratchet.d.rymcg.tech",
		DataDir:          filepath.Join(tmp, "data"),
		BlobsDir:         filepath.Join(tmp, "blobs"),
		MaxBotHops:       12,
	}

	sb := &recoveryCountingSandbox{fakeSandbox: &fakeSandbox{}}
	llm := &recoveryStubLLM{reply: "Recovered encrypted pod turn after unlock."}
	comp := compaction.NewCompactor(st, llm, 75, 35, 32768)
	hub := actor.NewEventHub()
	blobStore := compaction.NewBlobStore(cfg.BlobsDir, 32768)
	blobStore.SetKeyring(func(ctx context.Context, podID string) (bool, error) {
		p, gerr := st.GetPod(ctx, podID)
		return p.Encrypted, gerr
	}, vt)

	makeEngine := func() *actor.Engine {
		return actor.NewEngine(actor.Deps{
			Cfg:       cfg,
			Store:     st,
			Sandbox:   sb,
			LLM:       llm,
			Blobs:     blobStore,
			Compactor: comp,
			Hub:       hub,
			IsPodLocked: func(pod model.Pod) bool {
				if !pod.Encrypted {
					return false
				}
				locked, _ := vt.PodLockState(pod)
				return locked
			},
			PeekPodDEK: vt.PeekPodDEK,
		})
	}

	eng := makeEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Hub:             hub,
		Actor:           eng,
		Vault:           vt,
		LLM:             llm,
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

	// 1. Enroll hardware security key + Vault recovery key.
	rec := doJSON(http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey 5C"})
	if rec.Code != http.StatusOK {
		t.Fatalf("register/begin: %d %s", rec.Code, rec.Body.String())
	}
	var regBegin model.WebAuthnBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &regBegin)
	chalReg := regBegin.PublicKey.(map[string]any)["challenge"].(string)
	credID := []byte("yk5-recovery-cred")
	priv, regPayload := testBuildEd25519Attestation(cfg.WebAuthnRPID, chalReg, cfg.WebAuthnOrigin, credID)

	prfRaw := sha256.Sum256([]byte("prf-secret:" + regBegin.PRFSalt))
	prfB64 := base64.RawURLEncoding.EncodeToString(prfRaw[:])
	_ = priv
	rec = doJSON(http.MethodPost, "/api/security/webauthn/register/finish", model.WebAuthnFinishRegisterRequest{
		ChallengeID: regBegin.ChallengeID,
		Name:        "YubiKey 5C",
		Credential:  regPayload,
		PRFOutput:   prfB64,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register/finish: %d %s", rec.Code, rec.Body.String())
	}
	var finDone model.WebAuthnFinishRegisterResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &finDone)
	recoveryKey := finDone.RecoveryKey
	if !strings.HasPrefix(recoveryKey, "RATCHET-RK-") {
		t.Fatalf("expected recovery key, got %q", recoveryKey)
	}

	// 2. Create an encrypted Pod (auto-creates default bot).
	rec = doJSON(http.MethodPost, "/api/pods", map[string]any{"slug": "vaultpod", "encrypted": true})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create encrypted pod: %d %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)

	ctx := context.Background()
	bots, err := st.ListBotsByPod(ctx, pod.ID)
	if err != nil || len(bots) != 1 {
		t.Fatalf("ListBotsByPod: %+v, %v", bots, err)
	}
	bot := bots[0]

	// 3. Seed an interrupted tool-call turn in SQLite while the Pod is still unlocked.
	userEnv := `<event type="user_message" pod="vaultpod" from="ryan@rymcg.tech" time="2026-12-15T03:00:00Z">Run secret migration</event>`
	if _, err := st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
		Sender: "ryan@rymcg.tech", ChainID: "chain-http-enc", Content: userEnv,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ChainID: "chain-http-enc",
		ToolCalls: []model.ToolCall{{
			ID:       "tc_http_1",
			Type:     "function",
			Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"./migrate.sh"}`},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-http-enc-1",
		BotID:     bot.ID,
		PodID:     pod.ID,
		EventType: model.EventUserMessage,
		Payload:   json.RawMessage(`{"content":"` + strings.ReplaceAll(userEnv, `"`, `\"`) + `","already_appended":true}`),
		ChainID:   "chain-http-enc",
		Status:    model.MailboxProcessing,
	}); err != nil {
		t.Fatal(err)
	}

	// Approved, but not started when the daemon ended.
	approval, err := st.CreateBashApproval(ctx, model.BashApproval{BotID: bot.ID, PodID: pod.ID, Status: model.BashApprovalStatusApproved,
		Payload: model.BashApprovalPayload{Tool: model.BashApprovalToolBash, Command: "./deploy.sh"}})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Simulate daemon restart: wipe Pod DEK from RAM and start Engine.
	vt.ForgetPod(pod.ID) // a new process has no key
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("eng.Start while pod locked: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	if llm.count() != 0 {
		t.Fatalf("expected 0 LLM requests while pod locked, got %d", llm.count())
	}
	lockedProc, err := st.ListProcessingMailboxEventsByPod(ctx, pod.ID)
	if err != nil || len(lockedProc) != 1 {
		t.Fatalf("expected processing row preserved while locked, got %+v, %v", lockedProc, err)
	}

	// 5. Unlock the Pod over HTTP -> handleUnlockPod must trigger RecoverPodInterruptedTurns!
	rec = doJSON(http.MethodPost, "/api/pods/"+pod.ID+"/unlock", model.UnlockPodRequest{
		Method:      "recovery",
		RecoveryKey: recoveryKey,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/pods/%s/unlock: %d %s", pod.ID, rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, gerr := st.GetBot(ctx, bot.ID)
		if llm.count() >= 1 && gerr == nil && b.State == model.BotStateSleeping {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if llm.count() != 1 {
		t.Fatalf("expected 1 recovery LLM turn after POST /unlock, got %d", llm.count())
	}
	if got := sb.countBash(); got != 0 {
		t.Fatalf("expected 0 automatic sandbox bash calls during unlock recovery, got %d", got)
	}

	unlockedProc, err := st.ListProcessingMailboxEventsByPod(ctx, pod.ID)
	if err != nil || len(unlockedProc) != 0 {
		t.Fatalf("expected 0 processing rows after unlock recovery, got %+v, %v", unlockedProc, err)
	}

	if got, err := st.GetBashApproval(ctx, approval.ID); err != nil || got.Status != model.BashApprovalStatusCancelled || got.DecidedBy != model.ApprovalCancelledByLock {
		t.Fatalf("approval %q by %q after the unlock, %v; want it cancelled", got.Status, got.DecidedBy, err)
	}

	// Verify HTTP messages endpoint returns the synthetic tool error, recovery notice, and assistant reply.
	rec = doJSON(http.MethodGet, "/api/bots/"+bot.ID+"/messages", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/bots/%s/messages: %d %s", bot.ID, rec.Code, rec.Body.String())
	}
	var thread struct {
		Messages []model.Message `json:"messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &thread); err != nil {
		t.Fatalf("decode messages response: %v", err)
	}
	if len(thread.Messages) != 5 {
		t.Fatalf("expected 5 messages after unlock recovery, got %d: %+v", len(thread.Messages), thread.Messages)
	}
	if thread.Messages[2].Role != "tool" || thread.Messages[2].ToolCallID != "tc_http_1" || thread.Messages[2].Content != actor.InterruptedToolResultContent {
		t.Fatalf("unexpected synthetic tool result message: %+v", thread.Messages[2])
	}
	if thread.Messages[3].Role != "user" || thread.Messages[3].EventType != model.EventSystemNotice {
		t.Fatalf("unexpected recovery system_notice message: %+v", thread.Messages[3])
	}
	if thread.Messages[4].Role != "assistant" || !strings.Contains(thread.Messages[4].Content, "Recovered encrypted pod turn after unlock.") {
		t.Fatalf("unexpected assistant recovery reply: %+v", thread.Messages[4])
	}
}
