package e2e_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

// TestStopWhileDatabaseIsBusy: the Stop button ends a complete_task that waits for another
// process to finish writing, and the task stays open; also if other writes wait too, and if
// the request has a session whose use is to be noted.
func TestStopWhileDatabaseIsBusy(t *testing.T) {
	for _, session := range []bool{false, true} {
		for _, others := range []int{0, 3} {
			t.Run(fmt.Sprintf("session %v, %d other writes", session, others), func(t *testing.T) {
				ctx := context.Background()
				e := newCutEnv(t)
				parent := e.busyBot("b", "")
				e.waitForAnswer(parent, "fine")
				task, err := e.st.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: "T", TaskMode: model.TaskModeOneOff, TaskOrigin: model.TaskOriginBot})
				if err != nil {
					t.Fatal(err)
				}
				stop := httptest.NewRequest(http.MethodPost, "/api/bots/"+task.ID+"/stop", nil)
				stop.Header.Set("X-Forwarded-User", "someone")
				if session {
					raw, hash, err := auth.GenerateToken()
					if err != nil {
						t.Fatal(err)
					}
					if _, err := e.st.CreateAuthSession(ctx, model.AuthSession{TokenHash: hash, User: "someone", ExpiresAt: time.Now().Add(time.Hour), LastSeenAt: time.Now().Add(-time.Hour)}); err != nil {
						t.Fatal(err)
					}
					e.dep.AuthMiddleware = auth.SessionMiddleware(auth.SessionMiddlewareOptions{LookupSession: e.st.GetAuthSessionByTokenHash, TouchSession: e.st.TouchAuthSession})
					stop.AddCookie(&http.Cookie{Name: auth.SessionCookieName(false), Value: raw})
				}
				srv := server.New(e.dep)

				db, err := sql.Open("sqlite", e.db+"?_pragma=busy_timeout(10000)")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				other, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				moved, written := make(chan struct{}, 2), make(chan error, others)
				first := true
				e.llm.jobs = func() { // just before the completion is stored, and when it is not
					if first {
						first = false
						if _, err := other.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
							t.Error(err)
						}
						for range others {
							go func() { written <- e.st.UpdateBotState(ctx, parent.ID, model.BotStateSleeping) }()
						}
					}
					moved <- struct{}{}
				}
				e.llm.set("complete")
				if c := e.do(http.MethodPost, "/api/bots/"+task.ID+"/messages", `{"content":"work"}`); c >= 300 {
					t.Fatalf("message = %d", c)
				}
				<-moved
				rec, answered := httptest.NewRecorder(), make(chan struct{})
				go func() { srv.ServeHTTP(rec, stop); close(answered) }()
				select {
				case <-moved:
				case <-time.After(10 * time.Second):
					t.Error("Stop did not end the completion while the database was busy")
				}
				if _, err := other.ExecContext(ctx, `ROLLBACK`); err != nil {
					t.Fatal(err)
				}
				<-answered
				for range others {
					if err := <-written; err != nil {
						t.Error(err)
					}
				}
				if rec.Code != http.StatusOK {
					t.Errorf("stop = %d: %s", rec.Code, rec.Body)
				}
				for end := time.Now().Add(10 * time.Second); len(openCalls(e.log(task))) != 0 && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				log := e.log(task)
				if got, _ := e.st.GetBot(ctx, task.ID); got.TaskStatus != model.TaskStatusOpen || got.TaskResult != "" || len(log) < 3 || len(openCalls(log)) != 0 {
					t.Errorf("the task is %s with %q, its log is %+v", got.TaskStatus, got.TaskResult, log)
				}
			})
		}
	}
}
