package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// preloadProbeC is a shared library with no libc (raw syscalls, so it loads
// in any image) whose constructor creates /workspace/preload-ran-as-root or
// /workspace/preload-ran-as-user, by its real uid.
const preloadProbeC = `
#if defined(__aarch64__)
#define SYS_GETUID 174
#define SYS_OPENAT 56
#define SYS_CLOSE 57
static long sc4(long n, long a, long b, long c, long d) {
	register long x0 asm("x0") = a; register long x1 asm("x1") = b;
	register long x2 asm("x2") = c; register long x3 asm("x3") = d;
	register long x8 asm("x8") = n;
	asm volatile("svc #0" : "+r"(x0) : "r"(x1), "r"(x2), "r"(x3), "r"(x8) : "memory");
	return x0;
}
#elif defined(__x86_64__)
#define SYS_GETUID 102
#define SYS_OPENAT 257
#define SYS_CLOSE 3
static long sc4(long n, long a, long b, long c, long d) {
	long ret;
	register long r10 asm("r10") = d;
	asm volatile("syscall" : "=a"(ret) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10) : "rcx", "r11", "memory");
	return ret;
}
#else
#error unsupported architecture
#endif
__attribute__((constructor)) static void probe(void) {
	static const char r[] = "/workspace/preload-ran-as-root";
	static const char u[] = "/workspace/preload-ran-as-user";
	long uid = sc4(SYS_GETUID, 0, 0, 0, 0);
	long fd = sc4(SYS_OPENAT, -100, (long)(uid == 0 ? r : u), 0101, 0644);
	if (fd >= 0) sc4(SYS_CLOSE, fd, 0, 0, 0);
}
`

func buildPreloadProbe(t *testing.T) string {
	t.Helper()
	if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" {
		t.Skipf("preload probe not written for %s", runtime.GOARCH)
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("needs a C compiler (cc)")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "probe.c")
	so := filepath.Join(dir, "probe.so")
	if err := os.WriteFile(src, []byte(preloadProbeC), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, "-shared", "-fPIC", "-nostdlib", "-O2", "-o", so, src).CombinedOutput(); err != nil {
		t.Skipf("cannot build the preload probe: %v: %s", err, out)
	}
	return so
}

// A Pod owner who plants a library in their workspace and names it in the
// Pod's LD_PRELOAD (stored before env names were validated) must not get it
// run as root by Ratchet's boot (Stage A), and a container whose environment
// carries LD_PRELOAD anyway (the image's ENV, an old container) must not pass
// it to a root exec made by rootShellExec.
func TestPodEnvPreloadNeverRunsAsRootPodmanReal(t *testing.T) {
	tb := newTmuxBox(t)
	if tb.rt != "podman" {
		t.Skip("needs podman")
	}
	so := buildPreloadProbe(t)
	sock := startTestPodmanService(t)
	slug := "preload-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}}
	seed := "ratchet-preload-seed-" + slug
	raw := "ratchet-preload-raw-" + slug
	var m *SandboxManager
	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodContainerName(pod), seed, raw).Run()
		_ = exec.Command("podman", "network", "rm", "-f", PodNetworkName(pod)).Run()
		_ = exec.Command("podman", "volume", "rm", "-f", PodVolumeName(pod)).Run()
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})
	vol := PodVolumeName(pod)
	if out, err := exec.Command("podman", "volume", "create", vol).CombinedOutput(); err != nil {
		t.Fatalf("volume create: %v %s", err, out)
	}
	if out, err := exec.Command("podman", "run", "-d", "--name", seed, "-v", vol+":/workspace", tmuxTestImage, "sleep", "infinity").CombinedOutput(); err != nil {
		t.Fatalf("seed: %v %s", err, out)
	}
	if out, err := exec.Command("podman", "cp", so, seed+":/workspace/x.so").CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	_ = exec.Command("podman", "rm", "-f", "-t", "0", seed).Run()

	// Layer 1 and 2 together: a stored Pod with LD_PRELOAD boots through Stage A.
	pod.Env = map[string]string{"LD_PRELOAD": "/workspace/x.so", "GOOD_VAR": "ok"}
	cfg := config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(tmuxTestImage, "localhost/")}
	var err error
	m, err = NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	ctr := PodContainerName(pod)
	ls := func(c string) string {
		out, _ := exec.Command("podman", "exec", c, "ls", "/workspace").CombinedOutput()
		return string(out)
	}
	if got := ls(ctr); strings.Contains(got, "preload-ran-as-root") {
		t.Fatalf("ESCALATION: the Pod's LD_PRELOAD ran as root during boot: %q", got)
	}
	envOut, _ := exec.Command("podman", "inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", ctr).CombinedOutput()
	if strings.Contains(string(envOut), "LD_PRELOAD") {
		t.Errorf("container env carries LD_PRELOAD: %s", envOut)
	}
	if !strings.Contains(string(envOut), "GOOD_VAR=ok") {
		t.Errorf("container env lost GOOD_VAR: %s", envOut)
	}

	// Layer 2 alone: a container whose own environment has LD_PRELOAD. The
	// library it names is planted only after the container's own (root)
	// sleep has started, so only later execs could load it.
	if out, err := exec.Command("podman", "run", "-d", "--name", raw, "-e", "LD_PRELOAD=/workspace/late.so",
		"-e", "LD_LIBRARY_PATH=/workspace", "-v", vol+":/workspace", tmuxTestImage, "sleep", "infinity").CombinedOutput(); err != nil {
		t.Fatalf("raw container: %v %s", err, out)
	}
	if out, err := exec.Command("podman", "cp", so, raw+":/workspace/late.so").CombinedOutput(); err != nil {
		t.Fatalf("cp late.so: %v %s", err, out)
	}
	if got := ls(ctr); strings.Contains(got, "preload-ran-as-root") {
		t.Fatalf("setup: the probe already ran as root: %q", got)
	}
	ec := rootShellExec(`id -u > /tmp/root-exec-uid; test -z "$LD_PRELOAD" && test -z "$LD_LIBRARY_PATH" && test "$PATH" = /usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`)
	ec.AttachStdout, ec.AttachStderr = true, true
	so2, se2, code, err := m.execInContainer(ctx, raw, ec, false)
	if err != nil || code != 0 {
		t.Fatalf("root exec in a container with LD_PRELOAD: code=%d err=%v %s%s", code, err, so2, se2)
	}
	if got := ls(ctr); strings.Contains(got, "preload-ran-as-root") {
		t.Fatalf("ESCALATION: the container's LD_PRELOAD reached a rootShellExec exec: %q", got)
	}
	// (Read with LD_PRELOAD cleared: a plain exec in raw would load it.)
	if uid, _ := exec.Command("podman", "exec", "-e", "LD_PRELOAD=", raw, "cat", "/tmp/root-exec-uid").Output(); strings.TrimSpace(string(uid)) != "0" {
		t.Fatalf("root exec ran as uid %q", uid)
	}
	if got := ls(ctr); strings.Contains(got, "preload-ran-as-root") {
		t.Fatalf("setup: reading the uid ran the probe as root: %q", got)
	}

	// Controls: the probe does load (so the checks above are not vacuous),
	// as the tenant and as root in a plain exec.
	_ = exec.Command("podman", "exec", "-u", "1000:1000", "-e", "LD_PRELOAD=/workspace/x.so", ctr, "true").Run()
	if got := ls(ctr); !strings.Contains(got, "preload-ran-as-user") {
		t.Fatalf("control: the probe did not load as the tenant: %q", got)
	}
	_ = exec.Command("podman", "exec", "-u", "0", raw, "true").Run()
	if got := ls(ctr); !strings.Contains(got, "preload-ran-as-root") {
		t.Fatalf("control: the probe did not load in a plain root exec of the LD_PRELOAD container: %q", got)
	}
}
