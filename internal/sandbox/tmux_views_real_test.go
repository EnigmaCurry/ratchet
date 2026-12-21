package sandbox

import (
	"bytes"
	"errors"
	"os/exec"
	"regexp"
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

// Labels on every container the tmux tests make: tmuxTestLabel marks it as
// theirs, tmuxTestCreatedLabel holds its creation time (Unix seconds), so a
// later run can sweep what an interrupted run left (sweepStaleTmuxBoxes).
const (
	tmuxTestLabelKey     = "ratchet-test"
	tmuxTestLabelValue   = "tmux-views"
	tmuxTestLabel        = tmuxTestLabelKey + "=" + tmuxTestLabelValue
	tmuxTestCreatedLabel = "ratchet-test-created"
	// tmuxTestBoxLifetime bounds a test container: its command exits then
	// (and --rm removes it), and the sweep removes older ones.
	tmuxTestBoxLifetime = time.Hour
)

// tmuxTestLabels are the run flags that label a tmux test container.
func tmuxTestLabels() []string {
	return []string{"--label", tmuxTestLabel, "--label", tmuxTestCreatedLabel + "=" + strconv.FormatInt(time.Now().Unix(), 10)}
}

// forceRemoveContainer removes a container at once on either engine:
// podman's rm takes -t 0 (no stop timeout); Docker's has no -t, and its
// rm -f kills the container straight away.
func forceRemoveContainer(rt, nameOrID string) error {
	args := []string{"rm", "-f"}
	if rt == "podman" {
		args = append(args, "-t", "0")
	}
	return exec.Command(rt, append(args, nameOrID)...).Run()
}

// sweepStaleTmuxBoxes removes the tmux tests' containers that an interrupted
// run left behind: only containers labelled tmuxTestLabel whose
// tmuxTestCreatedLabel is older than tmuxTestBoxLifetime. A container
// without both labels is never touched.
func sweepStaleTmuxBoxes(t *testing.T, rt string) {
	t.Helper()
	out, err := exec.Command(rt, "ps", "-a", "-q", "--no-trunc", "--filter", "label="+tmuxTestLabel).Output()
	if err != nil {
		return
	}
	for _, id := range strings.Fields(string(out)) {
		lab, err := exec.Command(rt, "inspect", "--format",
			`{{index .Config.Labels "`+tmuxTestLabelKey+`"}} {{index .Config.Labels "`+tmuxTestCreatedLabel+`"}}`, id).Output()
		if err != nil {
			continue
		}
		f := strings.Fields(string(lab))
		if len(f) != 2 || f[0] != tmuxTestLabelValue {
			continue
		}
		created, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil || time.Since(time.Unix(created, 0)) <= tmuxTestBoxLifetime {
			continue
		}
		if err := forceRemoveContainer(rt, id); err == nil {
			t.Logf("swept stale tmux test container %.12s", id)
		}
	}
}

type tmuxBox struct {
	t   *testing.T
	rt  string
	ctr string
	// user, when set, is the --user of sh (and so mustSh, tmux); empty is the
	// image's root.
	user string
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
	sweepStaleTmuxBoxes(t, rt)
	if exec.Command(rt, "image", "inspect", tmuxTestImage).Run() != nil {
		name := "ratchet-tmuxtest-build-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		args := append([]string{"run", "--name", name}, tmuxTestLabels()...)
		args = append(args, "docker.io/library/debian:trixie-slim",
			"sh", "-c", "apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends tmux >/dev/null")
		out, err := exec.Command(rt, args...).CombinedOutput()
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
	// The container ends itself after tmuxTestBoxLifetime (and --rm removes
	// it) even when the test is killed before its cleanup runs.
	args := append([]string{"run", "-d", "--rm", "--name", name}, tmuxTestLabels()...)
	args = append(args, tmuxTestImage, "sleep", strconv.Itoa(int(tmuxTestBoxLifetime/time.Second)))
	if out, err := exec.Command(rt, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s run: %v: %s", rt, err, out)
	}
	t.Cleanup(func() { _ = forceRemoveContainer(rt, name) })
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
	if b.user != "" {
		args = append(args, "--user", b.user)
	}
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

// attachSession attaches a real tmux client to any session by exact name
// (a client without views attaches to main this way).
func (b *tmuxBox) attachSession(session string) {
	b.t.Helper()
	inner := `stty rows 24 cols 80; exec tmux -S ` + webTermTmuxSocket + ` attach-session -t =` + session
	if out, err := exec.Command(b.rt, "exec", "-d", b.ctr, "sh", "-c",
		`sleep 3600 | TERM=xterm-256color script -qfc "`+inner+`" /dev/null`).CombinedOutput(); err != nil {
		b.t.Fatalf("attach client: %v: %s", err, out)
	}
	b.waitFor("client on "+session, func() bool {
		return b.tmux(`display-message -p -t '=`+session+`:' '#{session_attached}'`) != "0"
	})
}

// sessions lists every session as "group:name" lines.
func (b *tmuxBox) sessions() []string {
	b.t.Helper()
	return strings.Split(b.tmux(`list-sessions -F '#{session_group}:#{session_name}'`), "\n")
}

// sessionsNamed lists the session names with the given prefix.
func (b *tmuxBox) sessionsNamed(prefix string) []string {
	b.t.Helper()
	var out []string
	for _, line := range b.sessions() {
		if i := strings.LastIndex(line, ":"); i >= 0 && strings.HasPrefix(line[i+1:], prefix) {
			out = append(out, line[i+1:])
		}
	}
	return out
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
	// The short-lived anchor that named the group is gone (T1/V5); its group
	// lives on in main.
	if g := b.sessionsNamed("g-"); len(g) != 0 {
		t.Fatalf("start left anchor sessions %v", g)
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
	// v-* sessions outside main's group (v-rogue, ungrouped, and one in a
	// group of its own) never count toward the cap (T1/V8): with 31 views in
	// main's group and these beside them, a 32nd is still made.
	b.tmux(`new-session -d -s othergrp`)
	b.tmux(`new-session -d -t =othergrp -s v-othergrp`)
	for i := 0; countViews() < terminalViewMax-1; i++ {
		b.tmux(`new-session -d -t =main -s v-cap` + strconv.Itoa(i))
	}
	if n := len(b.sessionsNamed("v-")); n < terminalViewMax+1 {
		t.Fatalf("only %d v-* sessions in all; the check needs more than the cap", n)
	}
	if code, out := b.setupCode(false, "the32nd", ""); code != 0 {
		t.Fatalf("32nd view in main's group, with v-* in other groups: exit %d (%s), want 0", code, out)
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
	b.mustSh(strings.TrimSuffix(legacyTerminalScript(true, 24, 80), terminalAttachExec+"main\n"))
	if g := b.group("main"); g != "" {
		t.Fatalf("legacy start made main in group %q, want ungrouped", g)
	}
	b.setup(false, "first", `date() { echo 1234; }
`)
	// The moved name is x-<id>-<pid>-<epoch>: the pid keeps two moves in one
	// second apart, and the epoch stays last for the sweep.
	moved := b.sessionsNamed("x-first-")
	if len(moved) != 1 || !regexp.MustCompile(`^x-first-[0-9]+-1234$`).MatchString(moved[0]) {
		t.Fatalf("the stale v-first was not moved aside as x-first-<pid>-1234: %v", moved)
	}
	xFirst := moved[0]
	if w := b.sessionWindows(xFirst); w != "0\n1\n2" {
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
	if !b.has("=" + xFirst) {
		t.Fatal("closing a view removed the moved-aside session")
	}
	// T4: a moved-aside session is swept once unattached and idle for over
	// 7 days, counted from the latest of its move (the epoch in its name), its
	// last attach and its activity. Recently moved ones, and names not of the
	// shape x-<id>-<pid>-<epoch> (a session a user named), are kept.
	b.setup(false, "first", "")
	if !b.has("=" + xFirst) {
		t.Fatal("a moved-aside session idle under 7 days was swept")
	}
	b.tmux(`new-session -d -s x-recent-1-99999999990`)
	b.tmux(`new-session -d -s x-junk-12ab`)
	b.tmux(`new-session -d -s x-build-2`)
	b.tmux(`new-session -d -s x-1-2`)
	b.tmux(`new-session -d -s x-my-build-2`)
	b.tmux(`new-session -d -s x-attached-1-1`)
	b.attachSession("x-attached-1-1")
	winsBefore := b.windows()
	b.setup(false, "first", `date() { echo 99999999999; }
`)
	if b.has("=" + xFirst) {
		t.Fatal("an old moved-aside session was not swept")
	}
	for _, keep := range []string{"=x-recent-1-99999999990", "=x-junk-12ab", "=x-build-2", "=x-1-2", "=x-my-build-2", "=x-attached-1-1", "=main", "=v-first"} {
		if !b.has(keep) {
			t.Fatalf("sweep removed %s", keep)
		}
	}
	if w := b.windows(); w != winsBefore {
		t.Fatalf("sweeping x-* changed main's windows: %q -> %q", winsBefore, w)
	}
	// F2: output in any of a moved-aside session's windows keeps it, however
	// old its move, attach and session activity. Both sessions below are made
	// at once; the busy one's second window prints every second. With the
	// clock set to just over 7 days after their creation, the quiet one is
	// swept and the busy one (output within the last 7 days) is kept, with
	// its job running.
	b.tmux(`new-session -d -s x-quiet-1-1234`)
	b.tmux(`new-session -d -s x-busy-1-1234`)
	b.tmux(`new-window -d -t '=x-busy-1-1234:' 'while :; do echo busy; sleep 1; done'`)
	created, err := strconv.ParseInt(b.tmux(`display-message -p -t '=x-busy-1-1234:' '#{session_created}'`), 10, 64)
	if err != nil {
		t.Fatalf("session_created: %v", err)
	}
	b.waitFor("output in the busy window", func() bool {
		wa, err := strconv.ParseInt(b.tmux(`display-message -p -t '=x-busy-1-1234:1' '#{window_activity}'`), 10, 64)
		return err == nil && wa >= created+6
	})
	fakeNow := strconv.FormatInt(created+terminalViewOrphanSeconds+3, 10)
	b.setup(false, "first", `date() { echo `+fakeNow+`; }
`)
	if b.has("=x-quiet-1-1234") {
		t.Fatal("a quiet moved-aside session idle for over 7 days was not swept")
	}
	if !b.has("=x-busy-1-1234") {
		t.Fatal("a moved-aside session with recent output was swept")
	}
	if n := len(strings.Fields(b.sessionWindows("x-busy-1-1234"))); n != 2 {
		t.Fatalf("the busy moved-aside session has %d windows, want 2", n)
	}
	b.tmux(`kill-session -t '=x-busy-1-1234'`)
	// Input counts too (session_activity, which only a client's keys move,
	// not output or send-keys): a client attaches, types into a pane that
	// echoes nothing a few seconds later, and leaves. Just over 7 days after
	// the attach, the session is kept because of the later keypress.
	b.tmux(`new-session -d -s x-typed-1-1234 "sh -c 'stty -echo; exec sleep 9999'"`)
	b.mustSh(`rm -f /tmp/typed.fifo; mkfifo /tmp/typed.fifo`)
	if out, err := exec.Command(b.rt, "exec", "-d", b.ctr, "sh", "-c",
		`tail -f /tmp/typed.fifo | TERM=xterm-256color script -qfc "stty rows 24 cols 80; exec tmux -S `+webTermTmuxSocket+` attach-session -t =x-typed-1-1234" /dev/null`).CombinedOutput(); err != nil {
		t.Fatalf("attach typing client: %v: %s", err, out)
	}
	b.waitFor("client on x-typed-1-1234", func() bool {
		return b.tmux(`display-message -p -t '=x-typed-1-1234:' '#{session_attached}'`) != "0"
	})
	attached, err := strconv.ParseInt(b.tmux(`display-message -p -t '=x-typed-1-1234:' '#{session_last_attached}'`), 10, 64)
	if err != nil {
		t.Fatalf("session_last_attached: %v", err)
	}
	time.Sleep(4 * time.Second)
	b.mustSh(`printf x > /tmp/typed.fifo`)
	b.waitFor("the keypress to count as activity", func() bool {
		act, err := strconv.ParseInt(b.tmux(`display-message -p -t '=x-typed-1-1234:' '#{session_activity}'`), 10, 64)
		return err == nil && act >= attached+3
	})
	b.tmux(`detach-client -s '=x-typed-1-1234'`)
	b.waitFor("x-typed-1-1234 detached", func() bool {
		return b.tmux(`display-message -p -t '=x-typed-1-1234:' '#{session_attached}'`) == "0"
	})
	if wa := b.tmux(`display-message -p -t '=x-typed-1-1234:' '#{window_activity}'`); wa >= strconv.FormatInt(attached+3, 10) {
		t.Fatalf("the typing test's pane printed something (window_activity %s): the check would not isolate input", wa)
	}
	fakeNow = strconv.FormatInt(attached+terminalViewOrphanSeconds+2, 10)
	b.setup(false, "first", `date() { echo `+fakeNow+`; }
`)
	if !b.has("=x-typed-1-1234") {
		t.Fatal("a moved-aside session with recent input was swept")
	}
	b.tmux(`kill-session -t '=x-typed-1-1234'`)

	// 8f2. The same with a group named "main" left over (an old no-view
	//      client grouped first): tmux would put a new view in that stale
	//      group, so the view is refused (47) rather than attached to it.
	b.tmux(`kill-server`)
	b.mustSh(strings.TrimSuffix(legacyTerminalScript(true, 24, 80), terminalAttachExec+"main\n"))
	b.setup(false, "a", "")
	if g, mg := b.group("v-a"), b.group("main"); !strings.HasPrefix(g, "g-") || g != mg {
		t.Fatalf("view grouped with a legacy main: view group %q, main group %q; want one unique g-* group", g, mg)
	}
	// A group named "main" left over (from an older build) is never joined:
	// main is regrouped under a unique name, and the view works (T2: this
	// was exit 47 until Stop).
	b.tmux(`kill-server`)
	b.mustSh(strings.TrimSuffix(legacyTerminalScript(true, 24, 80), terminalAttachExec+"main\n"))
	b.tmux(`new-session -d -t =main -s v-a`) // what an older build made: group "main"
	b.tmux(`kill-session -t =main`)
	b.mustSh(strings.TrimSuffix(legacyTerminalScript(true, 24, 80), terminalAttachExec+"main\n"))
	if g := b.group("v-a"); g != "main" {
		t.Fatalf("setup of the stale group failed: v-a group %q", g)
	}
	if code, out := b.setupCode(false, "b", ""); code != 0 {
		t.Fatalf("view next to a stale group named main: exit %d (%s), want 0", code, out)
	}
	if g, mg := b.group("v-b"), b.group("main"); g == "main" || g != mg || !strings.HasPrefix(g, "g-") {
		t.Fatalf("view next to a stale group: view group %q, main group %q", g, mg)
	}
	if g := b.group("v-a"); g != "main" {
		t.Fatalf("the stale group's view was changed: group %q", g)
	}

	// 8g. A v-<id> pre-created outside the group by another process is moved
	//     aside, never attached; if it cannot be moved, exit 47.
	b.tmux(`kill-server`)
	b.tmux(`new-session -d -s v-hostile`)
	b.tmux(`new-window -d -t =v-hostile:`)
	b.setup(true, "hostile", `date() { echo 77; }
`)
	if moved := b.sessionsNamed("x-hostile-"); len(moved) != 1 || !strings.HasSuffix(moved[0], "-77") || b.sessionWindows(moved[0]) != "0\n1" {
		t.Fatalf("the pre-created v-hostile was not moved aside with its windows: %v", moved)
	}
	if g, mg := b.group("v-hostile"), b.group("main"); g == "" || g != mg {
		t.Fatalf("v-hostile group %q, main group %q", g, mg)
	}
	// A rename that fails (the moved name taken, say) leaves the view where
	// it is: exit 47. The moved name has the script's pid in it, so the
	// failure is simulated by a tmux that refuses to rename v-held.
	b.tmux(`new-session -d -s v-held`)
	if code, out := b.setupCode(false, "held", `tmux() { case "$*" in *rename-session*=v-held*) return 1 ;; esac; command tmux "$@"; }
`); code != terminalExitViewHeld {
		t.Fatalf("unmovable foreign view: exit %d (%s), want %d", code, out, terminalExitViewHeld)
	}
	if g := b.group("v-held"); g != "" {
		t.Fatalf("v-held was changed (group %q)", g)
	}

	// 8h. T2 repro (A5): a view client and an old no-view client take turns
	//     after main is killed twice. Every view attach now works (it was exit
	//     47 until Stop); the windows the old clients made stay reachable.
	//     The clock is frozen, so both moves of v-a5 fall in the same second
	//     (F1: the moved names must still differ).
	b.tmux(`kill-server`)
	legacyStart := strings.TrimSuffix(legacyTerminalScript(true, 24, 80), terminalAttachExec+"main\n")
	sameSecond := `date() { echo 5555; }
`
	b.setup(true, "a5", sameSecond)
	b.tmux(`kill-session -t =main`)
	b.mustSh(legacyStart)
	b.setup(false, "a5", sameSecond)
	b.tmux(`kill-session -t =main`)
	b.mustSh(legacyStart)
	for i := 0; i < 3; i++ {
		if code, out := b.setupCode(false, "a5", sameSecond); code != 0 {
			t.Fatalf("A5 view attach %d: exit %d (%s), want 0", i, code, out)
		}
		if g, mg := b.group("v-a5"), b.group("main"); g == "" || g != mg {
			t.Fatalf("A5 attach %d: view group %q, main group %q", i, g, mg)
		}
	}

	if moved := b.sessionsNamed("x-a5-"); len(moved) != 2 {
		t.Fatalf("A5: moved-aside sessions %v, want two (one per move, same second)", moved)
	}

	// 8h2. F3: if the regroup renames main but the new main is not made, the
	//      renamed session holds the only copy of the windows: it is kept and
	//      the attach exits 47. (Simulated: a tmux that runs only the rename.)
	b.tmux(`kill-server`)
	b.mustSh(legacyStart)
	b.tmux(`new-window -d -t =main:`)
	if code, out := b.setupCode(false, "f3", `tmux() { case "$3 $5" in "rename-session =main") command tmux -S "$2" rename-session -t =main "$6"; return 1 ;; esac; command tmux "$@"; }
`); code != terminalExitViewHeld {
		t.Fatalf("regroup with no new main: exit %d (%s), want %d", code, out, terminalExitViewHeld)
	}
	if held := b.sessionsNamed("g-"); len(held) != 1 || b.sessionWindows(held[0]) != "0\n1" {
		t.Fatalf("the renamed main was not kept with its windows: %v", held)
	}

	// 8i. Regrouping main while an old no-view client is attached to it: the
	//     client stays attached (to the renamed session, same windows), main
	//     is never missing, and the renamed session is swept once the client
	//     has left and a week has passed.
	b.tmux(`kill-server`)
	b.mustSh(legacyStart)
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`select-window -t =main:1`)
	b.attachSession("main")
	b.setup(false, "regroup", `date() { echo 4242; }
`)
	held := b.sessionsNamed("g-4242-")
	if len(held) != 1 {
		t.Fatalf("regroup with an attached old client: g-4242-* sessions %v, want one", held)
	}
	if a := b.tmux(`display-message -p -t '=` + held[0] + `:' '#{session_attached}'`); a == "0" {
		t.Fatal("the old client was detached by the regroup")
	}
	if g, mg, vg := b.group(held[0]), b.group("main"), b.group("v-regroup"); g != mg || vg != mg || mg != held[0] {
		t.Fatalf("regroup: old %q, main %q, view %q; want all in group %q", g, mg, vg, held[0])
	}
	if w := b.curWindow("main"); w != "1" {
		t.Fatalf("regrouped main is on window %s, want the old main's current (1)", w)
	}
	// Window 2 is the view's own (a client is attached elsewhere).
	if w := b.sessionWindows("main"); w != "0\n1\n2" {
		t.Fatalf("regrouped main has windows %q, want 0,1 and the view's 2", w)
	}
	b.tmux(`detach-client -s '=` + held[0] + `'`)
	b.waitFor(held[0]+" detached", func() bool {
		return b.tmux(`display-message -p -t '=`+held[0]+`:' '#{session_attached}'`) == "0"
	})
	b.setup(false, "regroup", `date() { echo 99999999999; }
`)
	if b.has("=" + held[0]) {
		t.Fatal("the renamed old main was not swept after its client left")
	}
	if w := b.sessionWindows("main"); w != "0\n1\n2" {
		t.Fatalf("sweeping the renamed old main lost windows: %q", w)
	}
	// Without an attached client the renamed session goes at once.
	b.tmux(`kill-server`)
	b.mustSh(legacyStart)
	b.setup(false, "regroup", "")
	if g := b.sessionsNamed("g-"); len(g) != 0 {
		t.Fatalf("regroup with nobody attached left %v", g)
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

// runConcurrentSetups runs the setup script for each view at the same moment:
// every copy spins on a barrier file, and all are released together. It
// returns each view's exit code.
func (b *tmuxBox) runConcurrentSetups(start bool, round string, views []string) map[string]int {
	b.t.Helper()
	b.put("/tmp/setup-c.sh", terminalViewSetupScript(start, 24, 80))
	gate := "/tmp/go-" + round
	var sc strings.Builder
	sc.WriteString(`rm -f ` + gate + "\n")
	for _, v := range views {
		sc.WriteString(`(while [ ! -e ` + gate + ` ]; do :; done; ` + terminalViewEnv + `=` + v + ` sh /tmp/setup-c.sh >/dev/null 2>&1; echo "` + v + `=$?") &` + "\n")
	}
	sc.WriteString("sleep 0.3; touch " + gate + "; wait\n")
	out := b.mustSh(sc.String())
	codes := map[string]int{}
	for _, line := range strings.Fields(out) {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			b.t.Fatalf("bad result line %q", line)
		}
		codes[k] = n
	}
	if len(codes) != len(views) {
		b.t.Fatalf("concurrent setups: got %v for views %v", codes, views)
	}
	return codes
}

// Fresh tile views created at the same moment, with no client attached and no
// older tile view, must not both show main's current window: exactly one takes
// it and each other one opens a window of its own. And distinct views created
// at the same moment at the cap never exceed it (T5).
func TestTerminalViewsRealTmuxConcurrentCreates(t *testing.T) {
	b := newTmuxBox(t)
	b.setup(true, "sidebar", "") // the sidebar's view neither counts nor is counted
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`new-window -d -t =main:`)
	b.tmux(`select-window -t =main:1`)
	baseWindows := b.windows()
	if baseWindows != "0\n1\n2" {
		t.Fatalf("base windows %q", baseWindows)
	}
	mainGroup := b.group("main")

	const rounds, perRound = 25, 3
	for r := 0; r < rounds; r++ {
		round := strconv.Itoa(r)
		views := make([]string, perRound)
		for i := range views {
			views[i] = "r" + round + "t" + strconv.Itoa(i)
		}
		for v, code := range b.runConcurrentSetups(false, round, views) {
			if code != 0 {
				t.Fatalf("round %d: view %s exit %d", r, v, code)
			}
		}
		// One exec for the whole state: "name group window" per session, then
		// main's windows.
		state := map[string][2]string{}
		for _, line := range strings.Split(b.tmux(`list-sessions -F '#{session_name} #{session_group} #{window_index}'`), "\n") {
			if f := strings.Fields(line); len(f) == 3 {
				state[f[0]] = [2]string{f[1], f[2]}
			}
		}
		seen := map[string]string{}
		onMain := 0
		for _, v := range views {
			st, ok := state["v-"+v]
			if !ok || st[0] != mainGroup {
				t.Fatalf("round %d: v-%s group %q (present %v), want %q", r, v, st[0], ok, mainGroup)
			}
			w := st[1]
			if other, dup := seen[w]; dup {
				t.Fatalf("round %d: v-%s and v-%s both show window %s (windows %q)", r, other, v, w, strings.ReplaceAll(b.windows(), "\n", ","))
			}
			seen[w] = v
			if w == "1" {
				onMain++
			}
		}
		if onMain != 1 {
			t.Fatalf("round %d: %d of the fresh tile views show main's current window, want exactly 1", r, onMain)
		}
		if n, want := len(strings.Fields(b.windows())), len(strings.Fields(baseWindows))+perRound-1; n != want {
			t.Fatalf("round %d: %d windows, want %d", r, n, want)
		}
		if w := state["main"][1]; w != "1" {
			t.Fatalf("round %d: main moved to window %s", r, w)
		}
		// Reset in one exec: close the round's views and the windows they
		// opened (every window past the base ones, 0 to 2).
		var reset strings.Builder
		for _, v := range views {
			reset.WriteString(`tmux -S ` + webTermTmuxSocket + ` kill-session -t =v-` + v + "\n")
		}
		reset.WriteString(`for w in $(tmux -S ` + webTermTmuxSocket + ` list-windows -t =main -F '#{window_index}'); do [ "$w" -gt 2 ] && tmux -S ` + webTermTmuxSocket + ` kill-window -t "=main:$w"; done; true` + "\n")
		b.mustSh(reset.String())
		if w := b.windows(); w != baseWindows {
			t.Fatalf("round %d: reset left windows %q", r, w)
		}
	}

	// T5: with two slots left under the cap, six distinct views created at
	// the same moment leave exactly the cap, never more; the others exit 46
	// and leave no session behind.
	countViews := func() int {
		n := 0
		for _, line := range b.sessions() {
			if strings.HasPrefix(line, mainGroup+":v-") {
				n++
			}
		}
		return n
	}
	for i := 0; countViews() < terminalViewMax-2; i++ {
		b.tmux(`new-session -d -t =main -s v-fill` + strconv.Itoa(i))
	}
	for r := 0; r < 10; r++ {
		round := "cap" + strconv.Itoa(r)
		views := make([]string, 6)
		for i := range views {
			views[i] = round + "v" + strconv.Itoa(i)
		}
		codes := b.runConcurrentSetups(false, round, views)
		ok := 0
		for v, code := range codes {
			switch code {
			case 0:
				ok++
			case terminalExitViewLimit:
				if b.has("=v-" + v) {
					t.Fatalf("round %s: v-%s exited 46 but its session is left", round, v)
				}
			default:
				t.Fatalf("round %s: v-%s exit %d", round, v, code)
			}
		}
		if n := countViews(); n != terminalViewMax || ok != 2 {
			t.Fatalf("round %s: %d views in main's group after %d successes, want %d after 2 (codes %v)", round, n, ok, terminalViewMax, codes)
		}
		for v, code := range codes {
			if code == 0 {
				b.mustSh(killTerminalViewScript, terminalViewEnv+"="+v)
			}
		}
	}
}

// A terminal tile's tmux gets a compact status line: no session name on the
// left and only the time on the right (none under 50 columns), so a narrow
// tile shows its window list. A user's own tmux config is left alone.
func TestTerminalViewsRealTmuxCompactStatus(t *testing.T) {
	b := newTmuxBox(t)
	b.setup(true, "terminal-2-abcde", "")
	if o := b.tmux(`show-options -gv status-left`); o != "" {
		t.Fatalf("status-left = %q, want empty", o)
	}
	if o := b.tmux(`show-options -gv status-right`); o != "#{?#{e|<:#{client_width},50},,%H:%M}" {
		t.Fatalf("status-right = %q", o)
	}
	// What a 40-column tile shows on its status line, drawn by a real client
	// (attached inside an outer tmux of that size).
	render := func(cols int) string {
		b.t.Helper()
		b.mustSh(`tmux -L outer kill-server 2>/dev/null; tmux -L outer new-session -d -x ` + strconv.Itoa(cols) + ` -y 6 "tmux -S ` + webTermTmuxSocket + ` attach-session -t =v-terminal-2-abcde"; sleep 1`)
		out := b.mustSh(`tmux -L outer capture-pane -p -t =0: | tail -n 1; tmux -L outer kill-server`)
		return out
	}
	line := render(40)
	t.Logf("40 columns: %q", line)
	if strings.Contains(line, "v-termina") || !strings.HasPrefix(line, "0:") {
		t.Fatalf("40-column status line = %q, want the window list first and no session name", line)
	}
	if regexp.MustCompile(`\d\d:\d\d`).MatchString(line) {
		t.Fatalf("40-column status line = %q, want no clock under 50 columns", line)
	}
	line = render(80)
	t.Logf("80 columns: %q", line)
	if !regexp.MustCompile(`\d\d:\d\d$`).MatchString(line) || strings.Contains(line, "-") {
		t.Fatalf("80-column status line = %q, want the window list and the time alone", line)
	}

	// Set once, when the server is made: a status the user sets by hand is
	// kept when another tile attaches (start and attach mode alike).
	b.tmux(`set-option -g status-right 'mine'`)
	b.setup(true, "terminal-3-fghij", "")
	b.setup(false, "terminal-4-klmno", "")
	if o := b.tmux(`show-options -gv status-right`); o != "mine" {
		t.Fatalf("status-right after another tile attached = %q, want the user's own", o)
	}

	// With a tmux.conf of the user's own, a fresh server keeps their status.
	b.mustSh(`tmux -S ` + webTermTmuxSocket + ` kill-server; printf 'set -g status-left "[mine] "\n' > /workspace/home/.tmux.conf`)
	b.setup(true, "terminal-2-abcde", "")
	if o := b.tmux(`show-options -gv status-left`); o != "[mine]" { // mustSh trims the trailing space
		t.Fatalf("status-left with a user tmux.conf = %q, want theirs", o)
	}
}
