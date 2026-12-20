package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Bounded reads of files in a Pod's workspace (backlog #112).
//
// Every file under /workspace belongs to the bot, so any of them can be a
// FIFO, a symlink to /dev/zero or a huge file. The server reads some into
// memory (read_file, edit_file, the file preview, MEMORY.md, SKILL.md files,
// images and configs), several of them holding the Pod's ps.mu. A plain
// `cat` there could hang with the lock held or stream /dev/zero into the
// server's memory. readUserFile bounds such a read:
//
//   - it runs through userShellExec (the image's /bin/sh with an empty env
//     and a fixed PATH), so nothing the bot plants in its PATH runs instead;
//   - it follows symlinks (a user's own links are legitimate) but refuses a
//     target that is not a regular file (a FIFO, a device, a directory);
//   - it reads at most max bytes (max+1 to tell a file that is too large),
//     with dd iflag=nonblock (a FIFO swapped in after the check fails at
//     once) under `timeout -s KILL`;
//   - in Go, the exec's stdout is capped and the read has its own deadline.

const (
	// userFileEditMax bounds read_file and edit_file: a larger file is
	// refused with errUserFileTooLarge, never truncated.
	userFileEditMax = 10 << 20
	// userFileMemoryMax bounds a bot's MEMORY.md (ReadRawFileIfActive).
	userFileMemoryMax = 1 << 20
	// userFileSkillMax bounds one SKILL.md; userFileSkillCount bounds how
	// many are read (ListPodSkillFilesIfActive).
	userFileSkillMax   = 256 << 10
	userFileSkillCount = 64
	// userFileKillAfter is the in-container `timeout -s KILL` limit of a
	// dd read.
	userFileKillAfter = 30
	// userFileFallbackKillAfter is the (short) limit of the head -c read
	// used where dd lacks iflag=nonblock (BusyBox): a FIFO swapped in after
	// the checks blocks it until the kill, with ps.mu held for read_file
	// and edit_file. Refusing such images outright would break every file
	// read on them; a few seconds bounds the hold while a regular file of
	// up to the limits here reads well within it.
	userFileFallbackKillAfter = 3
)

// userFileReadTimeout is the Go-side deadline of one read (a variable so
// tests can shorten it).
var userFileReadTimeout = 35 * time.Second

// userFileScript (args MODE PATH N WS) prints the file's size (stat -L) on a
// line, then at most N bytes of it (MODE head), or N+1 (MODE exact, which
// exits 6 at once when the size is over N). WS=1 resolves the path and
// requires it inside /workspace. Exit 1: missing; 3: no timeout or stat;
// 4: not a regular file; 5: the read failed; 6: too large; 43: outside
// /workspace; 45: a directory; 137: killed by timeout. Without a dd that
// takes iflag=nonblock,count_bytes (BusyBox) it reads with head -c under a
// short timeout (userFileFallbackKillAfter), which a FIFO swapped in after
// the checks holds until the kill.
var userFileScript = `# ratchet-userfile
mode=$1 f=$2 n=$3 ws=$4
command -v timeout >/dev/null 2>&1 && command -v stat >/dev/null 2>&1 || exit 3
[ -e "$f" ] || exit 1
if [ "$ws" = 1 ]; then
  r=$(readlink -f -- "$f") || exit 1
  case "$r" in /workspace|/workspace/*) ;; *) exit 43 ;; esac
  f=$r
fi
[ -d "$f" ] && exit 45
[ -f "$f" ] || exit 4
sz=$(stat -L -c %s -- "$f" 2>/dev/null) || exit 1
printf '%s\n' "$sz"
m=$n
if [ "$mode" = exact ]; then
  [ "$sz" -gt "$n" ] 2>/dev/null && exit 6
  m=$((n + 1))
fi
if dd if=/dev/null of=/dev/null iflag=nonblock,count_bytes count=0 status=none 2>/dev/null; then
  timeout -s KILL ` + strconv.Itoa(userFileKillAfter) + ` dd if="$f" iflag=nonblock,count_bytes count="$m" bs=65536 status=none
else
  timeout -s KILL ` + strconv.Itoa(userFileFallbackKillAfter) + ` head -c "$m" -- "$f"
fi
rc=$?
[ "$rc" -eq 0 ] && exit 0
[ "$rc" -eq 137 ] && exit 137
exit 5`

var (
	errUserFileMissing    = errors.New("no such file")
	errUserFileNotRegular = errors.New("not a regular file")
	errUserFileIsDir      = errors.New("is a directory")
	errUserFileOutside    = errors.New("resolves outside /workspace")
)

// userFileTooLargeError is a file over a read's limit.
type userFileTooLargeError struct {
	path string
	size int64 // -1 when unknown
	max  int
}

func (e *userFileTooLargeError) Error() string {
	if e.size >= 0 {
		return fmt.Sprintf("sandbox: file %s is too large (%d bytes; the limit is %d)", e.path, e.size, e.max)
	}
	return fmt.Sprintf("sandbox: file %s is too large (the limit is %d bytes)", e.path, e.max)
}

// userFileRead is the result of readUserFile.
type userFileRead struct {
	data []byte
	size int64 // the file's size (stat -L), maybe more than len(data) in head mode
}

// readUserFile reads the file at path in container cid, bounded as described
// above. exact refuses a file over max bytes (userFileTooLargeError); else
// the first max bytes are returned with the file's size. inWorkspace
// requires the resolved path inside /workspace. Errors: errUserFileMissing
// (also matching model.ErrWorkspaceNotFound and os.ErrNotExist),
// errUserFileNotRegular, errUserFileIsDir, errUserFileOutside, or an engine
// or ctx error.
func (m *SandboxManager) readUserFile(ctx context.Context, cid, path string, max int, exact, inWorkspace bool) (userFileRead, error) {
	if max < 0 {
		max = 0
	}
	mode, want := "head", max
	if exact {
		mode, want = "exact", max+1
	}
	ws := "0"
	if inWorkspace {
		ws = "1"
	}
	rctx, cancel := context.WithTimeout(ctx, userFileReadTimeout)
	defer cancel()
	ec := userShellExec(userFileScript, mode, path, strconv.Itoa(max), ws)
	ec.AttachStdout, ec.AttachStderr = true, true
	execID, err := m.docker.CreateExec(rctx, cid, ec)
	if err != nil {
		if ctx.Err() != nil {
			return userFileRead{}, ctx.Err()
		}
		return userFileRead{}, err
	}
	// The size line, the content and the sentinel line.
	stdout := &userFileBuffer{capBuffer: capBuffer{max: 24 + want + len(ec.rootSentinel) + 1, cut: cancel}, want: want, tail: len(ec.rootSentinel) + 1}
	stderr := &capBuffer{max: 4 << 10}
	code, err := m.docker.StartExecStream(rctx, execID, nil, stdout, stderr)
	switch {
	case stdout.over:
		return userFileRead{}, &userFileTooLargeError{path: path, size: -1, max: max}
	case ctx.Err() != nil:
		return userFileRead{}, ctx.Err()
	case err != nil && rctx.Err() != nil:
		return userFileRead{}, fmt.Errorf("sandbox: reading %s did not end in %s", path, userFileReadTimeout)
	case err != nil:
		return userFileRead{}, err
	}
	size := int64(-1)
	if nl := bytes.IndexByte(stdout.buf, '\n'); nl >= 0 {
		if n, perr := strconv.ParseInt(string(stdout.buf[:nl]), 10, 64); perr == nil {
			size = n
		}
	}
	switch code {
	case 0:
	case 1:
		return userFileRead{}, fmt.Errorf("sandbox: file %s: %w: %w: %w", path, errUserFileMissing, model.ErrWorkspaceNotFound, os.ErrNotExist)
	case 3:
		return userFileRead{}, fmt.Errorf("sandbox: cannot read %s: the sandbox image lacks timeout or stat", path)
	case 4:
		return userFileRead{}, fmt.Errorf("sandbox: %s: %w", path, errUserFileNotRegular)
	case 6:
		return userFileRead{}, &userFileTooLargeError{path: path, size: size, max: max}
	case 43:
		return userFileRead{}, fmt.Errorf("sandbox: path %s %w", path, errUserFileOutside)
	case 45:
		return userFileRead{}, fmt.Errorf("sandbox: %s %w", path, errUserFileIsDir)
	case 137:
		return userFileRead{}, fmt.Errorf("sandbox: reading %s was killed by its timeout", path)
	default:
		return userFileRead{}, fmt.Errorf("sandbox: read %s failed (exit %d): %s", path, code, strings.TrimSpace(string(stderr.buf)))
	}
	// The content is a slice of the buffer, not a copy (backlog #112, N3).
	body, ran := bytes.CutSuffix(stdout.buf, []byte(ec.rootSentinel+"\n"))
	nl := bytes.IndexByte(body, '\n')
	if !ran || ec.rootSentinel == "" || nl < 0 || size < 0 {
		return userFileRead{}, fmt.Errorf("sandbox: reading %s: the read script did not run (does the sandbox image set LD_TRACE_LOADED_OBJECTS?)", path)
	}
	data := body[nl+1:]
	if exact && len(data) > max {
		return userFileRead{}, &userFileTooLargeError{path: path, size: size, max: max}
	}
	return userFileRead{data: data, size: size}, nil
}

// userFileBuffer is readUserFile's stdout: a capBuffer that, once the size
// line has come, grows at once to hold the whole answer (at most want bytes
// of content), so a large read is not copied over and over as it grows.
type userFileBuffer struct {
	capBuffer
	want  int // the most content bytes the read asks for
	tail  int // the sentinel line after the content
	sized bool
}

func (b *userFileBuffer) Write(p []byte) (int, error) {
	n, err := b.capBuffer.Write(p)
	if !b.sized {
		if nl := bytes.IndexByte(b.buf, '\n'); nl >= 0 {
			b.sized = true
			if size, perr := strconv.ParseInt(string(b.buf[:nl]), 10, 64); perr == nil && size >= 0 {
				need := nl + 1 + int(min(size, int64(b.want))) + b.tail
				if need <= b.max && cap(b.buf) < need {
					grown := make([]byte, len(b.buf), need)
					copy(grown, b.buf)
					b.buf = grown
				}
			}
		}
	}
	return n, err
}

// skillFindScript (args ROOT1 ROOT2 N) lists at most N regular SKILL.md
// files under the two roots, one per line (ListPodSkillFilesIfActive). A
// missing root is no error. Each find runs under `timeout -s KILL` (where
// the image has timeout), so a huge tree does not leave it running in the
// container after the Go deadline.
var skillFindScript = `# ratchet-skill-find
n=$3 t=
command -v timeout >/dev/null 2>&1 && t="timeout -s KILL ` + strconv.Itoa(skillFindKillAfter) + `"
for r in "$1" "$2"; do
  [ -d "$r" ] && $t find "$r" -name SKILL.md -type f 2>/dev/null
done | head -n "$n"
exit 0`

// skillFindKillAfter bounds one skillFindScript find, well under
// userFileReadTimeout.
const skillFindKillAfter = 15
