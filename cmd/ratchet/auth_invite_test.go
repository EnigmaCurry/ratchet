package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestRunAuthInviteAndUsers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ratchet.db")
	t.Setenv("RATCHET_DB_PATH", dbPath)
	t.Setenv("RATCHET_PUBLIC_URL", "https://ratchet.example.com")

	if rc := runAuth([]string{
		"invite",
		"--username", "bob",
		"--role", "user",
		"--ttl", "12h",
		"--max-pods", "4",
		"--max-running-pods", "2",
		"--max-cpus", "4.0",
		"--max-memory-mb", "4096",
	}); rc != 0 {
		t.Fatalf("runAuth invite exited %d", rc)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	pending, err := st.ListPendingBootstrapTokens(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("ListPendingBootstrapTokens: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending invite, got %d", len(pending))
	}
	inv := pending[0]
	if inv.Purpose != "invite" || inv.User != "bob" || inv.Role != "user" || inv.MaxPods != 4 || inv.MaxRunningPods != 2 || inv.MaxTotalCPUs != 4.0 || inv.MaxTotalMemoryMB != 4096 {
		t.Fatalf("unexpected invite stored: %+v", inv)
	}

	if rc := runAuth([]string{"users"}); rc != 0 {
		t.Fatalf("runAuth users exited %d", rc)
	}
}
