package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

// TestImportIDIsNoWayIntoAPod: an id used on an upload into someone else's Pod, which
// is refused, is not bound to that Pod: the creation that follows makes the user's own.
func TestImportIDIsNoWayIntoAPod(t *testing.T) {
	for _, who := range []string{"outsider", "viewer", "editor"} {
		b := newBootAPI(t)
		b.newPod(model.Pod{ID: "victim", Env: map[string]string{"API_KEY": "victim-secret"}})
		b.do(who, http.MethodPost, "/api/pods/victim/workspace/import?import_id="+importID1, "x", 404)
		b.do(who, http.MethodGet, "/api/imports/"+importID1, "", 404)
		raw := b.do(who, http.MethodPost, "/api/pods?import_id="+importID1, `{"display_name":"Mine"}`, 201)
		var p model.Pod
		if err := json.Unmarshal(raw, &p); err != nil || p.OwnerUserID != "u-"+who || strings.Contains(string(raw), "victim") {
			t.Errorf("%s got %s", who, raw)
		}
		// Nor does the upload that is refused now loosen what the creation bound.
		b.do(who, http.MethodPost, "/api/pods/victim/workspace/import?import_id="+importID1, "x", 404)
		var again model.Pod
		_ = json.Unmarshal(b.do(who, http.MethodPost, "/api/pods?import_id="+importID1, `{"display_name":"Mine"}`, 201), &again)
		if again.ID != p.ID {
			t.Errorf("%s: Pod %q, then %q", who, p.ID, again.ID)
		}
	}
}

// lostStore has users without access to any Pod, as an owner whose Pod was handed over.
type lostStore struct {
	*failingClearStore
	lost  string
	err   error
	check func(userID, podID string) // before each check
	keep  error                      // of DeletePod
}

func (s *lostStore) DeletePod(ctx context.Context, id string) error {
	if s.keep != nil {
		return s.keep
	}
	return s.failingClearStore.DeletePod(ctx, id)
}

func (s *lostStore) CheckPodAccess(ctx context.Context, userID, podID string, role model.PodRole) (bool, error) {
	if s.check != nil {
		s.check(userID, podID)
	}
	if s.err != nil {
		return false, s.err
	}
	if userID == s.lost {
		return false, nil
	}
	return s.failingClearStore.CheckPodAccess(ctx, userID, podID, role)
}

// TestRepeatedCreationChecksAccess: the id is no right to the Pod that was made for it,
// and does not hand out one that was there.
func TestRepeatedCreationChecksAccess(t *testing.T) {
	b := newBootAPI(t)
	st := &lostStore{failingClearStore: b.fst}
	b.serveWith(st, b.sb)
	const create = "/api/pods?import_id=" + importID1
	var p model.Pod
	_ = json.Unmarshal(b.do("editor", http.MethodPost, create, `{"display_name":"Mine","env":{"K":"secret"}}`, 201), &p)
	st.lost = "u-editor"
	b.do("editor", http.MethodGet, "/api/pods/"+p.ID, "", 404)
	if raw := b.do("editor", http.MethodPost, create, `{"display_name":"Mine"}`, 404); strings.Contains(string(raw), "secret") {
		t.Errorf("%s", raw)
	}
	b.do("editor", http.MethodPost, "/api/pods/"+p.ID+"/workspace/import?import_id="+importID1, "x", 404)

	b.sb.gate = b.srv
	b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import?import_id="+importID2, archive(`{"pod":{}}`, map[string]string{"a": "a"}), 200)
	b.do("owner", http.MethodPost, "/api/pods?import_id="+importID2, `{}`, 409)
	st.lost = "u-owner"
	b.do("owner", http.MethodPost, "/api/pods?import_id="+importID2, `{}`, 404)
}

// TestImportTextsNeedAccess: a co-owner begins an import and loses the Pod, while it
// runs or after it, or is an editor then: they get the bare state, wherever it is told.
func TestImportTextsNeedAccess(t *testing.T) {
	const path = "/api/pods/p1/workspace/import?import_id=" + importID1
	ctx := context.Background()
	for _, during := range []bool{true, false} {
		for _, fails := range []bool{true, false} {
			for _, editor := range []bool{true, false} {
				b := newBootAPI(t)
				_ = b.st.SetPodMember(ctx, "p1", "u-editor", model.PodRoleOwner)
				lose := func() {
					if editor {
						_ = b.st.SetPodMember(ctx, "p1", "u-editor", model.PodRoleEditor)
					} else {
						_ = b.st.RemovePodMember(ctx, "p1", "u-editor")
					}
				}
				b.sb.gate = b.srv
				want, texts := 200, "bot-secret"
				if fails {
					b.sb.lateErr = errors.New("bad file private-name.txt")
					want, texts = 500, "private-name"
				}
				if during {
					b.sb.extracting = lose
					if !fails { // it stops after that
						want, texts = 404, "does not own the Pod any more"
					}
				}
				restored := !fails && !during
				_, mine, stop := b.hub.SubscribeClient("u-editor")
				defer stop()
				_, owners, stop2 := b.hub.SubscribeClient("u-owner")
				defer stop2()
				// No manifest: a warning.
				body := archive("", map[string]string{"etc/bootstrap.sh": importedBoot})
				first := string(b.do("editor", http.MethodPost, path, body, want))
				told := func(s string) bool { return strings.Contains(s, texts) || strings.Contains(s, `"warnings"`) }
				if told(first) == during {
					t.Errorf("during %v: answer %s", during, first)
				}
				ev := importEnds(mine)
				if len(ev) != 1 || ev[0].Restored != restored || (strings.Contains(ev[0].Error, texts) || len(ev[0].Warnings) > 0) == during {
					t.Errorf("during %v: event %+v", during, ev)
				}
				if ev := importEnds(owners); len(ev) != 1 || (!strings.Contains(ev[0].Error, texts) && len(ev[0].Warnings) == 0) {
					t.Errorf("the owner's event %+v", ev)
				}
				get := func() string { return string(b.do("editor", http.MethodGet, "/api/imports/"+importID1, "", 200)) }
				if !during {
					if s := get(); !told(s) {
						t.Errorf("with access: %s", s)
					}
					lose()
				}
				if s := get(); told(s) || importStateOf(t, []byte(s)).State != "ended" || importStateOf(t, []byte(s)).Restored != restored {
					t.Errorf("GET without access: %s", s)
				}
				if s := string(b.do("editor", http.MethodPost, path, "x", want)); told(s) {
					t.Errorf("repeated without access: %s", s)
				}
				// Nor when the Pod, and with it who may read it, goes later.
				if err := b.st.DeletePod(ctx, "p1"); err != nil {
					t.Fatal(err)
				}
				if s := get(); told(s) {
					t.Errorf("Pod gone: %s", s)
				}
			}
		}
	}
}

// TestImportIsClaimedAfterTheCheck: while an upload without access is being refused, its
// id is as free as before.
func TestImportIsClaimedAfterTheCheck(t *testing.T) {
	b := newBootAPI(t)
	b.newPod(model.Pod{ID: "victim"})
	checks := 0
	st := &lostStore{failingClearStore: b.fst}
	st.check = func(userID, podID string) {
		if userID != "u-outsider" || podID != "victim" {
			return
		}
		checks++
		b.do("outsider", http.MethodGet, "/api/imports/"+importID1, "", 404)
	}
	b.serveWith(st, b.sb)
	b.do("outsider", http.MethodPost, "/api/pods/victim/workspace/import?import_id="+importID1, "x", 404)
	if checks == 0 {
		t.Error("the access was not checked")
	}
}

// TestRefusedImportLeavesTheIDFree: refused for a busy Pod, to one who may import.
func TestRefusedImportLeavesTheIDFree(t *testing.T) {
	b := newBootAPI(t)
	body := archive(`{"pod":{}}`, map[string]string{"a": "a"})
	b.sb.extracting = func() {
		b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import?import_id="+importID2, body, 409)
	}
	b.importTo("p1", body, 200)
	b.do("owner", http.MethodPost, "/api/pods?import_id="+importID2, `{"display_name":"Box"}`, 201)
}

// TestImportAccessThatCannotBeChecked: no texts, but nobody is told that they lost the
// Pod; they get the reason when they ask later.
func TestImportAccessThatCannotBeChecked(t *testing.T) {
	b := newBootAPI(t)
	st := &lostStore{failingClearStore: b.fst}
	b.serveWith(st, b.sb)
	b.sb.lateErr = errors.New("bad file private-name.txt")
	b.sb.extracting = func() { st.err = errors.New("disk I/O error") }
	_, owner, stop := b.hub.SubscribeClient("u-owner")
	defer stop()
	const path = "/api/pods/p1/workspace/import?import_id=" + importID1
	neutral := func(what, s string) {
		t.Helper()
		if !strings.Contains(s, "could not be checked") || strings.Contains(s, "no longer") || strings.Contains(s, "private") {
			t.Errorf("%s: %s", what, s)
		}
	}
	neutral("answer", string(b.do("owner", http.MethodPost, path, archive(`{"pod":{}}`, map[string]string{"a": "a"}), 500)))
	if ev := importEnds(owner); len(ev) != 1 {
		t.Errorf("events %+v", ev)
	} else {
		neutral("event", ev[0].Error)
	}
	neutral("GET", string(b.do("owner", http.MethodGet, "/api/imports/"+importID1, "", 200)))
	st.err = nil
	if s := string(b.do("owner", http.MethodGet, "/api/imports/"+importID1, "", 200)); !strings.Contains(s, "private-name.txt") {
		t.Errorf("later: %s", s)
	}
}

// TestImportAccessUncheckedAndPodRemoved: who may read why the import failed cannot be
// checked, but then, before the Pod is removed, that who began it still owns it. Access
// known to be lost keeps the Pod. Its owner gets the reason, unless they are
// known to have lost the access; one who began the import as a co-owner, and may have
// lost that, never does.
func TestImportAccessUncheckedAndPodRemoved(t *testing.T) {
	const path = "/api/pods/p1/workspace/import?rollback_on_error=1&import_id=" + importID1
	body := archive(`{"pod":{}}`, map[string]string{"a": "a"})
	for _, who := range []string{"owner", "editor"} {
		for _, lost := range []bool{false, true} { // known to have lost it
			b := newBootAPI(t)
			_ = b.st.SetPodMember(context.Background(), "p1", "u-editor", model.PodRoleOwner)
			st := &lostStore{failingClearStore: b.fst}
			b.serveWith(st, b.sb)
			b.sb.lateErr = errors.New("bad file private-name.txt")
			b.sb.extracting = func() {
				if lost {
					st.lost = "u-" + who
					return
				}
				st.err = errors.New("disk I/O error")
				checks := 0
				st.check = func(string, string) {
					if checks++; checks == 3 { // the owner, who began it, and the first one before the removal
						st.err = nil
					}
				}
			}
			_, owner, stop := b.hub.SubscribeClient("u-owner")
			defer stop()
			_, editor, stop2 := b.hub.SubscribeClient("u-editor")
			defer stop2()
			told := map[string]string{"answer": string(b.do(who, http.MethodPost, path, body, 500))}
			if _, err := b.st.GetPod(context.Background(), "p1"); (err == nil) != lost {
				t.Fatalf("lost %v: the Pod: %v", lost, err)
			}
			if !lost {
				st.err, st.check = errors.New("disk I/O error"), nil
			}
			told["GET"] = string(b.do(who, http.MethodGet, "/api/imports/"+importID1, "", 200))
			st.err = nil
			told["GET later"] = string(b.do(who, http.MethodGet, "/api/imports/"+importID1, "", 200))
			told["repeated"] = string(b.do(who, http.MethodPost, path, "x", 500))
			ev := importEnds(owner)
			if len(ev) != 1 || strings.Contains(ev[0].Error, "private-name.txt") == (lost && who == "owner") {
				t.Errorf("%s: the owner's events %+v", who, ev)
			}
			if who == "editor" {
				ev := importEnds(editor)
				if len(ev) != 1 {
					t.Fatalf("events %+v", ev)
				}
				told["event"] = ev[0].Error
			}
			for what, s := range told {
				if strings.Contains(s, "private-name.txt") != (who == "owner" && !lost) || strings.Contains(s, "no longer have access") != lost {
					t.Errorf("%s, lost %v: %s: %s", who, lost, what, s)
				}
			}
		}
	}
}

// TestImportAccessUncheckedAndPodStays: it is not removed, as nobody knows whether who
// began the import still owns it. So the access can be checked later, and nobody is told
// before that.
func TestImportAccessUncheckedAndPodStays(t *testing.T) {
	const path = "/api/pods/p1/workspace/import?rollback_on_error=1&import_id=" + importID1
	b := newBootAPI(t)
	st := &lostStore{failingClearStore: b.fst}
	b.serveWith(st, b.sb)
	b.sb.lateErr = errors.New("bad file private-name.txt")
	b.sb.extracting = func() { st.err = errors.New("disk I/O error") }
	_, owner, stop := b.hub.SubscribeClient("u-owner")
	defer stop()
	told := map[string]string{"answer": string(b.do("owner", http.MethodPost, path, archive(`{"pod":{}}`, map[string]string{"a": "a"}), 500))}
	ev := importEnds(owner)
	if len(ev) != 1 || ev[0].Removed {
		t.Fatalf("events %+v", ev)
	}
	told["event"] = ev[0].Error
	told["GET"] = string(b.do("owner", http.MethodGet, "/api/imports/"+importID1, "", 200))
	for what, s := range told {
		if !strings.Contains(s, "could not be checked") || strings.Contains(s, "private-name.txt") {
			t.Errorf("%s: %s", what, s)
		}
	}
	st.err = nil
	if s := string(b.do("owner", http.MethodGet, "/api/imports/"+importID1, "", 200)); !strings.Contains(s, "private-name.txt") {
		t.Errorf("GET later: %s", s)
	} else if !strings.Contains(s, "The Pod was not removed: whether who began the restore may still do that could not be checked: disk I/O error.") {
		t.Errorf("GET later does not say why the Pod stays: %s", s)
	}
	if _, err := b.st.GetPod(context.Background(), "p1"); err != nil || b.sb.removals != 0 {
		t.Errorf("the Pod: %v; its containers and volume were removed %d times", err, b.sb.removals)
	}
}

// stepLimit is the error of a step that its own limit ended (internal/sandbox).
type stepLimit struct{}

func (stepLimit) Error() string { return "bootstrap.sh did not finish within 15m5s" }
func (stepLimit) Unwrap() error { return context.DeadlineExceeded }

// TestImportSaysWhichStepTookTooLong: when a step's own limit ended it.
func TestImportSaysWhichStepTookTooLong(t *testing.T) {
	b := newBootAPI(t)
	b.sb.gate, b.sb.lateErr = b.srv, stepLimit{}
	s := string(b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import", archive(`{"pod":{}}`, map[string]string{"a": "a"}), 500))
	if !strings.Contains(s, "The restore took too long and was stopped: bootstrap.sh did not finish within 15m5s") || strings.Contains(s, "deadline") {
		t.Errorf("%s", s)
	}
}

// TestImportStoppedByItsLimit: said without the program's own words.
func TestImportStoppedByItsLimit(t *testing.T) {
	b := newBootAPI(t)
	b.sb.gate, b.sb.lateErr = b.srv, context.DeadlineExceeded
	s := string(b.do("owner", http.MethodPost, "/api/pods/p1/workspace/import", archive(`{"pod":{}}`, map[string]string{"a": "a"}), 500))
	if !strings.Contains(s, "The restore took too long and was stopped.") || strings.Contains(s, "deadline") {
		t.Errorf("%s", s)
	}
}

// TestRunningImportWithoutAccess: only that it runs, until it stops for that.
func TestRunningImportWithoutAccess(t *testing.T) {
	b := newBootAPI(t)
	ctx := context.Background()
	const path = "/api/pods/p1/workspace/import?import_id=" + importID1
	_ = b.st.SetPodMember(ctx, "p1", "u-editor", model.PodRoleOwner)
	b.sb.gate = b.srv
	b.sb.extracting = func() {
		_ = b.st.RemovePodMember(ctx, "p1", "u-editor")
		for _, raw := range [][]byte{b.do("editor", http.MethodGet, "/api/imports/"+importID1, "", 200), b.do("editor", http.MethodPost, path, "x", 202)} {
			if p := importStateOf(t, raw); p.State != "running" || p.Name != "" || p.Error != "" {
				t.Errorf("%s", raw)
			}
		}
	}
	b.do("editor", http.MethodPost, path, archive(`{"pod":{}}`, map[string]string{"a": "a"}), 404)
}

// TestManyRequestsWithOneID: one Pod, one restore.
func TestManyRequestsWithOneID(t *testing.T) {
	b := newBootAPI(t)
	b.sb.gate = b.srv
	var restores atomic.Int32
	b.sb.extracting = func() { restores.Add(1); time.Sleep(20 * time.Millisecond) }
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := map[string]bool{}
	for range 24 {
		wg.Go(func() {
			rec := b.send(context.Background(), "owner", "/api/pods?import_id="+importID1, strings.NewReader(`{"display_name":"Box"}`))
			var p model.Pod
			_ = json.Unmarshal(rec.Body.Bytes(), &p)
			mu.Lock()
			ids[p.ID] = true
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(ids) != 1 || ids[""] {
		t.Fatalf("Pods %v", ids)
	}
	for id := range ids {
		for range 24 {
			wg.Go(func() {
				rec := b.send(context.Background(), "owner", "/api/pods/"+id+"/workspace/import?import_id="+importID1, strings.NewReader(archive(`{"pod":{}}`, map[string]string{"a": "a"})))
				if rec.Code != 200 && rec.Code != 202 {
					t.Errorf("%d %s", rec.Code, rec.Body)
				}
			})
		}
	}
	wg.Wait()
	if n := restores.Load(); n != 1 {
		t.Errorf("%d restores", n)
	}
}

// stuckReader never gets to the manifest.
type stuckReader struct{ *bootFakeSandbox }

func (f stuckReader) ImportWorkspace7z(ctx context.Context, _ model.Pod, src io.Reader, _ func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	if _, err := io.ReadAll(src); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

// TestImportSaysThatTheManifestTookTooLong: not that the Pod was reset.
func TestImportSaysThatTheManifestTookTooLong(t *testing.T) {
	defer server.SetImportStageLimit(50 * time.Millisecond)()
	b := newBootAPI(t)
	b.serveWith(b.fst, stuckReader{b.sb})
	rec := b.importAs(context.Background(), "", "x")
	if s := rec.Body.String(); rec.Code != 500 || !strings.Contains(s, "took too long") || strings.Contains(s, "reset") || strings.Contains(s, "canceled") {
		t.Errorf("%d %s", rec.Code, s)
	}
}
