package sandbox

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// TestFailedBootstrapThenFixedOnPodmanReal (backlog #126): a Pod with an
// autostart service and a bootstrap.sh that fails. The boot reports the
// error and starts no service; an ensure with bootstrap.sh unchanged reuses
// the container without re-running it; after the bot fixes bootstrap.sh the
// next ensure re-runs bootstrap in the same container and the autostart
// service starts. Skipped under -short or without Podman.
func TestFailedBootstrapThenFixedOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	m, pod, podExec := newRealBootPod(t, "bl126-")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	podExec(`set -e
cat > /workspace/etc/services.toml <<'EOF'
[[service]]
name = "ticker"
command = "while true; do sleep 1; done"
autostart = true
EOF
printf '#!/bin/sh\necho failed-run >> /workspace/boot-runs\necho broken >&2\nexit 7\n' > /workspace/etc/bootstrap.sh
chmod 755 /workspace/etc/bootstrap.sh`)

	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatalf("ResetPodVM: %v", err)
	}
	err := m.EnsurePodResources(ctx, pod)
	if err == nil || !strings.Contains(err.Error(), "bootstrap failed (exit 7)") || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("boot with a failing bootstrap.sh: err = %v", err)
	}
	ps := m.getPodState(podKey(pod))
	cid := ps.containerID
	if cid == "" || m.services().pendingFor(pod, cid) {
		t.Fatalf("after the failed boot: container %q, services queued %v", cid, m.services().pendingFor(pod, cid))
	}
	if st, err := m.PodStatus(ctx, pod); err != nil || !strings.Contains(st.Error, "bootstrap failed (exit 7)") {
		t.Fatalf("Pod status after the failed boot: %+v %v", st, err)
	}

	// bootstrap.sh unchanged: the container is used as it is.
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure with bootstrap.sh unchanged: %v", err)
	}
	if got := podExec(`cat /workspace/boot-runs`); got != "failed-run" || ps.containerID != cid {
		t.Fatalf("unchanged bootstrap.sh: runs %q, container %q -> %q", got, cid, ps.containerID)
	}

	// The bot fixes bootstrap.sh: the next ensure re-runs bootstrap in the
	// same container and finishes the boot.
	podExec(`printf '#!/bin/sh\necho fixed-run >> /workspace/boot-runs\n' > /workspace/etc/bootstrap.sh`)
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure after the fix: %v", err)
	}
	if got := podExec(`cat /workspace/boot-runs`); got != "failed-run\nfixed-run" || ps.containerID != cid {
		t.Fatalf("after the fix: runs %q, container %q -> %q", got, cid, ps.containerID)
	}
	if st, err := m.PodStatus(ctx, pod); err != nil || st.Error != "" {
		t.Fatalf("Pod status after the fix: error %q %v", st.Error, err)
	}
	if !m.services().pendingFor(pod, cid) {
		t.Fatal("autostart services not queued after the fixed bootstrap")
	}
	sv := m.services()
	deadline := time.Now().Add(30 * time.Second)
	for {
		sv.bootNow(ctx, pod, cid)
		st, err := m.PodServices(ctx, pod)
		if err != nil {
			t.Fatal(err)
		}
		running := false
		for _, s := range st.Services {
			if s.Name == "ticker" && s.State == podsvc.StateRunning {
				running = true
			}
		}
		if running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ticker not running after the fixed boot: %+v", st)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// newRealBootPod boots an offline Pod on a private Podman service with the
// clean-exec test image and returns its manager and a podExec that runs a
// script in it as the sandbox user. Skips under -short or without Podman.
func newRealBootPod(t *testing.T, prefix string) (*SandboxManager, model.Pod, func(string) string) {
	t.Helper()
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	img := cleanExecTestImage(t)
	sock := startTestPodmanService(t)
	slug := prefix + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}}
	var m *SandboxManager
	t.Cleanup(func() {
		removeRealPod(pod)
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})
	m, err := NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(img, "localhost/")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("first boot: %v", err)
	}
	podExec := func(script string) string {
		t.Helper()
		out, err := exec.Command("podman", "--url", "unix://"+sock, "exec", "--user", sandboxUserSpec,
			"--env", rootExecPath, PodContainerName(pod), "/bin/sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("podman exec %q: %v: %s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	return m, pod, podExec
}

// TestBootstrapNeverOverlapsOnPodmanReal (backlog #126, M1, the review's
// probe A): a fresh boot whose caller ctx ends while bootstrap.sh still
// runs, then an ensure. The pending boot records bootstrap.sh's real
// fingerprint (not ""), the ensure starts no second bootstrap.sh while the
// first runs, and once it has ended with exit code 0 (and the backoff is
// over) the boot finishes without running bootstrap.sh again (N2): exactly
// one whole run.
func TestBootstrapNeverOverlapsOnPodmanReal(t *testing.T) {
	m, pod, podExec := newRealBootPod(t, "bl126o-")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	podExec(`printf '#!/bin/sh\necho "start $$" >> /workspace/runs\n/bin/sleep 8\necho "end $$" >> /workspace/runs\n' > /workspace/etc/bootstrap.sh; chmod 755 /workspace/etc/bootstrap.sh; rm -f /workspace/runs`)
	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatalf("ResetPodVM: %v", err)
	}
	ps := m.getPodState(podKey(pod))
	pending := func() pendingBoot {
		ps.mu.Lock()
		defer ps.mu.Unlock()
		if ps.bootPending == nil {
			return pendingBoot{}
		}
		return *ps.bootPending
	}

	short, scancel := context.WithTimeout(ctx, 3*time.Second)
	err := m.EnsurePodResources(short, pod)
	scancel()
	if err == nil {
		t.Fatal("boot with a 3 s ctx and an 8 s bootstrap.sh succeeded")
	}
	pb := pending()
	if pb.cid == "" || pb.fingerprint == "" || !pb.interrupted {
		t.Fatalf("pending after the interrupted boot: %+v", pb)
	}
	cid := pb.cid

	start := time.Now()
	err = m.EnsurePodResources(ctx, pod)
	if !errors.Is(err, errBootstrapStillRunning) || time.Since(start) > 5*time.Second {
		t.Fatalf("ensure while bootstrap.sh runs: err %v after %s", err, time.Since(start))
	}
	if pb := pending(); pb.failures != 1 || time.Until(pb.retryAt) <= 0 {
		t.Fatalf("after the refused re-run: %+v", pb)
	}

	// Wait for the first bootstrap.sh to end, then let the backoff pass.
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(podExec(`cat /workspace/runs 2>/dev/null; true`), "end") {
		if time.Now().After(deadline) {
			t.Fatal("the first bootstrap.sh never ended")
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err := m.EnsurePodResources(ctx, pod); err != nil || strings.Count(podExec(`cat /workspace/runs`), "start") != 1 {
		t.Fatalf("ensure inside the backoff: %v", err)
	}
	if st, err := m.PodStatus(ctx, pod); err != nil || !strings.Contains(st.Error, "still running") {
		t.Fatalf("status inside the backoff: error %q %v", st.Error, err)
	}
	ps.mu.Lock()
	ps.bootPending.retryAt = time.Now()
	ps.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure after the backoff: %v", err)
	}
	if pb := pending(); pb.cid != "" || ps.containerID != cid || !m.services().pendingFor(pod, cid) {
		t.Fatalf("after the backoff: pending %+v, container %q -> %q", pb, cid, ps.containerID)
	}
	if st, err := m.PodStatus(ctx, pod); err != nil || st.Error != "" {
		t.Fatalf("status after the finished boot: error %q %v", st.Error, err)
	}
	lines := strings.Split(podExec(`cat /workspace/runs`), "\n")
	t.Logf("bootstrap.sh runs:\n%s", strings.Join(lines, "\n"))
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "start ") || lines[1] != "end "+strings.TrimPrefix(lines[0], "start ") {
		t.Fatalf("runs = %q, want exactly one whole run", lines)
	}
}

// TestBootstrapReRunsAreBoundedOnPodmanReal (backlog #126, M2, the review's
// probe B): with a failing bootstrap.sh, a touch (metadata only) re-runs
// nothing; a content change re-runs it once, and further content changes
// inside the backoff after that failure re-run nothing: ensure uses the
// container as it is and the status keeps the error. After the backoff the
// changed bootstrap.sh re-runs.
func TestBootstrapReRunsAreBoundedOnPodmanReal(t *testing.T) {
	m, pod, podExec := newRealBootPod(t, "bl126b-")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	podExec(`printf '#!/bin/sh\necho run >> /workspace/runs2\nexit 7\n' > /workspace/etc/bootstrap.sh; chmod 755 /workspace/etc/bootstrap.sh; rm -f /workspace/runs2`)
	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatalf("ResetPodVM: %v", err)
	}
	runs := func() int { return strings.Count(podExec(`cat /workspace/runs2 2>/dev/null; true`), "run") }
	if err := m.EnsurePodResources(ctx, pod); err == nil || runs() != 1 {
		t.Fatalf("fresh boot: err %v, runs %d", err, runs())
	}

	// Touch only (new mtime and ctime, same bytes): nothing re-runs.
	time.Sleep(1100 * time.Millisecond)
	podExec(`/usr/bin/touch /workspace/etc/bootstrap.sh`)
	if err := m.EnsurePodResources(ctx, pod); err != nil || runs() != 1 {
		t.Fatalf("after a touch: err %v, runs %d", err, runs())
	}

	// A content change: one re-run, failing, which starts the backoff.
	podExec(`printf '#!/bin/sh\necho run >> /workspace/runs2\nexit 7 # 2\n' > /workspace/etc/bootstrap.sh`)
	if err := m.EnsurePodResources(ctx, pod); err == nil || runs() != 2 {
		t.Fatalf("after a content change: err %v, runs %d", err, runs())
	}
	// Back-to-back content changes inside the backoff: no re-run.
	for i := 3; i <= 5; i++ {
		podExec(`printf '#!/bin/sh\necho run >> /workspace/runs2\nexit 7 # ` + strconv.Itoa(i) + `\n' > /workspace/etc/bootstrap.sh`)
		start := time.Now()
		err := m.EnsurePodResources(ctx, pod)
		if err != nil || runs() != 2 {
			t.Fatalf("content change %d inside the backoff: err %v, runs %d", i, err, runs())
		}
		st, err := m.PodStatus(ctx, pod)
		if err != nil || !strings.Contains(st.Error, "bootstrap failed (exit 7)") {
			t.Fatalf("status after content change %d: error %q %v", i, st.Error, err)
		}
		t.Logf("change %d inside the backoff: ensure ok in %s, status error %q", i, time.Since(start).Round(time.Millisecond), st.Error)
	}
	// Once the backoff is over, the changed bootstrap.sh re-runs.
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	ps.bootPending.retryAt = time.Now()
	ps.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err == nil || runs() != 3 {
		t.Fatalf("after the backoff: err %v, runs %d", err, runs())
	}
}
