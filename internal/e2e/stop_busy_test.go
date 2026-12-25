package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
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
					stop.AddCookie(e.login("someone", time.Now().Add(-time.Hour)))
				}
				moved, written, posted := make(chan struct{}, 2), make(chan error, others), make(chan struct{})
				var free func()
				e.llm.jobs = func() { // just before the completion is stored, and when it is not
					if free == nil {
						<-posted // that request needs the database too
						free = e.holdDatabase()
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
				close(posted)
				if session {
					e.useSessions()
				}
				<-moved
				rec, answered := httptest.NewRecorder(), make(chan struct{})
				go func() { e.srv.ServeHTTP(rec, stop); close(answered) }()
				select {
				case err := <-e.completed:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("the completion ended with %v", err)
					}
				case <-time.After(10 * time.Second):
					t.Error("Stop did not end the completion while the database was busy")
				}
				free()
				<-answered
				select {
				case <-moved: // back to the task
				case <-time.After(10 * time.Second):
					t.Error("the job stays with the parent")
				}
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

// TestRequestsWaitBehindRevoke: while something that takes access away waits for a busy
// database, a later request of whom it concerns is not let through as before. Nor does one
// of another admin undo it.
func TestRequestsWaitBehindRevoke(t *testing.T) {
	ctx := context.Background()
	const revoke, disable, demote = "revoke the sessions", "disable the user", "demote the admin"
	for _, c := range []struct {
		name, method, path, body string // of the change, by root; no path: bob leaves the Pod
		by, laterMethod, later   string // the request after it
		laterBody                string
		want                     int
	}{
		{revoke, http.MethodDelete, "/api/admin/users/bob/sessions", "", "bob", http.MethodPost, "/api/pods/POD/bots", `{"name":"late"}`, http.StatusUnauthorized},
		{disable, http.MethodPut, "/api/admin/users/bob", `{"disabled":true}`, "bob", http.MethodPost, "/api/pods/POD/bots", `{"name":"late"}`, http.StatusForbidden},
		{"remove the member", "", "", "", "bob", http.MethodPost, "/api/pods/POD/bots", `{"name":"late"}`, http.StatusNotFound},
		{demote, http.MethodPut, "/api/admin/users/adm", `{"role":"user"}`, "adm", http.MethodPut, "/api/admin/users/bob", `{"role":"admin"}`, http.StatusForbidden},
		{disable + ", quota", http.MethodPut, "/api/admin/users/bob", `{"disabled":true}`, "adm", http.MethodPut, "/api/admin/users/bob", `{"max_pods":7}`, http.StatusOK},
		{demote + ", quota", http.MethodPut, "/api/admin/users/adm", `{"role":"user"}`, "root", http.MethodPut, "/api/admin/users/adm", `{"max_pods":7}`, http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newCutEnv(t)
			for id, role := range map[string]string{"root": model.UserRoleAdmin, "adm": model.UserRoleAdmin, "bob": model.UserRoleUser} {
				if _, err := e.st.CreateUser(ctx, model.User{ID: id, Username: id, Role: role}); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.st.SetPodMember(ctx, e.pod.ID, "bob", model.PodRoleEditor); err != nil {
				t.Fatal(err)
			}
			root, by := e.login("root", time.Now()), e.login(c.by, time.Now())
			e.useSessions()
			request := func(cookie *http.Cookie, method, path, body string) int {
				req := httptest.NewRequest(method, strings.Replace(path, "POD", e.pod.ID, 1), strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.AddCookie(cookie)
				rec := httptest.NewRecorder()
				e.srv.ServeHTTP(rec, req)
				return rec.Code
			}
			free := e.holdDatabase()
			changed, answered := make(chan int, 1), make(chan int, 1)
			go func() {
				if c.path != "" {
					changed <- request(root, c.method, c.path, c.body)
				} else if err := e.st.RemovePodMember(ctx, e.pod.ID, "bob"); err != nil {
					changed <- http.StatusInternalServerError
				} else {
					changed <- http.StatusOK
				}
			}()
			for { // until the change has the connection, and waits for the other process
				short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
				_, err := e.st.ListUsers(short)
				cancel()
				if errors.Is(err, context.DeadlineExceeded) {
					break
				}
			}
			go func() { answered <- request(by, c.laterMethod, c.later, c.laterBody) }()
			time.Sleep(100 * time.Millisecond) // to get through, if it can
			free()
			if code := <-changed; code >= 300 {
				t.Errorf("the change = %d", code)
			}
			if code := <-answered; code != c.want {
				t.Errorf("the request after it = %d, want %d", code, c.want)
			}
			if bots, err := e.st.ListBotsByPod(ctx, e.pod.ID); err != nil || len(bots) != 0 {
				t.Errorf("%d bots, %v", len(bots), err)
			}
			bob, _ := e.st.GetUser(ctx, "bob")
			adm, _ := e.st.GetUser(ctx, "adm")
			if bob.Disabled != strings.HasPrefix(c.name, disable) || adm.IsAdmin() == strings.HasPrefix(c.name, demote) || bob.IsAdmin() {
				t.Errorf("bob: %+v, adm: %+v", bob, adm)
			}
		})
	}
}
