package main

import (
	"context"
	"database/sql"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// seedAdmission makes a database with one event that is being taken in.
func seedAdmission(t *testing.T, dbPath string) (st *store.SQLiteStore, eventID string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBot(ctx, model.Bot{ID: "b", PodID: "p", Name: "b", State: model.BotStateSleeping}); err != nil {
		t.Fatal(err)
	}
	ev, err := st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: "b", PodID: "p", RequestID: "r", EventType: model.EventUserMessage, Status: model.MailboxAdmitting})
	if err != nil {
		t.Fatal(err)
	}
	return st, ev.ID
}

// A command beside a running server leaves alone what that is taking in.
func TestCommandsKeepAdmissions(t *testing.T) {
	t.Setenv("RATCHET_PUBLIC_URL", "https://ratchet.example.com")
	cfg := fidoConfig(t)
	server, id := seedAdmission(t, cfg.DBPath)
	defer server.Close()
	for _, args := range [][]string{{"bootstrap"}, {"invite"}, {"revoke-all"}} {
		if rc := runAuth(args); rc != 0 {
			t.Fatalf("auth %v: exit status %d", args, rc)
		}
	}
	if err := server.UpdateMailboxStatus(context.Background(), id, model.MailboxPending); err != nil {
		t.Errorf("the server cannot finish: %v", err)
	}
}

// A server that starts removes what the last one left halfway, before it serves.
func TestServeRemovesAbandonedAdmissions(t *testing.T) {
	var dbPath string
	p := startServe(t, false, func(cmd *exec.Cmd) {
		for _, kv := range cmd.Env {
			if dir, ok := strings.CutPrefix(kv, "RATCHET_DATA_DIR="); ok {
				dbPath = filepath.Join(dir, "ratchet.db")
			}
		}
		st, _ := seedAdmission(t, dbPath)
		st.Close()
	})
	p.waitFor("the login page", p.serves)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM mailbox_events`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d events left, %v", n, err)
	}
	if !strings.Contains(p.logs.String(), "removed 1 mailbox event(s)") {
		t.Errorf("not logged:\n%s", p.logs)
	}
}
