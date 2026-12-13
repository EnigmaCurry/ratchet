package push

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/google/uuid"
)

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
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

	waitFor(t, func() bool { return rec.count() == 1 }, "push POST")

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

	newDevice(t, s, "ryan@rymcg.tech", srv.URL)
	focus := &fakeFocus{focused: map[string]bool{"bot-1": true}}
	n := NewNotifier(config.Config{PushAllowPrivateURLs: true}, s, focus, nil)
	defer n.Close()

	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "bot-1", Name: "ops"},
		Kind: "reply", Body: "hi", TriggerEventType: model.EventWebhook,
	})
	time.Sleep(50 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatalf("expected focused reply suppressed, got %d posts", rec.count())
	}

	// Alerts still push when focused (always_push_alerts default true).
	n.NotifyBotEvent(context.Background(), model.PushEvent{
		Pod: model.Pod{ID: "pod-1", Slug: "infra"}, Bot: model.Bot{ID: "bot-1", Name: "ops"},
		Kind: "alert", Body: "secret exposed",
	})
	waitFor(t, func() bool { return rec.count() == 1 }, "alert push")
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
	plain := buildPayload(ev, false, true)
	if plain.SpokenText != "All servers are healthy." || plain.TTSVoice != "Harper" {
		t.Fatalf("unencrypted payload missing spoken fields: %+v", plain)
	}

	ev.Pod.Encrypted = true
	redacted := buildPayload(ev, true, true)
	if !redacted.Redacted || redacted.SpokenText != "" || redacted.TTSVoice != "" {
		t.Fatalf("locked encrypted payload leaked spoken fields: %+v", redacted)
	}
}
