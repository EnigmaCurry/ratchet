package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestEmbeddedSandboxDockerfileParity(t *testing.T) {
	disk, err := os.ReadFile(filepath.Join("..", "..", "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatalf("read deploy/sandbox/Dockerfile: %v", err)
	}
	if string(disk) != EmbeddedSandboxDockerfile {
		t.Fatalf("internal/sandbox/sandbox.Dockerfile drifted from deploy/sandbox/Dockerfile; re-sync with cp deploy/sandbox/Dockerfile internal/sandbox/sandbox.Dockerfile")
	}
}

func TestSandboxDockerfileUsesDebianTrixieSlim(t *testing.T) {
	df := EmbeddedSandboxDockerfile
	for _, want := range []string{
		"\nFROM debian:trixie-slim\n",
		"https://download.docker.com/linux/debian/gpg",
		"https://download.docker.com/linux/debian ",
		"bsdextrautils \\",
		"gawk \\",
		"bind9-dnsutils \\",
		"rm -rf /etc/sudoers /etc/sudoers.d",
		"groupadd -g 1000 ratchet",
		"useradd -u 1000 -g 1000 -M -d /workspace/home -s /bin/bash ratchet",
		"user_allow_other",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("sandbox Dockerfile missing expected Debian 13 (Trixie) directive %q", want)
		}
	}
	for _, forbidden := range []string{
		"FROM ubuntu:",
		"download.docker.com/linux/ubuntu",
		"\n        dnsutils \\\n",
		"userdel -r ubuntu",
		"groupdel ubuntu",
	} {
		if strings.Contains(df, forbidden) {
			t.Errorf("sandbox Dockerfile still contains Ubuntu-era directive %q", forbidden)
		}
	}
}

func TestIsSystemAnchorProcPodmanCatatonit(t *testing.T) {
	for _, tc := range []struct {
		pid  int
		cmd  string
		want bool
	}{
		{42, "/usr/libexec/podman/catatonit -P", true},
		{43, "catatonit", true},
		{44, "[catatonit]", true},
		{45, "/usr/bin/catatonit -- /usr/bin/tini -- sleep infinity", true},
		{46, "python3 worker.py", false},
	} {
		if got := isSystemAnchorProc(tc.pid, tc.cmd); got != tc.want {
			t.Fatalf("isSystemAnchorProc(%d, %q) = %v, want %v", tc.pid, tc.cmd, got, tc.want)
		}
	}

	top := &ContainerTopResponse{
		Titles: []string{"USER", "PID", "COMMAND"},
		Processes: [][]string{
			{"1000", "1001", "/usr/libexec/podman/catatonit -P"},
			{"1000", "1002", "/usr/bin/tini -- sleep infinity"},
			{"1000", "1003", "sleep infinity"},
		},
	}
	if n := countUserProcs(top); n != 0 {
		t.Fatalf("countUserProcs with catatonit+tini+sleep = %d, want 0", n)
	}
}

func TestInspectRuntimeAndPodmanHostConfig(t *testing.T) {
	var mu sync.Mutex
	var createdBody map[string]any
	var updatedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			w.Header().Set("Server", "Libpod/5.2.0")
			w.Header().Set("Libpod-API-Version", "5.2.0")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ServerVersion":   "5.2.0",
				"CgroupVersion":   "2",
				"SwapLimit":       false,
				"SecurityOptions": []string{"name=seccomp,profile=default", "name=selinux", "name=rootless"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/volumes/create":
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": "ratchet-ws-demo"})
		case r.Method == http.MethodGet && r.URL.Path == "/networks/ratchet-net-demo":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "net-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/containers/ratchet-pod-demo/json":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdBody = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-podman-1"})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/cid-podman-1/start":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/containers/cid-podman-1/update":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updatedBody = body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	cfg := config.Config{
		DockerHost:   srv.URL,
		SandboxImage: "ratchet-sandbox:latest",
	}
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx := context.Background()
	rt := mgr.RuntimeInfo(ctx)
	if !rt.IsPodman() || !rt.Rootless || !rt.SELinux || rt.SwapLimit || rt.CgroupVersion != "2" {
		t.Fatalf("unexpected RuntimeInfo: %+v", rt)
	}
	if rt.UseInit() {
		t.Fatalf("Podman UseInit() = true, want false")
	}
	// The crypt helper never gets label=disable (encrypted Pods are refused
	// on SELinux hosts), and Podman without AppArmor needs nothing.
	if secOpts := rt.EncryptedSecurityOpts(); len(secOpts) != 0 {
		t.Fatalf("Podman SELinux EncryptedSecurityOpts = %v, want none", secOpts)
	}
	if got := rt.MemorySwapFor(512 << 20); got != 0 {
		t.Fatalf("MemorySwapFor with SwapLimit=false = %d, want 0", got)
	}

	// Verify CreateContainer omits MemorySwap, uses Init=false, and uses Podman SecurityOpt.
	cid, err := mgr.docker.CreateContainer(ctx, "ratchet-pod-demo", ContainerCreateConfig{
		Image:      "ratchet-sandbox:latest",
		WorkingDir: "/",
		Cmd:        []string{"sleep", "infinity"},
		User:       sandboxUserSpec,
		HostConfig: HostConfig{
			Init:        rt.UseInit(),
			NetworkMode: "ratchet-net-demo",
			Binds:       []string{"ratchet-ws-demo:/var/lib/ratchet-cipher"},
			CapAdd:      []string{"SYS_ADMIN"},
			Devices:     []DeviceMapping{{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse", CgroupPermissions: "rwm"}},
			SecurityOpt: rt.EncryptedSecurityOpts(),
			Memory:      512 << 20,
			MemorySwap:  rt.MemorySwapFor(512 << 20),
		},
	})
	if err != nil || cid != "cid-podman-1" {
		t.Fatalf("CreateContainer: cid=%q err=%v", cid, err)
	}
	mu.Lock()
	hc := createdBody["HostConfig"].(map[string]any)
	mu.Unlock()
	if hc["Init"] != false {
		t.Fatalf("HostConfig.Init = %v, want false on Podman", hc["Init"])
	}
	if _, hasSwap := hc["MemorySwap"]; hasSwap {
		t.Fatalf("HostConfig.MemorySwap should be omitted when SwapLimit=false, got %v", hc["MemorySwap"])
	}
	if opts, _ := hc["SecurityOpt"].([]any); len(opts) != 0 {
		t.Fatalf("HostConfig.SecurityOpt = %v, want none", opts)
	}

	// Verify UpdateContainerResources omits MemorySwap when SwapLimit=false.
	if _, err := mgr.docker.UpdateContainerResources(ctx, "cid-podman-1", ContainerResourcesUpdate{
		Memory:     1024 << 20,
		MemorySwap: rt.MemorySwapFor(1024 << 20),
	}); err != nil {
		t.Fatalf("UpdateContainerResources: %v", err)
	}
	mu.Lock()
	_, hasUpdSwap := updatedBody["MemorySwap"]
	mu.Unlock()
	if hasUpdSwap {
		t.Fatalf("update MemorySwap should be omitted when SwapLimit=false")
	}

	// Verify restricted docker-socket-proxy (403 on /info) falls back cleanly to Docker defaults.
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer proxySrv.Close()
	mgrProxy, err := NewManager(config.Config{DockerHost: proxySrv.URL})
	if err != nil {
		t.Fatal(err)
	}
	rtProxy := mgrProxy.RuntimeInfo(ctx)
	if rtProxy.IsPodman() || !rtProxy.UseInit() || !rtProxy.SwapLimit {
		t.Fatalf("proxy fallback RuntimeInfo = %+v, want Docker defaults", rtProxy)
	}
	_ = model.Pod{}
}

// TestCPUUpdateForPodmanUsesQuotaAndPeriod pins the live CPU update
// conversion: Podman gets a CFS quota over a 100 000 µs period (because
// Podman 6.2.1 silently ignores NanoCpus on /update), Docker keeps NanoCpus,
// and 0 stays unlimited on both.
func TestCPUUpdateForPodmanUsesQuotaAndPeriod(t *testing.T) {
	podman := RuntimeInfo{Kind: "podman"}
	docker := RuntimeInfo{Kind: "docker"}

	for _, tc := range []struct {
		wantNano  int64
		wantQuota int64
	}{
		{2_500_000_000, 250_000}, // 2.5 CPUs
		{1_000_000_000, 100_000}, // 1.0 CPU
		{100_000_000, 10_000},    // 0.1 CPU
		{5_000_000, 1_000},       // below the 1 ms CFS minimum
	} {
		pu := podman.CPUUpdateFor(tc.wantNano)
		if pu.NanoCPUs != 0 {
			t.Errorf("podman %d: NanoCPUs = %d, want 0", tc.wantNano, pu.NanoCPUs)
		}
		if pu.CPUPeriod != 100_000 {
			t.Errorf("podman %d: CPUPeriod = %d, want 100000", tc.wantNano, pu.CPUPeriod)
		}
		if pu.CPUQuota != tc.wantQuota {
			t.Errorf("podman %d: CPUQuota = %d, want %d", tc.wantNano, pu.CPUQuota, tc.wantQuota)
		}

		du := docker.CPUUpdateFor(tc.wantNano)
		if du.NanoCPUs != tc.wantNano {
			t.Errorf("docker %d: NanoCPUs = %d, want %d", tc.wantNano, du.NanoCPUs, tc.wantNano)
		}
		if du.CPUPeriod != 0 || du.CPUQuota != 0 {
			t.Errorf("docker %d: CPUPeriod/CPUQuota = %d/%d, want 0/0", tc.wantNano, du.CPUPeriod, du.CPUQuota)
		}
	}

	if pu := podman.CPUUpdateFor(0); pu.NanoCPUs != 0 || pu.CPUPeriod != 0 || pu.CPUQuota != 0 {
		t.Errorf("podman 0: = %+v, want empty", pu)
	}
	if du := docker.CPUUpdateFor(0); du.NanoCPUs != 0 || du.CPUPeriod != 0 || du.CPUQuota != 0 {
		t.Errorf("docker 0: = %+v, want empty", du)
	}
}

// TestUpdateContainerResourcesSerializesPodmanCPUQuota verifies the client
// sends CpuPeriod/CpuQuota (and omits NanoCpus) when a caller asks for them.
func TestUpdateContainerResourcesSerializesPodmanCPUQuota(t *testing.T) {
	var mu sync.Mutex
	var updated map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/update") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updated = body
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"Warnings":[]}`)
	}))
	defer srv.Close()

	m, err := NewManager(config.Config{DockerHost: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.docker.UpdateContainerResources(context.Background(), "cid-1", ContainerResourcesUpdate{
		CPUPeriod: 100_000,
		CPUQuota:  250_000,
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if updated == nil {
		t.Fatal("no update body captured")
	}
	if _, hasNano := updated["NanoCpus"]; hasNano {
		t.Errorf("update body carries NanoCpus: %v", updated)
	}
	if updated["CpuPeriod"] != float64(100_000) || updated["CpuQuota"] != float64(250_000) {
		t.Errorf("update body = %v, want CpuPeriod=100000 CpuQuota=250000", updated)
	}
}

func TestPodmanRuntimeLogsExperimentalWarningOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "Libpod/5.2.0")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ServerVersion":   "5.2.0",
			"CgroupVersion":   "2",
			"SecurityOptions": []string{"name=rootless"},
		})
	}))
	defer srv.Close()

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	mgr, err := NewManager(config.Config{DockerHost: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_ = mgr.RuntimeInfo(context.Background())
	_ = mgr.RuntimeInfo(context.Background())

	out := buf.String()
	if !strings.Contains(out, "Podman container backend is EXPERIMENTAL") {
		t.Fatalf("expected experimental Podman warning in logs, got %q", out)
	}
	if strings.Count(out, "Podman container backend is EXPERIMENTAL") != 1 {
		t.Fatalf("expected warning exactly once, got %q", out)
	}
}

// TestEncryptedSecurityOptsNeverDisableLabels (#103 review N1): no engine
// or host combination gives the crypt helper label=disable, and only an
// exact name=selinux SecurityOptions field marks a host as SELinux.
func TestEncryptedSecurityOptsNeverDisableLabels(t *testing.T) {
	for _, rt := range []RuntimeInfo{
		{Kind: "podman"},
		{Kind: "podman", SELinux: true},
		{Kind: "podman", AppArmor: true},
		{Kind: "podman", SELinux: true, AppArmor: true},
		{Kind: "docker"},
		{Kind: "docker", SELinux: true},
	} {
		opts := rt.EncryptedSecurityOpts()
		for _, o := range opts {
			if strings.Contains(o, "label") {
				t.Errorf("%+v: EncryptedSecurityOpts = %v", rt, opts)
			}
		}
		want := "apparmor=unconfined"
		if !rt.IsPodman() {
			want = "apparmor:unconfined"
		}
		if (rt.AppArmor || !rt.IsPodman()) != slices.Contains(opts, want) {
			t.Errorf("%+v: EncryptedSecurityOpts = %v", rt, opts)
		}
	}
	for _, tc := range []struct {
		opts []string
		want bool
	}{
		{[]string{"name=selinux"}, true},
		{[]string{"name=seccomp,profile=default", "NAME=SELinux"}, true},
		{[]string{"name=seccomp,profile=default", "name=rootless"}, false},
		{[]string{"name=selinuxish"}, false},
		{[]string{"name=seccomp,profile=/etc/selinux/x.json"}, false},
		{[]string{"label=selinux"}, false},
	} {
		if got := hasSecurityOption(tc.opts, "name=selinux"); got != tc.want {
			t.Errorf("hasSecurityOption(%v) = %v, want %v", tc.opts, got, tc.want)
		}
	}
}

// TestDockerErrorPodmanExecRemovalRaceIsNotFound: a container removal racing
// an exec operation can make Podman answer the exec endpoint with a 500 whose
// body still names the missing container, where Docker answers a clean 404.
// The client classifies that 500 as ErrNotFound (the container is gone); a 500
// that does not name a missing container (another exec teardown race, an
// engine failure) stays a plain error.
func TestDockerErrorPodmanExecRemovalRaceIsNotFound(t *testing.T) {
	const raceBody = `{"cause":"no such container","message":"retrieving exec session 818b3e73289748be7ce64eeb4ef8e5ec18a06814cdb1735ef2a16ada3fdc6ba7 from container 862f2b69cf7800dfb6a414f1d8b4fcc46ee834252062a9d233ac8e53e59d79da: no container with ID 862f2b69cf7800dfb6a414f1d8b4fcc46ee834252062a9d233ac8e53e59d79da found in database: no such container","response":500}`
	for _, tc := range []struct {
		name string
		err  *DockerError
		want bool
	}{
		{"404 not found", &DockerError{Status: http.StatusNotFound, Message: `{"message":"No such container: abc123"}`}, true},
		{"podman exec/removal race 500", &DockerError{Status: http.StatusInternalServerError, Message: raceBody}, true},
		{"podman race 500, different casing", &DockerError{Status: http.StatusInternalServerError, Message: `{"message":"No Such Container: ratchet-pod-demo"}`}, true},
		{"500 exec teardown race without the container name", &DockerError{Status: http.StatusInternalServerError, Message: `{"message":"retrieving exec session 818b from container 862f: getting the PID handle for pid 242727: no such process"}`}, false},
		{"500 exec exit file timeout", &DockerError{Status: http.StatusInternalServerError, Message: `{"message":"retrieving exec session 818b from container 862f: timed out waiting for file /run/user/1000/containers/overlay-containers/862f/exec_pid"}`}, false},
		{"500 engine failure", &DockerError{Status: http.StatusInternalServerError, Message: `{"message":"internal engine error"}`}, false},
		{"409 conflict", &DockerError{Status: http.StatusConflict, Message: `{"message":"conflict"}`}, false},
	} {
		if got := errors.Is(tc.err, ErrNotFound); got != tc.want {
			t.Errorf("%s: errors.Is(err, ErrNotFound) = %v, want %v (%v)", tc.name, got, tc.want, tc.err)
		}
	}

	// End to end through the client: the race 500 on an exec inspect and on
	// a container removal both read as "already gone".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/exec/"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, raceBody)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, raceBody)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/containers/"):
			http.NotFound(w, r)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()
	m, err := NewManager(config.Config{DockerHost: srv.URL})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx := context.Background()
	if _, err := m.docker.InspectExec(ctx, "818b3e73"); !errors.Is(err, ErrNotFound) {
		t.Errorf("InspectExec race 500 err = %v, want ErrNotFound", err)
	}
	if err := m.docker.RemoveContainer(ctx, "ratchet-pod-demo", true); err != nil {
		t.Errorf("RemoveContainer race 500 err = %v, want nil (already gone)", err)
	}
}

// TestResetPodVMPodmanRemovalErrorWithGoneContainer: a container removal
// racing an exec session can make Podman answer the removal with an error
// even though the container is gone, and the error body need not name the
// missing container (DockerError.Is only classifies the variants that do).
// When the Pod container is really gone the reset succeeds; when the
// container still exists the error surfaces.
func TestResetPodVMPodmanRemovalErrorWithGoneContainer(t *testing.T) {
	const raceBody = `{"cause":"no such process","message":"retrieving exec session 818b3e73 from container 862f2b69: getting the PID handle for pid 242727: no such process","response":500}`
	var mu sync.Mutex
	gone := true
	var removed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
			name := strings.TrimPrefix(r.URL.Path, "/containers/")
			mu.Lock()
			removed = append(removed, name)
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, raceBody)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && strings.HasPrefix(r.URL.Path, "/containers/"):
			mu.Lock()
			isGone := gone
			mu.Unlock()
			if isGone {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"message":"no such container"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":         "862f2b69cf78",
				"State":      map[string]any{"Running": true, "Status": "running"},
				"Config":     map[string]any{"Image": "ratchet-sandbox:latest"},
				"HostConfig": map[string]any{},
			})
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()

	m, err := NewManager(config.Config{DockerHost: srv.URL, SandboxImage: "ratchet-sandbox:latest"})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx := context.Background()
	pod := testPod("infra")

	// The container is gone under the removal error: the reset succeeds.
	gone = true
	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatalf("ResetPodVM with the container gone: %v", err)
	}
	mu.Lock()
	sawPod := slices.Contains(removed, "ratchet-pod-infra")
	mu.Unlock()
	if !sawPod {
		t.Errorf("ResetPodVM never asked to remove ratchet-pod-infra; removals = %v", removed)
	}

	// The removal errors but the container still exists: the error surfaces.
	gone = false
	err = m.ResetPodVM(ctx, pod)
	if err == nil {
		t.Fatal("ResetPodVM with the container still present: err = nil, want the removal error")
	}
	if !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("ResetPodVM err = %v, want the engine's 500", err)
	}
}

// TestServePodTerminalContainerRemovedUnderTerminal: a container removed
// under a running terminal (a reset, an idle reap) makes the terminal's
// follow-up exec inspect fail once its stream ends. When Podman answers that
// race with the 500 DockerError.Is classifies as ErrNotFound, the terminal
// reports ErrTerminalNotRunning instead of surfacing the engine error.
func TestServePodTerminalContainerRemovedUnderTerminal(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("termgone")

	// Boot the container up front so ServePodTerminal's ensure reuses it
	// and runs no boot execs of its own.
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	// The terminal's exec stream ends (the container died under it) and the
	// follow-up inspect answers Podman's removal-race 500.
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, stdin io.Reader, stdout io.Writer) bool {
		return true // serve nothing; the hijacked stream closes
	}
	f.execInspectHook = func(ex *fakeExec) (int, string) {
		if ex.cfg.Tty {
			return http.StatusInternalServerError, `{"cause":"no such container","message":"retrieving exec session 818b from container 862f: no container with ID 862f found in database: no such container","response":500}`
		}
		return 0, ""
	}
	f.mu.Unlock()

	_, _, err := m.ServePodTerminal(ctx, pod, true, "", 24, 80, strings.NewReader(""), io.Discard, nil)
	if !errors.Is(err, model.ErrTerminalNotRunning) {
		t.Fatalf("ServePodTerminal err = %v, want ErrTerminalNotRunning", err)
	}
}

// TestInspectImageEscapesReference verifies GET /images/<name>/json path-
// escapes the reference so slashes, '?' and '#' in a tag or digest never break
// URL parsing.
func TestInspectImageEscapesReference(t *testing.T) {
	var mu sync.Mutex
	var reqURI, rawPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqURI, rawPath = r.RequestURI, r.URL.RawPath
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":     "sha256:abc",
			"Config": map[string]any{},
			"RootFS": map[string]any{"Layers": []string{}},
		})
	}))
	defer srv.Close()

	m, err := NewManager(config.Config{DockerHost: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	image := "registry.example.com/repo?name#tag:latest"
	if _, err := m.docker.InspectImage(context.Background(), image); err != nil {
		t.Fatalf("InspectImage: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := "/images/" + url.PathEscape(image) + "/json"
	if reqURI != want {
		t.Errorf("request URI = %q, want %q", reqURI, want)
	}
	if rawPath != want {
		t.Errorf("URL.RawPath = %q, want %q", rawPath, want)
	}
}

// TestGlobalSkillsBindSELinux verifies the shared read-only skills bind gains
// the SELinux shared content label (,z) only on SELinux hosts.
func TestGlobalSkillsBindSELinux(t *testing.T) {
	if got := globalSkillsBind("/data/skills", false); got != "/data/skills:/opt/ratchet/skills:ro" {
		t.Errorf("globalSkillsBind(false) = %q", got)
	}
	if got := globalSkillsBind("/data/skills", true); got != "/data/skills:/opt/ratchet/skills:ro,z" {
		t.Errorf("globalSkillsBind(true) = %q", got)
	}
}

// TestPodPidsLimit verifies Pod containers get a PidsLimit so a fork-bombing
// bot cannot exhaust the host user's cgroup PID limit.
func TestPodPidsLimit(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("pids")
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-pids"]
	got := c.pidsLimit
	f.mu.Unlock()
	if got != 4096 {
		t.Errorf("Pod PidsLimit = %d, want 4096", got)
	}
}

// TestCryptHelperPidsLimit verifies the crypt helper gets a smaller PidsLimit
// than the Pod, so a misbehaving helper cannot exhaust the PID budget either.
func TestCryptHelperPidsLimit(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	cfg := m.cryptHelperConfig(RuntimeInfo{Kind: "docker"}, testPod("crypt"), "podCID")
	if cfg.HostConfig.PidsLimit != 256 {
		t.Errorf("crypt helper PidsLimit = %d, want 256", cfg.HostConfig.PidsLimit)
	}
}
