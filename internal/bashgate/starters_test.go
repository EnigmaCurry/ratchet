package bashgate

import (
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestProgramsThatStartAnother: behind such a program a command asks as it does
// by itself, or the whole form asks.
func TestProgramsThatStartAnother(t *testing.T) {
	bare := []string{"rm -rf d", "git push --force origin main", "git -c core.pager=x log", "bash -c x", "env x", "python3 -c x", "kubectl delete ns x", "find . -delete", "curl -K x", "uv run x"}
	for _, c := range bare {
		if d := judgeIn(t, c, "", nil, nil); c != "uv run x" && d.Action != ActionAsk {
			t.Fatalf("%q runs by itself", c)
		}
		for _, w := range []string{
			"setpriv", "setpriv --reuid 1", "uname26", "linux32", "x86_64", "i386", "setarch x86_64", "pipesz -c", "ssh-agent", "tini --", "tini -s --", "choom -n 0 --", "fakeroot", "dbus-run-session --", "bwrap --dev-bind / /",
			"unshare", "nsenter -t 1", "chroot /", "stdbuf -oL", "ionice -c3", "chrt -i 0", "taskset 1", "timeout 5", "nohup", "setsid", "nice", "busybox", "toybox", "coreutils --coreutils-prog=env",
			"mise exec --", "mise x --", "mise x go@1 --", "mise -C d exec --", "mise -q x --", "uv run", "uv run --", "uv run -q", "uv -q run", "uv --directory d run", "uv tool run", "uv tool run --from x", "uvx", "uvx --from x", "npx", "npx -y", "npx --", "npm exec --", "npm exec", "npm x --", "npm -s x --", "direnv exec .", "/usr/bin/uv run", "'uv' run", "uv 'run'",
		} {
			if d := judgeIn(t, w+" "+c, "", nil, nil); d.Action != ActionAsk {
				t.Errorf("runs: %q", w+" "+c)
			}
		}
	}
	for _, cmd := range []string{"npx", "uvx", "ssh-agent", "uv \"$X\" rm -rf d", "mise {exec,--} rm -rf d", "uv tool \"$X\" rm", "uv -q $X", "uvx $X", "uv run cp a b", "uv run $X", "npx {rm,-rf,d}", "mise exec -c 'rm -rf d'",
		"echo x > f; ./uv run make", "uv run ./x; make", "genv x", "gnice rm x", "grm -rf d", "hub push --force", "hub -c core.pager=x log", "slogin -oProxyCommand=x h", "gtar --to-command=x xf a", "gfind . -delete", "/opt/hub push -f", "echo x > hub; ./hub status"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	for _, cmd := range []string{"uv run pytest -q", "uv run pytest $ARGS", "uv sync", "uv --version", "uv pip install -r $F", "uv tool install ruff", "uvx ruff check .", "uvx --version", "npx tsc --noEmit", "npx --version", "npm test", "npm run build", "npm ci && npm test", "npm --prefix web run build", "mise install", "mise exec -- go test ./...", "mise run build", "/usr/bin/uv run pytest", "uv run git status", "hub status", "slogin h ls", "grm a"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
	for cmd, want := range map[string]string{
		"uv run rm -rf d": "Matched rule #", "uv run git push --force": "Matched rule #", "uv -q run make": "write the program directly behind `uv run`", "npx -y x": "write the program directly behind `npx`",
		"npm exec x": "Can start another program through npm. ", "setpriv make": "Runs another command through setpriv. ",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); !strings.Contains(d.Reason, want) {
			t.Errorf("%q: %q, want %q", cmd, d.Reason, want)
		}
	}
	// An allow rule is about the command as it is written.
	for rule, want := range map[string]Action{"uv run pytest*": ActionAllow, "pytest*": ActionAsk} {
		if d := engineAsks(t, NewRuleEngine(), "uv run pytest -q", false, model.BashApprovalRule{Action: "allow", Pattern: rule}); d.Action != want {
			t.Errorf("allow %q: %s", rule, d.Action)
		}
	}
	// and the card offers one that works.
	d := engineAsks(t, NewRuleEngine(), "uv run rm -r d", true, model.BashApprovalRule{Action: "ask", Pattern: "rm *"})
	if d.SuggestedAllowPattern != "uv run rm -r d" {
		t.Errorf("suggested %q", d.SuggestedAllowPattern)
	}
}
