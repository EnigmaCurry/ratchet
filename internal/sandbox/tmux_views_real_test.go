package sandbox

import (
	"bytes"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Real-tmux checks of the terminal view design, run against Debian trixie's
// tmux (the sandbox image is debian:trixie-slim with apt's tmux, 3.5a). The
// test runs the very scripts ServePodTerminal and KillPodTerminalView send,
// inside a throwaway container. It is skipped under -short, when neither
// podman nor docker works, or when the image cannot be prepared (no network).

const tmuxTestImage = "localhost/ratchet-tmuxtest:trixie"

type tmuxBox struct {
	t   *testing.T
	rt  string
	ctr string
}

func containerRuntime() string {
	for _, rt := range []string{"podman", "docker"} {
		if _, err := exec.LookPath(rt); err != nil {
			continue
		}
		if err := exec.Command(rt, "info").Run(); err == nil {
			return rt
		}
	}
	return ""
}

func newTmuxBox(t *testing.T) *tmuxBox {
	t.Helper()
	if testing.Short() {
		t.Skip("real tmux test skipped with -short")
	}
	rt := containerRuntime()
	if rt == "" {
		t.Skip("neither podman nor docker is available")
	}
	if exec.Command(rt, "image", "inspect", tmuxTestImage).Run() != nil {
		name := "ratchet-tmuxtest-build-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		out, err := exec.Command(rt, "run", "--name", name, "docker.io/library/debian:trixie-slim",
			"sh", "-c", "apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends tmux >/dev/null").CombinedOutput()
		if err != nil {
			_ = exec.Command(rt, "rm", "-f", name).Run()
			t.Skipf("cannot prepare debian:trixie-slim with tmux (%v): %s", err, lastLines(out, 5))
		}
		out, err = exec.Command(rt, "commit", name, tmuxTestImage).CombinedOutput()
		_ = exec.Command(rt, "rm", "-f", name).Run()
		if err != nil {
			t.Skipf("cannot commit tmux test image (%v): %s", err, lastLines(out, 5))
		}
	}
	name := "ratchet-tmuxtest-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if out, err := exec.Command(rt, "run", "-d", "--rm", "--name", name, tmuxTestImage, "sleep", "infinity").CombinedOutput(); err != nil {
		t.Fatalf("%s run: %v: %s", rt, err, out)
	}
	t.Cleanup(func() { _ = exec.Command(rt, "rm", "-f", "-t", "0", name).Run() })
	b := &tmuxBox{t: t, rt: rt, ctr: name}
	b.mustSh(`mkdir -p /workspace/home`)
	return b
}

func lastLines(b []byte, n int) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// sh runs a script in the container; env entries are KEY=VALUE.
func (b *tmuxBox) sh(script string, env ...string) (string, int) {
	b.t.Helper()
	args := []string{"exec"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	args = append(args, b.ctr, "sh", "-c", script)
	var out bytes.Buffer
	cmd := exec.Command(b.rt, args...)
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), ee.ExitCode()
	}
	if err != nil {
		b.t.Fatalf("exec: %v", err)
	}
	return out.String(), 0
}

func (b *tmuxBox) mustSh(script string, env ...string) string {
	b.t.Helper()
	out, code := b.sh(script, env...)
	if code != 0 {
		b.t.Fatalf("script exited %d: %s\n--- script ---\n%s", code, out, script)
	}
	return strings.TrimSpace(out)
}

func (b *tmuxBox) tmux(args string) string {
	b.t.Helper()
	return b.mustSh(`tmux -S ` + webTermTmuxSocket + ` ` + args)
}

func (b *tmuxBox) has(target string) bool {
	_, code := b.sh(`tmux -S ` + webTermTmuxSocket + ` has-session -t '` + target + `' 2>/dev/null`)
	return code == 0
}

func (b *tmuxBox) curWindow(session string) string {
	b.t.Helper()
	return b.tmux(`display-message -p -t '=` + session + `:' '#{window_index}'`)
}

func (b *tmuxBox) windows() string {
	b.t.Helper()
	return b.tmux(`list-windows -t =main -F '#{window_index}'`)
}

// setup runs the view setup script (everything ServePodTerminal runs except
// the final attach) for one view.
func (b *tmuxBox) setup(start bool, view string, prefix string) {
	b.t.Helper()
	b.mustSh(prefix+terminalViewSetupScript(start, 24, 80), terminalViewEnv+"="+view)
}

// setupCode runs the setup script and returns its exit code and output.
func (b *tmuxBox) setupCode(start bool, view string, prefix string) (int, string) {
	b.t.Helper()
	out, code := b.sh(prefix+terminalViewSetupScript(start, 24, 80), terminalViewEnv+"="+view)
	return code, out
}

// put writes content to a file in the container.
func (b *tmuxBox) put(path, content string) {
	b.t.Helper()
	cmd := exec.Command(b.rt, "exec", "-i", b.ctr, "sh", "-c", `cat > "$0"`, path)
	cmd.Stdin = strings.NewReader(content)
	if out, err := cmd.CombinedOutput(); err != nil {
		b.t.Fatalf("put %s: %v: %s", path, err, out)
	}
}

func (b *tmuxBox) group(session string) string {
	b.t.Helper()
	return b.tmux(`display-message -p -t '=` + session + `:' '#{session_group}'`)
}

func (b *tmuxBox) sessionWindows(session string) string {
	b.t.Helper()
	return b.tmux(`list-windows -t '=` + session + `' -F '#{window_index}'`)
}

// attachClient attaches a real tmux client of the given size to a view, in
// the background, and waits until tmux sees it.
func (b *tmuxBox) attachClient(view string, rows, cols int) {
	b.t.Helper()
	inner := `stty rows ` + strconv.Itoa(rows) + ` cols ` + strconv.Itoa(cols) + `; exec tmux -S ` + webTermTmuxSocket + ` attach-session -t =v-` + view
	if out, err := exec.Command(b.rt, "exec", "-d", b.ctr, "sh", "-c",
		`sleep 3600 | TERM=xterm-256color script -qfc "`+inner+`" /dev/null`).CombinedOutput(); err != nil {
		b.t.Fatalf("attach client: %v: %s", err, out)
	}
	b.waitFor("client on v-"+view, func() bool {
		return b.tmux(`display-message -p -t '=v-`+view+`:' '#{session_attached}'`) != "0"
	})
}

func (b *tmuxBox) detachClients(view string) {
	b.t.Helper()
	b.tmux(`detach-client -s '=v-` + view + `'`)
	b.waitFor("v-"+view+" detached", func() bool {
		return b.tmux(`display-message -p -t '=v-`+view+`:' '#{session_attached}'`) == "0"
	})
}

func (b *tmuxBox) waitFor(what string, cond func() bool) {
	b.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			b.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (b *tmuxBox) windowSize(index string) string {
	b.t.Helper()
	return b.tmux(`display-message -p -t '=main:` + index + `' '#{window_width}x#{window_height}'`)
}

func TestTerminalViewsRealTmux(t *testing.T) {
	b := newTmuxBox(t)
	version := b.mustSh(`tmux -V`)
	t.Logf("tmux under test: %s (%s)", version, b.mustSh(`dpkg-query -W -f '${Version}' tmux`))

	// 1. Start mode creates main and the first view, grouped, on main's window.
	b.setup(true, "first", "")
	if !b.has("=main") || !b.has("=v-first") {
		t.Fatal("start did not create main and v-first")
	}
	mainGroup := b.group("main")
	if !strings.HasPrefix(mainGroup, "g-") {
		t.Fatalf("main's group = %q, want a unique g-* name (never \"main\")", mainGroup)
	}
	if g := b.group("v-first"); g != mainGroup {
		t.Fatalf("v-first group = %q, want main's %q", g, mainGroup)
	}
	if o := b.tmux(`show-options -gwv aggressive-resize`); o != "on" {
		t.Fatalf("aggressive-resize = %q, want on", o)
	}
	if o := b.tmux(`show-options -gwv window-size`); o != "latest" {
		t.Fatalf("window-size = %q, want latest", o)
	}

	// 2. Which window does a new grouped session start on? (Finding.)
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`select-window -t =main:1`)
	b.tmux(`new-session -d -t =main -s raw`)
	rawStart := b.curWindow("raw")
	t.Logf("FINDING: main's current window is 1 of 0,1,2; a plain `new-session -t main` starts on window %s", rawStart)
	b.tmux(`kill-session -t =raw`)
	// Our script selects main's current window explicitly when nobody is
	// attached. The sidebar's view does this even beside a detached tile view
	// (v-first).
	b.setup(false, "sidebar", "")
	if w := b.curWindow("v-sidebar"); w != "1" {
		t.Fatalf("sidebar view with nobody attached is on window %s, want main's current (1)", w)
	}
	if w := b.windows(); w != "0\n1\n2" {
		t.Fatalf("the sidebar's view must not add a window; windows = %q", w)
	}

	// 2b. A second tile's view opens a new window even when the other tile's
	//     view (v-first) has no client; the sidebar's view does not count.
	b.setup(false, "tile2", "")
	if w := b.windows(); w != "0\n1\n2\n3" {
		t.Fatalf("a second tile view did not add exactly one window; windows = %q", w)
	}
	if w := b.curWindow("v-tile2"); w != "3" {
		t.Fatalf("v-tile2 current = %s, want the new window 3", w)
	}
	if w := b.curWindow("v-first"); w != "0" {
		t.Fatalf("v-first current moved to %s", w)
	}
	b.mustSh(killTerminalViewScript, terminalViewEnv+"=tile2")
	b.tmux(`kill-window -t =main:3`)
	b.mustSh(killTerminalViewScript, terminalViewEnv+"=sidebar")

	// 2c. The only tile view, with just the sidebar's view beside it, still
	//     shows main's current window.
	b.setup(false, "sidebar", "")
	b.mustSh(killTerminalViewScript, terminalViewEnv+"=first")
	b.setup(false, "solo", "")
	if w := b.curWindow("v-solo"); w != "1" {
		t.Fatalf("first tile view beside the sidebar's is on window %s, want main's current (1)", w)
	}
	if w := b.windows(); w != "0\n1\n2" {
		t.Fatalf("a first tile view must not add a window; windows = %q", w)
	}
	b.mustSh(killTerminalViewScript, terminalViewEnv+"=solo")
	b.setup(false, "first", "")
	b.tmux(`select-window -t =v-first:0`)
	b.mustSh(killTerminalViewScript, terminalViewEnv+"=sidebar")

	// 3. With a client attached elsewhere, a new view opens a new window that is
	//    current only in that view.
	b.attachClient("first", 30, 100)
	firstBefore, mainBefore := b.curWindow("v-first"), b.curWindow("main")
	b.setup(false, "second", "")
	if w := b.windows(); w != "0\n1\n2\n3" {
		t.Fatalf("second view did not add exactly one window; windows = %q", w)
	}
	if w := b.curWindow("v-second"); w != "3" {
		t.Fatalf("v-second current = %s, want the new window 3", w)
	}
	if w := b.curWindow("v-first"); w != firstBefore {
		t.Fatalf("v-first current moved %s -> %s", firstBefore, w)
	}
	if w := b.curWindow("main"); w != mainBefore {
		t.Fatalf("main current moved %s -> %s", mainBefore, w)
	}

	// 4. Two views have independent current windows.
	b.tmux(`select-window -t =v-first:2`)
	if a, c := b.curWindow("v-first"), b.curWindow("v-second"); a != "2" || c != "3" {
		t.Fatalf("after select in v-first: v-first=%s v-second=%s, want 2 and 3", a, c)
	}

	// 5. new-window in one view is current only there.
	b.tmux(`new-window -t '=v-second:'`)
	if a, c, m := b.curWindow("v-first"), b.curWindow("v-second"), b.curWindow("main"); a != "2" || c != "4" || m != mainBefore {
		t.Fatalf("after new-window in v-second: first=%s second=%s main=%s", a, c, m)
	}
	b.tmux(`select-window -t =v-second:3`)

	// 6. Resize: two clients of different sizes on different windows each get
	//    their own size (aggressive-resize; the status line takes one row).
	b.attachClient("second", 20, 60)
	b.waitFor("window sizes to settle", func() bool {
		return b.windowSize("2") == "100x29" && b.windowSize("3") == "60x19"
	})
	t.Logf("window 2 (v-first, 100x30 client) = %s; window 3 (v-second, 60x20 client) = %s", b.windowSize("2"), b.windowSize("3"))
	// Same window in both: the most recently active client sets the size.
	b.tmux(`select-window -t =v-second:2`)
	time.Sleep(300 * time.Millisecond)
	t.Logf("both on window 2: size = %s (window-size latest)", b.windowSize("2"))
	b.tmux(`select-window -t =v-second:3`)

	// 7. Killing a view keeps every window and main; the other view is untouched.
	b.detachClients("second")
	before := b.windows()
	if out, code := b.sh(killTerminalViewScript, terminalViewEnv+"=second"); code != 0 {
		t.Fatalf("kill v-second exit %d: %s", code, out)
	}
	if b.has("=v-second") {
		t.Fatal("v-second survived its kill")
	}
	if w := b.windows(); w != before {
		t.Fatalf("killing a view changed the windows: %q -> %q", before, w)
	}
	if !b.has("main") || !b.has("=main") {
		t.Fatal("has-session main is false after killing a view")
	}
	if w := b.curWindow("v-first"); w != "2" {
		t.Fatalf("v-first moved to %s after another view was killed", w)
	}
	if _, code := b.sh(killTerminalViewScript, terminalViewEnv+"=second"); code != 3 {
		t.Fatalf("killing a missing view: exit %d, want 3", code)
	}
	// A v-* session outside main's group is refused (it would take its windows).
	b.tmux(`new-session -d -s v-rogue`)
	if _, code := b.sh(killTerminalViewScript, terminalViewEnv+"=rogue"); code != 4 {
		t.Fatalf("killing an ungrouped v-rogue: exit %d, want 4", code)
	}
	if !b.has("=v-rogue") {
		t.Fatal("ungrouped v-rogue was killed")
	}
	// Hostile ids are refused by the in-container guard before tmux runs.
	for _, bad := range []string{"main", "a:0", "=main", "x;tmux kill-server", "$(id)"} {
		if bad == "main" {
			// "main" is a valid id: it names v-main, never main itself.
			if _, code := b.sh(killTerminalViewScript, terminalViewEnv+"="+bad); code != 3 {
				t.Fatalf("kill view %q: exit %d, want 3 (no v-main)", bad, code)
			}
			continue
		}
		if _, code := b.sh(killTerminalViewScript, terminalViewEnv+"="+bad); code != 45 {
			t.Fatalf("kill view %q: exit %d, want 45", bad, code)
		}
	}
	if !b.has("=main") {
		t.Fatal("main is gone")
	}

	// 8. Orphan sweep: grouped, unattached views older than 7 days go; the
	//    view being attached, attached views, ungrouped sessions and main stay.
	b.tmux(`new-session -d -t =main -s v-stale`)
	b.setup(false, "first", "")
	if !b.has("=v-stale") {
		t.Fatal("a fresh unattached view was swept")
	}
	b.setup(false, "first", `date() { echo 99999999999; }
`)
	if b.has("=v-stale") {
		t.Fatal("an old unattached view was not swept")
	}
	for _, keep := range []string{"=main", "=v-first", "=v-rogue"} {
		if !b.has(keep) {
			t.Fatalf("sweep removed %s", keep)
		}
	}
	if w := b.windows(); w != before {
		t.Fatalf("sweep changed the windows: %q -> %q", before, w)
	}
	// The tile's own view, even unattached and old, is kept by its own attach.
	b.detachClients("first")
	b.setup(false, "first", `date() { echo 99999999999; }
`)
	if !b.has("=v-first") {
		t.Fatal("the attaching view was swept")
	}
	if w := b.curWindow("v-first"); w != "2" {
		t.Fatalf("reattaching v-first came back on window %s, want 2", w)
	}

	// 8b. An attached view is never swept, however old.
	b.tmux(`new-session -d -t =main -s v-keep`)
	b.attachClient("keep", 24, 80)
	b.setup(false, "first", `date() { echo 99999999999; }
`)
	if !b.has("=v-keep") {
		t.Fatal("an attached view was swept")
	}
	b.detachClients("keep")

	// 8c. Two clients creating the same view at the same moment both succeed,
	//     and only the winner opens a window (another view has a client).
	b.attachClient("first", 30, 100)
	b.put("/tmp/setup.sh", terminalViewSetupScript(false, 24, 80))
	for i := 0; i < 6; i++ {
		view := "race" + strconv.Itoa(i)
		nBefore := len(strings.Fields(b.windows()))
		out := b.mustSh(`(sh /tmp/setup.sh >/dev/null 2>&1; echo "a=$?") & (sh /tmp/setup.sh >/dev/null 2>&1; echo "b=$?") & wait`, terminalViewEnv+"="+view)
		if !strings.Contains(out, "a=0") || !strings.Contains(out, "b=0") {
			t.Fatalf("concurrent create of v-%s: %q, want both exit 0", view, out)
		}
		if g := b.group("v-" + view); g != mainGroup {
			t.Fatalf("v-%s group = %q", view, g)
		}
		if n := len(strings.Fields(b.windows())); n != nBefore+1 {
			t.Fatalf("concurrent create of v-%s opened %d windows, want 1", view, n-nBefore)
		}
	}
	b.detachClients("first")

	// 8d. At most 32 views per group; a 33rd is refused (46), existing ones
	//     still attach.
	countViews := func() int {
		n := 0
		for _, line := range strings.Split(b.tmux(`list-sessions -F '#{session_group}:#{session_name}'`), "\n") {
			if strings.HasPrefix(line, mainGroup+":v-") {
				n++
			}
		}
		return n
	}
	for i := 0; countViews() < terminalViewMax; i++ {
		b.tmux(`new-session -d -t =main -s v-cap` + strconv.Itoa(i))
	}
	if code, out := b.setupCode(false, "over", ""); code != terminalExitViewLimit {
		t.Fatalf("33rd view: exit %d (%s), want %d", code, out, terminalExitViewLimit)
	}
	if b.has("=v-over") {
		t.Fatal("the 33rd view was created")
	}
	if code, out := b.setupCode(false, "cap0", ""); code != 0 {
		t.Fatalf("existing view at the cap: exit %d (%s)", code, out)
	}

	// 8e. main killed by a process in the Pod while a view holds the windows:
	//     attach says "not running" (44); Start re-anchors main in the
	//     surviving group, keeping every window and the view's own window.
	b.tmux(`kill-server`)
	b.setup(true, "first", "")
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`select-window -t =v-first:2`)
	b.tmux(`kill-session -t =main`)
	if b.has("=main") || !b.has("=v-first") {
		t.Fatal("setup for the main-killed case failed")
	}
	if code, _ := b.setupCode(false, "first", ""); code != terminalExitNotRunning {
		t.Fatalf("attach with main killed: exit %d, want 44", code)
	}
	if b.has("=main") {
		t.Fatal("attach mode re-created main")
	}
	b.setup(true, "first", "")
	if !b.has("main") {
		t.Fatal("Start did not re-anchor main")
	}
	if g, vg := b.group("main"), b.group("v-first"); g == "" || g != vg {
		t.Fatalf("after re-anchoring: main group %q, v-first group %q; want the same", g, vg)
	}
	if w := b.sessionWindows("main"); w != "0\n1\n2" {
		t.Fatalf("re-anchored main has windows %q, want the surviving 0,1,2", w)
	}
	if w := b.curWindow("v-first"); w != "2" {
		t.Fatalf("v-first moved to window %s after re-anchoring", w)
	}
	// Stop (the whole server) still clears this state.
	b.tmux(`kill-session -t =main`)
	if out, code := b.sh(stopTmuxScript); code != 0 {
		t.Fatalf("stop script in the main-killed state: exit %d: %s", code, out)
	}
	if _, code := b.sh(`tmux -S ` + webTermTmuxSocket + ` has-session 2>/dev/null`); code == 0 {
		t.Fatal("Stop left the tmux server running")
	}

	// 8f. The reported case: main killed, then a fresh main made without the
	//     group (an old no-view client's Start). The stale v-first is never
	//     attached: it is moved aside with its windows, and a new v-first is
	//     made in the new main's group.
	b.setup(true, "first", "")
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`kill-session -t =main`)
	b.mustSh(strings.TrimSuffix(legacyTerminalScript(true, 24, 80), "exec tmux -S \"$SOCK\" attach-session -t main\n"))
	if g := b.group("main"); g != "" {
		t.Fatalf("legacy start made main in group %q, want ungrouped", g)
	}
	b.setup(false, "first", `date() { echo 1234; }
`)
	if !b.has("=x-first-1234") {
		t.Fatal("the stale v-first was not moved aside")
	}
	if w := b.sessionWindows("x-first-1234"); w != "0\n1\n2" {
		t.Fatalf("moved-aside session lost its windows: %q", w)
	}
	if g, mg := b.group("v-first"), b.group("main"); g == "" || g != mg {
		t.Fatalf("new v-first group %q, main group %q; want the same", g, mg)
	}
	if w, mw := b.sessionWindows("v-first"), b.sessionWindows("main"); w != mw {
		t.Fatalf("new v-first windows %q, main's %q", w, mw)
	}
	// The moved-aside session is never swept or killed as a view.
	if _, code := b.sh(killTerminalViewScript, terminalViewEnv+"=first"); code != 0 {
		t.Fatalf("closing the new v-first: exit %d", code)
	}
	if !b.has("=x-first-1234") {
		t.Fatal("closing a view removed the moved-aside session")
	}

	// 8f2. The same with a group named "main" left over (an old no-view
	//      client grouped first): tmux would put a new view in that stale
	//      group, so the view is refused (47) rather than attached to it.
	b.tmux(`kill-server`)
	b.mustSh(strings.TrimSuffix(legacyTerminalScript(true, 24, 80), "exec tmux -S \"$SOCK\" attach-session -t main\n"))
	b.setup(false, "a", "")
	if g := b.group("v-a"); g != "main" {
		t.Fatalf("view grouped with a legacy main: group %q", g)
	}
	b.tmux(`kill-session -t =main`)
	b.mustSh(strings.TrimSuffix(legacyTerminalScript(true, 24, 80), "exec tmux -S \"$SOCK\" attach-session -t main\n"))
	if code, out := b.setupCode(false, "b", ""); code != terminalExitViewHeld {
		t.Fatalf("view next to a stale group named main: exit %d (%s), want %d", code, out, terminalExitViewHeld)
	}
	if b.has("=v-b") {
		t.Fatal("a view was created in the stale group")
	}

	// 8g. A v-<id> pre-created outside the group by another process is moved
	//     aside, never attached; if it cannot be moved, exit 47.
	b.tmux(`kill-server`)
	b.tmux(`new-session -d -s v-hostile`)
	b.tmux(`new-window -d -t =v-hostile:`)
	b.setup(true, "hostile", `date() { echo 77; }
`)
	if !b.has("=x-hostile-77") || b.sessionWindows("x-hostile-77") != "0\n1" {
		t.Fatal("the pre-created v-hostile was not moved aside with its windows")
	}
	if g, mg := b.group("v-hostile"), b.group("main"); g == "" || g != mg {
		t.Fatalf("v-hostile group %q, main group %q", g, mg)
	}
	b.tmux(`new-session -d -s v-held`)
	b.tmux(`new-session -d -s x-held-1000`)
	if code, out := b.setupCode(false, "held", `date() { echo 1000; }
`); code != terminalExitViewHeld {
		t.Fatalf("unmovable foreign view: exit %d (%s), want %d", code, out, terminalExitViewHeld)
	}
	if g := b.group("v-held"); g != "" {
		t.Fatalf("v-held was changed (group %q)", g)
	}

	// 9. Attach mode never creates main.
	b.tmux(`kill-server`)
	if out, code := b.sh(terminalViewSetupScript(false, 24, 80), terminalViewEnv+"=first"); code != 44 {
		t.Fatalf("attach with no main: exit %d (%s), want 44", code, out)
	}
	if _, code := b.sh(`tmux -S ` + webTermTmuxSocket + ` has-session 2>/dev/null`); code == 0 {
		t.Fatal("attach mode started a tmux server")
	}
}
