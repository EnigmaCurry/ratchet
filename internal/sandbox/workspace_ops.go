package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	workspaceOpExitInvalid  = 40
	workspaceOpExitNotFound = 44
	workspaceOpExitConflict = 49
)

// NormalizeWorkspaceTargetPath validates and normalizes a mutating /workspace/...
// item path (rejecting empty strings, NUL bytes, /workspace itself, path
// traversal outside /workspace, and /workspace/.ratchet or its descendants).
func NormalizeWorkspaceTargetPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: path must be non-empty and contain no NUL bytes", model.ErrWorkspaceInvalidPath)
	}
	if !strings.HasPrefix(raw, workspaceDir+"/") {
		return "", fmt.Errorf("%w: path must be strictly inside /workspace", model.ErrWorkspaceInvalidPath)
	}
	clean := filepath.Clean(raw)
	if clean == workspaceDir || !strings.HasPrefix(clean, workspaceDir+"/") {
		return "", fmt.Errorf("%w: path must stay strictly inside /workspace", model.ErrWorkspaceInvalidPath)
	}
	if clean == "/workspace/.ratchet" || strings.HasPrefix(clean, "/workspace/.ratchet/") {
		return "", fmt.Errorf("%w: /workspace/.ratchet is protected", model.ErrWorkspaceInvalidPath)
	}
	return clean, nil
}

// NormalizeWorkspaceDestDir validates and normalizes a destination directory
// inside /workspace (allowing /workspace itself or /workspace/..., but
// rejecting traversal outside /workspace and /workspace/.ratchet).
func NormalizeWorkspaceDestDir(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: dest_dir must be non-empty and contain no NUL bytes", model.ErrWorkspaceInvalidPath)
	}
	if raw != workspaceDir && !strings.HasPrefix(raw, workspaceDir+"/") {
		return "", fmt.Errorf("%w: dest_dir must be inside /workspace", model.ErrWorkspaceInvalidPath)
	}
	clean := filepath.Clean(raw)
	if clean != workspaceDir && !strings.HasPrefix(clean, workspaceDir+"/") {
		return "", fmt.Errorf("%w: dest_dir must stay inside /workspace", model.ErrWorkspaceInvalidPath)
	}
	if clean == "/workspace/.ratchet" || strings.HasPrefix(clean, "/workspace/.ratchet/") {
		return "", fmt.Errorf("%w: /workspace/.ratchet is protected", model.ErrWorkspaceInvalidPath)
	}
	return clean, nil
}

// ValidateWorkspaceBaseName validates a single clean filename segment for rename.
func ValidateWorkspaceBaseName(newName string) error {
	if newName == "" || strings.TrimSpace(newName) == "" {
		return fmt.Errorf("%w: new_name must be non-empty", model.ErrWorkspaceInvalidPath)
	}
	if newName == "." || newName == ".." {
		return fmt.Errorf("%w: new_name cannot be %q", model.ErrWorkspaceInvalidPath, newName)
	}
	if !utf8.ValidString(newName) {
		return fmt.Errorf("%w: new_name must be valid UTF-8", model.ErrWorkspaceInvalidPath)
	}
	if len(newName) > 255 {
		return fmt.Errorf("%w: new_name exceeds 255 bytes", model.ErrWorkspaceInvalidPath)
	}
	for i := 0; i < len(newName); i++ {
		b := newName[i]
		if b == '/' || b == '\\' || b < 0x20 || b == 0x7f {
			return fmt.Errorf("%w: new_name must be a single filename without path separators or control characters", model.ErrWorkspaceInvalidPath)
		}
	}
	return nil
}

// NormalizeWorkspaceBatchPaths validates a non-empty bounded slice of target
// paths and removes exact duplicates while preserving input order.
func NormalizeWorkspaceBatchPaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w: at least one path is required", model.ErrWorkspaceInvalidPath)
	}
	if len(paths) > model.MaxWorkspaceBatchPaths {
		return nil, fmt.Errorf("%w: batch exceeds maximum of %d paths", model.ErrWorkspaceInvalidPath, model.MaxWorkspaceBatchPaths)
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		clean, err := NormalizeWorkspaceTargetPath(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out, nil
}

// workspaceOpsPy executes confined delete, rename, and move operations inside
// the Pod container as UID 1000 without ever following symlinks outside the
// workspace root.
const workspaceOpsPy = `
import errno, json, os, shutil, stat, sys

EXIT_INVALID = 40
EXIT_NOT_FOUND = 44
EXIT_CONFLICT = 49

def fail(code, msg):
    sys.stderr.write(msg + "\n")
    sys.exit(code)

try:
    req = json.load(sys.stdin)
except Exception as exc:
    fail(EXIT_INVALID, f"invalid request payload: {exc}")

if not isinstance(req, dict):
    fail(EXIT_INVALID, "request payload must be an object")

ws_root = os.path.normpath(req.get("root") or "/workspace")
if not os.path.isabs(ws_root):
    fail(EXIT_INVALID, "workspace root must be absolute")
if not os.path.isdir(ws_root):
    fail(EXIT_NOT_FOUND, f"workspace root {ws_root} does not exist")

ws_real = os.path.realpath(ws_root)
ws_real_prefix = "/" if ws_real == "/" else ws_real + "/"
ws_root_prefix = "/" if ws_root == "/" else ws_root + "/"
ratchet_lex = os.path.join(ws_root, ".ratchet")
ratchet_real = os.path.join(ws_real, ".ratchet")

def is_ratchet_real(rp):
    return rp == ratchet_real or rp.startswith(ratchet_real + "/")

def is_allowed_real(rp):
    if not (rp == ws_real or rp.startswith(ws_real_prefix)):
        return False
    if is_ratchet_real(rp):
        return False
    return True

def check_ancestor_chain(norm_path, include_self=False):
    if not is_allowed_real(os.path.realpath(ws_root)):
        fail(EXIT_INVALID, f"workspace root {ws_root} is invalid")
    rel = norm_path[len(ws_root):].lstrip("/")
    if not rel:
        return
    parts = rel.split("/")
    limit = len(parts) if include_self else len(parts) - 1
    cur = ws_root
    for seg in parts[:limit]:
        cur = os.path.join(cur, seg)
        rp = os.path.realpath(cur)
        if not is_allowed_real(rp):
            fail(EXIT_INVALID, f"path {norm_path} traverses symlink outside {ws_root}")

def clean_item_path(raw):
    if not isinstance(raw, str) or not raw or "\x00" in raw:
        fail(EXIT_INVALID, "path must be a non-empty string without NUL bytes")
    if not raw.startswith(ws_root_prefix):
        fail(EXIT_INVALID, f"path {raw!r} must be inside {ws_root}")
    norm = os.path.normpath(raw)
    if norm == ws_root or not norm.startswith(ws_root_prefix):
        fail(EXIT_INVALID, f"path {raw!r} must stay strictly inside {ws_root}")
    if norm == ratchet_lex or norm.startswith(ratchet_lex + "/"):
        fail(EXIT_INVALID, "cannot modify protected .ratchet directory")
    check_ancestor_chain(norm, include_self=False)
    parent_real = os.path.realpath(os.path.dirname(norm))
    if not is_allowed_real(parent_real):
        fail(EXIT_INVALID, f"parent of {norm} resolves outside {ws_root}")
    resolved_entry = os.path.normpath(os.path.join(parent_real, os.path.basename(norm)))
    if resolved_entry == ws_real or is_ratchet_real(resolved_entry):
        fail(EXIT_INVALID, "cannot modify protected .ratchet directory")
    return norm

def clean_dest_dir(raw):
    if not isinstance(raw, str) or not raw or "\x00" in raw:
        fail(EXIT_INVALID, "dest_dir must be a non-empty string without NUL bytes")
    if raw != ws_root and not raw.startswith(ws_root_prefix):
        fail(EXIT_INVALID, f"dest_dir {raw!r} must be inside {ws_root}")
    norm = os.path.normpath(raw)
    if norm != ws_root and not norm.startswith(ws_root_prefix):
        fail(EXIT_INVALID, f"dest_dir {raw!r} escapes {ws_root}")
    if norm == ratchet_lex or norm.startswith(ratchet_lex + "/"):
        fail(EXIT_INVALID, "cannot target protected .ratchet directory")
    check_ancestor_chain(norm, include_self=True)
    if not os.path.exists(norm):
        if os.path.lexists(norm):
            fail(EXIT_INVALID, f"destination {norm} is a broken symlink")
        fail(EXIT_NOT_FOUND, f"destination directory {norm} not found")
    if not os.path.isdir(norm):
        fail(EXIT_INVALID, f"destination {norm} is not a directory")
    dest_real = os.path.realpath(norm)
    if not is_allowed_real(dest_real):
        fail(EXIT_INVALID, f"destination {norm} resolves outside {ws_root}")
    return norm, dest_real

def validate_new_name(name):
    if not isinstance(name, str) or not name or not name.strip():
        fail(EXIT_INVALID, "new_name must be non-empty")
    if name in (".", ".."):
        fail(EXIT_INVALID, f"invalid filename {name!r}")
    if "/" in name or "\\" in name or "\x00" in name:
        fail(EXIT_INVALID, "new_name must be a single filename without path separators")
    for ch in name:
        c = ord(ch)
        if c < 32 or c == 127:
            fail(EXIT_INVALID, "new_name cannot contain control characters")
    try:
        encoded = name.encode("utf-8")
    except UnicodeEncodeError:
        fail(EXIT_INVALID, "new_name must be valid UTF-8")
    if len(encoded) > 255:
        fail(EXIT_INVALID, "new_name exceeds 255 bytes")
    return name

def dedupe_targets(raw_paths):
    if not isinstance(raw_paths, list) or len(raw_paths) == 0:
        fail(EXIT_INVALID, "at least one path is required")
    if len(raw_paths) > 500:
        fail(EXIT_INVALID, "batch exceeds maximum of 500 paths")
    unique = []
    seen = set()
    for rp in raw_paths:
        cp = clean_item_path(rp)
        if cp not in seen:
            seen.add(cp)
            unique.append(cp)
    dir_like = set()
    for p in unique:
        try:
            st = os.lstat(p)
            if stat.S_ISDIR(st.st_mode) or (stat.S_ISLNK(st.st_mode) and os.path.isdir(p)):
                dir_like.add(p)
        except OSError:
            pass
    out = []
    for p in unique:
        if any(p != anc and p.startswith(anc + "/") for anc in dir_like):
            continue
        out.append(p)
    return out

def lstat_or_fail(p):
    try:
        return os.lstat(p)
    except FileNotFoundError:
        fail(EXIT_NOT_FOUND, f"path not found: {p}")
    except NotADirectoryError:
        fail(EXIT_INVALID, f"parent is not a directory: {p}")
    except OSError as exc:
        if exc.errno == errno.ENOENT:
            fail(EXIT_NOT_FOUND, f"path not found: {p}")
        if exc.errno == errno.ENOTDIR:
            fail(EXIT_INVALID, f"parent is not a directory: {p}")
        raise

def atomic_move_entry(src, dst):
    try:
        os.rename(src, dst)
    except OSError as exc:
        if exc.errno != errno.EXDEV:
            raise
        if os.path.lexists(dst):
            fail(EXIT_CONFLICT, f"destination already exists: {dst}")
        shutil.move(src, dst)

op = req.get("op")

if op == "delete":
    targets = dedupe_targets(req.get("paths"))
    stats = [(p, lstat_or_fail(p)) for p in targets]
    deleted = []
    for p, st in stats:
        if stat.S_ISLNK(st.st_mode):
            os.unlink(p)
        elif stat.S_ISDIR(st.st_mode):
            shutil.rmtree(p)
        else:
            os.unlink(p)
        deleted.append(p)
    json.dump({"deleted": deleted}, sys.stdout)

elif op == "rename":
    src = clean_item_path(req.get("path"))
    new_name = validate_new_name(req.get("new_name"))
    lstat_or_fail(src)
    parent = os.path.dirname(src)
    parent_real = os.path.realpath(parent)
    if not is_allowed_real(parent_real):
        fail(EXIT_INVALID, f"parent of {src} resolves outside {ws_root}")
    dst = os.path.join(parent, new_name)
    dst_resolved = os.path.normpath(os.path.join(parent_real, new_name))
    if dst == ratchet_lex or dst.startswith(ratchet_lex + "/") or is_ratchet_real(dst_resolved):
        fail(EXIT_INVALID, "cannot rename to protected .ratchet directory")
    if dst != src:
        if os.path.lexists(dst):
            fail(EXIT_CONFLICT, f"destination already exists: {dst}")
        os.rename(src, dst)
    json.dump({"from": src, "to": dst}, sys.stdout)

elif op == "move":
    dest_dir, dest_real = clean_dest_dir(req.get("dest_dir"))
    targets = dedupe_targets(req.get("paths"))
    planned_bases = set()
    moves = []
    for src in targets:
        st = lstat_or_fail(src)
        if dest_dir == src or dest_dir.startswith(src + "/"):
            fail(EXIT_INVALID, f"cannot move {src} into itself or its own descendant {dest_dir}")
        if not stat.S_ISLNK(st.st_mode) and stat.S_ISDIR(st.st_mode):
            src_real = os.path.realpath(src)
            if dest_real == src_real or dest_real.startswith(src_real + "/"):
                fail(EXIT_INVALID, f"cannot move directory {src} into itself or its own descendant {dest_dir}")
        base = os.path.basename(src)
        if base in planned_bases:
            fail(EXIT_CONFLICT, f"multiple selected items share filename {base!r}")
        planned_bases.add(base)
        dst = os.path.join(dest_dir, base)
        dst_resolved = os.path.normpath(os.path.join(dest_real, base))
        if dst == ratchet_lex or dst.startswith(ratchet_lex + "/") or is_ratchet_real(dst_resolved):
            fail(EXIT_INVALID, "cannot move onto protected .ratchet directory")
        if os.path.dirname(src) == dest_dir or os.path.realpath(os.path.dirname(src)) == dest_real:
            continue
        if os.path.lexists(dst):
            fail(EXIT_CONFLICT, f"destination already exists: {dst}")
        moves.append((src, dst))
    moved = []
    for src, dst in moves:
        atomic_move_entry(src, dst)
        moved.append({"from": src, "to": dst})
    json.dump({"moved": moved}, sys.stdout)

else:
    fail(EXIT_INVALID, f"unsupported workspace operation {op!r}")
`

type workspaceOpPayload struct {
	Op      string   `json:"op"`
	Root    string   `json:"root,omitempty"`
	Paths   []string `json:"paths,omitempty"`
	Path    string   `json:"path,omitempty"`
	NewName string   `json:"new_name,omitempty"`
	DestDir string   `json:"dest_dir,omitempty"`
}

type workspaceDeletePyResult struct {
	Deleted []string `json:"deleted"`
}

type workspaceRenamePyResult struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type workspaceMovePyResult struct {
	Moved []model.WorkspaceMovedItem `json:"moved"`
}

func mapWorkspaceOpExitError(op string, code int, stderr string) error {
	detail := strings.TrimSpace(stderr)
	switch code {
	case workspaceOpExitInvalid:
		if detail != "" {
			return fmt.Errorf("%w: %s", model.ErrWorkspaceInvalidPath, detail)
		}
		return model.ErrWorkspaceInvalidPath
	case workspaceOpExitNotFound:
		if detail != "" {
			return fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, detail)
		}
		return model.ErrWorkspaceNotFound
	case workspaceOpExitConflict:
		if detail != "" {
			return fmt.Errorf("%w: %s", model.ErrWorkspaceConflict, detail)
		}
		return model.ErrWorkspaceConflict
	default:
		if detail != "" {
			return fmt.Errorf("sandbox: workspace %s failed (exit %d): %s", op, code, detail)
		}
		return fmt.Errorf("sandbox: workspace %s failed (exit %d)", op, code)
	}
}

func (m *SandboxManager) runWorkspaceOp(ctx context.Context, pod model.Pod, payload workspaceOpPayload, out any) error {
	if locked, _ := m.podLockState(pod); locked {
		return model.ErrPodLocked
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("sandbox: encode workspace %s request: %w", payload.Op, err)
	}

	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return err
	}
	m.touchPod(pod)

	// A backstop beyond the caller's ctx (the op runs under ps.mu); large
	// copies legitimately take a while.
	ctx, cancel := context.WithTimeout(ctx, workspaceOpTimeout)
	defer cancel()
	execID, err := m.docker.CreateExec(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "python3", "-I", "-c", workspaceOpsPy))
	if err != nil {
		return err
	}
	stdout, stderr, code, err := m.docker.StartExecAttached(ctx, execID, bytes.NewReader(rawReq))
	if err != nil {
		return fmt.Errorf("sandbox: workspace %s exec: %w", payload.Op, err)
	}
	if code != 0 {
		return mapWorkspaceOpExitError(payload.Op, code, string(stderr))
	}
	if out != nil {
		if err := json.Unmarshal(stdout, out); err != nil {
			return fmt.Errorf("sandbox: decode workspace %s response: %w", payload.Op, err)
		}
	}
	m.touchPod(pod)
	return nil
}

// DeleteWorkspacePaths deletes one or more files, symlinks, or directories
// strictly inside /workspace, unlinking symlinks without traversing them and
// deduplicating redundant descendant paths.
func (m *SandboxManager) DeleteWorkspacePaths(ctx context.Context, pod model.Pod, paths []string) ([]string, error) {
	if locked, _ := m.podLockState(pod); locked {
		return nil, model.ErrPodLocked
	}
	cleaned, err := NormalizeWorkspaceBatchPaths(paths)
	if err != nil {
		return nil, err
	}
	var res workspaceDeletePyResult
	if err := m.runWorkspaceOp(ctx, pod, workspaceOpPayload{
		Op:    "delete",
		Root:  workspaceDir,
		Paths: cleaned,
	}, &res); err != nil {
		return nil, err
	}
	if res.Deleted == nil {
		res.Deleted = []string{}
	}
	return res.Deleted, nil
}

// RenameWorkspacePath renames a single file, symlink, or directory within its
// current parent directory under /workspace, failing with ErrWorkspaceConflict
// if the destination already exists.
func (m *SandboxManager) RenameWorkspacePath(ctx context.Context, pod model.Pod, srcPath, newName string) (string, error) {
	if locked, _ := m.podLockState(pod); locked {
		return "", model.ErrPodLocked
	}
	cleanSrc, err := NormalizeWorkspaceTargetPath(srcPath)
	if err != nil {
		return "", err
	}
	if err := ValidateWorkspaceBaseName(newName); err != nil {
		return "", err
	}
	dstCandidate := filepath.Join(filepath.Dir(cleanSrc), newName)
	if dstCandidate == "/workspace/.ratchet" || strings.HasPrefix(dstCandidate, "/workspace/.ratchet/") {
		return "", fmt.Errorf("%w: /workspace/.ratchet is protected", model.ErrWorkspaceInvalidPath)
	}
	var res workspaceRenamePyResult
	if err := m.runWorkspaceOp(ctx, pod, workspaceOpPayload{
		Op:      "rename",
		Root:    workspaceDir,
		Path:    cleanSrc,
		NewName: newName,
	}, &res); err != nil {
		return "", err
	}
	return res.To, nil
}

// MoveWorkspacePaths moves one or more files, symlinks, or directories into
// destDir under /workspace, pre-checking all collisions and directory-into-self
// invariants atomically before moving any item.
func (m *SandboxManager) MoveWorkspacePaths(ctx context.Context, pod model.Pod, paths []string, destDir string) ([]model.WorkspaceMovedItem, error) {
	if locked, _ := m.podLockState(pod); locked {
		return nil, model.ErrPodLocked
	}
	cleanedPaths, err := NormalizeWorkspaceBatchPaths(paths)
	if err != nil {
		return nil, err
	}
	cleanDest, err := NormalizeWorkspaceDestDir(destDir)
	if err != nil {
		return nil, err
	}
	for _, src := range cleanedPaths {
		if cleanDest == src || strings.HasPrefix(cleanDest, src+"/") {
			return nil, fmt.Errorf("%w: cannot move %s into itself or its own descendant %s", model.ErrWorkspaceInvalidPath, src, cleanDest)
		}
	}
	var res workspaceMovePyResult
	if err := m.runWorkspaceOp(ctx, pod, workspaceOpPayload{
		Op:      "move",
		Root:    workspaceDir,
		Paths:   cleanedPaths,
		DestDir: cleanDest,
	}, &res); err != nil {
		return nil, err
	}
	if res.Moved == nil {
		res.Moved = []model.WorkspaceMovedItem{}
	}
	return res.Moved, nil
}
