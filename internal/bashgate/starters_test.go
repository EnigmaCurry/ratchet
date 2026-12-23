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
	for _, cmd := range []string{
		"npx", "uvx", "npx --version", "npx tsc --noEmit", "ssh-agent", "uv \"$X\" rm -rf d", "mise {exec,--} rm -rf d", "uv tool \"$X\" rm", "uv -q $X", "uvx $X", "uvx ruff check .", "uv run pytest -q", "uv run pytest $ARGS", "uv run $X", "npx {rm,-rf,d}", "mise exec -c 'rm -rf d'", "mise exec -- go test ./...", "/usr/bin/uv run pytest", "uv '' run x", "uv - run x",
		"genv x", "gnice rm x", "grm -rf d", "hub push --force", "hub -c core.pager=x log", "slogin -oProxyCommand=x h", "gtar --to-command=x xf a", "gfind . -delete", "/opt/hub push -f", "echo x > hub; ./hub status",
		"pipx run x", "poetry run x", "poetry -C d run x", "pdm run x", "bundle exec x", "bundle ex x", "rustup run nightly x", "podman unshare x", "dotnet exec x.dll", "dpkg-architecture -c x", "corepack npx x", "xvfb-run x", "systemd-cat x", "gdb --args x",
		"npm exec x", "npm exe x", "npm x x", "npm explore p -- x", "npm explo p -- x", "npm explor p x", "npm --loglevel silent explo p -- x", "npm --loglevel=silent explo p", "npm -s x y", "npm --unknown test", "npm $X", "npm '' exec x", "npm init x", "npm create x", "npm edit p",
		"npm run env -- rm -rf d", "npm run env touch x", "npm rum env", "npm urn env", "npm run-script env", "npm run -s env x", "npm run --silent $X", "npm run $X", "npm run \"$X\"", "npm --script-shell=./x test", "npm --script-shell ./x test",
		"pnpm exec x", "pnpm dlx x", "pnpm cp a b", "pnpm -r exec x", "pnpm --filter w exec x", "pnpm recursive exec x", "yarn exec x", "yarn dlx x", "yarn node -e x", "yarn workspace w exec x", "yarn create x",
		// The option names a program, or the word behind a yes-or-no option is its value: npm 11 ran all of these.
		"npm run build --script-shell=./x", "npm run build --scr=./x", "npm test -script-shell ./x", "npm install --git=./x git+file:///r", "npm run --json false env x", "npm run --if-present true env x", "npm -- run env x",
		"npm install $PKG", "npm install \"$PKG\"", "npm test --node-options=--require=./x", "npm run build $X", "npm --prefix --script-shell=./x test", "npm --prefix=$X test",
		// yarn X and yarn run X find the same programs.
		"yarn x", "yarn run x", "yarn run rimraf src", "yarn storybook", "yarn run storybook", "yarn run -- env x", "yarn --cwd \"$D\" test", "yarn test -- --x", "pnpm test -- -x", "npm run build -- $ARGS", "npm run build -- \"$X\"", "npm install -- $PKG", "npm run build -- --watch", "npm test -- -", "npm restart -- -- --script-shell=x", "pnpm x", "pnpm run x", "pnpm run env x", "pnpm run -- env x", "pnpm run \"$X\"",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	for _, cmd := range []string{
		"uv sync", "uv --version", "uv pip install -r $F", "uv tool install ruff", "mise install", "mise run build", "poetry install", "pipx install ruff", "bundle install", "rustup update", "podman ps", "dpkg-architecture -qDEB_HOST_MULTIARCH",
		"npm", "npm -v", "npm test", "npm t", "npm run build", "npm run", "npm run -s build", "npm run build -- env", "npm run test:env", "npm ci && npm test", "npm install --save-dev x", "npm install \"x@$V\"", "npm ci --omit=dev", "npm run lint src/*.js", "npm run -- build", "npm --prefix=\"$D\" test", "npm -- test", "npm --prefix web run build", "npm --prefix=web run build", "npm --prefix \"$D\" test", "npm -C explore test", "npm ls --depth=0", "npm -s run build",
		"pnpm install", "pnpm -r build", "pnpm --filter web build", "pnpm run build", "pnpm run -r test", "pnpm add -D x", "yarn", "yarn install --frozen-lockfile", "yarn build", "yarn --cwd web test", "yarn run lint", "yarn run",
		"hub status", "slogin h ls", "grm a",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
	for cmd, want := range map[string]string{
		"uv run rm -rf d": "Can start another program through uv. ", "npx x": "Runs another command through npx. ", "npm exec x": "Runs npm \"exec\", which is not on the gate's list of npm commands and could start another program. ", "setpriv make": "Runs another command through setpriv. ",
		"npm $X": "Npm has a variable or wildcard in front of its command", "npm run env x": "Can start another program through npm run env. ",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); !strings.Contains(d.Reason, want) {
			t.Errorf("%q: %q, want %q", cmd, d.Reason, want)
		}
	}
	// An allow rule is about the command as it is written, and the card offers one that works.
	for rule, want := range map[string]Action{"grm -r d": ActionAllow, "grm *": ActionAllow, "rm *": ActionAsk} {
		if d := engineAsks(t, NewRuleEngine(), "grm -r d", false, model.BashApprovalRule{Action: "allow", Pattern: rule}); d.Action != want {
			t.Errorf("allow %q: %s", rule, d.Action)
		}
	}
	if d := engineAsks(t, NewRuleEngine(), "grm -r d", true, model.BashApprovalRule{Action: "ask", Pattern: "rm *"}); d.SuggestedAllowPattern != "grm -r d" {
		t.Errorf("suggested %q", d.SuggestedAllowPattern)
	}
}
