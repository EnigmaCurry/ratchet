package sandbox

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestCleanUserExecShape (backlog #118): cleanUserExec runs argv through
// /usr/bin/env -i with the fixed PATH, the sandbox HOME and python3's user
// site and unsafe sys.path[0] turned off, as the sandbox user, with
// userExecEnv for env itself, keeping ec's other fields; WorkingDir defaults
// to /.
func TestCleanUserExecShape(t *testing.T) {
	ec := cleanUserExec(ExecConfig{AttachStdout: true, WorkingDir: "/workspace", User: "0:0", Env: []string{"PATH=/workspace/home/.local/bin"}},
		[]string{"A=1"}, "sh", "-c", "echo hi")
	want := []string{"/usr/bin/env", "-i", rootExecPath, sandboxHomeEnv, "PYTHONNOUSERSITE=1", "PYTHONSAFEPATH=1", "A=1", "sh", "-c", "echo hi"}
	if !slices.Equal(ec.Cmd, want) {
		t.Fatalf("Cmd = %q, want %q", ec.Cmd, want)
	}
	if ec.User != sandboxUserSpec || !slices.Equal(ec.Env, userExecEnv) || !ec.AttachStdout || ec.WorkingDir != "/workspace" {
		t.Fatalf("exec = %+v", ec)
	}
	if ec := cleanUserExec(ExecConfig{}, nil, "true"); ec.WorkingDir != "/" {
		t.Fatalf("default WorkingDir = %q, want /", ec.WorkingDir)
	}
}

// TestPodScanEnv: the binaries scan lists the container's PATH and
// MISE_DATA_DIR and uses its MISE_CONFIG_DIR, each overridden by the Pod's
// Env, with mise's default data dir.
func TestPodScanEnv(t *testing.T) {
	if got, want := podScanEnv([]string{"PATH=/a:/b", "X=1"}, nil), []string{"RATCHET_SCAN_PATH=/a:/b", "MISE_DATA_DIR=/workspace/home/.local/share/mise"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	got := podScanEnv([]string{"PATH=/a", "MISE_DATA_DIR=/m", "MISE_CONFIG_DIR=/workspace/home/.config/mise"}, []string{"PATH=/c", "MISE_CONFIG_DIR=/workspace/etc/mise"})
	if want := []string{"RATCHET_SCAN_PATH=/c", "MISE_DATA_DIR=/m", "MISE_CONFIG_DIR=/workspace/etc/mise"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestServerExecsUseCleanEnvOnFake: the server-side execs the fake sees
// (listing, stat, workspace ops, top, terminal check, bot workspace rename,
// pod helper, shader render) are created as cleanUserExec commands, never
// with a bare interpreter as Cmd[0] (the fake also refuses those).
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
	_ = m.RenameBotWorkspace(ctx, pod, "a", "b")
	if conn, err := m.StartPodHelper(ctx, pod, "pass", nil, nil); err == nil {
		_ = conn.Close()
	}
	_, _ = renderShaderInContainer(ctx, m.docker, m.getPodState(podKey(pod)).containerID, []byte("<html></html>"), 1, 1<<20)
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

// TestListWorkspaceDirShFallbackUsesCleanEnv: when python3 fails, the
// listing's sh fallback is a cleanUserExec command too (the fake refuses a
// PATH-resolved one).
func TestListWorkspaceDirShFallbackUsesCleanEnv(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pod := model.Pod{ID: "pod-clean-sh", Slug: "clean-sh"}
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.pythonHandler = func(cfg ExecConfig, stdin []byte) (string, string, int) {
		return "", "python3: not found", 127
	}
	before := len(f.rawExecs)
	f.mu.Unlock()
	_, _ = m.ListWorkspaceDir(ctx, pod, "/workspace")
	f.mu.Lock()
	raws := append([]ExecConfig(nil), f.rawExecs[before:]...)
	f.mu.Unlock()
	for _, ec := range raws {
		if slices.Contains(ec.Cmd, workspaceListSh) {
			if ec.Cmd[0] != "/usr/bin/env" {
				t.Fatalf("sh fallback exec = %q", ec.Cmd[:3])
			}
			return
		}
	}
	t.Fatal("the sh fallback did not run")
}

// TestBootstrapStagesOnFake (backlog #121): bootstrap's stage B is a
// userShellExec; only stage C, which starts the user's bootstrap.sh, gets
// the bot's env, from the absolute /bin/sh, with its time limit.
func TestBootstrapStagesOnFake(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.EnsurePodResources(ctx, model.Pod{ID: "pod-boot", Slug: "boot"}); err != nil {
		t.Fatal(err)
	}
	var setup, script bool
	for _, ec := range snapshotExecs(f) {
		if _, ok := bootstrapSetupExec(ec); ok {
			setup = true
		}
		if len(ec.Cmd) == 4 && ec.Cmd[0] == "/bin/sh" && ec.Cmd[2] == bootstrapScriptLauncher {
			script = true
			if !slices.Equal(ec.Env, commandEnv(model.Pod{}, nil)) || ec.User != sandboxUserSpec || ec.Cmd[3] != strconv.Itoa(int(bootstrapScriptTimeout/time.Second)) {
				t.Errorf("stage C exec = %+v", ec)
			}
		}
	}
	if !setup || !script {
		t.Fatalf("stage B seen %v, stage C seen %v", setup, script)
	}
}
