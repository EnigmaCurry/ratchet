package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// DefaultPodCDPPort is the fallback Pod-local loopback port for headless
// Chromium's Chrome DevTools Protocol endpoint when an OS-assigned ephemeral
// port cannot be selected (e.g. python3 absent), and is always reserved from
// previewing.
const DefaultPodCDPPort = 9222

// ErrCDPBrowserNotFound is returned when the Pod's sandbox image does not have
// a usable headless Chromium binary installed.
var ErrCDPBrowserNotFound = errors.New("headless Chromium not found in Pod; rebuild sandbox image with 'just sandbox-image'")

// ensurePodCDPScript starts or reuses a Pod-local headless Chromium bound
// strictly to 127.0.0.1 with an isolated /tmp profile and /tmp HOME/XDG dirs
// (never touching /workspace) and ANGLE + SwiftShader software WebGL/WebGL2
// enabled for GPU-less containers. It prints the listening loopback port on
// stdout, or exits 127 when no Chromium binary is installed.
const ensurePodCDPScript = `# ratchet-cdp-ensure
set -u

STATE_DIR="${RATCHET_CDP_STATE_DIR:-/tmp}"
PID_FILE="${STATE_DIR}/ratchet-cdp.pid"
PORT_FILE="${STATE_DIR}/ratchet-cdp.port"
LOG_FILE="${STATE_DIR}/ratchet-cdp.log"
PROFILE_DIR="${STATE_DIR}/ratchet-cdp-profile"
HOME_DIR="${STATE_DIR}/ratchet-cdp-home"
PREF_PORT="${RATCHET_CDP_PORT:-0}"
BROWSERS_DIR="${PLAYWRIGHT_BROWSERS_PATH:-/opt/ratchet-browser}"
RATCHET_CHROMIUM="${RATCHET_CHROMIUM_BIN:-/usr/local/bin/ratchet-chromium}"

cdp_alive() {
  _p="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsS --max-time 2 "http://127.0.0.1:${_p}/json/version" >/dev/null 2>&1
    return $?
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$_p" <<'PYEOF' >/dev/null 2>&1
import sys, urllib.request
with urllib.request.urlopen("http://127.0.0.1:%s/json/version" % sys.argv[1], timeout=2) as r:
    sys.exit(0 if r.status == 200 else 1)
PYEOF
    return $?
  fi
  return 1
}

if [ -f "$PID_FILE" ] && [ -f "$PORT_FILE" ]; then
  OLD_PID="$(cat "$PID_FILE" 2>/dev/null || true)"
  OLD_PORT="$(cat "$PORT_FILE" 2>/dev/null || true)"
  if [ -n "$OLD_PID" ] && [ -n "$OLD_PORT" ] && kill -0 "$OLD_PID" 2>/dev/null; then
    if cdp_alive "$OLD_PORT"; then
      printf '%s\n' "$OLD_PORT"
      exit 0
    fi
  fi
fi

is_snap_stub() {
  _f="$1"
  [ ! -f "$_f" ] && return 1
  _sz="$(wc -c < "$_f" 2>/dev/null || echo 99999)"
  if [ "$_sz" -lt 8192 ] 2>/dev/null && grep -qi "snap" "$_f" 2>/dev/null; then
    return 0
  fi
  return 1
}

find_browser_bin() {
  [ ! -d "$BROWSERS_DIR" ] && return 1
  _found="$(find "$BROWSERS_DIR" -type f "$@" 2>/dev/null | sort | while IFS= read -r _cand; do
    if [ -x "$_cand" ] && ! is_snap_stub "$_cand"; then
      printf '%s\n' "$_cand"
      break
    fi
  done)"
  if [ -n "$_found" ]; then
    printf '%s' "$_found"
    return 0
  fi
  return 1
}

find_chrome() {
  if [ -n "${CHROME_BIN:-}" ] && [ -x "${CHROME_BIN}" ]; then
    if ! is_snap_stub "${CHROME_BIN}"; then
      printf '%s' "${CHROME_BIN}"
      return 0
    fi
  fi
  if [ -x "$RATCHET_CHROMIUM" ] && ! is_snap_stub "$RATCHET_CHROMIUM"; then
    _rc_real="$(readlink -f "$RATCHET_CHROMIUM" 2>/dev/null || printf '%s' "$RATCHET_CHROMIUM")"
    case "$_rc_real" in
      "${BROWSERS_DIR}/"*/chrome)
        _hs="$(find_browser_bin \( -name chrome-headless-shell -o -name headless_shell \) || true)"
        if [ -n "$_hs" ]; then
          printf '%s' "$_hs"
          return 0
        fi
        ;;
    esac
    printf '%s' "$RATCHET_CHROMIUM"
    return 0
  fi
  _c="$(find_browser_bin \( -name chrome-headless-shell -o -name headless_shell \) || true)"
  if [ -n "$_c" ]; then
    printf '%s' "$_c"
    return 0
  fi
  _c="$(find_browser_bin -name chrome || true)"
  if [ -n "$_c" ]; then
    printf '%s' "$_c"
    return 0
  fi
  for _cand in chromium google-chrome-stable google-chrome chromium-browser; do
    _path="$(command -v "$_cand" 2>/dev/null || true)"
    if [ -n "$_path" ] && [ -x "$_path" ] && ! is_snap_stub "$_path"; then
      printf '%s' "$_path"
      return 0
    fi
  done
  return 1
}

CHROME="$(find_chrome || true)"
if [ -z "$CHROME" ]; then
  exit 127
fi

pick_port() {
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$PREF_PORT" <<'PYEOF'
import socket, sys
pref = int(sys.argv[1]) if sys.argv[1] else 0
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
if pref > 0:
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    try:
        s.bind(("127.0.0.1", pref))
        port = pref
    except OSError:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
else:
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
s.close()
print(port)
PYEOF
    return 0
  fi
  if [ "$PREF_PORT" -gt 0 ] 2>/dev/null; then
    printf '%s\n' "$PREF_PORT"
  else
    printf '9222\n'
  fi
}

PORT="$(pick_port | tr -d '[:space:]')"
if [ -z "$PORT" ] || [ "$PORT" = "0" ]; then
  PORT="9222"
fi

rm -f "$PROFILE_DIR/SingletonLock" "$PROFILE_DIR/SingletonCookie" "$PROFILE_DIR/SingletonSocket" 2>/dev/null || true
mkdir -p "$PROFILE_DIR" "$HOME_DIR/.config" "$HOME_DIR/.cache"
chmod 700 "$PROFILE_DIR" "$HOME_DIR" 2>/dev/null || true

REAL_CHROME="$(readlink -f "$CHROME" 2>/dev/null || printf '%s' "$CHROME")"
if [ -z "$REAL_CHROME" ]; then
  REAL_CHROME="$CHROME"
fi
HEADLESS_FLAG="--headless=new"
case "$(basename "$REAL_CHROME")" in
  *headless*) HEADLESS_FLAG="--headless" ;;
esac

HOME="$HOME_DIR" \
XDG_CONFIG_HOME="$HOME_DIR/.config" \
XDG_CACHE_HOME="$HOME_DIR/.cache" \
nohup "$CHROME" \
  "$HEADLESS_FLAG" \
  --no-sandbox \
  --use-gl=angle \
  --use-angle=swiftshader \
  --enable-webgl \
  --ignore-gpu-blocklist \
  --enable-unsafe-swiftshader \
  --disable-dev-shm-usage \
  --dbus-stub \
  --no-first-run \
  --no-default-browser-check \
  --no-service-autorun \
  --password-store=basic \
  --use-mock-keychain \
  --disable-background-networking \
  --disable-background-timer-throttling \
  --disable-backgrounding-occluded-windows \
  --disable-renderer-backgrounding \
  --disable-breakpad \
  --disable-client-side-phishing-detection \
  --disable-component-extensions-with-background-pages \
  --disable-component-update \
  --disable-default-apps \
  --disable-extensions \
  --disable-field-trial-config \
  --disable-sync \
  --metrics-recording-only \
  --mute-audio \
  --hide-scrollbars \
  "--remote-debugging-address=127.0.0.1" \
  "--remote-debugging-port=${PORT}" \
  "--user-data-dir=${PROFILE_DIR}" \
  about:blank >"$LOG_FILE" 2>&1 </dev/null &
PID=$!
printf '%s\n' "$PID" > "$PID_FILE"
printf '%s\n' "$PORT" > "$PORT_FILE"

i=0
while [ "$i" -lt 100 ]; do
  if cdp_alive "$PORT"; then
    printf '%s\n' "$PORT"
    exit 0
  fi
  if ! kill -0 "$PID" 2>/dev/null; then
    cat "$LOG_FILE" >&2 2>/dev/null || true
    exit 1
  fi
  sleep 0.1 2>/dev/null || sleep 1
  i=$((i + 1))
done

cat "$LOG_FILE" >&2 2>/dev/null || true
kill -KILL "$PID" 2>/dev/null || true
rm -f "$PID_FILE" "$PORT_FILE" 2>/dev/null || true
exit 1
`

// stopPodCDPScript terminates the Pod-local headless Chromium process tree and
// removes its ephemeral /tmp profile, HOME/XDG directories, and state files.
const stopPodCDPScript = `# ratchet-cdp-stop
set -u

STATE_DIR="${RATCHET_CDP_STATE_DIR:-/tmp}"
PID_FILE="${STATE_DIR}/ratchet-cdp.pid"
PORT_FILE="${STATE_DIR}/ratchet-cdp.port"
LOG_FILE="${STATE_DIR}/ratchet-cdp.log"
PROFILE_DIR="${STATE_DIR}/ratchet-cdp-profile"
HOME_DIR="${STATE_DIR}/ratchet-cdp-home"

collect_pids() {
  _pids=""
  if [ -f "$PID_FILE" ]; then
    _p="$(cat "$PID_FILE" 2>/dev/null | tr -d '[:space:]')"
    case "$_p" in
      ''|*[!0-9]*) ;;
      *) _pids="$_p" ;;
    esac
  fi
  for _d in /proc/[0-9]*; do
    _pid="${_d#/proc/}"
    [ "$_pid" = "$$" ] && continue
    if [ -r "$_d/cmdline" ] && tr '\0' ' ' < "$_d/cmdline" 2>/dev/null | grep -q -- "--user-data-dir=${PROFILE_DIR}"; then
      _pids="$_pids $_pid"
    fi
  done
  printf '%s' "$_pids"
}

PIDS="$(collect_pids)"
if [ -n "$PIDS" ]; then
  for _p in $PIDS; do
    kill -TERM "$_p" 2>/dev/null || true
  done
  i=0
  while [ "$i" -lt 10 ]; do
    ALIVE=""
    for _p in $PIDS; do
      if kill -0 "$_p" 2>/dev/null; then
        ALIVE="$ALIVE $_p"
      fi
    done
    [ -z "$ALIVE" ] && break
    sleep 0.05 2>/dev/null || sleep 1
    i=$((i + 1))
  done
  for _p in $PIDS; do
    kill -KILL "$_p" 2>/dev/null || true
  done
fi

rm -rf "$PID_FILE" "$PORT_FILE" "$LOG_FILE" "$PROFILE_DIR" "$HOME_DIR" 2>/dev/null || true
exit 0
`

// PodCDPPort returns the last known active Pod-local loopback CDP port for pod
// (or 0 when no CDP browser is active).
func (m *SandboxManager) PodCDPPort(pod model.Pod) int {
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	port := ps.cdpPort
	ps.mu.Unlock()
	return port
}

// EnsurePodCDP starts (or reuses) a Pod-local headless Chromium listening only
// on 127.0.0.1 inside pod's container and returns its loopback CDP port.
//
// When wake is false (passive/UI preview), a sleeping Pod is never booted and
// returns ErrPodNotRunning. Locked encrypted Pods always return model.ErrPodLocked,
// and EnsurePodCDP never extends an encrypted Pod's FIDO auto-lockout window.
func (m *SandboxManager) EnsurePodCDP(ctx context.Context, pod model.Pod, wake bool) (int, error) {
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return 0, model.ErrPodLocked
		}
	}

	var containerID string
	var err error
	if wake {
		containerID, err = m.EnsurePodRunning(ctx, pod)
		if err != nil {
			return 0, err
		}
	} else {
		containerID, err = m.resolveRunningContainerID(ctx, pod)
		if err != nil {
			return 0, err
		}
		if containerID == "" {
			return 0, ErrPodNotRunning
		}
	}

	ps := m.getPodState(podKey(pod))
	ps.cdpMu.Lock()
	defer ps.cdpMu.Unlock()

	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return 0, model.ErrPodLocked
		}
	}

	stdout, stderr, code, err := m.execInContainer(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
		User:         sandboxUserSpec,
		Env: []string{
			"HOME=/tmp/ratchet-cdp-home",
			"XDG_CONFIG_HOME=/tmp/ratchet-cdp-home/.config",
			"XDG_CACHE_HOME=/tmp/ratchet-cdp-home/.cache",
			"PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser",
			"RATCHET_CDP_PORT=0",
		},
		Cmd: []string{"sh", "-c", ensurePodCDPScript},
	}, false)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return 0, ErrPodNotRunning
		}
		return 0, fmt.Errorf("sandbox: ensure pod cdp: %w", err)
	}
	if code == 127 {
		return 0, ErrCDPBrowserNotFound
	}
	if code != 0 {
		detail := strings.TrimSpace(stderr)
		if detail != "" {
			return 0, fmt.Errorf("sandbox: start headless Chromium failed (exit %d): %s", code, detail)
		}
		return 0, fmt.Errorf("sandbox: start headless Chromium failed (exit %d)", code)
	}

	portStr := strings.TrimSpace(stdout)
	if idx := strings.LastIndexByte(portStr, '\n'); idx >= 0 {
		portStr = strings.TrimSpace(portStr[idx+1:])
	}
	port, perr := strconv.Atoi(portStr)
	if perr != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("sandbox: invalid pod cdp port %q", portStr)
	}

	ps.mu.Lock()
	ps.cdpPort = port
	ps.mu.Unlock()
	return port, nil
}

// DialPodCDP ensures the Pod's local headless Chromium is running and opens a
// loopback byte stream to its CDP port via DialPodPort.
func (m *SandboxManager) DialPodCDP(ctx context.Context, pod model.Pod, wake bool) (net.Conn, int, error) {
	port, err := m.EnsurePodCDP(ctx, pod, wake)
	if err != nil {
		return nil, 0, err
	}
	conn, err := m.DialPodPort(ctx, pod, port)
	if err != nil {
		return nil, 0, err
	}
	return conn, port, nil
}

// StopPodCDP terminates any running Pod-local headless Chromium process and
// cleans up its /tmp profile and HOME/XDG dirs. It never wakes a sleeping Pod
// and never touches the Vault keyring.
func (m *SandboxManager) StopPodCDP(ctx context.Context, pod model.Pod) error {
	ps := m.getPodState(podKey(pod))
	ps.cdpMu.Lock()
	defer ps.cdpMu.Unlock()

	ps.mu.Lock()
	ps.cdpPort = 0
	ps.mu.Unlock()

	containerID, err := m.resolveRunningContainerID(ctx, pod)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if containerID == "" {
		return nil
	}

	_, _, _, err = m.execInContainer(ctx, containerID, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
		User:         sandboxUserSpec,
		Cmd:          []string{"sh", "-c", stopPodCDPScript},
	}, false)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
