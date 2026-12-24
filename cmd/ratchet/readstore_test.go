package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// readCommands run what only reads the database.
var readCommands = map[string]func() int{
	"auth users":    func() int { return runAuth([]string{"users"}) },
	"auth sessions": func() int { return runAuth([]string{"sessions"}) },
	"llm list":      func() int { return runLLMForTest("list") },
	"llm grants":    func() int { return runLLMForTest("grants") },
	"llm usage":     func() int { return runLLMForTest("usage") },
}

func runLLMForTest(args ...string) int {
	var out, errOut bytes.Buffer
	return executeLLM(args, strings.NewReader(""), &out, &errOut)
}

func fidoConfig(t *testing.T) config.Config {
	dir := t.TempDir()
	path := filepath.Join(dir, "ratchet.db")
	t.Setenv("RATCHET_DATA_DIR", dir)
	t.Setenv("RATCHET_DB_PATH", path)
	return config.Config{DataDir: dir, DBPath: path, AuthMode: "fido", PublicURL: "https://ratchet.example.com", TLSMode: "selfsigned"}
}

func doctorStatus(t *testing.T, cfg config.Config, name string) (status, detail string) {
	t.Helper()
	for _, c := range runDoctorChecks(context.Background(), cfg, doctorDeps{FusePath: filepath.Join(cfg.DataDir, "no-fuse")}) {
		if c.Name == name {
			status, detail = c.Status, c.Detail
		}
	}
	return status, detail
}

func TestReadCommandsMakeNoDatabase(t *testing.T) {
	cfg := fidoConfig(t)
	for name, run := range readCommands {
		if rc := run(); rc != 0 && strings.HasPrefix(name, "auth") {
			t.Errorf("%s: exit status %d", name, rc)
		} else if rc == 0 && strings.HasPrefix(name, "llm") {
			t.Errorf("%s: exit status 0 without a database", name)
		}
	}
	if status, detail := doctorStatus(t, cfg, "fido-auth"); status != "WARN" || !strings.HasPrefix(detail, "0 login passkeys enrolled") {
		t.Errorf("doctor: %s %s", status, detail)
	}
	if _, err := os.Stat(cfg.DBPath); err == nil {
		t.Error("a command that reads made a database")
	}
}

// Beside a server that writes all the time they change nothing in the database, and no
// message stays out of the search.
func TestReadCommandsBesideAServer(t *testing.T) {
	ctx := context.Background()
	cfg := fidoConfig(t)
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureUser(ctx, "admin", "admin", model.UserRoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBot(ctx, model.Bot{ID: "b", PodID: "p", Name: "b", State: model.BotStateSleeping}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// What store.Open would put back.
	if _, err := db.Exec(`DROP TRIGGER pods_owner_matrix_au`); err != nil {
		t.Fatal(err)
	}
	count := func(query string) (n int) {
		t.Helper()
		if err := db.QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	version := count(`PRAGMA schema_version`)

	stop, done := make(chan struct{}), make(chan int)
	go func() {
		n := 0
		defer func() { done <- n }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := st.AppendMessage(ctx, model.Message{BotID: "b", PodID: "p", Role: "user", Content: "zebra"}); err != nil {
				t.Errorf("the server's write failed: %v", err)
				return
			}
			n++
		}
	}()
	for range 10 {
		for name, run := range readCommands {
			if rc := run(); rc != 0 {
				t.Errorf("%s: exit status %d", name, rc)
			}
		}
		for _, check := range []string{"fido-auth", "llm", orphanRowsCheck} {
			if status, detail := doctorStatus(t, cfg, check); status == "FAIL" || strings.Contains(detail, "not") {
				t.Errorf("doctor: %s %s %s", check, status, detail)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	n := <-done
	if v := count(`PRAGMA schema_version`); v != version {
		t.Errorf("schema version %d, was %d", v, version)
	}
	if got := count(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'zebra'`); got != n || n < 20 {
		t.Errorf("%d of %d messages are in the search index", got, n)
	}
}

// Doctor does not update an older database, and does not fail for it; a command that
// has to read it does update it, as before.
func TestReadCommandsOlderDatabase(t *testing.T) {
	cfg := fidoConfig(t)
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE users DROP COLUMN allow_private_llm_endpoints`); err != nil {
		t.Fatal(err)
	}
	columns := func() (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('users') WHERE name = 'allow_private_llm_endpoints'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, check := range []string{"fido-auth", "llm"} {
		if status, detail := doctorStatus(t, cfg, check); status != "WARN" || !strings.Contains(detail, "another version") {
			t.Errorf("doctor: %s %s %s", check, status, detail)
		}
	}
	if columns() != 0 {
		t.Error("doctor updated the database")
	}
	if rc := readCommands["auth users"](); rc != 0 || columns() != 1 {
		t.Errorf("auth users: exit status %d, column there: %d", rc, columns())
	}
}
