package main

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// These read before they write, and wait for a server that is writing.
func TestLLMAddWaitsForAServersWrite(t *testing.T) {
	ctx := context.Background()
	cfg := fidoConfig(t)
	t.Setenv("RATCHET_SECRETS_KEY_FILE", filepath.Join(cfg.DataDir, "secrets.key"))
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureUser(ctx, "admin", "admin", model.UserRoleAdmin); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		var out, errOut bytes.Buffer
		if rc := executeLLM(args, strings.NewReader(""), &out, &errOut); rc != 0 {
			t.Errorf("%v: exit status %d: %s", args, rc, errOut.String())
		}
	}
	run("add-endpoint", "--name", "seed", "--base-url", "https://llm.example.com/v1")

	server, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, args := range [][]string{
		{"add-endpoint", "--name", "e", "--base-url", "https://llm.example.com/v1"},
		{"add-model", "--endpoint", "seed", "--model-id", "m"},
	} {
		tx, err := server.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`UPDATE users SET display_name = display_name || 'x'`); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			run(args...)
		}()
		select {
		case <-done:
			t.Errorf("%s did not wait for the server's write", args[0])
		case <-time.After(500 * time.Millisecond):
		}
		if err := tx.Commit(); err != nil {
			t.Error(err)
		}
		<-done
	}
}
