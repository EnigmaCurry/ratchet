package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestOpenWaitsForBusyWriterBeforeWAL verifies that Open configures
// busy_timeout before running PRAGMA journal_mode=WAL so a transient exclusive
// lock held by another connection (e.g. a restarting daemon checkpointing WAL
// on close, or another process initializing/writing the DB) waits instead of
// failing immediately with SQLITE_BUSY.
func TestOpenWaitsForBusyWriterBeforeWAL(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")

	// Open a raw sqlite handle and hold an exclusive write lock on the DB
	// (the same exclusive lock SQLite takes when checkpointing a WAL on close
	// or writing in rollback journal mode).
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	defer raw.Close()

	ctx := context.Background()
	conn, err := raw.Conn(ctx)
	if err != nil {
		t.Fatalf("raw Conn: %v", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "CREATE TABLE _busy_probe (x INTEGER)"); err != nil {
		t.Fatalf("create probe table: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("BEGIN EXCLUSIVE: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
	}()

	openStarted := make(chan struct{})
	openDone := make(chan error, 1)
	go func() {
		close(openStarted)
		st, oerr := Open(dbPath)
		if oerr == nil {
			_ = st.Close()
		}
		openDone <- oerr
	}()

	<-openStarted
	// Hold the exclusive lock long enough for Open to reach PRAGMA journal_mode,
	// but well within busy_timeout (5000 ms).
	time.Sleep(150 * time.Millisecond)
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}
	committed = true

	if err := <-openDone; err != nil {
		t.Fatalf("Open failed while another connection briefly held the lock: %v", err)
	}
}
