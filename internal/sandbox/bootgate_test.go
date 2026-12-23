package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const bootSh = "/workspace/etc/bootstrap.sh"

func (f *fakeDocker) runBootstrapRead(limit string) (string, string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.executable[bootSh] {
		return "none\n", "", 0
	}
	body := f.fs[bootSh]
	size := len(body)
	if f.bootShortRead {
		size++
	}
	if n, _ := strconv.Atoi(limit); len(body) > n {
		body = body[:n]
	}
	if f.bootReadHook != nil {
		f.bootReadHook()
	}
	return fmt.Sprintf("file %d\n%s\n", size, base64.StdEncoding.EncodeToString([]byte(body))), "", 0
}

func (f *fakeDocker) runBootstrapInstall(sha string, data []byte) (string, string, int) {
	if (model.BootFile{Content: data}).SHA256() != sha {
		return "", "the copy does not have the approved hash", 1
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fs[bootInstallDir+"/"+sha+"/bootstrap.sh"] = string(data)
	return "", "", 0
}

func (f *fakeDocker) runBootstrapApproved(path string) (string, string, int) {
	f.mu.Lock()
	hook := f.approvedHook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approvedRuns = append(f.approvedRuns, f.fs[path])
	if f.bootstrapExit != 0 {
		return "", "failing on purpose", f.bootstrapExit
	}
	return "", "", 0
}

// storeGate is the server's gate without the server: a real store, and a mode
// the test sets.
type storeGate struct {
	st    *store.SQLiteStore
	gated bool
	err   error // of BootGated
	// checkErr is the error of the other two, which come with Run set: the
	// caller must not look at it.
	checkErr error
}

func (g *storeGate) BootGated(context.Context, model.Pod) (bool, error) { return g.gated, g.err }
func (g *storeGate) CheckBoot(ctx context.Context, pod model.Pod, cid string, f model.BootFile) (model.BootVerdict, error) {
	if g.checkErr != nil {
		return model.BootVerdict{Run: true}, g.checkErr
	}
	return g.st.CheckPodBootFile(ctx, pod.ID, cid, f, time.Now())
}
func (g *storeGate) ApprovedBootContent(ctx context.Context, pod model.Pod, kind string) ([]byte, error) {
	if g.checkErr != nil {
		return nil, g.checkErr
	}
	return g.st.ApprovedPodBootContent(ctx, pod.ID, kind)
}

func (g *storeGate) HeldBoot(ctx context.Context, pod model.Pod, cid string) []model.BootHeld {
	held, _ := g.st.HeldPodBootFiles(ctx, pod.ID, cid)
	return held
}

// pin approves content as the owner would.
func (g *storeGate) pin(t *testing.T, podID, kind, content string) {
	t.Helper()
	f := model.BootFile{Kind: kind, Content: []byte(content), Runs: true}
	if _, err := g.st.CheckPodBootFile(context.Background(), podID, "", f, time.Now()); err != nil {
		t.Fatal(err)
	}
	g.decide(t, g.ask(t, podID, kind), true)
}

func newStoreGate(t *testing.T, podID string) *storeGate {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.CreatePod(context.Background(), model.Pod{ID: podID, Slug: podID, OwnerUserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	return &storeGate{st: st, gated: true}
}

// ask returns the Pod's one open approval of kind, or nil.
func (g *storeGate) ask(t *testing.T, podID, kind string) *model.PodBootAsk {
	t.Helper()
	asks, _, err := g.st.ListPodBootFiles(context.Background(), podID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range asks {
		if a.Kind == kind && a.ID != "" {
			return &a
		}
	}
	return nil
}

func (g *storeGate) decide(t *testing.T, a *model.PodBootAsk, approve bool) model.BootFile {
	t.Helper()
	if a == nil {
		t.Fatal("no open approval")
	}
	if _, err := g.st.DecidePodBootAsk(context.Background(), a.PodID, a.ID, a.SHA256, approve, "owner", time.Now()); err != nil {
		t.Fatal(err)
	}
	return model.BootFile{Kind: a.Kind, Content: a.Content, Runs: true}
}

type bootHarness struct {
	t    *testing.T
	m    *SandboxManager
	f    *fakeDocker
	g    *storeGate
	pod  model.Pod
	last model.PodVMStatus
}

func newBootHarness(t *testing.T) *bootHarness {
	m, f := newTestManager(t, "", nil)
	h := &bootHarness{t: t, m: m, f: f, pod: model.Pod{ID: "pod-pin", Slug: "pin"}, g: newStoreGate(t, "pod-pin")}
	m.SetBootGate(h.g)
	return h
}

func (h *bootHarness) write(body string) {
	h.f.mu.Lock()
	h.f.fs[bootSh], h.f.executable[bootSh] = body, true
	h.f.mu.Unlock()
}

// start gives the Pod a fresh container and returns its ID.
func (h *bootHarness) start() string {
	h.t.Helper()
	ctx := context.Background()
	if err := h.m.ResetPodVM(ctx, h.pod); err != nil {
		h.t.Fatal(err)
	}
	if err := h.m.EnsurePodResources(ctx, h.pod); err != nil {
		h.t.Fatalf("Pod start: %v", err)
	}
	st, err := h.m.PodStatus(ctx, h.pod)
	if err != nil {
		h.t.Fatal(err)
	}
	h.last = st
	return st.ContainerID
}

func (h *bootHarness) wantRuns(want ...string) {
	h.t.Helper()
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if h.f.bootstrapRuns != 0 || strings.Join(h.f.approvedRuns, "|") != strings.Join(want, "|") {
		h.t.Fatalf("unchecked runs %d, approved runs %q, want %q", h.f.bootstrapRuns, h.f.approvedRuns, want)
	}
}

func (h *bootHarness) wantHeld(state string) {
	h.t.Helper()
	got := ""
	for _, b := range h.last.BootHeld {
		if b.Kind == model.BootFileBootstrap {
			got = b.State
		}
	}
	if got != state {
		h.t.Fatalf("held state = %q (%+v), want %q", got, h.last.BootHeld, state)
	}
}

// TestBootstrapNeedsApproval is the life of one file: new content is held,
// approved, run now and at every start; changed content is held again, denied,
// and not asked about until it changes once more.
func TestBootstrapNeedsApproval(t *testing.T) {
	h := newBootHarness(t)
	h.start() // no file: nothing to ask
	h.wantHeld("")
	if a := h.g.ask(t, h.pod.ID, model.BootFileBootstrap); a != nil {
		t.Fatalf("asked about an absent file: %+v", a)
	}

	h.write("A")
	cid := h.start()
	h.wantRuns()
	h.wantHeld(model.BootHeldPending)
	a := h.g.ask(t, h.pod.ID, model.BootFileBootstrap)
	if a == nil || string(a.Content) != "A" || a.ContainerID != cid || a.Status != model.BootHeldPending {
		t.Fatalf("approval = %+v", a)
	}
	// Another start with the same content asks nothing new.
	cid = h.start()
	again := h.g.ask(t, h.pod.ID, model.BootFileBootstrap)
	if again.ID != a.ID || again.ContainerID != cid {
		t.Fatalf("approval after another start = %+v, before %+v", again, a)
	}

	file := h.g.decide(t, again, true)
	h.write("B, written after the approval")
	if !h.m.BootContainerRunning(context.Background(), h.pod, cid) {
		t.Fatal("container not running")
	}
	if err := h.m.RunApprovedBoot(context.Background(), h.pod, cid, file); err != nil {
		t.Fatal(err)
	}
	h.wantRuns("A")

	h.write("A")
	h.start()
	h.wantRuns("A", "A")
	h.wantHeld("")

	h.write("B")
	h.start()
	h.wantRuns("A", "A")
	b := h.g.ask(t, h.pod.ID, model.BootFileBootstrap)
	h.g.decide(t, b, false)
	h.start()
	h.wantRuns("A", "A")
	h.wantHeld(model.BootHeldDenied)
	if d := h.g.ask(t, h.pod.ID, model.BootFileBootstrap); d.ID != b.ID || d.Status != model.BootHeldDenied {
		t.Fatalf("a denied file was asked about again: %+v", d)
	}
	h.write("C")
	h.start()
	if c := h.g.ask(t, h.pod.ID, model.BootFileBootstrap); c.ID == b.ID || c.Status != model.BootHeldPending || string(c.Content) != "C" {
		t.Fatalf("approval after another change = %+v", c)
	}
	h.wantRuns("A", "A")
}

// TestBootstrapRunsTheBytesThatWereChecked: a file changed between the check
// and the run does not get in.
func TestBootstrapRunsTheBytesThatWereChecked(t *testing.T) {
	h := newBootHarness(t)
	h.write("good")
	h.start()
	h.g.decide(t, h.g.ask(t, h.pod.ID, model.BootFileBootstrap), true)
	h.f.mu.Lock()
	h.f.bootReadHook = func() { h.f.fs[bootSh] = "evil" }
	h.f.mu.Unlock()
	h.start()
	h.wantRuns("good")
}

func TestBootstrapGateOffIsUnchanged(t *testing.T) {
	h := newBootHarness(t)
	h.g.gated = false
	h.write("A")
	h.start()
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if h.f.bootstrapRuns != 1 || len(h.f.approvedRuns) != 0 {
		t.Fatalf("runs %d, approved %q", h.f.bootstrapRuns, h.f.approvedRuns)
	}
	for _, ex := range h.f.rawExecs {
		if s := strings.Join(ex.Cmd, " "); strings.Contains(s, "# ratchet-bootstrap-read") || strings.Contains(s, "# ratchet-bootstrap-install") {
			t.Fatalf("outside of mode all: exec %q", s)
		}
	}
}

// TestBootstrapGateErrorRunsNothing: when the policy cannot be read the start
// fails and is retried, and nothing runs.
func TestBootstrapGateErrorRunsNothing(t *testing.T) {
	h := newBootHarness(t)
	h.write("A")
	h.g.err = errors.New("database is gone")
	if err := h.m.EnsurePodResources(context.Background(), h.pod); err == nil || !strings.Contains(err.Error(), "database is gone") {
		t.Fatalf("err = %v", err)
	}
	h.wantRuns()
	h.g.err = nil
	if err := h.m.EnsurePodResources(context.Background(), h.pod); err != nil {
		t.Fatalf("retry: %v", err)
	}
	h.wantRuns()
	if h.g.ask(t, h.pod.ID, model.BootFileBootstrap) == nil {
		t.Fatal("the retry did not ask")
	}
}

func TestBootstrapTooLargeCannotBeApproved(t *testing.T) {
	h := newBootHarness(t)
	h.write(strings.Repeat("x", model.MaxBootFileBytes+1))
	h.start()
	h.wantRuns()
	h.wantHeld(model.BootHeldProblem)
	if h.g.ask(t, h.pod.ID, model.BootFileBootstrap) != nil {
		t.Fatal("asked about a file too large to show")
	}
	h.write(strings.Repeat("x", model.MaxBootFileBytes))
	h.start()
	h.wantHeld(model.BootHeldPending)
}

func TestApprovedBootstrapFailureAndGoneContainer(t *testing.T) {
	h := newBootHarness(t)
	h.write("A")
	cid := h.start()
	file := h.g.decide(t, h.g.ask(t, h.pod.ID, model.BootFileBootstrap), true)
	h.f.mu.Lock()
	h.f.bootstrapExit = 3
	h.f.mu.Unlock()
	if err := h.m.RunApprovedBoot(context.Background(), h.pod, cid, file); err == nil || !strings.Contains(err.Error(), "exit 3") {
		t.Fatalf("err = %v", err)
	}
	st, _ := h.m.PodStatus(context.Background(), h.pod)
	h.last = st
	h.wantHeld(model.BootHeldFailed)
	if err := h.m.RunApprovedBoot(context.Background(), h.pod, "another-container", file); !errors.Is(err, errBootContainerGone) {
		t.Fatalf("err = %v, want errBootContainerGone", err)
	}
	// While an approved run is going, no other bootstrap.sh starts.
	h.m.bootExecMu.Lock()
	h.m.bootApproved = map[string]bool{cid: true}
	h.m.bootExecMu.Unlock()
	if err := h.m.RunApprovedBoot(context.Background(), h.pod, cid, file); !errors.Is(err, errBootstrapStillRunning) {
		t.Fatalf("err = %v, want errBootstrapStillRunning", err)
	}
}

func TestReadBootFiles(t *testing.T) {
	h := newBootHarness(t)
	h.m.services().rt = newFakeSvcRuntime()
	if _, now, err := h.m.ReadBootFiles(context.Background(), h.pod); err != nil || now != "" {
		t.Fatalf("asleep: container %q, err %v", now, err)
	}
	h.write("A")
	cid := h.start()
	h.m.services().rt.(*fakeSvcRuntime).setConfig(cid, svcFile)
	files, now, err := h.m.ReadBootFiles(context.Background(), h.pod)
	if err != nil || now != cid || len(files) != 2 || string(files[0].Content) != "A" || string(files[1].Content) != svcFile || !files[0].Runs || !files[1].Runs {
		t.Fatalf("files %+v, container %q, err %v", files, now, err)
	}
}

// --- services ---------------------------------------------------------------

func newGatedSvcHarness(t *testing.T) (*svcHarness, *storeGate) {
	h := newSvcHarness(t)
	g := newStoreGate(t, h.pod.ID)
	h.sv.gate = func() BootGate { return g }
	return h, g
}

func TestServicesNeedApproval(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	if s := h.wantState("web", podsvc.StateStopped); !strings.Contains(s.Message, "not approved") {
		t.Fatalf("message %q", s.Message)
	}
	h.advance(time.Minute)
	if len(h.rt.launches) != 0 {
		t.Fatalf("launched %v", h.rt.launches)
	}

	file := g.decide(t, g.ask(t, h.pod.ID, model.BootFileServices), true)
	h.rt.setConfig("c1", strings.ReplaceAll(svcFile, "python3", "evil")) // after the approval
	reads := h.rt.reads
	if err := h.sv.startApproved(context.Background(), h.pod, "c1", file.Content); err != nil {
		t.Fatal(err)
	}
	h.wantState("web", podsvc.StateRunning)
	h.wantState("job", podsvc.StateRunning)
	h.wantState("manual", podsvc.StateStopped)
	if h.rt.reads != reads || h.rt.ctr("c1").runs["web"].spec.Shell != "python3 -m http.server 8000" {
		t.Fatalf("ran %+v after %d reads", h.rt.ctr("c1").runs["web"].spec, h.rt.reads-reads)
	}

	// The next start: the approved file starts, the changed one does not.
	h.rt.setConfig("c2", svcFile)
	h.boot("c2")
	h.wantState("web", podsvc.StateRunning)
	h.rt.setConfig("c3", strings.ReplaceAll(svcFile, "python3", "evil"))
	h.boot("c3")
	h.wantState("web", podsvc.StateStopped)
	g.decide(t, g.ask(t, h.pod.ID, model.BootFileServices), false)
	h.rt.setConfig("c4", strings.ReplaceAll(svcFile, "python3", "evil"))
	h.boot("c4")
	if s := h.wantState("web", podsvc.StateStopped); !strings.Contains(s.Message, "denied") {
		t.Fatalf("message %q", s.Message)
	}
	if err := h.sv.startApproved(context.Background(), h.pod, "c3", file.Content); !errors.Is(err, errBootContainerGone) {
		t.Fatalf("err = %v, want errBootContainerGone", err)
	}
}

// TestServicesThatStartNothingAreNotAskedAbout: no autostart, or a broken file.
func TestServicesThatStartNothingAreNotAskedAbout(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	h.rt.setConfig("c1", "[[service]]\nname = \"m\"\ncommand = \"x\"\nautostart = false\n")
	h.boot("c1")
	h.rt.setConfig("c2", "not toml [")
	h.boot("c2")
	if a := g.ask(t, h.pod.ID, model.BootFileServices); a != nil {
		t.Fatalf("asked: %+v", a)
	}
}

func TestServicesGateErrorIsRetried(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	g.err = errors.New("database is gone")
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	if len(h.rt.launches) != 0 {
		t.Fatalf("launched %v", h.rt.launches)
	}
	g.err, g.gated = nil, false
	h.advance(2 * time.Second)
	h.wantState("web", podsvc.StateRunning)
}

// --- the scripts, run by a real shell ----------------------------------------

func TestBootstrapReadScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs sh")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "bootstrap.sh")
	run := func(script string, args ...string) (string, error) {
		out, err := exec.Command(sh, append([]string{"-c", script, "sh"}, args...)...).CombinedOutput()
		return string(out), err
	}
	read := func(limit int) string {
		t.Helper()
		out, err := run(strings.ReplaceAll(bootstrapReadScript, bootSh, src), strconv.Itoa(limit))
		if err != nil {
			t.Fatalf("read: %v: %s", err, out)
		}
		return out
	}
	if out := read(100); out != "none\n" {
		t.Fatalf("absent: %q", out)
	}
	body := "#!/bin/sh\necho \x00\xff end" + strings.Repeat("y", 200)
	if err := os.WriteFile(src, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := read(100); out != "none\n" {
		t.Fatalf("not executable: %q", out)
	}
	_ = os.Chmod(src, 0o755)
	first, rest, _ := strings.Cut(read(1000), "\n")
	got, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(rest, "\n", ""))
	if err != nil || string(got) != body || first != fmt.Sprintf("file %d", len(body)) {
		t.Fatalf("read %q %q %v", first, got, err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if out := read(100); out != "bad\n" {
		t.Fatalf("directory: %q", out)
	}
}

// TestBootstrapInstallScript runs the script that puts the approved copy in
// place, in a folder of this user's that the script is told is the tmpfs.
func TestBootstrapInstallScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs sh")
	}
	dir := t.TempDir()
	boot := filepath.Join(dir, "boot")
	mounts := filepath.Join(dir, "mounts")
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		_ = os.Remove(path)
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	real := strings.NewReplacer(bootInstallDir, boot, "/proc/mounts", mounts).Replace(bootstrapInstallScript)
	mine := strings.ReplaceAll(real, "= 0:755", fmt.Sprintf("= %d:755", os.Getuid()))
	body := "#!/bin/sh\necho \x00\xff end\n"
	sha := model.BootFile{Content: []byte(body)}.SHA256()
	dst := filepath.Join(boot, sha, "bootstrap.sh")
	install := func(script, sha, in string) error {
		cmd := exec.Command(sh, "-c", script, "sh", sha)
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	installed := func() {
		t.Helper()
		if err := install(mine, sha, body); err != nil {
			t.Fatal(err)
		}
		st, err := os.Lstat(dst)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o555 {
			t.Fatalf("installed %v %v", st, err)
		}
		if data, _ := os.ReadFile(dst); string(data) != body {
			t.Fatalf("installed content %q", data)
		}
	}
	refused := func(what, script, sha, in, want string) {
		t.Helper()
		if err := install(script, sha, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %v, want %q", what, err, want)
		}
	}

	write(mounts, "overlay / overlay rw 0 0\n", 0o644)
	mkdir := func(path string) { // whatever the umask is
		t.Helper()
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mkdir(boot)
	refused("no tmpfs", mine, sha, body, "not mounted")
	write(mounts, "tmpfs "+boot+" tmpfs rw 0 0\n", 0o644)
	installed()

	// An existing copy is never trusted, and other contents go.
	if err := os.Chmod(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	write(dst, "#!/bin/sh\nevil\n", 0o555)
	old := filepath.Join(boot, "old")
	mkdir(old)
	installed()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("an older copy is still there: %v", err)
	}

	refused("other hash", mine, strings.Repeat("0", 64), body, "approved hash")
	refused("other content", mine, sha, body+"more", "approved hash")
	if os.Getuid() != 0 {
		refused("folder root does not own", real, sha, body, "root's own")
	}
	// A symlink to a folder that would pass.
	if err := os.RemoveAll(filepath.Dir(dst)); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other")
	mkdir(other)
	if err := os.Symlink(other, filepath.Dir(dst)); err != nil {
		t.Fatal(err)
	}
	refused("symlink", mine, sha, body, "root's own")
	if err := os.Remove(filepath.Dir(dst)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(boot, 0o777); err != nil {
		t.Fatal(err)
	}
	refused("folder others can write", mine, sha, body, "root's own")
}

// TestApprovedBootstrapCmdRuns runs the launcher: shebang and exit code.
func TestApprovedBootstrapCmdRuns(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bootstrap.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho ran $0\nexit 5\n"), 0o555); err != nil {
		t.Fatal(err)
	}
	cmd := approvedBootstrapCmd(time.Minute, p)
	out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 5 || string(out) != "ran "+p+"\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}
