package server_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

// errorBench is an API of which the engine, the actor, Matrix, new limits, or the store fail
// with what err returns. leave makes the client of the request go.
type errorBench struct {
	*bootAPI
	err   func() error
	leave context.CancelFunc
}

type errSandbox struct {
	*bootFakeSandbox
	b *errorBench
}

func (s errSandbox) PodTop(context.Context, model.Pod) (model.PodVMStatus, error) {
	return model.PodVMStatus{}, s.b.err()
}

func (s errSandbox) ChangePodLimits(ctx context.Context, _ model.Pod, save func(context.Context) (model.Pod, error)) (model.Pod, error) {
	pod, err := save(ctx)
	if err == nil {
		err = s.b.err()
	}
	return pod, err
}

type errActor struct {
	*fakeActor
	b *errorBench
}

func (a errActor) SendUserMessage(context.Context, string, string, string) (model.Message, error) {
	return model.Message{}, a.b.err()
}

// errStore fails for Matrix; for the server only if it is asked to store a Pod.
type errStore struct {
	*store.SQLiteStore
	b *errorBench
}

func (s errStore) GetMatrixLink(context.Context, string) (model.MatrixLink, error) {
	return model.MatrixLink{}, s.b.err()
}

func (s errStore) EditPod(context.Context, string, func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	return before, after, s.b.err()
}

func newErrorBench(t *testing.T) (b *errorBench, bot model.Bot) {
	b = &errorBench{bootAPI: newBootAPI(t)}
	b.serve(b.st)
	bot, err := b.st.CreateBot(context.Background(), model.Bot{PodID: "p1", Name: "b", DisplayName: "B"})
	if err != nil {
		t.Fatal(err)
	}
	return b, bot
}

func (b *errorBench) serve(st model.Store) {
	dir := b.t.TempDir()
	b.logs = actor.NewLogBuffer(50, nil)
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: dir, BlobsDir: filepath.Join(dir, "blobs"), SandboxImage: "ratchet-sandbox:latest",
		MatrixEnabled: true, MatrixServerName: "example.com", MatrixPrefix: "ratchet", MatrixHomeserverURL: "http://127.0.0.1:1"}
	b.srv = server.New(server.Deps{Cfg: cfg, Store: st, Sandbox: errSandbox{b.sb, b}, Vault: b.vt, Hub: b.hub, Logs: b.logs,
		Actor: errActor{&fakeActor{st: b.st}, b}, Matrix: matrix.New(cfg, errStore{b.st, b}, nil, nil),
		AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext, UIHandler: ui.Handler()})
}

func (b *errorBench) request(method, path, body string) *httptest.ResponseRecorder {
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	b.leave = leave
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-User", "u-owner")
	rec := httptest.NewRecorder()
	b.srv.ServeHTTP(rec, req)
	return rec
}

// TestLogNamesWhatFailed: an error of the engine, the actor or Matrix is not logged as one
// of the database, a real one still is, and a client that left is none. The answer to the
// user is the error's text in any case, for limits that are stored after saying so.
func TestLogNamesWhatFailed(t *testing.T) {
	b, bot := newErrorBench(t)
	broken := newBootAPI(t).st
	broken.Close()
	_, closed := broken.ListPods(context.Background())
	sqliteErr := sqliteError(t)

	for _, site := range []struct{ source, method, path, body, says string }{
		{"sandbox", "GET", "/api/pods/p1/top", "", ""},
		{"actor", "POST", "/api/bots/" + bot.ID + "/messages", `{"content":"hello"}`, ""},
		{"matrix", "GET", "/api/account/matrix", "", ""},
		{"sandbox", "PUT", "/api/pods/p1", `{"display_name":"One","cpu_limit":%d}`, "everything was saved, but the limits were not applied: "}, // stored, then not applied
	} {
		for i, tc := range []struct {
			name   string
			err    error
			leaves bool
			source string // "": nothing is logged
			code   int
		}{
			{"of its own", errors.New("connection refused"), false, site.source, 500},
			{"SQLite's", fmt.Errorf("look at it: %w", sqliteErr), false, "store", 500},
			{"the store's", errors.New("look at it: store: decode x"), false, "store", 500},
			{"database/sql's", closed, false, "store", 500},
			{"the client left", fmt.Errorf("inspect: %w", context.Canceled), true, "", 500},
			{"the client left, as text", errors.New("inspect: context canceled"), true, "", 500},
			{"another error once the client left", errors.New("connection reset"), true, site.source, 500},
			{"cancelled by the server", context.Canceled, false, site.source, 500},
			{"the store's refusal", errors.New("store: invalid name"), false, "", 400},
		} {
			body := site.body
			if strings.Contains(body, "%d") {
				body = fmt.Sprintf(body, i+1)
			}
			b.err = func() error {
				if tc.leaves {
					b.leave()
				}
				return tc.err
			}
			before := len(b.logs.List())
			rec := b.request(site.method, site.path, body)
			if want := fmt.Sprintf("{\"error\":%q}\n", site.says+tc.err.Error()); rec.Code != tc.code || rec.Body.String() != want {
				t.Errorf("%s %s, %s: %d %q, want %d %q", site.method, site.path, tc.name, rec.Code, rec.Body, tc.code, want)
			}
			entries := b.logs.List()
			entries = entries[:len(entries)-before]
			if tc.source == "" {
				if len(entries) != 0 {
					t.Errorf("%s %s, %s: logged %+v", site.method, site.path, tc.name, entries)
				}
				continue
			}
			message := "Operation failed"
			if strings.HasSuffix(site.path, "/top") {
				message = "Could not list the processes of a Pod"
			}
			if tc.source == "store" {
				message = "Database error"
			}
			if len(entries) != 1 || entries[0].Source != tc.source || entries[0].Message != message || entries[0].Level != "error" || entries[0].Details != tc.err.Error() || entries[0].PodID != "" {
				t.Errorf("%s %s, %s: logged %+v, want %q of %s", site.method, site.path, tc.name, entries, message, tc.source)
			}
		}
	}
}

// TestFailedStoreIsLoggedAsBefore: where only the store can have failed, every error is its
// own, also one that nothing marks as such. Only a client that left is not logged.
func TestFailedStoreIsLoggedAsBefore(t *testing.T) {
	b, _ := newErrorBench(t)
	b.serve(errStore{b.st, b})
	for _, body := range []string{`{"display_name":"One"}`, `{"display_name":"One","cpu_limit":1}`} {
		for _, err := range []error{errors.New("disk I/O error"), context.DeadlineExceeded, context.Canceled} {
			b.err = func() error { return err }
			before := len(b.logs.List())
			rec := b.request("PUT", "/api/pods/p1", body)
			if want := fmt.Sprintf("{\"error\":%q}\n", err.Error()); rec.Code != http.StatusInternalServerError || rec.Body.String() != want {
				t.Errorf("%s, %v: %d %q", body, err, rec.Code, rec.Body)
			}
			entries := b.logs.List()
			entries = entries[:len(entries)-before]
			if err == context.Canceled {
				if len(entries) != 0 {
					t.Errorf("%s: logged %+v", body, entries)
				}
			} else if len(entries) != 1 || entries[0].Source != "store" || entries[0].Message != "Database error" || entries[0].Level != "error" || entries[0].Details != err.Error() {
				t.Errorf("%s, %v: logged %+v", body, err, entries)
			}
		}
	}
}

// sqliteError is an error as SQLite makes it.
func sqliteError(t *testing.T) error {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("nonsense"); err == nil {
		t.Fatal("no error")
	}
	return err
}
