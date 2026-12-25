package store

import (
	"context"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestPushPairCodeSingleUseAndExpiry(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	code := model.PushPairCode{
		CodeHash:  "hash-1",
		User:      "ryan@rymcg.tech",
		Label:     "Pixel 9",
		ExpiresAt: time.Now().Add(5 * time.Minute).UTC(),
		CreatedAt: time.Now().UTC(),
	}
	created, err := s.CreatePushPairCode(ctx, code)
	if err != nil {
		t.Fatalf("CreatePushPairCode: %v", err)
	}
	if created.CodeHash != code.CodeHash || created.User != code.User {
		t.Fatalf("unexpected created pair code: %+v", created)
	}

	got, err := s.ConsumePushPairCode(ctx, code.CodeHash)
	if err != nil {
		t.Fatalf("ConsumePushPairCode: %v", err)
	}
	if got.User != code.User || got.Label != code.Label {
		t.Fatalf("unexpected consumed pair code: %+v", got)
	}

	// Second consume must fail (single use).
	if _, err := s.ConsumePushPairCode(ctx, code.CodeHash); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound on second consume, got %v", err)
	}

	// Expired code is rejected even without a prior consume.
	expired := model.PushPairCode{
		CodeHash:  "hash-expired",
		User:      "ryan@rymcg.tech",
		ExpiresAt: time.Now().Add(-time.Second).UTC(),
		CreatedAt: time.Now().UTC(),
	}
	if _, err := s.CreatePushPairCode(ctx, expired); err != nil {
		t.Fatalf("CreatePushPairCode(expired): %v", err)
	}
	if _, err := s.ConsumePushPairCode(ctx, expired.CodeHash); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for expired code, got %v", err)
	}

	// Prune removes expired rows.
	n, err := s.PruneExpiredPushPairCodes(ctx)
	if err != nil {
		t.Fatalf("PruneExpiredPushPairCodes: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 pruned code, got %d", n)
	}
}

func TestPushDeviceCRUDAndResult(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	dev := model.PushDevice{
		ID:               "dev-1",
		User:             "ryan@rymcg.tech",
		Label:            "Pixel 9",
		Endpoint:         "https://ntfy.example/secret-token",
		P256DH:           "unused-in-store-test",
		AuthSecret:       "unused-in-store-test",
		DeviceSecretHash: "hash-of-secret",
		Status:           model.PushDeviceStatusActive,
	}
	created, err := s.CreatePushDevice(ctx, dev)
	if err != nil {
		t.Fatalf("CreatePushDevice: %v", err)
	}
	if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Fatalf("expected timestamps on created device: %+v", created)
	}

	got, err := s.GetPushDevice(ctx, "dev-1")
	if err != nil {
		t.Fatalf("GetPushDevice: %v", err)
	}
	if got.Endpoint != dev.Endpoint || got.AuthSecret != dev.AuthSecret || got.DeviceSecretHash != dev.DeviceSecretHash {
		t.Fatalf("GetPushDevice returned wrong fields: %+v", got)
	}

	// Second device for a different user must not appear in user listing.
	other := model.PushDevice{
		ID:               "dev-2",
		User:             "other@example.com",
		Label:            "Tablet",
		Endpoint:         "https://ntfy.example/other-token",
		P256DH:           "x",
		AuthSecret:       "y",
		DeviceSecretHash: "z",
		Status:           model.PushDeviceStatusActive,
	}
	if _, err := s.CreatePushDevice(ctx, other); err != nil {
		t.Fatalf("CreatePushDevice(other): %v", err)
	}

	byUser, err := s.ListPushDevicesByUser(ctx, "ryan@rymcg.tech")
	if err != nil {
		t.Fatalf("ListPushDevicesByUser: %v", err)
	}
	if len(byUser) != 1 || byUser[0].ID != "dev-1" {
		t.Fatalf("expected only dev-1 for ryan, got %+v", byUser)
	}

	active, err := s.ListActivePushDevices(ctx)
	if err != nil {
		t.Fatalf("ListActivePushDevices: %v", err)
	}
	if len(active) != 2 {
		t.Fatalf("expected 2 active devices, got %d", len(active))
	}

	// Rotate endpoint + label; status resets to active, last_error cleared.
	_, updated, err := s.EditPushDevice(ctx, "dev-1", func(model.PushDevice) (model.PushDeviceChange, error) {
		return model.PushDeviceChange{Label: new("Pixel 9 Pro"), Endpoint: new("https://ntfy.example/rotated-token"), P256DH: new("x2"), AuthSecret: new("y2")}, nil
	})
	if err != nil {
		t.Fatalf("EditPushDevice: %v", err)
	}
	if updated.Label != "Pixel 9 Pro" || updated.Endpoint != "https://ntfy.example/rotated-token" {
		t.Fatalf("unexpected updated device: %+v", updated)
	}
	if updated.Status != model.PushDeviceStatusActive || updated.LastError != "" {
		t.Fatalf("expected status reset to active and cleared error: %+v", updated)
	}

	// Mark a successful send.
	sent := time.Now().UTC()
	if err := s.MarkPushDeviceResult(ctx, "dev-1", model.PushDeviceStatusActive, "", &sent); err != nil {
		t.Fatalf("MarkPushDeviceResult(success): %v", err)
	}
	got, err = s.GetPushDevice(ctx, "dev-1")
	if err != nil {
		t.Fatalf("GetPushDevice after mark: %v", err)
	}
	if got.LastSentAt == nil || got.LastError != "" {
		t.Fatalf("expected last_sent_at set and empty error, got %+v", got)
	}

	// Mark expired (404/410) without clobbering last_sent_at.
	if err := s.MarkPushDeviceResult(ctx, "dev-1", model.PushDeviceStatusExpired, "gone", nil); err != nil {
		t.Fatalf("MarkPushDeviceResult(expired): %v", err)
	}
	got, err = s.GetPushDevice(ctx, "dev-1")
	if err != nil {
		t.Fatalf("GetPushDevice after expired: %v", err)
	}
	if got.Status != model.PushDeviceStatusExpired || got.LastError != "gone" {
		t.Fatalf("expected expired/gone, got %+v", got)
	}
	if got.LastSentAt == nil {
		t.Fatal("last_sent_at should be preserved on expiry")
	}

	// Expired devices drop out of the active list.
	active, _ = s.ListActivePushDevices(ctx)
	if len(active) != 1 || active[0].ID != "dev-2" {
		t.Fatalf("expected only dev-2 active, got %+v", active)
	}

	// Delete.
	if err := s.DeletePushDevice(ctx, "dev-1"); err != nil {
		t.Fatalf("DeletePushDevice: %v", err)
	}
	if _, err := s.GetPushDevice(ctx, "dev-1"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	if err := s.DeletePushDevice(ctx, "dev-1"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound on second delete, got %v", err)
	}
}

func TestPushDeviceLatestEvent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	dev := model.PushDevice{
		ID:               "dev-latest",
		User:             "ryan@rymcg.tech",
		Endpoint:         "https://ntfy.example/x",
		P256DH:           "p",
		AuthSecret:       "a",
		DeviceSecretHash: "h",
		Status:           model.PushDeviceStatusActive,
	}
	if _, err := s.CreatePushDevice(ctx, dev); err != nil {
		t.Fatalf("CreatePushDevice: %v", err)
	}

	eventAt := time.Now().UTC().Truncate(time.Second)
	if err := s.UpdatePushDeviceLatestEvent(ctx, "dev-latest", "ev-1", eventAt, `{"v":1,"kind":"reply"}`); err != nil {
		t.Fatalf("UpdatePushDeviceLatestEvent: %v", err)
	}
	got, err := s.GetPushDevice(ctx, "dev-latest")
	if err != nil {
		t.Fatalf("GetPushDevice: %v", err)
	}
	if got.LastEventID != "ev-1" || got.LastPayloadJSON != `{"v":1,"kind":"reply"}` {
		t.Fatalf("unexpected latest event: %+v", got)
	}
	if got.LastEventAt == nil || !got.LastEventAt.Equal(eventAt) {
		t.Fatalf("unexpected last_event_at: %v (want %v)", got.LastEventAt, eventAt)
	}
}

func TestUserSettingsPushPrefsPersistence(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.UpsertUserSettings(ctx, model.UserSettings{
		User:          "ryan@rymcg.tech",
		PushPrefsJSON: `{"enabled":true,"replies_mode":"async_only","muted_bot_ids":["bot-1"]}`,
	}); err != nil {
		t.Fatalf("UpsertUserSettings: %v", err)
	}
	us, err := s.GetUserSettings(ctx, "ryan@rymcg.tech")
	if err != nil {
		t.Fatalf("GetUserSettings: %v", err)
	}
	if us == nil {
		t.Fatal("expected user settings row")
	}
	prefs := model.NormalizePushPreferences(us.PushPrefsJSON)
	if !prefs.Enabled || prefs.RepliesMode != model.PushRepliesAsyncOnly || len(prefs.MutedBotIDs) != 1 {
		t.Fatalf("unexpected prefs: %+v", prefs)
	}
	// Defaults still fill missing fields.
	if !prefs.AlwaysPushAlerts || !prefs.RedactEncryptedPods {
		t.Fatalf("expected defaults to fill missing fields: %+v", prefs)
	}
}
