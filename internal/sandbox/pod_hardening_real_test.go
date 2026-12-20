package sandbox

import (
	"context"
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

// TestPodHardeningRawSocketDeniedOnPodmanReal boots real Pods (unencrypted in
// standard mode, encrypted in offline mode) on a Podman service granting
// Docker's default capabilities, NET_RAW included, and checks that neither a
// cap_net_raw nor a setuid-root binary in the Pod image can open an AF_PACKET
// socket (which would send frames past the firewall's nft output hook), that
// uid 1000 holds no capabilities, and that Ratchet's root setup (ownership
// fixup, gocryptfs mount) and bootstrap still work with the capabilities kept.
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
		name      string
		encrypted bool
		mode      string
	}{
		{"unencrypted standard", false, model.EgressModeStandard},
		{"encrypted offline", true, model.EgressModeOffline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug := "bl101-" + strconv.FormatInt(time.Now().UnixNano(), 36)
			pod := model.Pod{
				ID: "pod-" + slug, Slug: slug, Encrypted: tc.encrypted,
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
			if tc.encrypted {
				mgr.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: []byte("0123456789abcdef0123456789abcdef")}})
			}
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
			wantBnd := map[bool]string{false: "0000000000000003", true: "00000000002000cb"}[tc.encrypted]
			if got := status("0:0", "CapBnd"); got != wantBnd {
				t.Errorf("CapBnd = %s, want %s", got, wantBnd)
			}
			if !tc.encrypted {
				if got := status("", "NoNewPrivs"); got != "1" {
					t.Errorf("NoNewPrivs = %q, want 1", got)
				}
				if got := status("", "CapEff"); got != "0000000000000000" {
					t.Errorf("uid 1000 CapEff = %s, want none", got)
				}
				if out := podExec("", "stat", "-c", "%u:%g", "/workspace/.ratchet/uid"); strings.TrimSpace(out) != "1000:1000" {
					t.Errorf("ownership fixup: /workspace/.ratchet/uid owner %q", out)
				}
			} else {
				if out := podExec("", "grep", " /workspace fuse.gocryptfs ", "/proc/mounts"); !strings.Contains(out, "gocryptfs") {
					t.Errorf("gocryptfs not mounted on /workspace: %q", out)
				}
				if out := podExec("", "sh", "-c", "echo ok > /workspace/probe && cat /workspace/probe"); strings.TrimSpace(out) != "ok" {
					t.Errorf("encrypted workspace not writable by uid 1000: %q", out)
				}
				// Podman hands CapAdd (SYS_ADMIN) to uid 1000 as ambient.
				t.Logf("encrypted Pod uid 1000 CapEff = %s", status("", "CapEff"))
			}
			if out := podExec("", "sh", "-c", "test -d /workspace/home/.ssh && echo yes"); strings.TrimSpace(out) != "yes" {
				t.Errorf("bootstrap skeleton missing: %s", out)
			}
		})
	}
}
