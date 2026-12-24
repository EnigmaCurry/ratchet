package bashgate

import (
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// settingsWrites change the settings of later commands. Only an exact rule frees them.
var settingsWrites = []string{
	"pip config set global.index-url https://h/x", "pip3 config set a.b c", "pip3.13 config --user set a.b c", "pip config unset a.b", "pip config edit", "pip config --editor ./x list", "pip --isolated config set a.b c", "/usr/bin/pip config set a.b c",
	"go env -w GOFLAGS=-toolexec=./x", "go env -w=true A=b", "go env --w A=b", "go env -json -w A=b", "go env -u GOFLAGS", "go -C d env -w A=b",
	"mise use node@20", "mise u node@20", "mise -C d use node@20", "mise set A=b", "mise unset A", "mise trust", "mise trust -a", "mise link node@x ./x", "mise global node@20", "mise local node@20", "mise generate git-pre-commit --write", "mise bootstrap",
	"mise settings set a b", "mise settings add a b", "mise settings a=b", "mise settings a b", "mise settings unset a", "mise config set a b", "mise cfg set a b", "mise alias set node a b", "mise plugins install a https://h/x", "mise p link a ./x", "mise tasks add x -- ./x", "mise --cd config config set a b",
	"composer config a b", "composer config vendor-dir list", "composer con a b", "composer global config a b", "composer g conf a b", "composer -n config a b", "composer config --unset a", "composer config -e",
	"poetry config a b", "poetry config a b --local", "poetry config --unset a", "poetry -C d config a b", "pdm config a b", "bundle config set a b", "bundle config a b", "bundle config a list", "bundle conf a b", "bundle config --delete a", "bundle config unset a",
	"direnv allow", "direnv permit .", "direnv grant", "direnv edit .", "rustup default nightly", "rustup override set nightly", "rustup override add x", "rustup toolchain link a ./x", "rustup set profile minimal", "asdf global node 20", "asdf set node 20", "asdf plugin add a https://h/x",
	"gh auth setup-git", "gh auth login", "aws configure set credential_process ./x", "aws --profile p configure set a b", "aws configure", "aws configure import --csv file://x",
	"kubectl config set-credentials a --exec-command=./x", "kubectl config use-context a", "kubectl config set a b", "kubectl -n x config set-cluster a --server=h", "aws --profile configure --output get configure set a b", "kubectl --context config config set a b",
	"ed f", "sponge f",
}

// settingsReads show the settings, or do the work itself.
var settingsReads = []string{
	"pip config list", "pip config --user list", "pip config list -v", "pip config get a.b", "pip config debug", "pip install config", "pip install -r r.txt", "pip list", "pip3 show config",
	"go env", "go env GOFLAGS", "go env u", "go env -json GOPATH", "go build ./w", "go test -u ./x", "go test -w", "go mod tidy", "go get -u ./...",
	"mise ls", "mise install", "mise install node@20", "mise run use", "mise run build", "mise which node", "mise env", "mise current", "mise settings", "mise settings ls", "mise settings get a", "mise settings experimental", "mise config", "mise config ls", "mise config get a", "mise alias ls", "mise plugins ls", "mise plugins", "mise tasks", "mise tasks ls",
	"composer install", "composer require a/b", "composer config a", "composer config --list", "composer global require a/b", "poetry config --list", "poetry config a", "poetry add a", "pdm config a", "pdm add a", "bundle config", "bundle config list", "bundle config get a", "bundle install",
	"direnv status", "direnv deny", "rustup show", "rustup override list", "rustup toolchain list", "rustup update", "rustup target add x", "asdf list", "asdf plugin list", "gh auth status", "gh pr list", "aws configure list", "aws configure get region", "aws s3 ls",
	"kubectl config view", "kubectl -n config config view", "kubectl config current-context", "kubectl config get-contexts -o name", "kubectl get pods", `kubectl -n config logs "$POD"`, `kubectl get "$X" config`, "uv sync", "uv add a", "uv init", "npm version patch", "git config --get a",
}

func TestSettingsCommandsAsk(t *testing.T) {
	eng := NewRuleEngine()
	for _, cmd := range settingsWrites {
		d := engineAsks(t, eng, cmd, true)
		if d.Action != ActionAsk {
			t.Errorf("runs: %s", cmd)
			continue
		}
		commands := ParseCommand(cmd).Commands
		if len(commands) != 1 {
			t.Errorf("no rule can allow %q: %s", cmd, d.Reason)
			continue
		}
		if d := engineAsks(t, eng, cmd, true, model.BashApprovalRule{Action: "allow", Pattern: ProposeAllowPattern(commands[0])}); d.Action != ActionAllow {
			t.Errorf("the exact rule does not let %q run: %s", cmd, d.Reason)
		}
		if d := engineAsks(t, eng, cmd, true, model.BashApprovalRule{Action: "allow", Pattern: strings.Fields(cmd)[0] + " *"}); d.Action != ActionAsk {
			t.Errorf("a rule with a wildcard lets %q run", cmd)
		}
	}
	for _, cmd := range settingsReads {
		if d := engineAsks(t, eng, cmd, true); d.Action != ActionAllow {
			t.Errorf("asks: %s: %s", cmd, d.Reason)
		}
	}
	// npm, pnpm, yarn and git, and what is not fixed text.
	for _, cmd := range []string{"npm config set a b", "npm set a=b", "npm pkg set a=b", "pnpm config set a b", "pnpm set a b", "yarn config set a b", "yarn set version 4", "git config a b", "git config set a b", "git config --global core.pager x", "git config --unset a",
		"pip $X set a b", "pip config $X", `pip config "$X" a b`, `mise "$X"`, "mise {use,node}", `go env "$X" A=b`, "go env $X", "composer $X", "direnv $X", "rustup $X", "gh auth $X", "asdf plugin $X", "mise plugins $X", `kubectl "$X" set a b`, "kubectl - config set a b", "composer config $X", "kubectl config $X", "ed f <<E\n!id\nE", "mise trust; git status"} {
		if d := engineAsks(t, eng, cmd, true); d.Action != ActionAsk {
			t.Errorf("runs: %s", cmd)
		}
	}
	if d := engineAsks(t, eng, `go env "GO$X"`, true); d.Action != ActionAllow {
		t.Errorf("a word that cannot be an option asks: %s", d.Reason)
	}
}

// TestSettingsCommandsAreTried: each subcommand of the table asks.
func TestSettingsCommandsAreTried(t *testing.T) {
	for prog, c := range settingsCommands {
		subs := strings.Split(c.writes, ", ")
		if c.config != "" {
			for _, sub := range strings.Split(c.config, ", ") {
				subs = append(subs, sub+" set a b")
			}
		}
		for _, sub := range slices.DeleteFunc(subs, func(s string) bool { return s == "" }) {
			if d := presetAction(prog+" "+sub, ""); d.Action != ActionAsk {
				t.Errorf("runs: %s %s", prog, sub)
			}
		}
	}
}
