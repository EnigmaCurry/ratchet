package sandbox

import (
	"bytes"
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestRootShellExecShape(t *testing.T) {
	ec := rootShellExec("echo hi")
	if ec.User != sandboxRootUserSpec || ec.WorkingDir != "/" {
		t.Fatalf("user/workdir = %q/%q", ec.User, ec.WorkingDir)
	}
	// The exact command line, spelled out (no shared constants): env -i
	// clears the environment, the PATH is fixed, the shell is absolute, and
	// the script runs behind the sentinel's EXIT trap.
	if !regexp.MustCompile(`^ratchet-root-exec-ok-[0-9a-f]{24}$`).MatchString(ec.rootSentinel) {
		t.Fatalf("sentinel = %q", ec.rootSentinel)
	}
	want := []string{
		"/usr/bin/env", "-i",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root",
		"/bin/sh", "-c",
		`trap 'st=$?; if [ "$st" -eq 0 ]; then printf "%s\n" ` + ec.rootSentinel + `; fi' EXIT` + "\necho hi",
	}
	if !slices.Equal(ec.Cmd, want) {
		t.Fatalf("cmd = %q, want %q", ec.Cmd, want)
	}
	if rootShellExec("echo hi").rootSentinel == ec.rootSentinel {
		t.Fatal("two root execs share a sentinel")
	}
	if rootExecPath != "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" {
		t.Fatalf("root PATH = %q", rootExecPath)
	}
	for _, e := range []string{rootExecPath, "LD_PRELOAD=", "LD_LIBRARY_PATH=", "LD_AUDIT=", "GCONV_PATH=", "GLIBC_TUNABLES=", "BASH_ENV=", "ENV=", "SHELLOPTS="} {
		if !containsEnv(ec.Env, e) {
			t.Errorf("root exec Env lacks %q: %q", e, ec.Env)
		}
	}
	// The Env is a copy: a caller appending to it cannot change the next one.
	ec.Env[0] = "PATH=/tmp"
	if rootShellExec("x").Env[0] != rootExecPath {
		t.Fatal("rootShellExec shares its Env slice")
	}
	args := rootShellExec(`echo "$1"`, "a b")
	if got := args.Cmd[len(args.Cmd)-2:]; !slices.Equal(got, []string{"sh", "a b"}) {
		t.Fatalf("args tail = %q", got)
	}
}

// assertRootExecsHardened fails unless every root exec the fake saw went
// through rootShellExec, with its Env unchanged.
func assertRootExecsHardened(t *testing.T, f *fakeDocker) int {
	t.Helper()
	n := 0
	for _, ex := range snapshotExecs(f) {
		if ex.User != sandboxRootUserSpec {
			continue
		}
		n++
		if rootExecScript(ex) == "" {
			t.Errorf("root exec not made by rootShellExec: %q", ex.Cmd)
		}
		if !slices.Equal(ex.Env, rootExecEnv) {
			t.Errorf("root exec Env = %q, want %q", ex.Env, rootExecEnv)
		}
		if ex.WorkingDir != "/" {
			t.Errorf("root exec WorkingDir = %q", ex.WorkingDir)
		}
	}
	return n
}

func TestRootExecsIgnorePodEnv(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("preload")
	// A Pod stored before env names were validated.
	pod.Env = map[string]string{"LD_PRELOAD": "/workspace/x.so", "GOOD_VAR": "ok"}
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-preload"]
	f.mu.Unlock()
	if c == nil {
		t.Fatal("container not created")
	}
	// Stage A and the firewall's nft load.
	if n := assertRootExecsHardened(t, f); n < 2 {
		t.Errorf("saw %d root execs, want Stage A and the nft load", n)
	}
}

func TestEncryptedMountRootExecHardened(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{"pod-encpre": bytes.Repeat([]byte{0xcd}, 32)}})
	pod := testPod("encpre")
	pod.Encrypted = true
	pod.Env = map[string]string{"LD_PRELOAD": "/var/lib/ratchet-cipher/x.so"}
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	// The mount runs in the crypt helper (backlog #103), as a rootShellExec
	// of cryptmount with the key on stdin.
	sawMount := false
	for _, ex := range snapshotExecs(f) {
		if strings.Contains(rootExecScript(ex), cryptmountScript) && slices.Contains(ex.Cmd, "mount") {
			sawMount = true
			if !ex.AttachStdin {
				t.Error("gocryptfs mount exec must attach stdin for the key")
			}
			for _, a := range ex.Cmd {
				if strings.Contains(a, strings.Repeat("cd", 32)) {
					t.Error("key on the mount exec's command line")
				}
			}
		}
	}
	if !sawMount {
		t.Fatal("gocryptfs mount did not run through rootShellExec")
	}
	assertRootExecsHardened(t, f)
}

func TestCheckRootExec(t *testing.T) {
	ec := rootShellExec("true")
	if err := checkRootExec(ec, []byte("some output\n"+ec.rootSentinel+"\n"), "step"); err != nil {
		t.Fatalf("sentinel present: %v", err)
	}
	if err := checkRootExec(ec, []byte(ec.rootSentinel+"\r\n"), "step"); err != nil {
		t.Fatalf("sentinel with CRLF: %v", err)
	}
	for _, out := range []string{"", "\tlinux-vdso.so.1 (0x0000)\n", rootShellExec("true").rootSentinel + "\n", "x" + ec.rootSentinel + "\n"} {
		if err := checkRootExec(ec, []byte(out), "step"); err == nil || !strings.Contains(err.Error(), "step did not complete") {
			t.Errorf("stdout %q passed: %v", out, err)
		}
	}
	if err := checkRootExec(ExecConfig{}, []byte("x"), "step"); err == nil {
		t.Error("an exec not made by rootShellExec passed")
	}
}

// LD_TRACE_LOADED_OBJECTS in an image's ENV makes the root shell exit 0
// without running its script; every root step then fails rather than being
// skipped silently.
func TestRootExecSkippedScriptFailsBoot(t *testing.T) {
	for _, mode := range []string{model.EgressModeOffline, model.EgressModeStandard} {
		m, f := newTestManager(t, "", nil)
		f.mu.Lock()
		f.rootExecSkip = true
		f.mu.Unlock()
		pod := testPod("skip-" + mode)
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: mode}
		err := m.EnsurePodResources(context.Background(), pod)
		want := "workspace ownership fixup did not complete"
		if mode == model.EgressModeStandard {
			want = "nftables load did not complete"
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: EnsurePodResources err = %v, want %q", mode, err, want)
		}
	}

	m, f := newTestManager(t, "", nil)
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{"pod-skipenc": bytes.Repeat([]byte{0xcd}, 32)}})
	pod := testPod("skipenc")
	pod.Encrypted = true
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	f.mu.Lock()
	f.rootExecSkip = true
	f.mu.Unlock()
	if err := m.EnsurePodResources(context.Background(), pod); err == nil || !strings.Contains(err.Error(), "gocryptfs mount did not complete") {
		t.Fatalf("encrypted: EnsurePodResources err = %v", err)
	}
	if c := f.getContainer(PodContainerName(pod)); c != nil {
		t.Fatalf("encrypted Pod container left running after a skipped mount: %+v", c)
	}
}

// A mount step that exits 0 (sentinel and all) without mounting fails the
// boot: an encrypted Pod never runs on a plaintext /workspace.
func TestEncryptedMountVerifiedAfterMountStep(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{"pod-nomount": bytes.Repeat([]byte{0xcd}, 32)}})
	pod := testPod("nomount")
	pod.Encrypted = true
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	f.mu.Lock()
	f.gocryptfsNoMount = true
	f.mu.Unlock()
	err := m.EnsurePodResources(context.Background(), pod)
	if err == nil || !strings.Contains(err.Error(), "is not a gocryptfs mount") {
		t.Fatalf("EnsurePodResources err = %v", err)
	}
	if c := f.getContainer(PodContainerName(pod)); c != nil {
		t.Fatalf("encrypted Pod container left running unmounted: %+v", c)
	}
}

func TestProbeShellExecShape(t *testing.T) {
	ec := probeShellExec("grep -qs x /proc/mounts")
	if ec.User != sandboxUserSpec || ec.WorkingDir != "/" {
		t.Fatalf("user/workdir = %q/%q", ec.User, ec.WorkingDir)
	}
	if !regexp.MustCompile(`^ratchet-root-exec-ok-[0-9a-f]{24}$`).MatchString(ec.rootSentinel) {
		t.Fatalf("token = %q", ec.rootSentinel)
	}
	want := []string{"/usr/bin/env", "-i", "PATH=/usr/bin:/bin", "/bin/sh", "-c",
		"{ grep -qs x /proc/mounts; } && printf '%s\\n' " + ec.rootSentinel}
	if !slices.Equal(ec.Cmd, want) {
		t.Fatalf("cmd = %q, want %q", ec.Cmd, want)
	}
	if !slices.Equal(ec.Env, rootExecEnv) {
		t.Fatalf("env = %q", ec.Env)
	}
	if probeShellExec("true").rootSentinel == ec.rootSentinel {
		t.Fatal("two probes share a token")
	}
	if !probeSucceeded(ec, []byte(ec.rootSentinel+"\n")) {
		t.Fatal("token line not accepted")
	}
	for _, out := range []string{"", "\tlinux-vdso.so.1\n", probeShellExec("true").rootSentinel + "\n", ec.rootSentinel + "x\n"} {
		if probeSucceeded(ec, []byte(out)) {
			t.Errorf("stdout %q accepted", out)
		}
	}
	if probeSucceeded(ExecConfig{}, []byte("\n")) {
		t.Error("an exec with no token accepted")
	}
}

// isEncryptedMounted answers from the token, not the exit code: a shell that
// exits 0 without running (LD_TRACE_LOADED_OBJECTS) gets no for an answer,
// and a reused encrypted container is then not trusted.
func TestIsEncryptedMountedNeedsToken(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{"pod-tok": bytes.Repeat([]byte{0xcd}, 32)}})
	pod := testPod("tok")
	pod.Encrypted = true
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	c := f.getContainer(PodContainerName(pod))
	if c == nil || !m.isEncryptedMounted(ctx, c.id) {
		t.Fatal("mounted container not reported mounted")
	}
	for _, ex := range snapshotExecs(f) {
		if len(ex.Cmd) > 0 && ex.Cmd[0] == "sh" && strings.Contains(strings.Join(ex.Cmd, " "), "fuse\\.gocryptfs") {
			t.Errorf("mount check ran a relative sh with the container env: %q", ex.Cmd)
		}
	}
	f.mu.Lock()
	f.rootExecSkip = true
	f.mu.Unlock()
	if m.isEncryptedMounted(ctx, c.id) {
		t.Fatal("a shell that exited 0 without running was taken for a mount")
	}
	// Reuse is refused, and the reboot's mount step fails closed.
	if err := m.EnsurePodResources(ctx, pod); err == nil {
		t.Fatal("encrypted container reused or rebooted without a verified mount")
	}
}
