package sandbox

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Terminal "views": one persistent tmux session per terminal tile.
//
// The Pod's tmux server (webTermTmuxSocket) keeps one anchor session, "main",
// which holds the windows and defines "the terminal is running". A client that
// names a view (?view=<tileId> on the terminal WebSocket) never attaches to
// main: it attaches to its own session "v-<tileId>", created in main's session
// group (new-session -t main). Sessions in a group share the windows but keep
// their own current window, so two tiles can show two windows, and a reload
// comes back on the window the tile was on. Killing a view leaves the windows.

const (
	// terminalViewIDMaxLen bounds the client-supplied view (tile) id.
	terminalViewIDMaxLen = 40
	// terminalViewOrphanSeconds is how long a view may stay unattached before
	// the attach script sweeps it (7 days). Views hold no processes, only a
	// current window, so they are harmless until then.
	terminalViewOrphanSeconds = 7 * 24 * 60 * 60
	// terminalViewMax caps the view sessions in main's group: each one can open
	// a window (a shell), and tiles will be created freely by users.
	terminalViewMax = 32
	// Exit codes of the view scripts (44, "not running", is shared with the
	// legacy attach script).
	terminalExitNotRunning = 44
	terminalExitViewLimit  = 46
	terminalExitViewHeld   = 47
	// terminalViewEnv carries the (already validated) view id into the exec.
	// The scripts below never interpolate the id into their text; they read it
	// from this variable, quoted, and re-check its charset themselves.
	terminalViewEnv = "RATCHET_TERM_VIEW"
)

// terminalViewKillTimeout bounds KillPodTerminalView's exec: a stopped
// (SIGSTOP) tmux server never answers, and the request must not hang. A
// variable so tests can shorten it.
var terminalViewKillTimeout = 15 * time.Second

// ErrInvalidTerminalView is returned for a view id outside [A-Za-z0-9_-]{1,40}.
var ErrInvalidTerminalView = errors.New("invalid terminal view id")

// ErrTerminalViewLimit is returned when a Pod already has terminalViewMax views.
var ErrTerminalViewLimit = errors.New("this Pod has too many terminal views open; close some terminal tiles and try again")

// ErrTerminalViewHeld is returned when a session outside the Pod terminal's
// group holds the view's name and could not be moved aside, or when a main
// made by a client without views could not be regrouped under a unique name
// (see terminalViewSetupScript).
var ErrTerminalViewHeld = errors.New("this terminal view cannot be opened: another tmux session in the Pod is in its way; stop the terminal and start it again")

// errKillTerminalView is the generic failure of KillPodTerminalView; the
// Pod's own error text is only logged.
var errKillTerminalView = errors.New("could not close the terminal view")

// ErrTerminalViewUngrouped is returned when a "v-*" session exists but is not
// in main's session group, so killing it could destroy windows. It is refused.
var ErrTerminalViewUngrouped = errors.New("terminal view is not grouped with the pod's main tmux session")

// ValidTerminalViewID reports whether id is a safe tmux view id: 1 to 40
// characters of [A-Za-z0-9_-]. Nothing else may reach a tmux target, so ':',
// '.', '=', spaces, quotes and shell metacharacters are all refused.
func ValidTerminalViewID(id string) bool {
	if len(id) == 0 || len(id) > terminalViewIDMaxLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// terminalViewGuard re-validates the view id inside the container (defence in
// depth: the server already validated it) and derives the session name.
const terminalViewGuard = `case "${` + terminalViewEnv + `:-}" in
  ''|*[!A-Za-z0-9_-]*) echo "invalid terminal view id" >&2; exit 45 ;;
esac
[ "${#` + terminalViewEnv + `}" -le ` + "40" + ` ] || { echo "invalid terminal view id" >&2; exit 45; }
VIEW="v-$` + terminalViewEnv + `"
`

// terminalStatusScript gives the Pod's tmux a compact status line, for
// terminal tiles that are often 30-60 columns wide. tmux's defaults spend
// them on "[v-terminal-2-xxxxx] " (the view session's name, which means
// nothing to the user) on the left and '"hostname" HH:MM DD-Mon-YY' on the
// right, which squeezes the window list out of a narrow tile. Here the left
// is empty, so the window list comes first, and the right is the time alone,
// dropped below 50 columns. It is set once, when the tmux server is created
// (as mouse and history-limit are), so status settings the user makes in
// tmux by hand are kept across tile attaches; a Pod whose tmux was already
// running gets it at its next start. It is skipped when the user has a tmux
// config of their own (HOME is /workspace/home): theirs is read when the
// server starts and is never overridden.
const terminalStatusScript = `if [ ! -e "$HOME/.tmux.conf" ] && [ ! -e "$HOME/.config/tmux/tmux.conf" ]; then
  tmux -S "$SOCK" set-option -g status-left '' \; set-option -g status-left-length 0 \; set-option -g status-right '#{?#{e|<:#{client_width},50},,%H:%M}' \; set-option -g status-right-length 8 >/dev/null 2>&1 || true
fi
`

// legacyTerminalScript is the script for clients that name no view: they
// attach straight to main (and so mirror each other), exactly as before views.
func legacyTerminalScript(start bool, rows, cols int) string {
	if start {
		return `SOCK=` + webTermTmuxSocket + `
export HOME=/workspace/home TERM=xterm-256color LANG=C.UTF-8
cd /workspace 2>/dev/null || true
if ! tmux -S "$SOCK" has-session -t main 2>/dev/null; then
  tmux -S "$SOCK" new-session -d -s main -c /workspace -x ` + strconv.Itoa(cols) + ` -y ` + strconv.Itoa(rows) + `
  tmux -S "$SOCK" set-option -g mouse on >/dev/null 2>&1 || true
  tmux -S "$SOCK" set-option -g history-limit 50000 >/dev/null 2>&1 || true
  tmux -S "$SOCK" set-option -s exit-empty on >/dev/null 2>&1 || true
fi
` + terminalAttachExec + `main
`
	}
	return `SOCK=` + webTermTmuxSocket + `
export HOME=/workspace/home TERM=xterm-256color LANG=C.UTF-8
tmux -S "$SOCK" has-session -t main 2>/dev/null || exit 44
` + terminalAttachExec + `main
`
}

// terminalViewSetupScript ensures main (start mode) or requires it (attach
// mode, exit 44 when missing), sweeps orphaned views, and creates the view
// session named by $RATCHET_TERM_VIEW if it does not exist yet. It does not
// attach; terminalViewScript appends the attach.
//
//   - Re-anchoring (start mode): if main is gone (a process in the Pod killed
//     it) but a view still holds the windows (a grouped v-* session), main is
//     re-created in that group, so Start brings back the running windows
//     rather than an empty session. Only when no such view exists is a fresh
//     main created, through a short-lived g-<time>-<pid> anchor so its group
//     gets a unique name: tmux names a group after the session it is made
//     from and reuses an existing group of that name.
//   - Regrouping an ungrouped main (made by a client without views): grouping
//     with it directly would name the group "main" and could join a stale
//     group of that name, so main is renamed aside to a unique g-<time>-<pid>
//     and a new main is made in its group, in one tmux command list (atomic
//     in the server: no client sees main missing). The renamed session is
//     killed when no client is attached to it and the new main is in its
//     group (the windows live on in main), else left for the orphan sweep.
//     If the new main was not made, the renamed session holds the only copy
//     of the windows: it is kept and the script exits 47 ("out of step").
//   - A view must be in main's group. A v-<id> session outside it (left over
//     from before main was re-created, or made by another process) is never
//     attached and never killed at once: it is renamed aside to
//     x-<id>-<pid>-<epoch> (its windows stay reachable inside tmux; the pid
//     keeps two moves of one view in the same second apart, and the epoch
//     stays last for the sweep) and a fresh view is made. If it cannot be
//     moved, the script exits 47.
//   - Orphan sweep, at every view attach (the only code that runs against the
//     Pod's tmux while it is up): unattached sessions idle for more than
//     terminalViewOrphanSeconds are killed: v-* views and g-* leftovers in
//     main's group (killing them never loses a window: main holds them all),
//     and moved-aside sessions in any group, only of the exact shape
//     x-<id>-<pid>-<epoch> (a session a user names x-... is out of reach),
//     idle counted from the latest of their move (the epoch in the name),
//     last attach, last input (session_activity) and the last output in any
//     of their windows (window_activity), so a job that still prints keeps
//     its session. An x-* session can be the last holder of its windows, so
//     this kills their processes; by then nothing has used them for a week,
//     and only Stop reclaimed them before. Attached sessions, main, the attaching
//     view and anything not named v-*, g-* or x-* are never swept.
//   - At most terminalViewMax views per group: a new one beyond that exits 46.
//     The count is checked again after creation by rank (tmux session ids
//     only grow), so distinct views created at the same moment never exceed
//     the cap: the newest ones close themselves and exit 46.
//   - Creation is idempotent: when two clients create the same view at once,
//     the one that loses the race attaches to the winner's view.
//   - A new view opens on main's current window when no other session has a
//     client attached and no older tile view is in main's group (the first
//     tile of a Pod, as before views); otherwise it opens a new window,
//     current only in that view. "Older" is by session id, decided after the
//     view exists, so two tile views created at the same moment never both
//     take main's current window. A new grouped session starts on the
//     group's lowest window, not main's current one (checked against tmux
//     3.5a), so the window is selected explicitly.
func terminalViewSetupScript(start bool, rows, cols int) string {
	size := ` -x ` + strconv.Itoa(cols) + ` -y ` + strconv.Itoa(rows)
	var b strings.Builder
	b.WriteString(`SOCK=` + webTermTmuxSocket + `
export HOME=/workspace/home TERM=xterm-256color LANG=C.UTF-8
cd /workspace 2>/dev/null || true
`)
	b.WriteString(terminalViewGuard)
	b.WriteString(`NOW=$(date +%s)
`)
	if start {
		b.WriteString(`if ! tmux -S "$SOCK" has-session -t =main 2>/dev/null; then
  SURVIVOR=$(tmux -S "$SOCK" list-sessions -F '#{session_group}:#{session_name}' 2>/dev/null |
    while IFS=: read -r grp name; do
      case "$name" in v-*) [ -n "$grp" ] && { printf '%s\n' "$name"; break; } ;; esac
    done)
  if [ -n "$SURVIVOR" ]; then
    tmux -S "$SOCK" new-session -d -t "=$SURVIVOR" -s main >/dev/null 2>&1 || true
  fi
fi
if ! tmux -S "$SOCK" has-session -t =main 2>/dev/null; then
  ANCHOR="g-$NOW-$$"
  tmux -S "$SOCK" new-session -d -s "$ANCHOR" -c /workspace` + size + `
  tmux -S "$SOCK" new-session -d -t "=$ANCHOR" -s main` + size + ` >/dev/null 2>&1
  tmux -S "$SOCK" kill-session -t "=$ANCHOR" >/dev/null 2>&1
  tmux -S "$SOCK" set-option -g mouse on >/dev/null 2>&1 || true
  tmux -S "$SOCK" set-option -g history-limit 50000 >/dev/null 2>&1 || true
  tmux -S "$SOCK" set-option -s exit-empty on >/dev/null 2>&1 || true
` + terminalStatusScript + `fi
`)
	} else {
		b.WriteString(`tmux -S "$SOCK" has-session -t =main 2>/dev/null || exit ` + strconv.Itoa(terminalExitNotRunning) + `
`)
	}
	b.WriteString(`tmux -S "$SOCK" set-option -gw aggressive-resize on >/dev/null 2>&1 || true
tmux -S "$SOCK" set-option -gw window-size latest >/dev/null 2>&1 || true
MAINGROUP=$(tmux -S "$SOCK" display-message -p -t '=main:' '#{session_group}' 2>/dev/null)
if [ -z "$MAINGROUP" ]; then
  # main was made by a client without views, so it has no group. Grouping
  # with it directly would name the group "main" and join a stale group of
  # that name, so main is regrouped under a unique name first: it is renamed
  # aside and a new main is made in its group, in one tmux command list (no
  # other client's command runs in between, so main never goes missing).
  # Clients attached to the old main stay on it; it is killed when none are.
  REGROUP="g-$NOW-$$"
  MAINIDX=$(tmux -S "$SOCK" display-message -p -t '=main:' '#{window_index}' 2>/dev/null)
  case "$MAINIDX" in ''|*[!0-9]*) MAINIDX=0 ;; esac
  tmux -S "$SOCK" rename-session -t '=main' "$REGROUP" \; new-session -d -t "=$REGROUP" -s main` + size + ` \; select-window -t "=main:$MAINIDX" >/dev/null 2>&1
  # Kill the renamed session only when the new main shares its group: if the
  # new main was not made, the renamed session holds the only copy of the
  # windows (and the check below exits 47).
  REGROUPED=$(tmux -S "$SOCK" display-message -p -t '=main:' '#{session_group}' 2>/dev/null)
  if [ -n "$REGROUPED" ] &&
    [ "$REGROUPED" = "$(tmux -S "$SOCK" display-message -p -t "=$REGROUP:" '#{session_group}' 2>/dev/null)" ] &&
    [ "$(tmux -S "$SOCK" display-message -p -t "=$REGROUP:" '#{session_attached}' 2>/dev/null)" = 0 ]; then
    tmux -S "$SOCK" kill-session -t "=$REGROUP" >/dev/null 2>&1 || true
  fi
  MAINGROUP=$(tmux -S "$SOCK" display-message -p -t '=main:' '#{session_group}' 2>/dev/null)
  if [ -z "$MAINGROUP" ]; then
    echo "terminal sessions are out of step" >&2
    exit ` + strconv.Itoa(terminalExitViewHeld) + `
  fi
fi
if tmux -S "$SOCK" has-session -t "=$VIEW" 2>/dev/null; then
  VIEWGROUP=$(tmux -S "$SOCK" display-message -p -t "=$VIEW:" '#{session_group}' 2>/dev/null)
  if [ "$VIEWGROUP" != "$MAINGROUP" ]; then
    tmux -S "$SOCK" rename-session -t "=$VIEW" "x-$` + terminalViewEnv + `-$$-$NOW" >/dev/null 2>&1
    if tmux -S "$SOCK" has-session -t "=$VIEW" 2>/dev/null; then
      echo "terminal view is held by another tmux session" >&2
      exit ` + strconv.Itoa(terminalExitViewHeld) + `
    fi
  fi
fi
tmux -S "$SOCK" list-sessions -F '#{session_attached}:#{?session_last_attached,#{session_last_attached},#{session_created}}:#{session_activity}:#{session_group}:#{session_name}' 2>/dev/null |
while IFS=: read -r att last act grp name; do
  [ "$name" = "$VIEW" ] && continue
  [ "$att" = 0 ] || continue
  case "$last" in ''|*[!0-9]*) continue ;; esac
  case "$act" in ''|*[!0-9]*) ;; *) [ "$act" -le "$last" ] || last=$act ;; esac
  case "$name" in
    v-*|g-*) [ "$grp" = "$MAINGROUP" ] || continue ;;
    x-*)
      # Only the shape this script makes, x-<view id>-<pid>-<epoch>: a
      # session a user names x-something is out of reach.
      BODY=${name#x-}
      MOVED=${BODY##*-}
      REST=${BODY%-*}
      MOVER=${REST##*-}
      XID=${REST%-*}
      [ "$REST" != "$BODY" ] && [ "$XID" != "$REST" ] || continue
      case "$MOVED" in ''|*[!0-9]*) continue ;; esac
      case "$MOVER" in ''|*[!0-9]*) continue ;; esac
      case "$XID" in ''|*[!A-Za-z0-9_-]*) continue ;; esac
      [ "${#XID}" -le ` + strconv.Itoa(terminalViewIDMaxLen) + ` ] || continue
      [ "$MOVED" -le "$last" ] || last=$MOVED ;;
    *) continue ;;
  esac
  [ $((NOW - last)) -gt ` + strconv.Itoa(terminalViewOrphanSeconds) + ` ] || continue
  case "$name" in
    x-*)
      # A moved-aside session may hold the only copy of its windows: output
      # in any of them (a running job) keeps it, like input does.
      WACT=$(tmux -S "$SOCK" list-windows -t "=$name" -F '#{window_activity}' 2>/dev/null |
        while read -r wa; do case "$wa" in ''|*[!0-9]*) ;; *) echo "$wa" ;; esac; done | sort -n | tail -n 1)
      [ -n "$WACT" ] || continue
      [ "$WACT" -le "$last" ] || last=$WACT
      [ $((NOW - last)) -gt ` + strconv.Itoa(terminalViewOrphanSeconds) + ` ] || continue ;;
  esac
  tmux -S "$SOCK" kill-session -t "=$name" >/dev/null 2>&1 || true
done
if ! tmux -S "$SOCK" has-session -t "=$VIEW" 2>/dev/null; then
  VIEWS=$(tmux -S "$SOCK" list-sessions -F '#{session_group}:#{session_name}' 2>/dev/null |
    while IFS=: read -r grp name; do
      case "$name" in v-*) [ "$grp" = "$MAINGROUP" ] && echo x ;; esac
    done | wc -l)
  if [ "$VIEWS" -ge ` + strconv.Itoa(terminalViewMax) + ` ]; then
    echo "too many terminal views" >&2
    exit ` + strconv.Itoa(terminalExitViewLimit) + `
  fi
  OTHERS=$(tmux -S "$SOCK" list-sessions -F '#{session_attached}' 2>/dev/null | grep -vc '^0$')
  MAINWIN=$(tmux -S "$SOCK" display-message -p -t '=main:' '#{window_index}' 2>/dev/null)
  if tmux -S "$SOCK" new-session -d -t '=main' -s "$VIEW"` + size + ` 2>/dev/null; then
    # Decided after the view exists, by tmux's session ids, which only grow,
    # so views created at the same moment see each other in a fixed order:
    #   - the cap: a view whose rank among main's group's views (older ones
    #     and itself) is above the cap closes itself (exit 46), so racing
    #     creates of distinct views never exceed it;
    #   - the window: a grid tile's view opens a new window when an older
    #     tile view is in main's group, attached or not, so a second tile
    #     never mirrors the first, even when both are made at once. The
    #     sidebar's view (v-sidebar) neither counts nor is counted.
    MYID=$(tmux -S "$SOCK" display-message -p -t "=$VIEW:" '#{session_id}' 2>/dev/null)
    MYID=${MYID#?}
    MYGROUP=$(tmux -S "$SOCK" display-message -p -t "=$VIEW:" '#{session_group}' 2>/dev/null)
    case "$MYID" in ''|*[!0-9]*) MYID= ;; esac
    RANK=0
    OLDER=0
    if [ -n "$MYID" ] && [ -n "$MYGROUP" ]; then
      ORDER=$(tmux -S "$SOCK" list-sessions -F '#{session_id}:#{session_group}:#{session_name}' 2>/dev/null |
        while IFS=: read -r sid grp name; do
          case "$name" in v-*) ;; *) continue ;; esac
          [ "$grp" = "$MYGROUP" ] || continue
          sid=${sid#?}
          case "$sid" in ''|*[!0-9]*) continue ;; esac
          [ "$sid" -le "$MYID" ] || continue
          echo c
          case "$name" in v-sidebar|"$VIEW") ;; *) echo t ;; esac
        done)
      RANK=$(printf '%s\n' "$ORDER" | grep -c '^c$')
      OLDER=$(printf '%s\n' "$ORDER" | grep -c '^t$')
    fi
    if [ "$RANK" -gt ` + strconv.Itoa(terminalViewMax) + ` ]; then
      tmux -S "$SOCK" kill-session -t "=$VIEW" >/dev/null 2>&1 || true
      echo "too many terminal views" >&2
      exit ` + strconv.Itoa(terminalExitViewLimit) + `
    fi
    [ "$VIEW" != "v-sidebar" ] || OLDER=0
    if [ "${OTHERS:-0}" -gt 0 ] || [ "$OLDER" -gt 0 ]; then
      tmux -S "$SOCK" new-window -t "=$VIEW:" -c /workspace >/dev/null 2>&1 || true
    else
      case "$MAINWIN" in
        ''|*[!0-9]*) ;;
        *) tmux -S "$SOCK" select-window -t "=$VIEW:$MAINWIN" >/dev/null 2>&1 || true ;;
      esac
    fi
  elif ! tmux -S "$SOCK" has-session -t "=$VIEW" 2>/dev/null; then
    exit 1
  fi
fi
`)
	return b.String()
}

// terminalViewScript is the full exec script for a client that names a view.
func terminalViewScript(start bool, rows, cols int) string {
	return terminalViewSetupScript(start, rows, cols) + terminalAttachExec + `"=$VIEW"
`
}

// killTerminalViewScript kills only the view session named by
// $RATCHET_TERM_VIEW. It exits 3 when the view does not exist, and 4 (refusing)
// when main is missing or the view is not in main's group, because killing
// the last session of a group would destroy its windows.
const killTerminalViewScript = `SOCK=` + webTermTmuxSocket + `
` + terminalViewGuard + `tmux -S "$SOCK" has-session -t "=$VIEW" 2>/dev/null || exit 3
MAINGROUP=$(tmux -S "$SOCK" display-message -p -t '=main:' '#{session_group}' 2>/dev/null)
VIEWGROUP=$(tmux -S "$SOCK" display-message -p -t "=$VIEW:" '#{session_group}' 2>/dev/null)
[ -n "$MAINGROUP" ] && [ "$MAINGROUP" = "$VIEWGROUP" ] || exit 4
tmux -S "$SOCK" kill-session -t "=$VIEW" || exit 1
`

// podTerminalScript picks the exec script for ServePodTerminal. It starts
// with terminalClientTagScript, so only the final tmux client carries the
// attach's tag.
func podTerminalScript(start bool, view string, rows, cols int) string {
	if view == "" {
		return terminalClientTagScript + legacyTerminalScript(start, rows, cols)
	}
	return terminalClientTagScript + terminalViewScript(start, rows, cols)
}

// KillPodTerminalView kills one terminal view session (v-<view>) and nothing
// else: the windows live on through main. It never boots a stopped container,
// never touches the Vault, and is a no-op (false, nil) for a locked Pod, a
// stopped container, or a view that does not exist.
func (m *SandboxManager) KillPodTerminalView(ctx context.Context, pod model.Pod, view string) (bool, error) {
	if !ValidTerminalViewID(view) {
		return false, ErrInvalidTerminalView
	}
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return false, nil
		}
	}
	containerID, err := m.resolveRunningContainerID(ctx, pod)
	if err != nil || containerID == "" {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, terminalViewKillTimeout)
	defer cancel()
	_, stderr, code, err := m.execInContainer(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, []string{terminalViewEnv + "=" + view}, "sh", "-c", killTerminalViewScript), false)
	if err != nil {
		return false, err
	}
	switch code {
	case 0:
		return true, nil
	case 3:
		return false, nil
	case 4:
		return false, ErrTerminalViewUngrouped
	default:
		// The stderr comes from inside the Pod: log it here, never hand it to
		// the client.
		log.Printf("ratchet [WARN] pod %s: kill terminal view %q: exit %d: %q", pod.ID, view, code, truncateForLog(strings.TrimSpace(stderr), 200))
		return false, errKillTerminalView
	}
}

func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// terminalClientEnv carries a random tag into a terminal attach exec, so the
// tmux client it becomes can be told apart from every other client.
const terminalClientEnv = "RATCHET_TERM_CLIENT"

// terminalClientTagScript moves the attach's tag out of the environment into
// TERMTAG, which the attach scripts' final exec gives back to the tmux client
// alone. The first attach starts the tmux server; with the tag still in the
// environment, the server, its panes and a tmux attach run inside a pane
// would carry it too, and that nested client would be detached when the
// first WebSocket closes. A tag that is not plain hex is dropped.
const terminalClientTagScript = `TERMTAG=${` + terminalClientEnv + `:-}
case "$TERMTAG" in *[!0-9a-f]*) TERMTAG= ;; esac
unset ` + terminalClientEnv + `
`

// terminalAttachExec begins the attach scripts' last line (the target
// follows): it execs the tmux client, giving it the tag in TERMTAG back.
const terminalAttachExec = `exec ${TERMTAG:+env ` + terminalClientEnv + `=$TERMTAG} tmux -S "$SOCK" attach-session -t `

// terminalClientDetachTimeout bounds detachTerminalClient's exec. A variable
// so tests can shorten it.
var terminalClientDetachTimeout = 10 * time.Second

// terminalClientDetachScript detaches the tmux clients whose environment
// carries $RATCHET_TERM_CLIENT (one attach's tag), on both the view and the
// legacy paths. Their sessions and windows are kept. A client that does not
// detach is sent SIGHUP.
const terminalClientDetachScript = `SOCK=` + webTermTmuxSocket + `
case "${` + terminalClientEnv + `:-}" in ''|*[!0-9a-f]*) exit 45 ;; esac
TAG="` + terminalClientEnv + `=$` + terminalClientEnv + `"
tmux -S "$SOCK" list-clients -F '#{client_pid} #{client_tty}' 2>/dev/null |
while read -r pid tty; do
  case "$pid" in ''|*[!0-9]*) continue ;; esac
  tr '\0' '\n' < "/proc/$pid/environ" 2>/dev/null | grep -qxF "$TAG" || continue
  tmux -S "$SOCK" detach-client -t "$tty" >/dev/null 2>&1 || kill -HUP "$pid" 2>/dev/null || true
done
exit 0
`

// detachTerminalClient detaches the tmux client of one terminal attach,
// found by its tag (terminalClientEnv), after the attach connection has
// closed. Docker and Podman keep a TTY exec's PTY open when its attach
// connection closes, so without this the client stays attached in the Pod
// until the container stops (backlog #133). It is best effort: errors are
// logged, and a stopped container or a client that already exited is a
// no-op.
func (m *SandboxManager) detachTerminalClient(containerID, tag string) {
	ctx, cancel := context.WithTimeout(context.Background(), terminalClientDetachTimeout)
	defer cancel()
	_, stderr, code, err := m.execInContainer(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, []string{terminalClientEnv + "=" + tag}, "sh", "-c", terminalClientDetachScript), false)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			log.Printf("sandbox: detach terminal client: %v", err)
		}
		return
	}
	if code != 0 {
		log.Printf("sandbox: detach terminal client exited %d: %s", code, strings.TrimSpace(stderr))
	}
}
