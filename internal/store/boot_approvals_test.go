package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func bootFile(kind, content string) model.BootFile {
	return model.BootFile{Kind: kind, Content: []byte(content), Runs: true}
}

type bootStoreTest struct {
	t   *testing.T
	st  *SQLiteStore
	pod string
}

func newBootStoreTest(t *testing.T, pod model.Pod) (*bootStoreTest, *staticKeyring) {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	kr := &staticKeyring{keys: map[string][]byte{}}
	st.SetKeyring(kr)
	pod.Slug, pod.OwnerUserID = pod.ID, "u1"
	if _, err := st.CreatePod(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	return &bootStoreTest{t, st, pod.ID}, kr
}

func (b *bootStoreTest) check(cid string, f model.BootFile, want model.BootVerdict) {
	b.t.Helper()
	got, err := b.st.CheckPodBootFile(context.Background(), b.pod, cid, f, time.Now())
	if err != nil {
		b.t.Fatal(err)
	}
	if got != want {
		b.t.Fatalf("check %q in %s = %+v, want %+v", f.Content, cid, got, want)
	}
}

func (b *bootStoreTest) list() ([]model.PodBootAsk, []model.PodBootPin) {
	b.t.Helper()
	asks, pins, err := b.st.ListPodBootFiles(context.Background(), b.pod)
	if err != nil {
		b.t.Fatal(err)
	}
	return asks, pins
}

func (b *bootStoreTest) ask() model.PodBootAsk {
	b.t.Helper()
	asks, _ := b.list()
	if len(asks) != 1 {
		b.t.Fatalf("approvals = %+v, want one", asks)
	}
	return asks[0]
}

func (b *bootStoreTest) decide(a model.PodBootAsk, sha string, approve bool, want error) {
	b.t.Helper()
	_, err := b.st.DecidePodBootAsk(context.Background(), b.pod, a.ID, sha, approve, "owner", time.Now())
	if !errors.Is(err, want) {
		b.t.Fatalf("decide(approve %v) = %v, want %v", approve, err, want)
	}
}

func (b *bootStoreTest) count(want int) {
	b.t.Helper()
	m, err := b.st.CountPendingPodBootAsks(context.Background())
	if err != nil || m[b.pod] != want {
		b.t.Fatalf("pending = %v (%v), want %d", m, err, want)
	}
}

// approved checks the approved content of one kind of file, "" for none.
func (b *bootStoreTest) approved(kind, want string) {
	b.t.Helper()
	got, err := b.st.ApprovedPodBootContent(context.Background(), b.pod, kind)
	if err != nil || string(got) != want {
		b.t.Fatalf("approved %s = %q (%v), want %q", kind, got, err, want)
	}
}

// held checks what container cid did not run; state "" is nothing.
func (b *bootStoreTest) held(cid, state, detail string) {
	b.t.Helper()
	got, err := b.st.HeldPodBootFiles(context.Background(), b.pod, cid)
	if err != nil {
		b.t.Fatal(err)
	}
	if state == "" && len(got) == 0 {
		return
	}
	want := model.BootHeld{Kind: model.BootFileBootstrap, Path: "/workspace/etc/bootstrap.sh", State: state, Detail: detail}
	if len(got) != 1 || got[0] != want {
		b.t.Fatalf("held in %s: %+v, want %+v", cid, got, want)
	}
}

var (
	bootRun      = model.BootVerdict{Run: true}
	bootAsked    = model.BootVerdict{Held: model.BootHeldPending, Asked: true, Changed: true}
	bootStillAsk = model.BootVerdict{Held: model.BootHeldPending}
	bootDenied   = model.BootVerdict{Held: model.BootHeldDenied}
)

func TestPodBootFileStates(t *testing.T) {
	b, _ := newBootStoreTest(t, model.Pod{ID: "p1"})
	sh := func(s string) model.BootFile { return bootFile(model.BootFileBootstrap, s) }
	none := model.BootFile{Kind: model.BootFileBootstrap}

	b.check("c1", none, model.BootVerdict{})
	b.check("c1", sh("A"), bootAsked)
	b.count(1)
	b.check("c2", sh("A"), bootStillAsk)
	a := b.ask()
	if a.ContainerID != "c2" || string(a.Content) != "A" || a.SHA256 != sh("A").SHA256() {
		t.Fatalf("approval %+v", a)
	}

	// New content replaces the open approval; the old card no longer counts.
	b.check("c2", sh("B"), bootAsked)
	b.decide(a, a.SHA256, true, model.ErrBootAskNotOpen)
	a = b.ask()
	b.decide(a, sh("A").SHA256(), true, model.ErrBootAskHashMismatch)
	b.decide(a, "", false, model.ErrBootAskHashMismatch)
	b.decide(model.PodBootAsk{}, "", true, model.ErrBootAskNotOpen)

	// Denied: held without asking again, until the content changes.
	b.decide(a, a.SHA256, false, nil)
	b.count(0)
	b.check("c3", sh("B"), bootDenied)
	b.held("c3", model.BootHeldDenied, "")
	b.decide(a, a.SHA256, false, model.ErrBootAskNotOpen)
	if d := b.ask(); d.DecidedBy != "owner" || d.DecidedAt == nil || d.ContainerID != "c3" {
		t.Fatalf("denied approval %+v", d)
	}

	// The owner may still approve what they denied.
	b.decide(a, a.SHA256, true, nil)
	b.held("c3", "", "")
	b.check("c4", sh("B"), bootRun)
	asks, pins := b.list()
	if len(asks) != 0 || len(pins) != 1 || string(pins[0].Content) != "B" || pins[0].PinnedBy != "owner" {
		t.Fatalf("approvals %+v, pins %+v", asks, pins)
	}
	b.decide(a, a.SHA256, true, model.ErrBootAskNotOpen)

	// Going back to the approved content drops the approval for the other.
	b.check("c4", sh("C"), bootAsked)
	b.check("c5", sh("B"), model.BootVerdict{Run: true, Changed: true})
	b.count(0)
	// So does a file that starts nothing; the approved content stays approved.
	b.check("c5", sh("C"), bootAsked)
	b.check("c6", none, model.BootVerdict{Changed: true})
	b.check("c6", sh("B"), bootRun)

	// What cannot be shown is held without an approval.
	bad := sh("B")
	bad.Problem = "too large"
	b.check("c7", bad, model.BootVerdict{Held: model.BootHeldProblem, Changed: true})
	b.approved(model.BootFileBootstrap, "B") // what was approved stays
	b.count(1)
	b.held("c7", model.BootHeldProblem, "too large")
	b.check("c8", bad, model.BootVerdict{Held: model.BootHeldProblem})
	b.held("c7", "", "")
	if p := b.ask(); p.ID != "" || p.Status != model.BootHeldProblem || p.Problem != "too large" || len(p.Content) != 0 {
		t.Fatalf("problem %+v", p)
	}
	b.check("c8", none, model.BootVerdict{Changed: true})
	b.count(0)

	// The two files are separate: same bytes, other kind.
	b.check("c8", bootFile(model.BootFileServices, "B"), bootAsked)
	b.check("c8", sh("B"), bootRun)
}

func TestPodBootFilesClearAndReset(t *testing.T) {
	b, _ := newBootStoreTest(t, model.Pod{ID: "p1"})
	ctx := context.Background()
	sh, svc := bootFile(model.BootFileBootstrap, "A"), bootFile(model.BootFileServices, "S")
	approve := func(f model.BootFile) {
		t.Helper()
		b.check("c1", f, bootAsked)
		asks, _ := b.list()
		for _, a := range asks {
			if a.Kind == f.Kind {
				b.decide(a, a.SHA256, true, nil)
			}
		}
	}
	b.approved(model.BootFileBootstrap, "")
	approve(sh)
	b.check("c1", svc, bootAsked)
	b.approved(model.BootFileBootstrap, "A")
	b.approved(model.BootFileServices, "") // asked is not approved

	if err := b.st.ClearPodBootFiles(ctx, b.pod); err != nil {
		t.Fatal(err)
	}
	if asks, pins := b.list(); len(asks)+len(pins) != 0 {
		t.Fatalf("after clearing: %+v %+v", asks, pins)
	}
	b.check("c1", sh, bootAsked)
	approve(svc)
	b.check("c1", svc, bootRun)

	if err := b.st.ResetPodHistory(ctx, b.pod); err != nil {
		t.Fatal(err)
	}
	if asks, pins := b.list(); len(asks)+len(pins) != 0 {
		t.Fatalf("after a reset: %+v %+v", asks, pins)
	}
	b.check("c1", svc, bootAsked)
	if err := b.st.DeletePod(ctx, b.pod); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.st.db.QueryRow(`SELECT COUNT(1) FROM pod_boot_files`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows left after the Pod was deleted (%v)", n, err)
	}
}

func TestPodBootFilesEncrypted(t *testing.T) {
	b, kr := newBootStoreTest(t, model.Pod{ID: "enc", Encrypted: true})
	ctx := context.Background()
	f := bootFile(model.BootFileBootstrap, "echo hunter2")
	raw := func() string {
		var pin, ask string
		if err := b.st.db.QueryRow(`SELECT pin_json, ask_json FROM pod_boot_files`).Scan(&pin, &ask); err != nil {
			t.Fatal(err)
		}
		return pin + ask
	}
	locked := func() {
		t.Helper()
		_, e1 := b.st.CheckPodBootFile(ctx, b.pod, "c", f, time.Now())
		_, e2 := b.st.ApprovedPodBootContent(ctx, b.pod, f.Kind)
		_, _, e3 := b.st.ListPodBootFiles(ctx, b.pod)
		_, e4 := b.st.DecidePodBootAsk(ctx, b.pod, "x", "", true, "o", time.Now())
		for i, err := range []error{e1, e2, e3, e4} {
			if !errors.Is(err, model.ErrPodLocked) {
				t.Fatalf("locked call %d = %v, want ErrPodLocked", i, err)
			}
		}
	}
	locked()
	dek := make([]byte, 32)
	dek[0] = 7
	kr.unlock(b.pod, dek)
	b.check("c1", f, bootAsked)
	sealed := func() {
		t.Helper()
		if r := raw(); !strings.HasPrefix(r, "enc:v1:") || strings.Contains(r, f.SHA256()) || strings.Contains(r, "sha256") {
			t.Fatalf("not sealed: %q", r)
		}
	}
	sealed()
	kr.lock(b.pod)
	locked()
	b.count(1) // these need no key
	b.held("c1", model.BootHeldPending, "")
	kr.unlock(b.pod, dek)
	a := b.ask()
	b.decide(a, a.SHA256, true, nil)
	sealed()
	b.check("c2", f, bootRun)
	b.approved(f.Kind, string(f.Content))

	// Rows written before the Pod was encrypted are sealed on unlock.
	for col, scope := range map[string]string{"pin_json": podBootPinScope, "ask_json": podBootAskScope} {
		plain, err := sealBootContent(false, nil, b.pod, scope, f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.st.db.Exec(`UPDATE pod_boot_files SET ask_id = 'boot-x', ask_status = 'pending', `+col+` = ?`, plain); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.st.MigrateEncryptedPod(ctx, b.pod); err != nil {
		t.Fatal(err)
	}
	sealed()
	if asks, pins := b.list(); len(asks) != 1 || len(pins) != 1 || string(pins[0].Content) != string(f.Content) {
		t.Fatalf("after the migration: %+v %+v", asks, pins)
	}
}

// TestPodBootFilesTableIsAddedToAnOldDatabase: a database from before this
// table gets it on open, and its Pods have nothing approved.
func TestPodBootFilesTableIsAddedToAnOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(context.Background(), model.Pod{ID: "p1", Slug: "p1", OwnerUserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DROP TABLE pod_boot_files`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	(&bootStoreTest{t, st, "p1"}).check("c1", bootFile(model.BootFileBootstrap, "A"), bootAsked)
}
