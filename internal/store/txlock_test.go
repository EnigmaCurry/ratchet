package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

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

// A server takes in and claims events while others open the database.
func TestMailboxBesideOpens(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	stop, done := make(chan struct{}), make(chan int)
	go func() {
		n := 0
		defer func() { done <- n }()
		for ; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			ev, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: pod.ID, RequestID: fmt.Sprint("r", n),
				EventType: model.EventUserMessage, Payload: json.RawMessage(`{}`), Status: model.MailboxAdmitting})
			if err != nil {
				t.Errorf("enqueue %d: %v", n, err)
				continue
			}
			if err := s.UpdateMailboxStatus(ctx, ev.ID, model.MailboxPending); err != nil {
				t.Errorf("promote %d: %v", n, err)
				continue
			}
			if got, err := s.ClaimNextMailbox(ctx, bot.ID); err != nil || got == nil || got.ID != ev.ID {
				t.Errorf("claim %d: %+v, %v", n, got, err)
			}
		}
	}()
	for range 40 {
		o, err := Open(path)
		if err != nil {
			t.Error(err)
			continue
		}
		o.Close()
	}
	close(stop)
	if n := <-done; n < 20 {
		t.Fatalf("%d events beside 40 opens: that tests nothing", n)
	}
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
