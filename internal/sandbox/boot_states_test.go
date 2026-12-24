package sandbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// Every state of a service against everything that can start one: in mode "all"
// no definition is launched but the one that was checked.

// pinGate is a BootGate that approves one services.toml.
type pinGate struct {
	gated bool
	pin   string
}

func (g *pinGate) BootGated(context.Context, model.Pod) (bool, error) { return g.gated, nil }
func (g *pinGate) CheckBoot(_ context.Context, _ model.Pod, _ string, f model.BootFile) (model.BootVerdict, error) {
	if f.Runs && string(f.Content) != g.pin {
		return model.BootVerdict{Held: model.BootHeldPending}, nil
	}
	return model.BootVerdict{Run: f.Runs}, nil
}
func (g *pinGate) ApprovedBootContent(context.Context, model.Pod, string) ([]byte, error) {
	return []byte(g.pin), nil
}
func (g *pinGate) HeldBoot(context.Context, model.Pod, string) []model.BootHeld { return nil }

// launchLog records the commands with which web was launched, and in all those
// of web and api.
type launchLog struct {
	svcRuntime
	cmds, all []string
	during    func() // called in the next launch of web
}

func (l *launchLog) launch(ctx context.Context, cid string, pod model.Pod, s podsvc.Service, run string) (int, uint64, error) {
	if s.Name != "other" {
		l.all = append(l.all, s.Shell)
	}
	if s.Name == "web" {
		l.cmds = append(l.cmds, s.Shell)
		if f := l.during; f != nil {
			l.during = nil
			f()
		}
	}
	return l.svcRuntime.launch(ctx, cid, pod, s, run)
}

type stateCase struct {
	h   *svcHarness
	g   *pinGate
	log *launchLog
}

func serviceToml(name, cmd, restart string) string {
	return fmt.Sprintf("[[service]]\nname = %q\ncommand = %q\nrestart = %q\n", name, cmd, restart)
}

// twoFile declares a second service, api, that goes through the same as web.
func twoFile(cmd, restart string) string {
	return webFile(cmd, restart) + serviceToml("api", cmd, restart)
}

func webFile(cmd, restart string) string {
	return serviceToml("web", cmd, restart)
}

const otherFile = "[[service]]\nname = \"other\"\ncommand = \"x\"\n"

func newStateCase(t *testing.T) *stateCase {
	h := newSvcHarness(t)
	c := &stateCase{h: h, g: &pinGate{}, log: &launchLog{svcRuntime: h.rt}}
	h.sv.rt = c.log
	h.sv.gate = func() BootGate { return c.g }
	return c
}

func (c *stateCase) web() *svcState { return c.h.sv.get(c.h.pod).svcs["web"] }

// exit ends the processes of web and api in container cid, and tells whether
// web had one.
func (c *stateCase) exit(cid string) bool {
	if r := c.h.rt.ctr(cid).runs["api"]; r != nil && r.alive {
		c.h.rt.exitSvc(cid, "api", 1)
	}
	if r := c.h.rt.ctr(cid).runs["web"]; r == nil || !r.alive {
		return false
	}
	c.h.rt.exitSvc(cid, "web", 1)
	return true
}

func (c *stateCase) waitLong() {
	for range 4 {
		c.h.advance(svcBackoffMax + time.Second)
	}
}

// restartRatchet replaces the supervisor; the processes stay.
func (c *stateCase) restartRatchet() {
	old := c.h.sv
	c.h.sv = newServiceSupervisor(c.log)
	c.h.sv.now, c.h.sv.running, c.h.sv.ensure = old.now, old.running, old.ensure
	c.h.sv.locked, c.h.sv.notify, c.h.sv.gate = old.locked, old.notify, old.gate
}

// serviceStates bring web, with the command "old" that nobody approved, into
// each state. All but held do it before mode "all" is on.
var serviceStates = []struct {
	name    string
	process bool // web's old process is there
	enter   func(c *stateCase)
}{
	{"stopped", false, func(c *stateCase) {
		_, _ = c.h.sv.Action(context.Background(), c.h.pod, "web", "stop")
	}},
	{"held", false, nil},
	// Only seen under the Pod's lock, so set by hand.
	{podsvc.StateStarting, true, func(c *stateCase) { c.web().state = podsvc.StateStarting }},
	{podsvc.StateRunning, true, func(*stateCase) {}},
	{podsvc.StateBackoff, false, func(c *stateCase) {
		c.h.advance(time.Minute)
		c.exit("c1")
		c.h.advance(svcPollEvery)
	}},
	{podsvc.StateExited, false, func(c *stateCase) {
		c.h.advance(time.Minute)
		c.exit("c1")
		c.h.advance(svcPollEvery)
	}},
	{podsvc.StateFailed, false, func(c *stateCase) {
		for range svcMaxQuickFails {
			c.exit("c1")
			c.h.advance(svcPollEvery)
			for c.web().state == podsvc.StateBackoff {
				c.h.advance(time.Second)
			}
		}
	}},
	{"orphan", true, func(c *stateCase) {
		c.h.rt.setConfig("c1", otherFile)
		c.restartRatchet()
		c.h.tick()
	}},
}

func TestServiceStatesAndActionsLaunchOnlyWhatWasChecked(t *testing.T) {
	ctx := context.Background()
	hand := func(action string) func(*stateCase, podsvc.Config, string) error {
		return func(c *stateCase, _ podsvc.Config, _ string) error {
			_, err := c.h.sv.Action(ctx, c.h.pod, "web", action)
			return err
		}
	}
	card := func(action string) func(*stateCase, podsvc.Config, string) error {
		return func(c *stateCase, cfg podsvc.Config, _ string) error {
			_, err := c.h.sv.ActionWithConfig(ctx, c.h.pod, "web", action, cfg)
			return err
		}
	}
	always := func(string, bool) int { return 1 }
	never := func(string, bool) int { return 0 }
	ifIdle := func(_ string, process bool) int { return map[bool]int{false: 1}[process] }
	ifProcess := func(_ string, process bool) int { return map[bool]int{true: 1}[process] }
	notStarting := func(state string, _ bool) int { return map[bool]int{true: 1}[state != podsvc.StateStarting] }
	actions := []struct {
		name string
		// approval: the call itself comes with the owner's approval of the file.
		approval, one bool
		do            func(c *stateCase, cfg podsvc.Config, file string) error
		want          func(state string, process bool) int // launches when the file declares web
	}{
		{"start", false, true, hand("start"), ifIdle},
		{"stop", false, false, hand("stop"), never},
		{"restart", false, true, hand("restart"), notStarting},
		{"reload", false, false, func(c *stateCase, _ podsvc.Config, _ string) error {
			_, err := c.h.sv.Reload(ctx, c.h.pod)
			return err
		}, always},
		{"card start", true, true, card("start"), ifIdle},
		{"card restart", true, true, card("restart"), notStarting},
		{"card reload", true, false, func(c *stateCase, cfg podsvc.Config, _ string) error {
			_, err := c.h.sv.ReloadWithConfig(ctx, c.h.pod, cfg)
			return err
		}, always},
		{"file approved", true, false, func(c *stateCase, _ podsvc.Config, file string) error {
			return c.h.sv.startApproved(ctx, c.h.pod, "c1", []byte(file))
		}, always},
		{"exit and wait", false, false, func(c *stateCase, _ podsvc.Config, _ string) error {
			c.h.advance(time.Minute)
			c.exit("c1")
			c.waitLong()
			return nil
		}, never},
		{"Ratchet restart, exit", false, false, func(c *stateCase, _ podsvc.Config, _ string) error {
			c.restartRatchet()
			c.h.tick()
			c.h.advance(time.Minute)
			c.exit("c1")
			c.waitLong()
			return nil
		}, ifProcess},
		{"Pod start", false, false, func(c *stateCase, _ podsvc.Config, file string) error {
			c.h.rt.setConfig("c2", file)
			c.h.boot("c2")
			return nil
		}, always},
	}
	files := []struct {
		name, body         string
		approved, declares bool
	}{
		{"approved", twoFile("good", "always"), true, true},
		{"approved without web", otherFile, true, false},
		{"not approved", twoFile("unasked", "always"), false, true},
	}
	for _, f := range files {
		cfg, err := podsvc.ParseContext(ctx, []byte(f.body))
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range serviceStates {
			var row []string
			for _, a := range actions {
				if a.approval && !f.approved {
					continue
				}
				name := f.name + ", " + st.name + ", " + a.name
				c := newStateCase(t)
				restart := "always"
				if st.name == podsvc.StateExited {
					restart = "no"
				}
				c.h.rt.setConfig("c1", twoFile("old", restart))
				c.g.gated = st.name == "held"
				c.h.boot("c1")
				want := podsvc.StateStopped
				if st.enter != nil {
					st.enter(c)
					want = st.name
				}
				s := c.web()
				switch {
				case s == nil:
					t.Fatalf("%s: web is not there", name)
				case st.name == "orphan":
					if !s.orphan || s.state != podsvc.StateRunning {
						t.Fatalf("%s: state %q, orphan %v", name, s.state, s.orphan)
					}
				case s.state != want && st.name != "stopped", s.held != (st.name == "held"):
					t.Fatalf("%s: state %q, held %v", name, s.state, s.held)
				}
				c.g.gated = true
				if f.approved {
					c.g.pin = f.body
				} else {
					c.g.pin = twoFile("good", "always")
				}
				c.h.rt.setConfig("c1", f.body)
				c.log.cmds, c.log.all = nil, nil

				err := a.do(c, cfg, f.body)
				n := 0
				if f.approved && f.declares {
					n = a.want(st.name, st.process)
				}
				if len(c.log.cmds) != n {
					t.Errorf("%s: launched %q, want %d launches (%v)", name, c.log.cmds, n, err)
				}
				if a.one && f.approved && !f.declares && !errors.Is(err, ErrServiceNotFound) {
					t.Errorf("%s: %v, want ErrServiceNotFound", name, err)
				}
				if !f.approved && slices.Contains([]string{"start", "restart", "reload"}, a.name) && !errors.Is(err, ErrStartupNotApproved) {
					t.Errorf("%s: %v, want ErrStartupNotApproved", name, err)
				}
				row = append(row, fmt.Sprintf("%s=%d", a.name, len(c.log.cmds)))
				// And what the action left behind: its restart is checked too.
				c.h.advance(time.Minute)
				c.exit(c.h.cid)
				c.waitLong()
				for _, cmd := range c.log.all {
					if cmd != "good" || !f.approved || !f.declares {
						t.Errorf("%s: launched %q", name, cmd)
					}
				}
			}
			t.Logf("%-21s| %-8s| %s", f.name, st.name, strings.Join(row, ", "))
		}
	}
}

// modeOffAndOn changes the mode twice while something else has the services lock,
// or is about to take it.
func (c *stateCase) modeOffAndOn() {
	p := c.h.sv.get(c.h.pod)
	if p.mu.TryLock() {
		defer p.mu.Unlock()
	}
	for _, state := range []string{"", model.BootHeldPending} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		c.h.sv.noteHeld(ctx, c.h.pod, state)
		cancel()
	}
}

// TestAModeChangeDuringAnApprovedCallEndsItsApproval: the call goes on, but
// approves no restart.
func TestAModeChangeDuringAnApprovedCallEndsItsApproval(t *testing.T) {
	ctx := context.Background()
	file := webFile("good", "always")
	cfg, err := podsvc.ParseContext(ctx, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"start", "restart", "reload"} {
		for _, when := range []string{"never", "Pod start", "launch"} {
			c := newStateCase(t)
			c.g.gated = true
			c.h.rt.setConfig("c1", file)
			ensure := c.h.sv.ensure
			switch when {
			case "launch":
				c.log.during = c.modeOffAndOn
			case "Pod start":
				c.h.sv.ensure = func(ctx context.Context, pod model.Pod) (string, error) {
					c.modeOffAndOn()
					return ensure(ctx, pod)
				}
			}
			if action == "reload" {
				_, err = c.h.sv.ReloadWithConfig(ctx, c.h.pod, cfg)
			} else {
				_, err = c.h.sv.ActionWithConfig(ctx, c.h.pod, "web", action, cfg)
			}
			if err != nil {
				t.Fatal(err)
			}
			c.h.advance(time.Minute)
			c.exit("c1")
			c.waitLong()
			if want := map[string]int{"never": 2}[when]; len(c.log.cmds) != max(want, 1) {
				t.Errorf("%s, mode changed at %s: launched %q", action, when, c.log.cmds)
			}
		}
	}
}

// TestAnApprovalFromBeforeAModeChangeApprovesNoRestart: the owner clicked, the
// mode went off and on, and only then did the bot's queued call run.
func TestAnApprovalFromBeforeAModeChangeApprovesNoRestart(t *testing.T) {
	file := webFile("good", "always")
	cfg, err := podsvc.ParseContext(context.Background(), []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	for _, reload := range []bool{true, false} {
		for _, after := range []time.Duration{-time.Second, 0, time.Second} {
			c := newStateCase(t)
			c.g.gated = true
			c.h.rt.setConfig("c1", file)
			c.modeOffAndOn()
			ctx := podsvc.WithApprovalTime(context.Background(), c.h.now.Add(after))
			c.h.now = c.h.now.Add(2 * time.Second)
			if reload {
				_, err = c.h.sv.ReloadWithConfig(ctx, c.h.pod, cfg)
			} else {
				_, err = c.h.sv.ActionWithConfig(ctx, c.h.pod, "web", "start", cfg)
			}
			if err != nil {
				t.Fatal(err)
			}
			c.h.advance(time.Minute)
			c.exit("c1")
			c.waitLong()
			if want := map[bool]int{true: 2, false: 1}[after > 0]; len(c.log.cmds) != want {
				t.Errorf("reload %v, approved %v after the change: launched %q, want %d", reload, after, c.log.cmds, want)
			}
		}
	}
}

// TestAnApprovalFromBeforeARestartApprovesNoRestart: whether the mode went off and
// on since is not known after a restart of Ratchet, or with a new workspace.
func TestAnApprovalFromBeforeARestartApprovesNoRestart(t *testing.T) {
	file := webFile("good", "always")
	cfg, err := podsvc.ParseContext(context.Background(), []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	for what, forget := range map[string]func(c *stateCase){
		"restart":       (*stateCase).restartRatchet,
		"new workspace": func(c *stateCase) { c.h.sv.forget(c.h.pod) },
	} {
		for _, before := range []bool{true, false} {
			c := newStateCase(t)
			c.g.gated = true
			c.h.rt.setConfig("c1", file)
			c.h.now = time.Now()
			if what != "restart" {
				c.h.now = c.h.now.Add(time.Hour) // the supervisor is as old as the test
			}
			c.modeOffAndOn()
			at := c.h.now.Add(time.Minute)
			c.h.now = at.Add(time.Minute)
			if !before {
				at = c.h.now.Add(time.Minute)
			}
			if what == "restart" {
				// newServiceSupervisor looks at the real clock.
				at = time.Now().Add(map[bool]time.Duration{true: -time.Minute, false: time.Minute}[before])
			}
			forget(c)
			c.h.now = c.h.now.Add(2 * time.Minute)
			if _, err := c.h.sv.ActionWithConfig(podsvc.WithApprovalTime(context.Background(), at), c.h.pod, "web", "start", cfg); err != nil {
				t.Fatal(err)
			}
			c.h.advance(time.Minute)
			c.exit("c1")
			c.waitLong()
			if want := map[bool]int{true: 1, false: 2}[before]; len(c.log.cmds) != want {
				t.Errorf("%s, approved before it %v: launched %q, want %d", what, before, c.log.cmds, want)
			}
		}
	}
}

// TestAnApprovalWithTheClockSetBackApprovesNoRestart: across a restart, or while a
// workspace is made anew.
func TestAnApprovalWithTheClockSetBackApprovesNoRestart(t *testing.T) {
	c := newStateCase(t)
	start := time.Now() // of the supervisor, about
	counts := func(at time.Time) bool {
		return c.h.sv.approvalGen(podsvc.WithApprovalTime(context.Background(), at), c.h.pod) != -1
	}
	c.h.now = start.Add(time.Minute)
	if counts(start.Add(time.Hour)) {
		t.Error("an approval from before the clock was set back counts")
	}
	if !counts(c.h.now) {
		t.Error("one given just now does not")
	}
	c.h.now = start.Add(-24 * time.Hour)
	c.h.sv.forget(c.h.pod)
	c.h.now = start.Add(time.Minute)
	if counts(start.Add(-time.Hour)) {
		t.Error("an approval from before the start counts, once a Pod was forgotten while the clock was behind")
	}
}

// TestAnApprovalAcrossANewWorkspaceApprovesNoRestart: the call was let in, waits
// for the Pod, and meanwhile the mode changes and the workspace is made anew, any
// number of times and whatever the clock says: no modeGen comes twice.
func TestAnApprovalAcrossANewWorkspaceApprovesNoRestart(t *testing.T) {
	ctx := context.Background()
	for _, clock := range []time.Duration{-time.Hour, time.Hour} {
		c := newStateCase(t)
		c.h.now = time.Now().Add(clock)
		seen := map[int64]string{}
		look := func(what string) {
			gen := c.h.sv.approvalGen(ctx, c.h.pod)
			if was, ok := seen[gen]; ok {
				t.Errorf("clock %v: modeGen %d %s, and %s", clock, gen, was, what)
			}
			seen[gen] = what
		}
		for i := range 3 {
			look(fmt.Sprintf("in workspace %d", i))
			for _, state := range []string{"", model.BootHeldPending} {
				c.h.sv.noteHeld(ctx, c.h.pod, state)
				look(fmt.Sprintf("in workspace %d after mode %q", i, state))
			}
			c.h.sv.forget(c.h.pod)
		}
	}
}

// TestApprovingStartsWhatTheCardSays: an ended service only if it changed, and a
// changed one that does not start with the Pod is only stopped.
func TestApprovingStartsWhatTheCardSays(t *testing.T) {
	ctx := context.Background()
	for _, end := range []string{podsvc.StateExited, podsvc.StateFailed} {
		for _, changed := range []bool{false, true} {
			c := newStateCase(t)
			restart := map[string]string{podsvc.StateExited: "no", podsvc.StateFailed: "always"}[end]
			c.h.rt.setConfig("c1", webFile("old", restart))
			c.h.boot("c1")
			for i := 0; i < 200 && c.web().state != end; i++ {
				c.exit("c1")
				c.h.advance(svcPollEvery)
			}
			c.h.wantState("web", end)
			file := webFile(map[bool]string{false: "old", true: "good"}[changed], restart)
			c.g.gated, c.g.pin, c.log.cmds = true, file, nil
			if err := c.h.sv.startApproved(ctx, c.h.pod, "c1", []byte(file)); err != nil {
				t.Fatal(err)
			}
			if (len(c.log.cmds) == 1) != changed {
				t.Errorf("%s, changed %v: launched %q", end, changed, c.log.cmds)
			}
		}
	}
	c := newStateCase(t)
	c.h.rt.setConfig("c1", webFile("old", "always"))
	c.h.boot("c1")
	file := webFile("good", "always") + "autostart = false\n"
	c.g.gated, c.g.pin, c.log.cmds = true, file, nil
	if err := c.h.sv.startApproved(ctx, c.h.pod, "c1", []byte(file)); err != nil {
		t.Fatal(err)
	}
	c.h.wantState("web", podsvc.StateStopped)
	if len(c.log.cmds) != 0 || c.exit("c1") {
		t.Errorf("changed, does not start with the Pod: launched %q", c.log.cmds)
	}
}

// TestUndeclaredRunningServiceCanBeStopped: restart refuses and leaves it alone.
func TestUndeclaredRunningServiceCanBeStopped(t *testing.T) {
	ctx := context.Background()
	for _, approved := range []bool{true, false} {
		c := newStateCase(t)
		c.h.rt.setConfig("c1", webFile("old", "always"))
		c.h.boot("c1")
		c.g.gated, c.g.pin = true, "x"
		want := ErrStartupNotApproved
		if approved {
			c.g.pin, want = otherFile, ErrServiceNotFound
		}
		c.h.rt.setConfig("c1", otherFile)
		if _, err := c.h.sv.Action(ctx, c.h.pod, "web", "restart"); !errors.Is(err, want) {
			t.Fatalf("approved %v: %v", approved, err)
		}
		c.h.wantState("web", podsvc.StateRunning)
		if _, err := c.h.sv.Action(ctx, c.h.pod, "web", "stop"); err != nil {
			t.Fatal(err)
		}
		if c.exit("c1") {
			t.Fatal("the process is still there")
		}
	}
}

// TestApprovingAfterAServiceWasStartedInModeOff: the start held web and other;
// in mode off a changed web was started. In mode all other still waits while web
// runs, so the card has to be true for both (its words: boot-approval.test.mjs).
// Approving does what the card says.
func TestApprovingAfterAServiceWasStartedInModeOff(t *testing.T) {
	ctx := context.Background()
	c := newStateCase(t)
	c.g.gated = true
	c.h.rt.setConfig("c1", webFile("first", "always")+otherFile)
	c.h.boot("c1")
	c.g.gated = false
	c.h.sv.noteHeld(ctx, c.h.pod, "")
	unasked := webFile("unasked", "always") + otherFile
	c.h.rt.setConfig("c1", unasked)
	if _, err := c.h.sv.Reload(ctx, c.h.pod); err != nil {
		t.Fatal(err)
	}
	c.g.gated = true
	c.h.sv.noteHeld(ctx, c.h.pod, model.BootHeldPending)
	c.h.wantState("web", podsvc.StateRunning)
	c.h.wantState("other", podsvc.StateStopped)
	if !c.h.sv.anyHeld(ctx, c.h.pod, "c1") {
		t.Fatal("other does not wait any more")
	}
	n := len(c.log.cmds)
	if err := c.h.sv.startApproved(ctx, c.h.pod, "c1", []byte(unasked)); err != nil {
		t.Fatal(err)
	}
	c.h.wantState("other", podsvc.StateRunning)
	if len(c.log.cmds) != n {
		t.Fatal("web, which the file does not change, was started again")
	}
	// One that was stopped by hand starts, a changed one is replaced, and one
	// that is gone from the file ends.
	if _, err := c.h.sv.Action(ctx, c.h.pod, "other", "stop"); err != nil {
		t.Fatal(err)
	}
	if err := c.h.sv.startApproved(ctx, c.h.pod, "c1", []byte(webFile("good", "always")+otherFile)); err != nil {
		t.Fatal(err)
	}
	c.h.wantState("other", podsvc.StateRunning)
	if got := c.log.cmds[n:]; !slices.Equal(got, []string{"good"}) {
		t.Fatalf("web launched %q", got)
	}
	if err := c.h.sv.startApproved(ctx, c.h.pod, "c1", []byte(otherFile)); err != nil || c.exit("c1") {
		t.Fatalf("web still runs (%v)", err)
	}
}

// TestAnApprovalDoesNotOutliveTheMode: what a card approved in an earlier time
// of mode "all" does not count after the mode was off.
func TestAnApprovalDoesNotOutliveTheMode(t *testing.T) {
	for _, off := range []bool{false, true} {
		c := newStateCase(t)
		c.g.gated = true
		file := webFile("good", "always")
		c.h.rt.setConfig("c1", file)
		cfg, err := podsvc.ParseContext(context.Background(), []byte(file))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.h.sv.ReloadWithConfig(context.Background(), c.h.pod, cfg); err != nil {
			t.Fatal(err)
		}
		if off {
			c.modeOffAndOn()
		}
		c.log.cmds = nil
		c.h.advance(time.Minute)
		c.exit("c1")
		c.waitLong()
		// An approved reload pins no file, but counts for restarts.
		if got := len(c.log.cmds) == 1; got == off {
			t.Errorf("mode was off meanwhile %v: launched %q", off, c.log.cmds)
		}
	}
}

// TestCheckedFileReachesAServiceInItsRestartDelay: a start of another service
// reads the approved file, and web's own restart then uses it.
func TestCheckedFileReachesAServiceInItsRestartDelay(t *testing.T) {
	c := newStateCase(t)
	c.h.rt.setConfig("c1", webFile("old", "always")+otherFile)
	c.h.boot("c1")
	c.h.advance(time.Minute)
	c.exit("c1")
	c.h.advance(svcPollEvery)
	c.g.gated, c.g.pin = true, webFile("good", "always")+otherFile
	c.h.rt.setConfig("c1", c.g.pin)
	c.log.cmds = nil
	if _, err := c.h.sv.Action(context.Background(), c.h.pod, "other", "start"); err != nil {
		t.Fatal(err)
	}
	c.waitLong()
	if !slices.Equal(c.log.cmds, []string{"good"}) {
		t.Fatalf("launched %q", c.log.cmds)
	}
}
