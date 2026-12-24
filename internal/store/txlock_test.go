package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// A transaction has the write lock from its beginning, so what it reads cannot be out of
// date when it writes; one that says it only reads does not keep others from writing.
func TestTransactionsTakeTheWriteLockFirst(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := sql.Open("sqlite", path) // without a busy_timeout
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	write := func() error {
		_, err := other.Exec(`UPDATE pods SET slug = slug WHERE 0`)
		return err
	}
	for _, tc := range []struct {
		opts   *sql.TxOptions
		locked bool
	}{{nil, true}, {&sql.TxOptions{ReadOnly: true}, false}} {
		tx, err := s.db.BeginTx(ctx, tc.opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := write(); (err != nil) != tc.locked {
			t.Errorf("another's write beside a transaction with %+v: %v", tc.opts, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := write(); err != nil {
			t.Errorf("afterwards: %v", err)
		}
	}
}

// The server takes in and claims an event while another process writes: both read first,
// and wait for the other to finish.
func TestMailboxWaitsForAnotherWriter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	besideWriter := func(what string, do func() error) {
		t.Helper()
		tx, err := other.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`UPDATE pods SET display_name = display_name || 'x'`); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- do() }()
		select {
		case err := <-done:
			t.Fatalf("%s did not wait: %v", what, err)
		case <-time.After(300 * time.Millisecond):
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	var id string
	besideWriter("enqueue", func() error {
		ev, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: pod.ID, RequestID: "r",
			EventType: model.EventUserMessage, Payload: json.RawMessage(`{}`), Status: model.MailboxPending})
		id = ev.ID
		return err
	})
	besideWriter("claim", func() error {
		ev, err := s.ClaimNextMailbox(ctx, bot.ID)
		if err == nil && (ev == nil || ev.ID != id) {
			t.Errorf("claimed %+v, want event %s", ev, id)
		}
		return err
	})
}

// Open of a database that is as it should be writes nothing, so it does not wait for a
// writer, and none waits for it.
func TestOpenTakesNoWriteLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	secret, err := s.CreatePod(ctx, model.Pod{Slug: "secret", Encrypted: true, OwnerUserID: "u", CreatedBy: "u"})
	if err != nil {
		t.Fatal(err)
	}
	mustCreateBot(t, s, secret.ID, "sb")
	appendMsg(t, s, bot.ID, pod.ID, "zebra")
	if _, err := s.db.Exec(`INSERT INTO matrix_links (user_id, mxid, verified_at) VALUES ('u', '@u:example.com', 1)`); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil) // holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	o, err := Open(path)
	if err != nil {
		t.Fatalf("beside a writer: %v", err)
	}
	o.Close()
}

// When the context of a call ends, its connection is replaced by a new one, which has to
// be like the first.
func TestPragmasOfEveryConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	names, err := openReadOnly(path) // as ReadPodNames has it
	if err != nil {
		t.Fatal(err)
	}
	defer names.Close()
	names.SetMaxOpenConns(1) // so that the test sees the connection that was replaced
	timeout := int(model.StoreBusyTimeout.Milliseconds())
	writing := map[string]int{"busy_timeout": timeout, "foreign_keys": 1, "synchronous": 1, "query_only": 0}
	reading := map[string]int{"busy_timeout": timeout, "query_only": 1}
	for _, c := range []struct {
		name string
		db   *sql.DB
		want map[string]int
	}{{"Open", s.db, writing}, {"OpenReadOnly", ro.db, reading}, {"openReadOnly", names, reading}} {
		check := func(when string) {
			t.Helper()
			for pragma, want := range c.want {
				var got int
				if err := c.db.QueryRow(`PRAGMA ` + pragma).Scan(&got); err != nil || got != want {
					t.Errorf("%s, %s: %s is %d, want %d (%v)", c.name, when, pragma, got, want, err)
				}
			}
			var mode string
			if err := c.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
				t.Errorf("%s, %s: journal_mode is %s (%v)", c.name, when, mode, err)
			}
		}
		replaced := func() bool { // a temporary table goes with its connection
			var n int
			if err := c.db.QueryRow(`SELECT count(*) FROM sqlite_temp_master`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == 0
		}
		mark := func() {
			t.Helper()
			if _, err := c.db.Exec(`PRAGMA query_only = 0; CREATE TEMP TABLE mark (x); PRAGMA query_only = ` + strconv.Itoa(c.want["query_only"])); err != nil {
				t.Fatal(err)
			}
		}
		check("at first")
		mark()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		var n int
		if err := c.db.QueryRowContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT count(*) FROM n`).Scan(&n); err == nil {
			t.Fatal("an endless query ended")
		}
		cancel()
		if !replaced() {
			t.Errorf("%s: a cancelled query kept its connection: that tests nothing", c.name)
		}
		check("after a cancelled query")
	}

	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for name, write := range map[string]func(context.Context) error{
		"a statement": func(ctx context.Context) error {
			_, err := s.db.ExecContext(ctx, `UPDATE pods SET slug = slug`)
			return err
		},
		"a transaction": func(ctx context.Context) error { _, err := s.db.BeginTx(ctx, nil); return err },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		if err := write(ctx); err == nil {
			t.Fatalf("%s did not wait for the lock", name)
		}
		cancel()
		for pragma, want := range writing {
			if got := countRows(t, s, `PRAGMA `+pragma); got != want {
				t.Errorf("after %s cancelled while it waited: %s is %d, want %d", name, pragma, got, want)
			}
		}
	}
}

// Many processes open a database that does not exist yet.
func TestOpenNewDatabaseAtOnce(t *testing.T) {
	if path := os.Getenv("RATCHET_TEST_OPEN"); path != "" {
		for { // until all are there
			if _, err := os.Stat(path + ".go"); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		return
	}
	path := filepath.Join(t.TempDir(), "r.db")
	const processes = 36
	failed := make(chan string, processes)
	for range processes {
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenNewDatabaseAtOnce$")
		cmd.Env = append(os.Environ(), "RATCHET_TEST_OPEN="+path)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			if err := cmd.Wait(); err != nil {
				failed <- out.String()
				return
			}
			failed <- ""
		}()
	}
	time.Sleep(200 * time.Millisecond)
	if err := os.WriteFile(path+".go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range processes {
		if out := <-failed; out != "" {
			t.Error(out)
		}
	}
}

// besideLock runs do while another connection has the write lock for the time held, and
// returns what was logged.
func besideLock(t *testing.T, held time.Duration, do func(s *SQLiteStore, botID, podID string) error) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer // the log package writes to it one at a time
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	unlocked := make(chan error, 1)
	time.AfterFunc(held, func() { unlocked <- tx.Rollback() })
	at := time.Now()
	if err := do(s, bot.ID, pod.ID); err != nil {
		t.Errorf("after %v: %v", time.Since(at), err)
	}
	if d := time.Since(at); d < held {
		t.Errorf("it took %v beside a lock held for %v", d, held)
	}
	if err := <-unlocked; err != nil {
		t.Fatal(err)
	}
	log.SetOutput(os.Stderr) // waits for one that is being written
	return logged.String()
}

func appendZebra(s *SQLiteStore, botID, podID string) error {
	_, err := s.AppendMessage(context.Background(), model.Message{BotID: botID, PodID: podID, Role: "user", Content: "zebra"})
	return err
}

// Another process has the database for longer than the 5 s after which writes failed once.
func TestWriteWaitsForALongLock(t *testing.T) {
	if testing.Short() {
		t.Skip("it holds a lock for 6 s")
	}
	if out := besideLock(t, 6*time.Second, appendZebra); !strings.Contains(out, "a database write has not finished after 5s") {
		t.Errorf("logged: %q", out)
	}
}

func TestSlowWritesAreLogged(t *testing.T) {
	defer func(d time.Duration) { slowWrite = d }(slowWrite)
	slowWrite = 100 * time.Millisecond
	begin := func(s *SQLiteStore, _, _ string) error {
		return s.inTx(context.Background(), func(*sql.Tx) error { return nil })
	}
	for name, do := range map[string]func(*SQLiteStore, string, string) error{"a statement": appendZebra, "a transaction": begin} {
		out := besideLock(t, 400*time.Millisecond, do)
		if strings.Count(out, "has not finished after 100ms") != 1 || strings.Count(out, "write ended after") != 1 || strings.Contains(out, "zebra") {
			t.Errorf("%s: logged %q", name, out)
		}
	}
	slowWrite = time.Minute
	if out := besideLock(t, 50*time.Millisecond, appendZebra); out != "" {
		t.Errorf("a short wait: logged %q", out)
	}
}
