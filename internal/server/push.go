package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/push"
	"github.com/EnigmaCurry/ratchet/internal/tts"
	"github.com/google/uuid"
)

// ipRateLimiter is a simple sliding-window per-key rate limiter (used to bound
// unauthenticated pairing and auth attempts per client IP).
type rateLimitEntry struct {
	at time.Time
	id uint64
}

type ipRateLimiter struct {
	mu      sync.Mutex
	nextID  uint64
	windows map[string][]rateLimitEntry
	limit   int
	window  time.Duration
}

func newIPRateLimiter(limit int, window time.Duration) *ipRateLimiter {
	return &ipRateLimiter{windows: map[string][]rateLimitEntry{}, limit: limit, window: window}
}

func (l *ipRateLimiter) pruneLocked(key string, now time.Time) []rateLimitEntry {
	cutoff := now.Add(-l.window)
	var kept []rateLimitEntry
	for _, e := range l.windows[key] {
		if e.at.After(cutoff) {
			kept = append(kept, e)
		}
	}
	return kept
}

func (l *ipRateLimiter) allowed(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.pruneLocked(key, now)
	l.windows[key] = kept
	return len(kept) < l.limit
}

func (l *ipRateLimiter) record(key string) {
	l.mu.Lock()
	l.nextID++
	l.windows[key] = append(l.windows[key], rateLimitEntry{at: time.Now(), id: l.nextID})
	l.mu.Unlock()
}

// allowAndRecord atomically checks all keys against the window limit, prunes
// expired entries (dropping empty map keys to bound growth), and records one
// entry against every key if all are below the limit.
func (l *ipRateLimiter) allowAndRecord(keys ...string) bool {
	if len(keys) == 0 {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	keptByKey := make(map[string][]rateLimitEntry, len(keys))
	for _, key := range keys {
		kept := l.pruneLocked(key, now)
		if len(kept) == 0 {
			delete(l.windows, key)
		} else {
			l.windows[key] = kept
		}
		if len(kept) >= l.limit {
			return false
		}
		keptByKey[key] = kept
	}
	for _, key := range keys {
		l.nextID++
		l.windows[key] = append(keptByKey[key], rateLimitEntry{at: now, id: l.nextID})
	}
	return true
}

// acquire atomically checks whether key is below the window limit and reserves
// one slot under the same lock, returning (allowed, refund). Calling refund()
// releases that exact reserved slot (idempotent) so successful auth steps do
// not consume the failure budget while failed/abandoned attempts stay counted
// and concurrent bursts cannot race past the limit.
func (l *ipRateLimiter) acquire(key string) (bool, func()) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.pruneLocked(key, now)
	if len(kept) >= l.limit {
		l.windows[key] = kept
		return false, nil
	}
	l.nextID++
	entryID := l.nextID
	l.windows[key] = append(kept, rateLimitEntry{at: now, id: entryID})
	var once sync.Once
	refund := func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			entries := l.windows[key]
			for i := len(entries) - 1; i >= 0; i-- {
				if entries[i].id == entryID {
					l.windows[key] = append(entries[:i], entries[i+1:]...)
					return
				}
			}
		})
	}
	return true, refund
}

// clientIP derives the remote client IP from reverse-proxy headers, falling
// back to the connection's remote address. Moved to hardening.go as a method
// that only trusts forwarding headers in proxy mode; see (*Server).clientIP.

// assetLinksStatement is one entry in the Digital Asset Links JSON document.
type assetLinksStatement struct {
	Relation []string         `json:"relation"`
	Target   assetLinksTarget `json:"target"`
}

type assetLinksTarget struct {
	Namespace              string   `json:"namespace"`
	PackageName            string   `json:"package_name"`
	SHA256CertFingerprints []string `json:"sha256_cert_fingerprints"`
}

// handleAssetLinks serves the dynamically generated /.well-known/assetlinks.json
// document (404 when no signing fingerprints are configured).
func (s *Server) handleAssetLinks(w http.ResponseWriter, r *http.Request) {
	fps := s.deps.Cfg.AndroidSHA256CertFingerprints
	if len(fps) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, []assetLinksStatement{{
		Relation: []string{
			"delegate_permission/common.handle_all_urls",
			"delegate_permission/common.use_as_origin",
		},
		Target: assetLinksTarget{
			Namespace:              "android_app",
			PackageName:            s.deps.Cfg.AndroidPackage,
			SHA256CertFingerprints: fps,
		},
	}})
}

// handlePushPairCode mints a single-use 128-bit pairing code bound to the
// authenticated user (TTL 5m) and returns a ratchet-push:// pair URI.
func (s *Server) handlePushPairCode(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	if user == "" {
		writeError(w, http.StatusBadRequest, "authenticated user is required")
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	rawCode, err := generatePairCode()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "generate pairing code: "+err.Error())
		return
	}
	now := time.Now().UTC()
	expiresAt := now.Add(5 * time.Minute)
	if _, err := s.deps.Store.CreatePushPairCode(r.Context(), model.PushPairCode{
		CodeHash:  sha256Hex(rawCode),
		User:      user,
		Label:     strings.TrimSpace(req.Label),
		ExpiresAt: expiresAt,
		CreatedAt: now,
	}); err != nil {
		s.writeStoreError(w, err)
		return
	}
	origin := s.originFromRequest(r)
	writeJSON(w, http.StatusCreated, map[string]string{
		"code":       rawCode,
		"expires_at": expiresAt.Format(time.RFC3339),
		"pair_uri":   "ratchet-push://pair?origin=" + url.QueryEscape(origin) + "&code=" + rawCode,
	})
}

// handleListPushDevices returns the user's paired devices, omitting capability
// URLs and secrets.
func (s *Server) handleListPushDevices(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	devs, err := s.deps.Store.ListPushDevicesByUser(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := make([]model.PushDeviceSummary, 0, len(devs))
	for _, d := range devs {
		out = append(out, model.PushDeviceSummary{
			ID:         d.ID,
			Label:      d.Label,
			Status:     d.Status,
			LastSentAt: d.LastSentAt,
			LastError:  d.LastError,
			CreatedAt:  d.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": out})
}

// handleDeletePushDevice revokes a paired device belonging to the user.
func (s *Server) handleDeletePushDevice(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	id := r.PathValue("id")
	dev, err := s.deps.Store.GetPushDevice(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if dev.User != user {
		writeError(w, http.StatusNotFound, "device not found")
		return
	}
	if err := s.deps.Store.DeletePushDevice(r.Context(), id); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePushDeviceTest sends an immediate encrypted test push synchronously.
func (s *Server) handlePushDeviceTest(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	if s.deps.Push == nil {
		writeError(w, http.StatusServiceUnavailable, "push notifier unavailable")
		return
	}
	id := r.PathValue("id")
	dev, err := s.deps.Store.GetPushDevice(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if dev.User != user {
		writeError(w, http.StatusNotFound, "device not found")
		return
	}
	if err := s.deps.Push.SendTest(r.Context(), user, id); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleGetNotifications returns the user's normalized push preferences.
func (s *Server) handleGetNotifications(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	prefs := model.DefaultPushPreferences()
	if us, err := s.deps.Store.GetUserSettings(r.Context(), user); err == nil && us != nil {
		prefs = model.NormalizePushPreferences(us.PushPrefsJSON)
	}
	writeJSON(w, http.StatusOK, prefs)
}

// handleUpdateNotifications merges a partial preference update into the user's
// persisted push_prefs_json, preserving unspecified fields.
func (s *Server) handleUpdateNotifications(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	if user == "" {
		writeError(w, http.StatusBadRequest, "authenticated user is required")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	existing := model.DefaultPushPreferences()
	var us *model.UserSettings
	if us, err = s.deps.Store.GetUserSettings(r.Context(), user); err != nil {
		s.writeStoreError(w, err)
		return
	}
	if us != nil {
		existing = model.NormalizePushPreferences(us.PushPrefsJSON)
	}
	merged, err := mergePushPreferences(existing, body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	settings := model.UserSettings{User: user, PushPrefsJSON: string(raw)}
	if us != nil {
		settings.ImageBaseURL = us.ImageBaseURL
		settings.ImageAPIKey = us.ImageAPIKey
		settings.ImageModel = us.ImageModel
		settings.TTSPronunciationsJSON = us.TTSPronunciationsJSON
	}
	if err := s.deps.Store.UpsertUserSettings(r.Context(), settings); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, merged)
}

// mergePushPreferences overlays a partial JSON patch onto existing preferences,
// leaving unspecified fields untouched.
func mergePushPreferences(existing model.PushPreferences, raw []byte) (model.PushPreferences, error) {
	var patch struct {
		Enabled             *bool    `json:"enabled"`
		RepliesMode         *string  `json:"replies_mode"`
		AlwaysPushAlerts    *bool    `json:"always_push_alerts"`
		RedactEncryptedPods *bool    `json:"redact_encrypted_pods"`
		MutedBotIDs         []string `json:"muted_bot_ids"`
	}
	if len(raw) == 0 {
		return existing, nil
	}
	if err := json.Unmarshal(raw, &patch); err != nil {
		return existing, err
	}
	if patch.Enabled != nil {
		existing.Enabled = *patch.Enabled
	}
	if patch.RepliesMode != nil {
		existing.RepliesMode = model.NormalizePushRepliesMode(*patch.RepliesMode)
	}
	if patch.AlwaysPushAlerts != nil {
		existing.AlwaysPushAlerts = *patch.AlwaysPushAlerts
	}
	if patch.RedactEncryptedPods != nil {
		existing.RedactEncryptedPods = *patch.RedactEncryptedPods
	}
	if patch.MutedBotIDs != nil {
		existing.MutedBotIDs = patch.MutedBotIDs
	} else if existing.MutedBotIDs == nil {
		existing.MutedBotIDs = []string{}
	}
	return existing, nil
}

// handlePresence updates the focused-view presence slot for an active SSE
// client, recording the union of bot_id and visible_bot_ids so multi-tile
// layouts suppress notifications for every currently visible tile.
func (s *Server) handlePresence(w http.ResponseWriter, r *http.Request) {
	if s.deps.Presence == nil {
		writeError(w, http.StatusServiceUnavailable, "presence unavailable")
		return
	}
	var req model.PresenceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.ClientID == "" {
		writeError(w, http.StatusBadRequest, "client_id is required")
		return
	}
	var capped []string
	if len(req.VisibleBotIDs) > 0 {
		limit := len(req.VisibleBotIDs)
		if limit > model.MaxPresenceVisibleBots {
			limit = model.MaxPresenceVisibleBots
		}
		seen := make(map[string]struct{}, limit+1)
		primary := strings.TrimSpace(req.BotID)
		if primary != "" {
			seen[primary] = struct{}{}
		}
		capped = make([]string, 0, limit)
		for _, raw := range req.VisibleBotIDs {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			if len(seen) >= model.MaxPresenceVisibleBots {
				break
			}
			seen[id] = struct{}{}
			capped = append(capped, id)
		}
	}
	s.deps.Presence.SetPresence(req.ClientID, req.BotID, req.Visible, capped...)
	w.WriteHeader(http.StatusNoContent)
}

// handlePushDeviceRegister consumes a single-use pairing code and creates a
// paired device, returning its device_id and device_secret (shown once).
func (s *Server) handlePushDeviceRegister(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.pushRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many pairing attempts; try again later")
		return
	}

	var req struct {
		Code     string `json:"code"`
		Label    string `json:"label"`
		Endpoint string `json:"endpoint"`
		P256DH   string `json:"p256dh"`
		Auth     string `json:"auth"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Validate key material and endpoint (no side effects) before consuming the
	// single-use code, so malformed input never burns a pairing code.
	if _, err := push.DecodeP256DH(req.P256DH); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := push.DecodeAuthSecret(req.Auth); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := push.ValidateEndpoint(r.Context(), req.Endpoint, s.deps.Cfg.PushAllowPrivateURLs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	pc, err := s.deps.Store.ConsumePushPairCode(r.Context(), sha256Hex(req.Code))
	if err != nil {
		s.pushRateLimit.record(ip)
		writeError(w, http.StatusUnauthorized, "invalid or expired pairing code")
		return
	}

	deviceID := uuid.NewString()
	secret, err := generateDeviceSecret()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "generate device secret: "+err.Error())
		return
	}
	if _, err := s.deps.Store.CreatePushDevice(r.Context(), model.PushDevice{
		ID:               deviceID,
		User:             pc.User,
		Label:            strings.TrimSpace(req.Label),
		Endpoint:         strings.TrimSpace(req.Endpoint),
		P256DH:           strings.TrimSpace(req.P256DH),
		AuthSecret:       strings.TrimSpace(req.Auth),
		DeviceSecretHash: sha256Hex(secret),
		Status:           model.PushDeviceStatusActive,
	}); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{
		"device_id":     deviceID,
		"device_secret": secret,
	})
}

// handlePushDeviceUpdate rotates endpoint/p256dh/auth/label, resetting the
// device to active (UnifiedPush onNewEndpoint flow).
func (s *Server) handlePushDeviceUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dev, err := s.deps.Store.GetPushDevice(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !s.authenticateDevice(w, r, dev.DeviceSecretHash) {
		return
	}

	var req struct {
		Endpoint string `json:"endpoint"`
		Label    string `json:"label"`
		P256DH   string `json:"p256dh"`
		Auth     string `json:"auth"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if v := strings.TrimSpace(req.Endpoint); v != "" {
		dev.Endpoint = v
	}
	if v := strings.TrimSpace(req.Label); v != "" {
		dev.Label = v
	}
	if v := strings.TrimSpace(req.P256DH); v != "" {
		dev.P256DH = v
	}
	if v := strings.TrimSpace(req.Auth); v != "" {
		dev.AuthSecret = v
	}

	if _, err := push.DecodeP256DH(dev.P256DH); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := push.DecodeAuthSecret(dev.AuthSecret); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := push.ValidateEndpoint(r.Context(), dev.Endpoint, s.deps.Cfg.PushAllowPrivateURLs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.deps.Store.UpdatePushDevice(r.Context(), dev); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePushDeviceDelete self-unregisters a device using its device_secret.
func (s *Server) handlePushDeviceDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dev, err := s.deps.Store.GetPushDevice(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !s.authenticateDevice(w, r, dev.DeviceSecretHash) {
		return
	}
	if err := s.deps.Store.DeletePushDevice(r.Context(), id); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePushDeviceCheck is the low-frequency backstop poll: it returns the most
// recent stored notification payload when the device's last_event_id is stale.
func (s *Server) handlePushDeviceCheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dev, err := s.deps.Store.GetPushDevice(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !s.authenticateDevice(w, r, dev.DeviceSecretHash) {
		return
	}

	queryLastEventID := r.URL.Query().Get("last_event_id")
	since := strings.TrimSpace(r.URL.Query().Get("since"))

	if dev.LastEventID != "" && dev.LastEventID != queryLastEventID {
		newer := true
		if since != "" {
			if dev.LastEventAt == nil {
				newer = false
			} else if sinceT, perr := time.Parse(time.RFC3339, since); perr == nil && !dev.LastEventAt.After(sinceT) {
				newer = false
			}
		}
		if newer {
			var payload model.PushPayload
			_ = json.Unmarshal([]byte(dev.LastPayloadJSON), &payload)
			resp := map[string]any{
				"has_event": true,
				"event_id":  dev.LastEventID,
				"payload":   payload,
			}
			if dev.LastEventAt != nil {
				resp["event_at"] = dev.LastEventAt.UTC().Format(time.RFC3339)
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"has_event": false})
}

// handlePushDeviceTTS synthesizes caller-supplied short text via Phonon TTS for
// a paired Android device authenticated by Bearer device_secret. It is strictly
// generic and stateless with respect to Pods/messages — the phone already
// received the decrypted spoken summary via UnifiedPush and posts it back here
// purely to stream audio in the bot's voice.
func (s *Server) handlePushDeviceTTS(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dev, err := s.deps.Store.GetPushDevice(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !s.authenticateDevice(w, r, dev.DeviceSecretHash) {
		return
	}
	if dev.Status != model.PushDeviceStatusActive {
		writeError(w, http.StatusUnauthorized, "device is not active")
		return
	}

	var req struct {
		Text  string `json:"text"`
		Voice string `json:"voice"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	spoken := capRunes(strings.TrimSpace(req.Text), 1000)
	if spoken == "" {
		writeError(w, http.StatusBadRequest, "text cannot be empty")
		return
	}
	// Morse and chime cues are synthesized here, not by the TTS backend.
	if s.streamTone(w, req.Voice, spoken) {
		return
	}
	if s.deps.TTS == nil || !s.deps.TTS.Enabled() {
		writeError(w, http.StatusServiceUnavailable, "text-to-speech is not configured")
		return
	}
	rules := s.resolveTTSPronunciations(r.Context(), dev.User)
	if rewritten := capRunes(strings.TrimSpace(tts.ApplyPronunciations(spoken, rules)), 1000); rewritten != "" {
		spoken = rewritten
	}
	voice := strings.TrimSpace(req.Voice)
	if voice == "" || strings.EqualFold(voice, "default") {
		voice = s.deps.TTS.DefaultVoice()
	}

	lw := &lazyPCMResponseWriter{ResponseWriter: w, voice: voice, sampleRate: s.deps.TTS.SampleRateForVoice(voice)}
	if err := s.deps.TTS.StreamSpeech(r.Context(), model.SpeechRequest{Text: spoken, Voice: voice, Format: "pcm"}, lw); err != nil {
		if !lw.wroteHeader {
			if s.deps.Logs != nil {
				s.deps.Logs.Record(model.LogEntry{Level: "error", Source: "tts", Message: "Device TTS synthesis failed", Details: err.Error()})
			}
			writeError(w, ttsErrorStatus(err), err.Error())
		}
		return
	}
	if !lw.wroteHeader {
		lw.WriteHeader(http.StatusOK)
	}
}

// authenticateDevice validates an Authorization: Bearer <device_secret> header
// against the stored SHA-256 hash using a constant-time comparison.
func (s *Server) authenticateDevice(w http.ResponseWriter, r *http.Request, deviceSecretHash string) bool {
	secret := bearerSecret(r)
	if secret == "" {
		writeError(w, http.StatusUnauthorized, "missing device secret")
		return false
	}
	got := sha256Hex(secret)
	if subtle.ConstantTimeCompare([]byte(got), []byte(deviceSecretHash)) != 1 {
		writeError(w, http.StatusUnauthorized, "invalid device secret")
		return false
	}
	return true
}

func bearerSecret(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[7:])
}

func (s *Server) originFromRequest(r *http.Request) string {
	if s.deps.Cfg.WebAuthnOrigin != "" {
		return s.deps.Cfg.WebAuthnOrigin
	}
	proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if proto == "" {
		proto = "https"
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	return proto + "://" + host
}

func generatePairCode() (string, error) {
	b := make([]byte, 16) // 128-bit
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func generateDeviceSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
