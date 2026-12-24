package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

// serveWith replaces the server's store and sandbox, and returns the data dir.
func (b *bootAPI) serveWith(st model.Store, sb model.SandboxManager) string {
	b.t.Helper()
	dir := b.t.TempDir()
	b.logs = actor.NewLogBuffer(50, nil)
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: dir, BlobsDir: filepath.Join(dir, "blobs"), SandboxImage: "ratchet-sandbox:latest"}
	b.srv = server.New(server.Deps{Cfg: cfg, Store: st, Sandbox: sb, Vault: b.vt, Hub: b.hub, Logs: b.logs,
		AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext, UIHandler: ui.Handler()})
	b.sb.gate = b.srv
	return dir
}

func (b *bootAPI) importAs(ctx context.Context, query, archive string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/pods/p1/workspace/import"+query, strings.NewReader(archive)).WithContext(ctx)
	req.Header.Set("X-Forwarded-User", "u-owner")
	rec := httptest.NewRecorder()
	b.srv.ServeHTTP(rec, req)
	return rec
}

// importEnds returns the pod_import events in ch.
func importEnds(ch <-chan model.SSEEvent) (out []model.PodImportPayload) {
	for {
		select {
		case ev := <-ch:
			if p, ok := ev.Payload.(model.PodImportPayload); ok && ev.Type == "pod_import" {
				out = append(out, p)
			}
		default:
			return out
		}
	}
}

// TestOwnerHearsHowAnImportEnded: also when its client has left, and the Pod is
// gone. Nobody else does.
func TestOwnerHearsHowAnImportEnded(t *testing.T) {
	const manifest = `{"pod":{"env":{"A":"b"},"bash_approval_policy":{"mode":"rules"}}}`
	for _, c := range []struct {
		what, query, body string
		leaves            bool
		err               error
		want              model.PodImportPayload
		says              string
	}{
		{what: "failed", query: "?rollback_on_error=1", leaves: true, err: errors.New("no space"),
			want: model.PodImportPayload{ClientLeft: true, Removed: true}, says: "no space"},
		{what: "failed, no rollback", leaves: true, err: errors.New("no space"),
			want: model.PodImportPayload{ClientLeft: true}, says: `no space (These settings of the Pod were set by the import before that, and stay: approval mode "rules", environment variables.)`},
		{what: "reset meanwhile", query: "?rollback_on_error=1", leaves: true, err: context.Canceled,
			want: model.PodImportPayload{ClientLeft: true, Removed: true}, says: "The Pod was reset, or its settings were changed, while the backup was being restored."},
		{what: "finished", leaves: true, want: model.PodImportPayload{ClientLeft: true, Restored: true}},
		{what: "finished, with a warning", body: archive("", map[string]string{"etc/bootstrap.sh": importedBoot}), leaves: true,
			want: model.PodImportPayload{ClientLeft: true, Restored: true}},
		{what: "answered", want: model.PodImportPayload{Restored: true}},
	} {
		b := newBootAPI(t)
		_, owner, stop := b.hub.SubscribeClient("u-owner")
		defer stop()
		_, editor, stop2 := b.hub.SubscribeClient("u-editor")
		defer stop2()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.sb.gate, b.sb.lateErr = b.srv, c.err
		if c.leaves {
			b.sb.extracting = cancel
		}
		if c.body == "" {
			c.body = archive(manifest, map[string]string{"a.txt": "a"})
		}
		rec := b.importAs(ctx, c.query, c.body)
		ends := importEnds(owner)
		if len(ends) != 1 {
			t.Fatalf("%s: %d events (answer %s)", c.what, len(ends), rec.Body)
		}
		got := ends[0]
		if got.PodID != "p1" || got.Name != "p1" || got.ClientLeft != c.want.ClientLeft || got.Restored != c.want.Restored || got.Removed != c.want.Removed || got.Error != c.says {
			t.Errorf("%s: %+v", c.what, got)
		}
		var ans struct{ Warnings []string }
		_ = json.Unmarshal(rec.Body.Bytes(), &ans)
		if strings.Join(got.Warnings, "|") != strings.Join(ans.Warnings, "|") || strings.Contains(c.what, "warning") != (len(got.Warnings) > 0) {
			t.Errorf("%s: warnings %q, in the answer %q", c.what, got.Warnings, ans.Warnings)
		}
		if _, err := b.st.GetPod(context.Background(), "p1"); (err != nil) != c.want.Removed {
			t.Errorf("%s: Pod: %v", c.what, err)
		}
		if n := importEnds(editor); len(n) != 0 {
			t.Errorf("%s: another member got %+v", c.what, n)
		}
	}

	// One that failed before the archive was read: the client may have left just then.
	b := newBootAPI(t)
	b.serveWith(b.fst, b.sb)
	_, owner, stop := b.hub.SubscribeClient("u-owner")
	defer stop()
	b.sb.importErr = errors.New("not an archive")
	b.importAs(context.Background(), "", "x")
	if ends := importEnds(owner); len(ends) != 1 || ends[0].ClientLeft || ends[0].Restored || ends[0].Error != "not an archive" {
		t.Errorf("events %+v", ends)
	}
	// Logs has it, without a toast: that would come beside the box.
	n := 0
	for _, l := range b.logs.List() {
		if strings.Contains(l.Message, "a backup could not be restored") {
			if n++; l.Level != "info" {
				t.Errorf("log %+v", l)
			}
		}
	}
	if n != 1 {
		t.Errorf("%d log entries", n)
	}
}

// countStore calls hit before the nth store call an import makes.
type countStore struct {
	*failingClearStore
	n, at atomic.Int32
	hit   func()
}

func (s *countStore) step() {
	if s.n.Add(1) == s.at.Load() {
		s.hit()
	}
}
func (s *countStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	s.step()
	return s.failingClearStore.GetPod(ctx, id)
}
func (s *countStore) EditPod(ctx context.Context, id string, edit func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	s.step()
	return s.failingClearStore.EditPod(ctx, id, edit)
}
func (s *countStore) CreateBot(ctx context.Context, p model.Bot) (model.Bot, error) {
	s.step()
	return s.failingClearStore.CreateBot(ctx, p)
}
func (s *countStore) ListBotsByPod(ctx context.Context, id string) ([]model.Bot, error) {
	s.step()
	return s.failingClearStore.ListBotsByPod(ctx, id)
}

// TestImportIntoAPodDeletedAtAnyStep: it is a conflict, says nothing of settings
// that stay, and leaves nothing.
func TestImportIntoAPodDeletedAtAnyStep(t *testing.T) {
	body := archive(`{"pod":{"env":{"A":"b"},"disabled_skills":["x"],"cpu_percent":2},"blobs":{"aa.txt":"secret"},"bots":[{"bot":{"id":"b9","name":"restored"}},{"bot":{"id":"b8","name":"second"}}]}`, map[string]string{"a.txt": "a"})
	for _, query := range []string{"", "?rollback_on_error=1"} {
		// The first two find the Pod for the request, or answer 404.
		for at := int32(3); ; at++ {
			b := newBootAPI(t)
			st := &countStore{failingClearStore: b.fst}
			dir := b.serveWith(st, b.sb)
			st.at.Store(at)
			hit := false
			st.hit = func() {
				hit = true
				if err := b.st.DeletePod(context.Background(), "p1"); err != nil {
					t.Error(err)
				}
			}
			_, owner, stop := b.hub.SubscribeClient("u-owner")
			rec := b.importAs(context.Background(), query, body)
			ends := importEnds(owner)
			stop()
			if !hit {
				if at < 10 || rec.Code != 200 {
					t.Errorf("only %d steps: %d %s", at, rec.Code, rec.Body)
				}
				break
			}
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "being deleted") || strings.Contains(rec.Body.String(), "stay") {
				t.Errorf("%s, before call %d: %d %s", query, at, rec.Code, rec.Body)
			}
			if len(ends) != 1 || strings.Contains(ends[0].Error, "stay") || strings.Contains(ends[0].Error, "restored") {
				t.Errorf("%s, before call %d: events %+v", query, at, ends)
			}
			if _, err := os.Stat(filepath.Join(dir, "blobs", "p1")); err == nil {
				t.Errorf("%s, before call %d: blobs left", query, at)
			}
		}
	}
}

// tailSandbox sees the calls that follow the import itself.
type tailSandbox struct {
	*bootFakeSandbox
	deadlines map[string]time.Time
	limit     time.Duration // of the import; 0: long
	slowList  bool          // ListWorkspaceDir takes until the deadline
}

func (f *tailSandbox) ImportWorkspace7z(ctx context.Context, pod model.Pod, src io.Reader, apply func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	return f.bootFakeSandbox.ImportWorkspace7z(ctx, pod, src, func(ctx context.Context, m model.ArchiveManifest) (model.PodReader, error) {
		limit := f.limit
		if limit == 0 {
			limit = 20 * time.Minute
		}
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		f.deadlines["import"], _ = ctx.Deadline()
		return apply(ctx, m)
	})
}
func (f *tailSandbox) ListWorkspaceDir(ctx context.Context, pod model.Pod, path string) ([]model.WorkspaceEntry, error) {
	f.deadlines["list"], _ = ctx.Deadline()
	if f.slowList {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.bootFakeSandbox.ListWorkspaceDir(ctx, pod, path)
}
func (f *tailSandbox) ResetPodVM(ctx context.Context, pod model.Pod) error {
	f.deadlines["reset"], _ = ctx.Deadline()
	return f.bootFakeSandbox.ResetPodVM(ctx, pod)
}

// TestImportHasOneDeadline: what follows the bootstrap has that of the import.
func TestImportHasOneDeadline(t *testing.T) {
	b := newBootAPI(t)
	sb := &tailSandbox{bootFakeSandbox: b.sb, deadlines: map[string]time.Time{}}
	b.serveWith(b.fst, sb)
	b.importTo("p1", archive(`{"pod":{"cpu_percent":2}}`, map[string]string{"a.txt": "a"}), 200)
	want := sb.deadlines["import"]
	if d := sb.deadlines; want.IsZero() || !d["list"].Equal(want) || !d["reset"].Equal(want) {
		t.Errorf("deadlines %v", d)
	}
}

// slowStore takes until the deadline to create the bot "second".
type slowStore struct{ *failingClearStore }

func (s slowStore) CreateBot(ctx context.Context, b model.Bot) (model.Bot, error) {
	if b.Name == "second" {
		<-ctx.Done()
		return b, ctx.Err()
	}
	return s.failingClearStore.CreateBot(ctx, b)
}

// TestImportSaysWhatTheDeadlineCost: a warning when only the last steps are
// missing, else an error that names the bots that are there, unless the Pod went.
func TestImportSaysWhatTheDeadlineCost(t *testing.T) {
	body := archive(`{"pod":{"env":{"A":"b"}},"bots":[{"bot":{"id":"b9","name":"first"}},{"bot":{"id":"b8","name":"second"}}]}`, map[string]string{"a.txt": "a"})
	b := newBootAPI(t)
	sb := &tailSandbox{bootFakeSandbox: b.sb, deadlines: map[string]time.Time{}, limit: 2 * time.Second, slowList: true}
	b.serveWith(b.fst, sb)
	if w := b.importTo("p1", body, 200); len(w) != 1 || !strings.Contains(w[0], "took too long and was stopped before its end") {
		t.Errorf("warnings %q", w)
	}
	for _, query := range []string{"", "?rollback_on_error=1"} {
		b := newBootAPI(t)
		sb := &tailSandbox{bootFakeSandbox: b.sb, deadlines: map[string]time.Time{}, limit: 2 * time.Second}
		b.serveWith(slowStore{b.fst}, sb)
		rec := b.importAs(context.Background(), query, body)
		ans := rec.Body.String()
		if rec.Code != 400 || !strings.Contains(ans, "took too long and was stopped") {
			t.Errorf("%s: %d %s", query, rec.Code, ans)
		}
		if strings.Contains(ans, "and stay: first.)") != (query == "") || strings.Contains(ans, "stay") != (query == "") {
			t.Errorf("%s: %s", query, ans)
		}
	}
}

// TestAHangingImportFreesThePod: one stuck where no deadline reaches does not keep
// others out for good, and does not remove the Pod once another may use it.
func TestAHangingImportFreesThePod(t *testing.T) {
	defer server.SetImportTurnLimit(50 * time.Millisecond)()
	b := newBootAPI(t)
	b.sb.gate, b.sb.lateErr = b.srv, errors.New("no space")
	hang := make(chan struct{})
	body := archive(`{"pod":{}}`, map[string]string{"a.txt": "a"})
	ctx, leave := context.WithCancel(context.Background())
	b.sb.extracting = func() { leave(); <-hang }
	done := make(chan int, 1)
	go func() { done <- b.importAs(ctx, "?rollback_on_error=1", body).Code }()
	<-ctx.Done()
	b.sb.importErr = errors.New("let in")
	free := false
	for end := time.Now().Add(10 * time.Second); !free && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		free = b.importAs(context.Background(), "", body).Code != http.StatusConflict
	}
	if !free {
		t.Error("the Pod stays busy")
	}
	close(hang)
	<-done
	if _, err := b.st.GetPod(context.Background(), "p1"); err != nil {
		t.Error(err)
	}
}

// TestImportReadsThePodAgain: a setting saved after the archive's were stored is in
// the Pod that the import goes on with.
func TestImportReadsThePodAgain(t *testing.T) {
	b := newBootAPI(t)
	b.sb.gate = b.srv
	b.sb.importApplied = func() {
		p, err := b.st.GetPod(context.Background(), "p1")
		if err == nil {
			p.Env = map[string]string{"FROM": "owner"}
			_, err = b.st.UpdatePod(context.Background(), p)
		}
		if err != nil {
			t.Error(err)
		}
	}
	b.importTo("p1", archive(`{"pod":{"env":{"FROM":"archive"}}}`, map[string]string{"a.txt": "a"}), 200)
	if got := b.sb.importedAs.Env["FROM"]; got != "owner" {
		t.Errorf("imported with the settings of the %s", got)
	}
}

// TestImportOverTheQuotaSaysSo: 429, as a start gets, before the archive was read or
// after, with the reason; rollback_on_error removes the Pod as after other failures.
func TestImportOverTheQuotaSaysSo(t *testing.T) {
	over := fmt.Errorf("%w: max running pods (1/1) reached", model.ErrUserQuotaExceeded)
	for _, late := range []bool{false, true} {
		for _, query := range []string{"", "?rollback_on_error=1"} {
			b := newBootAPI(t)
			b.sb.gate = b.srv
			if late {
				b.sb.lateErr = over
			} else {
				b.sb.importErr = over
			}
			rec := b.importAs(context.Background(), query, archive(`{"pod":{"env":{"A":"b"}}}`, map[string]string{"a.txt": "a"}))
			if body := rec.Body.String(); rec.Code != http.StatusTooManyRequests || !strings.Contains(body, "quota of the Pod's owner") || !strings.Contains(body, "max running pods (1/1)") {
				t.Errorf("late %v, %q: %d %s", late, query, rec.Code, body)
			}
			if _, err := b.st.GetPod(context.Background(), "p1"); (err != nil) != (query != "") {
				t.Errorf("late %v, %q: Pod: %v", late, query, err)
			}
		}
	}
}

// refusedReader waits until the time for the archive's settings is over, and then says
// that the Pod may not run.
type refusedReader struct {
	*bootFakeSandbox
	over error
}

func (f refusedReader) ImportWorkspace7z(ctx context.Context, pod model.Pod, src io.Reader, apply func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	if err := (stuckReader{f.bootFakeSandbox}).ImportWorkspace7z(ctx, pod, src, apply); !errors.Is(err, context.Canceled) {
		return err
	}
	return f.over
}

// TestImportOverTheQuotaIsNotTakenForSlow: the quota is the reason also if the time for
// the archive's settings ran out meanwhile.
func TestImportOverTheQuotaIsNotTakenForSlow(t *testing.T) {
	defer server.SetImportStageLimit(20 * time.Millisecond)()
	b := newBootAPI(t)
	b.serveWith(b.fst, refusedReader{b.sb, fmt.Errorf("%w: max running pods (1/1) reached", model.ErrUserQuotaExceeded)})
	rec := b.importAs(context.Background(), "", "x")
	if s := rec.Body.String(); rec.Code != http.StatusTooManyRequests || !strings.Contains(s, "max running pods (1/1)") || strings.Contains(s, "took too long") {
		t.Errorf("%d %s", rec.Code, s)
	}
}

// TestImportedLimitsNeedANewStart: limits of the archive are for a running container that
// was made without them, so it goes, and the start of the next one checks the quota.
func TestImportedLimitsNeedANewStart(t *testing.T) {
	b := newBootAPI(t)
	sb := &tailSandbox{bootFakeSandbox: b.sb, deadlines: map[string]time.Time{}}
	b.serveWith(b.fst, sb)
	b.importTo("p1", archive(`{"pod":{"cpu_percent":2,"memory_mb":1024}}`, map[string]string{"a.txt": "a"}), 200)
	if _, reset := sb.deadlines["reset"]; !reset {
		t.Error("the container without the limits was kept")
	}
	if n := len(b.sb.appliedPods); n != 0 {
		t.Errorf("limits applied %d times to the running container", n)
	}
}
