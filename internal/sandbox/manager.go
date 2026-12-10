package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	workspaceDir = "/workspace"
	globalSkills = "/opt/ratchet/skills"
	procsDir     = "/workspace/.ratchet/procs"
)

var safeProcID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// Compile-time assertion that SandboxManager satisfies the model interface.
var _ model.SandboxManager = (*SandboxManager)(nil)

// SandboxManager implements model.SandboxManager over a pure-Go Docker client.
type SandboxManager struct {
	docker *DockerClient
	cfg    config.Config

	mu   sync.Mutex
	pods map[string]*podState

	exitCbMu sync.RWMutex
	exitCb   func(model.ProcessExitNotice)

	procSeq atomic.Int64

	reapOnce sync.Once
}

type podState struct {
	mu          sync.Mutex
	pod         model.Pod
	containerID string
	activeTurns int
	idleSince   *time.Time
	jobs        map[string]*bgJob
}

type bgJob struct {
	ProcID       string
	PodID        string
	PodSlug      string
	BotID        string
	Command      string
	LogPath      string
	NotifyOnExit bool
	StartedAt    time.Time
	FinishedAt   *time.Time
	ExitCode     *int
}

// NewManager builds a SandboxManager for the given daemon config.
func NewManager(cfg config.Config) (*SandboxManager, error) {
	dc, err := NewDockerClient(cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	return &SandboxManager{docker: dc, cfg: cfg, pods: map[string]*podState{}}, nil
}

func podKey(pod model.Pod) string {
	if pod.ID != "" {
		return pod.ID
	}
	return pod.Slug
}

func (m *SandboxManager) getPodState(key string) *podState {
	m.mu.Lock()
	defer m.mu.Unlock()
	ps, ok := m.pods[key]
	if !ok {
		ps = &podState{jobs: map[string]*bgJob{}}
		m.pods[key] = ps
	}
	return ps
}

func volumeName(slug string) string    { return "ratchet-ws-" + slug }
func networkName(slug string) string   { return "ratchet-net-" + slug }
func containerName(slug string) string { return "ratchet-pod-" + slug }

// EnsurePodResources boots the pod's volume, network and container on demand.
func (m *SandboxManager) EnsurePodResources(ctx context.Context, pod model.Pod) error {
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod
	_, err := m.ensureLocked(ctx, ps, pod)
	return err
}

// ensureLocked performs the idempotent boot sequence. Caller must hold ps.mu.
func (m *SandboxManager) ensureLocked(ctx context.Context, ps *podState, pod model.Pod) (string, error) {
	slug := pod.Slug
	vol := volumeName(slug)
	netName := networkName(slug)
	cname := containerName(slug)

	// 1. Ensure the persistent workspace volume.
	if err := m.docker.CreateVolume(ctx, vol); err != nil {
		return "", fmt.Errorf("ensure volume: %w", err)
	}

	// 2. Ensure the isolated per-pod bridge network.
	if _, err := m.docker.InspectNetwork(ctx, netName); err != nil {
		if !errors.Is(err, ErrNotFound) {
			return "", fmt.Errorf("inspect network: %w", err)
		}
		if err := m.docker.CreateNetwork(ctx, netName, "bridge", map[string]string{"ratchet.pod": slug}); err != nil {
			return "", fmt.Errorf("create network: %w", err)
		}
	}

	// 3. Reuse the running container if it is still alive.
	if ps.containerID != "" {
		if insp, err := m.docker.InspectContainer(ctx, ps.containerID); err == nil && insp.State.Running {
			return insp.ID, nil
		}
		ps.containerID = ""
	}
	if insp, err := m.docker.InspectContainer(ctx, cname); err == nil {
		if insp.State.Running {
			ps.containerID = insp.ID
			return insp.ID, nil
		}
		// A stopped (but not removed) container would collide on create, so
		// reap it before recreating.
		_ = m.docker.RemoveContainer(ctx, cname, true)
	}

	// 4. Create (pulling the image on 404) and start a fresh container.
	image := pod.SandboxImage
	if image == "" {
		image = m.cfg.SandboxImage
	}
	if image == "" {
		image = "ratchet-sandbox:latest"
	}

	binds := []string{vol + ":/workspace"}
	if m.cfg.GlobalSkillsHostPath != "" {
		binds = append(binds, m.cfg.GlobalSkillsHostPath+":/opt/ratchet/skills:ro")
	}

	cc := ContainerCreateConfig{
		Image:      image,
		Env:        containerEnv(pod),
		WorkingDir: workspaceDir,
		Cmd:        []string{"sleep", "infinity"},
		HostConfig: HostConfig{
			Init:        true,
			NetworkMode: netName,
			Binds:       binds,
		},
	}

	cid, err := m.docker.CreateContainer(ctx, cname, cc)
	if errors.Is(err, ErrNotFound) {
		if perr := m.docker.PullImage(ctx, image); perr != nil {
			return "", fmt.Errorf("pull image %q: %w", image, perr)
		}
		cid, err = m.docker.CreateContainer(ctx, cname, cc)
	}
	if err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	if err := m.docker.StartContainer(ctx, cid); err != nil {
		return "", fmt.Errorf("start container: %w", err)
	}
	ps.containerID = cid

	// 5. Bootstrap the workspace on a fresh boot.
	if err := m.bootstrap(ctx, cid); err != nil {
		return cid, err
	}
	return cid, nil
}

func containerEnv(pod model.Pod) []string {
	env := []string{
		"HOME=/workspace/home",
		"MISE_DATA_DIR=/workspace/home/.local/share/mise",
		"MISE_CONFIG_DIR=/workspace/home/.config/mise",
		"MISE_CACHE_DIR=/workspace/home/.cache/mise",
		"MISE_TRUSTED_CONFIG_PATHS=/workspace",
		"MISE_YES=1",
		"NPM_CONFIG_PREFIX=/workspace/home/.local",
		"GOPATH=/workspace/home/go",
		"CARGO_HOME=/workspace/home/.cargo",
		"PATH=/workspace/home/.local/share/mise/shims:/workspace/home/.local/bin:/workspace/home/go/bin:/workspace/home/.cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	return append(env, sortedEnv(pod.Env)...)
}

func sortedEnv(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

func (m *SandboxManager) bootstrap(ctx context.Context, containerID string) error {
	script := "mkdir -p /workspace/home/.ssh /workspace/home/.docker/contexts /workspace/home/.config/mise " +
		"/workspace/home/.local/bin /workspace/home/.local/share/mise/shims " +
		"/workspace/projects /workspace/skills /workspace/bots /workspace/etc " +
		"/workspace/.ratchet/procs && chmod 700 /workspace/home/.ssh ; " +
		"if command -v mise >/dev/null 2>&1 && test -f /workspace/home/.config/mise/config.toml; then mise reshim >/dev/null 2>&1 || true; fi ; " +
		"if test -x /workspace/etc/bootstrap.sh; then /workspace/etc/bootstrap.sh; fi"
	stdout, stderr, code, err := m.execInContainer(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"bash", "-c", script},
	}, false)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("bootstrap failed (exit %d): %s%s", code, stdout, stderr)
	}
	return nil
}

// execInContainer creates and starts an exec. When detach is false the stdout,
// stderr and exit code of the (attached) process are returned.
func (m *SandboxManager) execInContainer(ctx context.Context, containerID string, cfg ExecConfig, detach bool) (stdout, stderr string, exitCode int, err error) {
	execID, err := m.docker.CreateExec(ctx, containerID, cfg)
	if err != nil {
		return "", "", 0, err
	}
	if detach {
		return "", "", 0, m.docker.StartExecDetached(ctx, execID)
	}
	so, se, code, err := m.docker.StartExecAttached(ctx, execID, nil)
	return string(so), string(se), code, err
}

// RunBash executes a command in the pod, foregrounding fast commands and
// auto-backgrounding those that exceed wait_seconds (or background: true).
func (m *SandboxManager) RunBash(ctx context.Context, req model.BashRequest) (model.BashResult, error) {
	if podKey(req.Pod) == "" {
		return model.BashResult{}, errors.New("sandbox: pod id/slug required")
	}
	ps := m.getPodState(podKey(req.Pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = req.Pod

	containerID, err := m.ensureLocked(ctx, ps, req.Pod)
	if err != nil {
		return model.BashResult{}, err
	}

	cwd := req.Cwd
	if cwd == "" {
		cwd = workspaceDir
	}
	waitSecs := req.WaitSeconds
	if waitSecs <= 0 {
		waitSecs = 30
	}

	procID := fmt.Sprintf("p%d", m.procSeq.Add(1))
	logPath := procsDir + "/" + procID + ".log"
	pidPath := procsDir + "/" + procID + ".pid"
	exitPath := procsDir + "/" + procID + ".exit"

	env := sortedEnv(req.Pod.Env)
	env = append(env, sortedEnv(req.BotEnv)...)
	env = append(env,
		"RATCHET_CMD="+req.Command,
		"RATCHET_LOG="+logPath,
		"RATCHET_PID="+pidPath,
		"RATCHET_EXIT="+exitPath,
	)

	wrapper := `setsid bash -c '( eval "$RATCHET_CMD" ) > "$RATCHET_LOG" 2>&1; ec=$?; echo $ec > "$RATCHET_EXIT"' & echo $! > "$RATCHET_PID"`

	if _, _, _, err := m.execInContainer(ctx, containerID, ExecConfig{
		Env:        env,
		WorkingDir: cwd,
		Cmd:        []string{"bash", "-c", wrapper},
	}, true); err != nil {
		return model.BashResult{}, err
	}

	if req.Background {
		m.trackJob(ps, &bgJob{
			ProcID:       procID,
			PodID:        req.Pod.ID,
			PodSlug:      req.Pod.Slug,
			BotID:        req.BotID,
			Command:      req.Command,
			LogPath:      logPath,
			NotifyOnExit: req.NotifyOnExit,
			StartedAt:    time.Now(),
		})
		return model.BashResult{Backgrounded: true, ProcID: procID, LogPath: logPath}, nil
	}

	// Foreground: poll for the exit receipt up to wait_seconds.
	deadline := time.Now().Add(time.Duration(waitSecs) * time.Second)
	for {
		exitContent, err := m.readFileRaw(ctx, containerID, exitPath)
		if err != nil {
			return model.BashResult{}, err
		}
		if strings.TrimSpace(exitContent) != "" {
			code, _ := strconv.Atoi(strings.TrimSpace(exitContent))
			logContent, _ := m.readFileRaw(ctx, containerID, logPath)
			m.cleanupProcs(ctx, containerID, logPath, pidPath, exitPath)
			return model.BashResult{Backgrounded: false, Output: logContent, ExitCode: code}, nil
		}
		if time.Now().After(deadline) {
			partial, _ := m.readFileRaw(ctx, containerID, logPath)
			m.trackJob(ps, &bgJob{
				ProcID:       procID,
				PodID:        req.Pod.ID,
				PodSlug:      req.Pod.Slug,
				BotID:        req.BotID,
				Command:      req.Command,
				LogPath:      logPath,
				NotifyOnExit: req.NotifyOnExit,
				StartedAt:    time.Now(),
			})
			return model.BashResult{Backgrounded: true, ProcID: procID, LogPath: logPath, Output: partial}, nil
		}
		select {
		case <-ctx.Done():
			return model.BashResult{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (m *SandboxManager) trackJob(ps *podState, job *bgJob) {
	ps.jobs[job.ProcID] = job
}

// readFileRaw cats a file inside the container, returning empty when missing.
func (m *SandboxManager) readFileRaw(ctx context.Context, containerID, path string) (string, error) {
	stdout, _, code, err := m.execInContainer(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"cat", path},
	}, false)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", nil
	}
	return stdout, nil
}

func (m *SandboxManager) cleanupProcs(ctx context.Context, containerID string, paths ...string) {
	args := append([]string{"rm", "-f"}, paths...)
	_, _, _, _ = m.execInContainer(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          args,
	}, false)
}

// ManageProcess lists, tails, or kills tracked background processes.
func (m *SandboxManager) ManageProcess(ctx context.Context, pod model.Pod, action, procID string, tailLines int) (string, error) {
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod

	switch action {
	case "list":
		return m.listProcessesLocked(ctx, ps)
	case "logs":
		return m.logsLocked(ctx, ps, pod, procID, tailLines)
	case "kill":
		return "", m.killLocked(ctx, ps, pod, procID)
	default:
		return "", fmt.Errorf("sandbox: unknown manage_process action %q", action)
	}
}

func (m *SandboxManager) listProcessesLocked(ctx context.Context, ps *podState) (string, error) {
	var lines []string
	procIDs := make([]string, 0, len(ps.jobs))
	for id := range ps.jobs {
		procIDs = append(procIDs, id)
	}
	sort.Strings(procIDs)
	for _, id := range procIDs {
		j := ps.jobs[id]
		state := "running"
		if j.FinishedAt != nil {
			code := -1
			if j.ExitCode != nil {
				code = *j.ExitCode
			}
			state = fmt.Sprintf("exited(%d)", code)
		}
		lines = append(lines, fmt.Sprintf("%s\t%s\t%s\t%s", j.ProcID, j.Command, state, j.LogPath))
	}
	if ps.containerID != "" {
		if top, err := m.docker.ContainerTop(ctx, ps.containerID); err == nil {
			for _, p := range userProcesses(top) {
				lines = append(lines, fmt.Sprintf("pid\t%d\t%s", p.PID, p.Command))
			}
		}
	}
	return strings.Join(lines, "\n"), nil
}

func (m *SandboxManager) logsLocked(ctx context.Context, ps *podState, pod model.Pod, procID string, tailLines int) (string, error) {
	if procID == "" || !safeProcID.MatchString(procID) {
		return "", fmt.Errorf("sandbox: invalid proc_id %q", procID)
	}
	if tailLines <= 0 {
		tailLines = 100
	}
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return "", err
	}
	logPath := procsDir + "/" + procID + ".log"
	stdout, stderr, code, err := m.execInContainer(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"tail", "-n", strconv.Itoa(tailLines), logPath},
	}, false)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("sandbox: no log for %s: %s", procID, stderr)
	}
	return stdout, nil
}

func (m *SandboxManager) killLocked(ctx context.Context, ps *podState, pod model.Pod, procID string) error {
	if procID == "" || !safeProcID.MatchString(procID) {
		return fmt.Errorf("sandbox: invalid proc_id %q", procID)
	}
	if ps.containerID == "" {
		return errors.New("sandbox: pod container is not running")
	}
	insp, err := m.docker.InspectContainer(ctx, ps.containerID)
	if err != nil || !insp.State.Running {
		return errors.New("sandbox: pod container is not running")
	}
	pidPath := procsDir + "/" + procID + ".pid"
	pidStr, err := m.readFileRaw(ctx, ps.containerID, pidPath)
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil || pid <= 0 {
		return fmt.Errorf("sandbox: no pid for %s", procID)
	}
	cmd := fmt.Sprintf("kill -TERM -%d 2>/dev/null || kill -TERM %d 2>/dev/null", pid, pid)
	_, _, _, err = m.execInContainer(ctx, ps.containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"sh", "-c", cmd},
	}, false)
	return err
}

// ReadFile returns line-numbered text from /workspace or /opt/ratchet/skills.
func (m *SandboxManager) ReadFile(ctx context.Context, pod model.Pod, path string, startLine, endLine int) (string, error) {
	clean, err := validatePath(path, workspaceDir, globalSkills)
	if err != nil {
		return "", err
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return "", err
	}
	content, err := m.readFileRaw(ctx, containerID, clean)
	if err != nil {
		return "", err
	}
	return lineRange(content, startLine, endLine), nil
}

// ReadFileBytes reads raw bytes (e.g. PNG/JPEG) from a /workspace file without
// trimming or newline conversion. It requests maxBytes+1 bytes so an oversized
// file is detected and rejected rather than silently truncated.
func (m *SandboxManager) ReadFileBytes(ctx context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return nil, err
	}
	execID, err := m.docker.CreateExec(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"sh", "-c", `test -f "$1" && head -c "$2" "$1"`, "sh", clean, strconv.Itoa(maxBytes + 1)},
	})
	if err != nil {
		return nil, err
	}
	stdout, stderr, code, err := m.docker.StartExecAttached(ctx, execID, nil)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("sandbox: read %s failed (exit %d): %s", path, code, string(stderr))
	}
	data := stdout // raw bytes, preserved 1:1 (no whitespace/newline trimming)
	if len(data) > maxBytes {
		return nil, fmt.Errorf("sandbox: file %s exceeds %d bytes", path, maxBytes)
	}
	return data, nil
}

// WriteFile writes content under /workspace, streaming it over exec stdin.
func (m *SandboxManager) WriteFile(ctx context.Context, pod model.Pod, path, content string) error {
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return err
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return err
	}
	return m.writeFileRaw(ctx, containerID, clean, content)
}

// WriteFileBytesIfActive writes raw bytes to a /workspace file only when the
// pod container is already running (never booting a reaped container). It
// returns false when the pod is inactive.
func (m *SandboxManager) WriteFileBytesIfActive(ctx context.Context, pod model.Pod, path string, data []byte) (bool, error) {
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return false, err
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.containerID == "" {
		return false, nil
	}
	insp, err := m.docker.InspectContainer(ctx, ps.containerID)
	if errors.Is(err, ErrNotFound) {
		ps.containerID = ""
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !insp.State.Running {
		ps.containerID = ""
		return false, nil
	}

	dir := filepath.Dir(clean)
	if _, _, _, err := m.execInContainer(ctx, ps.containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"mkdir", "-p", dir},
	}, false); err != nil {
		return false, err
	}
	execID, err := m.docker.CreateExec(ctx, ps.containerID, ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"sh", "-c", `exec cat > "$1"`, "sh", clean},
	})
	if err != nil {
		return false, err
	}
	_, stderr, code, err := m.docker.StartExecAttached(ctx, execID, bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	if code != 0 {
		return false, fmt.Errorf("sandbox: write %s failed (exit %d): %s", clean, code, string(stderr))
	}
	return true, nil
}

// EditFile replaces all occurrences of target in a /workspace file.
func (m *SandboxManager) EditFile(ctx context.Context, pod model.Pod, path, target, replacement string) error {
	if target == "" {
		return errors.New("sandbox: edit_file target is empty")
	}
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return err
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return err
	}
	current, err := m.readFileRaw(ctx, containerID, clean)
	if err != nil {
		return err
	}
	if !strings.Contains(current, target) {
		return fmt.Errorf("sandbox: edit_file target not found in %s", path)
	}
	return m.writeFileAtomic(ctx, containerID, clean, strings.ReplaceAll(current, target, replacement))
}

func (m *SandboxManager) writeFileRaw(ctx context.Context, containerID, path, content string) error {
	dir := filepath.Dir(path)
	if _, _, _, err := m.execInContainer(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"mkdir", "-p", dir},
	}, false); err != nil {
		return err
	}
	execID, err := m.docker.CreateExec(ctx, containerID, ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"sh", "-c", `exec cat > "$1"`, "sh", path},
	})
	if err != nil {
		return err
	}
	_, stderr, code, err := m.docker.StartExecAttached(ctx, execID, strings.NewReader(content))
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("sandbox: write %s failed (exit %d): %s", path, code, stderr)
	}
	return nil
}

func (m *SandboxManager) writeFileAtomic(ctx context.Context, containerID, path, content string) error {
	tmp := fmt.Sprintf("%s.ratchet-tmp-%d", path, time.Now().UnixNano())
	if err := m.writeFileRaw(ctx, containerID, tmp, content); err != nil {
		return err
	}
	_, stderr, code, err := m.execInContainer(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"mv", "-f", tmp, path},
	}, false)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("sandbox: atomic move failed: %s", stderr)
	}
	return nil
}

// ReadRawFileIfActive reads a raw file only when the pod container is running.
func (m *SandboxManager) ReadRawFileIfActive(ctx context.Context, pod model.Pod, path string) (string, bool, error) {
	clean, err := validatePath(path, workspaceDir, globalSkills)
	if err != nil {
		return "", false, err
	}
	insp, err := m.docker.InspectContainer(ctx, containerName(pod.Slug))
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !insp.State.Running {
		return "", false, nil
	}
	content, err := m.readFileRaw(ctx, insp.ID, clean)
	if err != nil {
		return "", false, err
	}
	return content, true, nil
}

// ListPodSkillFilesIfActive lists pod/bot SKILL.md files without booting a reaped pod.
func (m *SandboxManager) ListPodSkillFilesIfActive(ctx context.Context, pod model.Pod, botName string) ([]model.SkillFileEntry, bool, error) {
	insp, err := m.docker.InspectContainer(ctx, containerName(pod.Slug))
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !insp.State.Running {
		return nil, false, nil
	}

	roots := []string{"/workspace/skills", "/workspace/bots/" + botName + "/skills"}
	args := append([]string{"find"}, roots...)
	args = append(args, "-name", "SKILL.md", "-type", "f")
	stdout, _, code, err := m.execInContainer(ctx, insp.ID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          args,
	}, false)
	if err != nil {
		return nil, true, err
	}
	if code != 0 {
		return nil, true, nil
	}

	var entries []model.SkillFileEntry
	for _, p := range strings.Split(strings.TrimSpace(stdout), "\n") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		content, _ := m.readFileRaw(ctx, insp.ID, p)
		scope := "pod"
		if strings.HasPrefix(p, "/workspace/bots/") {
			scope = "bot"
		}
		entries = append(entries, model.SkillFileEntry{Scope: scope, SandboxPath: p, Content: content})
	}
	return entries, true, nil
}

// PodStatus reports the live container state of a pod without booting it.
func (m *SandboxManager) PodStatus(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	st := model.PodVMStatus{
		PodID:         pod.ID,
		PodSlug:       pod.Slug,
		State:         "reaped",
		ContainerName: containerName(pod.Slug),
	}
	image := pod.SandboxImage
	if image == "" {
		image = m.cfg.SandboxImage
	}
	st.Image = image

	insp, err := m.docker.InspectContainer(ctx, containerName(pod.Slug))
	if errors.Is(err, ErrNotFound) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.ContainerID = insp.ID
	if !insp.State.Running {
		return st, nil
	}

	userProcs := 0
	var procs []model.ProcessInfo
	if top, err := m.docker.ContainerTop(ctx, insp.ID); err == nil {
		userProcs = countUserProcs(top)
		procs = processesFromTop(top)
	}
	st.UserProcs = userProcs
	st.Processes = procs

	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	ps.pod = pod
	ps.containerID = insp.ID
	st.ActiveTurns = ps.activeTurns
	if ps.activeTurns > 0 || userProcs > 0 {
		st.State = "active"
		ps.idleSince = nil
	} else if ps.idleSince == nil {
		now := time.Now()
		ps.idleSince = &now
		st.State = "idle_grace"
	} else {
		st.State = "idle_grace"
	}
	st.IdleSince = ps.idleSince
	ps.mu.Unlock()
	return st, nil
}

// ResetPodVM removes the stateless container, preserving the workspace volume.
func (m *SandboxManager) ResetPodVM(ctx context.Context, pod model.Pod) error {
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod

	if err := m.docker.RemoveContainer(ctx, containerName(pod.Slug), true); err != nil {
		return err
	}
	if ps.containerID != "" {
		_ = m.docker.RemoveContainer(ctx, ps.containerID, true)
	}
	ps.containerID = ""
	ps.idleSince = nil
	for _, j := range ps.jobs {
		if j.FinishedAt == nil {
			code := 137
			j.ExitCode = &code
			now := time.Now()
			j.FinishedAt = &now
		}
	}
	return nil
}

// RemovePodResources tears down a pod's container/network (and optionally volume).
func (m *SandboxManager) RemovePodResources(ctx context.Context, pod model.Pod, removeVolume bool) error {
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.pod = pod

	_ = m.docker.RemoveContainer(ctx, containerName(pod.Slug), true)
	if ps.containerID != "" {
		_ = m.docker.RemoveContainer(ctx, ps.containerID, true)
	}
	_ = m.docker.RemoveNetwork(ctx, networkName(pod.Slug))
	if removeVolume {
		_ = m.docker.RemoveVolume(ctx, volumeName(pod.Slug))
	}
	ps.containerID = ""
	ps.idleSince = nil
	ps.jobs = map[string]*bgJob{}
	return nil
}

func (m *SandboxManager) BeginTurn(podID string) {
	ps := m.getPodState(podID)
	ps.mu.Lock()
	ps.activeTurns++
	ps.idleSince = nil
	ps.mu.Unlock()
}

func (m *SandboxManager) EndTurn(podID string) {
	ps := m.getPodState(podID)
	ps.mu.Lock()
	if ps.activeTurns > 0 {
		ps.activeTurns--
	}
	ps.mu.Unlock()
}

func (m *SandboxManager) SetExitCallback(fn func(model.ProcessExitNotice)) {
	m.exitCbMu.Lock()
	m.exitCb = fn
	m.exitCbMu.Unlock()
}

func (m *SandboxManager) fireExit(n model.ProcessExitNotice) {
	m.exitCbMu.RLock()
	cb := m.exitCb
	m.exitCbMu.RUnlock()
	if cb != nil {
		cb(n)
	}
}

// StartReaper launches the background job monitor and per-pod reaper loops.
func (m *SandboxManager) StartReaper(ctx context.Context) {
	m.reapOnce.Do(func() {
		go m.reaperLoop(ctx)
	})
}

func (m *SandboxManager) reaperLoop(ctx context.Context) {
	reapInterval := time.Duration(m.cfg.ReaperIntervalS) * time.Second
	if reapInterval <= 0 {
		reapInterval = 30 * time.Second
	}
	reapT := time.NewTicker(reapInterval)
	monT := time.NewTicker(time.Second)
	defer reapT.Stop()
	defer monT.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-monT.C:
			m.monitorPass(ctx)
		case <-reapT.C:
			m.reapPass(ctx)
		}
	}
}

// monitorPass polls tracked background jobs and fires exit callbacks once.
func (m *SandboxManager) monitorPass(ctx context.Context) {
	m.mu.Lock()
	states := make([]*podState, 0, len(m.pods))
	for _, ps := range m.pods {
		states = append(states, ps)
	}
	m.mu.Unlock()

	for _, ps := range states {
		ps.mu.Lock()
		if ps.containerID == "" {
			ps.mu.Unlock()
			continue
		}
		cid := ps.containerID
		var notices []model.ProcessExitNotice
		for _, job := range ps.jobs {
			if job.FinishedAt != nil {
				continue
			}
			exitContent, err := m.readFileRaw(ctx, cid, procsDir+"/"+job.ProcID+".exit")
			if err != nil || strings.TrimSpace(exitContent) == "" {
				continue
			}
			code, _ := strconv.Atoi(strings.TrimSpace(exitContent))
			now := time.Now()
			job.ExitCode = &code
			job.FinishedAt = &now
			if job.NotifyOnExit {
				tail, _ := m.readFileRaw(ctx, cid, job.LogPath)
				notices = append(notices, model.ProcessExitNotice{
					PodID:      job.PodID,
					PodSlug:    job.PodSlug,
					BotID:      job.BotID,
					ProcID:     job.ProcID,
					Command:    job.Command,
					ExitCode:   code,
					LogPath:    job.LogPath,
					TailOutput: tail,
					FinishedAt: now,
				})
			}
		}
		ps.mu.Unlock()

		for _, n := range notices {
			m.fireExit(n)
		}
	}
}

// reapPass evaluates each known pod and reaps idle containers.
func (m *SandboxManager) reapPass(ctx context.Context) {
	m.mu.Lock()
	states := make([]*podState, 0, len(m.pods))
	for _, ps := range m.pods {
		states = append(states, ps)
	}
	m.mu.Unlock()

	for _, ps := range states {
		m.reapPod(ctx, ps)
	}
}

func (m *SandboxManager) reapPod(ctx context.Context, ps *podState) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.containerID == "" {
		return
	}
	cid := ps.containerID
	top, err := m.docker.ContainerTop(ctx, cid)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			ps.containerID = ""
			ps.idleSince = nil
		}
		return
	}
	userProcs := countUserProcs(top)
	if ps.activeTurns > 0 || userProcs > 0 {
		ps.idleSince = nil
		return
	}
	if ps.idleSince == nil {
		now := time.Now()
		ps.idleSince = &now
		return
	}
	dur := time.Duration(ps.pod.IdleReapSeconds) * time.Second
	if ps.pod.IdleReapSeconds <= 0 {
		dur = time.Duration(m.cfg.DefaultIdleReapS) * time.Second
	}
	if time.Since(*ps.idleSince) >= dur {
		_ = m.docker.RemoveContainer(ctx, cid, true)
		ps.containerID = ""
		ps.idleSince = nil
	}
}

// countUserProcs counts processes other than PID 1 (tini/docker-init) and the
// root `sleep infinity` anchor.
func countUserProcs(top *ContainerTopResponse) int {
	pidIdx, cmdIdx := -1, -1
	for i, t := range top.Titles {
		switch strings.ToUpper(t) {
		case "PID":
			pidIdx = i
		case "CMD", "COMMAND":
			cmdIdx = i
		}
	}
	if pidIdx < 0 || cmdIdx < 0 {
		return 0
	}
	count := 0
	for _, p := range top.Processes {
		need := pidIdx
		if cmdIdx > need {
			need = cmdIdx
		}
		if len(p) <= need {
			continue
		}
		pid := strings.TrimSpace(p[pidIdx])
		cmd := strings.TrimSpace(p[cmdIdx])
		if pid == "1" {
			continue
		}
		if cmd == "sleep infinity" {
			continue
		}
		count++
	}
	return count
}

func userProcesses(top *ContainerTopResponse) []model.ProcessInfo {
	pidIdx, cmdIdx := -1, -1
	for i, t := range top.Titles {
		switch strings.ToUpper(t) {
		case "PID":
			pidIdx = i
		case "CMD", "COMMAND":
			cmdIdx = i
		}
	}
	var out []model.ProcessInfo
	for _, p := range top.Processes {
		need := pidIdx
		if cmdIdx > need {
			need = cmdIdx
		}
		if pidIdx < 0 || cmdIdx < 0 || len(p) <= need {
			continue
		}
		pid := strings.TrimSpace(p[pidIdx])
		cmd := strings.TrimSpace(p[cmdIdx])
		if pid == "1" || cmd == "sleep infinity" {
			continue
		}
		pi := 0
		if n, err := strconv.Atoi(pid); err == nil {
			pi = n
		}
		out = append(out, model.ProcessInfo{PID: pi, Command: cmd, Running: true})
	}
	return out
}

func processesFromTop(top *ContainerTopResponse) []model.ProcessInfo {
	pidIdx, cmdIdx := -1, -1
	for i, t := range top.Titles {
		switch strings.ToUpper(t) {
		case "PID":
			pidIdx = i
		case "CMD", "COMMAND":
			cmdIdx = i
		}
	}
	var out []model.ProcessInfo
	for _, p := range top.Processes {
		need := pidIdx
		if cmdIdx > need {
			need = cmdIdx
		}
		if pidIdx < 0 || cmdIdx < 0 || len(p) <= need {
			continue
		}
		pid := strings.TrimSpace(p[pidIdx])
		cmd := strings.TrimSpace(p[cmdIdx])
		pi := 0
		if n, err := strconv.Atoi(pid); err == nil {
			pi = n
		}
		out = append(out, model.ProcessInfo{PID: pi, Command: cmd, Running: true})
	}
	return out
}

// validatePath cleans p and requires it to stay inside one of roots.
func validatePath(p string, roots ...string) (string, error) {
	c := filepath.Clean(p)
	if !filepath.IsAbs(c) {
		return "", fmt.Errorf("sandbox: path must be absolute: %q", p)
	}
	for _, root := range roots {
		if pathWithin(c, root) {
			return c, nil
		}
	}
	return "", fmt.Errorf("sandbox: path %q escapes allowed roots", p)
}

func pathWithin(p, root string) bool {
	rp := filepath.Clean(root)
	if p == rp {
		return true
	}
	rel, err := filepath.Rel(rp, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func lineRange(content string, startLine, endLine int) string {
	if content == "" {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	start := startLine
	if start <= 0 {
		start = 1
	}
	end := endLine
	if end <= 0 {
		end = len(lines)
	}
	if start > len(lines) {
		return ""
	}
	if end > len(lines) {
		end = len(lines)
	}
	if start > end {
		return ""
	}
	var sb strings.Builder
	for i := start; i <= end; i++ {
		if i > start {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "%d: %s", i, lines[i-1])
	}
	return sb.String()
}
