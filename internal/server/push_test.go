package server_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/push"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

const testUser = "ryan@rymcg.tech"

func newPushStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	t.Cleanup(func() { st.Close() })
	if _, err := st.EnsureUser(t.Context(), testUser, testUser, ""); err != nil { // as the page does first
		t.Fatal(err)
	}
	return st
}

func newPushServer(t *testing.T, cfg config.Config, st *store.SQLiteStore, hub *actor.EventHub, pn model.PushNotifier) *server.Server {
	t.Helper()
	if cfg.AuthMode == "" {
		cfg.AuthMode = "proxy"
	}
	fa := &fakeActor{st: st}
	return server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Actor:           fa,
		Hub:             hub,
		Presence:        hub,
		Push:            pn,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
}

func authHdr(r *http.Request) { r.Header.Set("X-Forwarded-User", testUser) }

func doReq(t *testing.T, srv *server.Server, method, path string, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	var rd *strings.Reader
	if body == "" {
		rd = strings.NewReader("")
	} else {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func testDeviceKeys(t *testing.T) (p256dh, authB64 string) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authBytes := make([]byte, 16)
	if _, err := rand.Read(authBytes); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		base64.RawURLEncoding.EncodeToString(authBytes)
}

func TestAssetLinksConfiguredAndUnconfigured(t *testing.T) {
	st := newPushStore(t)

	// Unconfigured: 404.
	unconfigured := newPushServer(t, config.Config{AuthUserHeader: "X-Forwarded-User"}, st, actor.NewEventHub(), nil)
	rec := doReq(t, unconfigured, http.MethodGet, "/.well-known/assetlinks.json", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured assetlinks expected 404, got %d", rec.Code)
	}

	// Configured: 200 + application/json + Cache-Control.
	cfg := config.Config{
		AuthUserHeader:                "X-Forwarded-User",
		AndroidPackage:                "tech.rymcg.ratchet",
		AndroidSHA256CertFingerprints: []string{"AA:BB:CC:DD", "EE:FF:00:11"},
	}
	configured := newPushServer(t, cfg, st, actor.NewEventHub(), nil)
	rec = doReq(t, configured, http.MethodGet, "/.well-known/assetlinks.json", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("configured assetlinks expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=300" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	var doc []struct {
		Relation []string `json:"relation"`
		Target   struct {
			Namespace              string   `json:"namespace"`
			PackageName            string   `json:"package_name"`
			SHA256CertFingerprints []string `json:"sha256_cert_fingerprints"`
		} `json:"target"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode assetlinks: %v", err)
	}
	if len(doc) != 1 || doc[0].Target.PackageName != "tech.rymcg.ratchet" || len(doc[0].Target.SHA256CertFingerprints) != 2 || len(doc[0].Relation) != 2 {
		t.Fatalf("unexpected assetlinks doc: %+v", doc)
	}
}

func TestPushPairingLifecycle(t *testing.T) {
	st := newPushStore(t)
	cfg := config.Config{AuthUserHeader: "X-Forwarded-User", PushAllowPrivateURLs: true}

	// Mock UnifiedPush distributor.
	mockPush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer mockPush.Close()

	hub := actor.NewEventHub()
	pn := push.NewNotifier(cfg, st, hub, nil)
	defer pn.Close()
	srv := newPushServer(t, cfg, st, hub, pn)

	// 1. Mint a pair code (authenticated).
	rec := doReq(t, srv, http.MethodPost, "/api/push/pair-code", `{"label":"Pixel 9"}`, authHdr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("pair-code expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var pair struct {
		Code      string `json:"code"`
		ExpiresAt string `json:"expires_at"`
		PairURI   string `json:"pair_uri"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pair); err != nil {
		t.Fatalf("decode pair: %v", err)
	}
	if pair.Code == "" || !strings.HasPrefix(pair.PairURI, "ratchet-push://pair?origin=") {
		t.Fatalf("unexpected pair response: %+v", pair)
	}

	// 2. Register the device with the single-use code.
	p256dh, authB64 := testDeviceKeys(t)
	regBody := `{"code":"` + pair.Code + `","label":"Pixel 9","endpoint":"` + mockPush.URL + `/push","p256dh":"` + p256dh + `","auth":"` + authB64 + `"}`
	rec = doReq(t, srv, http.MethodPost, "/api/push/device/register", regBody, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var reg struct {
		DeviceID     string `json:"device_id"`
		DeviceSecret string `json:"device_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reg); err != nil {
		t.Fatalf("decode register: %v", err)
	}
	if reg.DeviceID == "" || reg.DeviceSecret == "" {
		t.Fatalf("unexpected register response: %+v", reg)
	}

	// The pair code is now single-use: a second register fails 401.
	rec = doReq(t, srv, http.MethodPost, "/api/push/device/register", regBody, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("second register expected 401, got %d", rec.Code)
	}

	// 3. List devices (authenticated) omits endpoint/auth_secret.
	rec = doReq(t, srv, http.MethodGet, "/api/push/devices", "", authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("list devices expected 200, got %d", rec.Code)
	}
	var list struct {
		Devices []model.PushDeviceSummary `json:"devices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode devices: %v", err)
	}
	if len(list.Devices) != 1 || list.Devices[0].ID != reg.DeviceID {
		t.Fatalf("unexpected device list: %+v", list)
	}
	if list.Devices[0].Status != model.PushDeviceStatusActive {
		t.Fatalf("expected active device, got %+v", list.Devices[0])
	}

	// 4. Rotate endpoint with device secret.
	rotBody := `{"endpoint":"` + mockPush.URL + `/push-rotated","label":"Pixel 9 Pro"}`
	rec = doReq(t, srv, http.MethodPut, "/api/push/device/"+reg.DeviceID, rotBody, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+reg.DeviceSecret)
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Send test push (authenticated).
	rec = doReq(t, srv, http.MethodPost, "/api/push/devices/"+reg.DeviceID+"/test", "", authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("test push expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Self-unregister with device secret.
	rec = doReq(t, srv, http.MethodDelete, "/api/push/device/"+reg.DeviceID, "", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+reg.DeviceSecret)
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := st.GetPushDevice(context.Background(), reg.DeviceID); err == nil {
		t.Fatal("expected device deleted")
	}
}

func TestPushDeviceRegisterRateLimiting(t *testing.T) {
	st := newPushStore(t)
	cfg := config.Config{AuthUserHeader: "X-Forwarded-User"}
	srv := newPushServer(t, cfg, st, actor.NewEventHub(), nil)

	p256dh, authB64 := testDeviceKeys(t)
	// Public literal IP endpoint passes SSRF without DNS; bogus code hits the limiter.
	body := `{"code":"bogus-code","label":"x","endpoint":"https://1.1.1.1/push","p256dh":"` + p256dh + `","auth":"` + authB64 + `"}`

	for i := 0; i < 5; i++ {
		rec := doReq(t, srv, http.MethodPost, "/api/push/device/register", body, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401 for bad code, got %d", i+1, rec.Code)
		}
	}
	rec := doReq(t, srv, http.MethodPost, "/api/push/device/register", body, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 5 failures, got %d", rec.Code)
	}
}

func TestPushDeviceBearerAuth(t *testing.T) {
	st := newPushStore(t)
	cfg := config.Config{AuthUserHeader: "X-Forwarded-User"}
	srv := newPushServer(t, cfg, st, actor.NewEventHub(), nil)

	secret := "correct-secret"
	sum := sha256.Sum256([]byte(secret))
	p256dh, authB64 := testDeviceKeys(t)
	if _, err := st.CreatePushDevice(context.Background(), model.PushDevice{
		ID:               "dev-auth",
		User:             testUser,
		Endpoint:         "https://1.1.1.1/push",
		P256DH:           p256dh,
		AuthSecret:       authB64,
		DeviceSecretHash: hex.EncodeToString(sum[:]),
		Status:           model.PushDeviceStatusActive,
	}); err != nil {
		t.Fatalf("CreatePushDevice: %v", err)
	}

	// Wrong secret -> 401.
	rec := doReq(t, srv, http.MethodDelete, "/api/push/device/dev-auth", "", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer wrong-secret")
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret expected 401, got %d", rec.Code)
	}
	// Missing secret -> 401.
	rec = doReq(t, srv, http.MethodDelete, "/api/push/device/dev-auth", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing secret expected 401, got %d", rec.Code)
	}
	// Correct secret -> 200.
	rec = doReq(t, srv, http.MethodDelete, "/api/push/device/dev-auth", "", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+secret)
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("correct secret expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPushDeviceCheckEndpoint(t *testing.T) {
	st := newPushStore(t)
	cfg := config.Config{AuthUserHeader: "X-Forwarded-User"}
	srv := newPushServer(t, cfg, st, actor.NewEventHub(), nil)

	secret := "check-secret"
	sum := sha256.Sum256([]byte(secret))
	p256dh, authB64 := testDeviceKeys(t)
	now := time.Now().UTC()
	if _, err := st.CreatePushDevice(context.Background(), model.PushDevice{
		ID:               "dev-check",
		User:             testUser,
		Endpoint:         "https://1.1.1.1/push",
		P256DH:           p256dh,
		AuthSecret:       authB64,
		DeviceSecretHash: hex.EncodeToString(sum[:]),
		Status:           model.PushDeviceStatusActive,
	}); err != nil {
		t.Fatalf("CreatePushDevice: %v", err)
	}
	if err := st.UpdatePushDeviceLatestEvent(context.Background(), "dev-check", "ev-1", now, `{"v":1,"id":"ev-1","kind":"reply","title":"Ratchet","body":"hi"}`); err != nil {
		t.Fatalf("UpdatePushDeviceLatestEvent: %v", err)
	}

	bearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+secret) }

	// Unauthorized -> 401.
	rec := doReq(t, srv, http.MethodGet, "/api/push/device/dev-check/check", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized check expected 401, got %d", rec.Code)
	}

	// No query -> has_event true.
	rec = doReq(t, srv, http.MethodGet, "/api/push/device/dev-check/check", "", bearer)
	if rec.Code != http.StatusOK {
		t.Fatalf("check expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		HasEvent bool              `json:"has_event"`
		EventID  string            `json:"event_id"`
		EventAt  string            `json:"event_at"`
		Payload  model.PushPayload `json:"payload"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode check: %v", err)
	}
	if !resp.HasEvent || resp.EventID != "ev-1" || resp.Payload.Kind != "reply" {
		t.Fatalf("unexpected check response: %+v", resp)
	}

	// Matching last_event_id -> has_event false.
	rec = doReq(t, srv, http.MethodGet, "/api/push/device/dev-check/check?last_event_id=ev-1", "", bearer)
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode check: %v", err)
	}
	if resp.HasEvent {
		t.Fatalf("expected has_event false when last_event_id matches, got %+v", resp)
	}

	// Stale id + since in the past -> has_event true.
	past := now.Add(-time.Hour).Format(time.RFC3339)
	rec = doReq(t, srv, http.MethodGet, "/api/push/device/dev-check/check?last_event_id=ev-0&since="+url.QueryEscape(past), "", bearer)
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode check: %v", err)
	}
	if !resp.HasEvent {
		t.Fatalf("expected has_event true for stale id + past since, got %+v", resp)
	}

	// Stale id + since in the future -> has_event false.
	future := now.Add(time.Hour).Format(time.RFC3339)
	rec = doReq(t, srv, http.MethodGet, "/api/push/device/dev-check/check?last_event_id=ev-0&since="+url.QueryEscape(future), "", bearer)
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode check: %v", err)
	}
	if resp.HasEvent {
		t.Fatalf("expected has_event false for future since, got %+v", resp)
	}
}

func TestPresenceEndpoint(t *testing.T) {
	st := newPushStore(t)
	cfg := config.Config{AuthUserHeader: "X-Forwarded-User"}
	hub := actor.NewEventHub()
	srv := newPushServer(t, cfg, st, hub, nil)

	clientID, _, unsub := hub.SubscribeClient(testUser)
	defer unsub()

	rec := doReq(t, srv, http.MethodPost, "/api/presence", `{"client_id":"`+clientID+`","bot_id":"bot-1","visible":true}`, authHdr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("presence expected 204, got %d", rec.Code)
	}
	if !hub.IsBotFocused("bot-1") {
		t.Fatal("expected bot-1 focused")
	}
	if hub.IsBotFocused("bot-2") {
		t.Fatal("bot-2 should not be focused")
	}

	// Hide -> no longer focused.
	rec = doReq(t, srv, http.MethodPost, "/api/presence", `{"client_id":"`+clientID+`","bot_id":"bot-1","visible":false}`, authHdr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("presence hide expected 204, got %d", rec.Code)
	}
	if hub.IsBotFocused("bot-1") {
		t.Fatal("expected bot-1 unfocused after hide")
	}

	// Unknown client is ignored (still 204).
	rec = doReq(t, srv, http.MethodPost, "/api/presence", `{"client_id":"nope","bot_id":"bot-1","visible":true}`, authHdr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("unknown client presence expected 204, got %d", rec.Code)
	}
}

func TestMultiBotPresenceEndpointAndClientExpiry(t *testing.T) {
	st := newPushStore(t)
	cfg := config.Config{AuthUserHeader: "X-Forwarded-User"}
	hub := actor.NewEventHub()
	srv := newPushServer(t, cfg, st, hub, nil)

	clientA, _, unsubA := hub.SubscribeClient(testUser)
	defer unsubA()
	clientB, _, unsubB := hub.SubscribeClient(testUser)
	defer unsubB()

	// Tab A tiles bot-1 (focused), bot-2, and task-3; union of bot_id + visible_bot_ids is tracked.
	rec := doReq(t, srv, http.MethodPost, "/api/presence",
		`{"client_id":"`+clientA+`","bot_id":"bot-1","visible_bot_ids":["bot-2","task-3"],"visible":true}`,
		authHdr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("multi-bot presence expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"bot-1", "bot-2", "task-3"} {
		if !hub.IsBotFocused(id) {
			t.Fatalf("expected %s focused", id)
		}
		if !hub.IsBotFocusedByUser(testUser, id) {
			t.Fatalf("expected %s focused by %s", id, testUser)
		}
		if hub.IsBotFocusedByUser("other@example.com", id) {
			t.Fatalf("%s must not appear focused for unrelated user", id)
		}
	}
	if hub.IsBotFocused("bot-4") {
		t.Fatal("non-visible bot-4 must not be focused")
	}

	// Tab B views bot-4 via visible_bot_ids alone (omitting bot_id).
	rec = doReq(t, srv, http.MethodPost, "/api/presence",
		`{"client_id":"`+clientB+`","visible_bot_ids":["bot-4"],"visible":true}`,
		authHdr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("tab B presence expected 204, got %d", rec.Code)
	}
	if !hub.IsBotFocused("bot-4") {
		t.Fatal("expected bot-4 focused from tab B")
	}

	// Tab A closes tile bot-2 (update replaces Tab A's visible set cleanly).
	rec = doReq(t, srv, http.MethodPost, "/api/presence",
		`{"client_id":"`+clientA+`","bot_id":"bot-1","visible_bot_ids":["bot-1","task-3"],"visible":true}`,
		authHdr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("update presence expected 204, got %d", rec.Code)
	}
	if hub.IsBotFocused("bot-2") {
		t.Fatal("expected closed tile bot-2 unfocused after update")
	}
	if !hub.IsBotFocused("bot-1") || !hub.IsBotFocused("task-3") {
		t.Fatal("expected remaining tiles bot-1 and task-3 still focused")
	}

	// Tab A hides (visible: false) -> Tab A's tiles clear while Tab B's bot-4 stays focused.
	rec = doReq(t, srv, http.MethodPost, "/api/presence",
		`{"client_id":"`+clientA+`","bot_id":"bot-1","visible_bot_ids":["bot-1","task-3"],"visible":false}`,
		authHdr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("hide presence expected 204, got %d", rec.Code)
	}
	if hub.IsBotFocused("bot-1") || hub.IsBotFocused("task-3") {
		t.Fatal("expected Tab A tiles unfocused when tab hidden")
	}
	if !hub.IsBotFocused("bot-4") {
		t.Fatal("expected Tab B bot-4 still focused")
	}

	// Tab B disconnects / expires -> bot-4 clears automatically.
	unsubB()
	if hub.IsBotFocused("bot-4") {
		t.Fatal("expected bot-4 unfocused after Tab B SSE disconnect")
	}

	// Oversized visible_bot_ids payload (with blanks/duplicates + >MaxPresenceVisibleBots
	// IDs) is capped cleanly at model.MaxPresenceVisibleBots unique non-empty IDs
	// (always retaining primary bot_id).
	clientC, _, unsubC := hub.SubscribeClient(testUser)
	defer unsubC()
	oversized := make([]string, 0, 200)
	for i := 0; i < 40; i++ {
		oversized = append(oversized, "", "   ")
	}
	for i := 0; i < model.MaxPresenceVisibleBots+20; i++ {
		oversized = append(oversized, fmt.Sprintf("tile-bot-%03d", i))
	}
	bodyBytes, err := json.Marshal(model.PresenceRequest{
		ClientID:      clientC,
		BotID:         "primary-focused-bot",
		VisibleBotIDs: oversized,
		Visible:       true,
	})
	if err != nil {
		t.Fatalf("marshal oversized presence: %v", err)
	}
	rec = doReq(t, srv, http.MethodPost, "/api/presence", string(bodyBytes), authHdr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("oversized presence expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if !hub.IsBotFocused("primary-focused-bot") {
		t.Fatal("expected primary-focused-bot to remain tracked")
	}
	// Primary bot occupies 1 slot, so first MaxPresenceVisibleBots-1 unique tile IDs fit.
	lastKept := fmt.Sprintf("tile-bot-%03d", model.MaxPresenceVisibleBots-2)
	firstDropped := fmt.Sprintf("tile-bot-%03d", model.MaxPresenceVisibleBots-1)
	if !hub.IsBotFocused(lastKept) {
		t.Fatalf("expected %s within cap to be focused", lastKept)
	}
	if hub.IsBotFocused(firstDropped) {
		t.Fatalf("expected %s beyond cap (%d) to be dropped", firstDropped, model.MaxPresenceVisibleBots)
	}
}

func TestNotificationPreferencesEndpoints(t *testing.T) {
	st := newPushStore(t)
	cfg := config.Config{AuthUserHeader: "X-Forwarded-User"}
	srv := newPushServer(t, cfg, st, actor.NewEventHub(), nil)

	// Defaults on first read.
	rec := doReq(t, srv, http.MethodGet, "/api/account/notifications", "", authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET notifications expected 200, got %d", rec.Code)
	}
	var prefs model.PushPreferences
	if err := json.Unmarshal(rec.Body.Bytes(), &prefs); err != nil {
		t.Fatalf("decode prefs: %v", err)
	}
	if !prefs.Enabled || prefs.RepliesMode != model.PushRepliesUnfocused || !prefs.AlwaysPushAlerts || !prefs.RedactEncryptedPods {
		t.Fatalf("unexpected default prefs: %+v", prefs)
	}

	// Partial update preserves unspecified fields.
	rec = doReq(t, srv, http.MethodPut, "/api/account/notifications", `{"replies_mode":"off","muted_bot_ids":["bot-1"]}`, authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT notifications expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &prefs); err != nil {
		t.Fatalf("decode put prefs: %v", err)
	}
	if prefs.RepliesMode != model.PushRepliesOff || !prefs.Enabled || !prefs.AlwaysPushAlerts {
		t.Fatalf("unexpected merged prefs: %+v", prefs)
	}
	if len(prefs.MutedBotIDs) != 1 || prefs.MutedBotIDs[0] != "bot-1" {
		t.Fatalf("unexpected muted bots: %+v", prefs.MutedBotIDs)
	}

	// Persisted across reads.
	rec = doReq(t, srv, http.MethodGet, "/api/account/notifications", "", authHdr)
	if err := json.Unmarshal(rec.Body.Bytes(), &prefs); err != nil {
		t.Fatalf("decode get prefs: %v", err)
	}
	if prefs.RepliesMode != model.PushRepliesOff {
		t.Fatalf("expected persisted replies_mode off, got %q", prefs.RepliesMode)
	}
}

func TestPushDeviceTTS(t *testing.T) {
	st := newPushStore(t)
	cfg := config.Config{AuthUserHeader: "X-Forwarded-User", PushAllowPrivateURLs: true}
	hub := actor.NewEventHub()
	srvUnconfigured := newPushServer(t, cfg, st, hub, nil)

	// Pair a device first.
	rec := doReq(t, srvUnconfigured, http.MethodPost, "/api/push/pair-code", `{"label":"Pixel"}`, authHdr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("pair-code expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var pairResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pairResp); err != nil {
		t.Fatalf("decode pair: %v", err)
	}
	p256, authKey := testDeviceKeys(t)
	regBody, _ := json.Marshal(map[string]string{
		"code":     pairResp.Code,
		"label":    "Pixel",
		"endpoint": "https://ntfy.example/up-tts?up=1",
		"p256dh":   p256,
		"auth":     authKey,
	})
	rec = doReq(t, srvUnconfigured, http.MethodPost, "/api/push/device/register", string(regBody), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var regResp struct {
		DeviceID     string `json:"device_id"`
		DeviceSecret string `json:"device_secret"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &regResp)

	ttsPath := "/api/push/device/" + regResp.DeviceID + "/tts"
	devHdr := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+regResp.DeviceSecret) }

	// Unconfigured TTS -> 503.
	rec = doReq(t, srvUnconfigured, http.MethodPost, ttsPath, `{"text":"Hello"}`, devHdr)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured tts expected 503, got %d", rec.Code)
	}

	// Configured server with fake TTS engine.
	cfg.AuthMode = "proxy"
	ft := &fakeTTS{
		enabled:      true,
		defaultVoice: "Harper",
		voiceRates:   map[string]int{"caramel-2-female": 48000},
		pcm:          []byte{1, 2, 3, 4, 5, 6},
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Actor:           &fakeActor{st: st},
		Hub:             hub,
		Presence:        hub,
		TTS:             ft,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	// Missing / wrong bearer secret -> 401.
	rec = doReq(t, srv, http.MethodPost, ttsPath, `{"text":"Hello"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth expected 401, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodPost, ttsPath, `{"text":"Hello"}`, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer wrong")
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad auth expected 401, got %d", rec.Code)
	}

	// Blank text -> 400.
	rec = doReq(t, srv, http.MethodPost, ttsPath, `{"text":"   "}`, devHdr)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("blank text expected 400, got %d", rec.Code)
	}

	// Valid Phonon request -> 200 audio/pcm + X-TTS-Sample-Rate: 24000.
	rec = doReq(t, srv, http.MethodPost, ttsPath, `{"text":"Build finished cleanly.","voice":"Clara"}`, devHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid tts expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if sr := rec.Header().Get("X-TTS-Sample-Rate"); sr != "24000" {
		t.Fatalf("X-TTS-Sample-Rate = %q, want 24000", sr)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/pcm; rate=24000; encoding=signed-integer; bits=16; channels=1" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if len(rec.Body.Bytes()) != len(ft.pcm) {
		t.Fatalf("body bytes = %d, want %d", len(rec.Body.Bytes()), len(ft.pcm))
	}
	if ft.lastReq.Voice != "Clara" || ft.lastReq.Text != "Build finished cleanly." {
		t.Fatalf("unexpected TTS req: %+v", ft.lastReq)
	}

	// Valid Caramel request -> 200 audio/pcm; rate=48000 + X-TTS-Sample-Rate: 48000.
	rec = doReq(t, srv, http.MethodPost, ttsPath, `{"text":"Deploy succeeded.","voice":"caramel-2-female"}`, devHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("caramel device tts expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if sr := rec.Header().Get("X-TTS-Sample-Rate"); sr != "48000" {
		t.Fatalf("Caramel X-TTS-Sample-Rate = %q, want 48000", sr)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/pcm; rate=48000; encoding=signed-integer; bits=16; channels=1" {
		t.Fatalf("Caramel Content-Type = %q", ct)
	}
	if ft.lastReq.Voice != "caramel-2-female" {
		t.Fatalf("unexpected Caramel TTS voice: %+v", ft.lastReq)
	}

	// Reserved tone cue ("morse") still emits 24000 Hz even when Caramel voices are present.
	rec = doReq(t, srv, http.MethodPost, ttsPath, `{"text":"OK","voice":"morse"}`, devHdr)
	if rec.Code != http.StatusOK || rec.Header().Get("X-TTS-Sample-Rate") != "24000" || rec.Body.Len() == 0 {
		t.Fatalf("morse device tts: code=%d sr=%q bytes=%d", rec.Code, rec.Header().Get("X-TTS-Sample-Rate"), rec.Body.Len())
	}
}
