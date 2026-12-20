package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// capsTestImage is debian:trixie-slim with what a Pod's root setup needs
// (nftables for the sidecar, gocryptfs and fuse3 for encrypted Pods, tini),
// the 1000:1000 sandbox user, and two copies of python3 that a hostile image
// could ship: one with the cap_net_raw file capability, one setuid root.
// Built once and kept like tmuxTestImage.
func capsTestImage(t *testing.T) string {
	t.Helper()
	const img = "localhost/ratchet-capstest:trixie"
	if exec.Command("podman", "image", "inspect", img).Run() == nil {
		return img
	}
	dir := t.TempDir()
	containerfile := `FROM docker.io/library/debian:trixie-slim
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
      nftables python3 gocryptfs fuse3 tini libcap2-bin >/dev/null \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -g 1000 ratchet && useradd -u 1000 -g 1000 -M -d /workspace/home -s /bin/bash ratchet \
 && (grep -qxF user_allow_other /etc/fuse.conf || echo user_allow_other >> /etc/fuse.conf) \
 && py=$(readlink -f /usr/bin/python3) \
 && cp "$py" /usr/local/bin/rawpy-fcap && setcap cap_net_raw+ep /usr/local/bin/rawpy-fcap \
 && cp "$py" /usr/local/bin/rawpy-suid && chmod 4755 /usr/local/bin/rawpy-suid
USER 1000:1000
ENTRYPOINT ["/usr/bin/tini", "--"]
`
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(containerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "build", "-q", "-t", img, dir).CombinedOutput(); err != nil {
		t.Skipf("cannot build caps test image (%v): %s", err, lastLines(out, 5))
	}
	return img
}

// podmanDockerLikeCaps makes the test's Podman service grant Docker's default
// capability set (NET_RAW, MKNOD and AUDIT_WRITE included), so the Pod must
// drop them itself, as it must on Docker.
const podmanDockerLikeCaps = `[containers]
default_capabilities = ["CHOWN", "DAC_OVERRIDE", "FSETID", "FOWNER", "MKNOD", "NET_RAW", "SETGID", "SETUID", "SETFCAP", "SETPCAP", "NET_BIND_SERVICE", "SYS_CHROOT", "KILL", "AUDIT_WRITE"]
`

const rawSocketProbe = `import socket
try:
    socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
    print("AF_PACKET-OPEN")
except OSError as e:
    print("AF_PACKET-DENIED", e)
`

// TestPodHardeningRawSocketDeniedOnPodmanReal boots a real unencrypted Pod in
// standard mode on a Podman service granting Docker's default capabilities,
// NET_RAW included, and checks that neither a cap_net_raw nor a setuid-root
// binary in the Pod image can open an AF_PACKET socket (which would send
// frames past the firewall's nft output hook), that uid 1000 holds no
// capabilities, and that Ratchet's root setup (ownership fixup) and bootstrap
// still work with the capabilities kept. Encrypted Pods are refused on Podman
// (TestEncryptedPodRefusedOnPodmanReal).
func TestPodHardeningRawSocketDeniedOnPodmanReal(t *testing.T) {
	tb := newTmuxBox(t) // skips under -short or without a runtime
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	img := capsTestImage(t)

	// The probe is real: with Docker-like defaults and no hardening, both
	// binaries open AF_PACKET as uid 1000.
	sock := startTestPodmanServiceConf(t, podmanDockerLikeCaps)
	for _, bin := range []string{"rawpy-fcap", "rawpy-suid"} {
		out, _ := exec.Command("podman", "--url", "unix://"+sock, "run", "--rm", img, bin, "-c", rawSocketProbe).CombinedOutput()
		if !strings.Contains(string(out), "AF_PACKET-OPEN") {
			t.Skipf("%s cannot open AF_PACKET even unhardened (the probe proves nothing here): %s", bin, lastLines(out, 3))
		}
	}

	for _, tc := range []struct {
		name string
		mode string
	}{
		{"unencrypted standard", model.EgressModeStandard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug := "bl101-" + strconv.FormatInt(time.Now().UnixNano(), 36)
			pod := model.Pod{
				ID: "pod-" + slug, Slug: slug,
				EgressPolicy: &model.PodEgressPolicy{Mode: tc.mode},
			}
			var m *SandboxManager
			t.Cleanup(func() {
				_ = exec.Command("podman", "rm", "-f", "-t", "0", PodContainerName(pod)).Run()
				_ = exec.Command("podman", "rm", "-f", "-t", "0", PodFirewallContainerName(pod)).Run()
				_ = exec.Command("podman", "network", "rm", "-f", PodNetworkName(pod)).Run()
				_ = exec.Command("podman", "volume", "rm", "-f", PodVolumeName(pod)).Run()
				if m != nil {
					m.docker.transport.CloseIdleConnections()
				}
			})
			mgr, err := NewManager(config.Config{
				DockerHost:   "unix://" + sock,
				SandboxImage: strings.TrimPrefix(img, "localhost/"),
			})
			if err != nil {
				t.Fatal(err)
			}
			m = mgr
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := mgr.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("EnsurePodResources (root setup and bootstrap with the kept capabilities): %v", err)
			}
			cname := PodContainerName(pod)
			podExec := func(user string, args ...string) string {
				t.Helper()
				a := []string{"exec"}
				if user != "" {
					a = append(a, "--user", user)
				}
				a = append(a, cname)
				// stdout and the program's own stderr, without podman's
				// warnings (which go to its stderr too): 2>&1 inside.
				a = append(a, "sh", "-c", `"$@" 2>&1`, "sh")
				out, _ := exec.Command("podman", append(a, args...)...).Output()
				return string(out)
			}
			status := func(user, field string) string {
				for _, line := range strings.Split(podExec(user, "cat", "/proc/self/status"), "\n") {
					if v, ok := strings.CutPrefix(line, field+":"); ok {
						return strings.TrimSpace(v)
					}
				}
				return ""
			}

			for _, bin := range []string{"rawpy-fcap", "rawpy-suid"} {
				// Denied either by socket() or, for a file capability outside
				// the bounding set, by the kernel refusing the exec itself.
				out := podExec("", bin, "-c", rawSocketProbe)
				if strings.Contains(out, "AF_PACKET-OPEN") || !(strings.Contains(out, "AF_PACKET-DENIED") || strings.Contains(out, "Operation not permitted")) {
					t.Errorf("%s in the Pod: %s", bin, out)
				} else {
					t.Logf("%s in the Pod: %s", bin, strings.TrimSpace(out))
				}
			}
			// Root (setup execs, and any setuid binary) draws only from the
			// kept bounding set: never NET_RAW.
			if got := status("0:0", "CapBnd"); got != "0000000000000003" {
				t.Errorf("CapBnd = %s, want 0000000000000003", got)
			}
			if got := status("", "NoNewPrivs"); got != "1" {
				t.Errorf("NoNewPrivs = %q, want 1", got)
			}
			if got := status("", "CapEff"); got != "0000000000000000" {
				t.Errorf("uid 1000 CapEff = %s, want none", got)
			}
			if out := podExec("", "stat", "-c", "%u:%g", "/workspace/.ratchet/uid"); strings.TrimSpace(out) != "1000:1000" {
				t.Errorf("ownership fixup: /workspace/.ratchet/uid owner %q", out)
			}
			if out := podExec("", "sh", "-c", "test -d /workspace/home/.ssh && echo yes"); strings.TrimSpace(out) != "yes" {
				t.Errorf("bootstrap skeleton missing: %s", out)
			}
		})
	}
}

// TestPodHardeningForgedLabelNotReusedOnPodmanReal (review of #101): image
// labels are copied onto a container whose create request does not set the
// key, so a container made before the hardening profile, from an image that
// carries a forged ratchet.hardening label, carries the label too. Ensure
// must still recreate it: the label alone is not proof of the profile.
func TestPodHardeningForgedLabelNotReusedOnPodmanReal(t *testing.T) {
	tb := newTmuxBox(t)
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	base := capsTestImage(t)
	sock := startTestPodmanServiceConf(t, podmanDockerLikeCaps)
	label := podContainerHardening(RuntimeInfo{Kind: "podman"}, false).Label
	forged := "localhost/ratchet-forgedlabel:" + strconv.FormatInt(time.Now().UnixNano(), 36)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM "+base+"\nLABEL "+podHardeningLabel+"=\""+label+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "build", "-q", "-t", forged, dir).CombinedOutput(); err != nil {
		t.Skipf("cannot build forged-label image (%v): %s", err, lastLines(out, 5))
	}
	t.Cleanup(func() { _ = exec.Command("podman", "rmi", "-f", forged).Run() })

	slug := "bl101f-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, SandboxImage: forged, SandboxImageSetBy: "u-admin", EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}}
	var m *SandboxManager
	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "-f", "-t", "0", PodContainerName(pod)).Run()
		_ = exec.Command("podman", "network", "rm", "-f", PodNetworkName(pod)).Run()
		_ = exec.Command("podman", "volume", "rm", "-f", PodVolumeName(pod)).Run()
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})
	mk := func() *SandboxManager {
		mgr, err := NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(base, "localhost/")})
		if err != nil {
			t.Fatal(err)
		}
		m = mgr
		return mgr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := mk().EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	cname := PodContainerName(pod)
	// A container as pre-#101 Ratchet made it: same spec, no caps flags, no label.
	_ = exec.Command("podman", "--url", "unix://"+sock, "rm", "-f", "-t", "0", cname).Run()
	out, err := exec.Command("podman", "--url", "unix://"+sock, "run", "-d", "--name", cname, "--user", "1000:1000",
		"--network", PodNetworkName(pod), "-v", PodVolumeName(pod)+":/workspace", forged, "sleep", "infinity").Output()
	if err != nil {
		t.Fatalf("legacy run: %v %s", err, out)
	}
	legacyID := strings.TrimSpace(string(out))
	lbl, _ := exec.Command("podman", "inspect", "--format", "{{index .Config.Labels \""+podHardeningLabel+"\"}}", cname).Output()
	if strings.TrimSpace(string(lbl)) != label {
		t.Fatalf("legacy container label = %q, want the image's forged %q (the probe proves nothing)", strings.TrimSpace(string(lbl)), label)
	}
	if err := mk().EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	id, _ := exec.Command("podman", "inspect", "--format", "{{.Id}}", cname).Output()
	bnd, _ := exec.Command("podman", "exec", "--user", "0:0", cname, "grep", "CapBnd", "/proc/self/status").Output()
	if strings.TrimSpace(string(id)) == legacyID {
		t.Fatalf("legacy unhardened container with a forged label reused; root %s", strings.TrimSpace(string(bnd)))
	}
	if got := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(bnd)), "CapBnd:")); got != "0000000000000003" {
		t.Errorf("recreated Pod root CapBnd = %s, want 0000000000000003", got)
	}
}

// TestEncryptedPodRefusedOnPodmanReal (backlog #102): Podman's compatible
// API hands CapAdd SYS_ADMIN to the bot's uid 1000 as an ambient capability,
// so an unlocked encrypted Pod is refused on a real Podman service: ensure
// fails with model.ErrEncryptedPodsUnavailable, a container left from before
// (created with SYS_ADMIN) is removed, no container with SYS_ADMIN is
// created, and the Pod's volume and its data are left as they were.
func TestEncryptedPodRefusedOnPodmanReal(t *testing.T) {
	tb := newTmuxBox(t) // skips under -short or without a runtime
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	img := capsTestImage(t)
	sock := startTestPodmanService(t)

	slug := "bl102-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{
		ID: "pod-" + slug, Slug: slug, Encrypted: true,
		EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline},
	}
	cname, vol := PodContainerName(pod), PodVolumeName(pod)
	podman := func(args ...string) (string, error) {
		out, err := exec.Command("podman", append([]string{"--url", "unix://" + sock}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	var m *SandboxManager
	t.Cleanup(func() {
		_, _ = podman("rm", "-f", "-t", "0", cname)
		_, _ = podman("rm", "-f", "-t", "0", PodFirewallContainerName(pod))
		_, _ = podman("network", "rm", "-f", PodNetworkName(pod))
		_, _ = podman("volume", "rm", "-f", vol)
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})

	// The Pod's existing (ciphertext) data, and a container from before
	// the refusal holding SYS_ADMIN.
	if out, err := podman("volume", "create", vol); err != nil {
		t.Fatalf("volume create: %v: %s", err, out)
	}
	if out, err := podman("run", "--rm", "--user", "0:0", "-v", vol+":/data", img, "sh", "-c", "echo keep > /data/marker"); err != nil {
		t.Fatalf("seed volume: %v: %s", err, out)
	}
	if out, err := podman("run", "-d", "--name", cname, "--cap-add", "SYS_ADMIN", img, "sleep", "infinity"); err != nil {
		t.Fatalf("old container: %v: %s", err, out)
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
	mgr.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: []byte("0123456789abcdef0123456789abcdef")}})
	var statuses []model.PodVMStatus
	var stMu sync.Mutex
	mgr.SetVMStatusCallback(func(st model.PodVMStatus) {
		stMu.Lock()
		statuses = append(statuses, st)
		stMu.Unlock()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	err = mgr.EnsurePodResources(ctx, pod)
	if !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !strings.Contains(err.Error(), "not available on Podman") {
		t.Fatalf("EnsurePodResources = %v, want ErrEncryptedPodsUnavailable", err)
	}
	if err := mgr.EncryptedPodsAvailable(ctx); !errors.Is(err, model.ErrEncryptedPodsUnavailable) {
		t.Fatalf("EncryptedPodsAvailable = %v", err)
	}
	if out, _ := podman("ps", "-a", "--filter", "name="+cname, "--format", "{{.Names}}"); out != "" {
		t.Fatalf("Pod container still present: %q", out)
	}
	// No container on the service holds SYS_ADMIN.
	ids, _ := podman("ps", "-aq")
	for _, id := range strings.Fields(ids) {
		caps, _ := podman("inspect", "--format", "{{.Name}} {{.HostConfig.CapAdd}}", id)
		if strings.Contains(strings.ToUpper(caps), "SYS_ADMIN") {
			t.Errorf("container with SYS_ADMIN: %s", caps)
		}
	}
	if out, err := podman("run", "--rm", "-v", vol+":/data:ro", img, "cat", "/data/marker"); err != nil || out != "keep" {
		t.Fatalf("volume data changed: %q %v", out, err)
	}
	st, err := mgr.PodStatus(ctx, pod)
	if err != nil || !strings.Contains(st.Error, "not available on Podman") {
		t.Fatalf("PodStatus = %+v, %v; want the refusal in Error", st, err)
	}
	stMu.Lock()
	defer stMu.Unlock()
	if len(statuses) == 0 || !strings.Contains(statuses[len(statuses)-1].Error, "not available on Podman") {
		t.Fatalf("VM status callbacks %+v: want the refusal", statuses)
	}
}
