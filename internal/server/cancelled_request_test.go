package server_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// A client goes away while its request waits for the database. What is written after that
// is as safe as before: the bots and messages of a Pod go with it, and a write waits for
// another process.
func TestDatabaseAfterACancelledRequest(t *testing.T) {
	e := newTaskTestEnv(t)
	pod := e.makePod(t, "victim")
	bot := e.makeBot(t, pod, "b")
	if _, err := e.st.AppendMessage(context.Background(), model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "zebra"}); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", filepath.Join(filepath.Dir(e.cfg.DataDir), "ratchet.db")+"?_txlock=immediate&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/pods", strings.NewReader(`{"slug":"other"}`)).WithContext(ctx)
	req.Header.Set("X-Forwarded-User", taskTestUser)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if ctx.Err() == nil || rec.Code < 400 {
		t.Fatalf("the request did not wait for the lock: %d %s", rec.Code, rec.Body)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(t, http.MethodDelete, "/api/pods/"+pod.ID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete the Pod: %d %s", rec.Code, rec.Body)
	}
	for _, table := range []string{"pods WHERE id", "bots WHERE pod_id", "messages WHERE pod_id"} {
		var n int
		if err := other.QueryRow(`SELECT count(*) FROM `+table+` = ?`, pod.ID).Scan(&n); err != nil || n != 0 {
			t.Errorf("%d left in %s (%v)", n, table, err)
		}
	}

	if tx, err = other.Begin(); err != nil {
		t.Fatal(err)
	}
	unlocked := make(chan error, 1)
	time.AfterFunc(300*time.Millisecond, func() { unlocked <- tx.Rollback() })
	if rec := e.do(t, http.MethodPost, "/api/pods", `{"slug":"later"}`); rec.Code >= 300 {
		t.Errorf("a write beside another process: %d %s", rec.Code, rec.Body)
	}
	if err := <-unlocked; err != nil {
		t.Fatal(err)
	}
}
