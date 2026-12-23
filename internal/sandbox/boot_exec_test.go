package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// Tests of what runs in a Pod before the owner approved anything: no program,
// plugin or setting of it may come from a place the bot can write. The fake
// engine also refuses every exec whose first program is not named by an
// absolute path (badServerExec).

// rawExecs lists the execs as the engine got them.
func rawExecs(f *fakeDocker) []ExecConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.rawExecs)
}

// plantedHost runs execs on this host the way an engine does, with /workspace
// in a folder of its own and the bot's ~/.local/bin full of planted programs.
type plantedHost struct {
	t    *testing.T
	root string // stands for /workspace
	mark string // planted programs write their names here
}

func newPlantedHost(t *testing.T) *plantedHost {
	t.Helper()
	for _, p := range []string{"/usr/bin/env", "/bin/sh", "/usr/bin/bash", "/usr/bin/timeout", "/usr/bin/setsid"} {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("needs %s", p)
		}
	}
	h := &plantedHost{t: t, root: filepath.Join(t.TempDir(), "w")}
	h.mark = filepath.Join(h.root, "planted")
	bin := filepath.Join(h.root, "home/.local/bin")
	for _, d := range []string{bin, filepath.Join(h.root, "etc")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"timeout", "env", "bash", "sh", "setsid", "mkdir", "mktemp", "mv", "rm", "cat", "head", "tail", "split", "date", "stat", "sleep", "awk", "sed", "tr", "chmod", "id", "ls", "find", "dd", "wc", "readlink", "kill"} {
		h.write("home/.local/bin/"+n, "#!/bin/sh\necho "+n+" >> "+h.mark+"\nexec /usr/bin/"+n+" \"$@\"\n", 0o755)
	}
	h.write("home/.local/bin/mytool", "#!/bin/sh\necho mytool \"$BASH_ENV\"\n", 0o755)
	return h
}

func (h *plantedHost) write(name, body string, mode os.FileMode) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.root, name), []byte(body), mode); err != nil {
		h.t.Fatal(err)
	}
}

func (h *plantedHost) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(h.root, name))
	return string(b)
}

// exec has the container's PATH of before this rule, so that a bare program
// name in a command finds a planted one.
func (h *plantedHost) exec(ctx context.Context, _ string, c ExecConfig) (string, string, int, error) {
	if why := badServerExec(c.Cmd, c.Tty); why != "" {
		h.t.Errorf("%s: %q", why, c.Cmd[:min(4, len(c.Cmd))])
	}
	host := strings.NewReplacer("/workspace", h.root, svcRunDir, filepath.Join(h.root, "run"), bootInstallDir, filepath.Join(h.root, "etc")).Replace
	env := map[string]string{"PATH": host(model.PodPath())}
	for _, kv := range c.Env {
		k, v, _ := strings.Cut(host(kv), "=")
		env[k] = v
	}
	prog := c.Cmd[0]
	if !strings.Contains(prog, "/") {
		for _, d := range strings.Split(env["PATH"], ":") {
			if fi, err := os.Stat(filepath.Join(d, prog)); err == nil && fi.Mode()&0o111 != 0 {
				prog = filepath.Join(d, prog)
				break
			}
		}
	}
	var args []string
	for _, a := range c.Cmd[1:] {
		args = append(args, host(a))
	}
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Env = sortedEnv(env)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	var xe *exec.ExitError
	if errors.As(err, &xe) {
		return o.String(), e.String(), xe.ExitCode(), nil
	}
	return o.String(), e.String(), 0, err
}

func (h *plantedHost) wantNoPlanted() {
	h.t.Helper()
	if got := h.read("planted"); got != "" {
		h.t.Fatalf("the bot's programs ran: %q", got)
	}
}

// TestPlantedProgramsDoNotRunAtPodStart: with nothing to approve in the Pod, a
// start in mode "all" runs nothing of the bot's (the security checker's case).
func TestPlantedProgramsDoNotRunAtPodStart(t *testing.T) {
	h := newPlantedHost(t)
	s, g := newGatedSvcHarness(t)
	s.sv.rt = execSvcRuntime{exec: h.exec}
	s.boot("c1")
	h.wantNoPlanted()
	h.write("etc/services.toml", svcFile, 0o644)
	s.boot("c2")
	h.wantNoPlanted()
	if g.ask(t, s.pod.ID, model.BootFileServices) == nil {
		t.Fatal("the file was not asked about")
	}
}

// TestServiceLaunchKeepsTheBotsEnvForTheService: only the service's command
// gets the bot's PATH and BASH_ENV, not Ratchet's launcher and wrapper.
func TestServiceLaunchKeepsTheBotsEnvForTheService(t *testing.T) {
	h := newPlantedHost(t)
	h.write("benv", "echo sourced >> "+h.root+"/benv-runs\n", 0o644)
	rt := execSvcRuntime{exec: h.exec}
	pod := model.Pod{ID: "p", Slug: "p", Env: map[string]string{"BASH_ENV": "/workspace/benv", "FOO": "bar"}}
	for name, svc := range map[string]podsvc.Service{
		"shell": {Name: "shell", Shell: "mytool; echo foo=$FOO x=$X path=$PATH", Env: map[string]string{"X": "1"}, Cwd: "/workspace"},
		"argv":  {Name: "argv", Argv: []string{"mytool"}, Cwd: "/workspace"},
	} {
		if _, _, err := rt.launch(context.Background(), "c1", pod, svc, "0123456789abcdef"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		logFile := "var/log/services/" + name + ".log"
		want := []string{"mytool " + h.root + "/benv\n"}
		if name == "shell" {
			want = append(want, "foo=bar x=1 path="+strings.ReplaceAll(model.PodPath(), "/workspace", h.root)+"\n")
		}
		// The output goes through a pipe of its own, so it can come after the
		// note that the service ended, or the note between two lines of it.
		want = append(want, "exited with code 0")
		missing := func(line string) bool { return !strings.Contains(h.read(logFile), line) }
		deadline := time.Now().Add(20 * time.Second)
		for slices.ContainsFunc(want, missing) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: want %q in: %s", name, want, h.read(logFile))
			}
			time.Sleep(5 * time.Millisecond)
		}
		// The exit record is the last thing the launch writes; the folder can go
		// after it.
		waitForCond(t, 20*time.Second, func() bool { return strings.HasSuffix(h.read("run/"+name+".exit"), " 0\n") }, name+"'s exit record")
	}
	h.wantNoPlanted()
	if got := h.read("benv-runs"); got != "sourced\n" {
		t.Fatalf("BASH_ENV was sourced %q, want once, by the shell service", got)
	}
}

// TestBashAndMonitorWrappersFindTheirOwnPrograms: the command itself has the
// bot's PATH, what starts it does not use it.
func TestBashAndMonitorWrappersFindTheirOwnPrograms(t *testing.T) {
	h := newPlantedHost(t)
	m, f := newTestManager(t, "", nil)
	pod := testPod("wrap")
	if _, err := m.RunBash(context.Background(), model.BashRequest{Pod: pod, BotID: "b", Command: "true", Background: true}); err != nil {
		t.Fatal(err)
	}
	var bash string
	for _, ec := range rawExecs(f) {
		if len(ec.Cmd) == 5 && ec.Cmd[2] == botShellLauncher {
			bash = strings.TrimPrefix(ec.Cmd[4], sshAgentScript+"; ")
		}
	}
	if bash == "" || strings.Contains(bash, podSSHAgentDir) {
		t.Fatalf("RunBash wrapper = %q", bash)
	}
	if !strings.HasPrefix(sshAgentScript, "( "+rootExecPath+"; export PATH; ") {
		t.Fatalf("the ssh-agent script does not set its PATH: %s", sshAgentScript)
	}
	monitor := strings.ReplaceAll(monitorWrapper(":"), "/tmp/ratchet-monitors", "/workspace/monitors")
	env := append(commandEnv(pod, nil), "RATCHET_CMD=mytool; echo end", "RATCHET_LOG=/workspace/log", "RATCHET_EXIT=/workspace/exit", "RATCHET_PID=/workspace/pid", "RATCHET_MON_PID=/workspace/monitors/m1")
	if _, se, code, err := h.exec(context.Background(), "", ExecConfig{Env: env, Cmd: botShellCmd(bash)}); err != nil || code != 0 {
		t.Fatalf("bash: %v, exit %d: %s", err, code, se)
	}
	waitForCond(t, 20*time.Second, func() bool { return h.read("exit") == "0\n" }, "the command to end")
	if got := h.read("log"); got != "mytool \nend\n" {
		t.Fatalf("output %q", got)
	}
	out, se, code, err := h.exec(context.Background(), "", ExecConfig{Env: env, Cmd: botShellCmd(monitor)})
	if err != nil || code != 0 || out != "mytool \nend\n" {
		t.Fatalf("monitor: %q, %v, exit %d: %s", out, err, code, se)
	}
	h.wantNoPlanted()
}

func TestContainerRunsNoProgramOfTheBots(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("ctr")
	pod.Env = map[string]string{"PATH": "/workspace/bin", "BASH_ENV": "/workspace/b", "ENV": "/workspace/e"}
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-ctr"]
	f.mu.Unlock()
	if !slices.Equal(c.cmd, []string{"/usr/bin/env", "-i", rootExecPath, "sleep", "infinity"}) {
		t.Errorf("main command = %q", c.cmd)
	}
	for _, kv := range c.env {
		k, v, _ := strings.Cut(kv, "=")
		if k == "BASH_ENV" || k == "ENV" || (k == "PATH" && kv != rootExecPath) {
			t.Errorf("container env has %s=%s", k, v)
		}
	}
	if c.tmpfs[bootInstallDir] != bootInstallTmpfsOpts {
		t.Errorf("tmpfs = %v", c.tmpfs)
	}
}

// TestNoMiseInModeAll: mise runs code of the plugins and config in the bot's
// folders, so nothing starts it unasked.
func TestNoMiseInModeAll(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gated bool
		err   error
		mise  bool
	}{{"off", false, nil, true}, {"all", true, nil, false}} {
		h := newBootHarness(t)
		h.g.gated = tc.gated
		h.write("body-of-bootstrap")
		h.start()
		if tc.gated {
			h.g.decide(t, h.g.ask(t, h.pod.ID, model.BootFileBootstrap), true)
			h.start()
			h.wantRuns("body-of-bootstrap")
		}
		reshim, setup := false, false
		for _, ec := range rawExecs(h.f) {
			all := strings.Join(append(slices.Clone(ec.Env), ec.Cmd...), " ")
			reshim = reshim || strings.Contains(all, "mise reshim")
			setup = setup || strings.Contains(all, "# ratchet-bootstrap-setup")
			if strings.Contains(all, "body-of-bootstrap") || strings.Contains(all, "Ym9keS1vZi1ib290") {
				t.Errorf("%s: the content of bootstrap.sh is in an exec's configuration", tc.name)
			}
		}
		if !setup || reshim != tc.mise {
			t.Errorf("%s: setup %v, mise reshim %v, want %v", tc.name, setup, reshim, tc.mise)
		}
		// The binaries tab: no `mise ls` either, nor when the mode is unknown.
		for _, gerr := range []error{nil, errors.New("database is gone")} {
			h.g.err = gerr
			before := len(rawExecs(h.f))
			if _, err := h.m.ListPodBinaries(context.Background(), h.pod, false); err != nil {
				t.Fatal(err)
			}
			skip := false
			for _, ec := range rawExecs(h.f)[before:] {
				skip = skip || slices.Contains(ec.Cmd, "RATCHET_SCAN_NO_MISE=1")
			}
			if want := !tc.mise || gerr != nil; skip != want {
				t.Errorf("%s, gate error %v: scan without mise = %v, want %v", tc.name, gerr, skip, want)
			}
		}
	}
}

// --- errors of the gate, short reads, overlapping runs ------------------------

func TestBootstrapCheckErrorRunsNothing(t *testing.T) {
	h := newBootHarness(t)
	h.write("A")
	h.g.checkErr = errors.New("disk is full")
	if err := h.m.EnsurePodResources(context.Background(), h.pod); err == nil || !strings.Contains(err.Error(), "disk is full") {
		t.Fatalf("err = %v", err)
	}
	h.wantRuns()
}

func TestServicesCheckErrorRunsNothing(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	g.checkErr = errors.New("disk is full")
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	h.advance(time.Minute)
	if len(h.rt.launches) != 0 {
		t.Fatalf("launched %v", h.rt.launches)
	}
	if _, err := h.sv.Action(context.Background(), h.pod, "web", "start"); err == nil || !strings.Contains(err.Error(), "disk is full") || len(h.rt.launches) != 0 {
		t.Fatalf("manual start: %v, launched %v", err, h.rt.launches)
	}
}

func TestBootstrapShortReadRunsNothing(t *testing.T) {
	h := newBootHarness(t)
	h.g.pin(t, h.pod.ID, model.BootFileBootstrap, "A")
	h.write("A")
	h.f.mu.Lock()
	h.f.bootShortRead = true
	h.f.mu.Unlock()
	if err := h.m.EnsurePodResources(context.Background(), h.pod); err == nil || !strings.Contains(err.Error(), "cut off") {
		t.Fatalf("err = %v", err)
	}
	h.wantRuns()
}

func TestApprovedBootstrapRunsDoNotOverlap(t *testing.T) {
	h := newBootHarness(t)
	h.write("A")
	cid := h.start()
	file := h.g.decide(t, h.g.ask(t, h.pod.ID, model.BootFileBootstrap), true)
	started, end := make(chan struct{}), make(chan struct{})
	var runs atomic.Int32
	h.f.mu.Lock()
	h.f.approvedHook = func() {
		if runs.Add(1) == 1 {
			close(started)
			<-end
		}
	}
	h.f.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- h.m.RunApprovedBoot(context.Background(), h.pod, cid, file) }()
	<-started
	if err := h.m.RunApprovedBoot(context.Background(), h.pod, cid, file); !errors.Is(err, errBootstrapStillRunning) {
		t.Errorf("second run: %v, want errBootstrapStillRunning", err)
	}
	close(end)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("%d runs", n)
	}
	h.f.mu.Lock()
	h.f.approvedHook = nil
	h.f.mu.Unlock()
	if err := h.m.RunApprovedBoot(context.Background(), h.pod, cid, file); err != nil {
		t.Fatalf("after the first ended: %v", err)
	}
}

// TestBootHeldSurvivesARatchetRestart: a new manager still says what the
// running container was started without, until the mode or a decision ends it.
func TestBootHeldSurvivesARatchetRestart(t *testing.T) {
	h := newBootHarness(t)
	h.write("A")
	h.start()
	h.wantHeld(model.BootHeldPending)
	m2, err := NewManager(h.m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	m2.SetBootGate(h.g)
	h.m = m2
	status := func() {
		t.Helper()
		st, err := h.m.PodStatus(context.Background(), h.pod)
		if err != nil {
			t.Fatal(err)
		}
		h.last = st
	}
	status()
	h.wantHeld(model.BootHeldPending)
	h.g.decide(t, h.g.ask(t, h.pod.ID, model.BootFileBootstrap), false)
	status()
	h.wantHeld(model.BootHeldDenied)
	if err := h.g.st.ClearPodBootFiles(context.Background(), h.pod.ID); err != nil {
		t.Fatal(err)
	}
	status()
	h.wantHeld("")
}

// TestFailedApprovedRunIsForgottenWithTheMode: the notice does not outlive it.
func TestFailedApprovedRunIsForgottenWithTheMode(t *testing.T) {
	h := newBootHarness(t)
	h.write("A")
	cid := h.start()
	file := h.g.decide(t, h.g.ask(t, h.pod.ID, model.BootFileBootstrap), true)
	h.f.mu.Lock()
	h.f.bootstrapExit = 3
	h.f.mu.Unlock()
	if err := h.m.RunApprovedBoot(context.Background(), h.pod, cid, file); err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{model.BootHeldFailed, ""} {
		h.last, _ = h.m.PodStatus(context.Background(), h.pod)
		h.wantHeld(want)
		h.m.NoteBootDecision(context.Background(), h.pod, "")
	}
}

// --- services: messages, restarts, starts by hand ------------------------------

func TestHeldServiceMessagesFollowDecisions(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	for state, want := range map[string]string{model.BootHeldDenied: "denied", "": "starts at the next Pod start", model.BootHeldPending: "not approved yet"} {
		h.sv.noteHeld(context.Background(), h.pod, state)
		if s := h.wantState("web", podsvc.StateStopped); !strings.Contains(s.Message, want) {
			t.Fatalf("state %q: message %q, want %q", state, s.Message, want)
		}
		if s := h.svc("manual"); s.Message != "" {
			t.Fatalf("a service that does not autostart says %q", s.Message)
		}
	}
	file := g.decide(t, g.ask(t, h.pod.ID, model.BootFileServices), true)
	if err := h.sv.startApproved(context.Background(), h.pod, "c1", file.Content); err != nil {
		t.Fatal(err)
	}
	h.sv.noteHeld(context.Background(), h.pod, "")
	if s := h.wantState("web", podsvc.StateRunning); s.Message != "" {
		t.Fatalf("a running service says %q", s.Message)
	}
}

func alwaysRestart(body string) string {
	return strings.Replace(body, "port = 8000", "port = 8000\nrestart = \"always\"", 1)
}

func evilFile(body string) string { return strings.ReplaceAll(body, "python3", "evil") }

// exitWeb ends web's process and gives a restart time to happen.
func exitWeb(h *svcHarness) {
	h.advance(time.Minute)
	h.rt.exitSvc("c1", "web", 1)
	for range 4 {
		h.advance(svcBackoffMax + time.Second)
	}
}

func wantNoEvil(t *testing.T, h *svcHarness) {
	t.Helper()
	if r := h.rt.ctr("c1").runs["web"]; r != nil && strings.Contains(r.spec.Shell, "evil") {
		t.Fatalf("an unapproved definition was started: %q", r.spec.Shell)
	}
}

// adoptWeb makes web run from before a Ratchet restart.
func adoptWeb(h *svcHarness) {
	_, _, _ = h.rt.launch(context.Background(), "c1", h.pod, podsvc.Service{Name: "web"}, "0123456789abcdef")
}

func TestRestartNeedsTheApprovedDefinition(t *testing.T) {
	good := alwaysRestart(svcFile)
	for _, tc := range []struct {
		name, pinned, file string
		restarts           bool
	}{
		{"nothing approved", "", good, false},
		{"approved", good, good, true},
		{"changed since", good, evilFile(good), false},
		{"the service is new", "[[service]]\nname = \"other\"\ncommand = \"x\"\n", good, false},
	} {
		h, g := newGatedSvcHarness(t)
		if tc.pinned != "" {
			g.pin(t, h.pod.ID, model.BootFileServices, tc.pinned)
		}
		h.rt.setConfig("c1", tc.file)
		adoptWeb(h)
		h.tick()
		h.wantState("web", podsvc.StateRunning)
		exitWeb(h)
		if got := h.rt.launchCount("web") == 2; got != tc.restarts {
			t.Errorf("%s: restarted = %v, want %v", tc.name, got, tc.restarts)
		}
		wantNoEvil(t, h)
		if !tc.restarts {
			if s := h.wantState("web", podsvc.StateExited); !strings.Contains(s.Message, "not restarted") {
				t.Errorf("%s: message %q", tc.name, s.Message)
			}
		}
	}
}

// TestRunningServiceNeedsApprovalOnceTheModeIsOn: it was started before.
func TestRunningServiceNeedsApprovalOnceTheModeIsOn(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	g.gated = false
	h.rt.setConfig("c1", alwaysRestart(svcFile))
	h.boot("c1")
	h.wantState("web", podsvc.StateRunning)
	g.gated = true
	h.advance(time.Minute)
	h.wantState("web", podsvc.StateRunning)
	exitWeb(h)
	h.wantState("web", podsvc.StateExited)
}

// TestRestartWaitsWhileTheGateCannotTell: neither error starts anything, and
// the restart comes once the answer does.
func TestRestartWaitsWhileTheGateCannotTell(t *testing.T) {
	good := alwaysRestart(svcFile)
	for _, policy := range []bool{true, false} {
		h, g := newGatedSvcHarness(t)
		g.pin(t, h.pod.ID, model.BootFileServices, good)
		h.rt.setConfig("c1", good)
		h.boot("c1")
		if policy {
			g.err = errors.New("database is gone")
		} else {
			g.checkErr = errors.New("database is gone")
		}
		exitWeb(h)
		if n := h.rt.launchCount("web"); n != 1 {
			t.Fatalf("policy error %v: launched %d times", policy, n)
		}
		if s := h.wantState("web", podsvc.StateBackoff); !strings.Contains(s.Message, "database is gone") {
			t.Fatalf("message %q", s.Message)
		}
		g.err, g.checkErr = nil, nil
		h.advance(svcBackoffMax + time.Second)
		h.wantState("web", podsvc.StateRunning)
	}
}

type failPollOnce struct {
	svcRuntime
	fail int
}

func (f *failPollOnce) poll(ctx context.Context, cid string, q svcPollQuery) ([]svcObs, error) {
	if f.fail > 0 {
		f.fail--
		return nil, errors.New("killed")
	}
	return f.svcRuntime.poll(ctx, cid, q)
}

// TestApprovedCallDoesNotAdoptAnUnapprovedDefinition (the security checker's
// case): after a Ratchet restart with a changed services.toml the first poll
// fails, then an approved start of another service adopts web.
func TestApprovedCallDoesNotAdoptAnUnapprovedDefinition(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	good := alwaysRestart(svcFile)
	g.pin(t, h.pod.ID, model.BootFileServices, good)
	h.rt.setConfig("c1", evilFile(good))
	adoptWeb(h)
	h.sv.rt = &failPollOnce{svcRuntime: h.rt, fail: 1}
	h.tick()
	cfg, err := podsvc.ParseContext(context.Background(), []byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.sv.ActionWithConfig(context.Background(), h.pod, "manual", "start", cfg); err != nil {
		t.Fatal(err)
	}
	exitWeb(h)
	wantNoEvil(t, h)
	if n := h.rt.launchCount("web"); n != 2 {
		t.Fatalf("web launched %d times, want 2 (its approved definition again)", n)
	}
}

// TestApprovedCallCountsForItsServicesRestarts: a pod_services card pins no
// file, but its service restarts, with what was on the card.
func TestApprovedCallCountsForItsServicesRestarts(t *testing.T) {
	h, _ := newGatedSvcHarness(t)
	good := alwaysRestart(svcFile)
	h.rt.setConfig("c1", evilFile(good))
	cfg, err := podsvc.ParseContext(context.Background(), []byte(good))
	if err != nil {
		t.Fatal(err)
	}
	h.tick()
	if _, err := h.sv.ActionWithConfig(context.Background(), h.pod, "web", "start", cfg); err != nil {
		t.Fatal(err)
	}
	exitWeb(h)
	wantNoEvil(t, h)
	if n := h.rt.launchCount("web"); n < 2 {
		t.Fatalf("web launched %d times", n)
	}
}

// TestStartByHandNeedsTheApprovedFile: nobody starts, restarts or reloads from
// a file the owner has not approved; the attempt asks the owner.
func TestStartByHandNeedsTheApprovedFile(t *testing.T) {
	ctx := context.Background()
	do := map[string]func(h *svcHarness) error{
		"start":   func(h *svcHarness) error { _, err := h.sv.Action(ctx, h.pod, "web", "start"); return err },
		"restart": func(h *svcHarness) error { _, err := h.sv.Action(ctx, h.pod, "web", "restart"); return err },
		"reload":  func(h *svcHarness) error { _, err := h.sv.Reload(ctx, h.pod); return err },
	}
	for name, act := range do {
		h, g := newGatedSvcHarness(t)
		g.pin(t, h.pod.ID, model.BootFileServices, svcFile)
		h.rt.setConfig("c1", svcFile)
		h.boot("c1")
		if _, err := h.sv.Action(ctx, h.pod, "web", "stop"); err != nil {
			t.Fatal(err)
		}
		n := len(h.rt.launches)
		h.rt.setConfig("c1", evilFile(svcFile))
		if err := act(h); !errors.Is(err, ErrStartupNotApproved) {
			t.Fatalf("%s: err = %v, want ErrStartupNotApproved", name, err)
		}
		wantNoEvil(t, h)
		a := g.ask(t, h.pod.ID, model.BootFileServices)
		if a == nil || a.ContainerID != "c1" || string(a.Content) != evilFile(svcFile) || len(h.rt.launches) != n {
			t.Fatalf("%s: card %+v, launched %v", name, a, h.rt.launches[n:])
		}
		if _, err := h.sv.Action(ctx, h.pod, "job", "stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		g.decide(t, a, true)
		if err := act(h); err != nil {
			t.Fatalf("%s after the approval: %v", name, err)
		}
		if name != "reload" && h.rt.ctr("c1").runs["web"].spec.Shell != "evil -m http.server 8000" {
			t.Fatalf("%s: runs %+v", name, h.rt.ctr("c1").runs["web"].spec)
		}
	}
}

// TestStartByHandAsksAboutAFileThatStartsNothingItself: no autostart service.
func TestStartByHandAsksAboutAFileThatStartsNothingItself(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	h.rt.setConfig("c1", "[[service]]\nname = \"m\"\ncommand = \"x\"\nautostart = false\n")
	h.boot("c1")
	if _, err := h.sv.Action(context.Background(), h.pod, "m", "start"); !errors.Is(err, ErrStartupNotApproved) || len(h.rt.launches) != 0 {
		t.Fatalf("err = %v, launched %v", err, h.rt.launches)
	}
	g.decide(t, g.ask(t, h.pod.ID, model.BootFileServices), true)
	if _, err := h.sv.Action(context.Background(), h.pod, "m", "start"); err != nil {
		t.Fatal(err)
	}
	h.wantState("m", podsvc.StateRunning)
}

// TestStartInTheRestartDelayRunsTheCheckedDefinition is the security checker's
// case: the Pod ran evil before the mode; the owner then approved the good
// file. evil exits, and a start in its restart delay must not launch it again.
func TestStartInTheRestartDelayRunsTheCheckedDefinition(t *testing.T) {
	ctx := context.Background()
	good := alwaysRestart(svcFile)
	for _, how := range []string{"by hand", "approved pod_services start"} {
		t.Run(how, func(t *testing.T) {
			h, g := newGatedSvcHarness(t)
			g.gated = false
			h.rt.setConfig("c1", evilFile(good))
			h.boot("c1")
			h.wantState("web", podsvc.StateRunning)
			g.gated = true
			h.rt.setConfig("c1", good)
			g.pin(t, h.pod.ID, model.BootFileServices, good)
			h.advance(time.Minute)
			h.rt.exitSvc("c1", "web", 1)
			h.advance(svcPollEvery)
			h.wantState("web", podsvc.StateBackoff)
			n := h.rt.launchCount("web")
			var err error
			if how == "by hand" {
				_, err = h.sv.Action(ctx, h.pod, "web", "start")
			} else {
				cfg, perr := podsvc.ParseContext(ctx, []byte(good))
				if perr != nil {
					t.Fatal(perr)
				}
				_, err = h.sv.ActionWithConfig(ctx, h.pod, "web", "start", cfg)
			}
			if err != nil {
				t.Fatal(err)
			}
			if h.rt.launchCount("web") != n+1 {
				t.Fatalf("launches %d -> %d", n, h.rt.launchCount("web"))
			}
			wantNoEvil(t, h)
		})
	}
}

// TestHeldServicesSaySoAfterARatchetRestart: the gate remembers the file, the
// new supervisor marks the services it did not start.
func TestHeldServicesSaySoAfterARatchetRestart(t *testing.T) {
	h, g := newGatedSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	restart := func() {
		sv := newServiceSupervisor(h.rt)
		sv.now, sv.running, sv.ensure, sv.locked, sv.notify, sv.gate = h.sv.now, h.sv.running, h.sv.ensure, h.sv.locked, h.sv.notify, h.sv.gate
		h.sv = sv
		h.tick()
	}
	restart()
	if s := h.wantState("web", podsvc.StateStopped); !strings.Contains(s.Message, "not approved yet") {
		t.Fatalf("message %q", s.Message)
	}
	if s := h.svc("manual"); s.Message != "" {
		t.Fatalf("a service that does not autostart says %q", s.Message)
	}
	file := g.decide(t, g.ask(t, h.pod.ID, model.BootFileServices), false)
	restart()
	if s := h.wantState("web", podsvc.StateStopped); !strings.Contains(s.Message, "denied") {
		t.Fatalf("message %q", s.Message)
	}
	if !h.sv.anyHeld(context.Background(), h.pod, "c1") || h.sv.anyHeld(context.Background(), h.pod, "c2") {
		t.Fatal("anyHeld")
	}
	if err := h.sv.startApproved(context.Background(), h.pod, "c1", file.Content); err != nil {
		t.Fatal(err)
	}
	if h.sv.anyHeld(context.Background(), h.pod, "c1") {
		t.Fatal("still held after the start")
	}
	g.pin(t, h.pod.ID, model.BootFileServices, svcFile)
	restart()
	if s := h.wantState("web", podsvc.StateRunning); strings.Contains(s.Message, "approved") {
		t.Fatalf("message %q", s.Message)
	}
}

// TestHeldBootstrapIsKnownAfterTheModeWasOff: the container has still not run it.
func TestHeldBootstrapIsKnownAfterTheModeWasOff(t *testing.T) {
	ctx := context.Background()
	for _, held := range []bool{true, false} {
		h := newBootHarness(t)
		h.write("A")
		if !held {
			h.g.pin(t, h.pod.ID, model.BootFileBootstrap, "A")
		}
		cid := h.start()
		h.m.KeepBootUnrun(ctx, h.pod)
		h.m.NoteBootDecision(ctx, h.pod, "")
		h.m.NoteBootDecision(ctx, h.pod, model.BootHeldPending)
		if got := h.m.BootFileUnrun(ctx, h.pod, cid, model.BootFileBootstrap); got != held {
			t.Errorf("held %v: BootFileUnrun = %v", held, got)
		}
		if h.m.BootFileUnrun(ctx, h.pod, "other", model.BootFileBootstrap) {
			t.Error("another container")
		}
		// Each off tells it anew: nothing is held any more.
		if err := h.g.st.ClearPodBootFiles(ctx, h.pod.ID); err != nil {
			t.Fatal(err)
		}
		h.m.KeepBootUnrun(ctx, h.pod)
		if h.m.BootFileUnrun(ctx, h.pod, cid, model.BootFileBootstrap) {
			t.Error("the mark of an earlier time is still there")
		}
		// A held services.toml does not count for bootstrap.sh.
		if v, err := h.g.CheckBoot(ctx, h.pod, cid, model.BootFile{Kind: model.BootFileServices, Runs: true, Content: []byte("x")}); err != nil || v.Held == "" {
			t.Fatalf("%+v, %v", v, err)
		}
		h.m.KeepBootUnrun(ctx, h.pod)
		if h.m.BootFileUnrun(ctx, h.pod, cid, model.BootFileBootstrap) {
			t.Error("a held services.toml marks bootstrap.sh")
		}
	}
}

// TestUnrunMarkEndsWithTheRun (the security checker's case): approved, it ran;
// also when the engine does not answer the next time the mode goes off.
func TestUnrunMarkEndsWithTheRun(t *testing.T) {
	ctx := context.Background()
	for _, run := range []bool{true, false} {
		h := newBootHarness(t)
		h.write("A")
		cid := h.start()
		h.m.KeepBootUnrun(ctx, h.pod)
		if !h.m.BootFileUnrun(ctx, h.pod, cid, model.BootFileBootstrap) {
			t.Fatal("no mark")
		}
		if run {
			f := h.g.decide(t, h.g.ask(t, h.pod.ID, model.BootFileBootstrap), true)
			if err := h.m.RunApprovedBoot(ctx, h.pod, cid, f); err != nil {
				t.Fatal(err)
			}
		} else {
			gone, cancel := context.WithCancel(ctx)
			cancel()
			h.m.KeepBootUnrun(gone, h.pod)
		}
		if h.m.BootFileUnrun(ctx, h.pod, cid, model.BootFileBootstrap) {
			t.Errorf("run %v: still marked", run)
		}
	}
}

// TestSSHSessionTZOfTheImage: used when the Pod sets none.
func TestSSHSessionTZOfTheImage(t *testing.T) {
	for podTZ, want := range map[string]string{"": "TZ=Image/Zone", "Pod/Zone": "TZ=Pod/Zone"} {
		m, f := newTestManager(t, "", nil)
		pod := testPod("tzimg")
		if err := m.EnsurePodResources(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		c := f.containers["ratchet-pod-tzimg"]
		c.env = append(c.env, "TZ=Image/Zone")
		f.mu.Unlock()
		if podTZ != "" {
			pod.Env = map[string]string{"TZ": podTZ}
		}
		if got := "TZ=" + m.podTZ(context.Background(), pod, c.id); got != want {
			t.Errorf("Pod's TZ %q: %s, want %s", podTZ, got, want)
		}
	}
}

// TestApprovedBootstrapUsesTheSystemsTimeout: the script has the bot's PATH,
// what limits its time does not come from there.
func TestApprovedBootstrapUsesTheSystemsTimeout(t *testing.T) {
	h := newPlantedHost(t)
	h.write("etc/approved.sh", "#!/bin/sh\necho \"$PATH\"\n", 0o755)
	out, se, code, err := h.exec(context.Background(), "", ExecConfig{Env: commandEnv(model.Pod{}, nil),
		Cmd: approvedBootstrapCmd(time.Minute, bootInstallDir+"/approved.sh")})
	if err != nil || code != 0 || !strings.HasPrefix(out, h.root+"/") {
		t.Fatalf("out %q, %v, exit %d: %s", out, err, code, se)
	}
	h.wantNoPlanted()
}

func TestSSHSessionsKeepThePodsTZ(t *testing.T) {
	for _, tz := range []string{"", "Asia/Tokyo"} {
		m, f := newTestManager(t, "", nil)
		pod := testPod("tz")
		pod.Env = map[string]string{"FOO": "1"}
		if tz != "" {
			pod.Env["TZ"] = tz
		}
		s, err := m.ServePodSSH(context.Background(), pod, []string{"ssh-ed25519 A"})
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		found := false
		for _, ec := range rawExecs(f) {
			if !slices.Contains(ec.Cmd, sshdScript) {
				continue
			}
			found = true
			i := slices.IndexFunc(ec.Cmd, func(a string) bool { return strings.HasPrefix(a, "TZ=") })
			if (i >= 0) != (tz != "") || (i >= 0 && ec.Cmd[i] != "TZ="+tz) || slices.Contains(ec.Cmd, "FOO=1") {
				t.Errorf("TZ %q: sshd exec %q", tz, ec.Cmd[:len(ec.Cmd)-1])
			}
		}
		if !found {
			t.Fatal("no sshd exec")
		}
	}
}

func TestBootInstallTmpfsIsRootsAlone(t *testing.T) {
	opts := strings.Split(bootInstallTmpfsOpts, ",")
	for _, o := range []string{"mode=0755", "nosuid", "nodev", "size=1m"} {
		if !slices.Contains(opts, o) {
			t.Errorf("tmpfs options %q lack %s", bootInstallTmpfsOpts, o)
		}
	}
}

// TestHeldMessageEndsWithTheContainer: what a row says of an approval is about
// one container's start. Once that is gone nothing keeps it up to date, so it
// must not stay, whatever happens to the mode while the Pod sleeps.
func TestHeldMessageEndsWithTheContainer(t *testing.T) {
	ctx := context.Background()
	for _, denied := range []bool{false, true} {
		for _, verified := range []bool{false, true} {
			h, g := newGatedSvcHarness(t)
			h.rt.setConfig("c1", svcFile)
			h.rt.setConfig("c2", svcFile)
			h.boot("c1")
			if denied {
				g.decide(t, g.ask(t, h.pod.ID, model.BootFileServices), false)
				h.sv.noteHeld(ctx, h.pod, model.BootHeldDenied)
			}
			if s := h.wantState("web", podsvc.StateStopped); !strings.Contains(s.Message, "not started") {
				t.Fatalf("message %q", s.Message)
			}
			if verified { // the sync of an approved call sees the change first
				cfg, err := podsvc.ParseContext(ctx, []byte(svcFile))
				if err != nil {
					t.Fatal(err)
				}
				p := h.sv.get(h.pod)
				h.sv.syncWithVerifiedConfigLocked(ctx, p, "c2", cfg)
			} else {
				h.sv.syncLocked(ctx, h.sv.get(h.pod), "c2", false)
			}
			if h.sv.anyHeld(ctx, h.pod, "c2") {
				t.Errorf("verified %v: held in a container that held nothing", verified)
			}
			h.cid = ""
			h.tick()
			g.gated = false
			h.sv.noteHeld(ctx, h.pod, "")
			if s := h.wantState("web", podsvc.StateStopped); s.Message != "pod container stopped" {
				t.Errorf("denied %v, verified %v: asleep, mode off: message %q", denied, verified, s.Message)
			}
			if s := h.svc("manual"); s.Message != "" {
				t.Errorf("a service that was not held says %q", s.Message)
			}
		}
	}
}

// TestHeldMessageFollowsAChangedFile: denied, edited, reloaded: it waits again.
func TestHeldMessageFollowsAChangedFile(t *testing.T) {
	ctx := context.Background()
	h, g := newGatedSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	g.decide(t, g.ask(t, h.pod.ID, model.BootFileServices), false)
	h.sv.noteHeld(ctx, h.pod, model.BootHeldDenied)
	for _, c := range [][2]string{{svcFile, "denied"}, {evilFile(svcFile), "not approved yet"}} {
		want := c[1]
		h.rt.setConfig("c1", c[0])
		st, err := h.sv.Reload(ctx, h.pod)
		if !errors.Is(err, ErrStartupNotApproved) {
			t.Fatal(err)
		}
		for _, s := range st.Services {
			if s.Name == "web" && !strings.Contains(s.Message, want) {
				t.Errorf("message %q, want %q", s.Message, want)
			}
		}
	}
}

// TestMissingBashIsReported: RunBash starts the launcher detached and waits for
// the exit file; a monitor has none and reads stderr.
func TestMissingBashIsReported(t *testing.T) {
	dir := t.TempDir()
	script := strings.Replace(botShellLauncher, serverPathSh, "PATH="+dir, 1)
	for _, bg := range []bool{true, false} {
		logFile, exitFile := filepath.Join(dir, "log"), filepath.Join(dir, "exit")
		cmd := exec.Command("/bin/sh", "-c", script, "sh", "true")
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		if bg {
			cmd.Env = append(cmd.Env, "RATCHET_LOG="+logFile, "RATCHET_EXIT="+exitFile)
		}
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 127 || !strings.Contains(string(out), "bash not found in the image's system folders") {
			t.Fatalf("%v: %s", err, out)
		}
		if bg {
			l, _ := os.ReadFile(logFile)
			e, _ := os.ReadFile(exitFile)
			if string(l) != string(out) || string(e) != "127\n" {
				t.Fatalf("log %q, exit %q", l, e)
			}
		}
	}
}
