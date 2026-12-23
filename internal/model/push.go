package model

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// Push preference constants.
const (
	PushRepliesUnfocused = "unfocused"  // push replies when no tab is focused on the bot (default)
	PushRepliesAsyncOnly = "async_only" // push replies only for async wakes (webhooks/cron/peer/process)
	PushRepliesOff       = "off"        // never push replies

	PushDeviceStatusActive  = "active"
	PushDeviceStatusExpired = "expired"
)

// PushPreferences holds account-level push notification preferences, persisted
// as JSON in user_settings.push_prefs_json.
type PushPreferences struct {
	Enabled             bool     `json:"enabled"`
	RepliesMode         string   `json:"replies_mode"`          // "unfocused" | "async_only" | "off"
	AlwaysPushAlerts    bool     `json:"always_push_alerts"`    // push alerts/interviews/secrets even when a tab is focused
	RedactEncryptedPods bool     `json:"redact_encrypted_pods"` // never leak pod/bot/content for encrypted pods
	MutedBotIDs         []string `json:"muted_bot_ids"`
}

// DefaultPushPreferences returns the canonical default preferences.
func DefaultPushPreferences() PushPreferences {
	return PushPreferences{
		Enabled:             true,
		RepliesMode:         PushRepliesUnfocused,
		AlwaysPushAlerts:    true,
		RedactEncryptedPods: true,
		MutedBotIDs:         []string{},
	}
}

// NormalizePushPreferences parses raw JSON (possibly "{}" or "") and fills in
// every missing field from DefaultPushPreferences so a partial object is safe.
func NormalizePushPreferences(rawJSON string) PushPreferences {
	prefs := DefaultPushPreferences()
	raw := strings.TrimSpace(rawJSON)
	if raw == "" || raw == "{}" {
		return prefs
	}
	var aux struct {
		Enabled             *bool    `json:"enabled"`
		RepliesMode         *string  `json:"replies_mode"`
		AlwaysPushAlerts    *bool    `json:"always_push_alerts"`
		RedactEncryptedPods *bool    `json:"redact_encrypted_pods"`
		MutedBotIDs         []string `json:"muted_bot_ids"`
	}
	if err := json.Unmarshal([]byte(raw), &aux); err != nil {
		return prefs
	}
	if aux.Enabled != nil {
		prefs.Enabled = *aux.Enabled
	}
	if aux.RepliesMode != nil {
		prefs.RepliesMode = NormalizePushRepliesMode(*aux.RepliesMode)
	}
	if aux.AlwaysPushAlerts != nil {
		prefs.AlwaysPushAlerts = *aux.AlwaysPushAlerts
	}
	if aux.RedactEncryptedPods != nil {
		prefs.RedactEncryptedPods = *aux.RedactEncryptedPods
	}
	if aux.MutedBotIDs != nil {
		prefs.MutedBotIDs = aux.MutedBotIDs
	} else {
		prefs.MutedBotIDs = []string{}
	}
	return prefs
}

// NormalizePushRepliesMode canonicalizes a replies_mode value, falling back to
// "unfocused" for anything unrecognized.
func NormalizePushRepliesMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case PushRepliesAsyncOnly:
		return PushRepliesAsyncOnly
	case PushRepliesOff:
		return PushRepliesOff
	default:
		return PushRepliesUnfocused
	}
}

// PushDevice is a paired UnifiedPush endpoint (one Android device subscription).
// Endpoint, AuthSecret and DeviceSecretHash are capability/credential material
// and must never be serialized back to the UI. LastPayloadJSON holds the most
// recent (already preference-filtered and redacted) notification payload for
// the low-frequency /check backstop; it is never returned by list endpoints.
type PushDevice struct {
	ID               string     `json:"id"`
	User             string     `json:"user"`
	Label            string     `json:"label"`
	Endpoint         string     `json:"endpoint"`    // capability URL; never returned by list endpoints
	P256DH           string     `json:"p256dh"`      // base64url uncompressed P-256 point (65 bytes)
	AuthSecret       string     `json:"auth_secret"` // base64url 16-byte auth secret; never returned by list endpoints
	DeviceSecretHash string     `json:"-"`           // hex SHA-256 of the device_secret; never serialized
	Status           string     `json:"status"`      // active | expired
	LastError        string     `json:"last_error,omitempty"`
	LastSentAt       *time.Time `json:"last_sent_at,omitempty"`
	LastEventID      string     `json:"last_event_id,omitempty"`
	LastEventAt      *time.Time `json:"last_event_at,omitempty"`
	LastPayloadJSON  string     `json:"-"` // most recent notification payload JSON; never serialized
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// PushDeviceSummary is the safe projection of a PushDevice returned by the
// authenticated GET /api/push/devices endpoint. It omits endpoint, auth_secret
// and device_secret_hash.
type PushDeviceSummary struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	Status     string     `json:"status"`
	LastSentAt *time.Time `json:"last_sent_at,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// PushPairCode is a single-use pairing code (stored by its SHA-256 hash).
type PushPairCode struct {
	CodeHash  string    `json:"-"`
	User      string    `json:"user"`
	Label     string    `json:"label,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// PushEvent is the notification intent the actor hands to a PushNotifier.
type PushEvent struct {
	Pod              Pod    // source Pod (for CreatedBy, Encrypted, names)
	Bot              Bot    // source Bot (for ID, names)
	Kind             string // "reply" | "interview" | "secret" | "alert"
	MessageSeq       int64
	Body             string // raw plaintext/markdown body (stripped + truncated by the notifier)
	SpokenText       string // optional short plain-spoken summary for background TTS (only when bot TTSEnabled)
	TTSVoice         string // optional Phonon voice name for background TTS
	TriggerEventType string // originating mailbox event type (for async_only reply policy)
}

// PushPayload is the plaintext JSON envelope encrypted into the UnifiedPush
// message body (Section 5 of docs/android-twa.md).
type PushPayload struct {
	V          int    `json:"v"`
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	PodID      string `json:"pod_id"`
	PodName    string `json:"pod_name"`
	BotID      string `json:"bot_id"`
	BotName    string `json:"bot_name"`
	MessageSeq int64  `json:"message_seq"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	SpokenText string `json:"spoken_text,omitempty"`
	TTSVoice   string `json:"tts_voice,omitempty"`
	DeepLink   string `json:"deep_link"`
	Redacted   bool   `json:"redacted"`
	TS         string `json:"ts"`
}

// PushNotifier dispatches encrypted push notifications and supports the
// synchronous device test-push path. Both the actor engine and the HTTP server
// program against this interface; cmd/ratchet wires the single shared instance.
type PushNotifier interface {
	NotifyBotEvent(ctx context.Context, ev PushEvent)
	NotifyUserEvent(ctx context.Context, userID string, payload PushPayload)
	SendTest(ctx context.Context, user, deviceID string) error
	Close() error
}

// MaxPresenceVisibleBots caps the number of unique visible bot IDs tracked per
// SSE client slot so oversized presence payloads cannot allocate unbounded maps.
const MaxPresenceVisibleBots = 64

// PresenceRequest is the JSON payload for POST /api/presence.
// VisibleBotIDs extends single-pane BotID to multi-tile views; PresenceTracker
// tracks the union of BotID and VisibleBotIDs while Visible is true.
type PresenceRequest struct {
	ClientID      string   `json:"client_id"`
	BotID         string   `json:"bot_id,omitempty"`
	VisibleBotIDs []string `json:"visible_bot_ids,omitempty"`
	Visible       bool     `json:"visible"`
}

// PresenceTracker extends EventBroadcaster with per-SSE-connection focused-view
// presence tracking. *actor.EventHub implements both.
type PresenceTracker interface {
	// SubscribeClient registers a presence-capable SSE subscriber for user and
	// returns its random client_id, receive channel, and idempotent unsubscribe.
	SubscribeClient(user string) (clientID string, ch <-chan SSEEvent, unsubscribe func())
	// SetPresence records the visible bot(s) for an active client. The client's
	// visible set is the union of botID and visibleBotIDs (empty IDs ignored).
	SetPresence(clientID, botID string, visible bool, visibleBotIDs ...string)
	// IsBotFocused reports whether any active client is visibly viewing botID.
	IsBotFocused(botID string) bool
}
