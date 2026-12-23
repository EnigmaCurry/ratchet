package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// bootFakeSandbox adds the start-up file calls to the fake sandbox.
type bootFakeSandbox struct {
	*fakeSandbox
	bootMu  sync.Mutex
	files   []model.BootFile
	readErr error
	reads   int
	cid     string // the running container, "" while asleep
	denied  []string
	ran     chan string
}

func (f *bootFakeSandbox) ReadBootFiles(context.Context, model.Pod) ([]model.BootFile, bool, error) {
	f.bootMu.Lock()
	defer f.bootMu.Unlock()
	f.reads++
	if f.readErr != nil || f.cid == "" {
		return nil, false, f.readErr
	}
	return f.files, true, nil
}
func (f *bootFakeSandbox) BootContainerRunning(_ context.Context, _ model.Pod, cid string) bool {
	f.bootMu.Lock()
	defer f.bootMu.Unlock()
	return cid != "" && cid == f.cid
}
func (f *bootFakeSandbox) RunApprovedBoot(_ context.Context, _ model.Pod, cid string, b model.BootFile) error {
	f.ran <- cid + " " + b.Kind + " " + string(b.Content)
	return nil
}
func (f *bootFakeSandbox) NoteBootDenied(cid, kind string) {
	f.bootMu.Lock()
	defer f.bootMu.Unlock()
	f.denied = append(f.denied, cid+" "+kind)
}

type bootAPI struct {
	t   *testing.T
	st  *store.SQLiteStore
	sb  *bootFakeSandbox
	srv *server.Server
	vt  *vault.Vault
	hub *actor.EventHub
	pod model.Pod
}

func newBootAPI(t *testing.T) *bootAPI {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b := &bootAPI{t: t, st: st, vt: vault.New(), hub: actor.NewEventHub(),
		sb: &bootFakeSandbox{fakeSandbox: newFakeSandbox(), cid: "c1", ran: make(chan string, 4)}}
	st.SetKeyring(b.vt)
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: filepath.Join(tmp, "data"), BlobsDir: filepath.Join(tmp, "blobs"), SandboxImage: "ratchet-sandbox:latest"}
	b.srv = server.New(server.Deps{Cfg: cfg, Store: st, Sandbox: b.sb, Vault: b.vt, Hub: b.hub,
		AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext, UIHandler: ui.Handler()})
	ctx := context.Background()
	for _, u := range []string{"owner", "editor", "viewer", "outsider"} {
		if _, err := st.EnsureUser(ctx, "u-"+u, u, model.UserRoleUser); err != nil {
			t.Fatal(err)
		}
	}
	b.pod = b.newPod(model.Pod{ID: "p1"})
	return b
}

func (b *bootAPI) newPod(p model.Pod) model.Pod {
	b.t.Helper()
	ctx := context.Background()
	p.Slug, p.OwnerUserID, p.CreatedBy, p.SandboxImage = p.ID, "u-owner", "u-owner", "ratchet-sandbox:latest"
	pod, err := b.st.CreatePod(ctx, p)
	if err != nil {
		b.t.Fatal(err)
	}
	_ = b.st.SetPodMember(ctx, pod.ID, "u-editor", model.PodRoleEditor)
	_ = b.st.SetPodMember(ctx, pod.ID, "u-viewer", model.PodRoleViewer)
	return pod
}

func (b *bootAPI) do(user, method, path, body string, want int) []byte {
	b.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.Header.Set("X-Forwarded-User", "u-"+user)
	}
	rec := httptest.NewRecorder()
	b.srv.ServeHTTP(rec, req)
	if rec.Code != want {
		b.t.Fatalf("%s %s as %q = %d (%s), want %d", method, path, user, rec.Code, rec.Body.String(), want)
	}
	return rec.Body.Bytes()
}

func (b *bootAPI) setMode(podID, mode string) {
	b.t.Helper()
	b.do("owner", http.MethodPut, "/api/pods/"+podID+"/bash-approval-policy", `{"mode":"`+mode+`","rules":[]}`, 200)
}

func (b *bootAPI) check(podID, cid string, f model.BootFile) model.BootVerdict {
	b.t.Helper()
	v, err := b.srv.CheckBoot(context.Background(), model.Pod{ID: podID, Slug: podID}, cid, f)
	if err != nil {
		b.t.Fatal(err)
	}
	return v
}

func (b *bootAPI) list(podID string) model.PodBootFilesResponse {
	b.t.Helper()
	var out model.PodBootFilesResponse
	if err := json.Unmarshal(b.do("owner", http.MethodGet, "/api/pods/"+podID+"/boot-approvals", "", 200), &out); err != nil {
		b.t.Fatal(err)
	}
	return out
}

func (b *bootAPI) wantRan(want string) {
	b.t.Helper()
	select {
	case got := <-b.sb.ran:
		if got != want {
			b.t.Fatalf("ran %q, want %q", got, want)
		}
	case <-time.After(10 * time.Second):
		b.t.Fatalf("did not run %q", want)
	}
}

func decision(verb, sha string) string { return `{"decision":"` + verb + `","sha256":"` + sha + `"}` }

func shFile(s string) model.BootFile {
	return model.BootFile{Kind: model.BootFileBootstrap, Content: []byte(s), Runs: true}
}

func TestBootApprovalOwnerOnly(t *testing.T) {
	b := newBootAPI(t)
	b.setMode("p1", "all")
	f := shFile("echo secret")
	b.check("p1", "c1", f)
	path := "/api/pods/p1/boot-approvals"
	ask := b.list("p1").Approvals[0]
	for user, code := range map[string]int{"": 401, "outsider": 404, "viewer": 404, "editor": 404} {
		b.do(user, http.MethodGet, path, "", code)
		if body := b.do(user, http.MethodPost, path+"/"+ask.ID, decision("approve", ask.New.SHA256), code); strings.Contains(string(body), "secret") {
			t.Fatalf("%q sees the file: %s", user, body)
		}
	}
	if v := b.check("p1", "c1", f); v.Held != model.BootHeldPending {
		t.Fatalf("after refused requests: %+v", v)
	}
	// Another Pod of the same owner is not a way in.
	b.newPod(model.Pod{ID: "p2"})
	b.do("owner", http.MethodPost, "/api/pods/p2/boot-approvals/"+ask.ID, decision("approve", ask.New.SHA256), 409)
	// The members see how many wait, not what.
	if body := string(b.do("viewer", http.MethodGet, "/api/pods/p1", "", 200)); !strings.Contains(body, `"pending_boot_approval_count":1`) || strings.Contains(body, "secret") {
		t.Fatalf("Pod as a viewer: %s", body)
	}
	if body := string(b.do("owner", http.MethodGet, "/api/pods", "", 200)); !strings.Contains(body, `"pending_boot_approval_count":1`) {
		t.Fatalf("Pod list: %s", body)
	}
}

func TestBootApprovalDecisions(t *testing.T) {
	b := newBootAPI(t)
	b.setMode("p1", "all")
	path := "/api/pods/p1/boot-approvals/"
	events, stop := b.hub.Subscribe()
	defer stop()
	b.check("p1", "c1", shFile("A"))
	select {
	case ev := <-events:
		if raw, _ := json.Marshal(ev.Payload); ev.Type != "pod_updated" || ev.PodID != "p1" || string(raw) != `{"id":"p1","pending_boot_approval_count":1}` {
			t.Fatalf("event %s %s", ev.Type, raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no event")
	}
	ask := b.list("p1").Approvals[0]
	if ask.Path != "/workspace/etc/bootstrap.sh" || ask.New.Text != "A" || ask.Old != nil || ask.Status != "pending" {
		t.Fatalf("card %+v", ask)
	}
	b.do("owner", http.MethodPost, path+ask.ID, `{"decision":"maybe"}`, 400)
	b.do("owner", http.MethodPost, path+ask.ID, `{"decision":"approve"}`, 409)
	b.do("owner", http.MethodPost, path+ask.ID, decision("approve", shFile("B").SHA256()), 409)

	body := b.do("owner", http.MethodPost, path+ask.ID, decision("approve", ask.New.SHA256), 200)
	if !strings.Contains(string(body), `"runs":"now"`) {
		t.Fatalf("answer %s", body)
	}
	b.wantRan("c1 bootstrap A")
	b.do("owner", http.MethodPost, path+ask.ID, decision("approve", ask.New.SHA256), 409)
	if v := b.check("p1", "c2", shFile("A")); !v.Run {
		t.Fatalf("approved content: %+v", v)
	}

	// Changed: the card has both contents. Denied, it stays denied.
	b.check("p1", "c1", shFile("B\xff\n"))
	l := b.list("p1")
	ask = l.Approvals[0]
	if ask.Old == nil || ask.Old.Text != "A" || ask.New.Text != "B\\xff\n" || !ask.New.NotText || len(l.Pinned) != 1 || l.Pinned[0].PinnedBy != "u-owner" {
		t.Fatalf("list %+v", l)
	}
	b.do("owner", http.MethodPost, path+ask.ID, decision("deny", ask.New.SHA256), 200)
	if v := b.check("p1", "c1", shFile("B\xff\n")); v.Held != model.BootHeldDenied || v.Asked {
		t.Fatalf("denied content: %+v", v)
	}
	if len(b.sb.denied) != 1 || b.sb.denied[0] != "c1 bootstrap" {
		t.Fatalf("denied %q", b.sb.denied)
	}

	// The container that held it is gone: it runs at the next start.
	b.check("p1", "old", model.BootFile{Kind: model.BootFileServices, Runs: true, Content: []byte("[[service]]\nname = \"web\"\ncommand = [\"echo\", \"a b\"]\nenv = { K = \"v\" }\n\n[[service]]\nname = \"off\"\ncommand = \"x\"\nautostart = false\n")})
	for _, a := range b.list("p1").Approvals {
		if a.Kind != model.BootFileServices {
			continue
		}
		if len(a.Services) != 1 || a.Services[0].Name != "web" || a.Services[0].Command != `echo "a b"` || a.Services[0].Env != `K="v"` {
			t.Fatalf("services %+v", a.Services)
		}
		if body := b.do("owner", http.MethodPost, path+a.ID, decision("approve", a.New.SHA256), 200); !strings.Contains(string(body), `"runs":"next_start"`) {
			t.Fatalf("answer %s", body)
		}
	}
	select {
	case r := <-b.sb.ran:
		t.Fatalf("ran %q in a container that is gone", r)
	default:
	}
}

func TestBootPinsFollowTheMode(t *testing.T) {
	b := newBootAPI(t)
	ctx := context.Background()
	gated := func(want bool) {
		t.Helper()
		if got, err := b.srv.BootGated(ctx, b.pod); err != nil || got != want {
			t.Fatalf("gated = %v (%v), want %v", got, err, want)
		}
	}
	b.sb.files = []model.BootFile{shFile("A"), {Kind: model.BootFileServices}}
	gated(false)
	b.setMode("p1", "rules")
	gated(false)
	if b.sb.reads != 0 {
		t.Fatal("start-up files read outside of mode all")
	}

	b.setMode("p1", "all")
	gated(true)
	if l := b.list("p1"); len(l.Pinned) != 1 || l.Pinned[0].SHA256 != shFile("A").SHA256() {
		t.Fatalf("pinned %+v", l)
	}
	// Saving mode all again must not approve what a bot wrote since.
	b.sb.files = []model.BootFile{shFile("evil")}
	b.setMode("p1", "all")
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"x","bash_approval_policy":{"mode":"all"}}`, 200)
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"y"}`, 200)
	if v := b.check("p1", "c1", shFile("evil")); v.Run || b.sb.reads != 1 {
		t.Fatalf("verdict %+v after %d reads", v, b.sb.reads)
	}

	b.setMode("p1", "off")
	gated(false)
	if l := b.list("p1"); len(l.Pinned)+len(l.Approvals) != 0 {
		t.Fatalf("after turning the mode off: %+v", l)
	}

	// The other route that sets the mode pins too, and drops.
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"x","bash_approval_policy":{"mode":"all"}}`, 200)
	if v := b.check("p1", "c1", shFile("evil")); !v.Run {
		t.Fatalf("content at the time the mode was turned on: %+v", v)
	}
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"x","bash_approval_policy":{"mode":"off"}}`, 200)
	if l := b.list("p1"); len(l.Pinned) != 0 {
		t.Fatalf("after turning the mode off: %+v", l)
	}

	// Asleep, or unreadable: the mode is saved, nothing is approved.
	for _, c := range []struct {
		cid string
		err error
	}{{"", nil}, {"c1", errors.New("exec failed")}} {
		b.sb.cid, b.sb.readErr = c.cid, c.err
		b.setMode("p1", "all")
		gated(true)
		if v := b.check("p1", "c9", shFile("evil")); v.Held != model.BootHeldPending {
			t.Fatalf("%+v: %+v", c, v)
		}
		b.setMode("p1", "off")
	}
}

func TestBootApprovalLockedPod(t *testing.T) {
	b := newBootAPI(t)
	enc := b.newPod(model.Pod{ID: "enc", Encrypted: true})
	dek := make([]byte, 32)
	dek[3] = 9
	b.vt.UnlockPodWithDEK(enc, dek)
	b.setMode("enc", "all")
	b.check("enc", "c1", shFile("echo hunter2"))
	ask := b.list("enc").Approvals[0]
	b.vt.LockPod("enc")
	b.do("owner", http.MethodGet, "/api/pods/enc/boot-approvals", "", http.StatusLocked)
	b.do("owner", http.MethodPost, "/api/pods/enc/boot-approvals/"+ask.ID, decision("approve", ask.New.SHA256), http.StatusLocked)
	if _, err := b.srv.BootGated(context.Background(), enc); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("gate of a locked Pod: %v, want ErrPodLocked", err)
	}
	if body := string(b.do("owner", http.MethodGet, "/api/pods/enc", "", 200)); !strings.Contains(body, `"pending_boot_approval_count":1`) || strings.Contains(body, "hunter2") {
		t.Fatalf("locked Pod: %s", body)
	}
}
