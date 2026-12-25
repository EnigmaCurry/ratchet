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

// podCDPDiscoveryPath is the ephemeral Pod-local JSON discovery file published
// while shared headless Chromium is running so Pod-local scripts can inspect
// the active loopback CDP endpoint without hardcoding a port or touching
// /workspace.
const podCDPDiscoveryPath = "/tmp/ratchet-cdp.json"

// ErrCDPBrowserNotFound is returned when the Pod's sandbox image does not have
// a usable headless Chromium binary installed.
var ErrCDPBrowserNotFound = errors.New("headless Chromium not found in Pod; rebuild sandbox image with 'just sandbox-image'")

// ensurePodCDPScript starts or reuses a Pod-local headless Chromium bound
// strictly to 127.0.0.1 with an isolated /tmp profile and /tmp HOME/XDG dirs
// (never touching /workspace) and ANGLE + SwiftShader software WebGL/WebGL2
// enabled for GPU-less containers. Whenever Chromium is verified listening, it
// atomically publishes /tmp/ratchet-cdp.json (mode 0600) from /json/version and
// prints the listening loopback port on stdout, or exits 127 when no Chromium
// binary is installed.
const ensurePodCDPScript = `# ratchet-cdp-ensure
set -u

STATE_DIR="${RATCHET_CDP_STATE_DIR:-/tmp}"
PID_FILE="${STATE_DIR}/ratchet-cdp.pid"
PORT_FILE="${STATE_DIR}/ratchet-cdp.port"
LOG_FILE="${STATE_DIR}/ratchet-cdp.log"
DISCOVERY_FILE="${RATCHET_CDP_DISCOVERY_PATH:-${STATE_DIR}/ratchet-cdp.json}"
PROFILE_DIR="${STATE_DIR}/ratchet-cdp-profile"
HOME_DIR="${STATE_DIR}/ratchet-cdp-home"
PREF_PORT="${RATCHET_CDP_PORT:-0}"
BROWSERS_DIR="${PLAYWRIGHT_BROWSERS_PATH:-/opt/ratchet-browser}"
RATCHET_CHROMIUM="${RATCHET_CHROMIUM_BIN:-/usr/local/bin/ratchet-chromium}"

is_uint() {
  case "$1" in
    ''|*[!0-9]*) return 1 ;;
    *) return 0 ;;
  esac
}

cdp_alive_and_publish() {
  _p="$1"
  _pid="$2"
  if ! is_uint "$_p" || ! is_uint "$_pid" || [ "$_p" -le 0 ] || [ "$_p" -gt 65535 ] || [ "$_pid" -le 0 ]; then
    return 1
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$_p" "$_pid" "$DISCOVERY_FILE" <<'PYEOF' >/dev/null 2>&1
import json, os, sys, tempfile, urllib.request

port = int(sys.argv[1])
pid = int(sys.argv[2])
disc_path = sys.argv[3]
if port <= 0 or port > 65535 or pid <= 0:
    sys.exit(1)
http_url = "http://127.0.0.1:%d" % port

opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
with opener.open(http_url + "/json/version", timeout=2) as resp:
    if resp.status != 200:
        sys.exit(1)
    raw = resp.read()

info = json.loads(raw.decode("utf-8"))
if not isinstance(info, dict):
    sys.exit(1)
ws_url = info.get("webSocketDebuggerUrl")
if not isinstance(ws_url, str) or not ws_url.strip():
    sys.exit(1)

payload = json.dumps(
    {
        "port": port,
        "pid": pid,
        "http_url": http_url,
        "ws_url": ws_url.strip(),
    },
    indent=2,
) + "\n"

dir_name = os.path.dirname(disc_path) or "."
base_name = os.path.basename(disc_path)
os.makedirs(dir_name, exist_ok=True)
fd, tmp_path = tempfile.mkstemp(prefix=base_name + ".tmp.", dir=dir_name)
try:
    os.fchmod(fd, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        fd = -1
        f.write(payload)
        f.flush()
    os.replace(tmp_path, disc_path)
except Exception:
    if fd >= 0:
        os.close(fd)
    try:
        os.unlink(tmp_path)
    except OSError:
        pass
    raise
PYEOF
    return $?
  fi
  if command -v curl >/dev/null 2>&1; then
    _raw="$(curl --noproxy '*' -fsS --max-time 2 "http://127.0.0.1:${_p}/json/version" 2>/dev/null)" || return 1
    _http_url="http://127.0.0.1:${_p}"
    _payload=""
    if command -v jq >/dev/null 2>&1; then
      _ws="$(printf '%s' "$_raw" | jq -er 'if type == "object" and (.webSocketDebuggerUrl | type == "string") then (.webSocketDebuggerUrl | gsub("^\\s+|\\s+$"; "")) else empty end | select(length > 0)' 2>/dev/null)" || return 1
      _payload="$(jq -n --argjson port "$_p" --argjson pid "$_pid" --arg http_url "$_http_url" --arg ws_url "$_ws" '{port: $port, pid: $pid, http_url: $http_url, ws_url: $ws_url}' 2>/dev/null)" || return 1
    else
      _ws="$(printf '%s' "$_raw" | tr -d '\r\n' | sed -n 's/.*"webSocketDebuggerUrl"[[:space:]]*:[[:space:]]*"\([^"\\]*\)".*/\1/p')"
      _ws="$(printf '%s' "$_ws" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')"
      case "$_ws" in
        ws://*|wss://*) ;;
        *) return 1 ;;
      esac
      case "$_ws" in
        *[!a-zA-Z0-9:/._?=\&%-]*) return 1 ;;
      esac
      _payload="$(printf '{\n  "port": %s,\n  "pid": %s,\n  "http_url": "%s",\n  "ws_url": "%s"\n}' "$_p" "$_pid" "$_http_url" "$_ws")"
    fi
    if [ -d "$DISCOVERY_FILE" ] && [ ! -L "$DISCOVERY_FILE" ]; then
      return 1
    fi
    _dir="$(dirname "$DISCOVERY_FILE")"
    mkdir -p "$_dir" 2>/dev/null || return 1
    _tmp="$(umask 077 && mktemp "${DISCOVERY_FILE}.tmp.XXXXXX" 2>/dev/null)" || return 1
    chmod 600 "$_tmp" 2>/dev/null || { rm -f "$_tmp" 2>/dev/null || true; return 1; }
    if ! printf '%s\n' "$_payload" > "$_tmp" 2>/dev/null; then
      rm -f "$_tmp" 2>/dev/null || true
      return 1
    fi
    [ -L "$DISCOVERY_FILE" ] && rm -f "$DISCOVERY_FILE" 2>/dev/null || true
    if [ -d "$DISCOVERY_FILE" ]; then
      rm -f "$_tmp" 2>/dev/null || true
      return 1
    fi
    if mv -f "$_tmp" "$DISCOVERY_FILE" 2>/dev/null; then
      return 0
    fi
    rm -f "$_tmp" 2>/dev/null || true
    return 1
  fi
  return 1
}

if [ -f "$PID_FILE" ] && [ -f "$PORT_FILE" ]; then
  OLD_PID="$(tr -d '[:space:]' < "$PID_FILE" 2>/dev/null || true)"
  OLD_PORT="$(tr -d '[:space:]' < "$PORT_FILE" 2>/dev/null || true)"
  if is_uint "$OLD_PID" && is_uint "$OLD_PORT" && [ "$OLD_PID" -gt 0 ] && [ "$OLD_PORT" -gt 0 ] && kill -0 "$OLD_PID" 2>/dev/null; then
    if cdp_alive_and_publish "$OLD_PORT" "$OLD_PID"; then
      printf '%s\n' "$OLD_PORT"
      exit 0
    fi
  fi
fi

rm -f "$PID_FILE" "$PORT_FILE" "$DISCOVERY_FILE" "${DISCOVERY_FILE}.tmp."* 2>/dev/null || true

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
  _pref="${1:-$PREF_PORT}"
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$_pref" <<'PYEOF'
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
  if [ "$_pref" -gt 0 ] 2>/dev/null; then
    printf '%s\n' "$_pref"
  else
    printf '9222\n'
  fi
}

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

_max_attempts=1
if command -v python3 >/dev/null 2>&1; then
  _max_attempts=5
fi
_attempt=0
while [ "$_attempt" -lt "$_max_attempts" ]; do
  _want_port="$PREF_PORT"
  if [ "$_attempt" -gt 0 ]; then
    _want_port="0"
  fi
  PORT="$(pick_port "$_want_port" | tr -d '[:space:]')"
  if [ -z "$PORT" ] || [ "$PORT" = "0" ]; then
    PORT="9222"
  fi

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

  _exited=0
  i=0
  while [ "$i" -lt 100 ]; do
    if cdp_alive_and_publish "$PORT" "$PID"; then
      printf '%s\n' "$PORT"
      exit 0
    fi
    if ! kill -0 "$PID" 2>/dev/null; then
      _exited=1
      break
    fi
    sleep 0.1 2>/dev/null || sleep 1
    i=$((i + 1))
  done

  if [ "$_exited" -eq 1 ] && [ $((_attempt + 1)) -lt "$_max_attempts" ] && grep -Eqi 'address already in use|eaddrinuse|failed to bind' "$LOG_FILE" 2>/dev/null; then
    rm -f "$PID_FILE" "$PORT_FILE" "$DISCOVERY_FILE" "${DISCOVERY_FILE}.tmp."* 2>/dev/null || true
    _attempt=$((_attempt + 1))
    continue
  fi

  cat "$LOG_FILE" >&2 2>/dev/null || true
  kill -KILL "$PID" 2>/dev/null || true
  rm -f "$PID_FILE" "$PORT_FILE" "$DISCOVERY_FILE" "${DISCOVERY_FILE}.tmp."* 2>/dev/null || true
  exit 1
done
`

// stopPodCDPScript terminates the Pod-local headless Chromium process tree and
// removes its ephemeral /tmp profile, HOME/XDG directories, discovery JSON, and
// state files.
const stopPodCDPScript = `# ratchet-cdp-stop
set -u

STATE_DIR="${RATCHET_CDP_STATE_DIR:-/tmp}"
PID_FILE="${STATE_DIR}/ratchet-cdp.pid"
PORT_FILE="${STATE_DIR}/ratchet-cdp.port"
LOG_FILE="${STATE_DIR}/ratchet-cdp.log"
DISCOVERY_FILE="${RATCHET_CDP_DISCOVERY_PATH:-${STATE_DIR}/ratchet-cdp.json}"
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

rm -rf "$PID_FILE" "$PORT_FILE" "$LOG_FILE" "$DISCOVERY_FILE" "${DISCOVERY_FILE}.tmp."* "$PROFILE_DIR" "$HOME_DIR" 2>/dev/null || true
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

	stdout, stderr, code, err := m.execInContainer(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, []string{
		"HOME=/tmp/ratchet-cdp-home",
		"XDG_CONFIG_HOME=/tmp/ratchet-cdp-home/.config",
		"XDG_CACHE_HOME=/tmp/ratchet-cdp-home/.cache",
		"PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser",
		"RATCHET_CDP_PORT=0",
		"RATCHET_CDP_DISCOVERY_PATH=" + podCDPDiscoveryPath,
	}, "sh", "-c", ensurePodCDPScript), false)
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
// and never touches the Vault keyring. It gives up when ctx ends.
func (m *SandboxManager) StopPodCDP(ctx context.Context, pod model.Pod) error {
	ps := m.getPodState(podKey(pod))
	if err := ps.cdpMu.lockWithin(ctx); err != nil {
		return err
	}
	defer ps.cdpMu.Unlock()

	if err := ps.mu.lockWithin(ctx); err != nil {
		return err
	}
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

	_, _, _, err = m.execInContainer(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, []string{"RATCHET_CDP_DISCOVERY_PATH=" + podCDPDiscoveryPath}, "sh", "-c", stopPodCDPScript), false)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
