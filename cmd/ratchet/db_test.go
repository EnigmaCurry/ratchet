package main

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// leftOverDB makes a closed database with the rows of a deleted plain and a deleted
// encrypted Pod, and one that exists and has a message from the first.
func leftOverDB(t *testing.T) config.Config {
	t.Helper()
	ctx := context.Background()
	cfg, st := orphanDB(t)
	defer st.Close()
	kr := vault.New()
	st.SetKeyring(kr)
	for _, id := range []string{"id-plain", "id-sealed", "p1"} {
		if id != "p1" {
			pod, err := st.CreatePod(ctx, model.Pod{ID: id, Slug: "secret-" + id, DisplayName: "SECRET", Encrypted: id == "id-sealed", EncryptedDEK: "SECRET", AutoLockSeconds: 3600})
			if err != nil {
				t.Fatal(err)
			}
			if pod.Encrypted {
				kr.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
			}
		}
		if _, err := st.CreateBot(ctx, model.Bot{ID: id + "-bot", PodID: id, Name: "b"}); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if _, err := st.AppendMessage(ctx, model.Message{BotID: id + "-bot", PodID: id, Role: "user", Content: "SECRET", SenderPodID: map[string]string{"p1": "id-plain"}[id]}); err != nil {
				t.Fatal(err)
			}
		}
	}
	execDB(t, cfg.DBPath, `INSERT INTO matrix_rooms (bot_id, room_id, mxid) VALUES ('id-plain-bot', '!SECRET:x', '@u:x')`, `DELETE FROM pods WHERE id LIKE 'id-%'`)
	return cfg
}

func execDB(t *testing.T, path string, queries ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", path) // without foreign keys
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func TestCleanOrphans(t *testing.T) {
	cfg := leftOverDB(t)
	t.Setenv("RATCHET_DATA_DIR", cfg.DataDir)
	t.Setenv("RATCHET_DB_PATH", cfg.DBPath)
	run := func(code int, input string, terminal bool, args ...string) string {
		t.Helper()
		var out, errs bytes.Buffer
		got := dbCommand(context.Background(), append([]string{"clean-orphans"}, args...), strings.NewReader(input), terminal, &out, &errs)
		all := strings.ReplaceAll(out.String()+errs.String(), cfg.DBPath, "DB")
		if got != code {
			t.Errorf("%q: exit code %d, want %d\n%s", args, got, code, all)
		}
		for _, secret := range []string{"SECRET", "id-", "secret-"} {
			if strings.Contains(all, secret) {
				t.Errorf("%q prints %q", args, secret)
			}
		}
		return all
	}
	contains := func(got string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(got, p) {
				t.Errorf("no %q in\n%s", p, got)
			}
		}
	}
	file := func() string {
		t.Helper()
		b, err := os.ReadFile(cfg.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := file()

	// The same counts as doctor's.
	dry := run(0, "", false)
	t.Log(dry)
	contains(dry, "bots                   2 rows of 2 deleted Pods\n", "messages               6 rows of 2 deleted Pods\n", "matrix_rooms           1 row of 1 deleted Pod\n",
		"total                  9 rows\n", "In use, never deleted here", "messages               3 rows of 1 deleted Pod\n", "Nothing was changed")
	section, _, _ := strings.Cut(dry, "  total")
	var counts []string
	for _, m := range regexp.MustCompile(`(?m)^  (\w+) +(\d+ rows? of .*)$`).FindAllStringSubmatch(section, -1) {
		counts = append(counts, m[1]+": "+m[2])
	}
	doctor := orphanRowsDoctorChecks(context.Background(), cfg)
	if want := strings.Join(counts, "; ") + ". "; !strings.HasPrefix(doctor[0].Detail, want) || !strings.Contains(doctor[0].Detail, "`ratchet db clean-orphans`") {
		t.Errorf("doctor says %q, want %q", doctor[0].Detail, want)
	}

	contains(run(1, "delete\n", false, "--apply"), "add --yes")
	for _, input := range []string{"", "\n", "y\n", "yes\n"} {
		contains(run(1, input, true, "--apply"), "Matrix", "its bots leave the rooms", "  1. Stop the Ratchet server first.", "If you have no copy", "DB-wal", `Type "delete"`, "canceled; nothing was changed")
	}
	run(2, "", true, "--yes")
	run(2, "", true, "--apply", "x")
	run(2, "", true, "--nonsense")
	contains(run(0, "", false, "--help"), "Usage: ratchet db clean-orphans")
	if file() != before {
		t.Error("the file has changed")
	}

	server, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := run(1, "", false, "--apply", "--yes"); !strings.Contains(got, "stop it and try again") || strings.Contains(got, "Deleted") {
		t.Errorf("beside a server: %s", got)
	}
	contains(run(0, "", false), "total                  9 rows\n")
	server.Close()

	applied := run(0, "delete\n", true, "--apply")
	t.Log(applied)
	contains(applied, "Deleted:")
	_, after, _ := strings.Cut(applied, "Deleted:\n")
	if table := section[strings.Index(section, "  bots"):]; !strings.HasPrefix(after, table) {
		t.Errorf("deleted\n%s\nwant\n%s", after, table)
	}
	before = file()
	contains(run(0, "", false, "--apply", "--yes"), "Nothing to clean; nothing was changed.", "In use")
	contains(run(0, "", false), "Nothing to clean")
	if file() != before {
		t.Error("the file has changed with nothing to clean")
	}
	if got := orphanRowsDoctorChecks(context.Background(), cfg); got[0].Status != "PASS" {
		t.Errorf("doctor afterwards: %+v", got)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	if msgs, err := st.SearchMessagesFTS(context.Background(), "p1-bot", "SECRET", 10); err != nil || len(msgs) != 3 {
		t.Errorf("%d messages of the Pod that exists, %v", len(msgs), err)
	}
	if rooms, err := st.ListMatrixCleanup(context.Background()); err != nil || len(rooms) != 1 {
		t.Errorf("%d rooms to leave, %v", len(rooms), err)
	}
	st.Close()
}

type writerFunc func(string)

func (f writerFunc) Write(b []byte) (int, error) { f(string(b)); return len(b), nil }

// With --yes, in databases of other versions, with rows made meanwhile, and none at all.
func TestCleanOrphansRefuses(t *testing.T) {
	cfg := leftOverDB(t)
	clean := func(apply, yes bool, stdin io.Reader) string {
		var out bytes.Buffer
		err := cleanOrphans(context.Background(), cfg.DBPath, apply, yes, stdin, true, &out)
		if err != nil {
			return out.String() + "error: " + err.Error()
		}
		return out.String()
	}
	execDB(t, cfg.DBPath, `CREATE TABLE odd (a TEXT, b TEXT, FOREIGN KEY (a, b) REFERENCES bots(id, name))`)
	if got := clean(false, false, nil); !strings.Contains(got, "total                  9 rows") || !strings.Contains(got, "does not know: odd\n") || !strings.Contains(got, "--apply would refuse: ") {
		t.Errorf("newer schema: %s", got)
	}
	if got := clean(true, true, nil); !strings.Contains(got, "error: store: the database is from another version") || strings.Contains(got, "Deleted") {
		t.Errorf("newer schema, --apply: %s", got)
	}
	execDB(t, cfg.DBPath, `DROP TABLE odd`, `ALTER TABLE messages RENAME COLUMN origin TO origins`)
	for _, apply := range []bool{false, true} {
		if got := clean(apply, true, nil); !strings.Contains(got, "error: store: the database is from another version") {
			t.Errorf("older schema: %s", got)
		}
	}
	execDB(t, cfg.DBPath, `ALTER TABLE messages RENAME COLUMN origins TO origin`)
	execDB(t, cfg.DBPath, `UPDATE messages SET pod_id = '' WHERE seq = (SELECT max(seq) FROM messages WHERE bot_id = 'p1-bot')`)
	const empty = "1 row with an empty key in messages.pod_id: not removed by "
	if got := clean(false, false, nil); !strings.Contains(got, "total                  9 rows") || !strings.Contains(got, "\n"+empty+"this command\n") || !strings.Contains(got, "--apply would refuse while") {
		t.Errorf("empty key: %s", got)
	}
	if got := clean(true, true, nil); !strings.Contains(got, empty) || !strings.Contains(got, "error: --apply refuses while") || strings.Contains(got, "Stop the") {
		t.Errorf("empty key, --apply: %s", got)
	}
	doctor := orphanRowsDoctorChecks(context.Background(), cfg)
	if n := len(doctor); n != 3 || doctor[0].Status != "WARN" || doctor[2].Status != "INFO" || !strings.HasPrefix(doctor[2].Detail, empty+"`ratchet db clean-orphans`") {
		t.Errorf("empty key, doctor: %+v", doctor)
	}
	execDB(t, cfg.DBPath, `UPDATE messages SET pod_id = 'p1' WHERE pod_id = ''`)
	var out writerFunc = func(text string) {
		if strings.Contains(text, "Left over") { // counted, and not locked yet
			execDB(t, cfg.DBPath, `INSERT INTO messages (bot_id, pod_id, role, content, created_at) VALUES ('id-plain-bot', 'id-plain', 'user', 'late', 1)`)
		}
	}
	if err := cleanOrphans(context.Background(), cfg.DBPath, true, true, nil, false, out); err == nil || !strings.Contains(err.Error(), "has changed since") {
		t.Errorf("a row was added meanwhile: %v", err)
	}
	if got := clean(true, true, nil); !strings.Contains(got, "Deleted:\n") || !strings.Contains(got, "total                  10 rows") {
		t.Errorf("--yes: %s", got)
	}
	cfg.DBPath += "-none"
	if got := clean(true, true, nil); !strings.Contains(got, "error: there is no such database") {
		t.Errorf("no database: %s", got)
	}
	if _, err := os.Stat(cfg.DBPath); err == nil {
		t.Error("it made one")
	}
}

// TestSealedSecretsNeedNoKeyHere: doctor and clean-orphans neither open nor change the
// secrets that the server has sealed, and need no key file.
func TestSealedSecretsNeedNoKeyHere(t *testing.T) {
	cfg := leftOverDB(t)
	execDB(t, cfg.DBPath,
		`INSERT INTO user_settings (user, image_api_key) VALUES ('alice', 'PLAIN')`,
		`INSERT INTO webhooks (id, slug, pod_id, target_bot_id, secret_value) VALUES ('w', 'w', 'p1', 'p1-bot', 'PLAIN'), ('x', 'x', 'id-plain', 'id-plain-bot', 'PLAIN')`,
		`INSERT INTO push_devices (id, user, endpoint, p256dh, auth_secret, device_secret_hash) VALUES ('d', 'alice', 'e', 'PLAIN', 'PLAIN', 'h')`)
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer, err := secrets.NewFromKey(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st.SetSealer(sealer)
	if n, _, err := st.SealStoredSecrets(t.Context()); n != 5 || err != nil {
		t.Fatal(n, err)
	}
	st.Close()

	if got := orphanRowsDoctorChecks(t.Context(), cfg); got[0].Status != "WARN" || !strings.Contains(got[0].Detail, "webhooks: 1 row of 1 deleted Pod") {
		t.Errorf("doctor: %+v", got)
	}
	var out bytes.Buffer
	if err := cleanOrphans(t.Context(), cfg.DBPath, true, true, nil, false, &out); err != nil {
		t.Fatal(err)
	}
	if got := orphanRowsDoctorChecks(t.Context(), cfg); got[0].Status != "PASS" {
		t.Errorf("doctor after it: %+v", got)
	}
	if st, err = store.Open(cfg.DBPath); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetSealer(sealer)
	us, _ := st.GetUserSettings(t.Context(), "alice")
	dev, _ := st.GetPushDevice(t.Context(), "d")
	hook, err := st.GetWebhookBySlug(t.Context(), "w")
	if err != nil || us == nil || us.ImageAPIKey != "PLAIN" || hook.SecretValue != "PLAIN" || dev.P256DH != "PLAIN" || dev.AuthSecret != "PLAIN" {
		t.Errorf("%+v, %+v, %+v, %v", us, hook, dev, err)
	}
}
