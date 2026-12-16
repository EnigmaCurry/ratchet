package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// newRealPythonWorkspaceManager wires a SandboxManager + fakeDocker whose
// python3 workspaceOpsPy execs run against a real temporary /workspace directory
// on disk (exercising real OS symlinks, realpath confinement, lstat, rmtree,
// and atomic rename/move).
func newRealPythonWorkspaceManager(t *testing.T) (*SandboxManager, *fakeDocker, string, string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	baseTmp := t.TempDir()
	wsDiskRoot := filepath.Join(baseTmp, "workspace")
	outsideDir := filepath.Join(baseTmp, "outside")
	if err := os.MkdirAll(filepath.Join(wsDiskRoot, ".ratchet", "procs"), 0o755); err != nil {
		t.Fatalf("mkdir .ratchet: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	m, f := newTestManager(t, "", nil)
	toDisk := func(p string) string {
		if p == "/workspace" {
			return wsDiskRoot
		}
		if strings.HasPrefix(p, "/workspace/") {
			return filepath.Join(wsDiskRoot, strings.TrimPrefix(p, "/workspace/"))
		}
		return p
	}
	fromDisk := func(p string) string {
		if p == wsDiskRoot {
			return "/workspace"
		}
		if strings.HasPrefix(p, wsDiskRoot+"/") {
			return "/workspace/" + strings.TrimPrefix(p, wsDiskRoot+"/")
		}
		return p
	}

	f.pythonHandler = func(cfg ExecConfig, stdin []byte) (string, string, int) {
		if cfg.User != sandboxUserSpec {
			t.Errorf("expected exec user %q, got %q", sandboxUserSpec, cfg.User)
		}
		if len(cfg.Cmd) < 3 || cfg.Cmd[1] != "-c" {
			return "[]", "", 0
		}
		script := cfg.Cmd[2]
		if script != workspaceOpsPy {
			return "[]", "", 0
		}

		var payload workspaceOpPayload
		if err := json.Unmarshal(stdin, &payload); err != nil {
			return "", err.Error(), workspaceOpExitInvalid
		}
		payload.Root = wsDiskRoot
		if payload.Path != "" {
			payload.Path = toDisk(payload.Path)
		}
		if payload.DestDir != "" {
			payload.DestDir = toDisk(payload.DestDir)
		}
		for i := range payload.Paths {
			payload.Paths[i] = toDisk(payload.Paths[i])
		}
		rewritten, err := json.Marshal(payload)
		if err != nil {
			return "", err.Error(), workspaceOpExitInvalid
		}

		cmd := exec.Command("python3", "-c", script)
		cmd.Stdin = bytes.NewReader(rewritten)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		runErr := cmd.Run()
		code := 0
		if runErr != nil {
			var exitErr *exec.ExitError
			if errors.As(runErr, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				return "", runErr.Error(), 1
			}
		}
		if code != 0 {
			return outBuf.String(), errBuf.String(), code
		}

		// Map returned disk paths back to /workspace/...
		var rawMap map[string]any
		if err := json.Unmarshal(outBuf.Bytes(), &rawMap); err == nil {
			if del, ok := rawMap["deleted"].([]any); ok {
				mapped := make([]string, 0, len(del))
				for _, item := range del {
					if s, ok := item.(string); ok {
						mapped = append(mapped, fromDisk(s))
					}
				}
				rawMap["deleted"] = mapped
			}
			if fromS, ok := rawMap["from"].(string); ok {
				rawMap["from"] = fromDisk(fromS)
			}
			if toS, ok := rawMap["to"].(string); ok {
				rawMap["to"] = fromDisk(toS)
			}
			if moved, ok := rawMap["moved"].([]any); ok {
				mapped := make([]map[string]string, 0, len(moved))
				for _, item := range moved {
					if obj, ok := item.(map[string]any); ok {
						fs, _ := obj["from"].(string)
						ts, _ := obj["to"].(string)
						mapped = append(mapped, map[string]string{
							"from": fromDisk(fs),
							"to":   fromDisk(ts),
						})
					}
				}
				rawMap["moved"] = mapped
			}
			if b, merr := json.Marshal(rawMap); merr == nil {
				return string(b), errBuf.String(), 0
			}
		}
		return outBuf.String(), errBuf.String(), 0
	}

	return m, f, wsDiskRoot, outsideDir
}

func runDirectWorkspaceOpsPy(t *testing.T, payload workspaceOpPayload) (string, string, int) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	cmd := exec.Command("python3", "-c", workspaceOpsPy)
	cmd.Stdin = bytes.NewReader(b)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	code := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			t.Fatalf("python3 exec failed: %v", runErr)
		}
	}
	return outBuf.String(), errBuf.String(), code
}

func TestWorkspacePathAndNameValidation(t *testing.T) {
	badTargets := []string{
		"",
		"/workspace",
		"/workspace/",
		"/workspace/..",
		"/workspace/../etc/passwd",
		"/etc/passwd",
		"relative/file.txt",
		"/workspace/.ratchet",
		"/workspace/.ratchet/",
		"/workspace/.ratchet/procs/1.pid",
		"/workspace/sub/../../etc/shadow",
		"/workspace/bad\x00file.txt",
	}
	for _, p := range badTargets {
		if got, err := NormalizeWorkspaceTargetPath(p); err == nil || !errors.Is(err, model.ErrWorkspaceInvalidPath) {
			t.Fatalf("NormalizeWorkspaceTargetPath(%q) = (%q, %v), want ErrWorkspaceInvalidPath", p, got, err)
		}
	}

	goodTargets := map[string]string{
		"/workspace/a.txt":            "/workspace/a.txt",
		"/workspace/dir/sub/file.md":  "/workspace/dir/sub/file.md",
		"/workspace/dir//sub/./a.txt": "/workspace/dir/sub/a.txt",
		"/workspace/.ratchet-notes":   "/workspace/.ratchet-notes",
	}
	for raw, want := range goodTargets {
		got, err := NormalizeWorkspaceTargetPath(raw)
		if err != nil || got != want {
			t.Fatalf("NormalizeWorkspaceTargetPath(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}

	if got, err := NormalizeWorkspaceDestDir("/workspace"); err != nil || got != "/workspace" {
		t.Fatalf("NormalizeWorkspaceDestDir(/workspace) = (%q, %v)", got, err)
	}
	for _, badDest := range []string{"", "/etc", "/workspace/../tmp", "/workspace/.ratchet", "/workspace/.ratchet/sub", "/workspace/a\x00b"} {
		if _, err := NormalizeWorkspaceDestDir(badDest); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
			t.Fatalf("NormalizeWorkspaceDestDir(%q) = %v, want ErrWorkspaceInvalidPath", badDest, err)
		}
	}

	badNames := []string{
		"",
		"   ",
		".",
		"..",
		"a/b",
		"a\\b",
		"null\x00byte",
		"line\nbreak",
		"tab\tchar",
		"del\x7fchar",
		strings.Repeat("x", 256),
	}
	for _, n := range badNames {
		if err := ValidateWorkspaceBaseName(n); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
			t.Fatalf("ValidateWorkspaceBaseName(%q) = %v, want ErrWorkspaceInvalidPath", n, err)
		}
	}
	for _, n := range []string{"readme.md", ".gitignore", "my file (1).txt", strings.Repeat("a", 255)} {
		if err := ValidateWorkspaceBaseName(n); err != nil {
			t.Fatalf("ValidateWorkspaceBaseName(%q) unexpected error: %v", n, err)
		}
	}

	// Batch bounds (> 500 rejected, empty rejected).
	if _, err := NormalizeWorkspaceBatchPaths(nil); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("empty batch err = %v, want ErrWorkspaceInvalidPath", err)
	}
	huge := make([]string, model.MaxWorkspaceBatchPaths+1)
	for i := range huge {
		huge[i] = "/workspace/f.txt"
	}
	if _, err := NormalizeWorkspaceBatchPaths(huge); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("oversized batch err = %v, want ErrWorkspaceInvalidPath", err)
	}
}

func TestWorkspaceOpsLockedPodDoesNotBootContainer(t *testing.T) {
	m, f, _, _ := newRealPythonWorkspaceManager(t)
	kr := &fakeKeyring{deks: map[string][]byte{}}
	m.SetKeyring(kr)
	ctx := context.Background()

	encPod := testPod("locked-ops")
	encPod.Encrypted = true

	if _, err := m.DeleteWorkspacePaths(ctx, encPod, []string{"/workspace/a.txt"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("DeleteWorkspacePaths locked = %v, want ErrPodLocked", err)
	}
	if _, err := m.RenameWorkspacePath(ctx, encPod, "/workspace/a.txt", "b.txt"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("RenameWorkspacePath locked = %v, want ErrPodLocked", err)
	}
	if _, err := m.MoveWorkspacePaths(ctx, encPod, []string{"/workspace/a.txt"}, "/workspace/sub"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("MoveWorkspacePaths locked = %v, want ErrPodLocked", err)
	}

	f.mu.Lock()
	_, booted := f.containers["ratchet-pod-locked-ops"]
	f.mu.Unlock()
	if booted {
		t.Fatal("locked encrypted Pod must not boot a container")
	}
}

func TestDeleteWorkspacePathsConfinementSymlinksAndDedup(t *testing.T) {
	m, _, wsRoot, outsideDir := newRealPythonWorkspaceManager(t)
	ctx := context.Background()
	pod := testPod("del-pod")

	// Create files, nested dirs, symlinks pointing outside /workspace, and broken symlinks.
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("DO NOT DELETE"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideSub := filepath.Join(outsideDir, "subdir")
	if err := os.MkdirAll(outsideSub, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideSubFile := filepath.Join(outsideSub, "keep.txt")
	if err := os.WriteFile(outsideSubFile, []byte("KEEP"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink in /workspace pointing to outside directory: deleting the symlink
	// itself MUST only unlink the symlink and leave outsideDir untouched!
	symToOutsideDir := filepath.Join(wsRoot, "escape-dir-link")
	if err := os.Symlink(outsideSub, symToOutsideDir); err != nil {
		t.Fatal(err)
	}
	// 2. Trying to delete THROUGH a symlink escaping /workspace (/workspace/escape-dir-link/keep.txt)
	// MUST be rejected with ErrWorkspaceInvalidPath (exit 40)!
	if _, err := m.DeleteWorkspacePaths(ctx, pod, []string{"/workspace/escape-dir-link/keep.txt"}); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("expected ErrWorkspaceInvalidPath traversing symlink outside /workspace, got %v", err)
	}
	if _, err := os.Stat(outsideSubFile); err != nil {
		t.Fatalf("outside target file must still exist: %v", err)
	}

	// Also verify direct Python script rejects /workspace, .ratchet, and symlink->.ratchet traversal.
	symToRatchet := filepath.Join(wsRoot, "sneaky-ratchet")
	if err := os.Symlink(filepath.Join(wsRoot, ".ratchet"), symToRatchet); err != nil {
		t.Fatal(err)
	}
	if _, _, code := runDirectWorkspaceOpsPy(t, workspaceOpPayload{
		Op:    "delete",
		Root:  wsRoot,
		Paths: []string{filepath.Join(symToRatchet, "procs")},
	}); code != workspaceOpExitInvalid {
		t.Fatalf("expected exit %d traversing symlink into .ratchet, got %d", workspaceOpExitInvalid, code)
	}
	_ = os.Remove(symToRatchet)

	// Deleting the symlink itself unlinks ONLY the symlink.
	deleted, err := m.DeleteWorkspacePaths(ctx, pod, []string{"/workspace/escape-dir-link"})
	if err != nil {
		t.Fatalf("DeleteWorkspacePaths symlink: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != "/workspace/escape-dir-link" {
		t.Fatalf("deleted = %v, want [/workspace/escape-dir-link]", deleted)
	}
	if _, err := os.Lstat(symToOutsideDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected symlink unlinked, lstat err = %v", err)
	}
	if _, err := os.Stat(outsideSubFile); err != nil {
		t.Fatalf("outside directory contents were harmed! err = %v", err)
	}

	// 3. Broken symlink + regular file + parent+descendant directory deduping in one batch!
	brokenSym := filepath.Join(wsRoot, "broken-link")
	if err := os.Symlink("/nonexistent/target/file", brokenSym); err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(wsRoot, "notes.txt")
	if err := os.WriteFile(regFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	nestedChild := filepath.Join(wsRoot, "tree", "branch", "leaf.txt")
	if err := os.MkdirAll(filepath.Dir(nestedChild), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedChild, []byte("leaf"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Put a symlink inside tree pointing outside to verify shutil.rmtree doesn't follow it.
	if err := os.Symlink(outsideSecret, filepath.Join(wsRoot, "tree", "ext-file-link")); err != nil {
		t.Fatal(err)
	}

	// Pass BOTH child and parent directory (child listed BEFORE parent, plus child AFTER parent)
	// to verify descendant deduplication works regardless of input ordering!
	deleted, err = m.DeleteWorkspacePaths(ctx, pod, []string{
		"/workspace/tree/branch/leaf.txt",
		"/workspace/tree",
		"/workspace/tree/branch",
		"/workspace/broken-link",
		"/workspace/notes.txt",
	})
	if err != nil {
		t.Fatalf("DeleteWorkspacePaths batch: %v", err)
	}
	if len(deleted) != 3 {
		t.Fatalf("deleted = %v, want 3 deduped items", deleted)
	}
	for _, gone := range []string{brokenSym, regFile, filepath.Join(wsRoot, "tree")} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s deleted, lstat err = %v", gone, err)
		}
	}
	if data, err := os.ReadFile(outsideSecret); err != nil || string(data) != "DO NOT DELETE" {
		t.Fatalf("outsideSecret harmed: data=%q err=%v", string(data), err)
	}

	// 4. Missing file returns ErrWorkspaceNotFound atomically without deleting sibling in same batch.
	survivor := filepath.Join(wsRoot, "survivor.txt")
	if err := os.WriteFile(survivor, []byte("alive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DeleteWorkspacePaths(ctx, pod, []string{"/workspace/survivor.txt", "/workspace/ghost.txt"}); !errors.Is(err, model.ErrWorkspaceNotFound) {
		t.Fatalf("expected ErrWorkspaceNotFound, got %v", err)
	}
	if _, err := os.Stat(survivor); err != nil {
		t.Fatalf("survivor must remain intact when batch pre-check fails: %v", err)
	}
}

func TestRenameWorkspacePathValidationAndConflicts(t *testing.T) {
	m, _, wsRoot, outsideDir := newRealPythonWorkspaceManager(t)
	ctx := context.Background()
	pod := testPod("ren-pod")

	srcFile := filepath.Join(wsRoot, "draft.md")
	if err := os.WriteFile(srcFile, []byte("# Draft"), 0o644); err != nil {
		t.Fatal(err)
	}
	takenFile := filepath.Join(wsRoot, "final.md")
	if err := os.WriteFile(takenFile, []byte("# Final"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Collision returns ErrWorkspaceConflict (409) without overwriting takenFile.
	if _, err := m.RenameWorkspacePath(ctx, pod, "/workspace/draft.md", "final.md"); !errors.Is(err, model.ErrWorkspaceConflict) {
		t.Fatalf("expected ErrWorkspaceConflict, got %v", err)
	}
	if got, _ := os.ReadFile(takenFile); string(got) != "# Final" {
		t.Fatalf("takenFile overwritten: %q", string(got))
	}

	// 2. Collision against a broken symlink also returns ErrWorkspaceConflict (os.path.lexists).
	if err := os.Symlink("/nonexistent/broken", filepath.Join(wsRoot, "dangling.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RenameWorkspacePath(ctx, pod, "/workspace/draft.md", "dangling.md"); !errors.Is(err, model.ErrWorkspaceConflict) {
		t.Fatalf("expected ErrWorkspaceConflict against broken symlink, got %v", err)
	}

	// 3. Cannot rename to .ratchet in /workspace.
	if _, err := m.RenameWorkspacePath(ctx, pod, "/workspace/draft.md", ".ratchet"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("expected ErrWorkspaceInvalidPath renaming to .ratchet, got %v", err)
	}

	// 4. Identity rename (same name) is a clean no-op.
	to, err := m.RenameWorkspacePath(ctx, pod, "/workspace/draft.md", "draft.md")
	if err != nil || to != "/workspace/draft.md" {
		t.Fatalf("identity rename = (%q, %v), want (/workspace/draft.md, nil)", to, err)
	}

	// 5. Successful rename.
	to, err = m.RenameWorkspacePath(ctx, pod, "/workspace/draft.md", "published.md")
	if err != nil || to != "/workspace/published.md" {
		t.Fatalf("rename = (%q, %v), want (/workspace/published.md, nil)", to, err)
	}
	if got, err := os.ReadFile(filepath.Join(wsRoot, "published.md")); err != nil || string(got) != "# Draft" {
		t.Fatalf("renamed file content = %q, err = %v", string(got), err)
	}

	// 6. Missing source returns ErrWorkspaceNotFound.
	if _, err := m.RenameWorkspacePath(ctx, pod, "/workspace/missing.md", "x.md"); !errors.Is(err, model.ErrWorkspaceNotFound) {
		t.Fatalf("missing source err = %v, want ErrWorkspaceNotFound", err)
	}

	// 7. Symlink traversal parent escape is rejected.
	if err := os.Symlink(outsideDir, filepath.Join(wsRoot, "ext")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "a.txt"), []byte("ext"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RenameWorkspacePath(ctx, pod, "/workspace/ext/a.txt", "b.txt"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("expected ErrWorkspaceInvalidPath renaming via external symlink dir, got %v", err)
	}
}

func TestMoveWorkspacePathsAtomicitySelfMoveAndSymlinkEscape(t *testing.T) {
	m, _, wsRoot, outsideDir := newRealPythonWorkspaceManager(t)
	ctx := context.Background()
	pod := testPod("mv-pod")

	// Build directory fixture:
	// /workspace/a/foo.txt, /workspace/a/unique.txt
	// /workspace/b/foo.txt, /workspace/b/bar.txt
	// /workspace/dest/taken.txt
	// /workspace/pkg/sub/deep.txt
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(wsRoot, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("a/foo.txt", "from-a")
	mustWrite("a/unique.txt", "unique-a")
	mustWrite("b/foo.txt", "from-b")
	mustWrite("b/bar.txt", "bar-b")
	mustWrite("dest/taken.txt", "already-here")
	mustWrite("a/taken.txt", "colliding")
	mustWrite("pkg/sub/deep.txt", "deep")

	// 1. Moving a directory into itself or any of its descendants (direct or via internal symlink) -> ErrWorkspaceInvalidPath (400).
	if _, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/pkg"}, "/workspace/pkg"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("move dir into self = %v, want ErrWorkspaceInvalidPath", err)
	}
	if _, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/pkg"}, "/workspace/pkg/sub"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("move dir into descendant = %v, want ErrWorkspaceInvalidPath", err)
	}
	if err := os.Symlink(filepath.Join(wsRoot, "pkg", "sub"), filepath.Join(wsRoot, "link-into-pkg")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/pkg"}, "/workspace/link-into-pkg"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("move dir into realpath descendant via symlink = %v, want ErrWorkspaceInvalidPath", err)
	}

	// 2. Destination symlink escaping /workspace -> ErrWorkspaceInvalidPath (400).
	if err := os.Symlink(outsideDir, filepath.Join(wsRoot, "out-link")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/a/unique.txt"}, "/workspace/out-link"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("move into escaping symlink dest = %v, want ErrWorkspaceInvalidPath", err)
	}

	// 3. Duplicate basename within selection (a/foo.txt and b/foo.txt -> /workspace/dest) -> atomic 409 Conflict!
	if _, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/a/unique.txt", "/workspace/a/foo.txt", "/workspace/b/foo.txt"}, "/workspace/dest"); !errors.Is(err, model.ErrWorkspaceConflict) {
		t.Fatalf("duplicate basename move = %v, want ErrWorkspaceConflict", err)
	}
	// Verify a/unique.txt was NOT partially moved!
	if _, err := os.Stat(filepath.Join(wsRoot, "a", "unique.txt")); err != nil {
		t.Fatalf("a/unique.txt must not be moved when batch fails pre-check: %v", err)
	}

	// 4. Existing destination collision (a/unique.txt + a/taken.txt -> /workspace/dest) -> atomic 409 Conflict!
	if _, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/a/unique.txt", "/workspace/a/taken.txt"}, "/workspace/dest"); !errors.Is(err, model.ErrWorkspaceConflict) {
		t.Fatalf("existing destination move = %v, want ErrWorkspaceConflict", err)
	}
	if _, err := os.Stat(filepath.Join(wsRoot, "a", "unique.txt")); err != nil {
		t.Fatalf("a/unique.txt must not be moved when sibling collides: %v", err)
	}

	// 5. Successful multi-item move with descendant deduping (/workspace/pkg + /workspace/pkg/sub/deep.txt + /workspace/a/unique.txt -> /workspace/dest).
	moved, err := m.MoveWorkspacePaths(ctx, pod, []string{
		"/workspace/pkg/sub/deep.txt",
		"/workspace/pkg",
		"/workspace/a/unique.txt",
	}, "/workspace/dest")
	if err != nil {
		t.Fatalf("MoveWorkspacePaths valid batch: %v", err)
	}
	if len(moved) != 2 {
		t.Fatalf("moved = %+v, want 2 deduped items", moved)
	}
	if got, err := os.ReadFile(filepath.Join(wsRoot, "dest", "pkg", "sub", "deep.txt")); err != nil || string(got) != "deep" {
		t.Fatalf("moved dir child = %q, err = %v", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(wsRoot, "dest", "unique.txt")); err != nil || string(got) != "unique-a" {
		t.Fatalf("moved file = %q, err = %v", string(got), err)
	}

	// 6. Item already in dest_dir is skipped cleanly as a no-op.
	noopMoved, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/dest/unique.txt"}, "/workspace/dest")
	if err != nil || len(noopMoved) != 0 {
		t.Fatalf("same-dir move = (%+v, %v), want ([], nil)", noopMoved, err)
	}
}

func TestWorkspaceOpsProtectRatchetViaInternalSymlinkAlias(t *testing.T) {
	m, _, wsRoot, _ := newRealPythonWorkspaceManager(t)
	ctx := context.Background()
	pod := testPod("ratchet-alias-pod")

	// Create an internal symlink aliasing /workspace itself: /workspace/selflink -> /workspace
	selfLink := filepath.Join(wsRoot, "selflink")
	if err := os.Symlink(wsRoot, selfLink); err != nil {
		t.Fatal(err)
	}
	ratchetMarker := filepath.Join(wsRoot, ".ratchet", "procs", "keep.pid")
	if err := os.WriteFile(ratchetMarker, []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	pwnedFile := filepath.Join(wsRoot, "pwned")
	if err := os.WriteFile(pwnedFile, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(wsRoot, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subRatchet := filepath.Join(subDir, ".ratchet")
	if err := os.WriteFile(subRatchet, []byte("decoy"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Delete /workspace/selflink/.ratchet MUST be rejected.
	if _, err := m.DeleteWorkspacePaths(ctx, pod, []string{"/workspace/selflink/.ratchet"}); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("delete selflink/.ratchet = %v, want ErrWorkspaceInvalidPath", err)
	}
	if _, err := os.Stat(ratchetMarker); err != nil {
		t.Fatalf(".ratchet marker harmed after delete attempt: %v", err)
	}

	// 2. Rename /workspace/selflink/.ratchet -> pwned2 MUST be rejected.
	if _, err := m.RenameWorkspacePath(ctx, pod, "/workspace/selflink/.ratchet", "pwned2"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("rename selflink/.ratchet = %v, want ErrWorkspaceInvalidPath", err)
	}
	if _, err := os.Stat(ratchetMarker); err != nil {
		t.Fatalf(".ratchet marker harmed after rename-from attempt: %v", err)
	}

	// 3. Rename /workspace/selflink/pwned -> .ratchet MUST be rejected.
	if _, err := m.RenameWorkspacePath(ctx, pod, "/workspace/selflink/pwned", ".ratchet"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("rename selflink/pwned -> .ratchet = %v, want ErrWorkspaceInvalidPath", err)
	}
	if _, err := os.Stat(pwnedFile); err != nil {
		t.Fatalf("pwned file missing after rejected rename: %v", err)
	}

	// 4. Move /workspace/selflink/.ratchet -> /workspace/sub MUST be rejected.
	if _, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/selflink/.ratchet"}, "/workspace/sub"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("move selflink/.ratchet -> sub = %v, want ErrWorkspaceInvalidPath", err)
	}
	if _, err := os.Stat(ratchetMarker); err != nil {
		t.Fatalf(".ratchet marker harmed after move-from attempt: %v", err)
	}

	// 5. Move /workspace/sub/.ratchet -> /workspace/selflink (resolves to /workspace/.ratchet) MUST be rejected.
	if _, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/sub/.ratchet"}, "/workspace/selflink"); !errors.Is(err, model.ErrWorkspaceInvalidPath) {
		t.Fatalf("move sub/.ratchet -> selflink = %v, want ErrWorkspaceInvalidPath", err)
	}
	if _, err := os.Stat(subRatchet); err != nil {
		t.Fatalf("sub/.ratchet missing after rejected move: %v", err)
	}

	// 6. Same-directory move via symlink alias (/workspace/pwned -> /workspace/selflink) is a clean no-op (not 409).
	noopMoved, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/pwned"}, "/workspace/selflink")
	if err != nil || len(noopMoved) != 0 {
		t.Fatalf("same-dir move via symlink alias = (%+v, %v), want ([], nil)", noopMoved, err)
	}

	// 7. Unlinking/renaming/moving a symlink that merely points TO .ratchet remains allowed without touching .ratchet.
	symToRatchet := filepath.Join(wsRoot, "ratchet-sym")
	if err := os.Symlink(filepath.Join(wsRoot, ".ratchet"), symToRatchet); err != nil {
		t.Fatal(err)
	}
	to, err := m.RenameWorkspacePath(ctx, pod, "/workspace/ratchet-sym", "ratchet-sym-renamed")
	if err != nil || to != "/workspace/ratchet-sym-renamed" {
		t.Fatalf("rename symlink pointing to .ratchet = (%q, %v), want (/workspace/ratchet-sym-renamed, nil)", to, err)
	}
	moved, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/ratchet-sym-renamed"}, "/workspace/sub")
	if err != nil || len(moved) != 1 || moved[0].To != "/workspace/sub/ratchet-sym-renamed" {
		t.Fatalf("move symlink pointing to .ratchet = (%+v, %v)", moved, err)
	}
	deleted, err := m.DeleteWorkspacePaths(ctx, pod, []string{"/workspace/sub/ratchet-sym-renamed"})
	if err != nil || len(deleted) != 1 || deleted[0] != "/workspace/sub/ratchet-sym-renamed" {
		t.Fatalf("delete symlink pointing to .ratchet = (%+v, %v)", deleted, err)
	}
	if _, err := os.Lstat(filepath.Join(wsRoot, "sub", "ratchet-sym-renamed")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected symlink unlinked, lstat err = %v", err)
	}
	if _, err := os.Stat(ratchetMarker); err != nil {
		t.Fatalf("real .ratchet directory must remain untouched: %v", err)
	}
}
