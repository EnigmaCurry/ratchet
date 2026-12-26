package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// cryptTestImage is capsTestImage (gocryptfs, gocryptfs-xray, fuse3, tini,
// the 1000:1000 user) plus this tree's cryptmount at cryptmountPath, built on
// the host. Tagged by the source's hash, so a changed helper is rebuilt.
func cryptTestImage(t *testing.T) string {
	t.Helper()
	base := capsTestImage(t)
	src, err := os.ReadFile(filepath.Join("cryptmount", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(src)
	img := "localhost/ratchet-crypttest:" + hex.EncodeToString(sum[:6])
	if exec.Command("podman", "image", "inspect", img).Run() == nil {
		return img
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, "cryptmount"), "./cryptmount")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cryptmount: %v: %s", err, out)
	}
	containerfile := "FROM " + base + "\nCOPY cryptmount " + cryptmountPath + "\n"
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(containerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "build", "-q", "-t", img, dir).CombinedOutput(); err != nil {
		t.Skipf("cannot build crypt test image (%v): %s", err, lastLines(out, 5))
	}
	return img
}

// TestEncryptedPodCryptHelperOnPodmanReal (backlog #103) boots an encrypted
// Pod on a real rootless Podman service and checks the whole helper design:
//
//   - a volume made by the old in-Pod, root-run gocryptfs (root-owned
//     ciphertext) opens, with its data;
//   - the Pod container has the unencrypted profile: no capabilities for uid
//     1000, root's bounding set CHOWN+DAC_OVERRIDE only, no-new-privileges,
//     no CapAdd, no /dev/fuse, no ciphertext anywhere in it;
//   - the bot reads and writes the plaintext as 1000:1000;
//   - Podman refuses to remove the Pod before its helper (so the order
//     matters), and the manager's teardowns take both;
//   - the bot killing gocryptfs stops the helper, and the monitor reboots
//     the Pod with its data;
//   - unmounting (what Lock does first) cuts a process inside /workspace off
//     at once, and Lock removes both containers and keeps the volume;
//   - a wrong key is refused without a hang and leaves nothing running.
func TestEncryptedPodCryptHelperOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	img := cryptTestImage(t)
	sock := startTestPodmanService(t)

	slug := "bl103-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{
		ID: "pod-" + slug, Slug: slug, Encrypted: true,
		EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline},
	}
	cname, hname, vol := PodContainerName(pod), PodCryptHelperName(pod), PodVolumeName(pod)
	podman := func(args ...string) (string, error) {
		out, err := exec.Command("podman", append([]string{"--url", "unix://" + sock}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	var m *SandboxManager
	t.Cleanup(func() {
		_, _ = podman("rm", "-f", "-t", "0", hname)
		_, _ = podman("rm", "-f", "-t", "0", cname)
		_, _ = podman("rm", "-f", "-t", "0", PodFirewallContainerName(pod))
		_, _ = podman("network", "rm", "-f", PodNetworkName(pod))
		_, _ = podman("volume", "rm", "-f", vol)
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})
	exists := func(name string) bool {
		out, _ := podman("ps", "-a", "--filter", "name=^"+name+"$", "--format", "{{.Names}}")
		return out == name
	}
	// exec as the bot (the image's 1000:1000) or root, stdout and stderr
	// of the program only.
	podExec := func(user string, args ...string) string {
		t.Helper()
		a := []string{"--url", "unix://" + sock, "exec"}
		if user != "" {
			a = append(a, "--user", user)
		}
		a = append(a, cname, "sh", "-c", `"$@" 2>&1`, "sh")
		out, _ := exec.Command("podman", append(a, args...)...).Output()
		return strings.TrimSpace(string(out))
	}
	status := func(user, field string) string {
		for _, line := range strings.Split(podExec(user, "cat", "/proc/self/status"), "\n") {
			if v, ok := strings.CutPrefix(line, field+":"); ok {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}

	dek := bytes.Repeat([]byte{0x5a}, 32)
	hexKey := hex.EncodeToString(dek)

	// 1. The Pod's volume as the old code left it: gocryptfs -init and the
	// files written by a root-run gocryptfs (ciphertext owned by root).
	if out, err := podman("volume", "create", vol); err != nil {
		t.Fatalf("volume create: %v: %s", err, out)
	}
	seed := fmt.Sprintf(`set -e
printf '%%s\n' %s | gocryptfs -init -q -scryptn 10 /c
mkdir -p /p
printf '%%s\n' %s | gocryptfs -q -allow_other /c /p
echo old-root-data > /p/old.txt
mkdir /p/olddir && echo nested > /p/olddir/f
umount /p
stat -c %%u:%%g /c/gocryptfs.conf`, hexKey, hexKey)
	out, err := podman("run", "--rm", "--user", "0:0", "--device", "/dev/fuse", "--cap-add", "SYS_ADMIN",
		"--security-opt", "label=disable", "-v", vol+":/c", "--entrypoint", "/bin/sh", img, "-c", seed)
	if err != nil {
		t.Skipf("cannot seed an old-layout gocryptfs volume here (%v): %s", err, out)
	}
	if !strings.HasSuffix(out, "0:0") {
		t.Fatalf("seeded ciphertext not root-owned: %s", out)
	}

	mgr, err := NewManager(config.Config{
		DockerHost:   "unix://" + sock,
		SandboxImage: strings.TrimPrefix(img, "localhost/"),
	})
	if err != nil {
		t.Fatal(err)
	}
	m = mgr
	if !mgr.RuntimeInfo(context.Background()).IsPodman() {
		t.Fatalf("service not identified as Podman: %+v", mgr.RuntimeInfo(context.Background()))
	}
	mgr.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: dek}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// 2. Boot.
	start := time.Now()
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	t.Logf("encrypted boot took %s", time.Since(start).Round(time.Millisecond))
	if !exists(cname) || !exists(hname) {
		t.Fatalf("Pod %v, helper %v", exists(cname), exists(hname))
	}

	// 3. The old data opens; the bot reads and writes as 1000:1000.
	if got := podExec("", "cat", "/workspace/old.txt", "/workspace/olddir/f"); got != "old-root-data\nnested" {
		t.Fatalf("old volume data: %q", got)
	}
	if got := podExec("", "sh", "-c", "echo hello > /workspace/hello.txt && mkdir -p /workspace/d && cat /workspace/hello.txt && stat -c %u:%g /workspace/hello.txt /workspace/d"); got != "hello\n1000:1000\n1000:1000" {
		t.Fatalf("bot write: %q", got)
	}
	// Concurrent creates (uv, pip, cargo) must not fail with EPERM.
	if got := podExec("", "sh", "-c", `mkdir /workspace/par && i=0; while [ $i -lt 200 ]; do (mkdir /workspace/par/d$i && echo x > /workspace/par/d$i/f) & i=$((i+1)); done; wait; ls /workspace/par | wc -l`); got != "200" {
		t.Fatalf("concurrent creates: %q", got)
	}
	if got := podExec("", "awk", `$2=="/workspace"{print $3}`, "/proc/self/mounts"); !strings.Contains(got, "fuse.gocryptfs") {
		t.Fatalf("/workspace mounts: %q", got)
	}

	// 4. The Pod's profile is the unencrypted one.
	if got := status("", "CapEff"); got != "0000000000000000" {
		t.Errorf("uid 1000 CapEff = %s, want none", got)
	}
	if got := status("", "CapPrm"); got != "0000000000000000" {
		t.Errorf("uid 1000 CapPrm = %s, want none", got)
	}
	if got := status("", "CapAmb"); got != "0000000000000000" {
		t.Errorf("uid 1000 CapAmb = %s, want none", got)
	}
	if got := status("", "NoNewPrivs"); got != "1" {
		t.Errorf("NoNewPrivs = %q, want 1", got)
	}
	if got := status("0:0", "CapBnd"); got != "0000000000000003" {
		t.Errorf("root CapBnd = %s, want 0000000000000003 (CHOWN, DAC_OVERRIDE)", got)
	}
	if got := podExec("", "sh", "-c", "test -e /dev/fuse && echo present || echo absent"); got != "absent" {
		t.Errorf("/dev/fuse in the Pod: %s", got)
	}
	if got := podExec("0:0", "sh", "-c", "find / -xdev -name gocryptfs.conf 2>/dev/null; awk '$3 !~ /^(fuse.gocryptfs|tmpfs|proc|sysfs|devpts|devtmpfs|mqueue|cgroup2?|overlay|shm)$/' /proc/self/mounts"); got != "" {
		t.Errorf("ciphertext reachable in the Pod: %q", got)
	}
	if got, _ := podman("inspect", "--format", "{{.HostConfig.CapAdd}} {{len .HostConfig.Devices}} {{.HostConfig.Privileged}}", cname); got != "[] 0 false" {
		t.Errorf("Pod HostConfig CapAdd/Devices/Privileged = %s", got)
	}
	podID, _ := podman("inspect", "--format", "{{.Id}}", cname)
	if got, _ := podman("inspect", "--format", "{{.HostConfig.PidMode}} {{.HostConfig.NetworkMode}} {{.HostConfig.ReadonlyRootfs}}", hname); got != "container:"+podID+" none true" {
		t.Errorf("helper PidMode/NetworkMode/ReadonlyRootfs = %s", got)
	}
	// The helper's ciphertext holds none of the plaintext names or data.
	if got, _ := podman("exec", hname, "/bin/sh", "-c", "ls /cipher | grep -c -e hello -e old; grep -rl -e old-root-data -e hello /cipher | wc -l"); got != "0\n0" {
		t.Errorf("plaintext in the ciphertext: %q", got)
	}
	// gocryptfs runs as uid 1000 with real uid 1001: the bot sees the
	// process but cannot read its environment or memory.
	gpid := podExec("", "sh", "-c", `for p in /proc/[0-9]*; do [ "$(cat $p/comm 2>/dev/null)" = gocryptfs ] && echo ${p#/proc/}; done`)
	if gpid == "" || strings.Contains(gpid, "\n") {
		t.Fatalf("gocryptfs pids seen by the bot: %q", gpid)
	}
	if got := podExec("", "sh", "-c", "grep ^Uid: /proc/"+gpid+"/status; cat /proc/"+gpid+"/environ >/dev/null 2>&1 && echo environ-readable || echo environ-denied"); got != "Uid:\t1001\t1000\t1000\t1000\nenviron-denied" {
		t.Errorf("gocryptfs credentials as seen by the bot: %q", got)
	}

	// 5. Podman will not remove the Pod before its helper.
	if out, err := podman("rm", "-f", "-t", "0", cname); err == nil {
		t.Fatalf("Podman removed the Pod while its helper joined its PID namespace: %s", out)
	}
	if !exists(cname) {
		t.Fatal("refused removal took the Pod anyway")
	}

	// 6. The bot kills gocryptfs: the mount dies, the helper exits, and the
	// monitor reboots the Pod, whose data survives.
	podExec("", "kill", "-9", gpid)
	if got := podExec("", "ls", "/workspace"); !strings.Contains(got, "not connected") {
		t.Errorf("ls after gocryptfs died: %q, want ENOTCONN", got)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if st, _ := podman("inspect", "--format", "{{.State.Running}}", hname); st == "false" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper still running 20s after gocryptfs died")
		}
		time.Sleep(200 * time.Millisecond)
	}
	mgr.monitorPass(ctx)
	if exists(cname) || exists(hname) {
		t.Fatalf("after the helper stopped: Pod %v, helper %v; want both removed", exists(cname), exists(hname))
	}
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("reboot: %v", err)
	}
	if got := podExec("", "cat", "/workspace/hello.txt", "/workspace/old.txt"); got != "hello\nold-root-data" {
		t.Fatalf("data after reboot: %q", got)
	}

	// 7. Unmounting (Lock's first step) cuts off a process already inside
	// /workspace at once, and leaves the read-only placeholder.
	if out, err := podman("exec", "-d", cname, "sh", "-c", "cd /workspace && exec sleep 600"); err != nil {
		t.Fatalf("holder: %v: %s", err, out)
	}
	holder := ""
	for i := 0; i < 50 && holder == ""; i++ {
		holder = podExec("", "sh", "-c", `for p in /proc/[0-9]*; do [ "$(cat $p/comm 2>/dev/null)" = sleep ] && [ "$(readlink $p/cwd)" = /workspace ] && echo ${p#/proc/}; done`)
		time.Sleep(100 * time.Millisecond)
	}
	if holder == "" || podExec("", "cat", "/proc/"+holder+"/cwd/hello.txt") != "hello" {
		t.Fatalf("holder process %q cannot read the workspace before unmount", holder)
	}
	mgr.stopCryptHelperLocked(ctx, pod, true)
	if got := podExec("", "cat", "/proc/"+holder+"/cwd/hello.txt"); got == "hello" {
		t.Errorf("holder still reads the plaintext after unmount")
	}
	if got := podExec("", "sh", "-c", "awk '$2==\"/workspace\"{print $3}' /proc/self/mounts; ls -A /workspace; touch /workspace/x 2>/dev/null && echo writable"); got != "tmpfs" {
		t.Errorf("/workspace after unmount: %q, want only the empty read-only tmpfs", got)
	}

	// 8. Lock (the server wipes the DEK, then ResetPodVM) while a stuck
	// operation holds the Pod's lock (review S1): the plaintext goes at
	// once, not when the holder gives up; then both containers go and the
	// volume stays. The holder used to be a ReadFile of a FIFO the bot
	// planted; reads are bounded now (backlog #112), so the holder is a
	// real exec that never ends (sleep 1000) run under ps.lock: Lock must
	// cancel its ctx, which closes the exec's connection.
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot before Lock: %v", err)
	}
	if got := podExec("", "cat", "/workspace/hello.txt"); got != "hello" {
		t.Fatalf("before Lock: %q", got)
	}
	rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
	defer rcancel()
	readDone := make(chan struct{})
	holding := make(chan struct{})
	go func() {
		defer close(readDone)
		ps := mgr.getPodState(podKey(pod))
		hctx, unlock := ps.lock(rctx)
		defer unlock()
		cid := ps.containerID
		close(holding)
		_, _, _, _ = mgr.execInContainer(hctx, cid, ExecConfig{AttachStdout: true, AttachStderr: true, Cmd: []string{"sleep", "1000"}}, false)
	}()
	<-holding
	time.Sleep(time.Second) // the exec is running, ps.mu held
	select {
	case <-readDone:
		t.Fatal("the sleep 1000 exec returned at once; the hold is not reproduced")
	default:
	}
	mgr.SetKeyring(&fakeKeyring{deks: map[string][]byte{}})
	lockStart := time.Now()
	lockDone := make(chan error, 1)
	go func() { lockDone <- mgr.ResetPodVM(ctx, pod) }()
	var gone time.Duration
	for {
		if got := podExec("", "cat", "/workspace/hello.txt"); got != "hello" {
			gone = time.Since(lockStart)
			break
		}
		if time.Since(lockStart) > 15*time.Second {
			t.Fatal("bot still reads the plaintext 15s into a Lock held up by a stuck holder")
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("plaintext gone %s into the Lock", gone.Round(time.Millisecond))
	if gone > 3*time.Second {
		t.Errorf("plaintext gone only %s into the Lock", gone)
	}
	// The Lock itself must not wait for the stuck holder's own ctx (20s
	// here): it cancels the Pod's in-flight ps.mu holders (backlog #109).
	select {
	case err := <-lockDone:
		if err != nil {
			t.Fatalf("ResetPodVM: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Lock still waiting %s in, for the stuck holder's ctx", time.Since(lockStart).Round(time.Millisecond))
	}
	t.Logf("Lock finished in %s", time.Since(lockStart).Round(time.Millisecond))
	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the stuck holder still running after the Lock")
	}
	rcancel()
	if exists(cname) || exists(hname) {
		t.Fatalf("after Lock: Pod %v, helper %v", exists(cname), exists(hname))
	}
	if _, err := podman("volume", "inspect", vol); err != nil {
		t.Fatal("Lock removed the volume")
	}

	// 9. A wrong key: refused promptly, nothing left running, data intact.
	mgr.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0x11}, 32)}})
	wctx, wcancel := context.WithTimeout(ctx, 90*time.Second)
	err = mgr.EnsurePodResources(wctx, pod)
	wcancel()
	if err == nil {
		t.Fatal("EnsurePodResources with a wrong key succeeded")
	}
	t.Logf("wrong key: %v", err)
	if exists(cname) || exists(hname) {
		t.Fatalf("after a wrong key: Pod %v, helper %v", exists(cname), exists(hname))
	}
	mgr.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: dek}})
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot with the right key after a wrong one: %v", err)
	}
	if got := podExec("", "cat", "/workspace/hello.txt"); got != "hello" {
		t.Fatalf("data after a wrong key: %q", got)
	}

	// 10. Removing the Pod's resources takes the helper first and then the
	// rest, the volume included.
	if err := mgr.RemovePodResources(ctx, pod, true); err != nil {
		t.Fatalf("RemovePodResources: %v", err)
	}
	if exists(cname) || exists(hname) {
		t.Fatalf("after RemovePodResources: Pod %v, helper %v", exists(cname), exists(hname))
	}
	if _, err := podman("volume", "inspect", vol); err == nil {
		t.Error("volume left after RemovePodResources(removeVolume)")
	}
}
