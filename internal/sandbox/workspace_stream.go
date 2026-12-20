package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Exit codes used by workspaceStreamPy.
const (
	workspaceStreamExitInvalid    = 40
	workspaceStreamExitOutside    = 43
	workspaceStreamExitNotFound   = 44
	workspaceStreamExitNotRegular = 45
)

// workspaceStreamChunk is the read/write chunk size used inside the container
// when streaming a byte range of a workspace file.
const workspaceStreamChunk = 64 << 10

// workspaceStreamHeader is written to stdout by the "read" op once the file has
// been validated and opened, before any file bytes. Receiving it lets the Go
// side return a clean error (and HTTP status) when validation fails instead
// of committing a response and streaming nothing.
const workspaceStreamHeader = "OK\n"

// workspaceStreamPy stats or streams a single regular file strictly inside the
// workspace root as UID 1000. It runs inside the Pod container so encrypted
// Pods (FUSE gocryptfs /workspace) are read through the decrypted mount.
//
//	python3 -c <script> stat <root> <path>
//	python3 -c <script> read <root> <path> <offset> <length>
//
// Paths are resolved with realpath and must stay inside the (resolved) root,
// so symlinks escaping the workspace are rejected. "stat" prints a JSON object;
// "read" prints workspaceStreamHeader followed by at most <length> bytes
// starting at <offset>, in 64 KiB chunks, never buffering the whole file.
const workspaceStreamPy = `
import json, os, stat, sys

EXIT_INVALID = 40
EXIT_OUTSIDE = 43
EXIT_NOT_FOUND = 44
EXIT_NOT_REGULAR = 45
CHUNK = 65536

def fail(code, msg):
    sys.stderr.write(msg + "\n")
    sys.stderr.flush()
    os._exit(code)

argv = sys.argv[1:]
if len(argv) < 3:
    fail(EXIT_INVALID, "usage: stat|read root path [offset length]")
op, root, raw = argv[0], argv[1], argv[2]
if not root or not os.path.isabs(root):
    fail(EXIT_INVALID, "workspace root must be absolute")
root = os.path.normpath(root)
if not raw or not os.path.isabs(raw):
    fail(EXIT_INVALID, f"path {raw!r} must be absolute")
norm = os.path.normpath(raw)
root_prefix = "/" if root == "/" else root + "/"
if norm != root and not norm.startswith(root_prefix):
    fail(EXIT_OUTSIDE, f"path {raw} resolves outside /workspace")
if not os.path.lexists(norm):
    fail(EXIT_NOT_FOUND, f"file {raw} not found")
root_real = os.path.realpath(root)
root_real_prefix = "/" if root_real == "/" else root_real + "/"
real = os.path.realpath(norm)
if real != root_real and not real.startswith(root_real_prefix):
    fail(EXIT_OUTSIDE, f"path {raw} resolves outside /workspace")
try:
    st = os.stat(real)
except FileNotFoundError:
    fail(EXIT_NOT_FOUND, f"file {raw} not found")
except OSError as exc:
    fail(EXIT_INVALID, f"stat {raw}: {exc}")

if op == "stat":
    if stat.S_ISDIR(st.st_mode):
        json.dump({"dir": True}, sys.stdout)
        sys.exit(0)
    if not stat.S_ISREG(st.st_mode):
        fail(EXIT_NOT_REGULAR, f"path {raw} is not a regular file")
    json.dump({"dir": False, "size": st.st_size, "mtime_ns": st.st_mtime_ns}, sys.stdout)
    sys.exit(0)

if op != "read":
    fail(EXIT_INVALID, f"unsupported op {op!r}")
if len(argv) < 5:
    fail(EXIT_INVALID, "read requires offset and length")
try:
    offset = int(argv[3])
    length = int(argv[4])
except ValueError:
    fail(EXIT_INVALID, "offset and length must be integers")
if offset < 0 or length < 0:
    fail(EXIT_INVALID, "offset and length must be non-negative")
if not stat.S_ISREG(st.st_mode):
    fail(EXIT_NOT_REGULAR, f"path {raw} is not a regular file")
try:
    fd = os.open(real, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0))
except FileNotFoundError:
    fail(EXIT_NOT_FOUND, f"file {raw} not found")
except OSError as exc:
    fail(EXIT_INVALID, f"open {raw}: {exc}")
if not stat.S_ISREG(os.fstat(fd).st_mode):
    fail(EXIT_NOT_REGULAR, f"path {raw} is not a regular file")

out = sys.stdout.buffer
try:
    out.write(b"OK\n")
    out.flush()
    if offset:
        os.lseek(fd, offset, os.SEEK_SET)
    remaining = length
    while remaining > 0:
        chunk = os.read(fd, min(CHUNK, remaining))
        if not chunk:
            break
        out.write(chunk)
        remaining -= len(chunk)
    out.flush()
except (BrokenPipeError, ConnectionResetError):
    # The reader went away (client closed the tab or seeked): exit quietly.
    os._exit(0)
os._exit(0)
`

func mapWorkspaceStreamExit(path string, code int, stderr string) error {
	detail := strings.TrimSpace(stderr)
	if detail == "" {
		detail = path
	}
	switch code {
	case workspaceStreamExitInvalid, workspaceStreamExitOutside:
		return fmt.Errorf("%w: %s", model.ErrWorkspaceInvalidPath, detail)
	case workspaceStreamExitNotFound:
		return fmt.Errorf("%w: %s: %w", model.ErrWorkspaceNotFound, detail, os.ErrNotExist)
	case workspaceStreamExitNotRegular:
		return fmt.Errorf("%w: %s", model.ErrWorkspaceNotRegularFile, detail)
	default:
		return fmt.Errorf("sandbox: read %s failed (exit %d): %s", path, code, detail)
	}
}

// resolveStreamContainer validates path and returns the Pod's container ID,
// holding the per-Pod mutex only around ensureLocked (like ExportWorkspace7z)
// so long streams never block bot turns or other Pod operations.
func (m *SandboxManager) resolveStreamContainer(ctx context.Context, pod model.Pod, path string) (string, string, error) {
	if strings.ContainsRune(path, 0) {
		return "", "", fmt.Errorf("%w: path contains NUL byte", model.ErrWorkspaceInvalidPath)
	}
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", model.ErrWorkspaceInvalidPath, err)
	}
	ps := m.getPodState(podKey(pod))
	lctx, unlock := ps.lock(ctx)
	ps.pod = pod
	containerID, err := m.ensureLocked(lctx, ps, pod)
	unlock()
	if err != nil {
		return "", "", err
	}
	m.touchPod(pod)
	return clean, containerID, nil
}

type workspaceStatPyResult struct {
	Dir     bool  `json:"dir"`
	Size    int64 `json:"size"`
	MtimeNs int64 `json:"mtime_ns"`
}

// StatWorkspaceFile returns size and modification time metadata for a
// /workspace path without reading its contents. Directories are reported with
// IsDir=true; other non-regular files fail with ErrWorkspaceNotRegularFile.
func (m *SandboxManager) StatWorkspaceFile(ctx context.Context, pod model.Pod, path string) (model.WorkspaceFileStat, error) {
	clean, containerID, err := m.resolveStreamContainer(ctx, pod, path)
	if err != nil {
		return model.WorkspaceFileStat{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	execID, err := m.docker.CreateExec(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "python3", "-I", "-c", workspaceStreamPy, "stat", workspaceDir, clean))
	if err != nil {
		return model.WorkspaceFileStat{}, err
	}
	stdout, stderr, code, err := m.docker.StartExecAttached(ctx, execID, nil)
	if err != nil {
		return model.WorkspaceFileStat{}, err
	}
	if code != 0 {
		return model.WorkspaceFileStat{}, mapWorkspaceStreamExit(clean, code, string(stderr))
	}
	var res workspaceStatPyResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &res); err != nil {
		return model.WorkspaceFileStat{}, fmt.Errorf("sandbox: decode stat for %s: %w", clean, err)
	}
	st := model.WorkspaceFileStat{Path: clean, IsDir: res.Dir}
	if !res.Dir {
		st.Size = res.Size
		st.ModTime = time.Unix(0, res.MtimeNs).UTC()
	}
	return st, nil
}

// OpenWorkspaceFileRange streams bytes [offset, offset+length) of a regular
// /workspace file from inside the Pod container. The returned ReadCloser yields
// at most length bytes (fewer if the file shrank). Closing it, or cancelling
// ctx, tears down the exec attach connection: the in-container reader exits on
// its next write (EPIPE) and the streaming goroutine is joined before Close
// returns, so no goroutines or exec readers leak.
func (m *SandboxManager) OpenWorkspaceFileRange(ctx context.Context, pod model.Pod, path string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("%w: offset and length must be non-negative", model.ErrWorkspaceInvalidPath)
	}
	clean, containerID, err := m.resolveStreamContainer(ctx, pod, path)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	execID, err := m.docker.CreateExec(streamCtx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "python3", "-I", "-c", workspaceStreamPy, "read", workspaceDir, clean,
		strconv.FormatInt(offset, 10), strconv.FormatInt(length, 10)))
	if err != nil {
		cancel()
		return nil, err
	}

	pr, pw := io.Pipe()
	rc := &workspaceRangeReader{pr: pr, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(rc.done)
		stderr := &cappedBuffer{cap: 8 << 10}
		code, err := m.docker.StartExecStream(streamCtx, execID, nil, pw, stderr)
		if err == nil && code != 0 {
			err = mapWorkspaceStreamExit(clean, code, stderr.String())
		}
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()

	hdr := make([]byte, len(workspaceStreamHeader))
	if _, err := io.ReadFull(pr, hdr); err != nil || string(hdr) != workspaceStreamHeader {
		_ = rc.Close()
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = fmt.Errorf("sandbox: unexpected output streaming %s", clean)
		}
		return nil, err
	}
	return rc, nil
}

// workspaceRangeReader is the io.ReadCloser returned by OpenWorkspaceFileRange.
type workspaceRangeReader struct {
	pr     *io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

func (r *workspaceRangeReader) Read(p []byte) (int, error) { return r.pr.Read(p) }

// Close cancels the exec stream, unblocks any pending pipe write, and waits for
// the streaming goroutine to exit. It is safe to call more than once.
func (r *workspaceRangeReader) Close() error {
	r.once.Do(func() {
		r.cancel()
		_ = r.pr.CloseWithError(io.ErrClosedPipe)
		<-r.done
	})
	return nil
}
