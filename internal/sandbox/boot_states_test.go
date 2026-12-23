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

// launchLog records the commands with which web was launched.
type launchLog struct {
	svcRuntime
	cmds []string
}

func (l *launchLog) launch(ctx context.Context, cid string, pod model.Pod, s podsvc.Service, run string) (int, uint64, error) {
	if s.Name == "web" {
		l.cmds = append(l.cmds, s.Shell)
	}
	return l.svcRuntime.launch(ctx, cid, pod, s, run)
}

type stateCase struct {
	h   *svcHarness
	g   *pinGate
	log *launchLog
}

func webFile(cmd, restart string) string {
	return fmt.Sprintf("[[service]]\nname = \"web\"\ncommand = %q\nrestart = %q\n", cmd, restart)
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

// exit ends web's process, if there is one, in container cid.
func (c *stateCase) exit(cid string) bool {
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
		{"approved", webFile("good", "always"), true, true},
		{"approved without web", otherFile, true, false},
		{"not approved", webFile("unasked", "always"), false, true},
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
				c.h.rt.setConfig("c1", webFile("old", restart))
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
					c.g.pin = webFile("good", "always")
				}
				c.h.rt.setConfig("c1", f.body)
				c.log.cmds = nil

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
				for _, cmd := range c.log.cmds {
					if cmd != "good" || !f.approved || !f.declares {
						t.Errorf("%s: launched %q", name, cmd)
					}
				}
			}
			t.Logf("%-21s| %-8s| %s", f.name, st.name, strings.Join(row, ", "))
		}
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
			c.h.sv.noteHeld(context.Background(), c.h.pod, "")
			c.h.sv.noteHeld(context.Background(), c.h.pod, model.BootHeldPending)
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
