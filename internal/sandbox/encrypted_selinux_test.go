package sandbox

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestProbeSELinux: Docker says SELinux in GET /info's SecurityOptions,
// Podman in GET /libpod/info's host.security.selinuxEnabled; a probe that
// gets neither answer is an error, never "off".
func TestProbeSELinux(t *testing.T) {
	for _, tc := range []struct {
		name, info, version, libpod string
		selinux                     bool
		want                        bool
		wantErr                     bool
	}{
		{"docker off", "docker", "docker", "", false, false, false},
		{"docker on", "docker", "docker", "", true, true, false},
		{"docker on, libpod always", "docker", "docker", "always", true, true, false},
		{"podman off", "podman", "podman", "", false, false, false},
		{"podman on", "podman", "podman", "", true, true, false},
		{"podman stripped /info, /version podman, on", "podman-stripped", "podman-components", "", true, true, false},
		{"podman libpod blocked (compat /info answers)", "podman", "podman", "blocked", false, false, false},
		{"no /info, libpod on", "", "docker", "always", true, true, false},
		{"no /info, libpod blocked", "", "docker", "blocked", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newTestManager(t, "", nil)
			f.mu.Lock()
			f.infoKind, f.versionKind, f.libpodInfo, f.selinux = tc.info, tc.version, tc.libpod, tc.selinux
			f.mu.Unlock()
			got, err := m.docker.ProbeSELinux(context.Background(), m.RuntimeInfo(context.Background()).IsPodman())
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("ProbeSELinux = %v, %v; want %v, err %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// TestEncryptedPodRefusedOnSELinux (#103, the Captain's decision): on an
// SELinux host, Docker or Podman, an encrypted Pod is never booted (no Pod
// container, no helper, the reason in its VM status), EncryptedPodsAvailable
// refuses, and once SELinux is known a container left from before is torn
// down before the DEK is read. With SELinux off it boots.
func TestEncryptedPodRefusedOnSELinux(t *testing.T) {
	for _, engine := range []struct{ name, info, version, runtime string }{
		{"docker", "docker", "docker", ""},
		{"podman", "podman", "podman", "podman"},
	} {
		for _, selinux := range []bool{false, true} {
			name := engine.name + " selinux off"
			if selinux {
				name = engine.name + " selinux on"
			}
			t.Run(name, func(t *testing.T) {
				m, f := newTestManager(t, "", func(c *config.Config) { c.ContainerRuntime = engine.runtime })
				f.mu.Lock()
				f.infoKind, f.versionKind, f.libpodInfo, f.selinux = engine.info, engine.version, "", selinux
				f.mu.Unlock()
				pod := testPod("encsel")
				pod.Encrypted = true
				pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
				kr := &fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}}
				m.SetKeyring(kr)
				var last model.PodVMStatus
				m.SetVMStatusCallback(func(st model.PodVMStatus) { last = st })
				ctx := context.Background()
				avail := m.EncryptedPodsAvailable(ctx)
				err := m.EnsurePodResources(ctx, pod)
				if !selinux {
					if avail != nil || err != nil || !f.has(PodContainerName(pod)) || !f.has(PodCryptHelperName(pod)) {
						t.Fatalf("available %v, ensure %v", avail, err)
					}
					return
				}
				const reason = "not yet supported on SELinux hosts"
				if !errors.Is(avail, model.ErrEncryptedPodsUnavailable) || !strings.Contains(avail.Error(), reason) {
					t.Fatalf("EncryptedPodsAvailable = %v", avail)
				}
				if !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !strings.Contains(err.Error(), reason) {
					t.Fatalf("ensure = %v", err)
				}
				if f.has(PodContainerName(pod)) || f.has(PodCryptHelperName(pod)) || !strings.Contains(last.Error, reason) {
					t.Fatalf("containers left or no status: %+v", last)
				}
				// A container from before (e.g. made with label=disable).
				f.mu.Lock()
				old := &fakeContainer{id: "old-nolabel", name: PodContainerName(pod), running: true}
				f.containers[old.name], f.byID[old.id] = old, old
				f.mu.Unlock()
				kr.mu.Lock()
				gets := kr.gets
				kr.mu.Unlock()
				if err := m.EnsurePodResources(ctx, pod); !errors.Is(err, model.ErrEncryptedPodsUnavailable) {
					t.Fatalf("ensure with an old container = %v", err)
				}
				kr.mu.Lock()
				after := kr.gets
				kr.mu.Unlock()
				if f.has(PodContainerName(pod)) || after != gets {
					t.Fatalf("old container left %v, DEK reads %d -> %d", f.has(PodContainerName(pod)), gets, after)
				}
			})
		}
	}
}

// TestEncryptedPodSELinuxProbeFailureKeepsRunning: when the host cannot be
// checked, a running encrypted Pod is kept, but no new encrypted container
// is created and EncryptedPodsAvailable refuses.
func TestEncryptedPodSELinuxProbeFailureKeepsRunning(t *testing.T) {
	m, f, pod, sts := bootEncryptedPod(t, nil)
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	first := f.containers[PodContainerName(pod)].id
	f.infoKind, f.libpodInfo = "", "blocked"
	f.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure of a running Pod with the probe failing: %v", err)
	}
	f.mu.Lock()
	same := f.containers[PodContainerName(pod)] != nil && f.containers[PodContainerName(pod)].id == first
	f.mu.Unlock()
	if !same {
		t.Fatal("running encrypted Pod replaced while the probe failed")
	}
	const reason = "could not check whether the container host has SELinux"
	if err := m.EncryptedPodsAvailable(ctx); !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("EncryptedPodsAvailable = %v", err)
	}
	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatal(err)
	}
	*sts = nil
	if err := m.EnsurePodResources(ctx, pod); !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("new encrypted container with the probe failing: %v", err)
	}
	if f.has(PodContainerName(pod)) || f.has(PodCryptHelperName(pod)) {
		t.Fatal("container created with the probe failing")
	}
	if n := len(*sts); n == 0 || !strings.Contains((*sts)[n-1].Error, reason) {
		t.Fatalf("status %+v", *sts)
	}
}

// TestEncryptedPodsStatusCached: GET /api/me's answer reuses a recent probe;
// EncryptedPodsAvailable always asks afresh.
func TestEncryptedPodsStatusCached(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	f.mu.Lock()
	f.infoKind = "docker"
	f.mu.Unlock()
	ctx := context.Background()
	_ = m.RuntimeInfo(ctx)
	probes := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.selinuxProbes
	}
	if err := m.EncryptedPodsStatus(ctx); err != nil {
		t.Fatal(err)
	}
	n := probes()
	f.mu.Lock()
	f.selinux = true
	f.mu.Unlock()
	if err := m.EncryptedPodsStatus(ctx); err != nil || probes() != n {
		t.Fatalf("cached status = %v, probes %d -> %d", err, n, probes())
	}
	if err := m.EncryptedPodsAvailable(ctx); !errors.Is(err, model.ErrEncryptedPodsUnavailable) || probes() == n {
		t.Fatalf("fresh = %v", err)
	}
	if err := m.EncryptedPodsStatus(ctx); !errors.Is(err, model.ErrEncryptedPodsUnavailable) {
		t.Fatalf("status after a fresh probe = %v", err)
	}
}

// With the engine down the reason is that, and not that a request to it is to be allowed.
func TestEncryptedPodsUnavailableWithEngineDown(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	answer := 0
	f.mu.Lock()
	f.requestHook = func(string, string) int { return answer }
	f.mu.Unlock()
	want := func(when, reason string) {
		t.Helper()
		if err := m.EncryptedPodsAvailable(ctx); !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: %v, want %q", when, err, reason)
		}
	}
	const down, selinux = "cannot reach the container engine", "allow GET /info"
	answer = http.StatusForbidden
	want("not allowed", selinux)
	answer = http.StatusServiceUnavailable
	want("a proxy without its engine", down)
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	dc, err := NewDockerClient("tcp://" + stopped.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	m.docker = dc
	want("nobody listens", down)
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	if m.docker, err = NewDockerClient("tcp://" + silent.Addr().String()); err != nil {
		t.Fatal(err)
	}
	limited, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := m.docker.ProbeSELinux(limited, false); !strings.Contains(selinuxVerdict(false, err).Error(), down) {
		t.Errorf("no answer in time: %v", err)
	}
}
