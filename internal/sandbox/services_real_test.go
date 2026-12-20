package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// A real-container run of the services supervisor: the very scripts the
// exec runtime sends, in a throwaway container (with an init, as user 1000,
// like a Pod), driven through `podman|docker exec` instead of the Docker API.
// Skipped under -short or without a working runtime. The HTTP part needs
// python3 in the image: RATCHET_SVC_TEST_IMAGE names one; without it the test
// uses the first of svcTestImages already present locally (never pulled), and
// else the tmux test image, where the HTTP part is skipped.

// svcTestImages are cached images known to carry python3 and the tools the
// scripts use (bash, coreutils, setsid).
var svcTestImages = []string{"localhost/ratchet-shadertest:trixie", "localhost/ratchet-sandbox:latest", "ratchet-sandbox:latest"}

func svcTestImage(rt string) string {
	if img := os.Getenv("RATCHET_SVC_TEST_IMAGE"); img != "" {
		return img
	}
	for _, img := range svcTestImages {
		if exec.Command(rt, "image", "inspect", img).Run() == nil {
			return img
		}
	}
	return tmuxTestImage
}

func newSvcBox(t *testing.T) (rt, ctr, image string) {
	t.Helper()
	tb := newTmuxBox(t) // skips without a runtime; prepares tmuxTestImage
	rt = tb.rt
	image = svcTestImage(rt)
	ctr = "ratchet-svctest-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if out, err := exec.Command(rt, "run", "-d", "--rm", "--init", "--name", ctr, "--entrypoint", "sleep", image, "infinity").CombinedOutput(); err != nil {
		t.Fatalf("%s run: %v: %s", rt, err, out)
	}
	t.Cleanup(func() { _ = exec.Command(rt, "rm", "-f", "-t", "0", ctr).Run() })
	if out, err := exec.Command(rt, "exec", "-u", "0", ctr, "sh", "-c", "mkdir -p /workspace/etc /workspace/home && chown -R 1000:1000 /workspace").CombinedOutput(); err != nil {
		t.Fatalf("prepare /workspace: %v: %s", err, out)
	}
	return rt, ctr, image
}

func cliExec(rt string) svcExecFunc {
	return func(ctx context.Context, cid string, cfg ExecConfig) (string, string, int, error) {
		user := cfg.User
		if user == "" {
			user = sandboxUserSpec
		}
		args := []string{"exec", "-u", user}
		if cfg.WorkingDir != "" {
			args = append(args, "-w", cfg.WorkingDir)
		}
		for _, e := range cfg.Env {
			args = append(args, "-e", e)
		}
		args = append(args, cid)
		args = append(args, cfg.Cmd...)
		var so, se bytes.Buffer
		cmd := exec.CommandContext(ctx, rt, args...)
		cmd.Stdout, cmd.Stderr = &so, &se
		err := cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return so.String(), se.String(), ee.ExitCode(), nil
		}
		return so.String(), se.String(), 0, err
	}
}

// svcReqTag tags a request's context, so execLog can tell its execs apart
// from those of the supervision loop.
type svcReqTag struct{}

func withReqTag(ctx context.Context, tag string) context.Context {
	return context.WithValue(ctx, svcReqTag{}, tag)
}

// execRec is one recorded exec: its container, the tag of the request that
// ran it (if any), when it ran, how it ended and its script's first line.
// One still running has a zero end.
type execRec struct {
	cid, tag   string
	start, end time.Time
	code       int
	err        error
	script     string
}

// execLog records the execs a svcExecFunc runs, so a test can judge them by
// how they ended (a helper that blocks is KILLed by its in-container timeout,
// code 137, or abandoned by its context, an error) rather than by wall-clock
// time, which on a loaded host is mostly the runtime's exec latency.
type execLog struct {
	mu   sync.Mutex
	recs []*execRec
}

func (l *execLog) wrap(base svcExecFunc) svcExecFunc {
	return func(ctx context.Context, cid string, cfg ExecConfig) (string, string, int, error) {
		sc := cfg.Cmd[len(cfg.Cmd)-1]
		if i := strings.IndexByte(sc, '\n'); i >= 0 {
			sc = sc[:i]
		}
		tag, _ := ctx.Value(svcReqTag{}).(string)
		r := &execRec{cid: cid, tag: tag, start: time.Now(), script: sc}
		l.mu.Lock()
		l.recs = append(l.recs, r)
		l.mu.Unlock()
		so, se, code, err := base(ctx, cid, cfg)
		l.mu.Lock()
		r.end, r.code, r.err = time.Now(), code, err
		l.mu.Unlock()
		return so, se, code, err
	}
}

// execs returns copies of the recorded execs that keep accepts and that
// overlap [from, to], the running ones ending at to.
func (l *execLog) execs(from, to time.Time, keep func(execRec) bool) []execRec {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []execRec
	for _, r := range l.recs {
		c := *r
		if c.end.IsZero() {
			c.end = to
		}
		if c.end.After(from) && c.start.Before(to) && keep(c) {
			out = append(out, c)
		}
	}
	return out
}

func onCtr(cid string) func(execRec) bool { return func(r execRec) bool { return r.cid == cid } }

func withTag(tag string) func(execRec) bool { return func(r execRec) bool { return r.tag == tag } }

// span returns the longest stretch of [from, to] that none of rs covers, and
// the time they cover.
func span(rs []execRec, from, to time.Time) (longest, covered time.Duration) {
	rs = slices.Clone(rs)
	sort.Slice(rs, func(i, j int) bool { return rs[i].start.Before(rs[j].start) })
	at := from
	for _, r := range rs {
		s, e := r.start, r.end
		if s.Before(at) {
			s = at
		}
		if e.After(to) {
			e = to
		}
		if s.After(at) {
			longest = max(longest, s.Sub(at))
		}
		if e.After(at) {
			covered += e.Sub(s)
			at = e
		}
	}
	longest = max(longest, to.Sub(at))
	return longest, covered
}

func TestServicesRealContainer(t *testing.T) {
	rt, ctr, image := newSvcBox(t)
	ctx := context.Background()
	sh := func(user, script string) (string, int) {
		out, err := exec.Command(rt, "exec", "-u", user, ctr, "bash", "-c", script).CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
		return string(out), 0
	}
	_, noPy := sh(sandboxUserSpec, "command -v python3")
	hasPy := noPy == 0

	file := `
[[service]]
name = "ticker"
command = "echo hello-from-ticker; while true; do sleep 0.2; done"

[[service]]
name = "crasher"
command = "echo crashing; exit 3"

[[service]]
name = "argv"
command = ["bash", "-c", "printf '%s|' \"$0\" \"$1\" \"$TRICKY\" > /workspace/argv.out; exec sleep 1000", "a b", "$(touch /workspace/pwned)"]
env = { TRICKY = "$(touch /workspace/pwned2); x" }
cwd = "/workspace/etc"
`
	if hasPy {
		file += `
[[service]]
name = "web"
command = ["python3", "-m", "http.server", "18080", "--bind", "127.0.0.1"]
port = 18080

[[view]]
name = "site"
service = "web"
`
	} else {
		t.Logf("image %s has no python3: HTTP service part skipped", image)
	}
	if out, code := sh(sandboxUserSpec, "cat > /workspace/etc/services.toml <<'EOF'\n"+file+"EOF"); code != 0 {
		t.Fatalf("write file: %s", out)
	}

	pod := model.Pod{ID: "realpod", Slug: "real"}
	newSV := func() *serviceSupervisor {
		sv := newServiceSupervisor(execSvcRuntime{exec: cliExec(rt)})
		sv.running = func(context.Context, model.Pod) (string, error) { return ctr, nil }
		sv.ensure = func(context.Context, model.Pod) (string, error) { return ctr, nil }
		sv.locked = func(model.Pod) bool { return false }
		return sv
	}
	sv := newSV()
	sv.bootMu.Lock()
	sv.pending[podKey(pod)] = ctr
	sv.bootMu.Unlock()
	sv.bootNow(ctx, pod, ctr)

	state := func(sv *serviceSupervisor, name string) podsvc.ServiceStatus {
		st, err := sv.Status(ctx, pod)
		if err != nil {
			t.Fatal(err)
		}
		if st.ConfigError != "" {
			t.Fatalf("config error: %s", st.ConfigError)
		}
		for _, s := range st.Services {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("no service %s", name)
		return podsvc.ServiceStatus{}
	}
	waitFor := func(sv *serviceSupervisor, name, desc string, ok func(podsvc.ServiceStatus) bool) podsvc.ServiceStatus {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			sv.tick(ctx, pod, ctr)
			s := state(sv, name)
			if ok(s) {
				return s
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: never %s; last %+v", name, desc, s)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	tick := waitFor(sv, "ticker", "running", func(s podsvc.ServiceStatus) bool { return s.State == podsvc.StateRunning && s.PID > 1 })
	logs, err := sv.Logs(ctx, pod, "ticker", 20)
	if err != nil || !strings.Contains(logs, "hello-from-ticker") {
		t.Fatalf("ticker log %q (%v)", logs, err)
	}
	// The service runs as the sandbox user in its own session.
	if out, _ := sh("0", "stat -c %u /proc/"+strconv.Itoa(tick.PID)+" && ps -o sid= -p "+strconv.Itoa(tick.PID)+" 2>/dev/null || cat /proc/"+strconv.Itoa(tick.PID)+"/stat"); !strings.HasPrefix(strings.TrimSpace(out), "1000") {
		t.Fatalf("ticker wrapper not run as 1000: %s", out)
	}

	// argv and env reach the process literally: nothing is evaluated.
	waitFor(sv, "argv", "running", func(s podsvc.ServiceStatus) bool { return s.State == podsvc.StateRunning })
	deadline := time.Now().Add(10 * time.Second)
	var argvOut string
	for time.Now().Before(deadline) {
		argvOut, _ = sh(sandboxUserSpec, "cat /workspace/argv.out 2>/dev/null")
		if argvOut != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if argvOut != "a b|$(touch /workspace/pwned)|$(touch /workspace/pwned2); x|" {
		t.Fatalf("argv.out = %q", argvOut)
	}
	if out, code := sh(sandboxUserSpec, "ls /workspace/pwned /workspace/pwned2 2>&1"); code == 0 {
		t.Fatalf("a value was evaluated: %s", out)
	}
	// The service process sees none of the RATCHET_SVC_* control variables.
	envCheck := `for p in /proc/[0-9]*; do
  if [ "$(tr '\0' ' ' < $p/cmdline 2>/dev/null)" = "sleep 1000 " ]; then
    tr '\0' '\n' < $p/environ | grep -c '^RATCHET_SVC' ; exit 0
  fi
done
echo none`
	if out, _ := sh(sandboxUserSpec, envCheck); strings.TrimSpace(out) != "0" {
		t.Fatalf("service environment has control variables (or no service found): %q", out)
	}

	// The crasher backs off, then gives up.
	waitFor(sv, "crasher", "failed", func(s podsvc.ServiceStatus) bool { return s.State == podsvc.StateFailed })
	if s := state(sv, "crasher"); s.LastExitCode == nil || *s.LastExitCode != 3 || s.Restarts != svcMaxQuickFails-1 {
		t.Fatalf("crasher = %+v", s)
	}

	if hasPy {
		waitFor(sv, "web", "running", func(s podsvc.ServiceStatus) bool { return s.State == podsvc.StateRunning })
		get := `exec 3<>/dev/tcp/127.0.0.1/18080 && printf 'GET / HTTP/1.0\r\n\r\n' >&3 && head -1 <&3`
		deadline := time.Now().Add(20 * time.Second)
		for {
			out, _ := sh(sandboxUserSpec, get)
			if strings.Contains(out, "200") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("web never answered: %s", out)
			}
			time.Sleep(300 * time.Millisecond)
		}
	}

	// Kill the ticker from outside: it is restarted by its policy.
	if out, code := sh("0", "kill -KILL -- -"+strconv.Itoa(tick.PID)); code != 0 {
		t.Fatalf("kill: %s", out)
	}
	restarted := waitFor(sv, "ticker", "restarted", func(s podsvc.ServiceStatus) bool {
		return s.State == podsvc.StateRunning && s.Restarts == 1 && s.PID != tick.PID
	})

	// A new supervisor (Ratchet restarted, container still up) adopts the
	// running services and starts nothing.
	sv2 := newSV()
	sv2.tick(ctx, pod, ctr)
	if s := state(sv2, "ticker"); s.State != podsvc.StateRunning || s.PID != restarted.PID {
		t.Fatalf("after restart: ticker = %+v (was pid %d)", s, restarted.PID)
	}
	if s := state(sv2, "crasher"); s.State == podsvc.StateRunning {
		t.Fatalf("crasher restarted by reconcile: %+v", s)
	}
	// Liveness is read from /proc, and there is no run file to forge.
	if out, _ := sh(sandboxUserSpec, "tr '\\0' ' ' < /proc/"+strconv.Itoa(restarted.PID)+"/cmdline; ls /tmp/ratchet-services"); !strings.Contains(out, "ratchet-svc:ticker ticker") || strings.Contains(out, ".run") {
		t.Fatalf("wrapper or state dir: %q", out)
	}

	// Stop: TERM to the group; the service is gone and stays stopped.
	if _, err := sv2.Action(ctx, pod, "ticker", "stop"); err != nil {
		t.Fatal(err)
	}
	if s := state(sv2, "ticker"); s.State != podsvc.StateStopped {
		t.Fatalf("after stop: %+v", s)
	}
	if out, code := sh("0", "kill -0 "+strconv.Itoa(restarted.PID)+" 2>/dev/null && tr '\\0' ' ' < /proc/"+strconv.Itoa(restarted.PID)+"/cmdline"); code == 0 && strings.Contains(out, "ratchet-svc") {
		t.Fatalf("ticker still alive after stop: %s", out)
	}
	time.Sleep(2500 * time.Millisecond)
	sv2.tick(ctx, pod, ctr)
	if s := state(sv2, "ticker"); s.State != podsvc.StateStopped {
		t.Fatalf("stop undone: %+v", s)
	}

	// Reload with a changed file: ticker removed, argv unchanged.
	argvPID := state(sv2, "argv").PID
	file2 := strings.Replace(file, "[[service]]\nname = \"ticker\"\ncommand = \"echo hello-from-ticker; while true; do sleep 0.2; done\"\n", "", 1)
	if file2 == file {
		t.Fatal("test bug: ticker block not removed")
	}
	if out, code := sh(sandboxUserSpec, "cat > /workspace/etc/services.toml <<'EOF'\n"+file2+"EOF"); code != 0 {
		t.Fatalf("write file: %s", out)
	}
	st, err := sv2.Reload(ctx, pod)
	if err != nil {
		t.Fatalf("reload: %v (%+v)", err, st)
	}
	for _, s := range st.Services {
		if s.Name == "ticker" {
			t.Fatal("ticker still declared")
		}
	}
	if s := state(sv2, "argv"); s.PID != argvPID || s.State != podsvc.StateRunning {
		t.Fatalf("unchanged argv service was touched: %+v (pid was %d)", s, argvPID)
	}

	// A bad file: reload refuses it and leaves argv running.
	if out, code := sh(sandboxUserSpec, `printf '[[service]]\nname = "BAD"\ncommand = "x"\n' >> /workspace/etc/services.toml`); code != 0 {
		t.Fatalf("edit: %s", out)
	}
	if _, err := sv2.Reload(ctx, pod); err == nil {
		t.Fatal("bad file accepted")
	}
	if s := state2(t, sv2, ctx, pod, "argv"); s.State != podsvc.StateRunning || s.PID != argvPID {
		t.Fatalf("argv after a bad reload: %+v", s)
	}
}

func state2(t *testing.T, sv *serviceSupervisor, ctx context.Context, pod model.Pod, name string) podsvc.ServiceStatus {
	t.Helper()
	st, err := sv.Status(ctx, pod)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range st.Services {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no service %s", name)
	return podsvc.ServiceStatus{}
}

// TestServicesRealHostileFiles puts FIFOs and symlinks where the scripts read
// and write (services.toml, the log, .log.1, an exit file) in one Pod and
// shows every exec still returns quickly, nothing is left running, and a
// second Pod's supervision keeps its cadence meanwhile.
//
// "Quickly" is judged by what a blocked helper would do, not by wall-clock
// time, which on a loaded host is mostly the runtime's exec latency (seconds
// per `podman exec`): a helper stuck on a FIFO is KILLed by its in-container
// timeout (code 137) or abandoned by its context (an error), and an exec
// that refuses a hostile file exits with its refusal code. So every exec in A
// must end without 137 or an error, the refusals must be the ones that never
// open the file, a request must spend its time in execs (not waiting on
// something A holds), and B must never wait longer than its poll interval
// between its own execs.
func TestServicesRealHostileFiles(t *testing.T) {
	rt, ctrA, _ := newSvcBox(t)
	_, ctrB, _ := newSvcBox(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sh := func(ctr, user, script string) (string, int) {
		out, err := exec.Command(rt, "exec", "-u", user, ctr, "bash", "-c", script).CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
		return string(out), 0
	}
	write := func(ctr, body string) {
		if out, code := sh(ctr, sandboxUserSpec, "cat > /workspace/etc/services.toml <<'EOF'\n"+body+"EOF"); code != 0 {
			t.Fatalf("write file: %s", out)
		}
	}
	// A writes past the log cap at once when told to (after the traps are
	// set), then idles; B just ticks.
	write(ctrA, `
[[service]]
name = "chatty"
command = "while [ ! -e /workspace/burst ]; do sleep 0.1; done; head -c 1500000 /dev/zero | tr '\\0' x; echo; exec sleep 1000"
`)
	write(ctrB, `
[[service]]
name = "ticker"
command = "while true; do sleep 0.2; done"
`)

	// Record every exec: container, when it ran, how it ended, and its
	// script's first line. One still running has a zero end.
	type execRec struct {
		cid        string
		start, end time.Time
		code       int
		err        error
		script     string
	}
	var mu sync.Mutex
	var recs []*execRec
	base := cliExec(rt)
	counted := func(ctx context.Context, cid string, cfg ExecConfig) (string, string, int, error) {
		sc := cfg.Cmd[len(cfg.Cmd)-1]
		if i := strings.IndexByte(sc, '\n'); i >= 0 {
			sc = sc[:i]
		}
		r := &execRec{cid: cid, start: time.Now(), script: sc}
		mu.Lock()
		recs = append(recs, r)
		mu.Unlock()
		so, se, code, err := base(ctx, cid, cfg)
		mu.Lock()
		r.end, r.code, r.err = time.Now(), code, err
		mu.Unlock()
		return so, se, code, err
	}
	// execsOf returns copies of cid's execs overlapping [from, to], the
	// running ones ending at to.
	execsOf := func(cid string, from, to time.Time) []execRec {
		mu.Lock()
		defer mu.Unlock()
		var out []execRec
		for _, r := range recs {
			c := *r
			if c.end.IsZero() {
				c.end = to
			}
			if c.cid == cid && c.end.After(from) && c.start.Before(to) {
				out = append(out, c)
			}
		}
		return out
	}
	// idle returns the longest stretch of [from, to] in which cid ran no
	// exec, and the time covered by its execs.
	idle := func(cid string, from, to time.Time) (longest, covered time.Duration) {
		rs := execsOf(cid, from, to)
		sort.Slice(rs, func(i, j int) bool { return rs[i].start.Before(rs[j].start) })
		at := from
		for _, r := range rs {
			s, e := r.start, r.end
			if s.Before(at) {
				s = at
			}
			if e.After(to) {
				e = to
			}
			if s.After(at) {
				longest = max(longest, s.Sub(at))
			}
			if e.After(at) {
				covered += e.Sub(s)
				at = e
			}
		}
		longest = max(longest, to.Sub(at))
		return longest, covered
	}
	// A request runs its own exec(s), after waiting at most for the Pod's
	// in-flight ones; anything beyond A's exec time is a stall.
	const stallSlack = time.Second
	assertNoStall := func(what string, start, end time.Time) {
		t.Helper()
		_, covered := idle(ctrA, start, end)
		if d := end.Sub(start); d-covered > stallSlack {
			t.Fatalf("%s took %v, of which only %v in A's execs", what, d, covered)
		}
	}
	sv := newServiceSupervisor(execSvcRuntime{exec: counted})
	podA := model.Pod{ID: "hostile", Slug: "hostile"}
	podB := model.Pod{ID: "calm", Slug: "calm"}
	sv.running = func(_ context.Context, p model.Pod) (string, error) {
		if p.ID == podA.ID {
			return ctrA, nil
		}
		return ctrB, nil
	}
	sv.ensure = sv.running
	sv.locked = func(model.Pod) bool { return false }
	sv.noteBoot(podA, ctrA)
	sv.noteBoot(podB, ctrB)
	// The supervision loop: both Pods every 250ms, as servicesPass does.
	done := make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(250 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				sv.tickAsync(ctx, podA, ctrA)
				sv.tickAsync(ctx, podB, ctrB)
			}
		}
	}()
	defer func() { cancel(); <-done }()
	status := func(p model.Pod, name string) podsvc.ServiceStatus {
		st, err := sv.Status(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range st.Services {
			if s.Name == name {
				return s
			}
		}
		return podsvc.ServiceStatus{}
	}
	waitRunning := func(p model.Pod, name string) {
		deadline := time.Now().Add(30 * time.Second)
		for status(p, name).State != podsvc.StateRunning {
			if time.Now().After(deadline) {
				t.Fatalf("%s never running: %+v", name, status(p, name))
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitRunning(podA, "chatty")
	waitRunning(podB, "ticker")

	// Traps in A: FIFOs at .log.1, an exit file and (later) the services file
	// and the live log; a symlink exit file to a FIFO.
	if out, code := sh(ctrA, sandboxUserSpec, `set -e
l=/workspace/var/log/services
mkfifo $l/chatty.log.1 /tmp/ratchet-services/chatty.exit /tmp/fifo
ln -s /tmp/fifo /tmp/ratchet-services/ghost.exit
touch /workspace/burst`); code != 0 {
		t.Fatalf("traps: %s", out)
	}
	t0 := time.Now()

	// The oversized log is rotated past the FIFO: .log.1 becomes a regular
	// copy and the log is truncated.
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, _ := sh(ctrA, sandboxUserSpec, `l=/workspace/var/log/services; stat -c '%F %s' $l/chatty.log.1 $l/chatty.log`)
		if strings.HasPrefix(out, "regular file") {
			lines := strings.Split(strings.TrimSpace(out), "\n")
			f := strings.Fields(lines[len(lines)-1])
			if n, _ := strconv.Atoi(f[len(f)-1]); len(lines) != 2 || n > svcLogCapBytes {
				t.Fatalf("log not truncated: %s", out)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log never rotated: %s", out)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if s := status(podA, "chatty"); s.State != podsvc.StateRunning {
		t.Fatalf("chatty after rotation: %+v", s)
	}

	// The live log replaced by a FIFO: logs and polls still return.
	if out, code := sh(ctrA, sandboxUserSpec, `l=/workspace/var/log/services/chatty.log; rm -f $l && mkfifo $l`); code != 0 {
		t.Fatalf("fifo log: %s", out)
	}
	// The tail refuses it before opening it (code 3, an empty log); one
	// that blocked would be KILLed (137) and fail.
	start := time.Now()
	if out, err := sv.Logs(ctx, podA, "chatty", 10); err != nil || out != "" {
		t.Fatalf("logs on a FIFO: %q, %v", out, err)
	}
	end := time.Now()
	if rs := execsOf(ctrA, start, end); !slices.ContainsFunc(rs, func(r execRec) bool {
		return strings.HasPrefix(r.script, "case \"$RATCHET_SVC_NAME\"") && r.code == 3 && r.err == nil
	}) {
		t.Fatalf("logs on a FIFO: no refusing tail among %+v", rs)
	}
	assertNoStall("logs on a FIFO", start, end)

	// The services file replaced by a FIFO, then by a symlink to one: reload
	// refuses it quickly and changes nothing.
	for _, trap := range []string{
		`f=/workspace/etc/services.toml; rm -f $f && mkfifo $f`,
		`f=/workspace/etc/services.toml; rm -f $f && ln -s /tmp/fifo $f`,
		`f=/workspace/etc/services.toml; rm -f $f && ln -s /dev/zero $f`,
	} {
		if out, code := sh(ctrA, sandboxUserSpec, trap); code != 0 {
			t.Fatalf("trap %q: %s", trap, out)
		}
		// "not a regular file" is the refusal before the read; a read that
		// blocked would be KILLed and report "timed out".
		start := time.Now()
		_, err := sv.Reload(ctx, podA)
		end := time.Now()
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("reload with %q: %v", trap, err)
		}
		assertNoStall(fmt.Sprintf("reload with %q", trap), start, end)
	}
	if s := status(podA, "chatty"); s.State != podsvc.StateRunning {
		t.Fatalf("chatty after bad reloads: %+v", s)
	}
	time.Sleep(3 * time.Second)

	// B kept its cadence through all of it: never longer than a poll
	// interval (plus a supervision tick and slack) without an exec of its
	// own, however long each exec took on this host.
	t1 := time.Now()
	gap, _ := idle(ctrB, t0, t1)
	bn := len(execsOf(ctrB, t0, t1))
	if limit := svcPollEvery + 250*time.Millisecond + stallSlack; gap > limit {
		t.Fatalf("B went %v without an exec (%d execs in %v), want at most %v", gap, bn, t1.Sub(t0), limit)
	}
	// No exec in A blocked: none was KILLed by its timeout or abandoned.
	var worst time.Duration
	for _, r := range execsOf(ctrA, time.Time{}, t1) {
		if r.end.Equal(t1) {
			continue // still running
		}
		if r.code == 137 || r.err != nil {
			t.Fatalf("an exec in A blocked (%v, code %d, err %v): %q", r.end.Sub(r.start), r.code, r.err, r.script)
		}
		worst = max(worst, r.end.Sub(r.start))
	}
	t.Logf("B: %d polls in %v, longest wait %v; slowest exec in A: %v", bn, t1.Sub(t0).Round(time.Millisecond), gap.Round(time.Millisecond), worst.Round(time.Millisecond))

	// A helper that does block is killed in the container by its timeout
	// (137), before its context would abandon it (an error).
	start = time.Now()
	_, _, code, err := execSvcRuntime{exec: base}.run(ctx, ctrA, time.Second, nil, "cat /tmp/fifo")
	if err != nil || code != 137 {
		t.Fatalf("blocked helper: code %d err %v after %v", code, err, time.Since(start))
	}

	// Nothing of ours is left running in A: only the init, the box's sleep
	// and chatty's wrapper, log sink and sleep.
	assertNoLeftovers(t, rt, ctrA)
}

// assertNoLeftovers fails if the container runs anything but its init and
// sleep, service wrappers (and their log sinks) and the services' sleeps.
func assertNoLeftovers(t *testing.T, rt, ctr string) {
	t.Helper()
	out, err := exec.Command(rt, "exec", "-u", "0", ctr, "bash", "-c", `for p in /proc/[0-9]*; do
  [ "${p#/proc/}" = "$$" ] && continue
  a=(); mapfile -d '' -t a < "$p/cmdline" 2>/dev/null || continue
  [ "${#a[@]}" -gt 0 ] || continue
  c="${a[*]}"
  printf '%s\t%s\n' "${p#/proc/}" "${c//$'\n'/ }"
done`).CombinedOutput()
	if err != nil {
		t.Fatalf("list processes: %v: %s", err, out)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		_, cmd, _ := strings.Cut(line, "\t")
		switch {
		case strings.HasPrefix(cmd, "/run/podman-init"), strings.HasPrefix(cmd, "/dev/init"), strings.HasPrefix(cmd, "/sbin/docker-init"),
			strings.Contains(cmd, "catatonit"), strings.Contains(cmd, "tini"),
			cmd == "sleep infinity", cmd == "sleep 1000",
			strings.HasPrefix(cmd, `bash -c eval "$RATCHET_SVC_WRAPPER" ratchet-svc:`),
			strings.HasPrefix(cmd, "split -b 1048576 --filter="), strings.HasPrefix(cmd, "sh -c if [ -L \"$SVC_LOG\""), strings.HasPrefix(cmd, "/bin/sh -c if [ -L \"$SVC_LOG\""),
			strings.HasPrefix(cmd, "dd of=/workspace/var/log/services/"):
		default:
			t.Fatalf("left running: %q\n%s", cmd, out)
		}
	}
}

// TestServicesRealForgeryAndRaces runs the identity and race cases in a real
// container: forged wrapper processes (exact and near-miss command lines, and
// more than any line cap), stop with a wrong identity, a fast log writer, and
// files flipped between regular files and FIFOs while they are read.
func TestServicesRealForgeryAndRaces(t *testing.T) {
	rt, ctr, _ := newSvcBox(t)
	ctx := context.Background()
	sh := func(user, script string) (string, int) {
		out, err := exec.Command(rt, "exec", "-u", user, ctr, "bash", "-c", script).CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
		return string(out), 0
	}
	file := `
[[service]]
name = "ticker"
command = "while true; do sleep 0.2; done"
restart = "always"

[[service]]
name = "flood"
command = "head -c 5000000 /dev/zero | tr '\\0' x; exec sleep 1000"
restart = "no"
`
	if out, code := sh(sandboxUserSpec, "cat > /workspace/etc/services.toml <<'EOF'\n"+file+"EOF"); code != 0 {
		t.Fatalf("write file: %s", out)
	}
	var xl execLog
	runtime := execSvcRuntime{exec: xl.wrap(cliExec(rt))}
	pod := model.Pod{ID: "forge", Slug: "forge"}
	newSV := func() *serviceSupervisor {
		sv := newServiceSupervisor(runtime)
		sv.running = func(context.Context, model.Pod) (string, error) { return ctr, nil }
		sv.ensure = sv.running
		sv.locked = func(model.Pod) bool { return false }
		return sv
	}
	sv := newSV()
	sv.noteBoot(pod, ctr)
	sv.tick(ctx, pod, ctr)
	get := func(sv *serviceSupervisor, name string) (podsvc.ServiceStatus, *svcState) {
		st, err := sv.Status(ctx, pod)
		if err != nil {
			t.Fatal(err)
		}
		p := sv.get(pod)
		p.mu.Lock()
		raw := *p.svcs[name]
		p.mu.Unlock()
		for _, s := range st.Services {
			if s.Name == name {
				return s, &raw
			}
		}
		t.Fatalf("no service %s", name)
		return podsvc.ServiceStatus{}, nil
	}
	waitFor := func(sv *serviceSupervisor, name, desc string, ok func(podsvc.ServiceStatus) bool) podsvc.ServiceStatus {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			sv.tick(ctx, pod, ctr)
			s, _ := get(sv, name)
			if ok(s) {
				return s
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: never %s; last %+v", name, desc, s)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	waitFor(sv, "ticker", "running", func(s podsvc.ServiceStatus) bool { return s.State == podsvc.StateRunning })
	_, tk := get(sv, "ticker")
	forge := func(label, name, run string, extra string) {
		// A process with (nearly) the wrapper's command line, in its own session.
		script := fmt.Sprintf(`RATCHET_SVC_WRAPPER='sleep 1000' setsid bash -c 'eval "$RATCHET_SVC_WRAPPER"' %s %s %s %s </dev/null >/dev/null 2>&1 &`, label, name, run, extra)
		if out, code := sh(sandboxUserSpec, script); code != 0 {
			t.Fatalf("forge: %s", out)
		}
	}

	// More forged copies of the ticker's exact run than any line cap: the
	// tracked run is checked by pid and start time, so nothing changes.
	if out, code := sh(sandboxUserSpec, fmt.Sprintf(`for i in $(seq 300); do RATCHET_SVC_WRAPPER='sleep 1000' setsid bash -c 'eval "$RATCHET_SVC_WRAPPER"' ratchet-svc:ticker ticker %s </dev/null >/dev/null 2>&1 & done`, tk.run)); code != 0 {
		t.Fatalf("flood: %s", out)
	}
	time.Sleep(time.Second)
	for i := 0; i < 5; i++ {
		sv.tick(ctx, pod, ctr)
		time.Sleep(500 * time.Millisecond)
	}
	if s, raw := get(sv, "ticker"); s.State != podsvc.StateRunning || raw.pid != tk.pid || s.Restarts != 0 {
		t.Fatalf("ticker after a flood of forgeries: %+v (pid was %d)", s, tk.pid)
	}
	// Remove the forged copies (all but the real wrapper), by pid.
	if out, code := sh("0", fmt.Sprintf(`for p in /proc/[0-9]*; do q=${p#/proc/}; [ "$q" = %d ] && continue; a=(); mapfile -d '' -t a < $p/cmdline 2>/dev/null || continue; [ "${a[3]-}" = ratchet-svc:ticker ] && kill -KILL -- "-$q"; done; true`, tk.pid)); code != 0 {
		t.Fatalf("cleanup: %s", out)
	}

	// Stop with a wrong start time or run id leaves the run alone.
	alive := func(pid int) bool {
		_, code := sh("0", fmt.Sprintf("kill -0 %d", pid))
		return code == 0
	}
	for _, wrong := range []svcObs{
		{name: "ticker", run: tk.run, pid: tk.pid, start: tk.start + 1},
		{name: "ticker", run: "ffff", pid: tk.pid, start: tk.start},
		{name: "other", run: tk.run, pid: tk.pid, start: tk.start},
	} {
		if err := runtime.stop(ctx, ctr, wrong); err != nil {
			t.Fatal(err)
		}
		if err := runtime.reap(ctx, ctr, wrong); err != nil {
			t.Fatal(err)
		}
		if !alive(tk.pid) {
			t.Fatalf("stop/reap with %+v killed the real run", wrong)
		}
	}

	// An exact forgery started after the real wrapper dies is not the run:
	// the supervisor sees the run gone and restarts it.
	if out, code := sh("0", fmt.Sprintf("kill -KILL -- -%d", tk.pid)); code != 0 {
		t.Fatalf("kill: %s", out)
	}
	forge("ratchet-svc:ticker", "ticker", tk.run, "")
	re := waitFor(sv, "ticker", "restarted", func(s podsvc.ServiceStatus) bool {
		return s.State == podsvc.StateRunning && s.Restarts == 1
	})
	_, tk2 := get(sv, "ticker")
	if tk2.run == tk.run {
		t.Fatalf("not relaunched: %+v", re)
	}

	// Adoption after a Ratchet restart: with the real ticker stopped, only
	// near-miss command lines are left, and none is adopted.
	if _, err := sv.Action(ctx, pod, "ticker", "stop"); err != nil {
		t.Fatal(err)
	}
	if out, code := sh("0", `for p in /proc/[0-9]*; do a=(); mapfile -d '' -t a < $p/cmdline 2>/dev/null || continue; [ "${a[3]-}" = ratchet-svc:ticker ] && kill -KILL -- "-${p#/proc/}"; done; true`); code != 0 {
		t.Fatalf("cleanup: %s", out)
	}
	forge("ratchet-svc:other", "ticker", tk2.run, "")       // wrong label
	forge("ratchet-svc:ticker", "ticker", tk2.run, "extra") // 7 arguments
	forge("ratchet-svc:ticker", "ticker", "XYZ", "")        // bad run id
	time.Sleep(500 * time.Millisecond)
	sv2 := newSV()
	sv2.tick(ctx, pod, ctr)
	if s, _ := get(sv2, "ticker"); s.State == podsvc.StateRunning {
		t.Fatalf("a near-miss forgery was adopted: %+v", s)
	}
	if out, code := sh("0", `for p in /proc/[0-9]*; do a=(); mapfile -d '' -t a < $p/cmdline 2>/dev/null || continue; case "${a[3]-}" in ratchet-svc:*) [ "${a[4]-}" = ticker ] && kill -KILL -- "-${p#/proc/}";; esac; done; true`); code != 0 {
		t.Fatalf("cleanup: %s", out)
	}

	// A fast writer: the sink keeps the log and .log.1 under twice the cap.
	waitFor(sv, "flood", "running", func(s podsvc.ServiceStatus) bool { return s.State == podsvc.StateRunning })
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, _ := sh(sandboxUserSpec, `l=/workspace/var/log/services; cat /proc/[0-9]*/cmdline 2>/dev/null | tr '\0' ' ' | grep -c '[h]ead -c 5000000' ; stat -c %s $l/flood.log $l/flood.log.1`)
		f := strings.Fields(out)
		if len(f) == 3 && f[0] == "0" {
			a, _ := strconv.Atoi(f[1])
			b, _ := strconv.Atoi(f[2])
			if a+b > 2*svcLogCapBytes+4096 || b != svcLogCapBytes {
				t.Fatalf("log %d + log.1 %d bytes after 5 MB of output", a, b)
			}
			t.Logf("after 5 MB of output: log %d, log.1 %d bytes", a, b)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("flood never finished: %q", out)
		}
		time.Sleep(300 * time.Millisecond)
	}

	// The services file and a log flipped between a regular file and a FIFO
	// while they are read: every read returns at once, whichever it meets.
	// Its time is one exec's, so it is judged by how it ended: a read that
	// blocked would be KILLed by its timeout (137: "timed out" from
	// readConfig, an error from tail) or abandoned by its context.
	flip := `f=$1; while :; do rm -f "$f"; mkfifo "$f"; sleep 0.01; rm -f "$f"; echo x > "$f"; sleep 0.01; done`
	for _, f := range []string{"/workspace/etc/services.toml", "/workspace/var/log/services/flood.log"} {
		cmd := exec.Command(rt, "exec", "-u", sandboxUserSpec, ctr, "bash", "-c", flip, "flip", f)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	}
	fctx := withReqTag(ctx, "flip")
	readErrs := map[string]int{}
	for i := 0; i < 20; i++ {
		// nil (read, or absent), refused before the read, refused after it,
		// or the read itself failed (the file gone between check and open:
		// dd's own message comes first).
		if _, _, err := runtime.readConfig(fctx, ctr); err != nil {
			msg := err.Error()
			switch {
			case msg == "not a regular file", msg == "changed while it was read", msg == "read failed",
				strings.HasPrefix(msg, "dd: failed to open "):
				readErrs[msg]++
			default:
				t.Fatalf("readConfig while flipping: %v", err)
			}
		}
		if _, err := runtime.tail(fctx, ctr, "flood", 10); err != nil {
			t.Fatalf("tail while flipping: %v", err)
		}
	}
	var worst time.Duration
	rs := xl.execs(time.Time{}, time.Now(), withTag("flip"))
	if len(rs) != 40 {
		t.Fatalf("%d execs while flipping, want 40", len(rs))
	}
	for _, r := range rs {
		ok := r.err == nil && (r.code == 0 || r.code == 3 ||
			(strings.HasPrefix(r.script, "f=/workspace/etc/services.toml") && (r.code == 4 || r.code == 5)))
		if !ok {
			t.Fatalf("a read blocked or failed while its file flipped (%v, code %d, err %v): %q", r.end.Sub(r.start), r.code, r.err, r.script)
		}
		worst = max(worst, r.end.Sub(r.start))
	}
	t.Logf("slowest read while flipping: %v; readConfig refusals: %v", worst, readErrs)
	// Stop the flippers (their exec sessions) before the leftover check.
	if out, code := sh("0", `for p in /proc/[0-9]*; do a=(); mapfile -d '' -t a < $p/cmdline 2>/dev/null || continue; [ "${a[3]-}" = flip ] && kill -KILL "${p#/proc/}"; done; true`); code != 0 {
		t.Fatalf("stop flippers: %s", out)
	}
	if _, err := sv.Action(ctx, pod, "flood", "stop"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	assertNoLeftovers(t, rt, ctr)
}
