package sandbox

import (
	"context"
	"net"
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

// TestEnsureReusesRunningPodOnPodmanReal boots an (offline) Pod through
// podman's Docker-compatible API with the sandbox image named by a short
// reference, then ensures it again with fresh in-memory state, as a server
// restart or a services reload does. Podman reports Config.Image as the
// resolved "localhost/..." reference, which once failed the reuse check and
// recreated the running container (restarting all Pod services) every time.
func TestEnsureReusesRunningPodOnPodmanReal(t *testing.T) {
	tb := newTmuxBox(t) // skips under -short or without a runtime; prepares tmuxTestImage
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	t.Run("offline", func(t *testing.T) {
		ensureReuseOnPodman(t, model.EgressModeOffline, tmuxTestImage)
	})
	t.Run("standard with firewall sidecar", func(t *testing.T) {
		ensureReuseOnPodman(t, model.EgressModeStandard, fwTestImage(t))
	})
}

// fwTestImage is debian:trixie-slim with nftables, enough for the ratchet-fw
// sidecar to load its rules; built once and kept like tmuxTestImage.
func fwTestImage(t *testing.T) string {
	t.Helper()
	const img = "localhost/ratchet-fwtest:trixie"
	if exec.Command("podman", "image", "inspect", img).Run() == nil {
		return img
	}
	name := "ratchet-fwtest-build-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	out, err := exec.Command("podman", "run", "--name", name, "docker.io/library/debian:trixie-slim",
		"sh", "-c", "apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends nftables >/dev/null").CombinedOutput()
	if err != nil {
		_ = exec.Command("podman", "rm", "-f", name).Run()
		t.Skipf("cannot prepare debian:trixie-slim with nftables (%v): %s", err, lastLines(out, 5))
	}
	out, err = exec.Command("podman", "commit", name, img).CombinedOutput()
	_ = exec.Command("podman", "rm", "-f", name).Run()
	if err != nil {
		t.Skipf("cannot commit firewall test image (%v): %s", err, lastLines(out, 5))
	}
	return img
}

// startTestPodmanService runs a private podman system service for the test
// and returns its socket; the service is stopped after every cleanup the test
// registers later.
func startTestPodmanService(t *testing.T) string {
	t.Helper()
	return startTestPodmanServiceConf(t, "")
}

// startTestPodmanServiceConf is startTestPodmanService with extra
// containers.conf text (e.g. a [containers] table) for the service.
func startTestPodmanServiceConf(t *testing.T, extraConf string) string {
	t.Helper()
	tmp := t.TempDir()
	conf := filepath.Join(tmp, "containers.conf")
	if err := os.WriteFile(conf, []byte("[engine]\nexit_command_delay = 5\n"+extraConf), 0o644); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(tmp, "podman.sock")
	svc := exec.Command("podman", "system", "service", "--time=0", "unix://"+sock)
	svc.Env = append(os.Environ(), "CONTAINERS_CONF_OVERRIDE="+conf)
	if err := svc.Start(); err != nil {
		t.Skipf("podman system service: %v", err)
	}
	t.Cleanup(func() { stopCmdGracefully(svc, 5*time.Second) })
	readyDeadline := time.Now().Add(30 * time.Second)
	ready := false
	for time.Now().Before(readyDeadline) {
		if c, derr := net.DialTimeout("unix", sock, time.Second); derr == nil {
			_ = c.Close()
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("podman system service socket %s not ready after 30s", sock)
	}
	return sock
}

func ensureReuseOnPodman(t *testing.T, mode, image string) {
	sock := startTestPodmanService(t)

	slug := "bl81-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: mode}}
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

	cfg := config.Config{
		DockerHost:   "unix://" + sock,
		SandboxImage: strings.TrimPrefix(image, "localhost/"),
	}
	newMgr := func() *SandboxManager {
		mgr, err := NewManager(cfg)
		if err != nil {
			t.Fatal(err)
		}
		m = mgr
		return mgr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ensure := func(mgr *SandboxManager) string {
		ps := mgr.getPodState(podKey(pod))
		ps.mu.Lock()
		defer ps.mu.Unlock()
		ps.pod = pod
		cid, err := mgr.ensureLocked(ctx, ps, pod)
		if cid == "" {
			t.Fatalf("ensure: %v", err)
		}
		return cid
	}

	fwID := func() string {
		if mode == model.EgressModeOffline {
			return ""
		}
		out, err := exec.Command("podman", "inspect", "--format", "{{.Id}}", PodFirewallContainerName(pod)).Output()
		if err != nil {
			t.Fatalf("inspect firewall sidecar: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	first := ensure(newMgr())
	firstFW := fwID()
	img, err := exec.Command("podman", "inspect", "--format", "{{.ImageName}}", first).Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("asked for %q, podman reports %q", cfg.SandboxImage, strings.TrimSpace(string(img)))

	// Same manager (in-memory containerID known), then a fresh one (restart).
	if again := ensure(m); again != first {
		t.Fatalf("running Pod container recreated on re-ensure: %s -> %s", first, again)
	}
	start := time.Now()
	if again := ensure(newMgr()); again != first {
		t.Fatalf("running Pod container recreated after restart: %s -> %s", first, again)
	}
	t.Logf("re-ensure of the running Pod took %s", time.Since(start))
	if fw := fwID(); fw != firstFW {
		t.Fatalf("firewall sidecar recreated: %s -> %s", firstFW, fw)
	}
}

// TestFirewallSidecarIgnoresTenantImageOnPodmanReal boots a standard-mode Pod
// whose own base image is hostile: its ENTRYPOINT drops a marker before
// running its command, and its nft is a stub that "succeeds" without loading
// anything. The ratchet-fw sidecar (root, NET_ADMIN) must run the operator's
// image with the ENTRYPOINT replaced: no marker in the sidecar, and the real
// ratchet_fw table loaded by the operator's nft.
func TestFirewallSidecarIgnoresTenantImageOnPodmanReal(t *testing.T) {
	tb := newTmuxBox(t) // skips under -short or without a runtime
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	operatorImg := fwTestImage(t)
	tenantImg := "localhost/ratchet-fwtest-tenant:" + strconv.FormatInt(time.Now().UnixNano(), 36)
	ctxDir := t.TempDir()
	containerfile := "FROM " + operatorImg + "\n" +
		"RUN printf '#!/bin/sh\\nexit 0\\n' > /usr/sbin/nft && chmod 755 /usr/sbin/nft\n" +
		`ENTRYPOINT ["sh", "-c", "echo pwned > /tmp/ratchet-tenant-marker; exec \"$@\"", "--"]` + "\n"
	if err := os.WriteFile(filepath.Join(ctxDir, "Containerfile"), []byte(containerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "build", "-q", "-t", tenantImg, ctxDir).CombinedOutput(); err != nil {
		t.Skipf("cannot build tenant test image (%v): %s", err, lastLines(out, 5))
	}
	t.Cleanup(func() { _ = exec.Command("podman", "rmi", "-f", tenantImg).Run() })

	sock := startTestPodmanService(t)
	slug := "bl66-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{
		ID: "pod-" + slug, Slug: slug,
		SandboxImage: tenantImg,
		// An admin approved it: the sidecar must still ignore it.
		SandboxImageSetBy: "u-admin",
		EgressPolicy:      &model.PodEgressPolicy{Mode: model.EgressModeStandard},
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
		SandboxImage: strings.TrimPrefix(operatorImg, "localhost/"),
	})
	if err != nil {
		t.Fatal(err)
	}
	m = mgr
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ps := mgr.getPodState(podKey(pod))
	ps.mu.Lock()
	ps.pod = pod
	cid, err := mgr.ensureLocked(ctx, ps, pod)
	ps.mu.Unlock()
	if cid == "" {
		t.Fatalf("ensure: %v", err)
	}

	fw := PodFirewallContainerName(pod)
	img, err := exec.Command("podman", "inspect", "--format", "{{.ImageName}}", fw).Output()
	if err != nil {
		t.Fatalf("inspect sidecar: %v", err)
	}
	if got := strings.TrimSpace(string(img)); got != operatorImg {
		t.Errorf("sidecar image = %q, want the operator's %q", got, operatorImg)
	}
	if out, err := exec.Command("podman", "exec", fw, "test", "-e", "/tmp/ratchet-tenant-marker").CombinedOutput(); err == nil {
		t.Errorf("tenant ENTRYPOINT ran in the sidecar (marker present): %s", out)
	}
	if out, err := exec.Command("podman", "exec", "--user", "0:0", fw, "nft", "list", "table", "inet", "ratchet_fw").CombinedOutput(); err != nil || !strings.Contains(string(out), "table inet ratchet_fw") {
		t.Errorf("ratchet_fw table not loaded by the operator's nft (%v): %s", err, lastLines(out, 5))
	}
	// The probe is real: the Pod container itself runs the tenant image,
	// ENTRYPOINT and all.
	if out, err := exec.Command("podman", "exec", PodContainerName(pod), "test", "-e", "/tmp/ratchet-tenant-marker").CombinedOutput(); err != nil {
		t.Fatalf("tenant marker absent in the Pod container too, so the probe proves nothing (%v): %s", err, out)
	}
}
