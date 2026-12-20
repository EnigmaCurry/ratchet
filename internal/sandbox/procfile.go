package sandbox

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bounded reads of a background job's proc files (backlog #111).
//
// The files under procsDir (pN.exit, pN.pid, pN.log) live in the bot's own
// workspace and belong to its uid, so a bot can swap any of them for a FIFO,
// a symlink (to a FIFO, /dev/zero, ...) or a huge file. Some readers hold
// the Pod's ps.mu (ManageProcess logs and kill) and the job monitor reads
// them every second (monitorPod, outside ps.mu); a plain `cat` there hung
// (with the lock held), or streamed /dev/zero into the server's memory. readProcFile bounds such a read three ways:
//
//   - in the container, the file must be a regular file and no symlink, and
//     dd reads it with O_NOFOLLOW|O_NONBLOCK (a FIFO swapped in after the
//     check reads EOF or fails, never blocks), at most maxBytes of it, under
//     `timeout -s KILL`;
//   - in Go, the exec's stdout is capped at maxBytes: once past it the exec
//     is cut off, so even a shadowed dd cannot grow the server's memory;
//   - the exec has its own deadline (procFileReadTimeout).
//
// A file that fails any of these reads as missing, and is logged (rate
// limited). If the image lacks timeout, dd (with those flags) or stat, the
// file is unreadable too: there is no fallback to an unbounded read.

const (
	// procFileExitMax bounds a .exit or .pid read: an exit code or a PID.
	procFileExitMax = 64
	// procFileNotifyTail is how much of a job's log end a NotifyOnExit
	// notice carries.
	procFileNotifyTail = 64 << 10
	// procFileLogsTail bounds a ManageProcess logs read (its tail lines
	// are taken from the end of it).
	procFileLogsTail = 256 << 10
	// procFileBashTail bounds a foreground RunBash command's output: the end
	// of its log (the agent's tool output spills to a blob past
	// RATCHET_BLOB_SPILL_BYTES, so this only caps what is kept).
	procFileBashTail = 1 << 20
	// procFileKillAfter is the in-container `timeout -s KILL` limit.
	procFileKillAfter = 5
	procFileWarnEvery = 10 * time.Minute
	procFileWarnMax   = 512
)

// Variables so tests can shorten them.
var (
	// procFileReadTimeout is the Go-side deadline of one read's exec.
	procFileReadTimeout = 8 * time.Second
	// monitorPodTimeout bounds one monitorPod pass's proc-file reads (made
	// outside ps.mu) and its crypt-helper check.
	monitorPodTimeout = 10 * time.Second
)

// procFileScript reads $2 (mode $1 = head|tail, at most $3 bytes). Exit 1:
// missing or unreadable; 3: the image lacks a tool; 4: not a regular file,
// or a symlink; 137: killed by timeout.
var procFileScript = `# ratchet-procfile
mode=$1 f=$2 n=$3
command -v timeout >/dev/null 2>&1 && command -v stat >/dev/null 2>&1 || exit 3
dd if=/dev/null of=/dev/null iflag=nofollow,nonblock,skip_bytes,count_bytes count=0 status=none 2>/dev/null || exit 3
[ -L "$f" ] && exit 4
[ -e "$f" ] || exit 1
[ -f "$f" ] || exit 4
off=0
if [ "$mode" = tail ]; then
  sz=$(stat -c %s -- "$f" 2>/dev/null) || exit 1
  [ "$sz" -gt "$n" ] 2>/dev/null && off=$((sz - n))
fi
timeout -s KILL ` + strconv.Itoa(procFileKillAfter) + ` dd if="$f" iflag=nofollow,nonblock,skip_bytes,count_bytes skip="$off" count="$n" bs=65536 status=none`

// capBuffer keeps at most max bytes; past that it records the overflow and
// calls cut (which ends the exec).
type capBuffer struct {
	buf  []byte
	max  int
	over bool
	cut  func()
}

func (c *capBuffer) Write(p []byte) (int, error) {
	if c.over {
		return len(p), nil
	}
	if room := c.max - len(c.buf); len(p) > room {
		c.buf = append(c.buf, p[:room]...)
		c.over = true
		if c.cut != nil {
			c.cut()
		}
		return len(p), nil
	}
	c.buf = append(c.buf, p...)
	return len(p), nil
}

// procFileExec is the exec of one procFileScript read: a userShellExec (as
// the sandbox user from /, `/usr/bin/env -i` with a fixed PATH and HOME), so
// neither the Pod's Env nor the image's ENV nor the container's default PATH
// (it starts with the bot's own ~/.local/bin) can put a planted sh, timeout,
// stat or dd in its place: one that never ends would stall the Pod's job
// monitor for monitorPodTimeout on every pass, or hold ps.mu in a
// ManageProcess read. Its stdout is the file's content followed
// by the exec's sentinel line (procFileContent).
func procFileExec(mode, path string, maxBytes int) ExecConfig {
	ec := userShellExec(procFileScript, mode, path, strconv.Itoa(maxBytes))
	ec.AttachStdout = true
	ec.AttachStderr = true
	return ec
}

// procFileContent returns the file's content from the stdout of the
// procFileExec ec that exited 0: what precedes its sentinel line, which the
// EXIT trap prints right after dd's output (so it ends stdout). ok is false
// without it: the script did not run (a variable such as
// LD_TRACE_LOADED_OBJECTS in the image's ENV makes the shell exit 0 at once).
func procFileContent(ec ExecConfig, stdout []byte) (string, bool) {
	s, ok := strings.CutSuffix(string(stdout), ec.rootSentinel+"\n")
	if !ok || ec.rootSentinel == "" {
		return "", false
	}
	return s, true
}

// readProcFile reads at most maxBytes of the proc file at path in container
// cid (its end if tail), bounded as described above. ok is false when the
// file is missing, or unreadable for any reason a bot could cause (then it
// is logged, rate limited, for pod). err is set only when the engine fails
// or ctx ends, never for the file itself.
func (m *SandboxManager) readProcFile(ctx context.Context, pod, cid, path string, maxBytes int, tail bool) (content string, ok bool, err error) {
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	mode := "head"
	if tail {
		mode = "tail"
	}
	rctx, cancel := context.WithTimeout(ctx, procFileReadTimeout)
	defer cancel()
	ec := procFileExec(mode, path, maxBytes)
	execID, err := m.docker.CreateExec(rctx, cid, ec)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, err
	}
	// Room for the content and the sentinel line after it.
	stdout := &capBuffer{max: maxBytes + len(ec.rootSentinel) + 1, cut: cancel}
	stderr := &capBuffer{max: 4 << 10}
	code, err := m.docker.StartExecStream(rctx, execID, nil, stdout, stderr)
	switch {
	case stdout.over:
		m.procWarn.warn(pod, path, "it gave more than "+strconv.Itoa(maxBytes)+" bytes")
		return "", false, nil
	case ctx.Err() != nil:
		return "", false, ctx.Err()
	case err != nil && rctx.Err() != nil:
		m.procWarn.warn(pod, path, "its read did not end in "+procFileReadTimeout.String())
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	switch code {
	case 0:
		content, ran := procFileContent(ec, stdout.buf)
		switch {
		case !ran:
			m.procWarn.warn(pod, "", "background job files are unreadable: the read script exits 0 without running (does the sandbox image set LD_TRACE_LOADED_OBJECTS?)")
			return "", false, nil
		case len(content) > maxBytes:
			m.procWarn.warn(pod, path, "it gave more than "+strconv.Itoa(maxBytes)+" bytes")
			return "", false, nil
		}
		return content, true, nil
	case 1:
		return "", false, nil
	case 3:
		m.procWarn.warn(pod, "", "the sandbox image lacks timeout, stat or a dd with iflag=nofollow,nonblock; background job files are unreadable (jobs never report their exit)")
		return "", false, nil
	case 4:
		m.procWarn.warn(pod, path, "it is not a regular file (or is a symlink)")
		return "", false, nil
	case 137:
		m.procWarn.warn(pod, path, "its read was killed after "+strconv.Itoa(procFileKillAfter)+"s")
		return "", false, nil
	default:
		m.procWarn.warn(pod, path, "its read failed (exit "+strconv.Itoa(code)+"): "+strings.TrimSpace(string(stderr.buf)))
		return "", false, nil
	}
}

// readProcLogTail reads the last maxBytes (at most) of the log at path, like
// readProcFile. When the log is longer, the window starts mid-line, so its
// first, partial line is dropped (unless it is the only line). It reads one
// byte more than maxBytes to tell a log of exactly maxBytes, whose first line
// is whole, from a longer one.
func (m *SandboxManager) readProcLogTail(ctx context.Context, pod, cid, path string, maxBytes int) (string, bool, error) {
	content, _, ok, err := m.readProcLogTailCut(ctx, pod, cid, path, maxBytes)
	return content, ok, err
}

// readProcLogTailCut is readProcLogTail that also reports whether the log
// was longer than maxBytes (cut).
func (m *SandboxManager) readProcLogTailCut(ctx context.Context, pod, cid, path string, maxBytes int) (content string, cut, ok bool, err error) {
	raw, ok, err := m.readProcFile(ctx, pod, cid, path, maxBytes+1, true)
	return procLogTrim(raw, maxBytes), len(raw) > maxBytes, ok, err
}

// bashOutput is a foreground command's output for RunBash: the last
// procFileBashTail bytes of its log (backlog #112), behind a note when the
// log was longer. A log that is not a regular file reads as empty (and is
// logged, as readProcFile does).
func (m *SandboxManager) bashOutput(ctx context.Context, pod, cid, logPath string) string {
	out, cut, _, _ := m.readProcLogTailCut(ctx, pod, cid, logPath, procFileBashTail)
	if cut {
		out = "[output truncated: showing its last " + strconv.Itoa(procFileBashTail>>10) + " KiB]\n" + out
	}
	return out
}

// procLogTrim cuts s, the last maxBytes+1 (at most) bytes of a log, to its
// last maxBytes, dropping the first, partial line when s was cut.
func procLogTrim(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// s[0] is the byte before the window: when it is a newline, the window
	// starts on a whole line.
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
		return s[i+1:]
	}
	return s[len(s)-maxBytes:]
}

// procLogLines returns the last n lines of s like `tail -n` (s ending in a
// newline keeps it); n <= 0 returns s whole.
func procLogLines(s string, n int) string {
	if n <= 0 {
		return s
	}
	trailing := strings.HasSuffix(s, "\n")
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	if n >= len(lines) {
		return s
	}
	out := strings.Join(lines[len(lines)-n:], "\n")
	if trailing {
		out += "\n"
	}
	return out
}

// procWarnLimiter logs each (pod, path) warning at most once per
// procFileWarnEvery, remembering at most procFileWarnMax keys.
type procWarnLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
	now  func() time.Time // tests
}

var errProcWarnSuppressed = errors.New("suppressed")

// warn logs a warning unless the same one was logged recently. It returns
// errProcWarnSuppressed when it did not log (for tests).
func (l *procWarnLimiter) warn(pod, path, why string) error {
	l.mu.Lock()
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	key := pod + "\x00" + path + "\x00" + why
	if t, seen := l.last[key]; seen && now.Sub(t) < procFileWarnEvery {
		l.mu.Unlock()
		return errProcWarnSuppressed
	}
	if len(l.last) >= procFileWarnMax {
		for k, t := range l.last {
			if now.Sub(t) >= procFileWarnEvery {
				delete(l.last, k)
			}
		}
		if len(l.last) >= procFileWarnMax {
			l.mu.Unlock()
			return errProcWarnSuppressed
		}
	}
	l.last[key] = now
	l.mu.Unlock()
	if path == "" {
		log.Printf("ratchet [WARN] Pod %q: %s", pod, why)
	} else {
		log.Printf("ratchet [WARN] Pod %q: background job file %s treated as missing: %s", pod, path, why)
	}
	return nil
}
