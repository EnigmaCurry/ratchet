package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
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
	if err := mgr.docker.UpdateContainerResources(ctx, "cid-podman-1", ContainerResourcesUpdate{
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
