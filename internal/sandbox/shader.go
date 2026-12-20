package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Shader rendering (the shader_screenshot / shader_filmstrip bot tools).
//
// A bot's shader source is untrusted, so it is rendered only inside the Pod's
// own container, on the CPU: a fresh headless Chromium (the same binary as the
// CDP preview, but never the shared preview browser, so a hung shader cannot
// stall the owner's Preview pane) loads a self-contained harness page with
// --dump-dom and software WebGL2 (ANGLE on SwiftShader). There is no GPU
// device, no new mount or capability, and nothing is fetched. Every run gets
// its own private directory in /dev/shm (memory: an encrypted Pod's shader
// source never touches the container's disk layer; with no writable /dev/shm
// the run refuses rather than fall back to /tmp), a wall-clock timeout(1)
// that kills Chromium's whole process group (timeout makes itself the group
// leader, and the browser, zygotes, GPU and renderer processes all stay in
// it), a final SIGKILL to that group when the script exits for any reason,
// and per-process data/file-size limits.

const (
	// shaderMaxPageBytes bounds the harness page accepted on stdin.
	shaderMaxPageBytes = 1 << 20
	// shaderDataLimitKB is RLIMIT_DATA (ulimit -d) for each Chromium process.
	// A full-budget render (one 1920x1080 frame) needs between 512 MiB and
	// 1 GiB in one process on arm64; 2 GiB leaves room for other builds. A
	// process that hits the limit stalls rather than exits, so it costs one
	// timeout.
	shaderDataLimitKB = 2 << 20 // 2 GiB
	// shaderFileLimitKB is RLIMIT_FSIZE (ulimit -f) for each Chromium process.
	shaderFileLimitKB = 64 << 10 // 64 MiB
	// shaderKillGrace is how long after SIGTERM the process group gets SIGKILL.
	shaderKillGrace = 2
)

// shaderRenderScript runs one headless Chromium render of the harness page read
// from stdin. Arguments: $1 timeout seconds, $2 max page bytes, $3 RLIMIT_DATA
// KB, $4 RLIMIT_FSIZE KB, $5 kill grace seconds. All are integers produced by
// Ratchet; nothing from a tool argument is interpolated. Exit codes: 127 no
// Chromium, 90 setup failed, 91 no writable /dev/shm, otherwise timeout(1)'s
// (124 = timed out).
const shaderRenderScript = `# ratchet-shader-render
set -u
TMO="$1"; MAXIN="$2"; DATAKB="$3"; FSIZEKB="$4"; GRACE="$5"
umask 077
SHM="${RATCHET_SHADER_SHM:-/dev/shm}"
if [ ! -d "$SHM" ] || [ ! -w "$SHM" ]; then
  echo "no writable $SHM: refusing to keep the shader source on the container's disk" >&2
  exit 91
fi
D="$(mktemp -d "$SHM/ratchet-shader.XXXXXXXXXX")" || exit 90
TPID=""
cleanup() {
  # timeout(1) leads Chromium's process group; kill whatever is left in it.
  if [ -n "$TPID" ]; then kill -KILL -- "-$TPID" 2>/dev/null; fi
  rm -rf "$D" 2>/dev/null
}
trap cleanup EXIT
trap 'exit 143' INT TERM HUP
head -c "$MAXIN" > "$D/page.html" || exit 90
[ -s "$D/page.html" ] || exit 90
mkdir -p "$D/profile" "$D/home/.config" "$D/home/.cache" || exit 90

CHROME="${RATCHET_CHROMIUM_BIN:-/usr/local/bin/ratchet-chromium}"
if [ ! -x "$CHROME" ]; then
  CHROME="$(find "${PLAYWRIGHT_BROWSERS_PATH:-/opt/ratchet-browser}" -type f \( -name chrome-headless-shell -o -name headless_shell \) -perm -111 2>/dev/null | sort | head -n 1)"
fi
if [ -z "$CHROME" ] || [ ! -x "$CHROME" ]; then
  echo "headless Chromium not found in this Pod's sandbox image" >&2
  exit 127
fi
HEADLESS="--headless=new"
case "$(basename "$(readlink -f "$CHROME" 2>/dev/null || printf '%s' "$CHROME")")" in
  *headless*) HEADLESS="--headless" ;;
esac

ulimit -c 0 2>/dev/null
ulimit -d "$DATAKB" 2>/dev/null
ulimit -f "$FSIZEKB" 2>/dev/null

HOME="$D/home" XDG_CONFIG_HOME="$D/home/.config" XDG_CACHE_HOME="$D/home/.cache" \
  timeout -k "$GRACE" "$TMO" "$CHROME" "$HEADLESS" \
  --no-sandbox \
  --use-gl=angle \
  --use-angle=swiftshader \
  --enable-unsafe-swiftshader \
  --enable-webgl \
  --ignore-gpu-blocklist \
  --disable-gpu-shader-disk-cache \
  --disable-dev-shm-usage \
  --dbus-stub \
  --no-first-run \
  --no-default-browser-check \
  --disable-background-networking \
  --disable-component-update \
  --disable-default-apps \
  --disable-extensions \
  --disable-sync \
  --disable-breakpad \
  --mute-audio \
  --host-resolver-rules="MAP * ~NOTFOUND" \
  --proxy-server="127.0.0.1:9" \
  --user-data-dir="$D/profile" \
  --dump-dom "file://$D/page.html" 2>"$D/stderr" </dev/null &
TPID=$!
wait "$TPID"
ec=$?
if [ "$ec" -ne 0 ]; then
  tail -c 4000 "$D/stderr" >&2 2>/dev/null
fi
exit "$ec"
`

// shaderRenderCmd is the exec argv for one render.
func shaderRenderCmd(timeoutSecs int) []string {
	return []string{"sh", "-c", shaderRenderScript, "ratchet-shader-render",
		strconv.Itoa(timeoutSecs),
		strconv.Itoa(shaderMaxPageBytes),
		strconv.Itoa(shaderDataLimitKB),
		strconv.Itoa(shaderFileLimitKB),
		strconv.Itoa(shaderKillGrace),
	}
}

// limitedBuffer keeps at most max bytes and records whether more arrived.
type limitedBuffer struct {
	buf      []byte
	max      int
	overflow bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	room := l.max - len(l.buf)
	if room <= 0 {
		l.overflow = l.overflow || n > 0
		return n, nil
	}
	if len(p) > room {
		p = p[:room]
		l.overflow = true
	}
	l.buf = append(l.buf, p...)
	return n, nil
}

// shaderExitError turns the render script's exit status into an error.
func shaderExitError(code int, elapsed, timeout time.Duration, stderr string) error {
	switch {
	case code == 0:
		return nil
	case code == 124 || (code == 128+9 && elapsed >= timeout):
		return model.ErrShaderTimeout
	case code == 127:
		return ErrCDPBrowserNotFound
	case code == 91:
		return errors.New("sandbox: this Pod has no writable /dev/shm, and shader renders refuse to keep the shader source on the container's disk")
	}
	detail := strings.TrimSpace(stderr)
	if len(detail) > 2000 {
		detail = detail[len(detail)-2000:]
	}
	if detail != "" {
		return fmt.Errorf("sandbox: shader renderer failed (exit %d): %s", code, detail)
	}
	return fmt.Errorf("sandbox: shader renderer failed (exit %d)", code)
}

// RenderShaderPage implements model.ShaderRenderer.
func (m *SandboxManager) RenderShaderPage(ctx context.Context, pod model.Pod, page []byte, timeout time.Duration, maxOutput int) ([]byte, error) {
	if len(page) == 0 || len(page) > shaderMaxPageBytes {
		return nil, fmt.Errorf("sandbox: shader harness page must be 1..%d bytes", shaderMaxPageBytes)
	}
	if maxOutput <= 0 {
		return nil, errors.New("sandbox: shader render needs an output limit")
	}
	secs := int((timeout + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return nil, model.ErrPodLocked
		}
	}
	ps := m.getPodState(podKey(pod))

	// One render at a time per Pod (a render is CPU-bound for up to its
	// timeout); a caller whose ctx ends while waiting gives up at once.
	release, err := acquireShaderSlot(ctx, ps)
	if err != nil {
		return nil, err
	}
	defer release()

	lctx, unlock := ps.lock(ctx)
	ps.pod = pod
	containerID, err := m.ensureLocked(lctx, ps, pod)
	unlock()
	if err != nil {
		return nil, err
	}

	return renderShaderInContainer(ctx, m.docker, containerID, page, secs, maxOutput)
}

// acquireShaderSlot waits for the Pod's single shader-render slot, or for ctx
// to end (a cancelled turn, a caller deadline), whichever comes first.
func acquireShaderSlot(ctx context.Context, ps *podState) (release func(), err error) {
	select {
	case ps.shaderSlot <- struct{}{}:
		return func() { <-ps.shaderSlot }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("sandbox: waiting for this Pod's previous shader render: %w", ctx.Err())
	}
}

// renderShaderInContainer runs shaderRenderScript in containerID with page on
// stdin and returns its stdout (at most maxOutput bytes).
func renderShaderInContainer(ctx context.Context, docker *DockerClient, containerID string, page []byte, secs, maxOutput int) ([]byte, error) {
	execID, err := docker.CreateExec(ctx, containerID, ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		User:         sandboxUserSpec,
		Env:          []string{"PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser"},
		Cmd:          shaderRenderCmd(secs),
	})
	if err != nil {
		return nil, err
	}
	// The exec's own deadline is a backstop beyond the in-container timeout
	// and kill grace; the in-container timeout is what stops Chromium.
	execCtx, cancel := context.WithTimeout(ctx, time.Duration(secs+shaderKillGrace+15)*time.Second)
	defer cancel()
	stdout := &limitedBuffer{max: maxOutput}
	stderr := &cappedBuffer{cap: 8 << 10}
	start := time.Now()
	code, err := docker.StartExecStream(execCtx, execID, bytes.NewReader(page), stdout, stderr)
	elapsed := time.Since(start)
	if err != nil {
		if execCtx.Err() != nil && ctx.Err() == nil {
			return nil, model.ErrShaderTimeout
		}
		return nil, err
	}
	if err := shaderExitError(code, elapsed, time.Duration(secs)*time.Second, stderr.String()); err != nil {
		return nil, err
	}
	if stdout.overflow {
		return nil, fmt.Errorf("sandbox: shader renderer output exceeded %d bytes", maxOutput)
	}
	return stdout.buf, nil
}
