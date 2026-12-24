package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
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
