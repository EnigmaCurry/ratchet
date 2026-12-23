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
	lost string
}

func (s *lostStore) CheckPodAccess(ctx context.Context, userID, podID string, role model.PodRole) (bool, error) {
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
				}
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
				if len(ev) != 1 || ev[0].Restored == fails || (strings.Contains(ev[0].Error, texts) || len(ev[0].Warnings) > 0) == during {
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
				if s := get(); told(s) || importStateOf(t, []byte(s)).State != "ended" || importStateOf(t, []byte(s)).Restored == fails {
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

// TestRunningImportWithoutAccess: only that it runs.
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
	b.do("editor", http.MethodPost, path, archive(`{"pod":{}}`, map[string]string{"a": "a"}), 200)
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
