package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// A real-container run of the services supervisor: the very scripts the
// exec runtime sends, in a throwaway container (with an init, as user 1000,
// like a Pod), driven through `podman|docker exec` instead of the Docker API.
// Skipped under -short or without a working runtime. The HTTP part needs
// python3 in the image: set RATCHET_SVC_TEST_IMAGE (e.g. ratchet-sandbox:latest)
// or it is skipped on the tmux test image.

func newSvcBox(t *testing.T) (rt, ctr, image string) {
	t.Helper()
	tb := newTmuxBox(t) // skips without a runtime; prepares tmuxTestImage
	rt = tb.rt
	image = os.Getenv("RATCHET_SVC_TEST_IMAGE")
	if image == "" {
		image = tmuxTestImage
	}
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
	_, noPy := sh("1000", "command -v python3")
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
	if out, code := sh("1000", "cat > /workspace/etc/services.toml <<'EOF'\n"+file+"EOF"); code != 0 {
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
		argvOut, _ = sh("1000", "cat /workspace/argv.out 2>/dev/null")
		if argvOut != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if argvOut != "a b|$(touch /workspace/pwned)|$(touch /workspace/pwned2); x|" {
		t.Fatalf("argv.out = %q", argvOut)
	}
	if out, code := sh("1000", "ls /workspace/pwned /workspace/pwned2 2>&1"); code == 0 {
		t.Fatalf("a value was evaluated: %s", out)
	}
	// The service process sees none of the RATCHET_SVC_* control variables.
	envCheck := `for p in /proc/[0-9]*; do
  if [ "$(tr '\0' ' ' < $p/cmdline 2>/dev/null)" = "sleep 1000 " ]; then
    tr '\0' '\n' < $p/environ | grep -c '^RATCHET_SVC' ; exit 0
  fi
done
echo none`
	if out, _ := sh("1000", envCheck); strings.TrimSpace(out) != "0" {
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
			out, _ := sh("1000", get)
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
	if out, _ := sh("1000", "cat /tmp/ratchet-services/ticker.run"); !strings.Contains(out, strconv.Itoa(restarted.PID)) {
		t.Fatalf("run file %q", out)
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
	if out, code := sh("1000", "cat > /workspace/etc/services.toml <<'EOF'\n"+file2+"EOF"); code != 0 {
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
	if out, code := sh("1000", `printf '[[service]]\nname = "BAD"\ncommand = "x"\n' >> /workspace/etc/services.toml`); code != 0 {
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
