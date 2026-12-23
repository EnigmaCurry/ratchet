package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

const importID1, importID2 = "0123456789abcdef", "0123456789abcdeg"

// send is a request with a body that can block, or leave.
func (b *bootAPI) send(ctx context.Context, user, path string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, body).WithContext(ctx)
	req.Header.Set("X-Forwarded-User", "u-"+user)
	rec := httptest.NewRecorder()
	b.srv.ServeHTTP(rec, req)
	return rec
}

func (b *bootAPI) bots(podID string) (names []string) {
	bots, err := b.st.ListBotsByPod(context.Background(), podID)
	if err != nil {
		b.t.Error(err)
	}
	for _, x := range bots {
		names = append(names, x.Name)
	}
	return names
}

func importStateOf(t *testing.T, raw []byte) (p model.PodImportPayload) {
	t.Helper()
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return p
}

// TestRepeatedImport: a browser sends an upload again when the connection drops. The
// second one gets the state of the first, and restores nothing.
func TestRepeatedImport(t *testing.T) {
	body := archive(`{"pod":{},"bots":[{"bot":{"id":"b9","name":"restored"}}]}`, map[string]string{"a.txt": "a"})
	const q = "?rollback_on_error=1&import_id=" + importID1
	for _, fails := range []bool{false, true} {
		b := newBootAPI(t)
		b.sb.gate = b.srv
		if fails {
			b.sb.lateErr = errors.New("no space")
		}
		_, owner, stop := b.hub.SubscribeClient("u-owner")
		defer stop()
		n := 0
		b.sb.extracting = func() {
			if n++; n > 1 {
				return
			}
			if rec := b.importAs(context.Background(), q, body); rec.Code != http.StatusAccepted || importStateOf(t, rec.Body.Bytes()).State != "running" {
				t.Errorf("while it runs: %d %s", rec.Code, rec.Body)
			}
			// Another one is refused as before.
			if rec := b.importAs(context.Background(), "?import_id="+importID2, body); rec.Code != http.StatusConflict {
				t.Errorf("another import: %d %s", rec.Code, rec.Body)
			}
			if p := importStateOf(t, b.do("owner", http.MethodGet, "/api/imports/"+importID1, "", 200)); p.State != "running" || p.PodID != "p1" {
				t.Errorf("state %+v", p)
			}
			b.do("owner", http.MethodGet, "/api/imports/"+importID2, "", 404)
		}
		first := b.importAs(context.Background(), q, body)
		again := b.importAs(context.Background(), q, body)
		want := http.StatusOK
		if fails {
			want = http.StatusInternalServerError
		}
		if first.Code != want || again.Code != want || n != 1 {
			t.Errorf("fails %v: %d, then %d %s (%d restores)", fails, first.Code, again.Code, again.Body, n)
		}
		p := importStateOf(t, b.do("owner", http.MethodGet, "/api/imports/"+importID1, "", 200))
		if p.State != "ended" || p.Restored == fails || p.Removed != fails || (p.Error != "") != fails {
			t.Errorf("state %+v", p)
		}
		if fails && again.Body.String() != first.Body.String() {
			t.Errorf("%s, then %s", first.Body, again.Body)
		}
		if got := strings.Join(b.bots("p1"), ","); !fails && got != "restored" {
			t.Errorf("bots %s", got)
		}
		if ends := importEnds(owner); len(ends) != 1 || ends[0].ImportID != importID1 || ends[0].State != "ended" {
			t.Errorf("events %+v", ends)
		}
		// The id is the user's own, for one Pod.
		b.do("editor", http.MethodGet, "/api/imports/"+importID1, "", 404)
		b.do("outsider", http.MethodPost, "/api/pods/p1/workspace/import"+q, body, 404)
		b.newPod(model.Pod{ID: "p2"})
		b.do("owner", http.MethodPost, "/api/pods/p2/workspace/import"+q, body, 409)
		for _, bad := range []string{"short", strings.Repeat("a", 65), "0123456789abcde%2F", "0123456789abcdef%0A"} {
			b.do("owner", http.MethodPost, "/api/pods/p2/workspace/import?import_id="+bad, body, 400)
			b.do("owner", http.MethodPost, "/api/pods?import_id="+bad, "{}", 400)
		}
	}
}

// leavingBody gives data, and then ends as a request whose client leaves: with all of
// it read, or not.
type leavingBody struct {
	data  io.Reader
	all   bool
	leave func()
	ctx   context.Context
}

func (r *leavingBody) Read(p []byte) (int, error) {
	n, err := r.data.Read(p)
	if err != io.EOF {
		return n, err
	}
	r.leave()
	<-r.ctx.Done()
	if r.all {
		return 0, io.EOF
	}
	return 0, r.ctx.Err()
}

// slowToRead takes a moment, after all of the archive came, to read the manifest.
type slowToRead struct{ *bootFakeSandbox }

func (f slowToRead) ImportWorkspace7z(ctx context.Context, pod model.Pod, src io.Reader, apply func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(200 * time.Millisecond):
	}
	return f.bootFakeSandbox.ImportWorkspace7z(ctx, pod, bytes.NewReader(data), apply)
}

// TestClientLeavesAroundTheEndOfItsUpload: with all of the backup there, the restore
// goes on; without, it ends. Both are told.
func TestClientLeavesAroundTheEndOfItsUpload(t *testing.T) {
	body := archive(`{"pod":{}}`, map[string]string{"a.txt": "a"})
	for _, all := range []bool{true, false} {
		b := newBootAPI(t)
		b.serveWith(b.fst, slowToRead{b.sb})
		_, owner, stop := b.hub.SubscribeClient("u-owner")
		defer stop()
		ctx, leave := context.WithCancel(context.Background())
		b.send(ctx, "owner", "/api/pods/p1/workspace/import?rollback_on_error=1&import_id="+importID1,
			&leavingBody{data: strings.NewReader(body), all: all, leave: leave, ctx: ctx})
		ends := importEnds(owner)
		if len(ends) != 1 || !ends[0].ClientLeft || ends[0].Restored != all || ends[0].Removed == all {
			t.Fatalf("all %v: events %+v", all, ends)
		}
		if !all && ends[0].Error != "The connection was lost before all of the backup was uploaded." {
			t.Errorf("error %q", ends[0].Error)
		}
		if _, err := b.st.GetPod(context.Background(), "p1"); (err == nil) != all {
			t.Errorf("all %v: Pod: %v", all, err)
		}
	}
}

// TestRepeatWaitsForTheFirstUpload: it is not told that one runs which is then cut
// off; but it does not wait for ever.
func TestRepeatWaitsForTheFirstUpload(t *testing.T) {
	const path = "/api/pods/p1/workspace/import?import_id=" + importID1
	body := archive(`{"pod":{}}`, map[string]string{"a.txt": "a"})
	for _, waits := range []bool{true, false} {
		wait := 20 * time.Second
		if !waits {
			wait = 50 * time.Millisecond
		}
		restore := server.SetImportRepeatWait(wait)
		b := newBootAPI(t)
		b.sb.gate = b.srv
		ctx, leave := context.WithCancel(context.Background())
		reading, first := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(first)
			b.send(ctx, "owner", path, &leavingBody{data: strings.NewReader("half"), leave: func() { close(reading) }, ctx: ctx})
		}()
		<-reading
		again := make(chan *httptest.ResponseRecorder, 1)
		go func() { again <- b.send(context.Background(), "owner", path, strings.NewReader(body)) }()
		if waits {
			select {
			case rec := <-again:
				t.Errorf("did not wait: %d %s", rec.Code, rec.Body)
				again <- rec
			case <-time.After(100 * time.Millisecond):
			}
			leave()
		}
		rec := <-again
		leave()
		<-first
		restore()
		if waits && (rec.Code != 500 || !strings.Contains(rec.Body.String(), "connection was lost before")) || !waits && rec.Code != http.StatusAccepted {
			t.Errorf("waits %v: %d %s", waits, rec.Code, rec.Body)
		}
	}
}

// TestRefusedImportKeepsItsID: one refused before it began can be sent again.
func TestRefusedImportKeepsItsID(t *testing.T) {
	b := newBootAPI(t)
	b.sb.gate = b.srv
	body := archive(`{"pod":{}}`, map[string]string{"a.txt": "a"})
	b.sb.extracting = func() {
		if rec := b.importAs(context.Background(), "?import_id="+importID2, body); rec.Code != 409 {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
	b.importTo("p1", body, 200)
	b.do("owner", http.MethodGet, "/api/imports/"+importID2, "", 404)
	b.sb.extracting = nil
	if rec := b.importAs(context.Background(), "?import_id="+importID2, body); rec.Code != 200 || strings.Contains(rec.Body.String(), `"state"`) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

// leavingStore has the client leave while its Pod is stored.
type leavingStore struct {
	*failingClearStore
	leave func()
	calls atomic.Int32
}

func (s *leavingStore) CreatePod(ctx context.Context, p model.Pod) (model.Pod, error) {
	s.calls.Add(1)
	s.leave()
	time.Sleep(50 * time.Millisecond)
	if err := ctx.Err(); err != nil {
		return p, err
	}
	return s.failingClearStore.CreatePod(ctx, p)
}

// TestPodForARestoreIsMadeOnce: also when the creation is sent again while the first
// one is at work, or its client has left.
func TestPodForARestoreIsMadeOnce(t *testing.T) {
	b := newBootAPI(t)
	ctx, leave := context.WithCancel(context.Background())
	st := &leavingStore{failingClearStore: b.fst, leave: leave}
	b.serveWith(st, b.sb)
	const body, q = `{"display_name":"Box"}`, "?import_id=" + importID1
	first := make(chan struct{})
	go func() { b.send(ctx, "owner", "/api/pods"+q, strings.NewReader(body)); close(first) }()
	<-ctx.Done()
	var ids [3]string
	for i := range ids {
		var p model.Pod
		_ = json.Unmarshal(b.do("owner", http.MethodPost, "/api/pods"+q, body, 201), &p)
		ids[i] = p.ID
	}
	<-first
	pods, err := b.st.ListPods(context.Background())
	if err != nil || len(pods) != 2 || ids[0] == "" || ids[1] != ids[0] || ids[2] != ids[0] { // p1 and Box
		t.Fatalf("%d Pods, answers %v (%v)", len(pods), ids, err)
	}
	if n := st.calls.Load(); n != 1 {
		t.Errorf("the creation was cut off: %d calls", n)
	}
	b.do("owner", http.MethodGet, "/api/imports/"+importID1, "", 404) // nothing was uploaded
	b.sb.gate = b.srv
	upload := "/api/pods/" + ids[0] + "/workspace/import" + q
	b.do("owner", http.MethodPost, upload, archive(`{"pod":{}}`, map[string]string{"a.txt": "a"}), 200)
	// A creation that failed leaves the id free; another id, or none, makes another Pod.
	b.do("owner", http.MethodPost, "/api/pods?import_id="+importID2, `{`, 400)
	b.do("owner", http.MethodPost, "/api/pods?import_id="+importID2, `{"display_name":"Box"}`, 201)
}

// TestImportTextsOfALockedPod: they can have words from the workspace.
func TestImportTextsOfALockedPod(t *testing.T) {
	b := newBootAPI(t)
	enc := b.newPod(model.Pod{ID: "enc", Encrypted: true})
	b.vt.UnlockPodWithDEK(enc, make([]byte, 32))
	b.sb.gate, b.sb.lateErr = b.srv, errors.New("bad file secret.txt")
	const path = "/api/pods/enc/workspace/import?import_id=" + importID1
	b.do("owner", http.MethodPost, path, archive(`{"pod":{}}`, map[string]string{"a.txt": "a"}), 500)
	ask := func() string { return string(b.do("owner", http.MethodGet, "/api/imports/"+importID1, "", 200)) }
	if s := ask(); !strings.Contains(s, "secret.txt") {
		t.Errorf("unlocked: %s", s)
	}
	b.vt.LockPod("enc")
	if s := ask() + string(b.do("owner", http.MethodPost, path, "x", 500)); strings.Contains(s, "secret") || !strings.Contains(s, "while the Pod is locked") {
		t.Errorf("locked: %s", s)
	}
}

// TestWhoBeganAnImportHearsItsEnd: an admin or co-owner, beside the Pod's owner.
func TestWhoBeganAnImportHearsItsEnd(t *testing.T) {
	b := newBootAPI(t)
	if err := b.st.SetPodMember(context.Background(), "p1", "u-editor", model.PodRoleOwner); err != nil {
		t.Fatal(err)
	}
	b.sb.gate = b.srv
	var chans []<-chan model.SSEEvent
	for _, u := range []string{"u-owner", "u-editor", "u-viewer"} {
		_, ch, stop := b.hub.SubscribeClient(u)
		defer stop()
		chans = append(chans, ch)
	}
	b.do("editor", http.MethodPost, "/api/pods/p1/workspace/import?import_id="+importID1, archive(`{"pod":{}}`, map[string]string{"a.txt": "a"}), 200)
	for i, want := range []int{1, 1, 0} {
		if n := len(importEnds(chans[i])); n != want {
			t.Errorf("user %d: %d events", i, n)
		}
	}
}
