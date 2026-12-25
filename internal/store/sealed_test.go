package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

// keyed opens the database at path as the server does, with the key file beside it.
func keyed(t testing.TB, path string) (*SQLiteStore, *secrets.Sealer) {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	sealer := secrets.NewFileSealer(path + ".key")
	sealer.SetHasSealedDataCheck(func() (bool, error) { return s.HasSealedSecrets(context.Background()) })
	s.SetSealer(sealer)
	return s, sealer
}

// oldRows is how many rows of each kind oldDatabase makes.
const oldRows = 60

func imageKeyOf(i int) string { return fmt.Sprintf("PLAINimage%04d", i) }
func hookOf(i int) string     { return fmt.Sprintf("PLAINhook%04d", i) }
func p256dhOf(i int) string   { return fmt.Sprintf("PLAINpublic%04d", i) }
func authOf(i int) string     { return fmt.Sprintf("PLAINauth%04d", i) }

// oldDatabase makes a database as a server from before the secrets were sealed leaves it:
// the tables are the same, the secrets are plain, and some rows were changed or removed.
func oldDatabase(t testing.TB, path string) {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pod, err := s.CreatePod(t.Context(), model.Pod{Slug: "p", DisplayName: "p"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := s.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "b", DisplayName: "b"})
	if err != nil {
		t.Fatal(err)
	}
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	filler := strings.Repeat("prompt ", 60)
	for i := range 2 * oldRows { // the second half is removed again
		id := fmt.Sprintf("id%04d", i)
		run(`INSERT INTO user_settings (user, image_api_key, tts_pronunciations_json) VALUES (?, ?, ?)`, id, "PLAINformer"+id, filler)
		run(`INSERT INTO webhooks (id, slug, pod_id, target_bot_id, secret_value, prompt_template, enabled) VALUES (?, ?, ?, ?, ?, ?, 1)`, id, id, pod.ID, bot.ID, hookOf(i), filler)
		run(`INSERT INTO push_devices (id, user, endpoint, p256dh, auth_secret, device_secret_hash, last_payload_json) VALUES (?, 'ryan', 'https://push.example/x', ?, ?, 'h', ?)`, id, p256dhOf(i), authOf(i), filler)
	}
	for i := range oldRows {
		run(`UPDATE user_settings SET image_api_key = ? WHERE user = ?`, imageKeyOf(i), fmt.Sprintf("id%04d", i))
	}
	for _, q := range []string{`DELETE FROM user_settings WHERE user >= ?`, `DELETE FROM webhooks WHERE id >= ?`, `DELETE FROM push_devices WHERE id >= ?`} {
		run(q, fmt.Sprintf("id%04d", oldRows))
	}
}

// forgetOldRows deletes or replaces the secrets of oldDatabase, as an older version does.
func forgetOldRows(t testing.TB, s *SQLiteStore) {
	t.Helper()
	for _, q := range []string{`UPDATE user_settings SET image_api_key = ''`, `DELETE FROM webhooks`, `DELETE FROM push_devices`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// checkOldRows fails unless s reads each secret of oldDatabase.
func checkOldRows(t testing.TB, s *SQLiteStore) {
	t.Helper()
	for i := range oldRows {
		id := fmt.Sprintf("id%04d", i)
		us, err := s.GetUserSettings(context.Background(), id)
		if err != nil || us == nil || us.ImageAPIKey != imageKeyOf(i) || us.ImageAPIKeyUnreadable {
			t.Fatalf("%s: settings %+v, %v", id, us, err)
		}
		wh, err := s.GetWebhookBySlug(context.Background(), id)
		if err != nil || wh.SecretValue != hookOf(i) {
			t.Fatalf("%s: webhook %+v, %v", id, wh, err)
		}
		dev, err := s.GetPushDevice(context.Background(), id)
		if err != nil || dev.P256DH != p256dhOf(i) || dev.AuthSecret != authOf(i) {
			t.Fatalf("%s: device %+v, %v", id, dev, err)
		}
	}
}

// plainIn counts the plain secrets in the files of the database at path.
func plainIn(t testing.TB, path string) (n int) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		n += bytes.Count(data, []byte("PLAIN"))
	}
	return n
}

func TestStoredSecretsAreSealed(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "r.db")
	s, _ := keyed(t, path)
	pod := mustCreatePod(t, s, "p")
	bot, err := s.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", DisplayName: "b"})
	if err != nil {
		t.Fatal(err)
	}
	text := func(v string) *string { return &v }
	for _, change := range []string{"", "again"} {
		image, hook, public, auth := "PLAINimage"+change, "PLAINhook-of-the-pod"+change, "PLAINpublic"+change, "PLAINauth"+change
		if change == "" {
			// The first secret of all: the key is made, which asks the database, while this waits.
			if err := s.UpsertUserSettings(ctx, model.UserSettings{User: "ryan", ImageAPIKey: image}); err != nil {
				t.Fatal(err)
			}
			if wh, err := s.CreateWebhook(ctx, model.Webhook{ID: "w", Slug: "w", PodID: pod.ID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: hook}); err != nil || wh.SecretValue != hook {
				t.Fatal(wh, err)
			}
			if dev, err := s.CreatePushDevice(ctx, model.PushDevice{ID: "d", User: "ryan", Endpoint: "e", P256DH: public, AuthSecret: auth, DeviceSecretHash: "h"}); err != nil || dev.AuthSecret != auth {
				t.Fatal(dev, err)
			}
		} else {
			before, after, err := s.EditUserSettings(ctx, "ryan", func(model.UserSettings) (model.UserSettingsChange, error) {
				return model.UserSettingsChange{ImageAPIKey: &image}, nil
			})
			if err != nil || before.ImageAPIKey != "PLAINimage" || after.ImageAPIKey != image {
				t.Errorf("settings: %+v, %+v, %v", before, after, err)
			}
			if _, after, err := s.EditWebhook(ctx, "w", func(model.Webhook) (model.WebhookChange, error) {
				return model.WebhookChange{SecretValue: &hook}, nil
			}); err != nil || after.SecretValue != hook {
				t.Errorf("webhook: %+v, %v", after, err)
			}
			if _, after, err := s.EditPushDevice(ctx, "d", func(model.PushDevice) (model.PushDeviceChange, error) {
				return model.PushDeviceChange{P256DH: &public, AuthSecret: &auth}, nil
			}); err != nil || after.P256DH != public || after.AuthSecret != auth {
				t.Errorf("device: %+v, %v", after, err)
			}
		}
		us, err := s.GetUserSettings(ctx, "ryan")
		if err != nil || us.ImageAPIKey != image {
			t.Errorf("settings: %+v, %v", us, err)
		}
		byID, _ := s.GetWebhook(ctx, "w")
		bySlug, err := s.GetWebhookBySlug(ctx, "w")
		list, _ := s.ListWebhooksByPod(ctx, pod.ID)
		if err != nil || byID.SecretValue != hook || bySlug.SecretValue != hook || len(list) != 1 || list[0].SecretValue != hook {
			t.Errorf("webhooks: %+v, %+v, %+v, %v", byID, bySlug, list, err)
		}
		of, _ := s.ListPushDevicesByUser(ctx, "ryan")
		active, err := s.ListActivePushDevices(ctx)
		if err != nil || len(of) != 1 || len(active) != 1 || of[0].P256DH != public || active[0].AuthSecret != auth {
			t.Errorf("devices: %+v, %+v, %v", of, active, err)
		}
		if n := plainIn(t, path); n != 0 {
			t.Errorf("%d plain secrets in the files", n)
		}
	}

	// A sealed value is good for its own place only.
	for name, move := range map[string]string{
		"another user":   `INSERT INTO user_settings (user, image_api_key) SELECT 'other', image_api_key FROM user_settings WHERE user = 'ryan'`,
		"another column": `UPDATE push_devices SET p256dh = auth_secret`,
		"another table":  `UPDATE webhooks SET secret_value = (SELECT auth_secret FROM push_devices)`,
	} {
		if _, err := s.db.Exec(move); err != nil {
			t.Fatal(name, err)
		}
	}
	us, err := s.GetUserSettings(ctx, "other")
	if err != nil || us.ImageAPIKey != "" || !us.ImageAPIKeyUnreadable {
		t.Errorf("moved to another user: %+v, %v", us, err)
	}
	if dev, err := s.GetPushDevice(ctx, "d"); err != nil || dev.P256DH != "" || dev.AuthSecret == "" {
		t.Errorf("moved to another column: %+v, %v", dev, err)
	}
	if wh, err := s.GetWebhookBySlug(ctx, "w"); !errors.Is(err, secrets.ErrKeyUnavailable) || wh.SecretValue != "" {
		t.Errorf("moved to another table: %+v, %v", wh, err)
	}
	if sealed, unreadable, err := s.SealStoredSecrets(ctx); sealed != 0 || unreadable != 3 || err != nil {
		t.Errorf("sealed %d, unreadable %d, %v", sealed, unreadable, err)
	}
	// An empty one stays empty, and an unreadable one can be replaced.
	if _, after, err := s.EditWebhook(ctx, "w", func(model.Webhook) (model.WebhookChange, error) {
		return model.WebhookChange{SecretValue: text("a-new-secret-for-it")}, nil
	}); err != nil || after.SecretValue != "a-new-secret-for-it" || after.SecretUnreadable {
		t.Errorf("%+v, %v", after, err)
	}
	if _, after, err := s.EditUserSettings(ctx, "other", func(model.UserSettings) (model.UserSettingsChange, error) {
		return model.UserSettingsChange{ImageAPIKey: text("")}, nil
	}); err != nil || after.ImageAPIKey != "" || after.ImageAPIKeyUnreadable {
		t.Errorf("%+v, %v", after, err)
	}
}

// TestSecretsWithoutTheKey: without the key file no secret is saved in plain, none is read,
// no new key replaces a lost one, and everything else goes on.
func TestSecretsWithoutTheKey(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "r.db")
	oldDatabase(t, path)
	s, _ := keyed(t, path)
	if _, _, err := s.SealStoredSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := os.Remove(path + ".key"); err != nil {
		t.Fatal(err)
	}
	s, sealer := keyed(t, path)
	if err := sealer.VerifyKeyIfSealed(); !errors.Is(err, secrets.ErrKeyUnavailable) {
		t.Errorf("start without the key: %v", err)
	} else {
		t.Log(err)
		for _, part := range []string{path + ".key", "does not exist", "put it back from the backup", "must be entered again"} {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("start without the key: no %q in %q", part, err)
			}
		}
		if strings.Contains(err.Error(), secrets.Prefix) || strings.Contains(err.Error(), "PLAIN") {
			t.Errorf("start without the key: %q shows a secret", err)
		}
	}
	key, prefs := "PLAINnew", "{}"
	_, _, err := s.EditUserSettings(ctx, "id0000", func(model.UserSettings) (model.UserSettingsChange, error) {
		return model.UserSettingsChange{ImageAPIKey: &key}, nil
	})
	if !errors.Is(err, secrets.ErrKeyUnavailable) || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), path) {
		t.Errorf("save a key: %v", err)
	}
	if _, after, err := s.EditUserSettings(ctx, "id0000", func(model.UserSettings) (model.UserSettingsChange, error) {
		return model.UserSettingsChange{PushPrefsJSON: &prefs}, nil
	}); err != nil || !after.ImageAPIKeyUnreadable {
		t.Errorf("save something else: %+v, %v", after, err)
	}
	if _, err := s.GetWebhookBySlug(ctx, "id0000"); !errors.Is(err, secrets.ErrKeyUnavailable) {
		t.Errorf("a delivery: %v", err)
	}
	if err := s.DeleteWebhook(ctx, "id0000"); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(path + ".key"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a new key was made: %v", err)
	}
	s.Close()

	// With a new file, as docs/setup.md says, the server starts and secrets can be entered again.
	newKey := bytes.Repeat([]byte("K"), 32)
	if err := os.WriteFile(path+".key", newKey[:31], 0o600); err != nil {
		t.Fatal(err)
	}
	s, sealer = keyed(t, path)
	if err := sealer.VerifyKeyIfSealed(); err == nil || !strings.Contains(err.Error(), "invalid length") || !strings.Contains(err.Error(), "put it back") || strings.Contains(err.Error(), "KKK") {
		t.Errorf("start with a damaged file: %v", err)
	}
	if err := os.WriteFile(path+".key", newKey, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sealer.VerifyKeyIfSealed(); err != nil {
		t.Errorf("start with a new file: %v", err)
	}
	if sealed, unreadable, err := s.SealStoredSecrets(ctx); sealed != 0 || unreadable != 4*oldRows-1 || err != nil {
		t.Errorf("sealed %d, unreadable %d, %v", sealed, unreadable, err)
	}
	if _, after, err := s.EditUserSettings(ctx, "id0000", func(model.UserSettings) (model.UserSettingsChange, error) {
		return model.UserSettingsChange{ImageAPIKey: &key}, nil
	}); err != nil || after.ImageAPIKey != key {
		t.Errorf("entered again: %+v, %v", after, err)
	}
}

func TestSealStoredSecrets(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "r.db")
	oldDatabase(t, path)
	if n := plainIn(t, path); n < 4*oldRows {
		t.Fatalf("%d plain secrets in the old database", n)
	}
	s, _ := keyed(t, path)
	checkOldRows(t, s) // plain ones can be read as well
	if sealed, unreadable, err := s.SealStoredSecrets(ctx); sealed != 4*oldRows || unreadable != 0 || err != nil {
		t.Fatalf("sealed %d, unreadable %d, %v", sealed, unreadable, err)
	}
	checkOldRows(t, s)
	if done, err := s.ScrubSealedSecrets(ctx); !done || err != nil {
		t.Fatalf("scrub: %v, %v", done, err)
	}
	if n := plainIn(t, path); n != 0 {
		t.Errorf("%d plain secrets are left in the files", n)
	}
	checkOldRows(t, s)
	if sealed, _, err := s.SealStoredSecrets(ctx); sealed != 0 || err != nil {
		t.Errorf("a second time: %d, %v", sealed, err)
	}
	if done, err := s.ScrubSealedSecrets(ctx); done || err != nil {
		t.Errorf("a second scrub: %v, %v", done, err)
	}

	// What an older server stores after a downgrade is sealed by the next start.
	if _, err := s.db.Exec(`UPDATE webhooks SET secret_value = 'PLAINlater' WHERE id = 'id0001'`); err != nil {
		t.Fatal(err)
	}
	if sealed, _, err := s.SealStoredSecrets(ctx); sealed != 1 || err != nil {
		t.Errorf("after a downgrade: %d, %v", sealed, err)
	}
	if done, err := s.ScrubSealedSecrets(ctx); !done || err != nil || plainIn(t, path) != 0 {
		t.Errorf("after a downgrade: %v, %v, %d plain", done, err, plainIn(t, path))
	}
	s.Close()

	// The commands that only read, and the one that cleans, need no key.
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if us, err := ro.GetUserSettings(ctx, "id0002"); err != nil || us.ImageAPIKey != "" || !us.ImageAPIKeyUnreadable {
		t.Errorf("read-only: %+v, %v", us, err)
	}
	ro.Close()
}

// TestScrubOfReplacedSecrets: what is left of plain secrets that were replaced or deleted
// before the first start of this version is removed as well, although none is left to seal,
// and that is done once.
func TestScrubOfReplacedSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	oldDatabase(t, path)
	s, _ := keyed(t, path)
	forgetOldRows(t, s)
	s.Close()
	if plainIn(t, path) == 0 {
		t.Fatal("nothing is left of the plain secrets")
	}
	for start := range 3 {
		s, _ := keyed(t, path)
		if sealed, _, err := s.SealStoredSecrets(t.Context()); sealed != 0 || err != nil {
			t.Errorf("start %d: sealed %d, %v", start, sealed, err)
		}
		if done, err := s.ScrubSealedSecrets(t.Context()); done != (start == 0) || err != nil {
			t.Errorf("start %d: %v, %v", start, done, err)
		}
		if n := plainIn(t, path); n != 0 {
			t.Errorf("start %d: %d plain secrets are left in the files", start, n)
		}
		s.Close()
	}
}

// TestSealingSurvivesKill: a server that is killed while it seals loses no secret, and the
// next start finishes.
func TestSealingSurvivesKill(t *testing.T) {
	if path := os.Getenv("RATCHET_TEST_SEAL"); path != "" {
		s, _ := keyed(t, path)
		fmt.Println("begin")
		_, _, err := s.SealStoredSecrets(t.Context())
		if err == nil {
			_, err = s.ScrubSealedSecrets(t.Context())
		}
		fmt.Println("end", err)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(t.TempDir(), "old.db")
	oldDatabase(t, old)
	data, err := os.ReadFile(old)
	if err != nil {
		t.Fatal(err)
	}
	cut := map[string]int{}
	for i := range 24 {
		path := filepath.Join(t.TempDir(), "r.db")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestSealingSurvivesKill$")
		cmd.Env = append(os.Environ(), "RATCHET_TEST_SEAL="+path)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := out.Read(make([]byte, 6)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(i) * time.Millisecond)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		s, _ := keyed(t, path)
		checkOldRows(t, s)
		sealed, unreadable, err := s.SealStoredSecrets(t.Context())
		if err != nil || unreadable != 0 {
			t.Fatalf("%d ms: %d unreadable, %v", i, unreadable, err)
		}
		done, err := s.ScrubSealedSecrets(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		checkOldRows(t, s)
		if n := plainIn(t, path); n != 0 {
			t.Errorf("%d ms: %d plain secrets are left", i, n)
		}
		s.Close()
		cut[fmt.Sprintf("%d left to seal, scrub left %v", sealed, done)]++
	}
	t.Log(cut)
}

// TestSecretsThatLookSealed: a plain secret that begins as a sealed one does is a plain one:
// without a key file the server starts, reads it and seals it. One that has the whole form of
// a sealed one is never taken for the secret, and not sealed again.
func TestSecretsThatLookSealed(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "r.db")
	oldDatabase(t, path)
	short := secrets.Prefix + base64.StdEncoding.EncodeToString(make([]byte, 27))
	form := secrets.Prefix + base64.StdEncoding.EncodeToString(make([]byte, 28))
	s, sealer := keyed(t, path)
	set := func(value string) {
		t.Helper()
		for _, q := range []string{`UPDATE user_settings SET image_api_key = ?`, `UPDATE webhooks SET secret_value = ?`, `UPDATE push_devices SET p256dh = ?1, auth_secret = ?1`} {
			if _, err := s.db.Exec(q, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	plain := []string{secrets.Prefix, secrets.Prefix + "my-secret", short, form + "=", form + "\n", secrets.Prefix + strings.TrimRight(strings.TrimPrefix(form, secrets.Prefix), "=")}
	for i, want := range plain {
		set(want)
		if i == 0 {
			if err := sealer.VerifyKeyIfSealed(); err != nil {
				t.Errorf("start without a key file: %v", err)
			}
		}
		for _, state := range []string{"plain", "sealed"} {
			us, err := s.GetUserSettings(ctx, "id0001")
			hook, herr := s.GetWebhookBySlug(ctx, "id0001")
			dev, derr := s.GetPushDevice(ctx, "id0001")
			if err != nil || herr != nil || derr != nil || us.ImageAPIKey != want || hook.SecretValue != want || dev.P256DH != want || dev.AuthSecret != want {
				t.Fatalf("%q, %s: %+v, %+v, %+v, %v", want, state, us, hook, dev, errors.Join(err, herr, derr))
			}
			if state == "plain" {
				if sealed, unreadable, err := s.SealStoredSecrets(ctx); sealed != 4*oldRows || unreadable != 0 || err != nil {
					t.Fatalf("%q: sealed %d, unreadable %d, %v", want, sealed, unreadable, err)
				}
			}
		}
	}

	set(form)
	if sealed, unreadable, err := s.SealStoredSecrets(ctx); sealed != 0 || unreadable != 4*oldRows || err != nil {
		t.Errorf("sealed %d, unreadable %d, %v", sealed, unreadable, err)
	}
	us, err := s.GetUserSettings(ctx, "id0001")
	if err != nil || us.ImageAPIKey != "" || !us.ImageAPIKeyUnreadable {
		t.Errorf("%+v, %v", us, err)
	}
	if _, err := s.GetWebhookBySlug(ctx, "id0001"); !errors.Is(err, secrets.ErrKeyUnavailable) {
		t.Errorf("a delivery: %v", err)
	}
	if dev, err := s.GetPushDevice(ctx, "id0001"); err != nil || dev.P256DH != "" || dev.AuthSecret != "" {
		t.Errorf("%+v, %v", dev, err)
	}
	var stored string
	if err := s.db.QueryRow(`SELECT secret_value FROM webhooks WHERE id = 'id0001'`).Scan(&stored); err != nil || stored != form {
		t.Errorf("stored %q, %v", stored, err)
	}
}
