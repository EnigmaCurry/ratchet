package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/push"
	"github.com/EnigmaCurry/ratchet/internal/tts"
	"github.com/google/uuid"
)

const (
	// defaultRateLimitMaxKeys bounds distinct keys held in an ipRateLimiter so
	// rotating-IP floods cannot grow memory unboundedly. When full of unexpired
	// entries, new unknown keys fail closed rather than evicting or unblocking
	// already-limited keys.
	defaultRateLimitMaxKeys   = 16384
	rateLimitMaxSweepInterval = time.Minute
)

// ipRateLimiter is a bounded sliding-window per-key rate limiter (used to bound
// unauthenticated pairing, auth, webhook, and Matrix-link attempts). IP keys
// are normalized via clientBucketKey (IPv4 as /32, IPv6 masked to /64); non-IP
// keys (such as "user:<id>" or "mxid:@u:h") pass through unchanged.
type rateLimitEntry struct {
	at time.Time
	id uint64
}

type ipRateLimiter struct {
	mu             sync.Mutex
	nextID         uint64
	windows        map[string][]rateLimitEntry
	limit          int
	window         time.Duration
	maxKeys        int
	now            func() time.Time
	lastSweep      time.Time
	earliestExpiry time.Time
}

func newIPRateLimiter(limit int, window time.Duration) *ipRateLimiter {
	return &ipRateLimiter{
		windows: map[string][]rateLimitEntry{},
		limit:   limit,
		window:  window,
		maxKeys: defaultRateLimitMaxKeys,
	}
}

func (l *ipRateLimiter) nowLocked() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *ipRateLimiter) maxKeysLocked() int {
	if l.maxKeys <= 0 {
		return defaultRateLimitMaxKeys
	}
	return l.maxKeys
}

func (l *ipRateLimiter) sweepIntervalLocked() time.Duration {
	d := l.window / 2
	if d > rateLimitMaxSweepInterval {
		d = rateLimitMaxSweepInterval
	}
	if d <= 0 {
		return time.Second
	}
	return d
}

func (l *ipRateLimiter) noteExpiryLocked(now time.Time) {
	exp := now.Add(l.window)
	if l.earliestExpiry.IsZero() || exp.Before(l.earliestExpiry) {
		l.earliestExpiry = exp
	}
}

func (l *ipRateLimiter) sweepExpiredLocked(now time.Time) {
	cutoff := now.Add(-l.window)
	prunedKeys := 0
	var earliestAt time.Time
	for key, entries := range l.windows {
		kept := entries[:0]
		for _, e := range entries {
			if e.at.After(cutoff) {
				kept = append(kept, e)
				if earliestAt.IsZero() || e.at.Before(earliestAt) {
					earliestAt = e.at
				}
			}
		}
		if len(kept) == 0 {
			delete(l.windows, key)
			prunedKeys++
			continue
		}
		if len(kept) < len(entries) {
			cp := make([]rateLimitEntry, len(kept))
			copy(cp, kept)
			l.windows[key] = cp
		}
	}
	if prunedKeys > 0 && len(l.windows) == 0 {
		l.windows = map[string][]rateLimitEntry{}
	}
	if earliestAt.IsZero() {
		l.earliestExpiry = time.Time{}
	} else {
		l.earliestExpiry = earliestAt.Add(l.window)
	}
	l.lastSweep = now
}

func (l *ipRateLimiter) maybeSweepLocked(now time.Time) {
	if len(l.windows) == 0 {
		return
	}
	if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= l.sweepIntervalLocked() {
		l.sweepExpiredLocked(now)
	}
}

// hasCapacityForNewKeysLocked reports whether adding needed untracked keys
// stays within maxKeys. When full, it sweeps only if the earliest tracked entry
// has reached expiry, ensuring O(1) fail-closed rejection under sustained flood.
func (l *ipRateLimiter) hasCapacityForNewKeysLocked(now time.Time, needed int) bool {
	if needed <= 0 {
		return true
	}
	maxKeys := l.maxKeysLocked()
	if len(l.windows)+needed <= maxKeys {
		return true
	}
	if l.earliestExpiry.IsZero() || !now.Before(l.earliestExpiry) {
		l.sweepExpiredLocked(now)
	}
	return len(l.windows)+needed <= maxKeys
}

func (l *ipRateLimiter) pruneLocked(key string, now time.Time) []rateLimitEntry {
	entries, ok := l.windows[key]
	if !ok {
		return nil
	}
	cutoff := now.Add(-l.window)
	var kept []rateLimitEntry
	for _, e := range entries {
		if e.at.After(cutoff) {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		delete(l.windows, key)
		if len(l.windows) == 0 {
			l.earliestExpiry = time.Time{}
		}
		return nil
	}
	l.windows[key] = kept
	return kept
}

func (l *ipRateLimiter) allowed(key string) bool {
	key = clientBucketKey(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowLocked()
	l.maybeSweepLocked(now)
	kept := l.pruneLocked(key, now)
	if len(kept) == 0 && !l.hasCapacityForNewKeysLocked(now, 1) {
		return false
	}
	return len(kept) < l.limit
}

func (l *ipRateLimiter) record(key string) {
	key = clientBucketKey(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowLocked()
	l.maybeSweepLocked(now)
	kept := l.pruneLocked(key, now)
	if len(kept) == 0 && !l.hasCapacityForNewKeysLocked(now, 1) {
		return
	}
	l.nextID++
	l.windows[key] = append(kept, rateLimitEntry{at: now, id: l.nextID})
	l.noteExpiryLocked(now)
}

// allowAndRecord atomically checks all keys against the window limit, prunes
// expired entries (dropping empty map keys to bound growth), and records one
// entry against every key if all are below the limit and capacity allows.
func (l *ipRateLimiter) allowAndRecord(keys ...string) bool {
	if len(keys) == 0 {
		return true
	}
	normKeys := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, raw := range keys {
		k := clientBucketKey(raw)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		normKeys = append(normKeys, k)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowLocked()
	l.maybeSweepLocked(now)

	newKeys := 0
	for _, key := range normKeys {
		kept := l.pruneLocked(key, now)
		if len(kept) >= l.limit {
			return false
		}
		if len(kept) == 0 {
			newKeys++
		}
	}
	if !l.hasCapacityForNewKeysLocked(now, newKeys) {
		return false
	}
	for _, key := range normKeys {
		l.nextID++
		l.windows[key] = append(l.windows[key], rateLimitEntry{at: now, id: l.nextID})
	}
	l.noteExpiryLocked(now)
	return true
}

// acquire atomically checks whether key is below the window limit and reserves
// one slot under the same lock, returning (allowed, refund). Calling refund()
// releases that exact reserved slot (idempotent, deleting the key if empty) so
// successful auth steps do not consume the failure budget while failed/abandoned
// attempts stay counted and concurrent bursts cannot race past the limit.
func (l *ipRateLimiter) acquire(key string) (bool, func()) {
	key = clientBucketKey(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowLocked()
	l.maybeSweepLocked(now)
	kept := l.pruneLocked(key, now)
	if len(kept) >= l.limit {
		return false, nil
	}
	if len(kept) == 0 && !l.hasCapacityForNewKeysLocked(now, 1) {
		return false, nil
	}
	l.nextID++
	entryID := l.nextID
	l.windows[key] = append(kept, rateLimitEntry{at: now, id: entryID})
	l.noteExpiryLocked(now)
	var once sync.Once
	refund := func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			entries := l.windows[key]
			for i := len(entries) - 1; i >= 0; i-- {
				if entries[i].id == entryID {
					entries = append(entries[:i], entries[i+1:]...)
					if len(entries) == 0 {
						delete(l.windows, key)
						if len(l.windows) == 0 {
							l.earliestExpiry = time.Time{}
						}
					} else {
						l.windows[key] = entries
					}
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

	found := model.DefaultPushPreferences()
	us, err := s.deps.Store.GetUserSettings(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if us != nil {
		found = model.NormalizePushPreferences(us.PushPrefsJSON)
	}
	want, err := mergePushPreferences(found, body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var saved model.PushPreferences
	if _, _, err := s.deps.Store.EditUserSettings(r.Context(), user, func(cur model.UserSettings) (c model.UserSettingsChange, _ error) {
		saved = changePushPreferences(model.NormalizePushPreferences(cur.PushPrefsJSON), found, want)
		raw, err := json.Marshal(saved)
		prefs := string(raw)
		c.PushPrefsJSON = &prefs
		return c, err
	}); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// changePushPreferences returns cur with what makes want of found. What is as it was found
// stays as it is now: the page sends it along.
func changePushPreferences(cur, found, want model.PushPreferences) model.PushPreferences {
	if want.Enabled != found.Enabled {
		cur.Enabled = want.Enabled
	}
	if want.RepliesMode != found.RepliesMode {
		cur.RepliesMode = want.RepliesMode
	}
	if want.AlwaysPushAlerts != found.AlwaysPushAlerts {
		cur.AlwaysPushAlerts = want.AlwaysPushAlerts
	}
	if want.RedactEncryptedPods != found.RedactEncryptedPods {
		cur.RedactEncryptedPods = want.RedactEncryptedPods
	}
	if !slices.Equal(want.MutedBotIDs, found.MutedBotIDs) {
		cur.MutedBotIDs = want.MutedBotIDs
	}
	return cur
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
	if !s.requireActiveOwner(w, r, pc.User) {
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

// handlePushDeviceUpdate rotates endpoint/p256dh/auth/label. A new endpoint or
// key resets the device to active (UnifiedPush onNewEndpoint flow).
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
	if !s.requireActiveOwner(w, r, dev.User) {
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
	// The device knows its own endpoint and keys, so all that it sends counts, also what is
	// as it was found.
	var change model.PushDeviceChange
	found := dev
	if v := strings.TrimSpace(req.Endpoint); v != "" {
		dev.Endpoint = v
		change.Endpoint = &dev.Endpoint
	}
	if v := strings.TrimSpace(req.Label); v != "" {
		change.Label = &v
	}
	if v := strings.TrimSpace(req.P256DH); v != "" {
		dev.P256DH = v
		change.P256DH = &dev.P256DH
	}
	if v := strings.TrimSpace(req.Auth); v != "" {
		dev.AuthSecret = v
		change.AuthSecret = &dev.AuthSecret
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
	_, _, err = s.deps.Store.EditPushDevice(r.Context(), id, func(cur model.PushDevice) (model.PushDeviceChange, error) {
		type subscription struct{ endpoint, key, auth string }
		return change, checkTogether(subscription{found.Endpoint, found.P256DH, found.AuthSecret}, subscription{cur.Endpoint, cur.P256DH, cur.AuthSecret}, func(p *subscription) bool {
			setIfGiven(&p.endpoint, change.Endpoint)
			setIfGiven(&p.key, change.P256DH)
			setIfGiven(&p.auth, change.AuthSecret)
			return true
		})
	})
	if errors.Is(err, errChangedMeanwhile) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handlePushDeviceDelete self-unregisters a device using its device_secret.
// A disabled user may still do that.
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
	if !s.requireActiveOwner(w, r, dev.User) {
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
	if !s.requireActiveOwner(w, r, dev.User) {
		return
	}
	s.admitRequest(w, r, dev.User, func(w http.ResponseWriter, r *http.Request) {
		s.streamDeviceTTS(w, r, dev)
	})
}

func (s *Server) streamDeviceTTS(w http.ResponseWriter, r *http.Request, dev model.PushDevice) {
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
			writeError(w, ttsErrorStatus(err), s.publicSpeechError(r.Context(), "", err))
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
