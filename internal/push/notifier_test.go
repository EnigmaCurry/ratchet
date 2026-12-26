package push

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/google/uuid"
)

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

type pushRecorder struct {
	mu         sync.Mutex
	statusCode int
	headers    []http.Header
	bodies     [][]byte
}

func (r *pushRecorder) handler(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.bodies = append(r.bodies, body)
	r.headers = append(r.headers, req.Header.Clone())
	r.mu.Unlock()
	w.WriteHeader(r.statusCode)
}

func (r *pushRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.bodies)
}

func (r *pushRecorder) lastBody() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.bodies) == 0 {
		return nil
	}
	return r.bodies[len(r.bodies)-1]
}

func (r *pushRecorder) lastHeader() http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.headers) == 0 {
		return nil
	}
	return r.headers[len(r.headers)-1]
}

type fakeFocus struct {
	focused map[string]bool
}

func (f *fakeFocus) IsBotFocused(botID string) bool {
	return f.focused[botID]
}

// newDeviceStore opens a real SQLite store in a temp dir.
func newDeviceStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, s)
	t.Cleanup(func() { s.Close() })
	return s
}

// newDevice generates a fresh device keypair/auth and inserts the device into
// the store, returning it plus the UA private key and auth secret for
// verification-side decryption.
func newDevice(t *testing.T, s *store.SQLiteStore, user, endpoint string) (model.PushDevice, []byte, []byte) {
	t.Helper()
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatal(err)
	}
	dev := model.PushDevice{
		ID:               uuid.NewString(),
		User:             user,
		Label:            "Pixel 9",
		Endpoint:         endpoint,
		P256DH:           base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
		AuthSecret:       base64.RawURLEncoding.EncodeToString(authSecret),
		DeviceSecretHash: "test-hash",
		Status:           model.PushDeviceStatusActive,
	}
	if _, err := s.EnsureUser(context.Background(), user, "", model.UserRoleUser); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	if _, err := s.CreatePushDevice(context.Background(), dev); err != nil {
		t.Fatalf("CreatePushDevice: %v", err)
	}
	return dev, uaPriv.Bytes(), authSecret
}

func TestNotifyCiphertextDecryptionAndHeaders(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	dev, uaPriv, authSecret := newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, &fakeFocus{focused: map[string]bool{}}, nil)
	defer n.Close()

	pod := model.Pod{ID: "pod-1", Slug: "infra", DisplayName: "Infra"}
	bot := model.Bot{ID: "bot-1", Name: "ops", DisplayName: "Ops"}
	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: pod, Bot: bot, Kind: "reply", MessageSeq: 412,
		Body: "**Deployment** finished cleanly. 18/18 checks passed.",
	})

	// Drain the worker so both the HTTP POST and the asynchronous
	// MarkPushDeviceResult (LastSentAt) write have completed before asserting.
	_ = n.Close()
	if rec.count() != 1 {
		t.Fatalf("expected 1 push POST, got %d", rec.count())
	}

	header := rec.lastHeader()
	if header.Get("Content-Encoding") != "aes128gcm" {
		t.Fatalf("Content-Encoding = %q", header.Get("Content-Encoding"))
	}
	if header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("Content-Type = %q", header.Get("Content-Type"))
	}
	if header.Get("TTL") != "86400" {
		t.Fatalf("TTL = %q", header.Get("TTL"))
	}
	if header.Get("Urgency") != "normal" {
		t.Fatalf("Urgency = %q", header.Get("Urgency"))
	}

	plain := decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret)
	var payload model.PushPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		t.Fatalf("decrypt payload: %v", err)
	}
	if payload.V != 1 || payload.Kind != "reply" || payload.BotID != "bot-1" || payload.PodID != "pod-1" {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	if payload.Body != "Deployment finished cleanly. 18/18 checks passed." {
		t.Fatalf("unexpected body: %q", payload.Body)
	}
	if payload.Redacted {
		t.Fatal("expected non-redacted payload")
	}
	// Success marks the device active with last_sent_at.
	got, _ := s.GetPushDevice(context.Background(), dev.ID)
	if got.Status != model.PushDeviceStatusActive || got.LastSentAt == nil {
		t.Fatalf("expected active device with last_sent_at, got %+v", got)
	}
}

func TestNotify410MarksExpired(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusGone}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	dev, _, _ := newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, &fakeFocus{focused: map[string]bool{}}, nil)
	defer n.Close()

	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "bot-1", Name: "ops"},
		Kind: "reply", Body: "hi",
	})
	waitFor(t, func() bool {
		got, _ := s.GetPushDevice(context.Background(), dev.ID)
		return got.Status == model.PushDeviceStatusExpired
	}, "expired marking")

	got, _ := s.GetPushDevice(context.Background(), dev.ID)
	if got.LastError == "" {
		t.Fatal("expected last_error set on expiry")
	}
}

func TestValidateEndpointSSRFBlocking(t *testing.T) {
	ctx := context.Background()
	// Disallowed literal addresses without allowPrivate.
	for _, bad := range []string{
		"https://127.0.0.1/x",
		"https://169.254.169.254/x", // cloud metadata
		"https://10.0.0.5/x",
		"https://192.168.1.1/x",
		"https://[::1]/x",
		"http://example.com/x", // http disallowed by default
		"ftp://example.com/x",
	} {
		if err := ValidateEndpoint(ctx, bad, false); err == nil {
			t.Fatalf("expected SSRF rejection for %q", bad)
		}
	}
	// With allowPrivate, http:// and private IPs are permitted.
	for _, ok := range []string{
		"https://example.com/x",
		"http://127.0.0.1/x",
		"http://10.0.0.5/x",
	} {
		if err := ValidateEndpoint(ctx, ok, true); err != nil {
			t.Fatalf("expected %q allowed with allowPrivate, got %v", ok, err)
		}
	}
}

func TestFocusedPresenceSuppressesReply(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	_, uaPriv, authSecret := newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	focus := &fakeFocus{focused: map[string]bool{"bot-1": true}}
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, focus, nil)
	defer n.Close()

	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "bot-1", Name: "ops"},
		Kind: "reply", Body: "hi", TriggerEventType: model.EventWebhook,
	})

	// Alerts still push when focused (always_push_alerts default true).
	// Draining the single FIFO worker verifies the focused reply above was
	// never enqueued and only the alert was delivered.
	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "bot-1", Name: "ops"},
		Kind: "alert", Body: "secret exposed",
	})
	_ = n.Close()
	if rec.count() != 1 {
		t.Fatalf("expected focused reply suppressed and 1 alert push, got %d posts", rec.count())
	}
	var payload model.PushPayload
	if err := json.Unmarshal(decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret), &payload); err != nil {
		t.Fatalf("decrypt alert payload: %v", err)
	}
	if payload.Kind != "alert" {
		t.Fatalf("expected delivered push kind=alert, got %q", payload.Kind)
	}
}

func TestAsyncOnlyAndMutedBotAndDisabled(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	// async_only + muted bot-1.
	_ = s.UpsertUserSettings(context.Background(), model.UserSettings{
		User:          "ryan@rymcg.tech",
		PushPrefsJSON: `{"enabled":true,"replies_mode":"async_only","muted_bot_ids":["bot-1"]}`,
	})
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, &fakeFocus{focused: map[string]bool{}}, nil)
	defer n.Close()

	// user_message in async_only mode -> suppressed.
	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "bot-2", Name: "ops"},
		Kind: "reply", Body: "hi", TriggerEventType: model.EventUserMessage,
	})
	// async wake (webhook) in async_only mode -> sent.
	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "bot-2", Name: "ops"},
		Kind: "reply", Body: "hi", TriggerEventType: model.EventWebhook,
	})
	// muted bot -> suppressed even for async wake.
	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "bot-1", Name: "ops"},
		Kind: "reply", Body: "hi", TriggerEventType: model.EventWebhook,
	})
	waitFor(t, func() bool { return rec.count() == 1 }, "single async push")
}

func TestLockedEncryptedPodRedaction(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	_, uaPriv, authSecret := newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, &fakeFocus{focused: map[string]bool{}}, func(model.Pod) bool { return true })
	defer n.Close()

	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod:  model.Pod{ID: "pod-secret", Slug: "secret-pod", DisplayName: "Secret Pod", Encrypted: true},
		Bot:  model.Bot{ID: "bot-secret", Name: "hidden", DisplayName: "Hidden Bot"},
		Kind: "reply", MessageSeq: 7, Body: "TOP SECRET deployment output",
	})
	waitFor(t, func() bool { return rec.count() == 1 }, "redacted push")

	plain := decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret)
	var payload model.PushPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		t.Fatalf("decrypt payload: %v", err)
	}
	if !payload.Redacted {
		t.Fatal("expected redacted payload")
	}
	if payload.PodID != "" || payload.PodName != "" || payload.BotID != "" || payload.BotName != "" {
		t.Fatalf("redacted payload leaked pod/bot identity: %+v", payload)
	}
	if payload.Title != "Ratchet" || payload.Body != "New activity in an encrypted Pod" || payload.DeepLink != "/" {
		t.Fatalf("unexpected redacted payload: %+v", payload)
	}
	// Verify no content leaked anywhere in the plaintext.
	if containsString([]string{string(plain)}, "TOP SECRET") {
		t.Fatal("redacted payload leaked message content")
	}
}

func TestSendTestSynchronous(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	dev, uaPriv, authSecret := newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, &fakeFocus{focused: map[string]bool{}}, nil)
	defer n.Close()

	if err := n.SendTest(context.Background(), "ryan@rymcg.tech", dev.ID); err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if rec.count() != 1 {
		t.Fatalf("expected 1 test push, got %d", rec.count())
	}
	if rec.lastHeader().Get("Urgency") != "normal" {
		t.Fatalf("expected normal urgency for test, got %q", rec.lastHeader().Get("Urgency"))
	}
	plain := decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret)
	var payload model.PushPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if payload.Kind != "test" {
		t.Fatalf("expected kind=test, got %q", payload.Kind)
	}

	// Wrong user is rejected.
	if err := n.SendTest(context.Background(), "other@example.com", dev.ID); err == nil {
		t.Fatal("expected error for wrong user")
	}

	// Caramel-only config resolves SendTest TTSVoice to "caramel-2-female" instead of raw "default".
	nCaramel := NewNotifier(config.Config{
		PushAllowPrivateURLs: true,
		CaramelBaseURL:       "http://10.13.17.12:63983",
		TTSDefaultVoice:      "default",
	}, s, &fakeFocus{focused: map[string]bool{}}, nil)
	defer nCaramel.Close()
	if err := nCaramel.SendTest(context.Background(), "ryan@rymcg.tech", dev.ID); err != nil {
		t.Fatalf("SendTest Caramel-only: %v", err)
	}
	plainCaramel := decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret)
	var caramelPayload model.PushPayload
	if err := json.Unmarshal(plainCaramel, &caramelPayload); err != nil {
		t.Fatalf("decrypt Caramel payload: %v", err)
	}
	if caramelPayload.TTSVoice != "caramel-2-female" {
		t.Fatalf("Caramel-only SendTest TTSVoice = %q, want caramel-2-female", caramelPayload.TTSVoice)
	}
}

func TestTransientRetryWithBackoff(t *testing.T) {
	s := newDeviceStore(t)

	var mu sync.Mutex
	statuses := []int{http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusOK}
	idx := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		code := statuses[idx]
		if idx < len(statuses)-1 {
			idx++
		}
		mu.Unlock()
		w.WriteHeader(code)
	}))
	defer srv.Close()

	dev, _, _ := newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, &fakeFocus{focused: map[string]bool{}}, nil)
	n.backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	defer n.Close()

	if err := n.SendTest(context.Background(), "ryan@rymcg.tech", dev.ID); err != nil {
		t.Fatalf("SendTest after retries: %v", err)
	}
	mu.Lock()
	attempts := idx
	mu.Unlock()
	if attempts != 2 {
		t.Fatalf("expected 3 total attempts (503->502->200), got %d", attempts+1)
	}
	got, _ := s.GetPushDevice(context.Background(), dev.ID)
	if got.Status != model.PushDeviceStatusActive || got.LastError != "" {
		t.Fatalf("expected active/no error after retry success, got %+v", got)
	}
}

func TestBuildPayloadSpokenTextAndRedaction(t *testing.T) {
	ev := model.PushEvent{
		Pod:        model.Pod{ID: "pod-1", Slug: "ops", DisplayName: "Ops", Encrypted: false},
		Bot:        model.Bot{ID: "bot-1", Name: "helper", DisplayName: "Helper"},
		Kind:       "reply",
		Body:       "Full markdown reply",
		SpokenText: "All servers are healthy.",
		TTSVoice:   "Harper",
	}
	plain := buildPayload(ev, false, true, nil)
	if plain.SpokenText != "All servers are healthy." || plain.TTSVoice != "Harper" {
		t.Fatalf("unencrypted payload missing spoken fields: %+v", plain)
	}

	ev.Pod.Encrypted = true
	redacted := buildPayload(ev, true, true, nil)
	if !redacted.Redacted || redacted.SpokenText != "" || redacted.TTSVoice != "" {
		t.Fatalf("locked encrypted payload leaked spoken fields: %+v", redacted)
	}
}

func TestTaskPushTitleDeepLinkAndMuteInheritance(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	_, uaPriv, authSecret := newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, &fakeFocus{focused: map[string]bool{}}, nil)
	defer n.Close()

	ctx := context.Background()
	if _, err := s.CreatePod(ctx, model.Pod{ID: "pod-1", Slug: "infra", DisplayName: "Infra"}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if _, err := s.CreateBot(ctx, model.Bot{ID: "parent-1", PodID: "pod-1", Name: "ops", DisplayName: "Ops", State: model.BotStateSleeping}); err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	task, err := s.CreateTask(ctx, model.Bot{ParentBotID: "parent-1", TaskTitle: "Deploy backend", TaskDescription: "ship it"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	n.NotifyBotEvent(ctx, model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra", DisplayName: "Infra"},
		Bot: task, Kind: "reply", MessageSeq: 1, Body: "done",
	})
	waitFor(t, func() bool { return rec.count() == 1 }, "task push")

	plain := decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret)
	var payload model.PushPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		t.Fatalf("decrypt payload: %v", err)
	}
	if payload.Title != "Ops › Deploy backend" {
		t.Fatalf("task title = %q, want %q", payload.Title, "Ops › Deploy backend")
	}
	if payload.DeepLink != "/#/bot/"+task.ID {
		t.Fatalf("task deep link = %q, want /#/bot/%s", payload.DeepLink, task.ID)
	}

	// Muting the PARENT bot also silences its tasks.
	_ = s.UpsertUserSettings(ctx, model.UserSettings{
		User:          "ryan@rymcg.tech",
		PushPrefsJSON: `{"enabled":true,"muted_bot_ids":["parent-1"]}`,
	})
	n.NotifyBotEvent(ctx, model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra", DisplayName: "Infra"},
		Bot: task, Kind: "reply", MessageSeq: 2, Body: "done again",
	})
	_ = n.Close()
	if rec.count() != 1 {
		t.Fatalf("expected parent-muted task suppressed, got %d posts", rec.count())
	}
}

func TestTaskPushFocusSuppression(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	ctx := context.Background()
	if _, err := s.CreatePod(ctx, model.Pod{ID: "pod-1", Slug: "infra", DisplayName: "Infra"}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if _, err := s.CreateBot(ctx, model.Bot{ID: "parent-1", PodID: "pod-1", Name: "ops", DisplayName: "Ops", State: model.BotStateSleeping}); err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	task, err := s.CreateTask(ctx, model.Bot{ParentBotID: "parent-1", TaskTitle: "Deploy backend"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	focus := &fakeFocus{focused: map[string]bool{task.ID: true}}
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, focus, nil)
	defer n.Close()

	n.NotifyBotEvent(ctx, model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra", DisplayName: "Infra"},
		Bot: task, Kind: "reply", Body: "done", TriggerEventType: model.EventWebhook,
	})
	_ = n.Close()
	if rec.count() != 0 {
		t.Fatalf("expected focused task reply suppressed, got %d posts", rec.count())
	}
}

func TestBuildPayloadTaskTitleAndLockedRedaction(t *testing.T) {
	task := model.Bot{
		ID: "task-1", Name: "ops--t1", Kind: model.BotKindTask, ParentBotID: "parent-1",
		TaskTitle: "Deploy backend", TaskSeq: 1,
	}
	taskCtx := &taskNotificationCtx{parentName: "Ops", title: taskDisplayTitle(task)}

	// Unencrypted task: title "<parent> › <task title>", deep link to the task.
	p := buildPayload(model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra", DisplayName: "Infra"},
		Bot: task, Kind: "reply", Body: "done",
	}, false, true, taskCtx)
	if p.Title != "Ops › Deploy backend" {
		t.Fatalf("task title = %q, want %q", p.Title, "Ops › Deploy backend")
	}
	if p.DeepLink != "/#/bot/task-1" {
		t.Fatalf("task deep link = %q, want /#/bot/task-1", p.DeepLink)
	}

	// Locked encrypted task: redacted notice, never the (possibly sealed) title.
	ev := model.PushEvent{
		Pod:  model.Pod{ID: "pod-secret", Slug: "secret", Encrypted: true},
		Bot:  model.Bot{ID: "task-1", Name: "ops--t1", Kind: model.BotKindTask, ParentBotID: "parent-1", TaskTitle: "SHOULD-NOT-LEAK"},
		Kind: "reply", Body: "secret output",
	}
	redacted := buildPayload(ev, true, true, &taskNotificationCtx{parentName: "Ops", title: taskDisplayTitle(ev.Bot)})
	if !redacted.Redacted {
		t.Fatalf("locked encrypted task not redacted: %+v", redacted)
	}
	if redacted.Title != "Ratchet" || redacted.DeepLink != "/" {
		t.Fatalf("locked task leaked identity: %+v", redacted)
	}
	if strings.Contains(redacted.Title, "SHOULD-NOT-LEAK") || strings.Contains(redacted.Body, "secret") {
		t.Fatalf("locked task leaked ciphertext/body: %+v", redacted)
	}

	// Empty title falls back to "Task #<seq>".
	untitled := &taskNotificationCtx{parentName: "Ops", title: taskDisplayTitle(model.Bot{ID: "task-2", Name: "ops--t2", Kind: model.BotKindTask, ParentBotID: "parent-1", TaskSeq: 7})}
	p2 := buildPayload(model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "task-2", Kind: model.BotKindTask, ParentBotID: "parent-1"},
		Kind: "reply", Body: "done",
	}, false, true, untitled)
	if p2.Title != "Ops › Task #7" {
		t.Fatalf("untitled task title = %q, want %q", p2.Title, "Ops › Task #7")
	}
}

func TestMultiTilePresenceSuppressesAllVisibleTilesAndClearsOnUpdateOrDisconnect(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	const user = "ryan@rymcg.tech"
	_, uaPriv, authSecret := newDevice(t, s, user, srv.URL)

	ctx := context.Background()
	pod := model.Pod{ID: "pod-1", Slug: "infra", DisplayName: "Infra", OwnerUserID: user}
	if _, err := s.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot1 := model.Bot{ID: "bot-1", PodID: pod.ID, Name: "ops", DisplayName: "Ops", State: model.BotStateSleeping}
	bot2 := model.Bot{ID: "bot-2", PodID: pod.ID, Name: "ci", DisplayName: "CI", State: model.BotStateSleeping}
	bot3 := model.Bot{ID: "bot-3", PodID: pod.ID, Name: "bg", DisplayName: "Background", State: model.BotStateSleeping}
	for _, b := range []model.Bot{bot1, bot2, bot3} {
		if _, err := s.CreateBot(ctx, b); err != nil {
			t.Fatalf("CreateBot(%s): %v", b.ID, err)
		}
	}
	task, err := s.CreateTask(ctx, model.Bot{ParentBotID: bot1.ID, TaskTitle: "Investigate latency"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	hub := actor.NewEventHub()
	clientID, _, unsub := hub.SubscribeClient(user)
	defer unsub()

	// Client tiles bot-1 (focused), bot-2, and task simultaneously; bot-3 is NOT visible.
	hub.SetPresence(clientID, bot1.ID, true, bot1.ID, bot2.ID, task.ID)

	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, hub, nil)
	defer n.Close()

	// Replies on ALL three visible tiles must be suppressed. NotifyBotEvent
	// enqueues synchronously into the single FIFO worker, so delivering bot-3
	// next as the sole POST proves all three visible-tile events were dropped.
	for _, visibleBot := range []model.Bot{bot1, bot2, task} {
		n.NotifyBotEvent(ctx, model.PushEvent{
			Pod: pod, Bot: visibleBot, Kind: "reply", Body: "tile update", TriggerEventType: model.EventWebhook,
		})
	}

	// Non-visible bot-3 must still deliver a push notification.
	n.NotifyBotEvent(ctx, model.PushEvent{
		Pod: pod, Bot: bot3, Kind: "reply", MessageSeq: 10, Body: "background reply", TriggerEventType: model.EventWebhook,
	})
	waitFor(t, func() bool { return rec.count() == 1 }, "non-visible bot-3 push")
	if rec.count() != 1 {
		t.Fatalf("expected all 3 visible tiles suppressed and 1 push for bot-3, got %d push POSTs", rec.count())
	}
	var p model.PushPayload
	if err := json.Unmarshal(decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret), &p); err != nil {
		t.Fatalf("decrypt bot-3 payload: %v", err)
	}
	if p.BotID != bot3.ID {
		t.Fatalf("expected push for bot-3, got %q", p.BotID)
	}

	// Closing bot-2's tile updates visible_bot_ids -> bot-2 now notifies, bot-1 & task remain suppressed.
	hub.SetPresence(clientID, bot1.ID, true, bot1.ID, task.ID)
	n.NotifyBotEvent(ctx, model.PushEvent{
		Pod: pod, Bot: task, Kind: "reply", Body: "still tiled", TriggerEventType: model.EventWebhook,
	})
	n.NotifyBotEvent(ctx, model.PushEvent{
		Pod: pod, Bot: bot2, Kind: "reply", MessageSeq: 11, Body: "now closed tile", TriggerEventType: model.EventWebhook,
	})
	waitFor(t, func() bool { return rec.count() == 2 }, "closed tile bot-2 push")
	if err := json.Unmarshal(decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret), &p); err != nil {
		t.Fatalf("decrypt bot-2 payload: %v", err)
	}
	if p.BotID != bot2.ID {
		t.Fatalf("expected push for bot-2, got %q", p.BotID)
	}

	// Client SSE connection closes (expiry) -> formerly focused bot-1 now notifies.
	unsub()
	n.NotifyBotEvent(ctx, model.PushEvent{
		Pod: pod, Bot: bot1, Kind: "reply", MessageSeq: 12, Body: "after disconnect", TriggerEventType: model.EventWebhook,
	})
	_ = n.Close()
	if rec.count() != 3 {
		t.Fatalf("expected 3 total push POSTs, got %d", rec.count())
	}
	if err := json.Unmarshal(decryptRFC8291(t, rec.lastBody(), uaPriv, authSecret), &p); err != nil {
		t.Fatalf("decrypt bot-1 payload: %v", err)
	}
	if p.BotID != bot1.ID {
		t.Fatalf("expected push for bot-1 after disconnect, got %q", p.BotID)
	}
}

func TestNotifyUserEventIsolationAndPreferences(t *testing.T) {
	ctx := context.Background()
	st := newDeviceStore(t)

	ownerRec := &pushRecorder{statusCode: http.StatusCreated}
	bobRec := &pushRecorder{statusCode: http.StatusCreated}
	ownerSrv := httptest.NewServer(http.HandlerFunc(ownerRec.handler))
	defer ownerSrv.Close()
	bobSrv := httptest.NewServer(http.HandlerFunc(bobRec.handler))
	defer bobSrv.Close()

	_, ownerPriv, ownerAuth := newDevice(t, st, "owner", ownerSrv.URL)
	_, _, _ = newDevice(t, st, "bob", bobSrv.URL)

	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, st, nil, nil)
	n.backoff = nil

	n.NotifyUserEvent(ctx, "owner", model.PushPayload{
		Kind:     "alert",
		Title:    "Shared model budget at 80%",
		Body:     "alice has used 800 / 1000 tokens on Shared Qwen",
		DeepLink: "/#/account/llm",
	})
	waitFor(t, func() bool { return ownerRec.count() == 1 }, "owner user-event push")
	if bobRec.count() != 0 {
		t.Fatalf("expected 0 pushes for bob, got %d", bobRec.count())
	}
	var got model.PushPayload
	if err := json.Unmarshal(decryptRFC8291(t, ownerRec.lastBody(), ownerPriv, ownerAuth), &got); err != nil {
		t.Fatalf("decrypt owner payload: %v", err)
	}
	if got.Title != "Shared model budget at 80%" || got.BotID != "" || got.PodID != "" {
		t.Fatalf("unexpected user event payload: %+v", got)
	}

	// Disabling push suppresses NotifyUserEvent too.
	_ = st.UpsertUserSettings(ctx, model.UserSettings{
		User:          "owner",
		PushPrefsJSON: `{"enabled":false}`,
	})
	n.NotifyUserEvent(ctx, "owner", model.PushPayload{
		Kind:  "alert",
		Title: "Should not send",
		Body:  "disabled",
	})
	_ = n.Close()
	if ownerRec.count() != 1 {
		t.Fatalf("expected push disabled to suppress NotifyUserEvent, got %d sends", ownerRec.count())
	}
}

// TestPushFollowsNoRedirect: the endpoint is what a device gave and what was checked; the
// server there cannot send the push, or the endpoint's URL as Referer, to another one.
func TestPushFollowsNoRedirect(t *testing.T) {
	away := &pushRecorder{statusCode: http.StatusCreated}
	awaySrv := httptest.NewServer(http.HandlerFunc(away.handler))
	defer awaySrv.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		s := newDeviceStore(t)
		srv := httptest.NewServer(http.RedirectHandler(awaySrv.URL+"/x", code))
		dev, _, _ := newDevice(t, s, "ryan@rymcg.tech", srv.URL+"/secret")
		n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, nil, nil)
		if err := n.sendOne(context.Background(), dev, model.PushPayload{Kind: "reply"}); err == nil || !strings.Contains(err.Error(), fmt.Sprint("HTTP ", code)) {
			t.Errorf("%d: %v", code, err)
		}
		_ = n.Close()
		srv.Close()
	}
	if away.count() != 0 {
		t.Errorf("%d pushes were redirected", away.count())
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

// TestPushWithSealedKeys: the keys of a device that an older version stored in plain encrypt a
// push, before and after they are sealed. With keys that cannot be read none is sent.
func TestPushWithSealedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ratchet.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sealWithTestKey(t, s)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	dev, private, auth := newDevice(t, s, "ryan", srv.URL)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE push_devices SET p256dh = ?, auth_secret = ?`, dev.P256DH, dev.AuthSecret); err != nil {
		t.Fatal(err)
	}
	send := func(when string, want int) {
		t.Helper()
		n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, &fakeFocus{focused: map[string]bool{}}, nil)
		n.NotifyBotEvent(t.Context(), model.PushEvent{Pod: model.Pod{ID: "p"}, Bot: model.Bot{ID: "b"}, Kind: "reply", MessageSeq: 1, Body: when})
		_ = n.Close()
		if rec.count() != want {
			t.Fatalf("%s: %d pushes, want %d", when, rec.count(), want)
		}
	}
	send("plain", 1)
	if n, _, err := s.SealStoredSecrets(t.Context()); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	send("sealed", 2)
	if body := decryptRFC8291(t, rec.lastBody(), private, auth); !strings.Contains(string(body), "sealed") {
		t.Errorf("the device reads %s", body)
	}
	if _, err := db.Exec(`UPDATE push_devices SET auth_secret = replace(auth_secret, substr(auth_secret, 12, 8), 'AAAAAAAA')`); err != nil {
		t.Fatal(err)
	}
	send("unreadable", 2)
	got, err := s.GetPushDevice(t.Context(), dev.ID)
	if err != nil || got.LastError == "" || strings.Contains(got.LastError, secrets.Prefix) || strings.Contains(got.LastError, dev.P256DH) {
		t.Errorf("%q, %v", got.LastError, err)
	}
}

// A disabled user is told nothing: of a bot, of their account, or by a push that waits in the
// queue or for another attempt. Their device keeps the last event from before.
func TestDisabledUserGetsNoPush(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	dev, _, _ := newDevice(t, s, "member", srv.URL)
	newDevice(t, s, "other", srv.URL)
	set := func(disabled bool) {
		t.Helper()
		if _, err := s.UpdateUserAdmin(t.Context(), model.User{ID: "member", Username: "member", Role: model.UserRoleUser, Disabled: disabled}); err != nil {
			t.Fatal(err)
		}
	}
	notify := func(user string) {
		n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, nil, nil)
		n.NotifyBotEvent(t.Context(), model.PushEvent{Kind: "alert", Bot: model.Bot{ID: "b", Name: "b"}, Body: "for a bot's Pod"})
		n.NotifyUserEvent(t.Context(), user, model.PushPayload{Body: "for the account"})
		_ = n.Close() // sends what is in the queue
	}
	set(true)
	notify("member")
	if got := rec.count(); got != 1 {
		t.Errorf("%d pushes, want 1, for the other user", got)
	}
	if stored, err := s.GetPushDevice(t.Context(), dev.ID); err != nil || stored.LastEventID != "" {
		t.Errorf("stored for the app to ask for: %q, %v", stored.LastEventID, err)
	}
	set(false)
	notify("member")
	if got := rec.count(); got != 4 {
		t.Errorf("enabled again: %d pushes in all, want 4", got)
	}
}

func TestDisabledWhileAPushWaits(t *testing.T) {
	s := newDeviceStore(t)
	disable := func() {
		if _, err := s.UpdateUserAdmin(context.Background(), model.User{ID: "member", Username: "member", Role: model.UserRoleUser, Disabled: true}); err != nil {
			t.Error(err)
		}
	}
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		disable()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	newDevice(t, s, "member", srv.URL)
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, nil, nil)
	n.backoff = []time.Duration{time.Millisecond, time.Millisecond}
	n.NotifyUserEvent(t.Context(), "member", model.PushPayload{Body: "one"})
	n.NotifyUserEvent(t.Context(), "member", model.PushPayload{Body: "two"})
	_ = n.Close()
	if got := posts.Load(); got != 1 {
		t.Errorf("%d attempts, want the one before they were disabled", got)
	}
}

// noUsers cannot say who is disabled.
type noUsers struct{ model.Store }

func (noUsers) GetUser(context.Context, string) (model.User, error) {
	return model.User{}, errors.New("no store")
}

// Without knowing that the user is enabled, and of a user who is gone, nothing is sent.
func TestNoPushToAnUnknownUser(t *testing.T) {
	s := newDeviceStore(t)
	rec := &pushRecorder{statusCode: http.StatusCreated}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	dev, _, _ := newDevice(t, s, "member", srv.URL)
	dev.ID, dev.User = "of-nobody", "nobody"
	if _, err := s.CreatePushDevice(t.Context(), dev); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		st   model.Store
		user string
	}{{noUsers{s}, "member"}, {s, "nobody"}} {
		n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, tc.st, nil, nil)
		n.NotifyBotEvent(t.Context(), model.PushEvent{Kind: "alert", Bot: model.Bot{ID: "b"}, Pod: model.Pod{OwnerUserID: tc.user}, Body: "x"})
		n.NotifyUserEvent(t.Context(), tc.user, model.PushPayload{Body: "x"})
		n.enqueue(pushJob{device: dev})
		_ = n.Close()
	}
	if got := rec.count(); got != 0 {
		t.Errorf("%d pushes", got)
	}
}
