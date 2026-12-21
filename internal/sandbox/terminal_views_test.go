package sandbox

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// hostileTerminalViewIDs are ids that must never reach a tmux target or a shell.
var hostileTerminalViewIDs = []string{
	"",
	" ",
	"a b",
	"a;id",
	"a&&id",
	"a|id",
	"$(id)",
	"`id`",
	"${HOME}",
	"a'b",
	`a"b`,
	`a\b`,
	"a:b",
	"a:0",
	"a.b",
	"=main",
	"main:",
	"../etc",
	"a/b",
	"a\nb",
	"a\x00b",
	"a\tb",
	"ä",
	"a*",
	"a?",
	"a[0]",
	"a#{pid}",
	"a%",
	"a~",
	strings.Repeat("a", terminalViewIDMaxLen+1),
}

func TestValidTerminalViewID(t *testing.T) {
	for _, ok := range []string{"a", "sidebar", "tile_1", "T-0123456789", "-", "_", "--", strings.Repeat("Z", terminalViewIDMaxLen)} {
		if !ValidTerminalViewID(ok) {
			t.Errorf("ValidTerminalViewID(%q) = false, want true", ok)
		}
	}
	for _, bad := range hostileTerminalViewIDs {
		if ValidTerminalViewID(bad) {
			t.Errorf("ValidTerminalViewID(%q) = true, want false", bad)
		}
	}
}

// The in-container guard refuses the same ids again (defence in depth), with
// the id coming only from the environment.
func TestTerminalViewGuardShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	run := func(val string, set bool) (string, int) {
		cmd := exec.Command(sh, "-c", terminalViewGuard+`printf '%s' "$VIEW"`)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		if set {
			cmd.Env = append(cmd.Env, terminalViewEnv+"="+val)
		}
		out, err := cmd.Output()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("run guard: %v", err)
		}
		return string(out), code
	}
	if out, code := run("tile_1", true); code != 0 || out != "v-tile_1" {
		t.Fatalf("guard(tile_1) = %q, %d; want v-tile_1, 0", out, code)
	}
	if out, code := run(strings.Repeat("a", 40), true); code != 0 || out != "v-"+strings.Repeat("a", 40) {
		t.Fatalf("guard(40 chars) = %q, %d", out, code)
	}
	if _, code := run("", false); code != 45 {
		t.Fatalf("guard(unset) exit = %d, want 45", code)
	}
	for _, bad := range hostileTerminalViewIDs {
		if strings.ContainsRune(bad, 0) {
			continue // cannot be passed through an environment at all
		}
		if out, code := run(bad, true); code != 45 || out != "" {
			t.Errorf("guard(%q) = %q, %d; want exit 45", bad, out, code)
		}
	}
}

// Clients that name no view get exactly the script they got before views.
func TestLegacyTerminalScriptUnchanged(t *testing.T) {
	wantStart := `SOCK=/tmp/ratchet-webterm.sock
export HOME=/workspace/home TERM=xterm-256color LANG=C.UTF-8
cd /workspace 2>/dev/null || true
if ! tmux -S "$SOCK" has-session -t main 2>/dev/null; then
  tmux -S "$SOCK" new-session -d -s main -c /workspace -x 100 -y 40
  tmux -S "$SOCK" set-option -g mouse on >/dev/null 2>&1 || true
  tmux -S "$SOCK" set-option -g history-limit 50000 >/dev/null 2>&1 || true
  tmux -S "$SOCK" set-option -s exit-empty on >/dev/null 2>&1 || true
fi
exec ${TERMTAG:+env RATCHET_TERM_CLIENT=$TERMTAG} tmux -S "$SOCK" attach-session -t main
`
	wantAttach := `SOCK=/tmp/ratchet-webterm.sock
export HOME=/workspace/home TERM=xterm-256color LANG=C.UTF-8
tmux -S "$SOCK" has-session -t main 2>/dev/null || exit 44
exec ${TERMTAG:+env RATCHET_TERM_CLIENT=$TERMTAG} tmux -S "$SOCK" attach-session -t main
`
	if got := legacyTerminalScript(true, 40, 100); got != wantStart {
		t.Fatalf("legacy start script changed:\n%s", got)
	}
	if got := legacyTerminalScript(false, 40, 100); got != wantAttach {
		t.Fatalf("legacy attach script changed:\n%s", got)
	}
}

func TestTerminalViewScriptContents(t *testing.T) {
	for _, start := range []bool{true, false} {
		s := podTerminalScript(start, "tile_1", 40, 100)
		// The id never appears in the script text: it comes from the env.
		if s != podTerminalScript(start, "other-id", 40, 100) {
			t.Fatal("view script text depends on the view id (interpolation)")
		}
		if strings.Contains(s, "tile_1") {
			t.Fatal("view id interpolated into the script")
		}
		for _, want := range []string{
			`case "${RATCHET_TERM_VIEW:-}" in`,
			`VIEW="v-$RATCHET_TERM_VIEW"`,
			`set-option -gw aggressive-resize on`,
			`set-option -gw window-size latest`,
			`new-session -d -t '=main' -s "$VIEW" -x 100 -y 40`,
			`new-window -t "=$VIEW:" -c /workspace`,
			`select-window -t "=$VIEW:$MAINWIN"`,
			// A grid tile's view opens a new window when an older tile view
			// (by session id, decided after creation) is in main's group, even
			// detached; the sidebar's view is left out both ways.
			`MYID=$(tmux -S "$SOCK" display-message -p -t "=$VIEW:" '#{session_id}' 2>/dev/null)`,
			`[ "$grp" = "$MYGROUP" ] || continue`,
			`[ "$sid" -le "$MYID" ] || continue`,
			`case "$name" in v-sidebar|"$VIEW") ;; *) echo t ;; esac`,
			`[ "$VIEW" != "v-sidebar" ] || OLDER=0`,
			`if [ "${OTHERS:-0}" -gt 0 ] || [ "$OLDER" -gt 0 ]; then`,
			// The sweep: v-*/g-* only in main's group, x-* by their move time.
			`[ $((NOW - last)) -gt 604800 ]`,
			`[ "$name" = "$VIEW" ] && continue`,
			`v-*|g-*) [ "$grp" = "$MAINGROUP" ] || continue ;;`,
			// x-* only of the shape x-<id>-<pid>-<epoch>, and kept while any
			// of its windows had output in the last 7 days.
			`BODY=${name#x-}`,
			`MOVED=${BODY##*-}`,
			`case "$MOVER" in ''|*[!0-9]*) continue ;; esac`,
			`list-windows -t "=$name" -F '#{window_activity}'`,
			`[ "$WACT" -le "$last" ] || last=$WACT`,
			`[ "$MOVED" -le "$last" ] || last=$MOVED ;;`,
			`kill-session -t "=$name"`,
			// T2: an ungrouped main is regrouped under a unique name, atomically.
			`tmux -S "$SOCK" rename-session -t '=main' "$REGROUP" \; new-session -d -t "=$REGROUP" -s main -x 100 -y 40 \; select-window -t "=main:$MAINIDX"`,
			`kill-session -t "=$REGROUP"`,
			// F3: the renamed session goes only when the new main shares its group.
			`[ "$REGROUPED" = "$(tmux -S "$SOCK" display-message -p -t "=$REGROUP:" '#{session_group}' 2>/dev/null)" ]`,
			// S1: a view outside main's group is moved aside, never attached.
			`if [ "$VIEWGROUP" != "$MAINGROUP" ]; then`,
			`rename-session -t "=$VIEW" "x-$RATCHET_TERM_VIEW-$$-$NOW"`,
			"exit 47",
			// S2: losing the creation race is not an error.
			`elif ! tmux -S "$SOCK" has-session -t "=$VIEW" 2>/dev/null; then`,
			// N2: the cap counts only views in main's group, before and (by
			// rank, T5) after creation; an over-cap view closes itself.
			`case "$name" in v-*) [ "$grp" = "$MAINGROUP" ] && echo x ;; esac`,
			`if [ "$VIEWS" -ge 32 ]; then`,
			`if [ "$RANK" -gt 32 ]; then
      tmux -S "$SOCK" kill-session -t "=$VIEW" >/dev/null 2>&1 || true`,
			"exit 46",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("start=%v: view script missing %q", start, want)
			}
		}
		// A compact status line for narrow tiles, unless the user has a tmux
		// config: set only where the start script makes the server, so a
		// status the user sets by hand is not reset by the next tile attach.
		status := []string{
			`if [ ! -e "$HOME/.tmux.conf" ] && [ ! -e "$HOME/.config/tmux/tmux.conf" ]; then`,
			`set-option -g status-left ''`,
			`set-option -g status-right '#{?#{e|<:#{client_width},50},,%H:%M}'`,
		}
		for _, want := range status {
			if strings.Contains(s, want) != start {
				t.Errorf("start=%v: status option %q present = %v, want %v", start, want, !start, start)
			}
		}
		if start {
			made := strings.Index(s, `tmux -S "$SOCK" new-session -d -t "=$ANCHOR" -s main`)
			opt := strings.Index(s, `set-option -g status-left ''`)
			end := strings.Index(s, `MAINGROUP=$(`)
			if made < 0 || !(made < opt && opt < end) || strings.Count(s, `set-option -g status-left ''`) != 1 {
				t.Errorf("start=true: the status options must be set once, in the block that makes main")
			}
		}
		if !strings.HasSuffix(s, "exec ${TERMTAG:+env RATCHET_TERM_CLIENT=$TERMTAG} tmux -S \"$SOCK\" attach-session -t \"=$VIEW\"\n") {
			t.Errorf("start=%v: view script must end by attaching to its own view", start)
		}
		if strings.Contains(s, "attach-session -t main") {
			t.Errorf("start=%v: view script attaches to main", start)
		}
		if start {
			for _, want := range []string{
				`new-session -d -t "=$SURVIVOR" -s main`,
				`new-session -d -s "$ANCHOR" -c /workspace -x 100 -y 40`,
				`new-session -d -t "=$ANCHOR" -s main -x 100 -y 40`,
				`kill-session -t "=$ANCHOR"`,
			} {
				if !strings.Contains(s, want) {
					t.Errorf("start-mode view script missing %q", want)
				}
			}
			if strings.Contains(s, "exit 44") {
				t.Error("start-mode view script must create main if missing, not exit 44")
			}
		} else {
			// The only "-s main" is the regroup, which replaces an existing
			// main under a new name in one command list; attach never makes
			// main from nothing.
			regroup := regexp.MustCompile(`(?m)^.*rename-session -t '=main' "\$REGROUP" \\; new-session -d -t "=\$REGROUP" -s main.*$`)
			if !strings.Contains(s, `has-session -t =main 2>/dev/null || exit 44`) || strings.Contains(regroup.ReplaceAllString(s, ""), "-s main") {
				t.Error("attach-mode view script must require main and never create it")
			}
		}
	}
	k := killTerminalViewScript
	for _, want := range []string{
		`case "${RATCHET_TERM_VIEW:-}" in`,
		`has-session -t "=$VIEW" 2>/dev/null || exit 3`,
		`[ -n "$MAINGROUP" ] && [ "$MAINGROUP" = "$VIEWGROUP" ] || exit 4`,
		`kill-session -t "=$VIEW"`,
	} {
		if !strings.Contains(k, want) {
			t.Errorf("kill script missing %q", want)
		}
	}
	for _, never := range []string{"kill-server", "kill-window", "kill-pane", "-t main"} {
		if strings.Contains(k, never) {
			t.Errorf("kill script must not contain %q", never)
		}
	}
}

func TestServePodTerminalView(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("termview")

	// Hostile ids are refused before anything is booted or exec'd.
	for _, bad := range hostileTerminalViewIDs {
		if bad == "" {
			continue // "" means "no view" (legacy)
		}
		_, _, err := m.ServePodTerminal(ctx, pod, true, bad, 24, 80, strings.NewReader(""), io.Discard, nil)
		if !errors.Is(err, ErrInvalidTerminalView) {
			t.Fatalf("ServePodTerminal(view=%q) err = %v, want ErrInvalidTerminalView", bad, err)
		}
		if _, err := m.KillPodTerminalView(ctx, pod, bad); !errors.Is(err, ErrInvalidTerminalView) {
			t.Fatalf("KillPodTerminalView(%q) err = %v, want ErrInvalidTerminalView", bad, err)
		}
	}
	if _, err := m.KillPodTerminalView(ctx, pod, ""); !errors.Is(err, ErrInvalidTerminalView) {
		t.Fatalf("KillPodTerminalView(\"\") err = %v", err)
	}
	f.mu.Lock()
	nExecs, booted := len(f.execs), f.containers["ratchet-pod-termview"] != nil
	f.mu.Unlock()
	if nExecs != 0 || booted {
		t.Fatalf("hostile ids created %d execs, booted=%v", nExecs, booted)
	}

	// Killing a view of a stopped Pod is a no-op that never boots it.
	if killed, err := m.KillPodTerminalView(ctx, pod, "sidebar"); err != nil || killed {
		t.Fatalf("KillPodTerminalView(stopped) = %v, %v", killed, err)
	}
	f.mu.Lock()
	booted = f.containers["ratchet-pod-termview"] != nil
	f.mu.Unlock()
	if booted {
		t.Fatal("KillPodTerminalView booted a container")
	}

	// A valid view id travels in the environment, and the view script runs.
	if _, _, err := m.ServePodTerminal(ctx, pod, true, "sidebar", 30, 100, strings.NewReader(""), io.Discard, nil); err != nil {
		t.Fatalf("ServePodTerminal(view): %v", err)
	}
	var viewExec *ExecConfig
	for _, ex := range snapshotExecs(f) {
		ex := ex
		if len(ex.Cmd) == 3 && ex.Cmd[2] == sshAgentScript+"; "+terminalClientTagScript+terminalViewScript(true, 30, 100) {
			viewExec = &ex
		}
	}
	if viewExec == nil {
		t.Fatal("no exec ran the view script")
	}
	if !containsEnv(viewExec.Env, "RATCHET_TERM_VIEW=sidebar") {
		t.Fatalf("view exec env = %v, want RATCHET_TERM_VIEW=sidebar", viewExec.Env)
	}
	if viewExec.User != sandboxUserSpec {
		t.Fatalf("view exec user = %q, want %q", viewExec.User, sandboxUserSpec)
	}

	// Legacy (no view): the old script, and no view variable at all.
	if _, _, err := m.ServePodTerminal(ctx, pod, true, "", 30, 100, strings.NewReader(""), io.Discard, nil); err != nil {
		t.Fatalf("ServePodTerminal(legacy): %v", err)
	}
	var sawLegacy bool
	for _, ex := range snapshotExecs(f) {
		if len(ex.Cmd) == 3 && ex.Cmd[2] == sshAgentScript+"; "+terminalClientTagScript+legacyTerminalScript(true, 30, 100) {
			sawLegacy = true
			for _, e := range ex.Env {
				if strings.HasPrefix(e, terminalViewEnv+"=") {
					t.Fatalf("legacy exec carries %q", e)
				}
			}
		}
	}
	if !sawLegacy {
		t.Fatal("no exec ran the legacy script")
	}

	// Killing a view on a running Pod runs the kill script, as the sandbox user.
	if _, err := m.KillPodTerminalView(ctx, pod, "sidebar"); err != nil {
		t.Fatalf("KillPodTerminalView(running): %v", err)
	}
	var sawKill bool
	for _, ex := range snapshotExecs(f) {
		if len(ex.Cmd) == 3 && ex.Cmd[2] == killTerminalViewScript {
			sawKill = true
			if !containsEnv(ex.Env, "RATCHET_TERM_VIEW=sidebar") || ex.User != sandboxUserSpec {
				t.Fatalf("kill exec env=%v user=%q", ex.Env, ex.User)
			}
		}
	}
	if !sawKill {
		t.Fatal("no exec ran the kill script")
	}
}

func TestKillPodTerminalViewLockedPodIsNoop(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("termlocked")
	pod.Encrypted = true
	if killed, err := m.KillPodTerminalView(context.Background(), pod, "sidebar"); err != nil || killed {
		t.Fatalf("KillPodTerminalView(locked) = %v, %v", killed, err)
	}
	f.mu.Lock()
	n := len(f.execs)
	f.mu.Unlock()
	if n != 0 {
		t.Fatalf("locked pod: %d execs, want 0", n)
	}
}

// Exit codes 46 and 47 of the view script become errors the client shows as a
// plain message; a failing kill never hands the Pod's stderr to the caller.
func TestTerminalViewExitCodes(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("termcodes")
	var code atomic.Int32
	f.mu.Lock()
	f.shHandler = func(cfg ExecConfig) (string, string, int, bool) {
		if cfg.Cmd[2] == sshAgentScript+"; "+terminalClientTagScript+terminalViewScript(true, 24, 80) || cfg.Cmd[2] == killTerminalViewScript {
			return "", "SECRET-FROM-POD", int(code.Load()), true
		}
		return "", "", 0, false
	}
	f.mu.Unlock()
	for _, tc := range []struct {
		code int
		want error
	}{{terminalExitViewLimit, ErrTerminalViewLimit}, {terminalExitViewHeld, ErrTerminalViewHeld}} {
		code.Store(int32(tc.code))
		_, got, err := m.ServePodTerminal(ctx, pod, true, "sidebar", 24, 80, strings.NewReader(""), io.Discard, nil)
		if !errors.Is(err, tc.want) || got != tc.code {
			t.Fatalf("exit %d: err = %v (code %d), want %v", tc.code, err, got, tc.want)
		}
	}
	// The same exit codes from a legacy (no view) session are not view errors.
	code.Store(0)
	if _, _, err := m.ServePodTerminal(ctx, pod, true, "", 24, 80, strings.NewReader(""), io.Discard, nil); err != nil {
		t.Fatalf("legacy: %v", err)
	}
	code.Store(9)
	_, err := m.KillPodTerminalView(ctx, pod, "sidebar")
	if err == nil || strings.Contains(err.Error(), "SECRET-FROM-POD") {
		t.Fatalf("kill failure err = %v; want a generic error without the Pod's stderr", err)
	}
	code.Store(4)
	if _, err := m.KillPodTerminalView(ctx, pod, "sidebar"); !errors.Is(err, ErrTerminalViewUngrouped) {
		t.Fatalf("kill exit 4: %v", err)
	}
	code.Store(3)
	if killed, err := m.KillPodTerminalView(ctx, pod, "sidebar"); err != nil || killed {
		t.Fatalf("kill exit 3: %v %v", killed, err)
	}
}

// N4: a kill exec that never answers (a stopped tmux server) is cut off by
// KillPodTerminalView's own timeout, even when the caller's context has none.
func TestKillPodTerminalViewTimesOut(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("termhang")
	if _, _, err := m.ServePodTerminal(ctx, pod, true, "sidebar", 24, 80, strings.NewReader(""), io.Discard, nil); err != nil {
		t.Fatalf("boot: %v", err)
	}
	release := make(chan struct{})
	defer close(release)
	f.mu.Lock()
	f.shHandler = func(cfg ExecConfig) (string, string, int, bool) {
		if cfg.Cmd[2] == killTerminalViewScript {
			<-release
			return "", "", 0, true
		}
		return "", "", 0, false
	}
	f.mu.Unlock()
	old := terminalViewKillTimeout
	terminalViewKillTimeout = 200 * time.Millisecond
	defer func() { terminalViewKillTimeout = old }()
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := m.KillPodTerminalView(ctx, pod, "sidebar")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a hung kill exec returned no error")
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("kill returned after %v", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("KillPodTerminalView hung on an exec that never answers")
	}
}

// TestServePodTerminalDetachesClientOnDisconnect: when the client goes (ctx
// ends) while the terminal exec is attached, ServePodTerminal runs
// terminalClientDetachScript, as the sandbox user, with the attach exec's own
// tag; an attach that ends by itself runs no detach (backlog #133).
func TestServePodTerminalDetachesClientOnDisconnect(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("termdetach")
	attached := make(chan struct{}, 1)
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, stdin io.Reader, _ io.Writer) bool {
		if !cfg.Tty {
			return false
		}
		attached <- struct{}{}
		_, _ = io.Copy(io.Discard, stdin) // until the client's connection closes
		return true
	}
	f.mu.Unlock()

	tagOf := func(ex ExecConfig) string {
		for _, e := range ex.Env {
			if v, ok := strings.CutPrefix(e, terminalClientEnv+"="); ok {
				return v
			}
		}
		return ""
	}
	detaches := func() []ExecConfig {
		var out []ExecConfig
		for _, ex := range snapshotExecs(f) {
			if len(ex.Cmd) == 3 && ex.Cmd[2] == terminalClientDetachScript {
				out = append(out, ex)
			}
		}
		return out
	}

	ctx, cancel := context.WithCancel(context.Background())
	stdinR, stdinW := io.Pipe()
	defer stdinW.Close()
	done := make(chan error, 1)
	go func() {
		_, _, err := m.ServePodTerminal(ctx, pod, true, "tile1", 24, 80, stdinR, io.Discard, nil)
		done <- err
	}()
	select {
	case <-attached:
	case <-time.After(10 * time.Second):
		t.Fatal("terminal exec never attached")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("ServePodTerminal did not return after its ctx ended")
	}

	var tty *ExecConfig
	for _, ex := range snapshotExecs(f) {
		ex := ex
		if ex.Tty {
			tty = &ex
		}
	}
	if tty == nil || len(tagOf(*tty)) != 32 {
		t.Fatalf("terminal exec carries no 32-hex %s tag: %+v", terminalClientEnv, tty)
	}
	d := detaches()
	if len(d) != 1 {
		t.Fatalf("%d detach execs after a disconnect, want 1", len(d))
	}
	if tagOf(d[0]) != tagOf(*tty) || d[0].User != sandboxUserSpec {
		t.Fatalf("detach exec tag=%q user=%q, want the attach's tag %q as %q", tagOf(d[0]), d[0].User, tagOf(*tty), sandboxUserSpec)
	}

	// An attach whose exec ends by itself (tmux exited) runs no detach.
	f.mu.Lock()
	f.streamHandler = nil
	f.mu.Unlock()
	if _, _, err := m.ServePodTerminal(context.Background(), pod, true, "tile1", 24, 80, strings.NewReader(""), io.Discard, nil); err != nil {
		t.Fatalf("ServePodTerminal: %v", err)
	}
	if n := len(detaches()); n != 1 {
		t.Fatalf("%d detach execs after an attach that ended by itself, want still 1", n)
	}
}
