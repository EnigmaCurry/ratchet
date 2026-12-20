package sandbox

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestCleanUserExecShape (backlog #118): cleanUserExec runs argv through
// /usr/bin/env -i with the fixed PATH and the sandbox HOME, as the sandbox
// user, with userExecEnv for env itself, keeping ec's other fields.
func TestCleanUserExecShape(t *testing.T) {
	ec := cleanUserExec(ExecConfig{AttachStdout: true, WorkingDir: "/workspace", User: "0:0", Env: []string{"PATH=/workspace/home/.local/bin"}},
		[]string{"A=1"}, "sh", "-c", "echo hi")
	want := []string{"/usr/bin/env", "-i", rootExecPath, sandboxHomeEnv, "A=1", "sh", "-c", "echo hi"}
	if !slices.Equal(ec.Cmd, want) {
		t.Fatalf("Cmd = %q, want %q", ec.Cmd, want)
	}
	if ec.User != sandboxUserSpec || !slices.Equal(ec.Env, userExecEnv) || !ec.AttachStdout || ec.WorkingDir != "/workspace" {
		t.Fatalf("exec = %+v", ec)
	}
}

// TestPodScanEnv: the binaries scan lists the container's PATH and
// MISE_DATA_DIR, each overridden by the Pod's Env, with mise's default.
func TestPodScanEnv(t *testing.T) {
	p, md := podScanEnv([]string{"PATH=/a:/b", "X=1"}, nil)
	if p != "/a:/b" || md != "/workspace/home/.local/share/mise" {
		t.Fatalf("got %q %q", p, md)
	}
	p, md = podScanEnv([]string{"PATH=/a", "MISE_DATA_DIR=/m"}, []string{"PATH=/c"})
	if p != "/c" || md != "/m" {
		t.Fatalf("got %q %q", p, md)
	}
}

// TestServerExecsUseCleanEnvOnFake: the server-side execs the fake sees
// (listing, stat, workspace ops, top, terminal check) are created as
// cleanUserExec commands, never with a bare interpreter as Cmd[0].
func TestServerExecsUseCleanEnvOnFake(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pod := model.Pod{ID: "pod-clean", Slug: "clean"}
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	before := len(f.rawExecs)
	f.mu.Unlock()
	_, _ = m.ListWorkspaceDir(ctx, pod, "/workspace")
	_, _ = m.StatWorkspaceFile(ctx, pod, "/workspace/x")
	_, _ = m.DeleteWorkspacePaths(ctx, pod, []string{"/workspace/x"})
	_, _ = m.PodTop(ctx, pod)
	_, _ = m.PodTerminalActive(ctx, pod)
	f.mu.Lock()
	raws := append([]ExecConfig(nil), f.rawExecs[before:]...)
	f.mu.Unlock()
	if len(raws) == 0 {
		t.Fatal("no execs recorded")
	}
	for _, ec := range raws {
		if len(ec.Cmd) == 0 || !strings.HasPrefix(ec.Cmd[0], "/") {
			t.Errorf("exec with a PATH-resolved Cmd[0]: %q", ec.Cmd)
		}
	}
}
