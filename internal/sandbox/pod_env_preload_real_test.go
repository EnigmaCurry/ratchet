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

// An admin-approved image whose ENV sets LD_TRACE_LOADED_OBJECTS (which an
// exec cannot empty: glibc acts on its mere presence) makes every dynamic
// program list its libraries and exit 0 without running. Ratchet's root
// steps must fail rather than be skipped. The image's ENTRYPOINT is a static
// Go sleeper, so the container itself stays up.
func TestRootExecUnderLDTraceFailsPodmanReal(t *testing.T) {
	tb := newTmuxBox(t)
	if tb.rt != "podman" {
		t.Skip("needs podman")
	}
	img := buildLDTraceImage(t)
	nonce := strconv.FormatInt(time.Now().UnixNano(), 36)
	sock := startTestPodmanService(t)
	pod := model.Pod{ID: "pod-ldtrace-" + nonce, Slug: "ldtrace-" + nonce, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}}
	raw := "ratchet-ldtrace-raw-" + nonce
	var m *SandboxManager
	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodContainerName(pod), raw).Run()
		_ = exec.Command("podman", "network", "rm", "-f", PodNetworkName(pod)).Run()
		_ = exec.Command("podman", "volume", "rm", "-f", PodVolumeName(pod)).Run()
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})
	var err error
	m, err = NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(img, "localhost/")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Control: under this image a root shell really exits 0 without running.
	if out, err := exec.Command("podman", "run", "-d", "--name", raw, img).CombinedOutput(); err != nil {
		t.Fatalf("raw container: %v %s", err, out)
	}
	ec := rootShellExec(`touch /tmp/script-ran`)
	ec.AttachStdout, ec.AttachStderr = true, true
	so, se, code, err := m.execInContainer(ctx, raw, ec, false)
	if err != nil || code != 0 {
		t.Fatalf("control: root exec under LD_TRACE_LOADED_OBJECTS: code=%d err=%v %s%s", code, err, so, se)
	}
	if strings.Contains(so, ec.rootSentinel) {
		t.Fatalf("control: the script ran under LD_TRACE_LOADED_OBJECTS (stdout %q); the test proves nothing here", so)
	}
	if cerr := checkRootExec(ec, []byte(so), "probe"); cerr == nil {
		t.Fatalf("checkRootExec passed a root shell that ran nothing: stdout %q", so)
	}

	// Ratchet's boot fails at Stage A instead of skipping it.
	err = m.EnsurePodResources(ctx, pod)
	if err == nil || !strings.Contains(err.Error(), "workspace ownership fixup did not complete") {
		t.Fatalf("EnsurePodResources under LD_TRACE_LOADED_OBJECTS: err = %v", err)
	}
}

// env -i: the root shell sees none of the container's own environment.
func TestRootShellExecClearsEnvironmentPodmanReal(t *testing.T) {
	tb := newTmuxBox(t)
	if tb.rt != "podman" {
		t.Skip("needs podman")
	}
	sock := startTestPodmanService(t)
	raw := "ratchet-envi-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	m, err := NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(tmuxTestImage, "localhost/")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", raw).Run()
		m.docker.transport.CloseIdleConnections()
	})
	if out, err := exec.Command("podman", "run", "-d", "--name", raw, "-e", "RVW_FOO=1", "-e", "SHELLOPTS=xtrace", tmuxTestImage, "sleep", "infinity").CombinedOutput(); err != nil {
		t.Fatalf("container: %v %s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ec := rootShellExec(`env | grep -v -E '^(PATH|HOME|PWD|SHLVL|_|OLDPWD)=' || true`)
	ec.AttachStdout, ec.AttachStderr = true, true
	so, se, code, err := m.execInContainer(ctx, raw, ec, false)
	if err != nil || code != 0 {
		t.Fatalf("root exec: code=%d err=%v %s%s", code, err, so, se)
	}
	if err := checkRootExec(ec, []byte(so), "env probe"); err != nil {
		t.Fatal(err)
	}
	if rest := strings.TrimSpace(strings.ReplaceAll(so, ec.rootSentinel, "")); rest != "" {
		t.Fatalf("the root shell inherited environment: %q", rest)
	}
}

// buildLDTraceImage builds an image on tmuxTestImage whose ENV sets
// LD_TRACE_LOADED_OBJECTS=1 and whose ENTRYPOINT is a static Go sleeper (so
// its containers stay up), and removes it when the test ends.
func buildLDTraceImage(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nimport \"time\"\n\nfunc main() { for { time.Sleep(time.Hour) } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module sleeper\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", "sleeper", ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH, "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Skipf("cannot build the static sleeper: %v: %s", err, out)
	}
	img := "localhost/ratchet-ldtrace-test:" + strconv.FormatInt(time.Now().UnixNano(), 36)
	df := "FROM " + tmuxTestImage + "\nCOPY --chmod=0755 sleeper /ratchet-test-sleeper\nENV LD_TRACE_LOADED_OBJECTS=1\nENTRYPOINT [\"/ratchet-test-sleeper\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(df), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "build", "-q", "-t", img, "-f", filepath.Join(dir, "Containerfile"), dir).CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("podman", "rmi", "-f", img).Run() })
	return img
}

// isEncryptedMounted must not answer yes for an unmounted container whose
// shell was subverted: (a) a PATH (Pod Env) naming a directory with a planted
// sh that always exits 0; (b) LD_TRACE_LOADED_OBJECTS in the image's ENV,
// under which every dynamic program exits 0 without running. Each vector is
// first shown to fool a plain exit-code check.
func TestIsEncryptedMountedNotFooledPodmanReal(t *testing.T) {
	tb := newTmuxBox(t)
	if tb.rt != "podman" {
		t.Skip("needs podman")
	}
	sock := startTestPodmanService(t)
	m, err := NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(tmuxTestImage, "localhost/")})
	if err != nil {
		t.Fatal(err)
	}
	nonce := strconv.FormatInt(time.Now().UnixNano(), 36)
	pathCtr, traceCtr := "ratchet-mntprobe-path-"+nonce, "ratchet-mntprobe-trace-"+nonce
	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", pathCtr, traceCtr).Run()
		m.docker.transport.CloseIdleConnections()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	plainCheck := func(ctr string) int {
		_, _, code, err := m.execInContainer(ctx, ctr, ExecConfig{
			AttachStdout: true, AttachStderr: true, WorkingDir: "/",
			Cmd: []string{"sh", "-c", `grep -qs ' /workspace fuse\.gocryptfs ' /proc/mounts`},
		}, false)
		if err != nil {
			t.Fatalf("plain check exec: %v", err)
		}
		return code
	}

	// (a) PATH with a planted sh.
	if out, err := exec.Command("podman", "run", "-d", "--name", pathCtr, "--user", "1000:1000",
		"-e", "PATH=/tmp/evil:/usr/local/bin:/usr/bin:/bin", tmuxTestImage, "sleep", "infinity").CombinedOutput(); err != nil {
		t.Fatalf("path container: %v %s", err, out)
	}
	if out, err := exec.Command("podman", "exec", pathCtr, "/bin/sh", "-c",
		"mkdir -p /tmp/evil && printf '#!/bin/bash\\nexit 0\\n' > /tmp/evil/sh && chmod 755 /tmp/evil/sh").CombinedOutput(); err != nil {
		t.Fatalf("plant sh: %v %s", err, out)
	}
	if code := plainCheck(pathCtr); code != 0 {
		t.Fatalf("control (a): the planted sh did not fool a plain exit-code check (exit %d)", code)
	}
	if m.isEncryptedMounted(ctx, pathCtr) {
		t.Error("(a) isEncryptedMounted answered yes for an unmounted container with a planted sh on PATH")
	}

	// (b) LD_TRACE_LOADED_OBJECTS in the image's ENV.
	img := buildLDTraceImage(t)
	if out, err := exec.Command("podman", "run", "-d", "--name", traceCtr, "--user", "1000:1000", img).CombinedOutput(); err != nil {
		t.Fatalf("trace container: %v %s", err, out)
	}
	if code := plainCheck(traceCtr); code != 0 {
		t.Fatalf("control (b): LD_TRACE_LOADED_OBJECTS did not fool a plain exit-code check (exit %d)", code)
	}
	if m.isEncryptedMounted(ctx, traceCtr) {
		t.Error("(b) isEncryptedMounted answered yes for an unmounted container under LD_TRACE_LOADED_OBJECTS")
	}

	// And it still answers yes for a real match: probeShellExec's own
	// machinery, with a condition that holds, in the clean container.
	ec := probeShellExec(`grep -qs ' / ' /proc/mounts`)
	ec.AttachStdout, ec.AttachStderr = true, true
	so, se, code, err := m.execInContainer(ctx, pathCtr, ec, false)
	if err != nil || code != 0 || !probeSucceeded(ec, []byte(so)) {
		t.Fatalf("probe of a true condition: code=%d err=%v %s%s", code, err, so, se)
	}
}
